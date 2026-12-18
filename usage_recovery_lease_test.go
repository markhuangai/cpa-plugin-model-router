package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sqliteFixtureOutcome(t *testing.T, db *sql.DB, operation string) activitySummary {
	t.Helper()
	cutoff := recoveryFixtureNow.Add(-activityLease).UnixNano()
	got, err := scanActivitySummary(db.QueryRow(activitySummaryQuery+" WHERE a.id=?", cutoff, "[]", operation))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSQLiteRecoveryRepairsInvalidCurrentOwnerLease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		owner     any
		heartbeat any
	}{
		{"nonnumeric-text", "former-owner", "not an integer timestamp"},
		{"zero-nanoseconds", "former-owner", int64(0)},
		{"binary-owner", []byte("former-owner"), recoveryFixtureNow.Add(-time.Second).UnixNano()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, true) // healthy-policy verification, not first-upgrade cleanup
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				request := recoveryFixtureRecord(4, recoveryFixtureNow.Add(-time.Minute))
				recoveryFixturePut(t, tx, request)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=42")
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES(?,?)", tc.owner, tc.heartbeat)
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,route,stream) VALUES('observed','former-owner',?,'safe route',1)", request.RequestedAt.UnixNano())
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events VALUES('observed',1,?)", recoveryFixtureJSON(t, activityEvent{Time: request.RequestedAt, Event: "dispatch"}))
				recoveryFixtureExec(t, tx, "INSERT INTO route_activity_usage VALUES('observed',1,4)")
			})
			recoveryFixtureIntegrity(t, db) // SQLite permits these values without physical corruption
			if tc.name == "nonnumeric-text" {
				// Demonstrate the SQLite storage-order trap while proving
				// ordinary live queries already reject a new malformed row.
				if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity_owners WHERE heartbeat_ns >= ?", recoveryFixtureNow.Add(-activityLease).UnixNano()) != 1 ||
					sqliteFixtureOutcome(t, db, "observed").Outcome != "unknown" {
					t.Fatal("type-unsafe SQLite comparison was not fenced by live query")
				}
			}
			recoveryFixtureClose(t, db)
			before := recoveryFixtureFile(t, path)
			beforeIdentity := recoveryFixtureStat(t, path)

			db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
			if os.SameFile(beforeIdentity, recoveryFixtureStat(t, path)) {
				t.Fatal("invalid current lease did not trigger verified recovery")
			}
			if got := sqliteFixtureOutcome(t, db, "observed"); got.Outcome != "unknown" || got.Finished != nil {
				t.Fatal("abandoned activity is still falsely live or was reported finished")
			}
			for _, q := range []string{
				"SELECT COUNT(*) FROM requests WHERE sequence=4",
				"SELECT COUNT(*) FROM route_activity_events WHERE operation_id='observed' AND ordinal=1",
				"SELECT COUNT(*) FROM route_activity_usage WHERE operation_id='observed' AND sequence=4",
			} {
				if recoveryFixtureInt(t, db, q) != 1 {
					t.Fatal("repair lost preserved route/history evidence")
				}
			}
			if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity_owners") != 0 {
				t.Fatal("recovery resurrected a lease")
			}
			recoveryFixtureIntegrity(t, db)
			recoveryFixtureClose(t, db)
			original := recoveryFixtureOnlyArchive(t, path, before)
			var receipt struct{ Loss recoveryLoss }
			if err := json.Unmarshal(recoveryFixtureFile(t, filepath.Join(filepath.Dir(original), "verified.json")), &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.Loss.Invalid["route_activity_owners"] != 1 {
				t.Fatal("malformed historical lease was not counted")
			}
			recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
		})
	}
}

func TestSQLiteRecoveryRetiresOnlyUnownedNumericLeasesAtVerifiedOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	now := recoveryFixtureNow
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for _, tc := range []struct {
			name             string
			heartbeat, start int64
		}{
			{"fresh", now.Add(-activityHeartbeat).UnixNano(), now.Add(-time.Minute).UnixNano()},
			{"expired", now.Add(-activityLease - time.Second).UnixNano(), now.Add(-time.Minute).UnixNano()},
			{"far-future", math.MaxInt64, usageRetentionCutoff(now).Add(-time.Hour).UnixNano()},
		} {
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES(?,?)", tc.name, tc.heartbeat)
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,route,stream) VALUES(?,?,?,'safe route',0)", tc.name, tc.name, tc.start)
		}
	})
	if sqliteFixtureOutcome(t, db, "fresh").Outcome != "live" || sqliteFixtureOutcome(t, db, "expired").Outcome != "unknown" || sqliteFixtureOutcome(t, db, "far-future").Outcome != "live" {
		t.Fatal("fixtures did not exercise ordinary numeric validity and the far-future pin")
	}
	recoveryFixtureClose(t, db)
	beforeIdentity := recoveryFixtureStat(t, path)
	db = recoveryFixtureVerified(t, path, now)
	if !os.SameFile(beforeIdentity, recoveryFixtureStat(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("valid but skewed old numeric clocks triggered unsafe or unnecessary recovery")
	}
	if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity_owners") != 0 || sqliteFixtureOutcome(t, db, "fresh").Outcome != "unknown" || sqliteFixtureOutcome(t, db, "far-future").Outcome != "unknown" {
		t.Fatal("exclusive new generation resurrected a historically persisted lease")
	}
	if err := pruneUsageRetention(context.Background(), db, now, "fixture-lease-controls"); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity WHERE id='far-future'") != 0 ||
		recoveryFixtureInt(t, db, "SELECT COUNT(*) FROM route_activity WHERE id='fresh'") != 1 {
		t.Fatal("far-future lease pinned already expired history or ordinary retention lost fresh history")
	}
	recoveryFixtureClose(t, db)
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
