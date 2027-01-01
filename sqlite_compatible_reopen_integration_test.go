//go:build integration

package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func publishedV083Library(t *testing.T) []byte {
	t.Helper()
	path := os.Getenv("MODEL_ROUTER_V083_BIN")
	if !filepath.IsAbs(path) {
		t.Fatal("MODEL_ROUTER_V083_BIN must name the published v0.8.3 library")
	}
	data := recoveryFixtureFile(t, path)
	raw := recoveryFixtureFile(t, filepath.Join(filepath.Dir(path), "model-router_0.8.3_linux_amd64.zip"))
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != "88495830a8d2962640e671b3f9391282681b897cef5ec0fb324edd23b8685bf5" {
		t.Fatal("wrong v0.8.3 Linux amd64 archive")
	}
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != "model-router.so" {
		t.Fatal("invalid v0.8.3 archive", err)
	}
	r, err := z.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	extracted, err := io.ReadAll(r)
	closeErr := r.Close()
	if err != nil || closeErr != nil || !bytes.Equal(data, extracted) {
		t.Fatal("v0.8.3 library differs from archive")
	}
	return data
}

func compatibleReopenBrowserCheckpoint(t *testing.T, name, phase string) {
	t.Helper()
	if evidence := os.Getenv("MODEL_ROUTER_REOPEN_BROWSER"); evidence != "" {
		target := filepath.Join(evidence, name)
		if err := os.WriteFile(target+".checkpoint", []byte(phase), 0600); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(15 * time.Second); ; {
			if got, err := os.ReadFile(target + ".observed"); err == nil && string(got) == phase {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("browser did not observe %s", phase)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestSQLiteCompatibleReopenWithV083(t *testing.T) {
	if os.Getenv("MODEL_ROUTER_V083_BIN") == "" {
		t.Skip("set MODEL_ROUTER_V083_BIN for the exact #55 upgrade fixtures")
	}
	t.Setenv("CPA_SOURCE", verifiedUpgradeSource(t, os.Getenv("CPA_SOURCE"), "1c0d1cd5fea1cb2aeda5a06358bf74ae9277a3cd"))
	v083 := publishedV083Library(t)
	v071 := publishedV071Library(t)
	for _, migrated := range []bool{false, true} {
		name := "created_v083"
		if migrated {
			name = "v071_to_v083"
		}
		t.Run(name, func(t *testing.T) {
			const candidate = "9.91.55"
			path := filepath.Join(t.TempDir(), "usage.db")
			aliases := []string{"retained-history", "destination-only", "after-upgrade", "after-restart"}
			release := v083
			version := "0.8.3"
			if migrated {
				release = v071
				version = "0.7.1"
			}
			f := launchRoutingFixture(t, "", "", swapRoutes(path, aliases), release)
			waitForStockRouterVersion(t, f.baseURL, version)
			postSmokeChat(t, f.baseURL, aliases[0])
			waitForHotSwapUsage(t, "history seed", f.baseURL, aliases[0], "shared")
			destination := path
			var generation string
			if migrated {
				stage := filepath.Join(filepath.Dir(f.config), "v083.so")
				recoveryFixtureWriteNew(t, stage, v083)
				requestHotSwapVersion(t, f, stage, "0.8.3")
				waitForStockRouterVersion(t, f.baseURL, "0.8.3")
				for deadline := time.Now().Add(12 * time.Second); ; {
					m, err := selectedUsage(path)
					if err == nil && m.Status == "complete" {
						destination, generation = m.Destination, m.ID
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("v0.7.1 to released v0.8.3 fixture did not finish", err)
					}
					time.Sleep(30 * time.Millisecond)
				}
			}
			postSmokeChat(t, f.baseURL, aliases[1])
			waitForHotSwapUsage(t, "v0.8.3 write", f.baseURL, aliases[1], "shared")
			price, prefs := saveUpgradeSettings(t, f.baseURL)
			t.Logf("exact fixture ready: layout=%s source=%s destination=%s generation=%s", name, path, destination, generation)
			if evidence := os.Getenv("MODEL_ROUTER_REOPEN_BROWSER"); evidence != "" {
				target := filepath.Join(evidence, name)
				if err := os.WriteFile(target+".url", []byte(f.baseURL+modelRouterDashboardPath), 0600); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(30 * time.Second); ; {
					if _, err := os.Stat(target + ".ready"); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("browser did not attach before the transition")
					}
					time.Sleep(20 * time.Millisecond)
				}
				defer func() {
					if err := os.WriteFile(target+".done", []byte("complete"), 0600); err != nil {
						t.Error(err)
					}
				}()
			}
			stage := filepath.Join(filepath.Dir(f.config), "candidate.so")
			runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+candidate, "-o", stage, ".")
			var mu sync.Mutex
			var statuses []storageStatus
			var unavailable int
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					var status storageStatus
					err := requestSmokeManagementJSON(f.baseURL, modelRouterUsageBasePath+"/status", &status)
					mu.Lock()
					if err != nil {
						unavailable++
					} else {
						statuses = append(statuses, status)
					}
					mu.Unlock()
					select {
					case <-stop:
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}()
			defer func() { close(stop); <-done }()
			requestHotSwapVersion(t, f, stage, candidate)
			waitForStockRouterVersion(t, f.baseURL, candidate)
			compatibleReopenBrowserCheckpoint(t, name, "upgraded")
			postSmokeChat(t, f.baseURL, aliases[2])
			waitForHotSwapUsage(t, "candidate write", f.baseURL, aliases[2], "shared")
			order := getSmokeManagementJSON[routeDisplayOrder](t, f.baseURL, modelRouterManagementPath+"/route-order")
			order.Aliases = []string{aliases[3], aliases[2], aliases[1], aliases[0]}
			putSmokeManagementJSON[routeDisplayOrder, routeDisplayOrder](t, f.baseURL, modelRouterManagementPath+"/route-order", order)
			patchRouterForUpgrade(t, f, `{"priority":17}`)
			waitForStockRouterVersion(t, f.baseURL, candidate, 17)
			stopSelectionCPA(t, f)
			f.process = startSmokeCPA(t, f.binary, f.config, f.baseURL)
			waitForStockRouterVersion(t, f.baseURL, candidate, 17)
			compatibleReopenBrowserCheckpoint(t, name, "restarted")
			postSmokeChat(t, f.baseURL, aliases[3])
			waitForHotSwapUsage(t, "restart write", f.baseURL, aliases[3], "shared")
			page := getSmokeManagementJSON[usageRequestPage](t, f.baseURL, modelRouterUsageBasePath+"/requests")
			if page.Total != len(aliases) {
				t.Fatalf("usage gap or duplicate: %d records, want %d", page.Total, len(aliases))
			}
			seen := map[string]uint64{}
			for _, row := range page.Items {
				seen[row.RouterModel] = row.Sequence
			}
			for i, alias := range aliases {
				if seen[alias] != uint64(i+1) {
					t.Fatalf("wrong sequence for %s: %d", alias, seen[alias])
				}
			}
			if got := getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices"); !reflect.DeepEqual(got, price) {
				t.Fatal("price changes after upgrade/restart")
			}
			if got := getSmokeManagementJSON[dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences"); !reflect.DeepEqual(got, prefs) {
				t.Fatal("preference changes after upgrade/restart")
			}
			if got := getSmokeManagementJSON[routeDisplayOrder](t, f.baseURL, modelRouterManagementPath+"/route-order"); !reflect.DeepEqual(got.Aliases, order.Aliases) {
				t.Fatal("order did not survive reconfiguration/restart")
			}
			if migrated {
				m, err := selectedUsage(path)
				if err != nil || m.ID != generation || m.Destination != destination {
					t.Fatal("changed selected destination/generation", err)
				}
			}
			logs := stopSelectionCPA(t, f)
			for _, line := range strings.Split(logs, "\n") {
				_, raw, ok := strings.Cut(line, "model_router.storage.migration ")
				if !ok {
					continue
				}
				var event struct {
					Version string `json:"plugin_version"`
					Phase   string `json:"phase"`
					Outcome string `json:"outcome"`
				}
				if json.Unmarshal([]byte(raw), &event) == nil && event.Version == candidate && event.Phase == "pause" && event.Outcome == "started" {
					t.Error("healthy terminal reopen started a migration worker")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for _, status := range statuses {
				if status.Pending || strings.Contains(status.Message, "Migration") || strings.Contains(status.Message, "Importing") {
					t.Errorf("healthy transition exposed migration: %+v", status)
				}
			}
			t.Logf("status samples=%d host-unavailable observations=%d requests=%d", len(statuses), unavailable, len(f.calls()))
		})
	}
}
