package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Never run the normal live sequence allocator for historical requests.
func (u *usageUpgrade) importRequests(ctx context.Context, store *usageStore, q usageQuery, m *usageImport) error {
	h := store.current.Load()
	if h == nil {
		return errUsageOwnerClose
	}
	batch := make([][3]any, 0, 128)
	var size int
	flush := func() (err error) {
		if len(batch) == 0 {
			return nil
		}
		if h.warning.Load() {
			return errInvalidSQLiteHistory
		}
		defer func() { h.noteError(err) }()
		tx, err := h.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmt, err := tx.PrepareContext(ctx, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(?,?,?) ON CONFLICT(sequence) DO NOTHING")
		if err != nil {
			return err
		}
		defer stmt.Close()
		cutoff := usageRetentionCutoff(time.Now()).UnixNano()
		var copied int64
		for _, r := range batch {
			if r[1].(int64) < cutoff {
				continue
			}
			res, e := stmt.ExecContext(ctx, r[:]...)
			if e != nil {
				return e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return e
			}
			copied += n
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		u.mu.Lock()
		u.copied += copied
		u.mu.Unlock()
		clear(batch)
		batch = batch[:0]
		size = 0
		return nil
	}
	var writeErr error
	query := fmt.Sprintf("SELECT sequence,requested_at_ns,payload FROM requests NOT INDEXED WHERE sequence<=%d AND requested_at_ns>=%d ORDER BY sequence", m.Sequence, usageRetentionCutoff(time.Now()).UnixNano())
	err := q(query, 3, func(v []any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := decodeStoredUsage(v[0], v[1], v[2]); !ok {
			m.Skipped++
			return nil
		}
		data, _ := rawRecoveryJSON(v[2])
		batch = append(batch, [3]any{v[0], v[1], data})
		size += len(data)
		if len(batch) == cap(batch) || size >= 1<<20 {
			writeErr = flush()
		}
		return writeErr
	})
	if writeErr != nil {
		return writeErr
	}
	partial := isSQLiteCorruption(err) || sqliteNotDatabase(err)
	if err != nil && !partial {
		return err
	}
	if err = flush(); err != nil {
		return err
	}
	m.Status = "complete"
	if partial {
		m.Status = "partial"
	}
	return nil
}

func legacyReaders() ([]legacyImage, error) {
	owners, _, err := storagePeers()
	if err != nil {
		return nil, err
	}
	for _, owner := range owners {
		if err := owner.verify(); err != nil {
			return nil, err
		}
	}
	return owners, nil
}

func (u *usageUpgrade) checkSource(source string) error {
	if err := verifySnapshotIdentity(source, u.original); err != nil {
		return err
	}
	if _, err := sqliteAdmissionSidecars(source); err != nil {
		return err
	}
	if err := rejectSQLiteMigrationArtifacts(source); err != nil {
		return err
	}
	return rejectOfflineArtifacts(source)
}

var errLegacySourceBusy = errors.New("legacy source lock unavailable")

// Recheck every peer before using the packaged reader. Failure to identify
// an old library is different from a current plugin still owning storage.
func (u *usageUpgrade) lockRecoverySource(source string) (*usageFileLock, error) {
	owners, _, err := storagePeers()
	if err != nil {
		return nil, err
	}
	for _, owner := range owners {
		if owner.unreleased {
			return nil, errLegacyPeer
		}
	}
	if err := u.checkSource(source); err != nil {
		return nil, err
	}
	return acquireLegacySourceLock(source)
}

// A verified v0.7.1 library can supply a reader, but it cannot establish
// whether another process holds the current plugin's storage lock.
func acquireLegacySourceLock(source string) (*usageFileLock, error) {
	lock, err := acquireUsageFileLock(source)
	if errors.Is(err, errUsageOwnerBusy) {
		return nil, errors.Join(errLegacySourceBusy, err)
	}
	return lock, err
}

func (u *usageUpgrade) recoverSettings(ctx context.Context, source string) (result error) {
	lock, err := u.lockRecoverySource(source)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	var state recoveryState
	err = readIsolated(ctx, source, func(q usageQuery) error {
		legacy, err := q.legacyLayout()
		if err != nil {
			return err
		}
		state, err = q.settings(legacy)
		if legacy && err == errInvalidRequestSequence {
			// The confirmed recovery only needs the validated settings.
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	if err := u.checkSource(source); err != nil {
		return err
	}
	return u.publishFresh(ctx, source, state)
}

// A completed selection prevents a restart from replaying discarded
// requests over the new sequence space.
func (u *usageUpgrade) publishFresh(ctx context.Context, source string, state recoveryState) error {
	return u.publish(ctx, source, &usageImport{ID: u.id, Status: "complete"},
		recoveryState{Prices: state.Prices, Preferences: state.Preferences})
}

func (u *usageUpgrade) withLegacy(ctx context.Context, source string, visit func(usageQuery) error) (result error) {
	if u.sourceErr != nil {
		return u.sourceErr
	}
	// Only switch readers before the first query callback. It can publish a
	// store and start accepting live writes before it returns.
	visited := false
	err := u.admissionErr
	if err == nil {
		err = u.readVerifiedLegacy(ctx, source, func(q usageQuery) error {
			visited = true
			return visit(q)
		})
	}
	if visited || ctx.Err() != nil || !canIsolateOwner(err) {
		return err
	}
	u.log("legacy_reader", "isolated", err)
	lock, err := u.lockRecoverySource(source)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	return errors.Join(readIsolated(ctx, source, visit), u.checkSource(source))
}

func (u *usageUpgrade) readVerifiedLegacy(ctx context.Context, source string, visit func(usageQuery) error) (result error) {
	owners, err := legacyReaders()
	if err != nil {
		return err
	}
	lock, err := acquireLegacySourceLock(source)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	if err = u.checkSource(source); err != nil {
		return err
	}
	if len(owners) == 0 {
		err = readLegacyFile(ctx, source, true, visit)
	} else if len(owners) == 1 {
		err = owners[0].read(ctx, source, visit)
	} else {
		u.log("legacy_reader", "isolated", nil)
		err = readIsolated(ctx, source, visit)
	}
	return errors.Join(err, verifySnapshotIdentity(source, u.original))
}
