package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type recoveryFixtureIdentity struct {
	info os.FileInfo
	data []byte
}

func snapshotRecoveryFiles(t *testing.T, dir string) map[string]recoveryFixtureIdentity {
	t.Helper()
	out := make(map[string]recoveryFixtureIdentity)
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out[path] = recoveryFixtureIdentity{recoveryFixtureStat(t, path), recoveryFixtureFile(t, path)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func assertRecoveryFilesUnchanged(t *testing.T, before, after map[string]recoveryFixtureIdentity) {
	t.Helper()
	if len(after) != len(before) {
		t.Fatalf("closed recovery set changed size: had %d files, now %d", len(before), len(after))
	}
	for path, want := range before {
		got, ok := after[path]
		if !ok || !os.SameFile(want.info, got.info) || !bytes.Equal(want.data, got.data) {
			t.Fatalf("recovery changed closed fixture file %s", filepath.Base(path))
		}
	}
}

func TestSQLiteRecoveryRefusesUnlistedHardLinksAcrossPhases(t *testing.T) {
	for _, tc := range []struct{ phase, member string }{
		{"stage-write", "stage"}, {"ready", "stage"}, {"moved-main", "original"},
		{"installed", "stage"}, {"verified", "stage"}, {"verified", "original"},
	} {
		t.Run(tc.phase+"/"+tc.member, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			db := recoveryFixtureNew(t, path, false)
			recoveryFixtureClose(t, db)
			recoveryFixtureInterrupt(t, path, tc.phase)
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil || m.Stage == "" {
				t.Fatalf("missing stage marker: %v", err)
			}
			dir := recoveryPrivateDir(path, m.ID)
			member := filepath.Join(dir, "original")
			if tc.member == "stage" {
				member = filepath.Join(dir, "stage-"+m.Stage)
			}
			if tc.phase == "stage-write" {
				// Premature truncation of a nonempty interrupted stage would
				// visibly damage its unrelated backup link.
				if err = os.WriteFile(member, []byte("disposable unfinished stage/independent backup"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			alias := filepath.Join(root, "independent-backup.sqlite")
			if err = os.Link(member, alias); err != nil {
				t.Fatal(err)
			}
			before := snapshotRecoveryFiles(t, root)
			db, err = openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("a legitimate private name hid an additional hard link")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("unexpected classification: %v", err)
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, root))
		})
	}
}

func TestSQLiteRecoveryResumesExactManagedHardLinkTransitions(t *testing.T) {
	for _, tc := range []struct{ phase, group string }{
		{"ready", "original-to-backup"}, {"moved-shm", "stage-to-live"},
	} {
		t.Run(tc.group, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			db := recoveryFixtureNew(t, path, false)
			recoveryFixtureClose(t, db)
			recoveryFixtureInterrupt(t, path, tc.phase)
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil {
				t.Fatalf("missing ready marker: %v", err)
			}
			dir := recoveryPrivateDir(path, m.ID)
			var from, to string
			if tc.phase == "ready" {
				// A crash may fall between the no-clobber link and unlink.
				from, to = path, filepath.Join(dir, "original")
			} else {
				from, to = filepath.Join(dir, "stage-"+m.Stage), path
			}
			if err = os.Link(from, to); err != nil {
				t.Fatal(err)
			}
			db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
			recoveryFixtureIntegrity(t, db)
			recoveryFixtureClose(t, db)
			recoveryFixtureNoSecondCopy(t, path, recoveryFixtureNow)
		})
	}
}

func TestSQLiteRecoveryRejectsUnexpectedSatisfiedStateCascade(t *testing.T) {
	for _, policy := range []int{0, recoveryPolicyVersion} {
		name := "current"
		if policy == 0 {
			name = "first-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				r := recoveryFixtureRecord(4, recoveryFixtureNow.Add(-31*24*time.Hour))
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4,retention_policy_version=?,prices_json=?", policy,
					releasedUsageFixturePrices)
				recoveryFixtureExec(t, tx, `ALTER TABLE store_state RENAME TO old_store_state;
CREATE TABLE store_state (
 id INTEGER PRIMARY KEY CHECK (id=1), storage_schema_version INTEGER NOT NULL,
 next_sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE,
 last_prune_day TEXT, prices_json BLOB, preferences_json BLOB, retention_policy_version INTEGER NOT NULL
);
INSERT INTO store_state SELECT * FROM old_store_state;
DROP TABLE old_store_state;`)
			})
			recoveryFixtureIntegrity(t, db) // the dangerous reference is currently satisfied
			recoveryFixtureClose(t, db)
			saved := snapshotRecoveryFiles(t, root)
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("opened a store whose next prune can delete the price book")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("foreign key did not block before staging/pruning: %v", err)
			}
			assertRecoveryFilesUnchanged(t, saved, snapshotRecoveryFiles(t, root))
		})
	}
}

func TestSQLiteRecoveryLegacyMigrationRejectsUnownedSidecars(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		interrupted  bool
	}{
		{"fresh-wal", "-wal", false}, {"fresh-shm", "-shm", false}, {"interrupted-wal", "-wal", true}, {"interrupted-shm", "-shm", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "usage.sqlite")
			writeLegacyUsageDatabase(t, path)
			if tc.interrupted {
				temporary, backup, markerPath := path+".sqlite-v1.migrating", path+".bbolt-v1.bak", path+".migration-v1.json"
				marker := legacyMigrationMarker{Version: 1, Phase: "copying"}
				if err := setMigrationSourceFingerprint(path, &marker); err != nil {
					t.Fatal(err)
				}
				stats, err := importLegacyBbolt(path, temporary)
				if err != nil {
					t.Fatal(err)
				}
				marker.applyStats(stats)
				marker.Phase = "ready"
				if err = writeMigrationMarker(markerPath, marker); err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(path, backup); err != nil {
					t.Fatal(err)
				}
			}
			recoveryFixtureWriteNew(t, path+tc.suffix, []byte("disposable sidecar not owned by the bbolt migration"))
			saved := snapshotRecoveryFiles(t, root)
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("installed beside an unrelated sidecar")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("not blocked before any rename: %v", err)
			}
			assertRecoveryFilesUnchanged(t, saved, snapshotRecoveryFiles(t, root))
		})
	}
}
