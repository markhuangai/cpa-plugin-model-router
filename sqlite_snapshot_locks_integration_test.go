//go:build integration && cgo && (linux || darwin || windows)

package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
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

func exerciseSnapshotLocks(t *testing.T, root, source, captureDir string, image legacyImage, write func(string), logs *bytes.Buffer) {
	t.Helper()
	stage := func(name string) string {
		dir := filepath.Join(root, name)
		if err := createRecoveryDirectory(dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}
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
	locked, err := captureLegacySnapshot(t.Context(), source, stage("held"), diagnosticOperationID())
	if err != nil {
		t.Fatal(err)
	}
	externalSnapshotWriter(t, root, nil)
	execSQL(a, "ROLLBACK")
	checkSnapshotRecords(t, locked, 1)
	execSQL(a, "PRAGMA wal_autocheckpoint=0")
	execSQL(a, "CREATE TABLE snapshot_probe(data BLOB)")
	execSQL(a, "INSERT INTO snapshot_probe VALUES(zeroblob(6291456))")
	wal, err := os.Lstat(source + "-wal")
	if err != nil || wal.Size() < 6<<20 {
		t.Fatal("long WAL fixture missing")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	partial := stage("partial")
	id := diagnosticOperationID()
	path, err := (snapshotCopyOptions{afterBatch: cancel}).capture(ctx, source, partial, id)
	if !errors.Is(err, context.Canceled) || path != "" || errors.Is(err, errLegacyCleanup) {
		t.Fatalf("partial backup accepted: %v", err)
	}
	cancelled := snapshotLog(t, logs, id, "failed")
	if cancelled["cause"] != "cancelled" || cancelled["completed_batches"] != float64(1) || cancelled["cleanup"] != "complete" {
		t.Fatal("missing interrupted backup evidence")
	}
	if _, err = captureLegacySnapshot(t.Context(), source, partial, diagnosticOperationID()); err == nil {
		t.Fatal("partial stage reused")
	}
	id = diagnosticOperationID()
	path, err = (snapshotCopyOptions{pageLimit: 2}).capture(t.Context(), source, stage("full"), id)
	var full sqlite3.Error
	if path != "" || !errors.As(err, &full) || full.Code != sqlite3.ErrFull || errors.Is(err, errLegacyCleanup) {
		t.Fatalf("expected actual SQLITE_FULL: %v", err)
	}
	event := snapshotLog(t, logs, id, "failed")
	if event["cause"] != "disk_full" || event["cleanup"] != "complete" || event["next_action"] != "add_free_space_then_retry" {
		t.Fatal("missing disk-full evidence")
	}
	exerciseBusyBackup(t, image, source, stage("busy"), logs)
	batches := 0
	opts := snapshotCopyOptions{afterBatch: func() {
		batches++
		if batches != 1 {
			return
		}
		write("snapshot-late")
		frames, written, err := a.checkpoint()
		if err != nil || frames < 1 || written < 0 || written >= frames {
			t.Fatalf("checkpoint passed pinned reader: %d/%d %v", written, frames, err)
		}
	}}
	snapshot, err := opts.capture(t.Context(), source, captureDir, diagnosticOperationID())
	if err != nil || batches < 2 {
		t.Fatalf("multi-step snapshot failed: batches=%d %v", batches, err)
	}
	checkSnapshotRecords(t, snapshot, 1)
	frames, written, err := a.checkpoint()
	if err != nil || frames < 1 || written != frames {
		t.Fatalf("checkpoint still blocked: %d/%d %v", written, frames, err)
	}
	checkSnapshotDamage(t, root, snapshot)
	for _, mode := range []string{"automatic", "reload"} {
		t.Run(mode, func(t *testing.T) { exerciseCaptureRetry(t, image, mode == "reload") })
	}
}

func exerciseBusyBackup(t *testing.T, image legacyImage, source, stage string, logs *bytes.Buffer) {
	t.Helper()
	target := filepath.Join(stage, "busy.db")
	recoveryFixtureWriteNew(t, target, nil)
	writer, err := openSnapshotWriter(image, target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if writer != nil {
			if err := writer.close(); err != nil {
				t.Error(err)
			}
		}
	}()
	if err = writer.exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	o := newSnapshotObservation(diagnosticOperationID(), deadline)
	o.peers = image.peers
	err = image.backup(ctx, source, target, o)
	o.emit("failed", err)
	waiting := snapshotLog(t, logs, o.id, "waiting")
	if waiting["cause"] != "contention" || waiting["busy_retries"] != float64(1) {
		t.Fatal("missing busy warning")
	}
	event := snapshotLog(t, logs, o.id, "failed")
	if event["busy_retries"] == float64(0) || event["deadline_exceeded"] != true || event["cleanup"] != "complete" && event["cleanup"] != "failed" {
		t.Fatal("missing contention deadline evidence")
	}
	if !errors.Is(err, context.DeadlineExceeded) || o.batches != 0 || time.Since(o.started) > 3*time.Second {
		t.Fatalf("busy target did not respect deadline: %v", err)
	}
	if err = writer.exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	err = writer.close()
	writer = nil
	if err != nil {
		t.Fatal(err)
	}
	target = filepath.Join(stage, "retry.db")
	recoveryFixtureWriteNew(t, target, nil)
	retry, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	end, _ := retry.Deadline()
	retryObservation := newSnapshotObservation(diagnosticOperationID(), end)
	retryObservation.peers = image.peers
	if err = image.backup(retry, source, target, retryObservation); err != nil {
		t.Fatalf("backup did not recover after release: %v", err)
	}
	retryObservation.emit("completed", nil)
	retryEvent := snapshotLog(t, logs, retryObservation.id, "completed")
	if retryObservation.batches < 2 || retryEvent["cleanup"] != "complete" {
		t.Fatal("incomplete retry")
	}
	checkSnapshotRecords(t, target, 1)
}

func checkSnapshotDamage(t *testing.T, root, snapshot string) {
	t.Helper()
	data := recoveryFixtureFile(t, snapshot)
	if len(data) < 6<<20 {
		t.Fatal("large pinned payload missing")
	}
	damaged := filepath.Join(root, "truncated.db")
	recoveryFixtureWriteNew(t, damaged, data[:len(data)/2])
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(damaged))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	tx, err := db.Begin()
	bad := false
	if err == nil {
		bad, err = recoveryChecksContext(t.Context(), tx)
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			t.Fatal(rollbackErr)
		}
	}
	if (!bad || err != nil) && !isSQLiteCorruption(err) {
		t.Fatalf("truncated backup not recognized: %v", err)
	}
	replacement := filepath.Join(root, "new-source.db")
	recoveryFixtureWriteNew(t, replacement, data)
	before, err := usageFileIdentity(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(replacement, replacement+".retained"); err != nil {
		t.Fatal(err)
	}
	recoveryFixtureWriteNew(t, replacement, data)
	if !errors.Is(verifySnapshotIdentity(replacement, before), errUsageOwnerIdentity) {
		t.Fatal("changed source identity accepted")
	}
	walDB, err := sql.Open("sqlite3", sqliteFileURL(replacement).String()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, walDB, "PRAGMA journal_mode=WAL")
	recoveryFixtureClose(t, walDB)
	alias := filepath.Join(root, "alias.db")
	stage := filepath.Join(root, "changing-source")
	if err = createRecoveryDirectory(stage); err != nil {
		t.Fatal(err)
	}
	linked := false
	opts := snapshotCopyOptions{afterBatch: func() {
		if !linked {
			if err := os.Link(replacement, alias); err != nil {
				t.Fatal(err)
			}
			linked = true
		}
	}}
	if result, err := opts.capture(t.Context(), replacement, stage, diagnosticOperationID()); !linked || result != "" || !errors.Is(err, errUsageOwnerIdentity) {
		t.Fatalf("did not reject alias added during backup: %v", err)
	}
	for _, path := range []string{alias, replacement} {
		dir := filepath.Join(root, diagnosticOperationID())
		if err := createRecoveryDirectory(dir); err != nil {
			t.Fatal(err)
		}
		if _, err = captureLegacySnapshot(t.Context(), path, dir, diagnosticOperationID()); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("source alias accepted: %v", err)
		}
	}
}

func exerciseCaptureRetry(t *testing.T, image legacyImage, reload bool) {
	resetModelRouterABIState(t)
	var events bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&events)
	defer log.SetOutput(previous)
	modelRouterABIState.Lock()
	modelRouterABIState.hostAttached = true
	modelRouterABIState.Unlock()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", time.Now().UTC().Add(-time.Hour))
	recoveryFixtureClose(t, f.db)
	writer, err := openSnapshotWriter(image, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if writer != nil {
			if err := writer.close(); err != nil {
				t.Error(err)
			}
		}
	}()
	if err = writer.exec("PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	p := registerUpgradeFixture(t, f.path)
	if p.upgrade == nil {
		t.Fatal("legacy owner not detected")
	}
	if _, err = p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{}); err != nil {
		t.Fatal(err)
	}
	u := p.upgrade
	root := upgradeDirectory(f.path)
	if reload {
		waitUpgradeWorker(t, u)
		if u.phase != "failed" || u.attempt != 3 || absentRecoveryFile(filepath.Join(root, "captured.json")) != nil {
			t.Fatal("capture failed without bounded retries", u.failure)
		}
		requireSnapshotBusy(t, u.failure)
		if err = p.quiesce(); err != nil {
			t.Fatal(err)
		}
	} else {
		for deadline := time.Now().Add(4 * time.Second); ; {
			u.mu.Lock()
			attempt := u.attempt
			u.mu.Unlock()
			if attempt >= 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("snapshot contention did not retry")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	prior := filepath.Join(root, u.id, "snapshot.db")
	info := recoveryFixtureStat(t, prior)
	if err = writer.exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	err = writer.close()
	writer = nil
	if err != nil {
		t.Fatal(err)
	}
	if reload {
		p = selectUpgradeFixture(t, f.path)
	} else {
		waitUpgradeWorker(t, u)
		modelRouterABIState.Lock()
		p = modelRouterABIState.plugin
		modelRouterABIState.Unlock()
	}
	if !reload && p.generation != nil {
		assertRetryCorrelation(t, events.String(), u, p.generation.ID)
	}
	if p.generation == nil || p.generation.CaptureID == u.id || p.generation.Retained != 1 || !os.SameFile(info, recoveryFixtureStat(t, prior)) || recoveryFixtureStat(t, prior).Size() != info.Size() {
		t.Fatal("retry reused a partial stage or lost evidence")
	}
	if recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", f.record) != 1 {
		t.Fatal("retry lost history")
	}
	if err = p.quiesce(); err != nil {
		t.Fatal(err)
	}
}

func assertRetryCorrelation(t *testing.T, logs string, u *usageUpgrade, generation string) {
	t.Helper()
	if u.attempt < 2 || generation == u.id {
		t.Fatal("retry did not allocate a new generation")
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(logs, "\n") {
		_, raw, ok := strings.Cut(line, "model_router.storage.migration ")
		if !ok {
			continue
		}
		var event struct {
			ID             string `json:"operation_id"`
			Generation     string `json:"store_generation"`
			Phase, Outcome string
			Attempt        int
		}
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatal(err)
		}
		if event.ID != u.id || event.Attempt < 1 || event.Attempt > u.attempt {
			t.Fatalf("uncorrelated %s event", event.Phase)
		}
		if event.Attempt == u.attempt {
			if event.Generation != generation {
				t.Fatalf("%s reported the wrong retry generation", event.Phase)
			}
			seen[event.Phase+"/"+event.Outcome] = true
		}
	}
	for _, key := range []string{"snapshot/completed", "captured/captured", "copy/progress", "verify/verified", "activation/published", "ready/resumed"} {
		if !seen[key] {
			t.Fatalf("missing retry event %s", key)
		}
	}
}
