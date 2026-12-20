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
	one := openTestUsageStore(t, path)
	two := openTestUsageStore(t, path)
	g := one.current.Load()
	if two.current.Load() != g || g.maintenance == nil {
		t.Fatal("same-runtime stores did not share the verified owner and timer")
	}
	g.noteError(errors.Join(sqlite3.Error{Code: sqlite3.ErrBusy}, errors.New("synthetic unrelated cleanup error")))
	if one.LastError() != "" || two.LastError() != "" {
		t.Fatal("an operational-only failure incorrectly latched the live warning")
	}
	err := one.readSnapshot(func(connection *sql.Conn) error {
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
	if err := two.Record(storedUsageRecord{RequestedAt: time.Now().UTC(), Attribution: attributionDirect, ProviderModel: "synthetic"}); !errors.Is(err, errInvalidSQLiteHistory) {
		t.Fatal("write allowed on damaged handle", err)
	}
	if err := two.Reconfigure(path); err != nil {
		t.Fatal(err)
	}
	if one.LastError() != usageCorruptionWarning || two.LastError() != usageCorruptionWarning {
		t.Fatal("unrelated success cleared corruption")
	}
	if err := one.Close(); err != nil {
		t.Fatal(err)
	}
	if l, e := acquireUsageFileLock(path); !errors.Is(e, errUsageOwnerBusy) {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("not owned until last handle: %v", e)
	}
	if err := two.Close(); err != nil {
		t.Fatal(err)
	}
	if err := one.Reconfigure(path); err != nil {
		t.Fatal(err)
	}
	if one.current.Load() == g || one.LastError() != "" {
		t.Fatal("genuine verified reopen did not create a clean pool")
	}
}
func TestSQLiteOwnerRejectsAliasedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "original.db")
	store := openTestUsageStore(t, path)
	alias := filepath.Join(dir, "other.db")
	if err := os.Link(path, alias); err != nil {
		t.Skipf("hardlinks unavailable on fixture filesystem: %v", err)
	}
	if s, err := openUsageStore(alias); !errors.Is(err, errUsageOwnerIdentity) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("ambiguous hardlink accepted: %v", err)
	}
	if err := store.Reconfigure(path); !errors.Is(err, errUsageOwnerIdentity) {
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
	recoveryFixtureExec(t, db, releasedMinuteDDL)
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
		{"SELECT count(*) FROM route_activity WHERE id=?", operation},
		{"SELECT count(*) FROM route_activity_events WHERE operation_id=?", operation},
		{"SELECT count(*) FROM route_activity_usage WHERE sequence=?", expired.Sequence},
	} {
		if n := recoveryFixtureInt(t, db, check.sql, check.arg); n != 0 {
			t.Fatalf("completed expired history remained after hot open: %s = %d", check.sql, n)
		}
	}
}

func TestSQLiteAmbiguousDamagedLegacyWALIsNeverReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "damaged.sqlite")
	old := sqlite071Writer(t, path)
	defer old.Close()
	recoveryFixtureExec(t, old, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(8,?,?)", time.Now().UnixNano(), []byte("invalid synthetic fixture"))
	recoveryFixtureExec(t, old, "UPDATE store_state SET next_sequence=19")
	main, wal := recoveryFixtureStat(t, path), recoveryFixtureStat(t, path+"-wal")
	if store, err := openUsageStore(path); store != nil || !errors.Is(err, errLegacyImport) {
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
	if err := absentRecoveryFile(recoveryMarkerName(path)); err != nil {
		t.Fatal("unproved offline repair was started")
	}
}
func TestSQLiteExclusiveOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openTestUsageStore(t, path)
	if guard, err := acquireUsageFileLock(path); !errors.Is(err, errUsageOwnerBusy) {
		t.Fatal("second owner admitted", err, guard.Close())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	guard, err := acquireUsageFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = guard.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path + ".open-gate"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected open gate")
	}
}

func TestSQLiteDelayedOldPathDoesNotWritePhysicallyPromotedReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delayed.sqlite")
	s := openTestUsageStore(t, path)
	now := time.Now().UTC()
	a, err := s.beginActivity("same-synthetic-id", "test", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.finish("success", now); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconfigure(filepath.Join(t.TempDir(), "other.sqlite")); err != nil {
		t.Fatal(err)
	}
	// The live database moved normally; the old file was then separately
	// replaced by a verified store at the same path, with an intentionally
	// colliding synthetic operation ID. No delayed delivery may write there.
	old := path + ".saved"
	if err = os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	replacement := openTestUsageStore(t, path)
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
	s := openTestUsageStore(t, oldPath)
	original := s.current.Load().file
	// Distinct sql.DB serving the same WAL (not the same-registry shortcut).
	warm, err := openVerifiedUsage(oldPath, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	assertExistingPoolFull(t, warm, "wal")
	recoveryFixtureClose(t, warm)
	if err = s.Reconfigure(filepath.Join(dir, "other.sqlite")); err != nil {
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

func TestSQLiteDelayedWarningUsesVerifiedPool(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.db")
	s := openTestUsageStore(t, path)
	now := time.Now().UTC()
	a, err := s.beginActivity("late", "route", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.finish("success", now); err != nil {
		t.Fatal(err)
	}
	s.current.Load().noteError(errInvalidSQLiteHistory)
	if err := s.Reconfigure(filepath.Join(root, "b.db")); err != nil {
		t.Fatal(err)
	}
	rec := recoveryFixtureRecord(0, now)
	if err := s.recordUsage(rec, a.id, 1, a); !errors.Is(err, errInvalidSQLiteHistory) {
		t.Fatalf("unverified delivery: %v", err)
	}
	serving := openTestUsageStore(t, path)
	if err := s.recordUsage(rec, a.id, 1, a); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, serving.db, "SELECT count(*) FROM route_activity_usage WHERE operation_id='late'") != 1 {
		t.Fatal("verified pool lost delayed usage")
	}
}

func TestSQLiteDelayedDeliveryAfterPathReturnUsesOriginalInodeOnly(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "a.sqlite")
			s := openTestUsageStore(t, path)
			now := time.Now().UTC()
			first := s.current.Load()
			a, err := s.beginActivity("queued", "original", false, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.finish("success", now); err != nil {
				t.Fatal(err)
			}
			if err = s.Reconfigure(filepath.Join(root, "b.sqlite")); err != nil {
				t.Fatal(err)
			}
			if changed {
				if err = os.Rename(path, path+".original-fixture"); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.Reconfigure(path); err != nil {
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
	s := openTestUsageStore(t, filepath.Join(root, "first.sqlite"))
	old := s.current.Load()
	// One closed descriptor makes retirement return a real typed error.
	// The second lock descriptor is still owned and is released during Close.
	if err := old.guard.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconfigure(filepath.Join(root, "second.sqlite")); err != nil {
		t.Fatalf("already published successor was reported as failed configuration: %v", err)
	}
	current := s.current.Load()
	if current == old || current.db != s.db || filepath.Base(s.path) != "second.sqlite" || !old.poisoned {
		t.Fatal("serving pool does not match returned registration, or old uncertainty was ignored")
	}
	if err := s.Record(storedUsageRecord{RequestedAt: time.Now().UTC()}); err != nil {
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
			s := openTestUsageStore(t, path)
			now := time.Now().UTC()
			a, err := s.beginActivity("late-fixture", "synthetic", false, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.finish("success", now); err != nil {
				t.Fatal(err)
			}
			if err = s.Reconfigure(filepath.Join(root, "next.sqlite")); err != nil {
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
	one := openTestUsageStore(t, path)
	otherPath := filepath.Join(parent, "DIRECTORY", "ROUTER.SQLITE")
	stat, statErr := os.Stat(otherPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal(statErr)
	}
	alias := statErr == nil && os.SameFile(stat, one.current.Load().file)
	two := openTestUsageStore(t, otherPath)
	a, b := one.current.Load(), two.current.Load()
	if alias {
		if a != b || a.maintenance == nil {
			t.Fatal("a filesystem alias opened a second pool or timer")
		}
		if err := one.Close(); err != nil {
			t.Fatal(err)
		}
		if err := two.Record(storedUsageRecord{RequestedAt: time.Now().UTC()}); err != nil {
			t.Fatal("second alias lost the shared pool", err)
		}
	} else if a == b || os.SameFile(a.file, b.file) {
		t.Fatal("on a case-sensitive volume a distinct database cannot share another pool")
	}
}
