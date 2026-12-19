//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const ownedStorageFaultVersion = "9.92.2"
const ownedStorageRawCallback = "NATIVE_STANDALONE_RAW_CALLBACK_SENTINEL"
const ownedStorageRawPrice = "NATIVE_STANDALONE_RAW_PRICE_SENTINEL"

const ownedStorageOutputOmitted = "[fixture capture limit exceeded]\n"

type ownedNativeStorageCapture struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	omitted bool
}

func (c *ownedNativeStorageCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := min(len(p), nativeStorageCaptureLimit-c.buf.Len())
	_, _ = c.buf.Write(p[:n])
	c.omitted = c.omitted || n != len(p)
	return len(p), nil
}

func (c *ownedNativeStorageCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.omitted {
		return ownedStorageOutputOmitted
	}
	return c.buf.String()
}

type ownedNativeStorageChild struct {
	proc   *exec.Cmd
	stdout ownedNativeStorageCapture
	stderr ownedNativeStorageCapture
	done   chan error
}

func startOwnedNativeStorageChild(t *testing.T, bin, library, mode, dataPath string) *ownedNativeStorageChild {
	t.Helper()
	yaml := fmt.Sprintf("enabled: true\ndata_path: %q\nroutes: []\n", dataPath)
	request, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte(yaml), SchemaVersion: registrationSchemaVersion})
	if err != nil {
		t.Fatal(err)
	}
	timeout := 45 * time.Second
	if mode == "prune-stall" {
		timeout = 60 * time.Second // includes the genuine 30-second watchdog, not a test clock
	} else if mode == "recovery-stall" {
		timeout = 95 * time.Second // recovery's first tick can precede an overdue scan batch
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	p := &ownedNativeStorageChild{proc: exec.CommandContext(ctx, bin, library, mode), done: make(chan error, 1)}
	p.proc.Dir = filepath.Dir(dataPath)
	p.proc.Env = recoveryFixtureChildEnvironment(t)
	p.proc.Stdin = bytes.NewReader(request)
	p.proc.Stdout, p.proc.Stderr = &p.stdout, &p.stderr
	if err := p.proc.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- p.proc.Wait(); close(p.done) }()
	t.Cleanup(func() {
		cancel()
		<-p.done
	})
	return p
}

func (p *ownedNativeStorageChild) wait(t *testing.T) {
	t.Helper()
	if err := <-p.done; err != nil {
		t.Fatalf("synthetic C callback process failed: %v (stdout=%d bytes, stderr=%d)", err, len(p.stdout.String()), len(p.stderr.String()))
	}
}

func (p *ownedNativeStorageChild) snapshot(t *testing.T, privatePath string) ([]nativeStorageDiagnostic, *abiEnvelope) {
	t.Helper()
	var events []nativeStorageDiagnostic
	var registration *abiEnvelope
	stdout, stderr := p.stdout.String(), p.stderr.String()
	for _, raw := range []string{stdout, stderr} {
		if raw == ownedStorageOutputOmitted || strings.Contains(raw, privatePath) ||
			strings.Contains(raw, ownedStorageRawCallback) || strings.Contains(raw, ownedStorageRawPrice) {
			t.Fatal("synthetic native output was omitted or contained protected input")
		}
	}
	lines := strings.Split(stdout, "\n")
	for _, line := range lines[:len(lines)-1] {
		if raw, ok := strings.CutPrefix(line, "owned-register "); ok {
			var envelope abiEnvelope
			if registration != nil || json.Unmarshal([]byte(raw), &envelope) != nil {
				t.Fatal("synthetic native fixture expected at most one complete registration response")
			}
			registration = &envelope
		}
		raw, ok := strings.CutPrefix(line, "owned-host.log ")
		if !ok {
			continue
		}
		var request struct {
			Level   string         `json:"level"`
			Message string         `json:"message"`
			Fields  map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Fatal("malformed C callback receipt")
		}
		name, _, _ := strings.Cut(request.Message, " ")
		if strings.HasPrefix(name, "model_router.storage.") {
			events = append(events, nativeStorageDiagnostic{name, "owned-host", request.Level, request.Fields})
		}
	}
	return events, registration
}

func (p *ownedNativeStorageChild) receipts(t *testing.T, privatePath string) []nativeStorageDiagnostic {
	t.Helper()
	events, registration := p.snapshot(t, privatePath)
	if registration == nil || registration.OK || registration.Error == nil {
		t.Fatal("missing actual failed candidate ABI registration result")
	}
	return events
}

func ownedNativeStorageOp(t *testing.T, begin, end nativeStorageDiagnostic) {
	t.Helper()
	generation, _ := begin.fields["store_generation"].(string)
	if !validRecoveryID(begin.op()) || !validNativeStorageGeneration(generation) || end.op() != begin.op() ||
		begin.fields["plugin_version"] != ownedStorageFaultVersion || end.fields["plugin_version"] != ownedStorageFaultVersion ||
		end.fields["store_generation"] != generation || begin.number("elapsed_ms") < 0 || end.number("elapsed_ms") < begin.number("elapsed_ms") {
		t.Fatal("standalone native receipt did not correlate across the same operation and generation")
	}
}

func ownedNativeStorageFallback(t *testing.T, binary, library string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.sqlite")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "UPDATE store_state SET prices_json=?", []byte(`{"revision":"`+ownedStorageRawPrice+`"}`))
	recoveryFixtureClose(t, db)
	before := recoveryFixtureFile(t, path)
	p := startOwnedNativeStorageChild(t, binary, library, "reject-log", path)
	p.wait(t)
	var begin, rejected, fallback nativeStorageDiagnostic
	for _, e := range p.receipts(t, path) {
		if e.is("open", "started", "info", "owned-host") {
			begin = e
		}
		if e.is("open", "blocked", "error", "owned-host") && e.fields["cause"] == "critical_state" && e.fields["phase"] == "inspect_shared" {
			rejected = e
		}
	}
	for _, line := range strings.Split(p.stderr.String(), "\n") {
		_, raw, found := strings.Cut(line, "[error] model_router.storage.open ")
		if !found {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			t.Fatal("unclean native fallback JSON")
		}
		if fields["cause"] == "critical_state" && fields["outcome"] == "blocked" && fields["phase"] == "inspect_shared" {
			fallback = nativeStorageDiagnostic{"model_router.storage.open", "stderr", "error", fields}
		}
	}
	if !strings.Contains(p.stdout.String(), "\nowned-host.log-refused\n") || fallback.fields["next_action"] != "preserve_files_and_inspect_store" ||
		fallback.fields["phase"] != "inspect_shared" || fallback.fields["durable_phase"] != "none" {
		t.Fatal("native callback refusal did not produce safe bounded stderr fallback")
	}
	ownedNativeStorageOp(t, begin, rejected)
	ownedNativeStorageOp(t, rejected, fallback)
	if !bytes.Equal(before, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("failing native registration changed the original fixture")
	}
}

func seedOwnedNativeStoragePrune(t *testing.T, path string) (storedUsageRecord, storedUsageRecord) {
	t.Helper()
	now := time.Now().UTC()
	old := recoveryFixtureRecord(3, now.Add(-31*24*time.Hour))
	keep := recoveryFixtureRecord(8, now.Add(-time.Minute))
	// A current, persisted WAL-mode source requires no compaction. Only
	// the real registration-time retention batch should attempt writes.
	db := recoveryFixtureVerified(t, path, now)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, old)
		recoveryFixturePut(t, tx, keep)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=19,last_prune_day='2001-01-01'")
	})
	recoveryFixtureClose(t, db)
	return old, keep
}

func ownedNativeStoragePruneLock(t *testing.T, binary, library string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.sqlite")
	old, keep := seedOwnedNativeStoragePrune(t, path)
	identity := recoveryFixtureStat(t, path)
	p := startOwnedNativeStorageChild(t, binary, library, "prune-lock", path)
	for deadline := time.Now().Add(8 * time.Second); ; {
		_, err := os.Stat(filepath.Join(dir, "owned-prune-entered"))
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("candidate did not reach its native prune callback: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	held, err := sql.Open("sqlite3", sqliteDSN(path, "WAL")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	held.SetMaxOpenConns(1)
	recoveryFixtureExec(t, held, "BEGIN IMMEDIATE")
	recoveryFixtureWriteNew(t, filepath.Join(dir, "owned-prune-continue"), []byte("writer held"))
	// Keep the separate writer until all bounded retries have actually failed.
	p.wait(t)
	recoveryFixtureExec(t, held, "ROLLBACK")
	recoveryFixtureClose(t, held)
	var start, failed nativeStorageDiagnostic
	retries := make([]nativeStorageDiagnostic, 0, 3)
	for _, e := range p.receipts(t, path) {
		switch {
		case e.is("prune", "started", "info", "owned-host"):
			start = e
		case e.is("prune", "retry", "warn", "owned-host"):
			retries = append(retries, e)
		case e.is("prune", "failed", "error", "owned-host"):
			failed = e
		case e.name == "model_router.storage.recovery" && e.fields["outcome"] != "table_checked":
			t.Fatal("operational maintenance failure triggered recovery")
		}
	}
	if len(retries) != 3 || failed.number("attempt") != 4 || failed.fields["next_action"] != "inspect_and_retry" {
		t.Fatal("candidate did not log a final typed prune failure after bounded backoff")
	}
	for i, e := range append(retries, failed) {
		ownedNativeStorageOp(t, start, e)
		code := e.number("sqlite_code")
		committed, _ := e.fields["committed"].(map[string]any)
		if (code != float64(sqlite3.ErrBusy) && code != float64(sqlite3.ErrLocked)) || e.number("sqlite_extended_code") < 1 ||
			e.number("attempt") != float64(i+1) || e.fields["phase"] != "requests" || e.fields["cause"] != "busy" ||
			committed["requests"] != float64(0) || i < 3 && e.fields["next_action"] != "bounded_backoff" {
			t.Fatal("real staged prune lock did not retain SQLite codes, phase, safe action or zero committed writes")
		}
	}
	if !os.SameFile(identity, recoveryFixtureStat(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("failed native maintenance replaced the fixture")
	}
	readOnly, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, readOnly)
	recoveryFixtureIntegrity(t, readOnly)
	recoveryFixtureParity(t, readOnly, map[int]storedUsageRecord{3: old, 8: keep})
	var day string
	if err := readOnly.QueryRow("SELECT last_prune_day FROM store_state").Scan(&day); err != nil || day != "2001-01-01" {
		t.Fatal("failed native maintenance advanced durable state")
	}
}

// Only the test-owned native host delays its reply to the prune-start log.
// The real Router watchdog, clock, SQLite pruning, and logger are unchanged.
// The release file is not created until the actual stall receipt is visible.
func ownedNativeStoragePruneStall(t *testing.T, binary, library string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.sqlite")
	old, keep := seedOwnedNativeStoragePrune(t, path)
	p := startOwnedNativeStorageChild(t, binary, library, "prune-stall", path)
	var start, stalled nativeStorageDiagnostic
	for deadline := time.Now().Add(43 * time.Second); ; {
		events, registration := p.snapshot(t, path)
		if registration != nil {
			t.Fatal("registration completed before the test-owned callback was released")
		}
		for _, e := range events {
			if e.is("prune", "started", "info", "owned-host") {
				start = e
			}
			if e.is("prune", "stalled", "warn", "owned-host") {
				stalled = e
			}
		}
		if stalled.op() != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("real prune watchdog did not report a bounded stall")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ownedNativeStorageOp(t, start, stalled)
	committed, _ := stalled.fields["committed"].(map[string]any)
	if stalled.fields["phase"] != "start" || stalled.number("attempt") != 1 || stalled.number("elapsed_ms") < 30000 ||
		stalled.number("last_completed_batch") != 0 || stalled.fields["next_action"] != "inspect_storage_io" ||
		stalled.fields["cutoff_utc"] != start.fields["cutoff_utc"] || stalled.fields["utc_day"] != start.fields["utc_day"] ||
		stalled.number("retention_days") != defaultRetentionDays {
		t.Fatal("stalled receipt did not preserve the real phase, last completed batch, cutoff and action")
	}
	for _, key := range []string{"requests", "expired_minute_groups", "operations", "events", "links", "owners", "rebuilt_minute_groups"} {
		if committed[key] != float64(0) {
			t.Fatal("pre-batch stall claimed committed work")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "owned-prune-entered")); err != nil {
		t.Fatal("owned callback never established its gate")
	}
	// Independently inspect the active store while the test-owned host
	// still holds the gate: the logged zero has a durable counterpart.
	func() {
		before, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		defer recoveryFixtureClose(t, before)
		recoveryFixtureParity(t, before, map[int]storedUsageRecord{3: old, 8: keep})
		var day string
		if err = before.QueryRow("SELECT last_prune_day FROM store_state").Scan(&day); err != nil || day != "2001-01-01" {
			t.Fatal("pre-batch stall changed the durable prune marker")
		}
	}()
	recoveryFixtureWriteNew(t, filepath.Join(dir, "owned-prune-continue"), []byte("release after watchdog receipt"))
	p.wait(t)
	events, registration := p.snapshot(t, path)
	if registration == nil || !registration.OK || registration.Error != nil {
		t.Fatal("native registration did not succeed after releasing the stalled callback")
	}
	var done nativeStorageDiagnostic
	for _, e := range events {
		if e.is("prune", "complete", "info", "owned-host") && e.op() == start.op() {
			done = e
		}
	}
	ownedNativeStorageOp(t, stalled, done)
	final, _ := done.fields["committed"].(map[string]any)
	if done.number("attempt") != 1 || done.fields["phase"] != "day_marker" ||
		final["requests"] != float64(1) || done.fields["next_action"] != "none" {
		t.Fatal("release did not complete the same prune operation on its first attempt")
	}
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	recoveryFixtureParity(t, active, map[int]storedUsageRecord{8: keep})
	recoveryFixtureIntegrity(t, active)
	var day string
	if err = active.QueryRow("SELECT last_prune_day FROM store_state").Scan(&day); err != nil || day != done.fields["utc_day"] {
		t.Fatal("successful receipt and durable prune day differ")
	}
}

// Pause only the test-owned ABI callback immediately after real recovery
// copied and committed the request table. The candidate never receives a
// clock override, stage callback, or modified CPA host.
func ownedNativeStorageRecoveryStall(t *testing.T, binary, library string) {
	t.Helper()
	const records, batches = 520, 2 // One 512-row committed batch and its final eight rows.
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "fixture.sqlite")
	stamp := time.Now().UTC().Add(-time.Hour)
	db := recoveryFixtureNew(t, path, false)
	want := make(map[int]storedUsageRecord, records)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for id := 1; id <= records; id++ {
			r := recoveryFixtureRecord(id, stamp)
			recoveryFixturePut(t, tx, r)
			want[id] = r
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=?", records+1)
	})
	recoveryFixtureClose(t, db)
	prepareOfflineRecoveryFixture(t, path)
	identity := recoveryFixtureStat(t, path)
	p := startOwnedNativeStorageChild(t, binary, library, "recovery-stall", path)
	var start, table, stalled nativeStorageDiagnostic
	for deadline := time.Now().Add(74 * time.Second); ; {
		events, registration := p.snapshot(t, path)
		if registration != nil {
			t.Fatal("registration unexpectedly completed before release of the recovery callback")
		}
		for _, e := range events {
			if e.is("open", "started", "info", "owned-host") {
				start = e
			}
			if e.is("recovery", "table_checked", "info", "owned-host") && e.fields["phase"] == "copy_history" && e.fields["table"] == "requests" {
				table = e
			}
			if e.is("recovery", "stalled", "warn", "owned-host") {
				stalled = e
			}
		}
		if stalled.op() != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("real recovery watchdog failed to report the paused committed scan")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ownedNativeStorageOp(t, start, table)
	ownedNativeStorageOp(t, table, stalled)
	if table.fields["durable_phase"] != "copying" || table.number("completed_batches") != batches ||
		table.number("retained") != records || table.fields["unknown_loss"] != false ||
		stalled.fields["phase"] != "copy_history" || stalled.fields["durable_phase"] != "copying" || stalled.fields["table"] != "requests" ||
		stalled.number("attempt") != 1 || stalled.number("elapsed_ms") < 30000 || stalled.number("completed_batches") != batches ||
		stalled.fields["next_action"] != "check_storage_capacity_and_io" {
		t.Fatal("recovery watchdog did not report the actual phase, table, last committed batch, and safe action")
	}
	if _, err := os.Stat(filepath.Join(dir, "owned-recovery-entered")); err != nil {
		t.Fatal("owned host did not actually establish its recovery gate")
	}
	marker, err := readRecoveryMarker(path)
	if err != nil || marker == nil || marker.ID != stalled.op() || marker.Phase != "copying" || marker.Stage == "" ||
		!os.SameFile(identity, recoveryFixtureStat(t, path)) {
		t.Fatalf("paused copy started moving the live path, or lost its operation: %v", err)
	}
	// The independent reader must see committed stage contents while the
	// watchdog is reporting its bounded progress, before promotion.
	stage := filepath.Join(recoveryPrivateDir(path, marker.ID), "stage-"+marker.Stage)
	func() {
		copied, err := sql.Open("sqlite3", sqliteReadOnlyDSN(stage))
		if err != nil {
			t.Fatal(err)
		}
		defer recoveryFixtureClose(t, copied)
		recoveryFixtureParity(t, copied, want)
	}()
	recoveryFixtureWriteNew(t, filepath.Join(dir, "owned-recovery-continue"), []byte("release after scan stall receipt"))
	p.wait(t)
	events, registration := p.snapshot(t, path)
	if registration == nil || !registration.OK || registration.Error != nil {
		t.Fatal("native registration did not resume after releasing the recovery scan")
	}
	var copied, verified nativeStorageDiagnostic
	for _, e := range events {
		if e.is("recovery", "completed", "info", "owned-host") && e.op() == start.op() {
			copied = e
		}
		if e.is("open", "verified", "info", "owned-host") && e.op() == start.op() {
			verified = e
		}
	}
	ownedNativeStorageOp(t, stalled, copied)
	ownedNativeStorageOp(t, copied, verified)
	if copied.number("retained_requests") != records || copied.fields["settings_parity"] != true ||
		copied.fields["durable_phase"] != "verified" || verified.fields["durable_phase"] != "verified" ||
		verified.number("attempt") != 1 {
		t.Fatal("the same recovery scan did not complete promotion with retained data")
	}
	if _, err := os.Lstat(recoveryMarkerName(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("candidate left an interrupted marker after verified promotion")
	}
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	recoveryFixtureIntegrity(t, active)
	recoveryFixtureParity(t, active, want)
}

// Supplemental to the stock CPA tests. This hosts only the candidate C
// library with a test-created callback table, not a CPA process or patch.
func TestSQLiteStorageDiagnosticsWithOwnedNativeABITable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("standalone C ABI fixture currently targets Linux dlopen")
	}
	dir := t.TempDir()
	library := filepath.Join(dir, "model-router.so")
	harness := filepath.Join(dir, "owned-storage-host")
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+ownedStorageFaultVersion, "-o", library, ".")
	runSmokeCommand(t, ".", "cc", "-std=c11", "-Wall", "-Wextra", "-Werror", "-Wno-unused-function",
		"-I", dir, "-o", harness, filepath.Join("tests", "fixtures", "model_router_storage_host.c"), "-ldl")
	t.Run("real_callback_refusal_fallback", func(t *testing.T) { ownedNativeStorageFallback(t, harness, library) })
	t.Run("real_prune_retry_exhaustion", func(t *testing.T) { ownedNativeStoragePruneLock(t, harness, library) })
	t.Run("real_prune_watchdog_stall", func(t *testing.T) { ownedNativeStoragePruneStall(t, harness, library) })
	t.Run("real_recovery_scan_watchdog_stall", func(t *testing.T) { ownedNativeStorageRecoveryStall(t, harness, library) })
}
