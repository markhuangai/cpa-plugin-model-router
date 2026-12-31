function canonicalIntegerDraft(value){
  const raw=String(value===undefined||value===null?'':value);
  const trimmed=raw.trim();
  return /^-?\d+$/.test(trimmed)?{value:Number.parseInt(trimmed,10)}:{draft:raw};
}
function integerDraftValue(value){
  const draft=canonicalIntegerDraft(value);
  return Object.prototype.hasOwnProperty.call(draft,'value')?draft.value:Number.NaN;
}
function configurationAlias(route){return trimRouteAlias(String(route.alias??''))}
function configurationSnapshot(){
  return JSON.stringify({
    enabled:Boolean(state.enabled),
    priority:canonicalIntegerDraft(state.priority),
    routes:state.routes.map(route=>({
      alias:configurationAlias(route),
      strategy:String(route.strategy===undefined||route.strategy===null?'':route.strategy),
      cooldown_seconds:canonicalIntegerDraft(route.cooldown_seconds),
      context_window:canonicalIntegerDraft(route.context_window),
      supported_reasoning_levels:route.supported_reasoning_levels??[],
      check_context_window:Boolean(route.check_context_window),
      targets:(Array.isArray(route.targets)?route.targets:[]).map(target=>({
        ...targetSelector(target),
        ...targetLimits(target),
        weight:canonicalIntegerDraft(target.weight)
      }))
    }))
  });
}
function setConfigurationActionsAccessible(value){
  configurationActionsEl.inert=!value;
  configurationActionsEl.setAttribute('aria-hidden',String(!value));
  configurationActionsEl.querySelectorAll('button').forEach(button=>{
    if(value)button.removeAttribute('tabindex');
    else button.tabIndex=-1;
  });
}
function updateConfigurationActionsClearance(){
  const visible=!configurationActionsEl.hidden&&!configurationPanelEl.hidden&&!workspaceEl.hidden;
  const height=visible?Math.ceil(configurationActionsEl.getBoundingClientRect().height):0;
  document.documentElement.style.setProperty('--configuration-actions-clearance',height+'px');
}
function setConfigurationActionsVisible(value){
  setConfigurationActionsAccessible(value);
  if(configurationActionsAnimation&&configurationActionsAnimationTarget===value)return;
  if(!configurationActionsAnimation&&configurationActionsAnimationTarget===value&&configurationActionsEl.hidden===!value){
    updateConfigurationActionsClearance();
    return;
  }
  const wasHidden=configurationActionsEl.hidden;
  const currentStyle=wasHidden?null:getComputedStyle(configurationActionsEl);
  if(configurationActionsAnimation)configurationActionsAnimation.cancel();
  configurationActionsAnimation=null;
  configurationActionsAnimationTarget=value;
  if(value&&wasHidden)configurationActionsEl.hidden=false;
  if(typeof configurationActionsEl.animate!=='function'){
    configurationActionsEl.hidden=!value;
    updateConfigurationActionsClearance();
    return;
  }
  updateConfigurationActionsClearance();
  const reducedMotion=reducedMotionQuery.matches;
  const hiddenTransform=reducedMotion?'none':'translateY(18px)';
  const visibleTransform=reducedMotion?'none':'translateY(0)';
  const from=currentStyle
    ?{opacity:currentStyle.opacity,transform:reducedMotion?'none':currentStyle.transform}
    :(value?{opacity:0,transform:hiddenTransform}:{opacity:1,transform:visibleTransform});
  const to=value?{opacity:1,transform:visibleTransform}:{opacity:0,transform:hiddenTransform};
  const animation=configurationActionsEl.animate([from,to],{
    duration:value?280:220,
    easing:value?'cubic-bezier(.2,.8,.2,1)':'cubic-bezier(.4,0,1,1)',
    fill:'both'
  });
  configurationActionsAnimation=animation;
  animation.finished.then(()=>{
    if(configurationActionsAnimation!==animation)return;
    configurationActionsAnimation=null;
    animation.cancel();
    if(value===state.dirty){
      if(!value)configurationActionsEl.hidden=true;
      updateConfigurationActionsClearance();
      return;
    }
    setConfigurationActionsVisible(state.dirty);
  }).catch(()=>{});
}
function initializeConfigurationActions(){
  setConfigurationActionsAccessible(false);
  updateConfigurationActionsClearance();
  if(!window.ResizeObserver)return;
  configurationActionsResizeObserver=new ResizeObserver(updateConfigurationActionsClearance);
  configurationActionsResizeObserver.observe(configurationActionsBarEl);
}
function setDirty(value){
  state.dirty=value;
  saveStateEl.dataset.dirty=String(value);
  saveStateEl.textContent=value?'Unsaved changes':'Saved in CPA';
  setConfigurationActionsVisible(value);
}
function refreshDirty(){
  const value=state.baselineSnapshot!==null&&configurationSnapshot()!==state.baselineSnapshot;
  setDirty(value);
  return value;
}
function captureConfigurationBaseline(snapshot=configurationSnapshot(),submittedEfforts){
  state.routes.forEach(route=>{
    if(!submittedEfforts||submittedEfforts.get(route)===route.supported_reasoning_levels)delete route.catalogEffortOrder;
  });
  state.baselineSnapshot=snapshot;
  refreshDirty();
}
// Go strings.TrimSpace uses Unicode White_Space, not JavaScript trim (which removes U+FEFF).
function trimRouteAlias(alias){return alias.replace(/^\p{White_Space}+|\p{White_Space}+$/gu,'')}
function routeAliasKey(alias){
  // Go strings.ToLower maps one rune at a time, including U+0130 to i.
  return Array.from(trimRouteAlias(alias),letter=>letter==='\u0130'?'i':letter.toLowerCase()).join('');
}
function targetSelector(target){
  // Compare group identity separately; keep the loaded selector text for Save.
  if(target.group&&trimRouteAlias(target.group))return{group:target.group};
  const selector={model:String(target.model||'').trim()};
  if(target.provider?.trim())selector.provider=target.provider.trim();
  if(target.family?.trim())selector.family=target.family.trim();
  return selector;
}
function formatProviderName(provider){
  if(provider==='openai-compatibility')return 'openai-compatible';
  return provider.replace(/^openai-compatible-(.+)$/,'openai-compatible/$1');
}
function targetLabel(target){
  if(target.group)return target.group;
  if(target.family)return target.family+'/'+target.model;
  if(!target.provider)return target.model;
  return formatProviderName(target.provider)+'/'+target.model;
}
function normalizeModelCatalog(payload){
  if(!payload||!Array.isArray(payload.models))throw new Error('CPA returned an invalid model catalog.');
  const byProvider=new Map();
  const seenPairs=new Set();
  const models=new Set();
  const compatibleModels=new Set();
  for(const item of payload.models){
    if(typeof item?.model!=='string'||typeof item?.provider!=='string')continue;
    const model=item.model.trim(),provider=item.provider.trim();
    if(!model||!provider)continue;
    const pairKey=provider+'\u0000'+model;
    if(seenPairs.has(pairKey))continue;
    seenPairs.add(pairKey);
    const modelKey=baseModel(model);
    models.add(modelKey);
    if(provider==='openai-compatibility'||provider.startsWith('openai-compatible-'))compatibleModels.add(modelKey);
    const groupLabel=formatProviderName(provider);
    if(!byProvider.has(groupLabel))byProvider.set(groupLabel,[]);
    byProvider.get(groupLabel).push({model,provider});
  }
  state.catalogIndex={models,compatibleModels};
  return Array.from(byProvider.entries())
    .sort((left,right)=>left[0].localeCompare(right[0]))
    .map(([label,items])=>({
      label,
      items:items.sort((left,right)=>left.model.localeCompare(right.model))
    }));
}
function targetChoices(route){
  const groups=state.routes
    .filter(item=>item!==route)
    .map(item=>trimRouteAlias(configurationAlias(item)))
    .filter(Boolean)
    .map(group=>({group}));
  return [
    {label:'Router groups',items:groups},
    ...state.availableModels
  ];
}
function isPreservedLegacySelector(selection){
  if(!selection||selection.group||selection.provider||!selection.model||!state.catalogLoaded)return false;
  const key=baseModel(selection.model);
  if(selection.family==='openai-compatible')return state.catalogIndex.compatibleModels.has(key);
  if(selection.family)return false;
  const aliases=new Set(state.routes.map(item=>item.alias.trim().toLowerCase()));
  return state.catalogIndex.models.has(key)&&!aliases.has(key);
}
function updateModelStatus(){
  if(state.catalogError){
    modelStatusEl.textContent='Models unavailable';
    modelStatusEl.dataset.tone='error';
    modelStatusEl.title=state.catalogError;
  }else if(state.catalogLoaded){
    const total=state.availableModels.reduce((sum,category)=>sum+category.items.length,0);
    modelStatusEl.textContent=total+' '+(total===1?'provider model':'provider models')+' available';
    modelStatusEl.dataset.tone='ready';
    modelStatusEl.removeAttribute('title');
  }else{
    modelStatusEl.textContent='Loading CPA models…';
    modelStatusEl.dataset.tone='loading';
    modelStatusEl.removeAttribute('title');
  }
}
// Preserve API-configured limits when saving unrelated dashboard edits.
function targetLimits(target){
  // The API treats zero and an absent limit alike.
  const max_context_tokens=target.max_context_tokens??0,max_output_tokens=target.max_output_tokens??0;
  if(max_context_tokens===0&&max_output_tokens===0)return{};
  if(![max_context_tokens,max_output_tokens].every(limit=>Number.isSafeInteger(limit)&&limit>0)){
    throw new Error('Route token limits must be positive safe integers to edit this configuration.');
  }
  return{max_context_tokens,max_output_tokens};
}
function normalizeRoute(value,index){
  const route=value&&typeof value==='object'?value:{};
  const canonicalCooldown=Number.isInteger(route.cooldown_seconds)?route.cooldown_seconds:null;
  const legacyCooldown=Number.isInteger(route['cooldown-seconds'])?route['cooldown-seconds']:null;
  const cooldown=canonicalCooldown!==null?canonicalCooldown:(legacyCooldown!==null?legacyCooldown:60);
  const targets=Array.isArray(route.targets)?route.targets.map(target=>{
    const value=target&&typeof target==='object'?target:{};
    return{...targetSelector(value),...targetLimits(value),weight:String(Number.isInteger(value.weight)?value.weight:1)};
  }):(Array.isArray(route.models)?route.models.map(model=>({model:String(model||''),weight:'1'})):[]);
  return{
    alias:String(route.alias||('route-'+(index+1))),
    strategy:route.strategy==='round-robin'?'round-robin':'priority',
    cooldown_seconds:String(cooldown),
    context_window:String(route.context_window??''),
    supported_reasoning_levels:[...(route.supported_reasoning_levels??[])],
    check_context_window:route.check_context_window===true,
    targets
  };
}
let configETag='',configEpoch=null;
let legacyConfig=null;

function readConfiguration(config){
  const routes=config?.routes,legacy=config?.['model-routes'];
  const list=routes??legacy??[];
  if(typeof config?.enabled!=='boolean'||(config.priority!=null&&!Number.isSafeInteger(config.priority))||
     (routes!=null&&legacy!=null)||!Array.isArray(list)||
     list.some(route=>typeof route?.alias!=='string'||!route.alias.trim()||
       (route.context_window!=null&&(!Number.isSafeInteger(route.context_window)||route.context_window<=0))||
       (route.supported_reasoning_levels!=null&&(!Array.isArray(route.supported_reasoning_levels)||
         route.supported_reasoning_levels.some(effort=>typeof effort!=='string')))||
       !Array.isArray(route.targets??route.models)||!(route.targets??route.models).length)){
    throw new Error('CPA returned an invalid Model Router configuration. Check the plugin settings and reload.');
  }
  return list.map(normalizeRoute);
}

async function configurationRequest(operation,phase,url,method='GET',body,guard){
  const response={operation_id:operation,phase,guard};
  let missingVersion=false;
  const fields={...traceFields(),operation_id:operation,phase,method,path:url,
    api:pinnedManagementContext?.mode==='bridge'?'v8':url.split('/')[1],
    format:body?(legacyConfig?'model-routes':'routes'):'unknown',route_count:body?.routes.length??null,
    version_available:Boolean(configETag)};
  const record=requestTrace('model_router.config',fields);
  record('info','start');
  try{
    const headers={'Content-Type':'application/json'};
    if(phase==='save')headers['If-Match']=configETag;
    const payload=await requestManagementJSON(url,body?{method,headers,body:JSON.stringify(body)}:{},response);
    Object.assign(fields,response.transport,{host_version:safeHostVersion(response.version),status:response.status??null});
    let result=payload;
    if(phase==='load'){
      const routes=readConfiguration(payload);
      fields.format=Object.hasOwn(payload,'model-routes')?'model-routes':'routes';
      fields.route_count=routes.length;
      result={config:payload,routes};
    }else if(phase==='catalog'){
      result=normalizeModelCatalog(payload);
    }else if(phase==='validate'){
      if(payload?.valid!==true)throw new Error('CPA did not confirm route validation.');
      result={epoch:response.epoch,discovery_id:response.discovery_id};
    }else if(phase==='save'&&payload?.status!=='ok'){
      throw new Error('CPA did not confirm the save. Reload to check the configuration.');
    }
    if(url===CONFIG_API){
      configETag=strongConfigurationVersion(response.etag)?response.etag:'';
      configEpoch=response.epoch??null;
      fields.version_available=Boolean(configETag);
      if(!configETag){
        missingVersion=true;
        throw new Error('CPA did not return a usable configuration version. Check ETag forwarding and reload before saving again.');
      }
    }
    record('info','success');
    return result;
  }catch(error){
    const status=response.status??error.status;
    Object.assign(fields,response.transport,{status:status??null,host_version:safeHostVersion(response.version)});
    const conflict=phase==='save'&&(status===409||status===412);
    if(conflict||['context_changed','session_changed','unauthorized'].includes(error.bridgeCause)||
       phase==='save'&&(status===200||error.bridgeCause==='config_unavailable'))configETag='';
    const rejected=status===401||(phase==='validate'&&[400,413,422].includes(status));
    const cause=missingVersion?'missing_version':conflict?'conflict':rejected?'rejected':
      !status?'request_failed':status>=400?'host_error':'invalid_response';
    if(error.logged)record('info','not_completed',error.bridgeCause);
    else record(rejected||conflict||phase==='catalog'?'warn':'error',cause,cause);
    if(pinnedManagementContext?.mode==='bridge'&&!error.logged&&url===CONFIG_API&&!conflict){
      error.persistent=true;
      if(!missingVersion&&phase==='load')error.message=configBridgeMessage;
      showBridgeError(error);
    }
    if(conflict)throw new Error('CPA configuration changed. Copy your edits, discard and reload, then reapply them.');
    throw error;
  }
}

function confirmConfigurationReload(){
  return !state.busy&&(!state.dirty||window.confirm('Discard unsaved changes and reload from CPA?'));
}
async function loadConfiguration(){
  if(state.busy)return;
  const operation=++operationSequence;
  setBusy(true);
  setAuthNote('Loading configuration…');
  state.availableModels=[];
  state.catalogIndex={models:new Set(),compatibleModels:new Set()};
  state.catalogLoaded=false;
  state.catalogError='';
  updateModelStatus();
  try{
    await routeOrderState.writing;
    await routeOrderState.reopening;
    configETag='';
    const [configResult,catalogResult]=await Promise.allSettled([
      configurationRequest(operation,'load',CONFIG_API),
      configurationRequest(operation,'catalog',CATALOG_API)
    ]);
    const failures=[configResult,catalogResult].filter(result=>result.status==='rejected').map(result=>result.reason);
    const gateError=failures.find(error=>error.persistent);
    if(gateError)throw gateError;
    if(configResult.status==='rejected')throw configResult.reason;
    if(catalogResult.status==='rejected'&&catalogResult.reason.bridgeCause==='session_changed')throw catalogResult.reason;
    await loadRouteOrder();
    const confirmSession=()=>{
      const context=currentManagementContext(operation);
      if(!configETag||(context.mode==='bridge'&&activeBridgeAuth(context)?.epoch!==configEpoch)){
        throw new Error('The management session changed. Reconnect and reload the configuration.');
      }
      return context;
    };
    let context=confirmSession();
    const {config,routes}=configResult.value;
    legacyConfig=Object.hasOwn(config,'model-routes')?config:null;
    state.enabled=config.enabled;
    state.priority=String(config.priority??0);
    noteSavedRoutes(routes);
    state.routes=routes;
    if(catalogResult.status==='fulfilled'){
      state.availableModels=catalogResult.value;
      state.catalogLoaded=true;
    }else state.catalogError=catalogResult.reason.message||'CPA models could not be loaded.';
    enabledEl.checked=state.enabled;
    priorityEl.value=state.priority;
    updateModelStatus();
    renderRoutes();
    workspaceEl.hidden=false;
    if(migrationAlert.textContent||routeOrderState.migrationBlocked){
      workspaceEl.inert=true;
      await checkMigration();
      await routeOrderState.reopening;
      context=confirmSession();
    }
    captureConfigurationBaseline();
    hideFallbackKeyInput();
    setAuthNote(context.mode==='bridge'?'Connected with the CPAMP Manager session.':'Connected with the CPAMC session.');
    if(state.catalogError)showToast('Configuration loaded, but CPA models are unavailable. '+state.catalogError,'error');
  }catch(error){
    configETag='';configEpoch=null;
    refreshDirty();
    if(pinnedManagementContext?.mode!=='direct')showBridgeError(error);
    else {
      if(error.status===401)showFallbackKeyInput(error.message);
      setAuthNote(error.message,'error');
    }
    showToast(error.message,'error');
  }finally{setBusy(false)}
}
function createTargetRow(target,targetIndex,targetCount,weighted,choices){
  const row=document.getElementById('target-template').content.firstElementChild.cloneNode(true);
  row.dataset.targetIndex=String(targetIndex);
  row.dataset.weighted=String(weighted);
  row.querySelector('.target-number').textContent=String(targetIndex+1);
  const weight=row.querySelector('[data-target-field="weight"]');
  weight.value=target.weight;
  weight.setAttribute('aria-label','Round-robin weight for target '+(targetIndex+1));
  weight.hidden=!weighted;
  row.querySelector('.target-weight').hidden=!weighted;
  updateTargetOptions(row,target,choices);
  row.querySelector('[data-action="target-up"]').disabled=targetIndex===0;
  row.querySelector('[data-action="target-down"]').disabled=targetIndex===targetCount-1;
  return row;
}
function updateTargetOptions(row,target,choices){
  const select=row.querySelector('[data-target-field="model"]');
  const selection=targetSelector(target);
  const model=selection.model||selection.group;
  const groupAlias=selection.group&&trimRouteAlias(selection.group);
  const groupChoice=groupAlias&&choices[0]?.items.find(item=>item.group&&trimRouteAlias(item.group)===groupAlias);
  const selectedValue=JSON.stringify(groupChoice||selection);
  select.replaceChildren();
  select.removeAttribute('title');
  delete row.dataset.modelAvailability;
  const placeholder=document.createElement('option');
  placeholder.value='';
  placeholder.textContent='Select a provider model or group';
  placeholder.disabled=true;
  placeholder.selected=!model;
  select.appendChild(placeholder);
  const available=choices.some(category=>category.items.some(item=>JSON.stringify(item)===selectedValue));
  if(model&&!available){
    if(isPreservedLegacySelector(selection)){
      const preserved=document.createElement('option');
      preserved.value=selectedValue;
      preserved.textContent=targetLabel(selection)+(selection.family?' (provider family)':' (CPA-managed)');
      preserved.disabled=true;
      select.appendChild(preserved);
      select.title='Saved selector preserved from configuration. Pick a specific provider or group to replace it.';
    }else{
      const unavailable=document.createElement('option');
      unavailable.value=selectedValue;
      unavailable.textContent=targetLabel(selection)+' (unavailable)';
      unavailable.disabled=true;
      select.appendChild(unavailable);
      select.title='Choose another target to replace this saved selection.';
      row.dataset.modelAvailability='unavailable';
    }
  }
  for(const category of choices){
    if(category.items.length===0)continue;
    const group=document.createElement('optgroup');
    group.label=category.label;
    for(const item of category.items){
      const option=document.createElement('option');
      option.value=JSON.stringify(item);
      option.textContent=targetLabel(item);
      group.appendChild(option);
    }
    select.appendChild(group);
  }
  if(model)select.value=selectedValue;
  select.disabled=!choices.some(category=>category.items.length>0);
}
function updateRouteSummary(card,route){
  if(!card||!route)return;
  card.querySelector('.route-summary-alias').textContent=route.alias.trim()||'Unnamed alias';
  card.querySelector('.route-summary-count').textContent=route.targets.length+(route.targets.length===1?' target':' targets');
  const weighted=route.strategy==='round-robin';
  card.querySelector('.route-strategy-pill').textContent=weighted?'Round robin':'Priority';
  const cooldownNum=integerDraftValue(route.cooldown_seconds);
  const cooldownDisplay=Number.isInteger(cooldownNum)&&cooldownNum>=0?(cooldownNum===0?60:cooldownNum)+'s cooldown':'Cooldown';
  card.querySelector('.route-cooldown-pill').textContent=cooldownDisplay;
  const preview=card.querySelector('.route-summary-preview');
  const validTargets=route.targets.filter(target=>target.group?.trim()||target.model?.trim());
  if(!validTargets.length){
    preview.replaceChildren();
    preview.hidden=true;
    return;
  }
  const fragment=document.createDocumentFragment();
  const limit=3;
  validTargets.slice(0,limit).forEach((target,index)=>{
    if(index>0){
      const sep=document.createElement('span');
      sep.className='route-preview-sep';
      sep.textContent=weighted?'·':'→';
      fragment.appendChild(sep);
    }
    const chip=document.createElement('span');
    chip.className='route-preview-chip'+(target.group?.trim()?' is-group':'');
    const weightNum=integerDraftValue(target.weight);
    const prefix=weighted&&Number.isInteger(weightNum)&&weightNum>1?weightNum+'× ':'';
    chip.textContent=prefix+targetLabel(targetSelector(target));
    fragment.appendChild(chip);
  });
  if(validTargets.length>limit){
    const more=document.createElement('span');
    more.className='route-preview-more';
    more.textContent='+'+(validTargets.length-limit)+' more';
    fragment.appendChild(more);
  }
  preview.replaceChildren(fragment);
  preview.hidden=false;
}
function refreshTargetOptions(){
  routeCardsInOrder().forEach(card=>{
    const route=state.routes[routeIndexFrom(card)];
    const choices=targetChoices(route);
    targetRowsInOrder(card).forEach((row,targetIndex)=>updateTargetOptions(row,route.targets[targetIndex],choices));
  });
}
function createRouteCard(route,index){
  const card=document.getElementById('route-template').content.firstElementChild.cloneNode(true);
  card.dataset.index=String(index);
  const disclosure=card.querySelector('details');
  disclosure.open=Boolean(route.expanded);
  disclosure.addEventListener('toggle',()=>{
    if(disclosure.isConnected)route.expanded=disclosure.open;
  });
  card.querySelector('[data-field="alias"]').value=route.alias;
  card.querySelector('[data-field="strategy"]').value=route.strategy;
  card.querySelector('[data-field="cooldown_seconds"]').value=route.cooldown_seconds;
  card.querySelector('[data-field="context_window"]').value=route.context_window;
  card.querySelectorAll('[data-catalog-effort]').forEach(box=>{
    box.checked=route.supported_reasoning_levels.includes(box.dataset.catalogEffort);
  });
  const weighted=route.strategy==='round-robin';
  card.querySelector('[data-target-help]').hidden=!weighted;
  updateRouteSummary(card,route);
  const targetList=card.querySelector('.target-list');
  if(route.targets.length===0){
    const empty=document.createElement('div');
    empty.className='target-empty';
    empty.textContent='A route needs at least one model target.';
    targetList.appendChild(empty);
  }else{
    const choices=targetChoices(route);
    route.targets.forEach((target,targetIndex)=>targetList.appendChild(createTargetRow(target,targetIndex,route.targets.length,weighted,choices)));
  }
  return card;
}
function routeCardsInOrder(){return Array.from(routesEl.children).filter(child=>child.classList&&child.classList.contains('route-card'))}
function targetRowsInOrder(card){return card?Array.from(card.querySelectorAll('.target-row')):[]}
// Reordering swaps the live nodes instead of rebuilding the table. replaceChildren()
// removes the control that triggered the reorder, and a browser drops focus and resets
// the page scroll when the focused element is removed.
function swapNodes(nodes,index,next){
  const node=nodes[index],reference=nodes[next];
  if(!node||!reference)return false;
  if(next>index)reference.after(node);else reference.before(node);
  return true;
}
function renumberTargetRows(card){
  const rows=targetRowsInOrder(card);
  rows.forEach((row,rowIndex)=>{
    row.dataset.targetIndex=String(rowIndex);
    row.querySelector('.target-number').textContent=String(rowIndex+1);
    row.querySelector('[data-action="target-up"]').disabled=rowIndex===0;
    row.querySelector('[data-action="target-down"]').disabled=rowIndex===rows.length-1;
    const weight=row.querySelector('[data-target-field="weight"]');
    if(weight)weight.setAttribute('aria-label','Round-robin weight for target '+(rowIndex+1));
  });
}
function describeRouteControl(element){
  if(!element||typeof element.closest!=='function'||!routesEl.contains(element))return null;
  const control=element.closest('button[data-action], [data-field], [data-catalog-effort], .route-summary');
  if(!control)return null;
  const card=control.closest('.route-card');
  const row=control.closest('.target-row');
  const {action,field,catalogEffort}=control.dataset;
  const selector=action?'button[data-action="'+action+'"]':field?'[data-field="'+field+'"]':
    catalogEffort?'[data-catalog-effort="'+catalogEffort+'"]':'.route-summary';
  return{action,selector,routeIndex:card?Number.parseInt(card.dataset.index,10):-1,targetIndex:row?Number.parseInt(row.dataset.targetIndex,10):-1};
}
function restoreRouteFocus(descriptor){
  // Destructive controls are skipped: the row they belonged to no longer exists, and
  // focusing a different Remove button would let the next Enter key delete that row.
  if(!descriptor||descriptor.action?.startsWith('remove'))return;
  const card=descriptor.routeIndex>=0?routesEl.querySelector('.route-card[data-index="'+descriptor.routeIndex+'"]'):null;
  if(!card)return;
  let scope=card;
  if(descriptor.targetIndex>=0){
    const row=targetRowsInOrder(card).find(candidate=>candidate.dataset.targetIndex===String(descriptor.targetIndex));
    if(row)scope=row;
  }
  const control=scope.querySelector(descriptor.selector);
  if(control&&!control.disabled)control.focus({preventScroll:true});
}
function keepRouteControlFocus(node,action){
  if(!node||!action)return;
  // Re-inserting a node blurs it, so focus is restored explicitly. When the arrow that
  // triggered the move is disabled at either end of the list, focus moves to the arrow
  // still enabled in the same row. Remove buttons are never focused.
  const candidates=Array.from(node.querySelectorAll('button[data-action]')).filter(button=>!button.disabled&&!button.dataset.action.startsWith('remove'));
  const target=candidates.find(button=>button.dataset.action===action)||candidates[0];
  if(target)target.focus({preventScroll:true});
}
function renderRoutes(){
  // Rows are still rebuilt when a route or target is added or removed, so the scroll
  // offset and the focused control are restored around the rebuild.
  const preserve=!configurationPanelEl.hidden;
  const scrollX=window.scrollX,scrollY=window.scrollY;
  const focus=preserve?describeRouteControl(document.activeElement):null;
  routesEl.replaceChildren();
  countEl.textContent=state.routes.length+' '+(state.routes.length===1?'route':'routes');
  updateModelStatus();
  if(state.routes.length===0){
    routesEl.appendChild(document.getElementById('empty-template').content.cloneNode(true));
  }else{
    displayRouteIndices().forEach(index=>routesEl.appendChild(createRouteCard(state.routes[index],index)));
    updateRouteOrderControls();
  }
  if(preserve){
    restoreRouteFocus(focus);
    window.scrollTo(scrollX,scrollY);
  }
}
function newRoute(){return{alias:'route-'+(state.routes.length+1),strategy:'priority',cooldown_seconds:'60',context_window:'',supported_reasoning_levels:[],targets:[{model:'',weight:'1'}],expanded:true}}
function addRoute(){
  state.routes.push(newRoute());
  renderRoutes();
  refreshDirty();
  routesEl.lastElementChild.querySelector('[data-field="alias"]').focus();
}
function routeIndexFrom(target){
  const card=target.closest('.route-card');
  return card?Number.parseInt(card.dataset.index,10):-1;
}
function moveTarget(routeIndex,targetIndex,delta,action){
  const route=state.routes[routeIndex];
  if(!route)return;
  const targets=route.targets;
  const next=targetIndex+delta;
  if(next<0||next>=targets.length)return;
  const moved=targets.splice(targetIndex,1)[0];
  targets.splice(next,0,moved);
  const card=routesEl.querySelector('.route-card[data-index="'+routeIndex+'"]');
  const rows=targetRowsInOrder(card),row=rows[targetIndex];
  if(swapNodes(rows,targetIndex,next)){renumberTargetRows(card);updateRouteSummary(card,route);keepRouteControlFocus(row,action)}
  else renderRoutes();
  refreshDirty();
}
function selectTarget(current,value){
  const selector=targetSelector(JSON.parse(value));
  const next={...selector,weight:current.weight};
  // Keep the saved selector with its row, even across reordering and rerenders.
  const saved=current.savedTarget??current;
  if(saved.max_context_tokens==null)return next;
  if(JSON.stringify(selector)===JSON.stringify(targetSelector(saved))){
    return{...next,...targetLimits(saved)};
  }
  return{...next,savedTarget:saved};
}
function updateFromInput(target){
  const index=routeIndexFrom(target);
  if(index<0||!state.routes[index])return;
  const route=state.routes[index];
  const targetRow=target.closest('.target-row');
  if(targetRow&&target.dataset.targetField){
    const targetIndex=Number.parseInt(targetRow.dataset.targetIndex,10);
    if(targetIndex>=0&&target.dataset.targetField==='model'&&target.value){
      route.targets[targetIndex]=selectTarget(route.targets[targetIndex],target.value);
      delete targetRow.dataset.modelAvailability;
      target.removeAttribute('title');
    }else if(targetIndex>=0&&target.dataset.targetField==='weight'){
      route.targets[targetIndex].weight=target.value;
    }
  }else if(target.dataset.catalogEffort){
    const choices=Array.from(target.closest('fieldset').querySelectorAll('[data-catalog-effort]'),box=>box.dataset.catalogEffort);
    // Keep a draft's configured positions, even while a level is unchecked.
    // New selections use template positions without reordering existing ones.
    const order=route.catalogEffortOrder??=[...route.supported_reasoning_levels];
    const selected=new Set(route.supported_reasoning_levels);
    const effort=target.dataset.catalogEffort;
    if(target.checked){
      if(!order.includes(effort)){
        const before=order.findIndex(value=>choices.indexOf(value)>choices.indexOf(effort));
        order.splice(before<0?order.length:before,0,effort);
      }
      selected.add(effort);
    }else selected.delete(effort);
    // Externally loaded unsupported values remain until explicitly removed.
    route.supported_reasoning_levels=order.filter(value=>selected.has(value));
  }else if(target.dataset.field)route[target.dataset.field]=target.value;
  const card=target.closest('.route-card');
  if(card)updateRouteSummary(card,route);
  if(target.dataset.field==='strategy')renderRoutes();
  refreshDirty();
}
routesEl.addEventListener('input',event=>updateFromInput(event.target));
routesEl.addEventListener('change',event=>{
  updateFromInput(event.target);
  if(event.target.dataset.field==='alias')refreshTargetOptions();
});
routesEl.addEventListener('click',event=>{
  const button=event.target.closest('button[data-action]');
  if(!button)return;
  const action=button.dataset.action;
  if(action==='add-route'){addRoute();return}
  const index=routeIndexFrom(button);
  if(index<0)return;
  if(action==='up')moveRouteByKey(index,-1);
  if(action==='down')moveRouteByKey(index,1);
  if(action==='remove'){state.routes.splice(index,1);renderRoutes();refreshDirty()}
  if(action==='add-target'){state.routes[index].targets.push({model:'',weight:'1'});renderRoutes();refreshDirty()}
  const row=button.closest('.target-row');
  const targetIndex=row?Number.parseInt(row.dataset.targetIndex,10):-1;
  if(action==='target-up'&&targetIndex>=0)moveTarget(index,targetIndex,-1,action);
  if(action==='target-down'&&targetIndex>=0)moveTarget(index,targetIndex,1,action);
  if(action==='remove-target'&&targetIndex>=0){state.routes[index].targets.splice(targetIndex,1);renderRoutes();refreshDirty()}
});
function serializeRoutes(){
  return state.routes.map(route=>({
    alias:configurationAlias(route),
    strategy:route.strategy,
    cooldown_seconds:integerDraftValue(route.cooldown_seconds),
    ...(route.context_window?.trim()?{context_window:integerDraftValue(route.context_window)}:{}),
    ...(route.supported_reasoning_levels?.length?{supported_reasoning_levels:route.supported_reasoning_levels}:{}),
    ...(route.check_context_window?{check_context_window:true}:{}),
    targets:route.targets.map(target=>({...targetSelector(target),...targetLimits(target),weight:integerDraftValue(target.weight)}))
  }));
}
function baseModel(value){
  const match=/^(.*)\([^()]+\)$/.exec(value);
  return (match?match[1]:value).trim().toLowerCase();
}
function validateClient(routes){
  const errors=[];
  const aliases=new Map(), groupAliases=new Set(routes.map(route=>routeAliasKey(route.alias)));
  routes.forEach((route,index)=>{
    const label='Route '+(index+1);
    const aliasKey=route.alias.toLowerCase();
    if(!route.alias)errors.push(label+': alias is required.');
    else if(/\([^()]+\)$/.test(route.alias))errors.push(label+': aliases cannot include a thinking suffix.');
    else if(aliases.has(aliasKey))errors.push(label+': alias duplicates route '+aliases.get(aliasKey)+'.');
    else aliases.set(aliasKey,index+1);
    if(route.strategy!=='priority'&&route.strategy!=='round-robin')errors.push(label+': choose a strategy.');
    if(!Number.isInteger(route.cooldown_seconds)||route.cooldown_seconds<0)errors.push(label+': cooldown must be a non-negative integer.');
    if(route.context_window!==undefined&&(!Number.isSafeInteger(route.context_window)||route.context_window<=0)){
      errors.push(label+': context window must be a positive whole number.');
    }
    if(route.supported_reasoning_levels?.some(effort=>effort==='max'||effort==='ultra')){
      errors.push(label+': custom max and ultra overrides are not supported; remove them explicitly before saving.');
    }
    if(route.targets.length===0)errors.push(label+': add at least one target.');
    const members=new Set();
    route.targets.forEach((target,targetIndex)=>{
      if(route.check_context_window&&!target.max_context_tokens)errors.push(label+': set limits for new models through the configuration API before saving.');
      const member=targetSelector(target);
      const name=member.group||member.model;
      if(member.group)member.group=routeAliasKey(member.group);
      else if(!member.family&&!member.provider)member.model=member.model.toLowerCase();
      const key=JSON.stringify(member);
      const targetLabel=label+', target '+(targetIndex+1);
      if(!name)errors.push(targetLabel+': select a model or group.');
      if(!Number.isInteger(target.weight)||target.weight<1||target.weight>1000000)errors.push(targetLabel+': weight must be an integer from 1 to 1000000.');
      if(members.has(key))errors.push(targetLabel+': target already appears in this group.');
      members.add(key);
    });
  });
  routes.forEach((route,index)=>route.targets.forEach((target,targetIndex)=>{
    const label='Route '+(index+1)+', target '+(targetIndex+1);
    if(target.group){
      const group=routeAliasKey(target.group);
      if(!groupAliases.has(group))errors.push(label+': referenced group '+target.group+' is unavailable.');
      else if(group===routeAliasKey(route.alias))errors.push(label+': a group cannot reference itself.');
    }else if(!target.provider&&!target.family&&aliases.has(baseModel(target.model))){
      errors.push(label+': use the group selector to reference '+target.model+'.');
    }
  }));
  if(!/^-?\d+$/.test(state.priority.trim()))errors.push('Priority must be an integer.');
  return errors;
}
async function saveConfiguration(){
  if(workspaceEl.inert||state.busy||!state.dirty)return;
  if(!configETag){showToast('Copy your edits, discard and reload, then reapply them before saving.','error');return}
  const routes=serializeRoutes();
  const errors=validateClient(routes);
  if(errors.length){showToast(errors[0]+(errors.length>1?' '+(errors.length-1)+' more issue(s).':''),'error');return}
  const submittedRoutes=state.routes.slice();
  const submittedEfforts=new Map(submittedRoutes.map(route=>[route,route.supported_reasoning_levels]));
  const submittedAliases=routes.map(route=>route.alias);
  const retainedAliases=new Set([...submittedRoutes.flatMap(route=>route.savedAlias?[routeOrderKey(route.savedAlias)]:[]),
    ...submittedAliases.map(routeOrderKey)]);
  const removedAliases=new Set(routeOrderState.savedAliases.map(routeOrderKey).filter(key=>!retainedAliases.has(key)));
  const submittedSnapshot=configurationSnapshot();
  const operation=++operationSequence;
  const enabled=state.enabled;
  const changes={enabled,priority:integerDraftValue(state.priority),routes};
  setBusy(true);
  saveStateEl.textContent='Validating…';
  try{
    await routeOrderState.writing;
    const guard=await configurationRequest(operation,'validate',VALIDATE_API,'POST',{enabled,routes},
      configEpoch===null?undefined:{epoch:configEpoch});
    saveStateEl.textContent='Saving…';
    // V8 PATCH retains null, so removing the legacy key requires replacing this plugin's subtree.
    const body=legacyConfig?{...legacyConfig,...changes}:changes;
    delete body['model-routes'];
    await configurationRequest(operation,'save',CONFIG_API,legacyConfig?'PUT':'PATCH',body,guard);
    legacyConfig=null;
    noteSavedRoutes(submittedRoutes,submittedAliases);
    let message='Model routes saved and CPA reload requested.',tone='success';
    if(removedAliases.size){
      try{await clearDeletedRoutePositions(removedAliases)}
      catch{
        routeOrderState.available=false;
        message='Configuration saved, but clearing deleted routes from display order could not be confirmed.';
        tone='error';
        setRouteOrderStatus(message);
      }
    }
    syncRouteOrder();
    captureConfigurationBaseline(submittedSnapshot,submittedEfforts);
    showToast(message,tone);
  }catch(error){
    refreshDirty();
    if(state.dirty)saveStateEl.textContent='Save failed';
    showToast(error.message,'error');
  }finally{setBusy(false)}
}

function initializeConfigurationEvents() {
  connectEl.addEventListener('click',connectManagement);
  keyEl.addEventListener('keydown',event=>{if(event.key==='Enter')connectManagement()});
  enabledEl.addEventListener('change',()=>{state.enabled=enabledEl.checked;refreshDirty()});
  priorityEl.addEventListener('input',()=>{state.priority=priorityEl.value;refreshDirty()});
  addRouteEl.addEventListener('click',addRoute);
  initializeRouteOrderEvents();
  reloadEl.addEventListener('click',()=>{if(confirmConfigurationReload())loadConfiguration()});
  saveEl.addEventListener('click',saveConfiguration);
}
