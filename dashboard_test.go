package main

import (
	"errors"
	"io/fs"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestAssembleModelRouterDashboardEmbedsEveryAssetOnce(t *testing.T) {
	page, err := assembleModelRouterDashboard(dashboardSource)
	if err != nil {
		t.Fatalf("assemble dashboard: %v", err)
	}
	html := string(page)
	for _, marker := range []string{
		"<title>Model Router</title>",
		"id=\"configuration-panel\"",
		"id=\"usage-panel\"",
		"id=\"empty-template\"",
		"id=\"route-template\"",
		"id=\"target-template\"",
		"id=\"pricing-dialog\"",
		"id=\"reset-dialog\"",
		"function initializeConfigurationEvents()",
		"function initializeUsageEvents()",
		"function initializeUsageTableEvents()",
		"function initializeUsageChartEvents()",
		"function initializePricingEvents()",
		"function restoreRouteFocus(descriptor)",
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("assembled dashboard is missing %q", marker)
		}
	}
	for _, tag := range []string{"<style>", "</style>", "<script>", "</script>"} {
		if count := strings.Count(html, tag); count != 1 {
			t.Errorf("dashboard contains %d instances of %q, want 1", count, tag)
		}
	}
	for _, marker := range []string{"{{include", "<script src=", "<link rel=\"stylesheet\""} {
		if strings.Contains(html, marker) {
			t.Errorf("assembled dashboard contains unresolved or external asset marker %q", marker)
		}
	}

	err = fs.WalkDir(dashboardSource, "dashboard", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		content, err := fs.ReadFile(dashboardSource, path)
		if err != nil {
			return err
		}
		if count := strings.Count(html, string(content)); count != 1 {
			t.Errorf("embedded asset %q appears %d times in the dashboard, want 1", path, count)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk dashboard assets: %v", err)
	}
}

func TestAssembleModelRouterDashboardReportsInvalidAssets(t *testing.T) {
	tests := []struct {
		name string
		fs   fstest.MapFS
		want string
	}{
		{
			name: "missing asset",
			fs: fstest.MapFS{
				"dashboard.html": &fstest.MapFile{Data: []byte(`{{include "dashboard.css"}}`)},
			},
			want: `read dashboard asset "dashboard.css"`,
		},
		{
			name: "invalid template",
			fs: fstest.MapFS{
				"dashboard.html": &fstest.MapFile{Data: []byte(`{{if}}`)},
			},
			want: "parse dashboard shell",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := assembleModelRouterDashboard(test.fs)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("assemble error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestModelRouterManagementDashboardReportsAssemblyFailure(t *testing.T) {
	previous := configDashboardError
	configDashboardError = errors.New("test dashboard assembly failure")
	t.Cleanup(func() { configDashboardError = previous })

	response := handleModelRouterManagement(nil, pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   modelRouterDashboardPath,
	})
	if response.StatusCode != http.StatusInternalServerError || !strings.Contains(string(response.Body), "dashboard_render_failed") {
		t.Fatalf("dashboard assembly failure response = status %d, body %s", response.StatusCode, response.Body)
	}
}

func TestDashboardRouteTargetCatalogShowsOnlySpecificProvidersAndGroups(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

for (const file of [
  'dashboard/shared.js',
  'dashboard/configuration/tab.js',
  'dashboard/usage/tab.js',
  'dashboard/usage/tables.js',
  'dashboard/usage/charts.js',
  'dashboard/usage/pricing.js',
  'dashboard/activity/tab.js',
  'dashboard/app.js',
]) {
  new vm.Script(fs.readFileSync(file, 'utf8'), { filename: file });
}

const noopEl = {
  addEventListener() {},
  removeAttribute() {},
  setAttribute() {},
  dataset: {},
  textContent: '',
};
const sandbox = {
  state: {
    routes: [
      { alias: 'primary', targets: [] },
      { alias: 'backup-pool', targets: [] },
    ],
    availableModels: [],
    catalogIndex: { models: new Set(), compatibleModels: new Set() },
    catalogLoaded: false,
    catalogError: '',
  },
  routesEl: noopEl,
  modelStatusEl: noopEl,
  window: { matchMedia: () => ({ matches: false }) },
  document: { documentElement: { style: { setProperty() {} } } },
};
vm.createContext(sandbox);
vm.runInContext(fs.readFileSync('dashboard/configuration/tab.js', 'utf8'), sandbox, { filename: 'dashboard/configuration/tab.js' });

const categories = sandbox.normalizeModelCatalog({
  models: [
    { provider: 'openai-compatible-chutes', model: 'deepseek-v4.1-flash' },
    { provider: 'openai-compatible-chutes', model: 'deepseek-v4.1-flash' },
    { provider: 'openai-compatible-openrouter', model: 'deepseek-v4.1-flash' },
    { provider: 'codex', model: 'gpt-5.4' },
    { provider: 'openai-compatibility', model: 'legacy-compat' },
  ],
});
sandbox.state.availableModels = categories;
sandbox.state.catalogLoaded = true;

assert.deepEqual(JSON.parse(JSON.stringify(categories.map(c => c.label))), [
  'codex',
  'openai-compatible',
  'openai-compatible/chutes',
  'openai-compatible/openrouter',
]);

const choices = sandbox.targetChoices(sandbox.state.routes[0]);
assert.deepEqual(JSON.parse(JSON.stringify(choices.map(c => c.label))), [
  'Router groups',
  'codex',
  'openai-compatible',
  'openai-compatible/chutes',
  'openai-compatible/openrouter',
]);
assert.deepEqual(JSON.parse(JSON.stringify(choices[0].items)), [{ group: 'backup-pool' }]);

const allValues = choices.flatMap(c => c.items.map(item => JSON.stringify(item)));
assert.equal(new Set(allValues).size, allValues.length);
assert.equal(allValues.includes(JSON.stringify({ model: 'deepseek-v4.1-flash' })), false);
assert.equal(allValues.includes(JSON.stringify({ model: 'deepseek-v4.1-flash', family: 'openai-compatible' })), false);
assert.equal(allValues.includes(JSON.stringify({ model: 'deepseek-v4.1-flash', provider: 'openai-compatible-chutes' })), true);
assert.equal(allValues.includes(JSON.stringify({ model: 'deepseek-v4.1-flash', provider: 'openai-compatible-openrouter' })), true);

assert.equal(sandbox.targetLabel({ model: 'deepseek-v4.1-flash', provider: 'openai-compatible-chutes' }), 'openai-compatible/chutes/deepseek-v4.1-flash');
assert.equal(sandbox.targetLabel({ model: 'gpt-5.4', provider: 'codex' }), 'codex/gpt-5.4');

assert.equal(sandbox.isPreservedLegacySelector({ model: 'deepseek-v4.1-flash' }), true);
assert.equal(sandbox.isPreservedLegacySelector({ model: 'deepseek-v4.1-flash', family: 'openai-compatible' }), true);
assert.equal(sandbox.isPreservedLegacySelector({ model: 'gpt-5.4', family: 'openai-compatible' }), false);
assert.equal(sandbox.isPreservedLegacySelector({ model: 'missing-model' }), false);
assert.equal(sandbox.isPreservedLegacySelector({ model: 'primary' }), false);

sandbox.updateModelStatus();
assert.equal(sandbox.modelStatusEl.textContent, '4 provider models available');
assert.equal(sandbox.modelStatusEl.dataset.tone, 'ready');

const pricingModels = new Set(sandbox.state.availableModels.flatMap(c => c.items.map(item => item.model)));
assert.deepEqual([...pricingModels].sort(), ['deepseek-v4.1-flash', 'gpt-5.4', 'legacy-compat']);
`
	cmd := exec.Command(node, "-e", script)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node dashboard catalog check failed: %v\n%s", err, output)
	}
}
