package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func registerUpgradeFixture(t *testing.T, path string) *modelRouterPlugin {
	t.Helper()
	cfg := fmt.Sprintf("data_path: %q\nroutes:\n  - alias: available\n    models: [shared]\n", path)
	raw, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registerModelRouter(raw); err != nil {
		t.Fatal(err)
	}
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	return modelRouterABIState.plugin
}

func waitUpgradeWorker(t *testing.T, u *usageUpgrade) {
	t.Helper()
	u.mu.Lock()
	done := u.done
	u.mu.Unlock()
	if done == nil {
		t.Fatal("model selection did not start the worker")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("migration worker did not finish")
	}
}

func TestMigrationRegistrationAndRollback(t *testing.T) {
	resetModelRouterABIState(t)
	path := filepath.Join(t.TempDir(), "usage.db")
	invalid, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("fallback: {fallback_on_status: [999]}")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registerModelRouter(invalid); err == nil || ModelRouterStorageReleasedV1() != 1 {
		t.Fatal("rejected registration held storage")
	}
	original := registerUpgradeFixture(t, path)
	if _, err = registerModelRouter(invalid); err == nil || ModelRouterStorageReleasedV1() != 0 {
		t.Fatal("rejected reconfiguration released a live store")
	}
	if original.upgrade != nil || original.store == nil {
		t.Fatal("ordinary boot was classified as a hot swap")
	}
	original.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "first", RequestedAt: time.Now().UTC(), Generate: true})
	if _, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginQuiesce, nil); err != nil {
		t.Fatal(err)
	}
	if !storageReleased.Load() || original.store.current.Load() != nil {
		t.Fatal("missing storage release before replacement")
	}
	if _, err := registerModelRouter([]byte("invalid")); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	if _, err = registerModelRouter(invalid); err == nil || ModelRouterStorageReleasedV1() != 1 {
		t.Fatal("quiesced image lost release proof after registration refusal")
	}
	restored := registerUpgradeFixture(t, path)
	if restored.upgrade != nil || restored.quiesced.Load() || storageReleased.Load() {
		t.Fatal("rollback did not restore storage")
	}
	if recoveryFixtureInt(t, restored.store.db, "SELECT count(*) FROM requests") != 1 {
		t.Fatal("rollback lost usage")
	}
}

func TestMigrationMissingHistoryAndUnselectedCandidate(t *testing.T) {
	for _, fixture := range []string{"attempt", "wal", "shm", "journal"} {
		t.Run(fixture, func(t *testing.T) {
			resetModelRouterABIState(t)
			path := filepath.Join(t.TempDir(), "usage.db")
			if fixture == "attempt" {
				if err := createRecoveryDirectory(upgradeDirectory(path)); err != nil {
					t.Fatal(err)
				}
			} else {
				recoveryFixtureWriteNew(t, path+"-"+fixture, []byte("orphan"))
			}
			p := registerUpgradeFixture(t, path)
			if p.upgrade == nil || p.store != nil || p.upgrade.done != nil {
				t.Fatal("registration opened ambiguous history or started a worker")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("created an empty store")
			}
			if fixture == "attempt" {
				ModelRouterPluginShutdown()
				p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
				if !p.upgrade.stopped || p.upgrade.done != nil {
					t.Fatal("discarded candidate started work")
				}
				return
			}
			response, err := p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
			if err != nil || len(response.Models) != 1 {
				t.Fatal("storage prevented model registration")
			}
			waitUpgradeWorker(t, p.upgrade)
			if p.upgrade.phase != "failed" || p.upgrade.snapshot != "" {
				t.Fatal("missing source was silently accepted")
			}
			page := handleModelRouterManagement(p, pluginapi.ManagementRequest{Path: modelRouterDashboardPath, Method: http.MethodGet})
			if !bytes.Contains(page.Body, []byte(`role="alert">Migration stopped`)) || !bytes.Contains(page.Body, []byte(p.upgrade.id)) {
				t.Fatal("missing migration failure alert or operation ID")
			}
			route, err := p.RouteModel(t.Context(), pluginapi.ModelRouteRequest{RequestedModel: "available"})
			if err != nil || !route.Handled {
				t.Fatal("missing source disabled routing")
			}
			for _, path := range []string{modelRouterValidationPath, modelRouterUsageBasePath + "/reset", modelRouterManagementPath + "/activity"} {
				resp := handleModelRouterManagement(p, pluginapi.ManagementRequest{Path: path, Method: http.MethodPost})
				if resp.StatusCode != http.StatusLocked || !bytes.Contains(resp.Body, []byte(p.upgrade.id)) {
					t.Fatalf("missing lock or migration diagnostic for %s", path)
				}
			}
		})
	}
}

func TestMigrationTrackingGap(t *testing.T) {
	resetModelRouterABIState(t)
	source := filepath.Join(t.TempDir(), "source.db")
	if err := createRecoveryDirectory(upgradeDirectory(source)); err != nil {
		t.Fatal(err)
	}
	paused := registerUpgradeFixture(t, source)
	if paused.store != nil || paused.attribution != nil || paused.gap == nil {
		t.Fatal("expected locked routing")
	}
	ctx := t.Context()
	direct := pluginapi.RequestInterceptRequest{RequestID: "old-direct", RequestedModel: "direct", Model: "direct"}
	if _, err := paused.InterceptRequestBeforeAuth(ctx, direct); err != nil {
		t.Fatal(err)
	}
	// The incumbent may have handled BeforeAuth before CPA selected this router.
	crossing := pluginapi.RequestInterceptRequest{RequestID: "crossing-request", TraceID: "crossing-trace", RequestedModel: "available"}
	if _, err := paused.InterceptRequestAfterAuth(ctx, crossing); err != nil {
		t.Fatal(err)
	}
	paused.HandleUsage(ctx, pluginapi.UsageRecord{RequestID: "old-provider", Model: "shared", RequestedAt: time.Now()})
	store, err := openUsageStore(filepath.Join(t.TempDir(), "destination.db"), 30)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	var fresh *modelRouterPlugin
	request := pluginapi.ExecutorRequest{Model: "available", Metadata: map[string]any{"trace_id": "gap-route"}}
	route, ok := paused.matchingRoute(request.Model)
	if !ok {
		t.Fatal("missing route")
	}
	err = paused.runRoute(ctx, request, route, true, "", func(req pluginapi.HostModelExecutionRequest, first func()) (bool, error) {
		if !req.Stream || req.Model != "shared" {
			t.Fatal("paused stream lost target")
		}
		fresh = paused.withResumedTracking(store, time.Now().UTC())
		first()
		fresh.HandleUsage(ctx, pluginapi.UsageRecord{RequestID: "another-provider", TraceID: "gap-route", RequestedAt: time.Now(), Model: "shared"})
		return true, nil
	})
	if err != nil || fresh == nil {
		t.Fatal("paused stream did not complete", err)
	}
	if _, err = fresh.InterceptRequestAfterAuth(ctx, direct); err != nil {
		t.Fatal(err)
	}
	request.Metadata["trace_id"] = crossing.TraceID
	err = fresh.runRoute(ctx, request, route, false, "", func(req pluginapi.HostModelExecutionRequest, _ func()) (bool, error) {
		fresh.HandleUsage(ctx, pluginapi.UsageRecord{Model: req.Model, RequestID: "crossing-provider", TraceID: crossing.TraceID, RequestedAt: time.Now(), Generate: true})
		return false, nil
	})
	if err != nil {
		t.Fatal("crossing request failed to route", err)
	}
	for _, record := range []pluginapi.UsageRecord{
		{Model: "shared", RequestID: crossing.RequestID},
		{Model: "direct", RequestID: "old-direct"},
		{Model: "shared", RequestID: "old-provider", RequestedAt: time.Now()},
		{Model: "late", RequestedAt: fresh.trackingSince.Add(-time.Nanosecond)},
	} {
		fresh.HandleUsage(ctx, record)
	}
	if len(fresh.attribution.markers) != 0 || len(store.activityOwners) != 0 {
		t.Fatal("paused operation retained tracking state")
	}
	for _, table := range []string{"requests", "route_activity", "route_activity_events", "route_activity_usage", "route_activity_owners"} {
		if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM "+table) != 0 {
			t.Fatal("gap writes to", table)
		}
	}
	request.Metadata["trace_id"] = "fresh-route"
	err = fresh.runRoute(ctx, request, route, false, "", func(req pluginapi.HostModelExecutionRequest, _ func()) (bool, error) {
		fresh.HandleUsage(ctx, pluginapi.UsageRecord{Model: req.Model, TraceID: "fresh-route", RequestedAt: time.Now(), Generate: true})
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	direct.RequestID = "fresh-direct"
	direct.TraceID = "fresh-direct-trace"
	if _, err = fresh.InterceptRequestBeforeAuth(ctx, direct); err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.InterceptRequestAfterAuth(ctx, direct); err != nil {
		t.Fatal(err)
	}
	fresh.HandleUsage(ctx, pluginapi.UsageRecord{Model: "direct", TraceID: direct.TraceID, RequestedAt: time.Now(), Generate: true})
	fresh.HandleUsage(ctx, pluginapi.UsageRecord{Model: "shared", Generate: true})
	fresh.HandleUsage(ctx, pluginapi.UsageRecord{Model: "unmatched", RequestedAt: time.Now(), Generate: true})
	page, err := store.Requests(usageFilter{From: fresh.trackingSince.Add(-time.Second), To: time.Now().Add(time.Minute)}, "time", "asc", 0, 10)
	if err != nil || page.Total != 4 || len(page.Items) != 4 {
		t.Fatal("unexpected resumed usage", page.Total, err)
	}
	for i, kind := range []string{attributionRouted, attributionDirect, attributionUnresolved, attributionUnresolved} {
		if page.Items[i].Attribution != kind || page.Items[i].Sequence != uint64(i+1) {
			t.Fatalf("record %d attribution %s sequence %d", i, page.Items[i].Attribution, page.Items[i].Sequence)
		}
	}
	if page.Items[0].RouterModel != "available" || recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage u JOIN route_activity a ON a.id=u.operation_id WHERE u.sequence=1 AND u.attempt=1 AND a.finish_ns IS NOT NULL") != 1 ||
		recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity") != 1 || recoveryFixtureInt(t, store.db, "SELECT count(*) FROM route_activity_usage") != 1 {
		t.Fatal("incorrect post-resume activity linkage")
	}
	g := fresh.gap
	if g.paused.Load() != 1 || g.identified.Load() != 5 || g.delayed.Load() != 1 || g.ambiguous.Load() != 2 || g.activities.Load() != 2 {
		t.Fatal("incorrect gap totals", g.counts())
	}
	recoveryFixtureIntegrity(t, store.db)
}

func bindUpgradeSource(t *testing.T, u *usageUpgrade) upgradeSource {
	t.Helper()
	id, err := upgradeFileID(u.source, u.original)
	if err != nil {
		t.Fatal(err)
	}
	lockName := upgradeDirectory(u.source) + ".lock"
	guard, err := acquireStorageSidecar(lockName)
	if err != nil {
		t.Fatal(err)
	}
	if err = guard.Close(); err != nil {
		t.Fatal(err)
	}
	lockID, err := privateImportID(lockName)
	if err != nil {
		t.Fatal(err)
	}
	source := upgradeSource{u.source, id, lockID}
	if err = writeUpgradeReceipt(filepath.Join(upgradeDirectory(u.source), "source.json"), source); err != nil {
		t.Fatal(err)
	}
	return source
}

func capturedUpgradeFixture(t *testing.T) (string, string) {
	t.Helper()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", time.Now().UTC().Add(-31*24*time.Hour))
	_, capture := detachedImportFixture(t, f)
	root := upgradeDirectory(f.path)
	if err := writeUpgradeReceipt(filepath.Join(root, "captured.json"), capture); err != nil {
		t.Fatal(err)
	}
	return f.path, filepath.Join(root, capture.Attempt, "snapshot.db")
}

func selectUpgradeFixture(t *testing.T, source string) *modelRouterPlugin {
	t.Helper()
	paused := registerUpgradeFixture(t, source)
	if paused.upgrade == nil || paused.store != nil {
		t.Fatal("expected locked selection")
	}
	if _, err := paused.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{}); err != nil {
		t.Fatal(err)
	}
	waitUpgradeWorker(t, paused.upgrade)
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	return modelRouterABIState.plugin
}

func TestMigrationDurableActivation(t *testing.T) {
	resetModelRouterABIState(t)
	source, snapshot := capturedUpgradeFixture(t)
	root := upgradeDirectory(source)
	first := selectUpgradeFixture(t, source)
	if first.generation == nil || first.upgrade != nil || first.generation.snapshot() != snapshot || first.trackingSince.IsZero() {
		t.Fatal("failed to resume a captured snapshot")
	}
	m := first.generation
	if m.Retained != 0 || m.Sequence != 27 || first.store.path != m.Destination {
		t.Fatal("wrong expired high-water or destination")
	}
	first.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "fresh", RequestedAt: time.Now().UTC(), Generate: true})
	prefs := defaultDashboardPreferences()
	prefs.RequestPageSize = 33
	save := pluginapi.ManagementRequest{Path: modelRouterUsageBasePath + "/preferences", Method: http.MethodPut, Body: recoveryFixtureJSON(t, prefs)}
	if resp := handleModelRouterManagement(first, save); resp.StatusCode != http.StatusOK {
		t.Fatal("verified edit blocked", resp.StatusCode)
	}
	if recoveryFixtureInt(t, first.store.db, "SELECT count(*) FROM requests WHERE sequence=28") != 1 {
		t.Fatal("reused expired sequence")
	}
	var selection upgradeSelection
	if err := readUpgradeReceipt(root+".selected", &selection); err != nil || selection.Import.ID != m.ID {
		t.Fatal("wrong selection", err)
	}
	if lock, err := acquireStorageSidecar(root + ".lock"); !errors.Is(err, errUsageOwnerBusy) {
		t.Fatal("second owner entered", err, lock.Close())
	}
	if err := first.quiesce(); err != nil {
		t.Fatal(err)
	}
	if resp := handleModelRouterManagement(first, save); resp.StatusCode != http.StatusLocked {
		t.Fatal("retired admission succeeded")
	}
	if err := os.Rename(snapshot, snapshot+".retained"); err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	second := selectUpgradeFixture(t, source)
	if second.generation == nil || second.generation.ID != m.ID || second.store.path != m.Destination {
		t.Fatal("restart switched generation")
	}
	got, err := second.store.QueryPreferences()
	if err != nil || got.RequestPageSize != 33 || recoveryFixtureInt(t, second.store.db, "SELECT next_sequence FROM store_state") != 28 {
		t.Fatal("restart lost settings or tracking", err)
	}
	var restarted upgradeSelection
	if err = readUpgradeReceipt(root+".selected", &restarted); err != nil || !reflect.DeepEqual(restarted, selection) {
		t.Fatal("published twice", err)
	}
	if err = second.quiesce(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(m.Destination, m.Destination+".retained"); err != nil {
		t.Fatal(err)
	}
	failed := selectUpgradeFixture(t, source)
	if failed.store != nil || failed.upgrade.phase != "failed" || absentRecoveryFile(m.Destination) != nil {
		t.Fatal("recreated missing generation")
	}
}

func TestMigrationInterruptedActivation(t *testing.T) {
	const run = "-test.run=^TestMigrationInterruptedActivation$"
	const child = "MODEL_ROUTER_TEST_INTERRUPTED_SOURCE"
	const interrupted = 82
	if source := os.Getenv(child); source != "" && len(os.Args) == 3 && os.Args[1] == run {
		resetModelRouterABIState(t)
		root := upgradeDirectory(source)
		switch os.Args[2] {
		case "before":
			var bound upgradeSource
			if err := readUpgradeReceipt(filepath.Join(root, "source.json"), &bound); err != nil {
				t.Fatal(err)
			}
			guard, err := acquireStorageSidecar(root + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			if _, selected, err := newUsageUpgrade(source).prepare(t.Context(), bound, 1); err != nil || selected {
				t.Fatal("expected an unpublished import", err)
			}
			runtime.KeepAlive(guard)
		case "after":
			p := selectUpgradeFixture(t, source)
			if p.store == nil {
				t.Fatal("no selected database")
			}
			if err := p.store.Record(recoveryFixtureRecord(0, time.Now())); err != nil {
				t.Fatal(err)
			}
			prefs := defaultDashboardPreferences()
			prefs.RequestPageSize = 37
			if _, err := p.store.SavePreferences(prefs); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("unexpected interruption point")
		}
		os.Exit(interrupted) // Leave the native locks and SQLite handles open until process exit.
	}
	resetModelRouterABIState(t)
	source, _ := capturedUpgradeFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"before", "after"} {
		cmd := exec.CommandContext(t.Context(), exe, run, phase)
		cmd.Env = append(recoveryFixtureChildEnvironment(t), child+"="+source)
		var exit *exec.ExitError
		if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != interrupted {
			t.Fatalf("interruption %s selection failed: %v", phase, err)
		}
		if phase == "before" && absentRecoveryFile(upgradeDirectory(source)+".selected") != nil {
			t.Fatal("premature selection")
		}
	}
	p := selectUpgradeFixture(t, source)
	if p.store == nil {
		t.Fatal("failed to reopen after interruption")
	}
	prefs, err := p.store.QueryPreferences()
	if err != nil || prefs.RequestPageSize != 37 || recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests WHERE sequence=28") != 1 {
		t.Fatal("lost committed edits or history", err)
	}
}

func TestMigrationMissingSelection(t *testing.T) {
	resetModelRouterABIState(t)
	source, _ := capturedUpgradeFixture(t)
	first := selectUpgradeFixture(t, source)
	if err := first.quiesce(); err != nil {
		t.Fatal(err)
	}
	selected := upgradeDirectory(source) + ".selected"
	if err := os.Rename(selected, selected+".retained"); err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	failed := selectUpgradeFixture(t, source)
	if failed.store != nil || failed.upgrade.phase != "failed" || absentRecoveryFile(selected) != nil {
		t.Fatal("replaced a previously activated database")
	}
}

func TestMigrationReloadAfterContention(t *testing.T) {
	resetModelRouterABIState(t)
	path, snapshot := capturedUpgradeFixture(t)
	lock, err := acquireStorageSidecar(upgradeDirectory(path) + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	failed := selectUpgradeFixture(t, path)
	if failed.upgrade == nil || failed.upgrade.attempt != 3 || !errors.Is(failed.upgrade.failure, errUsageOwnerBusy) || failed.store != nil {
		t.Fatal("unbounded retry or unsafe open")
	}
	if err = failed.quiesce(); err != nil {
		t.Fatal(err)
	}
	paused := registerUpgradeFixture(t, path)
	paused.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	edit := recoveryFixtureJSON(t, lifecycleRequest{ConfigYAML: []byte("routes: [{alias: edited, models: [shared]}]")})
	if _, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginReconfigure, edit); err == nil {
		t.Fatal("accepted edit while migration was waiting for the lock")
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		paused.upgrade.mu.Lock()
		attempt := paused.upgrade.attempt
		paused.upgrade.mu.Unlock()
		if attempt >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no contention retry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	waitUpgradeWorker(t, paused.upgrade)
	if paused.upgrade.phase != "ready" || paused.upgrade.snapshot != snapshot || paused.upgrade.attempt < 2 || paused.upgrade.attempt > 3 {
		t.Fatal("failed to recover verified snapshot on retry")
	}
}

func TestMigrationRejectsEditsUntilReady(t *testing.T) {
	resetModelRouterABIState(t)
	path, _ := capturedUpgradeFixture(t)
	cfg := fmt.Sprintf("enabled: false\ndata_path: %q\n", path)
	register := func(config string) error {
		raw := recoveryFixtureJSON(t, lifecycleRequest{ConfigYAML: []byte(config)})
		_, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginReconfigure, raw)
		return err
	}
	if err := register(cfg); err != nil {
		t.Fatal(err)
	}
	p := modelRouterABIState.plugin
	if p.upgrade == nil {
		t.Fatal("missing pending migration")
	}
	for _, edit := range []string{cfg + "priority: 17\n", cfg + "routes: [{alias: changed, models: [shared]}]\n", "data_path: another.db\n"} {
		if err := register(edit); err == nil || modelRouterABIState.plugin != p || p.upgrade.stopped {
			t.Fatal("edit accepted or migration interrupted", err)
		}
	}
	for _, route := range modelRouterManagementRegistration().Routes {
		if route.Method == http.MethodGet {
			continue
		}
		resp := handleModelRouterManagement(p, pluginapi.ManagementRequest{Path: "/v0/management" + route.Path, Method: route.Method})
		if resp.StatusCode != http.StatusLocked || !bytes.Contains(resp.Body, []byte("Migration in progress")) {
			t.Fatal("unlocked mutation", route.Path)
		}
	}
	dashboard := pluginapi.ManagementRequest{Path: modelRouterDashboardPath, Method: http.MethodGet}
	if !bytes.Contains(handleModelRouterManagement(p, dashboard).Body, []byte(`role="alert">Migration in progress`)) {
		t.Fatal("missing migration alert")
	}
	models, err := p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	if err != nil || len(models.Models) != 0 {
		t.Fatal("disabled routing registered models", err)
	}
	waitUpgradeWorker(t, p.upgrade)
	active := modelRouterABIState.plugin
	if active.store == nil || active.upgrade != nil || bytes.Contains(handleModelRouterManagement(active, dashboard).Body, []byte(`role="alert">Migration in progress`)) {
		t.Fatal("migration did not unlock")
	}
	if err = register(cfg + "priority: 17\n"); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationRejectsEditedCapture(t *testing.T) {
	resetModelRouterABIState(t)
	path, snapshot := capturedUpgradeFixture(t)
	before := recoveryFixtureStat(t, snapshot)
	db, err := openExistingUsagePool(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=99")
	recoveryFixtureClose(t, db)
	if !os.SameFile(before, recoveryFixtureStat(t, snapshot)) {
		t.Fatal("fixture replaced snapshot")
	}
	failed := selectUpgradeFixture(t, path)
	if failed.store != nil || failed.upgrade.phase != "failed" || absentRecoveryFile(upgradeDirectory(path)+".selected") != nil {
		t.Fatal("accepted edited snapshot")
	}
}

func TestMigrationRejectsStaleCapture(t *testing.T) {
	resetModelRouterABIState(t)
	path, snapshot := capturedUpgradeFixture(t)
	p := registerUpgradeFixture(t, path)
	if err := p.quiesce(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(snapshot, snapshot+".retained"); err != nil {
		t.Fatal(err)
	}
	recoveryFixtureWriteNew(t, snapshot, recoveryFixtureFile(t, snapshot+".retained"))
	failed := selectUpgradeFixture(t, path)
	if failed.store != nil || failed.upgrade.phase != "failed" || absentRecoveryFile(upgradeDirectory(path)+".selected") != nil {
		t.Fatal("accepted substituted snapshot")
	}
}

func TestMigrationColdLegacy(t *testing.T) {
	if !needsLegacyImport(errors.Join(errLegacyImport, nil)) || needsLegacyImport(errors.Join(errLegacyImport, errUsageOwnerClose)) {
		t.Fatal("cold handoff requires a clean close")
	}
	for _, tc := range []string{"v0.4.0", "v0.5.9", "v0.7.1", "cold retry", "invalid prices"} {
		t.Run(tc, func(t *testing.T) {
			resetModelRouterABIState(t)
			f := seedReleasedUsageFixture(t, tc)
			recoveryFixtureExec(t, f.db, "INSERT INTO requests VALUES(8,?,'bad')", f.stamp.UnixNano())
			if tc == "invalid prices" {
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET prices_json='bad'")
			}
			recoveryFixtureClose(t, f.db)
			before := recoveryFixtureFile(t, f.path)
			if tc == "cold retry" {
				u := newUsageUpgrade(f.path)
				if err := createRecoveryDirectory(upgradeDirectory(f.path)); err != nil {
					t.Fatal(err)
				}
				bindUpgradeSource(t, u)
			}
			p := selectUpgradeFixture(t, f.path)
			if !bytes.Equal(before, recoveryFixtureFile(t, f.path)) {
				t.Fatal("legacy file changed")
			}
			if tc == "invalid prices" {
				if p.store != nil || p.upgrade.failure == nil || absentRecoveryFile(upgradeDirectory(f.path)+".selected") != nil {
					t.Fatal("activated invalid settings")
				}
				return
			}
			if p.generation == nil || p.generation.Skipped["requests"] != 1 || p.store.path == f.path || recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", f.record) != 1 || recoveryFixtureInt(t, p.store.db, "SELECT next_sequence FROM store_state") != 27 {
				t.Fatal("wrong recovery result")
			}
		})
	}
}
