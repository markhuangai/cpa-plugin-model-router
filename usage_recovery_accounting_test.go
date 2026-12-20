package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

func TestSQLiteVerifiedRecoveryNeverInfersAccountingZeros(t *testing.T) {
	f := emptyImportFixture(t)
	path, db := f.path, f.db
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
	u, snapshot := detachedImportFixture(t, f)
	original := recoveryFixtureFile(t, path)
	identity := recoveryFixtureStat(t, path)
	s, err := openUsageStore(path, 365)
	if s != nil {
		_ = s.Close()
		t.Fatal("ordinary read verification inferred accounting or a timestamp")
	}
	if !errors.Is(err, errLegacyImport) || !os.SameFile(identity, recoveryFixtureStat(t, path)) ||
		!bytes.Equal(original, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatalf("ordinary verification did not preserve the malformed history: %v", err)
	}
	m, err := u.buildImport(t.Context(), snapshot, time.Now().UTC(), u.id, 1)
	if err != nil {
		t.Fatal(err)
	}
	s, err = openUsageStore(m.Destination, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests") != 2 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=1 AND payload=?", recoveryFixtureJSON(t, row(1))) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", opaque) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 31 ||
		recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates") != 2 ||
		recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates") != 0 {
		t.Fatal("valid explicit zero, raw extension or sequence was changed, or invalid rows were counted as success")
	}
	if m.Skipped["requests"] != 5 {
		t.Fatal("incorrect invalid accounting count", m.Skipped)
	}
	recoveryFixtureIntegrity(t, s.db)
}

func emptyImportFixture(t *testing.T) releasedUsageFixture {
	t.Helper()
	f := seedReleasedUsageFixture(t, "v0.7.1")
	recoveryFixtureExec(t, f.db, "DELETE FROM route_activity;DELETE FROM requests;DELETE FROM minute_aggregates")
	return f
}
