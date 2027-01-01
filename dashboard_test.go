package main

import (
	"encoding/json"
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

const guarded = { alias:'mixed', strategy:'priority', cooldown_seconds:30, check_context_window:true,
  targets:[{model:'big',provider:'a',weight:1,max_context_tokens:9000,max_output_tokens:1000}] };
sandbox.state.routes=sandbox.readConfiguration({enabled:true,routes:[guarded]});
sandbox.state.priority='0';
const baseline=sandbox.configurationSnapshot();
const targets=sandbox.state.routes[0].targets;
const select=provider=>{
  targets[0]=sandbox.selectTarget(targets[0],JSON.stringify({model:'big',provider}));
};
select('b');
assert.deepEqual(JSON.parse(JSON.stringify(sandbox.serializeRoutes()[0].targets[0])),{model:'big',provider:'b',weight:1});
assert.match(sandbox.validateClient(sandbox.serializeRoutes())[0],/set limits/);
select('a');
assert.equal(sandbox.configurationSnapshot(),baseline);
sandbox.state.routes[0].alias='edited';
assert.equal(sandbox.validateClient(sandbox.serializeRoutes()).length,0);
assert.deepEqual(JSON.parse(JSON.stringify(sandbox.serializeRoutes())),[{...guarded,alias:'edited'}]);
sandbox.state.routes[0].alias='mixed';
targets[0].max_output_tokens=800;
assert.notEqual(sandbox.configurationSnapshot(),baseline);
select('b');
targets[0].weight='3';
select('a');
assert.equal(sandbox.serializeRoutes()[0].targets[0].weight,3);

for(const limits of [{max_context_tokens:0},{max_output_tokens:0},{max_context_tokens:0,max_output_tokens:0}]){
  const [route]=sandbox.readConfiguration({enabled:true,routes:[{alias:'plain',targets:[{model:'big',...limits}]}]});
  assert.equal('max_context_tokens' in route.targets[0]||'max_output_tokens' in route.targets[0],false);
}
for(const limits of [{max_context_tokens:9000},{max_context_tokens:0,max_output_tokens:1000},{max_context_tokens:2**53,max_output_tokens:1000}]){
  assert.throws(()=>sandbox.readConfiguration({enabled:true,routes:[{alias:'plain',targets:[{model:'big',...limits}]}]}),/safe integers/);
}

const pricingModels = new Set(sandbox.state.availableModels.flatMap(c => c.items.map(item => item.model)));
assert.deepEqual([...pricingModels].sort(), ['deepseek-v4.1-flash', 'gpt-5.4', 'legacy-compat']);

const alias = { alias: 'catalog-alias', strategy: 'priority', cooldown_seconds: 60,
  context_window: 1000000, supported_reasoning_levels: ['medium', 'high'], targets: [{ model: 'gpt-5.4', weight: 1 }] };
sandbox.state.routes = sandbox.readConfiguration({ enabled: true, routes: [alias] });
sandbox.state.priority = '0';
const readWire = () => JSON.parse(JSON.stringify(sandbox.serializeRoutes()[0]));
assert.deepEqual(readWire(), alias, 'the route editor must round-trip both optional fields');
const before = sandbox.configurationSnapshot();
const draft = sandbox.state.routes[0];
draft.context_window = '321000';
assert.notEqual(sandbox.configurationSnapshot(), before);
assert.deepEqual(readWire(), { ...alias, context_window: 321000 });
draft.context_window = '';
const { context_window, ...onlyEffort } = alias;
assert.deepEqual(readWire(), onlyEffort);
draft.context_window = '321000';
draft.supported_reasoning_levels = [];
const { supported_reasoning_levels, ...onlyWindow } = readWire();
assert.equal(supported_reasoning_levels, undefined);
assert.deepEqual(onlyWindow, { alias: alias.alias, strategy: alias.strategy, cooldown_seconds: 60, context_window: 321000, targets: alias.targets });
for (const invalid of ['-1', '1.5', '1e6', '9007199254740992']) {
  draft.context_window = invalid;
  assert.match(sandbox.validateClient(sandbox.serializeRoutes()).join(' '), /context window/i);
}
for (const effort of ['max', 'ultra']) {
  draft.supported_reasoning_levels = [effort];
  assert.match(sandbox.validateClient(sandbox.serializeRoutes()).join(' '), /custom max and ultra/);
  assert.deepEqual(readWire().supported_reasoning_levels, [effort], 'never silently remove a rejected selection');
}

sandbox.routeIndexFrom = () => 0;
sandbox.refreshDirty = () => {};
for (const initial of [['high','low'], ['high','minimal'], ['low','high'], ['max','high','low']]) {
  sandbox.state.routes = sandbox.readConfiguration({enabled:true,routes:[{...alias,supported_reasoning_levels:initial}]});
  const baseline = sandbox.configurationSnapshot();
  const choices = ['none','minimal','low','medium','high','xhigh','persistent'].map(effort => ({dataset:{catalogEffort:effort},checked:initial.includes(effort)}));
  const fieldset = {querySelectorAll:()=>choices};
  for (const box of choices) box.closest = selector => selector==='fieldset' ? fieldset : null;
  const toggle = (effort,checked) => {
    const box=choices.find(box=>box.dataset.catalogEffort===effort);
    box.checked=checked;
    sandbox.updateFromInput(box); // browsers emit both input and change
    sandbox.updateFromInput(box);
  };
  toggle('medium',true);
  toggle('medium',false);
  assert.deepEqual(readWire().supported_reasoning_levels,initial,'adding/removing Medium must preserve configured order');
  assert.equal(sandbox.configurationSnapshot(),baseline);
  toggle('high',false);
  toggle('high',true);
  assert.deepEqual(readWire().supported_reasoning_levels,initial,'deselecting/reselecting a configured level must restore its position');
  assert.equal(sandbox.configurationSnapshot(),baseline);
  assert.equal(readWire().catalogEffortOrder,undefined,'draft-only ordering must not be serialized');
  if (!initial.includes('max')) {
    toggle('high',false);
    sandbox.captureConfigurationBaseline();
    assert.equal(sandbox.state.routes[0].catalogEffortOrder,undefined,'a saved baseline ends the previous edit history');
    toggle('high',true);
    assert.deepEqual(readWire().supported_reasoning_levels,[...initial.filter(effort=>effort!=='high'),'high']);
  }
}

sandbox.state.routes = sandbox.readConfiguration({enabled:true,routes:[
  {...alias,alias:'edited',supported_reasoning_levels:['high','minimal']},
  {...alias,alias:'untouched',supported_reasoning_levels:['high','minimal']},
]});
sandbox.routeIndexFrom = target => target.routeIndex;
const toggles = sandbox.state.routes.map((route,routeIndex) => {
  const boxes = ['none','minimal','low','medium','high','xhigh','persistent'].map(effort => ({routeIndex,dataset:{catalogEffort:effort},checked:route.supported_reasoning_levels.includes(effort)}));
  const fieldset = {querySelectorAll:()=>boxes};
  boxes.forEach(box=>{box.closest=selector=>selector==='fieldset'?fieldset:null});
  return (effort,checked) => {const box=boxes.find(box=>box.dataset.catalogEffort===effort);box.checked=checked;sandbox.updateFromInput(box);};
});
// Both routes have history at submission; only one changes during the Save.
for (const toggle of toggles) {toggle('medium',true);toggle('medium',false);}
const submittedSnapshot = sandbox.configurationSnapshot();
const submittedEfforts = new Map(sandbox.state.routes.map(route=>[route,route.supported_reasoning_levels]));
toggles[0]('high',false);
sandbox.captureConfigurationBaseline(submittedSnapshot,submittedEfforts);
assert.deepEqual(JSON.parse(JSON.stringify(sandbox.state.routes[0].catalogEffortOrder??null)),['medium','high','minimal'],'a completed Save must retain the newer draft history');
assert.equal(sandbox.state.routes[1].catalogEffortOrder,undefined,'untouched routes must complete normal cleanup');
assert.notEqual(sandbox.configurationSnapshot(),sandbox.state.baselineSnapshot);
toggles[0]('high',true);
assert.deepEqual(JSON.parse(JSON.stringify(sandbox.serializeRoutes()[0].supported_reasoning_levels)),['high','minimal']);
assert.equal(sandbox.configurationSnapshot(),sandbox.state.baselineSnapshot,'dirty comparison must remain value-based after restoring selections');
`
	cmd := exec.Command(node, "-e", script)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node dashboard catalog check failed: %v\n%s", err, output)
	}
}

// This runs the shipped transport, using the plugin's actual registration as the host contract.
// Network I/O is captured so every pair (including reset and price sync) is safe to exercise.
func TestDashboardBridgeRegisteredRoutesAndGuards(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	routes, err := json.Marshal(modelRouterManagementRegistration().Routes)
	if err != nil {
		t.Fatal(err)
	}
	const script = `
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const vm = require('node:vm');
const source = readFileSync('dashboard/shared.js', 'utf8');
const routes = JSON.parse(process.argv[1]).map(r => ({method:r.Method, path:'/v0/management'+r.Path}));
const prefix = '/fixture-panel', api = prefix+'/api/v2/cpamp';
const discovery = api+'/v8/management/plugins', scope = api+'/v8/management/plugin-routes/model-router';
const originKey = 'unit-only-manager', digest = 'b'.repeat(64);
const registration = () => ({plugins_enabled:true, plugins:[{id:'model-router',registered:true,effective_enabled:true,
  fused:false,runtime_generation:7,artifact_sha256:digest,management_routes:structuredClone(routes)}]});
function transport({project = () => {}, hold, base = 'https://parent.example.invalid', marked = true, framed = true} = {}) {
  const marker = {localName:'script',type:'application/json',textContent:JSON.stringify({
    state:'verified_effective',revision:4,verifiedEffectiveControlBasePath:prefix}),
    getAttribute(name){return name==='type'?this.type:null}};
  const hostDocument = {
    getElementById:id => marked&&id==='cpamp-routing-context'?marker:null,
    querySelectorAll:s => marked&&s==='#cpamp-routing-context'?[marker]:[],
    querySelector:s => marked&&s.includes('cpamp-routing-context')?marker:null
  };
  const el = () => ({value:'', dataset:{},classList:{add(){},remove(){}},setAttribute(){},getAttribute(){return null}});
  const elements = new Map();
  const document = { getElementById(id){if(!elements.has(id))elements.set(id,el());return elements.get(id)},
    querySelectorAll(){return []},querySelector(){return null} };
  const entries = new Map([['cli-proxy-auth', JSON.stringify({state:{managementKey:originKey,rememberPassword:true,
    apiBase:base+api,sessionPanelBase:base+api,sessionMode:'manager_embedded'},version:0})]]);
  const store = m => ({getItem:key=>m.get(key)??null,setItem:(key,value)=>m.set(key,value),removeItem:key=>m.delete(key)});
  const location=new URL('/v0/resource/plugins/model-router/config',base), parent={document:hostDocument,location:new URL(prefix+'/console',base)};
  const records=[];
  let attempts=0;
  const root={document,location,origin:base,parent,top:parent,localStorage:store(entries),sessionStorage:store(new Map()),
    navigator:{userAgent:'test'},performance,URL,Headers,Response,AbortController,DOMException,TextEncoder,TextDecoder,
    matchMedia(){return {matches:false}},setTimeout,clearTimeout,atob,console:{info(){},warn(){},error(){}}};
  root.window=root.self=root;
  if(!framed)root.parent=root.top=root;
  root.fetch=async (url, options={}) => {
    attempts++;
    const path=new URL(url,base), headers=new Headers(options.headers);
    assert.ok(path.origin===base && path.pathname.startsWith(api+'/') && headers.get('authorization')==='Bearer '+originKey,
      'only the expected same-origin mock endpoint and synthetic Manager credential are permitted');
    assert.equal(options.credentials,'omit');
    assert.equal(options.redirect,'error');
    const event={path:path.pathname,query:path.search,options,headers};
    records.push(event);
    if(path.pathname===discovery){
      assert.equal(options.cache,'no-store');
      assert.ok(!headers.has('X-CPA-Plugin-Generation')&&!headers.has('X-CPA-Plugin-SHA256'));
      if(hold)await hold();
      const list=registration();project(list);return Response.json(list);
    }
    return Response.json({});
  };
  vm.createContext(root);vm.runInContext(source,root,{filename:'dashboard/shared.js'});
  return {request:(...args)=>root.requestManagementJSON(...args), mode:()=>root.inspectManagementContext().mode, records, attempts:()=>attempts};
}
const watchdog=setTimeout(()=>{console.error('transport checks stalled');process.exit(1)},8000);
(async()=>{
  const config='/v8/management/config/plugins/configs/model-router';
  for(const base of ['https://parent.example.invalid:8443','http://localhost:8080','http://127.0.0.1:8080','http://[::1]:8080']){
    const allowed=transport({base});
    await allowed.request(config);
    assert.deepEqual(allowed.records.map(r=>r.path),[api+config]);
  }
  for(const base of ['http://parent.example.invalid','http://panel.localhost','http://127.0.0.2']){
    const blocked=transport({base});
    await assert.rejects(()=>blocked.request(config),{bridgeCause:'invalid_context',message:/HTTPS/i});
    assert.equal(blocked.attempts(),0,'an insecure marked parent must not dispatch');
  }
  for(const mode of [{marked:false},{framed:false}]){
    const direct=transport({base:'http://parent.example.invalid',...mode});
    assert.equal(direct.mode(),'direct','the bridge origin rule must not block direct CPA');
  }
  const t=transport();
  assert.equal(routes.length,18);
  for(const {method,path} of routes){
    const query='?item=a%2Fb&item=a+b';
    const options={method,cache:'no-cache',headers:{'X-Fixture-Sentinel':'retained'}};
    if(method!=='GET')options.body='{}';
    await t.request(path+query,options);
    const last=t.records.at(-1);
    assert.equal(last.path,scope+path.slice('/v0/management'.length));
    assert.equal(last.query,query);
    assert.equal(last.options.method||'GET',method);
    assert.equal(last.options.body,options.body);
    assert.equal(last.options.cache,'no-cache');
    assert.equal(last.headers.get('X-Fixture-Sentinel'),'retained');
    assert.equal(last.headers.get('X-CPA-Plugin-Generation'),'7');
    assert.ok(last.headers.get('X-CPA-Plugin-SHA256')===digest);
  }
  assert.equal(t.records.filter(r=>r.path===discovery).length,1);
  const catalog='/v0/management/plugins/model-router/catalog';
  for(const project of [
    r=>r.plugins_enabled=false,r=>r.plugins.push({...r.plugins[0]}),r=>r.plugins[0].registered=false,
    r=>r.plugins[0].effective_enabled=false,r=>r.plugins[0].fused=true,r=>r.plugins[0].runtime_generation=0,
    r=>r.plugins[0].runtime_generation=Number.MAX_SAFE_INTEGER+1,r=>r.plugins[0].artifact_sha256='not-a-digest',
    r=>r.plugins[0].management_routes=[{method:'POST',path:catalog}],
    r=>r.plugins[0].management_routes=[{method:'GET',path:'/plugins/model-router/catalog'}],
  ]){
    const bad=transport({project});await assert.rejects(()=>bad.request(catalog));
    assert.equal(bad.attempts(),1,"only discovery may attempt transport");
    assert.equal(bad.records.filter(r=>r.path!==discovery).length,0);
  }
  const noDigest=transport({project:r=>delete r.plugins[0].artifact_sha256});
  await noDigest.request(catalog);
  assert.ok(!noDigest.records.at(-1).headers.has('X-CPA-Plugin-SHA256'));
  const count=t.attempts();
  for(const wrong of ['https://other.example.invalid'+catalog,'/v8/management/config/access/api-keys']){
    await assert.rejects(()=>t.request(wrong));
  }
  assert.equal(t.attempts(),count,'unrecognized logical destinations may not attempt transport');
  let started,release;
  const ready=new Promise(r=>started=r), resume=new Promise(r=>release=r);
  const parallel=transport({hold:async()=>{started();await resume}});
  const controller=new AbortController();
  const a=parallel.request(catalog,{signal:controller.signal});
  const b=parallel.request('/v0/management/plugins/model-router/activity');
  const cancelled=assert.rejects(a);
  await ready;controller.abort();release();
  await Promise.all([cancelled,b]);
  assert.deepEqual(parallel.records.map(r=>r.path),[discovery,scope+'/plugins/model-router/activity']);
})().catch(error=>{console.error(error);process.exitCode=1}).finally(()=>clearTimeout(watchdog));
`
	if output, err := exec.Command(node, "-e", script, string(routes)).CombinedOutput(); err != nil {
		t.Fatalf("dashboard bridge contract: %v\n%s", err, output)
	}
}
