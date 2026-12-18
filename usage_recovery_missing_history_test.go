package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSQLiteOfflinePartialLegacySchemaPreservesArchivedSet(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALPartialFixture)
	for _, phase := range []string{"ready", "installed", "verified"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "partial.sqlite")
			for suffix, raw := range map[string][]byte{"": set.main, "-wal": set.wal, "-shm": set.shm} {
				recoveryFixtureWriteNew(t, path+suffix, raw)
			}
			if err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
				bad, err := recoveryChecks(tx)
				if err != nil || bad {
					t.Fatal("fixture must be physically/FK healthy in its WAL-aware view", err)
				}
				if recoveryFixtureInt(t, tx, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_events'") != 0 ||
					recoveryFixtureInt(t, tx, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 {
					t.Fatal("fixture must prove a structurally healthy WAL with incomplete routing history")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			s, err := openUsageStore(path, 365)
			if s != nil {
				_ = s.Close()
				t.Fatal("partial released activity schema was silently admitted")
			}
			if !errors.Is(err, errRecoveryOfflineRequired) || len(recoveryFixtureArchives(t, path)) != 0 ||
				!bytes.Equal(set.main, recoveryFixtureFile(t, path)) || !bytes.Equal(set.wal, recoveryFixtureFile(t, path+"-wal")) {
				t.Fatalf("ordinary refusal changed the authoritative input: %v", err)
			}

			openAuthorizedOfflineUntil(t, path, phase)
			journal, err := readRecoveryMarker(path)
			if err != nil || journal == nil || journal.Phase != phase || !journal.Damaged || !journal.IsolatedCopy ||
				len(journal.Loss.Unknown) != 1 || !journal.Loss.Unknown["route_activity_events"] ||
				journal.Loss.Invalid["route_activity_events"] != 0 || journal.Loss.Orphans["route_activity_events"] != 0 {
				t.Fatalf("missing persisted table-specific unknown-loss evidence in %s: %v", phase, err)
			}
			source := path
			if phase != "ready" {
				source = filepath.Join(recoveryPrivateDir(path, journal.ID), "original")
			}
			var identities [3]os.FileInfo
			for i, suffix := range recoverySuffixes {
				if !journal.Original[i].Present || matchesRecoveryFile(source+suffix, journal.Original[i]) != nil {
					t.Fatalf("missing sealed input for %q at %s", suffix, phase)
				}
				identities[i] = recoveryFixtureStat(t, source+suffix)
			}

			s, err = openUsageStore(path, 365)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence IN (3,7)") != 2 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM route_activity_events") != 0 ||
				recoveryFixtureInt(t, s.db, "SELECT next_sequence=81 AND prices_json=? AND preferences_json=? FROM store_state",
					[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("survivor/settings parity failed or missing events were invented")
			}
			recoveryFixtureIntegrity(t, s.db)
			archive := recoveryFixtureOnlyArchive(t, path, set.main)
			for i, suffix := range recoverySuffixes {
				if matchesRecoveryFile(archive+suffix, journal.Original[i]) != nil ||
					!os.SameFile(identities[i], recoveryFixtureStat(t, archive+suffix)) {
					t.Fatalf("final quarantine changed sealed %q bytes/identity", suffix)
				}
			}
			receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
			if err != nil || receipt == nil || receipt.Phase != "verified" || !receipt.Damaged ||
				len(receipt.Loss.Unknown) != 1 || !receipt.Loss.Unknown["route_activity_events"] ||
				receipt.Loss.Invalid["route_activity_events"] != 0 || absentRecoveryFile(recoveryMarkerName(path)) != nil {
				t.Fatal("unknown-loss classification wasn't preserved by verified resume", err)
			}
		})
	}
}

func TestSQLiteOfflineCompleteReleasedPreActivitySchemaHasNoLoss(t *testing.T) {
	fixture := seedReleasedUsageFixture(t, "v0.5.9")
	checkpointFixtureForOfflineCopy(t, fixture.db)
	recoveryFixtureClose(t, fixture.db)
	copyPath := rollbackCopyFromCheckpointedWALFixture(t, fixture.path)
	original, identity := recoveryFixtureFile(t, copyPath), recoveryFixtureStat(t, copyPath)
	openAuthorizedOfflineUntil(t, copyPath, "ready")
	m, err := readRecoveryMarker(copyPath)
	if err != nil || m == nil || m.Damaged || m.Loss.hasDamage() {
		t.Fatal("exact complete pre-activity schema was falsely marked as damaged", err)
	}
	s, err := openUsageStore(copyPath, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM route_activity_events") != 0 ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence=27 AND prices_json IS ? AND preferences_json IS ? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
		t.Fatal("the resumed early-store upgrade lost data or invented routing history")
	}
	archive := recoveryFixtureOnlyArchive(t, copyPath, original)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
	if err != nil || receipt == nil || receipt.Phase != "verified" || receipt.Damaged ||
		receipt.Loss.hasDamage() || len(receipt.MissingOriginals) != 0 ||
		!os.SameFile(identity, recoveryFixtureStat(t, archive)) ||
		absentRecoveryFile(recoveryMarkerName(copyPath)) != nil {
		t.Fatalf("resume must preserve the exact early-store copy without claiming a loss: %v", err)
	}
	recoveryFixtureIntegrity(t, s.db)
}
