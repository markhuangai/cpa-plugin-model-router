package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	recoveryFixtureChildEnv     = "MODEL_ROUTER_PRIVATE_RECOVERY_WAL_FIXTURE_CHILD"
	recoveryWALDefaultFixture   = "disposable fixture\n"
	recoveryWALStageFullFixture = "disposable stage-full fixture\n"
	recoveryWALOfflineFixture   = "disposable offline-authority fixture\n"
	recoveryWALTailFixture      = "disposable second WAL transaction fixture\n"
	recoveryWALPartialFixture   = "disposable absent route events fixture\n"
)

// Launch only this disposable writer, then terminate after COMMIT without
// closing SQLite. Normal Close would checkpoint the last connection and
// silently turn a WAL test into a main-file-only test on both Unix and Windows.
func TestSQLiteRecoveryWALWriterProcess(t *testing.T) {
	if os.Getenv(recoveryFixtureChildEnv) != "1" {
		t.Skip("helper for TestSQLiteRecoveryRestart")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(dir), "wal-writer-") {
		t.Fatal("not a disposable writer directory")
	}
	fixture := string(recoveryFixtureFile(t, filepath.Join(dir, "allow-fixture-wal")))
	if fixture != recoveryWALDefaultFixture && fixture != recoveryWALStageFullFixture && fixture != recoveryWALOfflineFixture && fixture != recoveryWALTailFixture && fixture != recoveryWALPartialFixture {
		t.Fatal("not a marked disposable writer directory")
	}
	p := filepath.Join(dir, "usage.sqlite")
	db, err := sql.Open("sqlite3", sqliteDSN(p, "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	recoveryFixtureExec(t, db, "PRAGMA wal_autocheckpoint=0")
	var busy, log, checkpointed int
	if err = db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("establish main-only template: %d %v", busy, err)
	}
	stamp := recoveryFixtureNow
	if fixture == recoveryWALOfflineFixture || fixture == recoveryWALPartialFixture {
		stamp = time.Now().UTC()
	}
	cutoff := usageRetentionCutoff(stamp)
	if fixture == recoveryWALOfflineFixture || fixture == recoveryWALPartialFixture {
		cutoff = cutoff.Add(time.Hour)
	}
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(3, cutoff))
		if fixture == recoveryWALStageFullFixture {
			// Keep this origin healthy; only the destination will run out
			// of pages, and retry must keep its entire committed history.
			recoveryFixturePut(t, tx, recoveryFixtureStageOverflowRecord())
		} else if fixture == recoveryWALPartialFixture {
			record := recoveryFixtureRecord(7, stamp.Add(-time.Minute))
			recoveryFixturePut(t, tx, record)
			recoveryFixtureOperation(t, tx, record)
			recoveryFixtureExec(t, tx, "DROP TABLE route_activity_events")
			recoveryFixtureExec(t, tx, "UPDATE store_state SET prices_json=?, preferences_json=?",
				[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs)
		} else {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(7, stamp.Add(-time.Minute)))
			recoveryFixturePut(t, tx, recoveryFixtureRecord(11, stamp))
			// This history-only semantic defect makes the original eligible
			// for quarantine, letting the parent verify the exact WAL contents.
			recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=11", []byte("not-json"))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=81")
	})
	if fixture == recoveryWALTailFixture {
		// A separately committed transaction provides a real checksummed
		// prefix plus a next transaction with both data and commit frames.
		recoveryFixtureTx(t, db, func(tx *sql.Tx) {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(100, stamp))
			recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=100")
		})
	}
	os.Exit(0)
}

type recoveryFixtureWalSet struct{ main, wal, shm []byte }

func recoveryFixtureMakeWAL(t *testing.T) recoveryFixtureWalSet {
	t.Helper()
	return recoveryFixtureMakeWALFixture(t, recoveryWALDefaultFixture)
}

func recoveryFixtureMakeWALFixture(t *testing.T, fixture string) recoveryFixtureWalSet {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "wal-writer-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "usage.sqlite")
	if fixture == recoveryWALPartialFixture {
		// The exact old release includes all four route tables and no new
		// policy column. Partial absence is committed ONLY in the child WAL.
		db, err := sql.Open("sqlite3", sqliteDSN(path, "DELETE"))
		if err != nil {
			t.Fatal(err)
		}
		recoveryFixtureExec(t, db, releasedPreActivityFixtureDDL)
		recoveryFixtureExec(t, db, releasedActivityFixtureDDL)
		recoveryFixtureExec(t, db, "INSERT INTO store_state(id,storage_schema_version,next_sequence) VALUES(1,1,0)")
		recoveryFixtureClose(t, db)
	} else {
		db := recoveryFixtureNew(t, path, false)
		recoveryFixtureClose(t, db)
	}
	recoveryFixtureWriteNew(t, filepath.Join(dir, "allow-fixture-wal"), []byte(fixture))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSQLiteRecoveryWALWriterProcess$", "-test.count=1")
	cmd.Dir = dir
	cmd.Env = append(recoveryFixtureChildEnvironment(t), recoveryFixtureChildEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("disposable WAL writer: %v\n%s", err, out)
	}
	set := recoveryFixtureWalSet{recoveryFixtureFile(t, path), recoveryFixtureFile(t, path+"-wal"), recoveryFixtureFile(t, path+"-shm")}
	if len(set.wal) <= 32 || len(set.shm) == 0 {
		t.Fatal("missing committed WAL frames or transient SHM")
	}
	// Prove that reading just the main could not possibly satisfy the tests.
	mainOnly := filepath.Join(t.TempDir(), "without-wal.sqlite")
	recoveryFixtureWriteNew(t, mainOnly, set.main)
	ro, err := sql.Open("sqlite3", sqliteReadOnlyDSN(mainOnly))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, ro)
	if recoveryFixtureInt(t, ro, "SELECT COUNT(*) FROM requests") != 0 || recoveryFixtureInt(t, ro, "SELECT next_sequence FROM store_state") != 0 {
		t.Fatal("payload/high-water mark unexpectedly reached the closed main")
	}
	if fixture == recoveryWALPartialFixture &&
		recoveryFixtureInt(t, ro, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_events'") != 1 {
		t.Fatal("partial history must be absent only on the WAL-aware view")
	}
	return set
}
func (s recoveryFixtureWalSet) install(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	recoveryFixtureWriteNew(t, path, s.main)
	recoveryFixtureWriteNew(t, path+"-wal", s.wal)
	recoveryFixtureWriteNew(t, path+"-shm", s.shm)
	return path
}
func recoveryFixtureInterrupt(t *testing.T, path, phase string) {
	t.Helper()
	stop := fmt.Errorf("synthetic interruption after %s", phase)
	hit := false
	db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, func(p string) error {
		if p == phase {
			hit = true
			return stop
		}
		return nil
	})
	if db != nil {
		recoveryFixtureClose(t, db)
		t.Fatal("interrupted open returned a usable handle")
	}
	if !hit || !errors.Is(err, stop) {
		t.Fatalf("did not stop at %s: %v", phase, err)
	}
}
func TestSQLiteRecoveryRestart(t *testing.T) {
	set := recoveryFixtureMakeWAL(t)
	for _, phase := range []string{"copying", "ready", "moved-main", "moved-wal", "moved-shm", "installed", "verified"} {
		t.Run(phase, func(t *testing.T) {
			path := set.install(t)
			recoveryFixtureInterrupt(t, path, phase)
			// Advancing by one minute would discard seq=3 if a restarted
			// transaction recomputed its cutoff instead of using the marker.
			later := recoveryFixtureNow.Add(time.Minute)
			db := recoveryFixtureVerified(t, path, later)
			recoveryFixtureParity(t, db, map[int]storedUsageRecord{
				3: recoveryFixtureRecord(3, recoveryFixtureNow.Add(-30*24*time.Hour)), 7: recoveryFixtureRecord(7, recoveryFixtureNow.Add(-time.Minute)),
			})
			if recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != 81 {
				t.Fatal("lost WAL-only sequence high-water mark")
			}
			recoveryFixtureIntegrity(t, db)
			recoveryFixtureClose(t, db)
			original := recoveryFixtureOnlyArchive(t, path, set.main)
			oldWal := original + "-wal"
			if sha256.Sum256(recoveryFixtureFile(t, oldWal)) != sha256.Sum256(set.wal) {
				t.Fatal("lost or changed committed WAL in quarantined source")
			}
			if runtime.GOOS != "windows" && recoveryFixtureStat(t, oldWal).Mode().Perm()&0077 != 0 {
				t.Fatal("quarantined WAL is not private")
			}
			recoveryFixtureNoSecondCopy(t, path, later)
		})
	}
	t.Run("reject-unrelated-live-main", func(t *testing.T) {
		path := set.install(t)
		recoveryFixtureInterrupt(t, path, "moved-main")
		outsider := []byte("unrelated disposable file occupying the primary name\n")
		recoveryFixtureWriteNew(t, path, outsider)
		backup := recoveryFixtureOnlyArchive(t, path, set.main)
		ownDir := filepath.Dir(backup)
		entries, err := os.ReadDir(ownDir)
		if err != nil {
			t.Fatal(err)
		}
		stageFiles := map[string][32]byte{}
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), "stage-") {
				n := filepath.Join(ownDir, e.Name())
				stageFiles[n] = sha256.Sum256(recoveryFixtureFile(t, n))
			}
		}
		if len(stageFiles) == 0 {
			t.Fatal("no staged file found at moved-main checkpoint")
		}
		db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
		if db != nil {
			recoveryFixtureClose(t, db)
			t.Fatal("served unverified primary")
		}
		if err == nil {
			t.Fatal("accepted unrelated primary")
		}
		if !bytes.Equal(recoveryFixtureFile(t, path), outsider) || !bytes.Equal(recoveryFixtureFile(t, backup), set.main) || !bytes.Equal(recoveryFixtureFile(t, path+"-wal"), set.wal) {
			t.Fatal("ambiguous restart changed an original or unrelated file")
		}
		for p, h := range stageFiles {
			if sha256.Sum256(recoveryFixtureFile(t, p)) != h {
				t.Fatal("ambiguous restart changed staged bytes")
			}
		}
	})

	t.Run("foreign-wal-after-installed", func(t *testing.T) {
		path := set.install(t)
		recoveryFixtureInterrupt(t, path, "installed")
		archive := recoveryFixtureOnlyArchive(t, path, set.main)
		// Use nonempty committed frames from another disposable SQLite
		// instance, not a zero-length sidecar SQLite could silently ignore.
		foreign := recoveryFixtureMakeWAL(t).wal
		if bytes.Equal(foreign, set.wal) {
			t.Fatal("expected a separate WAL incarnation")
		}
		recoveryFixtureWriteNew(t, path+"-wal", foreign)
		primary := recoveryFixtureStat(t, path)
		originalDir := filepath.Dir(archive)
		before := map[string][]byte{
			path:                     recoveryFixtureFile(t, path),
			path + "-wal":            foreign,
			recoveryMarkerName(path): recoveryFixtureFile(t, recoveryMarkerName(path)),
		}
		entries, err := os.ReadDir(originalDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := filepath.Join(originalDir, e.Name())
			before[name] = recoveryFixtureFile(t, name)
		}
		db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
		if db != nil {
			recoveryFixtureClose(t, db)
			t.Fatal("served installed primary with an unclaimed WAL")
		}
		if err == nil {
			t.Fatal("accepted unclaimed WAL during installed-phase resume")
		}
		if !os.SameFile(primary, recoveryFixtureStat(t, path)) {
			t.Fatal("rejected recovery changed the installed file identity")
		}
		for name, original := range before {
			if !bytes.Equal(recoveryFixtureFile(t, name), original) {
				t.Fatalf("rejected recovery changed %s", filepath.Base(name))
			}
		}
		remaining, err := os.ReadDir(originalDir)
		if err != nil || len(remaining) != len(entries) {
			t.Fatalf("rejected recovery changed private siblings: %v", err)
		}
		if _, err := os.Lstat(path + "-shm"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected recovery attached the unclaimed WAL: %v", err)
		}
	})
	t.Run("altered-installed-content", func(t *testing.T) {
		path := set.install(t)
		recoveryFixtureInterrupt(t, path, "installed")
		// The change preserves IDs, byte type, timestamps, counts, minutes
		// and FK integrity. Only independent content parity detects it.
		installed, err := sql.Open("sqlite3", sqliteDSN(path, "DELETE")+"&mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		var r storedUsageRecord
		if err = installed.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&raw); err != nil {
			installed.Close()
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, &r); err != nil {
			installed.Close()
			t.Fatal(err)
		}
		r.MaskedAPIKey = "different disposable test value"
		recoveryFixtureExec(t, installed, "UPDATE requests SET payload=? WHERE sequence=7", recoveryFixtureJSON(t, r))
		recoveryFixtureClose(t, installed)
		db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
		if db != nil {
			recoveryFixtureClose(t, db)
			t.Fatal("served altered staged content")
		}
		if err == nil {
			t.Fatal("installed content drift passed parity")
		}
		orig := recoveryFixtureOnlyArchive(t, path, set.main)
		if !bytes.Equal(recoveryFixtureFile(t, orig+"-wal"), set.wal) {
			t.Fatal("changed original WAL after rejected installed parity")
		}
	})
	t.Run("different-WAL-same-main", func(t *testing.T) {
		path := set.install(t)
		recoveryFixtureInterrupt(t, path, "ready")
		// Same file name, inode and length; different source contents.
		wal := append([]byte(nil), set.wal...)
		wal[len(wal)-1] ^= 1
		if err := os.WriteFile(path+"-wal", wal, 0600); err != nil {
			t.Fatal(err)
		}
		moved := false
		db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, func(p string) error {
			if p == "moved-main" || p == "installed" {
				moved = true
			}
			return nil
		})
		if db != nil {
			recoveryFixtureClose(t, db)
			t.Fatal("served DB with mismatched source WAL")
		}
		if err == nil || moved {
			t.Fatalf("did not stop before promotion on WAL identity mismatch: %v", err)
		}
		if !bytes.Equal(recoveryFixtureFile(t, path), set.main) || !bytes.Equal(recoveryFixtureFile(t, path+"-wal"), wal) {
			t.Fatal("changed original set on ambiguous WAL")
		}
	})
}
func TestSQLiteRecoveryStrandedSidecarIsNotNewStore(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.sqlite")
			b := []byte("unclaimed disposable sibling")
			recoveryFixtureWriteNew(t, path+suffix, b)
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if db != nil {
				recoveryFixtureClose(t, db)
				t.Fatal("created database against unknown sibling")
			}
			if err == nil {
				t.Fatal("accepted unclaimed SQLite sibling")
			}
			if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("primary unexpectedly exists: %v", err)
			}
			if !bytes.Equal(recoveryFixtureFile(t, path+suffix), b) {
				t.Fatal("modified unknown sibling")
			}
		})
	}
}
