package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"
)

const retentionHasExpiredSQL = `SELECT EXISTS(SELECT 1 FROM requests WHERE requested_at_ns < ?)`

// All destructive batches use SQLite's write transaction, not a library-local
// mutex. Different hot-loaded libraries need not share a Go runtime or pool.
func (p *retentionPass) run(ctx context.Context) error {
	if err := p.loop(ctx, "requests", p.removeRequests); err != nil {
		return err
	}
	if err := p.loop(ctx, "activity", p.removeActivity); err != nil {
		return err
	}
	// A heartbeat deadline cannot prove another hot-loaded library is dead.
	// Normal owner release and a genuinely exclusive cold open retire leases.
	if err := p.rebuildPartialMinute(ctx); err != nil {
		return err
	}
	_, err := p.batch(ctx, "day_marker", func(tx *sql.Tx) (retentionCounts, bool, error) {
		// A compatible peer with an older clock may have written behind this
		// pass, even if the boundary is exactly midnight (no partial minute).
		// Check under the very same writer transaction that publishes the day.
		var expired bool
		if err := tx.QueryRow(retentionHasExpiredSQL, p.cutoff.UnixNano()).Scan(&expired); err != nil {
			return retentionCounts{}, false, err
		}
		if expired {
			return retentionCounts{}, false, errRetentionInputsChanged
		}
		day := p.now.UTC().Format(time.DateOnly)
		n, err := retentionExec(tx, `UPDATE store_state SET last_prune_day=max(coalesce(last_prune_day,''),?) WHERE id=1`, day)
		if err == nil && n != 1 {
			err = invalidRetentionData("missing retention state")
		}
		if err == nil && p.scheduled {
			err = recordRetentionScheduleDay(tx, day)
		}
		return retentionCounts{}, false, err
	})
	return err
}

func retentionExec(tx *sql.Tx, query string, args ...any) (int64, error) {
	result, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

type retentionRequest struct {
	seq, stamp int64
	record     storedUsageRecord
}

type retentionQueryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readRetentionRequests(tx retentionQueryer, query string, args ...any) ([]retentionRequest, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []retentionRequest
	for rows.Next() {
		var item retentionRequest
		var payload []byte
		if err = rows.Scan(&item.seq, &item.stamp, &payload); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(payload, &item.record); err != nil || item.seq < 1 || item.record.Sequence != uint64(item.seq) ||
			item.record.RequestedAt.IsZero() || item.record.RequestedAt.UnixNano() != item.stamp {
			return nil, invalidRetentionData("invalid stored request during pruning")
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// Limit fan-out before deleting parents: a single expired request may have an
// arbitrary number of route_activity_usage rows. The sequence index makes both
// the explicit child removal and SQLite's final FK lookup point searches.
func (p *retentionPass) removeRequests(tx *sql.Tx) (c retentionCounts, more bool, err error) {
	c.Links, err = retentionExec(tx, `WITH expired(sequence) AS MATERIALIZED (
		SELECT sequence FROM requests WHERE requested_at_ns < ? ORDER BY requested_at_ns,sequence LIMIT ?)
		DELETE FROM route_activity_usage WHERE rowid IN (
			SELECT u.rowid FROM expired e CROSS JOIN route_activity_usage u ON u.sequence=e.sequence LIMIT ?)`,
		p.cutoff.UnixNano(), retentionBatchSize, retentionBatchSize)
	if err != nil || c.Links == retentionBatchSize {
		return c, true, err
	}
	items, err := readRetentionRequests(tx, `SELECT sequence,requested_at_ns,payload FROM requests WHERE requested_at_ns < ?
		ORDER BY requested_at_ns,sequence LIMIT ?`, p.cutoff.UnixNano(), retentionBatchSize)
	if err != nil {
		return c, false, err
	}
	for _, item := range items {
		removed, err := removeMinuteContribution(tx, item.record)
		if err != nil {
			return c, false, err
		}
		if removed {
			c.Minutes++
		}
		n, err := retentionExec(tx, `DELETE FROM requests WHERE sequence=?`, item.seq)
		if err != nil {
			return c, false, err
		}
		c.Requests += n
	}
	return c, len(items) == retentionBatchSize, nil
}

func removeMinuteContribution(tx *sql.Tx, r storedUsageRecord) (bool, error) {
	key, _, err := minuteAggregateFor(r)
	if err != nil {
		return false, err
	}
	var payload []byte
	if err = tx.QueryRow(`SELECT payload FROM minute_aggregates WHERE key=?`, key).Scan(&payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = invalidRetentionData("missing retained aggregate")
		}
		return false, err
	}
	var a minuteAggregate
	if json.Unmarshal(payload, &a) != nil {
		return false, invalidRetentionData("invalid retained aggregate")
	}
	var d usageCounters
	d.add(r)
	// Subtract exactly the fields used by updateMinuteAggregateSQLite; unsigned
	// underflow is positive evidence of inconsistent history, not a retry.
	for _, pair := range []struct {
		total *uint64
		delta uint64
	}{
		{&a.Requests, d.Requests}, {&a.FailedRequests, d.FailedRequests}, {&a.InputTokens, d.InputTokens},
		{&a.OutputTokens, d.OutputTokens}, {&a.ReasoningTokens, d.ReasoningTokens}, {&a.CachedTokens, d.CachedTokens},
		{&a.CacheReadTokens, d.CacheReadTokens}, {&a.EffectiveCacheReadTokens, d.EffectiveCacheReadTokens},
		{&a.CacheCreationTokens, d.CacheCreationTokens}, {&a.TotalTokens, d.TotalTokens},
		{&a.LatencyTotal, r.LatencyNS}, {&a.TTFTTotal, r.TTFTNS},
	} {
		if *pair.total < pair.delta {
			return false, invalidRetentionData("aggregate counter mismatch")
		}
		*pair.total -= pair.delta
	}
	if a.Requests == 0 {
		if a.usageCounters != (usageCounters{}) || a.LatencyTotal != 0 || a.TTFTTotal != 0 {
			return false, invalidRetentionData("nonempty expired aggregate")
		}
		_, err = tx.Exec(`DELETE FROM minute_aggregates WHERE key=?`, key)
		return true, err
	}
	value, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`UPDATE minute_aggregates SET payload=? WHERE key=?`, value, key)
	return false, err
}

func (p *retentionPass) removeActivity(tx *sql.Tx) (c retentionCounts, more bool, err error) {
	// Select and remove in the same SQLite writer transaction. Even with a
	// late heartbeat, a persisted owner may still be serving in another
	// process/library. Never delete that unfinished route or its children.
	rows, err := tx.Query(`SELECT a.id FROM route_activity a LEFT JOIN route_activity_owners o ON o.id=a.owner_id
		WHERE a.start_ns < ? AND (a.finish_ns IS NOT NULL OR
		  (o.id IS NULL AND a.owner_id NOT IN (SELECT value FROM json_each(?))))
		ORDER BY a.start_ns,a.id LIMIT ?`, p.cutoff.UnixNano(), retainedActivityOwnerJSON(p.db), retentionBatchSize)
	if err != nil {
		return c, false, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return c, false, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return c, false, err
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return c, false, err
	}
	// Both child primary keys start with operation_id. Keep each transaction
	// bounded even when one historical route has thousands of events or links.
	c.Events, err = retentionExec(tx, `DELETE FROM route_activity_events WHERE rowid IN (SELECT rowid FROM route_activity_events
		WHERE operation_id IN (SELECT value FROM json_each(?)) LIMIT ?)`, string(raw), retentionBatchSize)
	if err != nil || c.Events == retentionBatchSize {
		return c, true, err
	}
	c.Links, err = retentionExec(tx, `DELETE FROM route_activity_usage WHERE rowid IN (SELECT rowid FROM route_activity_usage
		WHERE operation_id IN (SELECT value FROM json_each(?)) LIMIT ?)`, string(raw), retentionBatchSize)
	if err != nil || c.Links == retentionBatchSize {
		return c, true, err
	}
	c.Operations, err = retentionExec(tx, `DELETE FROM route_activity WHERE id IN (SELECT value FROM json_each(?))`, string(raw))
	return c, len(ids) == retentionBatchSize, err
}

// Both a regular writer's *sql.Tx and the TEMP-only accumulator below use
// exactly the same identity, counters and JSON encoder.
type minuteAggregateSQL interface {
	QueryRow(string, ...any) *sql.Row
	Exec(string, ...any) (sql.Result, error)
}

type retentionSnapshot struct {
	ctx  context.Context
	conn *sql.Conn
}

func (s retentionSnapshot) QueryRow(q string, args ...any) *sql.Row {
	return s.conn.QueryRowContext(s.ctx, q, args...)
}
func (s retentionSnapshot) Exec(q string, args ...any) (sql.Result, error) {
	return s.conn.ExecContext(s.ctx, q, args...)
}
func (s retentionSnapshot) Query(q string, args ...any) (*sql.Rows, error) {
	return s.conn.QueryContext(s.ctx, q, args...)
}

func (p *retentionPass) rebuildPartialMinute(ctx context.Context) (retErr error) {
	minute := p.cutoff.Truncate(time.Minute)
	if minute.Equal(p.cutoff) {
		return nil
	}
	const phase = "cutoff_minute_scan"
	p.setPhase(phase)
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	s := retentionSnapshot{ctx, conn}
	// The serving DSN uses BEGIN IMMEDIATE for writers. Explicit DEFERRED
	// starts one stable main read snapshot without occupying its writer slot.
	// Changes below target TEMP only; a concurrently committed RESET or
	// boundary-minute callback must never be overwritten by an old snapshot.
	if _, err = s.Exec("BEGIN DEFERRED"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if _, e := conn.ExecContext(context.Background(), "ROLLBACK"); e != nil {
				retErr = errors.Join(retErr, e)
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}
	}()
	// An older participant with a different clock may have committed another
	// expired detail after our delete batches. Re-prune instead of calling a
	// healthy store corrupt or subtracting the late row twice.
	var expired bool
	if err := s.QueryRow(retentionHasExpiredSQL, p.cutoff.UnixNano()).Scan(&expired); err != nil {
		return err
	}
	if expired {
		return errRetentionInputsChanged
	}
	if _, err := s.Exec(`CREATE TEMP TABLE prune_minute(key BLOB PRIMARY KEY,minute_ns INTEGER NOT NULL,payload BLOB NOT NULL)`); err != nil {
		return err
	}
	// At most one partial minute is read, in bounded indexed batches. The Go
	// heap retains a batch; the number of distinct groups is not an in-memory
	// map. In WAL mode readers, writers and heartbeats use the other pool slots.
	stamp, seq, end := p.cutoff.UnixNano(), int64(0), minute.Add(time.Minute).UnixNano()
	for {
		items, err := readRetentionRequests(s, `SELECT sequence,requested_at_ns,payload FROM requests
			WHERE (requested_at_ns,sequence)>(?,?) AND requested_at_ns < ? ORDER BY requested_at_ns,sequence LIMIT ?`,
			stamp, seq, end, retentionBatchSize)
		if err != nil {
			return err
		}
		for _, item := range items {
			if err := addMinuteAggregate(s, item.record, true); err != nil {
				return err
			}
			stamp, seq = item.stamp, item.seq
		}
		if p.afterBoundaryBatch != nil {
			if err := p.afterBoundaryBatch(); err != nil {
				return err
			}
		}
		if len(items) < retentionBatchSize {
			break
		}
	}
	// Each expired detail and its exact aggregate contribution were removed
	// atomically. Compare the independently rebuilt groups in both directions.
	// No subsequent merge/install from this snapshot is necessary or safe.
	n, err := checkRebuiltMinute(s, minute.UnixNano())
	if err != nil {
		return err
	}
	if _, err := s.Exec("DROP TABLE temp.prune_minute"); err != nil {
		return err
	}
	if _, err := s.Exec("COMMIT"); err != nil {
		return err
	}
	committed = true
	return p.committed(phase, retentionCounts{Rebuilt: n})
}

func checkRebuiltMinute(s retentionSnapshot, minute int64) (int64, error) {
	var groups int64
	var extra bool
	if err := s.QueryRow(`SELECT (SELECT count(*) FROM temp.prune_minute), EXISTS(
		SELECT 1 FROM minute_aggregates a WHERE a.minute_ns=? AND NOT EXISTS (
			SELECT 1 FROM temp.prune_minute b WHERE b.key=a.key))`, minute).Scan(&groups, &extra); err != nil {
		return 0, err
	}
	if extra {
		return 0, invalidRetentionData("extra cutoff-minute aggregate")
	}
	rows, err := s.Query(`SELECT b.payload,a.payload,a.minute_ns FROM temp.prune_minute b
		LEFT JOIN minute_aggregates a ON a.key=b.key
		WHERE a.key IS NULL OR a.minute_ns!=b.minute_ns OR a.payload!=b.payload`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var want, have []byte
		var stamp sql.NullInt64
		if err := rows.Scan(&want, &have, &stamp); err != nil {
			return 0, err
		}
		// Alternate valid JSON whitespace/order is not data loss.
		var a, b minuteAggregate
		if !stamp.Valid || stamp.Int64 != minute || json.Unmarshal(want, &a) != nil || json.Unmarshal(have, &b) != nil {
			return 0, invalidRetentionData("missing or invalid cutoff-minute aggregate")
		}
		a.Minute, b.Minute = a.Minute.UTC(), b.Minute.UTC()
		if a != b {
			return 0, invalidRetentionData("cutoff-minute aggregate differs from retained requests")
		}
	}
	return groups, rows.Err()
}
