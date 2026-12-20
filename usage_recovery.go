package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"time"

	"github.com/mattn/go-sqlite3"
)

const recoveryPolicyVersion = 1

var errInvalidSQLiteHistory = errors.New("usage history requires verified recovery")
var errCriticalSQLiteState = errors.New("unrecognized or unreadable usage store state")
var errRecoveryIdentity = errors.New("usage store recovery identity is ambiguous")
var errRecoveryJournal = errors.New("unrecognized or ambiguous durable recovery journal")
var errRecoveryPrivacy = errors.New("usage store recovery file privacy cannot be verified")

// A joined close or I/O failure must veto an otherwise safe retry or format handoff.
func onlyStorageErrors(err, sentinel error, codes ...sqlite3.ErrNo) bool {
	if err == nil {
		return false
	}
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		children := group.Unwrap()
		for _, child := range children {
			if !onlyStorageErrors(child, sentinel, codes...) {
				return false
			}
		}
		return len(children) > 0
	}
	if inner := errors.Unwrap(err); inner != nil {
		return onlyStorageErrors(inner, sentinel, codes...)
	}
	switch e := err.(type) {
	case sqlite3.Error:
		return slices.Contains(codes, e.Code)
	case *sqlite3.Error:
		return e != nil && slices.Contains(codes, e.Code)
	}
	return err == sentinel
}
func isSQLiteCorruption(err error) bool {
	return onlyStorageErrors(err, errInvalidSQLiteHistory, sqlite3.ErrCorrupt)
}
func needsLegacyImport(err error) bool { return onlyStorageErrors(err, errLegacyImport) }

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
	return isSQLiteCorruption(err) || sqliteNotDatabase(err)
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
	if errors.As(err, &e) {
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
		f["cause"], f["next_action"] = "unsafe_store", "preserve_files_and_inspect_store"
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

var errLegacyImport = errors.New("legacy SQLite import required")
var errRecoveryOfflineRequired = errors.New("usage database cannot be safely opened")

func openVerifiedUsage(path, operation string) (db *sql.DB, resultErr error) {
	start := time.Now()
	logOpen := func(level, outcome string, fields map[string]any) {
		fields["operation_id"], fields["store_generation"] = operation, operation
		fields["phase"], fields["durable_phase"], fields["attempt"] = "inspect", "none", 1
		fields["elapsed_ms"], fields["outcome"], fields["policy_version"] = time.Since(start).Milliseconds(), outcome, recoveryPolicyVersion
		logModelRouterEvent("", level, "model_router.storage.open", fields)
	}
	logOpen("info", "started", map[string]any{})
	timer := time.AfterFunc(30*time.Second, func() { logOpen("warn", "stalled", map[string]any{"next_action": "check_storage_capacity_and_io"}) })
	defer timer.Stop()
	defer func() {
		if resultErr != nil && !needsLegacyImport(resultErr) {
			logOpen("error", "blocked", recoveryCause(resultErr))
			resultErr = &reportedStorageOpen{id: operation, err: resultErr}
		}
	}()
	if _, err := usageFileIdentity(path); err != nil {
		return nil, err
	}
	if _, err := sqliteAdmissionSidecars(path); err != nil {
		return nil, err
	}
	if err := rejectSQLiteMigrationArtifacts(path); err != nil {
		return nil, err
	}
	var pending bool
	var mode string
	err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
		if err := tx.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if !strings.EqualFold(mode, "wal") && !strings.EqualFold(mode, "delete") {
			return errRecoveryOfflineRequired
		}
		state, err := readCurrentState(tx)
		if err != nil {
			return err
		}
		pending = state.Policy < recoveryPolicyVersion
		var result string
		if err := tx.QueryRow("PRAGMA quick_check(1)").Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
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
	logOpen("info", "ready", map[string]any{"source_integrity": "ok", "current_policy": !pending, "next_action": "none"})
	return db, nil
}

func createUsageDatabase(path string) (*sql.DB, error) {
	if err := rejectSQLiteMigrationArtifacts(path); err != nil {
		return nil, err
	}
	if err := absentRecoveryFile(path + ".bbolt-v1.bak"); err != nil {
		return nil, err
	}
	if err := rejectRecoverySidecars(path); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	created, statErr := file.Stat()
	if err = errors.Join(statErr, file.Close()); err != nil {
		return nil, err
	}
	db, err := openSQLiteDatabase(path, "WAL")
	if err == nil {
		_, err = db.Exec("UPDATE store_state SET retention_policy_version=? WHERE id=1", recoveryPolicyVersion)
		if err == nil {
			err = syncParentDirectory(path)
		}
		if err == nil {
			return db, nil
		}
		err = errors.Join(err, closeRecoveryDB(db))
	}
	if errors.Is(err, errUsageOwnerClose) {
		return nil, err
	}
	if check := errors.Join(sameLegacyFile(path, created), rejectRecoverySidecars(path)); check != nil {
		return nil, errors.Join(err, check)
	}
	return nil, errors.Join(err, removeSynced(path))
}

func sqliteNotDatabase(err error) bool { return onlyStorageErrors(err, nil, sqlite3.ErrNotADB) }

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
func invalidRecoveryState(part string) error {
	return fmt.Errorf("%w: %s", errCriticalSQLiteState, part)
}
