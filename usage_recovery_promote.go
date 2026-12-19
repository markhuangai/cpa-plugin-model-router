package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func beginUsageRecovery(path string, cutoff int64, damaged bool, op *recoverOp) (*recoveryManifest, error) {
	if err := absentRecoveryFile(path + "-journal"); err != nil {
		return nil, err
	}
	if err := rejectSQLiteMigrationArtifacts(path); err != nil {
		return nil, err
	}
	m := &recoveryManifest{Version: 1, ID: op.id, Phase: "copying", Cutoff: cutoff, Damaged: damaged, IsolatedCopy: op.offline != nil}
	var err error
	for i, s := range recoverySuffixes {
		m.Original[i], err = recoveryFingerprint(path + s)
		if err != nil {
			return nil, err
		}
	}
	if !m.Original[0].Present || op.offline != nil && !op.offline.matches(m.Original) {
		return nil, errRecoveryIdentity
	}
	if err = absentRecoveryFile(recoveryPrivateDir(path, m.ID)); err != nil {
		return nil, err
	}
	if err = writeRecoveryJSON(recoveryMarkerName(path), m, true); err != nil {
		return nil, err
	}
	op.durable("copying")
	if err = op.after("copying"); err != nil {
		return nil, err
	}
	return m, nil
}
func recoveryTransition(path string, m *recoveryManifest, phase string, op *recoverOp) error {
	m.Phase = phase
	if err := writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
		return err
	}
	op.durable(phase)
	return op.after(phase)
}
func finishUsageRecovery(path string, m *recoveryManifest, op *recoverOp) error {
	if err := absentRecoveryFile(path + "-journal"); err != nil {
		return err
	}
	if err := rejectSQLiteMigrationArtifacts(path); err != nil {
		return err
	}
	dir := recoveryPrivateDir(path, m.ID)
	op.durable(m.Phase)
	// A duplicate one-shot cannot be substituted for the precise durable
	// source. When resuming, consume it only after the phase's proof.
	if op.offline != nil && (!m.IsolatedCopy || !op.offline.matches(m.Original)) {
		return errRecoveryIdentity
	}
	readyFromDisk, installedFromDisk := m.Phase == "ready", m.Phase == "installed"
	// Only an uninterrupted invocation can use its source read as
	// cleanup authority. A generated clean flag never carries that right
	// across a restart, even when the installed copy verifies.
	var cleanOriginal *[3]os.FileInfo
	if op.attempt > 1 {
		op.log("info", "storage.recovery", "resuming", nil)
	}
	switch m.Phase {
	case "copying":
		if err := consumeRecoveryIntent(path, op); err != nil {
			return err
		}
		var original [3]os.FileInfo
		if err := copyUsageRecovery(path, dir, m, op, &original); err != nil {
			return err
		}
		if op.attempt == 1 && !m.Damaged && original[0] != nil {
			cleanOriginal = &original
		}
		if err := recoveryTransition(path, m, "ready", op); err != nil {
			return err
		}
		fallthrough
	case "ready":
		if err := installUsageRecovery(path, dir, m, op, readyFromDisk); err != nil {
			return err
		}
		if err := recoveryTransition(path, m, "installed", op); err != nil {
			return err
		}
		fallthrough
	case "installed":
		if err := verifyInstalledRecovery(path, dir, m, op, installedFromDisk); err != nil {
			return err
		}
		var err error
		m.Installed, err = recoveryFingerprint(path)
		if err != nil {
			return err
		}
		if err = recoveryTransition(path, m, "verified", op); err != nil {
			return err
		}
		return finishVerifiedRecovery(path, dir, m, op, false, cleanOriginal)
	case "verified":
		return finishVerifiedRecovery(path, dir, m, op, true, nil)
	}
	return errRecoveryIdentity
}
func consumeRecoveryIntent(path string, op *recoverOp) error {
	if op.offline != nil {
		if err := op.offline.consume(path); err != nil {
			return err
		}
		op.offline = nil
	}
	return nil
}

func copyUsageRecovery(path, dir string, m *recoveryManifest, op *recoverOp, original *[3]os.FileInfo) error {
	var before [2]os.FileInfo
	for i, suffix := range recoverySuffixes[:2] {
		source := path + suffix
		if m.Original[i].Present {
			var err error
			if before[i], err = requireRecoveryLinks(source); err != nil {
				return err
			}
		}
		if err := matchesRecoveryFile(source, m.Original[i]); err != nil {
			return err
		}
	}
	// Do not discover a read-only original or WAL by failing a sync after
	// its public name has already moved. Opening a raw descriptor here
	// does not open SQLite or modify bytes.
	entries, err := recoverySidecarEntries(path)
	if err != nil {
		return err
	}
	for i, suffix := range recoverySuffixes {
		// SHM is disposable and can legitimately vanish before restart.
		if i == 2 && entries[1] == nil || i < 2 && !m.Original[i].Present {
			continue
		}
		f, err := os.OpenFile(path+suffix, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
	}
	// A stage named by a durable copying marker is reusable only with
	// its exact, matching inode witness and no unresolved artifacts. Do
	// not clear a surviving journal, guess a missing witness, or create
	// an unrelated fresh stage beside an unexpected file.
	if m.Stage == "" {
		err = createRecoveryDirectory(dir)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err = privateRecoveryDir(dir); err != nil {
		return err
	}
	if err = syncParentDirectory(dir); err != nil {
		return err
	}
	var stage string
	if m.Stage == "" {
		if err = checkRecoveryDirectoryContents(dir, nil); err != nil {
			return err
		}
		m.Stage, err = newRecoveryStage(dir)
		if err != nil {
			return err
		}
		if err = writeRecoveryJSON(recoveryMarkerName(path), m, false); err != nil {
			return err
		}
		stage = filepath.Join(dir, "stage-"+m.Stage)
	} else {
		name := "stage-" + m.Stage
		stage = filepath.Join(dir, name)
		if err = checkRecoveryDirectoryContents(dir, map[string]bool{name: true, name + ".id": true}); err != nil {
			return err
		}
		if err = resetRecoveryStage(stage); err != nil {
			return err
		}
	}
	if err = op.after("stage-write"); err != nil {
		return err
	}
	if err = confirmedRecoveryLinks(stage, stage+".id"); err != nil {
		return err
	}

	db, err := openSQLiteDatabase(stage, "DELETE")
	if err != nil {
		return err
	}
	err = withRecoverySnapshot(path, func(tx *sql.Tx) error {
		schema, st, err := readRecoverySourceLayout(tx, m.IsolatedCopy)
		if err != nil {
			return err
		}
		bad, err := recoveryChecks(tx)
		if err != nil {
			return err
		}
		m.Damaged = m.Damaged || bad
		status := "ok"
		if bad {
			status = "damaged"
		}
		op.log("info", "storage.recovery", "source_integrity_checked", map[string]any{"source_integrity": status})
		if err = st.write(db); err != nil {
			return err
		}
		if op.beforeStageCopy != nil {
			if err := op.beforeStageCopy(db); err != nil {
				return err
			}
		}
		walk := newRecoveryWalk(st, schema, db, m.Cutoff, op)
		walk.loss.MissingIndexes = missingRecoveryIndexes(schema, st.Policy)
		// Do not mistake an omitted table for zero lost rows or turn a
		// dependent result into a proven orphan before walking its parent.
		// This is sealed in the durable ready journal before promotion.
		for _, table := range missingRecoveryHistory(schema) {
			walk.loss.Unknown[table] = true
		}
		if err = walk.run(tx); err != nil {
			return err
		}
		historyDamage := walk.correctedRequests != 0 || walk.loss.hasHistoryDamage() || !walk.consistentTotals()
		m.Damaged = m.Damaged || historyDamage || len(walk.loss.MissingIndexes) != 0
		m.Expected = walk.result
		m.Loss = walk.loss
		op.log("info", "storage.recovery", "source_history_checked", map[string]any{"source_history_damage": historyDamage, "missing_indexes": walk.loss.MissingIndexes, "corrected_requested_at": walk.correctedRequests})
		return nil
	})
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return err
	}
	if err = confirmedRecoveryLinks(stage, stage+".id"); err != nil {
		return err
	}
	op.set("verify_stage", "")
	if err = verifyRecovered(stage, m.Expected, op); err != nil {
		return err
	}
	for _, s := range []string{"-journal", "-wal", "-shm"} {
		if err = absentRecoveryFile(stage + s); err != nil {
			return err
		}
	}
	if err = syncFile(stage); err != nil {
		return err
	}
	if err = syncParentDirectory(stage); err != nil {
		return err
	}
	m.Sealed, err = recoveryFingerprint(stage)
	if err != nil {
		return err
	}
	if !m.Sealed.Present {
		return errRecoveryIdentity
	}
	// Read-only WAL snapshots may build/update a transient SHM index. It
	// isn't evidence of committed state. Record its closed identity now,
	// independently from the authoritative, unchanged main and WAL.
	for i, suffix := range recoverySuffixes[:2] {
		source := path + suffix
		if err = matchesRecoveryFile(source, m.Original[i]); err != nil {
			return err
		}
		if before[i] != nil {
			observed, err := requireRecoveryLinks(source)
			if err != nil || !sameOfflineFile(before[i], observed) {
				return errors.Join(errRecoveryIdentity, err)
			}
			original[i] = observed
		}
	}
	m.Original[2], err = recoveryFingerprint(path + "-shm")
	if err != nil {
		return err
	}
	if m.Original[2].Present {
		original[2], err = requireRecoveryLinks(path + "-shm")
		if err != nil {
			return err
		}
	}
	level := "info"
	reason := "policy_upgrade"
	if m.Damaged {
		level = "warn"
		reason = "history_damage"
	}
	op.set("verify_stage", "")
	op.log(level, "storage.recovery", "stage_verified", map[string]any{"reason": reason, "expected_integrity": "ok", "verified_stage_integrity": "ok", "settings_parity": true, "price_revision": m.Expected.Revision, "sequence": m.Expected.Sequence, "retained_requests": m.Expected.Tables["requests"].Count, "invalid": m.Loss.Invalid, "expired": m.Loss.Expired, "orphans": m.Loss.Orphans, "unknown_loss": m.Loss.Unknown, "missing_indexes": m.Loss.MissingIndexes, "source_bytes": m.Original[0].Size, "authoritative_wal_bytes": m.Original[1].Size, "stage_bytes": m.Sealed.Size, "cutoff_ns": m.Cutoff})
	return nil
}

// First link the exact source into the private directory without replacing
// anything, persist that entry, then remove the old public name and persist
// that directory. A crash in either half has an unambiguous continuation.
func moveOriginal(path, dir, stage string, i int, want recoveryFile) error {
	src := path + recoverySuffixes[i]
	dst := filepath.Join(dir, "original") + recoverySuffixes[i]
	replacement := false
	if i == 0 {
		var err error
		replacement, err = sameRecoveryFile(src, stage)
		if err != nil {
			return err
		}
	}
	if !want.Present {
		if err := absentRecoveryFile(dst); err != nil {
			return err
		}
		return absentRecoveryFile(src)
	}
	_, e := regularRecoveryFile(dst)
	if errors.Is(e, os.ErrNotExist) {
		if replacement {
			return errRecoveryIdentity
		}
		if err := matchesRecoveryFile(src, want); err != nil {
			return err
		}
		if err := confirmedRecoveryLinks(src); err != nil {
			return err
		}
		if err := installSynced(src, dst); err != nil {
			return err
		}
	} else if e != nil {
		return e
	} else if err := matchesRecoveryFile(dst, want); err != nil {
		return err
	}
	equal, e := sameRecoveryFile(src, dst)
	if e != nil {
		return e
	}
	if equal {
		if e = confirmedRecoveryLinks(src, dst); e != nil {
			return e
		}
		if e = removeSynced(src); e != nil {
			return e
		}
	} else if !replacement {
		if e = absentRecoveryFile(src); e != nil {
			return e
		}
	}
	if e = confirmedRecoveryLinks(dst); e != nil {
		return e
	}
	if e = os.Chmod(dst, 0600); e != nil {
		return e
	}
	return syncFile(dst)
}

// Validate the whole set before changing any public name. Discovering an
// unexpected WAL must not first move an otherwise intact public main file.
func inspectOriginalSet(path, dir, stage string, m *recoveryManifest) error {
	if err := absentRecoveryFile(path + "-journal"); err != nil {
		return err
	}
	for i, suffix := range recoverySuffixes {
		src := path + suffix
		dst := filepath.Join(dir, "original") + suffix
		want := m.Original[i]
		if !want.Present {
			if err := absentRecoveryFile(src); err != nil {
				return err
			}
			if err := absentRecoveryFile(dst); err != nil {
				return err
			}
			continue
		}
		old, e := regularRecoveryFile(dst)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if old == nil {
			if e = confirmedRecoveryLinks(src); e != nil {
				return e
			}
			if e = matchesRecoveryFile(src, want); e != nil {
				return e
			}
			// A Windows hard link keeps the original inode's ACL. A
			// restricted directory alone cannot hide broad file grants
			// from a principal allowed to bypass traversal checks.
			if e = verifyRecoveryPrivateAccess(src, false); e != nil {
				return e
			}
			continue
		}
		if e = matchesRecoveryFile(dst, want); e != nil {
			return e
		}
		seen, e := regularRecoveryFile(src)
		if errors.Is(e, os.ErrNotExist) {
			if e = confirmedRecoveryLinks(dst); e != nil {
				return e
			}
			continue
		}
		if e != nil {
			return e
		}
		if os.SameFile(seen, old) {
			if e = confirmedRecoveryLinks(src, dst); e != nil {
				return e
			}
			continue
		}
		if i == 0 {
			installed, e := sameRecoveryFile(src, stage)
			if e != nil {
				return e
			}
			if installed {
				if e = confirmedRecoveryLinks(dst); e != nil {
					return e
				}
				continue
			}
		}
		return errRecoveryIdentity
	}
	return nil
}

// While ready, the compact inode may have its copying witness or its
// newly installed live name, but never both. After verification the
// reference can legitimately be removed while the main is still closed.
func readyRecoveryStageLinks(path, stage string) (bool, error) {
	_, err := os.Lstat(stage + ".id")
	witness := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	installed, err := sameRecoveryFile(path, stage)
	if err != nil {
		return false, err
	}
	switch {
	case witness && installed:
		return false, errRecoveryIdentity
	case witness:
		return true, confirmedRecoveryLinks(stage, stage+".id")
	case installed:
		return false, confirmedRecoveryLinks(stage, path)
	default:
		return false, confirmedRecoveryLinks(stage)
	}
}
func verifiedRecoveryStageLinks(path, stage string) (os.FileInfo, error) {
	_, err := os.Lstat(stage)
	if errors.Is(err, os.ErrNotExist) {
		return requireRecoveryLinks(path)
	}
	if err != nil {
		return nil, err
	}
	return requireRecoveryLinks(stage, path)
}

// Check the durable stage and names without opening/hashing the original.
// A rollback original still needs its SQLite writer-admission probe before
// any raw descriptor can be opened or closed on that original.
func inspectReadyStage(path, dir string, m *recoveryManifest) (string, bool, error) {
	if err := privateRecoveryDir(dir); err != nil {
		return "", false, err
	}
	stageName := "stage-" + m.Stage
	allowed := map[string]bool{stageName: true, stageName + ".id": true}
	for i, suffix := range recoverySuffixes {
		if m.Original[i].Present {
			allowed["original"+suffix] = true
		}
	}
	if err := checkRecoveryDirectoryContents(dir, allowed); err != nil {
		return "", false, err
	}
	stage := filepath.Join(dir, stageName)
	witness, err := readyRecoveryStageLinks(path, stage)
	if err != nil {
		return "", false, err
	}
	installed, err := sameRecoveryFile(path, stage)
	if err != nil {
		return "", false, err
	}
	if installed {
		// Two names for the same file are only a legitimate installed stage
		// if a separate original has already reached its archive name.
		old, err := regularRecoveryFile(filepath.Join(dir, "original"))
		if err != nil {
			return "", false, errors.Join(errRecoveryIdentity, err)
		}
		file, err := regularRecoveryFile(stage)
		if err != nil || os.SameFile(file, old) {
			return "", false, errors.Join(errRecoveryIdentity, err)
		}
	}
	if err := matchesRecoveryFile(stage, m.Sealed); err != nil {
		return "", false, err
	}
	return stage, witness, nil
}

func installUsageRecovery(path, dir string, m *recoveryManifest, op *recoverOp, readyFromDisk bool) error {
	stage, witness, err := inspectReadyStage(path, dir, m)
	if err != nil {
		return err
	}
	if readyFromDisk {
		// A sealed fingerprint authenticates no claims about the actual
		// settings or history. Read the closed private DELETE stage itself
		// against the complete expected state BEFORE touching any witness.
		op.set("verify_ready_stage", "")
		info, err := regularRecoveryFile(stage)
		if err != nil {
			return err
		}
		header, err := readOfflineSQLiteHeader(stage, info)
		if err != nil || header[18] != 1 || header[19] != 1 {
			return errors.Join(errRecoveryIdentity, err)
		}
		if err = verifyClosedRecoveryMain(stage, m.Expected, op); err != nil {
			return err
		}
		if err = matchesRecoveryFile(stage, m.Sealed); err != nil {
			return err
		}
		if m.IsolatedCopy {
			op.set("check_offline_resume", "")
			if err = checkOfflineResumeWriter(path, m); err != nil {
				return err
			}
		}
	}
	if err = inspectOriginalSet(path, dir, stage, m); err != nil {
		return err
	}
	if err = consumeRecoveryIntent(path, op); err != nil {
		return err
	}
	// The verified stage itself remains as the sole witness for the root
	// name until the installed database has passed WAL-mode verification.
	if witness {
		if err = confirmedRecoveryLinks(stage, stage+".id"); err != nil {
			return err
		}
		if err = removeSynced(stage + ".id"); err != nil {
			return err
		}
	}

	for i, point := range []string{"moved-main", "moved-wal", "moved-shm"} {
		if err := moveOriginal(path, dir, stage, i, m.Original[i]); err != nil {
			return err
		}
		op.set(point, "")
		if err := op.after(point); err != nil {
			return err
		}
	}
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if err := absentRecoveryFile(path + s); err != nil {
			return err
		}
	}
	equal, err := sameRecoveryFile(path, stage)
	if err != nil {
		return err
	}
	if !equal {
		if err = confirmedRecoveryLinks(stage); err != nil {
			return err
		}
		if err = installSynced(stage, path); err != nil {
			return err
		}
	}
	if err = confirmedRecoveryLinks(stage, path); err != nil {
		return err
	}
	return syncFile(path)
}

// Once the compact stage is at the public name, original sidecars must
// already be in their private location. No advancing or cleanup may consume
// an unexplained root journal, WAL, or SHM (even an empty or lone file).
func requireBareRecoveryMain(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := absentRecoveryFile(path + suffix); err != nil {
			return err
		}
	}
	return nil
}

func verifyInstalledRecovery(path, dir string, m *recoveryManifest, op *recoverOp, installedFromDisk bool) error {
	if err := privateRecoveryDir(dir); err != nil {
		return err
	}
	stageName := "stage-" + m.Stage
	allowed := map[string]bool{stageName: true}
	for i, suffix := range recoverySuffixes {
		if m.Original[i].Present {
			allowed["original"+suffix] = true
		}
	}
	if err := checkRecoveryDirectoryContents(dir, allowed); err != nil {
		return err
	}
	stage := filepath.Join(dir, stageName)
	bound, err := requireRecoveryLinks(stage, path)
	if err != nil {
		return err
	}
	for i, s := range recoverySuffixes {
		original := filepath.Join(dir, "original") + s
		if err := matchesRecoveryFile(original, m.Original[i]); err != nil {
			return err
		}
		if m.Original[i].Present {
			if err := confirmedRecoveryLinks(original); err != nil {
				return err
			}
		}
	}
	if err := requireBareRecoveryMain(path); err != nil {
		return err
	}
	fp, err := recoveryFingerprint(path)
	if err != nil {
		return err
	}
	header, err := readOfflineSQLiteHeader(path, bound)
	if err != nil {
		return err
	}
	mode := byte(1) // The sealed stage is DELETE.
	if fp != m.Sealed {
		mode = 2 // A crash may have already completed the WAL header change.
	}
	if fp.Size != m.Sealed.Size || header[18] != mode || header[19] != mode {
		return errRecoveryIdentity
	}
	if installedFromDisk || mode == 2 {
		// A fingerprint does not prove logical parity. On either closed
		// installed resume, verify the bound inode's main bytes without
		// opening live WAL mode=ro (which can create new sidecars).
		op.set("verify_installed_prewrite", "")
		if err = verifyClosedRecoveryMain(path, m.Expected, op); err != nil {
			return err
		}
		stillBound, err := requireRecoveryLinks(stage, path)
		if err != nil || !sameOfflineFile(bound, stillBound) {
			return errors.Join(errRecoveryIdentity, err)
		}
		if err = matchesRecoveryFile(path, fp); err != nil {
			return err
		}
	}
	// Only now is a writable WAL open allowed. There is no unresolved
	// journal or old WAL/SHM at these names. Do not execute schema DDL.
	if err = requireBareRecoveryMain(path); err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", sqliteDSN(path, "WAL")+"&mode=rw")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	var journal string
	err = db.QueryRow("PRAGMA journal_mode").Scan(&journal)
	if err == nil && !strings.EqualFold(journal, "wal") {
		err = invalidRecoveryState("installed journal mode")
	}
	if err == nil {
		_, err = db.Exec("PRAGMA trusted_schema=OFF")
	}
	if err == nil {
		// Merely choosing WAL can leave this connection without an open
		// WAL pager. Enter the pager on the admitted writable connection
		// so SQLite can checkpoint and clean up on its last close.
		var tables int64
		err = db.QueryRow("SELECT COUNT(*) FROM sqlite_schema").Scan(&tables)
	}
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return err
	}
	// Never remove companions ourselves. Binding and independent logical
	// readback require a closed, bare WAL main; a separate live read-only
	// open could create WAL/SHM that it cannot clean when it closes.
	if err = requireBareRecoveryMain(path); err != nil {
		return err
	}
	closed, err := requireRecoveryLinks(stage, path)
	if err != nil || !os.SameFile(bound, closed) {
		return errors.Join(errRecoveryIdentity, err)
	}
	closedHeader, err := readOfflineSQLiteHeader(path, closed)
	if err != nil || closedHeader[18] != 2 || closedHeader[19] != 2 {
		return errors.Join(errRecoveryIdentity, err)
	}
	if err = verifyClosedRecoveryMain(path, m.Expected, op); err != nil {
		return err
	}
	stillClosed, err := requireRecoveryLinks(stage, path)
	if err != nil || !sameOfflineFile(closed, stillClosed) {
		return errors.Join(errRecoveryIdentity, err)
	}
	if err = syncFile(path); err != nil {
		return err
	}
	if err = syncParentDirectory(path); err != nil {
		return err
	}
	op.set("verify_installed", "")
	op.log("info", "storage.recovery", "installed_verified", map[string]any{"verified_installed_integrity": "ok", "settings_parity": true, "price_revision": m.Expected.Revision, "sequence": m.Expected.Sequence})
	return nil
}
func finishVerifiedRecovery(path, dir string, m *recoveryManifest, op *recoverOp, alreadyVerified bool, proof *[3]os.FileInfo) error {
	stage := filepath.Join(dir, "stage-"+m.Stage)
	bound, err := verifiedRecoveryStageLinks(path, stage)
	if err != nil {
		return err
	}
	if err := requireBareRecoveryMain(path); err != nil {
		return err
	}
	if err := matchesRecoveryFile(path, m.Installed); err != nil {
		return err
	}
	if alreadyVerified {
		// A durable verified phase promises a closed WAL-format main.
		// A matching fingerprint and logically correct DELETE stage cannot
		// grant that authority. Do not let a later writable open restore it.
		header, err := readOfflineSQLiteHeader(path, bound)
		if err != nil || header[18] != 2 || header[19] != 2 {
			return errors.Join(errRecoveryIdentity, err)
		}
	}
	keepOriginals := proof == nil || m.Damaged
	archived := *m
	var surviving []string
	dirExists := true
	if _, err := os.Lstat(dir); err != nil {
		// A previously uninterrupted clean cleanup could have removed
		// the whole directory before its marker. Do not claim an archive.
		if !errors.Is(err, os.ErrNotExist) || !alreadyVerified || m.Damaged {
			return err
		}
		dirExists = false
	} else {
		if err = privateRecoveryDir(dir); err != nil {
			return err
		}
		allowed := map[string]bool{filepath.Base(stage): true}
		for i, suffix := range recoverySuffixes {
			if m.Original[i].Present {
				allowed["original"+suffix] = true
			}
		}
		if keepOriginals {
			allowed["verified.json"] = true
		}
		if err = checkRecoveryDirectoryContents(dir, allowed); err != nil {
			return err
		}
	}
	for i, suffix := range recoverySuffixes {
		original := filepath.Join(dir, "original") + suffix
		if !m.Original[i].Present {
			if err := absentRecoveryFile(original); err != nil {
				return err
			}
			continue
		}
		info, err := requireRecoveryLinks(original)
		if errors.Is(err, os.ErrNotExist) && alreadyVerified && !m.Damaged {
			// Do not infer why a part of a prior set is now absent.
			archived.MissingOriginals = append(archived.MissingOriginals, recoveryOriginalNames[i])
			continue
		}
		if err != nil {
			return err
		}
		if err = matchesRecoveryFile(original, m.Original[i]); err != nil {
			return err
		}
		if !keepOriginals && (proof[i] == nil || !os.SameFile(proof[i], info)) {
			return errRecoveryIdentity
		}
		surviving = append(surviving, recoveryOriginalNames[i])
	}
	receipt := filepath.Join(dir, "verified.json")
	if keepOriginals && dirExists {
		if err := ensureQuarantineReadOnly(receipt, &archived); err != nil {
			return err
		}
	}
	if alreadyVerified {
		if err := verifyClosedRecoveryMain(path, m.Expected, op); err != nil {
			return err
		}
		stillBound, err := verifiedRecoveryStageLinks(path, stage)
		if err != nil || !sameOfflineFile(bound, stillBound) {
			return errors.Join(errRecoveryIdentity, err)
		}
		if err = matchesRecoveryFile(path, m.Installed); err != nil {
			return err
		}
	}
	if err := requireBareRecoveryMain(path); err != nil {
		return err
	}
	if err := confirmedRecoveryLinks(recoveryMarkerName(path)); err != nil {
		return err
	}
	if err := consumeRecoveryIntent(path, op); err != nil {
		return err
	}
	if dirExists {
		if _, err := os.Lstat(stage); err == nil {
			if err = confirmedRecoveryLinks(stage, path); err != nil {
				return err
			}
			if err = removeSynced(stage); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if keepOriginals {
			// This receipt can describe an empty archive after prior
			// cleanup. Presence of the receipt is not evidence of survivors.
			if err := ensureQuarantine(receipt, &archived); err != nil {
				return err
			}
		} else {
			for i, suffix := range recoverySuffixes {
				if !m.Original[i].Present {
					continue
				}
				original := filepath.Join(dir, "original") + suffix
				info, err := requireRecoveryLinks(original)
				if err != nil || proof[i] == nil || !os.SameFile(proof[i], info) {
					return errors.Join(errRecoveryIdentity, err)
				}
				if err = matchesRecoveryFile(original, m.Original[i]); err != nil {
					return err
				}
				if err = removeSynced(original); err != nil {
					return err
				}
			}
			if err := removeSynced(dir); err != nil {
				return err
			}
			surviving = nil
		}
	}
	archiveState := recoveryArchiveState(surviving, archived.MissingOriginals)
	if keepOriginals {
		fields := map[string]any{"archive_state": archiveState, "surviving_originals": surviving, "missing_originals": archived.MissingOriginals}
		outcome := "originals_unavailable_after_resume"
		fields["next_action"] = "verify_independent_backup"
		if archiveState != "none" {
			outcome = "originals_preserved_after_resume"
			if m.Damaged {
				outcome = "quarantined"
			}
			fields["quarantine_id"], fields["next_action"] = m.ID, "preserve_quarantine_until_operator_review"
			fields["unknown_loss"], fields["missing_indexes"] = m.Loss.Unknown, m.Loss.MissingIndexes
		}
		op.log("warn", "storage.recovery", outcome, fields)
	}
	if err := confirmedRecoveryLinks(recoveryMarkerName(path)); err != nil {
		return err
	}
	if err := removeSynced(recoveryMarkerName(path)); err != nil {
		return err
	}
	fields := map[string]any{"settings_parity": true, "retained_requests": m.Expected.Tables["requests"].Count, "original_cleanup_verified": !keepOriginals, "archive_state": archiveState}
	if m.Damaged || proof != nil {
		fields["damaged_source"] = m.Damaged
	}
	op.log("info", "storage.recovery", "completed", fields)
	return nil
}

// Classify actual validated survivors, never the existence of an archive dir.
func recoveryArchiveState(surviving, missing []string) string {
	if len(surviving) == 0 {
		return "none"
	}
	if len(missing) != 0 {
		return "partial"
	}
	return "complete"
}
