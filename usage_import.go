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
	if isSQLiteCorruption(err) || sqliteNotDatabase(err) {
		m.Status = "partial"
		return nil
	}
	if err != nil {
		return err
	}
	if err = flush(); err != nil {
		return err
	}
	m.Status = "complete"
	return nil
}

// A hot source belongs to the SQLite engine already mapped by CPA.
func legacyReader() (legacyImage, error) {
	image, err := residentLegacyImage()
	if err == errLegacyOwner && image.peers == 0 {
		return legacyImage{}, nil
	}
	if err != nil && !(err == errLegacyOwner && image.peers > 1) {
		return legacyImage{}, err
	}
	image, err = storageOwner(image)
	if err != nil || image.base == 0 {
		return image, err
	}
	return image, image.verify()
}

func (u *usageUpgrade) withLegacy(ctx context.Context, source string, visit func(usageQuery, string) error) (result error) {
	if u.sourceErr != nil {
		return u.sourceErr
	}
	image, err := legacyReader()
	if err != nil {
		return err
	}
	if image.base == 0 {
		lock, e := acquireUsageFileLock(source)
		if e != nil {
			return e
		}
		defer func() { result = errors.Join(result, lock.Close()) }()
	}
	if err = verifySnapshotIdentity(source, u.original); err != nil {
		return err
	}
	id, err := upgradeFileID(source, u.original)
	if err != nil {
		return err
	}
	if u.verified != nil && id != u.verified.SourceID {
		return errUsageOwnerIdentity
	}
	if _, err = sqliteAdmissionSidecars(source); err != nil {
		return err
	}
	if err = rejectSQLiteMigrationArtifacts(source); err != nil {
		return err
	}
	if err = rejectOfflineArtifacts(source); err != nil {
		return err
	}
	read := func(q usageQuery) error { return visit(q, id) }
	if image.base == 0 {
		err = readLegacyFile(ctx, source, true, read)
	} else {
		err = image.read(ctx, source, read)
	}
	return errors.Join(err, verifySnapshotIdentity(source, u.original))
}
