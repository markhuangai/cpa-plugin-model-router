package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
			db, err = openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("accepted unsupported table semantics")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("unknown schema did not block before upgrade: %v", err)
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, root))
		})
	}
}

func TestSQLiteRecoveryLeavesChildLossUnknownAfterIncompleteParentWalk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	recoveryFixtureExec(t, db, "PRAGMA foreign_keys=OFF")
	const total = 160
	const unreadable = 80
	const missing = total + 1
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for id := 1; id <= total; id++ {
			stamp := recoveryFixtureNow.Add(-time.Minute)
			if id == 1 {
				stamp = recoveryFixtureNow.Add(-31 * 24 * time.Hour)
			}
			recoveryFixturePut(t, tx, recoveryFixtureRecord(id, stamp))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=?", total+50)
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity VALUES('fixture','gone',?,?,'safe fixture',0,'ok')", recoveryFixtureNow.Add(-time.Hour).UnixNano(), recoveryFixtureNow.UnixNano())
		for _, sequence := range []int{1, unreadable, missing, total} {
			recoveryFixtureExec(t, tx, "INSERT INTO route_activity_usage VALUES('fixture',1,?)", sequence)
		}
	})
	recoveryFixtureExec(t, db, "VACUUM")
	pageSize := int(recoveryFixtureInt(t, db, "PRAGMA page_size"))
	recoveryFixtureClose(t, db)
	data := recoveryFixtureFile(t, path)
	pageFor := func(id int) int {
		offset := bytes.Index(data, []byte(fmt.Sprintf("disposable-row-%06d:", id)))
		if offset < pageSize {
			t.Fatal("fixture marker wasn't found in a data page")
		}
		return offset / pageSize
	}
	damaged := pageFor(unreadable)
	if damaged == pageFor(1) || damaged == pageFor(total) {
		t.Fatal("fixture cannot distinguish a readable expired or retained parent from the unreadable region")
	}
	clear(data[damaged*pageSize : damaged*pageSize+pageSize])
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	// Even a clean point lookup for an absent key cannot prove an orphan
	// when the same source parent table has an unreadable region.
	ro, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	var unused int64
	pointErr := ro.QueryRow("SELECT sequence FROM requests WHERE sequence=?", missing).Scan(&unused)
	recoveryFixtureClose(t, ro)
	if !errors.Is(pointErr, sql.ErrNoRows) {
		t.Fatalf("fixture did not expose ambiguous no-row point lookup: %v", pointErr)
	}

	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	if got := recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage WHERE sequence=?", total); got != 1 {
		t.Fatal("readable linked history was not kept")
	}
	if got := recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage"); got != 1 {
		t.Fatal("a child with an unreadable, unknown, or expired parent was served")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	original := recoveryFixtureOnlyArchive(t, path, data)
	var receipt struct{ Loss recoveryLoss }
	if err = json.Unmarshal(recoveryFixtureFile(t, filepath.Join(filepath.Dir(original), "verified.json")), &receipt); err != nil {
		t.Fatal(err)
	}
	loss := receipt.Loss
	if !loss.Unknown["requests"] || !loss.Unknown["route_activity_usage"] || loss.Expired["route_activity_usage"] != 1 || loss.Orphans["route_activity_usage"] != 0 {
		t.Fatal("completed direct expiry and unknown child loss were not kept distinct")
	}
}
