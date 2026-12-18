package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

const retentionBatchSize = 128

var errUsageHistoryExpired = errors.New("usage predates rolling retention")
var errRetentionInputsChanged = errors.New("expired history arrived during retention")

func usageRetentionCutoff(now time.Time) time.Time {
	return now.UTC().Add(-defaultRetentionDays * 24 * time.Hour)
}

// A pooled *sql.DB is the lifetime identity of one verified physical store.
// Wrappers of that store share it; restored copies may share owner IDs but
// never receive another pool's local admission. An owner retains its original
// pool through reconfiguration, until cleanup finishes.
var retainedOwners = struct {
	sync.Mutex
	byPool map[*sql.DB]map[*activityOwner]struct{}
}{byPool: make(map[*sql.DB]map[*activityOwner]struct{})}

func registerRetainedActivityOwner(owner *activityOwner) {
	retainedOwners.Lock()
	defer retainedOwners.Unlock()
	owners := retainedOwners.byPool[owner.db]
	if owners == nil {
		owners = make(map[*activityOwner]struct{})
		retainedOwners.byPool[owner.db] = owners
	}
	owners[owner] = struct{}{}
}

func unregisterRetainedActivityOwner(owner *activityOwner) {
	retainedOwners.Lock()
	defer retainedOwners.Unlock()
	owners := retainedOwners.byPool[owner.db]
	delete(owners, owner)
	if len(owners) == 0 {
		delete(retainedOwners.byPool, owner.db)
	}
}

func retainedActivityOwnerJSON(db *sql.DB) string {
	retainedOwners.Lock()
	defer retainedOwners.Unlock()
	owners := retainedOwners.byPool[db]
	ids := make([]string, 0, len(owners))
	for owner := range owners {
		ids = append(ids, owner.id)
	}
	// A slice of strings has no JSON encoding failure; bind one SQL parameter
	// instead of an unbounded number of IN-list placeholders.
	value, _ := json.Marshal(ids)
	return string(value)
}

type retentionMaintenance struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *retentionMaintenance) stopAndWait() {
	if m == nil {
		return
	}
	m.cancel()
	<-m.done
}

func waitRetention(ctx context.Context, delay time.Duration) bool {
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func nextRetentionMidnight(stamp time.Time) time.Time {
	return stamp.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
}

func startRetentionMaintenance(h *usageDatabaseHandle, runIfAdmitted func(func()) bool, onError func(error), lastPass time.Time) *retentionMaintenance {
	return runRetentionTimer(nextRetentionMidnight(lastPass), time.Now, waitRetention, runIfAdmitted, onError, func(ctx context.Context, now time.Time) error {
		return newRetentionPass(h.db, now, h.id).runScheduled(ctx, h.path, h.file)
	})
}

func runRetentionTimer(firstDue time.Time, now func() time.Time, wait func(context.Context, time.Duration) bool, admitted func(func()) bool, report func(error), prune func(context.Context, time.Time) error) *retentionMaintenance {
	ctx, cancel := context.WithCancel(context.Background())
	m := &retentionMaintenance{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(m.done)
		for due := firstDue; ; {
			stamp := now().UTC()
			if stamp.Before(due) {
				if !wait(ctx, due.Sub(stamp)) {
					return
				}
				continue
			}
			var err error
			if ctx.Err() != nil || !admitted(func() { err = prune(ctx, stamp) }) {
				return
			}
			if errors.Is(err, errRetentionScheduleBusy) {
				// Let an independently retained native library finish. If
				// it fails or disappears we can take over the same UTC day.
				due = stamp.Add(retentionScheduleRetry)
				if midnight := nextRetentionMidnight(stamp); midnight.Before(due) {
					due = midnight
				}
				continue
			}
			if err != nil && ctx.Err() == nil {
				if report != nil {
					report(err)
				}
				if retentionCorrupt(err) {
					return
				} // only verified reopen can repair
			}
			due = nextRetentionMidnight(stamp)
		}
	}()
	return m
}

func invalidRetentionData(reason string) error {
	return fmt.Errorf("%s: %w", reason, errInvalidSQLiteHistory)
}
func retentionCorrupt(err error) bool {
	return isSQLiteCorruption(err)
}
func retentionTransient(err error) bool {
	if err == errRetentionInputsChanged {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		for _, child := range children {
			if !retentionTransient(child) {
				return false
			}
		}
		return len(children) > 0
	case sqlite3.Error:
		return e.Code == sqlite3.ErrBusy || e.Code == sqlite3.ErrLocked
	case *sqlite3.Error:
		return e != nil && retentionTransient(*e)
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return retentionTransient(wrapped)
	}
	return false
}

type retentionCounts struct {
	Requests   int64 `json:"requests"`
	Minutes    int64 `json:"expired_minute_groups"`
	Operations int64 `json:"operations"`
	Events     int64 `json:"events"`
	Links      int64 `json:"links"`
	Owners     int64 `json:"owners"`
	Rebuilt    int64 `json:"rebuilt_minute_groups"`
}

func (c *retentionCounts) add(x retentionCounts) {
	c.Requests += x.Requests
	c.Minutes += x.Minutes
	c.Operations += x.Operations
	c.Events += x.Events
	c.Links += x.Links
	c.Owners += x.Owners
	c.Rebuilt += x.Rebuilt
}

// State for one scheduled day, including all safe contention retries. Only
// committed batches advance counts; raw SQLite messages and paths never escape.
type retentionPass struct {
	progress                     *retentionProgress
	db                           *sql.DB
	now, cutoff, started         time.Time
	generation, operation, phase string
	counts                       retentionCounts
	attempt                      int
	scheduled                    bool
	afterCommit                  func(phase string) error // deterministic synthetic interruption
	afterBoundaryBatch           func() error             // deterministic interleaving inside a WAL read snapshot
}

// Log long-running maintenance without racing asynchronous SQLite work or
// dumping rows. The watcher retains only the last completed batch receipt.
type retentionProgress struct {
	sync.Mutex
	at      time.Time
	phase   string
	batch   int64
	attempt int
	counts  retentionCounts
}

func (p *retentionPass) watch() func() {
	if !nativeDiagnosticsAvailable() {
		return func() {}
	}
	w := &retentionProgress{at: time.Now(), phase: "start", attempt: 1}
	p.progress = w
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				w.Lock()
				level, outcome, action := "info", "progress", "continue"
				if time.Since(w.at) >= 30*time.Second {
					level, outcome, action = "warn", "stalled", "inspect_storage_io"
				}
				phase, batch, attempt, counts := w.phase, w.batch, w.attempt, w.counts
				w.Unlock()
				logModelRouterEvent("", level, "model_router.storage.prune", map[string]any{
					"operation_id": p.operation, "store_generation": p.generation, "phase": phase, "attempt": attempt,
					"elapsed_ms": time.Since(p.started).Milliseconds(), "outcome": outcome, "next_action": action,
					"last_completed_batch": batch, "committed": counts, "utc_day": p.now.UTC().Format(time.DateOnly),
					"cutoff_utc": p.cutoff.Format(time.RFC3339Nano), "retention_days": defaultRetentionDays,
				})
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (p *retentionPass) log(level, outcome, next string, err error) {
	fields := map[string]any{"operation_id": p.operation, "store_generation": p.generation, "phase": p.phase, "attempt": p.attempt,
		"elapsed_ms": time.Since(p.started).Milliseconds(), "outcome": outcome, "next_action": next,
		"cutoff_utc": p.cutoff.Format(time.RFC3339Nano), "utc_day": p.now.UTC().Format(time.DateOnly), "retention_days": defaultRetentionDays, "committed": p.counts}
	if err != nil {
		for k, v := range recoveryCause(err) {
			if k != "next_action" {
				fields[k] = v
			}
		}
		if errors.Is(err, context.Canceled) {
			fields["cause"] = "canceled"
		}
	}
	logModelRouterEvent("", level, "model_router.storage.prune", fields)
}

func newRetentionPass(db *sql.DB, now time.Time, generation string) *retentionPass {
	return &retentionPass{db: db, now: now.UTC(), cutoff: usageRetentionCutoff(now), started: time.Now(), generation: generation, operation: diagnosticOperationID(), phase: "start"}
}

func pruneUsageRetention(ctx context.Context, db *sql.DB, now time.Time, generation string) error {
	return newRetentionPass(db, now, generation).execute(ctx)
}

func (p *retentionPass) execute(ctx context.Context) error {
	stop := p.watch()
	defer stop()
	return p.retry(ctx, p.run, waitRetention)
}

func (p *retentionPass) retry(ctx context.Context, run func(context.Context) error, wait func(context.Context, time.Duration) bool) error {
	for p.attempt = 1; ; p.attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.attempt == 1 {
			p.log("info", "started", "prune", nil)
		}
		err := run(ctx)
		if err == nil {
			p.log("info", "complete", "none", nil)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if retentionTransient(err) && p.attempt < 4 {
			p.log("warn", "retry", "bounded_backoff", err)
			if !wait(ctx, time.Second<<(p.attempt-1)) {
				return ctx.Err()
			}
			continue
		}
		action := "inspect_and_retry"
		if retentionCorrupt(err) {
			action = "reopen_for_verification"
		}
		p.log("error", "failed", action, err)
		return err
	}
}

func (p *retentionPass) setPhase(phase string) {
	p.phase = phase
	if p.progress != nil {
		p.progress.Lock()
		p.progress.phase = phase
		p.progress.attempt = p.attempt
		p.progress.Unlock()
	}
}

func (p *retentionPass) committed(phase string, counts retentionCounts) error {
	p.counts.add(counts)
	if p.progress != nil {
		p.progress.Lock()
		p.progress.at = time.Now()
		p.progress.batch++
		p.progress.counts = p.counts
		p.progress.Unlock()
	}
	if p.afterCommit != nil {
		return p.afterCommit(phase)
	}
	return nil
}

func (p *retentionPass) batch(ctx context.Context, phase string, fn func(*sql.Tx) (retentionCounts, bool, error)) (bool, error) {
	p.setPhase(phase)
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	counts, more, err := fn(tx)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if err := p.committed(phase, counts); err != nil {
		return false, err
	}
	// No SQLite handle is held while giving live reads, writers and heartbeats
	// a chance to proceed. An empty phase does not delay an otherwise idle open.
	if more && !waitRetention(ctx, time.Millisecond) {
		return false, ctx.Err()
	}
	return more, nil
}

func (p *retentionPass) loop(ctx context.Context, phase string, fn func(*sql.Tx) (retentionCounts, bool, error)) error {
	for {
		more, err := p.batch(ctx, phase, fn)
		if err != nil || !more {
			return err
		}
	}
}
