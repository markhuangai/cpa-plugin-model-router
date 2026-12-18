package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSQLiteMissingReleasedIndexKeepsOriginal(t *testing.T) {
	for _, tc := range []struct {
		release, missing string
	}{
		{"v0.5.9", ""},
		{"v0.5.9", "requests_requested_at_sequence"},
		{"v0.5.9", "minute_aggregates_minute"},
		{"v0.7.1", ""},
		{"v0.7.1", "route_activity_start"},
		{"v0.7.1", "route_activity_live"},
	} {
		name := tc.release + "/intact-released-layout"
		if tc.missing != "" {
			name = tc.release + "/missing-" + tc.missing
		}
		t.Run(name, func(t *testing.T) {
			stock := seedReleasedUsageFixture(t, tc.release)
			if tc.missing != "" {
				recoveryFixtureExec(t, stock.db, "DROP INDEX "+tc.missing)
			}
			// The later candidate lookup index was never part of either
			// stock input; an omitted required stock index is different.
			if recoveryFixtureInt(t, stock.db, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_usage_sequence'") != 0 {
				t.Fatal("fixture is not the independently specified stock schema")
			}
			recoveryFixtureIntegrity(t, stock.db)
			checkpointFixtureForOfflineCopy(t, stock.db)
			recoveryFixtureClose(t, stock.db)
			path := rollbackCopyFromCheckpointedWALFixture(t, stock.path)
			original, identity := recoveryFixtureFile(t, path), recoveryFixtureStat(t, path)
			prepareOfflineRecoveryFixture(t, path)
			s, err := openUsageStore(path, 30)
			if err != nil {
				t.Fatal("the verified private rebuild failed", err)
			}
			defer s.Close()
			recoveryFixtureIntegrity(t, s.db)
			var payload []byte
			if err := s.db.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&payload); err != nil || !bytes.Equal(payload, stock.record) ||
				recoveryFixtureInt(t, s.db, "SELECT next_sequence=27 AND prices_json IS ? AND preferences_json IS ? FROM store_state",
					[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatalf("private replacement changed primary usage/settings: %v", err)
			}
			if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM sqlite_schema WHERE name IN ('requests_requested_at_sequence','minute_aggregates_minute','route_activity_start','route_activity_live','route_activity_usage_sequence')") != 5 {
				t.Fatal("replacement is missing a verified current index")
			}
			if tc.missing == "" {
				if len(recoveryFixtureArchives(t, path)) != 0 {
					t.Fatal("the intact released layout was misclassified as index damage")
				}
				return
			}
			archive := recoveryFixtureOnlyArchive(t, path, original)
			receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
			if err != nil || receipt == nil || !receipt.Damaged || len(receipt.Loss.Unknown) != 0 ||
				!slices.Equal(receipt.Loss.MissingIndexes, []string{tc.missing}) ||
				!os.SameFile(identity, recoveryFixtureStat(t, archive)) {
				t.Fatalf("a missing required index did not preserve the source distinctly from row loss: %v", err)
			}
		})
	}
}
