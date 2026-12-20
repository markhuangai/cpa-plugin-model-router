package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/mattn/go-sqlite3"
)

var (
	errLegacyOwner   = errors.New("cannot verify the resident v0.7.1 SQLite owner")
	errLegacyDigest  = fmt.Errorf("%w: digest mismatch", errLegacyOwner)
	errLegacySymbols = fmt.Errorf("%w: symbol origin", errLegacyOwner)
	errLegacyBuild   = fmt.Errorf("%w: SQLite build", errLegacyOwner)
	errLegacyThread  = fmt.Errorf("%w: SQLite threading", errLegacyOwner)
	errLegacyVFS     = fmt.Errorf("%w: unsupported VFS", errLegacyOwner)
	errLegacyJournal = fmt.Errorf("%w: unsupported journal", errLegacyOwner)
	errLegacyCleanup = errors.New("legacy snapshot cleanup failed")
)

type snapshotCopyOptions struct {
	cold       bool
	attempt    int
	generation string
	pageLimit  int
	afterBatch func()
}

type snapshotObservation struct {
	snapshotCopyOptions
	batches, busyRetries            int
	id                              string
	started, deadline               time.Time
	peers                           int
	vfs, journal, decision, cleanup string
}

func newSnapshotObservation(id string, deadline time.Time) *snapshotObservation {
	return &snapshotObservation{id: id, started: time.Now(), deadline: deadline, peers: -1, vfs: "unknown", journal: "unknown", decision: "pending", cleanup: "not_required"}
}

func (o *snapshotObservation) emit(outcome string, err error) {
	version, _, build := sqlite3.Version()
	expected, journal := "unix", "wal"
	if o.cold {
		expected, journal = "default", "wal_or_delete"
	}
	if runtime.GOOS == "windows" {
		expected = "win32"
	}
	generation := o.generation
	if generation == "" {
		generation = o.id
	}
	fields := map[string]any{
		"operation_id": o.id, "store_generation": generation, "attempt": max(1, o.attempt), "completed_batches": o.batches, "busy_retries": o.busyRetries, "deadline_exceeded": errors.Is(err, context.DeadlineExceeded), "phase": "snapshot", "outcome": outcome,
		"platform": runtime.GOOS + "/" + runtime.GOARCH, "sqlite_version": version, "sqlite_build": build,
		"deadline": o.deadline.UTC(), "elapsed_ms": time.Since(o.started).Milliseconds(), "peer_count": o.peers,
		"expected_vfs": expected, "observed_vfs": o.vfs, "expected_journal_mode": journal, "observed_journal_mode": o.journal,
		"compatibility_decision": o.decision, "cleanup": o.cleanup,
	}
	level := "info"
	if err != nil {
		level = "error"
		for k, v := range recoveryCause(err) {
			fields[k] = v
		}
		switch {
		case errors.Is(err, errLegacyCleanup):
			fields["cleanup"], fields["cause"], fields["next_action"] = "failed", "failed_cleanup", "preserve_files_and_check_open_handles"
		case errors.Is(err, errLegacyOwner):
			fields["compatibility_decision"] = "rejected"
			cause, action := "image_identity_mismatch", "verify_mapped_legacy_library"
			switch {
			case o.peers == 0:
				cause, action = "owner_unavailable", "verify_legacy_plugin_loaded"
			case o.peers > 1:
				cause, action = "ambiguous_owner", "inspect_resident_plugin_versions"
			case errors.Is(err, errLegacyDigest):
				cause, action = "digest_mismatch", "verify_published_legacy_library"
			case errors.Is(err, errLegacySymbols):
				cause, action = "symbol_origin_mismatch", "verify_legacy_exports"
			case errors.Is(err, errLegacyBuild):
				cause, action = "incompatible_sqlite_build", "verify_sqlite_source_id"
			case errors.Is(err, errLegacyThread):
				cause, action = "incompatible_thread_mode", "verify_serialized_sqlite_build"
			case errors.Is(err, errLegacyVFS):
				cause, action = "unsupported_vfs", "check_sqlite_vfs"
			case errors.Is(err, errLegacyJournal):
				cause, action = "unsupported_journal", "check_legacy_wal_mode"
			}
			fields["cause"], fields["next_action"] = cause, action
		case errors.Is(err, errUsageOwnerIdentity):
			fields["cause"], fields["next_action"] = "snapshot_identity_changed", "preserve_files_and_verify_source"
		case fields["cause"] == "permission_denied":
			fields["next_action"] = "check_snapshot_permissions"
		case errors.Is(err, context.Canceled):
			level, fields["cause"] = "info", "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			level, fields["cause"], fields["next_action"] = "warn", "deadline_exceeded", "check_storage_and_retry"
		case errors.Is(err, errUsageOwnerBusy) || fields["cause"] == "busy":
			level, fields["cause"], fields["next_action"] = "warn", "contention", "retry_after_contention"
		}
	}
	logModelRouterEvent("", level, "model_router.storage.migration", fields)
}

// SQLite frees the backup handle even when finish repeats a fatal step result.
func repeatedBackupFailure(step, finish int) bool {
	if step != finish {
		return false
	}
	switch sqlite3.ErrNo(step & 255) {
	case 0, sqlite3.ErrBusy, sqlite3.ErrLocked, 101:
		return false
	default:
		return true
	}
}

func snapshotCleanup(err, closeErr error) error {
	if closeErr == nil {
		return err
	}
	return errors.Join(err, errLegacyCleanup, closeErr)
}

func publishedLegacyDigest() string {
	return map[string]string{
		"linux/amd64":   "bfecfda7fc2fca131cea0a23bcf9d9f29119bd6f9e67d58c8b86ae5b6811be08",
		"linux/arm64":   "27f16dc8e4c6435981814db938061ec983d438076dfc80cd152a0fdb084eb23e",
		"darwin/amd64":  "bdd1b2852ac489ea86b0ef1fe2f8567ade325c3188a1425ee2f607e855a752dc",
		"darwin/arm64":  "bf2a4a8ed024e7226e09f4d6d3a44bc598cba40f0e21b22faaf625f17a958b85",
		"windows/amd64": "e39be9da72431dc756616f8af5b6e1ad42e797ed04c205f0a043e9958e0b1eaa",
		"windows/arm64": "91dd010ddbb3515edf80e1a8088295d6012a7620014b32a2f650f74ad2b659f1",
	}[runtime.GOOS+"/"+runtime.GOARCH]
}

type legacyImage struct {
	path  string
	base  uintptr
	peers int
}

// The shadow name is only a discovery hint. Match the mapped file before hashing it.
func (image legacyImage) verify() error {
	if image.base == 0 || !filepath.IsAbs(image.path) {
		return errLegacyOwner
	}
	fi, err := usageFileIdentity(image.path)
	if err != nil || !image.mappedFile(fi) {
		return errors.Join(errLegacyOwner, err)
	}
	digest, err := sha256File(image.path)
	if err != nil || digest == "" || !acceptLegacyDigest(digest) {
		return errors.Join(errLegacyDigest, err)
	}
	after, err := usageFileIdentity(image.path)
	if err != nil || !os.SameFile(fi, after) || fi.Size() != after.Size() || !fi.ModTime().Equal(after.ModTime()) {
		return errors.Join(errLegacyOwner, err)
	}
	return nil
}

// Only the owner engine touches the live database. The caller owns the private
// attempt directory and retains an incomplete snapshot for diagnosis.
func captureLegacySnapshot(ctx context.Context, source, dir, operationID string) (string, error) {
	return (snapshotCopyOptions{}).capture(ctx, source, dir, operationID)
}

func (opts snapshotCopyOptions) capture(ctx context.Context, source, dir, operationID string) (path string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	observation := newSnapshotObservation(operationID, deadline)
	observation.snapshotCopyOptions = opts
	observation.emit("started", nil)
	defer func() {
		if err != nil {
			observation.emit("failed", err)
		} else {
			observation.emit("completed", nil)
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var image legacyImage
	if opts.cold {
		observation.peers = 0
	} else {
		image, err = residentLegacyImage()
		observation.peers = image.peers
		if err != nil {
			return "", err
		}
		if err = image.verify(); err != nil {
			return "", err
		}
	}
	if err = privateRecoveryDir(dir); err != nil {
		return "", err
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
		return "", errors.Join(errRecoveryIdentity, e)
	}
	if !filepath.IsAbs(source) || !filepath.IsAbs(dir) {
		return "", errUsageOwnerIdentity
	}
	input, err := usageFileIdentity(source)
	if err != nil {
		return "", err
	}
	if _, err = sqliteAdmissionSidecars(source); err != nil {
		return "", err
	}
	if err = rejectSQLiteMigrationArtifacts(source); err != nil {
		return "", err
	}
	if err = rejectOfflineArtifacts(source); err != nil {
		return "", err
	}
	target := filepath.Join(dir, "snapshot.db")
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	output, err := f.Stat()
	if err = snapshotCleanup(err, f.Close()); err != nil {
		return "", err
	}
	if err = verifyRecoveryPrivateAccess(target, false); err != nil {
		return "", err
	}
	if opts.cold {
		err = backupSQLite(ctx, source, target, observation)
	} else {
		err = image.backup(ctx, source, target, observation)
	}
	if err != nil {
		return "", fmt.Errorf("legacy SQLite backup: %w", err)
	}
	for path, before := range map[string]os.FileInfo{source: input, target: output} {
		if err = verifySnapshotIdentity(path, before); err != nil {
			return "", err
		}
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = syncFile(target); err != nil {
		return "", err
	}
	if err = syncParentDirectory(target); err != nil {
		return "", err
	}
	return target, nil
}

func verifySnapshotIdentity(path string, before os.FileInfo) error {
	after, err := usageFileIdentity(path)
	if err != nil || !os.SameFile(before, after) {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return nil
}

func (o *snapshotObservation) stepLegacyBackup(ctx context.Context, step func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done, err := step()
		if errors.Is(err, errUsageOwnerBusy) {
			o.busyRetries++
			if o.busyRetries == 1 {
				o.emit("waiting", err)
			}
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if err != nil {
			return err
		}
		o.batches++
		if done {
			return nil
		}
		if o.afterBatch != nil {
			o.afterBatch()
		}
	}
}

func backupSQLite(ctx context.Context, source, target string, o *snapshotObservation) error {
	return withSnapshotConnection(ctx, source, "ro", func(src *sql.Conn) (err error) {
		if _, err = src.ExecContext(ctx, "BEGIN"); err != nil {
			return err
		}
		defer func() { _, e := src.ExecContext(context.Background(), "ROLLBACK"); err = snapshotCleanup(err, e) }()
		o.vfs = "default"
		if runtime.GOOS == "windows" {
			o.vfs = "win32"
		}
		var high int64
		if err = src.QueryRowContext(ctx, "SELECT next_sequence FROM store_state WHERE id=1").Scan(&high); err != nil {
			return err
		}
		var mode string
		if err = src.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		o.journal = mode
		if mode != "wal" && !(o.cold && mode == "delete") {
			return errLegacyJournal
		}
		o.decision = "accepted"
		return withSnapshotConnection(ctx, target, "rw", func(dst *sql.Conn) error {
			if o.pageLimit > 0 {
				if _, err := dst.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", o.pageLimit)); err != nil {
					return err
				}
			}
			return src.Raw(func(s any) error {
				return dst.Raw(func(d any) (err error) {
					copy, err := d.(*sqlite3.SQLiteConn).Backup("main", s.(*sqlite3.SQLiteConn), "main")
					if err != nil {
						return err
					}
					var stepCode int
					defer func() {
						finishErr, finishCode := sqliteBackupResult(copy.Finish())
						if !repeatedBackupFailure(stepCode, finishCode) {
							err = snapshotCleanup(err, finishErr)
						}
					}()
					return o.stepLegacyBackup(ctx, func() (bool, error) {
						before := copy.Remaining()
						done, err := copy.Step(128)
						err, stepCode = sqliteBackupResult(err)
						if !done && err == nil && copy.Remaining() == before {
							// The driver reports both BUSY and LOCKED as unfinished without an error.
							return false, errUsageOwnerBusy
						}
						return done, err
					})
				})
			})
		})
	})
}

func withSnapshotConnection(ctx context.Context, path, mode string, fn func(*sql.Conn) error) (err error) {
	uri := sqliteFileURL(path)
	uri.RawQuery = "mode=" + mode + "&_busy_timeout=100"
	if runtime.GOOS == "windows" {
		uri.RawQuery += "&vfs=win32"
	}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() { err = snapshotCleanup(err, db.Close()) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = snapshotCleanup(err, conn.Close()) }()
	return fn(conn)
}

// go-sqlite3 v1.14.50 puts the full backup return value in Code alone.
func sqliteBackupResult(err error) (error, int) {
	var e sqlite3.Error
	if !errors.As(err, &e) {
		return err, 0
	}
	code := int(e.Code)
	if e.ExtendedCode != 0 {
		code = int(e.ExtendedCode)
	}
	e.Code, e.ExtendedCode = sqlite3.ErrNo(code&255), sqlite3.ErrNoExtended(code)
	return e, code
}
