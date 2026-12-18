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

// Only require an opaque safe correlation token, not an owner/lock identity.
func validNativeStorageGeneration(token string) bool {
	return validRecoveryID(token)
}

func nativeStorageAssertSafe(t *testing.T, e nativeStorageDiagnostic) {
	t.Helper()
	generation, _ := e.fields["store_generation"].(string)
	phase, _ := e.fields["phase"].(string)
	if !validRecoveryID(e.op()) || !validNativeStorageGeneration(generation) || phase == "" ||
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

func (f nativeStorageFixture) effective(t *testing.T, expected bool) {
	t.Helper()
	type pluginStatus struct {
		Plugins []struct {
			ID               string `json:"id"`
			Registered       bool   `json:"registered"`
			EffectiveEnabled bool   `json:"effective_enabled"`
			Metadata         struct {
				Version string `json:"version"`
			} `json:"metadata"`
		} `json:"plugins"`
	}
	for deadline := time.Now().Add(4 * time.Second); ; {
		var snap pluginStatus
		if err := requestSmokeManagementJSON(f.base, "/v8/management/plugins", &snap); err == nil {
			registered := false
			for _, p := range snap.Plugins {
				if p.ID != pluginID {
					continue
				}
				if !expected && (p.Registered || p.EffectiveEnabled) {
					t.Fatal("blocked store remained registered or effective")
				}
				if p.Registered && p.EffectiveEnabled && p.Metadata.Version == storageDiagVersion {
					registered = true
				}
			}
			if expected == registered {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("native effective registration did not reach %t", expected)
		}
		time.Sleep(25 * time.Millisecond)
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
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "inspect_shared" && e.fields["cause"] == "critical_state"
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
	f.effective(t, false)
	f.process.Stop()
	if !bytes.Equal(recoveryFixtureFile(t, f.path), before) || !os.SameFile(info, recoveryFixtureStat(t, f.path)) || len(recoveryFixtureArchives(t, f.path)) != 0 {
		t.Fatal("refused native registration changed the original")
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
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "resolve_usage_path"
	})
	nativeStorageAssertSafe(t, block)
	nativeStorageWaitDiscovery(t, discovery)
	f.effective(t, false)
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

func seedNativeStorageDamage(t *testing.T, path string) (map[int]storedUsageRecord, []byte) {
	t.Helper()
	const count = 128
	now := time.Now().UTC()
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "PRAGMA secure_delete=ON")
	recoveryFixtureExec(t, db, "PRAGMA foreign_keys=OFF")
	all := make(map[int]storedUsageRecord, count)
	tag := func(id int) string { return fmt.Sprintf("native-disposable-row-%06d:", id) }
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		for n := range count {
			id := 2*n + 1
			stamp := now.Add(-time.Hour + time.Duration(n)*time.Second)
			if n == count-1 {
				stamp = now.Add(-31 * 24 * time.Hour)
			}
			record := recoveryFixtureRecord(id, stamp)
			record.MaskedAPIKey = tag(id) + storageDiagBodySentinel + strings.Repeat("s", 90)
			recoveryFixturePut(t, tx, record)
			all[id] = record
		}
		prices := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: 41, SyncSettings: defaultPriceSyncSettings(),
			Prices: map[string]modelPrice{storageDiagPriceSentinel: {tokenRates: tokenRates{Input: 1}, Source: priceSourceManual}}}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=444, prices_json=?", recoveryFixtureJSON(t, prices))
		// Keep the fixture marker while making one readable row invalid, on
		// a page far from the physical defect.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(recoveryFixtureJSON(t, all[3]), &fields); err != nil {
			t.Fatal(err)
		}
		fields["requested_at"] = json.RawMessage("false")
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=3", recoveryFixtureJSON(t, fields))
		orphan := activityEvent{Time: now.Add(-time.Minute), Event: storageDiagEventSentinel}
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_events VALUES('no-operation',1,?)", recoveryFixtureJSON(t, orphan))
	})
	recoveryFixtureExec(t, db, "VACUUM") // remove free copies of fixture markers before locating a leaf
	pageSize := int(recoveryFixtureInt(t, db, "PRAGMA page_size"))
	recoveryFixtureClose(t, db)
	raw := recoveryFixtureFile(t, path)
	if pageSize <= 0 || len(raw)%pageSize != 0 {
		t.Fatal("unexpected disposable SQLite geometry")
	}
	pages := make(map[int]int, count)
	for id := range all {
		marker := []byte(tag(id))
		at := bytes.Index(raw, marker)
		if at < pageSize || bytes.Index(raw[at+len(marker):], marker) != -1 {
			t.Fatalf("disposable row %d was not unique", id)
		}
		pages[id] = at / pageSize
	}
	hit := pages[count+1]
	if hit == pages[1] || hit == pages[3] || hit == pages[2*count-3] || hit == pages[2*count-1] {
		t.Fatal("selected leaf does not isolate the wanted middle damage")
	}
	// No format parser or real data file; SQLite reports the page size
	// and uniquely authored fixture text identifies a disposable leaf.
	clear(raw[hit*pageSize : (hit+1)*pageSize])
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	want := make(map[int]storedUsageRecord)
	for id, record := range all {
		if pages[id] != hit && id != 3 && id != 2*count-1 {
			want[id] = record
		}
	}
	if len(want) >= count-2 || len(want) <= 2 {
		t.Fatal("fixture did not isolate meaningful partial loss")
	}
	return want, raw
}

func nativeStorageDamaged(t *testing.T, f nativeStorageFixture, library string) {
	t.Helper()
	want, before := seedNativeStorageDamage(t, f.path)
	prepareOfflineRecoveryFixture(t, f.path)
	discovery := f.discover(t, library)
	stage := waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
		return e.is("recovery", "stage_verified", "warn", "cpa-file") && e.fields["reason"] == "history_damage"
	})
	only := func(name, outcome, level string, accept func(nativeStorageDiagnostic) bool) nativeStorageDiagnostic {
		t.Helper()
		return waitNativeStorageEvent(t, f, 5*time.Second, func(e nativeStorageDiagnostic) bool {
			return e.op() == stage.op() && e.is(name, outcome, level, "cpa-file") && (accept == nil || accept(e))
		})
	}
	begin := only("open", "started", "info", nil)
	source := only("recovery", "source_integrity_checked", "info", nil)
	requests := only("recovery", "table_checked", "info", func(e nativeStorageDiagnostic) bool {
		return e.fields["table"] == "requests" && e.fields["unknown_loss"] == true
	})
	events := only("recovery", "table_checked", "info", func(e nativeStorageDiagnostic) bool {
		return e.fields["table"] == "route_activity_events" && e.number("orphan") == 1
	})
	installed := only("recovery", "installed_verified", "info", nil)
	quarantine := only("recovery", "quarantined", "warn", nil)
	complete := only("recovery", "completed", "info", nil)
	verified := only("open", "verified", "info", nil)
	for _, e := range []nativeStorageDiagnostic{source, requests, events, stage, installed, quarantine, complete, verified} {
		nativeStorageSameOperation(t, begin, e)
	}
	unknown, _ := quarantine.fields["unknown_loss"].(map[string]any)
	durable, _ := stage.fields["durable_phase"].(string)
	if requests.number("retained") != float64(len(want)) || requests.number("invalid") != 1 || requests.number("expired") != 1 ||
		stage.fields["settings_parity"] != true || stage.number("sequence") != 444 || stage.number("price_revision") != 41 ||
		source.fields["source_integrity"] != "damaged" || stage.fields["expected_integrity"] != "ok" ||
		stage.fields["verified_stage_integrity"] != "ok" || installed.fields["verified_installed_integrity"] != "ok" ||
		installed.fields["settings_parity"] != true ||
		stage.number("source_bytes") != float64(len(before)) || stage.number("stage_bytes") < 1 || stage.number("cutoff_ns") < 1 ||
		stage.number("policy_version") != recoveryPolicyVersion || durable == "" ||
		unknown["requests"] != true || quarantine.fields["quarantine_id"] != stage.op() ||
		quarantine.fields["next_action"] != "preserve_quarantine_until_operator_review" {
		t.Fatal("native receipt does not reconstruct known drop counts, unknown history loss, integrity, settings and next action")
	}
	nativeStorageWaitDiscovery(t, discovery)
	f.effective(t, true)
	f.process.Stop()
	archive := recoveryFixtureOnlyArchive(t, f.path, before)
	if filepath.Base(filepath.Dir(archive)) != filepath.Base(f.path)+".recovery-"+stage.op() {
		t.Fatal("logged quarantine identity does not name the exact artifact")
	}
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(f.path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	recoveryFixtureIntegrity(t, active)
	recoveryFixtureParity(t, active, want)
	if got := recoveryFixtureInt(t, active, "SELECT next_sequence FROM store_state"); got != 444 {
		t.Fatal("durable source sequence was lost")
	}
	if got, err := priceBookFromSQLite(active); err != nil || got.Revision != 41 || got.Prices[storageDiagPriceSentinel].Input != 1 {
		t.Fatal("durable settings did not match logged parity")
	}
	_ = f.readEvents(t) // Check the complete closed logs, including late output.
}

// Use a real incompatible SQLite lock in the test process. The pinned
// CPA process independently encounters the driver error on its read-only
// inspection; neither binary has any injected hook or privileged access.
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
		return e.is("open", "blocked", "error", "cpa-file") && e.fields["phase"] == "inspect_shared" && e.fields["cause"] == "busy"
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
	f.effective(t, false)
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
	db := recoveryFixtureNew(t, f.path, true)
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
	f.effective(t, true)
	f.process.Stop()
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(f.path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	recoveryFixtureParity(t, active, map[int]storedUsageRecord{8: keep})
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

// Prepare a real durable recovery pause before stock CPA can even start.
// The candidate's normal checkpoint stops the disposable operation at ready;
// CPA receives neither a test hook nor an instrumented upstream binary.
func nativeStorageResumeReady(t *testing.T, stock, library string, debug bool) {
	t.Helper()
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, storageDiagPathSentinel+".sqlite")
	now := time.Now().UTC()
	want := map[int]storedUsageRecord{
		3: recoveryFixtureRecord(3, now.Add(-2*time.Hour)),
		8: recoveryFixtureRecord(8, now.Add(-time.Minute)),
	}
	prices := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: 13, SyncSettings: defaultPriceSyncSettings(),
		Prices: map[string]modelPrice{storageDiagPriceSentinel: {tokenRates: tokenRates{Input: 2}, Source: priceSourceManual}}}
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(1, now.Add(-31*24*time.Hour)))
		for _, id := range []int{3, 8} {
			recoveryFixturePut(t, tx, want[id])
		}
		recoveryFixturePut(t, tx, recoveryFixtureRecord(11, now.Add(-time.Minute)))
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=11", []byte(storageDiagBodySentinel))
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=50,prices_json=?", recoveryFixtureJSON(t, prices))
	})
	recoveryFixtureClose(t, db)
	before := recoveryFixtureFile(t, path)
	identity := recoveryFixtureStat(t, path)

	prepareOfflineRecoveryFixture(t, path)
	interrupt := errors.New("disposable recovery checkpoint reached")
	intent, err := readOfflineRecoveryIntent(path)
	if err != nil || intent == nil {
		t.Fatal("missing private recovery fixture authorization", err)
	}
	recreated, err := openVerifiedUsageDatabaseWithIntent(path, now, func(phase string) error {
		if phase == "ready" {
			return interrupt
		}
		return nil
	}, "", nil, intent, false)
	if recreated != nil {
		recoveryFixtureClose(t, recreated)
		t.Fatal("fixture did not stop before promotion")
	}
	if !errors.Is(err, interrupt) {
		t.Fatalf("fixture failed to create a ready promotion: %v", err)
	}
	marker, err := readRecoveryMarker(path)
	if err != nil || marker == nil || marker.Phase != "ready" || !validRecoveryID(marker.ID) ||
		!marker.Damaged || !marker.Sealed.Present || marker.Expected.Tables["requests"].Count != uint64(len(want)) ||
		marker.Cutoff != usageRetentionCutoff(now).UnixNano() {
		t.Fatalf("fixture did not leave the exact durable ready operation: %v", err)
	}
	if !os.SameFile(identity, recoveryFixtureStat(t, path)) || !bytes.Equal(before, recoveryFixtureFile(t, path)) {
		t.Fatal("the prepared recovery had already moved or modified the source")
	}

	f := startNativeStorageFixture(t, dir, stock, debug)
	discovery := f.discover(t, library)
	next := func(name, outcome string) nativeStorageDiagnostic {
		t.Helper()
		return waitNativeStorageEvent(t, f, 12*time.Second, func(e nativeStorageDiagnostic) bool {
			return e.op() == marker.ID && e.is(name, outcome, "info", "cpa-file")
		})
	}
	begin := next("open", "started")
	resume := next("recovery", "resuming")
	installed := next("recovery", "installed_verified")
	complete := next("recovery", "completed")
	verified := next("open", "verified")
	for _, e := range []nativeStorageDiagnostic{begin, resume, installed, complete, verified} {
		nativeStorageSameOperation(t, begin, e)
		if e.number("attempt") != 2 {
			t.Fatal("stock host replaced the original operation rather than recording its resume attempt")
		}
	}
	if begin.fields["durable_phase"] != "ready" || resume.fields["phase"] != "ready" || resume.fields["durable_phase"] != "ready" ||
		installed.fields["durable_phase"] != "installed" || installed.fields["verified_installed_integrity"] != "ok" ||
		installed.fields["settings_parity"] != true || installed.number("sequence") != 50 || installed.number("price_revision") != 13 ||
		complete.fields["durable_phase"] != "verified" || verified.fields["durable_phase"] != "verified" ||
		complete.fields["damaged_source"] != true || complete.number("retained_requests") != float64(len(want)) {
		t.Fatal("stock CPA did not prove ready-to-installed-to-verified resume with settings and row parity")
	}
	nativeStorageWaitDiscovery(t, discovery)
	f.effective(t, true)
	f.process.Stop()
	for _, e := range f.readEvents(t) {
		if e.name == "model_router.storage.recovery" && e.fields["outcome"] == "stage_verified" {
			t.Fatal("stock host discarded the prepared stage and recopied the source")
		}
	}
	if _, err := os.Lstat(recoveryMarkerName(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verified resume left its active marker")
	}
	original := recoveryFixtureOnlyArchive(t, path, before)
	if filepath.Base(filepath.Dir(original)) != filepath.Base(path)+".recovery-"+marker.ID {
		t.Fatal("resume preserved a different quarantine operation")
	}
	active, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, active)
	recoveryFixtureIntegrity(t, active)
	recoveryFixtureParity(t, active, want)
	if recoveryFixtureInt(t, active, "SELECT next_sequence FROM store_state") != 50 {
		t.Fatal("verified resume changed the closed source's high-water mark")
	}
	if book, err := priceBookFromSQLite(active); err != nil || book.Revision != 13 || book.Prices[storageDiagPriceSentinel].Input != 2 {
		t.Fatal("verified resume lost the preserved price settings")
	}
}

// This suite never copies, patches or instruments CPA source. The candidate
// plugin and the pinned CPA host run normally; inputs and locks are owned by
// the fixtures. Log callback refusal is not induced in the stock host.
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
			t.Run("resume_prepared_durable_ready_stage", func(t *testing.T) {
				nativeStorageResumeReady(t, stock, library, debug)
			})
			t.Run("known_and_unknown_partial_recovery", func(t *testing.T) {
				nativeStorageDamaged(t, startNativeStorageFixture(t, privateOfflineTestDirectory(t), stock, debug), library)
			})
			t.Run("typed_sqlite_lock_refusal", func(t *testing.T) {
				nativeStorageBlockedBySQLiteLock(t, startNativeStorageFixture(t, t.TempDir(), stock, debug), library)
			})
			t.Run("healthy_prune_and_day_marker", func(t *testing.T) {
				nativeStoragePrune(t, startNativeStorageFixture(t, t.TempDir(), stock, debug), library)
			})
		})
	}
}
