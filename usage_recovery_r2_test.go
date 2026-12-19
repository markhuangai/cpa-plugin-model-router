package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSQLiteRecoveryRetainsReadableOutOfOrderKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	want := make(map[int]storedUsageRecord)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for id := 1; id <= 4; id++ {
			r := recoveryFixtureRecord(id, recoveryFixtureNow.Add(-time.Duration(id)*time.Second))
			want[id] = r
			recoveryFixturePut(t, tx, r)
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=81")
	})
	pageSize := int(recoveryFixtureInt(t, db, "PRAGMA page_size"))
	pageNumber := int(recoveryFixtureInt(t, db, "SELECT rootpage FROM sqlite_master WHERE type='table' AND name='requests'"))
	recoveryFixtureClose(t, db)

	// Rearrange two cell pointer slots on the deliberately single-leaf
	// disposable fixture. No payload or individual row/key is damaged.
	source := recoveryFixtureFile(t, path)
	offset := (pageNumber - 1) * pageSize
	if pageNumber < 2 || offset < 0 || offset+pageSize > len(source) ||
		source[offset] != 13 || binary.BigEndian.Uint16(source[offset+3:offset+5]) != 4 {
		t.Fatal("expected a four-cell table root leaf in the disposable database")
	}
	a := offset + 8 + 2
	b := a + 2
	source[a], source[a+1], source[b], source[b+1] = source[b], source[b+1], source[a], source[a+1]
	if err := os.WriteFile(path, source, 0600); err != nil {
		t.Fatal(err)
	}

	ro, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ro.Query("SELECT sequence FROM requests NOT INDEXED ORDER BY rowid")
	if err != nil {
		_ = ro.Close()
		t.Fatal(err)
	}
	var before []int
	for rows.Next() {
		var id int
		if err = rows.Scan(&id); err != nil {
			break
		}
		before = append(before, id)
	}
	if err = errors.Join(err, rows.Err(), rows.Close(), ro.Close()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, []int{1, 3, 2, 4}) {
		t.Fatalf("fixture did not expose a readable out-of-order key: %v", before)
	}

	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureParity(t, db, want)
	if recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != 81 {
		t.Fatal("recovery changed the sequence high-water mark")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
	original := recoveryFixtureOnlyArchive(t, path, source)
	var receipt struct {
		Loss struct {
			Unknown             map[string]bool
			Invalid, Duplicates map[string]uint64
		}
	}
	if err = json.Unmarshal(recoveryFixtureFile(t, filepath.Join(filepath.Dir(original), "verified.json")), &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.Loss.Unknown["requests"] || receipt.Loss.Invalid["requests"] != 0 || receipt.Loss.Duplicates["requests"] != 0 {
		t.Fatal("logical parity did not prove structural completeness, and probe revisits are not invalid/duplicate rows")
	}
	recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
}

func TestSQLiteRecoveryCurrentPolicyRewritesMissingRequestTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	record := recoveryFixtureRecord(4, recoveryFixtureNow)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(recoveryFixtureJSON(t, record), &payload); err != nil {
		t.Fatal(err)
	}
	delete(payload, "requested_at")
	payload["legacy_extra"] = json.RawMessage(`{"keep":"verbatim semantic extension"}`)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, record) // already contains the correct derived aggregate
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=?", recoveryFixtureJSON(t, payload), record.Sequence)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=21")
	})
	recoveryFixtureClose(t, db)
	before := recoveryFixtureStat(t, path)
	original := recoveryFixtureFile(t, path)

	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	if os.SameFile(before, recoveryFixtureStat(t, path)) {
		t.Fatal("current-policy validation silently normalized a row only in memory")
	}
	var raw []byte
	if err := db.QueryRow("SELECT payload FROM requests WHERE sequence=4").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var actual map[string]json.RawMessage
	if err := json.Unmarshal(raw, &actual); err != nil {
		t.Fatal(err)
	}
	var stamp time.Time
	if err := json.Unmarshal(actual["requested_at"], &stamp); err != nil || !stamp.Equal(record.RequestedAt) || !bytes.Equal(actual["legacy_extra"], payload["legacy_extra"]) {
		t.Fatal("installed payload is not canonical or lost its legacy extension")
	}
	recoveryFixtureParity(t, db, map[int]storedUsageRecord{4: record})
	recoveryFixtureClose(t, db)
	recoveryFixtureOnlyArchive(t, path, original)
	recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
}

func TestSQLiteRecoveryStageRequiresStoredCanonicalTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	r := recoveryFixtureRecord(4, recoveryFixtureNow)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, r)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4")
	})
	recoveryFixtureClose(t, db)
	recoveryFixtureInterrupt(t, path, "ready")
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil {
		t.Fatalf("missing ready marker: %v", err)
	}
	stage := filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
	var raw map[string]json.RawMessage
	if err = json.Unmarshal(recoveryFixtureJSON(t, r), &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "requested_at")
	db, err = sql.Open("sqlite3", sqliteDSN(stage, "DELETE")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, "UPDATE requests SET payload=? WHERE sequence=4", recoveryFixtureJSON(t, raw))
	recoveryFixtureClose(t, db)
	// A logical digest could otherwise match after virtual normalization;
	// installed parity requires the stored payload to be complete.
	op := &recoverOp{id: m.ID, start: time.Now(), attempt: 1}
	if err = verifyRecovered(stage, m.Expected, op); !errors.Is(err, errInvalidSQLiteHistory) {
		t.Fatalf("certified a stage that still required timestamp repair: %v", err)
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
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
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

func TestSQLiteRecoveryRejectsUnprovedStageWithoutChangingEitherSet(t *testing.T) {
	for _, tc := range []struct{ phase, artifact, change string }{
		{"stage-write", ".id", "drop"},
		{"stage-write", ".id", "same-bytes-different-inode"},
		{"stage-write", "", "drop"},
		{"stage-write", "-journal", "add"},
		{"ready", "-journal", "add"},
		{"ready", "-wal", "add"},
		{"ready", "-shm", "add"},
		{"verified", "-journal", "add"},
	} {
		t.Run(tc.phase+"/"+tc.artifact+"/"+tc.change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, false) // healthy upgrade, existing original must not be deleted
			recoveryFixtureClose(t, db)
			recoveryFixtureInterrupt(t, path, tc.phase)
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil || m.Stage == "" {
				t.Fatalf("stage marker not recorded: %v", err)
			}
			dir := recoveryPrivateDir(path, m.ID)
			artifact := filepath.Join(dir, "stage-"+m.Stage) + tc.artifact
			switch tc.change {
			case "drop", "same-bytes-different-inode":
				content := recoveryFixtureFile(t, artifact)
				if err = os.Remove(artifact); err != nil {
					t.Fatal(err)
				}
				if tc.change != "drop" {
					recoveryFixtureWriteNew(t, artifact, content)
				}
			case "add":
				recoveryFixtureWriteNew(t, artifact, []byte("unrecognized disposable stage artifact"))
			}
			type fileSnapshot struct {
				text     []byte
				identity os.FileInfo
			}
			snapshot := func() map[string]fileSnapshot {
				out := map[string]fileSnapshot{
					path:                     {recoveryFixtureFile(t, path), recoveryFixtureStat(t, path)},
					recoveryMarkerName(path): {recoveryFixtureFile(t, recoveryMarkerName(path)), recoveryFixtureStat(t, recoveryMarkerName(path))},
				}
				entries, e := os.ReadDir(dir)
				if e != nil {
					t.Fatal(e)
				}
				for _, entry := range entries {
					p := filepath.Join(dir, entry.Name())
					out[p] = fileSnapshot{recoveryFixtureFile(t, p), recoveryFixtureStat(t, p)}
				}
				return out
			}
			before := snapshot()
			db, err = openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("opened a database with an ambiguous private stage")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("ambiguous stage must block: %v", err)
			}
			after := snapshot()
			if len(after) != len(before) {
				t.Fatal("added or deleted files while the stage was ambiguous")
			}
			for name, old := range before {
				newer, exists := after[name]
				if !exists || !os.SameFile(old.identity, newer.identity) || !bytes.Equal(old.text, newer.text) {
					t.Fatalf("ambiguous resume changed %s", filepath.Base(name))
				}
			}
		})
	}
}
