package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func TestSQLiteSharedPoolCorruptionWarningUntilVerifiedReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	one, err := openUsageStore(path, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	two, err := openUsageStore(path, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	g := one.current.Load()
	if two.current.Load() != g || g.maintenance == nil {
		t.Fatal("same-runtime stores did not share the verified owner and timer")
	}
	g.noteError(errors.Join(sqlite3.Error{Code: sqlite3.ErrBusy}, errors.New("synthetic unrelated cleanup error")))
	if one.LastError() != "" || two.LastError() != "" {
		t.Fatal("an operational-only failure incorrectly latched the live warning")
	}
	err = one.readSnapshot(func(connection *sql.Conn, _ int) error {
		// Close this disposable read transaction first so the code's own
		// deferred rollback returns a genuine SQLite operational error.
		if _, err := connection.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			return err
		}
		return fmt.Errorf("synthetic confirmed read corruption: %w", sqlite3.Error{Code: sqlite3.ErrCorrupt})
	})
	group, joined := err.(interface{ Unwrap() []error })
	if !joined || len(group.Unwrap()) != 2 || !hasSQLiteCorruptionEvidence(err) || isSQLiteCorruption(err) || retentionTransient(err) {
		t.Fatalf("mixed error must preserve confirmed evidence but veto recovery/retry: %v", err)
	}
	if err := two.Record(storedUsageRecord{RequestedAt: time.Now().UTC(), Attribution: attributionDirect, ProviderModel: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if err := two.Reconfigure(path, 30); err != nil {
		t.Fatal(err)
	}
	if one.LastError() != usageCorruptionWarning || two.LastError() != usageCorruptionWarning {
		t.Fatal("unrelated success cleared corruption")
	}
	if err := one.Close(); err != nil {
		t.Fatal(err)
	}
	if l, e := acquireUsageFileLock(path, false, false); !errors.Is(e, errUsageOwnerBusy) {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("not owned until last handle: %v", e)
	}
	if err := two.Close(); err != nil {
		t.Fatal(err)
	}
	if err := one.Reconfigure(path, 30); err != nil {
		t.Fatal(err)
	}
	if one.current.Load() == g || one.LastError() != "" {
		t.Fatal("genuine verified reopen did not create a clean pool")
	}
}
func TestSQLiteOwnerRejectsAliasedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "original.db")
	store, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	alias := filepath.Join(dir, "other.db")
	if err := os.Link(path, alias); err != nil {
		t.Skipf("hardlinks unavailable on fixture filesystem: %v", err)
	}
	if s, err := openUsageStore(alias, 30); !errors.Is(err, errUsageOwnerIdentity) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("ambiguous hardlink accepted: %v", err)
	}
	if err := store.Reconfigure(path, 30); !errors.Is(err, errUsageOwnerIdentity) {
		t.Fatalf("added alias went unnoticed: %v", err)
	}
}

// Deliberately bypass the new storage guards, just as v0.7.1 does. Leave this
// non-cooperative writer open with an original v0.7.1 schema and real WAL.
func sqlite071Writer(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openSQLiteDatabase(path, "WAL")
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, "ALTER TABLE store_state DROP COLUMN retention_policy_version")
	recoveryFixtureExec(t, db, "DROP INDEX route_activity_usage_sequence")
	return db
}

// Verify the completed operation and every history representation were
// removed, not only hidden by the new reader's effective age filter.
func assertLegacyHotExpiryRemoved(t *testing.T, db *sql.DB, expired storedUsageRecord) {
	t.Helper()
	operation := recoveryFixtureOperationID(int(expired.Sequence))
	for _, check := range []struct {
		sql string
		arg any
	}{
		{"SELECT count(*) FROM requests WHERE sequence=?", expired.Sequence},
		{"SELECT count(*) FROM minute_aggregates WHERE minute_ns=?", expired.RequestedAt.Truncate(time.Minute).UnixNano()},
		{"SELECT count(*) FROM route_activity WHERE id=?", operation},
		{"SELECT count(*) FROM route_activity_events WHERE operation_id=?", operation},
		{"SELECT count(*) FROM route_activity_usage WHERE sequence=?", expired.Sequence},
	} {
		if n := recoveryFixtureInt(t, db, check.sql, check.arg); n != 0 {
			t.Fatalf("completed expired history remained after hot open: %s = %d", check.sql, n)
		}
	}
}

func TestSQLiteHotUpgradeFromUnguardedLegacyWALStaysWritable(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "legacy.sqlite")
	old := sqlite071Writer(t, path)
	t.Cleanup(func() { _ = old.Close() })
	now := time.Now().UTC()
	rec := recoveryFixtureRecord(4, now.Add(-time.Hour))
	expired := recoveryFixtureRecord(2, now.Add(-31*24*time.Hour))
	recoveryFixtureTx(t, old, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, rec)
		recoveryFixturePut(t, tx, expired)
		recoveryFixtureOperation(t, tx, expired)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=10")
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES('legacy-owner',?)", now.Add(-time.Hour).UnixNano())
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,route,stream) VALUES('still-running','legacy-owner',?,'synthetic',0)", now.Add(-31*24*time.Hour).UnixNano())
	})
	fi := recoveryFixtureStat(t, path)
	if info := recoveryFixtureStat(t, path+"-wal"); info.Size() == 0 {
		t.Fatal("not a live, nonempty legacy WAL")
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM requests WHERE sequence IN (2,4)") != 2 ||
		recoveryFixtureInt(t, old, "SELECT count(*) FROM route_activity WHERE id=? AND finish_ns IS NOT NULL", recoveryFixtureOperationID(2)) != 1 {
		t.Fatal("legacy control lacks genuinely finished expired history or the retained row")
	}
	store, err := openUsageStore(path, 365)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !os.SameFile(fi, recoveryFixtureStat(t, path)) {
		t.Fatal("hot open replaced the live primary")
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM pragma_table_xinfo('store_state') WHERE name='retention_policy_version'") != 0 {
		t.Fatal("compaction marked complete during hot update")
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM route_activity_owners WHERE id='legacy-owner'") != 1 || recoveryFixtureInt(t, old, "SELECT count(*) FROM route_activity WHERE id='still-running'") != 1 {
		t.Fatal("live foreign route was removed by open or pruning")
	}
	page, err := store.Requests(usageFilter{From: now.Add(-365 * 24 * time.Hour), To: now}, "time", "asc", 0, 10)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != rec.Sequence {
		t.Fatalf("new reader did not use 30 days with legacy 365: total=%d err=%v", page.Total, err)
	}
	// The new policy reader opened on the original, still
	// writable WAL. The old connection must see physical cleanup as well.
	assertLegacyHotExpiryRemoved(t, old, expired)
	if err = store.Record(recoveryFixtureRecord(5, now)); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM requests WHERE sequence IN(4,11)") != 2 {
		t.Fatal("legacy writer did not see the new retained usage")
	}
	assertExistingPoolFull(t, store.db, "wal")
	if _, err = store.SavePreferences(defaultDashboardPreferences()); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM store_state WHERE preferences_json IS NOT NULL") != 1 {
		t.Fatal("old connection missed the preferences change")
	}
	recoveryFixtureExec(t, old, "UPDATE route_activity SET finish_ns=?,outcome='success' WHERE id='still-running'", now.UnixNano())
	if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity WHERE outcome='success' AND id='still-running'") != 1 {
		t.Fatal("new connection missed the old writer's completion")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	checkpointFixtureForOfflineCopy(t, old)
	recoveryFixtureClose(t, old)
	copyPath := rollbackCopyFromCheckpointedWALFixture(t, path)
	copyFile := recoveryFixtureStat(t, copyPath)
	prepareOfflineRecoveryFixture(t, copyPath)
	cold, err := openUsageStore(copyPath, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if !os.SameFile(fi, recoveryFixtureStat(t, path)) || os.SameFile(copyFile, recoveryFixtureStat(t, copyPath)) ||
		recoveryFixtureInt(t, cold.db, "SELECT retention_policy_version FROM store_state") != recoveryPolicyVersion {
		t.Fatal("verified cold compaction did not replace only the authorized copy")
	}
	if recoveryFixtureInt(t, cold.db, "SELECT count(*) FROM requests WHERE sequence IN(4,11)") != 2 {
		t.Fatal("cold verified upgrade lost a retained identity")
	}
	recoveryFixtureIntegrity(t, cold.db)
}
func TestSQLiteAmbiguousDamagedLegacyWALIsNeverReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "damaged.sqlite")
	old := sqlite071Writer(t, path)
	defer old.Close()
	recoveryFixtureExec(t, old, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(8,?,?)", time.Now().UnixNano(), []byte("invalid synthetic fixture"))
	recoveryFixtureExec(t, old, "UPDATE store_state SET next_sequence=19")
	main, wal := recoveryFixtureStat(t, path), recoveryFixtureStat(t, path+"-wal")
	if store, err := openUsageStore(path, 30); store != nil || !errors.Is(err, errRecoveryOfflineRequired) {
		if store != nil {
			_ = store.Close()
		}
		t.Fatalf("uncooperative damaged WAL accepted or misclassified: %v", err)
	}
	if !os.SameFile(main, recoveryFixtureStat(t, path)) || !os.SameFile(wal, recoveryFixtureStat(t, path+"-wal")) || wal.Size() != recoveryFixtureStat(t, path+"-wal").Size() {
		t.Fatal("refusal moved or wrote a file")
	}
	if recoveryFixtureInt(t, old, "SELECT count(*) FROM requests WHERE sequence=8 AND payload=?", []byte("invalid synthetic fixture")) != 1 || recoveryFixtureInt(t, old, "SELECT next_sequence FROM store_state") != 19 {
		t.Fatal("refusal changed source content")
	}
	if m, err := readRecoveryMarker(path); err != nil || m != nil {
		t.Fatal("unproved offline repair was started")
	}
}
func TestSQLiteIndependentReadLocksCoexistAndPreventColdMoves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	a, err := acquireUsageFileLock(path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := acquireUsageFileLock(path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if x, err := acquireUsageFileLock(path, false, false); !errors.Is(err, errUsageOwnerBusy) {
		if x != nil {
			_ = x.Close()
		}
		t.Fatalf("cold move not excluded: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	x, err := acquireUsageFileLock(path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = x.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteDelayedOldPathDoesNotWritePhysicallyPromotedReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delayed.sqlite")
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	a, err := s.beginActivity("same-synthetic-id", "test", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.finish("success", now); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconfigure(filepath.Join(t.TempDir(), "other.sqlite"), 30); err != nil {
		t.Fatal(err)
	}
	// The live database moved normally; the old file was then separately
	// replaced by a verified store at the same path, with an intentionally
	// colliding synthetic operation ID. No delayed delivery may write there.
	old := path + ".saved"
	if err = os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	replacement, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	b, err := replacement.beginActivity(a.id, "new", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.finish("success", now); err != nil {
		t.Fatal(err)
	}
	if err = s.recordUsage(storedUsageRecord{RequestedAt: now}, a.id, 1, a); !errors.Is(err, errUsageOwnerIdentity) {
		t.Fatalf("write redirected to different SQLite file: %v", err)
	}
	if recoveryFixtureInt(t, replacement.db, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("physically unrelated DB received a delayed write")
	}
}

func assertExistingPoolFull(t *testing.T, db *sql.DB, journal string) {
	t.Helper()
	ctx := context.Background()
	a, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for i, c := range []*sql.Conn{a, b} {
		for key, want := range map[string]string{"synchronous": "2", "foreign_keys": "1", "busy_timeout": fmt.Sprint(sqliteBusyTimeoutMS), "journal_mode": journal} {
			var got string
			if err = c.QueryRowContext(ctx, "PRAGMA "+key).Scan(&got); err != nil || got != want {
				t.Fatalf("pool connection %d PRAGMA %s = %q, %v; want %q", i, key, got, err, want)
			}
		}
	}
}

func TestSQLiteVerifiedSharedAndDelayedPoolsPreservePerConnectionFull(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.sqlite")
	s, err := openUsageStore(oldPath, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	original := s.current.Load().file
	// Distinct sql.DB serving the same WAL (not the same-registry shortcut).
	warm, err := openSharedVerifiedUsage(oldPath, "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	assertExistingPoolFull(t, warm, "wal")
	recoveryFixtureClose(t, warm)
	if err = s.Reconfigure(filepath.Join(dir, "other.sqlite"), 30); err != nil {
		t.Fatal(err)
	}
	late, guard, err := openExistingUsageForDelivery(oldPath, original)
	if err != nil {
		t.Fatal(err)
	}
	assertExistingPoolFull(t, late, "wal")
	if err = closeUsageWithGuard(late, guard); err != nil {
		t.Fatal(err)
	}
	// A pool bound to an existing rollback-mode file does not rewrite mode.
	path := filepath.Join(dir, "delete.sqlite")
	recoveryFixtureClose(t, recoveryFixtureNew(t, path, true))
	mode, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, mode)
	assertExistingPoolFull(t, mode, "delete")
}

func TestSQLiteDelayedDeliveryAfterPathReturnUsesOriginalInodeOnly(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "a.sqlite")
			s, err := openUsageStore(path, 30)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Now().UTC()
			first := s.current.Load()
			a, err := s.beginActivity("queued", "original", false, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.finish("success", now); err != nil {
				t.Fatal(err)
			}
			if err = s.Reconfigure(filepath.Join(root, "b.sqlite"), 30); err != nil {
				t.Fatal(err)
			}
			if changed {
				if err = os.Rename(path, path+".original-fixture"); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.Reconfigure(path, 30); err != nil {
				t.Fatal(err)
			}
			if current := s.current.Load(); current == first || os.SameFile(current.file, first.file) == changed {
				t.Fatal("fixture did not prove a new pool and requested physical identity")
			}
			if changed {
				other, e := s.beginActivity(a.id, "colliding", false, now)
				if e != nil {
					t.Fatal(e)
				}
				if err = other.finish("success", now); err != nil {
					t.Fatal(err)
				}
			}
			rec := storedUsageRecord{RequestedAt: now, TotalTokens: 34}
			err = s.recordUsage(rec, a.id, 1, a)
			if changed {
				if !errors.Is(err, errUsageOwnerIdentity) || recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 0 || recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM route_activity_usage") != 0 {
					t.Fatalf("queued callback wrote into the physically different A file: %v", err)
				}
			} else {
				if err != nil || recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM route_activity_usage WHERE operation_id='queued'") != 1 {
					t.Fatalf("normal same-inode path return was blocked: %v", err)
				}
			}
		})
	}
}

func TestSQLiteNewPoolPublishesConsistentlyWithOldRetirementError(t *testing.T) {
	// This synthetic fault deliberately leaves a poisoned lifetime owner in
	// the process registry. Running the exact check in a child protects other
	// tests without clearing or relaxing any failed-close protection.
	const testName = "TestSQLiteNewPoolPublishesConsistentlyWithOldRetirementError"
	const child = "MODEL_ROUTER_TEST_RETIREMENT_CHILD"
	const receipt = "forced retirement assertions completed in isolated child"
	args := []string{"-test.run=^" + testName + "$", "-test.count=1", "-test.v"}
	if os.Getenv(child) == "1" {
		// An inherited or accidental flag must never poison a test binary
		// running additional tests.
		if !slices.Equal(os.Args[1:], args) {
			t.Fatal("retirement fixture requires an isolated single-test child")
		}
		checkSQLiteNewPoolPublishesConsistentlyWithOldRetirementError(t)
		t.Log(receipt)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(recoveryFixtureChildEnvironment(t), child+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated retirement test failed: %v; context: %v\n%s", err, ctx.Err(), out)
	}
	terminal := []byte("--- PASS: " + testName + " (")
	if bytes.Count(out, terminal) != 1 || bytes.Count(out, []byte(receipt)) != 1 || bytes.Contains(out, []byte("--- SKIP:")) {
		t.Fatalf("missing single executed retirement child pass:\n%s", out)
	}
	t.Log(receipt + "; child PASS and exit 0")
}

func checkSQLiteNewPoolPublishesConsistentlyWithOldRetirementError(t *testing.T) {
	root := t.TempDir()
	s, err := openUsageStore(filepath.Join(root, "first.sqlite"), 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := s.current.Load()
	// One closed descriptor makes retirement return a real typed error.
	// The second lock descriptor is still owned and is released during Close.
	if err = old.guard.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconfigure(filepath.Join(root, "second.sqlite"), 30); err != nil {
		t.Fatalf("already published successor was reported as failed configuration: %v", err)
	}
	current := s.current.Load()
	if current == old || current.db != s.db || filepath.Base(s.path) != "second.sqlite" || !old.poisoned {
		t.Fatal("serving pool does not match returned registration, or old uncertainty was ignored")
	}
	if err = s.Record(storedUsageRecord{RequestedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM requests") != 1 {
		t.Fatal("successor did not serve")
	}
}

func TestSQLiteLateDeliveryRefusesUnsafeSidecarsWithoutWriting(t *testing.T) {
	for _, sidecar := range []string{"-journal", "-shm", "-wal", ".sqlite-v1.migrating"} {
		t.Run(sidecar, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "first.sqlite")
			s, err := openUsageStore(path, 30)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Now().UTC()
			a, err := s.beginActivity("late-fixture", "synthetic", false, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.finish("success", now); err != nil {
				t.Fatal(err)
			}
			if err = s.Reconfigure(filepath.Join(root, "next.sqlite"), 30); err != nil {
				t.Fatal(err)
			}
			name := path + sidecar
			body := []byte("synthetic unrecognized sidecar")
			if sidecar == "-wal" {
				foreign := filepath.Join(root, "unrelated")
				recoveryFixtureWriteNew(t, foreign, body)
				if err = os.Link(foreign, name); err != nil {
					t.Skipf("hardlinks unavailable: %v", err)
				}
			} else {
				recoveryFixtureWriteNew(t, name, body)
			}
			before := recoveryFixtureFile(t, path)
			err = s.recordUsage(storedUsageRecord{RequestedAt: now}, a.id, 1, a)
			if !errors.Is(err, errRecoveryIdentity) && !errors.Is(err, errUsageOwnerIdentity) {
				t.Fatalf("unsafe delayed delivery sidecar admitted: %v", err)
			}
			if !bytes.Equal(before, recoveryFixtureFile(t, path)) || !bytes.Equal(body, recoveryFixtureFile(t, name)) {
				t.Fatal("refusal wrote history or consumed a sidecar")
			}
			if recoveryFixtureInt(t, s.db, "SELECT COUNT(*) FROM requests") != 0 {
				t.Fatal("refused write redirected to current data path")
			}
		})
	}
}

func TestSQLiteLiveFilesystemAliasReusesPoolAndRetentionTimer(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "Directory", "router.sqlite")
	one, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	otherPath := filepath.Join(parent, "DIRECTORY", "ROUTER.SQLITE")
	stat, statErr := os.Stat(otherPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal(statErr)
	}
	alias := statErr == nil && os.SameFile(stat, one.current.Load().file)
	two, err := openUsageStore(otherPath, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	a, b := one.current.Load(), two.current.Load()
	if alias {
		if a != b || a.maintenance == nil {
			t.Fatal("a filesystem alias opened a second pool or timer")
		}
		if err = one.Close(); err != nil {
			t.Fatal(err)
		}
		if err = two.Record(storedUsageRecord{RequestedAt: time.Now().UTC()}); err != nil {
			t.Fatal("second alias lost the shared pool", err)
		}
	} else if a == b || os.SameFile(a.file, b.file) {
		t.Fatal("on a case-sensitive volume a distinct database cannot share another pool")
	}
}
