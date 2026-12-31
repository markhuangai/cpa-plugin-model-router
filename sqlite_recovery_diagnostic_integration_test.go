//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const (
	storageDiagVersion       = "9.92.1"
	storageDiagPathSentinel  = "NATIVE_STORAGE_PRIVATE_PATH_SENTINEL"
	storageDiagPriceSentinel = "NATIVE_STORAGE_PRIVATE_PRICE_SENTINEL"
	storageDiagBodySentinel  = "NATIVE_STORAGE_PRIVATE_PAYLOAD_SENTINEL"
	storageDiagEventSentinel = "NATIVE_STORAGE_PRIVATE_EVENT_SENTINEL"
)

type nativeStorageDiagnostic struct {
	name, sink, level string
	fields            map[string]any
}

type nativeStorageFixture struct {
	dir, path, base, artifact string
	process                   *smokeCPAProcess
}

func startNativeStorageFixture(t *testing.T, dir, binary string, debug bool) nativeStorageFixture {
	t.Helper()
	return startNativeStorageFixtureAt(t, dir, binary, debug, filepath.Join(dir, storageDiagPathSentinel+".sqlite"))
}
func startNativeStorageFixtureAt(t *testing.T, dir, binary string, debug bool, path string) nativeStorageFixture {
	t.Helper()
	plugins := filepath.Join(dir, "plugins")
	if err := os.Mkdir(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	port := reserveLocalPort(t)
	config := fmt.Sprintf(`config-version: 8
server:
  host: "127.0.0.1"
  port: %d
oauth:
  auth-dir: %q
access:
  api-keys: ["local-test-key"]
routing:
  retry:
    request-retry: 0
observability:
  logs:
    debug: %t
    logging-to-file: true
    logs-max-total-size-mb: 100
    request-log: false
management:
  allow-remote: false
  secret-key: "local-management-key"
  disable-control-panel: true
plugins:
  enabled: true
  dir: %q
  configs:
    model-router:
      enabled: true
      data_path: %q
      retention_days: 7
      routes: []
`, port, filepath.Join(dir, "auth"), debug, plugins, path)
	configPath := filepath.Join(dir, "config.yaml")
	recoveryFixtureWriteNew(t, configPath, []byte(config))
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	// No library is discoverable during CPA bootstrap. The subsequent real
	// config reload is after the requested log level and file sink are live.
	process := startSmokeCPA(t, binary, configPath, base)
	return nativeStorageFixture{dir, path, base, filepath.Join(plugins, "model-router"+sharedLibraryExtension()), process}
}

func (f nativeStorageFixture) discover(t *testing.T, library string) <-chan error {
	t.Helper()
	staged := filepath.Join(f.dir, "plugin-staged.bin")
	recoveryFixtureWriteNew(t, staged, recoveryFixtureFile(t, library))
	if err := os.Rename(staged, f.artifact); err != nil {
		t.Fatal(err)
	}
	answer := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, http.MethodPatch, f.base+cpaRouterConfigPath, strings.NewReader(`{"priority":717}`))
		if err != nil {
			answer <- err
			return
		}
		r.Header.Set("Authorization", "Bearer local-management-key")
		r.Header.Set("Content-Type", "application/json")
		response, err := (&http.Client{Transport: &http.Transport{}}).Do(r) // explicit no-proxy loopback
		if err != nil {
			answer <- err
			return
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			answer <- fmt.Errorf("local discovery config returned HTTP %d", response.StatusCode)
			return
		}
		answer <- nil
	}()
	return answer
}

func nativeStorageWaitDiscovery(t *testing.T, answer <-chan error) {
	t.Helper()
	select {
	case err := <-answer:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(21 * time.Second):
		t.Fatal("local discovery config did not complete")
	}
}

const nativeStorageCaptureLimit = 512 << 10

func (f nativeStorageFixture) readEvents(t *testing.T) []nativeStorageDiagnostic {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.dir, "logs", "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var disk bytes.Buffer
	for _, name := range files {
		file, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) { // native rotation can race the listing
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		_, copied := io.Copy(&disk, io.LimitReader(file, int64(nativeStorageCaptureLimit-disk.Len()+1)))
		if err = errors.Join(copied, file.Close()); err != nil {
			t.Fatal(err)
		}
		if disk.Len() > nativeStorageCaptureLimit {
			t.Fatal("CPA file diagnostics exceeded the fixture capture limit")
		}
	}
	var result []nativeStorageDiagnostic
	for _, captured := range []struct{ sink, text string }{
		{"cpa-file", disk.String()}, {"child-stdio", f.process.logs.String()},
	} {
		if len(captured.text) > nativeStorageCaptureLimit {
			t.Fatal("CPA diagnostics exceeded the fixture capture limit")
		}
		for _, secret := range []string{f.path, storageDiagPathSentinel, storageDiagPriceSentinel, storageDiagBodySentinel,
			storageDiagEventSentinel, "local-management-key", "local-test-key"} {
			if strings.Contains(captured.text, secret) {
				t.Fatalf("%s contained a private fixture input", captured.sink)
			}
		}
		// Do not decode an in-progress write. CPA appends records one line
		// at a time; each decoder accepts the host's trailing log metadata.
		lines := strings.Split(captured.text, "\n")
		for _, line := range lines[:len(lines)-1] {
			at := strings.Index(line, "model_router.storage.")
			if at < 0 {
				continue
			}
			name, raw, hasJSON := strings.Cut(line[at:], " ")
			if name != "model_router.storage.open" && name != "model_router.storage.recovery" && name != "model_router.storage.prune" {
				continue
			}
			level := ""
			for _, candidate := range []string{"debug", "info", "warn", "error"} {
				if strings.Contains(line[:at], "["+candidate+"]") || strings.Contains(line[:at], fmt.Sprintf("[%-5s]", candidate)) {
					level = candidate
					break
				}
			}
			var fields map[string]any
			if !hasJSON || level == "" || len(line) > 32<<10 || json.NewDecoder(strings.NewReader(raw)).Decode(&fields) != nil {
				t.Fatalf("malformed or oversized %s receipt in %s (%d bytes)", name, captured.sink, len(line))
			}
			result = append(result, nativeStorageDiagnostic{name, captured.sink, level, fields})
		}
	}
	return result
}

func waitNativeStorageEvent(t *testing.T, f nativeStorageFixture, timeout time.Duration, match func(nativeStorageDiagnostic) bool) nativeStorageDiagnostic {
	t.Helper()
	for deadline := time.Now().Add(timeout); ; {
		for _, e := range f.readEvents(t) {
			if match(e) {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("missing expected bounded native SQLite diagnostic")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (e nativeStorageDiagnostic) is(name, outcome, level, sink string) bool {
	return e.name == "model_router.storage."+name && e.fields["outcome"] == outcome && e.level == level && e.sink == sink
}

func (e nativeStorageDiagnostic) op() string {
	id, _ := e.fields["operation_id"].(string)
	return id
}

func (e nativeStorageDiagnostic) number(name string) float64 {
	n, ok := e.fields[name].(float64)
	if !ok {
		return -1
	}
	return n
}

func nativeStorageAssertSafe(t *testing.T, e nativeStorageDiagnostic) {
	t.Helper()
	generation, _ := e.fields["store_generation"].(string)
	phase, _ := e.fields["phase"].(string)
	if !validRecoveryID(e.op()) || !validRecoveryID(generation) || phase == "" ||
		e.fields["plugin_version"] != storageDiagVersion || e.number("attempt") < 1 || e.number("elapsed_ms") < 0 {
		t.Fatalf("unsafe or incomplete %s/%v correlation fields", e.name, e.fields["outcome"])
	}
}

func nativeStorageSameOperation(t *testing.T, before, after nativeStorageDiagnostic) {
	t.Helper()
	nativeStorageAssertSafe(t, before)
	nativeStorageAssertSafe(t, after)
	if before.op() != after.op() || before.fields["store_generation"] != after.fields["store_generation"] ||
		before.number("elapsed_ms") > after.number("elapsed_ms") {
		t.Fatalf("operation is not correlated across %v and %v", before.fields["outcome"], after.fields["outcome"])
	}
}

func nativeStorageBlockedCritical(t *testing.T, f nativeStorageFixture, library string) {
	t.Helper()
	db := recoveryFixtureNew(t, f.path, false)
	badPrice := []byte(`{"schema_version":1,"revision":"` + storageDiagPriceSentinel + `"}`)
	recoveryFixtureExec(t, db, "UPDATE store_state SET prices_json = ?", badPrice)
	recoveryFixtureClose(t, db)
	before := recoveryFixtureFile(t, f.path)
	info := recoveryFixtureStat(t, f.path)
	discovery := f.discover(t, library)
	block := waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "inspect" && e.fields["cause"] == "critical_state"
	})
	start := waitNativeStorageEvent(t, f, time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("open", "started", "info", "cpa-file") && e.op() == block.op()
	})
	nativeStorageSameOperation(t, start, block)
	if block.fields["next_action"] != "preserve_files_and_inspect_store" || block.fields["durable_phase"] != "none" {
		t.Fatal("critical-state block omitted the safe action or claimed a durable transition")
	}
	if block.number("sqlite_code") != -1 {
		t.Fatal("unreadable critical settings fabricated a SQLite driver code")
	}
	nativeStorageWaitDiscovery(t, discovery)
	waitForStockRouterVersion(t, f.base, storageDiagVersion)
	if status := getSmokeManagementJSON[storageStatus](t, f.base, modelRouterUsageBasePath+"/status"); !status.Locked || status.Message == "" {
		t.Fatal("damaged settings did not lock editing")
	}
	f.process.Stop()
	if !bytes.Equal(recoveryFixtureFile(t, f.path), before) || !os.SameFile(info, recoveryFixtureStat(t, f.path)) || len(recoveryFixtureArchives(t, f.path)) != 0 {
		t.Fatal("routing-only registration changed the original")
	}
	for _, e := range f.readEvents(t) {
		if e.op() == block.op() && (e.name == "model_router.storage.recovery" || e.fields["outcome"] == "verified") {
			t.Fatal("same blocked operation reported repair or verified service")
		}
	}
}

func nativeStorageBlockedNonDirectory(t *testing.T, dir, stock, library string, debug bool) {
	t.Helper()
	part := filepath.Join(dir, storageDiagPathSentinel+"-non-directory")
	recoveryFixtureWriteNew(t, part, []byte("synthetic file blocks the configured parent"))
	f := startNativeStorageFixtureAt(t, dir, stock, debug, filepath.Join(part, "fixture.sqlite"))
	discovery := f.discover(t, library)
	block := waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "inspect_upgrade_directory"
	})
	nativeStorageAssertSafe(t, block)
	nativeStorageWaitDiscovery(t, discovery)
	waitForStockRouterVersion(t, f.base, "")
	f.process.Stop()
	_ = f.readEvents(t) // All captured logs, including CPA's own lifecycle WARN, must omit the sentinel.
	raw := f.process.logs.String()
	files, err := filepath.Glob(filepath.Join(dir, "logs", "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		raw += string(recoveryFixtureFile(t, name))
	}
	msg := "usage storage open failed: operation_id=" + block.op()
	action, _ := block.fields["next_action"].(string)
	if action == "" || !strings.Contains(raw, msg) || !strings.Contains(raw, "next_action="+action) {
		t.Fatal("stock CPA did not report the correlated safe lifecycle failure")
	}
}

func nativeStorageBlockedBySQLiteLock(t *testing.T, f nativeStorageFixture, library string) {
	t.Helper()
	db := recoveryFixtureNew(t, f.path, true)
	recoveryFixtureClose(t, db)
	held, err := sql.Open("sqlite3", sqliteDSN(f.path, "DELETE")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	held.SetMaxOpenConns(1)
	recoveryFixtureExec(t, held, "BEGIN EXCLUSIVE")
	discovery := f.discover(t, library)
	block := waitNativeStorageEvent(t, f, 13*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "inspect" && e.fields["cause"] == "busy"
	})
	start := waitNativeStorageEvent(t, f, time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("open", "started", "info", "cpa-file") && e.op() == block.op()
	})
	nativeStorageSameOperation(t, start, block)
	code := block.number("sqlite_code")
	if (code != float64(sqlite3.ErrBusy) && code != float64(sqlite3.ErrLocked)) || block.number("sqlite_extended_code") < 1 ||
		block.fields["next_action"] != "stop_other_writer_then_retry" || block.fields["durable_phase"] != "none" {
		t.Fatal("native SQLite lock refusal did not contain typed codes, retry action and unchanged durable phase")
	}
	nativeStorageWaitDiscovery(t, discovery)
	waitForStockRouterVersion(t, f.base, "")
	f.process.Stop()
	recoveryFixtureExec(t, held, "ROLLBACK")
	recoveryFixtureClose(t, held)
	if len(recoveryFixtureArchives(t, f.path)) != 0 {
		t.Fatal("incompatible SQLite lock caused quarantine")
	}
	if _, err := os.Lstat(recoveryMarkerName(f.path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SQLite contention unexpectedly created a recovery transaction: %v", err)
	}
	_ = f.readEvents(t)
}

func nativeStoragePrune(t *testing.T, f nativeStorageFixture, library string) {
	t.Helper()
	now := time.Now().UTC()
	old := recoveryFixtureRecord(3, now.Add(-31*24*time.Hour))
	keep := recoveryFixtureRecord(8, now.Add(-8*24*time.Hour)) // Must survive even with legacy retention_days: 7.
	db, err := createUsageDatabase(f.path)
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, old)
		recoveryFixturePut(t, tx, keep)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=19,last_prune_day='2001-01-01'")
	})
	recoveryFixtureClose(t, db)
	discovery := f.discover(t, library)
	start := waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("prune", "started", "info", "cpa-file")
	})
	complete := waitNativeStorageEvent(t, f, 8*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.op() == start.op() && e.is("prune", "complete", "info", "cpa-file")
	})
	nativeStorageSameOperation(t, start, complete)
	committed, _ := complete.fields["committed"].(map[string]any)
	stamp, _ := complete.fields["cutoff_utc"].(string)
	cutoff, err := time.Parse(time.RFC3339Nano, stamp)
	day := cutoff.Add(30 * 24 * time.Hour).UTC().Format(time.DateOnly)
	if err != nil || complete.number("retention_days") != 30 || complete.fields["utc_day"] != day ||
		complete.number("attempt") != 1 || committed["requests"] != float64(1) || complete.fields["phase"] != "day_marker" ||
		complete.fields["next_action"] != "none" {
		t.Fatal("native prune completion omitted the UTC cutoff, committed deletion or successful day")
	}
	nativeStorageWaitDiscovery(t, discovery)
	waitForStockRouterVersion(t, f.base, storageDiagVersion)
	f.process.Stop()
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(f.path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	if recoveryFixtureInt(t, active, "SELECT count(*) FROM requests") != 1 || recoveryFixtureInt(t, active, "SELECT count(*) FROM requests WHERE sequence=8 AND requested_at_ns=? AND payload=?", keep.RequestedAt.UnixNano(), recoveryFixtureJSON(t, keep)) != 1 {
		t.Fatal("incorrect surviving request")
	}
	recoveryFixtureIntegrity(t, active)
	var durableDay string
	if err = active.QueryRow("SELECT last_prune_day FROM store_state").Scan(&durableDay); err != nil || durableDay != day {
		t.Fatal("closed database does not agree with logged successful prune day")
	}
	for _, e := range f.readEvents(t) {
		if e.name != "model_router.storage.recovery" {
			continue
		}
		// A healthy genuine open can log ordinary table validation.
		switch e.fields["outcome"] {
		case "resuming", "stage_verified", "quarantined", "completed":
			t.Fatal("healthy current store incorrectly became a recovery")
		}
	}
}

func nativeStorageRetryRouteOrderSchema(t *testing.T, f nativeStorageFixture, library string) {
	t.Helper()
	db, err := createUsageDatabase(f.path)
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, `DROP TABLE route_display_order`)
	recoveryFixtureClose(t, db)

	writer, err := openExistingUsagePool(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, writer)
	tx, err := writer.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	recoveryFixtureExec(t, tx, `UPDATE store_state SET next_sequence=next_sequence WHERE id=1`)
	discovery := f.discover(t, library)
	// Keep the writer locked until CPA reports the actual schema retry.
	retry := waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("prune", "retry", "warn", "cpa-file") && e.fields["phase"] == "route_order_schema"
	})
	if code := retry.number("sqlite_code"); retry.number("attempt") != 1 ||
		(code != float64(sqlite3.ErrBusy) && code != float64(sqlite3.ErrLocked)) {
		t.Fatal("first schema retry did not report typed SQLite contention")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	complete := waitNativeStorageEvent(t, f, 8*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("prune", "complete", "info", "cpa-file") && e.op() == retry.op()
	})
	if complete.number("attempt") != 2 {
		t.Fatalf("startup completed on attempt %v, want 2", complete.number("attempt"))
	}
	nativeStorageWaitDiscovery(t, discovery)
	waitForStockRouterVersion(t, f.base, storageDiagVersion)
	order := getSmokeManagementJSON[testRouteOrder](t, f.base, testRouteOrderPath)
	if order.Revision != 0 || order.Aliases == nil || len(order.Aliases) != 0 {
		t.Fatalf("unexpected fresh display order after retry: %#v", order)
	}
}

func TestSQLiteNativeStorageDiagnosticsWithCLIProxyAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native CPA diagnostics fixture runs on Unix")
	}
	source := os.Getenv("CPA_SOURCE")
	if source == "" {
		source = filepath.Join("..", "CLIProxyAPI")
	}
	source, err := filepath.Abs(source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(source, "go.mod")); err != nil {
		t.Fatal("CPA_SOURCE does not select the staged minimum CPA tree")
	}
	buildDir := t.TempDir()
	library := filepath.Join(buildDir, "model-router"+sharedLibraryExtension())
	stock := filepath.Join(buildDir, "cli-proxy-api")
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+storageDiagVersion, "-o", library, ".")
	runSmokeCommand(t, source, "go", "build", "-o", stock, "./cmd/server")
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%t", debug), func(t *testing.T) {
			t.Run("path_bearing_os_error_redacted", func(t *testing.T) {
				nativeStorageBlockedNonDirectory(t, t.TempDir(), stock, library, debug)
			})
			t.Run("blocked_critical", func(t *testing.T) {
				nativeStorageBlockedCritical(t, startNativeStorageFixture(t, t.TempDir(), stock, debug), library)
			})
			t.Run("typed_sqlite_lock_refusal", func(t *testing.T) {
				nativeStorageBlockedBySQLiteLock(t, startNativeStorageFixture(t, t.TempDir(), stock, debug), library)
			})
			t.Run("healthy_prune_and_day_marker", func(t *testing.T) {
				nativeStoragePrune(t, startNativeStorageFixture(t, t.TempDir(), stock, debug), library)
			})
		})
	}
	t.Run("route_order_schema_retry", func(t *testing.T) {
		nativeStorageRetryRouteOrderSchema(t, startNativeStorageFixture(t, t.TempDir(), stock, false), library)
	})
}
