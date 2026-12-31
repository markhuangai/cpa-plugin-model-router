'use strict';
const CONFIG_API='/v8/management/config/plugins/configs/model-router';
const VALIDATE_API='/v0/management/plugins/model-router/validate';
const CATALOG_API='/v0/management/plugins/model-router/catalog';
const ROUTE_ORDER_API='/v0/management/plugins/model-router/route-order';
const ACTIVITY_API='/v0/management/plugins/model-router/activity';
const USAGE_API='/v0/management/plugins/model-router/usage';
const ROUTER_FILTER_MODEL_PREFIX='model:';
const ROUTER_FILTER_ATTRIBUTION_PREFIX='attribution:';
const DEFAULT_HIDDEN_GROUP_COLUMNS=['provider','result','router_model','service_tier','source'];
const CPA_STORAGE_PREFIX='enc::v2::';
const CPA_LEGACY_STORAGE_PREFIX='enc::v1::';
const CPA_STORAGE_SALT='cli-proxy-api-webui::secure-storage';
const SESSION_KEY='cpa_model_router_key';
const REJECTED_KEY='cpa_model_router_rejected_key';
const REJECTED_AT='cpa_model_router_rejected_at';
const state={enabled:true,priority:'0',routes:[],availableModels:[],catalogIndex:{models:new Set(),compatibleModels:new Set()},catalogLoaded:false,catalogError:'',baselineSnapshot:null,dirty:false,busy:false};
const usageState={
  active:false,initializationPromise:null,preferencesLoaded:false,loading:false,generation:0,controller:null,timer:0,filterTimer:0,displayedRange:null,displayedFilterKey:'',pendingFullRefresh:false,preferenceTimer:0,preferenceSaveGeneration:0,preferenceSaveInFlight:false,preferenceSaveQueued:false,resizeTimer:0,
  overview:null,groupPage:null,requestPage:null,range:'24h',granularity:'hour',customFrom:'',customTo:'',attribution:'',routerModel:'',providerModel:'',source:'',serviceTier:'',result:'',pricingDialogGeneration:0,pricingWriteInFlight:null,
  group:{dimension:'router_model',sort:'total_tokens',order:'desc',offset:0,limit:50},
  request:{sort:'time',order:'desc',offset:0,limit:50},
  hiddenRequestColumns:new Set(),hiddenGroupColumns:new Set(DEFAULT_HIDDEN_GROUP_COLUMNS),hiddenTokenSeries:new Set(),zoom:{tokens:1,cost:1,efficiency:1},priceBook:null,priceDraft:null,pricingSettingsDirty:false,priceCollectionDirty:false
};
const requestColumns=[
  {key:'time',label:'Time',sort:'time',text:true},{key:'router_model',label:'Router model',sort:'router_model',text:true},{key:'provider_model',label:'Provider model',sort:'provider_model',text:true},
  {key:'provider',label:'Provider',text:true},{key:'source',label:'Source',sort:'source',text:true},{key:'service_tier',label:'Service tier',sort:'service_tier',text:true},
  {key:'result',label:'Result',sort:'result',text:true},{key:'latency',label:'Latency',sort:'latency'},{key:'ttft',label:'TTFT',sort:'ttft'},{key:'tps',label:'Tokens/sec',sort:'tps'},
  {key:'input_tokens',label:'Input'},{key:'output_tokens',label:'Output'},{key:'reasoning_tokens',label:'Reasoning'},{key:'cache_read_tokens',label:'Cache read'},
  {key:'cache_creation_tokens',label:'Cache write'},{key:'total_tokens',label:'Total tokens',sort:'total_tokens'},{key:'cost',label:'Cost',sort:'cost'},{key:'api_key',label:'API key',text:true}
];
const groupColumns=[
  {key:'key',label:'Group',sort:'key',text:true},{key:'router_model',label:'Router model',text:true},{key:'provider_model',label:'Provider model',text:true},
  {key:'provider',label:'Provider',text:true},{key:'source',label:'Source',text:true},{key:'service_tier',label:'Service tier',text:true},{key:'result',label:'Result',text:true},
  {key:'requests',label:'Requests',sort:'requests'},{key:'failed_requests',label:'Failed',sort:'failed_requests'},{key:'input_tokens',label:'Input',sort:'input_tokens'},
  {key:'output_tokens',label:'Output',sort:'output_tokens'},{key:'reasoning_tokens',label:'Reasoning'},{key:'cache_read_tokens',label:'Cache read'},
  {key:'cache_creation_tokens',label:'Cache write'},{key:'total_tokens',label:'Total tokens',sort:'total_tokens'},{key:'latency',label:'Avg latency',sort:'latency'},
  {key:'ttft',label:'Avg TTFT',sort:'ttft'},{key:'tps',label:'Avg tokens/sec',sort:'tps'},{key:'cost',label:'Cost',sort:'cost'}
];
const mastheadEl=document.getElementById('masthead');
const authDockEl=document.getElementById('auth-dock');
const keyEl=document.getElementById('management-key');
const connectEl=document.getElementById('connect');
const authNoteEl=document.getElementById('auth-note');
const workspaceEl=document.getElementById('workspace');
const migrationAlert=document.getElementById('migration-alert');
let migrationTimer,migrationCheck=0;
function showStorageStatus({message,locked,pending,recovery_id}){
  const recoveryID=locked&&typeof recovery_id==='string'?recovery_id:'';
  // Keep keyboard focus and a pending confirmation across status polls.
  if(!recoveryID||migrationAlert.dataset.recoveryId!==recoveryID){
    migrationAlert.textContent=message;
    migrationAlert.dataset.recoveryId=recoveryID;
    if(resetDialogEl.open&&resetDialogEl.dataset.recoveryId)resetDialogEl.close();
    if(recoveryID){
      const recover=document.createElement('button');
      recover.type='button';recover.id='migration-recover';recover.className='secondary';
      recover.textContent='Clean request data and recover';
      recover.addEventListener('click',()=>openResetDialog(recoveryID));
      migrationAlert.append(recover);
    }
  }
  document.getElementById('usage-reset').disabled=locked||pending;
  const wasLocked=workspaceEl.inert;
  workspaceEl.inert=locked;
  if(locked&&!wasLocked){
    pauseUsageForMigration();
    document.querySelectorAll('dialog[open]').forEach(dialog=>dialog.close());
    migrationAlert.scrollIntoView({block:'nearest'});
  }
  if(wasLocked&&!locked&&usageState.active)startUsageDashboard();
  clearTimeout(migrationTimer);
  if((locked||pending)&&!workspaceEl.hidden)migrationTimer=window.setTimeout(checkMigration,3000);
}
async function checkMigration(){
  const check=++migrationCheck;
  try{
    const status=await requestManagementJSON(USAGE_API+'/status',{cache:'no-store'});
    if(check!==migrationCheck)return;
    if(typeof status.locked!=='boolean'||typeof status.pending!=='boolean')throw new Error('Invalid storage status');
    showStorageStatus(status);
    if(!status.locked)resumeRouteOrderAfterMigration();
  }catch{
    if(check!==migrationCheck)return;
    showStorageStatus({message:'Unable to confirm storage status. Reconnecting…',locked:workspaceEl.inert,pending:true});
  }
}
const enabledEl=document.getElementById('plugin-enabled');
const priorityEl=document.getElementById('plugin-priority');
const saveStateEl=document.getElementById('save-state');
const routesEl=document.getElementById('routes');
const countEl=document.getElementById('route-count');
const modelStatusEl=document.getElementById('model-status');
const saveEl=document.getElementById('save');
const reloadEl=document.getElementById('reload');
const configurationActionsEl=document.getElementById('configuration-actions');
const configurationActionsBarEl=document.getElementById('configuration-actions-bar');
const addRouteEl=document.getElementById('add-route');
const toastEl=document.getElementById('toast');
const tabs=Array.from(document.querySelectorAll('[role="tab"]'));
const configurationPanelEl=document.getElementById('configuration-panel');
const usagePanelEl=document.getElementById('usage-panel');
const usageRangeEl=document.getElementById('usage-range');
const usageGranularityEl=document.getElementById('usage-granularity');
const usageRouterModelEl=document.getElementById('usage-router-model');
const usageProviderModelEl=document.getElementById('usage-provider-model');
const usageSourceEl=document.getElementById('usage-source');
const usageServiceTierEl=document.getElementById('usage-service-tier');
const usageResultEl=document.getElementById('usage-result');
const usageCustomRangeEl=document.getElementById('usage-custom-range');
const usageFromEl=document.getElementById('usage-from');
const usageToEl=document.getElementById('usage-to');
const usageStatusEl=document.getElementById('usage-status');
const usageLiveEl=document.getElementById('usage-live');
const usageRefreshEl=document.getElementById('usage-refresh');
const pricingDialogEl=document.getElementById('pricing-dialog');
const resetDialogEl=document.getElementById('reset-dialog');
const chartTooltipEl=document.getElementById('chart-tooltip');
let toastTimer=0;
let metricFitFrame=0;
let configurationActionsAnimation=null;
let configurationActionsAnimationTarget=false;
let configurationActionsResizeObserver=null;
const reducedMotionQuery=window.matchMedia('(prefers-reduced-motion: reduce)');

function safeLocalStorage(){try{return window.localStorage}catch(_error){return null}}
function safeSessionStorage(){try{return window.sessionStorage}catch(_error){return null}}
function readStorageText(storage,name){try{return String(storage&&storage.getItem(name)||'').trim()}catch(_error){return ''}}
function writeStorageText(storage,name,value){try{if(storage)storage.setItem(name,value)}catch(_error){}}
function removeStorageValue(storage,name){try{if(storage)storage.removeItem(name)}catch(_error){}}
function firstText(...values){
  for(const value of values){if(typeof value==='string'&&value.trim())return value.trim()}
  return '';
}
function parseStoredValue(value){
  if(!value)return null;
  try{return JSON.parse(value)}catch(_error){return value}
}
function decodeCPAStorage(value){
  if(!value||!value.startsWith('enc::'))return value;
  const legacy=value.startsWith(CPA_LEGACY_STORAGE_PREFIX);
  if(!legacy&&!value.startsWith(CPA_STORAGE_PREFIX))return '';
  try{
    const prefix=legacy?CPA_LEGACY_STORAGE_PREFIX:CPA_STORAGE_PREFIX;
    const data=Uint8Array.from(atob(value.slice(prefix.length)),character=>character.charCodeAt(0));
    const key=new TextEncoder().encode(CPA_STORAGE_SALT+'|'+window.location.host+(legacy?'|'+navigator.userAgent:''));
    const decoded=new Uint8Array(data.length);
    for(let index=0;index<data.length;index++)decoded[index]=data[index]^key[index%key.length];
    return new TextDecoder('utf-8',{fatal:true}).decode(decoded);
  }catch(_error){return ''}
}
function readCPAStorageValue(storage,name){
  const raw=readStorageText(storage,name);
  if(!raw)return null;
  const decoded=decodeCPAStorage(raw);
  if(raw.startsWith('enc::')){
    try{return JSON.parse(decoded)}catch(_error){return null}
  }
  return parseStoredValue(decoded);
}
function isManagerStore(record){
  const state=record?.state??record;
  return state?.sessionMode==='manager_embedded'||
    [state?.apiBase,state?.sessionPanelBase].some(base=>typeof base==='string'&&/\/api\/v2\/cpamp\/?$/.test(base));
}
function directKeyCandidates(){
  const session=safeSessionStorage(),local=safeLocalStorage();
  const stores=[local,session].map(storage=>({storage,record:readCPAStorageValue(storage,'cli-proxy-auth')}));
  const keyOf=record=>firstText(record?.state?.managementKey,record?.managementKey);
  const managerKeys=new Set(stores.filter(({record})=>isManagerStore(record)).map(({record})=>keyOf(record)));
  const safe=value=>{const key=firstText(value);return managerKeys.has(key)?'':key};
  // Loose legacy keys have no owner or audience; never revive them beside a Manager session.
  if(stores.some(({record})=>isManagerStore(record))){
    return [safe(keyEl.value),...stores.filter(({record})=>!isManagerStore(record)).map(({record})=>safe(keyOf(record)))];
  }
  const current=stores.find(({storage})=>readStorageText(storage,'cli-proxy-auth').startsWith(CPA_STORAGE_PREFIX));
  const stored=current?safe(keyOf(current.record)):firstText(
    safe(readCPAStorageValue(session,'managementKey')),safe(readCPAStorageValue(local,'managementKey')),
    safe(keyOf(stores[1].record)),safe(keyOf(stores[0].record))
  );
  return [safe(keyEl.value.trim()),stored,safe(readStorageText(session,SESSION_KEY))];
}
function recentRejectedManagementKey(){
  const storage=safeSessionStorage();
  const key=readStorageText(storage,REJECTED_KEY);
  if(!key)return '';
  const rejectedAt=Number(readStorageText(storage,REJECTED_AT)||0);
  if(!rejectedAt||Date.now()-rejectedAt>5*60*1000){
    removeStorageValue(storage,REJECTED_KEY);
    removeStorageValue(storage,REJECTED_AT);
    return '';
  }
  return key;
}
function showFallbackKeyInput(message='Enter the CPA management key for this browser session.'){
  authDockEl.hidden=false;
  mastheadEl.classList.add('needs-auth');
  setAuthNote(message);
}
function hideFallbackKeyInput(){
  authDockEl.hidden=true;
  mastheadEl.classList.remove('needs-auth');
}
function rejectManagementKey(key){
  const storage=safeSessionStorage();
  if(key){
    writeStorageText(storage,REJECTED_KEY,key);
    writeStorageText(storage,REJECTED_AT,String(Date.now()));
  }
  removeStorageValue(storage,SESSION_KEY);
  keyEl.value='';
  showFallbackKeyInput('The saved CPAMC management key was rejected. Enter the current key.');
}
function directManagementKey(){
  const [typed,...candidates]=directKeyCandidates();
  const rejected=recentRejectedManagementKey();
  const key=typed||candidates.find(value=>value&&value!==rejected)||'';
  if(key){
    keyEl.value=key;
    writeStorageText(safeSessionStorage(),SESSION_KEY,key);
    removeStorageValue(safeSessionStorage(),REJECTED_KEY);
    removeStorageValue(safeSessionStorage(),REJECTED_AT);
    hideFallbackKeyInput();
  }
  return key;
}
function applyHostTheme(){
  const root=document.documentElement;
  let theme='';
  try{
    if(window.parent&&window.parent!==window&&window.parent.document){
      const parentRoot=window.parent.document.documentElement;
      const attr=String(parentRoot.getAttribute('data-theme')||'').trim().toLowerCase();
      const cls=String(parentRoot.getAttribute('class')||'').toLowerCase();
      if(attr==='dark'||cls.includes('dark')||cls.includes('black'))theme='dark';
      else if(attr==='white'||cls.includes('white'))theme='white';
      else if(attr==='light'||cls.includes('light'))theme='light';
    }
  }catch(_error){}
  if(!theme){
    const prefersDark=(()=>{try{return matchMedia('(prefers-color-scheme: dark)').matches}catch(_error){return false}})();
    theme=prefersDark?'dark':'light';
  }
  root.dataset.hostTheme=theme;
  root.style.colorScheme=theme==='dark'?'dark':'light';
}
function observeHostTheme(){
  const refresh=()=>{applyHostTheme();renderUsageCharts()};
  try{matchMedia('(prefers-color-scheme: dark)').addEventListener('change',refresh)}catch(_error){}
  try{
    if(window.parent&&window.parent!==window&&window.parent.document){
      new MutationObserver(refresh).observe(window.parent.document.documentElement,{attributes:true,attributeFilter:['class','style','data-theme']});
    }
  }catch(_error){}
}
function setBusy(value){
  state.busy=value;
  connectEl.disabled=value||pinnedManagementContext?.mode==='blocked';
  saveEl.disabled=value;
  reloadEl.disabled=value;
  addRouteEl.disabled=value;
}
function showToast(message,tone='info'){
  window.clearTimeout(toastTimer);
  toastEl.textContent=message;
  toastEl.dataset.tone=tone;
  toastEl.classList.add('show');
  toastTimer=window.setTimeout(()=>toastEl.classList.remove('show'),4200);
}
function setAuthNote(message,tone='info'){
  authNoteEl.textContent=message;
  authNoteEl.dataset.tone=tone;
}
const PLUGIN_ROOT='/v0/management/plugins/model-router';
const PLUGIN_LIST='/v8/management/plugins';
const SCOPED_ROOT='/v8/management/plugin-routes/model-router';
const pluginMethods=new Map([
  ['GET',new Set(['catalog','route-order','activity','activity/detail','usage/status','usage/dashboard','usage/overview','usage/groups','usage/requests','usage/prices','usage/preferences'])],
  ['POST',new Set(['validate','usage/prices/sync','usage/reset','usage/recover'])],
  ['PUT',new Set(['route-order','usage/prices','usage/preferences'])]
]);
// CPAMP reserves both ancestors and descendants of each namespace. Descendants of listed roots are implicit.
const reservedPrefixes=['/.well-known','/favicon.ico','/apple-touch-icon.png','/assets','/health','/healthz','/keepalive','/management.html','/models','/setup','/status','/v0','/v1','/v1beta','/v8','/openai/v1','/backend-api/codex','/api/provider','/api/v2','/api/gateway','/callback','/anthropic/callback','/codex/callback','/antigravity/callback','/devin/callback','/usage-service','/internal'];
const reconnectMessage='Reopen Model Router from an updated CPAMP Full Web Manager with a verified routing context.';
const hostSessionMessage='Check your sign-in in CPAMP Full Web, then reopen Model Router.';
const registrationMessage='Check that Model Router is enabled and registered on CPA v8.1.29 or later, and that CPAMP supports plugin discovery and scoped routes. Then reload.';
const configBridgeMessage='Check CPAMP’s versioned configuration bridge and CPA v8.1.29 or later, then reload.';
let pinnedManagementContext=null,bridgeAuth=null,discoveryEntry=null;
let rejectedBridgeSession=false,authSequence=0,operationSequence=0,discoverySequence=0;
function validControlPrefix(path){
  if(typeof path!=='string'||path.length>128||!/^\/[A-Za-z0-9._~$&+,/:;=@-]+$/.test(path))return false;
  if(path.slice(1).split('/').some(segment=>!segment||segment==='.'||segment==='..'))return false;
  return !reservedPrefixes.some(value=>value===path||value.startsWith(path+'/')||path.startsWith(value+'/'));
}
function inspectManagementContext(){
  const origin=window.origin??window.location.origin;
  if(origin==='null')return {mode:'blocked'};
  const parent=window.parent;
  if(!parent||parent===window)return {mode:'direct'};
  let doc;
  try{doc=parent.document}catch(_error){return {mode:'direct'}}
  if(!doc)return {mode:'direct'};
  try{
    const marker=doc.getElementById('cpamp-routing-context');
    if(!marker)return {mode:'direct'};
    const loc=parent.location;
    if(loc.origin!==origin)return {mode:'blocked'};
    const loopbackHTTP=loc.protocol==='http:'&&['localhost','127.0.0.1','[::1]'].includes(loc.hostname);
    if(loc.protocol!=='https:'&&!loopbackHTTP){
      return {mode:'blocked',message:'Reopen Model Router from CPAMP Full Web over HTTPS. HTTP is allowed only on localhost, 127.0.0.1, or [::1].'};
    }
    if(marker.localName!=='script'||marker.getAttribute('type')!=='application/json'||
       doc.querySelectorAll('#cpamp-routing-context').length!==1)return {mode:'blocked'};
    const context=JSON.parse(marker.textContent),prefix=context?.verifiedEffectiveControlBasePath;
    if(context?.state!=='verified_effective'||!validControlPrefix(prefix)||
       !(loc.pathname===prefix||loc.pathname.startsWith(prefix+'/'))||
       !Number.isSafeInteger(context.revision)||context.revision<=0)return {mode:'blocked'};
    const base=prefix+'/api/v2/cpamp',host=parent.__CPAMP_PLUGIN_HOST__;
    const cookies=Boolean(doc.querySelector('meta[name="cpamp-edge-auth-same-origin-cookies"][content="true"]'));
    const result={mode:'bridge',base:origin+base,revision:context.revision,cookies,host};
    if(host===undefined)return result;
    // Only a registered, signed-in Full Web frame may use the parent's request API.
    const live=host?.version===1&&typeof host.request==='function'&&typeof host.getBridgeContext==='function'&&host.getBridgeContext(window);
    if(live?.version!==1||live.mode!=='full-web'||live.pluginId!=='model-router'||
       live.managementBase!==base+'/v8/management'||live.pluginConfigUrl!==base+CONFIG_API||
       live.pluginRouteBase!==base+SCOPED_ROOT||!Number.isSafeInteger(live.bridgeRevision)||live.bridgeRevision<=0||
       !Array.isArray(live.capabilities)||!['host-request','config','plugin-routes'].every(c=>live.capabilities.includes(c))){
      return {mode:'blocked',message:hostSessionMessage};
    }
    return {...result,live};
  }catch(_error){return {mode:'blocked'}}
}
function bridgeError(cause,message,status,persistent=false){
  return Object.assign(new Error(message),{bridgeCause:cause,status,persistent});
}
function showBridgeError(error){
  showFallbackKeyInput(error.message);
  setAuthNote(error.message,'error');
}
function safeHostVersion(value){
  return typeof value==='string'&&/^(?:v?\d{1,5}\.\d{1,5}\.\d{1,5}|dev|unknown)$/i.test(value)?value:null;
}
const omittedLogFields='control prefix, query values, credentials, headers, digests, versions of configuration, payloads, aliases, raw errors';
function traceFields(){
  return {mode:pinnedManagementContext?.mode??'direct',context_revision:pinnedManagementContext?.revision??null,
    auth_source:bridgeAuth?.source??(pinnedManagementContext?.mode==='direct'?'cpa':'none'),
    discovery_id:null,cache:'none',generation:null,digest_present:false,version_available:false,
    host_version:null,route_count:null,format:'unknown',attempt:1,status:null,omitted:omittedLogFields};
}
function requestTrace(namespace,fields){
  const start=performance.now();
  return (level,outcome,cause=null)=>console[level](namespace+' '+JSON.stringify({
    ...fields,elapsed_ms:Math.round(performance.now()-start),outcome,cause
  }));
}
function currentManagementContext(operation){
  if(pinnedManagementContext?.mode==='blocked')throw pinnedManagementContext.error;
  const next=inspectManagementContext(),previous=pinnedManagementContext;
  if(next.mode==='blocked'||previous&&(previous.mode!==next.mode||previous.base!==next.base||
     previous.revision!==next.revision||previous.cookies!==next.cookies||previous.host!==next.host)){
    const cause=previous?'context_changed':'invalid_context',error=bridgeError(cause,next.message??reconnectMessage,null,true);
    pinnedManagementContext={mode:'blocked',error};
    bridgeAuth=null;discoveryEntry=null;
    keyEl.value='';keyEl.hidden=true;keyEl.disabled=true;connectEl.disabled=true;
    document.getElementById('auth-title').textContent='Connection unavailable';
    showBridgeError(error);
    const record=requestTrace('model_router.bridge',{...traceFields(),operation_id:operation??++operationSequence,
      phase:'context',path:null,method:null,api:null});
    record('info','start');record('error',cause,cause);
    error.logged=true;
    throw error;
  }
  pinnedManagementContext=next;
  return next;
}
function assignBridgeAuth(key,source,explicit=false){
  if(!explicit&&key===(bridgeAuth?.key??'')&&source===(bridgeAuth?.source??'none'))return bridgeAuth;
  discoveryEntry=null;
  bridgeAuth=key?{key,source,epoch:++authSequence}:null;
  return bridgeAuth;
}
function isHostGenerationUpdate(previous,live){
  return live.bridgeRevision>previous.bridgeRevision&&live.runtimeGeneration!==previous.runtimeGeneration&&
    live.artifactSha256===previous.artifactSha256;
}
function activeBridgeAuth(context){
  if(context.host){
    if(rejectedBridgeSession)throw bridgeError('unauthorized',hostSessionMessage,401,true);
    const {live}=context;
    if(bridgeAuth?.live?.bridgeRevision!==live.bridgeRevision){
      // CPAMP publishes the new catalog before delivering the refresh reply.
      // Leave adoption to the shared discovery, and only for that one revision.
      if(bridgeAuth?.needsRefresh&&discoveryEntry&&isHostGenerationUpdate(bridgeAuth.live,live)){
        discoveryEntry.pendingRevision??=live.bridgeRevision;
        if(discoveryEntry.pendingRevision===live.bridgeRevision)return bridgeAuth;
      }
      discoveryEntry=null;
      bridgeAuth={source:'host',live,epoch:++authSequence};
    }
    return bridgeAuth;
  }
  if(bridgeAuth?.source==='manual')return bridgeAuth;
  let key='';
  if(!rejectedBridgeSession){
    const session=readCPAStorageValue(safeLocalStorage(),'cli-proxy-auth')?.state;
    if(session?.rememberPassword===true&&session.sessionMode==='manager_embedded'&&
       session.apiBase===context.base&&session.sessionPanelBase===context.base)key=firstText(session.managementKey);
  }
  return assignBridgeAuth(key,key?'remembered':'none');
}
function hasManagementAccess(){
  try{
    const context=currentManagementContext();
    return Boolean(context.mode==='bridge'?activeBridgeAuth(context):directManagementKey());
  }catch(error){if(error.bridgeCause)return false;throw error}
}
function initializeManagementTransport(){
  let context;
  try{context=currentManagementContext()}catch(error){if(error.bridgeCause)return;throw error}
  if(context.host){
    document.getElementById('auth-title').textContent='CPAMP Full Web session';
    keyEl.hidden=true;
    return loadConfiguration();
  }
  if(context.mode==='bridge'){
    document.getElementById('auth-title').textContent='CPAMP Manager credential';
    keyEl.placeholder='Enter the CPAMP Manager key';
    keyEl.autocomplete='off';
  }
  if(hasManagementAccess())loadConfiguration();
  else showFallbackKeyInput(context.mode==='bridge'?'Enter the CPAMP Manager key for this frame.':'CPAMC has no saved management key. Enter it for this browser session.');
}
function connectManagement(){
  if(!confirmConfigurationReload())return;
  let context;
  try{context=currentManagementContext()}catch(error){if(error.bridgeCause)return;throw error}
  if(context.mode==='bridge'&&!context.host&&keyEl.value.trim()){
    assignBridgeAuth(keyEl.value.trim(),'manual',true);
    keyEl.value='';
  }
  return loadConfiguration();
}
function checkBridgeAuth(auth,operation){
  const context=currentManagementContext(operation);
  if(activeBridgeAuth(context)!==auth)throw bridgeError('session_changed','The CPAMP Manager session changed. Reconnect and reload before continuing.');
  return context;
}
function checkBridgeGuard(auth,guard){
  if(guard&&((guard.epoch!==auth.epoch)||(guard.discovery_id!=null&&discoveryEntry?.id!==guard.discovery_id))){
    throw bridgeError('session_changed','The Manager session or Model Router registration changed. Reload and review your edits before saving.');
  }
}
function routeInfo(url,method){
  if(typeof url!=='string'||/[#\u0000-\u001f\u007f]/.test(url))return null;
  const path=url.split('?',1)[0];
  if(path===CONFIG_API&&['GET','PATCH','PUT'].includes(method))return {path,config:true,wire:url};
  if(!path.startsWith(PLUGIN_ROOT+'/')||!pluginMethods.get(method)?.has(path.slice(PLUGIN_ROOT.length+1)))return null;
  return {path,config:false,wire:SCOPED_ROOT+url.slice('/v0/management'.length)};
}
function strongConfigurationVersion(value){return typeof value==='string'&&/^"[a-f0-9]{64}"$/i.test(value)}
function copyResponseMetadata(response,meta,fields){
  meta.status=response.status;
  meta.version=response.headers.get('X-CPA-Version');
  meta.etag=response.headers.get('ETag');
  if(fields){
    fields.status=meta.status;fields.host_version=safeHostVersion(meta.version);
    fields.version_available=strongConfigurationVersion(meta.etag);
  }
}
async function readManagementResponse(response){
  const text=await response.text();
  if(!text)return {};
  let payload;
  try{payload=JSON.parse(text)}catch(_error){return {message:text}}
  // Once locked, only /usage/status may update the alert. Faster activity
  // polls must not clear a recovery confirmation or postpone that check.
  if(response.status===423&&!workspaceEl.inert&&['migration_locked','history_pending'].includes(payload?.error)){
    showStorageStatus({message:payload.message,locked:payload.error==='migration_locked',pending:true});
  }
  return payload;
}
function noteRouteOrderRejection(metadata,status,payload){
  if(!metadata.routeOrderDispatched)return;
  // A complete rejection is different from an interrupted or unusable reply.
  metadata.routeOrderRejected=(status>=400&&status<500&&status!==408)||
    (status===500&&payload?.error==='storage_error')||
    (status===503&&payload?.error==='storage_unavailable');
}
async function directRequest(url,key,options,metadata){
  const headers=Object.assign({Accept:'application/json'},options.headers||{});
  headers.Authorization='Bearer '+key;
  if(url===ROUTE_ORDER_API&&options.method==='PUT'){
    requireActiveSignal(options.signal);
    metadata.routeOrderDispatched=true;
  }
  const response=await fetch(url,{...options,headers});
  copyResponseMetadata(response,metadata);
  const payload=await readManagementResponse(response);
  noteRouteOrderRejection(metadata,response.status,payload);
  if(!response.ok){
    if(response.status===401)rejectManagementKey(key);
    throw Object.assign(new Error(payload?.message||payload?.error||('CPA returned HTTP '+response.status)),{status:response.status,code:payload?.error});
  }
  return payload;
}
function requireActiveSignal(signal){
  if(signal?.aborted)throw new DOMException('Request was cancelled.','AbortError');
}
function awaitRegistration(promise,signal){
  if(!signal)return promise;
  requireActiveSignal(signal);
  return new Promise((resolve,reject)=>{
    const abort=()=>reject(new DOMException('Request was cancelled.','AbortError'));
    signal.addEventListener('abort',abort,{once:true});
    promise.then(resolve,reject).finally(()=>signal.removeEventListener('abort',abort));
  });
}
function registrationOf(payload){
  const entries=Array.isArray(payload?.plugins)?payload.plugins.filter(item=>item?.id==='model-router'):[];
  const row=entries[0];
  if(payload?.plugins_enabled!==true||entries.length!==1||row.registered!==true||row.effective_enabled!==true||row.fused!==false){
    throw bridgeError('invalid_registration',registrationMessage,null,true);
  }
  return bridgeRegistration(row.runtime_generation,row.artifact_sha256,row.management_routes);
}
function bridgeRegistration(generation,digest,routes){
  if(!Number.isSafeInteger(generation)||generation<=0||!Array.isArray(routes)||
     (digest!==undefined&&(typeof digest!=='string'||!/^[a-f0-9]{64}$/i.test(digest)))){
    throw bridgeError('invalid_registration',registrationMessage,null,true);
  }
  return {generation,digest,routes:new Set(routes
    .filter(route=>typeof route?.path==='string'&&typeof route.method==='string')
    .map(route=>route.method+' '+route.path))};
}
function annotateIdentity(fields,registration){
  fields.generation=registration.generation;fields.digest_present=Boolean(registration.digest);
}
function failureLevel(error){
  return error.name==='AbortError'?'info':error.status===401||error.status===409||error.status===412||
    ['session_changed','missing_key','validation_rejected'].includes(error.bridgeCause)?'warn':'error';
}
function bridgeFailure(error,fields,record){
  const cause=error.bridgeCause??(error.name==='AbortError'?'cancelled':'request_failed');
  if(error.logged){record('info','not_completed',cause);return}
  record(failureLevel(error),cause,cause);
  error.logged=true;
  if(error.persistent)showBridgeError(error);
}
function checkBridgeSnapshot(auth,operation,signal,entry){
  requireActiveSignal(signal);
  const context=checkBridgeAuth(auth,operation);
  if(entry&&discoveryEntry!==entry)throw bridgeError('session_changed','Plugin registration changed during this request. Reload to check the result.');
  return context;
}
function isScopedMutation(fields){
  // Validation is a prerequisite for a later config write, not a completed mutation.
  return fields.phase==='scoped'&&fields.path!==VALIDATE_API&&['PUT','POST'].includes(fields.method);
}
function isRegistrationMismatch(cause){
  return cause==='plugin_generation_mismatch'||cause==='plugin_artifact_mismatch';
}
async function requestFromHost(host,wire,options,fields,headers){
  const {path,method}=fields;
  const request={target:path===CONFIG_API?'config':'route',method,headers:{},body:options.body,signal:options.signal};
  // CPAMP owns authentication, route identity, and the actual same-origin request.
  for(const name of ['Accept','Content-Type','If-Match']){
    if(headers.has(name))request.headers[name]=headers.get(name);
  }
  if(request.target==='route'){
    request.path=path;
    const query=wire.indexOf('?');
    if(query>=0)request.query=wire.slice(query+1);
  }
  const reply=await host.request(window,request);
  if(!Number.isInteger(reply?.status)||typeof reply.body!=='string')throw new Error('Invalid CPAMP response');
  const responseHeaders=new Headers(reply.headers);
  if(reply.etag)responseHeaders.set('ETag',reply.etag);
  return new Response(reply.body||null,{status:reply.status,headers:responseHeaders});
}
async function bridgeFetch(wire,auth,options,metadata,fields,entry){
  const checkSnapshot=(requiredEntry=entry)=>checkBridgeSnapshot(auth,fields.operation_id,options.signal,requiredEntry);
  const context=checkSnapshot(),registration=entry?.registration;
  const startupRoute=wire===PLUGIN_LIST||fields.path===CONFIG_API||fields.path===CATALOG_API;
  const headers=new Headers(options.headers);
  if(!headers.has('Accept'))headers.set('Accept','application/json');
  let response;
  if(fields.path===ROUTE_ORDER_API&&fields.method==='PUT')metadata.routeOrderDispatched=true;
  try{
    if(context.host){
      response=await requestFromHost(context.host,wire,options,fields,headers);
    }else{
      headers.set('Authorization','Bearer '+auth.key);
      headers.delete('X-CPA-Plugin-Generation');headers.delete('X-CPA-Plugin-SHA256');
      if(registration){
        headers.set('X-CPA-Plugin-Generation',String(registration.generation));
        if(registration.digest)headers.set('X-CPA-Plugin-SHA256',registration.digest);
      }
      // WebKit sends Origin: null on same-origin writes with no-referrer. Never send the dashboard path.
      response=await fetch(context.base+wire,{...options,method:fields.method,headers,mode:'same-origin',redirect:'error',
        credentials:context.cookies?'same-origin':'omit',referrerPolicy:fields.method==='GET'?'no-referrer':'strict-origin'});
    }
  }catch(error){
    checkSnapshot();
    if(context.host){
      if(fields.path===CONFIG_API&&fields.method!=='GET'){
        throw bridgeError('config_unavailable','CPAMP did not confirm the save. Copy your edits and reload to check the result.',null,true);
      }
      throw bridgeError('request_failed','The CPAMP portal could not complete the request. '+hostSessionMessage,null,startupRoute);
    }
    if(error.name==='AbortError')throw error;
    throw bridgeError('request_failed','The CPAMP bridge request failed. Check connectivity and the host bridge; redirects are not accepted.',null,startupRoute);
  }
  const status=response.status;
  const redirected=response.redirected||response.type==='opaqueredirect';
  const completedWrite=response.ok&&isScopedMutation(fields);
  const possibleRetry=registration&&fields.method==='GET'&&fields.attempt===1&&status===409;
  checkSnapshot(!redirected&&(completedWrite||possibleRetry)?null:entry);
  if(redirected)throw bridgeError('redirect_rejected',reconnectMessage,null,true);
  let payload;
  if(status!==401){
    try{payload=await readManagementResponse(response)}
    catch(error){
      checkSnapshot();
      copyResponseMetadata(response,metadata,fields);
      throw bridgeError('request_failed','The CPAMP response was interrupted. Reload to check the result.',status,startupRoute);
    }
  }
  const mismatch=registration&&status===409&&isRegistrationMismatch(payload?.error);
  // Refreshing discovery cannot undo an acknowledged mutation; an obsolete read may only recover from its exact identity mismatch.
  checkSnapshot(completedWrite||(possibleRetry&&mismatch)?null:entry);
  copyResponseMetadata(response,metadata,fields);
  noteRouteOrderRejection(metadata,status,payload);
  if(status===401){
    rejectedBridgeSession=true;assignBridgeAuth('','none');keyEl.value='';
    if(context.host)throw bridgeError('unauthorized',hostSessionMessage,401,true);
    throw bridgeError('unauthorized','The CPAMP Manager key was rejected. Enter the current Manager key to reconnect.',401,true);
  }
  if(response.ok)return payload;
  if(mismatch){
    throw bridgeError(payload.error,'The Model Router registration changed. Review the operation and submit it again if needed.',status);
  }
  if(wire===PLUGIN_LIST)throw bridgeError('discovery_unavailable',registrationMessage,status,true);
  if(fields.path===CONFIG_API&&![409,412].includes(status)){
    const recovery=status===403?
      'Check CPAMP Manager and edge access to the versioned configuration route, then reload.':
      status===400&&['invalid_body','invalid_config'].includes(payload?.error)?
        'CPA rejected the versioned configuration. Check the route settings, then reload.':configBridgeMessage;
    const guidance=fields.method==='GET'?recovery:'CPA did not confirm the save. Copy your edits. '+recovery;
    throw bridgeError('config_unavailable',guidance,status,true);
  }
  if(registration&&status===403){
    throw bridgeError('scoped_access_denied','Check CPAMP Manager and edge access to the scoped Model Router routes, then reload.',status,true);
  }
  if(registration&&status===400&&['missing_plugin_generation','invalid_plugin_generation','invalid_plugin_sha256'].includes(payload?.error)){
    throw bridgeError('identity_headers_rejected','Check that CPAMP forwards the Model Router registration headers, then reload.',status,true);
  }
  if(registration&&status===409&&['plugin_fused','plugin_route_owner_mismatch'].includes(payload?.error)){
    throw bridgeError('registration_unavailable',registrationMessage,status,true);
  }
  if(registration&&((status===404&&payload?.error==='plugin_route_not_found')||
      (fields.path===CATALOG_API&&[404,405,501].includes(status)))){
    throw bridgeError('route_not_registered',registrationMessage,status,true);
  }
  if(fields.path===CATALOG_API){
    if(status===503&&payload?.error==='catalog_unavailable'){
      throw bridgeError('host_error','CPA provider models are unavailable.',status);
    }
    throw bridgeError('catalog_bridge_unavailable','Check the CPAMP bridge’s access to the Model Router catalog route, then reload.',status,true);
  }
  if(status===409&&payload?.error==='revision_conflict'&&fields.method==='PUT'&&fields.path===ROUTE_ORDER_API){
    throw bridgeError('route_order_conflict','Another session changed the route display order.',status);
  }
  if(status===409&&payload?.error==='revision_conflict'&&
      (fields.method==='PUT'&&fields.path===USAGE_API+'/prices'||
       fields.method==='POST'&&fields.path===USAGE_API+'/prices/sync')){
    throw bridgeError('pricing_conflict','The price book revision changed. Reload prices before submitting again.',status);
  }
  if(fields.path===VALIDATE_API&&[400,413,422].includes(status))throw bridgeError('validation_rejected','CPA rejected route validation. Check your route settings before saving.',status);
  throw bridgeError(status===409||status===412?'conflict':'host_error','CPA returned HTTP '+status+'.',status);
}
// getBridgeContext reads CPAMP's cached catalog. Ask the parent to refresh it
// once per shared discovery, then trust only the newly verified frame context.
async function refreshHostRegistration(auth,entry,operation){
  const previous=auth.live,origin=window.location.origin,requestId='model-router-'+entry.id+'-'+Date.now();
  const revision=await new Promise(resolve=>{
    const timer=window.setTimeout(()=>finish(null),5000);
    function finish(value){
      window.clearTimeout(timer);
      window.removeEventListener('message',onResult);
      resolve(value);
    }
    function onResult({source,origin:sender,data}){
      if(source!==window.parent||sender!==origin||data?.type!=='cpamp:plugin-refresh-bridge-result'||
         data.version!==1||data.requestId!==requestId)return;
      finish(data.status==='updated'?data.bridge?.bridgeRevision:null);
    }
    window.addEventListener('message',onResult);
    try{
      window.parent.postMessage({type:'cpamp:plugin-refresh-bridge',version:1,requestId,
        observedGeneration:previous.runtimeGeneration},origin);
    }catch{finish(null)}
  });
  const {live}=currentManagementContext(operation);
  if(bridgeAuth!==auth||discoveryEntry!==entry)throw bridgeError('session_changed',hostSessionMessage);
  if(!isHostGenerationUpdate(previous,live)||revision!==live.bridgeRevision||
     (entry.pendingRevision!=null&&entry.pendingRevision!==revision)){
    throw bridgeError('registration_unavailable','Copy your edits, refresh CPAMP Full Web and reopen Model Router.',null,true);
  }
  auth.live=live;
  auth.needsRefresh=false;
  delete entry.pendingRevision;
}
function getDiscovery(auth,fields){
  if(discoveryEntry){
    fields.cache=discoveryEntry.registration?'hit':'shared';fields.discovery_id=discoveryEntry.id;
    return discoveryEntry;
  }
  const entry={id:++discoverySequence,registration:null};
  discoveryEntry=entry;fields.cache='miss';fields.discovery_id=entry.id;
  const details={...traceFields(),operation_id:fields.operation_id,phase:'discovery',path:PLUGIN_LIST,api:'v8',
    discovery_id:entry.id,cache:'miss',method:'GET',attempt:fields.attempt};
  const record=requestTrace('model_router.bridge',details);
  record('info','start');
  entry.promise=(async()=>{
    try{
      if(auth.needsRefresh)await refreshHostRegistration(auth,entry,details.operation_id);
      const live=auth.live;
      const registration=live?bridgeRegistration(live.runtimeGeneration,live.artifactSha256??undefined,live.managementRoutes):
        registrationOf(await bridgeFetch(PLUGIN_LIST,auth,{cache:'no-store'}, {},details,entry));
      checkBridgeSnapshot(auth,details.operation_id,undefined,entry);
      entry.registration=registration;
      annotateIdentity(details,entry.registration);
      details.route_count=entry.registration.routes.size;details.format='management_routes';
      record('info','success');
      return entry.registration;
    }catch(error){
      if(discoveryEntry===entry)discoveryEntry=null;
      bridgeFailure(error,details,record);
      throw error;
    }
  })();
  return entry;
}
async function requestBridge(route,auth,options,metadata,fields){
  for(let attempt=1;attempt<=2;attempt++){
    Object.assign(metadata,{status:null,etag:null,version:null,epoch:null,discovery_id:null});
    Object.assign(fields,{attempt,status:null,host_version:null,version_available:false,cache:'none',
      discovery_id:null,generation:null,digest_present:false});
    if(auth&&route&&!route.config){
      fields.discovery_id=discoveryEntry?.id??discoverySequence+1;
      fields.cache=discoveryEntry?(discoveryEntry.registration?'hit':'shared'):'miss';
      if(discoveryEntry?.registration)annotateIdentity(fields,discoveryEntry.registration);
    }
    const record=requestTrace('model_router.bridge',fields);
    record('info','start');
    let entry;
    const responseMetadata={};
    try{
      if(!auth)throw bridgeError('missing_key','Enter the CPAMP Manager key to connect.',null,true);
      if(!route)throw bridgeError('route_not_registered','This operation is not a Model Router management route.');
      checkBridgeAuth(auth,fields.operation_id);checkBridgeGuard(auth,metadata.guard);
      requireActiveSignal(options.signal);
      if(route.config&&fields.method!=='GET'&&!strongConfigurationVersion(new Headers(options.headers).get('If-Match'))){
        throw bridgeError('missing_version','A usable configuration version is required. Reload before saving.',null,true);
      }
      if(!route.config){
        entry=getDiscovery(auth,fields);
        const registration=await awaitRegistration(entry.promise,options.signal);
        requireActiveSignal(options.signal);
        checkBridgeAuth(auth,fields.operation_id);checkBridgeGuard(auth,metadata.guard);
        if(discoveryEntry!==entry)throw bridgeError('session_changed','Plugin registration changed. Retry with the current registration.');
        annotateIdentity(fields,registration);
        if(!registration.routes.has(fields.method+' '+route.path)){
          if(discoveryEntry===entry)discoveryEntry=null;
          throw bridgeError('route_not_registered',registrationMessage,null,true);
        }
      }
      const payload=await bridgeFetch(route.wire,auth,options,responseMetadata,fields,entry);
      // Requests already in flight must not accept a provisional revision.
      if(discoveryEntry?.pendingRevision)await awaitRegistration(discoveryEntry.promise,options.signal);
      checkBridgeSnapshot(auth,fields.operation_id,options.signal,isScopedMutation(fields)?null:entry);
      if(route.config&&fields.method!=='GET')discoveryEntry=null;
      Object.assign(metadata,responseMetadata,{epoch:auth.epoch,discovery_id:entry?.id??null});
      record('info','success');
      return payload;
    }catch(error){
      // Only cleanup reads retry their own timeout, not ordinary cancellation.
      if(metadata.routeOrderCleanupRead&&error.name==='AbortError'&&options.signal?.reason?.name==='TimeoutError'){
        error=options.signal.reason;
      }
      if(error.status!=null&&error.status===responseMetadata.status)Object.assign(metadata,responseMetadata);
      else if(responseMetadata.status!=null)Object.assign(fields,{status:null,host_version:null,version_available:false});
      const mismatch=entry&&isRegistrationMismatch(error.bridgeCause);
      const retry=mismatch&&fields.method==='GET'&&attempt===1;
      if(entry&&discoveryEntry===entry&&(mismatch||['registration_unavailable','route_not_registered'].includes(error.bridgeCause))){
        if(mismatch&&auth.live)auth.needsRefresh=true;
        discoveryEntry=null;
      }
      if(mismatch&&fields.method==='GET'&&!retry){
        error.persistent=true;
        error.message=registrationMessage;
      }
      if(metadata.phase==='save'&&error.bridgeCause==='conflict')record('info','not_completed','conflict');
      else {
        if(metadata.routeOrderCleanupRead&&retryableCleanupRead(error))error.persistent=false;
        bridgeFailure(error,fields,record);
      }
      if(!retry)throw error;
    }finally{
      if(responseMetadata.routeOrderDispatched){
        metadata.routeOrderDispatched=true;
        metadata.routeOrderRejected=responseMetadata.routeOrderRejected;
      }
      metadata.transport={discovery_id:fields.discovery_id,cache:fields.cache,generation:fields.generation,
        digest_present:fields.digest_present,attempt:fields.attempt};
    }
  }
}
async function requestManagementJSON(url,options={},metadata={}){
  const operation=Number.isSafeInteger(metadata.operation_id)&&metadata.operation_id>0?metadata.operation_id:++operationSequence;
  const context=currentManagementContext(operation);
  const method=String(options.method??'GET').toUpperCase(),route=routeInfo(url,method);
  const recovering=method==='POST'&&route?.path===USAGE_API+'/recover'&&migrationAlert.dataset.recoveryId;
  if(workspaceEl.inert&&method!=='GET'&&!recovering)throw Object.assign(new Error(migrationAlert.textContent),{status:423});
  if(context.mode==='direct'){
    if(!route)throw new Error('Unknown Model Router management route.');
    const key=directManagementKey();
    if(!key)throw Object.assign(new Error('Enter the CPA management key.'),{status:401});
    return directRequest(url,key,options,metadata);
  }
  const auth=activeBridgeAuth(context);
  const fields={...traceFields(),operation_id:operation,phase:route?.config?'config':'scoped',
    path:route?.path??null,api:'v8',method:['GET','PUT','PATCH','POST'].includes(method)?method:null};
  return requestBridge(route,auth,options,metadata,fields);
}
