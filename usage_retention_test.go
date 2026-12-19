package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func newRetentionFixture(t *testing.T) (*usageStore, time.Time) {
	t.Helper()
	s, err := openUsageStore(filepath.Join(t.TempDir(), "synthetic.db"), 365)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	// Keep the synthetic clock ahead of the actual lifecycle-owned midnight.
	return s, time.Now().UTC().Add(60 * 24 * time.Hour).Truncate(time.Hour).Add(32*time.Second + 123*time.Nanosecond)
}
func retentionInt(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func insertRetentionRecord(t *testing.T, s *usageStore, r storedUsageRecord, asOf time.Time) {
	t.Helper()
	if err := s.recordUsageAt(r, "", 0, nil, asOf); err != nil {
		t.Fatal(err)
	}
}
func execRetention(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}
func retentionFixtureRoute(t *testing.T, db *sql.DB, id, owner string, at time.Time, finished bool) {
	t.Helper()
	var end any
	if finished {
		end = at.Add(time.Nanosecond).UnixNano()
	}
	execRetention(t, db, `INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream,outcome) VALUES(?,?,?,?,'test-route',0,'success')`, id, owner, at.UnixNano(), end)
}

func TestSQLiteRollingHistoryDuringCleanupLag(t *testing.T) {
	s, now := newRetentionFixture(t)
	offset := time.FixedZone("west", -5*60*60)
	cut := usageRetentionCutoff(now.In(offset))
	if cut.Location() != time.UTC || now.Sub(cut) != 30*24*time.Hour || !s.RetainedSince(now).Equal(cut) {
		t.Fatalf("cutoff %s", cut)
	}
	old := cut.Add(-time.Nanosecond)
	for i, stamp := range []time.Time{old, cut, cut.Add(time.Nanosecond)} {
		insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: stamp, Attribution: attributionDirect, ProviderModel: "kept", TotalTokens: uint64(1 << i)}, stamp)
	}
	if err := s.recordUsageAt(storedUsageRecord{RequestedAt: old}, "", 0, nil, now); !errors.Is(err, errUsageHistoryExpired) {
		t.Fatalf("late callback: %v", err)
	}
	if retentionInt(t, s.db, `SELECT next_sequence FROM store_state`) != 3 || retentionInt(t, s.db, `SELECT count(*) FROM requests`) != 3 {
		t.Fatal("expired callback allocated a sequence or duplicated stored usage")
	}
	opts := usagePageOptions{Sort: "time", Order: "asc", Offset: 1, Limit: 1}
	group := usageGroupOptions{"provider_model", usagePageOptions{Sort: "requests", Order: "desc", Limit: 5}}
	for _, filter := range []usageFilter{{}, {ProviderModel: "kept", From: old.Add(-time.Hour)}} {
		result, err := s.queryUsageAt(filter, "minute", &group, &opts, now)
		if err != nil || result.Overview.Summary.Requests != 2 || result.Overview.Summary.TotalTokens != 6 ||
			!result.Overview.RetainedSince.Equal(cut) || result.Groups.Total != 1 || result.Groups.Items[0].Requests != 2 ||
			result.Requests.Total != 2 || len(result.Requests.Items) != 1 || result.Requests.Items[0].Sequence != 3 {
			t.Fatalf("rolling view %#v, err=%v", result, err)
		}
	}
	for _, end := range []time.Time{old, cut} {
		result, err := s.queryUsageAt(usageFilter{From: old.Add(-time.Hour), To: end}, "minute", &group, &opts, now)
		if err != nil || result.Overview.Summary.Requests != 0 || result.Groups.Total != 0 || result.Requests.Total != 0 || len(result.Requests.Items) != 0 {
			t.Fatalf("wholly expired view %#v, err=%v", result, err)
		}
	}

	retentionFixtureRoute(t, s.db, "expired", "gone", old, true)
	retentionFixtureRoute(t, s.db, "current", "gone", cut, true)
	retentionFixtureRoute(t, s.db, "abandoned", "gone", old, false)
	active, err := s.beginActivity("held", "route", false, old)
	if err != nil {
		t.Fatal(err)
	}
	defer active.finish("success", now)
	for i := 1; i <= 3; i++ {
		execRetention(t, s.db, `INSERT INTO route_activity_usage VALUES('current',1,?)`, i)
	}
	hist, err := s.listActivity(false, 0, 1, now)
	if err != nil || hist.Total != 1 || len(hist.Items) != 1 || hist.Items[0].ID != "current" {
		t.Fatalf("history during lag %#v, %v", hist, err)
	}
	hist, err = s.listActivity(false, 1, 1, now)
	if err != nil || hist.Total != 1 || len(hist.Items) != 0 {
		t.Fatalf("offset after trimming %#v, %v", hist, err)
	}
	live, err := s.listActivity(true, 0, 3, now)
	if err != nil || live.Total != 1 || live.Items[0].ID != "held" {
		t.Fatalf("late heartbeat %#v, %v", live, err)
	}
	for _, id := range []string{"expired", "abandoned"} {
		if _, err := s.activityDetail(id, now); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("expired detail %s: %v", id, err)
		}
	}
	d, err := s.activityDetail("current", now)
	if err != nil || len(d.Usage) != 2 || d.Usage[0].TotalTokens != 2 || d.Usage[1].TotalTokens != 4 {
		t.Fatalf("linked history %#v, %v", d, err)
	}
	d, err = s.activityDetail("held", now)
	if err != nil || d.Outcome != "live" {
		t.Fatalf("ongoing detail %#v, %v", d, err)
	}
}

func TestSQLiteBoundedLinkedPruningAndPartialMinute(t *testing.T) {
	s, now := newRetentionFixture(t)
	db := s.db
	cut := usageRetentionCutoff(now)
	// One operation links hundreds of requests; one expired request has more
	// links than a batch. Give another expired operation thousands of events.
	const n = 3*retentionBatchSize + 19
	old := cut.Add(-time.Nanosecond)
	retentionFixtureRoute(t, db, "old", "stale", old, true)
	retentionFixtureRoute(t, db, "alive-parent", "none", cut, true)
	execRetention(t, db, `INSERT INTO route_activity_owners VALUES('stale',?)`, old.UnixNano())
	held, err := s.beginActivity("late-heartbeat", "route", false, old)
	if err != nil {
		t.Fatal(err)
	}
	defer held.finish("success", now)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const reserved = "not-a-token-synthetic-page"
	for i := 1; i <= n+2; i++ {
		stamp := old
		if i > n {
			stamp = cut.Add(time.Duration(i - n - 1))
		}
		r := storedUsageRecord{Sequence: uint64(i), RequestedAt: stamp, Attribution: attributionDirect, ProviderModel: "standard", Source: strings.Repeat(reserved, 20), Failed: true, StatusCode: 429, InputTokens: 2, OutputTokens: 3, TotalTokens: 5, LatencyNS: 27, TTFTNS: 3, CacheReadTokens: 2}
		bytes, err := json.Marshal(r)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err = tx.Exec(`INSERT INTO requests VALUES(?,?,?)`, i, stamp.UnixNano(), bytes); err == nil {
			err = updateMinuteAggregateSQLite(tx, r)
		}
		if err == nil {
			_, err = tx.Exec(`INSERT INTO route_activity_usage VALUES('alive-parent',1,?)`, i)
		}
		if err == nil {
			_, err = tx.Exec(`INSERT INTO route_activity_events VALUES('old',?,'{"event":"test"}')`, i)
		}
		if err == nil && i <= n {
			id := fmt.Sprintf("new-%04d", i)
			_, err = tx.Exec(`INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream) VALUES(?,'none',?,?,'r',0)`, id, cut.UnixNano(), cut.UnixNano())
			if err == nil {
				_, err = tx.Exec(`INSERT INTO route_activity_usage VALUES(?,1,1)`, id)
			}
		}
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if _, err = tx.Exec(`UPDATE store_state SET next_sequence=?, last_prune_day='2000-01-01'`, n+2); err == nil {
		err = tx.Commit()
	} else {
		tx.Rollback()
	}
	if err != nil {
		t.Fatal(err)
	}
	// Explain the unforced parent delete against the populated linked
	// fixture, before pruning. Use one physical connection so the FK
	// setting and SQLite's real cascade plan cannot refer to different
	// connections in the pool.
	if links := retentionInt(t, db, "SELECT count(*) FROM route_activity_usage WHERE sequence=1"); links != n+1 {
		t.Fatalf("missing linked fan-out before EXPLAIN: %d", links)
	}
	func() {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var fk int
		if err = conn.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
			t.Fatalf("FK regression must exercise enforced cascades: foreign_keys=%d err=%v", fk, err)
		}
		stmts, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN DELETE FROM requests WHERE sequence=?", 1)
		if err != nil {
			t.Fatal(err)
		}
		defer stmts.Close()
		var plan []string
		for stmts.Next() {
			var id, parent, aux int
			var detail string
			if err := stmts.Scan(&id, &parent, &aux, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := stmts.Err(); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "; ")
		if !strings.Contains(joined, "SEARCH route_activity_usage USING") || !strings.Contains(joined, "route_activity_usage_sequence") || strings.Contains(joined, "SCAN route_activity_usage") {
			t.Fatalf("unindexed populated delete plan: %s", joined)
		}
	}()
	initialPages := retentionInt(t, db, "PRAGMA page_count")
	halt := errors.New("synthetic interruption")
	p := &retentionPass{db: db, now: now, cutoff: cut, afterCommit: func(phase string) error {
		if phase == "requests" {
			return halt
		}
		return nil
	}}
	if err = p.run(context.Background()); !errors.Is(err, halt) {
		t.Fatalf("first committed batch: %v", err)
	}
	if p.counts.Links != retentionBatchSize || p.counts.Requests != 0 {
		t.Fatalf("unbounded child cascade: %+v", p.counts)
	}
	if retentionInt(t, db, `SELECT last_prune_day='2000-01-01' FROM store_state`) != 1 {
		t.Fatal("failed pass advanced the day")
	}
	var observedLinks int64 = p.counts.Links
	var observedRequests int64
	var observedEvents int64
	p.afterCommit = func(phase string) error {
		if p.counts.Links-observedLinks > retentionBatchSize || p.counts.Requests-observedRequests > retentionBatchSize || p.counts.Events-observedEvents > retentionBatchSize {
			return fmt.Errorf("unbounded deletion phase=%s counts=%+v", phase, p.counts)
		}
		observedLinks, observedRequests, observedEvents = p.counts.Links, p.counts.Requests, p.counts.Events
		return nil
	}
	if err = p.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.counts.Requests != n || p.counts.Links != 2*n || p.counts.Events != n+2 || p.counts.Owners != 0 || p.counts.Operations != 1 || p.counts.Rebuilt != 1 {
		t.Fatalf("wrong committed totals %+v", p.counts)
	}
	if retentionInt(t, db, `SELECT count(*) FROM route_activity_usage`) != 2 || retentionInt(t, db, `SELECT count(*) FROM route_activity WHERE id='late-heartbeat'`) != 1 || retentionInt(t, db, `SELECT next_sequence FROM store_state`) != n+2 || retentionInt(t, db, `SELECT last_prune_day=? FROM store_state`, now.Format(time.DateOnly)) != 1 || retentionInt(t, db, `SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatal("lost a retained relation, active route, marker or sequence")
	}
	var payload []byte
	var a minuteAggregate
	if err = db.QueryRow(`SELECT payload FROM minute_aggregates WHERE minute_ns=?`, cut.Truncate(time.Minute).UnixNano()).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(payload, &a); err != nil || a.Requests != 2 || a.TotalTokens != 10 || a.FailedRequests != 2 || a.InputTokens != 4 || a.OutputTokens != 6 || a.EffectiveCacheReadTokens != 4 || a.LatencyTotal != 54 || a.TTFTTotal != 6 {
		t.Fatalf("partial aggregate %#v, %v", a, err)
	}
	before := retentionInt(t, db, "PRAGMA freelist_count")
	// SQLite reuses free pages for real retained history without a repeated
	// rebuild/VACUUM. No platform-specific absolute byte reduction is assumed.
	if before < 3 {
		t.Fatalf("fixture freed only %d pages", before)
	}
	for i := 0; i < 50; i++ {
		insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: now, ProviderModel: "reuse", Source: strings.Repeat("synthetic", 90), TotalTokens: 5}, now)
	}
	if after := retentionInt(t, db, "PRAGMA freelist_count"); after >= before || retentionInt(t, db, "PRAGMA page_count") > initialPages {
		t.Fatalf("free pages not reused: before=%d after=%d", before, after)
	}
}

func TestSQLiteRetentionRunsIdleAtUTCMidnightAndStops(t *testing.T) {
	s, fixtureNow := newRetentionFixture(t)
	due := nextRetentionMidnight(fixtureNow)
	now := due.Add(-time.Second)
	expired := usageRetentionCutoff(due).Add(-time.Nanosecond)
	insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: expired, ProviderModel: "idle"}, expired)
	var clockMu sync.Mutex
	readNow := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	waits := make(chan time.Duration, 2)
	tick := make(chan struct{})
	wait := func(ctx context.Context, d time.Duration) bool {
		select {
		case waits <- d:
		case <-ctx.Done():
			return false
		}
		select {
		case <-tick:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var entered atomic.Int32
	completed := make(chan error, 1)
	m := runRetentionTimer(due, readNow, wait, func(fn func()) bool { entered.Add(1); fn(); return true }, nil, func(ctx context.Context, n time.Time) error {
		err := pruneUsageRetention(ctx, s.db, n, "synthetic")
		completed <- err
		return err
	})
	defer m.stopAndWait()
	if delay := <-waits; delay != time.Second || entered.Load() != 0 {
		t.Fatalf("sleeping timer is not idle: delay=%s count=%d", delay, entered.Load())
	}
	clockMu.Lock()
	now = due
	clockMu.Unlock()
	tick <- struct{}{}
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	if delay := <-waits; delay != 24*time.Hour || entered.Load() != 1 {
		t.Fatalf("unexpected subsequent run: delay=%s count=%d", delay, entered.Load())
	}
	if retentionInt(t, s.db, `SELECT count(*) FROM requests`) != 0 || retentionInt(t, s.db, `SELECT last_prune_day=? FROM store_state`, due.Format(time.DateOnly)) != 1 {
		t.Fatal("idle rollover did not remove expired history and advance the UTC day")
	}
}

func TestSQLiteRetentionResetAndWritersDoNotRaceBoundaryRebuild(t *testing.T) {
	s, now := newRetentionFixture(t)
	cut := usageRetentionCutoff(now)
	insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: cut}, cut)
	arrived := make(chan struct{})
	resume := make(chan struct{})
	p := &retentionPass{db: s.db, now: now, cutoff: cut, afterCommit: func(phase string) error {
		if phase == "cutoff_minute_scan" {
			close(arrived)
			<-resume
		}
		return nil
	}}
	done := make(chan error, 1)
	go func() { done <- p.run(context.Background()) }()
	<-arrived
	// The historical snapshot is complete. An ordinary write and ResetUsage
	// may commit; the completed scan has no old aggregates to install.
	current := make(chan error, 1)
	go func() { current <- s.recordUsageAt(storedUsageRecord{RequestedAt: now}, "", 0, nil, now) }()
	var currentErr error
	select {
	case currentErr = <-current:
	case <-time.After(5 * time.Second):
		close(resume)
		<-done
		t.Fatal("blocked current-minute callback")
	}
	if currentErr != nil {
		close(resume)
		<-done
		t.Fatal(currentErr)
	}
	reset := make(chan error, 1)
	go func() { reset <- s.ResetUsage() }()
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-reset; err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT count(*) FROM requests`, `SELECT count(*) FROM minute_aggregates`, `SELECT next_sequence FROM store_state`} {
		if retentionInt(t, s.db, q) != 0 {
			t.Fatalf("reset was partially undone: %s", q)
		}
	}
}

// Separate database/sql pools model libraries that do not share any Go locks,
// activity registry or generation. A real two-library ABI test is separate.
func foreignRetentionPool(t *testing.T, s *usageStore) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqliteDSN(s.path, "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	var journal string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("foreign WAL pool: %q, %v", journal, err)
	}
	return db
}

// Use the persistent transaction contract, not this library's callback locks.
func foreignRetentionAppend(db *sql.DB, records ...storedUsageRecord) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range records {
		if err := tx.QueryRow(`UPDATE store_state SET next_sequence=next_sequence+1 WHERE id=1 RETURNING next_sequence`).Scan(&r.Sequence); err != nil {
			return err
		}
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(?,?,?)`, r.Sequence, r.RequestedAt.UnixNano(), b); err != nil {
			return err
		}
		if err := updateMinuteAggregateSQLite(tx, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func TestSQLiteRetentionIndependentBoundaryWritesResetAndNewerPrune(t *testing.T) {
	const n = retentionBatchSize + 1 // force interleaving between two source reads
	for _, tc := range []struct {
		name                      string
		requests, dollars, groups int
	}{
		{"foreign-writer", n + 2, n + 5, 2},
		{"foreign-reset-and-sequence-reuse", 1, 3, 1},
		{"foreign-newer-prune", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now := newRetentionFixture(t)
			cut := usageRetentionCutoff(now)
			foreign := foreignRetentionPool(t, s)
			if _, err := s.SavePriceBook(saveModelPricesRequest{Prices: map[string]modelPrice{"fixture": {tokenRates: tokenRates{Input: 1}}}}, now); err != nil {
				t.Fatal(err)
			}
			row := func(when time.Time, dollars uint64) storedUsageRecord {
				return storedUsageRecord{RequestedAt: when, Attribution: attributionDirect, ProviderModel: "fixture", InputTokens: dollars * 1_000_000, TotalTokens: dollars * 1_000_000}
			}
			seed := []storedUsageRecord{row(cut.Add(-time.Nanosecond), 100)} // same minute, but expired
			for i := 0; i < n; i++ {
				seed = append(seed, row(cut.Add(time.Duration(i)), 1))
			}
			if err := foreignRetentionAppend(foreign, seed...); err != nil {
				t.Fatal(err)
			}
			sbatches := 0
			p := &retentionPass{db: s.db, now: now, cutoff: cut, afterBoundaryBatch: func() error {
				sbatches++
				if sbatches != 1 {
					return nil
				}
				switch tc.name {
				case "foreign-writer":
					// Reuse the key being rebuilt; also insert in a different minute.
					return foreignRetentionAppend(foreign, row(cut, 2), row(now, 3))
				case "foreign-reset-and-sequence-reuse":
					// Ordinary public RESET on a separate pool; replace sequence 1
					// and its group with unrelated post-reset data.
					if err := (&usageStore{db: foreign}).ResetUsage(); err != nil {
						return err
					}
					return foreignRetentionAppend(foreign, row(cut, 3))
				default:
					return pruneUsageRetention(t.Context(), foreign, now.Add(24*time.Hour), "foreign-prune")
				}
			}}
			if err := p.run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if sbatches < 2 {
				t.Fatal("snapshot interleaving not exercised")
			}
			if retentionInt(t, s.db, "SELECT count(*) FROM requests") != tc.requests ||
				retentionInt(t, s.db, "SELECT count(*) FROM minute_aggregates") != tc.groups ||
				retentionInt(t, s.db, `SELECT coalesce(sum(json_extract(payload,'$.requests')),0) FROM minute_aggregates`) != tc.requests ||
				retentionInt(t, s.db, `SELECT coalesce(sum(json_extract(payload,'$.total_tokens')),0) FROM minute_aggregates`) != tc.dollars*1_000_000 {
				t.Fatal("lost a committed writer or resurrected historical data")
			}
			view, err := s.queryUsageAt(usageFilter{}, "hour", nil, nil, now)
			if err != nil || view.Overview.Summary.Requests != uint64(tc.requests) || view.Overview.Costs.PricedRequests != uint64(tc.requests) || view.Overview.Costs.TotalUSD != float64(tc.dollars) {
				t.Fatalf("post-interleaving priced projection: requests=%d costs=%+v err=%v", view.Overview.Summary.Requests, view.Overview.Costs, err)
			}
			wantDay := now
			if tc.name == "foreign-newer-prune" {
				wantDay = now.Add(24 * time.Hour)
			}
			if retentionInt(t, s.db, `SELECT last_prune_day=? FROM store_state`, wantDay.Format(time.DateOnly)) != 1 {
				t.Fatal("older overlapping retention rolled back the day marker")
			}
		})
	}
}

func TestSQLiteRetentionForeignStalledOwnerAndPendingLinks(t *testing.T) {
	s, now := newRetentionFixture(t)
	cut := usageRetentionCutoff(now)
	old := cut.Add(-time.Hour)
	foreign := foreignRetentionPool(t, s)
	for _, id := range []string{"foreign-serving", "foreign-before-use"} {
		execRetention(t, foreign, `INSERT INTO route_activity_owners VALUES(?,?)`, id, old.UnixNano())
	}
	retentionFixtureRoute(t, foreign, "foreign-operation", "foreign-serving", old, false)
	retentionFixtureRoute(t, foreign, "orphan-operation", "missing", old, false)
	execRetention(t, foreign, `INSERT INTO route_activity_events VALUES('foreign-operation',1,'{"event":"dispatch"}')`)
	if err := foreignRetentionAppend(foreign, storedUsageRecord{RequestedAt: cut, TotalTokens: 17}); err != nil {
		t.Fatal(err)
	}
	execRetention(t, foreign, `INSERT INTO route_activity_usage VALUES('foreign-operation',1,1)`)
	if err := pruneUsageRetention(t.Context(), s.db, now, "local"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT count(*)=2 FROM route_activity_owners WHERE id IN ('foreign-serving','foreign-before-use')`,
		`SELECT count(*)=1 FROM route_activity WHERE id='foreign-operation' AND finish_ns IS NULL`,
		`SELECT count(*)=1 FROM route_activity_events WHERE operation_id='foreign-operation'`,
		`SELECT count(*)=1 FROM route_activity_usage WHERE operation_id='foreign-operation'`,
		`SELECT count(*)=0 FROM route_activity WHERE id='orphan-operation'`,
	} {
		if retentionInt(t, s.db, q) != 1 {
			t.Fatalf("unsafe foreign owner retention: %s", q)
		}
	}
	// Once the other participant actually retires its owner, no heartbeat or
	// local registry is needed to recognize abandoned history.
	execRetention(t, foreign, `DELETE FROM route_activity_owners WHERE id='foreign-serving'`)
	if err := pruneUsageRetention(t.Context(), s.db, now, "local"); err != nil {
		t.Fatal(err)
	}
	if retentionInt(t, s.db, `SELECT count(*) FROM route_activity WHERE id='foreign-operation'`) != 0 ||
		retentionInt(t, s.db, `SELECT count(*) FROM route_activity_events`) != 0 ||
		retentionInt(t, s.db, `SELECT count(*) FROM route_activity_usage`) != 0 {
		t.Fatal("unowned expired history survived graph pruning")
	}
}

func TestSQLiteRetentionPartialMinuteDivergenceIsNotSilentlyInstalled(t *testing.T) {
	s, now := newRetentionFixture(t)
	cut := usageRetentionCutoff(now)
	insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: cut, TotalTokens: 3}, now)
	execRetention(t, s.db, `UPDATE store_state SET last_prune_day='2000-01-01'`)
	execRetention(t, s.db, `UPDATE minute_aggregates SET payload=json_set(payload,'$.total_tokens',999)`)
	err := pruneUsageRetention(t.Context(), s.db, now, "invalid-partial-minute")
	if !retentionCorrupt(err) || retentionInt(t, s.db, `SELECT last_prune_day='2000-01-01' FROM store_state`) != 1 ||
		retentionInt(t, s.db, `SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates`) != 999 {
		t.Fatalf("expected verified reopen rather than live repair: %v", err)
	}
}

func TestSQLiteRetentionLateForeignExpiredDetailRetriesWithoutDoubleSubtraction(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		aligned     bool
	}{
		{"before-partial-minute", "requests", false},
		{"after-partial-minute", "cutoff_minute_scan", false},
		{"exact-midnight-no-partial-minute", "activity", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now := newRetentionFixture(t)
			if tc.aligned {
				now = now.Truncate(24 * time.Hour)
			}
			cut := usageRetentionCutoff(now)
			foreign := foreignRetentionPool(t, s)
			insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: cut, TotalTokens: 3}, now)
			injected := false
			p := &retentionPass{db: s.db, now: now, cutoff: cut, afterCommit: func(phase string) error {
				if phase != tc.phase || injected {
					return nil
				}
				injected = true
				return foreignRetentionAppend(foreign, storedUsageRecord{RequestedAt: cut.Add(-time.Nanosecond), TotalTokens: 5})
			}}
			if err := p.retry(t.Context(), p.run, func(context.Context, time.Duration) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if p.attempt != 2 || !injected || retentionInt(t, s.db, `SELECT count(*) FROM requests`) != 1 ||
				retentionInt(t, s.db, `SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates`) != 3 ||
				retentionInt(t, s.db, `SELECT last_prune_day=? FROM store_state`, now.Format(time.DateOnly)) != 1 {
				t.Fatal("expired interleaved detail, double-subtracted aggregate or invalid day")
			}
		})
	}
}

func TestSQLitePruneSQLFailureDoesNotAdvanceDayOrReplayCorruption(t *testing.T) {
	s, now := newRetentionFixture(t)
	cut := usageRetentionCutoff(now)
	old := cut.Add(-time.Nanosecond)
	insertRetentionRecord(t, s, storedUsageRecord{RequestedAt: old, TotalTokens: 3}, old)
	execRetention(t, s.db, `UPDATE store_state SET last_prune_day='2000-01-01'`)
	// A test-only constraint is an ordinary SQL failure: this live pass must
	// neither retry it silently nor start recovery.
	execRetention(t, s.db, `CREATE TRIGGER synthetic_busy_message BEFORE DELETE ON requests BEGIN SELECT RAISE(ABORT,'busy'); END`)
	err := pruneUsageRetention(context.Background(), s.db, now, "synthetic")
	if err == nil || retentionTransient(err) || retentionCorrupt(err) {
		t.Fatalf("incorrectly classified operational failure: %v", err)
	}
	if retentionInt(t, s.db, `SELECT last_prune_day='2000-01-01' FROM store_state`) != 1 || retentionInt(t, s.db, `SELECT count(*) FROM requests`) != 1 || retentionInt(t, s.db, `SELECT json_extract(payload,'$.requests') FROM minute_aggregates`) != 1 {
		t.Fatal("failure partially committed request, aggregate, or marker")
	}
	execRetention(t, s.db, `DROP TRIGGER synthetic_busy_message`)
	execRetention(t, s.db, `UPDATE minute_aggregates SET payload='{}'`)
	err = pruneUsageRetention(context.Background(), s.db, now, "synthetic")
	if !retentionCorrupt(err) || retentionInt(t, s.db, `SELECT count(*) FROM requests`) != 1 || retentionInt(t, s.db, `SELECT last_prune_day='2000-01-01' FROM store_state`) != 1 {
		t.Fatalf("corrupt aggregate did not stop the live pass: %v", err)
	}
}

func TestSQLitePruneRetriesOnlyTypedTransientErrorsWithABound(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	for _, tc := range []struct {
		name                           string
		err                            error
		stopAfter, wantRuns, wantWaits int
	}{
		{"busy then success", fmt.Errorf("wrapped: %w", sqlite3.Error{Code: sqlite3.ErrBusy}), 2, 3, 2},
		{"locked exhaustion", sqlite3.Error{Code: sqlite3.ErrLocked}, 8, 4, 3},
		{"disk full", sqlite3.Error{Code: sqlite3.ErrFull}, 8, 1, 0},
		{"mixed busy and IO", errors.Join(sqlite3.Error{Code: sqlite3.ErrBusy}, sqlite3.Error{Code: sqlite3.ErrIoErr}), 8, 1, 0},
		{"corrupt", sqlite3.Error{Code: sqlite3.ErrCorrupt}, 8, 1, 0},
		{"not a driver code", errors.New("database is busy"), 8, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &retentionPass{now: now, cutoff: usageRetentionCutoff(now), started: now, operation: "fixture"}
			runs, waits := 0, 0
			err := p.retry(ctx, func(context.Context) error {
				runs++
				if runs <= tc.stopAfter {
					return tc.err
				}
				return nil
			}, func(_ context.Context, d time.Duration) bool {
				if d != time.Second<<waits {
					t.Fatalf("backoff %d = %v", waits, d)
				}
				waits++
				return true
			})
			if runs != tc.wantRuns || waits != tc.wantWaits || (err == nil) != (runs > tc.stopAfter) {
				t.Fatalf("runs=%d waits=%d error=%v", runs, waits, err)
			}
		})
	}
}
