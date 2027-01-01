package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	for _, fixture := range []string{"attempt", "dated", "wal", "shm", "journal"} {
		t.Run(fixture, func(t *testing.T) {
			resetModelRouterABIState(t)
			path := filepath.Join(t.TempDir(), "usage.db")
			if fixture == "attempt" {
				if err := createRecoveryDirectory(upgradeDirectory(path)); err != nil {
					t.Fatal(err)
				}
			} else if fixture == "dated" {
				recoveryFixtureWriteNew(t, upgradeDirectory(path)+".selected", []byte("obsolete"))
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
			if p.upgrade.phase != "failed" || p.upgrade.verified != nil {
				t.Fatal("missing source was silently accepted")
			}
			page := dashboardThroughABI(t)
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

func closedLegacyFixture(t *testing.T) string {
	t.Helper()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", time.Now().UTC().Add(-31*24*time.Hour))
	recoveryFixtureClose(t, f.db)
	return f.path
}

func selectUpgradeFixture(t *testing.T, source string) *modelRouterPlugin {
	t.Helper()
	paused := registerUpgradeFixture(t, source)
	if paused.upgrade == nil && paused.store != nil && paused.history != nil {
		return paused
	}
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

func TestMigrationReconfigureAfterHistory(t *testing.T) {
	resetModelRouterABIState(t)
	selectUpgradeFixture(t, closedLegacyFixture(t))
	path := filepath.Join(t.TempDir(), "next.db")
	next := registerUpgradeFixture(t, path)
	if next.history != nil || next.store.path != path {
		t.Fatal("completed history retained the previous destination")
	}
}

func TestMigrationDurableActivation(t *testing.T) {
	resetModelRouterABIState(t)
	source := closedLegacyFixture(t)
	root := upgradeDirectory(source)
	first := selectUpgradeFixture(t, source)
	if first.history == nil || first.upgrade != nil || first.trackingSince.IsZero() {
		t.Fatal("failed to activate the new store")
	}
	m := first.history.verified
	if first.history.copied != 0 || m.Sequence != 27 || first.store.path != m.Destination {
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
	selection, err := selectedUsage(source)
	if err != nil || selection.ID != m.ID || selection.Status != "complete" {
		t.Fatal("missing selection", err)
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
	if err := os.Rename(source, source+".retained"); err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	if err := os.Rename(m.Destination, m.Destination+".backup"); err != nil {
		t.Fatal(err)
	}
	recoveryFixtureWriteNew(t, m.Destination, recoveryFixtureFile(t, m.Destination+".backup"))
	if err := restrictNewRecoveryMarker(m.Destination); err != nil {
		t.Fatal(err)
	}
	// A restored selection written by an earlier build can still name a different machine's files.
	old := recoveryFixtureJSON(t, map[string]any{
		"ID": selection.ID, "Sequence": selection.Sequence, "Status": selection.Status, "Skipped": selection.Skipped,
		"Source": source + ".retained", "Destination": m.Destination + ".backup", "SourceID": "old", "DestinationID": "stale",
	})
	if err := os.WriteFile(filepath.Join(root, "selection.json"), old, 0600); err != nil {
		t.Fatal(err)
	}
	second := selectUpgradeFixture(t, source)
	if second.history == nil || second.history.verified.ID != m.ID || second.store.path != m.Destination {
		t.Fatal("restart switched generation")
	}
	got, err := second.store.QueryPreferences()
	if err != nil || got.RequestPageSize != 33 || recoveryFixtureInt(t, second.store.db, "SELECT next_sequence FROM store_state") != 28 {
		t.Fatal("restart lost settings or tracking", err)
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

func TestMigrationRejectsEditsUntilReady(t *testing.T) {
	resetModelRouterABIState(t)
	path := closedLegacyFixture(t)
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

func TestMigrationRequiresCleanClose(t *testing.T) {
	if !needsLegacyImport(errors.Join(errLegacyImport, nil)) || needsLegacyImport(errors.Join(errLegacyImport, errUsageOwnerClose)) {
		t.Fatal("cold handoff requires a clean close")
	}
}

func TestTerminalSelectionLockHandoff(t *testing.T) {
	for _, released := range []bool{true, false} {
		name := "still_held"
		if released {
			name = "released_before_models"
		}
		t.Run(name, func(t *testing.T) {
			resetModelRouterABIState(t)
			source := closedLegacyFixture(t)
			first := selectUpgradeFixture(t, source)
			selection := *first.history.verified
			if err := first.quiesce(); err != nil {
				t.Fatal(err)
			}
			guard, err := acquireStorageSidecar(upgradeDirectory(source) + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := guard.Close(); err != nil {
					t.Error(err)
				}
			}()
			p := registerUpgradeFixture(t, source)
			if p.upgrade == nil || p.store != nil {
				t.Fatal("busy selection was not deferred")
			}
			if released {
				if err := guard.Close(); err != nil {
					t.Fatal(err)
				}
				guard = nil
			}
			if _, err := p.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{}); err != nil {
				t.Fatal(err)
			}
			waitUpgradeWorker(t, p.upgrade)
			modelRouterABIState.Lock()
			active := modelRouterABIState.plugin
			modelRouterABIState.Unlock()
			if !released {
				if active.store != nil || !active.storageStatus().Locked || !errors.Is(p.upgrade.failure, errUsageOwnerBusy) {
					t.Fatal("continuing contention did not remain a visible refusal")
				}
				return
			}
			if active.store == nil || active.upgrade != nil || active.history.verified.ID != selection.ID || active.store.path != selection.Destination {
				t.Fatalf("released lock did not activate the selected store: %v", p.upgrade.failure)
			}
			active.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "after-lock-release", RequestedAt: time.Now().UTC(), Generate: true})
			if active.storageStatus().Locked || recoveryFixtureInt(t, active.store.db, "SELECT count(*) FROM requests WHERE sequence=28") != 1 {
				t.Fatal("tracking or editing did not resume after lock release")
			}
		})
	}
}

func TestTerminalSelectionFallbackPreservesCleanupErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"stale", errStaleActivation, true},
		{"joined_stale", errors.Join(errStaleActivation), true},
		{"wrapped_stale", fmt.Errorf("selection: %w", errStaleActivation), true},
		{"busy", errUsageOwnerBusy, true},
		{"joined_busy", errors.Join(errUsageOwnerBusy), true},
		{"wrapped_busy", fmt.Errorf("selection: %w", errUsageOwnerBusy), true},
		{"busy_and_close", errors.Join(errUsageOwnerBusy, errUsageOwnerClose), false},
		{"wrapped_busy_and_close", fmt.Errorf("selection: %w", errors.Join(errUsageOwnerBusy, os.ErrClosed)), false},
		{"close_error", errUsageOwnerClose, false},
		{"stale_and_close", errors.Join(errStaleActivation, errUsageOwnerClose), false},
		{"wrapped_join", fmt.Errorf("selection: %w", errors.Join(errStaleActivation, os.ErrClosed)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &usageUpgrade{}
			store, err := u.finishReopen(nil, nil, tc.err)
			if store != nil || u.verified != nil {
				t.Fatal("failed selection activated storage")
			}
			if tc.fallback {
				if err != nil {
					t.Fatalf("clean deferred-selection fallback rejected: %v", err)
				}
			} else if err != tc.err {
				t.Fatalf("cleanup failure was suppressed or replaced: got %v, want %v", err, tc.err)
			}
		})
	}
}

func TestTerminalSelectionRefusesUnsafeStorage(t *testing.T) {
	for _, failure := range []string{"missing", "invalid", "writer"} {
		t.Run(failure, func(t *testing.T) {
			resetModelRouterABIState(t)
			source := closedLegacyFixture(t)
			first := selectUpgradeFixture(t, source)
			selection := *first.history.verified
			if err := first.quiesce(); err != nil {
				t.Fatal(err)
			}
			original := recoveryFixtureFile(t, source)
			destination := recoveryFixtureFile(t, selection.Destination)
			switch failure {
			case "missing":
				if err := os.Rename(selection.Destination, selection.Destination+".retained"); err != nil {
					t.Fatal(err)
				}
			case "invalid":
				if err := os.WriteFile(filepath.Join(upgradeDirectory(source), "selection.json"), []byte(`{"Status":"complete"}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "writer":
				guard, err := acquireUsageFileLock(selection.Destination)
				if err != nil {
					t.Fatal(err)
				}
				defer guard.Close()
			}
			p := selectUpgradeFixture(t, source)
			route, err := p.RouteModel(t.Context(), pluginapi.ModelRouteRequest{RequestedModel: "available"})
			if err != nil || !route.Handled || p.store != nil || p.upgrade == nil || p.upgrade.phase != "failed" || !p.storageStatus().Locked {
				t.Fatal("unsafe selection did not preserve visible failure and routing", err)
			}
			if !bytes.Equal(original, recoveryFixtureFile(t, source)) {
				t.Fatal("modified original storage")
			}
			if failure == "missing" {
				if absentRecoveryFile(selection.Destination) != nil {
					t.Fatal("created an empty replacement")
				}
			} else if !bytes.Equal(destination, recoveryFixtureFile(t, selection.Destination)) {
				t.Fatal("modified rejected destination")
			}
		})
	}
}

func TestTerminalSelectionReopensWithoutMigration(t *testing.T) {
	for _, phase := range []string{"complete", "partial"} {
		t.Run(phase, func(t *testing.T) {
			resetModelRouterABIState(t)
			source := closedLegacyFixture(t)
			first := selectUpgradeFixture(t, source)
			selection := *first.history.verified
			first.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "destination-only", RequestedAt: time.Now().UTC(), Generate: true})
			if err := first.quiesce(); err != nil {
				t.Fatal(err)
			}
			selection.Status, selection.Skipped = phase, 2
			if err := writeUpgradeReceipt(filepath.Join(upgradeDirectory(source), "selection.json"), selection); err != nil {
				t.Fatal(err)
			}
			p := registerUpgradeFixture(t, source)
			if p.upgrade != nil || p.store == nil || !p.trackingSince.IsZero() {
				t.Fatal("terminal selection entered migration or introduced a tracking cutoff")
			}
			if p.history == nil || p.history.done != nil || p.history.verified.ID != selection.ID || p.store.path != selection.Destination {
				t.Fatal("terminal reopen lost its selection or started a worker")
			}
			if status := p.storageStatus(); status.Locked || status.Pending || !bytes.Contains([]byte(status.Message), []byte("skipped 2")) || phase == "partial" && !bytes.Contains([]byte(status.Message), []byte("incomplete")) {
				t.Fatalf("terminal warning/status changed: %+v", status)
			}
			p = registerUpgradeFixture(t, source)
			if p.store.path != selection.Destination || recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests WHERE sequence=28") != 1 {
				t.Fatal("reconfiguration reopened the source instead of selected usage")
			}
		})
	}
}
