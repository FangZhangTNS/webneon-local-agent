import test from "node:test";
import assert from "node:assert/strict";
import { createChromeBgEnv } from "./test_dom_harness.mjs";

test("account probes retain both inline and redirected verification tabs", async () => {
  for (const url of ["https://gemini.google.com/app", "https://www.google.com/sorry/index"]) {
    const { bgCtx: bg, chromeMock: chrome } = createChromeBgEnv({ wsConnects: false });
    const removed = [];
    bg.findReusableGeminiTab = async () => null;
    bg.createBackgroundWindow = async () => ({ id: 10, tabs: [{ id: 1 }] });
    chrome.tabs.get = async () => ({ id: 1, windowId: 10, status: "complete", url });
    chrome.tabs.remove = chrome.windows.remove = async id => removed.push(id);
    bg.probeGeminiTabDOM = async () => ({ signedIn: true, isNeon: false, plan: "pro", email: "a@example.com", url });
    bg.execAdapter = async () => ({ captcha: true });
    const result = await bg.dispatchRPC("accounts.probe", { authUser: 0 });
    assert.equal(result.captcha, true);
    assert.deepEqual(removed, []);
  }
});

function workers() {
  const slots = {};
  for (const [i, name] of ["a", "b", "c", "d"].entries()) {
    slots[name] = { tabId: i + 1, windowId: i === 3 ? 20 : 10, authUser: 0, generation: i + 100 };
  }
  const env = createChromeBgEnv({ wsConnects: false, sessionData: { slots, workerWindowIds: [10, 20] } });
  const { bgCtx: bg, chromeMock: chrome } = env;
  const active = new Map([[10, 1], [20, 4]]);
  chrome.tabs.get = async (id) => {
    const windowId = id === 4 ? 20 : 10;
    return { id, windowId, active: active.get(windowId) === id, url: "https://gemini.google.com/app" };
  };
  chrome.tabs.update = async (id) => active.set(id === 4 ? 20 : 10, id);
  bg.silentContractProbe = async () => {};
  bg.sleep = async () => {};
  return { ...env, bg, active };
}

test('only an edge-capable worker can start minimized without an existing host', async () => {
  const {bg,chromeMock:c}=workers();
  c.windows.getAll=async()=>[];
  let creates=0;
  c.windows.create=async options=>{
    creates++;
    assert.equal(options.focused,false);
    assert.equal(options.state,'minimized');
    return {id:23,focused:false,state:'minimized',tabs:[{id:41,windowId:23}]};
  };
  c.windows.get=async id=>({id,state:'minimized',focused:false});
  const url='https://gemini.google.com/u/1/app';
  await assert.rejects(bg.createBackgroundWindow(url),{code:'WORKER_VIEWPORT_UNAVAILABLE'});
  assert.equal(creates,0);
  const worker=await bg.createWorkerTab({workerWindowIds:[]},url,true);
  assert.equal(worker.needsViewport,true);
  assert.equal(worker.tabId,41);
  assert.equal(creates,1);
});

test('fresh edge worker never borrows a parked, running or unconfirmed window, even as a blank tab host', async () => {
  for (const mode of ['parked','running','unknown']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    const url='https://gemini.google.com/app';
    s.workerWindowIds=[20];s.slots={d:{...s.slots.d,ownsWindow:true,submitUnknown:mode==='unknown'}};
    if(mode==='parked') await bg.dispatchRPC('worker.close',{slot:'d',recycle:true});
    const previous=structuredClone(s);
    const host={id:20,state:'minimized',focused:false,type:'normal',tabs:[{id:4,windowId:20,url,active:true}]};
    const tab={id:5,windowId:30,url,active:true,status:'complete'};
    const fresh={id:30,state:'minimized',focused:false,type:'normal',tabs:[tab]};
    c.windows.getAll=async()=>[host];
    c.windows.get=async id=>id===20?host:fresh;
    const get=c.tabs.get;
    c.tabs.get=async id=>id===5?tab:get(id);
    c.tabs.create=()=>assert.fail(`touched ${mode} window`);
    c.windows.create=async opts=>{assert.deepEqual({...opts},{url,focused:false,state:'minimized'});return fresh;};
    const opened=await bg.dispatchRPC('worker.open',{slot:'new',authUser:0,edgeRender:true,freshWorker:true});
    assert.equal(opened.windowId,30);assert.equal(opened.needsViewport,true);
    assert.deepEqual(s.slots.d,previous.slots.d);assert.deepEqual(s.warmPool,previous.warmPool);
    assert.deepEqual([...s.workerWindowIds],[20,30]);
    c.windows.getAll=async()=>[fresh];
    assert.equal(await bg.findWorkerHost(s),null);
  }
});

test('edge reuse requires the parked tab to be the only active tab in its original minimized window',async()=>{
  for (const mode of ['shared','inactive','moved','pending','visible','foreign','missing','busy','solo']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    const url='https://gemini.google.com/app';
    s.slots={};s.workerWindowIds=[20];
    const warm={tabId:4,windowId:20,ownsWindow:true,authUser:0,parkedAt:42};
    s.warmPool=[warm];
    const tab={id:4,windowId:mode==='moved'?21:20,url:mode==='foreign'?'https://gemini.google.com/u/1/app':url,active:mode!=='inactive',pendingUrl:mode==='pending'?url:''};
    c.windows.get=async()=>({id:20,focused:false,state:mode==='visible'?'normal':'minimized',tabs:mode==='missing'?[]:mode==='shared'?[tab,{id:44}]:[tab]});
    bg.createWorkerTab=async()=>({windowId:30,tabId:5,ownsWindow:true});
    const open=()=>bg.openWorkerSlotLocked({slot:'new',authUser:0,edgeRender:true});
    const result=mode==='busy'?await bg.withWindowOp(20,{},open):await open();
    assert.equal(result.kind,mode==='solo'?'recycled':'created',mode);
    assert.equal(result.info.windowId,mode==='solo'?20:30,mode);
    assert.equal(s.warmPool.length,mode==='solo'?0:1,mode);
    if (mode==='solo') assert.equal(result.info.edgeExclusive,true);
  }
});

test('an unfinished viewport reservation survives reopen and cannot enter the warm pool',async()=>{
  const {bg,chromeMock:c,sessionStore:s}=workers();
  const entry=s.slots.d;
  Object.assign(entry,{ownsWindow:true,needsViewport:true,edgeExclusive:true});
  const tab=await c.tabs.get(4);
  c.windows.get=async id=>({id,state:'minimized',focused:false,tabs:[tab]});
  bg.inspectWorkerTabDOM=async()=>({actualAuthUser:0});
  const resumed=await bg.dispatchRPC('worker.open',{slot:'d',authUser:0,edgeRender:true});
  assert.equal(resumed.needsViewport,true);
  c.windows.remove=async id=>assert.equal(id,20);
  const result=await bg.dispatchRPC('worker.close',{slot:'d',generation:103,recycle:true});
  assert.equal(result.closed,true);
  assert.ok(!result.recycled);
  assert.equal(s.warmPool.length,0);
});

test('exclusive parking survives a restart and does not divert an ordinary worker into the parked window',async()=>{
  const {bg,sessionStore:s,localStore:local}=workers();
  Object.assign(s.slots.d,{ownsWindow:true,edgeExclusive:true});
  assert.equal((await bg.dispatchRPC('worker.close',{slot:'d',recycle:true,generation:103})).recycled,true);
  const {bgCtx:fresh,chromeMock:c}=createChromeBgEnv({wsConnects:false,localStorageData:local});
  c.storage.session.get=async()=>({});
  c.windows.getAll=async()=>[20,10].map(id=>({id,type:'normal',state:'minimized',focused:false}));
  const state=await fresh.loadState();
  assert.equal(state.warmPool[0].edgeExclusive,true);
  assert.equal((await fresh.findWorkerHost(state)).id,10);
});

test('a full pool never evicts the parked tab during an outstanding window operation',async()=>{
  const {bg,chromeMock:c,sessionStore:s}=workers();
  assert.equal((await bg.dispatchRPC('worker.close',{slot:'d',recycle:true})).recycled,true);
  const before=structuredClone(s);
  c.tabs.remove=async()=>assert.fail('evicted busy window');
  bg.createWorkerTab=async()=>assert.fail('exceeded bound');
  await assert.rejects(bg.withWindowOp(20,{},()=>bg.openWorkerSlotLocked({slot:'new',freshWorker:true,edgeRender:true})),{code:'SLOT_BUSY'});
  assert.deepEqual(s,before);
});

test('edge rendering rejects foreign, shared, visible, retained or stale workers before marking',async()=>{
  for (const mode of ['ok','extra','moved','inactive','pending','visible','unknown','old','foreign','chat','upload']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    const entry=s.slots.d;
    entry.ownsWindow=mode!=='foreign';
    if (mode==='unknown') entry.submitUnknown=true;
    if (mode==='upload') entry.uploadCount=1;
    const tab={id:4,windowId:mode==='moved'?10:20,active:mode!=='inactive',url:'https://gemini.google.com/app'+(mode==='chat'?'/abcdefgh':''),pendingUrl:mode==='pending'?'https://example.org/':''};
    c.tabs.get=async()=>tab;
    c.windows.get=async()=>({id:20,state:mode==='visible'?'normal':'minimized',focused:false,tabs:mode==='extra'?[tab,{id:55}]:[tab]});
    let marks=0;
    bg.execAdapter=async(id,op,args)=>{assert.equal(id,4);assert.equal(op,'edgeRender');assert.equal(args[0],'arm');marks++;return {armed:true};};
    const run=()=>bg.dispatchRPC('worker.edgeRender',{slot:'d',generation:mode==='old'?10:103,phase:'arm',marker:'a'.repeat(32)});
    if(mode==='ok') assert.equal((await run()).armed,true);
    else await assert.rejects(run);
    assert.equal(marks,Number(mode==='ok'),mode);
  }
});

test('edge rendering checks exclusivity again after the page adapter returns', async () => {
  for (const phase of ['arm', 'finish']) {
    for (const change of ['joined','inactive','navigating','focused','visible','moved']) {
      const {bg,chromeMock:c,sessionStore:s}=workers();
      Object.assign(s.slots.d,{ownsWindow:true,edgeExclusive:true,needsViewport:true});
      const tab=await c.tabs.get(4);
      const win={id:20,state:'minimized',focused:false,tabs:[tab]};
      c.windows.get=async id=>id===20?structuredClone(win):{id,state:'minimized',focused:false};
      if(phase==='finish'){
        bg.execAdapter=async()=>({armed:true});
        await bg.dispatchRPC('worker.edgeRender',{slot:'d',generation:103,phase:'arm',marker:'c'.repeat(32)});
      }
      bg.execAdapter=async()=>{
        if(change==='joined')win.tabs.push({id:45});
        if(change==='inactive')tab.active=false;
        if(change==='navigating')tab.pendingUrl=tab.url;
        if(change==='focused')win.focused=true;
        if(change==='visible')win.state='normal';
        if(change==='moved')win.id=25;
        return phase==='arm'?{armed:true}:{ready:true,frame:true};
      };
      await assert.rejects(bg.dispatchRPC('worker.edgeRender',{slot:'d',generation:103,phase,marker:'c'.repeat(32)}),{code:'WORKER_PAGE_CHANGED'},`${phase}: ${change}`);
      assert.equal(s.slots.d.needsViewport,true);
    }
  }
});

test('an armed window blocks slot changes and cleanup until its own finish or timeout', async () => {
  for (const mode of ['finish','timeout','error']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    const tab=await c.tabs.get(4);
    s.slots={d:{...s.slots.d,ownsWindow:true,edgeExclusive:true,needsViewport:true}};
    s.workerWindowIds=[20];
    let expire,removed=0,updates=0;
    bg.setTimeout=(fn,ms)=>{if(ms===10000)expire=fn;return 1;};
    c.windows.get=async id=>({id,state:'minimized',focused:false,tabs:[tab]});
    c.windows.update=async id=>{updates++;return {id,state:'normal'};};
    c.windows.remove=async()=>{removed++;};
    bg.execAdapter=async(_,method,[phase])=>{
      assert.equal(method,'edgeRender');
      if(phase==='arm')return {armed:true};
      if(mode==='error')return {code:'EDITOR_CHANGED'};
      return {ready:true,frame:true};
    };
    const args={slot:'d',generation:103,marker:'c'.repeat(32)};
    const edge=(phase,extra={})=>bg.dispatchRPC('worker.edgeRender',{...args,phase,...extra});
    await edge('arm');
    await assert.rejects(edge('finish',{marker:'a'.repeat(32)}),{code:'SLOT_BUSY'});
    await assert.rejects(edge('finish',{generation:99}),{code:'SLOT_BUSY'});
    for (const method of ['worker.open','worker.send','worker.close','worker.prepareNeon','worker.uploadFile']) {
      await assert.rejects(bg.dispatchRPC(method,{slot:'d',generation:103}),{code:'SLOT_BUSY'});
    }
    await assert.rejects(bg.dispatchRPC('worker.windowState',{state:'normal'}),{code:'SLOT_BUSY'});
    assert.equal((await bg.dispatchRPC('worker.closeIdle',{idleMs:0})).closedCount,0);
    assert.equal(removed+updates,0);
    if(mode==='timeout')expire();
    else if(mode==='error')await assert.rejects(edge('finish'),{code:'EDITOR_CHANGED'});
    else assert.equal((await edge('finish')).ready,true);
    await assert.rejects(edge('finish'),{code:'WORKER_PAGE_CHANGED'});
    assert.equal((await bg.dispatchRPC('worker.close',{slot:'d',generation:103})).closed,true);
    assert.equal(removed,1);
  }
});

test('implicit window selection cannot expose a worker retained for review', async () => {
  for(const flag of ['submitUnknown','uploadCount','draftReview','resetPending']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    s.slots={d:{...s.slots.d,ownsWindow:true,[flag]:1}};
    c.windows.update=async()=>assert.fail('unexpected window activation');
    await assert.rejects(bg.dispatchRPC('worker.windowState',{state:'normal'}),{code:'SLOT_PENDING'});
  }
});

test('account probes cannot insert a temporary tab into an exclusive worker', async () => {
  const {bg,chromeMock:c,sessionStore:s}=workers();
  Object.assign(s.slots.d,{ownsWindow:true,edgeExclusive:true});
  c.windows.getAll=async()=>[{id:20,state:'minimized',focused:false,type:'normal'}];
  c.tabs.create=async()=>assert.fail('worker used as account probe host');
  await assert.rejects(bg.createBackgroundWindow('about:blank'),{code:'WORKER_VIEWPORT_UNAVAILABLE'});
});

test('storage read failure cannot masquerade as an empty bridge or erase pending work', async () => {
  for (const layer of ['session','local','invalid']) {
    const {bg,chromeMock:chrome,sessionStore,sendMessage} = workers();
    sessionStore.slots.a.submitUnknown = true;
    const before = JSON.stringify(sessionStore);
    let writes = 0;
    const fail = async () => { throw Error('private failure details'); };
    if (layer === 'local') {
      chrome.storage.session.get = async () => ({});
      chrome.storage.local.get = async keys => keys.includes('wla_worker_state_v1') ? fail() : {};
    } else chrome.storage.session.get = layer === 'invalid' ? async () => ({slots:[]}) : fail;
    chrome.storage.session.set = async () => {writes++;};
    await assert.rejects(bg.dispatchRPC('ping',{}), {code:'WORKER_STATE_UNAVAILABLE'});
    await assert.rejects(bg.dispatchRPC('worker.send',{slot:'a',prompt:'sample'}), {code:'WORKER_STATE_UNAVAILABLE'});
    const status = await sendMessage({type:'get_status'});
    assert.equal(status.lastError, 'WORKER_STATE_UNAVAILABLE');
    assert.doesNotMatch(JSON.stringify(status),/private/);
    assert.equal(writes,0);
    assert.equal(JSON.stringify(sessionStore),before);
  }
});

test('a deliberately empty session cannot resurrect a stale slot, but a reload restores pending guards', async () => {
  const {bg,chromeMock:chrome,sessionStore,localStore} = workers();
  localStore.wla_worker_state_v1 = structuredClone(sessionStore);
  localStore.wla_worker_state_v1.slots.a.submitUnknown = true;
  sessionStore.slots = {};
  sessionStore.workerWindowIds = [];
  assert.deepEqual(Object.keys((await bg.loadState()).slots),[]);
  chrome.storage.session.get = async () => ({});
  assert.equal((await bg.loadState()).slots.a.submitUnknown,true);
  await assert.rejects(bg.dispatchRPC('worker.send',{slot:'a',prompt:'sample'}),{code:'SUBMIT_UNKNOWN'});
});

test('both guard writes must succeed before a send or attachment injection', async () => {
  for (const layer of ['session','local']) for (const method of ['worker.send','worker.uploadFile']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    sessionStore.slots.a.lastUsedAt = Date.now();
    chrome.storage[layer].set = async () => {throw Error('private storage failure');};
    let actions = 0;
    bg.execAdapter = async (_, op) => {
      if (op === 'sendGate') return {ok:true,uqCount:0};
      actions++;
      return {ok:true,acknowledged:true,ready:true};
    };
    await assert.rejects(bg.dispatchRPC(method,{slot:'a',prompt:'sample',filename:'fixture.txt',base64:'YQ=='}),{code:'WORKER_STATE_UNAVAILABLE'});
    assert.equal(actions,0,layer);
  }
});

test('a restored worker during a guard write cannot receive the pending prompt or attachment', async () => {
  for (const method of ['worker.send','worker.uploadFile']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    let actions=0;
    const set=chrome.storage.session.set;
    chrome.storage.session.set = async data => {
      await set(data);
      if (data.slots.a.submitUnknown || data.slots.a.uploadCount) chrome.windows.get = async id => ({id,state:'normal',focused:true});
    };
    bg.execAdapter = async (_, op) => {
      if (op==='sendGate') return {ok:true,uqCount:0};
      actions++;
      return {ok:true,ready:true,acknowledged:true};
    };
    await assert.rejects(bg.dispatchRPC(method,{slot:'a',prompt:'test',filename:'sample',base64:'YQ=='}),{code:'WORKER_WINDOW_VISIBLE'});
    assert.equal(actions,0);
    assert.ok(!sessionStore.slots.a.submitUnknown && !sessionStore.slots.a.uploadCount);
  }
});

test('pending navigation or a changed active tab during reservation stops page actions', async () => {
  for (const change of ['pending','inactive']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    const get = chrome.tabs.get;
    chrome.tabs.get = async id => {
      const tab = await get(id);
      if (sessionStore.slots.a.submitUnknown) {
        if (change === 'pending') tab.pendingUrl = 'https://gemini.google.com/u/1/app';
        else tab.active = false;
      }
      return tab;
    };
    let actions = 0;
    bg.execAdapter = async (_, op) => {
      if (op === 'sendGate') return {ok:true,uqCount:0};
      actions++;
      return {ok:true,acknowledged:true};
    };
    await assert.rejects(bg.dispatchRPC('worker.send',{slot:'a',prompt:'new'}),{code:change==='pending'?'WORKER_PAGE_CHANGED':'WORKER_INACTIVE'});
    assert.equal(actions,0);
    assert.equal(sessionStore.slots.a.submitUnknown,false);
  }
});

test('an acknowledgement whose binding cannot be committed stays locked across reload', async () => {
  for (const layer of ['local','session']) {
    const {bg,chromeMock:chrome,sessionStore,localStore} = workers();
    let actions = 0;
    bg.execAdapter = async (_, op) => {
      if (op === 'sendGate') return {ok:true,uqCount:0};
      actions++;
      const set = chrome.storage[layer].set;
      chrome.storage[layer].set = async data => {
        const state = data.wla_worker_state_v1 || data;
        if (state.slots?.a?.submitUnknown === false) throw Error('private failure');
        return set(data);
      };
      return {ok:true,acknowledged:true,uqCount:1};
    };
    const send = () => bg.dispatchRPC('worker.send',{slot:'a',prompt:'sample'});
    await assert.rejects(send(),err => err.code==='SUBMIT_UNKNOWN' && err.message.startsWith('WORKER_STATE_UNAVAILABLE:'));
    assert.equal(sessionStore.slots.a.submitUnknown,true);
    assert.equal(localStore.wla_worker_state_v1.slots.a.submitUnknown,true);
    await assert.rejects(send(),{code:'SUBMIT_UNKNOWN'});
    chrome.storage.session.get = async () => ({});
    await assert.rejects(send(),{code:'SUBMIT_UNKNOWN'});
    assert.equal(actions,1);
  }
});

test('a failed acknowledgement commit plus a failed rollback never unlocks a slot after restart', async () => {
  for (const first of ['session','local']) {
    const {bg,chromeMock:chrome,sessionStore,localStore} = workers();
    let actions=0;
    bg.execAdapter=async (_,op)=>{
      if (op==='sendGate') return {ok:true,uqCount:0};
      assert.equal(op,'sendPrompt');
      actions++;
      const other=first==='session'?'local':'session';
      chrome.storage[first].set=async()=>{
        chrome.storage[other].set=async()=>{throw Error('rollback failed');};
        throw Error('write failed');
      };
      return {ok:true,acknowledged:true,uqCount:1};
    };
    const params={slot:'a',generation:100,prompt:'sample'};
    await assert.rejects(bg.dispatchRPC('worker.send',params),{code:'SUBMIT_UNKNOWN'});
    assert.equal((await bg.loadState()).slots.a.submitUnknown,true,first);
    assert.equal(localStore.wla_worker_state_v1.slots.a.submitUnknown,true,first);
    for (const reload of [false,true]) {
      const fresh=createChromeBgEnv({wsConnects:false,sessionData:structuredClone(sessionStore),localStorageData:structuredClone(localStore)});
      if (reload) fresh.chromeMock.storage.session.get=async()=>({});
      fresh.bgCtx.execAdapter=async()=>{actions++;throw Error('unexpected page operation');};
      await assert.rejects(fresh.bgCtx.dispatchRPC('worker.send',params),{code:'SUBMIT_UNKNOWN'});
      assert.equal((await fresh.bgCtx.loadState()).slots.a.generation,100);
    }
    assert.equal(actions,1);
  }
});

test('a restart between storage writes sees the previous committed guard, never a provisional ACK', async () => {
  const {bg,chromeMock:chrome,sessionStore,localStore}=workers();
  const blocked=Promise.withResolvers(),release=Promise.withResolvers();
  const set=chrome.storage.session.set;
  chrome.storage.session.set=async data=>{
    if (data.slots?.a?.submitUnknown===false) {blocked.resolve();await release.promise;}
    return set(data);
  };
  bg.execAdapter=async (_,op)=>op==='sendGate'?{ok:true,uqCount:0}:{ok:true,acknowledged:true,uqCount:1};
  const request=bg.dispatchRPC('worker.send',{slot:'a',generation:100,prompt:'sample'});
  await blocked.promise;
  const snapshot=structuredClone(localStore);
  release.resolve();
  assert.equal((await request).acknowledged,true);
  assert.equal(sessionStore.slots.a.submitUnknown,false);
  const fresh=createChromeBgEnv({wsConnects:false,localStorageData:snapshot});
  fresh.chromeMock.storage.session.get=async()=>({});
  assert.equal((await fresh.bgCtx.loadState()).slots.a.submitUnknown,true);
  assert.equal(localStore.wla_worker_state_v1.slots.a.submitUnknown,false);
});

test('a committed update survives a lost pending-marker cleanup and the next unrelated save', async () => {
  const {bg,chromeMock:chrome,sessionStore,localStore}=workers();
  chrome.storage.session.remove=async()=>{throw Error('cleanup failed');};
  await bg.updateBinding('a',sessionStore.slots.a,{submitUnknown:true});
  assert.ok(sessionStore.wla_worker_pending_v1);
  assert.equal((await bg.loadState()).slots.a.submitUnknown,true);
  await bg.updateBinding('b',sessionStore.slots.b,{uploadCount:1});
  const fresh=createChromeBgEnv({wsConnects:false,sessionData:sessionStore,localStorageData:localStore});
  const loaded=await fresh.bgCtx.loadState();
  assert.equal(loaded.slots.a.submitUnknown,true);
  assert.equal(loaded.slots.b.uploadCount,1);
  assert.equal(loaded.wla_worker_pending_v1,undefined);
  assert.equal(loaded.commitId,undefined);
  await assert.rejects(fresh.bgCtx.dispatchRPC('worker.send',{slot:'a',prompt:'sample'}),{code:'SUBMIT_UNKNOWN'});
  await assert.rejects(fresh.bgCtx.dispatchRPC('worker.uploadFile',{slot:'b',filename:'test.txt',base64:'YQ=='}),{code:'UPLOAD_UNKNOWN'});
});

test('an unchanged ping never writes storage; a real tab removal is committed once', async () => {
  const {bg,chromeMock:chrome,sessionStore,localStore}=workers();
  localStore.wla_worker_state_v1=structuredClone(sessionStore);
  let commits=0,stages=0;
  const local=chrome.storage.local.set,session=chrome.storage.session.set;
  chrome.storage.local.set=async data=>{if (data.wla_worker_state_v1) commits++;return local(data);};
  chrome.storage.session.set=async data=>{stages++;return session(data);};
  const ping=()=>bg.dispatchRPC('ping',{});
  await ping();await ping();
  assert.deepEqual([commits,stages],[0,0]);
  const get=chrome.tabs.get;
  chrome.tabs.get=async id=>{if (id===1) throw Error('No tab with id: 1.');return get(id);};
  await ping();await ping();
  assert.deepEqual([commits,stages],[1,1]);
  assert.equal(sessionStore.slots.a,undefined);
  assert.equal(localStore.wla_worker_state_v1.slots.a,undefined);
  assert.equal(localStore.wla_worker_state_v1.slots.b.generation,101);
});

test('idle reload and ping cannot resurrect an obsolete local binding from an explicitly cleared session', async () => {
  for (const method of ['ping','extension.reloadIdle']) {
    const {bg,chromeMock:chrome,sessionStore,localStore}=workers();
    const version='c'.repeat(64);
    bg.buildInfo=async()=>({buildId:version});
    localStore.wla_worker_state_v1=structuredClone(sessionStore);
    sessionStore.slots={};sessionStore.workerWindowIds=[];
    chrome.runtime.reload=()=>{};
    await bg.dispatchRPC(method,{profileId:'default',buildId:version});
    chrome.storage.session.get=async()=>({});
    assert.deepEqual(Object.keys((await bg.loadState()).slots),[],method);
  }
});

test('an uncommitted open releases only its own untouched background tab', async () => {
  for (const mode of ['initial','pending','visible','redirect','moved','different','failed']) {
    const {bg,chromeMock:chrome,sessionStore}=workers();
    delete sessionStore.slots.c;
    const removed=[];
    bg.createWorkerTab=async()=>({tabId:50,windowId:51,ownsWindow:true});
    const get=chrome.tabs.get;
    const url='https://gemini.google.com/app';
    chrome.tabs.get=async id=>id!==50?get(id):({id,windowId:mode==='moved'?10:51,url:mode==='pending'?'about:blank':mode==='different'?url+'/foreign123':url,pendingUrl:mode==='pending'?url:mode==='redirect'?'https://example.org/':''});
    chrome.windows.get=async id=>({id,state:mode==='visible'?'normal':'minimized',focused:mode==='visible'});
    chrome.storage.local.set=async()=>{throw Error('write failure');};
    chrome.tabs.remove=async id=>{if (mode==='failed') throw Error('remove failure');removed.push(id);};
    chrome.windows.remove=()=>assert.fail('never close the host');
    await assert.rejects(bg.dispatchRPC('worker.open',{slot:'new',authUser:0}),{code:['initial','pending'].includes(mode)?'WORKER_STATE_UNAVAILABLE':'CLEANUP_UNVERIFIED'});
    assert.deepEqual(removed,['initial','pending'].includes(mode)?[50]:[],mode);
    assert.equal(sessionStore.slots.new,undefined);
  }
});

test('failure to persist a recycle cannot fall through to physical close', async () => {
  for (const layer of ['session','local']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    let removed=0;
    chrome.tabs.remove = chrome.windows.remove = async () => {removed++;};
    chrome.storage[layer].set = async () => {throw Error('quota');};
    await assert.rejects(bg.dispatchRPC('worker.close',{slot:'a',recycle:true,generation:100}),{code:'WORKER_STATE_UNAVAILABLE'});
    assert.equal(removed,0);
    assert.equal(sessionStore.slots.a.generation,100);
    assert.equal(sessionStore.warmPool.length,0);
  }
});

test('an intermittent tab lookup cannot clear an unresolved slot', async () => {
  for (const method of ['ping','worker.inspect']) {
    const {bg,sessionStore,chromeMock:chrome} = workers();
    sessionStore.slots.a.submitUnknown = true;
    let reads = 0;
    const get = chrome.tabs.get;
    chrome.tabs.get = async id => {
      if (id === 1 && ++reads === (method === 'ping' ? 1 : 2)) throw Error('temporary lookup failure');
      return get(id);
    };
    await assert.rejects(bg.dispatchRPC(method,{slot:'a',generation:100}),{code:'WORKER_STATE_UNAVAILABLE'});
    assert.equal((await bg.dispatchRPC('ping',{})).slots.a.submitUnknown,true);
    await assert.rejects(bg.dispatchRPC('worker.send',{slot:'a',prompt:'new'}),{code:'SUBMIT_UNKNOWN'});
  }
});

test('a lost attachment receipt blocks mutation, repeat upload and unreviewed close', async () => {
  for (const mode of ['injection','empty','preview','timeout','invalid','expired','changed']) {
    const {bg,sessionStore,chromeMock:chrome} = workers();
    let injections = 0, checks = 0;
    const args = {slot:'a',generation:100,filename:'example.txt',base64:'YQ=='};
    bg.execAdapter = async (_, name) => {
      if (name === 'uploadInject') {
        injections++;
        if (mode === 'injection') throw Error('private upload detail');
        if (mode === 'empty') return null;
        if (mode === 'expired') args.deadlineUnixMs = 1;
        return {ok:true};
      }
      assert.equal(name,'uploadCheck');
      checks++;
      if (mode === 'preview') throw Error('private preview detail');
      if (mode === 'changed') chrome.tabs.get = async id => ({id,windowId:10,url:'https://gemini.google.com/u/2/app'});
      return {ready: mode === 'invalid' ? 'false' : mode !== 'timeout'};
    };
    await assert.rejects(bg.dispatchRPC('worker.uploadFile',args), err => err.code==='UPLOAD_UNKNOWN' && !/private/.test(err.message));
    delete args.deadlineUnixMs;
    assert.equal(sessionStore.slots.a.uploadCount,1);
    if (mode === 'timeout') assert.equal(checks,40);
    for (const method of ['worker.uploadFile','worker.send','worker.prepareNeon','worker.open']) {
      await assert.rejects(bg.dispatchRPC(method,{...args,prompt:'new'}),{code:'UPLOAD_UNKNOWN'});
    }
    assert.equal(injections,1);
    const close = await bg.dispatchRPC('worker.close',{slot:'a',generation:100,recycle:true});
    assert.equal(close.closed,false);
    assert.equal(close.reason,'UPLOAD_UNKNOWN');
    assert.equal(sessionStore.slots.a.generation,100);
  }
});

test('a restarted worker cannot implicitly adopt a prior upload or select its review tab', async () => {
  const {bg,sessionStore,active} = workers();
  sessionStore.slots.b.uploadCount = 1;
  bg.execAdapter = async (_,method) => {
    assert.equal(method,'pollWorker');
    return {state:'done',responseBound:true,respReady:true,path:'/app/unrelated123'};
  };
  const evidence = {};
  const result = await bg.dispatchRPC('worker.poll',{slot:'b',generation:101,activate:true,evidence});
  assert.equal(result.state,'upload_unknown');
  assert.equal(result.observedState,'done');
  assert.equal(result.responseBound,false);
  assert.equal(result.reviewRequired,true);
  assert.equal(evidence.stage,'UPLOAD');
  assert.equal(active.get(10),1);
  assert.equal(sessionStore.slots.b.chatId,undefined);
  await assert.rejects(bg.dispatchRPC('worker.close',{slot:'b',generation:102,reviewed:true}),{code:'SLOT_CHANGED'});
  assert.equal((await bg.dispatchRPC('worker.close',{slot:'b',generation:101,reviewed:true})).closed,true);
});

test('post-upload rendering needs an exclusive window, matching count and confirmed upload in this worker',async()=>{
  for(const mode of ['ok','count','restart','unknown','notExclusive','wrongStage']) {
    const {bg,chromeMock:c,sessionStore:s}=workers();
    Object.assign(s.slots.d,{ownsWindow:true,edgeExclusive:mode!=='notExclusive'});
    const tab=await c.tabs.get(4);
    c.windows.get=async id=>({id,state:'minimized',focused:false,tabs:[tab]});
    let marks=0;
    bg.execAdapter=async(_,method,args)=>{
      if(method==='uploadInject')return {ok:true};
      if(method==='uploadCheck')return {ready:true};
      assert.equal(method,'edgeRender');assert.deepEqual([...args[3]],['one.txt']);marks++;return {armed:true};
    };
    if(mode==='restart')s.slots.d.uploadCount=1;
    else await bg.dispatchRPC('worker.uploadFile',{slot:'d',generation:103,filename:'one.txt',base64:'YQ=='});
    if(mode==='unknown')s.slots.d.submitUnknown=true;
    const render=()=>bg.dispatchRPC('worker.edgeRender',{slot:'d',generation:103,phase:'arm',marker:'c'.repeat(32),attachmentCount:mode==='count'?2:mode==='wrongStage'?0:1});
    if(mode==='ok')assert.equal((await render()).armed,true);
    else await assert.rejects(render);
    assert.equal(marks,Number(mode==='ok'),mode);assert.equal(s.slots.d.uploadCount,1);
  }
});

test('confirmed attachment rejection releases its reservation, not prior attachments', async () => {
  const {bg,sessionStore} = workers();
  let checks = 0;
  bg.execAdapter = async (_, method) => method === 'uploadInject' ? {ok:true} : ++checks === 1 ? {ready:true} : {ready:false,rejected:true};
  const upload = filename => bg.dispatchRPC('worker.uploadFile',{slot:'a',filename,base64:'YQ=='});
  await upload('one.txt');
  await assert.rejects(upload('two.txt'),{code:'UPLOAD_REJECTED'});
  assert.equal(sessionStore.slots.a.uploadCount,1);
  await assert.rejects(upload('one.txt'),{code:'UPLOAD_DUPLICATE'});
  assert.equal((await bg.dispatchRPC('worker.close',{slot:'a',generation:100})).closed,true);
});

test('only an untouched inactive blank can be transferred to a minimized window', async () => {
  for (const change of ['none','selected','navigated','moved','restored']) {
    const {bg, chromeMock: chrome} = workers();
    let tab, moved = 0, edits = 0;
    chrome.windows.getAll = async () => [{id:70, type:'normal', state:'normal', focused:false}];
    chrome.tabs.create = async opts => {
      assert.deepEqual({...opts},{windowId:70,url:'about:blank',active:false});
      tab={...opts,id:91,status:'complete'};
      return {...tab};
    };
    chrome.tabs.get = async () => {
      if(change==='selected') tab.active=true;
      if(change==='navigated') tab.pendingUrl='https://example.org/';
      if(change==='moved') tab.windowId=75;
      return {...tab};
    };
    chrome.tabs.remove = chrome.windows.update = async () => {edits++;};
    chrome.windows.create = async opts => {
      moved++;
      assert.deepEqual({...opts},{tabId:91, focused:false, state:'minimized'});
      tab.windowId=80;
      return {id:80,tabs:[tab]};
    };
    chrome.windows.get = async id => ({id,state:change==='restored'?'normal':'minimized',focused:false});
    chrome.tabs.update = async (id, opts) => {
      assert.equal(tab.windowId,80);assert.equal(id,91);assert.deepEqual({...opts},{url:'https://gemini.google.com/app'});edits++;
    };
    const open=bg.createBackgroundWindow('https://gemini.google.com/app');
    if(change==='none') assert.equal((await open).id,80);
    else await assert.rejects(open,{code:change==='restored'?'WORKER_WINDOW_VISIBLE':'TAB_WINDOW_MISMATCH'});
    assert.equal(moved,Number(['none','restored'].includes(change)));
    assert.equal(edits,Number(change==='none'));
  }
});

test('only a committed, owned, minimized new worker initializes rendering during load', async () => {
  for (const scenario of ['loading','committed-late','complete','ordinary','moved','redirected','restored','stale','wrong-user','changed-chat','injection-failed']) {
    const {bg, chromeMock:chrome, sessionStore} = workers();
    const info = {...sessionStore.slots.a, ownsWindow:true};
    const opened = {slot:'a',info,kind:'created',targetUrl:'https://gemini.google.com/app'};
    const evidence = {};
    let tick = 0;
    const injections = [];
    bg.sleep = async () => { if (++tick > 3) throw Error('unexpected wait'); };
    chrome.tabs.get = async id => ({id, windowId:scenario === 'moved' ? 20 : 10,
      status:tick >= 2 || scenario === 'complete' ? 'complete' : 'loading',
      url:scenario === 'committed-late' && !tick ? 'about:blank' : scenario === 'wrong-user' ? 'https://gemini.google.com/u/2/app' :
        scenario === 'changed-chat' ? 'https://gemini.google.com/app/other123' : opened.targetUrl,
      pendingUrl:scenario === 'redirected' && tick < 2 ? 'https://example.org/' : ''});
    if (scenario === 'restored') chrome.windows.get = async id => ({id, state:'normal', focused:false});
    if (scenario === 'stale') sessionStore.slots.a.generation++;
    chrome.scripting.executeScript = async opts => {
      injections.push([tick,opts.world,opts.target.tabId,opts.injectImmediately,...opts.files]);
      if (scenario === 'injection-failed') throw Error('navigation');
      return [{frameId:0}];
    };
    const result = await bg.waitTabComplete(1,20000,scenario === 'ordinary' ? undefined : opened,{evidence});
    assert.equal(result.status,'complete');
    const eligible = ['loading','committed-late','injection-failed'].includes(scenario);
    assert.deepEqual(injections,eligible ? [[Number(scenario==='committed-late'),'MAIN',1,true,'page_hook.js']] : [],scenario);
    assert.equal(Boolean(evidence.earlyHook),eligible && scenario !== 'injection-failed',scenario);
  }
});

test('a transfer still reporting about:blank cannot complete before the actual app commit', async () => {
  for (const phase of ['active','expired','moved']) {
    const {bg,chromeMock:chrome,sessionStore}=workers();
    const info={...sessionStore.slots.a,ownsWindow:true};
    const opened={slot:'a',info,kind:'created',targetUrl:'https://gemini.google.com/app'};
    const params={evidence:{}};
    let step=0,init=0;
    chrome.tabs.get=async id=>({id,windowId:step && phase==='moved'?20:10,url:step?opened.targetUrl:'about:blank',status:step===1?'loading':'complete'});
    const listeners=new Set();
    chrome.tabs.onUpdated={addListener:fn=>listeners.add(fn),removeListener:fn=>listeners.delete(fn)};
    chrome.scripting.executeScript=async opts=>{assert.equal(opts.files[0],'page_hook.js');init++;return [{frameId:0,documentId:'app'}];};
    bg.sleep=async ms=>{
      assert.ok(++step<=2);
      if (phase==='expired') params.deadlineUnixMs=1;
      if (step===1) {
        assert.equal(listeners.size,1);
        for(const fn of listeners) fn(1,{url:opened.targetUrl},await chrome.tabs.get(1));
      }
    };
    const call=bg.waitTabComplete(1,20000,opened,params);
    if (phase==='expired') await assert.rejects(call,{code:'EXT_TIMEOUT'});
    else assert.equal((await call).url,opened.targetUrl);
    assert.equal(init,Number(phase==='active'));
    assert.equal(listeners.size,0);
  }
});

test('startup frames are limited to the initial document and current minimized binding', async () => {
  for (const mode of ['ready','moved','restored','stale','redirect','missing','expired']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    const info = {...sessionStore.slots.a,ownsWindow:true};
    const opened = {slot:'a',info,kind:'created',targetUrl:'https://gemini.google.com/app'};
    const params = {evidence:{}};
    let tick=0,pulses=0;
    chrome.tabs.get = async id=>({id,windowId:tick && mode==='moved'?40:10,status:tick>=3?'complete':'loading',url:opened.targetUrl,pendingUrl:tick && tick<3 && mode==='redirect'?'https://example.org/':''});
    chrome.scripting.executeScript = async opts=>{
      if (opts.files) return [{frameId:0,documentId:mode==='missing'?undefined:'first'}];
      assert.equal(opts.world,'MAIN');
      assert.deepEqual([...opts.target.documentIds],['first']);
      assert.equal(opts.target.tabId,1);
      pulses++;
      return [{frameId:0,documentId:'first',result:2}];
    };
    bg.sleep=async()=>{
      assert.ok(++tick<=3);
      if (mode==='restored') chrome.windows.get=async id=>({id,focused:true,state:'normal'});
      if (mode==='stale') sessionStore.slots.a.generation++;
      if (mode==='expired') params.deadlineUnixMs=1;
    };
    const call=bg.waitTabComplete(1,20000,opened,params);
    if (mode==='expired') await assert.rejects(call,{code:'EXT_TIMEOUT'});
    else await call;
    assert.equal(pulses,mode==='ready'?2:0,mode);
    assert.equal(params.evidence.startupFrames||0,pulses*2);
  }
});

test('a completed generation request during send is diagnostic only, scoped to one tab and one attempt', async () => {
  for (const scope of ['same','other','batch','before']) {
    const {bg,emitWebRequestStart,emitWebRequestCompleted,sessionStore} = workers();
    const emit = () => {
      const event = {tabId:scope === 'other' ? 2 : 1,requestId:'test',url:'https://gemini.google.com/'+(scope === 'batch' ? 'batchexecute' : 'StreamGenerate')};
      emitWebRequestStart(event);
      emitWebRequestCompleted(event);
    };
    if (scope === 'before') emit();
    bg.execAdapter = async (_, name) => {
      if (name === 'sendGate') return {ok:true,uqCount:0};
      if (scope !== 'before') emit();
      return {ok:false,reason:'SUBMIT_UNKNOWN',triggered:true};
    };
    const evidence = {};
    await assert.rejects(bg.dispatchRPC('worker.send',{slot:'a',prompt:'test',evidence}),{code:'SUBMIT_UNKNOWN'});
    assert.equal(evidence.generationRequest,scope==='same');
    assert.ok(sessionStore.slots.a.submitUnknown && !evidence.accepted);
  }
});

test('late generation observations are scoped to the original tab, generation and send attempt', async () => {
  const {bg,sessionStore,emitWebRequestStart,emitWebRequestCompleted} = workers();
  bg.execAdapter = async (_, name) => {
    if (name === 'sendGate') return {ok:true,uqCount:0};
    if (name === 'sendPrompt') return {ok:true,acknowledged:true,uqCount:1};
    return {state:'running',uqCount:1,respCount:0};
  };
  const emit = (id, path) => {
    const event = {tabId:id,requestId:'test',url:'https://gemini.google.com/_/'+path};
    emitWebRequestStart(event);
    emitWebRequestCompleted(event);
  };
  const send = async () => {
    const evidence = {};
    await bg.dispatchRPC('worker.send',{slot:'a',prompt:'new',evidence});
    return evidence;
  };
  const poll = async () => {
    const evidence = {};
    await bg.dispatchRPC('worker.poll',{slot:'a',readOnly:true,evidence});
    return evidence;
  };
  const first = await send();
  emit(2,'StreamGenerate');
  emit(1,'batchexecute?label=StreamGenerate');
  const batch = await poll();
  assert.equal(batch.generationRequest,false);
  assert.equal(batch.batchRequests,1);
  assert.equal(first.batchRequests,0);
  emit(1,'StreamGenerate');
  assert.equal((await poll()).generationRequest,true);
  assert.equal(first.generationRequest,false);
  await send();
  assert.equal((await poll()).generationRequest,false);
  sessionStore.slots.a.generation++;
  emit(1,'StreamGenerate');
  assert.equal((await poll()).generationRequest,undefined);
});

test('a restore before or during tab selection blocks page operations', async () => {
  for (const beforeSelection of [true, false]) {
    const {bg, chromeMock: chrome, active} = workers();
    let edits = 0;
    chrome.windows.get = async id => ({id, state: beforeSelection || active.get(10) === 2 ? 'normal' : 'minimized', focused: false});
    chrome.windows.update = async () => { edits++; };
    bg.execAdapter = async () => { edits++; };
    await assert.rejects(bg.dispatchRPC('worker.send', {slot:'b', prompt:'hello'}), {code:'WORKER_WINDOW_VISIBLE'});
    assert.equal(edits, 0);
    assert.equal(active.get(10), beforeSelection ? 1 : 2);
  }
});

test('restoring a worker while a composer is loading prevents submission', async () => {
  const {bg, chromeMock: chrome, sessionStore} = workers();
  let restored = false;
  chrome.windows.get = async id => ({id, state: restored ? 'normal' : 'minimized', focused: restored});
  bg.execAdapter = async (_, op) => {
    assert.equal(op, 'sendGate');
    restored = true;
    return {ok: true};
  };
  await assert.rejects(bg.dispatchRPC('worker.send', {slot:'a', prompt:'test'}), {code:'WORKER_WINDOW_VISIBLE'});
  assert.ok(!sessionStore.slots.a.submitUnknown);
});

test('a background account open does not select a user tab', async () => {
  const {bg, chromeMock: chrome} = workers();
  chrome.tabs.query = async () => [{id:100, windowId:99, url:'https://gemini.google.com/app', active:false}];
  const updates = [];
  chrome.tabs.update = chrome.windows.update = async (...args) => updates.push(args);
  const opened = await bg.dispatchRPC('accounts.open', {authUser:0, focused:false});
  assert.equal(opened.tabId, 100);
  assert.deepEqual(updates, []);
});

test('parked draft prevents navigation, dispatch and unreviewed cleanup', async () => {
  const {bg, sessionStore, chromeMock: chrome} = workers();
  await bg.dispatchRPC('worker.close', {slot:'a', recycle:true});
  chrome.tabs.reload = chrome.tabs.update = () => assert.fail('unexpected navigation');
  bg.execAdapter = async (_, name, args) => {
    assert.equal(name, 'workerDocument');
    assert.equal(args[0], true);
    return {code:'EDITOR_DRAFT_RETAINED'};
  };
  await assert.rejects(bg.dispatchRPC('worker.open', {slot:'new'}), {code:'EDITOR_DRAFT_RETAINED'});
  for (const method of ['worker.open','worker.prepareNeon','worker.send','worker.uploadFile']) {
    await assert.rejects(bg.dispatchRPC(method, {slot:'new'}), {code:'WORKER_RESET_PENDING'});
  }
  assert.equal((await bg.dispatchRPC('worker.close', {slot:'new'})).closed, false);
  await bg.dispatchRPC('worker.closeIdle', {idleMs:0});
  assert.equal(sessionStore.slots.new.resetPending, true);
});

test('reloading the same app URL waits outside the window lock and rejects a changed account', async () => {
  const {bg, chromeMock: chrome, sessionStore} = workers();
  await bg.dispatchRPC('worker.close', {slot:'a', recycle:true});
  let reloads = 0;
  chrome.tabs.reload = async () => {reloads++;};
  bg.execAdapter = async (_, name, args) => {
    assert.equal(name, 'workerDocument');
    return args[0] ? {marked:true} : {ready:false};
  };
  bg.sleep = async () => {
    await bg.withWindowOp(10, {}, async () => {});
    chrome.tabs.get = async id => ({id, windowId:10, status:'complete', url:'https://gemini.google.com/u/1/app'});
  };
  const get = chrome.tabs.get;
  chrome.tabs.get = async id => ({...await get(id), status:'complete'});
  await assert.rejects(bg.dispatchRPC('worker.open', {slot:'new'}), {code:'WORKER_PAGE_CHANGED'});
  assert.equal(reloads, 1);
  assert.equal(sessionStore.slots.new.resetPending, true);
});

test('failed script load on a cold Quill page stops preparation before editing, even after mode changes', async () => {
  for (const mode of ['failed','healthy','ordinary','other-document','unavailable']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    const evidence={};
    let calls=0;
    chrome.scripting.executeScript = async opts => {
      assert.equal(opts.target.tabId,1);
      assert.equal(opts.world,'MAIN');
      calls++;
      if (mode==='unavailable') throw Error('no document');
      return [{frameId:0,result:{failedScripts:mode==='healthy'?0:2,rafFallback:50,rafNative:0,private:'secret'}}];
    };
    bg.execAdapter = async (_,op) => {
      assert.equal(op,'prepareNeon');
      if (mode==='other-document') sessionStore.slots.a.generation++;
      return {isTaskMode:true,isNeon:true,mode:'Neon',quillStart:mode!=='ordinary'};
    };
    const call = bg.dispatchRPC('worker.prepareNeon',{slot:'a',generation:100,evidence});
    if (mode==='other-document') await assert.rejects(call,{code:'SLOT_CHANGED'});
    else if (mode==='failed') {
      const result=await call;
      assert.equal(result.ready,false);
      assert.equal(result.errorCode,'WORKER_SCRIPT_LOAD_FAILED');
      assert.equal(evidence.failedScripts,2);
    } else assert.equal((await call).ready,true);
    if (mode==='ordinary') assert.equal(calls,0);
    assert.doesNotMatch(JSON.stringify(evidence),/secret/);
  }
});

test('Quill startup never declares a transient ready state usable for editing', async () => {
  for (const stable of [true,false]) {
    const {bg} = workers();
    let attempts = 0;
    bg.execAdapter=async (_,method)=>{
      assert.equal(method,'prepareNeon');
      attempts++;
      return {isTaskMode:true,isNeon:true,mode:'Neon',quillPending:!stable || attempts<4,settledAnimations:attempts===2?2:0};
    };
    const evidence={};
    const result=await bg.dispatchRPC('worker.prepareNeon',{slot:'a',maxAttempts:5,evidence});
    assert.equal(result.ready,stable);
    assert.equal(attempts,stable?4:5);
    assert.equal(evidence.settledAnimations,2);
    if (!stable) assert.equal(result.errorCode,'TASK_NOT_READY');
  }
});

test('recycled pages need consecutive Neon Task observations after a transient ready state', async () => {
  const { bg, sessionStore } = workers();
  sessionStore.slots.a.recycled = true;
  let checks = 0;
  bg.execAdapter = async (_, method) => {
    assert.equal(method, 'prepareNeon');
    checks++;
    return { isTaskMode:true, isNeon:checks !== 3, mode:checks === 3 ? '' : 'Neon' };
  };
  const ready = await bg.dispatchRPC('worker.prepareNeon', {slot:'a'});
  assert.equal(ready.ready, true);
  assert.equal(checks, 7);
  checks = 0;
  assert.equal((await bg.dispatchRPC('worker.prepareNeon', {slot:'b'})).ready, true);
  assert.equal(checks, 1);
});

test("empty-page startup traffic is distinct from a real generation stream", async () => {
  const { bg } = workers();
  bg.execAdapter = async () => ({ state: "idle", uqCount: 0, respCount: 0 });
  const poll = () => bg.dispatchRPC("worker.poll", { slot: "a", readOnly: true });
  bg.trackTabRequestStart(1, "startup", "https://gemini.google.com/_/batchexecute");
  assert.equal((await poll()).activeFetches, 0);
  bg.trackTabRequestStart(1, "stream", "https://gemini.google.com/_/StreamGenerate");
  assert.equal((await poll()).generating, true);
  bg.execAdapter = async () => ({ state: "done", uqCount: 1, respCount: 1 });
  assert.equal((await poll()).activeFetches, 2);
});

test("reload checks loaded build, profile and retained slots before scheduling", async () => {
  const { bg, chromeMock, sessionStore } = workers();
  const version = "a".repeat(64);
  bg.buildInfo = async () => ({ buildId: version });
  const reload = (id = version) => bg.dispatchRPC("extension.reloadIdle", { profileId: "default", buildId: id });
  await assert.rejects(reload("b".repeat(64)), { code: "EXT_PROFILE_CHANGED" });
  await assert.rejects(reload(), { code: "SLOT_BUSY" });
  sessionStore.slots = {};
  let scheduled;
  let count = 0;
  chromeMock.runtime.reload = () => count++;
  bg.setTimeout = fn => { scheduled = fn; };
  assert.equal((await reload()).scheduled, true);
  await assert.rejects(bg.dispatchRPC("worker.open", { slot: "busy" }), { code: "EXT_RELOADING" });
  scheduled();
  assert.equal(count, 1);
});

test("shared window protects a pending submit; passive poll and other windows still advance", { timeout: 3000 }, async () => {
  const { bg, active } = workers();
  const sending = Promise.withResolvers();
  const release = Promise.withResolvers();
  const history = [];
  bg.execAdapter = async (tab, name) => {
    history.push(`${tab}:${name}`);
    if (name === "sendGate") return { ok: true, uqCount: 0 };
    if (name === "sendPrompt") {
      sending.resolve();
      await release.promise;
      assert.equal(active.get(10), 1);
      return { ok: true, acknowledged: true, uqCount: 1 };
    }
    if (name === "prepareNeon") return { isTaskMode: true, isNeon: true };
    if (name === "pollWorker") return { state: "running" };
    throw new Error(name);
  };
  const send = bg.dispatchRPC("worker.send", { slot: "a", prompt: "test" });
  await sending.promise;
  const prepare = bg.dispatchRPC("worker.prepareNeon", { slot: "b" });
  await bg.dispatchRPC("worker.poll", { slot: "c" });
  await bg.dispatchRPC("worker.prepareNeon", { slot: "d" });
  assert.equal(history.includes("2:prepareNeon"), false);
  assert.equal(history.includes("3:pollWorker"), true);
  assert.equal(history.includes("4:prepareNeon"), true);
  await assert.rejects(bg.dispatchRPC("worker.close", { slot: "a" }), { code: "SLOT_BUSY" });
  release.resolve();
  await Promise.all([send, prepare]);
  assert.equal(active.get(10), 2);
});

test("queued operation checks deadline and generation before entering the page, even after a rejected lock holder", async () => {
  const { bg, sessionStore, active } = workers();
  const release = Promise.withResolvers();
  const holding = bg.withWindowOp(10, {}, () => release.promise);
  const expired = { deadlineUnixMs: Date.now() + 10000 };
  const blocked = bg.withWindowOp(10, expired, () => assert.fail("expired operation ran"));
  const stale = bg.withActiveWorker("b", { ...sessionStore.slots.b }, {}, () => assert.fail("stale operation ran"));
  sessionStore.slots.b.generation++;
  expired.deadlineUnixMs = 1;
  release.reject(new Error("failed action"));
  await assert.rejects(holding, /failed action/);
  await assert.rejects(blocked, { code: "WINDOW_QUEUE_TIMEOUT" });
  await assert.rejects(stale, { code: "SLOT_CHANGED" });
  assert.equal(active.get(10), 1);
  assert.equal(await bg.withWindowOp(10, {}, () => 42), 42);
});

test("an incomplete success receipt retains the original slot and never permits a second click", async () => {
  for (const receipt of [{ok:true}, {ok:true, acknowledged:false}, {ok:true, acknowledged:'true'}]) {
    const { bg, sessionStore } = workers();
    let clicks = 0;
    bg.execAdapter = async (_, name) => {
      if (name === 'sendGate') return {ok:true, uqCount:0};
      assert.equal(name, 'sendPrompt');
      clicks++;
      return receipt;
    };
    const evidence = {};
    const send = () => bg.dispatchRPC('worker.send', {slot:'a', prompt:'sample', evidence});
    await assert.rejects(send(), {code:'SUBMIT_UNKNOWN'});
    assert.equal(sessionStore.slots.a.submitUnknown, true);
    assert.ok(!evidence.accepted);
    await assert.rejects(send(), {code:'SUBMIT_UNKNOWN'});
    assert.equal(clicks, 1);
  }
});

test('preflight draft detection cannot reload, switch modes or inject', async () => {
  for (const method of ['worker.prepareNeon','worker.send']) {
    const {bg, sessionStore, chromeMock} = workers();
    let calls = 0;
    chromeMock.tabs.reload = () => assert.fail('unexpected reload');
    bg.execAdapter = async (_, name, args) => {
      calls++;
      assert.equal(args.at(-1),true);
      if (method === 'worker.prepareNeon') {
        assert.equal(name,'prepareNeon');
        return {errorCode:'EDITOR_DRAFT_RETAINED'};
      }
      assert.equal(name,'sendGate');
      return {ok:false,code:'EDITOR_DRAFT_RETAINED'};
    };
    await assert.rejects(bg.dispatchRPC(method,{slot:'a',prompt:'sample'}),{code:'EDITOR_DRAFT_RETAINED'});
    await bg.dispatchRPC('worker.closeIdle',{idleMs:0});
    assert.equal(sessionStore.slots.a.draftReview,'EDITOR_DRAFT_RETAINED');
    assert.equal(calls,1);
  }
});

test('draft refusals survive all automatic cleanup until the exact generation is reviewed', async () => {
  for (const reason of ['EDITOR_DRAFT_RETAINED','EDITOR_CHANGED','INJECT_INCOMPLETE']) {
    const {bg, sessionStore} = workers();
    let injections = 0;
    bg.execAdapter = async (_, name) => {
      if (name === 'sendGate') return {ok:true, uqCount:0};
      injections++;
      return {ok:false, reason, boxLen:15};
    };
    const send = () => bg.dispatchRPC('worker.send', {slot:'a', prompt:'sample'});
    await assert.rejects(send(), {code:reason});
    assert.equal(sessionStore.slots.a.submitUnknown,false);
    await assert.rejects(send(), {code:reason});
    assert.equal(injections,1);
    await bg.dispatchRPC('worker.closeIdle',{idleMs:0});
    await bg.dispatchRPC('worker.close',{all:true});
    assert.equal(sessionStore.slots.a.generation,100);
    for (const args of [{reviewed:true},{generation:100,recycle:true}]) {
      assert.equal((await bg.dispatchRPC('worker.close',{slot:'a',...args})).closed,false);
    }
    await assert.rejects(bg.dispatchRPC('worker.close',{slot:'a',reviewed:true,generation:101}),{code:'SLOT_CHANGED'});
    const closed = await bg.dispatchRPC('worker.close',{slot:'a',reviewed:true,generation:100,recycle:true});
    assert.equal(closed.closed,true);
    assert.ok(!closed.recycled);
    assert.equal(sessionStore.warmPool.length,0);
  }
});

test('review polls stay passive, preserve observations and never promote an unknown receipt', async () => {
  for (const state of ['running','idle','needs_flush','done']) {
    const {bg, sessionStore, active} = workers();
    sessionStore.slots.b.submitUnknown = true;
    let polls = 0;
    bg.execAdapter = async (_, method) => {
      assert.equal(method,'pollWorker');
      polls++;
      return {state,uqCount:1,respCount:1,responseBound:true,respReady:true,msgText:'late answer',path:'/app/other1234'};
    };
    const evidence = {};
    const result = await bg.dispatchRPC('worker.poll',{slot:'b',generation:101,activate:true,evidence});
    assert.equal(active.get(10),1);
    assert.equal(polls,1);
    assert.equal(result.state,'submit_unknown');
    assert.equal(result.observedState,state);
    assert.equal(result.reviewRequired,true);
    assert.equal(result.uqCount,1);
    assert.equal(result.respCount,1);
    assert.equal(result.responseBound,false);
    assert.equal(evidence.responseBound,false);
    assert.equal(evidence.stage,'SUBMIT');
    assert.equal(sessionStore.slots.b.chatId,undefined);
    for (const reviewed of ['false',1,{}]) {
      const r = await bg.dispatchRPC('worker.close',{slot:'b',generation:101,reviewed});
      assert.equal(r.closed,false);
    }
    assert.equal(sessionStore.slots.b.submitUnknown,true);
  }
});

test("lost receipt retains the slot through idle cleanup and refuses another click", async () => {
  const { bg, sessionStore } = workers();
  let clicks = 0;
  bg.execAdapter = async (_, name) => {
    if (name === "sendGate") return { ok: true, uqCount: 0 };
    clicks++;
    throw new Error("lost response");
  };
  const send = () => bg.dispatchRPC("worker.send", { slot: "a", prompt: "test" });
  await assert.rejects(send(), { code: "SUBMIT_UNKNOWN" });
  await bg.dispatchRPC("worker.closeIdle", { idleMs: 0 });
  assert.equal(sessionStore.slots.a.submitUnknown, true);
  await assert.rejects(send(), { code: "SUBMIT_UNKNOWN" });
  assert.equal(clicks, 1);
});

test("upload wait releases the active window; both targets must survive until submit", { timeout: 3000 }, async () => {
  const { bg } = workers();
  const waiting = Promise.withResolvers();
  const resume = Promise.withResolvers();
  bg.sleep = async (ms) => { if (ms === 1200) { waiting.resolve(); await resume.promise; } };
  let sent = false;
  bg.execAdapter = async (_, name, args) => {
    if (name === "uploadInject") return { ok: true };
    if (name === "uploadCheck") return { ready: true };
    if (name === "prepareNeon") return { isTaskMode: true, isNeon: true };
    if (name === "sendGate") return { ok: true };
    if (name === "verifyUploads") {
      assert.deepEqual([...args[0]], ["clip.mp3", "notes.mid"]);
      return { ok: false, code: "UPLOAD_PREVIEW_LOST" };
    }
    sent = true;
  };
  const upload = (filename) => bg.dispatchRPC("worker.uploadFile", { slot: "a", filename, base64: "AA==" });
  const first = upload("clip.mp3");
  await waiting.promise;
  await bg.dispatchRPC("worker.prepareNeon", { slot: "b" });
  resume.resolve();
  await first;
  await upload("notes.mid");
  await assert.rejects(bg.dispatchRPC("worker.send", { slot: "a", prompt: "test" }), { code: "UPLOAD_PREVIEW_LOST" });
  assert.equal(sent, false);
});

test("worker.uploadFile extends polling beyond 40 checks while an attachment preview is loading, but still times out at 40 when idle", async () => {
  const { bg } = workers();
  let polls = 0;
  bg.execAdapter = async (_, name) => {
    if (name === "uploadInject") return { ok: true, beforePreviewCount: 0, beforeImgCount: 0 };
    if (name === "uploadCheck") {
      polls++;
      if (polls < 45) return { ready: false, loading: true, previewDelta: true, previewCount: 1 };
      return { ready: true, loading: false, previewDelta: true, previewCount: 1, chips: ["target"] };
    }
    return { ok: true };
  };
  const okRes = await bg.dispatchRPC("worker.uploadFile", { slot: "a", filename: "large.flac", base64: "AA==" });
  assert.equal(okRes.uploaded, true);
  assert.equal(okRes.polls, 45);

  const idleEnv = workers();
  let idlePolls = 0;
  idleEnv.bg.execAdapter = async (_, name) => {
    if (name === "uploadInject") return { ok: true, beforePreviewCount: 0, beforeImgCount: 0 };
    if (name === "uploadCheck") {
      idlePolls++;
      return { ready: false, loading: false, previewDelta: false, previewCount: 0 };
    }
    return { ok: true };
  };
  await assert.rejects(
    idleEnv.bg.dispatchRPC("worker.uploadFile", { slot: "a", filename: "stuck.flac", base64: "AA==" }),
    (err) => err.code === "UPLOAD_UNKNOWN" && /polls=40/.test(err.message)
  );
  assert.equal(idlePolls, 40);
});

test('inspection never returns a result from a replaced slot, even during a read-only call', async () => {
  const { bg, sessionStore } = workers();
  let inspections = 0;
  bg.inspectWorkerTabDOM = async () => {
    inspections++;
    sessionStore.slots.a = {...sessionStore.slots.a, generation: 101};
    return {lastModelTail: 'stale'};
  };
  const inspect = generation => bg.dispatchRPC('worker.inspect', {slot:'a',generation});
  await assert.rejects(inspect(99), {code:'SLOT_CHANGED'});
  await assert.rejects(inspect(100), {code:'SLOT_CHANGED'});
  assert.equal(inspections, 1);
  sessionStore.slots.a.submitUnknown = true;
  const result = await bg.dispatchRPC('worker.close', {slot:'a',reviewed:true});
  assert.equal(result.closed, false);
  assert.equal(sessionStore.slots.a.generation, 101);
});

test('stale contract probes cannot inspect unowned tabs or publish after slot replacement', async () => {
  const { bg, sessionStore, sentFrames } = workers();
  let calls = 0;
  bg.executeRawContractProbe = async () => {
    calls++;
    sessionStore.slots.a.generation++;
    return {status: 'broken', adapterVersion: 'old', contracts: {}};
  };
  const probe = params => bg.dispatchRPC('worker.contractProbe', {...params, emitAlert: true});
  await assert.rejects(probe({tabId: 500}), {code:'SLOT_NOT_FOUND'});
  await assert.rejects(probe({slot:'a', tabId:2}), {code:'SLOT_CHANGED'});
  await assert.rejects(probe({slot:'a', generation:99}), {code:'SLOT_CHANGED'});
  await assert.rejects(probe({slot:'a', generation:100}), {code:'SLOT_CHANGED'});
  assert.equal(calls, 1);
  assert.equal(sentFrames.length, 0);
});

test('an unconfirmed close retains the exact worker and cannot erase an unknown submission', async () => {
  for (const failure of ['remove','redirect','pending','restored','window','review']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    const slot = failure === 'window' ? 'd' : 'a';
    const info = sessionStore.slots[slot];
    info.submitUnknown = failure === 'review';
    const get = chrome.tabs.get;
    const attempts = [];
    chrome.tabs.get = async id => {
      const tab = await get(id);
      if (failure === 'redirect') tab.url = 'https://example.org';
      if (failure === 'pending') tab.pendingUrl = 'https://gemini.google.com/app/changed123';
      return tab;
    };
    chrome.windows.get = async id => ({id,state:failure === 'restored' ? 'normal':'minimized',focused:false,tabs:[await chrome.tabs.get(info.tabId)]});
    chrome.tabs.remove = chrome.windows.remove = async id => { attempts.push(id); throw Error('refused'); };
    const result = await bg.dispatchRPC('worker.close',{slot,generation:info.generation,reviewed:true});
    assert.equal(result.closed,false,failure);
    assert.equal(result.reason,'CLEANUP_UNVERIFIED',failure);
    assert.equal(sessionStore.slots[slot].generation,info.generation);
    assert.equal(sessionStore.slots[slot].submitUnknown,info.submitUnknown);
    if (['redirect','pending','restored'].includes(failure)) assert.deepEqual(attempts,[]);
  }
});

test('bulk cleanup counts successful removals only and keeps failed warm and active bindings', async () => {
  for (const method of ['worker.closeIdle','worker.close']) {
    const {bg,chromeMock:chrome,sessionStore} = workers();
    assert.equal((await bg.dispatchRPC('worker.close',{slot:'a',recycle:true})).recycled,true);
    chrome.tabs.remove = async id => { if (id !== 3) throw Error('refused'); };
    const res = await bg.dispatchRPC(method,{all:true,idleMs:0,excludeSlots:['d']});
    assert.deepEqual([...res.closedSlots],['c']);
    assert.equal(res.closedCount,1);
    assert.deepEqual([...res.remainingSlots].sort(),['b','d']);
    assert.equal(sessionStore.warmPool[0].tabId,1);
    assert.equal(sessionStore.slots.b.generation,101);
    assert.deepEqual([...sessionStore.workerWindowIds].sort(),[10,20]);
  }
});

test('bulk close counts removed tabs including parked tabs, without inventing slot names', async () => {
  for (const method of ['worker.closeIdle', 'worker.close']) {
    const {bg, chromeMock: chrome, sessionStore} = workers();
    assert.equal((await bg.dispatchRPC('worker.close', {slot:'d', recycle:true})).recycled, true);
    chrome.windows.get = async id => ({id, state:'minimized', focused:false,
      tabs:await Promise.all((id === 20 ? [4] : [1,2,3]).map(chrome.tabs.get))});
    const removed = [];
    chrome.windows.remove = async id => removed.push(`window:${id}`);
    chrome.tabs.remove = async id => removed.push(`tab:${id}`);
    const warmOnly = method === 'worker.closeIdle';
    const result = await bg.dispatchRPC(method, {all:true, idleMs:0, excludeSlots:warmOnly ? ['a','b','c'] : ['a','b']});
    assert.deepEqual(removed.sort(), warmOnly ? ['window:20'] : ['tab:3','window:20']);
    assert.equal(result.closedCount, removed.length);
    assert.deepEqual([...result.closedSlots], warmOnly ? [] : ['c']);
    assert.deepEqual([...result.closedWindowIds], [20]);
    assert.equal(sessionStore.warmPool.length, 0);
  }
});

test('idle cleanup does not wait on a running send or close the newly completed slot', {timeout:2000}, async () => {
  const {bg, sessionStore} = workers();
  const started = Promise.withResolvers(), release = Promise.withResolvers();
  bg.execAdapter = async (_, method) => {
    if (method === 'sendGate') return {ok:true,uqCount:0};
    started.resolve();
    await release.promise;
    return {ok:true,acknowledged:true,uqCount:1};
  };
  const send = bg.dispatchRPC('worker.send',{slot:'a',prompt:'new'});
  await started.promise;
  const res = await bg.dispatchRPC('worker.closeIdle',{idleMs:0});
  assert.deepEqual([...res.closedSlots],['d']);
  assert.ok(sessionStore.slots.a.submitUnknown);
  release.resolve();
  await send;
  assert.equal(sessionStore.slots.a.submitUnknown,false);
});

test('cleanup rechecks ownership and leaves redirected, moved, and unrelated tabs open', async () => {
  const {bg, chromeMock: chrome, sessionStore} = workers();
  const tabs = [1, 2, 3, 5].map(id => ({id, windowId:10, url:'https://gemini.google.com/app'}));
  const removed = [];
  chrome.windows.get = async () => ({id:10, tabs, state:'minimized', focused:false});
  chrome.windows.remove = async id => removed.push(`window:${id}`);
  chrome.tabs.get = async id => tabs.find(t => t.id === id);
  chrome.tabs.remove = async id => removed.push(id);
  const entries = Object.values(sessionStore.slots);
  tabs[0].pendingUrl = 'https://example.org';
  tabs[1].url = 'https://www.google.com/sorry/index';
  await bg.closePlannedTabs({windowId:10,tabsToClose:entries, windowsToClose:[10]});
  assert.deepEqual(removed,[3]);
  tabs[2].windowId = 20;
  await bg.removeIdleTab(entries[2]);
  assert.deepEqual(removed,[3]);
  await assert.rejects(bg.dispatchRPC('worker.windowState', {slot:'missing', state:'minimized'}), {code:'NO_WORKER_WINDOW'});
});

test("account and conversation drift block page mutation", async () => {
  const { bg, chromeMock, sessionStore } = workers();
  bg.execAdapter = () => assert.fail("page should not be touched");
  sessionStore.slots.a.chatId = "expected-chat";
  for (const [path, code] of [["u/1/app", "AUTH_USER_MISMATCH"], ["app/different", "CONVERSATION_CHANGED"]]) {
    chromeMock.tabs.get = async (id) => ({ id, active: true, windowId: id === 4 ? 20 : 10, url: `https://gemini.google.com/${path}` });
    await assert.rejects(bg.dispatchRPC("worker.send", { slot: "a", prompt: "test" }), { code });
  }
});

test("silent no-window account probe preserves lone anchor window and refreshes plan after prepareNeon", async () => {
  const { bgCtx: bg, chromeMock: chrome } = createChromeBgEnv({ wsConnects: false });
  bg.sleep = async () => {};
  bg.findReusableGeminiTab = async () => null;
  const updated = [];
  const removed = [];
  chrome.windows.getAll = async () => [{ id: 77, type: "normal", state: "minimized", focused: false }];
  chrome.windows.get = async () => ({ id: 77, type: "normal", state: "minimized", focused: false });
  bg.createBackgroundWindow = async () => ({ id: 77, tabs: [{ id: 701, windowId: 77 }] });
  chrome.tabs.get = async () => ({ id: 701, windowId: 77, status: "complete", url: "https://gemini.google.com/u/0/app" });
  chrome.tabs.update = async (id, info) => { updated.push({ id, ...info }); return { id, ...info }; };
  chrome.tabs.remove = async (id) => { removed.push(id); };
  let neonPrepared = false;
  bg.probeGeminiTabDOM = async () => {
    if (!neonPrepared) {
      return {
        hydrated: true, signedIn: true, signedOut: false, layout: "input-v2",
        email: "pro@example.com", mode: "Helium", isNeon: false,
        plan: "unknown", planEvidence: "", url: "https://gemini.google.com/u/0/app",
      };
    }
    return {
      hydrated: true, signedIn: true, signedOut: false, layout: "input-v2",
      email: "pro@example.com", mode: "Neon", isNeon: true,
      plan: "pro", planEvidence: "badge:Pro", url: "https://gemini.google.com/u/0/app",
    };
  };
  bg.execAdapter = async (_id, method) => {
    assert.equal(method, "prepareNeon");
    neonPrepared = true;
    return { isTaskMode: true, isNeon: true, layout: "input-v2", mode: "Neon" };
  };
  const res = await bg.dispatchRPC("accounts.probe", { authUser: 0 });
  assert.equal(res.isNeon, true);
  assert.equal(res.plan, "pro");
  assert.equal(res.planEvidence, "badge:Pro");
  assert.deepEqual(removed, [], "lone anchor window tab must not be removed");
  assert.deepEqual(updated, [{ id: 701, url: "about:blank" }]);
});

test("worker.prepareNeon does not prematurely reload during quillPending settle window", async () => {
  const { bg, chromeMock: c, sessionStore: s } = workers();
  s.slots.d.ownsWindow = true;
  let reloads = 0;
  let calls = 0;
  c.tabs.reload = async () => { reloads++; };
  bg.renderingStats = async () => ({ failedScripts: 0 });
  bg.execAdapter = async (_id, method) => {
    assert.equal(method, "prepareNeon");
    calls++;
    if (calls <= 10) {
      return { isTaskMode: true, isNeon: true, mode: "GeminiNeon", quillPending: true, quillStart: true };
    }
    return { isTaskMode: true, isNeon: true, mode: "GeminiNeon", quillPending: false, quillStart: true };
  };
  const res = await bg.dispatchRPC("worker.prepareNeon", { slot: "d", maxAttempts: 16 });
  assert.equal(res.ready, true);
  assert.equal(reloads, 0, "quillPending settle must not trigger a destructive tab reload");
  assert.equal(calls, 11);
});

test("worker.edgeRender recovery allows painting an existing conversation tab while default mode still blocks it", async () => {
  const { bg, chromeMock: c, sessionStore: s } = workers();
  Object.assign(s.slots.d, { ownsWindow: true, chatId: "conv12345678" });
  const tab = { id: 4, windowId: 20, active: true, url: "https://gemini.google.com/app/conv12345678", pendingUrl: "" };
  c.tabs.get = async () => tab;
  c.windows.get = async () => ({ id: 20, state: "minimized", focused: false, tabs: [tab] });
  let capturedArgs = null;
  bg.execAdapter = async (_id, method, args) => {
    assert.equal(method, "edgeRender");
    capturedArgs = args;
    return args[0] === "arm" ? { armed: true } : { ready: true, frame: true };
  };
  await assert.rejects(
    bg.dispatchRPC("worker.edgeRender", { slot: "d", generation: 103, phase: "arm", marker: "a".repeat(32) }),
    { code: "WORKER_PAGE_CHANGED" }
  );
  const arm = await bg.dispatchRPC("worker.edgeRender", {
    slot: "d", generation: 103, phase: "arm", marker: "a".repeat(32), recovery: true,
  });
  assert.equal(arm.armed, true);
  assert.equal(capturedArgs[4], true);
  const fin = await bg.dispatchRPC("worker.edgeRender", {
    slot: "d", generation: 103, phase: "finish", marker: "a".repeat(32), recovery: true,
  });
  assert.equal(fin.ready, true);
  assert.equal(fin.frame, true);
});
