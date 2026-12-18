package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteRecoveryRefusesMissingPrimaryWithVerifiedPriorUse(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "usage.sqlite")
	db := recoveryFixtureNew(t, path, true)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for id := 1; id <= 2; id++ {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(id, recoveryFixtureNow))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=2")
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload='synthetic malformed history' WHERE sequence=2")
	})
	recoveryFixtureClose(t, db)
	corrupt := recoveryFixtureFile(t, path)
	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	if got := recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=1"); got != 1 {
		t.Fatal("the fixture did not produce a working verified replacement")
	}
	recoveryFixtureClose(t, db)
	archive := recoveryFixtureOnlyArchive(t, path, corrupt)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
	if err != nil || receipt == nil || receipt.Phase != "verified" || !receipt.Damaged {
		t.Fatalf("fixture lacks a real verified private quarantine: %v", err)
	}
	for _, name := range []string{recoveryMarkerName(path), path + "-wal", path + "-shm", path + "-journal"} {
		if _, err = os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture did not close the original active file set: %v", err)
		}
	}
	if err = os.Rename(path, filepath.Join(root, "operator-moved-current.sqlite")); err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryFiles(t, root)
	db, err = openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
	if db != nil {
		recoveryFixtureClose(t, db)
		t.Fatal("opening silently reset the missing active database")
	}
	if !errors.Is(err, errRecoveryIdentity) {
		t.Fatalf("prior use did not block initial file creation: %v", err)
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused open nevertheless installed or created a primary")
	}
	assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, root))

	// Another never-used basename in the same directory has no associated
	// recovery receipt and follows the ordinary new-store path.
	fresh := filepath.Join(root, "fresh.sqlite")
	db = recoveryFixtureVerified(t, fresh, recoveryFixtureNow)
	if recoveryFixtureInt(t, db, "SELECT retention_policy_version FROM store_state WHERE id=1") != recoveryPolicyVersion ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("clean first use did not create an empty current-policy database")
	}
	recoveryFixtureIntegrity(t, db)
	recoveryFixtureClose(t, db)
}

func TestSQLiteMissingPrimaryCaseAliasRefusesOnlyWhenFilesystemAgrees(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previous.sqlite")
	db := recoveryFixtureNew(t, path, true)
	recoveryFixtureExec(t, db, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(8,?,?)", recoveryFixtureNow.UnixNano(), []byte("bad-disposable-json"))
	recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=8")
	recoveryFixtureClose(t, db)
	primary := recoveryFixtureFile(t, path)
	db = recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureClose(t, db)
	archive := filepath.Dir(recoveryFixtureOnlyArchive(t, path, primary))
	suffix := strings.TrimPrefix(filepath.Base(archive), filepath.Base(path))
	alias := filepath.Join(dir, "PREVIOUS.SQLITE")
	aliasArchive := alias + suffix
	same, statErr := os.Lstat(aliasArchive)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal(statErr)
	}
	filesystemAlias := statErr == nil && os.SameFile(same, recoveryFixtureStat(t, archive))
	if statErr == nil && !filesystemAlias {
		t.Fatal("unexpected preexisting synthetic alternate archive")
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	s, err := openUsageStore(alias, 30)
	if filesystemAlias {
		if s != nil {
			_ = s.Close()
			t.Fatal("case variant silently initialized the missing previously used SQLite store")
		}
		if !errors.Is(err, errRecoveryIdentity) {
			t.Fatalf("case-alias identity refusal: %v", err)
		}
		if err = absentRecoveryFile(path); err != nil {
			t.Fatal("absent main was recreated under its alias", err)
		}
	} else {
		if err != nil {
			t.Fatalf("truly distinct case-sensitive spelling was unnecessarily refused: %v", err)
		}
		defer s.Close()
		if recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM requests") != 0 {
			t.Fatal("fresh independent path inherited another store")
		}
	}
	if got := recoveryFixtureOnlyArchive(t, path, primary); filepath.Dir(got) != archive {
		t.Fatal("quarantine was touched")
	}
}
