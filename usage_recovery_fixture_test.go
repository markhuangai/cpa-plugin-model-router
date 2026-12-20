package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// All file mutations in this suite are on isolated, disposable databases.
// The reference values below are derived from the input, not from the
// recovery implementation's expected-results digest or its row decoder.
var recoveryFixtureNow = time.Date(2026, 1, 20, 12, 3, 4, 567, time.UTC)

// Fixture binaries are absolute paths. Do not inherit environment secrets,
// deployment knobs, cloud store URLs, or GO runtime/build settings.
func recoveryFixtureChildEnvironment(t *testing.T) []string {
	t.Helper()
	return recoveryFixtureChildEnvironmentAt(t, t.TempDir())
}

// recoveryFixtureChildEnvironmentAt leaves the supplied root's lifetime to
// its caller; use the t.TempDir wrapper where no separate guard is needed.
func recoveryFixtureChildEnvironmentAt(t *testing.T, root string) []string {
	t.Helper()
	env := []string{"LC_ALL=C", "TZ=UTC"}
	for _, item := range []struct{ name, subdir string }{
		{"HOME", "home"}, {"USERPROFILE", "home"},
		{"XDG_CONFIG_HOME", "config"}, {"XDG_CACHE_HOME", "cache"},
		{"XDG_DATA_HOME", "data"}, {"XDG_STATE_HOME", "state"},
		{"TMPDIR", "tmp"}, {"TMP", "tmp"}, {"TEMP", "tmp"},
	} {
		path := filepath.Join(root, item.subdir)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		env = append(env, item.name+"="+path)
	}
	// The Windows native loader needs this OS path; os/exec also adds it
	// automatically when it is not supplied.
	if runtime.GOOS == "windows" {
		env = append(env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	return env
}

type recoveryFixtureExecer interface {
	Exec(string, ...any) (sql.Result, error)
}
type recoveryFixtureQuerier interface{ QueryRow(string, ...any) *sql.Row }

func recoveryFixtureExec(t *testing.T, db recoveryFixtureExecer, stmt string, args ...any) {
	t.Helper()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatalf("fixture SQL %q: %v", stmt, err)
	}
}
func recoveryFixtureInt(t *testing.T, db recoveryFixtureQuerier, stmt string, args ...any) int64 {
	t.Helper()
	var out int64
	if err := db.QueryRow(stmt, args...).Scan(&out); err != nil {
		t.Fatalf("fixture query %q: %v", stmt, err)
	}
	return out
}
func recoveryFixtureClose(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
func recoveryFixtureNew(t *testing.T, path string, current bool) *sql.DB {
	t.Helper()
	if current {
		db, err := createUsageDatabase(path)
		if err != nil {
			t.Fatal(err)
		}
		recoveryFixtureClose(t, db)
	}
	db, err := openSQLiteDatabase(path, "DELETE")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}
func recoveryFixtureRecord(seq int, stamp time.Time) storedUsageRecord {
	return storedUsageRecord{Sequence: uint64(seq), RequestedAt: stamp, Attribution: attributionRouted,
		RouterModel: "fixture-route", ProviderModel: "fixture/model", Provider: "fixture-provider",
		InputTokens: uint64(seq), OutputTokens: 2, TotalTokens: uint64(seq + 2), LatencyNS: uint64(seq * 5), TTFTNS: 1,
		MaskedAPIKey: fmt.Sprintf("disposable-row-%06d:", seq) + strings.Repeat("s", 96)}
}
func recoveryFixtureJSON(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func recoveryFixturePut(t *testing.T, tx *sql.Tx, r storedUsageRecord) {
	t.Helper()
	recoveryFixtureExec(t, tx, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(?,?,?)", r.Sequence, r.RequestedAt.UnixNano(), recoveryFixtureJSON(t, r))
}
func recoveryFixtureTx(t *testing.T, db *sql.DB, fn func(*sql.Tx)) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	fn(tx)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
func recoveryFixtureFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func recoveryFixtureWriteNew(t *testing.T, path string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}
func recoveryFixtureStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	// A descriptor stat snapshots the file identity now. On Windows
	// os.Stat(path) may defer that lookup until os.SameFile, after the
	// path has been replaced. Close before any recovery or move.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return fi
}
func recoveryFixtureArchives(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(path + ".recovery-*/original")
	if err != nil {
		t.Fatal(err)
	}
	return matches
}
func recoveryFixtureIntegrity(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		t.Fatal(err)
	}
	var checks []string
	for rows.Next() {
		var check string
		if err = rows.Scan(&check); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		checks = append(checks, check)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(checks, []string{"ok"}) {
		t.Fatalf("integrity_check: %v", checks)
	}
	fk, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fk.Next() {
		fk.Close()
		t.Fatal("foreign_key_check returned a violation")
	}
	if err = errors.Join(fk.Err(), fk.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteRecoveryCriticalStateRefusesPromotion(t *testing.T) {
	for _, tc := range []struct{ name, alter string }{
		{"missing-request-field", "ALTER TABLE requests DROP COLUMN payload"},
		{"missing-activity-field", "ALTER TABLE route_activity DROP COLUMN outcome"},
		{"composite-key", "ALTER TABLE requests RENAME TO old; CREATE TABLE requests(sequence INTEGER, requested_at_ns INTEGER, payload BLOB, PRIMARY KEY(sequence,requested_at_ns))"},
		{"missing-singleton", "DELETE FROM store_state"},
		{"newer-schema", "UPDATE store_state SET storage_schema_version=100"},
		{"newer-policy", "UPDATE store_state SET retention_policy_version=100"},
		{"bad-high-watermark", "UPDATE store_state SET next_sequence=1"},
		{"invalid-price", "UPDATE store_state SET prices_json='{'"},
		{"invalid-price-revision", "UPDATE store_state SET prices_json='{\"schema_version\":1,\"revision\":\"invalid\"}'"},
		{"invalid-preference-type", "UPDATE store_state SET preferences_json='{\"request_page_size\":{}}'"},
		{"bad-day", "UPDATE store_state SET last_prune_day='not-a-date'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, recoveryFixtureRecord(4, recoveryFixtureNow))
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4")
				recoveryFixtureExec(t, tx, tc.alter)
			})
			recoveryFixtureClose(t, db)
			original := sha256.Sum256(recoveryFixtureFile(t, path))
			file := recoveryFixtureStat(t, path)
			db, err := openVerifiedUsage(path, "fixture")
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("served handle for invalid critical state")
			}
			if err == nil {
				t.Fatalf("invalid state not blocked before promotion: err=%v", err)
			}
			if !os.SameFile(file, recoveryFixtureStat(t, path)) || sha256.Sum256(recoveryFixtureFile(t, path)) != original || len(recoveryFixtureArchives(t, path)) != 0 {
				t.Fatal("source identity or content changed")
			}
		})
	}
}
func TestSQLiteRecoverySnapshotRetainsCallbackAndRollbackErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"rollback", nil},
		{"callback-and-rollback", sqlite3.Error{Code: sqlite3.ErrIoErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
				// Force the helper's own checked rollback to return sql.ErrTxDone.
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				return tc.cause
			})
			if !errors.Is(err, errUsageOwnerClose) || !errors.Is(err, sql.ErrTxDone) || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("snapshot lost a failure: %v", err)
			}
		})
	}
}

func privateOfflineTestDirectory(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private-offline-copy")
	if err := createRecoveryDirectory(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSQLiteLifecycleErrorPreservesTypedCauseWithoutPrivatePath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "DO-NOT-LOG-private-configured-path")
	recoveryFixtureWriteNew(t, file, []byte("synthetic non-directory fixture"))
	_, _, err := newModelRouterPlugin([]byte("data_path: "+filepath.ToSlash(filepath.Join(file, "nested.sqlite"))+"\nroutes: []\n"), nil)
	if err == nil {
		t.Fatal("invalid configured data path accepted")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || strings.Contains(err.Error(), filepath.Base(file)) || strings.Contains(err.Error(), dir) ||
		!strings.Contains(err.Error(), "operation_id=") || !strings.Contains(err.Error(), "next_action=") {
		t.Fatalf("unsafe lifecycle message or lost typed cause: %v", err)
	}
}

func TestSQLiteOnlyUnambiguousNotDatabaseAllowsTypeFallback(t *testing.T) {
	notDB := sqlite3.Error{Code: sqlite3.ErrNotADB}
	wrapped := fmt.Errorf("SQLite source: %w", notDB)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"single", notDB, true},
		{"pointer", &notDB, true},
		{"wrapped", &reportedStorageOpen{err: wrapped}, true},
		{"all-notadb", errors.Join(wrapped, &notDB), true},
		{"unknown", nil, false},
		{"unrelated", os.ErrPermission, false},
		{"mixed-close", &reportedStorageOpen{err: errors.Join(wrapped, errUsageOwnerClose)}, false},
		{"mixed-io", errors.Join(sqlite3.Error{Code: sqlite3.ErrIoErr}, wrapped), false},
		{"nested-unknown", errors.Join(notDB, errors.Join(wrapped, os.ErrPermission)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqliteNotDatabase(tc.err); got != tc.want {
				t.Fatalf("eligible for legacy type fallback=%v, want %v", got, tc.want)
			}
		})
	}
}

const recoveryFixtureRouteDuration = 750 * time.Millisecond

func recoveryFixtureOperationID(sequence int) string {
	return fmt.Sprintf("fixture-op-%06d", sequence)
}

func recoveryFixtureOperation(t *testing.T, tx *sql.Tx, record storedUsageRecord) {
	t.Helper()
	id := recoveryFixtureOperationID(int(record.Sequence))
	start := record.RequestedAt
	finish := start.Add(recoveryFixtureRouteDuration)
	recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream,outcome) VALUES(?,'fixture-owner',?,?,?,0,'success')", id, start.UnixNano(), finish.UnixNano(), record.RouterModel)
	recoveryFixtureExec(t, tx, "INSERT INTO route_activity_usage(operation_id,attempt,sequence) VALUES(?,1,?)", id, record.Sequence)
	for i, event := range []activityEvent{{Time: start, Event: "started"}, {Time: finish, Event: "finished"}} {
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events(operation_id,ordinal,payload) VALUES(?,?,?)", id, i+1, recoveryFixtureJSON(t, event))
	}
}

type recoveryFixtureIdentity struct {
	info os.FileInfo
	data []byte
}

func snapshotRecoveryFiles(t *testing.T, dir string) map[string]recoveryFixtureIdentity {
	t.Helper()
	out := make(map[string]recoveryFixtureIdentity)
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out[path] = recoveryFixtureIdentity{recoveryFixtureStat(t, path), recoveryFixtureFile(t, path)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func assertRecoveryFilesUnchanged(t *testing.T, before, after map[string]recoveryFixtureIdentity) {
	t.Helper()
	if len(after) != len(before) {
		t.Fatalf("closed recovery set changed size: had %d files, now %d", len(before), len(after))
	}
	for path, want := range before {
		got, ok := after[path]
		if !ok || !os.SameFile(want.info, got.info) || !bytes.Equal(want.data, got.data) {
			t.Fatalf("recovery changed closed fixture file %s", filepath.Base(path))
		}
	}
}

func TestSQLiteRecoveryStrandedSidecarIsNotNewStore(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal", offlineRecoverySuffix, ".recovery-v1.json", ".recovery-ABCDEFGHIJKLMNOPQRST"} {
		t.Run(suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			b := []byte("unclaimed disposable sibling")
			recoveryFixtureWriteNew(t, path+suffix, b)
			db, err := openUsageStore(path)
			if db != nil {
				db.Close()
				t.Fatal("created database against unknown sibling")
			}
			if err == nil {
				t.Fatal("accepted unclaimed SQLite sibling")
			}
			if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("primary unexpectedly exists: %v", err)
			}
			if !bytes.Equal(recoveryFixtureFile(t, path+suffix), b) {
				t.Fatal("modified unknown sibling")
			}
		})
	}
}
func TestSQLiteVerifiedOpenDoesNotRetireSharedLiveDelayedOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	store := openTestUsageStore(t, path)
	now := time.Now().UTC()
	activity, err := store.beginActivity("active-local", "safe route", false, now)
	if err != nil {
		t.Fatal(err)
	}
	defer activity.finish("fixture-complete", now)
	recoveryFixtureExec(t, store.db, "UPDATE route_activity_owners SET heartbeat_ns=? WHERE id=?", now.Add(-time.Hour).UnixNano(), activity.owner.id)
	other := openTestUsageStore(t, path)
	page, err := other.listActivity(true, 0, 5, now.Add(activityLease+time.Second))
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != "active-local" {
		t.Fatalf("shared healthy generation lost its genuinely admitted delayed owner: %#v, %v", page, err)
	}
}

func TestSQLiteNewStoreRetryAfterSchemaFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	original := activitySchema
	activitySchema = append(activitySchema, "CREATE TABLE invalid(")
	db, err := createUsageDatabase(path)
	activitySchema = original
	if db != nil || err == nil || absentRecoveryFile(path) != nil {
		t.Fatalf("failed initialization left a primary: %v", err)
	}
	recoveryFixtureIntegrity(t, openTestUsageStore(t, path).db)
}

func TestSQLiteCurrentStoreAllowsExtraSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	db := recoveryFixtureNew(t, path, true)
	recoveryFixtureExec(t, db, `CREATE TABLE notes(id INTEGER PRIMARY KEY);
		ALTER TABLE requests ADD COLUMN note TEXT;
		DROP INDEX route_activity_usage_sequence;
		CREATE INDEX by_sequence ON route_activity_usage(sequence DESC);
		ALTER TABLE route_activity_owners ADD COLUMN note TEXT;
		ALTER TABLE route_activity_events ADD COLUMN note TEXT;
		ALTER TABLE route_activity_usage RENAME TO old_links;
		CREATE TABLE route_activity_usage(operation_id TEXT, sequence INTEGER, attempt INTEGER, PRIMARY KEY(operation_id,sequence))`)
	recoveryFixtureClose(t, db)
	store := openTestUsageStore(t, path)
	if err := store.Record(recoveryFixtureRecord(0, time.Now())); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a, err := store.beginActivity("custom", "route", false, now)
	if err != nil {
		t.Fatal(err)
	}
	defer a.finish("success", now)
	if err := a.append(activityEvent{Event: "result", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.recordUsage(recoveryFixtureRecord(0, now), a.id, 1, a); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=2 AND attempt=1 AND operation_id=?", a.id) != 1 {
		t.Fatal("wrong activity link")
	}
}

func TestSQLiteIgnoredDeletePreservesSettings(t *testing.T) {
	db := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db")).db
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(1, recoveryFixtureNow.Add(-31*24*time.Hour)))
		recoveryFixtureExec(t, tx, `CREATE TRIGGER ignore_request BEFORE DELETE ON requests
			BEGIN DELETE FROM store_state; SELECT RAISE(IGNORE); END`)
	})
	err := pruneUsageRetention(t.Context(), db, recoveryFixtureNow, "fixture")
	if !errors.Is(err, errCriticalSQLiteState) || recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state") != 1 {
		t.Fatalf("zero-count deletion lost settings: %v", err)
	}
}

func TestSQLiteHistoryDeletionPreservesSettings(t *testing.T) {
	store := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db"))
	db := store.db
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(4, recoveryFixtureNow.Add(-31*24*time.Hour)))
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4,prices_json=?", releasedUsageFixturePrices)
		recoveryFixtureExec(t, tx, `ALTER TABLE store_state RENAME TO old_store_state;
CREATE TABLE store_state (
 id INTEGER PRIMARY KEY CHECK (id=1), storage_schema_version INTEGER NOT NULL,
 next_sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE,
 last_prune_day TEXT, prices_json BLOB, preferences_json BLOB, retention_policy_version INTEGER NOT NULL
);
INSERT INTO store_state SELECT * FROM old_store_state;
DROP TABLE old_store_state;`)
	})
	if err := pruneUsageRetention(t.Context(), db, recoveryFixtureNow, "fixture"); !errors.Is(err, errCriticalSQLiteState) {
		t.Fatalf("prune did not reject cascading settings loss: %v", err)
	}
	if err := store.ResetUsage(); !errors.Is(err, errCriticalSQLiteState) {
		t.Fatalf("reset did not reject cascading settings loss: %v", err)
	}
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state WHERE prices_json IS ? AND next_sequence=4", releasedUsageFixturePrices) != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=4") != 1 {
		t.Fatal("history deletion was not rolled back")
	}
}

func TestSQLiteRecoveryLegacyMigrationRejectsUnownedSidecars(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		interrupted  bool
	}{
		{"fresh-wal", "-wal", false}, {"fresh-shm", "-shm", false}, {"interrupted-wal", "-wal", true}, {"interrupted-shm", "-shm", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			writeLegacyUsageDatabase(t, path)
			if tc.interrupted {
				temporary, backup, markerPath := path+".sqlite-v1.migrating", path+".bbolt-v1.bak", path+".migration-v1.json"
				marker := legacyMigrationMarker{Version: 1, Phase: "copying"}
				if err := setMigrationSourceFingerprint(path, &marker); err != nil {
					t.Fatal(err)
				}
				stats, err := importLegacyBbolt(path, temporary)
				if err != nil {
					t.Fatal(err)
				}
				marker.applyStats(stats)
				marker.Phase = "ready"
				if err = writeMigrationMarker(markerPath, marker); err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(path, backup); err != nil {
					t.Fatal(err)
				}
			}
			recoveryFixtureWriteNew(t, path+tc.suffix, []byte("disposable sidecar not owned by the bbolt migration"))
			saved := snapshotRecoveryFiles(t, root)
			err := migrateLegacyBbolt(path)
			if err == nil {
				t.Fatal("installed beside an unrelated sidecar")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("not blocked before any rename: %v", err)
			}
			assertRecoveryFilesUnchanged(t, saved, snapshotRecoveryFiles(t, root))
		})
	}
}
