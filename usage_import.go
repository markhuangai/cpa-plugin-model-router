package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

type usageImport struct {
	ID, Source, Destination, CaptureID  string
	SourceID, SnapshotID, DestinationID string
	Snapshot, Sealed                    recoveryFile
	Reference, Checked                  time.Time
	Settings                            string
	Sequence                            int64
	Revision                            uint64
	Retained, Expired, Unfinished       int64
	Tables                              map[string]recoveryDigest
	Skipped                             map[string]int64 `json:",omitempty"`
}

func (m *usageImport) snapshot() string {
	return filepath.Join(upgradeDirectory(m.Source), m.CaptureID, "snapshot.db")
}

func checkImportCapacity(source string, copies uint64) error {
	var bytes uint64
	for _, s := range []string{"", "-wal"} {
		info, err := usageFileIdentity(source + s)
		if s != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		bytes += uint64(info.Size())
	}
	free, err := upgradeFreeBytes(filepath.Dir(source))
	if err != nil {
		return err
	}
	const reserve = 16 << 20
	if free < reserve || bytes > (free-reserve)/copies {
		return sqlite3.Error{Code: sqlite3.ErrFull, ExtendedCode: sqlite3.ErrNoExtended(sqlite3.ErrFull)}
	}
	return nil
}

func privateImportID(path string) (string, error) {
	info, err := usageFileIdentity(path)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", errRecoveryPrivacy
	}
	if err = verifyRecoveryPrivateAccess(path, false); err != nil {
		return "", err
	}
	return upgradeFileID(path, info)
}

func writeUpgradeReceipt(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err = restrictNewRecoveryMarker(tmp); err == nil {
		err = json.NewEncoder(f).Encode(value)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if _, err = privateImportID(tmp); err != nil {
		return err
	}
	if err = renameLegacyNoReplace(tmp, path); err != nil {
		return err
	}
	return syncParentDirectory(path)
}

func (m *usageImport) checkDestination() error {
	if err := privateRecoveryDir(upgradeDirectory(m.Source)); err != nil {
		return err
	}
	if err := privateRecoveryDir(filepath.Dir(m.snapshot())); err != nil {
		return err
	}
	info, err := usageFileIdentity(m.Source)
	if err != nil {
		return err
	}
	id, err := upgradeFileID(m.Source, info)
	if err != nil || id != m.SourceID {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return checkImportFile(m.Destination, m.DestinationID, false)
}

func checkImportFile(path, want string, snapshot bool) error {
	sidecars, err := sqliteAdmissionSidecars(path)
	if err != nil {
		return err
	}
	for i, suffix := range []string{"-wal", "-shm"} {
		if sidecars[i] != nil {
			if _, err = privateImportID(path + suffix); err != nil {
				return err
			}
			if snapshot && i == 0 && sidecars[i].Size() != 0 {
				return errRecoveryIdentity
			}
		}
	}
	got, err := privateImportID(path)
	if err != nil || got != want {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return nil
}

func (m *usageImport) checkFiles() error {
	if err := m.checkDestination(); err != nil {
		return err
	}
	return checkImportFile(m.snapshot(), m.SnapshotID, true)
}

func (u *usageUpgrade) buildImport(ctx context.Context, snapshot string, reference time.Time, generation string, attempt int) (*usageImport, error) {
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return nil, err
	}
	if err = verifySnapshotIdentity(source, u.original); err != nil {
		return nil, err
	}
	m := &usageImport{ID: generation, Source: source, Reference: reference.UTC()}
	m.CaptureID = filepath.Base(filepath.Dir(snapshot))
	if !validRecoveryID(m.CaptureID) || !validRecoveryID(m.ID) || snapshot != m.snapshot() {
		return nil, errRecoveryIdentity
	}
	if err = privateRecoveryDir(filepath.Dir(snapshot)); err != nil {
		return nil, err
	}
	if m.SourceID, err = upgradeFileID(source, u.original); err != nil {
		return nil, err
	}
	if m.SnapshotID, err = privateImportID(snapshot); err != nil || m.SnapshotID == m.SourceID {
		return nil, errors.Join(errUsageOwnerIdentity, err)
	}
	if m.Snapshot, err = recoveryFingerprint(snapshot); err != nil || !m.Snapshot.Present {
		return nil, errors.Join(errRecoveryIdentity, err)
	}
	if err = checkImportCapacity(snapshot, 3); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	m.Destination = source + "." + m.Reference.Format("20060102") + "." + m.ID + ".db"
	for _, suffix := range []string{"-wal", "-shm", "-journal", usageLockSuffix, offlineRecoverySuffix, ".recovery-v1.json"} {
		if err = absentRecoveryFile(m.Destination + suffix); err != nil {
			return nil, err
		}
	}
	if err = rejectSQLiteMigrationArtifacts(m.Destination); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(m.Destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	created, err := f.Stat()
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if err = verifySnapshotIdentity(m.Destination, created); err != nil {
		return nil, err
	}
	if err = restrictNewRecoveryMarker(m.Destination); err != nil {
		return nil, err
	}
	if m.DestinationID, err = privateImportID(m.Destination); err != nil {
		return nil, err
	}
	if err = syncParentDirectory(m.Destination); err != nil {
		return nil, err
	}
	op := &recoverOp{id: u.id, generation: m.ID, start: time.Now(), attempt: attempt}
	op.durable("copy")
	defer func() {
		if err != nil {
			fields := m.counts()
			for k, v := range recoveryCause(err) {
				fields[k] = v
			}
			fields["next_action"] = "preserve_files_and_check_migration"
			level := "error"
			if errors.Is(err, context.Canceled) {
				level = "info"
				fields["cause"] = "cancelled"
			}
			op.log(level, "storage.migration", "blocked", fields)
		}
	}()
	stop := op.watchEvent("storage.migration")
	defer stop()
	if err = m.checkFiles(); err != nil {
		return nil, err
	}
	if err = requireBareRecoveryMain(m.Destination); err != nil {
		return nil, err
	}
	db, err := openSQLiteDatabase(m.Destination, "WAL")
	if err != nil {
		return nil, err
	}
	err = m.copy(ctx, db, op)
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return nil, err
	}
	op.set("verify", "")
	op.log("info", "storage.migration", "started", m.counts())
	if err = m.recheck(ctx, op, time.Now().UTC()); err != nil {
		return nil, err
	}
	if err = syncFile(m.Destination); err != nil {
		return nil, err
	}
	if err = syncParentDirectory(m.Destination); err != nil {
		return nil, err
	}
	if m.Sealed, err = recoveryFingerprint(m.Destination); err != nil || !m.Sealed.Present {
		return nil, errors.Join(errRecoveryIdentity, err)
	}
	if err = m.checkFiles(); err != nil {
		return nil, err
	}
	if err = matchesRecoveryFile(snapshot, m.Snapshot); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	op.durable("verify")
	if len(m.Skipped) > 0 {
		op.log("warn", "storage.migration", "skipped_invalid_history", m.counts())
	}
	op.log("info", "storage.migration", "verified", m.counts())
	return m, nil
}

func (m *usageImport) counts() map[string]any {
	at := m.Reference
	if !m.Checked.IsZero() {
		at = m.Checked
	}
	return map[string]any{
		"cutoff_ns": usageRetentionCutoff(at).UnixNano(), "retained_requests": m.Retained, "expired_requests": m.Expired,
		"omitted_unfinished": m.Unfinished, "skipped_history": m.Skipped, "sequence": m.Sequence, "price_revision": m.Revision,
		"tracking": false, "editable": false, "source_generation": "legacy", "destination_generation": m.ID,
	}
}

func checkImportWriter(ctx context.Context, db *sql.DB) error {
	var mode string
	var synchronous, keys int
	if err := db.QueryRowContext(ctx, "SELECT journal_mode,synchronous,foreign_keys FROM pragma_journal_mode,pragma_synchronous,pragma_foreign_keys").Scan(&mode, &synchronous, &keys); err != nil {
		return err
	}
	if mode != "wal" || synchronous != 2 || keys != 1 {
		return errRecoveryIdentity
	}
	return nil
}

func validateImportDB(ctx context.Context, tx *sql.Tx, source bool) (recoveryState, error) {
	schema, state, err := readRecoveryLayout(tx)
	if err != nil {
		return state, err
	}
	if source != schema["released_state_before_policy"] || !source && (!schema["policy"] || state.Policy != recoveryPolicyVersion) {
		return state, errInvalidSQLiteHistory
	}
	// Dangling history links can be discarded only on the detached source.
	if source {
		bad, err := checkSQLite(ctx, tx, "PRAGMA integrity_check")
		if err != nil {
			return state, err
		}
		if bad {
			return state, errInvalidSQLiteHistory
		}
		return state, nil
	}
	bad, err := recoveryChecksContext(ctx, tx)
	if err != nil {
		return state, err
	}
	if bad {
		return state, errInvalidSQLiteHistory
	}
	return state, verifyImportedMinutes(ctx, tx, state.Sequence)
}

func (m *usageImport) copy(ctx context.Context, db *sql.DB, op *recoverOp) error {
	if err := checkImportWriter(ctx, db); err != nil {
		return err
	}
	return withRecoverySnapshot(m.snapshot(), func(tx *sql.Tx) error {
		state, err := validateImportDB(ctx, tx, true)
		if err != nil {
			return err
		}
		m.Sequence, m.Revision, m.Settings = state.Sequence, state.Revision, state.digest()
		if err = state.write(db); err != nil {
			return err
		}
		op.set("copy", "")
		op.log("info", "storage.migration", "started", m.counts())
		_, err = m.scan(ctx, tx, db, op, m.Reference)
		return err
	})
}

type importTable struct{ name, columns, parents string }

// The source transaction is read-only. Its temporary table records only
// rejected parents, keeping the amount of Go memory independent of history size.
const activityParent = `CASE
 WHEN NOT EXISTS (SELECT 1 FROM route_activity WHERE id=operation_id)
 OR EXISTS (SELECT 1 FROM temp.rejected WHERE kind='route_activity' AND key=operation_id) THEN 'orphan'
 WHEN EXISTS (SELECT 1 FROM route_activity WHERE id=operation_id AND (finish_ns IS NULL OR start_ns<?1)) THEN 'excluded'
 ELSE '' END`

var importTables = []importTable{
	{"requests", "sequence,requested_at_ns,payload", ""},
	{"route_activity", "id,owner_id,start_ns,finish_ns,route,stream,outcome", ""},
	{"route_activity_events", "operation_id,ordinal,payload", activityParent},
	{"route_activity_usage", "operation_id,attempt,sequence", `CASE
 WHEN NOT EXISTS (SELECT 1 FROM requests r WHERE r.sequence=route_activity_usage.sequence)
 OR EXISTS (SELECT 1 FROM temp.rejected WHERE kind='requests' AND key=route_activity_usage.sequence) THEN 'orphan'
 WHEN EXISTS (SELECT 1 FROM requests r WHERE r.sequence=route_activity_usage.sequence AND requested_at_ns<?1) THEN 'excluded'
 ELSE ` + activityParent + ` END`},
}

func (m *usageImport) acceptRow(ctx context.Context, tx *sql.Tx, table string, v []any, parent string, cutoff int64) (bool, error) {
	valid := false
	switch table {
	case "requests":
		seq, _ := v[0].(int64)
		if seq > m.Sequence {
			return false, errInvalidSQLiteHistory
		}
		_, valid = historyRequest(v, m.Sequence)
		stamp, _ := v[1].(int64)
		if valid && stamp < cutoff {
			m.Expired++
			return false, nil
		}
	case "route_activity":
		valid = validActivity(v)
		if valid && v[3] == nil {
			m.Unfinished++
			return false, nil
		}
		if valid && v[2].(int64) < cutoff {
			return false, nil
		}
	case "route_activity_events":
		valid = validActivityEvent(v)
	case "route_activity_usage":
		valid = validActivityLink(v)
	}
	if !valid {
		m.Skipped[table]++
		if (table == "requests" || table == "route_activity") && v[0] != nil {
			_, err := tx.ExecContext(ctx, "INSERT INTO temp.rejected VALUES(?,?)", table, v[0])
			return false, err
		}
		return false, nil
	}
	if parent == "orphan" {
		m.Skipped["orphan_"+table]++
	}
	return parent == "", nil
}

func (m *usageImport) scan(ctx context.Context, tx *sql.Tx, dst *sql.DB, op *recoverOp, at time.Time) (map[string]recoveryDigest, error) {
	tables := make(map[string]recoveryDigest)
	var cutoff int64
	if !at.IsZero() {
		cutoff = usageRetentionCutoff(at).UnixNano()
		m.Skipped = make(map[string]int64)
		m.Expired, m.Unfinished = 0, 0
		if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE rejected(kind TEXT,key,PRIMARY KEY(kind,key)) WITHOUT ROWID"); err != nil {
			return nil, err
		}
	}
	tablesToScan := importTables
	if !at.IsZero() {
		var activity bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='route_activity')").Scan(&activity); err != nil {
			return nil, err
		}
		if !activity {
			tablesToScan = importTables[:1]
		}
	}
	for _, spec := range tablesToScan {
		columns := spec.columns
		var args []any
		if !at.IsZero() && spec.parents != "" {
			columns += "," + spec.parents
			args = append(args, cutoff)
		}
		query := "SELECT " + columns + " FROM " + spec.name
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		digest, err := m.scanTable(ctx, tx, rows, dst, op, spec, at)
		if err = errors.Join(err, rows.Close()); err != nil {
			return nil, err
		}
		tables[spec.name] = digest
	}
	return tables, nil
}

func (m *usageImport) scanTable(ctx context.Context, tx *sql.Tx, rows *sql.Rows, db *sql.DB, op *recoverOp, spec importTable, at time.Time) (d recoveryDigest, retErr error) {
	n := strings.Count(spec.columns, ",") + 1
	insert := "INSERT INTO " + spec.name + "(" + spec.columns + ") VALUES(?" + strings.Repeat(",?", n-1) + ")"
	values, ptrs := make([]any, n), make([]any, n)
	for i := range values {
		ptrs[i] = &values[i]
	}
	var parent string
	if !at.IsZero() && spec.parents != "" {
		ptrs = append(ptrs, &parent)
	}
	var batch *sql.Tx
	defer func() {
		if batch != nil {
			if e := batch.Rollback(); e != nil && !errors.Is(e, sql.ErrTxDone) {
				retErr = errors.Join(retErr, e)
			}
		}
	}()
	commit := func() error {
		if batch == nil {
			return nil
		}
		if err := batch.Commit(); err != nil {
			return err
		}
		batch = nil
		op.batchDone()
		if spec.name == "requests" {
			m.Retained = int64(d.Count)
		}
		if op.batches == 1 || op.batches%64 == 0 {
			op.log("info", "storage.migration", "progress", m.counts())
		}
		return nil
	}
	if db != nil {
		op.set("copy", spec.name)
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return d, err
		}
		if !at.IsZero() {
			accept, err := m.acceptRow(ctx, tx, spec.name, values, parent, usageRetentionCutoff(at).UnixNano())
			if err != nil {
				return d, err
			}
			if !accept {
				continue
			}
		}
		if err := d.add(values); err != nil {
			return d, err
		}
		if db == nil {
			continue
		}
		if batch == nil {
			var err error
			if batch, err = db.BeginTx(ctx, nil); err != nil {
				return d, err
			}
		}
		if _, err := batch.ExecContext(ctx, insert, values...); err != nil {
			return d, err
		}
		if spec.name == "requests" {
			raw, ok := rawRecoveryJSON(values[2])
			var record storedUsageRecord
			if !ok || json.Unmarshal(raw, &record) != nil {
				return d, errInvalidSQLiteHistory
			}
			if err := updateMinuteAggregateSQLite(batch, record); err != nil {
				return d, err
			}
		}
		if d.Count%retentionBatchSize == 0 {
			if err := commit(); err != nil {
				return d, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	return d, commit()
}

func (m *usageImport) verify(ctx context.Context, op *recoverOp, at time.Time) error {
	if err := m.checkFiles(); err != nil {
		return err
	}
	var want recoveryState
	err := withRecoverySnapshot(m.snapshot(), func(tx *sql.Tx) error {
		_, state, err := readRecoveryLayout(tx)
		if err != nil {
			return err
		}
		if state.digest() != m.Settings {
			return errRecoveryIdentity
		}
		want = state
		if !m.Checked.IsZero() {
			day := at.UTC().Format(time.DateOnly)
			if string(want.Prune.Data) < day {
				want.Prune = recoveryValue{Kind: "text", Data: []byte(day)}
			}
		}
		m.Tables, err = m.scan(ctx, tx, nil, op, at)
		m.Retained = int64(m.Tables["requests"].Count)
		return err
	})
	if err != nil {
		return err
	}
	return withRecoverySnapshot(m.Destination, func(tx *sql.Tx) error {
		state, err := validateImportDB(ctx, tx, false)
		if err != nil {
			return err
		}
		if state.digest() != want.digest() || state.Sequence != m.Sequence || state.Revision != m.Revision {
			return invalidRecoveryState("import settings or high-water mismatch")
		}
		var mode string
		var owners int64
		if err = tx.QueryRowContext(ctx, "SELECT journal_mode,(SELECT count(*) FROM route_activity_owners) FROM pragma_journal_mode").Scan(&mode, &owners); err != nil {
			return err
		}
		if mode != "wal" || owners != 0 {
			return invalidRecoveryState("import journal or lease mismatch")
		}
		got, err := m.scan(ctx, tx, nil, op, time.Time{})
		if err != nil {
			return err
		}
		for table, actual := range got {
			if actual != m.Tables[table] {
				return invalidRecoveryState("import parity " + table)
			}
		}
		return nil
	})
}

// Expiry can advance during the copy. Only the private destination is writable.
func (m *usageImport) recheck(ctx context.Context, op *recoverOp, now time.Time) error {
	if now.Before(m.Reference) || now.Before(m.Checked) {
		return invalidRecoveryState("import clock moved backwards")
	}
	if err := m.checkFiles(); err != nil {
		return err
	}
	db, err := openExistingUsagePool(m.Destination)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if err = checkImportWriter(ctx, db); err == nil {
		err = pruneUsageRetention(ctx, db, now, m.ID)
	}
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return err
	}
	m.Checked = now
	return m.verify(ctx, op, now)
}
