package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

const (
	retentionScheduleTable   = "usage_retention_schedule"
	retentionScheduleColumns = "id INTEGER PRIMARY KEY CHECK(id=1), completed_utc_day TEXT NOT NULL"
	retentionScheduleDDL     = "CREATE TABLE IF NOT EXISTS " + retentionScheduleTable + " (" + retentionScheduleColumns + ")"
	retentionScheduleSuffix  = ".retention-schedule.lock"
	retentionScheduleRetry   = 30 * time.Second
)

var errRetentionScheduleBusy = errors.New("a scheduled retention pass is already running")

type retentionScheduleReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRetentionScheduleDay(ctx context.Context, reader retentionScheduleReader) (string, error) {
	rows, err := reader.QueryContext(ctx, "SELECT id,completed_utc_day FROM main."+retentionScheduleTable+" NOT INDEXED")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var id int64
	var raw any
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return "", err
		}
		return "", invalidRecoveryState("missing scheduled retention day")
	}
	if err = rows.Scan(&id, &raw); err != nil {
		return "", err
	}
	day, ok := raw.(string)
	if _, err = time.Parse(time.DateOnly, day); !ok || id != 1 || err != nil || rows.Next() {
		return "", invalidRecoveryState("invalid scheduled retention day")
	}
	return day, rows.Err()
}

func recordRetentionScheduleDay(tx *sql.Tx, day string) error {
	if _, err := tx.Exec(retentionScheduleDDL); err != nil {
		return err
	}
	_, err := tx.Exec("INSERT INTO main."+retentionScheduleTable+"(id,completed_utc_day) VALUES(1,?) "+
		"ON CONFLICT(id) DO UPDATE SET completed_utc_day=max(completed_utc_day,excluded.completed_utc_day)", day)
	return err
}

// The scheduled-only stable native lock serializes independent libraries
// without holding a SQLite writer transaction across retention batches. On
// supported SQLite aliases the canonical path/adjacent file set is shared;
// a distinct hard link is refused by the pool identity check. Only this
// scheduled path creates the lock. On-open catch-up never uses it.
func (p *retentionPass) runScheduled(ctx context.Context, path string, expected os.FileInfo) (retErr error) {
	started := false
	defer func() {
		if retErr != nil && !started && ctx.Err() == nil && !errors.Is(retErr, errRetentionScheduleBusy) {
			p.setPhase("schedule_admission")
			action := "inspect_and_retry"
			if retentionCorrupt(retErr) {
				action = "reopen_for_verification"
			}
			p.log("error", "failed", action, retErr)
		}
	}()
	verify := func() error {
		info, err := usageFileIdentity(path)
		if err != nil || expected == nil || !os.SameFile(info, expected) {
			return errors.Join(errUsageOwnerIdentity, err)
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verify(); err != nil {
		return err
	}
	guard, err := acquireStorageSidecar(path+retentionScheduleSuffix, false, 0, nil)
	if err != nil {
		// Only plain contention is silent. Close/identity/I/O failures
		// must retain their diagnostics rather than masquerade as busy.
		if err == errUsageOwnerBusy {
			return errRetentionScheduleBusy
		}
		if group, ok := err.(interface{ Unwrap() []error }); ok {
			if causes := group.Unwrap(); len(causes) == 1 && causes[0] == errUsageOwnerBusy {
				return errRetentionScheduleBusy
			}
		}
		return err
	}
	defer func() {
		if err := guard.Close(); err != nil {
			retErr = errors.Join(retErr, err)
			p.setPhase("schedule_release")
			p.log("error", "failed", "inspect_storage_io", err)
		}
	}()
	if err = verify(); err != nil {
		return err
	}

	// A retained v0.7.1 library also writes last_prune_day, but at its
	// configured retention window. That value cannot certify this pass.
	var typ, create string
	err = p.db.QueryRowContext(ctx, "SELECT type,sql FROM main.sqlite_schema WHERE name=?", retentionScheduleTable).Scan(&typ, &create)
	if err == nil {
		if _, known := supportedRecoveryCreate(retentionScheduleTable, create); typ != "table" || !known {
			return invalidRecoveryState("unrecognized scheduled retention table")
		}
		day, err := readRetentionScheduleDay(ctx, p.db)
		if err != nil {
			return err
		}
		if day >= p.now.Format(time.DateOnly) {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	p.scheduled = true
	started = true
	return p.execute(ctx)
}
