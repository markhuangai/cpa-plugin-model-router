package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

const recoveryPolicyVersion = 1

var errInvalidSQLiteHistory = errors.New("usage history requires verified recovery")
var errCriticalSQLiteState = errors.New("unrecognized or unreadable usage store state")
var errRecoveryIdentity = errors.New("usage store recovery identity is ambiguous")
var errRecoveryJournal = errors.New("unrecognized or ambiguous durable recovery journal")
var errRecoveryPrivacy = errors.New("usage store recovery file privacy cannot be verified")

// Only positive evidence of corruption warrants recovery. Never rebuild on
// busy, I/O, permissions, space, invalid metadata, or an uncertain write.
func isSQLiteCorruption(err error) bool {
	if err == nil {
		return false
	}
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		members := group.Unwrap()
		if len(members) == 0 {
			return false
		}
		for _, item := range members {
			if !isSQLiteCorruption(item) {
				return false
			}
		}
		return true
	}
	if err == errInvalidSQLiteHistory {
		return true
	}
	if inner := errors.Unwrap(err); inner != nil {
		return isSQLiteCorruption(inner)
	}
	if ptr, ok := err.(*sqlite3.Error); ok && ptr != nil {
		return ptr.Code == sqlite3.ErrCorrupt
	}
	var e sqlite3.Error
	return errors.As(err, &e) && e.Code == sqlite3.ErrCorrupt
}

// A live warning records evidence, not authority to retry or salvage.
// A joined operational error can veto every repair action without erasing
// an independently confirmed corruption cause for this open handle.
func hasSQLiteCorruptionEvidence(err error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range group.Unwrap() {
			if hasSQLiteCorruptionEvidence(cause) {
				return true
			}
		}
		return false
	}
	if cause := errors.Unwrap(err); cause != nil {
		return hasSQLiteCorruptionEvidence(cause)
	}
	return isSQLiteCorruption(err)
}

type recoverOp struct {
	id, generation             string
	start                      time.Time
	mu                         sync.Mutex
	phase, durablePhase, table string
	progress                   time.Time
	attempt                    int
	batches                    uint64
	checkpoint                 func(string) error // injected by disposable interruption tests only

	// Fixture-only configuration of a newly initialized stage. Normal
	// recovery leaves this nil; it never receives the source database.
	beforeStageCopy func(*sql.DB) error
	offline         *offlineRecoveryIntent
}

func (op *recoverOp) set(phase, table string) {
	op.mu.Lock()
	op.phase = phase
	op.table = table
	op.progress = time.Now()
	op.mu.Unlock()
}
func (op *recoverOp) durable(phase string) {
	op.mu.Lock()
	op.phase, op.durablePhase, op.table, op.progress = phase, phase, "", time.Now()
	op.mu.Unlock()
}
func (op *recoverOp) tick() { op.mu.Lock(); op.progress = time.Now(); op.mu.Unlock() }
func (op *recoverOp) batchDone() {
	op.mu.Lock()
	op.progress = time.Now()
	op.batches++
	op.mu.Unlock()
}
func (op *recoverOp) after(point string) error {
	if op.checkpoint != nil {
		return op.checkpoint(point)
	}
	return nil
}
func (op *recoverOp) log(level, event, outcome string, extra map[string]any) {
	op.mu.Lock()
	f := map[string]any{"operation_id": op.id, "store_generation": op.generation, "phase": op.phase, "durable_phase": op.durablePhase, "attempt": op.attempt, "elapsed_ms": time.Since(op.start).Milliseconds(), "outcome": outcome, "policy_version": recoveryPolicyVersion, "completed_batches": op.batches}
	if op.table != "" {
		f["table"] = op.table
	}
	op.mu.Unlock()
	for k, v := range extra {
		f[k] = v
	}
	logModelRouterEvent("", level, "model_router."+event, f)
}
func recoveryCause(err error) map[string]any {
	f := diagnosticErrorFields(err)
	if _, ok := f["cause"]; !ok {
		f["cause"] = "io_or_validation"
	}
	if _, ok := f["next_action"]; !ok {
		f["next_action"] = "preserve_files_and_inspect_store"
	}
	var e sqlite3.Error
	if errors.Is(err, errRecoveryBareMode) {
		f["cause"], f["next_action"] = "unverified_offline_journal", "preserve_files_and_prepare_separate_rollback_copy"
	} else if errors.As(err, &e) {
		f["sqlite_code"] = int(e.Code)
		f["sqlite_extended_code"] = int(e.ExtendedCode)
		switch e.Code {
		case sqlite3.ErrBusy, sqlite3.ErrLocked:
			f["cause"] = "busy"
			f["next_action"] = "stop_other_writer_then_retry"
		case sqlite3.ErrFull:
			f["cause"] = "disk_full"
			f["next_action"] = "add_free_space_then_retry"
		case sqlite3.ErrCorrupt:
			f["cause"] = "sqlite_corrupt"
		case sqlite3.ErrPerm, sqlite3.ErrReadonly:
			f["cause"] = "permission_denied"
		case sqlite3.ErrIoErr:
			f["cause"] = "io_failure"
		}
	} else if errors.Is(err, errRecoveryOfflineRequired) {
		f["cause"], f["next_action"] = "unproven_offline_maintenance", "authorize_recovery_of_an_isolated_complete_copy"
	} else if errors.Is(err, errRecoveryPrivacy) {
		f["cause"], f["next_action"] = "unverified_file_privacy", "restrict_store_acl_before_retry"
	} else if errors.Is(err, os.ErrPermission) {
		f["cause"] = "permission_denied"
	} else if errors.Is(err, errCriticalSQLiteState) {
		f["cause"], f["next_action"] = "critical_state", "preserve_files_and_inspect_store"
	} else if errors.Is(err, errRecoveryJournal) {
		f["cause"], f["next_action"] = "ambiguous_recovery_journal", "preserve_files_and_review_recovery_journal"
	} else if errors.Is(err, errRecoveryIdentity) {
		f["cause"], f["next_action"] = "ambiguous_file_identity", "preserve_files_and_inspect_store"
	}
	return f
}
func (op *recoverOp) watch() func() { return op.watchEvent("storage.recovery") }

func (op *recoverOp) watchEvent(event string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				op.mu.Lock()
				stalled := time.Since(op.progress) >= 30*time.Second
				op.mu.Unlock()
				if stalled {
					op.log("warn", event, "stalled", map[string]any{"next_action": "check_storage_capacity_and_io"})
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

// Inspect all unmarked existing SQLite stores without moving raw files.
// An older library can be alive even with no WAL/SHM, and can attach later
// after a one-time lock probe. Ordinary SQLite writes remain available.
var errRecoveryOfflineRequired = errors.New("SQLite replacement requires an explicitly authorized isolated copy")

func openSharedVerifiedUsage(path, operation string, boundary *bool) (db *sql.DB, resultErr error) {
	op := &recoverOp{id: operation, generation: operation, start: time.Now(), attempt: 1}
	op.durable("none")
	op.set("inspect_shared", "")
	stop := op.watch()
	defer stop()
	op.log("info", "storage.open", "started", nil)
	defer func() {
		if resultErr != nil {
			op.log("error", "storage.open", "blocked", recoveryCause(resultErr))
			resultErr = &reportedStorageOpen{id: op.id, err: resultErr}
		}
	}()
	if _, err := usageFileIdentity(path); err != nil {
		return nil, err
	}
	if _, err := inspectRecoverySidecars(path); err != nil {
		return nil, err
	}
	if err := rejectSQLiteMigrationArtifacts(path); err != nil {
		return nil, err
	}
	var pending, candidate bool
	var activityUpdate sharedActivityUpdate
	var mode string
	err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
		if err := tx.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if !strings.EqualFold(mode, "wal") && !strings.EqualFold(mode, "delete") {
			return errRecoveryOfflineRequired
		}
		schema, state, err := readRecoveryLayout(tx)
		if err != nil {
			return err
		}
		pending = state.Policy < recoveryPolicyVersion
		bad, err := recoveryChecks(tx)
		if err != nil {
			return err
		}
		if bad {
			return errors.Join(errInvalidSQLiteHistory, errRecoveryOfflineRequired)
		}
		activityUpdate, err = sharedActivityUpdateFor(schema, pending)
		if err != nil {
			return err
		}
		if boundary != nil && strings.EqualFold(mode, "wal") && legacyBoundaryLayout(schema) {
			candidate, err = probeLegacyBoundary(tx, state.Sequence)
			if err != nil {
				return err
			}
			if candidate {
				// Do not perform the ordinary aggregate scan and then a second
				// logical walk. The candidate must pass exact streaming validation
				// on the later single read/write SQLite snapshot.
				return nil
			}
		}
		walk := newRecoveryWalk(state, schema, nil, 0, op)
		if err := walk.run(tx); err != nil {
			return err
		}
		if walk.correctedRequests != 0 || walk.loss.hasDamage() || !walk.consistentTotals() {
			return errors.Join(errInvalidSQLiteHistory, errRecoveryOfflineRequired)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	db, err = openExistingUsagePool(path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err == nil {
		err = chmodSQLiteSidecars(path)
	}
	if err != nil {
		return nil, errors.Join(err, closeRecoveryDB(db))
	}
	if strings.EqualFold(mode, "delete") {
		// As in v0.7.1, serve in WAL. Let SQLite arbitrate a healthy older
		// rollback-mode store's transition, without moving the original.
		if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err == nil && !strings.EqualFold(mode, "wal") {
			err = errUsageOwnerBusy
		}
		if err != nil {
			return nil, errors.Join(err, closeRecoveryDB(db))
		}
	}
	if activityUpdate != sharedActivityCurrent {
		if err = applySharedActivityUpdate(db, activityUpdate); err != nil {
			return nil, errors.Join(err, closeRecoveryDB(db))
		}
	}
	if candidate {
		// R8's normal additive index is a separate schema operation. It
		// may survive a later exact-validation failure, with no usage edit.
		*boundary = true
		op.log("info", "storage.open", "legacy_boundary_candidate", map[string]any{"next_action": "verify_derived_history"})
		return db, nil
	}
	outcome, action := "healthy_wal_overlap", "none"
	if pending {
		outcome, action = "compaction_deferred", "authorize_recovery_of_an_isolated_complete_copy"
	}
	op.log("info", "storage.open", outcome, map[string]any{"source_integrity": "ok", "current_policy": !pending, "next_action": action})
	return db, nil
}

// A production caller must either be creating a missing store or hold the
// explicit offline copy authorization under the exclusive per-file guard.
func openUsageDatabase(path, operation string, offline *offlineRecoveryIntent, onlyNew bool) (*sql.DB, error) {
	return openVerifiedUsageDatabaseWithIntent(path, time.Now().UTC(), nil, operation, nil, offline, onlyNew)
}

func openVerifiedUsageDatabaseWithIntent(path string, now time.Time, checkpoint func(string) error, generation string, beforeStageCopy func(*sql.DB) error, offline *offlineRecoveryIntent, onlyNew bool) (db *sql.DB, retErr error) {
	id := rand.Text()
	if generation == "" {
		generation = id
	}
	op := &recoverOp{id: id, generation: generation, start: time.Now(), attempt: 1, checkpoint: checkpoint, beforeStageCopy: beforeStageCopy, offline: offline}
	marker, err := readRecoveryMarker(path)
	op.durable("none")
	if marker != nil {
		op.id = marker.ID
		op.attempt++
		op.durable(marker.Phase)
	}
	op.set("admission", "")
	stop := op.watch()
	defer stop()
	op.log("info", "storage.open", "started", nil)
	defer func() {
		if retErr != nil {
			op.log("error", "storage.open", "blocked", recoveryCause(retErr))
			retErr = &reportedStorageOpen{id: op.id, err: retErr}
		} else {
			op.log("info", "storage.open", "verified", nil)
		}
	}()
	if err != nil {
		return nil, err
	}
	if onlyNew {
		if marker != nil {
			return nil, errRecoveryOfflineRequired
		}
		if err = absentRecoveryFile(path); err != nil {
			return nil, errRecoveryOfflineRequired
		}
	}
	if offline != nil || marker != nil && marker.IsolatedCopy {
		if err = rejectSQLiteMigrationArtifacts(path); err != nil {
			return nil, err
		}
	}
	if offline != nil {
		op.set("check_offline_authority", "")
		if marker != nil {
			if !offline.matches(marker.Original) {
				return nil, errRecoveryIdentity
			}
		} else if err = checkOfflineWriter(path, false, offline.WAL != "", offline.matches); err != nil {
			return nil, err
		}
		op.set("admission", "")
	}
	if marker != nil {
		if marker.IsolatedCopy && marker.Phase != "ready" {
			op.set("check_offline_resume", "")
			if err = checkOfflineResumeWriter(path, marker); err != nil {
				return nil, err
			}
		}
		if err = finishUsageRecovery(path, marker, op); err != nil {
			return nil, err
		}
		return openVerifiedUsageForWrites(path, op)
	}
	previouslyUsed, err := inspectRecoverySidecars(path)
	if err != nil {
		return nil, err
	}
	kind := usageDatabaseMissing
	if onlyNew {
		if err = rejectSQLiteMigrationArtifacts(path); err != nil {
			return nil, err
		}
		if err = absentRecoveryFile(path + ".bbolt-v1.bak"); err != nil {
			return nil, err
		}
	} else if offline != nil {
		// Do not change the authorized bytes before beginUsageRecovery joins
		// the exact digest. A bbolt transition is a separate migration.
		kind, err = usageDatabaseKind(path)
	} else {
		kind, err = prepareUsageDatabase(path)
	}
	if err != nil {
		return nil, err
	}
	if kind == usageDatabaseMissing {
		if previouslyUsed {
			return nil, fmt.Errorf("%w: primary missing after an earlier verified recovery", errRecoveryIdentity)
		}
		// Never let sqlite create a primary next to a stranded WAL/SHM.
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Lstat(path + suffix); err == nil {
				return nil, errRecoveryIdentity
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
		db, err := openSQLiteDatabase(path, "WAL")
		if err != nil {
			return nil, err
		}
		if _, err = db.Exec("UPDATE store_state SET retention_policy_version=? WHERE id=1", recoveryPolicyVersion); err != nil {
			return nil, errors.Join(err, closeRecoveryDB(db))
		}
		if err = syncParentDirectory(path); err != nil {
			return nil, errors.Join(err, closeRecoveryDB(db))
		}
		return db, nil
	}
	if kind != usageDatabaseSQLite {
		return nil, errCriticalSQLiteState
	}
	op.set("inspect", "")
	var damaged, upgrade bool
	err = withRecoverySnapshot(path, func(tx *sql.Tx) error {
		schema, state, e := readRecoverySourceLayout(tx, offline != nil)
		if e != nil {
			return e
		}
		upgrade = state.Policy < recoveryPolicyVersion
		bad, e := recoveryChecks(tx)
		if e != nil {
			return e
		}
		status := "ok"
		if bad {
			status = "damaged"
		}
		op.log("info", "storage.open", "source_integrity_checked", map[string]any{"source_integrity": status, "current_policy": !upgrade})
		damaged = bad || !upgrade && !supportedRecoveryLayout(schema) || len(missingRecoveryHistory(schema)) != 0 ||
			len(missingRecoveryIndexes(schema, state.Policy)) != 0
		// Pending/physically damaged sources receive a complete table walk
		// during stage creation. Healthy current opens never write a stage.
		if !upgrade && !damaged {
			walk := newRecoveryWalk(state, schema, nil, 0, op)
			if e = walk.run(tx); e != nil {
				return e
			}
			damaged = walk.correctedRequests != 0 || walk.loss.hasDamage() || !walk.consistentTotals()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if upgrade || damaged {
		marker, err = beginUsageRecovery(path, usageRetentionCutoff(now).UnixNano(), damaged, op)
		if err != nil {
			return nil, err
		}
		if err = finishUsageRecovery(path, marker, op); err != nil {
			return nil, err
		}
	}
	if op.offline != nil {
		if err = op.offline.consume(path); err != nil {
			return nil, err
		}
	}
	return openVerifiedUsageForWrites(path, op)
}

// At a genuine cold open only, no other serving SQLite participant remains.
// Never use this path for an overlapping legacy or current WAL. Retire them after verification, without
// rebuilding healthy history merely because a valid clock value is skewed.
func openVerifiedUsageForWrites(path string, op *recoverOp) (*sql.DB, error) {
	db, err := openSQLiteDatabase(path, "WAL")
	if err != nil {
		return nil, err
	}
	op.set("retire_previous_leases", "route_activity_owners")
	result, err := db.Exec("DELETE FROM route_activity_owners")
	if err != nil {
		return nil, errors.Join(err, closeRecoveryDB(db))
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, errors.Join(err, closeRecoveryDB(db))
	}
	if count != 0 {
		op.log("info", "storage.open", "historical_leases_retired", map[string]any{"retired_leases": count})
	}
	return db, nil
}

func closeRecoveryDB(db *sql.DB) error {
	if err := db.Close(); err != nil {
		return errors.Join(errUsageOwnerClose, err)
	}
	return nil
}
func withRecoverySnapshot(path string, fn func(*sql.Tx) error) error {
	return withRecoverySnapshotDSN(sqliteReadOnlyDSN(path), fn)
}

func withRecoverySnapshotDSN(dsn string, fn func(*sql.Tx) error) (ret error) {
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() { ret = errors.Join(ret, closeRecoveryDB(db)) }()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if e := conn.Close(); e != nil {
			ret = errors.Join(ret, errUsageOwnerClose, e)
		}
	}()
	if _, err = conn.ExecContext(ctx, "PRAGMA trusted_schema=OFF"); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	// Every caller opens mode=ro. There is no write to publish: committing
	// can re-report corruption already classified by the diagnostic read.
	// An unsuccessful rollback is a separate operational failure, not
	// authority to repair or migrate, even if SQLite reports corruption.
	defer func() {
		if e := tx.Rollback(); e != nil {
			ret = errors.Join(ret, errUsageOwnerClose, e)
		}
	}()
	return fn(tx)
}

// PRAGMA results can span multiple rows and may end with an error. A
// corruption result in one check must not hide an operational error in the other.
func recoveryChecks(tx *sql.Tx) (bool, error) {
	return recoveryChecksContext(context.Background(), tx)
}

func recoveryChecksContext(ctx context.Context, tx *sql.Tx) (bool, error) {
	bad := false
	for _, q := range []string{"PRAGMA integrity_check", "PRAGMA foreign_key_check"} {
		rows, err := tx.QueryContext(ctx, q)
		if err != nil {
			if isSQLiteCorruption(err) {
				bad = true
				continue
			}
			return false, err
		}
		count := 0
		for rows.Next() {
			count++
			if q == "PRAGMA integrity_check" {
				var msg string
				if err = rows.Scan(&msg); err != nil {
					break
				}
				if !strings.EqualFold(msg, "ok") {
					bad = true
				}
			} else {
				bad = true
				var t, p string
				var row any
				var n int
				if err = rows.Scan(&t, &row, &p, &n); err != nil {
					break
				}
			}
		}
		if count == 0 && q == "PRAGMA integrity_check" {
			bad = true
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if err != nil {
			if isSQLiteCorruption(err) {
				bad = true
				continue
			}
			return false, err
		}
	}
	return bad, nil
}

func invalidRecoveryState(part string) error {
	return fmt.Errorf("%w: %s", errCriticalSQLiteState, part)
}
