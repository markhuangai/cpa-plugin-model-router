//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const codexCatalogTestVersion = "0.156.0"

// The catalog fields under test follow ModelsResponse, ModelInfo and
// ReasoningEffortPreset from openai/codex at rust-v0.156.0, not OpenAI's data[].id list.
// https://github.com/openai/codex/blob/rust-v0.156.0/codex-rs/protocol/src/openai_models.rs
type codexCatalogEntry struct {
	Slug                     string `json:"slug"`
	ContextWindow            *int64 `json:"context_window"`
	MaxContextWindow         *int64 `json:"max_context_window"`
	DefaultReasoningLevel    string `json:"default_reasoning_level"`
	SupportedReasoningLevels []struct {
		Effort      string `json:"effort"`
		Description string `json:"description"`
	} `json:"supported_reasoning_levels"`
}

func TestNativeCodexCatalogOverrides(t *testing.T) {
	const alias = "qa-claude-route"
	fixture := newRoutingFixture(t, `
      routes:
        - alias: qa-claude-route
          context_window: 1000000
          supported_reasoning_levels: [medium, high]
          targets: [{provider: openai-compatible-east, model: broken}, {provider: openai-compatible-west, model: shared}]
`)
	// HTTP readiness can precede native model registration. Establish that
	// the alias is discoverable before testing the Codex representation.
	if !waitForSmokeModel(t, fixture.baseURL, alias, 10*time.Second) {
		t.Fatalf("ordinary /v1/models did not list %q within 10s of HTTP readiness", alias)
	}
	t.Logf("ordinary /v1/models lists %s", alias)
	models := requestCodexCatalog(t, fixture.baseURL)
	entry := models[alias]
	if entry.Slug != alias {
		t.Fatalf("ordinary /v1/models lists %q, but the Codex catalog omits it", alias)
	}
	assertCodexCatalogOverride(t, entry, 1_000_000, "medium", "high")
}

func TestCatalogMetadataDoesNotChangeNativeFailover(t *testing.T) {
	const alias = "claude-qa-route"
	const routes = `
      routes:
        - alias: ` + alias + `
          targets: [{provider: openai-compatible-east, model: broken}, {provider: openai-compatible-west, model: dashboard-e2e-model-b}]
`
	const body = `{"model":"` + alias + `","messages":[{"role":"user","content":"catalog failover fixture"}],"temperature":0.21,"max_tokens":42,"reasoning_effort":"low"}`
	var baseline []map[string]any
	for _, stage := range []struct{ name, fields string }{
		{"baseline", ""},
		{"with_overrides", "          context_window: 1000000\n          supported_reasoning_levels: [medium, high]\n"},
	} {
		t.Run(stage.name, func(t *testing.T) {
			// A fresh CPA and plugin instance prevents cooldown at either layer from
			// skipping the first target and invalidating the before/after comparison.
			fixture := newRoutingFixture(t, routes+stage.fields)
			if !waitForSmokeModel(t, fixture.baseURL, alias, 10*time.Second) {
				t.Fatal("router alias did not register")
			}
			checkGatewayAliasDiscovery(t, fixture.baseURL, alias)
			request, err := http.NewRequest(http.MethodPost, fixture.baseURL+"/v1/chat/completions", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer local-test-key")
			response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var result struct{ Model string }
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil || response.StatusCode != http.StatusOK || result.Model != alias {
				t.Fatalf("routed response status=%d model=%q error=%v", response.StatusCode, result.Model, err)
			}
			want := []string{"east/broken", "west/dashboard-e2e-model-b"}
			if got := fixture.calls(); !slices.Equal(got, want) {
				t.Fatalf("upstream order = %v, want %v", got, want)
			}
			forwarded := fixture.catalogFailoverBodies()
			if len(forwarded) != len(want) {
				t.Fatalf("captured %d upstream payloads, want %d", len(forwarded), len(want))
			}
			parsed := make([]map[string]any, len(forwarded))
			for i, raw := range forwarded {
				if err := json.Unmarshal(raw, &parsed[i]); err != nil {
					t.Fatal(err)
				}
				if parsed[i]["temperature"] != 0.21 || parsed[i]["max_tokens"] != float64(42) {
					t.Fatalf("upstream %s did not receive the request settings", want[i])
				}
			}
			if stage.fields == "" {
				baseline = parsed
			} else if !reflect.DeepEqual(parsed, baseline) {
				t.Fatal("advertised metadata changed the forwarded request payload")
			}
		})
	}
}

func checkGatewayAliasDiscovery(t *testing.T, baseURL, alias string) {
	t.Helper()
	for _, client := range []struct {
		name, path, agent string
		anthropic         bool
	}{
		{"Claude Code 2.1.269", "/v1/models?limit=1000", "claude-cli/2.1.269", true},
		{"agy 1.2.15 OpenAI gateway", "/v1/models", "antigravity/1.2.15 (aidev_client; auth_method=gateway)", false},
	} {
		t.Run(client.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, baseURL+client.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer local-test-key")
			request.Header.Set("User-Agent", client.agent)
			if client.anthropic {
				request.Header.Set("x-api-key", "local-test-key")
				request.Header.Set("anthropic-version", "2023-06-01")
			}
			httpClient := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			response, err := httpClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var catalog struct {
				Object  string  `json:"object"`
				HasMore *bool   `json:"has_more"`
				FirstID *string `json:"first_id"`
				LastID  *string `json:"last_id"`
				Data    []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.NewDecoder(response.Body).Decode(&catalog); err != nil || response.StatusCode != http.StatusOK {
				t.Fatalf("catalog status = %d, decode error = %v", response.StatusCode, err)
			}
			if client.anthropic && (catalog.HasMore == nil || catalog.FirstID == nil || catalog.LastID == nil || catalog.Object == "list") {
				t.Fatal("Claude discovery requires the Anthropic pagination envelope, not an OpenAI list")
			}
			if !client.anthropic && catalog.Object != "list" {
				t.Fatalf("OpenAI discovery object=%q, want list", catalog.Object)
			}
			if !slices.ContainsFunc(catalog.Data, func(model struct {
				ID string `json:"id"`
			}) bool {
				return model.ID == alias
			}) {
				t.Fatalf("%s omitted alias %q from data[].id", client.path, alias)
			}
		})
	}
}

func TestCodexFullResponseWithPinnedDecoder(t *testing.T) {
	decoder := os.Getenv("MODEL_ROUTER_CODEX_DECODER")
	if decoder == "" {
		t.Skip("set MODEL_ROUTER_CODEX_DECODER to the pinned 0.156.0 codex-protocol example; see README")
	}
	if !filepath.IsAbs(decoder) {
		t.Fatal("the pinned decoder must be an absolute path")
	}
	fixture := newRoutingFixture(t, `
      routes:
        - alias: claude-qa-route
          targets: [{provider: openai-compatible-west, model: dashboard-e2e-model-b}]
`)
	if !waitForSmokeModel(t, fixture.baseURL, "claude-qa-route", 10*time.Second) {
		t.Fatal("alias did not register")
	}
	initial := catalogRawEntries(t, requestCodexCatalogBody(t, fixture.baseURL, codexCatalogTestVersion))["claude-qa-route"]
	var baseline any
	if err := json.Unmarshal(initial, &baseline); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []struct {
		name    string
		window  int64
		efforts []string
	}{
		{"baseline", 0, nil}, {"1M", 1000000, []string{"medium", "high"}},
		{"321k", 321000, []string{"low", "medium"}}, {"persistent", 321000, []string{"persistent"}}, {"cleared", 0, nil},
	} {
		t.Run(stage.name, func(t *testing.T) {
			updateCatalogFixtureRoute(t, fixture.baseURL, stage.window, stage.efforts)
			var raw []byte
			for deadline := time.Now().Add(10 * time.Second); ; {
				raw = requestCodexCatalogBody(t, fixture.baseURL, codexCatalogTestVersion)
				var envelope struct {
					Models []codexCatalogEntry `json:"models"`
				}
				if err := json.Unmarshal(raw, &envelope); err != nil {
					t.Fatal(err)
				}
				ready := false
				for _, model := range envelope.Models {
					if model.Slug != "claude-qa-route" {
						continue
					}
					var efforts []string
					for _, level := range model.SupportedReasoningLevels {
						efforts = append(efforts, level.Effort)
					}
					if stage.window == 0 {
						var current any
						_ = json.Unmarshal(catalogRawEntries(t, raw)["claude-qa-route"], &current)
						ready = reflect.DeepEqual(current, baseline)
					} else {
						ready = model.ContextWindow != nil && *model.ContextWindow == stage.window && slices.Equal(efforts, stage.efforts)
					}
				}
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("saved catalog not ready")
				}
				time.Sleep(50 * time.Millisecond)
			}
			command := exec.CommandContext(t.Context(), decoder)
			command.Stdin = bytes.NewReader(raw)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("full Codex decoder failed: %v\n%s", err, output)
			} else {
				t.Log(strings.TrimSpace(string(output)))
			}
		})
	}
}

func updateCatalogFixtureRoute(t *testing.T, baseURL string, window int64, efforts []string) {
	t.Helper()
	get, err := http.NewRequest(http.MethodGet, baseURL+cpaRouterConfigPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Authorization", "Bearer local-management-key")
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	var existing map[string]any
	if err := json.NewDecoder(res.Body).Decode(&existing); err != nil {
		res.Body.Close()
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("config GET %d", res.StatusCode)
	}
	route := map[string]any{"alias": "claude-qa-route", "targets": []map[string]string{{"provider": "openai-compatible-west", "model": "dashboard-e2e-model-b"}}}
	if window != 0 {
		route["context_window"] = window
	}
	if len(efforts) > 0 {
		route["supported_reasoning_levels"] = efforts
	}
	body, _ := json.Marshal(map[string]any{"routes": []any{route}})
	patch, err := http.NewRequest(http.MethodPatch, baseURL+cpaRouterConfigPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	patch.Header.Set("Authorization", "Bearer local-management-key")
	patch.Header.Set("If-Match", res.Header.Get("ETag"))
	patch.Header.Set("Content-Type", "application/json")
	saved, err := client.Do(patch)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Body.Close()
	if saved.StatusCode != 200 {
		t.Fatalf("config save %d", saved.StatusCode)
	}
}

func TestCodexAcceptedOverridesPreserveLegacyFiltering(t *testing.T) {
	fixture := newRoutingFixture(t, `
      routes:
        - alias: claude-qa-route
          targets: [{provider: openai-compatible-west, model: dashboard-e2e-model-b}]
`)
	if !waitForSmokeModel(t, fixture.baseURL, "claude-qa-route", 10*time.Second) {
		t.Fatal("alias not ready")
	}
	baseline := map[string]map[string]json.RawMessage{}
	for _, version := range []string{"0.137.0", "0.144.0", "0.156.0"} {
		baseline[version] = catalogRawEntries(t, requestCodexCatalogBody(t, fixture.baseURL, version))
	}
	for _, efforts := range [][]string{{"low", "medium"}, {"none", "minimal", "low", "medium", "high", "xhigh", "persistent"}} {
		updateCatalogFixtureRoute(t, fixture.baseURL, 321000, efforts)
		for _, version := range []string{"0.137.0", "0.144.0", "0.156.0"} {
			t.Run(version+"/"+strings.Join(efforts, ","), func(t *testing.T) {
				var entries map[string]json.RawMessage
				for deadline := time.Now().Add(10 * time.Second); ; {
					entries = catalogRawEntries(t, requestCodexCatalogBody(t, fixture.baseURL, version))
					var alias codexCatalogEntry
					_ = json.Unmarshal(entries["claude-qa-route"], &alias)
					var got []string
					for _, level := range alias.SupportedReasoningLevels {
						got = append(got, level.Effort)
					}
					if alias.ContextWindow != nil && *alias.ContextWindow == 321000 && slices.Equal(got, efforts) {
						assertCodexCatalogOverride(t, alias, 321000, efforts...)
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("exact accepted overrides not published")
					}
					time.Sleep(50 * time.Millisecond)
				}
				if len(entries) != len(baseline[version]) {
					t.Fatal("catalog model count changed")
				}
				for slug, raw := range baseline[version] {
					if slug == "claude-qa-route" {
						continue
					}
					var want, got any
					_ = json.Unmarshal(raw, &want)
					_ = json.Unmarshal(entries[slug], &got)
					if !reflect.DeepEqual(want, got) {
						t.Fatalf("unrelated stock entry %s changed", slug)
					}
				}
			})
		}
	}
}

func catalogRawEntries(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var envelope struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	out := map[string]json.RawMessage{}
	for _, entry := range envelope.Models {
		var item struct {
			Slug string `json:"slug"`
		}
		if err := json.Unmarshal(entry, &item); err != nil {
			t.Fatal(err)
		}
		out[item.Slug] = entry
	}
	return out
}

func requestCodexCatalogBody(t *testing.T, baseURL, version string) []byte {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+"/v1/models?client_version="+version, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer local-test-key")
	request.Header.Set("User-Agent", "route-catalog-contract/1")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("catalog status=%d read=%v", response.StatusCode, err)
	}
	return raw
}

func requestCodexCatalog(t *testing.T, baseURL string) map[string]codexCatalogEntry {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+"/v1/models?client_version="+codexCatalogTestVersion, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer local-test-key")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("Codex models status = %d", response.StatusCode)
	}
	var catalog struct {
		Models []codexCatalogEntry `json:"models"`
	}
	if err := json.NewDecoder(response.Body).Decode(&catalog); err != nil {
		t.Fatalf("decode Codex %s models: %v", codexCatalogTestVersion, err)
	}
	if len(catalog.Models) == 0 {
		t.Fatal("Codex response has no models[] entries")
	}
	models := make(map[string]codexCatalogEntry, len(catalog.Models))
	for _, entry := range catalog.Models {
		if entry.Slug == "" || entry.SupportedReasoningLevels == nil {
			t.Fatalf("Codex entry requires slug and supported_reasoning_levels: %+v", entry)
		}
		if _, exists := models[entry.Slug]; exists {
			t.Fatalf("duplicate Codex slug %q", entry.Slug)
		}
		models[entry.Slug] = entry
	}
	return models
}

func assertCodexCatalogOverride(t *testing.T, entry codexCatalogEntry, window int64, efforts ...string) {
	t.Helper()
	if entry.ContextWindow == nil || *entry.ContextWindow != window || entry.MaxContextWindow == nil || *entry.MaxContextWindow != window {
		if entry.ContextWindow != nil && entry.MaxContextWindow != nil {
			t.Fatalf("%q context_window/max_context_window = %d/%d, want %d/%d", entry.Slug, *entry.ContextWindow, *entry.MaxContextWindow, window, window)
		}
		t.Fatalf("%q is missing context_window or max_context_window", entry.Slug)
	}
	var got []string
	for _, preset := range entry.SupportedReasoningLevels {
		if preset.Description == "" {
			t.Fatalf("%q effort %q has no description", entry.Slug, preset.Effort)
		}
		got = append(got, preset.Effort)
	}
	if !slices.Equal(got, efforts) || !slices.Contains(got, entry.DefaultReasoningLevel) {
		t.Fatalf("%q reasoning levels/default = %v/%q, want %v with a default in the list", entry.Slug, got, entry.DefaultReasoningLevel, efforts)
	}
	t.Logf("Codex %s: slug=%s context_window=%d supported_reasoning_levels=%v default=%s", codexCatalogTestVersion, entry.Slug, window, got, entry.DefaultReasoningLevel)
}
