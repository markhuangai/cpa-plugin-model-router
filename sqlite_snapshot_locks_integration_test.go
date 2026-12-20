//go:build integration && cgo && (linux || darwin || windows)

package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func requireSnapshotBusy(t *testing.T, err error) {
	t.Helper()
	var e sqlite3.Error
	if !errors.As(err, &e) || (e.Code != sqlite3.ErrBusy && e.Code != sqlite3.ErrLocked) {
		t.Fatalf("expected SQLite writer exclusion, got %v", err)
	}
}

// The observer owns no plugin and only attempts transactions against the marked disposable fixture.
func TestSQLiteExternalSnapshotWriter(t *testing.T) {
	mode := os.Getenv("ROUTER_SNAPSHOT_OBSERVER")
	if mode == "" {
		return
	}
	dir, err := os.Getwd()
	if err != nil || filepath.Base(dir) != "run" || string(recoveryFixtureFile(t, filepath.Join(dir, "observer.fixture"))) != "snapshot writer exclusion" {
		t.Fatal("unmarked observer fixture")
	}
	path := filepath.Join(dir, "usage.db")
	if _, err = usageFileIdentity(path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", sqliteFileURL(path).String()+"?mode=rw&_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer recoveryFixtureClose(t, db)
	_, err = db.Exec("BEGIN IMMEDIATE")
	if mode == "blocked" {
		requireSnapshotBusy(t, err)
		return
	}
	if mode != "hold" || err != nil {
		t.Fatalf("external writer unable to acquire: %v", err)
	}
	if _, err = fmt.Fprintln(os.Stdout, "held"); err != nil {
		t.Fatal(err)
	}
	var release [1]byte
	if _, err = io.ReadFull(os.Stdin, release[:]); err != nil || release[0] != 1 {
		t.Fatal("missing lock release signal")
	}
	recoveryFixtureExec(t, db, "ROLLBACK")
}

func externalSnapshotWriter(t *testing.T, root string, whileHeld func()) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSQLiteExternalSnapshotWriter$", "-test.count=1")
	cmd.Dir = root
	mode := "blocked"
	if whileHeld != nil {
		mode = "hold"
	}
	cmd.Env = append(recoveryFixtureChildEnvironment(t), "ROUTER_SNAPSHOT_OBSERVER="+mode)
	if whileHeld == nil {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("external writer not excluded: %v %s", err, out)
		}
		return
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, sendErr := stdin.Write([]byte{1})
		closeErr := stdin.Close()
		_, readErr := io.Copy(io.Discard, stdout)
		if err := errors.Join(sendErr, closeErr, readErr, cmd.Wait()); err != nil {
			t.Errorf("external writer release: %v", err)
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "held\n" || err != nil {
		t.Fatal("external writer did not acquire")
	}
	whileHeld()
}

func exerciseSnapshotLocks(t *testing.T, root, source string, image legacyImage, write func(string)) {
	t.Helper()
	newWriter := func() *snapshotWriter {
		w, err := openSnapshotWriter(image, source)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	closeWriter := func(w *snapshotWriter) {
		if err := w.close(); err != nil {
			t.Error(err)
		}
	}
	execSQL := func(w *snapshotWriter, q string) {
		if err := w.exec(q); err != nil {
			t.Fatalf("native writer: %v", err)
		}
	}
	recoveryFixtureWriteNew(t, filepath.Join(root, "observer.fixture"), []byte("snapshot writer exclusion"))
	a := newWriter()
	defer closeWriter(a)
	b := newWriter()
	defer closeWriter(b)
	for _, pair := range [][2]*snapshotWriter{{a, b}, {b, a}} {
		execSQL(pair[0], "BEGIN IMMEDIATE")
		requireSnapshotBusy(t, pair[1].exec("BEGIN IMMEDIATE"))
		closeWriter(newWriter())
		requireSnapshotBusy(t, pair[1].exec("BEGIN IMMEDIATE"))
		externalSnapshotWriter(t, root, nil)
		execSQL(pair[0], "ROLLBACK")
		execSQL(pair[1], "BEGIN IMMEDIATE")
		execSQL(pair[1], "ROLLBACK")
	}
	externalSnapshotWriter(t, root, func() { requireSnapshotBusy(t, a.exec("BEGIN IMMEDIATE")) })
	execSQL(a, "BEGIN IMMEDIATE")
	write("blocked-by-held-lock")
	read := func(q usageQuery) error {
		v, err := q.singleton("SELECT sequence,requested_at_ns,payload FROM requests", 3)
		if err != nil {
			return err
		}
		if r, ok := decodeStoredUsage(v[0], v[1], v[2]); !ok || r.Sequence != 1 {
			t.Fatal("wrong pinned request")
		}
		return nil
	}
	if err := image.read(t.Context(), source, read); err != nil {
		t.Fatal(err)
	}
	externalSnapshotWriter(t, root, nil)
	if err := readIsolated(t.Context(), source, read); err != nil {
		t.Fatal(err)
	}
	externalSnapshotWriter(t, root, nil)
	execSQL(a, "ROLLBACK")
	execSQL(a, "PRAGMA wal_autocheckpoint=0")
	execSQL(a, "CREATE TABLE snapshot_probe(data BLOB)")
	execSQL(a, "INSERT INTO snapshot_probe VALUES(zeroblob(6291456))")
	wal, err := os.Lstat(source + "-wal")
	if err != nil || wal.Size() < 6<<20 {
		t.Fatal("long WAL fixture missing")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = image.read(ctx, source, func(q usageQuery) error {
		if err := read(q); err != nil {
			return err
		}
		cancel()
		return read(q)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("reader ignored cancellation", err)
	}
	err = image.read(t.Context(), source, func(q usageQuery) error {
		if err := read(q); err != nil {
			return err
		}
		write("snapshot-late")
		frames, written, err := a.checkpoint()
		if err != nil || frames < 1 || written < 0 || written >= frames {
			t.Fatalf("checkpoint passed pinned reader: %d/%d %v", written, frames, err)
		}
		return read(q)
	})
	if err != nil {
		t.Fatal(err)
	}
	frames, written, err := a.checkpoint()
	if err != nil || frames < 1 || written != frames {
		t.Fatalf("checkpoint still blocked: %d/%d %v", written, frames, err)
	}
}
