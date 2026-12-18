package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"
)

const (
	legacyBoundaryMaxBytes      = 1 << 20
	legacyBoundaryMaxReadGroups = 4096
	legacyBoundaryMaxReadBytes  = 16 << 20
	legacyBoundaryMaxWait       = 30 * time.Second
)

func legacyBoundaryRefused(reason string) error {
	return errors.Join(invalidRetentionData(reason), errRecoveryOfflineRequired)
}

// Only the complete released pre-policy activity layout can use the
// same-file compatibility step. The pre-activity schema upgrade and the
// explicit offline recovery protocol are unchanged.
func legacyBoundaryLayout(schema recoverySchema) bool {
	update, err := sharedActivityUpdateFor(schema, true)
	return schema["released_state_before_policy"] && err == nil && update != sharedActivityAddReleasedTables
}

// Cheap eligibility probe, not proof. Only inspect a bounded prefix of the
// earliest minute, on the ordinary physical-integrity-checked snapshot.
// An intact large minute still goes through unchanged ordinary verification.
func probeLegacyBoundary(tx *sql.Tx, highWater int64) (bool, error) {
	var first int64
	err := tx.QueryRow("SELECT requested_at_ns FROM main.requests INDEXED BY requests_requested_at_sequence ORDER BY requested_at_ns,sequence LIMIT 1").Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	minute := time.Unix(0, first).UTC().Truncate(time.Minute)
	end := minute.Add(time.Minute)
	if first <= 0 || validateUsageTimestamp("legacy_boundary_end", end) != nil {
		return false, nil
	}
	// Project an oversized payload to NULL so the probe has a read bound
	// as well as a row bound. The unchanged path handles unsupported scope.
	rows, err := tx.Query(`SELECT sequence,requested_at_ns,CASE WHEN length(CAST(payload AS BLOB)) <= ? THEN payload END
		FROM main.requests INDEXED BY requests_requested_at_sequence
		WHERE requested_at_ns>=? AND requested_at_ns<? ORDER BY requested_at_ns,sequence LIMIT ?`,
		legacyBoundaryMaxBytes, minute.UnixNano(), end.UnixNano(), retentionBatchSize+1)
	if err != nil {
		return false, err
	}
	keys := make([]string, 0, retentionBatchSize)
	bytesUsed := 0
	for {
		r, ok, err := nextLegacyBoundaryRequest(rows, highWater)
		if errors.Is(err, errRecoveryOfflineRequired) {
			return false, rows.Close() // unchanged ordinary validation handles it
		}
		if err != nil {
			return false, errors.Join(err, rows.Close())
		}
		if !ok {
			break
		}
		bytesUsed += r.rawBytes
		if len(keys) == retentionBatchSize || bytesUsed > legacyBoundaryMaxBytes {
			return false, rows.Close()
		}
		keys = append(keys, r.key)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	for _, key := range keys {
		var one int
		err := tx.QueryRow("SELECT 1 FROM main.minute_aggregates WHERE key=?", []byte(key)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

type legacyBoundaryPlan struct {
	minute, cutoff int64
	expired        []legacyBoundaryExpiry
	derived        []legacyBoundaryInsert
}
type legacyBoundaryExpiry struct {
	id, stamp int64
	links     int
}
type legacyBoundaryInsert struct {
	key     string
	payload []byte
}

func repairLegacyUsageBoundary(path string, identity os.FileInfo, now time.Time, generation string) error {
	ctx, cancel := context.WithTimeout(context.Background(), legacyBoundaryMaxWait)
	defer cancel()
	op := &recoverOp{id: diagnosticOperationID(), generation: generation, start: time.Now(), attempt: 1}
	op.durable("none")
	op.set("legacy_boundary_verify", "")
	op.log("info", "storage.open", "verifying_derived_history", nil)
	stop := op.watch()
	defer stop()
	var err error
	for i := 0; i < 2; i++ {
		var counts retentionCounts
		counts, err = legacyBoundaryAttempt(ctx, path, identity, usageRetentionCutoff(now), op, nil)
		if err == nil {
			op.log("info", "storage.open", "legacy_boundary_verified", map[string]any{
				"committed": counts, "current_policy": false, "next_action": "continue_normal_retention",
			})
			return nil
		}
		if !retentionTransient(err) || i != 0 || !waitRetention(ctx, 40*time.Millisecond) {
			break
		}
		op.mu.Lock()
		op.attempt++
		op.mu.Unlock()
	}
	cause := recoveryCause(err)
	if retentionTransient(err) {
		cause["next_action"] = "retry_ordinary_open"
	}
	op.log("error", "storage.open", "blocked", cause)
	return &reportedStorageOpen{id: op.id, err: err}
}

// Use the quiet promotion point of ONE DEFERRED read/write WAL snapshot,
// not BEGIN IMMEDIATE across a history walk. If any independent connection
// modifies main first, SQLite refuses to promote stale reads (BUSY_SNAPSHOT).
// Only the small, precomputed, indexed changes below ever hold a writer.
// beforeWrite is a deterministic synthetic interleaving in test sources.
func legacyBoundaryAttempt(ctx context.Context, path string, identity os.FileInfo, cutoff time.Time, op *recoverOp, beforeWrite func() error) (_ retentionCounts, retErr error) {
	verifyIdentity := func() error {
		found, err := usageFileIdentity(path)
		if err != nil || identity == nil || !os.SameFile(identity, found) {
			return errors.Join(errUsageOwnerIdentity, err)
		}
		return nil
	}
	if err := verifyIdentity(); err != nil {
		return retentionCounts{}, err
	}
	// Do not open a missing path, select a journal mode, or change the
	// serving connection's ordinary IMMEDIATE durability settings.
	dsn := sqliteFileURL(path)
	q := dsn.Query()
	q.Set("mode", "rw")
	q.Set("_busy_timeout", "100")
	q.Set("_foreign_keys", "on")
	q.Set("_synchronous", "FULL")
	q.Set("_txlock", "deferred")
	dsn.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return retentionCounts{}, err
	}
	defer func() { retErr = errors.Join(retErr, closeRecoveryDB(db)) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return retentionCounts{}, err
	}
	defer func() { retErr = errors.Join(retErr, conn.Close()) }()
	for _, q := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA wal_autocheckpoint=0"} {
		if _, err = conn.ExecContext(ctx, q); err != nil {
			return retentionCounts{}, err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return retentionCounts{}, err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			retErr = errors.Join(retErr, err)
		}
	}()
	var mode string
	if err = tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return retentionCounts{}, err
	}
	if !strings.EqualFold(mode, "wal") {
		return retentionCounts{}, errRecoveryOfflineRequired
	}
	schema, state, err := readRecoveryLayout(tx)
	if err != nil {
		return retentionCounts{}, err
	}
	if !legacyBoundaryLayout(schema) || !schema["index:route_activity_usage_sequence"] {
		return retentionCounts{}, errRecoveryOfflineRequired
	}
	bad, err := recoveryChecksContext(ctx, tx)
	if err != nil {
		return retentionCounts{}, err
	}
	if bad {
		return retentionCounts{}, legacyBoundaryRefused("legacy boundary source integrity")
	}
	walk := newRecoveryWalk(state, schema, nil, 0, op)
	if err = walk.walkTables(ctx, tx, true); err != nil {
		return retentionCounts{}, err
	}
	if walk.loss.hasDamage() {
		return retentionCounts{}, legacyBoundaryRefused("legacy boundary source activity")
	}

	op.set("legacy_boundary_compare", "")
	plan, err := compareLegacyBoundary(ctx, tx, state.Sequence, cutoff.UnixNano())
	if err != nil {
		return retentionCounts{}, err
	}
	if len(plan.expired)+len(plan.derived) == 0 {
		// An independent verified opener can already have fixed the gap.
		return retentionCounts{}, tx.Commit()
	}
	if err = plan.bindExpiryLinks(ctx, tx); err != nil {
		return retentionCounts{}, err
	}
	if err = verifyIdentity(); err != nil {
		return retentionCounts{}, err
	}
	if beforeWrite != nil {
		if err = beforeWrite(); err != nil {
			return retentionCounts{}, err
		}
	}
	op.set("legacy_boundary_apply", "")
	counts, err := plan.apply(ctx, tx)
	if err != nil {
		return retentionCounts{}, err
	}
	if err = tx.Commit(); err != nil {
		return retentionCounts{}, err
	}
	return counts, nil
}

func (p *legacyBoundaryPlan) bindExpiryLinks(ctx context.Context, tx *sql.Tx) error {
	if len(p.expired) == 0 {
		return nil
	}
	// A cap on deleted rows is not enough: SQLite's FK cascade itself
	// could scan a large child table for every parent if the actual
	// planner did not use the verified supporting index.
	var foreignKeys int
	if err := tx.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return err
	}
	if foreignKeys != 1 {
		return legacyBoundaryRefused("foreign keys are not enforced for boundary expiry")
	}
	rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN DELETE FROM main.requests WHERE sequence=?", p.expired[0].id)
	if err != nil {
		return err
	}
	indexed := false
	for rows.Next() {
		var id, parent, aux int
		var detail string
		if err = rows.Scan(&id, &parent, &aux, &detail); err != nil {
			break
		}
		if strings.Contains(detail, "SCAN route_activity_usage") {
			return errors.Join(legacyBoundaryRefused("unindexed boundary expiry"), rows.Close())
		}
		if strings.Contains(detail, "SEARCH route_activity_usage USING") && strings.Contains(detail, "route_activity_usage_sequence") {
			indexed = true
		}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !indexed {
		return legacyBoundaryRefused("unproved boundary expiry index")
	}

	remaining := retentionBatchSize
	for i := range p.expired {
		// Count at most the remaining link budget plus one, not all of a
		// potentially very high fan-out. No writes have occurred yet.
		row := &p.expired[i]
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM
			main.route_activity_usage INDEXED BY route_activity_usage_sequence WHERE sequence=? LIMIT ?)`,
			row.id, remaining+1).Scan(&row.links); err != nil {
			return err
		}
		if row.links > remaining {
			return legacyBoundaryRefused("boundary expiry link batch limit")
		}
		remaining -= row.links
	}
	return nil
}

func (p *legacyBoundaryPlan) apply(ctx context.Context, tx *sql.Tx) (counts retentionCounts, _ error) {
	exact := func(want int64, statement string, args ...any) error {
		r, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err == nil && n != want {
			err = errRecoveryIdentity
		}
		return err
	}
	for _, row := range p.expired {
		if row.links != 0 {
			if err := exact(int64(row.links), `DELETE FROM main.route_activity_usage INDEXED BY route_activity_usage_sequence WHERE sequence=?`, row.id); err != nil {
				return counts, err
			}
		}
		// This raw detail was already eligible under normal retention.
		// No aggregate contribution is subtracted from a proven absent key.
		if err := exact(1, `DELETE FROM main.requests WHERE sequence=? AND requested_at_ns=? AND requested_at_ns<?`,
			row.id, row.stamp, p.cutoff); err != nil {
			return counts, err
		}
		counts.Requests++
		counts.Links += int64(row.links)
	}
	for _, row := range p.derived {
		// Never overwrite a present value. A collision aborts the whole
		// transaction, including the narrowly scoped expiry work.
		if err := exact(1, `INSERT INTO main.minute_aggregates(key,minute_ns,payload) VALUES(?,?,?)`,
			[]byte(row.key), p.minute, row.payload); err != nil {
			return counts, err
		}
		counts.Rebuilt++
	}
	return counts, nil
}
