//go:build integration

package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const cpaRouterConfigPath = "/v8/management/config/plugins/configs/model-router"

func TestQualifiedRoutingWithCLIProxyAPI(t *testing.T) {
	fixture := newRoutingFixture(t, qualifiedFixtureRoutes)
	var catalog struct {
		Models []catalogModel `json:"models"`
	}
	if err := requestSmokeManagementJSON(fixture.baseURL, modelRouterManagementPath+"/catalog", &catalog); err != nil {
		t.Fatal(err)
	}
	for _, item := range []catalogModel{
		{Provider: "codex", Model: "gpt-api/shared"},
		{Provider: "openai-compatible-east", Model: "shared"},
		{Provider: "openai-compatible-west", Model: "shared"},
	} {
		if len(slices.DeleteFunc(slices.Clone(catalog.Models), func(model catalogModel) bool { return model != item })) != 1 {
			t.Errorf("catalog should contain a single %+v; got %+v", item, catalog.Models)
		}
	}
	for _, path := range []string{"/catalog", "/activity", "/activity/detail?id=missing"} {
		response, err := http.Get(fixture.baseURL + modelRouterManagementPath + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s = %d", path, response.StatusCode)
		}
	}

	for _, scenario := range []struct {
		alias string
		want  []string
	}{
		{"pooled", []string{"east/shared"}},
		{"pooled", []string{"west/shared"}},
		{"named", []string{"west/shared"}},
		{"codex-named(low)", []string{"codex/shared"}},
		{"weighted", []string{"east/shared"}},
		{"weighted", []string{"east/shared"}},
		{"weighted", []string{"west/sibling"}},
		{"weighted", []string{"west/shared"}},
		{"diamond", []string{"east/broken", "west/broken"}},
		{"diamond", []string{"west/broken"}},
	} {
		before := len(fixture.calls())
		status, body := postSmokeChatResponse(t, fixture.baseURL, scenario.alias, false)
		if status != http.StatusOK || !strings.Contains(body, `"model":"`+scenario.alias+`"`) {
			t.Fatalf("%s status=%d body=%q", scenario.alias, status, body)
		}
		if got := fixture.calls()[before:]; !reflect.DeepEqual(got, scenario.want) {
			t.Fatalf("%s calls=%v want %v", scenario.alias, got, scenario.want)
		}
	}
	for i := 0; i < 4; i++ {
		if status, _ := postSmokeChatResponse(t, fixture.baseURL, "named", false); status != 200 {
			t.Fatalf("named connection status %d", status)
		}
	}
	if fixture.westCredentials() != 2 {
		t.Fatal("CPA did not schedule both credentials under the same named connection")
	}
	before := len(fixture.calls())
	status, _ := postSmokeChatResponse(t, fixture.baseURL, "automatic", false)
	if status != http.StatusOK || len(fixture.calls()[before:]) != 1 {
		t.Fatalf("CPA-managed routing status=%d, calls=%v", status, fixture.calls()[before:])
	}
	before = len(fixture.calls())
	status, body := postSmokeChatResponse(t, fixture.baseURL, "partial", true)
	if status != http.StatusOK || !strings.Contains(body, "first token") || len(fixture.calls()[before:]) != 1 {
		t.Fatalf("partial stream status=%d body=%q calls=%v", status, body, fixture.calls()[before:])
	}

	price := putSmokeManagementJSON[saveModelPricesRequest, modelPriceBook](t, fixture.baseURL, modelRouterUsageBasePath+"/prices", saveModelPricesRequest{
		Prices:       map[string]modelPrice{"held": {tokenRates: tokenRates{Input: 1, Output: 2}}},
		SyncSettings: defaultPriceSyncSettings(),
	})
	if price.Revision != 1 {
		t.Fatalf("fixture price book not saved: %v", price.Revision)
	}
	pending := make(chan error, 1)
	go func() {
		_, _, err := sendSmokeChat(fixture.baseURL, "held", false)
		pending <- err
	}()
	live := waitForActivity(t, fixture.baseURL, "live", "held")
	waitForHeldDispatch(t, fixture)
	detailPath := modelRouterManagementPath + "/activity/detail?id=" + url.QueryEscape(live.ID)
	detail := getSmokeManagementJSON[activityDetail](t, fixture.baseURL, detailPath)
	if detail.Outcome != "live" || len(detail.Events) == 0 || detail.Events[0].Event != "dispatch" {
		t.Fatalf("held dispatch missing from live detail: %#v", detail)
	}
	reload, err := http.NewRequest(http.MethodPatch, fixture.baseURL+cpaRouterConfigPath, strings.NewReader(`{"priority":999}`))
	if err != nil {
		t.Fatal(err)
	}
	reload.Header.Set("Authorization", "Bearer local-management-key")
	reload.Header.Set("Content-Type", "application/json")
	reloaded, err := (&http.Client{Timeout: 5 * time.Second}).Do(reload)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Body.Close()
	if reloaded.StatusCode != http.StatusOK {
		t.Fatalf("configuration reload returned HTTP %d", reloaded.StatusCode)
	}
	close(fixture.release)
	if err := <-pending; err != nil {
		t.Fatal(err)
	}
	if history := waitForActivity(t, fixture.baseURL, "history", "held"); history.ID != live.ID || history.Outcome != "success" {
		t.Fatalf("live operation did not become historical: %#v", history)
	}
	for deadline := time.Now().Add(8 * time.Second); ; {
		detail = getSmokeManagementJSON[activityDetail](t, fixture.baseURL, detailPath)
		if len(detail.Usage) == 1 && detail.Usage[0].TotalTokens == 2 &&
			detail.Usage[0].EstimatedUSD != nil && near(*detail.Usage[0].EstimatedUSD, .000003) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CPA usage/cost absent from the matching operation: %#v", detail)
		}
		time.Sleep(30 * time.Millisecond)
	}
	official := getSmokeManagementJSON[usageRequestPage](t, fixture.baseURL, modelRouterUsageBasePath+"/requests?router_model=held")
	if official.Total != 1 || official.Items[0].TotalTokens != detail.Usage[0].TotalTokens {
		t.Fatalf("linked usage changed official token totals: %#v", official)
	}
	streamRequest, err := http.NewRequest(http.MethodPost, fixture.baseURL+"/v1/chat/completions",
		strings.NewReader(`{"model":"stream-check","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"ROUTING_PRIVATE_PROMPT"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	streamRequest.Header.Set("Authorization", "Bearer local-test-key")
	streamRequest.Header.Set("Content-Type", "application/json")
	streamRequest.Header.Set("X-Private-Test", "ROUTING_PRIVATE_HEADER")
	streamResponse, err := (&http.Client{Timeout: 12 * time.Second}).Do(streamRequest)
	if err != nil {
		t.Fatal(err)
	}
	streamBody, err := io.ReadAll(streamResponse.Body)
	streamResponse.Body.Close()
	if err != nil || streamResponse.StatusCode != http.StatusOK || !strings.Contains(string(streamBody), "ROUTING_PRIVATE_RESPONSE") {
		t.Fatalf("stream trace fixture status=%d read=%v", streamResponse.StatusCode, err)
	}
	streamRow := waitForActivity(t, fixture.baseURL, "history", "stream-check")
	diamond := waitForActivity(t, fixture.baseURL, "history", "diamond")
	if diamond.Outcome != "success" {
		t.Fatal(diamond)
	}
	for deadline := time.Now().Add(8 * time.Second); ; {
		logs := fixture.collectedLogs(t)
		if strings.Contains(logs, "model_router.usage.record ") {
			if verifyQualifiedRouteLogs(t, logs, streamRow.ID) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("CPA logs could not correlate the fallback and stream usage to their route operations")
		}
		time.Sleep(30 * time.Millisecond)
	}
	fixture.process.Stop()
	config, err := os.ReadFile(fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	quiet := strings.ReplaceAll(string(config), "debug: true", "debug: false")
	quiet = strings.ReplaceAll(quiet, "logging-to-file: true", "logging-to-file: false")
	if quiet == string(config) {
		t.Fatal("could not switch CPA logs to default levels")
	}
	if err := os.WriteFile(fixture.config, []byte(quiet), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.process = startSmokeCPA(t, fixture.binary, fixture.config, fixture.baseURL)
	history := waitForActivity(t, fixture.baseURL, "history", "held")
	if history.ID != live.ID {
		t.Fatalf("historical operation missing after restart: %#v", history)
	}
	database, err := sql.Open("sqlite3", sqliteDSN(filepath.Join(filepath.Dir(fixture.config), "plugins", defaultDataFileName), "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec(`CREATE TRIGGER force_activity_write_error BEFORE INSERT ON route_activity
		BEGIN SELECT RAISE(ABORT, 'disposable fixture storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	before = len(fixture.calls())
	if status, _ := postSmokeChatResponse(t, fixture.baseURL, "named", false); status != http.StatusOK ||
		len(fixture.calls()[before:]) != 1 {
		t.Fatalf("activity failure changed the client result or replayed the model: status=%d calls=%v", status, fixture.calls()[before:])
	}
	quietLog := fixture.process.logs.String()
	if !strings.Contains(quietLog, "model_router.route.storage_degraded ") ||
		!strings.Contains(quietLog, "model_router.route.complete ") ||
		strings.Contains(quietLog, "model_router.route.group ") {
		t.Fatal("default log levels did not retain completion and degradation while filtering details")
	}
}

func TestNativeStreamDetachWithCLIProxyAPI(t *testing.T) {
	fixture := newRoutingFixture(t, qualifiedFixtureRoutes)
	if !waitForSmokeModel(t, fixture.baseURL, "detach-router", 10*time.Second) {
		t.Fatal("the unload fixture route was not registered before the client connected")
	}
	artifact := filepath.Join(filepath.Dir(fixture.config), "plugins", "model-router"+sharedLibraryExtension())
	library, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, fixture.baseURL+"/v1/chat/completions",
		strings.NewReader(`{"model":"detach-router","stream":true,"messages":[{"role":"user","content":"native unload fixture"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer local-test-key")
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 18 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, "first token") {
		t.Fatalf("unload fixture did not receive provider payload: %q, %v", line, err)
	}
	live := waitForActivity(t, fixture.baseURL, "live", "detach-router")
	t.Logf("CPA started routed stream %s", live.ID)
	unload, err := http.NewRequest(http.MethodDelete, fixture.baseURL+"/v8/management/plugins/model-router", nil)
	if err != nil {
		t.Fatal(err)
	}
	unload.Header.Set("Authorization", "Bearer local-management-key")
	unload.Header.Set("Content-Type", "application/json")
	result, err := (&http.Client{Timeout: 8 * time.Second}).Do(unload)
	if err != nil {
		t.Fatal(err)
	}
	result.Body.Close()
	if result.StatusCode != http.StatusOK {
		t.Fatalf("unload returned HTTP %d", result.StatusCode)
	}
	t.Log("CPA removed the native plugin through the management API")
	select {
	case <-fixture.cancelled:
		t.Log("The upstream HTTP request was canceled")
	case <-time.After(3 * time.Second):
		t.Fatal("unmodified CPA did not cancel the upstream model stream")
	}
	for deadline := time.Now().Add(3 * time.Second); !strings.Contains(fixture.collectedLogs(t), "model_router.shutdown.complete"); {
		if time.Now().After(deadline) {
			t.Fatal("shutdown completion evidence was not emitted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Log("The plugin reported shutdown completion")
	_, streamEnd := io.Copy(io.Discard, reader)
	if os.IsTimeout(streamEnd) {
		t.Log("The downstream stream remained open until the client deadline")
	} else {
		t.Logf("The downstream stream ended before the client deadline (%v)", streamEnd)
	}
	response.Body.Close()
	if err := os.WriteFile(artifact, library, 0o700); err != nil {
		t.Fatal(err)
	}
	enable, err := http.NewRequest(http.MethodPut, fixture.baseURL+cpaRouterConfigPath,
		strings.NewReader(`{"enabled":true,"routes":[{"alias":"named","targets":[{"provider":"openai-compatible-west","model":"shared"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	enable.Header.Set("Authorization", "Bearer local-management-key")
	enable.Header.Set("Content-Type", "application/json")
	reloaded, err := (&http.Client{Timeout: 5 * time.Second}).Do(enable)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Body.Close()
	if reloaded.StatusCode != http.StatusOK || !waitForSmokeModel(t, fixture.baseURL, "named", 8*time.Second) {
		t.Fatal("plugin did not reload on the same unmodified CPA process")
	}
	if status, _ := postSmokeChatResponse(t, fixture.baseURL, "named", false); status != 200 {
		t.Fatalf("reloaded plugin status=%d", status)
	}
	t.Log("The plugin served a request after reload in the same CPA process")
}

func TestRoutingDashboardBrowserWithCLIProxyAPI(t *testing.T) {
	if os.Getenv("MODEL_ROUTER_BROWSER_TEST") != "1" {
		t.Skip("set MODEL_ROUTER_BROWSER_TEST=1 after npm ci to run Chromium against the disposable CPA fixture")
	}
	fixture := newRoutingFixture(t, "")
	const managementKey = "local-management-key"
	command := exec.Command("npm", "run", "test:e2e")
	command.Env = append(os.Environ(),
		"DASHBOARD_URL="+fixture.baseURL+modelRouterDashboardPath,
		"DASHBOARD_MANAGEMENT_KEY="+managementKey, "DASHBOARD_E2E_ALLOW_MUTATIONS=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("browser suite: %v\n%s", err, output)
	} else {
		t.Logf("%s", output)
	}
	logs := fixture.collectedLogs(t)
	for _, check := range []struct{ level, status, method, path string }{
		{"warn", "401", "GET", cpaRouterConfigPath},
		{"info", "200", "GET", cpaRouterConfigPath},
		{"info", "200", "POST", modelRouterValidationPath},
		{"info", "200", "PUT", cpaRouterConfigPath},
		{"warn", "412", "PATCH", cpaRouterConfigPath},
		{"info", "200", "PATCH", cpaRouterConfigPath},
	} {
		found := false
		for line := range strings.SplitSeq(logs, "\n") {
			if !strings.Contains(line, check.path) || !strings.Contains(line, check.method) {
				continue
			}
			if strings.Contains(line, "Authorization") || strings.Contains(line, "legacy-router-example") ||
				strings.Contains(line, managementKey) {
				t.Fatal("dashboard access logs exposed private data")
			}
			if strings.Contains(line, "["+check.level) && strings.Contains(line, " "+check.status+" |") {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing CPA access log for %s %s %s %s", check.level, check.status, check.method, check.path)
		}
		t.Logf("CPA access log verified: %s %s %s %s", check.level, check.status, check.method, check.path)
	}
}

func waitForHeldDispatch(t *testing.T, f *routingFixture) {
	t.Helper()
	// The live row is visible before the separate dispatch event commits.
	for deadline := time.Now().Add(5 * time.Second); !slices.Contains(f.calls(), "west/held"); {
		if time.Now().After(deadline) {
			t.Fatal("held request never reached the loopback provider")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func waitForActivity(t *testing.T, baseURL, view, route string) activitySummary {
	t.Helper()
	path := modelRouterManagementPath + "/activity?view=" + view
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		var page activityPage
		if err := requestSmokeManagementJSON(baseURL, path, &page); err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Items {
			if row.Route == route {
				return row
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no %s activity for %s", view, route)
	return activitySummary{}
}

func verifyQualifiedRouteLogs(t *testing.T, logs, streamID string) bool {
	t.Helper()
	events := smokeModelRouterEvents(t, logs)
	policy := make(map[any]bool)
	first := make(map[any]bool)
	failed := make(map[any]bool)
	routed, streamed, linked := false, false, false
	for _, event := range events {
		id := event.fields["operation_id"]
		switch event.name {
		case "model_router.route.group":
			models, _ := event.fields["members"].([]any)
			if event.fields["strategy"] == "priority" && event.fields["cooldown_seconds"] == float64(60) &&
				len(models) == 3 && models[0] == "left" && models[1] == "right" {
				policy[id] = true
			}
		case "model_router.route.dispatch":
			if event.fields["attempt"] == float64(1) && event.fields["provider"] == "openai-compatible-east" {
				first[id] = true
			}
		case "model_router.route.result":
			path, _ := event.fields["path"].([]any)
			if event.fields["status_code"] == float64(429) && len(path) == 3 && event.fields["provider"] == "openai-compatible-east" {
				failed[id] = true
			}
		case "model_router.route.complete":
			if policy[id] && first[id] && failed[id] &&
				event.fields["outcome"] == "success" && event.fields["attempts"] == float64(2) {
				routed = true
			}
		case "model_router.stream.complete":
			streamed = streamed || id == streamID
		case "model_router.usage.record":
			linked = linked || (id == streamID && event.fields["attempt"] == float64(1))
		}
	}
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "model_router.") {
			continue
		}
		for _, private := range []string{"sk-fixture-west-auth", "local-test-key", "local-management-key", "ROUTING_PRIVATE_PROMPT", "ROUTING_PRIVATE_HEADER", "ROUTING_PRIVATE_RESPONSE"} {
			if strings.Contains(line, private) {
				t.Fatal("router log exposed a fixture secret or payload")
			}
		}
	}
	return routed && streamed && linked
}

const qualifiedFixtureRoutes = `
      routes:
        - alias: pooled
          targets: [{group: inner}]
        - alias: inner
          targets: [{family: openai-compatible, model: shared}]
        - alias: named
          targets: [{provider: openai-compatible-west, model: shared}]
        - alias: codex-named
          targets: [{provider: codex, model: gpt-api/shared}]
        - alias: automatic
          models: [shared]
        - alias: weighted
          strategy: round-robin
          targets: [{group: weighted-child, weight: 2}, {provider: openai-compatible-west, model: sibling}]
        - alias: weighted-child
          strategy: round-robin
          targets:
            - {model: shared, provider: openai-compatible-east, weight: 2}
            - {model: shared, provider: openai-compatible-west}
        - alias: diamond
          targets: [{group: left}, {group: right}, {provider: openai-compatible-west, model: broken}]
        - alias: left
          targets: [{group: shared-child}]
        - alias: right
          targets: [{group: shared-child}]
        - alias: shared-child
          targets: [{provider: openai-compatible-east, model: broken}]
        - alias: partial
          targets: [{provider: openai-compatible-east, model: partial}, {provider: openai-compatible-west, model: partial}]
        - alias: detach-router
          targets: [{provider: openai-compatible-east, model: detach}]
        - alias: held
          targets: [{provider: openai-compatible-west, model: held}]
        - alias: stream-check
          targets: [{provider: openai-compatible-west, model: stream-check}]
`

type routingFixture struct {
	baseURL, binary, config string
	process                 *smokeCPAProcess
	calls                   func() []string
	catalogFailoverBodies   func() []json.RawMessage
	westCredentials         func() int
	release, cancelled      chan struct{}
}

func newRoutingFixture(t *testing.T, routes string) *routingFixture {
	t.Helper()
	return newRoutingFixtureFrom(t, ".", "", routes)
}
func newRoutingFixtureFrom(t *testing.T, routerSource, releaseVersion, routes string) *routingFixture {
	t.Helper()
	return launchRoutingFixture(t, routerSource, releaseVersion, routes, nil)
}

func launchRoutingFixture(t *testing.T, routerSource, releaseVersion, routes string, published []byte) *routingFixture {
	t.Helper()
	return launchRoutingFixtureWithDir(t, routerSource, releaseVersion, routes, published, false)
}

func launchRoutingFixtureWithDir(t *testing.T, routerSource, releaseVersion, routes string, published []byte, relative bool) *routingFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("native fixtures use Unix")
	}
	source := os.Getenv("CPA_SOURCE")
	if source == "" {
		source = filepath.Join("..", "CLIProxyAPI")
	}
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "plugins")
	if err := os.Mkdir(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// CPA falls back to auth-dir/logs when the working-directory log directory is absent.
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(pluginDir, "model-router"+sharedLibraryExtension())
	binary := filepath.Join(dir, "cli-proxy-api")
	args := []string{"build", "-buildmode=c-shared"}
	if releaseVersion != "" {
		args = append(args, "-trimpath", "-ldflags", "-s -w -X main.pluginVersion="+releaseVersion)
	}
	if published != nil {
		recoveryFixtureWriteNew(t, artifact, published)
	} else {
		runSmokeCommand(t, routerSource, "go", append(args, "-o", artifact, ".")...)
	}
	runSmokeCommand(t, source, "go", "build", "-o", binary, "./cmd/server")
	var lock sync.Mutex
	var calls []string
	var failoverBodies []json.RawMessage
	westKeys := make(map[string]bool)
	release, cancelled := make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil || json.Unmarshal(raw, &body) != nil {
			http.Error(w, "invalid fixture JSON", http.StatusBadRequest)
			return
		}
		connection := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
		lock.Lock()
		calls = append(calls, connection+"/"+body.Model)
		if len(body.Messages) > 0 && body.Messages[0].Content == "catalog failover fixture" {
			failoverBodies = append(failoverBodies, raw)
		}
		if connection == "west" && body.Model == "shared" {
			westKeys[r.Header.Get("Authorization")] = true
		}
		lock.Unlock()
		if len(body.Messages) > 0 && body.Messages[0].Content == "dashboard fixture hold" && connection == "east" {
			select {
			case <-time.After(4 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		if body.Model == "held" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if connection == "east" && (body.Model == "broken" || body.Model == "free" || (len(body.Messages) > 0 && body.Messages[0].Content == "dashboard fixture fail east")) {
			http.Error(w, `{"error":{"code":"rate_limit","message":"fixture limit"}}`, http.StatusTooManyRequests)
			return
		}
		if connection == "codex" {
			usage := `{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
			switch body.Model {
			case "cache-codex-positive":
				// OpenAI Codex responses.rs: parses_cache_write_token_usage.
				usage = `{"input_tokens":100,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":60},"output_tokens":10,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":110}`
			case "cache-codex-zero":
				// openai/codex#57545 supplies the input counters.
				usage = `{"input_tokens":14549,"input_tokens_details":{"cached_tokens":6912,"cache_write_tokens":0},"output_tokens":10,"total_tokens":14559}`
			case "cache-codex-absent":
				usage = `{"input_tokens":42,"input_tokens_details":{"cached_tokens":12},"output_tokens":5,"total_tokens":47}`
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"fixture\",\"object\":\"response\",\"status\":\"completed\",\"model\":%q,\"output\":[],\"usage\":%s}}\n\n", body.Model, usage)
			return
		}
		usage := `{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}`
		switch body.Model {
		case "cache-litellm":
			// LiteLLM v1.112.1's Anthropic Chat cache-hit fixture.
			usage = `{"prompt_tokens":880,"completion_tokens":444,"total_tokens":1324,"prompt_tokens_details":{"cached_tokens":876,"cache_write_tokens":0,"cache_creation_tokens":0},"cache_read_input_tokens":876,"cache_creation_input_tokens":0}`
		case "cache-litellm-nested":
			usage = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":40,"cache_creation_tokens":20}}`
		case "cache-litellm-flat":
			usage = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"cache_read_input_tokens":40,"cache_creation_input_tokens":20}`
		case "cache-litellm-stream", "dashboard-e2e-model-a", "dashboard-e2e-model-b":
			usage = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":40,"cache_write_tokens":20,"cache_creation_tokens":20},"cache_read_input_tokens":40,"cache_creation_input_tokens":20}`
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			if body.Model == "partial" {
				w.Header().Set("Content-Length", "95000")
			}
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first token ROUTING_PRIVATE_RESPONSE\"}}]}\n\n", body.Model)
			w.(http.Flusher).Flush()
			if body.Model == "detach" {
				<-r.Context().Done()
				close(cancelled)
			} else if body.Model == "sibling" {
				_, _ = fmt.Fprintf(w, `data: {"id":"fixture","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"fixture","object":"chat.completion.chunk","model":%q,"choices":[],"usage":%s}

data: [DONE]

`, body.Model, body.Model, usage)
			} else if body.Model == "stream-check" || strings.HasPrefix(body.Model, "cache-litellm") {
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", body.Model, usage)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"fixture","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"fixture"},"finish_reason":"stop"}],"usage":%s}`, body.Model, usage)
	}))
	t.Cleanup(provider.Close)
	port := reserveLocalPort(t)
	config := filepath.Join(dir, "config.yaml")
	if relative {
		pluginDir = "plugins" // CPA runs with the fixture directory as its working directory.
	}
	raw := fmt.Sprintf(`config-version: 8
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
    debug: true
    logging-to-file: true
    request-log: false
    logs-max-total-size-mb: 100
  usage:
    usage-statistics-enabled: true
management:
  allow-remote: false
  secret-key: "local-management-key"
  disable-control-panel: true
plugins:
  enabled: true
  dir: %q
  configs:
    model-router:
      enabled: true%s
codex-api-key:
  - api-key: "sk-fixture-codex-auth"
    prefix: gpt-api
    base-url: %q
    models: [{name: shared, thinking: {levels: [low, medium, high]}}, {name: cache-codex-positive}, {name: cache-codex-zero}, {name: cache-codex-absent}]
openai-compatibility:
  - name: east
    prefix: east
    base-url: %q
    api-key-entries: [{api-key: "sk-fixture-east-auth"}]
    models: [{name: shared, thinking: {levels: [low, medium, high]}}, {name: broken}, {name: free}, {name: partial}, {name: detach}, {name: dashboard-e2e-model-a}]
  - name: west
    prefix: west
    base-url: %q
    api-key-entries: [{api-key: "sk-fixture-west-auth"}, {api-key: "sk-fixture-west-auth-alt"}]
    models: [{name: shared, thinking: {levels: [low, medium, high]}}, {name: broken}, {name: luna}, {name: partial}, {name: held}, {name: stream-check}, {name: sibling}, {name: dashboard-e2e-model-b, max-context-length: 128000}, {name: cache-litellm}, {name: cache-litellm-stream}, {name: cache-litellm-flat}, {name: cache-litellm-nested}]
`, port, filepath.Join(dir, "auth"), pluginDir, routes, provider.URL+"/codex", provider.URL+"/east/v1", provider.URL+"/west/v1")
	if err := os.WriteFile(config, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	return &routingFixture{baseURL: baseURL, binary: binary, config: config,
		process: startSmokeCPA(t, binary, config, baseURL), release: release, cancelled: cancelled,
		catalogFailoverBodies: func() []json.RawMessage {
			lock.Lock()
			defer lock.Unlock()
			return slices.Clone(failoverBodies)
		},
		westCredentials: func() int {
			lock.Lock()
			defer lock.Unlock()
			return len(westKeys)
		},
		calls: func() []string {
			lock.Lock()
			defer lock.Unlock()
			return slices.Clone(calls)
		},
	}
}

func (fixture *routingFixture) collectedLogs(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(fixture.config), "logs", "main.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data) + "\n" + fixture.process.logs.String()
}

func TestCacheUsageThroughCLIProxyAPI(t *testing.T) {
	fixture := newRoutingFixture(t, "")
	type scenario struct {
		model, physical    string
		stream             bool
		total, read, write uint64
	}
	tests := []scenario{
		{"west/cache-litellm", "cache-litellm", false, 1324, 876, 0},
		{"west/cache-litellm-stream", "cache-litellm-stream", true, 110, 40, 20},
		{"west/cache-litellm-nested", "cache-litellm-nested", false, 110, 40, 20},
		{"west/cache-litellm-nested", "cache-litellm-nested", true, 110, 40, 20},
		{"west/cache-litellm-flat", "cache-litellm-flat", false, 110, 0, 0},
		{"west/cache-litellm-flat", "cache-litellm-flat", true, 110, 0, 0},
		{"gpt-api/cache-codex-positive", "cache-codex-positive", false, 110, 40, 60},
		{"gpt-api/cache-codex-positive", "cache-codex-positive", true, 110, 40, 60},
		{"gpt-api/cache-codex-zero", "cache-codex-zero", false, 14559, 6912, 0},
		{"gpt-api/cache-codex-absent", "cache-codex-absent", false, 47, 12, 0},
	}
	type usageCase struct {
		model  string
		stream bool
	}
	remaining := make(map[usageCase]int)
	var wantRead, wantWrite uint64
	for _, tc := range tests {
		status, response := postSmokeChatResponse(t, fixture.baseURL, tc.model, tc.stream)
		if status != http.StatusOK {
			t.Fatalf("%s returned %d: %s", tc.model, status, response)
		}
		if tc.physical == "cache-litellm-flat" && !strings.Contains(response, `"cache_write_tokens"`) &&
			!strings.Contains(response, `"cache_creation_input_tokens":20`) {
			t.Fatalf("fixture's flat cache write never reached CPA: %s", response)
		}
		remaining[usageCase{tc.physical, tc.stream}]++
		wantRead += tc.read
		wantWrite += tc.write
	}
	var page usageRequestPage
	for deadline := time.Now().Add(10 * time.Second); ; {
		page = getSmokeManagementJSON[usageRequestPage](t, fixture.baseURL, modelRouterUsageBasePath+"/requests")
		if page.Total == len(tests) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage never arrived: %+v", page)
		}
		time.Sleep(30 * time.Millisecond)
	}
	configured := make(map[string]modelPrice)
	long := 6.0
	for _, row := range page.Items {
		configured[row.ProviderModel] = modelPrice{tokenRates: tokenRates{Input: 3, Output: 15, CacheRead: 0.5, CacheCreation: 3.75, CacheCreation1h: &long}}
	}
	putSmokeManagementJSON[saveModelPricesRequest, modelPriceBook](t, fixture.baseURL, modelRouterUsageBasePath+"/prices", saveModelPricesRequest{Prices: configured})
	pricedPage := getSmokeManagementJSON[usageRequestPage](t, fixture.baseURL, modelRouterUsageBasePath+"/requests")
	for _, row := range pricedPage.Items {
		want := slices.IndexFunc(tests, func(tc scenario) bool { return tc.physical == row.PhysicalModel })
		if want == -1 {
			t.Fatalf("unexpected physical model: %+v", row)
		}
		tc := tests[want]
		if row.Failed || row.TotalTokens != tc.total || row.CacheReadTokens != tc.read || row.EffectiveCacheReadTokens != tc.read ||
			row.CacheCreationTokens != tc.write || !row.EstimatedCost.Priced ||
			row.EstimatedCost.CacheReadUSD != float64(tc.read)*0.5/1e6 || row.EstimatedCost.CacheCreationUSD != float64(tc.write)*3.75/1e6 {
			t.Fatalf("unexpected cache record for %s: %+v cost=%+v", tc.physical, row.storedUsageRecord, row.EstimatedCost)
		}
	}

	overview := getSmokeManagementJSON[usageOverview](t, fixture.baseURL, modelRouterUsageBasePath+"/overview")
	if overview.Summary.EffectiveCacheReadTokens != wantRead || overview.Summary.CacheCreationTokens != wantWrite {
		t.Fatalf("overview counters: %+v", overview.Summary)
	}
	groups := getSmokeManagementJSON[usageGroupPage](t, fixture.baseURL, modelRouterUsageBasePath+"/groups?dimension=provider_model")
	var groupRead, groupWrite uint64
	for _, item := range groups.Items {
		groupRead += item.EffectiveCacheReadTokens
		groupWrite += item.CacheCreationTokens
	}
	if groupRead != wantRead || groupWrite != wantWrite {
		t.Fatalf("group read=%d write=%d, want %d/%d", groupRead, groupWrite, wantRead, wantWrite)
	}
	for _, point := range overview.Series {
		if point.CacheCreationIncludedTokens != point.CacheCreationTokens || point.CacheReadIncludedTokens != point.EffectiveCacheReadTokens {
			t.Fatalf("included cache counts from native requests: %+v", point)
		}
	}

	logs := fixture.collectedLogs(t)
	events := smokeModelRouterEvents(t, logs)
	var accountingOperation string
	for _, event := range events {
		switch event.name {
		case "model_router.usage.record":
			physical, _ := event.fields["physical_model"].(string)
			stream, _ := event.fields["stream"].(bool)
			remaining[usageCase{physical, stream}]--
			raw, ok := event.fields["callback_tokens"].(map[string]any)
			recorded, recordedOK := event.fields["recorded_tokens"].(map[string]any)
			if !ok || !recordedOK || raw["read"] != recorded["read"] || raw["write"] != recorded["write"] ||
				event.fields["host_request_id"] == "" || event.fields["outcome"] != "recorded" {
				t.Fatalf("incomplete cache callback evidence: %v", event.fields)
			}
		case "model_router.accounting.decisions":
			data, _ := event.fields["decision_json"].(string)
			var report struct {
				Groups []struct {
					accountingDiagnosticKey
					accountingDiagnosticTotals
				} `json:"groups"`
			}
			if err := json.Unmarshal([]byte(data), &report); err != nil {
				t.Fatalf("decode accounting decisions: %v", err)
			}
			for _, entry := range report.Groups {
				if entry.PhysicalModel == "cache-codex-positive" && entry.CacheCreation == 120 &&
					entry.OtherWrites == 120 && entry.IncludedWrite == 120 && entry.WriteRates.Generic == 3.75 &&
					entry.WriteRates.Long == 6 && entry.CacheCreationUSD == 120*3.75/1e6 &&
					entry.WriteDecision == "lifetime_unreported" {
					accountingOperation, _ = event.fields["operation_id"].(string)
				}
			}
		}
	}
	for id, count := range remaining {
		if count != 0 {
			t.Fatalf("callback evidence for %+v off by %d", id, count)
		}
	}
	if accountingOperation == "" || !slices.ContainsFunc(events, func(event smokeRouterEvent) bool {
		return event.name == "model_router.query.complete" && event.fields["operation_id"] == accountingOperation &&
			event.fields["outcome"] == "complete"
	}) {
		t.Fatal("logs did not reconstruct the Codex generic write estimate")
	}
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "model_router.") {
			continue
		}
		for _, secret := range []string{"ROUTING_PRIVATE_RESPONSE", "sk-fixture-west-auth", "sk-fixture-codex-auth", "local-test-key", "local-management-key"} {
			if strings.Contains(line, secret) {
				t.Fatal("usage diagnostic exposed a fixture credential or payload")
			}
		}
		if strings.Contains(line, "model_router.usage.record") || strings.Contains(line, "model_router.accounting.decisions") ||
			strings.Contains(line, "model_router.query.complete") {
			t.Log(line)
		}
	}
}
