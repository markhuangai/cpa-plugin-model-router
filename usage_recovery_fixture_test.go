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
	if err := updateMinuteAggregateSQLite(tx, r); err != nil {
		t.Fatal(err)
	}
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
			db, err := openUsageStore(path, 30)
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
	store, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	activity, err := store.beginActivity("active-local", "safe route", false, now)
	if err != nil {
		t.Fatal(err)
	}
	defer activity.finish("fixture-complete", now)
	recoveryFixtureExec(t, store.db, "UPDATE route_activity_owners SET heartbeat_ns=? WHERE id=?", now.Add(-time.Hour).UnixNano(), activity.owner.id)
	other, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	page, err := other.listActivity(true, 0, 5, now.Add(activityLease+time.Second))
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != "active-local" {
		t.Fatalf("shared healthy generation lost its genuinely admitted delayed owner: %#v, %v", page, err)
	}
}
func TestSQLiteRecoveryRefusesUnknownIndexSemantics(t *testing.T) {
	for _, tc := range []struct{ name, index, definition string }{
		{"wrong-table", "route_activity_usage_sequence", "CREATE INDEX route_activity_usage_sequence ON requests(sequence)"},
		{"unexpected-partial", "route_activity_usage_sequence", "CREATE INDEX route_activity_usage_sequence ON route_activity_usage(sequence) WHERE sequence>0"},
		{"unique", "route_activity_usage_sequence", "CREATE UNIQUE INDEX route_activity_usage_sequence ON route_activity_usage(sequence)"},
		{"order", "route_activity_usage_sequence", "CREATE INDEX route_activity_usage_sequence ON route_activity_usage(sequence DESC)"},
		{"collation", "route_activity_usage_sequence", "CREATE INDEX route_activity_usage_sequence ON route_activity_usage(sequence COLLATE NOCASE)"},
		{"wrong-live-predicate", "route_activity_live", "CREATE INDEX route_activity_live ON route_activity(owner_id) WHERE finish_ns IS NOT NULL"},
		{"extra-unique", "", "CREATE UNIQUE INDEX extra_request_constraint ON requests(requested_at_ns)"},
		{"extra-partial", "", "CREATE INDEX extra_request_filter ON requests(requested_at_ns) WHERE sequence>0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			r := recoveryFixtureRecord(4, recoveryFixtureNow)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4")
			})
			if tc.index != "" {
				recoveryFixtureExec(t, db, "DROP INDEX "+tc.index)
			}
			recoveryFixtureExec(t, db, tc.definition)
			recoveryFixtureIntegrity(t, db) // an unsupported definition can be structurally healthy
			recoveryFixtureClose(t, db)
			saved := snapshotRecoveryFiles(t, filepath.Dir(path))
			db, err := openVerifiedUsage(path, "fixture")
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("opened a store with unsupported index semantics")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("unsupported readable index did not block before staging: %v", err)
			}
			assertRecoveryFilesUnchanged(t, saved, snapshotRecoveryFiles(t, filepath.Dir(path)))

		})
	}
}

func TestSQLiteRecoveryRejectsUnexpectedSatisfiedStateCascade(t *testing.T) {
	for _, policy := range []int{0, recoveryPolicyVersion} {
		name := "current"
		if policy == 0 {
			name = "first-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				r := recoveryFixtureRecord(4, recoveryFixtureNow.Add(-31*24*time.Hour))
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4,retention_policy_version=?,prices_json=?", policy,
					releasedUsageFixturePrices)
				recoveryFixtureExec(t, tx, `ALTER TABLE store_state RENAME TO old_store_state;
CREATE TABLE store_state (
 id INTEGER PRIMARY KEY CHECK (id=1), storage_schema_version INTEGER NOT NULL,
 next_sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE,
 last_prune_day TEXT, prices_json BLOB, preferences_json BLOB, retention_policy_version INTEGER NOT NULL
);
INSERT INTO store_state SELECT * FROM old_store_state;
DROP TABLE old_store_state;`)
			})
			recoveryFixtureIntegrity(t, db) // the dangerous reference is currently satisfied
			recoveryFixtureClose(t, db)
			saved := snapshotRecoveryFiles(t, root)
			db, err := openVerifiedUsage(path, "fixture")
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("opened a store whose next prune can delete the price book")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("foreign key did not block before staging/pruning: %v", err)
			}
			assertRecoveryFilesUnchanged(t, saved, snapshotRecoveryFiles(t, root))
		})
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
func TestSQLiteRecoveryRefusesUnsupportedTableConstraints(t *testing.T) {
	for _, fixture := range []struct{ name, requests string }{
		{"extra-check", "sequence INTEGER PRIMARY KEY, requested_at_ns INTEGER NOT NULL, payload BLOB NOT NULL, CHECK(sequence<10)"},
		{"extra-column-check", "sequence INTEGER PRIMARY KEY CHECK(sequence<10), requested_at_ns INTEGER NOT NULL, payload BLOB NOT NULL"},
		{"unexpected-default", "sequence INTEGER PRIMARY KEY, requested_at_ns INTEGER NOT NULL DEFAULT 10, payload BLOB NOT NULL"},
		{"unexpected-nullability", "sequence INTEGER PRIMARY KEY, requested_at_ns INTEGER NOT NULL, payload BLOB"},
		{"column-order", "requested_at_ns INTEGER NOT NULL, sequence INTEGER PRIMARY KEY, payload BLOB NOT NULL"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			db, err := sql.Open("sqlite3", sqliteDSN(path, "DELETE"))
			if err != nil {
				t.Fatal(err)
			}
			recoveryFixtureExec(t, db, "CREATE TABLE store_state("+releasedStateColumns+")")
			recoveryFixtureExec(t, db, "CREATE TABLE requests("+fixture.requests+")")
			r := recoveryFixtureRecord(4, recoveryFixtureNow)
			recoveryFixtureExec(t, db, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(?,?,?)", r.Sequence, r.RequestedAt.UnixNano(), recoveryFixtureJSON(t, r))
			recoveryFixtureExec(t, db, "INSERT INTO store_state(id,storage_schema_version,next_sequence) VALUES(1,1,4)")
			recoveryFixtureIntegrity(t, db) // all current rows satisfy the unsupported definition
			recoveryFixtureClose(t, db)
			before := snapshotRecoveryFiles(t, root)
			db, err = openVerifiedUsage(path, "fixture")
			if err == nil {
				t.Fatal("accepted unsupported table semantics")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("unknown schema did not block before upgrade: %v", err)
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, root))
		})
	}
}
