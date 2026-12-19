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
		db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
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
func recoveryFixtureVerified(t *testing.T, path string, at time.Time) *sql.DB {
	t.Helper()
	db, err := openVerifiedUsageDatabase(path, at, nil)
	if err != nil {
		t.Fatalf("verified open: %v", err)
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
func recoveryFixtureOnlyArchive(t *testing.T, path string, main []byte) string {
	t.Helper()
	found := recoveryFixtureArchives(t, path)
	if len(found) != 1 {
		t.Fatalf("want one retained original, got %d", len(found))
	}
	if sha256.Sum256(recoveryFixtureFile(t, found[0])) != sha256.Sum256(main) {
		t.Fatal("archived original main differs")
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{found[0], filepath.Dir(found[0])} {
			if m := recoveryFixtureStat(t, p).Mode().Perm(); m&0077 != 0 {
				t.Fatalf("recovery original open to other users: %o", m)
			}
		}
	}
	return found[0]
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

// Compare the complete surviving decoded records, SQL keys, independent token
// and latency sums per minute, and also the number of minutes (no stale bins).
func recoveryFixtureParity(t *testing.T, db *sql.DB, want map[int]storedUsageRecord) {
	t.Helper()
	rows, err := db.Query("SELECT sequence,requested_at_ns,payload FROM requests ORDER BY sequence")
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]storedUsageRecord{}
	for rows.Next() {
		var id int
		var ns int64
		var payload []byte
		var r storedUsageRecord
		if err = rows.Scan(&id, &ns, &payload); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err = json.Unmarshal(payload, &r); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if r.Sequence != uint64(id) || r.RequestedAt.UnixNano() != ns {
			rows.Close()
			t.Fatal("stored SQL keys differ from JSON")
		}
		got[id] = r
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d requests; want %d", len(got), len(want))
	}
	type sum struct{ requests, input, output, total, latency, ttft uint64 }
	minutes := map[int64]sum{}
	for id, r := range want {
		if actual, ok := got[id]; !ok || !reflect.DeepEqual(actual, r) {
			t.Fatalf("sequence %d missing or content differs", id)
		}
		m := r.RequestedAt.UTC().Truncate(time.Minute).UnixNano()
		s := minutes[m]
		s.requests++
		s.input += r.InputTokens
		s.output += r.OutputTokens
		s.total += r.TotalTokens
		s.latency += r.LatencyNS
		s.ttft += r.TTFTNS
		minutes[m] = s
	}
	rows, err = db.Query("SELECT minute_ns,payload FROM minute_aggregates")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ns int64
		var b []byte
		var ag minuteAggregate
		if err = rows.Scan(&ns, &b); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err = json.Unmarshal(b, &ag); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		expected, ok := minutes[ns]
		if !ok || ag.Minute.UnixNano() != ns || ag.Attribution != attributionRouted || ag.RouterModel != "fixture-route" || ag.Provider != "fixture-provider" || ag.ProviderModel != "fixture/model" || ag.Result != "success" || expected != (sum{ag.Requests, ag.InputTokens, ag.OutputTokens, ag.TotalTokens, ag.LatencyTotal, ag.TTFTTotal}) {
			rows.Close()
			t.Fatalf("incorrect rebuilt aggregate for %d", ns)
		}
		delete(minutes, ns)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if len(minutes) > 0 {
		t.Fatal("one or more rebuilt minutes missing")
	}
}
func recoveryFixtureNoSecondCopy(t *testing.T, path string, at time.Time) {
	t.Helper()
	initial := recoveryFixtureStat(t, path)
	copies := 0
	db, err := openVerifiedUsageDatabase(path, at, func(p string) error {
		if p == "copying" {
			copies++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureClose(t, db)
	if copies != 0 || !os.SameFile(initial, recoveryFixtureStat(t, path)) {
		t.Fatal("healthy genuine reopen compacted/replaced database again")
	}
}
func TestSQLiteRecoveryLogicalDamageAndCriticalParity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	cutoff := recoveryFixtureNow.Add(-30 * 24 * time.Hour)
	base := map[int]storedUsageRecord{
		1: recoveryFixtureRecord(1, cutoff.Add(-time.Nanosecond)),
		3: recoveryFixtureRecord(3, cutoff),
		6: recoveryFixtureRecord(6, cutoff.Add(time.Second)),
		8: recoveryFixtureRecord(8, recoveryFixtureNow.Add(-time.Minute)),
		9: recoveryFixtureRecord(9, recoveryFixtureNow.Add(-time.Minute)),
	}
	book := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: 17, Prices: map[string]modelPrice{"fixture/model": {tokenRates: tokenRates{Input: 1.25}, Source: priceSourceManual}}, SyncSettings: defaultPriceSyncSettings()}
	pref := storedDashboardPreferences{dashboardPreferences: defaultDashboardPreferences(), GroupingVersion: currentGroupingVersion}
	prices, err := json.MarshalIndent(book, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	preferences, err := json.MarshalIndent(pref, "", "   ")
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, "PRAGMA foreign_keys=OFF")
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for _, id := range []int{1, 3, 6, 8, 9} {
			recoveryFixturePut(t, tx, base[id])
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=99,last_prune_day='2026-01-15',prices_json=?,preferences_json=?", prices, string(preferences))
		// Missing legacy timestamp is repairable; explicit disagreement and a
		// well-formed JSON string in place of the record are not.
		var legacy map[string]json.RawMessage
		if err := json.Unmarshal(recoveryFixtureJSON(t, base[6]), &legacy); err != nil {
			t.Fatal(err)
		}
		delete(legacy, "requested_at")
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=6", recoveryFixtureJSON(t, legacy))
		mismatch := base[8]
		mismatch.RequestedAt = mismatch.RequestedAt.Add(time.Nanosecond)
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=8", recoveryFixtureJSON(t, mismatch))
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=9", []byte("\"not a record\""))
		recoveryFixtureExec(t, tx, "UPDATE minute_aggregates SET payload=?", []byte("[]"))
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES('dead-owner',?)", cutoff.Add(-time.Hour).UnixNano())
		for _, op := range []struct {
			id string
			ts time.Time
		}{{"keep", cutoff}, {"expired", cutoff.Add(-time.Nanosecond)}} {
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream,outcome) VALUES(?,'dead-owner',?,?,'fixture-route',0,'ok')", op.id, op.ts.UnixNano(), op.ts.Add(time.Second).UnixNano())
		}
		event := recoveryFixtureJSON(t, activityEvent{Time: cutoff, Event: "finished"})
		for _, id := range []string{"keep", "expired", "missing-parent"} {
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events VALUES(?,1,?)", id, event)
		}
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events VALUES('keep',2,?)", []byte("{\"time\":false,\"event\":\"finished\"}"))
		for _, link := range []struct {
			id  string
			seq int
		}{{"keep", 3}, {"keep", 1}, {"keep", 9}, {"missing-parent", 6}} {
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity_usage VALUES(?,1,?)", link.id, link.seq)
		}
	})
	recoveryFixtureClose(t, db)
	original := recoveryFixtureFile(t, path)
	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureParity(t, db, map[int]storedUsageRecord{3: base[3], 6: base[6]})
	var seq, policy int
	var day, pt, ut string
	var rawP, rawU []byte
	if err = db.QueryRow("SELECT next_sequence,retention_policy_version,last_prune_day,typeof(prices_json),typeof(preferences_json),prices_json,preferences_json FROM store_state").Scan(&seq, &policy, &day, &pt, &ut, &rawP, &rawU); err != nil {
		t.Fatal(err)
	}
	if seq != 99 || policy <= 0 || day != "2026-01-15" || pt != "blob" || ut != "text" || !bytes.Equal(prices, rawP) || !bytes.Equal(preferences, rawU) {
		t.Fatal("critical state or raw settings were altered")
	}
	var restoredBook modelPriceBook
	if err = json.Unmarshal(rawP, &restoredBook); err != nil || restoredBook.Revision != 17 || restoredBook.Prices["fixture/model"].Input != 1.25 {
		t.Fatal("decoded price revision/value differs")
	}
	// No inferred parents; children must belong to a retained operation and request.
	for _, q := range []string{"SELECT COUNT(*) FROM route_activity", "SELECT COUNT(*) FROM route_activity_events", "SELECT COUNT(*) FROM route_activity_usage", "SELECT COUNT(*) FROM route_activity WHERE id='keep'", "SELECT COUNT(*) FROM route_activity_events WHERE operation_id='keep' AND ordinal=1", "SELECT COUNT(*) FROM route_activity_usage WHERE operation_id='keep' AND attempt=1 AND sequence=3"} {
		if recoveryFixtureInt(t, db, q) != 1 {
			t.Fatalf("incorrect retained relationship: %s", q)
		}
	}
	if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity_owners") != 0 {
		t.Fatal("dead lease resurrected")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	recoveryFixtureOnlyArchive(t, path, original)
	recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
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
			var phase string
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, func(p string) error {
				if p == "moved-main" || p == "installed" || p == "verified" {
					phase = p
				}
				return nil
			})
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("served handle for invalid critical state")
			}
			if err == nil || phase != "" {
				t.Fatalf("invalid state not blocked before promotion: err=%v phase=%s", err, phase)
			}
			if !os.SameFile(file, recoveryFixtureStat(t, path)) || sha256.Sum256(recoveryFixtureFile(t, path)) != original || len(recoveryFixtureArchives(t, path)) != 0 {
				t.Fatal("source identity or content changed")
			}
		})
	}
}
func TestSQLiteRecoveryLegacyMissingDerivedTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	r := recoveryFixtureRecord(3, recoveryFixtureNow)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, r)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=12")
		for _, table := range []string{"route_activity_events", "route_activity_usage", "route_activity", "route_activity_owners", "minute_aggregates"} {
			recoveryFixtureExec(t, tx, "DROP TABLE "+table)
		}
		recoveryFixtureExec(t, tx, "ALTER TABLE store_state DROP COLUMN retention_policy_version")
	})
	recoveryFixtureClose(t, db)
	original := recoveryFixtureFile(t, path)
	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureParity(t, db, map[int]storedUsageRecord{3: r})
	var pt, ut string
	if err := db.QueryRow("SELECT typeof(prices_json),typeof(preferences_json) FROM store_state").Scan(&pt, &ut); err != nil {
		t.Fatal(err)
	}
	if pt != "null" || ut != "null" || recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != 12 {
		t.Fatal("unset values or high-water mark lost in legacy upgrade")
	}
	for _, table := range []string{"route_activity", "route_activity_usage", "route_activity_events", "route_activity_owners"} {
		if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM "+table) != 0 {
			t.Fatalf("invented %s history", table)
		}
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	archive := recoveryFixtureOnlyArchive(t, path, original)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
	if err != nil || receipt == nil || !receipt.Damaged || !receipt.Loss.Unknown["minute_aggregates"] {
		t.Fatal("a synthetic source unlike the complete released pre-activity layout lost its archive/evidence", err)
	}
	recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
}
func TestSQLiteRecoveryTypedDestinationFailureIsNotHistoryLoss(t *testing.T) {
	for _, code := range []sqlite3.ErrNo{sqlite3.ErrBusy, sqlite3.ErrIoErr, sqlite3.ErrReadonly} {
		t.Run(code.Error(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, false)
			r := recoveryFixtureRecord(12, recoveryFixtureNow)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=14")
			})
			recoveryFixtureClose(t, db)
			original := recoveryFixtureFile(t, path)
			wantFiles := [3]recoveryFile{{Present: true, Size: int64(len(original)), SHA256: fmt.Sprintf("%x", sha256.Sum256(original))}}
			file := recoveryFixtureStat(t, path)
			called := false
			moved := false
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, func(p string) error {
				if p == "stage-write" {
					called = true
					return fmt.Errorf("synthetic stage failure: %w", sqlite3.Error{Code: code})
				}
				if p == "moved-main" || p == "installed" {
					moved = true
				}
				return nil
			})
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("returned partially rebuilt database")
			}
			var typed sqlite3.Error
			if !called || moved || !errors.As(err, &typed) || typed.Code != code {
				t.Fatalf("typed failure became discard/success: hook=%t promotion=%t err=%v", called, moved, err)
			}
			if !os.SameFile(file, recoveryFixtureStat(t, path)) || !bytes.Equal(recoveryFixtureFile(t, path), original) {
				t.Fatal("operational failure replaced/rewrote original")
			}
			db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
			recoveryFixtureParity(t, db, map[int]storedUsageRecord{12: r})
			recoveryFixtureClose(t, db)
			// A fresh invocation lacks the identity proof required to delete
			// the interrupted original. Retention is not a damage claim.
			archive := recoveryFixtureOnlyArchive(t, path, original)
			if !os.SameFile(file, recoveryFixtureStat(t, archive)) || !bytes.Equal(recoveryFixtureFile(t, archive), original) {
				t.Fatal("resume did not archive the same unchanged source")
			}
			receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
			if err != nil || receipt == nil || receipt.Phase != "verified" || receipt.Damaged || receipt.Loss.hasDamage() ||
				len(receipt.MissingOriginals) != 0 || receipt.Original != wantFiles || recoveryPrivateDir(path, receipt.ID) != filepath.Dir(archive) {
				t.Fatalf("resume did not record the exact undamaged original: %v", err)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Lstat(archive + suffix); !os.IsNotExist(err) {
					t.Fatalf("unexpected archived companion %s: %v", suffix, err)
				}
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

func TestSQLiteRecoveryScansPastDamagedPages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     []int
		index    bool
		manual   bool
		badState bool
	}{
		{name: "index-only", index: true},
		{name: "middle-history-leaf", rows: []int{128}},
		{name: "two-separated-leaves", rows: []int{64, 192}},
		{name: "closed-wal-manual-index", index: true, manual: true},
		{name: "closed-wal-manual-leaf", rows: []int{128}, manual: true},
		{name: "closed-wal-manual-refuse-critical-state", index: true, manual: true, badState: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			now := recoveryFixtureNow
			book := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: 17,
				Prices: map[string]modelPrice{"fixture/model": {tokenRates: tokenRates{Input: 1.25}, Source: priceSourceManual}}, SyncSettings: defaultPriceSyncSettings()}
			pref := storedDashboardPreferences{dashboardPreferences: defaultDashboardPreferences(), GroupingVersion: currentGroupingVersion}
			pref.RequestPageSize = 23
			priceJSON, preferenceJSON := recoveryFixtureJSON(t, book), recoveryFixtureJSON(t, pref)
			if tc.manual {
				now = time.Now().UTC()
				var mode string
				if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
					t.Fatalf("fixture WAL setup: %q %v", mode, err)
				}
				recoveryFixtureExec(t, db, "PRAGMA wal_autocheckpoint=0")
			}
			recoveryFixtureExec(t, db, "PRAGMA secure_delete=ON")
			const n = 256
			records := make(map[int]storedUsageRecord, n)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				for i := 1; i <= n; i++ {
					r := recoveryFixtureRecord(i, now.Add(-time.Duration(i)*time.Second))
					records[i] = r
					recoveryFixturePut(t, tx, r)
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=?,prices_json=?,preferences_json=?", n+73, priceJSON, string(preferenceJSON))
				if tc.badState {
					recoveryFixtureExec(t, tx, "UPDATE store_state SET prices_json='{'")
				}
				// An entirely independent history table must still be copied.
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream,outcome) VALUES('fixture-op','gone',?,?,'fixture-route',0,'ok')", now.Add(-time.Hour).UnixNano(), now.UnixNano())
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events VALUES('fixture-op',1,?)", recoveryFixtureJSON(t, activityEvent{Time: now, Event: "finished"}))
			})
			recoveryFixtureExec(t, db, "VACUUM") // remove stale cell copies before locating test-only markers
			size := int(recoveryFixtureInt(t, db, "PRAGMA page_size"))
			root := int(recoveryFixtureInt(t, db, "SELECT rootpage FROM sqlite_master WHERE type='index' AND name='requests_requested_at_sequence'"))
			if tc.manual {
				if wal, err := os.Stat(path + "-wal"); err != nil || wal.Size() <= 32 {
					t.Fatal("manual fixture has no real committed WAL before checkpoint", err)
				}
				checkpointFixtureForOfflineCopy(t, db)
			}
			recoveryFixtureClose(t, db)
			if tc.manual {
				if err := requireBareRecoveryMain(path); err != nil {
					t.Fatal("synthetic source did not fully close before introducing history damage", err)
				}
			}
			source := recoveryFixtureFile(t, path)
			if size < 512 || len(source)%size != 0 || root < 2 || root*size > len(source) {
				t.Fatal("unexpected geometry of disposable DB")
			}
			// Ask SQLite for the index root; find data leaves via unique
			// fixture text. No SQLite page-format parser in tests or recovery.
			pages := map[int]int{}
			for i := 1; i <= n; i++ {
				tag := []byte(fmt.Sprintf("disposable-row-%06d:", i))
				off := bytes.Index(source, tag)
				if off < size || bytes.Index(source[off+len(tag):], tag) >= 0 {
					t.Fatalf("fixture row %d did not have a unique location", i)
				}
				pages[i] = off / size
			}
			damaged := map[int]bool{}
			if tc.index {
				damaged[root-1] = true
			} else {
				for _, id := range tc.rows {
					damaged[pages[id]] = true
				}
			}
			if damaged[pages[1]] || damaged[pages[n]] || (!tc.index && len(damaged) != len(tc.rows)) {
				t.Fatal("fixture did not isolate requested interior damage")
			}
			if len(tc.rows) > 1 && (damaged[pages[128]] || pages[128] == pages[1] || pages[128] == pages[n]) {
				t.Fatal("fixture lacks good middle island")
			}
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			for p := range damaged {
				if _, err = f.WriteAt(make([]byte, size), int64(p*size)); err != nil {
					_ = f.Close()
					t.Fatal(err)
				}
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			original := recoveryFixtureFile(t, path)
			want := map[int]storedUsageRecord{}
			for i, r := range records {
				if !damaged[pages[i]] {
					want[i] = r
				}
			}
			if tc.index && len(want) != n || !tc.index && len(want) == n {
				t.Fatal("fixture damage hit the wrong data")
			}
			var store *usageStore
			if tc.manual {
				path = rollbackCopyFromCheckpointedWALFixture(t, path)
				original = recoveryFixtureFile(t, path)
				// Converting journal mode is not the repair. The supported
				// workflow must reach the real recovery open with an input
				// that still fails integrity, not invent a healthy fixture.
				if err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
					damaged, err := recoveryChecks(tx)
					if err != nil {
						return err
					}
					if !damaged {
						return errors.New("converted fixture unexpectedly passed integrity")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				prepareOfflineRecoveryFixture(t, path)
				beforeConversionOpen := snapshotRecoveryFiles(t, filepath.Dir(path))
				store, err = openUsageStore(path, 30)
				if tc.badState {
					if store != nil {
						_ = store.Close()
						t.Fatal("returned a store with unreadable critical settings after conversion")
					}
					if !errors.Is(err, errCriticalSQLiteState) {
						t.Fatalf("wrong refusal for corrupted critical settings after conversion: %v", err)
					}
					after := snapshotRecoveryFiles(t, filepath.Dir(path))
					delete(after, path+usageLockSuffix)
					delete(after, path+usageOpenGateSuffix)
					assertRecoveryFilesUnchanged(t, beforeConversionOpen, after)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				db = store.db
			} else {
				db = recoveryFixtureVerified(t, path, now)
			}
			recoveryFixtureParity(t, db, want)
			var prices, preferences []byte
			if err = db.QueryRow("SELECT prices_json,preferences_json FROM store_state").Scan(&prices, &preferences); err != nil ||
				!bytes.Equal(prices, priceJSON) || !bytes.Equal(preferences, preferenceJSON) {
				t.Fatalf("raw settings or price revision changed: %v", err)
			}
			if recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != n+73 || recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity_events WHERE operation_id='fixture-op' AND ordinal=1") != 1 {
				t.Fatal("failed to continue independent state/table after damage")
			}
			// Force a traversal of the rebuilt index, not just its schema entry.
			if got := recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM requests INDEXED BY requests_requested_at_sequence WHERE requested_at_ns>=1"); got != int64(len(want)) {
				t.Fatal("rebuilt time index does not cover retained rows")
			}
			recoveryFixtureIntegrity(t, db)
			if store != nil {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				recoveryFixtureClose(t, db)
			}
			originalPath := recoveryFixtureOnlyArchive(t, path, original)
			var manifest struct {
				Loss struct {
					Unknown map[string]bool
					Invalid map[string]uint64
				}
			}
			if err := json.Unmarshal(recoveryFixtureFile(t, filepath.Join(filepath.Dir(originalPath), "verified.json")), &manifest); err != nil {
				t.Fatal(err)
			}
			if manifest.Loss.Unknown["requests"] == tc.index || manifest.Loss.Invalid["requests"] != 0 {
				t.Fatal("unreadable range must be reported as unknown, never an invented count (index-only damage loses no rows)")
			}
			recoveryFixtureNoSecondCopy(t, path, now)
		})
	}
}

func TestSQLiteRecoveryPreservesAllLegitimateUnsetSettings(t *testing.T) {
	for _, tc := range []struct{ name, price, pref, pt, ut string }{
		{"null-null", "NULL", "NULL", "null", "null"},
		{"empty-blob-text", "X''", "''", "blob", "text"},
		{"empty-text-blob", "''", "X''", "text", "blob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, false)
			recoveryFixtureExec(t, db, "UPDATE store_state SET prices_json="+tc.price+",preferences_json="+tc.pref)
			// Assert that the existing public readers accept this exact storage
			// encoding before comparing it with the recovered representation.
			before := &usageStore{db: db}
			book, err := before.QueryPriceBook()
			if err != nil {
				t.Fatal(err)
			}
			pref, err := before.QueryPreferences()
			if err != nil {
				t.Fatal(err)
			}
			recoveryFixtureClose(t, db)
			db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
			var pt, ut string
			var pl, ul int
			if err = db.QueryRow("SELECT typeof(prices_json),typeof(preferences_json),coalesce(length(prices_json),0),coalesce(length(preferences_json),0) FROM store_state").Scan(&pt, &ut, &pl, &ul); err != nil {
				t.Fatal(err)
			}
			if pt != tc.pt || ut != tc.ut || pl != 0 || ul != 0 {
				t.Fatal("unset storage class or bytes changed")
			}
			after := &usageStore{db: db}
			newBook, err := after.QueryPriceBook()
			if err != nil || !reflect.DeepEqual(newBook, book) {
				t.Fatalf("price-reader parity: %v", err)
			}
			newPrefs, err := after.QueryPreferences()
			if err != nil || !reflect.DeepEqual(newPrefs, pref) {
				t.Fatalf("preference-reader parity: %v", err)
			}
			recoveryFixtureClose(t, db)
			if len(recoveryFixtureArchives(t, path)) != 0 {
				t.Fatal("legitimate unset setting misclassified as damage")
			}
		})
	}
}
func TestSQLiteRecoveryWellFormedAggregateDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	r := recoveryFixtureRecord(4, recoveryFixtureNow)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, r)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4")
		var b []byte
		var a minuteAggregate
		if err := tx.QueryRow("SELECT payload FROM minute_aggregates").Scan(&b); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &a); err != nil {
			t.Fatal(err)
		}
		a.TotalTokens += 42
		recoveryFixtureExec(t, tx, "UPDATE minute_aggregates SET payload=?", recoveryFixtureJSON(t, a))
	})
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	orig := recoveryFixtureFile(t, path)
	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureParity(t, db, map[int]storedUsageRecord{4: r})
	recoveryFixtureClose(t, db)
	recoveryFixtureOnlyArchive(t, path, orig)
}
func TestSQLiteRecoveryReadContentionDoesNotStartRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	recoveryFixtureClose(t, db)
	orig := sha256.Sum256(recoveryFixtureFile(t, path))
	identity := recoveryFixtureStat(t, path)
	held, err := sql.Open("sqlite3", sqliteDSN(path, "DELETE")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, held)
	held.SetMaxOpenConns(1)
	recoveryFixtureExec(t, held, "BEGIN EXCLUSIVE")
	defer func() { _, _ = held.Exec("ROLLBACK") }()
	entered := false
	db, err = openVerifiedUsageDatabase(path, recoveryFixtureNow, func(p string) error { entered = true; return fmt.Errorf("unexpected phase %s", p) })
	if db != nil {
		recoveryFixtureClose(t, db)
		t.Fatal("served store under incompatible DB lock")
	}
	var se sqlite3.Error
	if !errors.As(err, &se) || (se.Code != sqlite3.ErrBusy && se.Code != sqlite3.ErrLocked) || entered {
		t.Fatalf("contention must remain a typed operational failure, got %v", err)
	}
	if !os.SameFile(identity, recoveryFixtureStat(t, path)) || sha256.Sum256(recoveryFixtureFile(t, path)) != orig || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("read contention changed or quarantined the source")
	}
}
