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

const (
	usageRetentionDays = 30
	retentionBatchSize = 128
)

var errUsageHistoryExpired = errors.New("usage predates rolling retention")
var errRetentionInputsChanged = errors.New("expired history arrived during retention")

func usageRetentionCutoff(now time.Time) time.Time {
	return now.UTC().Add(-usageRetentionDays * 24 * time.Hour)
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
		if err := h.verifyIdentity(); err != nil {
			return err
		}
		return pruneUsageRetention(ctx, h.db, now, h.id)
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
			if err != nil && ctx.Err() == nil {
				if report != nil {
					report(err)
				}
				if isSQLiteCorruption(err) {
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
func retentionTransient(err error) bool {
	return onlyStorageErrors(err, errRetentionInputsChanged, sqlite3.ErrBusy, sqlite3.ErrLocked)
}

type retentionCounts struct {
	Requests   int64 `json:"requests"`
	Minutes    int64 `json:"expired_minute_groups"`
	Operations int64 `json:"operations"`
	Events     int64 `json:"events"`
	Links      int64 `json:"links"`
	Owners     int64 `json:"owners"`
}

func (c *retentionCounts) add(x retentionCounts) {
	c.Requests += x.Requests
	c.Minutes += x.Minutes
	c.Operations += x.Operations
	c.Events += x.Events
	c.Links += x.Links
	c.Owners += x.Owners
}

// State for one scheduled day, including all safe contention retries. Only
// committed batches advance counts; raw SQLite messages and paths never escape.
type retentionPass struct {
	db                           *sql.DB
	now, cutoff, started         time.Time
	generation, operation, phase string
	counts                       retentionCounts
	attempt                      int
	afterCommit                  func(phase string) error // deterministic synthetic interruption
}

func (p *retentionPass) log(level, outcome, next string, err error) {
	fields := map[string]any{"operation_id": p.operation, "store_generation": p.generation, "phase": p.phase, "attempt": p.attempt,
		"elapsed_ms": time.Since(p.started).Milliseconds(), "outcome": outcome, "next_action": next,
		"cutoff_utc": p.cutoff.Format(time.RFC3339Nano), "utc_day": p.now.UTC().Format(time.DateOnly), "retention_days": usageRetentionDays, "committed": p.counts}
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

// Existing current-schema databases may predate display-order storage. Share
// the startup retention retry budget instead of waiting on a second budget.
func (p *retentionPass) executeStartup(ctx context.Context) error {
	ready := false
	return p.retry(ctx, func(ctx context.Context) error {
		if !ready {
			p.phase = "route_order_schema"
			if _, err := p.db.ExecContext(ctx, routeDisplayOrderSchema); err != nil {
				return err
			}
			ready = true
		}
		return p.run(ctx)
	}, waitRetention)
}

func (p *retentionPass) execute(ctx context.Context) error {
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
		if isSQLiteCorruption(err) {
			action = "reopen_for_verification"
		}
		p.log("error", "failed", action, err)
		return err
	}
}

func (p *retentionPass) committed(phase string, counts retentionCounts) error {
	p.counts.add(counts)
	if p.afterCommit != nil {
		return p.afterCommit(phase)
	}
	return nil
}

func (p *retentionPass) batch(ctx context.Context, phase string, fn func(*sql.Tx) (retentionCounts, bool, error)) (bool, error) {
	p.phase = phase
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	counts, more, err := fn(tx)
	if err != nil {
		return false, err
	}
	// A custom cascade must not delete configuration along with expired history.
	var id int
	if err := tx.QueryRowContext(ctx, "SELECT id FROM store_state WHERE id=1").Scan(&id); err != nil {
		return false, errors.Join(errCriticalSQLiteState, err)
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
