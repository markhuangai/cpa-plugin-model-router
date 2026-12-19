package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteOpenGateTimesOutAndReportsFirstContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap.db")
	held, err := acquireUsageOpenGateWithTimeout(path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	const limit = 65 * time.Millisecond
	type result struct {
		err     error
		elapsed time.Duration
		waits   int
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		waits := 0
		other, err := acquireUsageOpenGateWithTimeout(path, limit, func() { waits++ })
		if other != nil {
			err = errors.Join(err, other.Close())
		}
		done <- result{err, time.Since(start), waits}
	}()
	select {
	case got := <-done:
		if !errors.Is(got.err, errUsageOwnerBusy) || got.elapsed < limit || got.waits != 1 {
			t.Fatalf("contended bootstrap: elapsed=%s waits=%d err=%v", got.elapsed, got.waits, got.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("bootstrap blocked despite the configured timeout")
	}

	// The bootstrap turnstile is separate from the normal lifetime lock.
	first, err := acquireUsageFileLock(path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := acquireUsageFileLock(path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	waited := false
	opened, err := acquireUsageOpenGateWithTimeout(path, limit, func() { waited = true })
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if waited {
		t.Fatal("an uncontended bootstrap reported a wait")
	}
}

func TestSQLiteOpenGateDoesNotRetryAnOperationalLockFailure(t *testing.T) {
	want := errors.New("synthetic lock failure")
	calls, waits := 0, 0
	ok, err := tryUsageSidecarLock(func() (bool, error) {
		calls++
		return false, want
	}, time.Second, func() { waits++ })
	if ok || !errors.Is(err, want) || calls != 1 || waits != 0 {
		t.Fatalf("retried an operational failure: attempts=%d waits=%d err=%v", calls, waits, err)
	}
}
