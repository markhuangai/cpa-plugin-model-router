package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// Use the released v0.7.1 predicates, independently of current retention.
// For executable evidence of those exact historical sources, run the
// integration-tagged pinned v0.7.1 test as well (not this equivalent SQL).
func fixtureStockBoundaryPrune(t *testing.T, fixture releasedUsageFixture, days int) {
	t.Helper()
	pruneAt := fixture.stamp.Add(-10*time.Second).AddDate(0, 0, days)
	cutoff := pruneAt.AddDate(0, 0, -days).UnixNano()
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		recoveryFixtureExec(t, tx, "DELETE FROM requests WHERE requested_at_ns < ?", cutoff)
		recoveryFixtureExec(t, tx, "DELETE FROM minute_aggregates WHERE minute_ns < ?", cutoff)
		recoveryFixtureExec(t, tx, `DELETE FROM route_activity WHERE start_ns < ? AND
			(finish_ns IS NOT NULL OR owner_id NOT IN (SELECT id FROM route_activity_owners WHERE heartbeat_ns >= ?))`,
			cutoff, pruneAt.Add(-20*time.Second).UnixNano())
		recoveryFixtureExec(t, tx, `DELETE FROM route_activity_owners WHERE heartbeat_ns < ? AND
			id NOT IN (SELECT owner_id FROM route_activity WHERE finish_ns IS NULL)`, cutoff)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET last_prune_day=? WHERE id=1", pruneAt.Format(time.DateOnly))
	})
}

func testLegacyBoundaryOrdinaryOpen(t *testing.T, days int, prune func(*testing.T, releasedUsageFixture, int)) {
	t.Helper()
	stamp := time.Now().UTC().AddDate(0, 0, -days).Truncate(time.Minute).Add(40 * time.Second)
	fixture := seedReleasedUsageFixtureAt(t, "v0.7.1", stamp)
	identity := recoveryFixtureStat(t, fixture.path)
	// Untargeted fresh data and an existing linked operation keep the
	// fixture from passing by dropping/resetting the entire history.
	fresh := recoveryFixtureRecord(29, time.Now().UTC())
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, fresh)
		recoveryFixtureOperation(t, tx, fresh)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=81 WHERE id=1")
	})
	prune(t, fixture, days)
	if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", fixture.key) != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 {
		t.Fatal("old pruner did not create the exact raw-survivor/absent-aggregate state")
	}
	recoveryFixtureIntegrity(t, fixture.db)
	resetModelRouterABIState(t)
	plugin := selectUpgradeFixture(t, fixture.path)
	if plugin.store == nil {
		t.Fatal("legacy import failed", plugin.upgrade.failure)
	}
	store := plugin.store
	if store.path == fixture.path || recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", fixture.key) != 0 {
		t.Fatal("source modified")
	}
	keep := int64(1)
	if days > 30 {
		keep = 0
	}
	if !os.SameFile(identity, recoveryFixtureStat(t, fixture.path)) ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != keep ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != keep ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", fixture.key) != keep ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM pragma_table_info('store_state') WHERE name='retention_policy_version'") != 1 ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM minute_aggregates") != 1+keep ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests WHERE sequence=29 AND payload=?", recoveryFixtureJSON(t, fresh)) != 1 ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=29") != 1 ||
		recoveryFixtureInt(t, store.db, "SELECT next_sequence=81 AND prices_json=? AND preferences_json=? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 ||
		len(recoveryFixtureArchives(t, fixture.path)) != 0 {
		t.Fatal("import lost history, settings or links")
	}
	if keep == 1 && recoveryFixtureInt(t, store.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates WHERE key=?", fixture.key) != 9 {
		t.Fatal("retained earliest aggregate did not use the verified original raw record")
	}
	recoveryFixtureIntegrity(t, store.db)
	if err := store.recordUsage(recoveryFixtureRecord(0, time.Now().UTC()), "", 0, nil); err != nil ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests WHERE sequence=82") != 1 {
		t.Fatalf("write on the selected database did not resume: %v", err)
	}
}

func TestSQLiteLegacyBoundaryOrdinaryRetention(t *testing.T) {
	for _, days := range []int{7, 365} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			testLegacyBoundaryOrdinaryOpen(t, days, fixtureStockBoundaryPrune)
		})
	}
}

func legacyBoundaryTestOp() *recoverOp {
	return &recoverOp{id: "synthetic-boundary", generation: "synthetic-boundary", start: time.Now(), attempt: 1}
}

func boundaryMatchingRequest(t *testing.T, fixture releasedUsageFixture, id uint64, stamp time.Time) storedUsageRecord {
	t.Helper()
	var record storedUsageRecord
	if err := json.Unmarshal(fixture.record, &record); err != nil {
		t.Fatal(err)
	}
	record.Sequence, record.RequestedAt = id, stamp
	return record
}
