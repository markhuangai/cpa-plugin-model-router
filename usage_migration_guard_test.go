package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Build a pre-upgrade v1 marker independently of the current publisher.
func writeMigrationMarker(path string, m legacyMigrationMarker) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

func copyingLegacyFixture(t *testing.T, db string) legacyMigrationMarker {
	t.Helper()
	m := legacyMigrationMarker{Version: 1, Phase: "copying"}
	if err := setMigrationSourceFingerprint(db, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLegacyMigrationRefusesUnownedMarkerTemporaryFile(t *testing.T) {
	for _, alias := range []bool{false, true} {
		name := "regular"
		if alias {
			name = "hardlink"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			writeLegacyUsageDatabase(t, path)
			markerPath := path + ".migration-v1.json"
			tmp := markerPath + ".tmp"
			foreign := filepath.Join(dir, "operator-file")
			recoveryFixtureWriteNew(t, foreign, []byte("external bytes"))
			if alias {
				if err := os.Link(foreign, tmp); err != nil {
					t.Fatal(err)
				}
			} else {
				recoveryFixtureWriteNew(t, tmp, []byte("unowned temporary bytes"))
			}
			before := snapshotRecoveryFiles(t, dir)
			m := copyingLegacyFixture(t, path)
			if err := m.save(markerPath); err == nil {
				t.Fatal("marker publisher reused an occupied temporary name")
			}
			if err := migrateLegacyBbolt(path); err == nil {
				t.Fatal("migration did not stop on an occupied temporary name")
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, dir))
		})
	}
}

func TestCopyingLegacyMigrationNeverReusesAStage(t *testing.T) {
	for _, kind := range []string{"unknown", "sqlite", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			writeLegacyUsageDatabase(t, path)
			stage, journal := path+".sqlite-v1.migrating", path+".migration-v1.json"
			m := copyingLegacyFixture(t, path)
			if err := writeMigrationMarker(journal, m); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "unknown":
				recoveryFixtureWriteNew(t, stage, []byte("not created by this migration"))
			case "sqlite":
				if _, err := importLegacyBbolt(path, stage); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				foreign := filepath.Join(dir, "unrelated-backup")
				recoveryFixtureWriteNew(t, foreign, []byte("independent bytes"))
				if err := os.Link(foreign, stage); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotRecoveryFiles(t, dir)
			if _, err := importLegacyBbolt(path, stage); err == nil {
				t.Fatal("importer reused an existing stage")
			}
			if err := migrateLegacyBbolt(path); err == nil {
				t.Fatal("copying marker authorized an unproven stage")
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, dir))
		})
	}
}

func TestLegacyMarkerRequiresOriginalInodeAndExactBytes(t *testing.T) {
	for _, kind := range []string{"changed-bytes", "same-bytes-new-inode", "added-link"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			writeLegacyUsageDatabase(t, path)
			journal := path + ".migration-v1.json"
			m := copyingLegacyFixture(t, path)
			if err := writeMigrationMarker(journal, m); err != nil {
				t.Fatal(err)
			}
			seen, err := readMigrationMarker(journal)
			if err != nil || seen == nil {
				t.Fatalf("read valid v1 marker: %v", err)
			}
			raw := recoveryFixtureFile(t, journal)
			switch kind {
			case "changed-bytes":
				if err := os.WriteFile(journal, append(raw, '\n'), 0600); err != nil {
					t.Fatal(err)
				}
			case "same-bytes-new-inode":
				if err := os.Rename(journal, journal+".kept"); err != nil {
					t.Fatal(err)
				}
				recoveryFixtureWriteNew(t, journal, raw)
			case "added-link":
				if err := os.Link(journal, journal+".kept"); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotRecoveryFiles(t, dir)
			if err := seen.save(journal); !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("stale update did not fail closed: %v", err)
			}
			if err := seen.remove(journal); !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("stale removal did not fail closed: %v", err)
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, dir))
		})
	}
}

func TestLegacyMarkerBoundsAndRejectsNonRegularEntries(t *testing.T) {
	for _, kind := range []string{"oversized", "directory", "dangling-symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			raw, _, _, _ := writeLegacyUsageDatabase(t, path)
			name := path + ".migration-v1.json"
			switch kind {
			case "oversized":
				recoveryFixtureWriteNew(t, name, bytes.Repeat([]byte(" "), legacyMarkerLimit+1))
			case "directory":
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			case "dangling-symlink":
				if err := os.Symlink(filepath.Join(dir, "missing"), name); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			store, err := openUsageStore(path)
			if store != nil {
				_ = store.Close()
				t.Fatal("store accepted an unowned v1 marker")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("marker did not block at admission: %v", err)
			}
			if !bytes.Equal(raw, recoveryFixtureFile(t, path)) {
				t.Fatal("original changed after marker refusal")
			}
			if _, err := os.Lstat(name); err != nil {
				t.Fatalf("unowned marker entry disappeared: %v", err)
			}
		})
	}
}

func TestLegacyMigrationResumesVerifiableV1Phases(t *testing.T) {
	for _, state := range []string{"copying-no-stage", "ready-staged", "ready-installed", "backed_up-staged", "backed_up-installed", "installed"} {
		t.Run(state, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.db")
			raw, _, _, _ := writeLegacyUsageDatabase(t, path)
			m := copyingLegacyFixture(t, path)
			stage, backup := path+".sqlite-v1.migrating", path+".bbolt-v1.bak"
			if state != "copying-no-stage" {
				stats, err := importLegacyBbolt(path, stage)
				if err != nil {
					t.Fatal(err)
				}
				m.applyStats(stats)
				m.Phase = "ready"
				if state != "ready-staged" {
					if err := os.Rename(path, backup); err != nil {
						t.Fatal(err)
					}
					m.Phase = "backed_up"
					if state != "backed_up-staged" {
						if err := os.Rename(stage, path); err != nil {
							t.Fatal(err)
						}
						if state == "ready-installed" {
							m.Phase = "ready"
						} else if state == "installed" {
							m.Phase = "installed"
						}
					}
				}
			}
			journal := path + ".migration-v1.json"
			if err := writeMigrationMarker(journal, m); err != nil {
				t.Fatal(err)
			}
			if err := migrateLegacyBbolt(path); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(raw, recoveryFixtureFile(t, backup)) {
				t.Fatal("resumed migration did not retain the original")
			}
			if k, err := usageDatabaseKind(path); err != nil || k != usageDatabaseSQLite {
				t.Fatalf("installed primary: %s, %v", k, err)
			}
			if err := absentRecoveryFile(journal); err != nil {
				t.Fatalf("completed marker still present: %v", err)
			}
		})
	}
}

func TestLegacyMigrationMovesNeverReplaceDestination(t *testing.T) {
	for _, action := range []string{"backup", "install"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			writeLegacyUsageDatabase(t, path)
			m := copyingLegacyFixture(t, path)
			stage, backup := path+".sqlite-v1.migrating", path+".bbolt-v1.bak"
			stats, err := importLegacyBbolt(path, stage)
			if err != nil {
				t.Fatal(err)
			}
			m.applyStats(stats)
			m.Phase = "ready"
			from, to := path, backup
			if action == "install" {
				if err := os.Rename(path, backup); err != nil {
					t.Fatal(err)
				}
				m.Phase = "backed_up"
				from, to = stage, path
			}
			journal := path + ".migration-v1.json"
			if err := writeMigrationMarker(journal, m); err != nil {
				t.Fatal(err)
			}
			seen, err := readMigrationMarker(journal)
			if err != nil || seen == nil {
				t.Fatalf("read valid v1 marker: %v", err)
			}
			recoveryFixtureWriteNew(t, to, []byte("independent destination"))
			before := snapshotRecoveryFiles(t, dir)
			if err := seen.move(journal, from, to, before[from].info); !errors.Is(err, os.ErrExist) || !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("native move did not refuse an occupied destination: %v", err)
			}
			assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, dir))

			if err := os.Rename(to, to+".preserved"); err != nil {
				t.Fatal(err)
			}
			if err := seen.move(journal, from, to, before[from].info); err != nil {
				t.Fatalf("native move into a missing destination: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			before[to+".preserved"], before[to] = before[to], before[from]
			delete(before, from)
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}
