package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const (
	usageStorageSchemaVersion = 1
	sqliteBusyTimeoutMS       = 5000
)

var errPriceRevisionConflict = errors.New("model price revision conflict")
var errUsageHistoryCleared = errors.New("routing history was cleared before usage arrived")

type usageStore struct {
	admissions     sync.RWMutex
	drained        atomic.Bool
	transition     sync.Mutex
	current        atomic.Pointer[usageDatabaseHandle]
	mu             sync.RWMutex
	db             *sql.DB
	path           string
	retentionDays  int
	errorMu        sync.RWMutex
	lastError      string
	errorHandle    *usageDatabaseHandle
	activityOwners map[*sql.DB]*activityOwner
}

type minuteAggregate struct {
	Minute             time.Time `json:"minute"`
	Attribution        string    `json:"attribution"`
	RouterModel        string    `json:"router_model,omitempty"`
	ProviderModel      string    `json:"provider_model"`
	ProviderModelState string    `json:"provider_model_state,omitempty"`
	Provider           string    `json:"provider,omitempty"`
	Source             string    `json:"source,omitempty"`
	ServiceTier        string    `json:"service_tier,omitempty"`
	Result             string    `json:"result"`
	usageCounters
	LatencyTotal uint64 `json:"latency_total_ns"`
	TTFTTotal    uint64 `json:"ttft_total_ns"`
}

func openUsageStore(path string, retentionDays int) (*usageStore, error) {
	store := &usageStore{}
	if err := store.Reconfigure(path, retentionDays); err != nil {
		return nil, err
	}
	return store, nil
}

func (store *usageStore) Reconfigure(path string, _ int) error {
	store.transition.Lock()
	defer store.transition.Unlock()
	canonical, err := canonicalUsagePath(path)
	if err != nil {
		return newStorageOpenFailure(diagnosticOperationID(), "resolve_usage_path", err)
	}
	previous := store.current.Load()
	if previous != nil && previous.path == canonical {
		// Configuration-only edits never reopen or repair an already serving DB.
		if err := previous.verifyIdentity(); err != nil {
			return newStorageOpenFailure(diagnosticOperationID(), "verify_current_identity", err)
		}
		return nil
	}
	next, err := acquireUsageHandle(canonical)
	if err != nil {
		var safe *storageOpenFailure
		if errors.As(err, &safe) {
			return err
		}
		return newStorageOpenFailure(diagnosticOperationID(), "reuse_existing_pool", err)
	}
	store.mu.Lock()
	store.db, store.path, store.retentionDays = next.db, next.path, defaultRetentionDays
	store.current.Store(next)
	store.clearError()
	store.mu.Unlock()
	if err := previous.release(); err != nil {
		// The new pool is already active and old operations may have seen
		// the successful switch. Report retirement, not failed registration.
		fields := recoveryCause(err)
		fields["operation_id"], fields["store_generation"] = diagnosticOperationID(), previous.id
		fields["phase"], fields["outcome"] = "retire_previous_pool", "blocked"
		logModelRouterEvent("", "error", "model_router.storage.close", fields)
	}
	return nil
}

func prepareUsageDatabase(path string) (usageDatabaseKindValue, error) {
	markerPath := path + ".migration-v1.json"
	if _, err := os.Stat(markerPath); err == nil {
		if err := migrateLegacyBbolt(path); err != nil {
			return usageDatabaseUnknown, fmt.Errorf("recover legacy usage migration: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return usageDatabaseUnknown, fmt.Errorf("inspect usage migration marker: %w", err)
	}
	temporaryPath := path + ".sqlite-v1.migrating"
	if temporaryKind, err := usageDatabaseKind(temporaryPath); err != nil {
		return usageDatabaseUnknown, err
	} else if temporaryKind != usageDatabaseMissing {
		return usageDatabaseUnknown, fmt.Errorf("usage database has an abandoned migration temporary file %q", temporaryPath)
	}
	kind, err := usageDatabaseKind(path)
	if err != nil {
		return usageDatabaseUnknown, err
	}
	if kind == usageDatabaseLegacyBbolt {
		if err := migrateLegacyBbolt(path); err != nil {
			return usageDatabaseUnknown, fmt.Errorf("migrate legacy usage database: %w", err)
		}
	} else if kind == usageDatabaseUnknown {
		return usageDatabaseUnknown, fmt.Errorf("usage database %q is neither SQLite nor a supported legacy bbolt database", path)
	} else if kind == usageDatabaseMissing {
		backupPath := path + ".bbolt-v1.bak"
		if backupKind, err := usageDatabaseKind(backupPath); err != nil {
			return usageDatabaseUnknown, err
		} else if backupKind != usageDatabaseMissing {
			return usageDatabaseUnknown, fmt.Errorf("usage database primary file is missing while legacy backup %q remains", backupPath)
		}
	}
	return usageDatabaseKind(path)
}

func sqliteDSN(path, journalMode string) string {
	fileURL := sqliteFileURL(path)
	query := url.Values{}
	query.Set("_busy_timeout", fmt.Sprintf("%d", sqliteBusyTimeoutMS))
	query.Set("_foreign_keys", "on")
	if journalMode != "" {
		query.Set("_journal_mode", journalMode)
	}
	query.Set("_synchronous", "FULL")
	query.Set("_txlock", "immediate")
	fileURL.RawQuery = query.Encode()
	return fileURL.String()
}

func sqliteFileURL(path string) *url.URL {
	uriPath := filepath.ToSlash(sqliteAbsolutePath(path))
	// A leading slash keeps Windows drive letters out of the URI authority.
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	return &url.URL{Scheme: "file", Path: uriPath}
}

func sqliteAbsolutePath(path string) string {
	absolute, err := filepath.Abs(path)
	if err == nil {
		return absolute
	}
	return path
}

func openSQLiteDatabase(path string, journalMode string) (*sql.DB, error) {
	database, err := sql.Open("sqlite3", sqliteDSN(path, journalMode))
	if err != nil {
		return nil, fmt.Errorf("open SQLite usage database: %w", err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	if err := database.Ping(); err != nil {
		return nil, errors.Join(fmt.Errorf("connect SQLite usage database: %w", err), closeRecoveryDB(database))
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("restrict usage database permissions: %w", err), closeRecoveryDB(database))
	}
	if err := initializeSQLiteDatabase(database); err != nil {
		return nil, errors.Join(err, closeRecoveryDB(database))
	}
	if journalMode == "WAL" {
		var actual string
		if err := database.QueryRow("PRAGMA journal_mode").Scan(&actual); err != nil {
			return nil, errors.Join(fmt.Errorf("verify SQLite journal mode: %w", err), closeRecoveryDB(database))
		}
		if !strings.EqualFold(actual, "wal") {
			return nil, errors.Join(fmt.Errorf("SQLite journal mode is %q, want WAL", actual), closeRecoveryDB(database))
		}
	}
	if err := chmodSQLiteSidecars(path); err != nil {
		return nil, errors.Join(err, closeRecoveryDB(database))
	}
	return database, nil
}

func initializeSQLiteDatabase(database *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS store_state (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			storage_schema_version INTEGER NOT NULL,
			next_sequence INTEGER NOT NULL DEFAULT 0,
			last_prune_day TEXT,
			prices_json BLOB,
			preferences_json BLOB,
			retention_policy_version INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS requests (
			sequence INTEGER PRIMARY KEY,
			requested_at_ns INTEGER NOT NULL,
			payload BLOB NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS requests_requested_at_sequence ON requests(requested_at_ns, sequence)`,
		`CREATE TABLE IF NOT EXISTS minute_aggregates (
			key BLOB PRIMARY KEY,
			minute_ns INTEGER NOT NULL,
			payload BLOB NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS minute_aggregates_minute ON minute_aggregates(minute_ns)`,
		`INSERT OR IGNORE INTO store_state(id, storage_schema_version, next_sequence) VALUES (1, ?, 0)`,
	}
	for _, statement := range statements[:len(statements)-1] {
		if _, err := database.Exec(statement); err != nil {
			return fmt.Errorf("initialize SQLite schema: %w", err)
		}
	}
	if _, err := database.Exec(statements[len(statements)-1], usageStorageSchemaVersion); err != nil {
		return fmt.Errorf("initialize SQLite state: %w", err)
	}
	var version int
	if err := database.QueryRow("SELECT storage_schema_version FROM store_state WHERE id = 1").Scan(&version); err != nil {
		return fmt.Errorf("read SQLite storage schema: %w", err)
	}
	if version > usageStorageSchemaVersion {
		return fmt.Errorf("usage database storage schema %d is newer than supported schema %d", version, usageStorageSchemaVersion)
	}
	if version < usageStorageSchemaVersion {
		return fmt.Errorf("usage database storage schema %d requires an unsupported migration", version)
	}
	for _, statement := range activitySchema {
		if _, err := database.Exec(statement); err != nil {
			return fmt.Errorf("initialize routing activity: %w", err)
		}
	}
	return nil
}

func chmodSQLiteSidecars(path string) error {
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := os.Chmod(sidecar, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restrict SQLite sidecar permissions: %w", err)
		}
	}
	return nil
}

func (store *usageStore) Record(record storedUsageRecord) error {
	return store.recordUsage(record, "", 0, nil)
}

func (store *usageStore) recordUsage(record storedUsageRecord, operation string, attempt int, activity *routeActivity) error {
	return store.recordUsageWithClock(record, operation, attempt, activity, time.Now)
}

func (store *usageStore) recordUsageAt(record storedUsageRecord, operation string, attempt int, activity *routeActivity, now time.Time) error {
	return store.recordUsageWithClock(record, operation, attempt, activity, func() time.Time { return now })
}

func (store *usageStore) recordUsageWithClock(record storedUsageRecord, operation string, attempt int, activity *routeActivity, clock func() time.Time) (resultErr error) {
	if record.RequestedAt.Before(usageRetentionCutoff(clock())) {
		return errUsageHistoryExpired
	}
	// A host callback can be valid RFC3339 and still overflow SQLite's
	// signed Unix nanoseconds. Reject before opening a pool or allocating a
	// sequence so the indexed time, payload and aggregate cannot diverge.
	if err := validateUsageTimestamp("requested_at", record.RequestedAt); err != nil {
		return err
	}
	requestedAtNS := record.RequestedAt.UnixNano()
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.db == nil {
		return errors.New("usage database is closed")
	}
	g, database := store.current.Load(), store.db
	if activity != nil && activity.owner.storage.path == store.path {
		// A→B→A may reopen the same pathname on a different physical file.
		// A genuinely reopened original inode keeps ordinary delayed delivery.
		origin := activity.owner.storage
		if origin != g && (g == nil || !os.SameFile(origin.file, g.file)) {
			return errUsageOwnerIdentity
		}
	} else if activity != nil {
		g, database = activity.owner.storage, activity.owner.db
		if store.activityOwners[database] == nil {
			// Preserve the existing delayed, old-path delivery. Never create, repair
			// or advance retention when opening only to deliver a late callback.
			var err error
			var guard *usageFileLock
			database, guard, err = openExistingUsageForDelivery(g.path, g.file)
			if err != nil {
				g.noteError(err)
				return err
			}
			defer func() { resultErr = errors.Join(resultErr, closeUsageWithGuard(database, guard)) }()
		}
	}
	err := func() error {
		transaction, err := database.Begin()
		if err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_ = transaction.Rollback()
			}
		}()
		// A queued callback can cross the cutoff while waiting for a writer
		// or a boundary rebuild. Recheck before touching sequence state.
		if record.RequestedAt.Before(usageRetentionCutoff(clock())) {
			return errUsageHistoryExpired
		}
		if activity != nil {
			var exists bool
			if err := transaction.QueryRow(`SELECT EXISTS(SELECT 1 FROM route_activity WHERE id = ?)`, operation).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errUsageHistoryCleared
			}
		}
		var sequence int64
		if err := transaction.QueryRow(`UPDATE store_state SET next_sequence = next_sequence + 1 WHERE id = 1 RETURNING next_sequence`).Scan(&sequence); err != nil {
			return err
		}
		if sequence < 1 {
			return errors.New("usage sequence overflow")
		}
		record.Sequence = uint64(sequence)
		value, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if _, err := transaction.Exec(`INSERT INTO requests(sequence, requested_at_ns, payload) VALUES (?, ?, ?)`, sequence, requestedAtNS, value); err != nil {
			return err
		}
		if operation != "" && attempt > 0 {
			if _, err := transaction.Exec(`INSERT INTO route_activity_usage SELECT id, ?, ? FROM route_activity WHERE id = ?`, attempt, sequence, operation); err != nil {
				return err
			}
		}
		if err := updateMinuteAggregateSQLite(transaction, record); err != nil {
			return err
		}
		if err := transaction.Commit(); err != nil {
			return err
		}
		committed = true
		return nil
	}()
	if errors.Is(err, errUsageHistoryCleared) || errors.Is(err, errUsageHistoryExpired) {
		return err
	}
	g.noteError(err)
	if g == store.current.Load() {
		if err != nil {
			store.recordTransientError(err)
		} else {
			store.clearError()
		}
	}
	return err
}

// Keep the aggregate identity and accumulator identical for normal writes, recovery
// and reconstruction of the minute straddling the rolling cutoff.
func minuteAggregateFor(record storedUsageRecord) ([]byte, minuteAggregate, error) {
	minute := record.RequestedAt.UTC().Truncate(time.Minute)
	values := []string{record.Attribution, record.RouterModel, record.ProviderModel, record.Provider, record.Source, record.ServiceTier, record.result()}
	if record.ProviderModelState != "" {
		values = append(values, record.ProviderModelState)
	}
	dimensions, err := json.Marshal(values)
	return append(timestampPrefix(minute), dimensions...), minuteAggregate{
		Minute: minute, Attribution: record.Attribution, RouterModel: record.RouterModel, ProviderModel: record.ProviderModel,
		ProviderModelState: record.ProviderModelState, Provider: record.Provider, Source: record.Source, ServiceTier: record.ServiceTier, Result: record.result(),
	}, err
}

func updateMinuteAggregateSQLite(transaction *sql.Tx, record storedUsageRecord) error {
	return addMinuteAggregate(transaction, record, false)
}

func addMinuteAggregate(transaction minuteAggregateSQL, record storedUsageRecord, scratch bool) error {
	key, aggregate, err := minuteAggregateFor(record)
	if err != nil {
		return err
	}
	read := `SELECT payload FROM minute_aggregates WHERE key = ?`
	write := `INSERT INTO minute_aggregates(key, minute_ns, payload) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET payload = excluded.payload`
	if scratch {
		read = `SELECT payload FROM temp.prune_minute WHERE key = ?`
		write = `INSERT INTO temp.prune_minute(key, minute_ns, payload) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET payload = excluded.payload`
	}
	var raw []byte
	err = transaction.QueryRow(read, key).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &aggregate); err != nil {
			return invalidRetentionData("decode minute aggregate")
		}
	}
	aggregate.usageCounters.add(record)
	aggregate.LatencyTotal += record.LatencyNS
	aggregate.TTFTTotal += record.TTFTNS
	value, err := json.Marshal(aggregate)
	if err != nil {
		return err
	}
	_, err = transaction.Exec(write, key, aggregate.Minute.UnixNano(), value)
	return err
}

func timestampPrefix(value time.Time) []byte {
	key := make([]byte, 8)
	putBigEndianUint64(key, uint64(value.UTC().UnixNano()))
	return key
}

func putBigEndianUint64(destination []byte, value uint64) {
	for index := 7; index >= 0; index-- {
		destination[index] = byte(value)
		value >>= 8
	}
}

func (store *usageStore) readSnapshot(read func(*sql.Conn, int) error) error {
	return store.readSnapshotScoped(read, false)
}

func (store *usageStore) readSnapshotScoped(read func(*sql.Conn, int) error, reportTransient bool) (err error) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() {
		g.noteError(err)
		if reportTransient && err != nil {
			// Same pool/generation is still pinned. Diagnostic host logging
			// happens only after releasing this snapshot and the store lock.
			store.recordTransientError(err)
		}
	}()
	if store.db == nil {
		return errors.New("usage database is closed")
	}
	ctx := context.Background()
	connection, err := store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer connection.Close()
	// BeginTx ignores ReadOnly in this driver and would use the writer's BEGIN IMMEDIATE.
	if _, err = connection.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if _, rollbackErr := connection.ExecContext(ctx, "ROLLBACK"); rollbackErr != nil {
				err = errors.Join(err, rollbackErr)
				_ = connection.Raw(func(any) error { return driver.ErrBadConn })
			}
		}
	}()
	if err = read(connection, store.retentionDays); err != nil {
		return err
	}
	_, err = connection.ExecContext(ctx, "COMMIT")
	committed = err == nil
	return err
}

func usageTimeWhere(bounds usageReadBounds) (string, []any) {
	const floor = " WHERE requested_at_ns >= ?"
	if bounds.hasTo {
		return floor + " AND requested_at_ns < ?", []any{bounds.fromNS, bounds.toNS}
	}
	return floor, []any{bounds.fromNS}
}

func scanUsageRecords(connection *sql.Conn, bounds usageReadBounds, filter usageFilter, visit func(storedUsageRecord)) error {
	where, args := usageTimeWhere(bounds)
	rows, err := connection.QueryContext(context.Background(), `SELECT payload FROM requests`+where+` ORDER BY requested_at_ns, sequence`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var value sql.RawBytes
	var record storedUsageRecord
	for rows.Next() {
		if err := rows.Scan(&value); err != nil {
			return err
		}
		record = storedUsageRecord{}
		if err := json.Unmarshal(value, &record); err != nil {
			return invalidRetentionData("decode stored usage record")
		}
		record.recoverProviderModel()
		if filter.matches(record) {
			visit(record)
		}
	}
	return rows.Err()
}

func (store *usageStore) ResetUsage() error {
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.db == nil {
		return errors.New("usage database is closed")
	}
	transaction, err := store.db.Begin()
	if err == nil {
		_, err = transaction.Exec(`DELETE FROM requests`)
	}
	if err == nil {
		_, err = transaction.Exec(`DELETE FROM minute_aggregates`)
	}
	if err == nil {
		_, err = transaction.Exec(`DELETE FROM route_activity`)
	}
	if err == nil {
		_, err = transaction.Exec(`UPDATE store_state SET next_sequence = 0, last_prune_day = NULL WHERE id = 1`)
	}
	if err != nil {
		if transaction != nil {
			_ = transaction.Rollback()
		}
		store.recordError(err)
		return err
	}
	if err := transaction.Commit(); err != nil {
		store.recordError(err)
		return err
	}
	store.clearError()
	return nil
}

func (store *usageStore) QueryPriceBook() (_ modelPriceBook, err error) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	if store.db == nil {
		return modelPriceBook{}, errors.New("usage database is closed")
	}
	return priceBookFromSQLite(store.db)
}

func (store *usageStore) SavePriceBook(request saveModelPricesRequest, now time.Time) (_ modelPriceBook, err error) {
	normalizedSettings, err := normalizePriceSyncSettings(request.SyncSettings)
	if err != nil {
		return modelPriceBook{}, err
	}
	normalizedPrices, err := normalizeModelPrices(request.Prices, now)
	if err != nil {
		return modelPriceBook{}, err
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	if store.db == nil {
		return modelPriceBook{}, errors.New("usage database is closed")
	}
	transaction, err := store.db.Begin()
	if err != nil {
		return modelPriceBook{}, err
	}
	current, err := priceBookFromSQLite(transaction)
	if err == nil && current.Revision != request.Revision {
		err = errPriceRevisionConflict
	}
	if err != nil {
		_ = transaction.Rollback()
		return modelPriceBook{}, err
	}
	for model, price := range normalizedPrices {
		if previous, exists := current.Prices[model]; exists && previous.Source == priceSourceModelsDev && sameBillablePrice(previous, price) {
			price.Source = previous.Source
			price.CatalogProvider = previous.CatalogProvider
			price.CatalogModel = previous.CatalogModel
			price.UpdatedAt = previous.UpdatedAt
		} else {
			price.Source = priceSourceManual
			price.CatalogProvider = ""
			price.CatalogModel = ""
			price.UpdatedAt = now.UTC()
		}
		normalizedPrices[model] = price
	}
	result := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: current.Revision + 1, Prices: normalizedPrices, SyncSettings: normalizedSettings, LastSync: current.LastSync}
	value, err := json.Marshal(result)
	if err == nil {
		_, err = transaction.Exec(`UPDATE store_state SET prices_json = ? WHERE id = 1`, value)
	}
	if err == nil {
		err = transaction.Commit()
	} else {
		_ = transaction.Rollback()
	}
	return result, err
}

func (store *usageStore) ApplyPriceSync(prices map[string]modelPrice, settings priceSyncSettings, metadata priceSyncMetadata, revision uint64) (_ modelPriceBook, err error) {
	now := time.Now().UTC()
	normalizedPrices, err := normalizeModelPrices(prices, now)
	if err != nil {
		return modelPriceBook{}, err
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	if store.db == nil {
		return modelPriceBook{}, errors.New("usage database is closed")
	}
	transaction, err := store.db.Begin()
	if err != nil {
		return modelPriceBook{}, err
	}
	current, err := priceBookFromSQLite(transaction)
	if err == nil && current.Revision != revision {
		err = errPriceRevisionConflict
	}
	if err != nil {
		_ = transaction.Rollback()
		return modelPriceBook{}, err
	}
	if current.Prices == nil {
		current.Prices = map[string]modelPrice{}
	}
	current.Prices, err = normalizeModelPrices(current.Prices, now)
	if err != nil {
		_ = transaction.Rollback()
		return modelPriceBook{}, err
	}
	existingByKey := make(map[string]string, len(current.Prices))
	for model := range current.Prices {
		existingByKey[routeKey(model)] = model
	}
	for model, price := range normalizedPrices {
		existingModel, exists := existingByKey[routeKey(model)]
		if exists && current.Prices[existingModel].Source == priceSourceManual {
			metadata.SkippedManual++
			continue
		}
		if exists {
			metadata.Updated++
			current.Prices[existingModel] = price
		} else {
			metadata.Created++
			existingByKey[routeKey(model)] = model
			current.Prices[model] = price
		}
	}
	current.Prices, err = normalizeModelPrices(current.Prices, now)
	if err != nil {
		_ = transaction.Rollback()
		return modelPriceBook{}, err
	}
	current.SchemaVersion = usageSchemaVersion
	current.Revision++
	current.SyncSettings = settings
	current.LastSync = &metadata
	result := current
	value, err := json.Marshal(current)
	if err == nil {
		_, err = transaction.Exec(`UPDATE store_state SET prices_json = ? WHERE id = 1`, value)
	}
	if err == nil {
		err = transaction.Commit()
	} else {
		_ = transaction.Rollback()
	}
	return result, err
}

func priceBookFromSQLite(reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (modelPriceBook, error) {
	book := emptyModelPriceBook()
	var raw []byte
	if err := reader.QueryRowContext(context.Background(), `SELECT prices_json FROM store_state WHERE id = 1`).Scan(&raw); err != nil {
		return modelPriceBook{}, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &book); err != nil {
			return modelPriceBook{}, invalidRetentionData("decode stored price book")
		}
	}
	if book.Prices == nil {
		book.Prices = map[string]modelPrice{}
	}
	return book, nil
}

func (store *usageStore) QueryPreferences() (_ dashboardPreferences, err error) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	stored := storedDashboardPreferences{dashboardPreferences: defaultDashboardPreferences()}
	if store.db == nil {
		return dashboardPreferences{}, errors.New("usage database is closed")
	}
	var raw []byte
	err = store.db.QueryRow(`SELECT preferences_json FROM store_state WHERE id = 1`).Scan(&raw)
	if err == nil && len(raw) > 0 {
		if err = json.Unmarshal(raw, &stored); err != nil {
			err = invalidRetentionData("decode stored dashboard preferences")
		}
	}
	if stored.GroupingVersion == 0 && stored.GroupDimension == "provider_model" {
		stored.GroupDimension = "router_model"
	}
	return stored.dashboardPreferences, err
}

func (store *usageStore) SavePreferences(input dashboardPreferences) (_ dashboardPreferences, err error) {
	preferences, err := normalizeDashboardPreferences(input)
	if err != nil {
		return dashboardPreferences{}, err
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	g := store.current.Load()
	defer func() { g.noteError(err) }()
	if store.db == nil {
		return dashboardPreferences{}, errors.New("usage database is closed")
	}
	value, err := json.Marshal(storedDashboardPreferences{dashboardPreferences: preferences, GroupingVersion: currentGroupingVersion})
	if err == nil {
		_, err = store.db.Exec(`UPDATE store_state SET preferences_json = ? WHERE id = 1`, value)
	}
	return preferences, err
}

func (store *usageStore) RetainedSince(now time.Time) time.Time {
	return usageRetentionCutoff(now)
}

const usageCorruptionWarning = "Usage storage failed integrity checks; reopen the store for verified recovery."

func (store *usageStore) LastError() string {
	g := store.current.Load()
	if g != nil && g.warning.Load() {
		return usageCorruptionWarning
	}
	store.errorMu.RLock()
	defer store.errorMu.RUnlock()
	if store.errorHandle != g {
		return ""
	}
	return store.lastError
}

func (store *usageStore) recordError(err error) {
	store.current.Load().noteError(err)
	store.recordTransientError(err)
}

func (store *usageStore) recordTransientError(err error) {
	if err == nil {
		return
	}
	store.errorMu.Lock()
	store.lastError = err.Error()
	store.errorHandle = store.current.Load()
	store.errorMu.Unlock()
}

func (store *usageStore) clearError() {
	store.errorMu.Lock()
	store.lastError = ""
	store.errorHandle = nil
	store.errorMu.Unlock()
}

func (store *usageStore) Close() error {
	store.transition.Lock()
	defer store.transition.Unlock()
	store.mu.Lock()
	gen := store.current.Swap(nil)
	database := store.db
	store.db = nil
	store.mu.Unlock()
	if gen != nil {
		return gen.release()
	}
	// Explicitly supplied standalone snapshot readers do not take ownership.
	if database != nil {
		return database.Close()
	}
	return nil
}
