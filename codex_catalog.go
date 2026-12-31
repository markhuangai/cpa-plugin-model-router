package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

// Keep the wire value lossless when CPA's dashboard reads and writes JSON.
const maxCatalogContextWindow int64 = 1<<53 - 1

type catalogContextWindow int64

func (w *catalogContextWindow) UnmarshalYAML(node *yaml.Node) error {
	var n int64
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!int" || node.Decode(&n) != nil || n <= 0 || n > maxCatalogContextWindow {
		return fmt.Errorf("context_window must be a whole number from 1 to %d", maxCatalogContextWindow)
	}
	*w = catalogContextWindow(n)
	return nil
}

var codexEffortLabels = map[string]string{
	"none": "None", "minimal": "Minimal", "low": "Low", "medium": "Medium",
	"high": "High", "xhigh": "Extra high", "persistent": "Persistent",
}

func validateCatalogReasoningLevels(efforts []string) error {
	seen := make(map[string]bool, len(efforts))
	for _, effort := range efforts {
		if _, known := codexEffortLabels[effort]; !known {
			return fmt.Errorf("unsupported reasoning level %q", effort)
		}
		if seen[effort] {
			return fmt.Errorf("duplicate reasoning level %q", effort)
		}
		seen[effort] = true
	}
	return nil
}

func (r modelRoute) hasCatalogOverrides() bool {
	return r.ContextWindow != 0 || len(r.SupportedReasoningLevels) != 0
}

func (p *modelRouterPlugin) interceptCodexCatalog(req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	if p == nil || !p.config.Enabled || p.quiesced.Load() || req.Kind != pluginapi.ResponseInterceptKindModelList || req.SourceFormat != "openai" || req.StatusCode != http.StatusOK || req.Stream {
		return pluginapi.ResponseInterceptResponse{}
	}
	bySlug := make(map[string]modelRoute)
	for _, route := range p.config.Routes {
		if route.hasCatalogOverrides() {
			bySlug[route.Alias] = route
		}
	}
	if len(bySlug) == 0 {
		return pluginapi.ResponseInterceptResponse{}
	}

	// The ordinary OpenAI and Anthropic model lists use data[].id. The native
	// interceptor does not receive the URL; require the Codex models[].slug shape.
	var catalog map[string]json.RawMessage
	var entries []json.RawMessage
	if json.Unmarshal(req.Body, &catalog) != nil || json.Unmarshal(catalog["models"], &entries) != nil {
		return pluginapi.ResponseInterceptResponse{}
	}
	changed := false
	for i, raw := range entries {
		var entry map[string]json.RawMessage
		var slug string
		if json.Unmarshal(raw, &entry) != nil || json.Unmarshal(entry["slug"], &slug) != nil {
			continue
		}
		route, ok := bySlug[slug]
		if !ok {
			continue
		}
		if route.ContextWindow != 0 {
			window, _ := json.Marshal(route.ContextWindow)
			entry["context_window"] = window
			entry["max_context_window"] = window
		}
		if efforts := route.SupportedReasoningLevels; len(efforts) != 0 {
			var def string
			_ = json.Unmarshal(entry["default_reasoning_level"], &def)
			if !slices.Contains(efforts, def) {
				def = efforts[0]
				if slices.Contains(efforts, "medium") {
					def = "medium"
				}
			}
			levels := make([]map[string]string, 0, len(efforts))
			for _, effort := range efforts {
				levels = append(levels, map[string]string{"effort": effort, "description": codexEffortLabels[effort]})
			}
			entry["supported_reasoning_levels"], _ = json.Marshal(levels)
			entry["default_reasoning_level"], _ = json.Marshal(def)
		}
		entries[i] = compactCatalogJSON(entry)
		changed = true
	}
	if !changed {
		return pluginapi.ResponseInterceptResponse{}
	}
	catalog["models"] = compactCatalogJSON(entries)
	return pluginapi.ResponseInterceptResponse{Body: compactCatalogJSON(catalog)}
}

// Match CPA's Codex encoder, including nested RawMessages. Escaping HTML here
// would grow unchanged instructions and can exceed the client's catalog limit.
func compactCatalogJSON(value any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
