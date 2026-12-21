package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
` + releasedMinuteDDL
const releasedMinuteDDL = `CREATE TABLE IF NOT EXISTS minute_aggregates (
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
	path   string
	db     *sql.DB
	stamp  time.Time
	record []byte
}

const releasedUsageFixturePrices = `{"schema_version":1,"revision":17,"prices":{"fixture/model":{"input":1.25,"output":0,"cache_read":0,"cache_creation":0}},"sync_settings":{"provider_priority":null,"ignored_suffixes":null,"mappings":null}}`
const releasedUsageFixturePrefs = `{"request_page_size":23,"time_range":"24h"}`

func seedReleasedUsageFixture(t *testing.T, layout string) releasedUsageFixture {
	t.Helper()
	return seedReleasedUsageFixtureAt(t, layout, time.Now().UTC().Add(-time.Hour))
}

func seedReleasedUsageFixtureAt(t *testing.T, layout string, stamp time.Time) releasedUsageFixture {
	t.Helper()
	// The importer derives the snapshot path from the canonical database name.
	path, err := canonicalUsagePath(filepath.Join(privateOfflineTestDirectory(t), "released.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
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
	return releasedUsageFixture{path: path, db: db, stamp: stamp, record: record}
}

func (f releasedUsageFixture) migrate(t *testing.T) *modelRouterPlugin {
	t.Helper()
	recoveryFixtureClose(t, f.db)
	before := recoveryFixtureFile(t, f.path)
	id := recoveryFixtureStat(t, f.path)
	resetModelRouterABIState(t)
	plugin := selectUpgradeFixture(t, f.path)
	if plugin.store == nil {
		t.Fatal(plugin.upgrade.failure)
	}
	if plugin.store.path == f.path || !os.SameFile(id, recoveryFixtureStat(t, f.path)) ||
		!bytes.Equal(before, recoveryFixtureFile(t, f.path)) || len(recoveryFixtureArchives(t, f.path)) != 0 {
		t.Fatal("migration changed the original database")
	}
	return plugin
}

func TestMigrationColdReleasedLayouts(t *testing.T) {
	for _, release := range []string{"v0.4.0", "v0.5.9", "v0.7.1"} {
		t.Run(release, func(t *testing.T) {
			fixture := seedReleasedUsageFixture(t, release)
			if have := recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'route_activity%'"); (release == "v0.7.1" && have != 4) || (release != "v0.7.1" && have != 0) {
				t.Fatal("fixture does not match its pinned release")
			}
			recoveryFixtureExec(t, fixture.db, "INSERT INTO requests VALUES(8,?,'bad')", fixture.stamp.UnixNano())
			plugin := fixture.migrate(t)
			store := plugin.store
			if plugin.history.skipped != 1 ||
				recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
				recoveryFixtureInt(t, store.db, "SELECT count(*) FROM sqlite_schema WHERE name='minute_aggregates'") != 0 ||
				recoveryFixtureInt(t, store.db, "SELECT count(*) FROM store_state WHERE id=1 AND next_sequence=27 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("unexpected history, schema, settings or sequence")
			}
			page, err := store.Requests(usageFilter{From: fixture.stamp.Add(-time.Minute), To: fixture.stamp.Add(time.Minute)}, "time", "asc", 0, 10)
			if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != 7 {
				t.Fatalf("historical usage not served: count=%d err=%v", page.Total, err)
			}
			if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 0 {
				t.Fatal("legacy activity was imported")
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
			if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage WHERE operation_id='new-ordinary-route' AND sequence=28") != 1 {
				t.Fatal("imported database did not accept linked activity")
			}
			if absentRecoveryFile(recoveryMarkerName(fixture.path)) != nil {
				t.Fatal("ordinary additive schema enablement started raw recovery")
			}
			recoveryFixtureIntegrity(t, store.db)
		})
	}
}

func TestMigrationIgnoresUnusedSchema(t *testing.T) {
	f := seedReleasedUsageFixture(t, "v0.5.9")
	recoveryFixtureExec(t, f.db, `DROP TABLE minute_aggregates;
		DROP INDEX requests_requested_at_sequence;
		CREATE TABLE unrelated(id INTEGER PRIMARY KEY);
		CREATE INDEX custom_time ON requests(requested_at_ns DESC);
		ALTER TABLE requests ADD COLUMN note TEXT`)
	p := f.migrate(t)
	if p.history.copied != 1 || recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", f.record) != 1 {
		t.Fatal("lost legacy request")
	}
}

func TestMigrationStartsFreshOnlyWithVerifiedSettings(t *testing.T) {
	for _, counter := range []string{"6", "-1", "'unknown'", "9223372036854775807"} {
		t.Run(counter, func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			recoveryFixtureExec(t, f.db, "UPDATE store_state SET next_sequence="+counter)
			p := f.migrate(t)
			status := p.storageStatus()
			if status.Locked || status.Pending || status.RecoveryID != "" || !strings.Contains(status.Message, "empty history") {
				t.Fatal("expected a nonblocking notice about the fresh history", status)
			}
			if recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests") != 0 ||
				recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM store_state WHERE next_sequence=0 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("expected only saved settings in the fresh database")
			}
			if err := p.store.recordUsage(recoveryFixtureRecord(0, time.Now().UTC()), "", 0, nil); err != nil {
				t.Fatal(err)
			}
			resetModelRouterABIState(t)
			reloaded := selectUpgradeFixture(t, f.path)
			if reloaded.store == nil || reloaded.storageStatus() != (storageStatus{}) ||
				recoveryFixtureInt(t, reloaded.store.db, "SELECT count(*) FROM requests") != 1 ||
				recoveryFixtureInt(t, reloaded.store.db, "SELECT next_sequence FROM store_state") != 1 {
				t.Fatal("reload lost new tracking or replayed old history")
			}
		})
	}
}

func TestMigrationRequiresUsableSource(t *testing.T) {
	for name, change := range map[string]string{
		"version":                     "UPDATE store_state SET storage_schema_version=99",
		"bad-counter-and-price":       "UPDATE store_state SET next_sequence=-1, prices_json='bad'",
		"bad-counter-and-preferences": "UPDATE store_state SET next_sequence=6, preferences_json='bad'",
		"malformed-price":             "UPDATE store_state SET prices_json='bad'",
		"missing-setting":             "ALTER TABLE store_state DROP COLUMN preferences_json",
		"missing-payload":             "ALTER TABLE requests DROP COLUMN payload",
		"nonunique":                   "ALTER TABLE requests RENAME TO old; CREATE TABLE requests AS SELECT * FROM old",
	} {
		t.Run(name, func(t *testing.T) {
			resetModelRouterABIState(t)
			f := seedReleasedUsageFixture(t, "v0.7.1")
			recoveryFixtureExec(t, f.db, change)
			recoveryFixtureClose(t, f.db)
			before := recoveryFixtureFile(t, f.path)
			p := selectUpgradeFixture(t, f.path)
			if p.store != nil || p.upgrade.failure == nil || absentRecoveryFile(upgradeDirectory(f.path)) != nil || !bytes.Equal(before, recoveryFixtureFile(t, f.path)) {
				t.Fatal("invalid legacy source activated or changed")
			}
		})
	}
}
