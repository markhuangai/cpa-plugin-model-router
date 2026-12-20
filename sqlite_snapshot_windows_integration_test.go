//go:build integration && cgo && windows

package main

import (
	"database/sql"
	"errors"
	"testing"
)

func checkLegacyRuntime(t *testing.T, image legacyImage, detached string) {
	image.base++
	if err := image.read(t.Context(), detached, nil); !errors.Is(err, errLegacyOwner) {
		t.Fatal("unexpected loader reference", err)
	}
}

type snapshotWriter struct{ db *sql.DB }

func openSnapshotWriter(image legacyImage, path string) (*snapshotWriter, error) {
	if err := image.verify(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", sqliteFileURL(path).String()+"?mode=rw&vfs=win32&_busy_timeout=0")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.Ping(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &snapshotWriter{db}, nil
}
func (w *snapshotWriter) exec(query string) error { _, err := w.db.Exec(query); return err }
func (w *snapshotWriter) checkpoint() (int, int, error) {
	var busy, frames, written int
	err := w.db.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &written)
	if busy != 0 {
		err = errors.Join(err, errUsageOwnerBusy)
	}
	return frames, written, err
}
func (w *snapshotWriter) close() error { return w.db.Close() }
