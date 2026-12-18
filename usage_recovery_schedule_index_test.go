package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestSQLiteOfflineScheduledStoreRepairsOnlyKnownMissingIndexes(t *testing.T) {
	for _, tc := range []struct {
		name, index, otherSQL string
	}{
		{"released-core-index", "requests_requested_at_sequence", ""},
		{"previously-adopted-sequence-index", "route_activity_usage_sequence", ""},
		{"invalid-day", "requests_requested_at_sequence", "UPDATE usage_retention_schedule SET completed_utc_day='invalid-day'"},
		{"unrecognized-scheduler-ddl", "requests_requested_at_sequence", "ALTER TABLE usage_retention_schedule ADD COLUMN unexpected TEXT"},
		{"missing-activity-table", "requests_requested_at_sequence", "DROP TABLE route_activity_events"},
		{"missing-primary-key", "requests_requested_at_sequence", "DROP TABLE route_activity_owners;CREATE TABLE route_activity_owners(id TEXT, heartbeat_ns INTEGER NOT NULL)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stock := seedReleasedUsageFixture(t, "v0.7.1")
			serving, err := openUsageStore(stock.path, 365)
			if err != nil {
				t.Fatal("the intact base fixture failed ordinary compatibility", err)
			}
			t.Cleanup(func() { _ = serving.Close() })
			h := serving.current.Load()
			h.maintenance.stopAndWait()
			recoveryFixtureClose(t, stock.db)
			now := time.Now().UTC()
			day := now.Format(time.DateOnly)
			if recoveryFixtureInt(t, h.db, "SELECT count(*) FROM pragma_table_info('store_state') WHERE name='retention_policy_version'") != 0 ||
				recoveryFixtureInt(t, h.db, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_usage_sequence'") != 1 {
				t.Fatal("fixture must start with the real additive index while physical adoption is pending")
			}
			assertScheduledRetentionDay(t, h.db, "")
			pass := newRetentionPass(h.db, now, "disposable-schedule-index-fixture")
			if err := pass.runScheduled(t.Context(), h.path, h.file); err != nil {
				t.Fatal("the current nightly path did not create its verified UTC day", err)
			}
			assertScheduledRetentionDay(t, h.db, day)
			recoveryFixtureExec(t, h.db, "DROP INDEX "+tc.index)
			if tc.otherSQL != "" {
				recoveryFixtureExec(t, h.db, tc.otherSQL)
			}
			checkpointFixtureForOfflineCopy(t, h.db)
			if err := serving.Close(); err != nil {
				t.Fatal(err)
			}

			path := rollbackCopyFromCheckpointedWALFixture(t, stock.path)
			dir := filepath.Dir(path)
			original, identity := recoveryFixtureFile(t, path), recoveryFixtureStat(t, path)
			old := snapshotRecoveryFiles(t, dir)
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("ordinary open must not adopt the incomplete scheduled schema")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("wrong ordinary refusal for incomplete scheduled schema: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			delete(after, path+usageLockSuffix)
			delete(after, path+usageOpenGateSuffix)
			assertRecoveryFilesUnchanged(t, old, after)

			prepareOfflineRecoveryFixture(t, path)
			before := snapshotRecoveryFiles(t, dir)
			s, err = openUsageStore(path, 30)
			if tc.otherSQL != "" {
				if s != nil {
					_ = s.Close()
					t.Fatal("authorized copy must not guess or reconstruct critical scheduler/schema state")
				}
				if !errors.Is(err, errCriticalSQLiteState) {
					t.Fatalf("wrong offline critical-state refusal: %v", err)
				}
				assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, dir))
				return
			}
			if err != nil {
				t.Fatal("recoverable derived index omission failed the authorized copy", err)
			}
			defer s.Close()
			assertScheduledRetentionDay(t, s.db, day)
			recoveryFixtureIntegrity(t, s.db)
			if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", stock.record) != 1 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 ||
				recoveryFixtureInt(t, s.db, "SELECT retention_policy_version=? AND next_sequence=27 AND prices_json IS ? AND preferences_json IS ? FROM store_state",
					recoveryPolicyVersion, []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name=?", tc.index) != 1 ||
				absentRecoveryFile(path+retentionScheduleSuffix) != nil {
				t.Fatal("offline rebuild lost schedule/usage/settings, failed the derived index, or ran a new scheduled pass")
			}
			archive := recoveryFixtureOnlyArchive(t, path, original)
			receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
			if err != nil || receipt == nil || !receipt.Damaged || len(receipt.Loss.Unknown) != 0 ||
				!slices.Equal(receipt.Loss.MissingIndexes, []string{tc.index}) ||
				!os.SameFile(identity, recoveryFixtureStat(t, archive)) {
				t.Fatalf("missing-derived-index evidence or the exact original was lost: %v", err)
			}
		})
	}
}
