//go:build integration

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Stock CPA opens the new library before retiring the old one. Keep mandatory
// same-source coverage in shallow CI, and also exercise an actual v0.7.1
// upgrade when the verifier supplies the clean immutable baseline checkout.
func TestSQLiteHotSwapPreservesHealthyDatabaseWithCLIProxyAPI(t *testing.T) {
	// Do not let a user-level workspace, overlay or build flag replace old source.
	t.Setenv("GOWORK", "off")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Run("candidate_to_candidate", func(t *testing.T) {
		exerciseSQLiteHotSwap(t, ".", pluginVersion, false, false)
	})
	for _, tc := range []struct {
		name      string
		prunedGap bool
	}{
		{"v071_to_candidate_clean_wal_with_ordinary_request_held", false},
		{"v071_to_candidate_released_pruner_gap_with_ordinary_request_held", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := os.Getenv("MODEL_ROUTER_V071_SOURCE")
			if source == "" {
				t.Skip("set MODEL_ROUTER_V071_SOURCE to the clean exact v0.7.1 checkout")
			}
			root := verifiedV071FixtureSource(t, source)
			exerciseSQLiteHotSwap(t, root, "0.7.1", true, tc.prunedGap)
			_ = verifiedV071FixtureSource(t, root)
		})
	}
}

func verifiedV071FixtureSource(t *testing.T, source string) string {
	t.Helper()
	abs, err := filepath.Abs(source)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", root, "-c", "core.fsmonitor=false"}, args...)...)
		command.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0"}
		out, err := command.Output()
		if err != nil {
			t.Fatalf("could not verify the separate old Router checkout: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	const v071 = "5fc1bdc70047df08950ac3855b1af2fb69ea1357"
	if git("rev-parse", "--show-toplevel") != root || git("rev-parse", "HEAD") != v071 ||
		git("status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching") != "" {
		t.Fatal("MODEL_ROUTER_V071_SOURCE must be a clean checkout of the exact v0.7.1 commit")
	}
	return root
}

func exerciseSQLiteHotSwap(t *testing.T, source, oldVersion string, legacy, prunedGap bool) {
	t.Helper()
	const nextVersion = "9.90.2"
	if oldVersion == nextVersion {
		t.Fatal("the two fixture versions must be distinct")
	}
	path := filepath.Join(t.TempDir(), "usage.db")
	releaseVersion, legacyPruner := "", ""
	if legacy {
		releaseVersion = oldVersion
	}
	if prunedGap {
		// Build the stock pruner before starting the live synthetic route.
		legacyPruner = buildPinnedV071BoundaryPruner(t, source)
	}
	f := newRoutingFixtureFrom(t, source, releaseVersion, fmt.Sprintf(`
      data_path: %q
      retention_days: 365
      routes:
        - alias: before-update
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: still-running
          targets: [{provider: openai-compatible-west, model: held}]
        - alias: after-update
          targets: [{provider: openai-compatible-west, model: sibling}]
`, path))
	dir := filepath.Dir(f.config)
	staged := filepath.Join(dir, "next"+sharedLibraryExtension())
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion="+nextVersion, "-o", staged, ".")

	waitForStockRouterVersion(t, f.baseURL, oldVersion)
	send := func(alias string) {
		t.Helper()
		if !waitForSmokeModel(t, f.baseURL, alias, 10*time.Second) {
			t.Fatalf("route %q not available", alias)
		}
		if got := postSmokeChat(t, f.baseURL, alias)["model"]; got != alias {
			t.Fatalf("response model=%v, want %q", got, alias)
		}
	}
	send("before-update")
	old := waitForHotSwapUsage(t, "old library before swap", f.baseURL, "before-update", "shared")
	rates := tokenRates{Input: 7.25, Output: 9.5, CacheRead: 0.125, CacheCreation: 0.25}
	price := putSmokeManagementJSON[saveModelPricesRequest, modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices", saveModelPricesRequest{
		Prices: map[string]modelPrice{"shared": {tokenRates: rates}}, SyncSettings: defaultPriceSyncSettings(),
	})
	if price.Revision != 1 || !reflect.DeepEqual(price.Prices["shared"].tokenRates, rates) {
		t.Fatalf("fixture price was not saved: %+v", price)
	}
	prefs := defaultDashboardPreferences()
	prefs.RequestPageSize, prefs.GroupPageSize, prefs.TimeRange = 17, 37, "7d"
	prefs.RequestSort = "latency"
	prefs.GroupDimension, prefs.GroupSort, prefs.GroupOrder = "provider_model", "failed_requests", "asc"
	prefs.HiddenRequestColumns = []string{"api_key", "source"}
	savedPrefs := putSmokeManagementJSON[dashboardPreferences, dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences", prefs)
	if savedPrefs.RequestPageSize != 17 || savedPrefs.GroupPageSize != 37 || savedPrefs.TimeRange != "7d" ||
		savedPrefs.RequestSort != "latency" || savedPrefs.GroupDimension != "provider_model" || savedPrefs.GroupSort != "failed_requests" ||
		savedPrefs.GroupOrder != "asc" || !slices.Equal(savedPrefs.HiddenRequestColumns, prefs.HiddenRequestColumns) {
		t.Fatalf("the active pre-update library did not save nondefault preferences: %+v", savedPrefs)
	}
	preUpdate, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = preUpdate.Close() })
	settingsBefore := readHotSwapSettings(t, preUpdate)
	recoveryFixtureClose(t, preUpdate)
	assertHotSwapSettingsDecode(t, settingsBefore, price, savedPrefs)
	// Keep an ordinary file descriptor (not a SQLite lock) open so an unlink plus
	// recreation cannot appear to have the same identity through inode recycling.
	original, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	before, err := original.Stat()
	if err != nil {
		t.Fatal(err)
	}

	type response struct {
		status int
		body   []byte
		err    error
	}
	var pending chan response
	var release func()
	var expired, boundary storedUsageRecord
	var expiredURL string
	if legacy {
		if hotSwapHasCurrentPolicy(t, path) {
			t.Fatal("first library must prove it opened with the legacy SQLite schema/policy")
		}
		expired = seedStockHotSwapUsage(t, path, time.Now().UTC().Add(-31*24*time.Hour), "legacy-expiry-proof")
		// Query the same explicit historical range before and after. The
		// default 24-hour API range would conceal a 31-day-old control.
		expiredURL = modelRouterUsageBasePath + "/requests?" + url.Values{
			"from":         {expired.RequestedAt.Add(-time.Minute).Format(time.RFC3339Nano)},
			"to":           {expired.RequestedAt.Add(time.Minute).Format(time.RFC3339Nano)},
			"router_model": {expired.RouterModel},
		}.Encode()
		page := getSmokeManagementJSON[usageRequestPage](t, f.baseURL, expiredURL)
		if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != expired.Sequence ||
			!page.Items[0].RequestedAt.Equal(expired.RequestedAt) {
			t.Fatal("actual v0.7.1 did not serve the completed 31-day history control")
		}
		pending = make(chan response, 1)
		var once sync.Once
		release = func() { once.Do(func() { close(f.release) }) }
		t.Cleanup(release)
		go func() {
			status, body, err := sendSmokeChat(f.baseURL, "still-running", false)
			pending <- response{status, body, err}
		}()
		_ = waitForActivity(t, f.baseURL, "live", "still-running")
		for deadline := time.Now().Add(5 * time.Second); !slices.Contains(f.calls(), "west/held"); {
			if time.Now().After(deadline) {
				t.Fatal("ordinary old request never reached the loopback provider gate")
			}
			time.Sleep(25 * time.Millisecond)
		}
		// Both stock fixtures retain their prior ordinary request and the
		// completed 31-day control with correct aggregates before update.
		assertStockHotSwapSeed(t, path, old, 1)
		assertStockHotSwapSeed(t, path, expired, 1)
		if prunedGap {
			// The old stock image is still serving its held ordinary
			// request. Its exact independently built pruner removes the
			// earliest-minute aggregate before the candidate opens. This
			// does not arrange a legacy commit DURING the new snapshot.
			stamp := time.Now().UTC().AddDate(0, 0, -365).Truncate(time.Minute).Add(40 * time.Second)
			boundary = seedStockHotSwapUsage(t, path, stamp, "legacy-boundary-proof")
			assertStockHotSwapSeed(t, path, boundary, 1)
			runPinnedV071BoundaryPruner(t, legacyPruner, path, stamp, boundary.Sequence, 365)
			assertStockHotSwapSeed(t, path, boundary, 0)
		}
	}
	if err := os.Rename(staged, filepath.Join(dir, "plugins", "model-router-v"+nextVersion+sharedLibraryExtension())); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch, f.baseURL+cpaRouterConfigPath, strings.NewReader(fmt.Sprintf(`{"store":{"version":%q}}`, nextVersion)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer local-management-key")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("version update: %s %s", resp.Status, body)
	}
	// A saved setting or a routed HTTP 200 alone would also pass on a stock rollback.
	waitForStockRouterVersion(t, f.baseURL, nextVersion)
	if legacy {
		select {
		case <-pending:
			t.Fatal("old ordinary request exited before the new library became effective")
		default:
		}
		during, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, during) || hotSwapHasCurrentPolicy(t, path) {
			t.Fatal("hot upgrade replaced the live file or claimed legacy compaction completed")
		}
		page := getSmokeManagementJSON[usageRequestPage](t, f.baseURL, expiredURL)
		if page.Total != 0 || len(page.Items) != 0 {
			t.Fatal("new active library still served expired history with legacy retention_days: 365")
		}
		release()
		select {
		case got := <-pending:
			if got.err != nil || got.status != http.StatusOK {
				t.Fatalf("old ordinary response did not finish normally: status=%d err=%v", got.status, got.err)
			}
			var completion struct {
				Model   string `json:"model"`
				Choices []struct {
					Message struct{ Role, Content string } `json:"message"`
					Finish  string                         `json:"finish_reason"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(got.body, &completion); err != nil || completion.Model != "still-running" ||
				len(completion.Choices) != 1 || completion.Choices[0].Message.Role != "assistant" ||
				completion.Choices[0].Message.Content != "fixture" || completion.Choices[0].Finish != "stop" {
				t.Fatalf("old ordinary HTTP 200 did not contain its complete routed fixture reply: %v", err)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("old ordinary response did not finish after releasing the gate")
		}
	}
	if got := waitForHotSwapUsage(t, "candidate after swap", f.baseURL, "before-update", "shared"); !reflect.DeepEqual(got, old) {
		t.Fatalf("old row changed after swap: before=%+v after=%+v", old, got)
	}
	if got := getSmokeManagementJSON[modelPriceBook](t, f.baseURL, modelRouterUsageBasePath+"/prices"); !reflect.DeepEqual(got, price) {
		t.Fatalf("price book changed after swap: before=%+v after=%+v", price, got)
	}
	if got := getSmokeManagementJSON[dashboardPreferences](t, f.baseURL, modelRouterUsageBasePath+"/preferences"); !reflect.DeepEqual(got, savedPrefs) {
		t.Fatalf("preferences changed after swap: before=%+v after=%+v", savedPrefs, got)
	}
	send("after-update")
	fresh := waitForHotSwapUsage(t, "candidate after swap", f.baseURL, "after-update", "sibling")
	wantCalls := []string{"west/shared", "west/sibling"}
	if legacy {
		wantCalls = []string{"west/shared", "west/held", "west/sibling"}
	}
	if fresh.Sequence <= old.Sequence || legacy && (fresh.Sequence <= expired.Sequence || fresh.Sequence <= boundary.Sequence) || !slices.Equal(f.calls(), wantCalls) {
		t.Fatalf("old sequence=%d expired sequence=%d new sequence=%d provider calls=%v", old.Sequence, expired.Sequence, fresh.Sequence, f.calls())
	}

	// Stop only after both versions have served requests. Stop is best
	// effort; require the child's one Wait receipt before reading closed
	// SQLite independently. An exit after Kill is not a graceful drain.
	f.process.Stop()
	select {
	case <-f.process.done:
		if f.process.command.ProcessState == nil {
			t.Fatalf("CPA Wait did not confirm process exit: %v", f.process.waitErr)
		}
		t.Logf("CPA Wait confirmed exit (%v) before the independent SQLite read", f.process.command.ProcessState)
	default:
		t.Fatal("CPA did not exit within the fixture shutdown timeout; refusing a closed-store comparison")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("healthy main DB was replaced during a compatible update")
	}
	if legacy && hotSwapHasCurrentPolicy(t, path) {
		t.Fatal("legacy compaction was marked complete during the running swap")
	}
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsAfter := readHotSwapSettings(t, db)
	if !bytes.Equal(settingsBefore.prices, settingsAfter.prices) || !bytes.Equal(settingsBefore.preferences, settingsAfter.preferences) {
		t.Fatal("independent read after stopping CPA found changed saved price or preference bytes")
	}
	assertHotSwapSettingsDecode(t, settingsAfter, price, savedPrefs)
	checks := map[string]string{"PRAGMA journal_mode": "wal", "PRAGMA integrity_check": "ok"}
	if !legacy {
		checks["SELECT COUNT(*) FROM requests"] = "2"
	} else {
		assertLegacyHotExpiryRemoved(t, db, expired)
		if prunedGap {
			assertLegacyHotExpiryRemoved(t, db, boundary)
		}
	}
	// The held request proves rollout admission and that it can finish. Do
	// not count or promise its asynchronous usage across two old/new writers.
	for query, want := range checks {
		var got string
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %q, want %q; err=%v", query, got, want, err)
		}
	}
	for _, want := range []storedUsageRecord{old, fresh} {
		var payload []byte
		if err := db.QueryRow("SELECT payload FROM requests WHERE sequence=?", want.Sequence).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		var got storedUsageRecord
		if err := json.Unmarshal(payload, &got); err != nil {
			t.Fatal(err)
		}
		if got.Sequence != want.Sequence || got.RouterModel != want.RouterModel || got.PhysicalModel != want.PhysicalModel ||
			got.Attribution != attributionRouted || got.Failed || got.TotalTokens != want.TotalTokens {
			t.Fatalf("unexpected persisted sequence %d: %+v", want.Sequence, got)
		}
	}
}

type hotSwapSettings struct {
	prices, preferences []byte
}

func readHotSwapSettings(t *testing.T, db *sql.DB) hotSwapSettings {
	t.Helper()
	var raw hotSwapSettings
	var priceType, preferenceType string
	if err := db.QueryRow("SELECT typeof(prices_json),typeof(preferences_json),prices_json,preferences_json FROM store_state WHERE id=1").
		Scan(&priceType, &preferenceType, &raw.prices, &raw.preferences); err != nil ||
		priceType != "blob" || preferenceType != "blob" || len(raw.prices) == 0 || len(raw.preferences) == 0 {
		t.Fatalf("stock fixture did not persist both typed settings values: %v", err)
	}
	return raw
}

func assertHotSwapSettingsDecode(t *testing.T, raw hotSwapSettings, price modelPriceBook, prefs dashboardPreferences) {
	t.Helper()
	var gotPrice modelPriceBook
	var gotPrefs storedDashboardPreferences
	if err := json.Unmarshal(raw.prices, &gotPrice); err != nil || !reflect.DeepEqual(gotPrice, price) {
		t.Fatalf("persisted price semantics differ from the acknowledged save: %v", err)
	}
	if err := json.Unmarshal(raw.preferences, &gotPrefs); err != nil || gotPrefs.GroupingVersion != currentGroupingVersion ||
		!reflect.DeepEqual(gotPrefs.dashboardPreferences, prefs) {
		t.Fatalf("persisted preference semantics differ from the acknowledged save: %v", err)
	}
}

func assertStockHotSwapSeed(t *testing.T, path string, record storedUsageRecord, wantAggregate int64) {
	t.Helper()
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	key, _, err := minuteAggregateFor(record)
	if err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=?", record.Sequence) != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM minute_aggregates WHERE key=?", key) != wantAggregate {
		t.Fatalf("stock native fixture did not prove raw history and aggregate presence=%d before update", wantAggregate)
	}
}

// The real old host writes current traffic itself. Seed only the older,
// completed control inside its disposable existing SQLite fixture so no
// host clock, test timing, provider behavior, or load order is changed.
func seedStockHotSwapUsage(t *testing.T, path string, stamp time.Time, model string) storedUsageRecord {
	t.Helper()
	db, err := openExistingUsagePool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var expired storedUsageRecord
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		next := recoveryFixtureInt(t, tx, "SELECT next_sequence FROM store_state") + 1
		expired = recoveryFixtureRecord(int(next), stamp)
		expired.RouterModel = model
		recoveryFixturePut(t, tx, expired)
		recoveryFixtureOperation(t, tx, expired)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=?", next)
	})
	return expired
}

func hotSwapHasCurrentPolicy(t *testing.T, path string) bool {
	t.Helper()
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var present int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('store_state') WHERE name='retention_policy_version'").Scan(&present); err != nil {
		t.Fatal(err)
	}
	if present == 0 {
		return false
	} // The exact v0.7.1 schema has no policy marker.
	var policy int
	if err := db.QueryRow("SELECT retention_policy_version FROM store_state WHERE id=1").Scan(&policy); err != nil {
		t.Fatal(err)
	}
	return policy >= recoveryPolicyVersion
}
func waitForStockRouterVersion(t *testing.T, base, want string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		var snap struct {
			Plugins []struct {
				ID               string `json:"id"`
				Registered       bool   `json:"registered"`
				EffectiveEnabled bool   `json:"effective_enabled"`
				Metadata         struct {
					Version string `json:"version"`
				} `json:"metadata"`
			} `json:"plugins"`
		}
		if err := requestSmokeManagementJSON(base, "/v8/management/plugins", &snap); err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprint(snap.Plugins)
			for _, p := range snap.Plugins {
				if p.ID == pluginID && p.Registered && p.EffectiveEnabled && p.Metadata.Version == want {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no effective registered router with metadata.version=%q; last: %s", want, last)
}

func waitForHotSwapUsage(t *testing.T, phase, base, alias, physical string) storedUsageRecord {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		var page usageRequestPage
		if err := requestSmokeManagementJSON(base, modelRouterUsageBasePath+"/requests?router_model="+alias, &page); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		if page.Total == 1 && len(page.Items) == 1 {
			r := page.Items[0].storedUsageRecord
			if r.Sequence == 0 || r.RouterModel != alias || r.PhysicalModel != physical ||
				r.Attribution != attributionRouted || r.Failed || r.TotalTokens != 2 {
				t.Fatalf("%s: unexpected usage for %s: %+v", phase, alias, r)
			}
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: expected exactly one %s row: %+v", phase, alias, page)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
