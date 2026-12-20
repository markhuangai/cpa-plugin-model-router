package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

const retentionHasExpiredSQL = `SELECT EXISTS(SELECT 1 FROM requests WHERE requested_at_ns < ?)`

func (p *retentionPass) run(ctx context.Context) error {
	if err := p.loop(ctx, "requests", p.removeRequests); err != nil {
		return err
	}
	if err := p.loop(ctx, "activity", p.removeActivity); err != nil {
		return err
	}
	if err := p.loop(ctx, "minutes", p.removeMinutes); err != nil {
		return err
	}
	if !p.cutoff.Equal(p.cutoff.Truncate(time.Minute)) {
		if _, err := p.batch(ctx, "cutoff_minute_scan", p.rebuildPartialMinute); err != nil {
			return err
		}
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
	c.Requests, err = retentionExec(tx, `DELETE FROM requests WHERE sequence IN (
 SELECT sequence FROM requests WHERE requested_at_ns < ? ORDER BY requested_at_ns, sequence LIMIT ?)`, p.cutoff.UnixNano(), retentionBatchSize)
	return c, c.Requests == retentionBatchSize, err
}

func (p *retentionPass) removeMinutes(tx *sql.Tx) (c retentionCounts, more bool, err error) {
	c.Minutes, err = retentionExec(tx, `DELETE FROM minute_aggregates WHERE rowid IN (
 SELECT rowid FROM minute_aggregates WHERE minute_ns < ? ORDER BY minute_ns LIMIT ?)`, p.cutoff.Truncate(time.Minute).UnixNano(), retentionBatchSize)
	return c, c.Minutes == retentionBatchSize, err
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

// Rebuild from surviving details under the same writer transaction as the delete.
func (p *retentionPass) rebuildPartialMinute(tx *sql.Tx) (c retentionCounts, more bool, err error) {
	minute := p.cutoff.Truncate(time.Minute)
	if _, err = tx.Exec("DELETE FROM minute_aggregates WHERE minute_ns=?", minute.UnixNano()); err != nil {
		return c, false, err
	}
	rows, err := tx.Query(`SELECT sequence,requested_at_ns,payload FROM requests
 WHERE requested_at_ns>=? AND requested_at_ns<? ORDER BY requested_at_ns,sequence`, p.cutoff.UnixNano(), minute.Add(time.Minute).UnixNano())
	if err != nil {
		return c, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq, stamp int64
		var payload []byte
		var r storedUsageRecord
		if err = rows.Scan(&seq, &stamp, &payload); err != nil {
			return c, false, err
		}
		if json.Unmarshal(payload, &r) != nil || seq < 1 || r.Sequence != uint64(seq) || r.RequestedAt.IsZero() || r.RequestedAt.UnixNano() != stamp {
			return c, false, invalidRetentionData("invalid cutoff minute request")
		}
		if err = updateMinuteAggregateSQLite(tx, r); err != nil {
			return c, false, err
		}
	}
	if err = rows.Err(); err != nil {
		return c, false, err
	}
	err = tx.QueryRow("SELECT count(*) FROM minute_aggregates WHERE minute_ns=?", minute.UnixNano()).Scan(&c.Rebuilt)
	return c, false, err
}
