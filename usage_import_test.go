package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func detachedImportFixture(t *testing.T, f releasedUsageFixture) (*usageUpgrade, string) {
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
	return u, snapshot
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
	u, snapshot := detachedImportFixture(t, f)
	original := recoveryFixtureFile(t, f.path)
	m, err := u.buildImport(t.Context(), snapshot, now, u.id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != u.id || m.Sequence != 2000 || m.Revision != 17 || m.Unfinished != 1 || m.Retained != 1501 || m.Expired != 0 ||
		!bytes.Equal(original, recoveryFixtureFile(t, f.path)) || !bytes.Equal(original, recoveryFixtureFile(t, snapshot)) {
		t.Fatal("import totals or source changed")
	}
	var receipt usageImport
	if err = json.Unmarshal(recoveryFixtureFile(t, filepath.Join(m.directory(), "verified.json")), &receipt); err != nil || receipt.Sealed != m.Sealed || receipt.ID != m.ID || receipt.SourceID != m.SourceID || receipt.DestinationID != m.DestinationID {
		t.Fatal("missing verified file bindings", err)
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
		recoveryFixtureInt(t, db, "SELECT count(*) FROM minute_aggregates WHERE key=? AND payload=?", f.key, f.aggregate) != 1 ||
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
	u, snapshot := detachedImportFixture(t, f)
	m := &usageImport{ID: u.id, Source: f.path, Reference: now, Destination: f.path + ".test.db"}
	var err error
	if m.Snapshot, err = recoveryFingerprint(snapshot); err != nil {
		t.Fatal(err)
	}
	if m.SourceID, err = upgradeFileID(f.path, u.original); err != nil {
		t.Fatal(err)
	}
	if m.SnapshotID, err = privateImportID(snapshot); err != nil {
		t.Fatal(err)
	}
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
	if m.Retained != 2 || m.Expired != 1 || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence IN (7,8)") != 2 ||
		recoveryFixtureInt(t, db, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates WHERE key=?", f.key) != 2 {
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
	if recoveryFixtureInt(t, check, "SELECT sequence FROM requests") != 8 || recoveryFixtureInt(t, check, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates") != 1 {
		t.Fatal("wrong surviving minute")
	}
}

func TestMigrationRejectsUnsafeImport(t *testing.T) {
	for _, kind := range []string{"settings", "sequence", "aggregate", "missing", "orphan", "collision", "cancel", "source"} {
		t.Run(kind, func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			switch kind {
			case "settings":
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET preferences_json='bad'")
			case "sequence":
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET next_sequence=6")
			case "aggregate":
				recoveryFixtureExec(t, f.db, "UPDATE minute_aggregates SET payload=json_set(payload,'$.requests',2)")
			case "missing":
				recoveryFixtureExec(t, f.db, "DELETE FROM minute_aggregates")
			case "orphan":
				recoveryFixtureExec(t, f.db, "PRAGMA foreign_keys=OFF")
				recoveryFixtureExec(t, f.db, "UPDATE route_activity_usage SET sequence=22")
			}
			u, snapshot := detachedImportFixture(t, f)
			now := time.Now().UTC()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			collision := f.path + "." + now.Format("20060102") + "." + u.id + ".db-wal"
			switch kind {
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
			if result, err := u.buildImport(ctx, snapshot, now, u.id, 1); err == nil || result != nil || kind == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("unsafe import admitted", err)
			}
			if absentRecoveryFile(filepath.Join(filepath.Dir(snapshot), "verified.json")) != nil {
				t.Fatal("verified interrupted destination")
			}
			if kind == "collision" && string(recoveryFixtureFile(t, collision)) != "reserved" {
				t.Fatal("collision changed")
			}
		})
	}
}
