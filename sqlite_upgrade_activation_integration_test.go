//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func exerciseUpgradeSelection(t *testing.T, release []byte, blocked bool) {
	t.Helper()
	const version = "9.90.2"
	path := filepath.Join(t.TempDir(), "usage.db")
	f := launchRoutingFixture(t, "", "", fmt.Sprintf(`
      data_path: %q
      retention_days: 365
      routes:
        - alias: selected-router
          targets: [{provider: openai-compatible-west, model: shared}]
`, path), release)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	if !waitForSmokeModel(t, f.baseURL, "selected-router", 10*time.Second) {
		t.Fatal("incumbent unavailable")
	}
	before := recoveryFixtureStat(t, path)
	staged := filepath.Join(filepath.Dir(f.config), "next"+sharedLibraryExtension())
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+version, "-o", staged, ".")
	outcome := "ready"
	if blocked {
		recoveryFixtureWriteNew(t, upgradeDirectory(path), []byte("reserved by fixture"))
		outcome = "failed"
	}
	requestHotSwapVersion(t, f, staged, version)
	waitForStockRouterVersion(t, f.baseURL, version)
	attempt := waitForSelectionEvent(t, f, version, outcome)
	refreshUpgradeSelection(t, f, version, attempt)
	if len(f.calls()) != 0 {
		t.Fatal("unexpected traffic before selection")
	}
	if !blocked {
		var choice upgradeSelection
		if err := readUpgradeReceipt(upgradeDirectory(path)+".selected", &choice); err != nil || choice.Generation != attempt {
			t.Fatal("missing durable selection", err)
		}
		var m usageImport
		if err := readUpgradeReceipt(filepath.Join(upgradeDirectory(path), attempt, "verified.json"), &m); err != nil {
			t.Fatal(err)
		}
		checkSnapshotRecords(t, m.Destination, 0)
	}
	if got := postSmokeChat(t, f.baseURL, "selected-router")["model"]; got != "selected-router" || !slices.Equal(f.calls(), []string{"west/shared"}) {
		t.Fatal("selected router unavailable")
	}
	if !blocked {
		if row := waitForHotSwapUsage(t, "idle resume", f.baseURL, "selected-router", "shared"); row.Sequence != 1 {
			t.Fatal("first post-resume request not recorded")
		}
	}
	logs := stopSelectionCPA(t, f)
	if !strings.Contains(logs, "pluginhost: plugin hot reloaded") {
		t.Fatal("no host selection evidence")
	}
	assertUpgradeCanary(t, logs, "selected-router", version)
	if !os.SameFile(before, recoveryFixtureStat(t, path)) || hotSwapHasCurrentPolicy(t, path) {
		t.Fatal("selected candidate modified legacy storage")
	}
	if blocked {
		if string(recoveryFixtureFile(t, upgradeDirectory(path))) != "reserved by fixture" {
			t.Fatal("overwrote a conflicting migration path")
		}
		return
	}
	entries, err := filepath.Glob(filepath.Join(upgradeDirectory(path), "*", "snapshot.db"))
	if err != nil || len(entries) != 1 || filepath.Base(filepath.Dir(entries[0])) != attempt {
		t.Fatal("missing or duplicate migration worker directory")
	}
	if recoveryFixtureStat(t, filepath.Join(upgradeDirectory(path), attempt, "snapshot.db")).Size() == 0 {
		t.Fatal("idle snapshot empty")
	}
	matches, err := filepath.Glob(path + ".*." + attempt + ".db")
	if err != nil || len(matches) != 1 || !hotSwapHasCurrentPolicy(t, matches[0]) {
		t.Fatal("missing private verified destination")
	}
	checkSnapshotRecords(t, filepath.Join(upgradeDirectory(path), attempt, "snapshot.db"), 0)
	db, err := openExistingUsagePool(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	recoveryFixtureIntegrity(t, db)
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=1") != 1 || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != 1 {
		t.Fatal("wrong durable tracking count")
	}
}

func exerciseUpgradeLifecycle(t *testing.T, source string) {
	t.Helper()
	p := registerUpgradeFixture(t, source)
	if p.upgrade == nil || p.store != nil || p.upgrade.done != nil {
		t.Fatal("registered candidate touched live storage")
	}
	if _, err := os.Lstat(upgradeDirectory(source)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("snapshot started before selection")
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			resp, err := p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
			if err != nil || len(resp.Models) != 1 {
				t.Error("model registration failed")
			}
		})
	}
	wg.Wait()
	waitUpgradeWorker(t, p.upgrade)
	if p.upgrade.phase != "ready" || p.upgrade.verified == nil {
		t.Fatalf("worker ended in %s", p.upgrade.phase)
	}
	checkSnapshotRecords(t, p.upgrade.snapshot, 1)
	checkSnapshotRecords(t, p.upgrade.verified.Destination, 1)
	next := registerUpgradeFixture(t, source)
	if next.upgrade != nil || next.store == nil || next.store.path != p.upgrade.verified.Destination {
		t.Fatal("unchanged registration lost the selected destination")
	}
	held, err := next.store.beginActivity(diagnosticOperationID(), "available", false, time.Now())
	if err != nil || held == nil {
		t.Fatal("unable to start held route", err)
	}
	if _, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginQuiesce, nil); err != nil {
		t.Fatal(err)
	}
	if !storageReleased.Load() || next.store.current.Load() != nil {
		t.Fatal("quiesce did not release B")
	}
	restored := registerUpgradeFixture(t, source)
	if restored.upgrade == p.upgrade || restored.store != nil {
		t.Fatal("rollback reused a stopped attempt")
	}
	restored.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	waitUpgradeWorker(t, restored.upgrade)
	if restored.upgrade.phase != "ready" || restored.upgrade.verified.ID != p.upgrade.verified.ID {
		t.Fatal("rollback did not reopen the same generation")
	}
	if err = held.append(activityEvent{Event: "late"}); err != nil {
		t.Fatal(err)
	}
	if err = held.finish("success", time.Now()); err != nil {
		t.Fatal(err)
	}
	active := registerUpgradeFixture(t, source)
	if recoveryFixtureInt(t, active.store.db, "SELECT count(*) FROM route_activity_owners") != 0 || recoveryFixtureInt(t, active.store.db, "SELECT count(*) FROM route_activity_events WHERE operation_id=?", held.id) != 0 || recoveryFixtureInt(t, active.store.db, "SELECT count(*) FROM route_activity WHERE id=? AND finish_ns IS NOT NULL", held.id) != 0 {
		t.Fatal("late activity crossed release")
	}
	if _, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginQuiesce, nil); err != nil {
		t.Fatal(err)
	}
	restored = registerUpgradeFixture(t, source)
	restored.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	ModelRouterPluginShutdown()
	waitUpgradeWorker(t, restored.upgrade)
	if !restored.upgrade.stopped || restored.upgrade.snapshot != "" {
		t.Fatal("shutdown failed to fence the worker")
	}
	p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	entries, err := filepath.Glob(filepath.Join(upgradeDirectory(source), "*", "snapshot.db"))
	if err != nil || len(entries) != 1 {
		t.Fatal("stale selection or repeated callback started another worker")
	}
}

func stopSelectionCPA(t *testing.T, f *routingFixture) string {
	t.Helper()
	f.process.Stop()
	select {
	case <-f.process.done:
		if f.process.waitErr != nil || f.process.command.ProcessState == nil || !f.process.command.ProcessState.Success() {
			t.Fatal("unclean CPA exit")
		}
	default:
		t.Fatal("CPA failed to drain")
	}
	logs := upgradeLogs(t, f)

	return logs
}

func waitForSelectionEvent(t *testing.T, f *routingFixture, version, phase string) string {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		var attempt string
		found := false
		for _, line := range strings.Split(upgradeLogs(t, f), "\n") {
			prefix, raw, ok := strings.Cut(line, "model_router.storage.migration ")
			if !ok {
				continue
			}
			var event struct {
				Version string `json:"plugin_version"`
				Phase   string `json:"phase"`
				ID      string `json:"operation_id"`
				Outcome string `json:"outcome"`
			}
			if json.NewDecoder(strings.NewReader(raw)).Decode(&event) != nil || event.Version != version {
				continue
			}
			if event.Phase == "pause" && event.Outcome == "started" {
				if event.ID == "" || !strings.Contains(prefix, "[info ") || (attempt != "" && attempt != event.ID) {
					t.Fatal("missing or conflicting worker start evidence")
				}
				attempt = event.ID
			}
			if event.Phase == phase && event.ID == attempt && attempt != "" && (phase != "selection" || event.Outcome == "already_started") {
				found = true
			}
		}
		if found {
			return attempt
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("no migration event for %s", phase)
	return ""
}

func refreshUpgradeSelection(t *testing.T, f *routingFixture, version, attempt string) {
	t.Helper()
	patchRouterForUpgrade(t, f, `{"priority":17}`)
	if waitForSelectionEvent(t, f, version, "selection") != attempt {
		t.Fatal("host model refresh replaced the worker")
	}
}

func exerciseUpgradeBoot(t *testing.T) {
	const version = "9.90.2"
	path := filepath.Join(t.TempDir(), "usage.db")
	if err := createRecoveryDirectory(upgradeDirectory(path)); err != nil {
		t.Fatal(err)
	}
	f := launchRoutingFixture(t, ".", version, fmt.Sprintf(`
      data_path: %q
      routes:
        - alias: boot-router
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: gap-fallback
          cooldown_seconds: 60
          targets: [{provider: openai-compatible-east, model: broken}, {provider: openai-compatible-west, model: broken}]
        - alias: gap-stream
          targets: [{provider: openai-compatible-west, model: sibling}]
`, path), nil)
	attempt := waitForSelectionEvent(t, f, version, "failed")
	if len(f.calls()) != 0 {
		t.Fatal("unexpected inference before worker startup")
	}
	refreshUpgradeSelection(t, f, version, attempt)
	req, err := http.NewRequest(http.MethodPost, f.baseURL+modelRouterUsageBasePath+"/reset", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer local-management-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil || resp.StatusCode != http.StatusLocked {
		t.Fatalf("boot reset returned %s, close %v", resp.Status, err)
	}
	if postSmokeChat(t, f.baseURL, "boot-router")["model"] != "boot-router" || !slices.Equal(f.calls(), []string{"west/shared"}) {
		t.Fatal("routing unavailable after failed boot migration")
	}
	for range 2 {
		if postSmokeChat(t, f.baseURL, "gap-fallback")["model"] != "gap-fallback" {
			t.Fatal("fallback lost the client alias")
		}
	}
	stream := postSmokeChatStream(t, f.baseURL, "gap-stream")
	for _, want := range []string{"first token ROUTING_PRIVATE_RESPONSE", `"model":"gap-stream"`, `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(stream, want) {
			t.Fatal("incomplete paused stream", want)
		}
	}
	if !slices.Equal(f.calls(), []string{"west/shared", "east/broken", "west/broken", "west/broken", "west/sibling"}) {
		t.Fatal("paused fallback or cooldown changed provider ledger", f.calls())
	}
	logs := stopSelectionCPA(t, f)
	assertUpgradeCanary(t, logs, "boot-router", version)
	assertGapTotals(t, logs, attempt, version)
	if entries, err := os.ReadDir(upgradeDirectory(path)); err != nil || len(entries) != 0 || absentRecoveryFile(path) != nil {
		t.Fatal("boot created an attempt or a fresh primary without a source")
	}
}

func assertGapTotals(t *testing.T, logs, attempt, version string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		prefix, raw, ok := strings.Cut(line, "model_router.storage.migration ")
		if !ok {
			continue
		}
		var fields map[string]any
		if json.NewDecoder(strings.NewReader(raw)).Decode(&fields) != nil || fields["phase"] != "tracking_gap" || fields["operation_id"] != attempt {
			continue
		}
		// Once CPA detaches callbacks, logModelRouterEvent writes the level directly to stderr.
		if !strings.Contains(prefix, "[info ") && !strings.HasSuffix(prefix, "[info] ") {
			t.Fatal("tracking gap totals were not logged at INFO")
		}
		if fields["outcome"] != "shutdown" || fields["plugin_version"] != version || fields["store_generation"] != attempt {
			t.Fatal("tracking gap totals do not match the selected generation at shutdown")
		}
		skipped, _ := fields["skipped_paused"].(float64)
		if skipped < 4 || fields["omitted_activity"] != float64(4) || fields["legacy_writes_observable"] != false {
			t.Fatalf("missing tracking gap evidence: skipped %v, omitted %v", skipped, fields["omitted_activity"])
		}
		return
	}
	t.Fatal("missing INFO tracking gap totals")
}

func rejectUpdatedRegistration(t *testing.T, f *routingFixture, incumbent string, aliases []string) {
	t.Helper()
	const candidate = "9.90.5"
	staged := filepath.Join(filepath.Dir(f.config), "registration-refusal"+sharedLibraryExtension())
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+candidate, "-o", staged, ".")
	stageHotSwapLibrary(t, f, staged, candidate)
	before := upgradeLogs(t, f)
	patchRouterForUpgrade(t, f, fmt.Sprintf(`{"store":{"version":%q},"fallback":{"fallback_on_status":[999]}}`, candidate))
	for deadline := time.Now().Add(12 * time.Second); ; {
		logs := upgradeLogs(t, f)
		if strings.Count(logs, "pluginhost: plugin hot reloaded") != strings.Count(before, "pluginhost: plugin hot reloaded") {
			t.Fatal("registration refusal reported success")
		}
		if strings.Count(logs, "pluginhost: plugin model-router plugin.register failed") > strings.Count(before, "pluginhost: plugin model-router plugin.register failed") && strings.Count(logs, "invalid HTTP status 999") > strings.Count(before, "invalid HTTP status 999") {
			var page usageRequestPage
			if requestSmokeManagementJSON(f.baseURL, modelRouterUsageBasePath+"/requests", &page) == nil && page.Total == len(aliases) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no registration refusal with restored incumbent tracking")
		}
		time.Sleep(25 * time.Millisecond)
	}
	waitForStockRouterVersion(t, f.baseURL, incumbent)
	for i, alias := range aliases {
		if row := waitForHotSwapUsage(t, "registration rollback", f.baseURL, alias, "shared"); row.Sequence != uint64(i+1) {
			t.Fatal("rollback changed prior sequence")
		}
	}
}

func exerciseUpgradeHandoff(t *testing.T, release []byte) {
	path := filepath.Join(t.TempDir(), "usage.db")
	aliases := []string{"first-selected", "second-selected", "reused-selected", "restored-selected", "registration-restored-selected"}
	config := fmt.Sprintf("\n      data_path: %q\n      routes:\n", path)
	for _, alias := range aliases {
		config += fmt.Sprintf("        - alias: %s\n          targets: [{provider: openai-compatible-west, model: shared}]\n", alias)
	}
	f := launchRoutingFixture(t, "", "", config, release)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	original := recoveryFixtureStat(t, path)
	versions := []string{"9.90.2", "9.90.3", "9.90.2", "9.90.2", "9.90.2"}
	var selected upgradeSelection
	var first []byte
	for i, alias := range aliases {
		version := versions[i]
		staged := filepath.Join(filepath.Dir(f.config), "candidate"+sharedLibraryExtension())
		if i < 2 {
			runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+version, "-o", staged, ".")
			if i == 0 {
				first = recoveryFixtureFile(t, staged)
			}
		}
		before := upgradeLogs(t, f)
		if i < 2 {
			requestHotSwapVersion(t, f, staged, version)
		} else if i == 2 {
			if !slices.Equal(first, recoveryFixtureFile(t, filepath.Join(filepath.Dir(f.config), "plugins", "model-router-v"+version+sharedLibraryExtension()))) {
				t.Fatal("first artifact changed")
			}
			patchRouterForUpgrade(t, f, fmt.Sprintf(`{"store":{"version":%q}}`, version))
		} else if i == 4 {
			rejectUpdatedRegistration(t, f, version, aliases[:i])
		} else {
			recoveryFixtureWriteNew(t, staged, []byte("rejected candidate"))
			requestHotSwapVersion(t, f, staged, "9.90.4")
		}
		waitForStockRouterVersion(t, f.baseURL, version)
		event := "pluginhost: plugin hot reloaded"
		if i == 3 {
			event = "pluginhost: failed to load plugin model-router"
		} else if i == 4 {
			event = "pluginhost: plugin model-router plugin.register failed"
		}
		for deadline := time.Now().Add(12 * time.Second); ; {
			logs := upgradeLogs(t, f)
			if (i == 0 || strings.Count(logs, `"outcome":"released"`) > strings.Count(before, `"outcome":"released"`)) && strings.Count(logs, event) > strings.Count(before, event) && strings.Count(logs, `"outcome":"resumed"`) > strings.Count(before, `"outcome":"resumed"`) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("decision %d lacks host or resume evidence", i)
			}
			time.Sleep(30 * time.Millisecond)
		}
		var choice upgradeSelection
		if err := readUpgradeReceipt(upgradeDirectory(path)+".selected", &choice); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			selected = choice
			saveUpgradeSettings(t, f.baseURL)
		} else if choice != selected {
			t.Fatal("changed generation on reload")
		}
		if got := getSmokeManagementJSON[dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences"); got.RequestPageSize != 17 {
			t.Fatal("lost preference edit")
		}
		if postSmokeChat(t, f.baseURL, alias)["model"] != alias {
			t.Fatal("canary failed")
		}
		if row := waitForHotSwapUsage(t, "generation handoff", f.baseURL, alias, "shared"); row.Sequence != uint64(i+1) {
			t.Fatal("wrong sequence after handoff")
		}
		assertUpgradeCanary(t, upgradeLogs(t, f), alias, version)
	}
	logs := stopSelectionCPA(t, f)
	if len(f.calls()) != len(aliases) || strings.Contains(logs, "model_router.shutdown.storage_failed") || !os.SameFile(original, recoveryFixtureStat(t, path)) {
		t.Fatal("unexpected provider calls, storage error or source replacement")
	}
	checkSnapshotRecords(t, path, 0)
	var m usageImport
	if err := readUpgradeReceipt(filepath.Join(upgradeDirectory(path), selected.Generation, "verified.json"), &m); err != nil {
		t.Fatal(err)
	}
	checkSnapshotRecords(t, m.snapshot(), 0)
	db, err := openExistingUsagePool(m.Destination)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	recoveryFixtureIntegrity(t, db)
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != 5 || recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage") != 5 || recoveryFixtureInt(t, db, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("wrong durable generation after repeated swaps")
	}
}

func exerciseCurrentStoreSwaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "current.db")
	f := launchRoutingFixture(t, ".", "9.90.1", fmt.Sprintf(`
      data_path: %q
      routes:
        - alias: registration-restored-current
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: original-current
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: next-current
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: reused-current
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: third-current
          targets: [{provider: openai-compatible-west, model: shared}]
`, path), nil)
	waitForStockRouterVersion(t, f.baseURL, "9.90.1")
	original := recoveryFixtureStat(t, path)
	first := recoveryFixtureFile(t, filepath.Join(filepath.Dir(f.config), "plugins", "model-router"+sharedLibraryExtension()))
	aliases := []string{"original-current", "next-current", "third-current", "reused-current", "registration-restored-current"}
	for i, alias := range aliases {
		version := fmt.Sprintf("9.90.%d", i+1)
		if i == 4 {
			version = "9.90.1"
			rejectUpdatedRegistration(t, f, version, aliases[:i])
		} else if i > 0 {
			staged := filepath.Join(filepath.Dir(f.config), "new"+sharedLibraryExtension())
			if i == 3 {
				version = "9.90.1"
				recoveryFixtureWriteNew(t, staged, first)
			} else {
				runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+version, "-o", staged, ".")
			}
			requestHotSwapVersion(t, f, staged, version)
			waitForStockRouterVersion(t, f.baseURL, version)
		}
		if postSmokeChat(t, f.baseURL, alias)["model"] != alias {
			t.Fatal("current store route unavailable")
		}
		if row := waitForHotSwapUsage(t, "current store", f.baseURL, alias, "shared"); row.Sequence != uint64(i+1) {
			t.Fatal("lost current store sequence")
		}
		assertUpgradeCanary(t, upgradeLogs(t, f), alias, version)
	}
	logs := stopSelectionCPA(t, f)
	if strings.Count(logs, "pluginhost: plugin hot reloaded") < 3 || !os.SameFile(original, recoveryFixtureStat(t, path)) || absentRecoveryFile(upgradeDirectory(path)) != nil || len(f.calls()) != len(aliases) {
		t.Fatal("current store misclassified or replaced")
	}
	db, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	recoveryFixtureIntegrity(t, db)
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != 5 || recoveryFixtureInt(t, db, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("current store did not retain all five calls")
	}
}
