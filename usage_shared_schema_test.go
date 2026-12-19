package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Exact initializer DDL from v0.4.0 (0e7abd50f3b115b7d34a9a4b26ee9ddfeb3a8e12)
// through v0.5.9 (7abcb24c7557e4cc6ea4acecee3d4ad88de6baee), all 14 released
// tags share it. The routing DDL is exactly v0.6.0 (81e24a1997c30cd1ae4242a2a0c3d3e2453b218f)
// through v0.7.1 (5fc1bdc70047df08950ac3855b1af2fb69ea1357).
// Deliberately not derived from the candidate initializer or schema recognizer.
const releasedPreActivityFixtureDDL = `CREATE TABLE IF NOT EXISTS store_state (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			storage_schema_version INTEGER NOT NULL,
			next_sequence INTEGER NOT NULL DEFAULT 0,
			last_prune_day TEXT,
			prices_json BLOB,
			preferences_json BLOB
		);
CREATE TABLE IF NOT EXISTS requests (
			sequence INTEGER PRIMARY KEY,
			requested_at_ns INTEGER NOT NULL,
			payload BLOB NOT NULL
		);
CREATE INDEX IF NOT EXISTS requests_requested_at_sequence ON requests(requested_at_ns, sequence);
CREATE TABLE IF NOT EXISTS minute_aggregates (
			key BLOB PRIMARY KEY,
			minute_ns INTEGER NOT NULL,
			payload BLOB NOT NULL
		);
CREATE INDEX IF NOT EXISTS minute_aggregates_minute ON minute_aggregates(minute_ns)`
const releasedActivityFixtureDDL = `CREATE TABLE IF NOT EXISTS route_activity_owners (
		id TEXT PRIMARY KEY, heartbeat_ns INTEGER NOT NULL
	);
CREATE TABLE IF NOT EXISTS route_activity (
		id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, start_ns INTEGER NOT NULL,
		finish_ns INTEGER, route TEXT NOT NULL, stream INTEGER NOT NULL, outcome TEXT NOT NULL DEFAULT ''
	);
CREATE INDEX IF NOT EXISTS route_activity_start ON route_activity(start_ns DESC, id DESC);
CREATE INDEX IF NOT EXISTS route_activity_live ON route_activity(owner_id) WHERE finish_ns IS NULL;
CREATE TABLE IF NOT EXISTS route_activity_events (
		operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE,
		ordinal INTEGER NOT NULL, payload BLOB NOT NULL, PRIMARY KEY (operation_id, ordinal)
	);
CREATE TABLE IF NOT EXISTS route_activity_usage (
		operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE,
		attempt INTEGER NOT NULL, sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE,
		PRIMARY KEY (operation_id, sequence)
	)`

type releasedUsageFixture struct {
	path                   string
	db                     *sql.DB
	stamp                  time.Time
	key, record, aggregate []byte
}

const releasedUsageFixturePrices = `{"schema_version":1,"revision":17,"prices":{"fixture/model":{"input":1.25,"output":0,"cache_read":0,"cache_creation":0}},"sync_settings":{"provider_priority":null,"ignored_suffixes":null,"mappings":null}}`
const releasedUsageFixturePrefs = `{"request_page_size":23,"time_range":"24h"}`

func seedReleasedUsageFixture(t *testing.T, layout string) releasedUsageFixture {
	t.Helper()
	return seedReleasedUsageFixtureAt(t, layout, time.Now().UTC().Add(-time.Hour))
}

func seedReleasedUsageFixtureAt(t *testing.T, layout string, stamp time.Time) releasedUsageFixture {
	t.Helper()
	path := filepath.Join(privateOfflineTestDirectory(t), "released.sqlite")
	db, err := sql.Open("sqlite3", sqliteDSN(path, "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	minute := stamp.Truncate(time.Minute)
	// Make bytes within the historical encoders' field, key and counter
	// contracts, independent of the new decoder/aggregate builder.
	modelState := ""
	const dimensions = `["routed","old-route","fixture/model","fixture-provider","","","success"]`
	if layout != "v0.4.0" {
		// Released codecs omit ProviderModelState for a known model.
		modelState = `,"physical_model":"fixture/model"`
	}
	record := []byte(fmt.Sprintf(`{"sequence":7,"requested_at":%q,"attribution":"routed","router_model":"old-route","provider":"fixture-provider","provider_model":"fixture/model"%s,"generate":true,"failed":false,"latency_ns":70,"ttft_ns":5,"input_tokens":7,"output_tokens":2,"reasoning_tokens":0,"cached_tokens":0,"cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":9}`, stamp.Format(time.RFC3339Nano), modelState))
	aggregate := []byte(fmt.Sprintf(`{"minute":%q,"attribution":"routed","router_model":"old-route","provider_model":"fixture/model","provider":"fixture-provider","result":"success","requests":1,"failed_requests":0,"input_tokens":7,"output_tokens":2,"reasoning_tokens":0,"cached_tokens":0,"cache_read_tokens":0,"effective_cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":9,"latency_total_ns":70,"ttft_total_ns":5}`, minute.Format(time.RFC3339Nano)))
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, uint64(minute.UnixNano()))
	key = append(key, dimensions...)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixtureExec(t, tx, releasedPreActivityFixtureDDL)
		if layout == "v0.7.1" {
			recoveryFixtureExec(t, tx, releasedActivityFixtureDDL)
		}
		recoveryFixtureExec(t, tx, "INSERT INTO store_state VALUES(1,1,27,NULL,?,?)", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs)
		recoveryFixtureExec(t, tx, "INSERT INTO requests VALUES(7,?,?)", stamp.UnixNano(), record)
		recoveryFixtureExec(t, tx, "INSERT INTO minute_aggregates VALUES(?,?,?)", key, minute.UnixNano(), aggregate)
		if layout == "v0.7.1" {
			recoveryFixtureOperation(t, tx, recoveryFixtureRecord(7, stamp))
		}
	})
	return releasedUsageFixture{path: path, db: db, stamp: stamp, key: key, record: record, aggregate: aggregate}
}

func TestSQLiteOrdinaryOpenCompletesReleasedUsageLayoutsInPlace(t *testing.T) {
	for _, release := range []string{"v0.4.0", "v0.5.9", "v0.7.1"} {
		t.Run(release, func(t *testing.T) {
			fixture := seedReleasedUsageFixture(t, release)
			if have := recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'route_activity%'"); (release == "v0.7.1" && have != 4) || (release != "v0.7.1" && have != 0) {
				t.Fatal("fixture does not match its pinned release")
			}
			old := recoveryFixtureStat(t, fixture.path)
			store, err := openUsageStore(fixture.path, 365)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if !os.SameFile(old, recoveryFixtureStat(t, fixture.path)) ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'route_activity%'") != 4 ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_usage_sequence'") != 1 ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM pragma_table_info('store_state') WHERE name='retention_policy_version'") != 0 {
				t.Fatal("ordinary open did not add only the compatible activity schema in place")
			}
			var rawRequest, rawMinute, prices, prefs []byte
			if err = fixture.db.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&rawRequest); err != nil {
				t.Fatal(err)
			}
			if err = fixture.db.QueryRow("SELECT payload FROM minute_aggregates WHERE key=?", fixture.key).Scan(&rawMinute); err != nil {
				t.Fatal(err)
			}
			if err = fixture.db.QueryRow("SELECT prices_json,preferences_json FROM store_state WHERE id=1").Scan(&prices, &prefs); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(rawRequest, fixture.record) || !bytes.Equal(rawMinute, fixture.aggregate) ||
				string(prices) != releasedUsageFixturePrices || string(prefs) != releasedUsageFixturePrefs ||
				recoveryFixtureInt(t, fixture.db, "SELECT next_sequence FROM store_state WHERE id=1") != 27 {
				t.Fatal("historic request, minute, price, preferences or sequence changed")
			}
			page, err := store.Requests(usageFilter{From: fixture.stamp.Add(-time.Minute), To: fixture.stamp.Add(time.Minute)}, "time", "asc", 0, 10)
			if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != 7 {
				t.Fatalf("historical usage not served: count=%d err=%v", page.Total, err)
			}
			links := int64(0)
			if release == "v0.7.1" {
				links = 1
			}
			if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != links {
				t.Fatal("preexisting linked history was lost or invented")
			}
			stamp := time.Now().UTC()
			route, err := store.beginActivity("new-ordinary-route", "new-route", false, stamp)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.recordUsage(recoveryFixtureRecord(0, stamp), route.id, 1, route); err != nil {
				t.Fatal(err)
			}
			if err = route.finish("success", stamp.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE operation_id='new-ordinary-route' AND sequence=28") != 1 {
				t.Fatal("late old connection did not observe writable linked activity on the same file")
			}
			if len(recoveryFixtureArchives(t, fixture.path)) != 0 || absentRecoveryFile(recoveryMarkerName(fixture.path)) != nil {
				t.Fatal("ordinary additive schema enablement started raw recovery")
			}
			recoveryFixtureIntegrity(t, fixture.db)
		})
	}
}

func TestSQLiteOrdinaryOpenDoesNotPromoteUnprovedReleasedLookalikes(t *testing.T) {
	const activityAndIndex = releasedActivityFixtureDDL + ";" + activityUsageSequenceDDL + ";"
	for _, tc := range []struct {
		name, mutation string
		want           error
	}{
		{"partial-routing-schema", "CREATE TABLE route_activity_owners(id TEXT PRIMARY KEY,heartbeat_ns INTEGER NOT NULL)", errRecoveryOfflineRequired},
		{"missing-core-index", "DROP INDEX minute_aggregates_minute", errRecoveryOfflineRequired},
		{"foreign-table", "CREATE TABLE unrelated_store(id INTEGER PRIMARY KEY)", errCriticalSQLiteState},
		{"damaged-request", "UPDATE requests SET payload='not-json' WHERE sequence=7", errInvalidSQLiteHistory},
		{"schedule-without-activity", retentionScheduleDDL + "; INSERT INTO usage_retention_schedule VALUES(1,'2026-12-18')", errCriticalSQLiteState},
		{"unrecognized-schedule-definition", activityAndIndex + "CREATE TABLE usage_retention_schedule(id INTEGER PRIMARY KEY, completed_utc_day TEXT NOT NULL, foreign_flag BLOB)", errCriticalSQLiteState},
		{"empty-schedule-singleton", activityAndIndex + retentionScheduleDDL, errCriticalSQLiteState},
		{"invalid-schedule-date", activityAndIndex + retentionScheduleDDL + "; INSERT INTO usage_retention_schedule VALUES(1,'not-a-utc-date')", errCriticalSQLiteState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := seedReleasedUsageFixture(t, "v0.5.9")
			recoveryFixtureExec(t, fixture.db, tc.mutation)
			var before, after string
			const catalog = "SELECT group_concat(sql, ';') FROM (SELECT sql FROM sqlite_schema ORDER BY type,name)"
			if err := fixture.db.QueryRow(catalog).Scan(&before); err != nil {
				t.Fatal(err)
			}
			old := recoveryFixtureStat(t, fixture.path)
			store, err := openUsageStore(fixture.path, 30)
			if store != nil {
				_ = store.Close()
				t.Fatal("unproved schema was upgraded")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("wrong refusal: %v", err)
			}
			if err = fixture.db.QueryRow(catalog).Scan(&after); err != nil || before != after ||
				!os.SameFile(old, recoveryFixtureStat(t, fixture.path)) || len(recoveryFixtureArchives(t, fixture.path)) != 0 ||
				absentRecoveryFile(recoveryMarkerName(fixture.path)) != nil {
				t.Fatalf("refusal changed the source schema, identity or recovery state: %v", err)
			}
		})
	}
}

func TestSQLiteReleasedCacheMismatchRequiresAuthorizedCopy(t *testing.T) {
	fixture := seedReleasedUsageFixture(t, "v0.4.0")
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		// v0.4.0–v0.4.3 counted old CachedTokens even when the raw
		// record independently reported positive cache creation.
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=CAST(json_set(payload,'$.cached_tokens',3,'$.cache_read_tokens',0,'$.cache_creation_tokens',2) AS BLOB)")
		recoveryFixtureExec(t, tx, "UPDATE minute_aggregates SET payload=CAST(json_set(payload,'$.cached_tokens',3,'$.cache_read_tokens',0,'$.cache_creation_tokens',2,'$.effective_cache_read_tokens',3) AS BLOB)")
	})
	recoveryFixtureIntegrity(t, fixture.db)
	var raw []byte
	if err := fixture.db.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	identity := recoveryFixtureStat(t, fixture.path)
	s, err := openUsageStore(fixture.path, 30)
	if s != nil {
		_ = s.Close()
		t.Fatal("ordinary open silently normalized older accounting")
	}
	if !errors.Is(err, errRecoveryOfflineRequired) || !errors.Is(err, errInvalidSQLiteHistory) ||
		!os.SameFile(identity, recoveryFixtureStat(t, fixture.path)) || len(recoveryFixtureArchives(t, fixture.path)) != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", raw) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT json_extract(payload,'$.effective_cache_read_tokens') FROM minute_aggregates") != 3 {
		t.Fatalf("ordinary open did not preserve the source mismatch: %v", err)
	}

	checkpointFixtureForOfflineCopy(t, fixture.db)
	recoveryFixtureClose(t, fixture.db)
	copyPath := rollbackCopyFromCheckpointedWALFixture(t, fixture.path)
	copyOriginal := recoveryFixtureFile(t, copyPath)
	prepareOfflineRecoveryFixture(t, copyPath)
	s, err = openUsageStore(copyPath, 30)
	if err != nil {
		t.Fatal("authorized isolated copy should rebuild from the intact raw inputs", err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", raw) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.effective_cache_read_tokens') FROM minute_aggregates") != 0 ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence=27 AND prices_json=? AND preferences_json=? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
		t.Fatal("isolated rebuild failed survivor/settings/sequence parity")
	}
	recoveryFixtureOnlyArchive(t, copyPath, copyOriginal)
	recoveryFixtureIntegrity(t, s.db)
}
