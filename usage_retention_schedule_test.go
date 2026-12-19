package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func assertScheduledRetentionDay(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	const present = "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?"
	if want == "" {
		if retentionInt(t, db, present, retentionScheduleTable) != 0 {
			t.Fatal("an incomplete scheduled pass published a durable day")
		}
		return
	}
	got, err := readRetentionScheduleDay(t.Context(), db)
	if err != nil || got != want {
		t.Fatalf("scheduled day = %q, want %q: %v", got, want, err)
	}
}

func TestSQLiteScheduledRetentionOnePhysicalPassAndLegacyMarker(t *testing.T) {
	s, now := newRetentionFixture(t)
	h := s.current.Load()
	// All scheduling/clock control in this fixture is synthetic.
	h.maintenance.stopAndWait()
	peer := foreignRetentionPool(t, s)
	if peer == h.db {
		t.Fatal("test must model independent library pools")
	}
	if err := absentRecoveryFile(h.path + retentionScheduleSuffix); err != nil {
		t.Fatal("ordinary open created a scheduled-only sidecar", err)
	}
	assertScheduledRetentionDay(t, peer, "")
	today := now.Format(time.DateOnly)
	old := usageRetentionCutoff(now).Add(-time.Nanosecond)
	if err := foreignRetentionAppend(peer, recoveryFixtureRecord(0, old)); err != nil {
		t.Fatal(err)
	}
	// v0.7.1 writes this same field after applying its own configured
	// window, which can be 365 days. It cannot certify our 30-day pass.
	execRetention(t, peer, "UPDATE store_state SET last_prune_day=? WHERE id=1", today)
	entered, unblock := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	var passErr error
	var arrived, finish sync.Once
	release := func() { finish.Do(func() { close(unblock) }) }
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	a := newRetentionPass(h.db, now, "candidate-a")
	a.afterCommit = func(phase string) error {
		if phase != "requests" {
			return nil
		}
		arrived.Do(func() { close(entered) })
		select {
		case <-unblock:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	go func() {
		defer close(done)
		passErr = a.runScheduled(ctx, h.path, h.file)
	}()
	// Even an early assertion failure releases the fixture and joins it
	// before the test cleanup closes either synthetic database pool.
	defer func() { release(); <-done }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("scheduled pass did not start despite legacy marker", ctx.Err())
	}
	if retentionInt(t, peer, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("first bounded batch did not physically prune expired usage")
	}
	assertScheduledRetentionDay(t, peer, "")
	b := newRetentionPass(peer, now, "candidate-b")
	seenB := 0
	b.afterCommit = func(string) error { seenB++; return nil }
	if err := b.runScheduled(ctx, h.path, h.file); !errors.Is(err, errRetentionScheduleBusy) || seenB != 0 {
		t.Fatalf("independent library was not blocked before any scheduled batch: callback=%d err=%v", seenB, err)
	}
	// A callback can commit a real write while the first library retains
	// the native schedule lock between SQLite transactions.
	insertRetentionRecord(t, s, recoveryFixtureRecord(0, now), now)
	if retentionInt(t, peer, "SELECT count(*) FROM requests") != 1 {
		t.Fatal("scheduled admission blocked the ordinary writer")
	}
	release()
	<-done
	if passErr != nil {
		t.Fatal(passErr)
	}
	if a.counts.Requests != 1 {
		t.Fatalf("first pass committed %d expired records", a.counts.Requests)
	}
	assertScheduledRetentionDay(t, peer, today)
	if err := b.runScheduled(ctx, h.path, h.file); err != nil || seenB != 0 {
		t.Fatalf("already completed day was rerun: callback=%d err=%v", seenB, err)
	}
	if _, err := usageFileIdentity(h.path + retentionScheduleSuffix); err != nil {
		t.Fatal("no stable scheduled admission companion", err)
	}

	tomorrow := now.Add(24 * time.Hour)
	held := newRetentionPass(peer, tomorrow, "candidate-b")
	if err := held.runScheduled(ctx, h.path, h.file); err != nil {
		t.Fatal(err)
	}
	assertScheduledRetentionDay(t, peer, tomorrow.Format(time.DateOnly))
	overdue := newRetentionPass(h.db, now, "old-timer")
	overdue.afterCommit = func(string) error { return errors.New("obsolete time has no work") }
	if err := overdue.runScheduled(ctx, h.path, h.file); err != nil {
		t.Fatal(err)
	}
	assertScheduledRetentionDay(t, peer, tomorrow.Format(time.DateOnly))
}

func TestSQLiteScheduledRetentionFailureAndIndependentOpenCatchUp(t *testing.T) {
	s, _ := newRetentionFixture(t)
	h := s.current.Load()
	h.maintenance.stopAndWait()
	peer := foreignRetentionPool(t, s)
	now := time.Now().UTC()
	expired := now.Add(-31 * 24 * time.Hour)
	if err := foreignRetentionAppend(peer, recoveryFixtureRecord(0, expired)); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("synthetic interruption between committed batches")
	failed := newRetentionPass(h.db, now, "candidate-a")
	failed.afterCommit = func(phase string) error {
		if phase == "requests" {
			return stop
		}
		return nil
	}
	if err := failed.runScheduled(t.Context(), h.path, h.file); !errors.Is(err, stop) {
		t.Fatalf("expected the synthetic interruption: %v", err)
	}
	if failed.counts.Requests != 1 || retentionInt(t, peer, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("test did not interrupt after a real bounded commit")
	}
	assertScheduledRetentionDay(t, peer, "")
	retry := newRetentionPass(peer, now, "candidate-b")
	if err := retry.runScheduled(t.Context(), h.path, h.file); err != nil {
		t.Fatalf("successor could not retry after failed owner released admission: %v", err)
	}
	assertScheduledRetentionDay(t, peer, now.Format(time.DateOnly))

	// Orig v0.7.1 may still insert a 31-day-old callback with its legacy
	// 365-day setting. A current scheduled duplicate must not rerun, but
	// the next genuine ordinary open still catches up with the active WAL.
	if err := foreignRetentionAppend(peer, recoveryFixtureRecord(0, expired)); err != nil {
		t.Fatal(err)
	}
	duplicate := newRetentionPass(h.db, now, "candidate-a")
	if err := duplicate.runScheduled(t.Context(), h.path, h.file); err != nil || retentionInt(t, peer, "SELECT count(*) FROM requests") != 1 {
		t.Fatalf("completed current marker did not skip duplicate scheduled work: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openUsageStore(h.path, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !os.SameFile(h.file, reopened.current.Load().file) || retentionInt(t, peer, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("genuine open failed to catch up independently on the same WAL")
	}
	assertScheduledRetentionDay(t, peer, now.Format(time.DateOnly))
}

func TestSQLiteScheduledRetentionTimerRetriesContendedSameDay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	due := nextRetentionMidnight(time.Now())
	stamp := due
	sleeps := make(chan time.Duration, 1)
	ticks := make(chan time.Time)
	attempts := make(chan time.Time, 2)
	reported := make(chan error, 2)
	m := runRetentionTimer(due, func() time.Time { return stamp }, func(timer context.Context, d time.Duration) bool {
		select {
		case sleeps <- d:
		case <-timer.Done():
			return false
		}
		select {
		case stamp = <-ticks:
			return true
		case <-timer.Done():
			return false
		}
	}, func(fn func()) bool { fn(); return true }, func(err error) { reported <- err }, func(_ context.Context, now time.Time) error {
		attempts <- now
		if now.Equal(due) {
			return errRetentionScheduleBusy
		}
		return nil
	})
	defer m.stopAndWait()
	wait := func(ch <-chan time.Duration) time.Duration {
		t.Helper()
		select {
		case d := <-ch:
			return d
		case <-ctx.Done():
			t.Fatal("timer did not produce a scheduled wait")
			return 0
		}
	}
	if d := wait(sleeps); d != retentionScheduleRetry {
		t.Fatalf("competing timer should retry on same UTC day, waited %s", d)
	}
	afterRetry := due.Add(retentionScheduleRetry)
	select {
	case ticks <- afterRetry:
	case <-ctx.Done():
		t.Fatal("timer did not accept an idle tick")
	}
	if d := wait(sleeps); d != 24*time.Hour-retentionScheduleRetry || len(attempts) != 2 || len(reported) != 0 {
		t.Fatalf("timer should run once now then await next UTC day: wait=%s attempts=%d errors=%d", d, len(attempts), len(reported))
	}
	if first, next := <-attempts, <-attempts; !first.Equal(due) || !next.Equal(afterRetry) {
		t.Fatalf("failure takeover did not stay within the same day: %s, %s", first, next)
	}
}

func TestSQLiteVerifiedRecoveryPreservesScheduledRetentionDay(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "schedule.sqlite")
	db := recoveryFixtureNew(t, path, false)
	// This source is a synthetic recognized old-policy database that
	// already completed one current scheduled pass (e.g. after hot swap).
	stamp := time.Now().UTC().Add(-time.Hour)
	day := stamp.Add(-24 * time.Hour).Format(time.DateOnly)
	record := recoveryFixtureRecord(7, stamp)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, record)
		recoveryFixtureOperation(t, tx, record)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=27,last_prune_day=?,prices_json=?,preferences_json=? WHERE id=1", day, []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs)
		if err := recordRetentionScheduleDay(tx, day); err != nil {
			t.Fatal(err)
		}
	})
	recoveryFixtureClose(t, db)
	before := recoveryFixtureStat(t, path)
	prepareOfflineRecoveryFixture(t, path)
	s, err := openUsageStore(path, 365)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if os.SameFile(before, recoveryFixtureStat(t, path)) ||
		retentionInt(t, s.db, "SELECT retention_policy_version FROM store_state") != recoveryPolicyVersion ||
		retentionInt(t, s.db, "SELECT count(*) FROM requests WHERE sequence=7") != 1 ||
		retentionInt(t, s.db, "SELECT next_sequence=27 AND prices_json=? AND preferences_json=? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
		t.Fatal("verified replacement failed storage/state parity")
	}
	assertScheduledRetentionDay(t, s.db, day)
	recoveryFixtureCheckLinkedHistory(t, s.db, map[int]storedUsageRecord{7: record})
	recoveryFixtureIntegrity(t, s.db)
	if err := absentRecoveryFile(path + retentionScheduleSuffix); err != nil {
		t.Fatal("offline verification/open catch-up created the scheduled-only lock", err)
	}
}
