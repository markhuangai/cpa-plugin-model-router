package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

func recoveryFixtureCheckLinkedHistory(t *testing.T, db *sql.DB, want map[int]storedUsageRecord) {
	t.Helper()
	for _, table := range []struct {
		name string
		rows int
	}{{"route_activity", len(want)}, {"route_activity_usage", len(want)}, {"route_activity_events", 2 * len(want)}} {
		if got := recoveryFixtureInt(t, db, "SELECT count(*) FROM "+table.name); got != int64(table.rows) {
			t.Fatalf("%s: got %d rows, want %d", table.name, got, table.rows)
		}
	}
	// Force the newly required FK supporting index and use it for every
	// retained request. Check the real operation, attempt, timestamps, and
	// both event payloads instead of accepting only matching row counts.
	stmt := "SELECT a.id, a.start_ns, a.finish_ns, a.route, u.attempt" +
		" FROM route_activity_usage AS u INDEXED BY route_activity_usage_sequence" +
		" JOIN route_activity AS a ON a.id = u.operation_id WHERE u.sequence = ?"
	for id, record := range want {
		var op, route string
		var start, finish int64
		var attempt int
		if err := db.QueryRow(stmt, id).Scan(&op, &start, &finish, &route, &attempt); err != nil {
			t.Fatalf("linked usage for %d: %v", id, err)
		}
		if op != recoveryFixtureOperationID(id) || start != record.RequestedAt.UnixNano() ||
			finish != record.RequestedAt.Add(recoveryFixtureRouteDuration).UnixNano() || route != record.RouterModel || attempt != 1 {
			t.Fatalf("linked operation or attempt differs for %d", id)
		}
		for n, expected := range []activityEvent{
			{Time: record.RequestedAt, Event: "started"},
			{Time: record.RequestedAt.Add(recoveryFixtureRouteDuration), Event: "finished"},
		} {
			var payload []byte
			if err := db.QueryRow("SELECT payload FROM route_activity_events WHERE operation_id = ? AND ordinal = ?", op, n+1).Scan(&payload); err != nil {
				t.Fatalf("operation event for %d ordinal %d: %v", id, n+1, err)
			}
			var event activityEvent
			if err := json.Unmarshal(payload, &event); err != nil || event.Event != expected.Event || !event.Time.Equal(expected.Time) {
				t.Fatalf("operation event differs for %d ordinal %d", id, n+1)
			}
		}
	}
	var ordinal, columnID int
	var column string
	rows, err := db.Query("PRAGMA index_info(route_activity_usage_sequence)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || rows.Scan(&ordinal, &columnID, &column) != nil || ordinal != 0 || column != "sequence" || rows.Next() || rows.Err() != nil {
		t.Fatal("FK supporting index must contain precisely the sequence column")
	}
}

func TestSQLiteRecoveryLargeLinkedLegacyUpgradeCompactsActiveFile(t *testing.T) {
	const expired, keep = 3072, 41
	const highWater = 3*(expired+keep) + 99
	now := recoveryFixtureNow
	cutoff := now.Add(-30 * 24 * time.Hour)
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	want := make(map[int]storedUsageRecord, keep)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		// An older supported store did not have the separate durable policy.
		recoveryFixtureExec(t, tx, "ALTER TABLE store_state DROP COLUMN retention_policy_version")
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=?,last_prune_day='2026-01-19'", highWater)
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners(id,heartbeat_ns) VALUES('fixture-owner',?)", cutoff.Add(-time.Hour).UnixNano())
		for i := 0; i < expired+keep; i++ {
			id := 3*i + 1 // Retained IDs must not be renumbered to close gaps.
			stamp := cutoff.Add(-72*time.Hour + time.Duration(i)*29*time.Second)
			switch {
			case i == expired-1:
				stamp = cutoff.Add(-time.Nanosecond) // Shares the boundary minute with a surviving row.
			case i == expired:
				stamp = cutoff
			case i > expired:
				stamp = now.Add(-time.Hour + time.Duration(i-expired-1)*12*time.Second)
			}
			record := recoveryFixtureRecord(id, stamp)
			record.MaskedAPIKey = "fixture-…" + fmt.Sprintf("%04x", id%256)
			record.InputTokens, record.OutputTokens = uint64(64+i%23), uint64(18+i%7)
			record.TotalTokens = record.InputTokens + record.OutputTokens
			record.LatencyNS, record.TTFTNS = uint64(recoveryFixtureRouteDuration), uint64(150*time.Millisecond)
			recoveryFixturePut(t, tx, record)
			recoveryFixtureOperation(t, tx, record)
			if i >= expired {
				want[id] = record
			}
		}
	})
	for _, table := range []struct {
		table string
		count int64
	}{{"requests", expired + keep}, {"route_activity", expired + keep}, {"route_activity_usage", expired + keep}, {"route_activity_events", 2 * (expired + keep)}} {
		if actual := recoveryFixtureInt(t, db, "SELECT count(*) FROM "+table.table); actual != table.count {
			t.Fatalf("legacy input %s: %d, want %d", table.table, actual, table.count)
		}
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	if _, err := os.Lstat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("input fixture must be one closed authoritative main file, WAL check: %v", err)
	}
	old := recoveryFixtureStat(t, path)
	starts, installed, verified := 0, false, false
	db, err := openVerifiedUsageDatabase(path, now, func(phase string) error {
		switch phase {
		case "copying":
			starts++
		case "installed":
			installed = true
		case "verified":
			verified = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if starts != 1 || !installed || !verified {
		t.Fatal("did not perform one verified open-time rebuild")
	}
	recoveryFixtureParity(t, db, want)
	recoveryFixtureCheckLinkedHistory(t, db, want)
	if got := recoveryFixtureInt(t, db, "SELECT count(*) FROM requests INDEXED BY requests_requested_at_sequence WHERE requested_at_ns >= ?", cutoff.UnixNano()); got != keep {
		t.Fatalf("rebuilt time index does not cover the %d retained requests (got %d)", keep, got)
	}
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_owners") != 0 ||
		recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != highWater ||
		recoveryFixtureInt(t, db, "SELECT retention_policy_version FROM store_state") != recoveryPolicyVersion {
		t.Fatal("owner leases, sequence watermark, or policy marker differ")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	active := recoveryFixtureStat(t, path)
	if os.SameFile(old, active) || active.Size() >= old.Size() {
		t.Fatalf("large expired linked history did not produce a smaller installed active file: before=%d after=%d", old.Size(), active.Size())
	}
	if len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("healthy legacy upgrade unexpectedly quarantined original")
	}
	recoveryFixtureNoSecondCopy(t, path, now)
}
