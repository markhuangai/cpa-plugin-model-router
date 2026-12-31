const routeOrderState={confirmed:null,available:false,savedAliases:[],queue:[],writing:null,dragged:null,migrationBlocked:false,reopening:null};
const routeOrderStatus=document.getElementById('route-order-status');
const routeOrderLower=new Map(routeOrderIdentity.lower), routeOrderSpace=new Set(routeOrderIdentity.space);

function trimOrderAlias(alias){
  const chars=Array.from(alias);
  let start=0,end=chars.length;
  while(start<end&&routeOrderSpace.has(chars[start].codePointAt(0)))start++;
  while(end>start&&routeOrderSpace.has(chars[end-1].codePointAt(0)))end--;
  return chars.slice(start,end).join('');
}
function routeOrderKey(alias){
  return Array.from(trimOrderAlias(alias),char=>{
    const lower=routeOrderLower.get(char.codePointAt(0));
    return lower===undefined?char:String.fromCodePoint(lower);
  }).join('');
}
function setRouteOrderStatus(message){routeOrderStatus.textContent=message}
function noteSavedRoutes(routes,aliases=routes.map(route=>route.alias)){
  routeOrderState.savedAliases=aliases.map(trimOrderAlias);
  routes.forEach((route,index)=>{route.savedAlias=routeOrderState.savedAliases[index]});
}
function displayAliases(){return routeOrderState.queue.at(-1)??routeOrderState.confirmed?.aliases??[]}
function orderedSavedAliases(){
  const remaining=new Set(routeOrderState.savedAliases.map(routeOrderKey));
  return [...displayAliases().map(routeOrderKey).filter(key=>remaining.delete(key)),...remaining];
}
function displayRouteIndices(){
  const saved=new Map(),drafts=[];
  state.routes.forEach((route,index)=>{
    if(route.savedAlias)saved.set(routeOrderKey(route.savedAlias),index);
    else drafts.push(index);
  });
  return [...orderedSavedAliases().filter(alias=>saved.has(alias)).map(alias=>saved.get(alias)),...drafts];
}
function updateRouteOrderControls(){
  const cards=routeCardsInOrder();
  const count=cards.filter(card=>state.routes[routeIndexFrom(card)].savedAlias).length;
  cards.forEach((card,index)=>{
    const saved=Boolean(state.routes[routeIndexFrom(card)].savedAlias);
    const canMove=routeOrderState.available&&saved&&count>1;
    card.querySelector('[data-action="up"]').disabled=!canMove||index===0;
    card.querySelector('[data-action="down"]').disabled=!canMove||index>=count-1;
    const handle=card.querySelector('[data-route-drag]');
    handle.draggable=canMove;
    handle.hidden=!canMove;
  });
}
function syncRouteOrder(){
  const cards=new Map(routeCardsInOrder().map(card=>[routeIndexFrom(card),card]));
  const focus=describeRouteControl(document.activeElement);
  const x=window.scrollX,y=window.scrollY;
  displayRouteIndices().forEach((index,position)=>{
    const card=cards.get(index);
    if(card&&routesEl.children[position]!==card)routesEl.insertBefore(card,routesEl.children[position]??null);
  });
  updateRouteOrderControls();
  restoreRouteFocus(focus);
  if(focus&&['up','down'].includes(focus.action)&&!routesEl.contains(document.activeElement)){
    const card=cards.get(focus.routeIndex);
    if(card){
      const control=card.querySelector('.route-order-actions button:enabled')??card.querySelector('summary');
      control.focus({preventScroll:true});
    }
  }
  window.scrollTo(x,y);
}
function routeOrderOptions(){return{cache:'no-store',signal:AbortSignal.timeout(15000)}}
function routeOrderGuard(){return configEpoch===null?{}:{guard:{epoch:configEpoch}}}
function verifiedRouteOrder(value){
  if(typeof value?.storage_generation!=='string'||!value.storage_generation||!Number.isSafeInteger(value.revision)||value.revision<0||!Array.isArray(value.aliases)||
     value.aliases.some(alias=>typeof alias!=='string'||alias===''))throw new Error('Invalid route display order');
  return value;
}
async function readRouteOrder(guard=routeOrderGuard()){
  return verifiedRouteOrder(await requestManagementJSON(ROUTE_ORDER_API,routeOrderOptions(),guard));
}
async function loadRouteOrder(){
  routeOrderState.confirmed=null;
  routeOrderState.available=false;
  routeOrderState.migrationBlocked=false;
  try{
    routeOrderState.confirmed=await readRouteOrder();
    routeOrderState.available=true;
    setRouteOrderStatus('Moves save display order only. Save new routes before moving them.');
  }catch(error){
    if(error.status===401||['context_changed','invalid_context','session_changed','missing_key','unauthorized'].includes(error.bridgeCause))throw error;
    routeOrderState.migrationBlocked=error.status===423;
    setRouteOrderStatus(routeOrderState.migrationBlocked?'Display reordering will resume when storage is ready.':
      'Display order could not be loaded. Reload to enable reordering.');
  }
}
function resumeRouteOrderAfterMigration(){
  if(!routeOrderState.migrationBlocked||routeOrderState.reopening)return;
  routeOrderState.reopening=loadRouteOrder().then(syncRouteOrder).catch(error=>{
    configETag='';configEpoch=null;
    if(pinnedManagementContext?.mode==='direct')showFallbackKeyInput(error.message);
    else showBridgeError(error);
  }).finally(()=>{routeOrderState.reopening=null});
}
function routeOrderConflict(error){return error.code==='revision_conflict'||error.bridgeCause==='route_order_conflict'}
async function writeRouteOrder(order,aliases,metadata){
  const {revision,storage_generation}=order;
  const saved=verifiedRouteOrder(await requestManagementJSON(ROUTE_ORDER_API,{
    ...routeOrderOptions(),method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify({storage_generation,revision,aliases})
  },metadata));
  if(saved.revision!==revision+1||saved.storage_generation!==storage_generation)throw new Error('Unexpected route display order revision');
  return saved;
}
function retryableCleanupRead(error,status=error.status){
  if([408,429,500,502,503,504].includes(status))return true;
  return (status==null||status>=200&&status<300)&&
    (error.name==='TypeError'||error.name==='TimeoutError'||error.bridgeCause==='request_failed');
}
async function clearDeletedRoutePositions(removed){
  const guard=routeOrderGuard();
  let generation=routeOrderState.confirmed?.storage_generation;
  let unconfirmedRevision=null;
  for(let attempt=0;attempt<2;attempt++){
    let order;
    const metadata={...guard}, readMetadata={...guard,routeOrderCleanupRead:true};
    let reading=true;
    try{
      order=await readRouteOrder(readMetadata);
      reading=false;
      if(generation&&generation!==order.storage_generation)throw new Error('Display order storage changed');
      generation=order.storage_generation;
      const aliases=order.aliases.filter(alias=>!removed.has(routeOrderKey(alias)));
      if(unconfirmedRevision!==null&&order.revision>unconfirmedRevision&&aliases.length===order.aliases.length){
        routeOrderState.confirmed=order;
      }else{
        reading=true;
        const configuration=await requestManagementJSON(CONFIG_API,routeOrderOptions(),readMetadata);
        reading=false;
        if(!strongConfigurationVersion(readMetadata.etag)||readConfiguration(configuration).some(route=>removed.has(routeOrderKey(route.alias)))){
          throw new Error('Could not verify the current configuration for deletion cleanup');
        }
        // Advance the revision even for an unranked deletion to fence a move
        // that has already checked the old configuration but not yet written.
        routeOrderState.confirmed=await writeRouteOrder(order,aliases,metadata);
      }
      routeOrderState.available=true;
      setRouteOrderStatus('Display order saved.');
      return;
    }catch(error){
      const unconfirmed=metadata.routeOrderDispatched&&!metadata.routeOrderRejected;
      const retry=reading?retryableCleanupRead(error,error.status??readMetadata.status):
        routeOrderConflict(error)||unconfirmed||(metadata.routeOrderDispatched&&error.status===500);
      if(attempt||!retry)throw error;
      if(unconfirmed)unconfirmedRevision=order.revision;
      setRouteOrderStatus('Retrying deleted route position cleanup…');
    }
  }
}
async function flushRouteOrder(){
  const guard=routeOrderGuard();
  while(routeOrderState.queue.length){
    const aliases=routeOrderState.queue[0];
    const metadata={...guard};
    try{
      const order=routeOrderState.confirmed;
      const ranked=new Set(order.aliases.map(routeOrderKey));
      if(aliases.some(alias=>!ranked.has(routeOrderKey(alias)))){
        const version={...guard};
        await requestManagementJSON(CONFIG_API,routeOrderOptions(),version);
        if(!configETag||version.etag!==configETag){
          throw Object.assign(new Error('Configuration changed. Reload before assigning new display positions.'),{staleRouteList:true});
        }
      }
      routeOrderState.confirmed=await writeRouteOrder(order,aliases,metadata);
      routeOrderState.queue.shift();
    }catch(error){
      // Do not replay positions chosen against an obsolete or unconfirmed order.
      routeOrderState.queue.length=0;
      const conflict=routeOrderConflict(error);
      const unconfirmed=metadata.routeOrderDispatched&&!metadata.routeOrderRejected;
      let message=error.staleRouteList?error.message:'Could not save route display order. Restored the last confirmed order.';
      if(conflict||unconfirmed){
        routeOrderState.available=false;
        syncRouteOrder();
        const detail=conflict?'Another session changed the display order.':'Could not confirm the display order save.';
        try{
          routeOrderState.confirmed=await readRouteOrder({...guard});
          routeOrderState.available=true;
          message=detail+' The latest order is now shown.';
        }catch{
          message=detail+' Reload to enable reordering.';
        }
      }
      syncRouteOrder();
      setRouteOrderStatus(message);
      showToast(message,'error');
      return;
    }
  }
  setRouteOrderStatus('Display order saved.');
}
function mayReorderRoutes(){return routeOrderState.available&&!state.busy&&!workspaceEl.inert}
function moveDisplayRoute(route,target,after){
  if(!mayReorderRoutes()||!route?.savedAlias||!target?.savedAlias||route===target||
     !state.routes.includes(route)||!state.routes.includes(target))return;
  const visible=displayRouteIndices().map(index=>state.routes[index].savedAlias).filter(Boolean);
  const next=visible.filter(alias=>alias!==route.savedAlias);
  next.splice(next.indexOf(target.savedAlias)+Number(after),0,route.savedAlias);
  if(next.every((alias,index)=>alias===visible[index]))return;
  const current=displayAliases();
  const ranked=new Map(current.map(alias=>[routeOrderKey(alias),alias]));
  const rankedOnly=ranked.has(routeOrderKey(route.savedAlias))&&ranked.has(routeOrderKey(target.savedAlias));
  const moved=next.filter(alias=>!rankedOnly||ranked.has(routeOrderKey(alias)))
    .map(alias=>ranked.get(routeOrderKey(alias))??alias);
  const included=new Set(moved.map(routeOrderKey));
  // Keep existing slots for hidden routes, including externally removed aliases.
  let position=0;
  routeOrderState.queue.push([...current.map(alias=>included.has(routeOrderKey(alias))?moved[position++]:alias),...moved.slice(position)]);
  syncRouteOrder();
  setRouteOrderStatus('Saving display order…');
  if(!routeOrderState.writing)routeOrderState.writing=flushRouteOrder().finally(()=>{routeOrderState.writing=null});
}
function moveRouteByKey(index,delta){
  const indices=displayRouteIndices();
  const target=indices[indices.indexOf(index)+delta];
  moveDisplayRoute(state.routes[index],state.routes[target],delta>0);
}
function orderDropTarget(event){
  const card=event.target.closest('.route-card');
  if(!card)return null;
  const target=state.routes[routeIndexFrom(card)];
  if(!mayReorderRoutes()||!target?.savedAlias||target===routeOrderState.dragged)return null;
  const summary=card.querySelector('summary').getBoundingClientRect();
  return {card,target,after:event.clientY>summary.top+summary.height/2};
}
function clearRouteDropTarget(){
  routesEl.querySelector('[data-route-drop]')?.removeAttribute('data-route-drop');
}
function initializeRouteOrderEvents(){
  routesEl.addEventListener('dragstart',event=>{
    const handle=event.target.closest('[data-route-drag]');
    const route=handle&&state.routes[routeIndexFrom(handle)];
    if(!route?.savedAlias||!mayReorderRoutes())return;
    routeOrderState.dragged=route;
    event.dataTransfer.effectAllowed='move';
    // Custom data prevents default text insertion if dropped into a draft input.
    event.dataTransfer.setData('application/x-model-router-route','move');
  });
  routesEl.addEventListener('dragover',event=>{
    if(!routeOrderState.dragged)return;
    const drop=orderDropTarget(event);
    clearRouteDropTarget();
    if(!drop)return;
    event.preventDefault();
    event.dataTransfer.dropEffect='move';
    drop.card.dataset.routeDrop=drop.after?'after':'before';
  });
  routesEl.addEventListener('drop',event=>{
    const route=routeOrderState.dragged;
    if(!route)return;
    const drop=orderDropTarget(event);
    routeOrderState.dragged=null;
    clearRouteDropTarget();
    if(!drop)return;
    event.preventDefault();
    moveDisplayRoute(route,drop.target,drop.after);
  });
  routesEl.addEventListener('dragend',()=>{routeOrderState.dragged=null;clearRouteDropTarget()});
  routesEl.addEventListener('dragleave',event=>{
    if(!routesEl.contains(event.relatedTarget))clearRouteDropTarget();
  });
}
