//go:build integration

package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSQLiteOwnerRecovery(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("published Linux amd64 plugin fixture")
	}
	// As in the native snapshot test, trailing data changes the ELF digest
	// without changing the old plugin's behavior.
	release := append(publishedV071Library(t), 0)
	path := filepath.Join(t.TempDir(), "usage.db")
	f := launchRoutingFixture(t, "", "", swapRoutes(path, []string{"before-recovery", "after-recovery"}), release)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	postSmokeChat(t, f.baseURL, "before-recovery")
	old := waitForHotSwapUsage(t, "before recovery", f.baseURL, "before-recovery", "shared")
	prices, prefs := saveUpgradeSettings(t, f.baseURL)
	original := recoveryFixtureStat(t, path)
	const version = "9.90.2"
	staged := filepath.Join(filepath.Dir(f.config), "next.so")
	runSmokeCommand(t, ".", "bash", ".github/xgo/build-plugin.sh", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+version, "-o", staged, ".")
	requestHotSwapVersion(t, f, staged, version)
	waitForStockRouterVersion(t, f.baseURL, version)
	// The failed worker logs before it exits. On restart, registration also
	// precedes activation. Wait for the same status the dashboard observes.
	waitStatus := func(recoveryID string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			status := getSmokeManagementJSON[storageStatus](t, f.baseURL, modelRouterUsageBasePath+"/status")
			if status.RecoveryID == recoveryID && status.Locked == (recoveryID != "") && !status.Pending {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("unexpected recovery status", status)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	id := waitForSelectionEvent(t, f, version, "failed")
	waitStatus(id)
	if !strings.Contains(upgradeLogs(t, f), `"owner_check":"digest_mismatch"`) || absentRecoveryFile(upgradeDirectory(path)) != nil {
		t.Fatal("expected a stopped owner check before any publication")
	}
	post := func(body string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, f.baseURL+modelRouterUsageBasePath+"/recover", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer local-management-key")
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil || resp.StatusCode != want {
			t.Fatalf("recovery returned %s, want %d, close %v", resp.Status, want, err)
		}
	}
	confirm := fmt.Sprintf(`{"confirm":"recover","operation_id":%q}`, id)
	post(`{"confirm":"recover","operation_id":"stale"}`, http.StatusConflict)
	post(`{"confirm":"reset"}`, http.StatusBadRequest)
	post(confirm+" {}", http.StatusBadRequest)
	if os.Getenv("MODEL_ROUTER_BROWSER_TEST") == "1" {
		cmd := exec.Command("node", "--test", "--test-name-pattern=^recover stopped migration", "tests/e2e/dashboard.test.mjs")
		cmd.Env = append(os.Environ(), "DASHBOARD_URL="+f.baseURL+modelRouterDashboardPath,
			"DASHBOARD_MANAGEMENT_KEY=local-management-key", "DASHBOARD_E2E_ALLOW_MUTATIONS=1", "DASHBOARD_RECOVERY_TEST=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("browser recovery: %v\n%s", err, out)
		} else {
			t.Log(string(out))
		}
	} else {
		post(confirm, http.StatusAccepted)
	}
	waitForVerifiedDestination(t, f, path, version, "")
	if got := getSmokeManagementJSON[storageStatus](t, f.baseURL, modelRouterUsageBasePath+"/status"); got != (storageStatus{}) {
		t.Fatal("recovery left tracking, editing or reset paused", got)
	}
	if getSmokeManagementJSON[usageRequestPage](t, f.baseURL, modelRouterUsageBasePath+"/requests").Total != 0 ||
		getSmokeManagementJSON[activityPage](t, f.baseURL, modelRouterManagementPath+"/activity").Total != 0 {
		t.Fatal("recovery imported request or activity history")
	}
	if !reflect.DeepEqual(prices, getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices")) ||
		!reflect.DeepEqual(prefs, getSmokeManagementJSON[dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences")) {
		t.Fatal("recovery changed prices or preferences")
	}
	postSmokeChat(t, f.baseURL, "after-recovery")
	if row := waitForHotSwapUsage(t, "after recovery", f.baseURL, "after-recovery", "shared"); row.Sequence != 1 {
		t.Fatal("new history did not start fresh")
	}
	post(confirm, http.StatusConflict)
	refreshUpgradeSelection(t, f, version, id, false)
	stopSelectionCPA(t, f)
	if !os.SameFile(original, recoveryFixtureStat(t, path)) {
		t.Fatal("recovery replaced the original database")
	}
	assertStockHotSwapSeed(t, path, old)
	f.process = startSmokeCPA(t, f.binary, f.config, f.baseURL)
	waitForStockRouterVersion(t, f.baseURL, version, 17)
	waitStatus("")
	waitForHotSwapUsage(t, "after restart", f.baseURL, "after-recovery", "shared")
	if getSmokeManagementJSON[usageRequestPage](t, f.baseURL, modelRouterUsageBasePath+"/requests").Total != 1 ||
		!reflect.DeepEqual(prices, getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices")) {
		t.Fatal("restart restored old history or lost saved prices")
	}
}

func TestSQLiteOwnerRecoveryRefusals(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "reader")
	runSmokeCommand(t, ".", "go", "build", "-o", bin, "./cmd/legacy-reader")
	original := readerBinary
	readerBinary = recoveryFixtureFile(t, bin)
	defer func() { readerBinary = original }()
	t.Run("unsupported journal", func(t *testing.T) {
		resetModelRouterABIState(t)
		f := seedReleasedUsageFixture(t, "v0.7.1")
		recoveryFixtureExec(t, f.db, "PRAGMA journal_mode=DELETE")
		recoveryFixtureClose(t, f.db)
		p := registerUpgradeFixture(t, f.path)
		p.upgrade.admissionErr = readIsolated(t.Context(), f.path, func(usageQuery) error { return nil })
		p.upgrade.start()
		waitUpgradeWorker(t, p.upgrade)
		if !errors.Is(p.upgrade.failure, errLegacyJournal) || p.storageStatus().RecoveryID != "" {
			t.Fatal("unsupported journal classified as a recoverable owner error", p.upgrade.failure)
		}
		req := pluginapi.ManagementRequest{Path: modelRouterUsageBasePath + "/recover", Method: http.MethodPost,
			Body: recoveryFixtureJSON(t, map[string]string{"confirm": "recover", "operation_id": p.upgrade.id})}
		if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusLocked {
			t.Fatal("unsupported journal allowed recovery")
		}
	})
	for _, tc := range []struct {
		name string
		want error
	}{
		{"prices", errCriticalSQLiteState}, {"preferences", errCriticalSQLiteState},
		{"writer", errUsageOwnerBusy}, {"replaced", errUsageOwnerIdentity}, {"selection", errStaleActivation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetModelRouterABIState(t)
			f := seedReleasedUsageFixture(t, "v0.7.1")
			if tc.name == "prices" || tc.name == "preferences" {
				recoveryFixtureExec(t, f.db, "UPDATE store_state SET "+tc.name+"_json='invalid'")
			}
			recoveryFixtureClose(t, f.db)
			p := registerUpgradeFixture(t, f.path)
			p.upgrade.admissionErr = errLegacyDigest
			p.upgrade.start()
			waitUpgradeWorker(t, p.upgrade)
			root := upgradeDirectory(f.path)
			switch tc.name {
			case "writer":
				lock, err := acquireUsageFileLock(f.path)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			case "replaced":
				if err := os.Rename(f.path, f.path+".old"); err != nil {
					t.Fatal(err)
				}
				recoveryFixtureWriteNew(t, f.path, recoveryFixtureFile(t, f.path+".old"))
			case "selection":
				recoveryFixtureWriteNew(t, root, []byte("other selection"))
			}
			req := pluginapi.ManagementRequest{Path: modelRouterUsageBasePath + "/recover", Method: http.MethodPost,
				Body: recoveryFixtureJSON(t, map[string]string{"confirm": "recover", "operation_id": p.upgrade.id})}
			if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusAccepted {
				t.Fatalf("recovery request rejected: %d", r.StatusCode)
			}
			if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusLocked {
				t.Fatal("duplicate started a second recovery")
			}
			waitUpgradeWorker(t, p.upgrade)
			status := p.storageStatus()
			if !errors.Is(p.upgrade.failure, tc.want) || !status.Locked || status.RecoveryID != "" || !strings.Contains(status.Message, "Recovery stopped") {
				t.Fatal("failed recovery did not stay locked", status, p.upgrade.failure)
			}
			if tc.name == "selection" {
				if string(recoveryFixtureFile(t, root)) != "other selection" {
					t.Fatal("recovery replaced an existing selection")
				}
			} else if absentRecoveryFile(root) != nil {
				t.Fatal("failed recovery published a store")
			}
		})
	}
}
