package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func TestSQLiteUninterruptedHealthyOfflineCopyCanFinishCleanup(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "clean-copy.sqlite")
	db := recoveryFixtureNew(t, path, false)
	record := recoveryFixtureRecord(4, time.Now().UTC().Add(-time.Minute))
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, record)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=12,prices_json=?,preferences_json=?",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs)
	})
	recoveryFixtureClose(t, db)
	original := recoveryFixtureStat(t, path)
	prepareOfflineRecoveryFixture(t, path)

	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal("the admitted uninterrupted copy never completed", err)
	}
	defer s.Close()
	recoveryFixtureParity(t, s.db, map[int]storedUsageRecord{4: record})
	recoveryFixtureIntegrity(t, s.db)
	if os.SameFile(original, recoveryFixtureStat(t, path)) ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence=12 AND prices_json IS ? AND preferences_json IS ? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 ||
		absentRecoveryFile(path+offlineRecoverySuffix) != nil || absentRecoveryFile(recoveryMarkerName(path)) != nil {
		t.Fatal("offline adoption did not finish on a verified replacement with the original settings")
	}
	if residue, err := filepath.Glob(path + ".recovery-*"); err != nil || len(residue) != 0 {
		t.Fatalf("the freshly and independently verified healthy working copy was not cleaned up: %v", err)
	}
}

func TestSQLiteReadyStageRequiresFullParityBeforeNamesMove(t *testing.T) {
	for _, kind := range []string{"contradictory-settings-proof", "resealed-altered-request"} {
		t.Run(kind, func(t *testing.T) {
			dir := privateOfflineTestDirectory(t)
			path := filepath.Join(dir, "contradictory-ready.sqlite")
			db := recoveryFixtureNew(t, path, false)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, recoveryFixtureRecord(7, time.Now().UTC().Add(-time.Minute)))
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=12")
			})
			recoveryFixtureClose(t, db)
			openAuthorizedOfflineUntil(t, path, "ready")
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil || m.Phase != "ready" || m.Damaged {
				t.Fatal("fixture must start at a genuine clean ready checkpoint", err)
			}
			stage := filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
			if err = confirmedRecoveryLinks(stage, stage+".id"); err != nil {
				t.Fatal("fixture must still have its stage witness", err)
			}
			switch kind {
			case "contradictory-settings-proof":
				// Keep exactly the sealed file; only the otherwise valid
				// serialized settings proof is inconsistent with it.
				m.Expected.State = strings.Repeat("0", 64)
			case "resealed-altered-request":
				w, err := sql.Open("sqlite3", sqliteDSN(stage, "DELETE")+"&mode=rw")
				if err != nil {
					t.Fatal(err)
				}
				var raw []byte
				var row storedUsageRecord
				if err := w.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&raw); err != nil {
					_ = w.Close()
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &row); err != nil {
					_ = w.Close()
					t.Fatal(err)
				}
				row.MaskedAPIKey = "different disposable accounting-label fixture"
				recoveryFixtureExec(t, w, "UPDATE requests SET payload=? WHERE sequence=7", recoveryFixtureJSON(t, row))
				recoveryFixtureIntegrity(t, w)
				recoveryFixtureClose(t, w)
				m.Sealed, err = recoveryFingerprint(stage)
				if err != nil || !m.Sealed.Present {
					t.Fatal("failed to fingerprint the internally consistent altered stage", err)
				}
			}
			if err := writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
				t.Fatal(err)
			}
			// A fresh exact duplicate authorization must not be consumed
			// just because the edited durable evidence looks canonical.
			prepareOfflineRecoveryFixture(t, path)
			before := snapshotRecoveryFiles(t, dir)
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("served a stage that contradicted the expected complete proof")
			}
			if !errors.Is(err, errInvalidSQLiteHistory) {
				t.Fatalf("full parity did not veto the sealed stage: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			delete(after, path+usageLockSuffix)
			delete(after, path+usageOpenGateSuffix)
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}

func TestSQLiteInstalledResumeProvesBothClosedModesBeforeWrite(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		for _, contradictory := range []bool{false, true} {
			scenario := "valid"
			if contradictory {
				scenario = "contradictory-canonical-journal"
			}
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				dir := privateOfflineTestDirectory(t)
				path := filepath.Join(dir, "installed.sqlite")
				db := recoveryFixtureNew(t, path, false)
				record := recoveryFixtureRecord(7, time.Now().UTC().Add(-time.Minute))
				recoveryFixtureTx(t, db, func(tx *sql.Tx) {
					recoveryFixturePut(t, tx, record)
					recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=41,prices_json=?,preferences_json=?",
						[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs)
				})
				recoveryFixtureClose(t, db)
				original := recoveryFixtureFile(t, path)
				originalIdentity := recoveryFixtureStat(t, path)
				openAuthorizedOfflineUntil(t, path, "installed")
				m, err := readRecoveryMarker(path)
				if err != nil || m == nil || m.Phase != "installed" || !m.IsolatedCopy || m.Damaged {
					t.Fatal("fixture must begin with a true sealed installed checkpoint", err)
				}
				stage := filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
				installedIdentity, err := requireRecoveryLinks(stage, path)
				if err != nil {
					t.Fatal("fixture failed to bind installed main to its stage", err)
				}
				wantHeader := byte(1)
				if mode == "wal" {
					// Reproduce a completed SQLite WAL header transition,
					// then close all connections before the simulated resume.
					raw, err := sql.Open("sqlite3", sqliteDSN(path, "WAL")+"&mode=rw")
					if err != nil {
						t.Fatal(err)
					}
					var actualMode string
					if err := raw.QueryRow("PRAGMA journal_mode").Scan(&actualMode); err != nil || actualMode != "wal" {
						_ = raw.Close()
						t.Fatalf("fixture failed to switch journal mode: %q %v", actualMode, err)
					}
					recoveryFixtureClose(t, raw)
					wantHeader = 2
				}
				if err := requireBareRecoveryMain(path); err != nil {
					t.Fatal("fixture did not close without sidecars", err)
				}
				header := recoveryFixtureFile(t, path)
				fp, err := recoveryFingerprint(path)
				if err != nil || len(header) < 20 || header[18] != wantHeader || header[19] != wantHeader ||
					fp.Size != m.Sealed.Size || (fp == m.Sealed) != (mode == "delete") {
					t.Fatalf("fixture lacks a real %s close and the required sealed fingerprint relationship: %v", mode, err)
				}
				if contradictory {
					// The header and every physical link remain valid; only
					// the canonical durable retained request proof disagrees.
					bad := m.Expected.Tables["requests"]
					bad.Count++
					m.Expected.Tables["requests"] = bad
					if err := writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
						t.Fatal(err)
					}
					if edited, err := readRecoveryMarker(path); err != nil || edited == nil || edited.Expected.Tables["requests"] != bad {
						t.Fatal("the program did not write the intended canonical contradiction", err)
					}
				}
				before := snapshotRecoveryFiles(t, dir)
				s, err := openUsageStore(path, 30)
				if contradictory {
					if s != nil {
						_ = s.Close()
						t.Fatal("installed resume admitted invalid logical proof")
					}
					if !errors.Is(err, errInvalidSQLiteHistory) {
						t.Fatalf("the complete read-only proof did not reject installed history: %v", err)
					}
					after := snapshotRecoveryFiles(t, dir)
					delete(after, path+usageLockSuffix)
					delete(after, path+usageOpenGateSuffix)
					assertRecoveryFilesUnchanged(t, before, after)
					return
				}
				if err != nil {
					t.Fatal("a complete installed proof did not permit resume", err)
				}
				defer s.Close()
				recoveryFixtureIntegrity(t, s.db)
				recoveryFixtureParity(t, s.db, map[int]storedUsageRecord{7: record})
				if archive := recoveryFixtureOnlyArchive(t, path, original); !os.SameFile(originalIdentity, recoveryFixtureStat(t, archive)) ||
					!os.SameFile(installedIdentity, recoveryFixtureStat(t, path)) ||
					recoveryFixtureInt(t, s.db, "SELECT next_sequence=41 AND prices_json IS ? AND preferences_json IS ? FROM store_state",
						[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 ||
					absentRecoveryFile(recoveryMarkerName(path)) != nil {
					t.Fatal("valid resume moved the installed file or failed exact saved settings/original parity")
				}
			})
		}
	}
}

func TestSQLiteVerifiedResumeRequiresBoundClosedWALHeader(t *testing.T) {
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "verified-mode.sqlite")
	db := recoveryFixtureNew(t, path, false)
	record := recoveryFixtureRecord(7, time.Now().UTC().Add(-time.Minute))
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, record)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=41")
	})
	recoveryFixtureClose(t, db)
	openAuthorizedOfflineUntil(t, path, "verified")
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || m.Phase != "verified" || m.Installed == m.Sealed || m.Damaged {
		t.Fatal("fixture must start at the genuinely verified WAL install", err)
	}
	stage := filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
	if err := confirmedRecoveryLinks(stage, path); err != nil {
		t.Fatal("fixture must retain the actual installed witness", err)
	}

	// SQLite itself makes the replacement into a real closed rollback
	// file without changing any logical rows. A plausible rewritten
	// installed fingerprint must not certify the wrong durable mode.
	changed, err := sql.Open("sqlite3", sqliteDSN(path, "DELETE")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	var journal string
	if err = changed.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "delete" {
		_ = changed.Close()
		t.Fatalf("fixture did not enter real DELETE mode: %q %v", journal, err)
	}
	recoveryFixtureClose(t, changed)
	fp, err := recoveryFingerprint(path)
	header := recoveryFixtureFile(t, path)
	if err != nil || fp == m.Installed || len(header) < 20 || header[18] != 1 || header[19] != 1 ||
		requireBareRecoveryMain(path) != nil || confirmedRecoveryLinks(stage, path) != nil {
		t.Fatalf("fixture did not leave a valid closed rollback file on the same bound inode: %v", err)
	}
	if err := verifyClosedRecoveryMain(path, m.Expected, &recoverOp{id: m.ID, start: time.Now(), attempt: 1}); err != nil {
		t.Fatal("independent full logical proof must still match the wrong-mode file", err)
	}
	m.Installed = fp
	if err := writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
		t.Fatal(err)
	}
	// A duplicate but exact original approval must not be consumed.
	recoveryFixtureWriteNew(t, path+offlineRecoverySuffix, recoveryFixtureJSON(t, offlineRecoveryIntent{
		Version: 1, Main: m.Original[0].SHA256, WAL: m.Original[1].SHA256,
	}))
	if err := restrictNewRecoveryMarker(path + offlineRecoverySuffix); err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryFiles(t, dir)
	s, err := openUsageStore(path, 30)
	if s != nil {
		_ = s.Close()
		t.Fatal("resumed a physically DELETE database as a verified WAL install")
	}
	if !errors.Is(err, errRecoveryIdentity) {
		t.Fatalf("wrong refusal of the authenticated-looking mode mismatch: %v", err)
	}
	after := snapshotRecoveryFiles(t, dir)
	delete(after, path+usageLockSuffix)
	delete(after, path+usageOpenGateSuffix)
	assertRecoveryFilesUnchanged(t, before, after)
}

func TestSQLiteResumedVerifiedKeepsRemainingOriginals(t *testing.T) {
	// The overflow row is legitimate; this uses its intact WAL fixture
	// without ever applying the separate test's stage-size restriction.
	set := recoveryFixtureMakeWALFixture(t, recoveryWALStageFullFixture)
	path := filepath.Join(privateOfflineTestDirectory(t), "partly-retained.sqlite")
	for suffix, raw := range map[string][]byte{"": set.main, "-wal": set.wal, "-shm": set.shm} {
		recoveryFixtureWriteNew(t, path+suffix, raw)
	}
	openAuthorizedOfflineUntil(t, path, "verified")
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || m.Damaged || !m.Original[1].Present || !m.Original[2].Present {
		t.Fatal("fixture must begin with a verified replacement of a healthy source with WAL/SHM", err)
	}
	dir := recoveryPrivateDir(path, m.ID)
	archive := filepath.Join(dir, "original")
	wal, shm := recoveryFixtureStat(t, archive+"-wal"), recoveryFixtureStat(t, archive+"-shm")
	shmBytes := recoveryFixtureFile(t, archive+"-shm")
	// Simulate a stop after the old implementation had removed just the
	// redundant main. Recovery must not go on to delete the other parts.
	if err := removeSynced(archive); err != nil {
		t.Fatal(err)
	}
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal("valid installed data did not come back with a partial saved set", err)
	}
	defer s.Close()
	recoveryFixtureIntegrity(t, s.db)
	if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 81 {
		t.Fatal("verified installed high-water mark changed")
	}
	if !os.SameFile(wal, recoveryFixtureStat(t, archive+"-wal")) || !bytes.Equal(set.wal, recoveryFixtureFile(t, archive+"-wal")) ||
		!os.SameFile(shm, recoveryFixtureStat(t, archive+"-shm")) || !bytes.Equal(shmBytes, recoveryFixtureFile(t, archive+"-shm")) ||
		absentRecoveryFile(archive) != nil || absentRecoveryFile(recoveryMarkerName(path)) != nil {
		t.Fatal("resume erased, recreated or changed a part of the partial archive")
	}
	receipt, err := decodeRecoveryFile(filepath.Join(dir, "verified.json"))
	if err != nil || receipt == nil || receipt.Damaged || receipt.Original != m.Original ||
		!slices.Equal(receipt.MissingOriginals, []string{"main"}) ||
		recoveryArchiveState([]string{"wal", "shm"}, receipt.MissingOriginals) != "partial" {
		t.Fatal("the receipt did not distinguish unavailable original files from source damage", err)
	}
}

func TestSQLiteResumedVerifiedWithoutOriginalsHasReceiptOnly(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "all-cleaned.sqlite")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=44")
	recoveryFixtureClose(t, db)
	openAuthorizedOfflineUntil(t, path, "verified")
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || m.Damaged || m.Original[1].Present || m.Original[2].Present {
		t.Fatal("fixture needs a verified healthy one-file original", err)
	}
	dir := recoveryPrivateDir(path, m.ID)
	// Reproduce a restart after both the witness and every original were
	// removed during formerly permitted healthy cleanup, but before the
	// private directory or final durable journal was unlinked.
	for _, name := range []string{"stage-" + m.Stage, "original"} {
		if err := removeSynced(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal("valid installed data did not resume without original survivors", err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 44 ||
		absentRecoveryFile(recoveryMarkerName(path)) != nil {
		t.Fatal("resume did not verify and publish the existing installed data")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "verified.json" {
		t.Fatalf("absent originals were recreated or not truthfully represented by a receipt: %v", err)
	}
	receipt, err := decodeRecoveryFile(filepath.Join(dir, "verified.json"))
	if err != nil || receipt == nil || receipt.Damaged || receipt.Original != m.Original ||
		!slices.Equal(receipt.MissingOriginals, []string{"main"}) ||
		recoveryArchiveState(nil, receipt.MissingOriginals) != "none" {
		t.Fatalf("an empty archive directory was classified as preserved: %v", err)
	}
}

func TestSQLiteResumedCleanFlagDoesNotEraseDamagedOriginal(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "journal-clean-flag.sqlite")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(5, time.Now().UTC().Add(-time.Minute)))
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload='invalid disposable row' WHERE sequence=5")
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=13")
	})
	recoveryFixtureClose(t, db)
	original, identity := recoveryFixtureFile(t, path), recoveryFixtureStat(t, path)
	openAuthorizedOfflineUntil(t, path, "verified")
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || !m.Damaged || m.Loss.Invalid["requests"] != 1 {
		t.Fatal("fixture must actually have lost an invalid row and saved the original", err)
	}
	// This plausible canonical journal now looks clean even though the
	// original isn't. The installed file independently matches Expected.
	m.Damaged, m.Loss = false, newRecoveryLoss()
	if err := writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
		t.Fatal(err)
	}
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal("valid rebuilt data did not resume", err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 13 ||
		recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("a valid installed history was not retained")
	}
	if archive := recoveryFixtureOnlyArchive(t, path, original); !os.SameFile(identity, recoveryFixtureStat(t, archive)) {
		t.Fatal("canonical but unproved clean flag erased the real original")
	}
}

func TestSQLiteOnlyUnambiguousNotDatabaseAllowsTypeFallback(t *testing.T) {
	notDB := sqlite3.Error{Code: sqlite3.ErrNotADB}
	wrapped := fmt.Errorf("SQLite source: %w", notDB)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"single", notDB, true},
		{"pointer", &notDB, true},
		{"wrapped", &reportedStorageOpen{err: wrapped}, true},
		{"all-notadb", errors.Join(wrapped, &notDB), true},
		{"unknown", nil, false},
		{"unrelated", os.ErrPermission, false},
		{"mixed-close", &reportedStorageOpen{err: errors.Join(wrapped, errUsageOwnerClose)}, false},
		{"mixed-io", errors.Join(sqlite3.Error{Code: sqlite3.ErrIoErr}, wrapped), false},
		{"nested-unknown", errors.Join(notDB, errors.Join(wrapped, os.ErrPermission)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqliteNotDatabase(tc.err); got != tc.want {
				t.Fatalf("eligible for legacy type fallback=%v, want %v", got, tc.want)
			}
		})
	}
}
