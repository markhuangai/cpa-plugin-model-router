package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const (
	activityHeartbeat = 5 * time.Second
	activityLease     = 20 * time.Second
)

const activityUsageSequenceDDL = `CREATE INDEX IF NOT EXISTS route_activity_usage_sequence ON route_activity_usage(sequence)`

var activitySchema = []string{
	`CREATE TABLE IF NOT EXISTS route_activity_owners (
		id TEXT PRIMARY KEY, heartbeat_ns INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS route_activity (
		id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, start_ns INTEGER NOT NULL,
		finish_ns INTEGER, route TEXT NOT NULL, stream INTEGER NOT NULL, outcome TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS route_activity_start ON route_activity(start_ns DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS route_activity_live ON route_activity(owner_id) WHERE finish_ns IS NULL`,
	`CREATE TABLE IF NOT EXISTS route_activity_events (
		operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE,
		ordinal INTEGER NOT NULL, payload BLOB NOT NULL, PRIMARY KEY (operation_id, ordinal)
	)`,
	`CREATE TABLE IF NOT EXISTS route_activity_usage (
		operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE,
		attempt INTEGER NOT NULL, sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE,
		PRIMARY KEY (operation_id, sequence)
	)`,
	activityUsageSequenceDDL,
}

type activityOwner struct {
	storage *usageDatabaseHandle
	id      string
	db      *sql.DB
	active  int
	stop    chan struct{}
	done    chan struct{}
}

type routeActivity struct {
	store   *usageStore
	owner   *activityOwner
	id      string
	ordinal int
}

type activityEvent struct {
	Time      time.Time `json:"time"`
	Event     string    `json:"event"`
	Path      []string  `json:"path,omitempty"`
	Target    string    `json:"target,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
	Attempt   int       `json:"attempt,omitempty"`
	Status    int       `json:"status,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Cause     string    `json:"cause,omitempty"`
	ErrorCode string    `json:"error_code,omitempty"`
	ElapsedMS int64     `json:"elapsed_ms,omitempty"`
	RetryMS   int64     `json:"retry_ms,omitempty"`
}

type activitySummary struct {
	ID       string     `json:"id"`
	Started  time.Time  `json:"started_at"`
	Finished *time.Time `json:"finished_at,omitempty"`
	Route    string     `json:"route"`
	Stream   bool       `json:"stream"`
	Outcome  string     `json:"outcome"`
}

type activityUsage struct {
	Attempt       int      `json:"attempt"`
	Provider      string   `json:"provider,omitempty"`
	ExecutorType  string   `json:"executor_type,omitempty"`
	PhysicalModel string   `json:"physical_model,omitempty"`
	TotalTokens   uint64   `json:"total_tokens"`
	EstimatedUSD  *float64 `json:"estimated_usd,omitempty"`
	Failed        bool     `json:"failed"`
}

type activityDetail struct {
	StorageError string `json:"storage_error,omitempty"`
	activitySummary
	Events []activityEvent `json:"events"`
	Usage  []activityUsage `json:"usage"`
}

func (store *usageStore) beginActivity(id, route string, stream bool, started time.Time) (_ *routeActivity, err error) {
	if store == nil || !store.admit() {
		return nil, nil
	}
	defer store.admissions.RUnlock()
	store.mu.Lock()
	defer store.mu.Unlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	if store.db == nil {
		return nil, errors.New("usage database is closed")
	}
	if store.corrupt() {
		return nil, errInvalidSQLiteHistory
	}
	owner := store.activityOwners[store.db]
	newOwner := owner == nil
	if newOwner {
		g := store.current.Load()
		if g == nil {
			return nil, errUsageOwnerClose
		}
		g.retain()
		owner = &activityOwner{id: rand.Text(), db: store.db, storage: g, stop: make(chan struct{}), done: make(chan struct{})}
		registerRetainedActivityOwner(owner)
		// Publish protection before the SQL row can commit (even when the
		// first heartbeat is delayed); unwind all fences on failure.
		defer func() {
			if owner.active == 0 {
				unregisterRetainedActivityOwner(owner)
				_ = g.release()
			}
		}()
	}

	tx, err := store.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if newOwner {
		if _, err := tx.Exec(`INSERT INTO route_activity_owners(id, heartbeat_ns) VALUES (?, ?)`, owner.id, started.UnixNano()); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO route_activity(id, owner_id, start_ns, route, stream) VALUES (?, ?, ?, ?, ?)`,
		id, owner.id, started.UnixNano(), route, stream); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if newOwner {
		if store.activityOwners == nil {
			store.activityOwners = make(map[*sql.DB]*activityOwner)
		}
		store.activityOwners[store.db] = owner
		go owner.heartbeat()
	}
	owner.active++
	return &routeActivity{store: store, owner: owner, id: id}, nil
}

func (owner *activityOwner) heartbeat() {
	defer close(owner.done)
	ticker := time.NewTicker(activityHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-owner.stop:
			return
		case <-ticker.C:
			if owner.storage.warning.Load() {
				return
			}
			if _, err := owner.db.Exec(`UPDATE route_activity_owners SET heartbeat_ns = ? WHERE id = ?`, time.Now().UnixNano(), owner.id); err != nil {
				owner.storage.noteError(err)
				fields := diagnosticErrorFields(err)
				fields["owner_id"] = owner.id
				logModelRouterEvent("", "warn", "model_router.route.heartbeat_failed", fields)
			}
		}
	}
}

func (activity *routeActivity) append(event activityEvent) error {
	if activity == nil {
		return nil
	}
	if !activity.store.admit() {
		return nil
	}
	defer activity.store.admissions.RUnlock()
	if activity.owner.storage.warning.Load() {
		return errInvalidSQLiteHistory
	}
	activity.ordinal++
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = activity.owner.db.Exec(`INSERT INTO route_activity_events(operation_id, ordinal, payload) SELECT id, ?, ? FROM route_activity WHERE id = ?`,
		activity.ordinal, payload, activity.id)
	activity.owner.storage.noteError(err)
	return err
}

func (activity *routeActivity) finish(outcome string, now time.Time) error {
	if activity == nil {
		return nil
	}
	if !activity.store.admit() {
		return nil
	}
	defer activity.store.admissions.RUnlock()
	defer activity.release()
	if activity.owner.storage.warning.Load() {
		return errInvalidSQLiteHistory
	}
	_, err := activity.owner.db.Exec(`UPDATE route_activity SET finish_ns = ?, outcome = ? WHERE id = ?`, now.UnixNano(), outcome, activity.id)
	activity.owner.storage.noteError(err)
	return err
}

func (activity *routeActivity) release() {
	store, owner := activity.store, activity.owner
	store.mu.Lock()
	owner.active--
	if owner.active > 0 {
		store.mu.Unlock()
		return
	}
	delete(store.activityOwners, owner.db)
	close(owner.stop)
	store.mu.Unlock()
	if err := owner.releaseStorage(); err != nil {
		fields := diagnosticErrorFields(err)
		fields["owner_id"], fields["operation_id"] = owner.id, activity.id
		logModelRouterEvent("", "warn", "model_router.route.owner_cleanup_failed", fields)
	}
}

func (owner *activityOwner) releaseStorage() error {
	// Its own storage reference stays held after reconfiguration or store.Close.
	// Do not hold store.mu while waiting for a heartbeat or emitting callbacks.
	<-owner.done
	var err error
	if !owner.storage.warning.Load() {
		_, err = owner.db.Exec(`DELETE FROM route_activity_owners WHERE id = ?`, owner.id)
		owner.storage.noteError(err)
	}
	unregisterRetainedActivityOwner(owner)
	return errors.Join(err, owner.storage.release())
}

// SQL argument order: latest lease cutoff, locally admitted owners. The explicit
// active set protects a live operation even if a DB heartbeat was delayed.
const activeOwnerPredicate = `(COALESCE(typeof(o.heartbeat_ns)='integer' AND o.heartbeat_ns > 0 AND o.heartbeat_ns >= ?, 0) OR a.owner_id IN (SELECT value FROM json_each(?)))`
const liveActivityPredicate = `(a.finish_ns IS NULL AND ` + activeOwnerPredicate + `)`
const activitySummaryQuery = `SELECT a.id, a.start_ns, a.finish_ns, a.route, a.stream,
	CASE WHEN a.finish_ns IS NOT NULL THEN a.outcome
		WHEN ` + activeOwnerPredicate + ` THEN 'live' ELSE 'unknown' END
	FROM route_activity a LEFT JOIN route_activity_owners o ON o.id = a.owner_id`

func scanActivitySummary(row interface{ Scan(...any) error }) (activitySummary, error) {
	var item activitySummary
	var started int64
	var finished sql.NullInt64
	err := row.Scan(&item.ID, &started, &finished, &item.Route, &item.Stream, &item.Outcome)
	item.Started = time.Unix(0, started).UTC()
	if finished.Valid {
		stamp := time.Unix(0, finished.Int64).UTC()
		item.Finished = &stamp
	}
	return item, err
}

type activityPage struct {
	Items []activitySummary `json:"items"`
	Total int               `json:"total"`
}

func (store *usageStore) listActivity(live bool, offset, limit int, now time.Time) (activityPage, error) {
	page := activityPage{Items: make([]activitySummary, 0)}
	ctx := context.Background()
	err := store.readSnapshot(func(conn *sql.Conn) error {
		lease, owners := now.Add(-activityLease).UnixNano(), retainedActivityOwnerJSON(store.db)
		filter := ` WHERE NOT ` + liveActivityPredicate + ` AND a.start_ns >= ?`
		args := []any{lease, owners, usageRetentionCutoff(now).UnixNano()}
		if live {
			filter, args = ` WHERE `+liveActivityPredicate, args[:2]
		}
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM route_activity a LEFT JOIN route_activity_owners o ON o.id = a.owner_id`+filter, args...).Scan(&page.Total); err != nil {
			return err
		}
		args = append(append([]any{lease, owners}, args...), limit, offset)
		rows, err := conn.QueryContext(ctx, activitySummaryQuery+filter+` ORDER BY a.start_ns DESC, a.id DESC LIMIT ? OFFSET ?`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanActivitySummary(rows)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, item)
		}
		return rows.Err()
	})
	return page, err
}

func (store *usageStore) activityDetail(id string, now time.Time) (activityDetail, error) {
	detail := activityDetail{Events: make([]activityEvent, 0), Usage: make([]activityUsage, 0)}
	ctx := context.Background()
	err := store.readSnapshot(func(conn *sql.Conn) error {
		var err error
		lease, owners, cutoff := now.Add(-activityLease).UnixNano(), retainedActivityOwnerJSON(store.db), usageRetentionCutoff(now).UnixNano()
		detail.activitySummary, err = scanActivitySummary(conn.QueryRowContext(ctx, activitySummaryQuery+
			` WHERE a.id = ? AND (a.start_ns >= ? OR `+liveActivityPredicate+`)`, lease, owners, id, cutoff, lease, owners))
		if err != nil {
			return err
		}
		book, err := priceBookFromSQLite(conn)
		if err != nil {
			return err
		}
		resolver := newModelPriceResolver(book.Prices, book.SyncSettings)
		events, err := conn.QueryContext(ctx, `SELECT payload FROM route_activity_events WHERE operation_id = ? ORDER BY ordinal`, id)
		if err != nil {
			return err
		}
		for events.Next() {
			var raw []byte
			var event activityEvent
			if err := events.Scan(&raw); err != nil {
				events.Close()
				return err
			}
			if err := json.Unmarshal(raw, &event); err != nil {
				events.Close()
				return invalidRetentionData("decode stored route event")
			}
			detail.Events = append(detail.Events, event)
		}
		if err := events.Err(); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, `SELECT u.attempt,r.sequence,r.requested_at_ns,r.payload FROM route_activity_usage u
			JOIN requests r ON r.sequence = u.sequence WHERE u.operation_id = ? AND r.requested_at_ns >= ? ORDER BY u.attempt, u.sequence`, id, cutoff)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq, stamp, payload any
			var row activityUsage
			if err := rows.Scan(&row.Attempt, &seq, &stamp, &payload); err != nil {
				return err
			}
			record, ok := decodeStoredUsage(seq, stamp, payload)
			if !ok {
				detail.StorageError = "Skipped malformed linked usage."
				continue
			}
			row.Provider = diagnosticModelName(record.Provider, "")
			row.ExecutorType = diagnosticModelName(record.ExecutorType, "")
			row.PhysicalModel = diagnosticModelName(record.PhysicalModel, "")
			row.TotalTokens, row.Failed = record.TotalTokens, record.Failed
			if cost := estimateUsageCost(record, resolver); cost.Priced {
				row.EstimatedUSD = &cost.TotalUSD
			}
			detail.Usage = append(detail.Usage, row)
		}
		return rows.Err()
	})
	return detail, err
}
