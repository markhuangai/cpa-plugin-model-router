package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func contextTestPlugin(t *testing.T) *modelRouterPlugin {
	t.Helper()
	return testRouterPluginFromConfig(t, `routes:
  - alias: big-small
    strategy: priority
    cooldown_seconds: 30
    check_context_window: true
    targets:
      - model: big
        max_context_tokens: 100000
        max_output_tokens: 10000
      - model: small
        max_context_tokens: 2000
        max_output_tokens: 500
`)
}

func bigPromptBody(inputChars int) []byte {
	payload := map[string]any{
		"model": "big-small",
		"messages": []map[string]string{
			{"role": "user", "content": strings.Repeat("x", inputChars)},
		},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// TestContextBudgetNeverDispatchesOversizedFallback is the red/green
// regression: a large primary (100k context) fronts a small fallback (2k).
// With the primary cooled by a transient failure, a prompt that fits only the
// primary must NOT be dispatched to the small fallback — the pre-patch defect
// made internal fallback invisible by dispatching it anyway.
func TestContextBudgetNeverDispatchesOversizedFallback(t *testing.T) {
	plugin := contextTestPlugin(t)

	// Cool the primary with a transient failure using a small prompt first.
	smallBody := bigPromptBody(100)
	host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if request.Model == "big" {
			return pluginapi.HostModelExecutionResponse{StatusCode: 429, Body: []byte(`{"error":{"message":"rate limited"}}`)}, nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"model":"small"}`)}, nil
	}}
	if _, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "big-small", Payload: smallBody}, host); err != nil {
		t.Fatalf("small prompt must fall back to the small target: %v", err)
	}
	if len(host.executeCalls) != 2 || host.executeCalls[1].Model != "small" {
		t.Fatalf("small prompt calls = %#v, want big then small", modelsOf(host.executeCalls))
	}

	// Regression: ~30k estimated tokens fits the primary but exceeds the small
	// fallback window even before its output reserve. Primary is still cooling,
	// so the only leaf is the small one — it must be skipped, never dispatched.
	largeBody := bigPromptBody(90000)
	before := len(host.executeCalls)
	_, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "big-small", Payload: largeBody}, host)
	if err == nil {
		t.Fatalf("oversized prompt for every available candidate must fail, not dispatch")
	}
	if code := codeFromError(err, ""); code != "model_route_context_exceeded" {
		t.Fatalf("error = %v, want code model_route_context_exceeded", err)
	}
	if statusFromError(err) != 413 {
		t.Fatalf("error = %v, want HTTP 413 so clients can retry smaller", err)
	}
	if got := len(host.executeCalls) - before; got != 0 {
		t.Fatalf("oversized prompt dispatched %d times (%v) — fallback invisible", got, modelsOf(host.executeCalls[before:]))
	}
}

// TestContextBudgetWithinFloorDispatches verifies the positive direction of
// the guarantee: a prompt inside the advertised floor (2000-500=1500 input
// tokens) reaches the first healthy candidate.
func TestContextBudgetWithinFloorDispatches(t *testing.T) {
	plugin := contextTestPlugin(t)
	host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"model":"big"}`)}, nil
	}}
	body := bigPromptBody(4000) // ~1300 estimated tokens, inside the 1500 floor
	if _, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "big-small", Payload: body}, host); err != nil {
		t.Fatalf("in-floor prompt must dispatch: %v", err)
	}
	if len(host.executeCalls) != 1 || host.executeCalls[0].Model != "big" {
		t.Fatalf("in-floor prompt calls = %#v, want single dispatch to big", modelsOf(host.executeCalls))
	}
}

// TestLegacyRouteWithoutDeclaredLimitsKeepsLegacyDispatch pins the no-change
// invariant: routes that never declared windows must behave exactly as before,
// so existing deployments cannot be broken by the new code paths.
func TestLegacyRouteWithoutDeclaredLimitsKeepsLegacyDispatch(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "big", "small"))
	host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if request.Model == "big" {
			return pluginapi.HostModelExecutionResponse{StatusCode: 429, Body: []byte(`{"error":{"message":"rate limited"}}`)}, nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"model":"small"}`)}, nil
	}}
	if _, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "smart", Payload: bigPromptBody(90000)}, host); err != nil {
		t.Fatalf("undeclared legacy route must keep exact pre-patch dispatch: %v", err)
	}
	if len(host.executeCalls) != 2 || host.executeCalls[1].Model != "small" {
		t.Fatalf("legacy dispatch = %#v, want big then small", modelsOf(host.executeCalls))
	}
}

// TestRegisterModelsAdvertisesFloorAndChainVersion pins the advertised catalog:
// floor = min over leaves, input floor = context floor minus output floor, and
// a chain signature version that changes whenever any window-relevant piece of
// the route table changes (cache-invalidation contract for client budgets).
func TestRegisterModelsAdvertisesFloorAndChainVersion(t *testing.T) {
	plugin := contextTestPlugin(t)
	response, err := plugin.RegisterModels(context.Background(), pluginapi.ModelRegistrationRequest{})
	if err != nil {
		t.Fatalf("RegisterModels() error = %v", err)
	}
	if len(response.Models) != 1 {
		t.Fatalf("models = %#v", response.Models)
	}
	info := response.Models[0]
	if info.ContextLength != 2000 {
		t.Fatalf("ContextLength = %d, want floor 2000", info.ContextLength)
	}
	if info.OutputTokenLimit != 500 {
		t.Fatalf("OutputTokenLimit = %d, want floor 500", info.OutputTokenLimit)
	}
	if info.InputTokenLimit != 1500 {
		t.Fatalf("InputTokenLimit = %d, want 2000-500=1500", info.InputTokenLimit)
	}
	if !strings.HasPrefix(info.Version, "cw-") {
		t.Fatalf("Version = %q, want chain signature cw-*", info.Version)
	}

	first := info.Version
	// Any window-relevant change — here: the fallback output limit — must
	// rotate the version so cached budgets invalidate.
	changed := testRouterPluginFromConfig(t, `routes:
  - alias: big-small
    strategy: priority
    cooldown_seconds: 30
    check_context_window: true
    targets:
      - model: big
        max_context_tokens: 100000
        max_output_tokens: 10000
      - model: small
        max_context_tokens: 2000
        max_output_tokens: 250
`)
	other, err := changed.RegisterModels(context.Background(), pluginapi.ModelRegistrationRequest{})
	if err != nil {
		t.Fatalf("RegisterModels() error = %v", err)
	}
	if other.Models[0].Version == first {
		t.Fatalf("chain version must rotate when limits change: %q", first)
	}
}

// TestUndeclaredRouteAdvertisesNothing pins the honesty invariant: a route
// whose targets lack declared windows must not invent catalog numbers, and a
// guarantee route with any undeclared leaf must be rejected at config load.
func TestUndeclaredRouteAdvertisesNothing(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "a", "b"))
	response, err := plugin.RegisterModels(context.Background(), pluginapi.ModelRegistrationRequest{})
	if err != nil {
		t.Fatalf("RegisterModels() error = %v", err)
	}
	if response.Models[0].ContextLength != 0 || response.Models[0].InputTokenLimit != 0 || response.Models[0].Version != "" {
		t.Fatalf("undeclared route must not advertise windows: %#v", response.Models[0])
	}

	if _, err := decodeRouterConfig([]byte(`routes:
  - alias: broken
    check_context_window: true
    targets:
      - model: big
        max_context_tokens: 100000
        max_output_tokens: 10000
      - model: small
`)); err == nil {
		t.Fatal("guarantee route with undeclared leaf must be rejected at load")
	}
}

// TestAdvertisedFloorIsAcceptedByEveryLeaf covers asymmetric leaves: the
// larger window has the larger output reserve and therefore less input room.
func TestAdvertisedFloorIsAcceptedByEveryLeaf(t *testing.T) {
	route := modelRoute{Alias: "r", CheckContext: true, Targets: []modelTarget{
		{Model: "a", ContextTokens: 100000, OutputTokens: 50000},
		{Model: "b", ContextTokens: 60000, OutputTokens: 5000},
	}}
	inputFloor, outputFloor := windowLimits(route)
	if inputFloor != 50000 || outputFloor != 5000 {
		t.Fatalf("floors = %d/%d, want 50000/5000", inputFloor, outputFloor)
	}
	for _, leaf := range route.Targets {
		if !(&requestBudget{input: inputFloor, output: outputFloor, hasOutput: true}).fits(leaf) {
			t.Fatalf("leaf %s rejects the advertised floor", leaf.Model)
		}
	}

}

func TestEstimateCountsToolSchemaKeys(t *testing.T) {
	key := strings.Repeat("k", 3500)
	if got := estimateBudget("openai", []byte(`{"tools":[{"`+key+`":1}]}`)).input; got < 1000 {
		t.Fatalf("estimate = %d, schema keys were not counted", got)
	}
}

func modelsOf(calls []pluginapi.HostModelExecutionRequest) []string {
	out := make([]string, 0, len(calls))
	for _, call := range calls {
		out = append(out, call.Model)
	}
	return out
}

func TestContextBudgetAfterPrimaryFailure(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantCalls  int
	}{
		{"missing cap", string(bigPromptBody(90000)), 1},
		{"explicit cap", `{"max_tokens":501}`, 1},
		{"responses", `{"max_output_tokens":501}`, 1},
		{"gemini", `{"generationConfig":{"maxOutputTokens":501}}`, 1},
		{"snake parent", `{"generation_config":{"maxOutputTokens":501}}`, 1},
		{"snake child", `{"generationConfig":{"max_output_tokens":501}}`, 1},
		{"root camel cap", `{"maxOutputTokens":501}`, 1},
		{"nested completion", `{"generation_config":{"maxCompletionTokens":501}}`, 1},
		{"agent cap", `{"agentConfig":{"maxTotalTokens":501}}`, 1},
		{"tool metadata is not a cap", `{"tools":[{"max_tokens":501}]}`, 2},
		{"exponent", `{"max_tokens":5e2}`, 2},
		{"decimal", `{"max_tokens":500.0}`, 2},
		{"exponent above limit", `{"max_tokens":5.01e2}`, 1},
		{"decimal above limit", `{"max_tokens":501.0}`, 1},
		{"gemini exponent", `{"generationConfig":{"maxOutputTokens":0.5E+3}}`, 2},
		{"negative exponent", `{"max_tokens":50000e-2}`, 2},
		{"fraction", `{"max_tokens":500.00000000000000001}`, 0},
		{"overflow", `{"max_tokens":9223372036854775808}`, 0},
		{"huge exponent", `{"max_tokens":1e999999999}`, 0},
		{"absent reserve", `{"prompt":"` + strings.Repeat("x", 5400) + `"}`, 1},
		{"negative cap", `{"max_tokens":-5}`, 2},
		{"negative cap keeps reserve", `{"max_tokens":-5,"prompt":"` + strings.Repeat("x", 5400) + `"}`, 1},
		{"zero and larger cap", `{"max_tokens":0,"max_output_tokens":501}`, 1},
		{"largest cap", `{"max_tokens":1,"max_completion_tokens":501}`, 1},
		{"exact output limit", `{"max_tokens":500}`, 2},
		{"over both limits", `{"max_tokens":10001}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin := contextTestPlugin(t)
			host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
				if request.Model == "big" {
					return pluginapi.HostModelExecutionResponse{StatusCode: 429}, nil
				}
				return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"model":"small"}`)}, nil
			}}
			_, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "big-small", Payload: []byte(tc.body)}, host)
			if len(host.executeCalls) != tc.wantCalls || (tc.wantCalls > 0 && host.executeCalls[0].Model != "big") || (tc.wantCalls == 2 && err != nil) || (tc.wantCalls < 2 && statusFromError(err) != 413) {
				t.Fatalf("calls=%v error=%v", modelsOf(host.executeCalls), err)
			}
		})
	}
}

// The padded input fits the small target with a small output reserve, but not
// with its full one. A second call therefore means the cap shrank the reserve.
func TestContextBudgetReserveByProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, fields string
		wantCalls              int
		wantDetail             string
	}{
		{"chat cap", "openai", `"max_tokens":100`, 2, ""},
		{"chat completion cap", "openai", `"max_completion_tokens":100`, 2, ""},
		{"chat null and completion cap", "openai", `"max_tokens":null,"max_completion_tokens":100`, 2, ""},
		{"chat zero", "openai", `"max_tokens":0`, 1, "no usable output cap"},
		{"chat zero and completion cap", "openai", `"max_tokens":0,"max_completion_tokens":100`, 1, "output cap 100 tokens, full"},
		{"chat ignored name", "openai", `"max_output_tokens":1`, 1, "output cap 1 tokens, full"},
		{"chat ignored config", "openai", `"generationConfig":{"maxOutputTokens":1}`, 1, ""},
		{"claude cap", "claude", `"max_tokens":100`, 2, ""},
		{"claude zero", "claude", `"max_tokens":0`, 2, ""},
		{"claude ignored name", "claude", `"max_output_tokens":1`, 1, ""},
		{"claude small string", "claude", `"max_tokens":"100"`, 1, ""},
		{"claude large string", "claude", `"max_tokens":"501"`, 1, "output cap 501 tokens"},
		{"claude string over both", "claude", `"max_tokens":"10001"`, 0, "output cap 10001 tokens"},
		{"claude huge string", "claude", `"max_tokens":"18446744073709551617"`, 0, "not a supported integer"},
		{"responses cap", "openai-response", `"max_output_tokens":100`, 2, ""},
		{"responses zero", "openai-response", `"max_output_tokens":0`, 1, ""},
		{"responses string over both", "openai-response", `"max_output_tokens":"10001"`, 0, ""},
		{"gemini cap", "gemini", `"generationConfig":{"maxOutputTokens":100}`, 2, ""},
		{"gemini snake cap", "gemini", `"generation_config":{"max_output_tokens":100}`, 2, ""},
		{"gemini zero", "gemini", `"generationConfig":{"maxOutputTokens":0}`, 1, ""},
		{"gemini root name", "gemini", `"maxOutputTokens":1`, 1, ""},
		{"gemini two configs", "gemini", `"generationConfig":{},"generation_config":{"maxOutputTokens":1}`, 1, ""},
		{"gemini duplicate config", "gemini", `"generationConfig":{"maxOutputTokens":1},"generationConfig":{"maxOutputTokens":10001}`, 0, ""},
		{"interactions cap", "interactions", `"generation_config":{"max_output_tokens":100}`, 2, ""},
		{"interactions agent cap", "interactions", `"agent_config":{"max_total_tokens":100}`, 1, ""},
		{"unknown protocol", "other", `"max_tokens":1`, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &fakeModelHost{execute: func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
				if request.Model == "big" {
					return pluginapi.HostModelExecutionResponse{StatusCode: 429}, nil
				}
				return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"model":"small"}`)}, nil
			}}
			body := []byte(`{` + tc.fields + `,"prompt":"` + strings.Repeat("x", 5400) + `"}`)
			_, err := contextTestPlugin(t).executeWithHost(pluginapi.ExecutorRequest{Model: "big-small", Format: tc.protocol, Payload: body}, host)
			if len(host.executeCalls) != tc.wantCalls || (tc.wantCalls == 2) != (err == nil) || (err != nil && statusFromError(err) != 413) {
				t.Fatalf("calls=%v error=%v", modelsOf(host.executeCalls), err)
			}
			if got := estimateBudget(tc.protocol, body).detail(); !strings.Contains(got, tc.wantDetail) {
				t.Fatalf("detail = %q, want %q", got, tc.wantDetail)
			}
		})
	}
}

func TestContextBudgetStreamBoundaries(t *testing.T) {
	for _, late := range []bool{false, true} {
		host := &fakeModelHost{reads: map[string][]pluginapi.HostModelStreamReadResponse{"stream": {
			{Payload: []byte("data: {}\n\n")}, {Error: "status 429: late rate limit", Done: true},
		}}}
		host.start = func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
			if !late {
				return pluginapi.HostModelStreamResponse{StatusCode: 429}, nil
			}
			return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream"}, nil
		}
		body := bigPromptBody(90000)
		want := 413
		if late {
			body = bigPromptBody(100)
			want = 429
		}
		err := contextTestPlugin(t).executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "big-small", Payload: body}, "plugin-stream", host, nil)
		if statusFromError(err) != want || len(host.startCalls) != 1 || host.startCalls[0].Model != "big" || (len(host.emitted) > 0) != late {
			t.Fatalf("late=%t: starts=%v emitted=%d error=%v", late, modelsOf(host.startCalls), len(host.emitted), err)
		}
	}
}

func TestContextBudgetCheckedChildOfUncheckedRoute(t *testing.T) {
	plugin := testRouterPluginFromConfig(t, `routes:
  - alias: parent
    targets: [{group: child}]
  - alias: child
    check_context_window: true
    targets: [{model: small, max_context_tokens: 2000, max_output_tokens: 500}]
`)
	host := &fakeModelHost{}
	_, err := plugin.executeWithHost(pluginapi.ExecutorRequest{Model: "parent", Payload: bigPromptBody(90000)}, host)
	if statusFromError(err) != 413 || len(host.executeCalls) != 0 {
		t.Fatalf("calls=%v error=%v", modelsOf(host.executeCalls), err)
	}
}
