package main

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestSQLiteInterruptedRetentionCatchesUpOnOpen(t *testing.T) {
	s, _ := newRetentionFixture(t)
	h := s.current.Load()
	now := time.Now().UTC()
	old := now.Add(-31 * 24 * time.Hour)
	for i := 0; i < retentionBatchSize+1; i++ {
		insertRetentionRecord(t, s, recoveryFixtureRecord(0, old), old)
	}
	stop := errors.New("stop after first committed batch")
	p := newRetentionPass(h.db, now, h.id)
	p.afterCommit = func(string) error { return stop }
	if err := p.execute(t.Context()); !errors.Is(err, stop) || p.counts.Requests != retentionBatchSize {
		t.Fatal("expected interruption after bounded commit", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := openUsageStore(h.path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !os.SameFile(h.file, next.current.Load().file) || retentionInt(t, next.db, "SELECT count(*) FROM requests") != 0 || retentionInt(t, next.db, "SELECT count(*) FROM minute_aggregates") != 0 {
		t.Fatal("incomplete startup cleanup")
	}
	if retentionInt(t, next.db, "SELECT count(*) FROM sqlite_schema WHERE name=?", retentionScheduleTable) != 0 {
		t.Fatal("created redundant scheduler state")
	}
}
