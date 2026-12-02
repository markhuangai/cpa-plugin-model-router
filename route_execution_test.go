package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRegisteredModelCatalog(t *testing.T) {
	inventory := pluginapi.HostAuthModelsResponse{Credentials: []pluginapi.HostAuthModels{
		{Provider: "openai-compatible-east", Models: []string{"vendor/model", "shared"}},
		{Provider: "openai-compatible-east", Models: []string{"shared", " "}},
		{Provider: "openai-compatible-west", Models: []string{"shared"}},
		{Provider: "codex", Models: []string{"shared", "gpt-api/shared"}},
		{Provider: pluginID, Models: []string{"group"}},
	}}
	models := registeredModels(inventory)
	want := []catalogModel{
		{Provider: "codex", Model: "gpt-api/shared"},
		{Provider: "codex", Model: "shared"},
		{Provider: "openai-compatible-east", Model: "shared"},
		{Provider: "openai-compatible-west", Model: "shared"},
		{Provider: "openai-compatible-east", Model: "vendor/model"},
	}
	if !slices.Equal(models, want) {
		t.Fatalf("catalog = %v, want %v", models, want)
	}
	providers := compatibleProviders(models, "shared(high)")
	if !slices.Equal(providers, []string{"openai-compatible-east", "openai-compatible-west"}) {
		t.Fatalf("family providers = %v", providers)
	}
}

func TestRouteTargetDiagnosticsRetainNamesAndProtectSecrets(t *testing.T) {
	for _, identifier := range []string{"openai-compatible/gpt-api/gpt-6-luna", "openai-compatible-production-east",
		"openai-compatible/east/dashboard-e2e-model-a", "claude-sonnet-4-5-20250929-thinking"} {
		if got := diagnosticModelName(identifier, "fixture-key"); got != identifier {
			t.Errorf("legitimate identifier %q was lost: %q", identifier, got)
		}
	}
	for _, secret := range []string{"model/fixture-key", "model/sk-fixture-secret", "https://host/model?secret=a",
		"vendor/eyJhbGciOiJIUzI1NiJ9.fixture.signature", "vendor/0123456789abcdef0123456789abcdef"} {
		if got := diagnosticModelName(secret, "fixture-key"); !strings.HasPrefix(got, "[omitted:") {
			t.Error("credential-shaped identifier was retained")
		}
	}
}

func TestComposableRouteExecution(t *testing.T) {
	raw := `routes:
- alias: root
  strategy: round-robin
  targets: [{group: child, weight: 2}, {model: backup, provider: codex}]
- alias: child
  cooldown_seconds: 20
  targets: [{family: openai-compatible, model: vendor/model}, {model: other, family: openai-compatible}]
`
	p := testRouterPluginFromConfig(t, raw)
	now := time.Now()
	p.runtime = newRouteRuntime(func() time.Time { return now })
	stats := 0
	p.catalog = func() ([]catalogModel, error) {
		stats++
		return []catalogModel{
			{Provider: "openai-compatible-west", Model: "vendor/model"},
			{Provider: "codex", Model: "vendor/model"},
			{Provider: "openai-compatible-east", Model: "vendor/model"},
			{Provider: "openai-compatible-east", Model: "other"},
		}, nil
	}
	host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if request.CallerScope != "scope" || request.AuthID != "" {
			t.Fatalf("host execution lost CPA scope or pinned a credential: scope=%q auth=%q", request.CallerScope, request.AuthID)
		}
		if request.Model == "vendor/model(high)" && request.ForcedProvider == "openai-compatible-east" {
			return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusTooManyRequests}, nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{"model":"physical"}`)}, nil
	}}
	request := pluginapi.ExecutorRequest{Model: "root", Metadata: map[string]any{
		pluginapi.CallerScopeMetadataKey: "scope",
		"requested_model":                "root(high)",
	}}
	for i := 0; i < 3; i++ {
		resp, err := p.executeWithHost(request, host)
		if err != nil || !strings.Contains(string(resp.Payload), "root(high)") {
			t.Fatalf("request %d returned %s, %v", i, resp.Payload, err)
		}
		if i == 0 {
			p.runtime = p.runtime.Clone(p.config.Routes)
		}
	}
	want := []string{"openai-compatible-east", "openai-compatible-west", "openai-compatible-west", "codex"}
	var providers []string
	for _, call := range host.executeCalls {
		providers = append(providers, call.ForcedProvider)
	}
	if !slices.Equal(providers, want) || stats != 2 || host.executeCalls[3].Model != "backup(high)" {
		t.Fatalf("providers=%v inventory reads=%d calls=%v", providers, stats, host.executeCalls)
	}
}

func TestComposableRouteMissingAndCooling(t *testing.T) {
	for _, test := range []struct {
		name, settings, code string
		loadErr              error
		wantCalls            int
	}{
		{name: "empty family fails over", wantCalls: 1},
		{name: "one snapshot for both empty families", loadErr: errors.New("fixture inventory unavailable"), wantCalls: 1},
		{name: "503 excluded", settings: "fallback: {no_fallback_on_status: [503]}\n", code: "family_empty"},
		{name: "catalog unavailable", settings: "fallback: {no_fallback_on_status: [503]}\n", code: "catalog_unavailable", loadErr: errors.New("fixture inventory unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := testRouterPluginFromConfig(t, test.settings+`routes:
- alias: root
  targets: [{group: child}, {model: backup}]
- alias: child
  targets: [{model: one, family: openai-compatible}, {model: two, family: openai-compatible}]
`)
			fetches := 0
			p.catalog = func() ([]catalogModel, error) {
				fetches++
				return nil, test.loadErr
			}
			host := &fakeModelHost{execute: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
				return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK}, nil
			}}
			_, err := p.executeWithHost(pluginapi.ExecutorRequest{Model: "root"}, host)
			if len(host.executeCalls) != test.wantCalls || fetches != 1 ||
				(test.code == "" && err != nil) || (test.code != "" && (statusFromError(err) != 503 || codeFromError(err, "") != test.code)) {
				t.Fatalf("calls=%d fetches=%d error=%v", len(host.executeCalls), fetches, err)
			}
		})
	}
	p := testRouterPluginFromConfig(t, `routes:
- alias: parent
  targets: [{group: child}, {model: spare}]
  cooldown_seconds: 13
- alias: child
  targets: [{family: openai-compatible, model: shared}]
  cooldown_seconds: 5
`)
	started := time.Now()
	p.runtime = newRouteRuntime(func() time.Time { return started })
	p.catalog = func() ([]catalogModel, error) {
		return []catalogModel{{Provider: "openai-compatible-east", Model: "shared"}}, nil
	}
	host := &fakeModelHost{execute: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 429}, nil
	}}
	_, err := p.executeWithHost(pluginapi.ExecutorRequest{Model: "parent"}, host)
	if statusFromError(err) != 503 {
		t.Fatalf("fresh failures result: %v", err)
	}
	_, err = p.executeWithHost(pluginapi.ExecutorRequest{Model: "parent"}, host)
	if statusFromError(err) != 429 || !strings.Contains(err.Error(), "retry after 5 seconds") || len(host.executeCalls) != 2 {
		t.Fatalf("cooldown result: %v, calls=%v", err, host.executeCalls)
	}
}

func TestActivityManagementRoutes(t *testing.T) {
	store, err := openUsageStore(filepath.Join(t.TempDir(), "usage.db"), 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	p := &modelRouterPlugin{store: store, catalog: func() ([]catalogModel, error) { return []catalogModel{{Model: "vendor/model", Provider: "codex"}}, nil }}
	now := time.Now()
	running, err := store.beginActivity("currently-live", "root", true, now)
	if err != nil {
		t.Fatal(err)
	}
	defer running.finish("success", now)
	complete, err := store.beginActivity("completed", "root", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := complete.finish("success", now); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path     string
		query    url.Values
		status   int
		contains []string
	}{
		{"/catalog", nil, 200, []string{`"model":"vendor/model"`, `"provider":"codex"`}},
		{"/activity", url.Values{"view": {"live"}, "limit": {"1"}}, 200, []string{`"id":"currently-live"`, `"total":1`}},
		{"/activity", url.Values{"view": {"history"}, "offset": {"1"}}, 200, []string{`"items":[]`, `"total":1`}},
		{"/activity", url.Values{"view": {"bad"}}, 400, nil},
		{"/activity/detail", nil, 400, nil},
		{"/activity/detail", url.Values{"id": {"missing"}}, 404, nil},
		{"/activity/detail", url.Values{"id": {"completed"}}, 200, []string{`"id":"completed"`, `"outcome":"success"`}},
	} {
		resp := handleModelRouterManagement(p, pluginapi.ManagementRequest{Path: modelRouterManagementPath + test.path, Method: http.MethodGet, Query: test.query})
		if resp.StatusCode != test.status || !json.Valid(resp.Body) {
			t.Fatalf("%s status = %d, body=%s", test.path, resp.StatusCode, resp.Body)
		}
		var found []string
		for _, fragment := range test.contains {
			if strings.Contains(string(resp.Body), fragment) {
				found = append(found, fragment)
			}
		}
		if !reflect.DeepEqual(found, test.contains) {
			t.Errorf("%s missing expected fields, got %s", test.path, resp.Body)
		}
	}
}
