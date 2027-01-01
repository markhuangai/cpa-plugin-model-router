package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"time"
)

var errStaleActivation = errors.New("migration selection is no longer current")

type usageImport struct {
	ID          string
	Sequence    int64
	Status      string
	Skipped     int64
	Destination string `json:"-"`
}

func privateImportFile(path string) (os.FileInfo, error) {
	info, err := usageFileIdentity(path)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, errRecoveryPrivacy
	}
	return info, verifyRecoveryPrivateAccess(path, false)
}

func writeUpgradeReceipt(path string, value usageImport) (result error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			result = errors.Join(result, os.Remove(tmp))
		}
	}()
	if err = restrictNewRecoveryMarker(tmp); err == nil {
		err = json.NewEncoder(f).Encode(value)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if _, err = privateImportFile(tmp); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	tmp = ""
	return syncParentDirectory(path)
}

func selectedUsage(source string) (*usageImport, error) {
	root := upgradeDirectory(source)
	if err := privateRecoveryDir(root); err != nil {
		return nil, err
	}
	if err := absentRecoveryFile(root + ".selected"); err != nil {
		return nil, errRecoveryJournal
	}
	path := filepath.Join(root, "selection.json")
	before, err := privateImportFile(path)
	if err != nil {
		return nil, err
	}
	f, err := openLegacyReadOnly(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, before) {
		return nil, errors.Join(errRecoveryIdentity, err, f.Close())
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	if err = errors.Join(err, f.Close(), verifySnapshotIdentity(path, before)); err != nil {
		return nil, err
	}
	// Earlier selection.json files include absolute paths and physical file IDs.
	// Always derive the destination from the configured path, including after a restore.
	m := &usageImport{Destination: filepath.Join(root, "usage.db")}
	fields, ok := recoveryJSONMembers(raw)
	if len(raw) > 65536 || !ok || !requiredRecoveryMembers(fields, "ID", "Sequence", "Status", "Skipped") ||
		json.Unmarshal(fields["ID"], &m.ID) != nil || !validRecoveryID(m.ID) ||
		json.Unmarshal(fields["Sequence"], &m.Sequence) != nil || m.Sequence < 0 ||
		json.Unmarshal(fields["Skipped"], &m.Skipped) != nil || m.Skipped < 0 ||
		json.Unmarshal(fields["Status"], &m.Status) != nil || m.Status != "pending" && m.Status != "partial" && m.Status != "complete" {
		return nil, errRecoveryJournal
	}
	return m, nil
}

// Publish the directory and its binding together, before the first live write.
func (u *usageUpgrade) publish(ctx context.Context, source string, m *usageImport, state recoveryState) error {
	root := upgradeDirectory(source)
	stage := root + ".pending-" + u.id
	if err := createRecoveryDirectory(stage); err != nil {
		return err
	}
	path := filepath.Join(stage, "usage.db")
	db, err := openSQLiteDatabase(path, "WAL")
	if err != nil {
		return err
	}
	if err = state.write(db); err == nil {
		err = checkImportWriter(ctx, db)
	}
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return err
	}
	if err = restrictNewRecoveryMarker(path); err != nil {
		return err
	}
	staged, err := privateImportFile(path)
	if err != nil {
		return err
	}
	if err = withRecoverySnapshot(path, func(tx *sql.Tx) error {
		got, e := readCurrentState(tx)
		if e != nil {
			return e
		}
		state.Policy = recoveryPolicyVersion
		if !reflect.DeepEqual(got, state) {
			return errCriticalSQLiteState
		}
		return nil
	}); err != nil {
		return err
	}
	if err = writeUpgradeReceipt(filepath.Join(stage, "selection.json"), *m); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = u.checkSource(source); err != nil {
		return err
	}
	if err = renameLegacyNoReplace(stage, root); err != nil {
		return err
	}
	u.markRootOccupied()
	return errors.Join(syncParentDirectory(root), verifySnapshotIdentity(filepath.Join(root, "usage.db"), staged))
}

func checkImportWriter(ctx context.Context, db *sql.DB) error {
	var mode string
	var synchronous, keys int
	if err := db.QueryRowContext(ctx, "SELECT journal_mode,synchronous,foreign_keys FROM pragma_journal_mode,pragma_synchronous,pragma_foreign_keys").Scan(&mode, &synchronous, &keys); err != nil {
		return err
	}
	if mode != "wal" || synchronous != 2 || keys != 1 {
		return errRecoveryIdentity
	}
	return nil
}

func openSelectedUsage(ctx context.Context, source string, accept func(*usageImport) error) (_ *usageImport, _ *usageStore, result error) {
	root := upgradeDirectory(source)
	guard, err := acquireStorageSidecar(root + ".lock")
	if err != nil {
		return nil, nil, err
	}
	defer func() { result = errors.Join(result, guard.Close()) }()
	m, err := selectedUsage(source)
	if err != nil {
		return nil, nil, err
	}
	if err = accept(m); err != nil {
		return nil, nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err = syncParentDirectory(root); err != nil {
		return nil, nil, err
	}
	if err = syncParentDirectory(filepath.Join(root, "selection.json")); err != nil {
		return nil, nil, err
	}
	if err = rejectOfflineArtifacts(m.Destination); err != nil {
		return nil, nil, err
	}
	before, err := privateImportFile(m.Destination)
	if err != nil {
		return nil, nil, err
	}
	store, err := openUsageStore(m.Destination)
	if err != nil {
		return nil, nil, err
	}
	h := store.current.Load()
	h.upgradeGuard = guard
	guard = nil
	if h.path != m.Destination || !os.SameFile(before, h.file) {
		return nil, nil, errors.Join(errUsageOwnerIdentity, store.Close())
	}
	if m.Status == "pending" {
		var high int64
		if err = h.db.QueryRowContext(ctx, "SELECT next_sequence FROM store_state").Scan(&high); err != nil || high < m.Sequence {
			return nil, nil, errors.Join(errCriticalSQLiteState, err, store.Close())
		}
	}
	return m, store, nil
}

// Terminal selections need only the existing guarded open, not an import worker.
func (u *usageUpgrade) reopen() (*usageStore, error) {
	if u.admissionErr != nil {
		return nil, nil
	}
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return nil, nil // Let the existing migration/failure path report it.
	}
	preview, err := selectedUsage(source)
	if err != nil || preview.Status == "pending" {
		return nil, nil
	}
	m, store, err := openSelectedUsage(context.Background(), source, func(m *usageImport) error {
		if m.Status == "pending" {
			return errStaleActivation
		}
		return nil
	})
	return u.finishReopen(m, store, err)
}

func (u *usageUpgrade) finishReopen(m *usageImport, store *usageStore, err error) (*usageStore, error) {
	if onlyStorageErrors(err, errStaleActivation) || onlyStorageErrors(err, errUsageOwnerBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.phase, u.verified, u.skipped, u.rootOccupied = m.Status, m, m.Skipped, true
	return store, nil
}

func (u *usageUpgrade) resume(ctx context.Context, settingsOnly bool) (result error) {
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return err
	}
	root := upgradeDirectory(source)
	fresh := absentRecoveryFile(root) == nil
	if !fresh {
		u.markRootOccupied()
		if settingsOnly {
			return errStaleActivation
		}
	}
	if u.admissionErr != nil && !settingsOnly && (!fresh || !canIsolateOwner(u.admissionErr)) {
		return u.admissionErr
	}
	expectedStatus := "pending"
	if settingsOnly {
		expectedStatus = "complete"
	}
	if fresh {
		if err = absentRecoveryFile(root + ".selected"); err != nil {
			return err
		}
		if err = absentRecoveryFile(root + ".lock"); err != nil {
			return err
		}
	}
	var store *usageStore
	var m *usageImport
	activate := func() error {
		m, store, err = openSelectedUsage(ctx, source, func(m *usageImport) error {
			if fresh && (m.ID != u.id || m.Status != expectedStatus) {
				return errStaleActivation
			}
			return nil
		})
		if err != nil {
			return err
		}
		if e := u.activate(ctx, m, store); e != nil {
			return errors.Join(e, store.Close())
		}
		u.log("ready", "resumed", nil)
		return nil
	}
	if settingsOnly {
		if err = u.recoverSettings(ctx, source); err != nil {
			return err
		}
		return activate()
	}
	if !fresh {
		if err = activate(); err != nil || m.Status != "pending" {
			return err
		}
	}
	var outcome usageImport
	err = u.withLegacy(ctx, source, func(q usageQuery) error {
		legacy, e := q.legacyLayout()
		if e != nil {
			return e
		}
		if !legacy {
			return errCriticalSQLiteState
		}
		if fresh {
			state, e := q.settings(legacy)
			if e == nil {
				// A damaged last page still permits salvage of readable history.
				e = q.checkSequence(state.Sequence)
				if isSQLiteCorruption(e) || sqliteNotDatabase(e) {
					e = nil
				}
			}
			if e == errInvalidRequestSequence {
				// The saved settings are valid, but we cannot safely reserve the
				// old IDs. Keep the source and never replay it into the new store.
				u.log("settings", "invalid_request_sequence", nil)
				expectedStatus = "complete"
				return u.publishFresh(ctx, source, state)
			}
			if e != nil {
				return e
			}
			m = &usageImport{ID: u.id, Sequence: state.Sequence, Status: "pending"}
			if e = u.publish(ctx, source, m, state); e != nil {
				return e
			}
			if e = activate(); e != nil {
				return e
			}
		} else {
			v, e := q.singleton("SELECT storage_schema_version,next_sequence FROM store_state WHERE id=1", 2)
			if e != nil {
				return e
			}
			if high, ok := v[1].(int64); v[0] != int64(usageStorageSchemaVersion) || !ok || high < m.Sequence {
				return errUsageOwnerIdentity
			}
		}
		outcome = *m
		return u.importRequests(ctx, store, q, &outcome)
	})
	if !fresh && outcome.ID == "" && (isSQLiteCorruption(err) || sqliteNotDatabase(err)) {
		outcome = *m
		outcome.Status = "partial"
	} else if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if expectedStatus == "complete" {
		// Make the notice visible on the first unlocked status response.
		u.mu.Lock()
		u.startedFresh = true
		u.mu.Unlock()
		if err := activate(); err != nil {
			return err
		}
		u.log("history", "started_fresh", nil)
		return nil
	}
	if err = writeUpgradeReceipt(filepath.Join(root, "selection.json"), outcome); err != nil {
		return err
	}
	u.mu.Lock()
	u.phase, u.skipped = outcome.Status, outcome.Skipped
	u.mu.Unlock()
	u.log("history", outcome.Status, nil)
	return nil
}

func (u *usageUpgrade) activate(ctx context.Context, m *usageImport, store *usageStore) error {
	// Registration can cancel and join us while holding this mutex.
	for !modelRouterRegistration.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	defer modelRouterRegistration.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	p := modelRouterABIState.plugin
	if err := ctx.Err(); err != nil {
		return err
	}
	if u.stopped || p == nil || p.upgrade != u || p.quiesced.Load() || modelRouterABIState.shuttingDown || p.config.DataPath != u.source {
		return errStaleActivation
	}
	fresh := p.withResumedTracking(store, time.Now().UTC())
	u.phase, u.verified, u.skipped = m.Status, m, m.Skipped
	modelRouterABIState.plugin = fresh
	return nil
}

// A fresh plugin value keeps in-flight requests bound to their original storage and attribution state.
func (p *modelRouterPlugin) withResumedTracking(store *usageStore, since time.Time) *modelRouterPlugin {
	return &modelRouterPlugin{config: p.config, catalog: p.catalog, runtime: p.runtime, store: store,
		attribution: newAttributionTracker(nil), modelsDevFetcher: p.modelsDevFetcher, priceSync: p.priceSync,
		history: p.upgrade, trackingSince: since.UTC()}
}
