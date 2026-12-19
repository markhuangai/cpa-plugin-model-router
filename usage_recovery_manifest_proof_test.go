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

func TestSQLiteGeneratedRecoveryPhasesPreserveOnResume(t *testing.T) {
	for _, phase := range []string{"copying", "stage-write", "ready", "moved-main", "installed", "verified"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "manifest-shape.sqlite")
			db := recoveryFixtureNew(t, path, false)
			row := recoveryFixtureRecord(4, time.Now().UTC().Add(-time.Hour))
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				recoveryFixturePut(t, tx, row)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=12")
			})
			recoveryFixtureClose(t, db)
			before, identity := recoveryFixtureFile(t, path), recoveryFixtureStat(t, path)
			openAuthorizedOfflineUntil(t, path, phase)
			name := recoveryMarkerName(path)
			var spaced bytes.Buffer
			if err := json.Indent(&spaced, recoveryFixtureFile(t, name), "", "  "); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, spaced.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil || !m.IsolatedCopy || m.Damaged {
				t.Fatal("canonical generated manifest with harmless indentation was refused", err)
			}
			if phase == "copying" || phase == "stage-write" {
				if m.Phase != "copying" || m.Expected.Tables != nil || m.Loss.Unknown != nil || m.Sealed.Present || m.Installed.Present ||
					(m.Stage != "") != (phase == "stage-write") {
					t.Fatal("copying did not preserve the writer's legitimate nil plan/loss form and optional stage")
				}
			} else {
				expectedPhase := phase
				if phase == "moved-main" {
					expectedPhase = "ready"
				}
				if m.Phase != expectedPhase || m.Expected.Tables == nil || m.Loss.Unknown == nil || !m.Sealed.Present ||
					m.Installed.Present != (phase == "verified") {
					t.Fatal("verified proof does not match the generated phase or full inventories")
				}
			}
			if phase == "verified" && m.Sealed == m.Installed {
				t.Fatal("fixture must exercise DELETE sealing and distinct WAL install fingerprints")
			}
			s, err := openUsageStore(path, 30)
			if err != nil {
				t.Fatal("canonical generated phase did not resume", err)
			}
			defer s.Close()
			if recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=4") != 1 ||
				recoveryFixtureInt(t, s.db, "SELECT next_sequence=12 AND retention_policy_version=? FROM store_state", recoveryPolicyVersion) != 1 ||
				absentRecoveryFile(name) != nil {
				t.Fatal("valid resumed copy did not preserve data and complete installed verification")
			}
			archive := recoveryFixtureOnlyArchive(t, path, before)
			receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
			if err != nil || receipt == nil || receipt.Phase != "verified" || receipt.Damaged || len(receipt.MissingOriginals) != 0 ||
				recoveryArchiveState([]string{"main"}, receipt.MissingOriginals) != "complete" ||
				!os.SameFile(identity, recoveryFixtureStat(t, archive)) {
				t.Fatalf("resume treated a durable clean flag as cleanup proof or fabricated damage: %v", err)
			}
		})
	}
}

func malformedManifestInventory(t *testing.T, canonical []byte, kind string) []byte {
	t.Helper()
	members, ok := recoveryJSONMembers(canonical)
	if !ok {
		t.Fatal("generated source is not a manifest object")
	}
	var array []json.RawMessage
	if err := json.Unmarshal(members["Original"], &array); err != nil || len(array) != 3 {
		t.Fatal("generated source is missing its exact inventory", err)
	}
	switch kind {
	case "padded":
		array = append(array, array[2])
	case "short":
		array = array[:2]
	case "null-slot":
		array[1] = []byte("null")
	case "missing-present-flag":
		array[2] = bytes.Replace(array[2], []byte(`"Present":false,`), nil, 1)
	default:
		t.Fatal("unexpected inventory fixture", kind)
	}
	return bytes.Replace(canonical, members["Original"], recoveryFixtureJSON(t, array), 1)
}

func TestSQLiteAmbiguousVerifiedJournalPreservesBothSets(t *testing.T) {
	for _, kind := range []string{"missing-damage", "null-damage", "duplicate-damage", "case-alias", "padded", "short", "null-slot",
		"missing-present-flag", "null-loss-evidence", "malformed-hash", "receipt-only-observation"} {
		t.Run(kind, func(t *testing.T) {
			dir := privateOfflineTestDirectory(t)
			path := filepath.Join(dir, "ambiguous-journal.sqlite")
			recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
			openAuthorizedOfflineUntil(t, path, "verified")
			name := recoveryMarkerName(path)
			raw := recoveryFixtureFile(t, name)
			m, err := readRecoveryMarker(path)
			if err != nil || m == nil || m.Damaged || !m.Installed.Present {
				t.Fatal("fixture must begin with a generated verified journal without damage evidence", err)
			}
			var bad []byte
			switch kind {
			case "missing-damage":
				bad = bytes.Replace(raw, []byte(`"Damaged":false,`), nil, 1)
			case "null-damage":
				bad = bytes.Replace(raw, []byte(`"Damaged":false`), []byte(`"Damaged":null`), 1)
			case "duplicate-damage":
				bad = bytes.Replace(raw, []byte(`"Damaged":false`), []byte(`"Damaged":false,"Damaged":false`), 1)
			case "case-alias":
				bad = bytes.Replace(raw, []byte(`"Damaged":false`), []byte(`"DAMAGED":false`), 1)
			case "null-loss-evidence":
				// Canonical type decoding alone could leave this map nil.
				bad = bytes.Replace(raw, []byte(`"Unknown":{}`), []byte(`"Unknown":null`), 1)
			case "malformed-hash":
				bad = bytes.Replace(raw, []byte(m.Original[0].SHA256), bytes.Repeat([]byte("g"), 64), 1)
			case "receipt-only-observation":
				m.MissingOriginals = []string{"main"}
				bad = recoveryFixtureJSON(t, m)
			default:
				bad = malformedManifestInventory(t, raw, kind)
			}
			if bytes.Equal(raw, bad) {
				t.Fatal("fixture failed to modify exactly the requested evidence", kind)
			}
			if err = os.WriteFile(name, bad, 0600); err != nil {
				t.Fatal(err)
			}
			before := snapshotRecoveryFiles(t, dir)
			if before[filepath.Join(recoveryPrivateDir(path, m.ID), "original")].info == nil {
				t.Fatal("fixture must have an independently preserved original before attempted resume")
			}
			if _, err = readRecoveryMarker(path); !errors.Is(err, errRecoveryJournal) {
				t.Fatalf("ambiguous manifest did not identify the journal blocker: %v", err)
			}
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("binary resumed unproved cleanup")
			}
			// The normal native alias guard may refuse the unknown verified
			// stage/public pair even before reading the journal explicitly.
			if !errors.Is(err, errRecoveryIdentity) && !errors.Is(err, errUsageOwnerIdentity) {
				t.Fatalf("wrong resume refusal: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			delete(after, path+usageLockSuffix)
			delete(after, path+usageOpenGateSuffix)
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}
