package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

var errUsageOwnerBusy = errors.New("SQLite maintenance is in progress")
var errUsageOwnerIdentity = errors.New("usage store identity is ambiguous or has changed")
var errUsageOwnerClose = errors.New("usage database did not close cleanly")

// This pool registry belongs only to SQLite. It never gates plugin loading,
// route admission, configuration changes, queued usage, or SDK unload.
type usageDatabaseHandle struct {
	path, id     string
	db           *sql.DB
	file         os.FileInfo
	guard        *usageFileLock
	upgradeGuard *usageFileLock
	maintenance  *retentionMaintenance
	warning      atomic.Bool
	refs         int
	transition   chan struct{}
	poisoned     bool
}

var usageHandles = struct {
	sync.Mutex
	m map[string]*usageDatabaseHandle
}{m: make(map[string]*usageDatabaseHandle)}

func canonicalUsagePath(path string) (string, error) { return canonicalUsagePathMode(path, true) }

func canonicalUsagePathMode(rawPath string, createDirectory bool) (string, error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return "", errors.New("data_path must not be empty")
	}
	abs, err := resolveUsageInputAbsolutePath(rawPath, path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(abs)
	if createDirectory {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return canonicalUsageLockPath(filepath.Join(dir, filepath.Base(abs)))
}

// Keep the input spelling as well as the caller's trimmed/defaulted path.
// On Windows, filepath.Abs uses GetFullPathName, which can erase a trailing
// period or space before the ownership check sees it.
func resolveUsageInputAbsolutePath(raw, path string) (string, error) {
	clean := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		for _, spelling := range []string{strings.TrimLeftFunc(raw, unicode.IsSpace), clean} {
			base := filepath.Base(spelling)
			// Preserve ordinary relative navigation; it is not a filename.
			if base != "." && base != ".." && ambiguousWindowsUsageBasename(base) {
				return "", errUsageOwnerIdentity
			}
		}
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" && ambiguousWindowsUsageBasename(filepath.Base(abs)) {
		return "", errUsageOwnerIdentity
	}
	return abs, nil
}

func ambiguousWindowsUsageBasename(base string) bool {
	return strings.ContainsAny(base, `:"*?<>|`) || strings.TrimRight(base, ". ") != base
}

// An existing final-component symlink or multiply linked file would let a
// second spelling protect one database with a different lock. Keep directories
// canonical and reject such files, including an aliased lockfile.
func usageFileIdentity(path string) (os.FileInfo, error) { return probeUsageFile(path, false) }
func probeUsageFile(path string, managedRecovery bool) (os.FileInfo, error) {
	info, links, err := probeUsageFileMetadata(path)
	if err != nil {
		return nil, err
	}
	if links != 1 && !(managedRecovery && links == 2 && isManagedRecoveryAlias(path, info)) {
		return nil, errUsageOwnerIdentity
	}
	return info, nil
}

func acquireUsageHandle(path string) (*usageDatabaseHandle, error) {
	start := time.Now()
	var waitingID string
	for {
		usageHandles.Lock()
		h := usageHandles.m[path]
		if h != nil {
			if h.transition != nil {
				wait := h.transition
				usageHandles.Unlock()
				if waitingID == "" {
					waitingID = diagnosticOperationID()
					logModelRouterEvent("", "info", "model_router.storage.open", map[string]any{
						"operation_id": waitingID, "store_generation": h.id, "phase": "in_process_gate", "durable_phase": "not_inspected",
						"outcome": "waiting", "attempt": 1, "elapsed_ms": time.Since(start).Milliseconds(),
					})
				}
				timer := time.NewTimer(time.Until(start.Add(usageOpenGateTimeout)))
				select {
				case <-wait:
					timer.Stop()
					continue
				case <-timer.C:
					return nil, newStorageOpenFailure(waitingID, "in_process_gate", errUsageOwnerBusy, time.Since(start))
				}
			}
			if h.poisoned {
				usageHandles.Unlock()
				return nil, errUsageOwnerClose
			}
			h.refs++
			usageHandles.Unlock()
			if err := h.verifyIdentity(); err != nil {
				return nil, errors.Join(err, h.release())
			}
			return h, nil
		}
		h = &usageDatabaseHandle{path: path, id: rand.Text(), refs: 1, transition: make(chan struct{})}
		usageHandles.m[path] = h
		usageHandles.Unlock()
		err := h.open()
		var moved *usageCanonicalPathChanged
		if err != nil {
			var alreadySafe *storageOpenFailure
			var reported *reportedStorageOpen
			switch {
			case !errors.Is(err, errUsageOwnerClose) && errors.As(err, &moved):
			case errors.As(err, &alreadySafe):
			case errors.As(err, &reported):
				err = &storageOpenFailure{id: reported.id, err: err}
			default:
				err = newStorageOpenFailure(h.id, "open", err)
			}
		}
		usageHandles.Lock()
		close(h.transition)
		h.transition = nil
		if err != nil {
			if errors.Is(err, errUsageOwnerClose) {
				h.poisoned = true
			} else {
				delete(usageHandles.m, path)
			}
		}
		usageHandles.Unlock()
		if moved != nil {
			path = moved.path
			continue
		}
		if err != nil {
			return nil, err
		}
		return h, nil
	}
}
func (h *usageDatabaseHandle) open() (resultErr error) {
	// Serialize EX-to-SH conversion across independently loaded libraries.
	// The turnstile is held only for verified open, never while serving.
	start := time.Now()
	gate, err := acquireUsageOpenGateWithWait(h.path, func() {
		logModelRouterEvent("", "info", "model_router.storage.open", map[string]any{
			"operation_id": h.id, "store_generation": h.id, "phase": "open_gate", "durable_phase": "not_inspected",
			"outcome": "waiting", "attempt": 1, "elapsed_ms": time.Since(start).Milliseconds(),
		})
	})
	if err != nil {
		return newStorageOpenFailure(h.id, "open_gate", err, time.Since(start))
	}
	defer func() {
		// Finish a failed open while the turnstile still excludes a new
		// repair. A failed SQLite close retains the lifetime guard fail-closed.
		if resultErr != nil && !errors.Is(resultErr, errUsageOwnerClose) {
			resultErr = errors.Join(resultErr, h.close())
		}
		if gate != nil {
			if e := gate.Close(); e != nil {
				if resultErr == nil {
					e = errors.Join(e, h.close())
				}
				resultErr = errors.Join(resultErr, errUsageOwnerClose, e)
			}
		}
	}()
	// A first-create race can introduce a case-equivalent alias before a
	// Windows leaf exists. Retry the reservation under the real path key.
	actual, err := canonicalUsageLockPath(h.path)
	if err != nil {
		return err
	}
	if actual != h.path {
		return &usageCanonicalPathChanged{path: actual}
	}
	h.guard, err = acquireUsageFileLock(h.path, false, false)
	shared := errors.Is(err, errUsageOwnerBusy)
	if shared {
		h.guard, err = acquireUsageFileLock(h.path, true, false)
	}
	if err != nil {
		return err
	}
	fi, err := probeUsageFile(h.path, !shared)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || shared) {
		return err
	}
	if fi != nil {
		// On case-insensitive/normalizing filesystems a different spelling
		// can share the same native bootstrap gate. Use the observed object
		// to reuse one local pool and timer, not case-folded path strings.
		// probeUsageFile above rejects an unapproved hard-link alias.
		if path := h.existingPhysicalHandle(fi); path != "" {
			return &usageCanonicalPathChanged{path: path}
		}
	}
	marker, err := readRecoveryMarker(h.path)
	if err != nil {
		return err
	}
	offline, err := readOfflineRecoveryIntent(h.path)
	if err != nil {
		return err
	}
	if marker != nil && !marker.IsolatedCopy {
		return errRecoveryOfflineRequired
	}
	var boundary bool
	if offline != nil || marker != nil {
		if shared {
			return errUsageOwnerBusy
		}
		if err = privateRecoveryDir(filepath.Dir(h.path)); err != nil {
			return errors.Join(errRecoveryPrivacy, err)
		}
		h.db, err = openUsageDatabase(h.path, h.id, offline, false)
	} else {
		// A recognized older bbolt protocol is still allowed its existing
		// digest-bound migration, but cannot authorize SQLite promotion.
		migration, me := readMigrationMarker(h.path + ".migration-v1.json")
		if me != nil {
			return me
		}
		switch {
		case migration != nil && !shared:
			if me = migrateLegacyBbolt(h.path); me != nil {
				return me
			}
			h.db, err = openSharedVerifiedUsage(h.path, h.id, &boundary)
		case fi == nil:
			h.db, err = openUsageDatabase(h.path, h.id, nil, true)
		default:
			h.db, err = openSharedVerifiedUsage(h.path, h.id, &boundary)
			if !shared && sqliteNotDatabase(err) {
				sidecars, se := recoverySidecarEntries(h.path)
				if se != nil {
					return se
				}
				if sidecars[0] == nil && sidecars[1] == nil {
					// The SQLite parser has identified this as not a DB.
					// Only the recognized bbolt header permits its original
					// migration; any other file remains untouched.
					kind, ke := usageDatabaseKind(h.path)
					if ke != nil {
						return ke
					}
					if kind == usageDatabaseLegacyBbolt {
						if me = migrateLegacyBbolt(h.path); me != nil {
							return me
						}
						h.db, err = openSharedVerifiedUsage(h.path, h.id, &boundary)
					}
				}
			}
		}
	}
	if err != nil {
		return err
	}
	opened, err := usageFileIdentity(h.path)
	if err != nil {
		return err
	}
	if !shared {
		// No other open/delayed writer can pass the turnstile during conversion;
		// the existing SQLite handle has been verified/installed under EX.
		if err := h.guard.Close(); err != nil {
			return errors.Join(errUsageOwnerClose, err)
		}
		h.guard = nil
		h.guard, err = acquireUsageFileLock(h.path, true, false)
		if err != nil {
			return err
		}
	}
	// Publish the immutable identity before another spelling can acquire
	// the physical gate. A sibling can then wait for this exact pool.
	usageHandles.Lock()
	h.file = opened
	usageHandles.Unlock()

	// A healthy serving pool now holds its stable shared lifetime guard.
	// Do not serialize the next opener across the catch-up maintenance pass.
	err = gate.Close()
	gate = nil
	if err != nil {
		return err
	}
	h.db.SetMaxOpenConns(4)
	now := time.Now().UTC()
	if boundary {
		if err := repairLegacyUsageBoundary(h.path, h.file, now, h.id); err != nil {
			return err
		}
	}
	if err := pruneUsageRetention(context.Background(), h.db, now, h.id); err != nil {
		return err
	}
	h.maintenance = startRetentionMaintenance(h, func(run func()) bool {
		if h.warning.Load() {
			return false
		}
		run()
		return true
	}, h.noteError, now)
	return nil
}

func (h *usageDatabaseHandle) existingPhysicalHandle(info os.FileInfo) string {
	usageHandles.Lock()
	defer usageHandles.Unlock()
	for path, other := range usageHandles.m {
		if other != h && other.file != nil && os.SameFile(info, other.file) {
			return path
		}
	}
	return ""
}

type usageCanonicalPathChanged struct{ path string }

func (e *usageCanonicalPathChanged) Error() string {
	return "usage path spelling resolved to an existing canonical lock"
}

// The storage operation itself already emitted its correlated completion.
type reportedStorageOpen struct {
	id  string
	err error
}

func (e *reportedStorageOpen) Error() string { return e.err.Error() }
func (e *reportedStorageOpen) Unwrap() error { return e.err }

// The ABI reports err.Error() verbatim in the stock CPA launcher. Keep that
// message bounded and safe while retaining the original typed error internally.
type storageOpenFailure struct {
	id  string
	err error
}

func (e *storageOpenFailure) Error() string {
	fields := recoveryCause(e.err)
	return fmt.Sprintf("usage storage open failed: operation_id=%s cause=%s next_action=%s", e.id, fields["cause"], fields["next_action"])
}
func (e *storageOpenFailure) Unwrap() error { return e.err }
func newStorageOpenFailure(id, phase string, err error, elapsed ...time.Duration) error {
	fields := recoveryCause(err)
	fields["operation_id"], fields["store_generation"], fields["phase"], fields["outcome"] = id, id, phase, "blocked"
	fields["durable_phase"], fields["attempt"], fields["elapsed_ms"] = "not_inspected", 1, 0
	if len(elapsed) != 0 {
		fields["elapsed_ms"] = elapsed[0].Milliseconds()
	}
	logModelRouterEvent("", "error", "model_router.storage.open", fields)
	return &storageOpenFailure{id: id, err: err}
}
func (h *usageDatabaseHandle) verifyIdentity() error {
	info, err := usageFileIdentity(h.path)
	if err != nil || !os.SameFile(h.file, info) {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return nil
}
func (h *usageDatabaseHandle) noteError(err error) {
	if h != nil && hasSQLiteCorruptionEvidence(err) {
		h.warning.Store(true)
	}
}
func (h *usageDatabaseHandle) retain() { usageHandles.Lock(); h.refs++; usageHandles.Unlock() }
func (h *usageDatabaseHandle) release() error {
	if h == nil {
		return nil
	}
	usageHandles.Lock()
	h.refs--
	if h.refs > 0 {
		usageHandles.Unlock()
		return nil
	}
	h.transition = make(chan struct{})
	usageHandles.Unlock()
	err := h.close()
	usageHandles.Lock()
	close(h.transition)
	h.transition = nil
	if err != nil {
		h.poisoned = true
	} else {
		delete(usageHandles.m, h.path)
	}
	usageHandles.Unlock()
	return err
}
func (h *usageDatabaseHandle) close() error {
	if h.maintenance != nil {
		h.maintenance.stopAndWait()
	}
	if err := closeUsageWithGuard(h.db, h.guard); err != nil {
		return err
	}
	return h.upgradeGuard.Close()
}
func closeUsageWithGuard(db *sql.DB, guard *usageFileLock) error {
	if db != nil {
		if err := closeRecoveryDB(db); err != nil {
			return err
		}
	}
	if guard != nil {
		if err := guard.Close(); err != nil {
			return errors.Join(errUsageOwnerClose, err)
		}
	}
	return nil
}
func openExistingUsageForDelivery(path string, original os.FileInfo) (database *sql.DB, guard *usageFileLock, resultErr error) {
	gate, err := acquireUsageOpenGate(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if e := gate.Close(); e != nil {
			resultErr = errors.Join(resultErr, e, closeUsageWithGuard(database, guard))
			database, guard = nil, nil
		}
	}()
	guard, err = acquireUsageFileLock(path, true, false)
	if err != nil {
		return nil, nil, err
	}
	current, e := usageFileIdentity(path)
	if e != nil || !os.SameFile(current, original) {
		err = errors.Join(errUsageOwnerIdentity, e)
	}
	if err == nil {
		if m, e := readRecoveryMarker(path); e != nil || m != nil {
			err = errors.Join(errRecoveryIdentity, e)
		}
	}
	if err == nil {
		_, err = sqliteAdmissionSidecars(path)
	}
	if err == nil {
		err = rejectSQLiteMigrationArtifacts(path)
	}
	if err == nil {
		database, err = openExistingUsagePool(path)
	}
	if err != nil {
		return nil, nil, errors.Join(err, guard.Close())
	}
	return database, guard, nil
}
func openExistingUsagePool(path string) (*sql.DB, error) {
	// Same per-connection write durability, busy timeout, foreign keys and
	// transaction mode as ordinary SQLite, without changing journal mode.
	db, err := sql.Open("sqlite3", sqliteDSN(path, "")+"&mode=rw")
	if err != nil {
		return nil, err
	}
	if err = db.Ping(); err != nil {
		return nil, errors.Join(err, closeRecoveryDB(db))
	}
	return db, nil
}
