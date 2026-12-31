package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"gonum.org/v1/gonum/graph/simple"
	"gonum.org/v1/gonum/graph/topo"
	"gopkg.in/yaml.v3"
)

const (
	routeStrategyPriority   = "priority"
	routeStrategyRoundRobin = "round-robin"
	defaultCooldownSeconds  = 60
	defaultTargetWeight     = 1
	maxTargetWeight         = 1_000_000
)

// defaultFallbackOnStatus is the status set used when fallback_on_status is not
// configured, and it matches the 0.5.0 behaviour: target availability and quota
// errors (401, 402, 403, 404, 408, 429) and server-side faults (500, 502, 503,
// 504). Statuses that describe the rejected request rather than the target stay
// out of the set, so an invalid request does not cool a healthy route.
var defaultFallbackOnStatus = []int{
	401, 402, 403, 404, 408, 429, 500, 502, 503, 504,
}

type modelTarget struct {
	Model    string
	Group    string
	Provider string
	Family   string
	Weight   int

	ContextTokens int64
	OutputTokens  int64
}

type modelRoute struct {
	Alias                    string
	Strategy                 string
	CooldownSeconds          int
	Targets                  []modelTarget
	ContextWindow            int64
	SupportedReasoningLevels []string
	CheckContext             bool
}

type modelTargetYAML struct {
	Model    string `yaml:"model,omitempty" json:"model,omitempty"`
	Group    string `yaml:"group,omitempty" json:"group,omitempty"`
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	Family   string `yaml:"family,omitempty" json:"family,omitempty"`
	Weight   *int   `yaml:"weight,omitempty" json:"weight,omitempty"`

	MaxContextTokens int64 `yaml:"max_context_tokens,omitempty" json:"max_context_tokens,omitempty"`
	MaxOutputTokens  int64 `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
}

type modelRouteYAML struct {
	Alias                    string                `yaml:"alias" json:"alias"`
	Strategy                 string                `yaml:"strategy,omitempty" json:"strategy,omitempty"`
	CooldownSeconds          *int                  `yaml:"cooldown_seconds,omitempty" json:"cooldown_seconds,omitempty"`
	LegacyCooldownSeconds    *int                  `yaml:"cooldown-seconds,omitempty" json:"cooldown-seconds,omitempty"`
	Models                   *[]string             `yaml:"models,omitempty" json:"models,omitempty"`
	Targets                  *[]modelTargetYAML    `yaml:"targets,omitempty" json:"targets,omitempty"`
	ContextWindow            *catalogContextWindow `yaml:"context_window,omitempty" json:"context_window,omitempty"`
	SupportedReasoningLevels []string              `yaml:"supported_reasoning_levels,omitempty" json:"supported_reasoning_levels,omitempty"`
	CheckContext             bool                  `yaml:"check_context_window,omitempty" json:"check_context_window,omitempty"`
}

type routerConfig struct {
	Enabled            bool
	DataPath           string
	Routes             []modelRoute
	FallbackOnStatus   []int
	NoFallbackOnStatus []int
}

// fallbackPolicy resolves the configured status lists into lookup sets. An
// omitted or empty fallback_on_status inherits defaultFallbackOnStatus, and
// no_fallback_on_status then removes statuses from whichever set applies.
func (c routerConfig) fallbackPolicy() fallbackPolicy {
	onStatus := c.FallbackOnStatus
	if len(onStatus) == 0 {
		onStatus = defaultFallbackOnStatus
	}
	return newFallbackPolicy(onStatus, c.NoFallbackOnStatus)
}

type fallbackConfigYAML struct {
	FallbackOnStatus                   *[]int `yaml:"fallback_on_status,omitempty"`
	NoFallbackOnStatus                 *[]int `yaml:"no_fallback_on_status,omitempty"`
	StreamFallbackBeforeFirstChunkOnly *bool  `yaml:"stream_fallback_before_first_chunk_only,omitempty"`
}

type routerConfigYAML struct {
	Enabled       *bool               `yaml:"enabled,omitempty"`
	Priority      int                 `yaml:"priority,omitempty"`
	Store         yaml.Node           `yaml:"store,omitempty"`
	DataPath      string              `yaml:"data_path,omitempty"`
	RetentionDays yaml.Node           `yaml:"retention_days,omitempty"` // legacy, deliberately ignored
	Routes        *[]modelRouteYAML   `yaml:"routes,omitempty"`
	LegacyRoutes  *[]modelRouteYAML   `yaml:"model-routes,omitempty"`
	Fallback      *fallbackConfigYAML `yaml:"fallback,omitempty"`
}

func decodeRouterConfig(raw []byte) (routerConfig, error) {
	wire := routerConfigYAML{}
	if len(bytes.TrimSpace(raw)) > 0 {
		decoder := yaml.NewDecoder(bytes.NewReader(raw))
		decoder.KnownFields(true)
		if err := decoder.Decode(&wire); err != nil {
			return routerConfig{}, fmt.Errorf("decode %s config: %w", pluginID, err)
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			if err == nil {
				return routerConfig{}, fmt.Errorf("decode %s config: multiple YAML documents are not supported", pluginID)
			}
			return routerConfig{}, fmt.Errorf("decode %s config: %w", pluginID, err)
		}
	}
	if wire.Routes != nil && wire.LegacyRoutes != nil {
		return routerConfig{}, errors.New("model-router config must not contain both routes and model-routes")
	}
	rawDataPath := wire.DataPath
	dataPath := strings.TrimSpace(rawDataPath)
	if dataPath == "" {
		dataPath = defaultDataPathResolver()
		rawDataPath = dataPath
	}
	absoluteDataPath, err := resolveUsageInputAbsolutePath(rawDataPath, dataPath)
	if err != nil {
		return routerConfig{}, fmt.Errorf("resolve data_path: %w", err)
	}
	enabled := true
	if wire.Enabled != nil {
		enabled = *wire.Enabled
	}
	var routeWires []modelRouteYAML
	if wire.Routes != nil {
		routeWires = *wire.Routes
	} else if wire.LegacyRoutes != nil {
		routeWires = *wire.LegacyRoutes
	}
	routes := make([]modelRoute, 0, len(routeWires))
	aliases := make(map[string]int, len(routeWires))
	for index, item := range routeWires {
		if item.CooldownSeconds != nil && item.LegacyCooldownSeconds != nil {
			return routerConfig{}, fmt.Errorf("routes[%d] %q: must not contain both cooldown_seconds and cooldown-seconds", index, strings.TrimSpace(item.Alias))
		}
		cooldown := 0
		if item.CooldownSeconds != nil {
			cooldown = *item.CooldownSeconds
		} else if item.LegacyCooldownSeconds != nil {
			cooldown = *item.LegacyCooldownSeconds
		}
		if item.Models != nil && item.Targets != nil {
			return routerConfig{}, fmt.Errorf("routes[%d] %q: must not contain both models and targets", index, strings.TrimSpace(item.Alias))
		}
		targets := []modelTarget(nil)
		if item.Targets != nil {
			targets = normalizeTargetList(*item.Targets)
		} else if item.Models != nil {
			targets = normalizeLegacyTargetList(*item.Models)
		}
		route := modelRoute{
			Alias:           strings.TrimSpace(item.Alias),
			Strategy:        strings.ToLower(strings.TrimSpace(item.Strategy)),
			CooldownSeconds: cooldown,
			Targets:         targets,
			CheckContext:    item.CheckContext,
		}
		if item.ContextWindow != nil {
			route.ContextWindow = int64(*item.ContextWindow)
		}
		if err := validateCatalogReasoningLevels(item.SupportedReasoningLevels); err != nil {
			return routerConfig{}, fmt.Errorf("routes[%d] %q: %w", index, route.Alias, err)
		}
		route.SupportedReasoningLevels = item.SupportedReasoningLevels
		if route.Strategy == "" {
			route.Strategy = routeStrategyPriority
		}
		if route.CooldownSeconds == 0 {
			route.CooldownSeconds = defaultCooldownSeconds
		}
		if err := validateRoute(route, index, aliases); err != nil {
			return routerConfig{}, err
		}
		aliases[routeKey(route.Alias)] = index
		routes = append(routes, route)
	}
	if err := validateGroupGraph(routes, aliases); err != nil {
		return routerConfig{}, err
	}
	var fallbackOnStatus []int
	var noFallbackOnStatus []int
	if wire.Fallback != nil {
		if wire.Fallback.StreamFallbackBeforeFirstChunkOnly != nil && !*wire.Fallback.StreamFallbackBeforeFirstChunkOnly {
			return routerConfig{}, errors.New("fallback.stream_fallback_before_first_chunk_only must be true: a stream that already emitted a payload cannot be spliced onto another target")
		}
		if wire.Fallback.FallbackOnStatus != nil {
			fallbackOnStatus = append([]int(nil), (*wire.Fallback.FallbackOnStatus)...)
		}
		if wire.Fallback.NoFallbackOnStatus != nil {
			noFallbackOnStatus = append([]int(nil), (*wire.Fallback.NoFallbackOnStatus)...)
		}
	}
	// Only the lists the configuration supplies are validated. The default set is
	// expanded when the policy is built, so an exclusion may name a status it does
	// not list, and an omitted or empty fallback_on_status keeps the defaults.
	if err := validateFallbackStatuses(fallbackOnStatus, noFallbackOnStatus); err != nil {
		return routerConfig{}, err
	}
	if !enabled {
		routes = nil
	}
	return routerConfig{
		Enabled:            enabled,
		DataPath:           absoluteDataPath,
		Routes:             routes,
		FallbackOnStatus:   fallbackOnStatus,
		NoFallbackOnStatus: noFallbackOnStatus,
	}, nil
}

func validateFallbackStatuses(fallbackOnStatus, noFallbackOnStatus []int) error {
	listed := make(map[int]struct{}, len(fallbackOnStatus))
	for _, status := range fallbackOnStatus {
		if status < 100 || status > 599 {
			return fmt.Errorf("fallback_on_status contains invalid HTTP status %d (must be 100-599)", status)
		}
		listed[status] = struct{}{}
	}
	for _, status := range noFallbackOnStatus {
		if status < 100 || status > 599 {
			return fmt.Errorf("no_fallback_on_status contains invalid HTTP status %d (must be 100-599)", status)
		}
		if _, duplicate := listed[status]; duplicate {
			return fmt.Errorf("HTTP status %d appears in both fallback_on_status and no_fallback_on_status", status)
		}
	}
	return nil
}

func validateRoute(route modelRoute, index int, aliases map[string]int) error {
	if route.Alias == "" {
		return fmt.Errorf("routes[%d]: alias is required", index)
	}
	if _, _, hasSuffix := splitThinkingSuffix(route.Alias); hasSuffix {
		return fmt.Errorf("routes[%d] %q: alias must not include a thinking suffix", index, route.Alias)
	}
	if previous, duplicate := aliases[routeKey(route.Alias)]; duplicate {
		return fmt.Errorf("routes[%d] %q: duplicate alias (also at index %d)", index, route.Alias, previous)
	}
	if route.Strategy != routeStrategyPriority && route.Strategy != routeStrategyRoundRobin {
		return fmt.Errorf("routes[%d] %q: strategy must be %q or %q", index, route.Alias, routeStrategyPriority, routeStrategyRoundRobin)
	}
	if route.CooldownSeconds < 0 {
		return fmt.Errorf("routes[%d] %q: cooldown_seconds must be >= 0", index, route.Alias)
	}
	if len(route.Targets) == 0 {
		return fmt.Errorf("routes[%d] %q: at least one model is required", index, route.Alias)
	}
	seen := make(map[string]int, len(route.Targets))
	for targetIndex, target := range route.Targets {
		if target.Group != "" && (target.Model != "" || target.Provider != "" || target.Family != "") {
			return fmt.Errorf("routes[%d] %q targets[%d]: group and model selectors are mutually exclusive", index, route.Alias, targetIndex)
		}
		if target.Group == "" && target.Model == "" {
			return fmt.Errorf("routes[%d] %q targets[%d]: model is required", index, route.Alias, targetIndex)
		}
		if target.Provider != "" && target.Family != "" {
			return fmt.Errorf("routes[%d] %q targets[%d]: provider and family are mutually exclusive", index, route.Alias, targetIndex)
		}
		if route.CheckContext {
			if target.Group != "" {
				return fmt.Errorf("routes[%d] %q targets[%d]: check_context_window requires direct model targets", index, route.Alias, targetIndex)
			}
			if target.OutputTokens <= 0 || target.ContextTokens <= target.OutputTokens {
				return fmt.Errorf("routes[%d] %q targets[%d]: require 0 < max_output_tokens < max_context_tokens", index, route.Alias, targetIndex)
			}
		} else if target.ContextTokens != 0 || target.OutputTokens != 0 {
			return fmt.Errorf("routes[%d] %q targets[%d]: token limits require check_context_window", index, route.Alias, targetIndex)
		}
		if target.Provider == pluginID || (target.Family != "" && target.Family != compatibleFamily) {
			return fmt.Errorf("routes[%d] %q targets[%d]: unsupported provider selector", index, route.Alias, targetIndex)
		}
		if target.Weight < 1 || target.Weight > maxTargetWeight {
			return fmt.Errorf("routes[%d] %q targets[%d] %q: weight must be between 1 and %d", index, route.Alias, targetIndex, target.label(), maxTargetWeight)
		}
		key := target.key()
		if previous, duplicate := seen[key]; duplicate {
			member := "model"
			if target.Group != "" {
				member = "group"
			}
			return fmt.Errorf("routes[%d] %q targets[%d] %q: duplicate %s (also at index %d)", index, route.Alias, targetIndex, target.label(), member, previous)
		}
		seen[key] = targetIndex
	}
	return nil
}

func validateGroupGraph(routes []modelRoute, aliases map[string]int) error {
	graph := simple.NewDirectedGraph()
	for index := range routes {
		graph.AddNode(simple.Node(index))
	}
	for index, route := range routes {
		for targetIndex, target := range route.Targets {
			if target.Group != "" {
				child, exists := aliases[routeKey(target.Group)]
				if !exists || child == index {
					reason := "unknown group"
					if exists {
						reason = "group references itself"
					}
					return fmt.Errorf("routes[%d] %q targets[%d] %q: %s", index, route.Alias, targetIndex, target.Group, reason)
				}
				graph.SetEdge(graph.NewEdge(simple.Node(index), simple.Node(child)))
			} else if target.Provider == "" && target.Family == "" {
				base, _, _ := splitThinkingSuffix(target.Model)
				if aliasIndex, exists := aliases[routeKey(base)]; exists {
					return fmt.Errorf("routes[%d] %q targets[%d] %q: target must not reference route alias at index %d", index, route.Alias, targetIndex, target.Model, aliasIndex)
				}
			}
		}
	}
	if _, err := topo.Sort(graph); err != nil {
		var components topo.Unorderable
		if !errors.As(err, &components) {
			return err
		}
		var cycles []string
		for _, component := range components {
			var labels []string
			for _, node := range component {
				labels = append(labels, strconv.Quote(routes[node.ID()].Alias))
			}
			cycles = append(cycles, strings.Join(labels, ", "))
		}
		slices.Sort(cycles)
		return fmt.Errorf("cyclic router groups: %s", strings.Join(cycles, "; "))
	}
	return nil
}

func normalizeModelList(models []string) []string {
	out := make([]string, 0, len(models))
	for _, model := range models {
		if model = strings.TrimSpace(model); model != "" {
			out = append(out, model)
		}
	}
	return out
}

func normalizeLegacyTargetList(models []string) []modelTarget {
	normalized := normalizeModelList(models)
	targets := make([]modelTarget, 0, len(normalized))
	for _, model := range normalized {
		targets = append(targets, modelTarget{Model: model, Weight: defaultTargetWeight})
	}
	return targets
}

func normalizeTargetList(targets []modelTargetYAML) []modelTarget {
	out := make([]modelTarget, 0, len(targets))
	for _, target := range targets {
		weight := defaultTargetWeight
		if target.Weight != nil {
			weight = *target.Weight
		}
		out = append(out, modelTarget{Model: strings.TrimSpace(target.Model), Group: strings.TrimSpace(target.Group),
			Provider: routeKey(target.Provider), Family: routeKey(target.Family), Weight: weight,
			ContextTokens: target.MaxContextTokens, OutputTokens: target.MaxOutputTokens})
	}
	return out
}

func (target modelTarget) key() string {
	switch {
	case target.Group != "":
		return "group\x00" + routeKey(target.Group)
	case target.Provider != "":
		return "provider\x00" + target.Provider + "\x00" + target.Model
	case target.Family != "":
		return "family\x00" + target.Family + "\x00" + target.Model
	default:
		return routeKey(target.Model)
	}
}

func (target modelTarget) label() string {
	switch {
	case target.Group != "":
		return target.Group
	case target.Provider != "":
		return providerTargetLabel(target.Provider, target.Model)
	case target.Family != "":
		return target.Family + "/" + target.Model
	default:
		return target.Model
	}
}

func routeKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func routeSignature(route modelRoute) string {
	var builder strings.Builder
	builder.WriteString(routeKey(route.Alias))
	builder.WriteByte('\n')
	builder.WriteString(route.Strategy)
	builder.WriteByte('\n')
	builder.WriteString(strconv.Itoa(route.CooldownSeconds))
	for _, target := range route.Targets {
		builder.WriteByte('\n')
		builder.WriteString(strconv.Quote(target.Model))
		builder.WriteString(strconv.Quote(target.Group))
		builder.WriteString(strconv.Quote(target.Provider))
		builder.WriteString(strconv.Quote(target.Family))
		builder.WriteByte('\n')
		builder.WriteString(strconv.Itoa(target.Weight))
	}
	return builder.String()
}

func splitThinkingSuffix(model string) (string, string, bool) {
	model = strings.TrimSpace(model)
	open := strings.LastIndex(model, "(")
	if open <= 0 || !strings.HasSuffix(model, ")") {
		return model, "", false
	}
	base := strings.TrimSpace(model[:open])
	suffix := strings.TrimSpace(model[open+1 : len(model)-1])
	if base == "" || suffix == "" {
		return model, "", false
	}
	return base, suffix, true
}

func targetModel(requested, target string) string {
	target = strings.TrimSpace(target)
	if _, _, hasSuffix := splitThinkingSuffix(target); hasSuffix {
		return target
	}
	_, suffix, hasSuffix := splitThinkingSuffix(requested)
	if !hasSuffix {
		return target
	}
	return fmt.Sprintf("%s(%s)", target, suffix)
}
