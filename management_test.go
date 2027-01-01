package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestModelRouterABIAdvertisesConfigurationResource(t *testing.T) {
	resetModelRouterABIState(t)
	lifecycle, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("routes: []\n")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodPluginRegister, lifecycle); err != nil {
		t.Fatalf("plugin.register error = %v", err)
	}
	raw, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("management.register error = %v", err)
	}
	var envelope abiEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode management envelope: %v", err)
	}
	var management managementRegistrationResponse
	if err := json.Unmarshal(envelope.Result, &management); err != nil {
		t.Fatalf("decode management result: %v", err)
	}
	if len(management.Resources) != 1 || management.Resources[0].Path != "/config" || management.Resources[0].Menu != "Model Router" {
		t.Fatalf("resources = %#v", management.Resources)
	}
	wantedRoutes := map[string]bool{
		http.MethodGet + " /plugins/model-router/usage/status":       false,
		http.MethodPost + " /plugins/model-router/usage/recover":     false,
		http.MethodGet + " /plugins/model-router/catalog":            false,
		http.MethodGet + " /plugins/model-router/route-order":        false,
		http.MethodPut + " /plugins/model-router/route-order":        false,
		http.MethodGet + " /plugins/model-router/activity":           false,
		http.MethodGet + " /plugins/model-router/activity/detail":    false,
		http.MethodPost + " /plugins/model-router/validate":          false,
		http.MethodGet + " /plugins/model-router/usage/dashboard":    false,
		http.MethodGet + " /plugins/model-router/usage/overview":     false,
		http.MethodGet + " /plugins/model-router/usage/groups":       false,
		http.MethodGet + " /plugins/model-router/usage/requests":     false,
		http.MethodGet + " /plugins/model-router/usage/prices":       false,
		http.MethodPut + " /plugins/model-router/usage/prices":       false,
		http.MethodPost + " /plugins/model-router/usage/prices/sync": false,
		http.MethodGet + " /plugins/model-router/usage/preferences":  false,
		http.MethodPut + " /plugins/model-router/usage/preferences":  false,
		http.MethodPost + " /plugins/model-router/usage/reset":       false,
	}
	for _, route := range management.Routes {
		key := route.Method + " " + route.Path
		if _, wanted := wantedRoutes[key]; wanted {
			wantedRoutes[key] = true
		}
	}
	for route, found := range wantedRoutes {
		if !found {
			t.Fatalf("management routes missing %s: %#v", route, management.Routes)
		}
	}
}

func dashboardThroughABI(t *testing.T) pluginapi.ManagementResponse {
	t.Helper()
	request, err := json.Marshal(managementRPCRequest{ManagementRequest: pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   modelRouterDashboardPath,
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := handleModelRouterABIMethod(t.Context(), pluginabi.MethodManagementHandle, request)
	if err != nil {
		t.Fatalf("management.handle error = %v", err)
	}
	var envelope abiEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	var response pluginapi.ManagementResponse
	if err := json.Unmarshal(envelope.Result, &response); err != nil {
		t.Fatalf("decode management response: %v", err)
	}
	return response
}

func TestModelRouterManagementDashboardReusesCPAMCSessionAndTheme(t *testing.T) {
	response := dashboardThroughABI(t)
	if response.StatusCode != http.StatusOK || !strings.Contains(response.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("response status=%d headers=%v", response.StatusCode, response.Headers)
	}
	page := string(response.Body)
	for _, required := range []string{
		"<title>Model Router</title>",
		"/v8/management/config/plugins/configs/model-router",
		"/v0/management/plugins/model-router/validate",
		"/v0/management/plugins/model-router/catalog",
		"/v0/management/plugins/model-router/activity",
		"id=\"activity-tab\"",
		"id=\"activity-panel\"",
		"headers.Authorization='Bearer '+key",
		"'cli-proxy-auth'",
		"CPA_STORAGE_PREFIX='enc::v2::'",
		"CPA_LEGACY_STORAGE_PREFIX='enc::v1::'",
		":root[data-host-theme=\"dark\"]",
		"new MutationObserver(refresh)",
		"class=\"auth-dock\" aria-labelledby=\"auth-title\" hidden",
		"initializeManagementTransport();",
		"<select data-target-field=\"model\"",
		"data-target-field=\"weight\"",
		"data-target-help",
		"class=\"workspace-sheet\"",
		"class=\"brand-mark\"",
		"function formatProviderName(provider)",
		"targetLabel(selection)+' (unavailable)'",
		"data-action=\"add-target\"",
		"role=\"tablist\" aria-label=\"Model Router sections\"",
		"id=\"configuration-tab\" class=\"page-tab\" type=\"button\" role=\"tab\" aria-selected=\"true\"",
		"id=\"usage-tab\" class=\"page-tab\" type=\"button\" role=\"tab\" aria-selected=\"false\"",
		"id=\"configuration-panel\" class=\"tab-panel\" role=\"tabpanel\"",
		"id=\"configuration-actions\" class=\"configuration-actions-dock\" aria-hidden=\"true\" hidden inert",
		"#configuration-panel { padding-bottom: var(--configuration-actions-clearance); }",
		"bottom: calc(20px + var(--configuration-actions-clearance));",
		"baselineSnapshot:null",
		"function configurationSnapshot()",
		"return /^-?\\d+$/.test(trimmed)?{value:Number.parseInt(trimmed,10)}:{draft:raw}",
		"function refreshDirty()",
		"captureConfigurationBaseline();",
		"captureConfigurationBaseline(submittedSnapshot,submittedEfforts);",
		"if(workspaceEl.inert||state.busy||!state.dirty)return",
		"if(state.dirty)saveConfiguration()",
		"configurationActionsEl.inert=!value",
		"button.tabIndex=-1",
		"duration:value?280:220",
		"const hiddenTransform=reducedMotion?'none':'translateY(18px)'",
		".configuration-actions-dock { transform: none !important; }",
		"configurationActionsResizeObserver=new ResizeObserver(updateConfigurationActionsClearance)",
		"id=\"usage-panel\" class=\"tab-panel usage-panel\" role=\"tabpanel\"",
		"/v0/management/plugins/model-router/usage",
		"requestManagementJSON(USAGE_API+'/dashboard?'",
		"requestManagementJSON(USAGE_API+'/overview?'",
		"requestManagementJSON(USAGE_API+'/groups?'",
		"requestManagementJSON(USAGE_API+'/requests?'",
		"requestManagementJSON(freshManagementURL(USAGE_API+'/prices'),{cache:'no-store'})",
		"const ROUTER_FILTER_MODEL_PREFIX='model:'",
		"const ROUTER_FILTER_ATTRIBUTION_PREFIX='attribution:'",
		"const DEFAULT_HIDDEN_GROUP_COLUMNS=['provider','result','router_model','service_tier','source']",
		"['attribution',usageState.attribution]",
		"@media (max-width: 920px) {",
		".price-grid .price-model-field { grid-column: 1 / -1; }",
		".price-grid > * { min-width: 0; }",
		".price-source { display: block; min-width: 0;",
		"function effectiveCacheReadValue(value)",
		"effective_cache_read_tokens",
		"document.querySelectorAll('#pricing-dialog input, #pricing-dialog select, #pricing-dialog textarea, #pricing-dialog button')",
		"function flushUsagePreferencesSave(generation)",
		"preferenceSaveInFlight",
		"preferenceSaveGeneration",
		"custom_from:usageState.customFrom",
		"custom_to:usageState.customTo",
		"const controller=new AbortController()",
		"generation!==usageState.generation",
		"document.addEventListener('visibilitychange'",
		"window.setTimeout(()=>refreshUsage(false),15000)",
		"if(value&&value.attribution==='direct')return '—'",
		"if(value&&value.attribution==='unattributed')return 'Unattributed'",
		"id=\"token-chart\" class=\"chart-canvas\" role=\"img\"",
		"id=\"model-chart\"",
		"id=\"cost-chart\"",
		"id=\"efficiency-chart\"",
		"id=\"chart-tooltip\" class=\"chart-tooltip\" role=\"tooltip\"",
		"function initializeChartInteractions()",
		"function initializeDashboardResizeObserver()",
		"badge.className='status-pill '+(result==='success'?'success':'failure')",
		"applyPriceBook(book);closePricingDialog();showToast('Model pricing saved.'",
		"id=\"pricing-dialog\"",
		"id=\"reset-dialog\"",
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("dashboard missing %q", required)
		}
	}
	refreshStart := strings.Index(page, "async function refreshUsage")
	refreshEndRelative := -1
	if refreshStart >= 0 {
		refreshEndRelative = strings.Index(page[refreshStart:], "function validHiddenColumns")
	}
	refreshEnd := refreshStart + refreshEndRelative
	if refreshStart < 0 || refreshEnd < 0 || strings.Contains(page[refreshStart:refreshEnd], "resetChartInteractions()") {
		t.Fatal("refreshUsage must preserve active chart interactions while redrawing data")
	}
	for _, required := range []string{
		"pricingDialogGeneration:0",
		"pricingWriteInFlight:null",
		"const dialogGeneration=++usageState.pricingDialogGeneration",
		"const pendingWrite=usageState.pricingWriteInFlight",
		"if(pendingWrite){try{await pendingWrite}catch(_error){}}",
		"const writeRequest=requestManagementJSON(USAGE_API+'/prices'",
		"if(usageState.pricingWriteInFlight===writeRequest)usageState.pricingWriteInFlight=null",
		"const writeRequest=requestManagementJSON(USAGE_API+'/prices/sync'",
		"if(dialogGeneration!==usageState.pricingDialogGeneration)return",
		"if(dialogGeneration===usageState.pricingDialogGeneration&&pricingDialogEl.open)",
		"const chartActive={id:'',index:-1,anchor:null,key:null}",
		"function chartItemKey(id,item)",
		"function remapChartActive(id,items)",
		"focusedKey",
		"if(entry)entry.focus({preventScroll:true})",
		"key:'model:'+item.model",
		"key:'aggregate:other'",
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("dashboard missing async pricing guard %q", required)
		}
	}
	for _, forbidden := range []string{"http://", "https://", "/v0/management/plugins/model-router/config", "/v0/management/api-keys", "/v8/management/config/access/api-keys", "/v1/models", "innerHTML", "<input type=\"text\" data-target-field=\"model\"", "setDirty(true)", "{label:'CPA-managed'", "{label:'Provider families'"} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("dashboard contains forbidden text %q", forbidden)
		}
	}
	if csp := response.Headers.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
}

func TestModelRouterManagementValidationUsesPluginParser(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantText   string
	}{
		{
			name:       "valid",
			body:       `{"enabled":true,"routes":[{"alias":"auto","strategy":"priority","cooldown_seconds":60,"models":["provider-a/model","provider-b/model"]}]}`,
			wantStatus: http.StatusOK,
			wantText:   `"valid":true`,
		},
		{
			name:       "groups and provider selectors",
			body:       `{"routes":[{"alias":"parent","targets":[{"group":"child"},{"provider":"codex","model":"gpt-api/gpt-6-luna"}]},{"alias":"child","targets":[{"family":"openai-compatible","model":"gpt-6-luna"}]}]}`,
			wantStatus: http.StatusOK,
			wantText:   `"valid":true`,
		},
		{
			name:       "group cycle",
			body:       `{"routes":[{"alias":"first","targets":[{"group":"second"}]},{"alias":"second","targets":[{"group":"first"}]}]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "cyclic router groups",
		},
		{
			name:       "canonical weighted targets",
			body:       `{"enabled":true,"routes":[{"alias":"auto","strategy":"round-robin","cooldown_seconds":60,"targets":[{"model":"provider-a/model","weight":3},{"model":"provider-b/model"}]}]}`,
			wantStatus: http.StatusOK,
			wantText:   `"valid":true`,
		},
		{
			name:       "recursive target",
			body:       `{"enabled":true,"routes":[{"alias":"auto","strategy":"priority","cooldown_seconds":60,"models":["auto(high)"]}]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "target must not reference route alias",
		},
		{
			name:       "empty target pool",
			body:       `{"enabled":true,"routes":[{"alias":"auto","strategy":"priority","cooldown_seconds":60,"models":[]}]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "at least one model is required",
		},
		{
			name:       "unknown route field",
			body:       `{"enabled":true,"routes":[{"alias":"auto","models":["provider/model"],"unknown":true}]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "unknown field",
		},
		{
			name:       "both model schemas",
			body:       `{"enabled":true,"routes":[{"alias":"auto","models":["provider-a/model"],"targets":[{"model":"provider-b/model"}]}]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "both models and targets",
		},
		{
			name:       "multiple documents",
			body:       `{"enabled":true,"routes":[]} {"enabled":true,"routes":[]}`,
			wantStatus: http.StatusBadRequest,
			wantText:   "multiple JSON values",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := handleModelRouterManagement(nil, pluginapi.ManagementRequest{
				Method: http.MethodPost,
				Path:   modelRouterValidationPath,
				Body:   []byte(test.body),
			})
			if response.StatusCode != test.wantStatus || !strings.Contains(string(response.Body), test.wantText) {
				t.Fatalf("status=%d body=%s, want status=%d containing %q", response.StatusCode, response.Body, test.wantStatus, test.wantText)
			}
		})
	}
}

func TestModelRouterManagementRejectsUnsupportedMethod(t *testing.T) {
	response := handleModelRouterManagement(nil, pluginapi.ManagementRequest{Method: http.MethodDelete, Path: modelRouterDashboardPath})
	if response.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(string(response.Body), "method_not_allowed") {
		t.Fatalf("response = %#v, body=%s", response, response.Body)
	}
}

func TestManagementStrictJSONContracts(t *testing.T) {
	for _, endpoint := range []struct {
		name, method, path, valid string
		limit, oversize           int
	}{
		{"configuration", http.MethodPost, modelRouterValidationPath, `{"routes":[]}`, maxManagementRequestBytes, http.StatusRequestEntityTooLarge},
		{"preferences", http.MethodPut, modelRouterUsageBasePath + "/preferences", `{}`, maxManagementRequestBytes, http.StatusBadRequest},
		{"prices", http.MethodPut, modelRouterUsageBasePath + "/prices", `{"revision":0,"prices":{}}`, maxPriceRequestBytes, http.StatusBadRequest},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			for _, test := range []struct {
				name, body, message string
				status              int
			}{
				{"valid", endpoint.valid, "", http.StatusOK},
				{"whitespace", " \n" + endpoint.valid + "\t\r\n", "", http.StatusOK},
				{"null", "null", "", http.StatusOK},
				{"unknown", `{"unknown":1}`, `json: unknown field "unknown"`, http.StatusBadRequest},
				{"multiple", endpoint.valid + " {}", "multiple JSON values are not supported", http.StatusBadRequest},
				{"trailing", endpoint.valid + " x", "invalid character 'x' looking for beginning of value", http.StatusBadRequest},
				{"exact limit", endpoint.valid + strings.Repeat(" ", endpoint.limit-len(endpoint.valid)), "", http.StatusOK},
				{"one over", endpoint.valid + strings.Repeat(" ", endpoint.limit+1-len(endpoint.valid)), "", endpoint.oversize},
			} {
				t.Run(test.name, func(t *testing.T) {
					store := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db"))
					plugin := &modelRouterPlugin{store: store}
					response := handleModelRouterManagement(plugin, pluginapi.ManagementRequest{Method: endpoint.method, Path: endpoint.path, Body: []byte(test.body)})
					var body map[string]any
					if err := json.Unmarshal(response.Body, &body); err != nil {
						t.Fatal(err)
					}
					if response.StatusCode != test.status {
						t.Fatalf("status=%d body=%s want=%d", response.StatusCode, response.Body, test.status)
					}
					if test.status == http.StatusOK {
						return
					}
					if endpoint.name == "configuration" && body["valid"] != false {
						t.Fatalf("missing valid:false: %s", response.Body)
					}
					message := test.message
					code := "invalid_request"
					if test.name == "one over" {
						message = fmt.Sprintf("request exceeds %d bytes", endpoint.limit)
						if endpoint.name == "configuration" {
							message = "configuration exceeds the 1 MiB validation limit"
							code = "request_too_large"
						}
					}
					if body["error"] != code || body["message"] != message {
						t.Fatalf("envelope=%s want code=%q message=%q", response.Body, code, message)
					}
				})
			}
		})
	}
}
