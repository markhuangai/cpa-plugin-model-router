//go:build integration

package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func publishedV071Library(t *testing.T) []byte {
	t.Helper()
	path := os.Getenv("MODEL_ROUTER_RELEASE_BIN")
	if !filepath.IsAbs(path) {
		t.Fatal("MODEL_ROUTER_RELEASE_BIN must be an absolute path to the published v0.7.1 library")
	}
	data := recoveryFixtureFile(t, path)
	target := runtime.GOOS + "/" + runtime.GOARCH
	if fmt.Sprintf("%x", sha256.Sum256(data)) != publishedLegacyDigest() {
		t.Fatalf("wrong published v0.7.1 binary for %s", target)
	}
	archiveName := "model-router_0.7.1_" + runtime.GOOS + "_" + runtime.GOARCH + ".zip"
	archiveDigests := map[string]string{
		"model-router_0.7.1_darwin_amd64.zip":  "863404656d506a4614cb5b78b553a416456c7d2fc3607ab0578c7eaf08017cd5",
		"model-router_0.7.1_darwin_arm64.zip":  "d9e034738d75785152010252796b3ec7fce35f1cd4816469523acfce7f1a19fe",
		"model-router_0.7.1_linux_amd64.zip":   "c0e72a4e5b56f5ae3e887d6346fd46d544808687f4f156cfc026c487540a61ed",
		"model-router_0.7.1_linux_arm64.zip":   "96d6fdb235da295c26582177378409083b7094e74b84962e3037c9e3ea0b6cfa",
		"model-router_0.7.1_windows_amd64.zip": "b1bbe8409f11424a979ace26cd84ffc1768db7ec24fdce100140d0254c406fb1",
		"model-router_0.7.1_windows_arm64.zip": "71366b4187e7f7fff0a35525eb1b2c482d7d00239ef359197301ec4e3a75f480",
	}
	archive := recoveryFixtureFile(t, filepath.Join(filepath.Dir(path), archiveName))
	if fmt.Sprintf("%x", sha256.Sum256(archive)) != archiveDigests[archiveName] {
		t.Fatal("wrong v0.7.1 release archive digest")
	}
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != "model-router"+sharedLibraryExtension() || !z.File[0].Mode().IsRegular() {
		t.Fatal("expected a single published plugin library")
	}
	r, err := z.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	extracted, err := io.ReadAll(io.LimitReader(r, int64(len(data))+1))
	if closeErr := r.Close(); err != nil || closeErr != nil || !bytes.Equal(data, extracted) {
		t.Fatalf("release library differs from archive: read=%v close=%v", err, closeErr)
	}
	return data
}

func TestSQLiteNativeWriterExclusion(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	const stockCPA = "1c0d1cd5fea1cb2aeda5a06358bf74ae9277a3cd"
	cpa := verifiedUpgradeSource(t, os.Getenv("CPA_SOURCE"), stockCPA)
	router := verifiedV071FixtureSource(t, os.Getenv("MODEL_ROUTER_V071_SOURCE"))
	t.Setenv("CPA_SOURCE", cpa)
	t.Cleanup(func() { verifiedUpgradeSource(t, cpa, stockCPA) })
	t.Cleanup(func() { verifiedV071FixtureSource(t, router) })
	release := publishedV071Library(t)
	t.Run("snapshot", func(t *testing.T) { exerciseNativeSnapshots(t, release) })
	t.Run("selection", func(t *testing.T) {
		t.Run("boot", exerciseUpgradeBoot)
		t.Run("current_store", exerciseCurrentStoreSwaps)
		t.Run("handoff", func(t *testing.T) { exerciseUpgradeHandoff(t, release) })
		t.Run("idle", func(t *testing.T) { exerciseUpgradeSelection(t, release, false) })
		t.Run("blocked", func(t *testing.T) { exerciseUpgradeSelection(t, release, true) })
	})
	t.Run("rollback", func(t *testing.T) {
		for _, stage := range []string{"loader", "registration"} {
			t.Run(stage, func(t *testing.T) {
				for _, days := range []int{365, 7} {
					t.Run(fmt.Sprint(days), func(t *testing.T) { exerciseRejectedUpgrade(t, release, days, stage) })
				}
			})
		}
	})
	publishedSwap := func(t *testing.T, rc1 []byte) {
		t.Run("absolute", func(t *testing.T) { exerciseSQLiteHotSwap(t, router, "0.7.1", true, release, rc1, false) })
		t.Run("relative", func(t *testing.T) { exerciseSQLiteHotSwap(t, router, "0.7.1", true, release, rc1, true) })
	}
	t.Run("published", func(t *testing.T) { publishedSwap(t, nil) })
	t.Run("repeated_legacy", func(t *testing.T) {
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
			t.Skip("published RC.1 Linux amd64 regression")
		}
		archive := recoveryFixtureFile(t, os.Getenv("MODEL_ROUTER_RC1_ARCHIVE"))
		if fmt.Sprintf("%x", sha256.Sum256(archive)) != "5c445b2f626e45a5a4b07336a70e7b5801c4bd806dcd30dc102bdcabbce6ac74" {
			t.Fatal("wrong RC.1 archive")
		}
		z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil || len(z.File) != 1 || z.File[0].Name != "model-router.so" {
			t.Fatal("invalid RC.1 archive", err)
		}
		r, err := z.File[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		rc1, err := io.ReadAll(r)
		if closeErr := r.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		t.Run("direct", func(t *testing.T) { publishedSwap(t, []byte{}) })
		t.Run("rollback", func(t *testing.T) { publishedSwap(t, rc1) })
	})
}

func repeatLegacyReloads(t *testing.T, f *routingFixture, release, rc1 []byte) {
	t.Helper()
	pid := f.process.command.Process.Pid
	install := func(version string, data []byte) {
		t.Helper()
		before := strings.Count(upgradeLogs(t, f), "pluginhost: plugin hot reloaded")
		staged := filepath.Join(filepath.Dir(f.config), "reload.so")
		recoveryFixtureWriteNew(t, staged, data)
		requestHotSwapVersion(t, f, staged, version)
		for deadline := time.Now().Add(12 * time.Second); ; {
			if strings.Count(upgradeLogs(t, f), "pluginhost: plugin hot reloaded") > before {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("missing hot reload", version)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	for i := 1; i <= 3; i++ {
		install(fmt.Sprintf("0.7.1-%d", i), release)
	}
	maps := recoveryFixtureFile(t, fmt.Sprintf("/proc/%d/maps", pid))
	paths := map[string]bool{}
	for _, line := range strings.Split(string(maps), "\n") {
		if strings.Contains(line, publishedLegacyDigest()[:32]+".so") {
			paths[strings.Fields(line)[5]] = true
		}
	}
	if len(paths) != 4 {
		t.Fatalf("expected four v0.7.1 mappings in CPA pid %d, got %d", pid, len(paths))
	}
	if len(rc1) == 0 {
		return
	}
	install("0.8.0-rc.1", rc1)
	waitForSelectionEvent(t, f, "0.8.0", "failed")
	if !strings.Contains(upgradeLogs(t, f), `"cause":"unverified_legacy_owner"`) {
		t.Fatal("expected RC.1 owner refusal")
	}
	install("0.7.1", release)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
}

func exerciseRejectedUpgrade(t *testing.T, release []byte, days int, stage string) {
	const candidate = "9.90.2"
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.db")
	staged := filepath.Join(dir, "next"+sharedLibraryExtension())
	if stage == "loader" {
		recoveryFixtureWriteNew(t, staged, []byte("invalid native library"))
	} else {
		runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+candidate, "-o", staged, ".")
	}
	f := launchRoutingFixture(t, "", "", fmt.Sprintf(`
      data_path: %q
      retention_days: %d
      routes:
        - alias: before-rejection
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: held-through-rejection
          targets: [{provider: openai-compatible-west, model: held}]
        - alias: after-rejection
          targets: [{provider: openai-compatible-west, model: sibling}]
`, path, days), release)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	if !waitForSmokeModel(t, f.baseURL, "before-rejection", 10*time.Second) {
		t.Fatal("released router did not activate")
	}
	if postSmokeChat(t, f.baseURL, "before-rejection")["model"] != "before-rejection" {
		t.Fatal("incorrect pre-upgrade response")
	}
	first := waitForHotSwapUsage(t, "before rejection", f.baseURL, "before-rejection", "shared")
	original := recoveryFixtureStat(t, path)
	prices, prefs := saveUpgradeSettings(t, f.baseURL)
	crossing := time.Now().UTC().Add(2 * time.Second)
	protected := seedStockHotSwapUsage(t, path, crossing.AddDate(0, 0, -7), "seven-day-boundary")
	if !time.Now().Before(crossing) {
		t.Fatal("fixture missed the seven-day boundary before committing")
	}
	assertStockHotSwapSeed(t, path, protected)
	var once sync.Once
	unblock := func() { once.Do(func() { close(f.release) }) }
	t.Cleanup(unblock)
	held := make(chan error, 1)
	go func() {
		status, body, err := sendSmokeChat(f.baseURL, "held-through-rejection", false)
		var reply struct{ Model string }
		if err == nil && (status != http.StatusOK || json.Unmarshal(body, &reply) != nil || reply.Model != "held-through-rejection") {
			err = fmt.Errorf("invalid held response, status %d", status)
		}
		held <- err
	}()
	live := waitForActivity(t, f.baseURL, "live", "held-through-rejection")
	time.Sleep(time.Until(crossing.Add(time.Millisecond)))
	// Simulate the first update after UTC midnight without changing the machine clock.
	db, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	priorDay := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	recoveryFixtureExec(t, db, "UPDATE store_state SET last_prune_day=? WHERE id=1", priorDay)
	recoveryFixtureClose(t, db)
	before := readRollbackSnapshot(t, path, first, protected)
	if before.day != priorDay || len(before.records) != 2 || before.activeID != live.ID {
		t.Fatal("missing pre-replacement history, held activity or UTC rollover")
	}
	assertHotSwapSettingsDecode(t, before.settings, prices, prefs)
	if stage == "registration" {
		// Reject invalid routing configuration even when storage setup moves out of registration.
		stageHotSwapLibrary(t, f, staged, candidate)
		patchRouterForUpgrade(t, f, fmt.Sprintf(`{"store":{"version":%q},"fallback":{"fallback_on_status":[999]}}`, candidate))
	} else {
		requestHotSwapVersion(t, f, staged, candidate)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		logs := upgradeLogs(t, f)
		if stage == "loader" && strings.Contains(logs, "pluginhost: failed to load plugin model-router") ||
			stage == "registration" && strings.Contains(logs, "pluginhost: plugin model-router plugin.register failed") && strings.Contains(logs, "invalid HTTP status 999") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing explicit candidate %s failure", stage)
		}
		time.Sleep(25 * time.Millisecond)
	}
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	// Registration failure is logged before CPA calls rollbackReplacement.
	var rollback rollbackSnapshot
	for deadline := time.Now().Add(5 * time.Second); ; {
		rollback = readRollbackSnapshot(t, path, first, protected)
		if rollback.day == time.Now().UTC().Format(time.DateOnly) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("incumbent did not advance its previous UTC prune day on re-registration")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if days == 7 {
		if _, ok := rollback.records[protected.Sequence]; ok {
			t.Fatal("released 7-day pruner did not reproduce the known loss")
		}
		t.Logf("v0.7.1 forced 7-day rollback prune removed committed sequence %d, its aggregate and activity", protected.Sequence)
		delete(before.records, protected.Sequence)
	}
	before.checkSurvivors(t, "before canary", rollback)
	if rollback.high != protected.Sequence || len(rollback.records) != len(before.records) {
		t.Fatal("unexpected rollback sequence or row count")
	}
	checkRefusal := func() {
		t.Helper()
		if files, err := filepath.Glob(path + ".*.db"); err != nil || len(files) != 0 || hotSwapHasCurrentPolicy(t, path) || !os.SameFile(original, recoveryFixtureStat(t, path)) {
			t.Fatal("rejected candidate published or replaced a store")
		}
		if strings.Contains(upgradeLogs(t, f), "pluginhost: plugin hot reloaded") {
			t.Fatal("false hot reload on refusal")
		}
	}
	checkRefusal()
	if rollback.activeID != live.ID || rollback.active != before.active {
		t.Fatal("held activity changed on rejection")
	}
	if postSmokeChat(t, f.baseURL, "after-rejection")["model"] != "after-rejection" {
		t.Fatal("post-rejection canary did not route")
	}
	fresh := waitForHotSwapUsage(t, "incumbent canary", f.baseURL, "after-rejection", "sibling")
	assertUpgradeCanary(t, upgradeLogs(t, f), "after-rejection", "0.7.1")
	unblock()
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("held request did not finish after rollback")
	}
	late := waitForHotSwapUsage(t, "late incumbent write", f.baseURL, "held-through-rejection", "held")
	if fresh.Sequence != protected.Sequence+1 || late.Sequence != fresh.Sequence+1 || waitForActivity(t, f.baseURL, "history", "held-through-rejection").ID != live.ID ||
		!slices.Equal(f.calls(), []string{"west/shared", "west/held", "west/sibling"}) {
		t.Fatal("unexpected request delivery across rejection")
	}
	check := func(phase string) rollbackSnapshot {
		t.Helper()
		if !os.SameFile(original, recoveryFixtureStat(t, path)) {
			t.Fatal("rollback replaced the database")
		}
		got := readRollbackSnapshot(t, path, first, protected, fresh, late)
		before.checkSurvivors(t, phase, got)
		if got.high != late.Sequence || len(got.records) != len(before.records)+2 {
			t.Fatalf("%s: unexpected sequence or survivors", phase)
		}
		if got.records[late.Sequence].operation != live.ID || got.records[fresh.Sequence].operation == "" || got.activeID != "" {
			t.Fatal("missing completed activity for canary or held request")
		}
		t.Logf("%s: WAL integrity and foreign keys OK, verified %d requests", phase, len(got.records))
		return got
	}
	drained := check("after delayed write")
	checkRefusal()
	f.process.Stop()
	select {
	case <-f.process.done:
		if f.process.waitErr != nil || f.process.command.ProcessState == nil || !f.process.command.ProcessState.Success() {
			t.Fatalf("CPA did not exit cleanly: %v", f.process.waitErr)
		}
	default:
		t.Fatal("no CPA exit receipt")
	}
	drained.checkSurvivors(t, "after shutdown", check("after shutdown"))
	_ = upgradeLogs(t, f)
	checkRefusal()
	resetModelRouterABIState(t)
	plugin := selectUpgradeFixture(t, path)
	if plugin.store == nil || plugin.store.path == path {
		t.Fatal("cold import failed after rejected replacement")
	}
	dest := plugin.store.path
	if err := plugin.quiesce(); err != nil {
		t.Fatal(err)
	}
	if err := withRecoverySnapshot(dest, func(tx *sql.Tx) error {
		settings := readHotSwapSettings(t, tx)
		if !bytes.Equal(settings.prices, drained.settings.prices) || !bytes.Equal(settings.preferences, drained.settings.preferences) ||
			recoveryFixtureInt(t, tx, "SELECT next_sequence FROM store_state") != int64(drained.high) ||
			recoveryFixtureInt(t, tx, "SELECT count(*) FROM requests") != int64(len(drained.records)) ||
			recoveryFixtureInt(t, tx, "SELECT count(*) FROM route_activity") != 0 {
			t.Fatal("cold import changed settings, sequence, request count or copied activity")
		}
		for seq, row := range drained.records {
			if recoveryFixtureInt(t, tx, "SELECT count(*) FROM requests WHERE sequence=? AND payload=?", seq, []byte(row.raw)) != 1 {
				t.Fatalf("cold import changed request %d", seq)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	drained.checkSurvivors(t, "original after cold import", check("original after cold import"))
}

func assertUpgradeCanary(t *testing.T, logs, route, version string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		prefix, raw, ok := strings.Cut(line, "model_router.route.complete ")
		if !ok || !strings.Contains(prefix, "[info ") {
			continue
		}
		var fields map[string]any
		if err := json.NewDecoder(strings.NewReader(raw)).Decode(&fields); err != nil {
			t.Fatal(err)
		}
		if fields["route"] == route && fields["outcome"] == "success" && fields["plugin_version"] == version {
			return
		}
	}
	t.Fatalf("no successful INFO completion from %s for %s", version, route)
}

func upgradeLogs(t *testing.T, f *routingFixture) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(filepath.Dir(f.config), "logs", "main*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	for _, path := range files {
		if recoveryFixtureStat(t, path).Size() > nativeStorageCaptureLimit {
			t.Fatal("rollback log capture exceeded the fixture limit")
		}
		logs.Write(recoveryFixtureFile(t, path))
	}
	console := f.process.logs.String()
	if logs.Len() > nativeStorageCaptureLimit || len(console) > nativeStorageCaptureLimit {
		t.Fatal("incomplete rollback diagnostics: capture limit exceeded")
	}
	logs.WriteString("\n")
	logs.WriteString(console)
	if strings.Contains(logs.String(), smokeOutputOmitted) {
		t.Fatal("rollback diagnostics omitted earlier output")
	}
	return logs.String()
}

type rollbackRecord struct {
	raw, operation, activity, events string
}

type rollbackSnapshot struct {
	day, activeID, active string
	records               map[uint64]rollbackRecord
	settings              hotSwapSettings
	high                  uint64
}

func (before rollbackSnapshot) checkSurvivors(t *testing.T, phase string, after rollbackSnapshot) {
	t.Helper()
	if !bytes.Equal(before.settings.prices, after.settings.prices) || !bytes.Equal(before.settings.preferences, after.settings.preferences) {
		t.Errorf("%s: saved settings changed", phase)
	}
	for seq, expected := range before.records {
		if actual, ok := after.records[seq]; !ok {
			t.Errorf("%s: missing committed sequence %d inside the 30-day window", phase, seq)
		} else if actual != expected {
			t.Errorf("%s: changed request or linked activity for sequence %d", phase, seq)
		}
	}
}

func readRollbackSnapshot(t *testing.T, path string, records ...storedUsageRecord) rollbackSnapshot {
	t.Helper()
	snap := rollbackSnapshot{records: make(map[uint64]rollbackRecord)}
	err := withRecoverySnapshot(path, func(tx *sql.Tx) error {
		var mode string
		if err := tx.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" || recoveryFixtureInt(t, tx, "SELECT count(*)=1 AND min(integrity_check)='ok' FROM pragma_integrity_check") != 1 ||
			recoveryFixtureInt(t, tx, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
			t.Fatal("expected WAL, exactly one successful integrity check and no foreign key violations")
		}
		if err := tx.QueryRow("SELECT last_prune_day FROM store_state WHERE id=1").Scan(&snap.day); err != nil {
			return err
		}
		snap.settings = readHotSwapSettings(t, tx)
		snap.high = uint64(recoveryFixtureInt(t, tx, "SELECT next_sequence FROM store_state WHERE id=1"))
		active := recoveryFixtureInt(t, tx, "SELECT count(*) FROM route_activity WHERE finish_ns IS NULL")
		if active != 0 {
			if active != 1 {
				t.Fatalf("expected one held operation, got %d", active)
			}
			if err := tx.QueryRow(`SELECT id,json_array(owner_id,start_ns,route,stream,outcome)
				FROM route_activity WHERE finish_ns IS NULL`).Scan(&snap.activeID, &snap.active); err != nil {
				return err
			}
		}
		legacy, err := hasLegacyMinutes(tx)
		if err != nil {
			return err
		}
		for _, r := range records {
			var row rollbackRecord
			err = tx.QueryRow(`SELECT r.payload,a.id,json_array(a.owner_id,a.start_ns,a.finish_ns,a.route,a.stream,a.outcome,u.attempt)
				FROM requests r JOIN route_activity_usage u ON u.sequence=r.sequence
				JOIN route_activity a ON a.id=u.operation_id
				WHERE r.sequence=? AND r.requested_at_ns=? AND a.route=? AND u.attempt=1 AND a.stream=0
				AND a.finish_ns IS NOT NULL AND a.outcome='success'`,
				r.Sequence, r.RequestedAt.UnixNano(), r.RouterModel).
				Scan(&row.raw, &row.operation, &row.activity)
			if err == sql.ErrNoRows {
				t.Logf("sequence %d: requests=%d linked activity=%d", r.Sequence,
					recoveryFixtureInt(t, tx, "SELECT count(*) FROM requests WHERE sequence=?", r.Sequence),
					recoveryFixtureInt(t, tx, "SELECT count(*) FROM route_activity_usage WHERE sequence=?", r.Sequence))
				continue
			}
			if err != nil {
				return err
			}
			if row.raw != string(recoveryFixtureJSON(t, r)) {
				t.Errorf("payload mismatch for sequence %d", r.Sequence)
			}
			if legacy {
				key, payload := legacyFixtureMinute(t, r)
				if recoveryFixtureInt(t, tx, "SELECT count(*) FROM minute_aggregates WHERE key=? AND minute_ns=? AND payload=?", key, r.RequestedAt.Truncate(time.Minute).UnixNano(), payload) != 1 {
					t.Errorf("legacy aggregate mismatch for sequence %d", r.Sequence)
				}
			}
			if err = tx.QueryRow("SELECT json_group_array(json_array(ordinal,hex(payload)) ORDER BY ordinal) FROM route_activity_events WHERE operation_id=?", row.operation).Scan(&row.events); err != nil {
				return err
			}
			snap.records[r.Sequence] = row
		}
		tables := []string{"requests", "route_activity_usage", "route_activity"}
		if legacy {
			tables = append(tables, "minute_aggregates")
		}
		for _, table := range tables {
			want := int64(len(snap.records))
			if table == "route_activity" {
				want += active
			}
			if got := recoveryFixtureInt(t, tx, "SELECT count(*) FROM "+table); got != want {
				t.Errorf("%s has %d rows for %d verified entries", table, got, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}
