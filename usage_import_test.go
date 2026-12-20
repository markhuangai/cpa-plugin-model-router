package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func detachedImportFixture(t *testing.T, f releasedUsageFixture) (*usageUpgrade, upgradeCapture) {
	t.Helper()
	recoveryFixtureClose(t, f.db)
	if err := requireBareRecoveryMain(f.path); err != nil {
		t.Fatal(err)
	}
	u := newUsageUpgrade(f.path)
	root := upgradeDirectory(f.path)
	stage := filepath.Join(root, u.id)
	for _, dir := range []string{root, stage} {
		if err := createRecoveryDirectory(dir); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := filepath.Join(stage, "snapshot.db")
	recoveryFixtureWriteNew(t, snapshot, recoveryFixtureFile(t, f.path))
	id, err := privateImportID(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	file, err := recoveryFingerprint(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return u, upgradeCapture{bindUpgradeSource(t, u), u.id, id, file}
}

func TestMigrationDashboardFromRequests(t *testing.T) {
	for _, count := range []int{1, 4097} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
				if count == 1 {
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_set(payload,'$.extra_metadata',?)", strings.Repeat("a", 1<<20))
				}
				for i := 1; i < count; i++ {
					r := boundaryMatchingRequest(t, f, uint64(i+7), f.stamp)
					r.Source = fmt.Sprint(i)
					recoveryFixturePut(t, tx, r)
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=max(next_sequence,?)", count+6)
			})
			resetModelRouterABIState(t)
			recoveryFixtureClose(t, f.db)
			p := selectUpgradeFixture(t, f.path)
			if p.store == nil {
				t.Fatal(p.upgrade.failure)
			}
			if recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM sqlite_schema WHERE name='minute_aggregates'") != 0 {
				t.Fatal("new database still has a minute table")
			}
			v, err := p.store.Overview(usageFilter{}, "minute")
			if err != nil || len(v.Series) != 1 || v.Series[0].Requests != uint64(count) || v.Series[0].TotalTokens != uint64(9*count) ||
				v.Summary != v.Series[0].usageCounters || v.Costs.PricedRequests != uint64(count) || v.Costs.TotalUSD <= 0 {
				t.Fatalf("wrong minute totals or pricing for %d requests: %+v, %v", count, v.Summary, err)
			}
		})
	}
}

func TestMigrationDetachedImport(t *testing.T) {
	now := time.Now().UTC()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", now.AddDate(0, 0, -7).Truncate(time.Minute).Add(40*time.Second))
	fixtureStockBoundaryPrune(t, f, 7)
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		for seq := 8; seq <= 1507; seq++ {
			r := recoveryFixtureRecord(seq, now.Add(-time.Minute))
			recoveryFixturePut(t, tx, r)
			if seq == 8 {
				recoveryFixtureOperation(t, tx, r)
			}
		}
		recoveryFixtureExec(t, tx, "UPDATE route_activity SET finish_ns=NULL,outcome='' WHERE id=?", recoveryFixtureOperationID(8))
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES('fixture-owner',?)", now.UnixNano())
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=2000")
	})
	u, capture := detachedImportFixture(t, f)
	original := recoveryFixtureFile(t, f.path)
	m, err := u.buildImport(t.Context(), capture, now, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != u.id || m.Sequence != 2000 || m.Revision != 17 || m.Unfinished != 1 || m.Retained != 1501 || m.Expired != 0 ||
		!bytes.Equal(original, recoveryFixtureFile(t, f.path)) || !bytes.Equal(original, recoveryFixtureFile(t, m.snapshot())) {
		t.Fatal("import totals or source changed")
	}
	if err = matchesRecoveryFile(m.Destination, m.Sealed); err != nil || !m.Sealed.Present || absentRecoveryFile(upgradeDirectory(f.path)+".selected") != nil {
		t.Fatal("invalid seal or premature publication", err)
	}
	store, err := openUsageStore(m.Destination, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	db := store.db
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", f.record) != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity") != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_events WHERE operation_id=?", recoveryFixtureOperationID(7)) != 2 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_owners") != 0 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=8") != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state WHERE next_sequence=2000 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
		t.Fatal("independent retained history mismatch")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureExec(t, db, "UPDATE route_activity SET route='wrong'")
	if err = m.verify(t.Context(), legacyBoundaryTestOp(), m.Checked); err == nil {
		t.Fatal("accepted altered activity with matching counts")
	}
}

func TestMigrationInclusiveMinuteAndExpiryRecheck(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute).Add(15 * time.Second)
	cutoff := usageRetentionCutoff(now)
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", cutoff)
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		for _, r := range []storedUsageRecord{boundaryMatchingRequest(t, f, 8, cutoff.Add(time.Second)), boundaryMatchingRequest(t, f, 27, cutoff.Add(-time.Nanosecond))} {
			recoveryFixturePut(t, tx, r)
			recoveryFixtureOperation(t, tx, r)
		}
	})
	u, capture := detachedImportFixture(t, f)
	m := &usageImport{ID: u.id, CaptureID: u.id, Source: f.path, Reference: now, Destination: f.path + ".test.db"}
	m.Snapshot, m.SourceID, m.SnapshotID = capture.File, capture.Source.Identity, capture.Identity
	db, err := openSQLiteDatabase(m.Destination, "WAL")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if m.DestinationID, err = privateImportID(m.Destination); err != nil {
		t.Fatal(err)
	}
	op := legacyBoundaryTestOp()
	if err = m.copy(t.Context(), db, op); err != nil {
		t.Fatal(err)
	}
	if err = m.verify(t.Context(), op, now); err != nil {
		t.Fatal(err)
	}
	if m.Retained != 2 || m.Expired != 1 || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence IN (7,8)") != 2 {
		t.Fatal("incorrect inclusive partial minute")
	}
	recoveryFixtureClose(t, db)
	if err = m.recheck(t.Context(), op, now.Add(time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	if m.Retained != 1 || m.Expired != 2 || m.Sequence != 27 || m.Tables["route_activity_usage"].Count != 1 {
		t.Fatal("recheck lost watermark or failed to expire boundary")
	}
	check, err := openExistingUsagePool(m.Destination)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, check)
	if recoveryFixtureInt(t, check, "SELECT sequence FROM requests") != 8 {
		t.Fatal("wrong surviving request")
	}
}

func TestMigrationRejectsUnsafeImport(t *testing.T) {
	for _, kind := range []string{"settings", "prices", "sequence", "truncated", "collision", "cancel", "source"} {
		t.Run(kind, func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			switch kind {
			case "settings":
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET preferences_json='bad'")
			case "sequence":
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET next_sequence=6")
			case "prices":
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET prices_json='bad'")
			}
			u, capture := detachedImportFixture(t, f)
			snapshot := filepath.Join(upgradeDirectory(f.path), capture.Attempt, "snapshot.db")
			now := time.Now().UTC()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			collision := f.path + "." + now.Format("20060102") + "." + u.id + ".db-wal"
			switch kind {
			case "truncated":
				if err := os.Truncate(snapshot, 512); err != nil {
					t.Fatal(err)
				}
			case "collision":
				recoveryFixtureWriteNew(t, collision, []byte("reserved"))
			case "cancel":
				cancel()
			case "source":
				if err := os.Rename(f.path, f.path+".preserved"); err != nil {
					t.Fatal(err)
				}
				recoveryFixtureWriteNew(t, f.path, recoveryFixtureFile(t, snapshot))
			}
			if result, err := u.buildImport(ctx, capture, now, 1, true); err == nil || result != nil || kind == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("unsafe import admitted", err)
			}
			if absentRecoveryFile(upgradeDirectory(f.path)+".selected") != nil {
				t.Fatal("verified interrupted destination")
			}
			if kind == "collision" && string(recoveryFixtureFile(t, collision)) != "reserved" {
				t.Fatal("collision changed")
			}
		})
	}
}

func TestMigrationRecoversReadableHistory(t *testing.T) {
	for _, kind := range []string{"aggregate", "missing", "orphan", "rows", "clock", "alias"} {
		t.Run(kind, func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			want := int64(1)
			switch kind {
			case "clock":
				recoveryFixtureExec(t, f.db, "UPDATE route_activity SET finish_ns=start_ns-1000000000")
			case "alias":
				recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
					recoveryFixturePut(t, tx, boundaryMatchingRequest(t, f, 8, f.stamp))
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_set(payload,'$.route_attempt',2,'$.ROUTE_ATTEMPT',1) WHERE sequence=8")
				})
			case "aggregate":
				recoveryFixtureExec(t, f.db, "UPDATE minute_aggregates SET payload='bad'")
			case "missing":
				recoveryFixtureExec(t, f.db, "DELETE FROM minute_aggregates")
			case "orphan":
				recoveryFixtureExec(t, f.db, "PRAGMA foreign_keys=OFF")
				recoveryFixtureExec(t, f.db, "UPDATE route_activity_usage SET sequence=22")
			case "rows":
				want = 2
				recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
					for _, n := range []uint64{8, 9, 27} {
						r := boundaryMatchingRequest(t, f, n, f.stamp)
						recoveryFixturePut(t, tx, r)
						recoveryFixtureOperation(t, tx, r)
					}
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload='bad' WHERE sequence=8")
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_remove(payload,'$.total_tokens') WHERE sequence=27")
					recoveryFixtureExec(t, tx, "UPDATE route_activity SET stream=9 WHERE id=?", recoveryFixtureOperationID(9))
					recoveryFixtureExec(t, tx, "UPDATE route_activity_events SET payload='bad' WHERE ordinal=1 AND operation_id=?", recoveryFixtureOperationID(7))
				})
			}
			u, capture := detachedImportFixture(t, f)
			original := recoveryFixtureFile(t, f.path)
			m, err := u.buildImport(t.Context(), capture, time.Now().UTC(), 1, true)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, recoveryFixtureFile(t, f.path)) || !bytes.Equal(original, recoveryFixtureFile(t, m.snapshot())) {
				t.Fatal("source changed")
			}
			store, err := openUsageStore(m.Destination, 30)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			plugin := &modelRouterPlugin{store: store, generation: m}
			for _, endpoint := range []string{"/dashboard", "/overview"} {
				resp := handleModelRouterManagement(plugin, pluginapi.ManagementRequest{Method: "GET", Path: modelRouterUsageBasePath + endpoint})
				if resp.StatusCode != 200 || bytes.Contains(resp.Body, []byte("History import skipped")) != (len(m.Skipped) > 0) ||
					kind == "rows" && !bytes.Contains(resp.Body, []byte("4 malformed records and 5 dependent records")) {
					t.Fatal("incorrect migration warning", endpoint, resp.StatusCode)
				}
			}
			db := store.db
			recoveryFixtureIntegrity(t, db)
			if m.Retained != want || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence IN (7,9)") != want ||
				recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state WHERE next_sequence=27 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("wrong survivors, settings or derived totals")
			}
			if kind == "clock" && recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity WHERE finish_ns < start_ns") != 1 {
				t.Fatal("dropped activity during wall clock rollback")
			}
			if kind == "alias" && m.Skipped["requests"] != 1 {
				t.Fatal("conflicting request field accepted")
			}
			if kind == "orphan" && recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage") != 0 {
				t.Fatal("orphan copied")
			}
			if kind == "orphan" && m.Skipped["orphan_route_activity_usage"] != 1 {
				t.Fatal(m.Skipped)
			}
			if kind == "rows" {
				if m.Skipped["requests"] != 2 || m.Skipped["route_activity"] != 1 || m.Skipped["route_activity_events"] != 1 || m.Skipped["orphan_route_activity_events"] != 2 || m.Skipped["orphan_route_activity_usage"] != 3 {
					t.Fatal(m.Skipped)
				}
				if recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage") != 1 || recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_events") != 5 {
					t.Fatal("wrong dependent rows")
				}
				if err := store.Record(recoveryFixtureRecord(0, time.Now())); err != nil {
					t.Fatal(err)
				}
				if recoveryFixtureInt(t, db, "SELECT max(sequence) FROM requests") != 28 {
					t.Fatal("reused skipped sequence")
				}
			}
		})
	}
}

func TestMigrationWriteFailureIsFatal(t *testing.T) {
	f := seedReleasedUsageFixture(t, "v0.7.1")
	u, _ := detachedImportFixture(t, f)
	m := usageImport{ID: u.id, CaptureID: u.id, Source: f.path, Reference: time.Now().UTC()}
	db, err := openSQLiteDatabase(filepath.Join(t.TempDir(), "blocked.db"), "WAL")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	recoveryFixtureExec(t, db, "CREATE TRIGGER refuse BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT,'write refused'); END")
	if err = m.copy(t.Context(), db, legacyBoundaryTestOp()); err == nil || !strings.Contains(err.Error(), "write refused") || len(m.Skipped) != 0 {
		t.Fatal("write failure classified as invalid history", err)
	}
}
