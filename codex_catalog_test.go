package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCatalogRejectsDeferredExtendedOverrides(t *testing.T) {
	for _, levels := range []string{"[max]", "[ultra]", "[medium, max]", "[ultra, high]"} {
		_, err := decodeRouterConfig([]byte("routes:\n  - alias: catalog\n    models: [model]\n    supported_reasoning_levels: " + levels + "\n"))
		if err == nil {
			t.Errorf("accepted deferred custom override %s", levels)
		}
	}
}

func TestCatalogOverrideFormatAndRuntimeIsolation(t *testing.T) {
	base := "routes:\n  - alias: catalog\n    models: [model]\n"
	original, err := decodeRouterConfig([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{"    context_window: 1000000\n", "    supported_reasoning_levels: [persistent]\n"} {
		cfg, err := decodeRouterConfig([]byte(base + fields))
		if err != nil {
			t.Fatal(err)
		}
		if routeSignature(cfg.Routes[0]) != routeSignature(original.Routes[0]) {
			t.Fatal("catalog edit changed runtime route identity")
		}
	}
	for _, fields := range []string{"context_window: 0", "context_window: -1", "context_window: 1.5", "context_window: 9007199254740992", "context_window: \"1000\"", "supported_reasoning_levels: [medium, medium]", "supported_reasoning_levels: [invented]"} {
		if _, err := decodeRouterConfig([]byte(base + "    " + fields + "\n")); err == nil {
			t.Errorf("accepted invalid catalog format %s", fields)
		}
	}
}

func TestCatalogHookIgnoresNonCodexAndUnrelatedEntries(t *testing.T) {
	p := &modelRouterPlugin{config: routerConfig{Enabled: true, Routes: []modelRoute{{Alias: "alias", ContextWindow: 1000000, SupportedReasoningLevels: []string{"high"}}}}}
	for _, body := range []string{`{"data":[{"id":"alias"}]}`, `{"models":[{"slug":"unrelated","context_window":128000}]}`, `broken`} {
		if out := p.interceptCodexCatalog(pluginapi.ResponseInterceptRequest{Kind: pluginapi.ResponseInterceptKindModelList, SourceFormat: "openai", StatusCode: 200, Body: []byte(body)}); len(out.Body) != 0 {
			t.Fatal("changed an unrelated or non-Codex response")
		}
	}
	body := []byte(`{"models":[{"slug":"alias","default_reasoning_level":"low","base_instructions":"<stock>"}]}`)
	if out := p.interceptCodexCatalog(pluginapi.ResponseInterceptRequest{Kind: pluginapi.ResponseInterceptKindExecution, SourceFormat: "openai", StatusCode: 200, Body: body}); len(out.Body) != 0 {
		t.Fatal("changed inference response")
	}
	p.config.Enabled = false
	if out := p.interceptCodexCatalog(pluginapi.ResponseInterceptRequest{Kind: pluginapi.ResponseInterceptKindModelList, SourceFormat: "openai", StatusCode: 200, Body: body}); len(out.Body) != 0 {
		t.Fatal("disabled plugin changed catalog")
	}
}

func TestCatalogPreservesCompactEscapingNearLimit(t *testing.T) {
	const limit = 1 << 20
	untouched := strings.Repeat("<>&", (limit-2048)/3)
	body := []byte(`{"models":[{"slug":"alias","context_window":1,"max_context_window":1},{"slug":"stock","base_instructions":"` + untouched + `"}]}`)
	p := &modelRouterPlugin{config: routerConfig{Enabled: true, Routes: []modelRoute{{Alias: "alias", ContextWindow: 1000000}}}}
	out := p.interceptCodexCatalog(pluginapi.ResponseInterceptRequest{Kind: pluginapi.ResponseInterceptKindModelList, SourceFormat: "openai", StatusCode: 200, Body: body}).Body
	if len(out) == 0 || len(out) > limit {
		t.Fatalf("compact catalog grew from %d to %d bytes, limit %d", len(body), len(out), limit)
	}
	if bytes.Contains(out, []byte(`\u003c`)) || bytes.Contains(out, []byte(`\u003e`)) || bytes.Contains(out, []byte(`\u0026`)) {
		t.Fatal("HTML escaping changed stock wire encoding")
	}
	var parsed struct {
		Models []struct {
			Slug             string
			BaseInstructions string `json:"base_instructions"`
			ContextWindow    int64  `json:"context_window"`
		}
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Models) != 2 || parsed.Models[0].ContextWindow != 1000000 || parsed.Models[1].BaseInstructions != untouched {
		t.Fatal("unexpected fields changed")
	}
	t.Logf("stock compact body %d bytes, overridden body %d bytes (<1 MiB)", len(body), len(out))
}
