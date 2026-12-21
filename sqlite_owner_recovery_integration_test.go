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
	const version = "9.90.2"
	staged := filepath.Join(t.TempDir(), "candidate.so")
	runSmokeCommand(t, ".", "bash", ".github/xgo/build-plugin.sh", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+version, "-o", staged, ".")
	for _, mode := range []string{"missing-shadow", "digest-mismatch", "unsafe-counter", "manual-backup", "verified-writer"} {
		t.Run(mode, func(t *testing.T) {
			exerciseOwnerRecovery(t, mode, staged, version)
		})
	}
}

func exerciseOwnerRecovery(t *testing.T, mode, candidate, version string) {
	release := publishedV071Library(t)
	if mode != "missing-shadow" && mode != "verified-writer" {
		// An inert byte changes the digest without changing the old plugin's behavior.
		release = append(release, 0)
	}
	path := filepath.Join(t.TempDir(), "usage.db")
	f := launchRoutingFixtureWithDir(t, "", "", swapRoutes(path, []string{"before-recovery", "after-recovery"}), release, true)
	waitForStockRouterVersion(t, f.baseURL, "0.7.1")
	postSmokeChat(t, f.baseURL, "before-recovery")
	old := waitForHotSwapUsage(t, "before recovery", f.baseURL, "before-recovery", "shared")
	prices, prefs := saveUpgradeSettings(t, f.baseURL)
	original := recoveryFixtureStat(t, path)
	dir := filepath.Dir(f.config)
	staged := filepath.Join(dir, "next.so")
	recoveryFixtureWriteNew(t, staged, recoveryFixtureFile(t, candidate))
	ownerCheck := "digest_mismatch"
	var blocker *usageFileLock
	if mode == "missing-shadow" {
		ownerCheck = "shadow_missing"
		shadow := filepath.Join(dir, "plugins", ".shadow", "cliproxy-plugin-model-router-"+publishedLegacyDigest()[:32]+".so")
		if err := os.Rename(shadow, filepath.Join(dir, "old-library")); err != nil {
			t.Fatal(err)
		}
	}
	db, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "manual-backup", "verified-writer":
		recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=-1")
	case "unsafe-counter":
		recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=0")
	default:
		recoveryFixtureExec(t, db, "INSERT INTO requests VALUES(2,?,'bad')", time.Now().UnixNano())
		recoveryFixtureExec(t, db, "UPDATE store_state SET next_sequence=2")
	}
	recoveryFixtureClose(t, db)
	if mode == "manual-backup" || mode == "verified-writer" {
		// Hold the source lock across the automatic attempt only.
		blocker, err = acquireUsageFileLock(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = blocker.Close() })
	}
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
	id := waitForSelectionEvent(t, f, version, "pause")
	if mode != "verified-writer" {
		waitForSelectionEvent(t, f, version, "legacy_reader")
		if !strings.Contains(upgradeLogs(t, f), `"owner_check":"`+ownerCheck+`"`) {
			t.Fatal("missing isolated reader diagnostic", ownerCheck)
		}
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
	if blocker != nil {
		waitForSelectionEvent(t, f, version, "failed")
		waitStatus(id)
		if mode == "verified-writer" && strings.Contains(upgradeLogs(t, f), `"phase":"legacy_reader"`) {
			t.Fatal("expected the original published library to pass verification")
		}
		if !strings.Contains(upgradeLogs(t, f), `"cause":"ownership_contended"`) || absentRecoveryFile(upgradeDirectory(path)) != nil {
			t.Fatal("expected the source lock to prevent publication")
		}
		if err := blocker.Close(); err != nil {
			t.Fatal(err)
		}
		blocker = nil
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
	} else {
		waitForSelectionEvent(t, f, version, "history")
		if strings.Contains(upgradeLogs(t, f), `"phase":"failed"`) {
			t.Fatal("automatic reader fallback reported a terminal failure")
		}
	}
	waitForVerifiedDestination(t, f, path, version, "")
	waitStatus("")
	status := getSmokeManagementJSON[storageStatus](t, f.baseURL, modelRouterUsageBasePath+"/status")
	wantHistory, next := 0, uint64(1)
	switch mode {
	case "manual-backup", "verified-writer":
		if status.Message != "" {
			t.Fatal("manual recovery left a warning", status)
		}
	case "unsafe-counter":
		if !strings.Contains(status.Message, "empty history") || !strings.Contains(upgradeLogs(t, f), `"outcome":"invalid_request_sequence"`) {
			t.Fatal("missing fresh history notice", status)
		}
	default:
		wantHistory, next = 1, 3
		if !strings.Contains(status.Message, "skipped 1 malformed") ||
			!reflect.DeepEqual(waitForHotSwapUsage(t, "recovered", f.baseURL, "before-recovery", "shared"), old) {
			t.Fatal("expected a retained request and a skipped malformed row", status)
		}
	}
	if getSmokeManagementJSON[usageRequestPage](t, f.baseURL, modelRouterUsageBasePath+"/requests").Total != wantHistory ||
		getSmokeManagementJSON[activityPage](t, f.baseURL, modelRouterManagementPath+"/activity").Total != 0 {
		t.Fatal("unexpected request or activity history")
	}
	if !reflect.DeepEqual(prices, getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices")) ||
		!reflect.DeepEqual(prefs, getSmokeManagementJSON[dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences")) {
		t.Fatal("recovery changed prices or preferences")
	}
	postSmokeChat(t, f.baseURL, "after-recovery")
	if row := waitForHotSwapUsage(t, "after recovery", f.baseURL, "after-recovery", "shared"); row.Sequence != next {
		t.Fatalf("new request sequence %d, want %d", row.Sequence, next)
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
	if getSmokeManagementJSON[usageRequestPage](t, f.baseURL, modelRouterUsageBasePath+"/requests").Total != wantHistory+1 ||
		!reflect.DeepEqual(prices, getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices")) {
		t.Fatal("restart changed history or lost saved prices")
	}
}

func TestSQLiteOwnerRecoveryRefusals(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "reader")
	runSmokeCommand(t, ".", "go", "build", "-o", bin, "./cmd/legacy-reader")
	original := readerBinary
	readerBinary = recoveryFixtureFile(t, bin)
	defer func() { readerBinary = original }()
	for _, when := range []string{"before publication", "after publication"} {
		t.Run("reader interrupted "+when, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("uses a shell wrapper to interrupt the reader")
			}
			resetModelRouterABIState(t)
			f := seedReleasedUsageFixture(t, "v0.7.1")
			recoveryFixtureExec(t, f.db, "UPDATE store_state SET next_sequence=0")
			recoveryFixtureClose(t, f.db)
			p := registerUpgradeFixture(t, f.path)
			p.upgrade.admissionErr = errLegacyDigest
			reader := readerBinary
			defer func() { readerBinary = reader }()
			// Either exit immediately, or serve real queries until the worker
			// closes stdin and then report a failure during reader cleanup.
			script := "#!/bin/sh\n"
			if when == "after publication" {
				script += "'" + strings.ReplaceAll(bin, "'", "'\\''") + "'\n"
			}
			readerBinary = []byte(script + "exit 1\n")
			p.upgrade.start()
			waitUpgradeWorker(t, p.upgrade)
			status := p.storageStatus()
			if !errors.Is(p.upgrade.failure, errReaderStream) || p.upgrade.verified != nil || !status.Locked {
				t.Fatal("expected interruption before activation", p.upgrade.failure, status)
			}
			if when == "before publication" {
				if status.RecoveryID != p.upgrade.id || absentRecoveryFile(upgradeDirectory(f.path)) != nil {
					t.Fatal("interrupted reader did not offer the backup", status)
				}
				return
			}
			m, err := selectedUsage(f.path)
			if err != nil || m.ID != p.upgrade.id || m.Status != "complete" {
				t.Fatal("missing completed selection", m, err)
			}
			if status.RecoveryID != "" || !strings.Contains(status.Message, "reload") {
				t.Fatal("expected reload guidance without recovery", status)
			}
			req := pluginapi.ManagementRequest{Path: modelRouterUsageBasePath + "/recover", Method: http.MethodPost,
				Body: recoveryFixtureJSON(t, map[string]string{"confirm": "recover", "operation_id": m.ID})}
			if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusLocked {
				t.Fatal("recovery accepted after publication", r.StatusCode)
			}
			resetModelRouterABIState(t)
			reloaded := selectUpgradeFixture(t, f.path)
			if reloaded.store == nil || reloaded.history.verified.ID != m.ID || reloaded.storageStatus().Locked ||
				recoveryFixtureInt(t, reloaded.store.db, "SELECT count(*) FROM requests") != 0 ||
				recoveryFixtureInt(t, reloaded.store.db, "SELECT count(*) FROM store_state WHERE next_sequence=0 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("reload did not activate the saved settings and fresh history")
			}
		})
	}
	for name, refusal := range map[string]error{
		"unreleased peer": errLegacyPeer,
		"cleanup failed":  errors.Join(errLegacyBuild, errLegacyCleanup),
	} {
		t.Run(name, func(t *testing.T) {
			resetModelRouterABIState(t)
			path := closedLegacyFixture(t)
			p := registerUpgradeFixture(t, path)
			p.upgrade.admissionErr = refusal
			p.upgrade.start()
			waitUpgradeWorker(t, p.upgrade)
			if !errors.Is(p.upgrade.failure, refusal) || !p.storageStatus().Locked ||
				p.storageStatus().RecoveryID != "" || absentRecoveryFile(upgradeDirectory(path)) != nil {
				t.Fatal("unsafe owner failure allowed recovery", p.upgrade.failure)
			}
		})
	}
	t.Run("unsupported journal", func(t *testing.T) {
		resetModelRouterABIState(t)
		f := seedReleasedUsageFixture(t, "v0.7.1")
		recoveryFixtureExec(t, f.db, "PRAGMA journal_mode=DELETE")
		recoveryFixtureClose(t, f.db)
		p := registerUpgradeFixture(t, f.path)
		p.upgrade.admissionErr = errLegacyDigest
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
		{"writer", errUsageOwnerBusy}, {"replaced", errUsageOwnerIdentity}, {"selection", errLegacyDigest},
	} {
		for _, mode := range []string{"automatic", "manual"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				resetModelRouterABIState(t)
				f := seedReleasedUsageFixture(t, "v0.7.1")
				if tc.name == "prices" || tc.name == "preferences" {
					recoveryFixtureExec(t, f.db, "UPDATE store_state SET "+tc.name+"_json='invalid'")
				}
				recoveryFixtureClose(t, f.db)
				p := registerUpgradeFixture(t, f.path)
				p.upgrade.admissionErr = errLegacyDigest
				if mode == "manual" {
					// A transient reader failure must not weaken the checks on retry.
					tmp := os.TempDir()
					t.Setenv("TMPDIR", bin)
					t.Setenv("TMP", bin)
					p.upgrade.start()
					waitUpgradeWorker(t, p.upgrade)
					if !errors.Is(p.upgrade.failure, errReaderStart) || p.storageStatus().RecoveryID != p.upgrade.id {
						t.Fatal("reader failure did not offer the backup", p.upgrade.failure)
					}
					t.Setenv("TMPDIR", tmp)
					t.Setenv("TMP", tmp)
				}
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
				if mode == "automatic" {
					p.upgrade.start()
				} else {
					req := pluginapi.ManagementRequest{Path: modelRouterUsageBasePath + "/recover", Method: http.MethodPost,
						Body: recoveryFixtureJSON(t, map[string]string{"confirm": "recover", "operation_id": p.upgrade.id})}
					if tc.name == "selection" {
						// A competing migration can publish after the failed attempt.
						if p.storageStatus().RecoveryID != "" || handleModelRouterManagement(p, req).StatusCode != http.StatusLocked {
							t.Fatal("recovery still offered for an occupied destination")
						}
						// If it appears just after confirmation, the worker must also refuse it.
						if err := p.upgrade.resume(t.Context(), true); !errors.Is(err, errStaleActivation) || string(recoveryFixtureFile(t, root)) != "other selection" {
							t.Fatal("manual recovery did not reject a stale selection", err)
						}
						return
					}
					if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusAccepted {
						t.Fatalf("recovery request rejected: %d", r.StatusCode)
					}
					if r := handleModelRouterManagement(p, req); r.StatusCode != http.StatusLocked {
						t.Fatal("duplicate started a second recovery")
					}
				}
				waitUpgradeWorker(t, p.upgrade)
				status := p.storageStatus()
				wantID := ""
				if mode == "automatic" && tc.name == "writer" {
					wantID = p.upgrade.id
				}
				if tc.want == errCriticalSQLiteState && !strings.Contains(status.Message, p.upgrade.id) {
					t.Fatal("missing operation ID for invalid settings", status)
				}
				if !errors.Is(p.upgrade.failure, tc.want) || !status.Locked || status.RecoveryID != wantID || mode == "manual" && !strings.Contains(status.Message, "Recovery stopped") {
					t.Fatal("failed recovery did not stay locked", status, p.upgrade.failure)
				}
				if tc.name == "selection" {
					if legacyOwnerCheck(p.upgrade.failure) != "digest_mismatch" {
						t.Fatal("existing selection masked the owner check", p.upgrade.failure)
					}
					if string(recoveryFixtureFile(t, root)) != "other selection" {
						t.Fatal("recovery replaced an existing selection")
					}
				} else if absentRecoveryFile(root) != nil {
					t.Fatal("failed recovery published a store")
				}
			})
		}
	}
}
