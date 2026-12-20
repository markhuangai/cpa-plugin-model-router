package main

import (
	"bytes"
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
	ID, Source, Destination, SourceID, DestinationID string
	Sequence                                         int64
	Status                                           string
	Skipped                                          int64
}

func privateImportID(path string) (string, error) {
	info, err := usageFileIdentity(path)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", errRecoveryPrivacy
	}
	if err = verifyRecoveryPrivateAccess(path, false); err != nil {
		return "", err
	}
	return upgradeFileID(path, info)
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
	if _, err = privateImportID(tmp); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	tmp = ""
	return syncParentDirectory(path)
}

func readUpgradeReceipt(path string, value any) error {
	before, err := privateImportID(path)
	if err != nil {
		return err
	}
	f, err := openLegacyReadOnly(path)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err == nil {
		var id string
		id, err = upgradeFileID(path, info)
		if id != before {
			err = errors.Join(errRecoveryIdentity, err)
		}
	}
	var raw []byte
	if err == nil {
		raw, err = io.ReadAll(io.LimitReader(f, 65537))
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if len(raw) > 65536 || json.Unmarshal(raw, value) != nil {
		return errRecoveryJournal
	}
	canonical, err := json.Marshal(value)
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), canonical) {
		return errRecoveryJournal
	}
	after, err := privateImportID(path)
	if err != nil || after != before {
		return errors.Join(errRecoveryIdentity, err)
	}
	return nil
}

func selectedUsage(source string) (*usageImport, error) {
	root := upgradeDirectory(source)
	if err := privateRecoveryDir(root); err != nil {
		return nil, err
	}
	m := new(usageImport)
	if absentRecoveryFile(root+".selected") != nil {
		if absentRecoveryFile(filepath.Join(root, "selection.json")) != nil {
			return nil, errRecoveryJournal
		}
		// Earlier builds published a dated store and two identical activation records.
		var old struct {
			Import struct {
				ID, Source, Destination, DestinationID string
				Reference                              time.Time
			}
		}
		var raw, committed json.RawMessage
		if readUpgradeReceipt(root+".selected", &raw) != nil || readUpgradeReceipt(filepath.Join(root, "activated.json"), &committed) != nil || !bytes.Equal(raw, committed) || json.Unmarshal(raw, &old) != nil {
			return nil, errRecoveryJournal
		}
		prev := old.Import
		if prev.Destination != source+"."+prev.Reference.UTC().Format("20060102")+"."+prev.ID+".db" {
			return nil, errRecoveryIdentity
		}
		m.ID, m.Source, m.Destination, m.DestinationID, m.Status = prev.ID, prev.Source, prev.Destination, prev.DestinationID, "complete"
	} else {
		if err := readUpgradeReceipt(filepath.Join(root, "selection.json"), m); err != nil {
			return nil, err
		}
		if m.Destination != filepath.Join(root, "usage.db") || m.SourceID == "" || m.SourceID == m.DestinationID || m.Sequence < 0 || m.Skipped < 0 || m.Status != "pending" && m.Status != "partial" && m.Status != "complete" {
			return nil, errRecoveryJournal
		}
	}
	if !validRecoveryID(m.ID) || m.Source != source {
		return nil, errRecoveryIdentity
	}
	if id, err := privateImportID(m.Destination); err != nil || id != m.DestinationID {
		return nil, errors.Join(errUsageOwnerIdentity, err)
	}
	return m, nil
}

// Publish the directory and its binding together, before the first live write.
func (u *usageUpgrade) publish(ctx context.Context, m *usageImport, state recoveryState) error {
	root := upgradeDirectory(m.Source)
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
	if m.DestinationID, err = privateImportID(path); err != nil {
		return err
	}
	if err = withRecoverySnapshot(path, func(tx *sql.Tx) error {
		_, got, e := readRecoveryLayout(tx)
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
	if err = verifySnapshotIdentity(m.Source, u.original); err != nil {
		return err
	}
	if err = renameLegacyNoReplace(stage, root); err != nil {
		return err
	}
	return syncParentDirectory(root)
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

func (u *usageUpgrade) resume(ctx context.Context) (result error) {
	if u.admissionErr != nil {
		return u.admissionErr
	}
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return err
	}
	root := upgradeDirectory(source)
	fresh := absentRecoveryFile(root) == nil
	if fresh {
		if err = absentRecoveryFile(root + ".selected"); err != nil {
			return err
		}
		if err = absentRecoveryFile(root + ".lock"); err != nil {
			return err
		}
	}
	var guard *usageFileLock
	defer func() { result = errors.Join(result, guard.Close()) }()
	var store *usageStore
	var m *usageImport
	activate := func() error {
		guard, err = acquireStorageSidecar(root + ".lock")
		if err != nil {
			return err
		}
		m, err = selectedUsage(source)
		if err != nil {
			return err
		}
		if fresh && (m.ID != u.id || m.Status != "pending") {
			return errStaleActivation
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := syncParentDirectory(root); err != nil {
			return err
		}
		if err := syncParentDirectory(filepath.Join(root, "selection.json")); err != nil {
			return err
		}
		if err := rejectOfflineArtifacts(m.Destination); err != nil {
			return err
		}
		store, err = openUsageStore(m.Destination)
		if err != nil {
			return err
		}
		h := store.current.Load()
		h.upgradeGuard = guard
		guard = nil
		id, e := privateImportID(m.Destination)
		if e != nil || id != m.DestinationID || h.path != m.Destination {
			return errors.Join(errUsageOwnerIdentity, e, store.Close())
		}
		if m.Status == "pending" {
			var high int64
			if e = h.db.QueryRowContext(ctx, "SELECT next_sequence FROM store_state").Scan(&high); e != nil || high < m.Sequence {
				return errors.Join(errCriticalSQLiteState, e, store.Close())
			}
		}
		if e = u.activate(ctx, m, store); e != nil {
			return errors.Join(e, store.Close())
		}
		u.log("ready", "resumed", nil)
		return nil
	}
	if !fresh {
		if err = activate(); err != nil || m.Status != "pending" {
			return err
		}
	}
	var outcome usageImport
	err = u.withLegacy(ctx, source, func(q usageQuery, id string) error {
		if fresh {
			schema, e := q.schema()
			if e != nil {
				return e
			}
			if !schema["released_state_before_policy"] {
				return errCriticalSQLiteState
			}
			state, e := q.settings(schema)
			if e != nil {
				return e
			}
			m = &usageImport{ID: u.id, Source: source, SourceID: id, Sequence: state.Sequence, Status: "pending", Destination: filepath.Join(root, "usage.db")}
			if e = u.publish(ctx, m, state); e != nil {
				return e
			}
			if e = activate(); e != nil {
				return e
			}
		} else {
			v, e := q.singleton("SELECT next_sequence FROM store_state", 1)
			if e != nil {
				return e
			}
			if high, ok := v[0].(int64); !ok || high < m.Sequence {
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
