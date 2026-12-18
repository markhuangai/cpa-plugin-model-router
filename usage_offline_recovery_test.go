package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Direct checkpoint helpers deliberately bypass the production authorization
// only for already-isolated synthetic fixtures.
func openVerifiedUsageDatabase(path string, now time.Time, checkpoint func(string) error) (*sql.DB, error) {
	return openVerifiedUsageDatabaseWithHooks(path, now, checkpoint, "", nil)
}
func openVerifiedUsageDatabaseWithHooks(path string, now time.Time, checkpoint func(string) error, operation string, beforeStageCopy func(*sql.DB) error) (*sql.DB, error) {
	return openVerifiedUsageDatabaseWithIntent(path, now, checkpoint, operation, beforeStageCopy, nil, false)
}
func privateOfflineTestDirectory(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private-offline-copy")
	if err := createRecoveryDirectory(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func prepareOfflineRecoveryFixture(t *testing.T, path string) {
	t.Helper()
	main, err := recoveryFingerprint(path)
	if err != nil || !main.Present {
		t.Fatalf("offline fixture main: %v", err)
	}
	wal, err := recoveryFingerprint(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	data := recoveryFixtureJSON(t, offlineRecoveryIntent{Version: 1, Main: main.SHA256, WAL: wal.SHA256})
	recoveryFixtureWriteNew(t, path+offlineRecoverySuffix, data)
	if err = restrictNewRecoveryMarker(path + offlineRecoverySuffix); err != nil {
		t.Fatal(err)
	}
}

func checkpointFixtureForOfflineCopy(t *testing.T, db *sql.DB) {
	t.Helper()
	var mode string
	var busy, frames, checkpointed int
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("fixture is not in WAL mode: %q %v", mode, err)
	}
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
		t.Fatalf("fixture checkpoint did not finish: busy=%d frames=%d checkpointed=%d err=%v", busy, frames, checkpointed, err)
	}
}

// Perform the documented operator preparation on a second expendable
// fixture only. The caller proved checkpoint completion and closed every
// connection. No SQLite connection ever touches the preserved source here.
func rollbackCopyFromCheckpointedWALFixture(t *testing.T, source string) string {
	t.Helper()
	if err := requireBareRecoveryMain(source); err != nil {
		t.Fatal("fixture source is not a bare closed main", err)
	}
	before := snapshotRecoveryFiles(t, filepath.Dir(source))
	t.Cleanup(func() { assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, filepath.Dir(source))) })
	saved := before[source]
	if len(saved.data) < 512 || saved.data[18] != 2 || saved.data[19] != 2 {
		t.Fatal("expected a true WAL-format main after complete checkpoint and close")
	}
	pageSize := int(binary.BigEndian.Uint16(saved.data[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > len(saved.data) || len(saved.data)%pageSize != 0 {
		t.Fatal("invalid fixture SQLite page size")
	}
	target := filepath.Join(privateOfflineTestDirectory(t), "expendable.sqlite")
	recoveryFixtureWriteNew(t, target, saved.data)
	sourceInfo, err := requireRecoveryLinks(source)
	if err != nil {
		t.Fatal(err)
	}
	copyInfo, err := requireRecoveryLinks(target)
	if err != nil || !os.SameFile(saved.info, sourceInfo) || os.SameFile(sourceInfo, copyInfo) {
		t.Fatal("could not prove independent single-link source and expendable copy", err)
	}
	want, err := recoveryFingerprint(source)
	if err != nil {
		t.Fatal(err)
	}
	got, err := recoveryFingerprint(target)
	if err != nil || !want.Present || got != want {
		t.Fatal("original and expendable copy checksums differ before SQLite conversion", err)
	}
	db, err := sql.Open("sqlite3", sqliteDSN(target, "")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || !strings.EqualFold(mode, "delete") {
		t.Fatalf("stock SQLite could not convert the expendable copy: %q %v", mode, err)
	}
	recoveryFixtureClose(t, db)
	if err = requireBareRecoveryMain(target); err != nil {
		t.Fatal("conversion left unexplained sidecars", err)
	}
	converted := recoveryFixtureFile(t, target)
	if len(converted) != len(saved.data) || converted[18] != 1 || converted[19] != 1 ||
		!bytes.Equal(converted[pageSize:], saved.data[pageSize:]) {
		t.Fatal("stock conversion did not produce a rollback-format copy with unchanged history pages")
	}
	assertRecoveryFilesUnchanged(t, before, snapshotRecoveryFiles(t, filepath.Dir(source)))
	return target
}

func TestSQLiteOfflineRecoveryRefusesReservedWriterWithoutJournal(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
	recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
	prepareOfflineRecoveryFixture(t, path)
	main := recoveryFixtureStat(t, path)
	before := recoveryFixtureFile(t, path)
	db, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writer, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	} // RESERVED; no writes yet.
	defer writer.Rollback()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err = absentRecoveryFile(path + suffix); err != nil {
			t.Fatal("fixture has an unearned sidecar", err)
		}
	}
	// A second SQLite read really can see the singleton under RESERVED;
	// observing a healthy snapshot is therefore not an exclusive proof.
	if err = withRecoverySnapshot(path, func(tx *sql.Tx) error {
		if recoveryFixtureInt(t, tx, "SELECT COUNT(*) FROM store_state") != 1 {
			t.Fatal("no read control")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := openUsageStore(path, 30)
	if store != nil {
		_ = store.Close()
		t.Fatal("raw promotion despite live RESERVED writer")
	}
	var e sqlite3.Error
	if !errors.As(err, &e) || (e.Code != sqlite3.ErrBusy && e.Code != sqlite3.ErrLocked) {
		t.Fatalf("expected typed SQLite contention: %v", err)
	}
	if err = writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	recoveryFixtureClose(t, db)
	if !os.SameFile(main, recoveryFixtureStat(t, path)) || !bytes.Equal(before, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("refusal touched source or created a stage")
	}
	for _, name := range []string{recoveryMarkerName(path), path + "-journal", path + "-wal"} {
		if err = absentRecoveryFile(name); err != nil {
			t.Fatal("refusal emitted recovery artifacts", err)
		}
	}
	if _, err = os.Stat(path + offlineRecoverySuffix); err != nil {
		t.Fatal("refusal unexpectedly consumed the operator marker", err)
	}
}

func TestSQLiteClosedWALOfflineRefusalDoesNotAffectHealthyServing(t *testing.T) {
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("could not make a real rollback-to-WAL format transition: %q %v", mode, err)
	}
	stamp := time.Now().UTC().Add(-time.Minute)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(17, stamp))
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=17")
	})
	recoveryFixtureClose(t, db)
	if err := requireBareRecoveryMain(path); err != nil {
		t.Fatal("not a cleanly closed, checkpointed WAL-mode main", err)
	}
	if body := recoveryFixtureFile(t, path); len(body) < 20 || body[18] != 2 || body[19] != 2 {
		t.Fatal("SQLite did not actually leave a WAL-format main")
	}

	prepareOfflineRecoveryFixture(t, path)
	before := snapshotRecoveryFiles(t, dir)
	store, err := openUsageStore(path, 30)
	if store != nil {
		_ = store.Close()
		t.Fatal("attempted offline replacement without a proved authoritative WAL or a rollback source")
	}
	if !errors.Is(err, errRecoveryBareMode) {
		t.Fatalf("wrong closed-WAL refusal: %v", err)
	}
	after := snapshotRecoveryFiles(t, dir)
	delete(after, path+usageLockSuffix)
	delete(after, path+usageOpenGateSuffix)
	assertRecoveryFilesUnchanged(t, before, after)

	// Removing only our test's authorization exercises ordinary healthy
	// serving on the same physical file, not recovery or a rebuilt copy.
	if err = os.Remove(path + offlineRecoverySuffix); err != nil {
		t.Fatal(err)
	}
	store, err = openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if !os.SameFile(before[path].info, recoveryFixtureStat(t, path)) {
		t.Fatal("normal opening replaced a healthy bare WAL database")
	}
	if err = store.Record(recoveryFixtureRecord(0, time.Now().UTC())); err != nil {
		t.Fatalf("normal SQLite writers no longer work after explicit offline refusal: %v", err)
	}
	if recoveryFixtureInt(t, store.db, "SELECT COUNT(*) FROM requests WHERE sequence IN (17,18)") != 2 ||
		recoveryFixtureInt(t, store.db, "SELECT retention_policy_version FROM store_state") != 0 {
		t.Fatal("healthy in-place serving lost a row or claimed compaction completed")
	}
	recoveryFixtureIntegrity(t, store.db)
}

func TestSQLiteOfflineAuthorityRejectsDifferentSourceAndMarkerLinks(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureClose(t, db)
	prepareOfflineRecoveryFixture(t, path)
	// A different valid source now appears under the authorized name.
	if err := os.Rename(path, path+".old-fixture"); err != nil {
		t.Fatal(err)
	}
	db = recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=70")
	recoveryFixtureClose(t, db)
	current := recoveryFixtureStat(t, path)
	raw := recoveryFixtureFile(t, path)
	if s, err := openUsageStore(path, 30); !errors.Is(err, errRecoveryIdentity) || s != nil {
		t.Fatalf("different source inherited the opt-in: %v", err)
	}
	if !os.SameFile(current, recoveryFixtureStat(t, path)) || !bytes.Equal(raw, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("closed unrelated source changed before identity refusal")
	}
	name := path + offlineRecoverySuffix
	alias := path + ".unowned-alias"
	if err := os.Link(name, alias); err != nil {
		t.Skipf("hardlinks unavailable: %v", err)
	}
	if s, err := openUsageStore(path, 30); !errors.Is(err, errUsageOwnerIdentity) || s != nil {
		t.Fatalf("aliased authority file accepted: %v", err)
	}
}

func TestSQLiteOfflineOrphanWALRecoversThroughRealStoreOpen(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALOfflineFixture)
	path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
	for suffix, body := range map[string][]byte{"": set.main, "-wal": set.wal, "-shm": set.shm} {
		recoveryFixtureWriteNew(t, path+suffix, body)
	}
	if s, err := openUsageStore(path, 30); !errors.Is(err, errRecoveryOfflineRequired) || s != nil {
		t.Fatalf("unmarked source with the same orphan WAL did not fail closed: %v", err)
	}
	if !bytes.Equal(recoveryFixtureFile(t, path+"-wal"), set.wal) {
		t.Fatal("unmarked attempt changed the authoritative WAL")
	}
	prepareOfflineRecoveryFixture(t, path)
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM requests WHERE sequence IN(3,7)") != 2 ||
		recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM requests WHERE sequence=11") != 0 ||
		recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 81 {
		t.Fatal("WAL parity, loss handling, or high water was not preserved")
	}
	recoveryFixtureIntegrity(t, s.db)
	original := recoveryFixtureOnlyArchive(t, path, set.main)
	if !bytes.Equal(recoveryFixtureFile(t, original+"-wal"), set.wal) {
		t.Fatal("verified quarantine lost original WAL bytes")
	}
	if err = absentRecoveryFile(path + offlineRecoverySuffix); err != nil {
		t.Fatal("completed opt-in can be replayed", err)
	}
}

func TestSQLiteLifecycleErrorPreservesTypedCauseWithoutPrivatePath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "DO-NOT-LOG-private-configured-path")
	recoveryFixtureWriteNew(t, file, []byte("synthetic non-directory fixture"))
	_, _, err := newModelRouterPlugin([]byte("data_path: "+filepath.ToSlash(filepath.Join(file, "nested.sqlite"))+"\nroutes: []\n"), nil)
	if err == nil {
		t.Fatal("invalid configured data path accepted")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || strings.Contains(err.Error(), filepath.Base(file)) || strings.Contains(err.Error(), dir) ||
		!strings.Contains(err.Error(), "operation_id=") || !strings.Contains(err.Error(), "next_action=") {
		t.Fatalf("unsafe lifecycle message or lost typed cause: %v", err)
	}
}

func TestSQLiteOfflineAuthorityIsNotNeededTwiceForExactDurableResume(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=91")
	recoveryFixtureClose(t, db)
	prepareOfflineRecoveryFixture(t, path)
	intent, err := readOfflineRecoveryIntent(path)
	if err != nil || intent == nil {
		t.Fatal("missing fixture authority", err)
	}
	interrupted := errors.New("synthetic restart after authorized stage")
	d, err := openVerifiedUsageDatabaseWithIntent(path, time.Now().UTC(), func(phase string) error {
		if phase == "ready" {
			return interrupted
		}
		return nil
	}, "", nil, intent, false)
	if d != nil || !errors.Is(err, interrupted) {
		t.Fatalf("did not stop at ready: %v", err)
	}
	if err = absentRecoveryFile(path + offlineRecoverySuffix); err != nil {
		t.Fatal("durable bound witness did not consume one-shot flag", err)
	}
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || !m.IsolatedCopy || m.Phase != "ready" {
		t.Fatalf("missing admitted recovery witness: %v", err)
	}
	store, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if recoveryFixtureInt(t, store.db, "SELECT retention_policy_version FROM store_state") != recoveryPolicyVersion ||
		recoveryFixtureInt(t, store.db, "SELECT next_sequence FROM store_state") != 91 {
		t.Fatal("normal restart did not complete the exact policy upgrade")
	}
	if err = absentRecoveryFile(recoveryMarkerName(path)); err != nil {
		t.Fatal("completed durable operation can be replayed", err)
	}
}

func TestSQLiteOfflineContradictorySidecarsRefuseWithoutTouchingSource(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		body         []byte
	}{
		{"lone_shm", "-shm", []byte("unpaired disposable SHM")},
		{"empty_wal_with_delete_main", "-wal", nil},
		{"foreign_wal_with_delete_main", "-wal", bytes.Repeat([]byte("unpaired synthetic WAL "), 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
			recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
			recoveryFixtureWriteNew(t, path+tc.suffix, tc.body)
			prepareOfflineRecoveryFixture(t, path)
			paths := []string{path, path + tc.suffix, path + offlineRecoverySuffix}
			images := make(map[string]recoveryFixtureIdentity)
			for _, name := range paths {
				images[name] = recoveryFixtureIdentity{recoveryFixtureStat(t, name), recoveryFixtureFile(t, name)}
			}
			store, err := openUsageStore(path, 30)
			if store != nil {
				_ = store.Close()
				t.Fatal("accepted contradictory offline file set")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("incorrect refusal: %v", err)
			}
			for name, v := range images {
				if !os.SameFile(v.info, recoveryFixtureStat(t, name)) || !bytes.Equal(v.data, recoveryFixtureFile(t, name)) {
					t.Fatal("refusal changed the source, sidecar, or one-shot authority")
				}
			}
			if err = absentRecoveryFile(recoveryMarkerName(path)); err != nil {
				t.Fatal("invalid set acquired durable recovery authority", err)
			}
		})
	}
}

func openAuthorizedOfflineUntil(t *testing.T, path, phase string) {
	t.Helper()
	prepareOfflineRecoveryFixture(t, path)
	intention, err := readOfflineRecoveryIntent(path)
	if err != nil || intention == nil {
		t.Fatal("fixture authority absent", err)
	}
	stop := errors.New("synthetic authorized checkpoint reached")
	db, err := openVerifiedUsageDatabaseWithIntent(path, time.Now().UTC(), func(point string) error {
		if point == phase {
			return stop
		}
		return nil
	}, "", nil, intention, false)
	if db != nil {
		_ = db.Close()
		t.Fatal("fixture unexpectedly completed")
	}
	if !errors.Is(err, stop) {
		t.Fatalf("failed to interrupt at %s: %v", phase, err)
	}
}

func TestSQLiteOfflineReadyWALResumesOnlyWithSealedSourceSHM(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALOfflineFixture)
	for _, scenario := range []string{"unchanged", "absent", "changed"} {
		t.Run(scenario, func(t *testing.T) {
			dir := privateOfflineTestDirectory(t)
			path := filepath.Join(dir, "usage.sqlite")
			for suffix, body := range map[string][]byte{"": set.main, "-wal": set.wal, "-shm": set.shm} {
				recoveryFixtureWriteNew(t, path+suffix, body)
			}
			openAuthorizedOfflineUntil(t, path, "ready")
			marker, err := readRecoveryMarker(path)
			if err != nil || marker == nil || marker.Phase != "ready" || !marker.IsolatedCopy || !marker.Damaged ||
				!marker.Sealed.Present || !marker.Original[1].Present || !marker.Original[2].Present {
				t.Fatalf("fixture did not seal its WAL source, SHM, and valid stage: %v", err)
			}
			shmPath := path + "-shm"
			shm := recoveryFixtureFile(t, shmPath)
			switch scenario {
			case "absent":
				if err = os.Remove(shmPath); err != nil {
					t.Fatal(err)
				}
			case "changed":
				// Retain the inode and size but replace the transient index
				// contents. An ordinary SQLite reopen could rebuild it.
				if err = os.WriteFile(shmPath, make([]byte, len(shm)), 0600); err != nil {
					t.Fatal(err)
				}
				// A duplicate authorization for the same main/WAL must
				// not be consumed while refusing this sealed-set change.
				prepareOfflineRecoveryFixture(t, path)
			}
			before := snapshotRecoveryFiles(t, dir)
			store, err := openUsageStore(path, 30)
			if scenario != "unchanged" {
				if store != nil {
					_ = store.Close()
					t.Fatal("accepted an altered sealed source")
				}
				if !errors.Is(err, errRecoveryIdentity) {
					t.Fatalf("wrong sealed-source refusal: %v", err)
				}
				after := snapshotRecoveryFiles(t, dir)
				delete(after, path+usageLockSuffix)
				delete(after, path+usageOpenGateSuffix)
				assertRecoveryFilesUnchanged(t, before, after)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if recoveryFixtureInt(t, store.db, "SELECT COUNT(*) FROM requests WHERE sequence IN (3,7)") != 2 ||
				recoveryFixtureInt(t, store.db, "SELECT COUNT(*) FROM requests WHERE sequence=11") != 0 ||
				recoveryFixtureInt(t, store.db, "SELECT next_sequence FROM store_state") != 81 {
				t.Fatal("ready resume did not preserve retained WAL rows or the sequence watermark")
			}
			recoveryFixtureIntegrity(t, store.db)
			original := recoveryFixtureOnlyArchive(t, path, set.main)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				archived := original + suffix
				want := before[path+suffix]
				if !bytes.Equal(want.data, recoveryFixtureFile(t, archived)) || !os.SameFile(want.info, recoveryFixtureStat(t, archived)) {
					t.Fatalf("ready resume changed sealed %q bytes or inode", suffix)
				}
			}
			if err = absentRecoveryFile(recoveryMarkerName(path)); err != nil {
				t.Fatal("ready journal remains replayable after verified installation", err)
			}
		})
	}
}

func TestSQLiteOfflineResumeRejectsLateReservedWriterBeforeOriginalMoves(t *testing.T) {
	for _, phase := range []string{"copying", "ready"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
			setup := recoveryFixtureNew(t, path, false)
			recoveryFixtureExec(t, setup, "UPDATE store_state SET next_sequence=95")
			recoveryFixtureClose(t, setup)
			openAuthorizedOfflineUntil(t, path, phase)
			mark := recoveryMarkerName(path)
			before, source := recoveryFixtureFile(t, mark), recoveryFixtureFile(t, path)
			fi := recoveryFixtureStat(t, path)
			db, err := openExistingUsagePool(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			writer, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			for _, suffix := range []string{"-journal", "-wal", "-shm"} {
				if err = absentRecoveryFile(path + suffix); err != nil {
					t.Fatal("RESERVED fixture accidentally contains a sidecar", err)
				}
			}
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("recovery resumed over a late RESERVED writer")
			}
			var sqliteErr sqlite3.Error
			if !errors.As(err, &sqliteErr) || (sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked) {
				t.Fatalf("did not observe typed writer refusal: %v", err)
			}
			if err = writer.Rollback(); err != nil {
				t.Fatal(err)
			}
			recoveryFixtureClose(t, db)
			if !os.SameFile(fi, recoveryFixtureStat(t, path)) || !bytes.Equal(before, recoveryFixtureFile(t, mark)) ||
				!bytes.Equal(source, recoveryFixtureFile(t, path)) {
				t.Fatal("refusal changed the original or advanced its durable phase")
			}
			s, err = openUsageStore(path, 30)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 95 {
				t.Fatal("idle resume changed sequence")
			}
		})
	}
}

func TestSQLiteOfflineUnownedLegacyMigrationArtifactsBlockEveryRoute(t *testing.T) {
	for _, tc := range []struct {
		name            string
		current, resume bool
	}{
		{"pending_authority", false, false}, {"healthy_authority", true, false}, {"durable_resume", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
			recoveryFixtureClose(t, recoveryFixtureNew(t, path, tc.current))
			control := path + offlineRecoverySuffix
			if tc.resume {
				openAuthorizedOfflineUntil(t, path, "ready")
				control = recoveryMarkerName(path)
			} else {
				prepareOfflineRecoveryFixture(t, path)
			}
			stage := path + ".sqlite-v1.migrating"
			recoveryFixtureWriteNew(t, stage, []byte("unrelated synthetic migration stage"))
			images := map[string]recoveryFixtureIdentity{}
			for _, name := range []string{path, control, stage} {
				images[name] = recoveryFixtureIdentity{recoveryFixtureStat(t, name), recoveryFixtureFile(t, name)}
			}
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("unowned bbolt artifact did not block SQLite repair")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("wrong recovery refusal: %v", err)
			}
			for name, v := range images {
				if !os.SameFile(v.info, recoveryFixtureStat(t, name)) || !bytes.Equal(v.data, recoveryFixtureFile(t, name)) {
					t.Fatal("refusal touched source, operator authority, or unknown artifact")
				}
			}
		})
	}
}

func TestSQLiteOfflineWALModeRefusesPartialUncommittedOrBadChecksum(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALOfflineFixture)
	pageSize := int(binary.BigEndian.Uint32(set.wal[8:12]))
	firstFrameEnd := walHeaderBytes + walFrameHeaderBytes + pageSize
	if len(set.wal) < firstFrameEnd || binary.BigEndian.Uint32(set.wal[walHeaderBytes+4:walHeaderBytes+8]) != 0 {
		t.Fatal("the independent transaction did not put a genuine noncommit frame first")
	}
	badChecksum := bytes.Clone(set.wal)
	badChecksum[walHeaderBytes+16] ^= 1
	for _, tc := range []struct {
		name     string
		wal      []byte
		staleSHM bool
	}{
		{"partial_first_frame", set.wal[:walHeaderBytes+1], false},
		{"only_a_valid_noncommit_frame", set.wal[:firstFrameEnd], true},
		{"full_frames_with_bad_first_checksum", badChecksum, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(privateOfflineTestDirectory(t), "usage.sqlite")
			recoveryFixtureWriteNew(t, path, set.main)
			recoveryFixtureWriteNew(t, path+"-wal", tc.wal)
			if tc.staleSHM {
				recoveryFixtureWriteNew(t, path+"-shm", set.shm)
			}
			prepareOfflineRecoveryFixture(t, path)
			s, err := openUsageStore(path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("treated an unproved WAL as accepted committed input")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("wrong classification for unproved WAL: %v", err)
			}
			if !bytes.Equal(set.main, recoveryFixtureFile(t, path)) || !bytes.Equal(tc.wal, recoveryFixtureFile(t, path+"-wal")) {
				t.Fatal("refusal changed either authoritative source file")
			}
			if tc.staleSHM {
				if !bytes.Equal(set.shm, recoveryFixtureFile(t, path+"-shm")) {
					t.Fatal("refusal touched the unexplained SHM")
				}
			} else if err = absentRecoveryFile(path + "-shm"); err != nil {
				t.Fatal("preflight opened SQLite before the WAL envelope was proved", err)
			}
			if err = absentRecoveryFile(recoveryMarkerName(path)); err != nil {
				t.Fatal("unproved WAL gained a recovery journal", err)
			}
			if _, err = os.Stat(path + offlineRecoverySuffix); err != nil {
				t.Fatal("one-shot authority was consumed before proof", err)
			}
		})
	}
}

func TestSQLiteOfflineWALIsBoundBeforeSQLiteMayOpenSidecars(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALOfflineFixture)
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "usage.sqlite")
	recoveryFixtureWriteNew(t, path, set.main)
	recoveryFixtureWriteNew(t, path+"-wal", set.wal)
	main, err := recoveryFingerprint(path)
	if err != nil {
		t.Fatal(err)
	}
	// The WAL itself is genuine and normally admissible. Only the
	// authorization carries a mismatched WAL digest, and no SHM exists.
	wrong := strings.Repeat("0", 64)
	intent := offlineRecoveryIntent{Version: 1, Main: main.SHA256, WAL: wrong}
	recoveryFixtureWriteNew(t, path+offlineRecoverySuffix, recoveryFixtureJSON(t, intent))
	if err = restrictNewRecoveryMarker(path + offlineRecoverySuffix); err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryFiles(t, dir)
	store, err := openUsageStore(path, 30)
	if store != nil {
		_ = store.Close()
		t.Fatal("accepted genuine but unauthorized WAL bytes")
	}
	if !errors.Is(err, errRecoveryIdentity) {
		t.Fatalf("wrong authorization failure: %v", err)
	}
	after := snapshotRecoveryFiles(t, dir)
	delete(after, path+usageLockSuffix)
	delete(after, path+usageOpenGateSuffix)
	assertRecoveryFilesUnchanged(t, before, after)
}

func TestSQLiteOfflineValidForeignWALCannotClassifyRollbackMain(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALOfflineFixture)
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "usage.sqlite")
	recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
	if raw := recoveryFixtureFile(t, path); len(raw) < 20 || raw[18] != 1 || raw[19] != 1 {
		t.Fatal("expected an independently closed rollback-format primary")
	}
	recoveryFixtureWriteNew(t, path+"-wal", set.wal)
	prepareOfflineRecoveryFixture(t, path)
	before := snapshotRecoveryFiles(t, dir)
	store, err := openUsageStore(path, 30)
	if store != nil {
		_ = store.Close()
		t.Fatal("valid but foreign WAL made a contradictory rollback main admissible")
	}
	if !errors.Is(err, errRecoveryIdentity) {
		t.Fatalf("wrong physical-mode refusal: %v", err)
	}
	after := snapshotRecoveryFiles(t, dir)
	delete(after, path+usageLockSuffix)
	delete(after, path+usageOpenGateSuffix)
	assertRecoveryFilesUnchanged(t, before, after)
}

func TestSQLiteOfflineAmbiguousWALTailPreservesExactAuthorizedSet(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALTailFixture)
	frame := walFrameHeaderBytes + int(binary.BigEndian.Uint32(set.wal[8:12]))
	firstCommit := 0
	for off := walHeaderBytes; off+frame <= len(set.wal); off += frame {
		if binary.BigEndian.Uint32(set.wal[off+4:off+8]) != 0 {
			firstCommit = off + frame
			break
		}
	}
	if firstCommit == 0 || firstCommit+2*frame > len(set.wal) || binary.BigEndian.Uint32(set.wal[firstCommit+4:firstCommit+8]) != 0 {
		t.Fatal("fixture must have a full durable commit followed by a data frame and a later commit")
	}
	badChecksum := bytes.Clone(set.wal)
	badChecksum[firstCommit+16] ^= 1
	mismatchedSalt := bytes.Clone(set.wal)
	mismatchedSalt[firstCommit+8] ^= 1
	for _, tc := range []struct {
		name string
		wal  []byte
		shm  bool
	}{
		{"partial_next_transaction", set.wal[:len(set.wal)-1], false},
		{"checksummed_uncommitted_tail", set.wal[:firstCommit+frame], true},
		{"later_full_frame_bad_checksum", badChecksum, true},
		{"apparently_stale_generation_tail", mismatchedSalt, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateOfflineTestDirectory(t)
			path := filepath.Join(dir, "usage.sqlite")
			recoveryFixtureWriteNew(t, path, set.main)
			recoveryFixtureWriteNew(t, path+"-wal", tc.wal)
			if tc.shm {
				recoveryFixtureWriteNew(t, path+"-shm", set.shm)
			}
			prepareOfflineRecoveryFixture(t, path)
			before := snapshotRecoveryFiles(t, dir)
			store, err := openUsageStore(path, 30)
			if store != nil {
				_ = store.Close()
				t.Fatal("declared the valid prefix and unverified tail to be a healthy complete WAL")
			}
			if !errors.Is(err, errRecoveryIdentity) {
				t.Fatalf("unexpected ambiguity failure: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			// The store may create its normal adjacent lock entries. Every
			// other filename, inode, and byte, including the one-shot
			// authorization and optional source SHM, must remain the same.
			delete(after, path+usageLockSuffix)
			delete(after, path+usageOpenGateSuffix)
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}

func TestSQLiteInstalledAndVerifiedResumePreserveSavedOriginalWithUnboundSidecar(t *testing.T) {
	for _, phase := range []string{"installed", "verified"} {
		for _, paired := range []bool{false, true} {
			name := phase + "/lone_shm"
			if paired {
				name = phase + "/empty_wal_and_shm"
			}
			t.Run(name, func(t *testing.T) {
				dir := privateOfflineTestDirectory(t)
				path := filepath.Join(dir, "usage.sqlite")
				recoveryFixtureClose(t, recoveryFixtureNew(t, path, false))
				original := recoveryFixtureFile(t, path)
				openAuthorizedOfflineUntil(t, path, phase)
				m, err := readRecoveryMarker(path)
				if err != nil || m == nil || m.Phase != phase || m.Damaged {
					t.Fatalf("fixture did not stop with a verified clean original inventory: %v", err)
				}
				stored := filepath.Join(recoveryPrivateDir(path, m.ID), "original")
				if !bytes.Equal(original, recoveryFixtureFile(t, stored)) {
					t.Fatal("lost original before creating negative control")
				}
				recoveryFixtureWriteNew(t, path+"-shm", make([]byte, 32768))
				if paired {
					recoveryFixtureWriteNew(t, path+"-wal", nil)
				}
				before := snapshotRecoveryFiles(t, dir)
				s, err := openUsageStore(path, 30)
				if s != nil {
					_ = s.Close()
					t.Fatal("unbound sidecar allowed original cleanup")
				}
				if !errors.Is(err, errRecoveryIdentity) {
					t.Fatalf("wrong stage refusal: %v", err)
				}
				for name, v := range before {
					if !os.SameFile(v.info, recoveryFixtureStat(t, name)) || !bytes.Equal(v.data, recoveryFixtureFile(t, name)) {
						t.Fatalf("refusal removed or changed %s", filepath.Base(name))
					}
				}
				// Only the disposable test operator removes the unrelated bytes.
				if err = os.Remove(path + "-shm"); err != nil {
					t.Fatal(err)
				}
				if paired {
					if err = os.Remove(path + "-wal"); err != nil {
						t.Fatal(err)
					}
				}
				s, err = openUsageStore(path, 30)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if recoveryFixtureInt(t, s.db, "SELECT retention_policy_version FROM store_state") != recoveryPolicyVersion {
					t.Fatal("sidecar-free authorized recovery could not complete")
				}
				if want := before[stored]; !os.SameFile(want.info, recoveryFixtureStat(t, stored)) ||
					!bytes.Equal(want.data, recoveryFixtureFile(t, stored)) {
					t.Fatal("resuming the now-provable installation failed to preserve its original")
				}
				receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(stored), "verified.json"))
				if err != nil || receipt == nil || receipt.Damaged || receipt.Loss.hasDamage() || len(receipt.MissingOriginals) != 0 {
					t.Fatalf("clean resumed preservation was misreported as source damage or loss: %v", err)
				}
			})
		}
	}
}
