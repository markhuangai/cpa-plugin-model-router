package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteVerifiedRecoveryNeverInfersAccountingZeros(t *testing.T) {
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "explicit-accounting.sqlite")
	db := recoveryFixtureNew(t, path, false)
	stamp := time.Now().UTC().Add(-time.Hour)
	// All true zero values are explicit on these released-shaped detail
	// rows; only the injected members below make some unverifiable.
	row := func(id uint64) storedUsageRecord {
		return storedUsageRecord{Sequence: id, RequestedAt: stamp, Attribution: attributionDirect}
	}
	var opaque []byte
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for id := uint64(1); id <= 7; id++ {
			recoveryFixturePut(t, tx, row(id))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=31")
		mutations := map[uint64]func(map[string]json.RawMessage){
			2: func(p map[string]json.RawMessage) { delete(p, "failed") },
			3: func(p map[string]json.RawMessage) { p["total_tokens"] = []byte("null") },
			4: func(p map[string]json.RawMessage) { delete(p, "requested_at") },
			5: func(p map[string]json.RawMessage) { p["requested_at"] = []byte("null") },
			6: func(p map[string]json.RawMessage) { p["TOTAL_TOKENS"] = []byte("0") },
			7: func(p map[string]json.RawMessage) { p["Opaque_Future_Tag"] = []byte(`{"kind":"synthetic"}`) },
		}
		for id, change := range mutations {
			fields, ok := recoveryJSONMembers(recoveryFixtureJSON(t, row(id)))
			if !ok {
				t.Fatal("could not decode synthetic row")
			}
			change(fields)
			raw := recoveryFixtureJSON(t, fields)
			if id == 7 {
				opaque = raw
			}
			recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=?", raw, id)
		}
	})
	recoveryFixtureClose(t, db)
	original := recoveryFixtureFile(t, path)
	identity := recoveryFixtureStat(t, path)
	s, err := openUsageStore(path, 365)
	if s != nil {
		_ = s.Close()
		t.Fatal("ordinary read verification inferred accounting or a timestamp")
	}
	if !errors.Is(err, errRecoveryOfflineRequired) || !os.SameFile(identity, recoveryFixtureStat(t, path)) ||
		!bytes.Equal(original, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatalf("ordinary verification did not preserve the malformed history: %v", err)
	}
	prepareOfflineRecoveryFixture(t, path)
	s, err = openUsageStore(path, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests") != 3 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=1 AND payload=?", recoveryFixtureJSON(t, row(1))) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", opaque) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 31 ||
		recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates") != 3 ||
		recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates") != 0 {
		t.Fatal("valid explicit zero, raw extension or sequence was changed, or invalid rows were counted as success")
	}
	var raw []byte
	if err = s.db.QueryRow("SELECT payload FROM requests WHERE sequence=4").Scan(&raw); err != nil {
		t.Fatal("genuinely absent legacy timestamp was not restored from its exact SQL instant", err)
	}
	var restored storedUsageRecord
	if _, ok := decodeRecoveryRequest(raw, &restored, false, false); !ok || !restored.RequestedAt.Equal(stamp) {
		t.Fatal("installed row still requires normalization")
	}
	archive := recoveryFixtureOnlyArchive(t, path, original)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
	if err != nil || receipt == nil || !receipt.Damaged || receipt.Loss.Invalid["requests"] != 4 || receipt.Loss.Unknown["requests"] {
		t.Fatalf("copy did not distinguish known invalid primary rows from unknown loss: %v", err)
	}
	recoveryFixtureIntegrity(t, s.db)
}

func TestSQLiteStagedAndVerifiedInstalledAccountingDoesNotInferZeros(t *testing.T) {
	for _, phase := range []string{"ready", "verified"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "staged-accounting.sqlite")
			db := recoveryFixtureNew(t, path, false)
			r := storedUsageRecord{Sequence: 4, RequestedAt: time.Now().UTC().Add(-time.Hour), Attribution: attributionDirect}
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=10")
			})
			recoveryFixtureClose(t, db)
			openAuthorizedOfflineUntil(t, path, phase)
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil {
				t.Fatal("missing exact rehearsal manifest", err)
			}
			target := path
			if phase == "ready" {
				target = filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
			}
			db, err = sql.Open("sqlite3", sqliteDSN(target, "")+"&mode=rw")
			if err != nil {
				t.Fatal(err)
			}
			// The numeric rollup and primary-row digest would not change
			// if the missing aggregate field were defaulted to zero.
			recoveryFixtureExec(t, db, `UPDATE minute_aggregates SET payload=CAST(json_set(payload,'$.failed_requests',NULL) AS BLOB)`)
			recoveryFixtureIntegrity(t, db)
			recoveryFixtureClose(t, db)
			op := &recoverOp{id: m.ID, start: time.Now(), attempt: 1}
			if phase == "ready" {
				err = verifyRecovered(target, m.Expected, op)
			} else {
				err = verifyClosedRecoveryMain(target, m.Expected, op)
			}
			if !errors.Is(err, errInvalidSQLiteHistory) {
				t.Fatalf("certified a %s copy with an assumed zero: %v", phase, err)
			}
		})
	}
}
