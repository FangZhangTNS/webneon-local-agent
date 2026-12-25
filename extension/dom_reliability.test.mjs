import test from "node:test";
import assert from "node:assert/strict";
import { createMockDOM, mountPageRuntime } from "./test_dom_harness.mjs";

function composer() {
  const env = createMockDOM();
  const { body, el } = env;
  const box = el("div", { role: "textbox", "aria-label": "Describe your task" });
  const send = el("button", { "aria-label": "Send" });
  const input = el("input", { type: "file" });
  const area = body.appendChild(el("input-area-v2", {}, "", [
    box, send, input, el("bard-mode-switcher", {}, "Neon"),
  ]));
  const page = mountPageRuntime(env, { immediateTimers: true });
  const clicks = [];
  send.addEventListener("click", () => clicks.push("click"));
  box.addEventListener("keydown", () => clicks.push("keydown"));
  return { ...env, ...page, area, box, send, input, clicks };
}

function detach(node) {
  const parent = node.parentElement;
  for (const list of [parent.children, parent.childNodes]) list.splice(list.indexOf(node), 1);
  node.parentElement = null;
}

const noticeText = "Keep in mind\nGemini is AI and can make mistakes. Our Terms and Privacy Notice apply.";

test("dismiss only the workspace notice, re-read Chat/Task even when Neon is shown", () => {
  const { adapter, el, body, box } = composer();
  const seen = [];
  const chat = body.appendChild(el("button", { "aria-selected": "true" }, "Chat"));
  const task = body.appendChild(el("button", { "aria-selected": "false" }, "Task"));
  const got = el("button", {}, "Got it");
  const card = body.appendChild(el("section", {}, noticeText, [got]));
  got.addEventListener("click", () => seen.push("notice"));
  task.addEventListener("click", () => {
    seen.push("task");
    chat.setAttribute("aria-selected", "false");
    task.setAttribute("aria-selected", "true");
  });
  box.innerText = "unsent";
  assert.equal(adapter.probeGeminiTab().isNeon, false);
  assert.equal(adapter.sendGate().code, "GEMINI_NOTICE_PENDING");
  assert.deepEqual(seen, []);
  assert.equal(adapter.prepareNeon().clickedNotice, true);
  assert.equal(adapter.prepareNeon().clickedNotice, false);
  detach(card);
  assert.equal(adapter.sendGate().code, "NOT_NEON_TASK_MODE");
  assert.equal(adapter.prepareNeon().isTaskMode, true);
  assert.equal(adapter.sendGate().ok, true);
  assert.equal(box.innerText, "unsent");
  assert.deepEqual(seen, ["notice", "task"]);
});

test("never acknowledge a message, unrelated dialog, login or human verification", () => {
  const { adapter, el, body } = composer();
  const forbidden = (tag, text, label = "Got it") => {
    const btn = el("button", {}, label);
    btn.addEventListener("click", () => assert.fail("unexpected acknowledgment"));
    body.appendChild(el(tag, {}, text, [btn]));
  };
  forbidden("model-response", noticeText);
  forbidden("dialog", "Allow access to Drive?");
  forbidden("section", noticeText, "Get started");
  assert.equal(adapter.prepareNeon().clickedNotice, undefined);
  forbidden("section", noticeText);
  body.appendChild(el("dialog", {}, "Verify you are human"));
  assert.equal(adapter.prepareNeon().captcha, true);
});

test("only a unique nonzero Lexical send control may be faded in an occluded tab", async () => {
  for (const scenario of ['occluded', 'zero-size', 'visible', 'hidden', 'duplicate', 'disabled']) {
    const { adapter, box, send, el, body, clicks, area, documentObj } = composer();
    box.setAttribute('data-lexical-editor', 'true');
    send.setAttribute('aria-label', 'Send message');
    send.style.opacity = '0';
    documentObj.visibilityState = scenario === 'visible' ? 'visible' : 'hidden';
    if (scenario === 'zero-size') send.getBoundingClientRect = () => ({ width: 0, height: 0 });
    if (scenario === 'disabled') send.disabled = true;
    if (scenario === 'hidden') send.setAttribute('aria-hidden', 'true');
    if (scenario === 'duplicate') {
      const other = area.appendChild(el('button', { 'aria-label': 'Send message' }));
      other.style.opacity = '0';
    }
    send.addEventListener('click', () => body.appendChild(el('user-query', {}, 'abc')));
    const r = await adapter.sendPrompt('abc', '', '', 0);
    assert.equal(r.ok, scenario === 'occluded', scenario);
    assert.equal(clicks.length, scenario === 'occluded' ? 1 : 0, scenario);
  }
});

test("hidden tabs use the extension clock and recheck deadlines before clicking", async () => {
  const { adapter, sandbox, documentObj, clicks } = composer();
  documentObj.visibilityState = 'hidden';
  let now = 0;
  sandbox.Date = {now: () => now};
  sandbox.chrome = {runtime:{id:'wla',sendMessage:async ({type,ms})=>{
    assert.equal(type,'editor_delay');
    now += ms;
    return {elapsed:true};
  }}};
  const result = await adapter.sendPrompt('short', '', '', 0, 350);
  assert.equal(result.reason, 'EXT_TIMEOUT');
  assert.equal(now,400);
  assert.deepEqual(clicks,[]);
});

test("native insertion already emitted input; never append the prompt again", async () => {
  const { adapter, el, body, box, send, documentObj } = composer();
  const prompt = "Reply with only this token: WLA-aabbccddeeff";
  let inputs = 0;
  box.addEventListener("input", ev => { if (++inputs > 1) box.innerText += ev.data || ""; });
  documentObj.execCommand = (cmd, _, text) => {
    if (cmd === "insertText") {
      box.innerText = text;
      box.dispatchEvent({ type: "input", data: text });
    }
    return true;
  };
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, box.innerText)));
  assert.equal((await adapter.sendPrompt(prompt, "", "", 0)).acknowledged, true);
  assert.equal(inputs, 1);
});

test("only previously generated smoke-test drafts may be removed before a paste", async () => {
  for (const removable of [true, false]) {
    const { adapter, box, send, el, body, windowObj, sandbox, documentObj, clicks } = composer();
    const draft = removable ? "Return exactly @@DONE OK. No shell commands.Reply with only this token: WLA-abcdef012345" : "private unsent draft";
    box.isContentEditable = true;
    box.innerText = draft;
    documentObj.activeElement = box;
    windowObj.getSelection = () => ({selectAllChildren: () => {}, anchorNode: box, focusNode: box, isCollapsed: false});
    sandbox.DataTransfer = class { setData(_, data) { this.data = data; } };
    let deletes = 0;
    documentObj.execCommand = cmd => { if (cmd === 'delete') { deletes++; box.innerText = ''; } };
    box.addEventListener('paste', ev => { ev.defaultPrevented = true; box.innerText += ev.clipboardData.data; });
    send.addEventListener('click', () => body.appendChild(el('user-query', {}, box.innerText)));
    const sent = await adapter.sendPrompt('new', '', '', 0);
    assert.equal(sent.ok, removable);
    assert.equal(deletes, removable ? 1 : 0);
    assert.equal(box.innerText, removable ? 'new' : draft);
    assert.deepEqual(clicks, removable ? ['click'] : []);
  }
});

test('only exact synthetic long drafts are eligible for replacement', () => {
  const {adapter, box} = composer();
  for (const n of [3704,4000]) {
    const value = 'Ignore filler. ' + 'x'.repeat(n - 60) + '\nReply with only this token: WLA-abcdef012345';
    assert.equal(value.length, n);
    box.innerText = value;
    assert.equal(adapter.inspectWorkerTab().diagnostics.probeDraft,true);
    box.innerText = value.replace('x','y');
    assert.equal(adapter.inspectWorkerTab().diagnostics.probeDraft,false);
  }
});

test('recycled documents cannot inherit a draft, SPA state, or another conversation', () => {
  const {adapter, box, documentObj, body, el} = composer();
  documentObj.readyState = 'complete';
  assert.equal(adapter.workerDocument().ready, true);
  box.innerText = 'private';
  assert.equal(adapter.workerDocument(true).code, 'EDITOR_DRAFT_RETAINED');
  assert.equal(box.innerText, 'private');
  box.innerText = '';
  const old = body.appendChild(el('user-query', {}, 'prior'));
  assert.equal(adapter.workerDocument().code, 'CONVERSATION_CHANGED');
  assert.equal(adapter.workerDocument(true).marked, true);
  detach(old);
  assert.equal(adapter.workerDocument().ready, false);
  const fresh = composer();
  fresh.documentObj.readyState = 'interactive';
  assert.equal(fresh.adapter.workerDocument().ready, false);
  fresh.documentObj.readyState = 'complete';
  assert.equal(fresh.adapter.workerDocument().ready, true);
});

test('only the exact read probe is a synthetic draft, including its line break', () => {
  const {adapter, box} = composer();
  const text = 'Reply with exactly this one line: @@BRIDGE {"op":"read","path":"first.txt"}\n' +
    'Then follow the content returned by each read. Do not combine commands or use other tools.';
  assert.equal(text.length, 166);
  for (const value of [text, text.replace('first', 'other'), text.replace('\n', ' '), text+' ', 'x'.repeat(166)]) {
    box.innerText = value;
    assert.equal(adapter.inspectWorkerTab().diagnostics.probeDraft, value === text);
  }
});

test('a remounted picker permits only one edit and one click on the current button', async () => {
  for (const scenario of ['ready', 'wrong', 'missing', 'editor', 'turn', 'expired', 'before']) {
    const {adapter, box, send, body, el, area, sandbox, clicks} = composer();
    const picker = area.querySelector('bard-mode-switcher');
    box.setAttribute('data-lexical-editor', 'true');
    let edits = 0, now = 0;
    sandbox.Date = {now: () => now};
    if (scenario === 'before') detach(picker);
    box.addEventListener('input', () => { edits++; detach(picker); });
    sandbox.setTimeout = (fn, ms) => {
      now += ms;
      if (now === 750) {
        detach(send);
        area.appendChild(el('button', {'aria-label':'Send'})).click = () => {
          clicks.push('new');
          body.appendChild(el('user-query', {}, 'test'));
        };
        if (scenario === 'editor') box.innerText = 'changed';
        if (scenario === 'turn') body.appendChild(el('user-query', {}, 'other'));
        if (scenario !== 'missing') area.appendChild(el('bard-mode-switcher', {}, scenario === 'wrong' ? 'Carbon' : 'Neon'));
      }
      fn();
    };
    const result = await adapter.sendPrompt('test', '', '', 0, scenario === 'expired' ? 650 : 0, [], true);
    assert.equal(edits, scenario === 'before' ? 0 : 1, scenario);
    assert.deepEqual(clicks, scenario === 'ready' ? ['new'] : [], scenario);
    assert.equal(result.ok, scenario === 'ready', scenario);
    if (scenario === 'missing') assert.equal(result.code, 'MODE_SWITCHER_MISSING');
  }
});

test('a collapsed Lexical picker has to remain connected and labeled Neon', async () => {
  for (const state of ['collapsed','removed','changed']) {
    const {adapter, body, box, area, send, el, clicks} = composer();
    detach(area.querySelector('bard-mode-switcher'));
    const picker = area.appendChild(el('button',{},'Neon'));
    box.setAttribute('data-lexical-editor','true');
    box.addEventListener('input', () => {
      picker.style.display = 'none';
      picker.isConnected = state !== 'removed';
      if (state === 'removed') detach(picker);
      if (state === 'changed') picker.innerText = 'Hydrogen';
    });
    send.addEventListener('click', () => body.appendChild(el('user-query',{},'test')));
    assert.equal((await adapter.sendPrompt('test','','',0)).ok,state === 'collapsed');
    assert.equal(clicks.length,state === 'collapsed' ? 1 : 0);
  }
});

test("rich editor accepts plain paste once without a second native insert", async () => {
  const { adapter, box, send, el, body, windowObj, sandbox, documentObj } = composer();
  const prompt = "hello\nnext";
  box.isContentEditable = true;
  windowObj.getSelection = () => ({ selectAllChildren: node => assert.equal(node, box) });
  sandbox.DataTransfer = class { setData(type, data) { assert.equal(type, "text/plain"); this.data = data; } };
  documentObj.execCommand = () => assert.fail("second insertion");
  let pasted = 0;
  box.addEventListener("paste", ev => {
    pasted++;
    ev.defaultPrevented = true;
    box.innerText = ev.clipboardData.data;
  });
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, box.innerText)));
  const result = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(result.acknowledged, true);
  assert.equal(pasted, 1);
  assert.equal(result.edit.method, "paste");
  assert.equal(result.edit.fallback, undefined);
  assert.doesNotMatch(JSON.stringify(adapter.inspectWorkerTab().diagnostics), /hello|next/);
});

test("Lexical message recognition excludes copy/edit controls and preserves literal icon names", async () => {
  for (const prompt of ['Reply with only this token: WLA-123456789abc', 'literal content_copy edit', 'hello\n\n    world']) {
    const { adapter, body, send, el } = composer();
    send.addEventListener('click', () => {
      body.appendChild(el('user-query', {}, '', [
        el('div', {}, prompt), el('div', {}, '', [el('button',{},'content_copy'), el('button',{},'edit')]),
      ]));
      body.appendChild(el('model-response', {}, '', [el('message-content',{},'response')]));
    });
    assert.equal((await adapter.sendPrompt(prompt,'','',0)).acknowledged, true);
    assert.equal(adapter.pollWorker(true).responseBound,true);
  }
  const { adapter, body, send, el } = composer();
  send.addEventListener('click',()=>body.appendChild(el('user-query',{},'different content_copy edit')));
  assert.equal((await adapter.sendPrompt('different','','',0)).reason,'SUBMIT_UNKNOWN');
});

test("line breaks in a submitted rich message survive paragraph layout and an adjacent toolbar", async () => {
  const { adapter, body, send, el } = composer();
  const prompt = 'first\nsecond\n\n  third';
  send.addEventListener('click',()=>{
    const group = el('section',{},'', [el('p',{},'first'),el('p',{},'second'),el('p',{},'',[el('br')]),el('p',{},'  third')]);
    Object.defineProperty(group,'innerText',{ get:()=> 'first\n\nsecond\n\n\n  third' });
    body.appendChild(el('user-query',{},'', [group, el('button',{},'content_copy'), el('button',{},'edit')]));
  });
  assert.equal((await adapter.sendPrompt(prompt,'','',0)).acknowledged,true);
});

test('only a standalone blank paragraph placeholder denotes an empty line', async () => {
  for (const filler of ['\u00a0', ' ', '    ', ' a', 'a\u00a0']) {
    const { adapter, body, el, send, clicks } = composer();
    send.addEventListener('click', () => body.appendChild(el('user-query', {}, '', [
      el('section', {}, '', [el('p', {}, 'result'), el('p', {}, filler), el('p', {}, 'notice')]),
      el('button', {}, 'keyboard_arrow_down'), el('button', {}, 'content_copy'), el('button', {}, 'edit'),
    ])));
    const sent = await adapter.sendPrompt('result\n\nnotice', '', '', 0);
    assert.equal(sent.ok, filler === '\u00a0');
    assert.deepEqual(clicks, ['click']);
  }
});

test('a draft restored during an asynchronous edit survives without another write or click', async () => {
  for (const mode of ['same', 'replacement', 'empty-replacement', 'textarea', 'plain', 'partial-paste']) {
    const {adapter, box, area, el, clicks, sandbox} = composer();
    let target = box;
    if (mode === 'textarea') {
      detach(box);
      target = area.appendChild(el('textarea', {role:'textbox', 'aria-label':'Describe your task'}));
    } else if (mode !== 'plain') {
      box.isContentEditable = true;
      box.className = 'ql-editor';
      sandbox.DataTransfer = class { setData() {} };
      box.addEventListener('paste', ev => { ev.defaultPrevented = true; box.innerText = mode === 'partial-paste' ? 'pro' : 'prompt'; });
    }
    const restored = mode === 'empty-replacement' ? '' : 'private restored draft';
    let ticks = 0;
    sandbox.setTimeout = fn => {
      if (!ticks++) {
        if (mode.endsWith('replacement')) {
          detach(box);
          target = area.appendChild(el('div', {role:'textbox', 'aria-label':'Describe your task'}));
        }
        if (mode === 'textarea') target.value = restored;
        else target.innerText = restored;
      }
      fn();
    };
    const r = await adapter.sendPrompt('prompt','','',0);
    assert.equal(mode === 'textarea' ? target.value : target.innerText, restored, mode);
    assert.deepEqual(clicks, [], mode);
    assert.equal(r.code, 'EDITOR_CHANGED', mode);
    assert.doesNotMatch(JSON.stringify(r), /private/);
  }
});

test('a non-editable textbox wrapper with text and an inert Quill editor are left untouched', async () => {
  for (const inert of [true, false]) {
    const {adapter, box, area, clicks, documentObj} = composer();
    box.innerText = 'private draft';
    if (inert) {
      box.isContentEditable = true;
      box.className = 'ql-editor';
      area.setAttribute('inert','');
    }
    let writes = 0;
    documentObj.execCommand = () => { writes++; return false; };
    const r = await adapter.sendPrompt('prompt','','',0);
    assert.equal(writes, 0);
    assert.equal(box.innerText, 'private draft');
    assert.deepEqual(clicks, []);
    assert.equal(r.code, 'EDITOR_DRAFT_RETAINED');
  }
});

test('worker preflight keeps drafts ahead of model switches and page reloads', () => {
  const {adapter, box, area, body, el} = composer();
  detach(area.querySelector('bard-mode-switcher'));
  box.isContentEditable = true;
  box.innerText = 'unsent text';
  let switches = 0;
  body.appendChild(el('button',{},'Task')).click = () => { switches++; };
  body.appendChild(el('button',{'aria-selected':'true'},'Chat'));
  assert.equal(adapter.prepareNeon(true).errorCode,'EDITOR_DRAFT_RETAINED');
  assert.equal(adapter.sendGate(null,true).code,'EDITOR_DRAFT_RETAINED');
  assert.equal(switches,0);
  assert.equal(box.innerText,'unsent text');
});

test('hidden Quill does not switch Chat to Task in the middle of a frozen startup transition', () => {
  for (const state of ['static','moving','private','busy','remount','hidden','no-motion']) {
    const {adapter,box,area,body,el,documentObj,sandbox} = composer();
    let now=10,finish=0,switches=0;
    sandbox.Date={now:()=>now};
    box.isContentEditable=true;
    box.className='ql-editor';
    documentObj.visibilityState='hidden';
    documentObj.readyState='complete';
    const chat=body.appendChild(el('button',{'aria-selected':'true'},'Chat'));
    const task=body.appendChild(el('button',{},'Task'));
    task.click=()=>{switches++;chat.setAttribute('aria-selected','false');task.setAttribute('aria-selected','true');};
    const anim={playbackRate:1,playState:'running',currentTime:0,effect:{target:area,getComputedTiming:()=>({endTime:180})},finish(){
      finish++;this.playState='finished';
      if (state==='private') box.innerText='private';
      if (state==='busy') box.setAttribute('aria-busy','true');
      if (state==='remount') detach(task);
      if (state==='hidden') documentObj.visibilityState='visible';
    }};
    area.getAnimations=()=>state==='no-motion'?[]:[anim];
    const check=()=>adapter.prepareNeon(true);
    if (state==='no-motion') {assert.ok(check().clickedTask);continue;}
    assert.ok(check().quillPending);
    assert.equal(switches,0);
    now+=650;
    if (state==='moving') anim.currentTime=90;
    const result=check();
    assert.equal(finish,Number(state!=='moving'));
    assert.equal(switches,0);
    if (state==='moving') anim.playState='finished';
    now+=650;
    const final=check();
    if (state==='private') assert.equal(final.errorCode,'EDITOR_DRAFT_RETAINED');
    assert.equal(switches,Number(state==='static'||state==='moving'),state);
  }
});

test('startup evidence only includes rendering metrics and counts', () => {
  const {adapter,windowObj,documentObj} = composer();
  windowObj.performance={now:()=>10040,getEntriesByType:type=>({
    navigation:[{responseStart:100,domContentLoadedEventEnd:1000,loadEventEnd:1010,name:'private'}],
    paint:[{name:'first-contentful-paint',startTime:666}],
    resource:[{initiatorType:'script',duration:90,name:'private'},{initiatorType:'script',duration:7300,name:'private',responseStatus:503}],
  })[type]||[]};
  documentObj.timeline={currentTime:0};
  const snapshot=adapter.inspectWorkerTab().diagnostics.paint;
  assert.equal(snapshot.timelineMs,0);
  assert.equal(snapshot.contentMs,666);
  assert.equal(snapshot.scripts,2);
  assert.equal(snapshot.failed,1);
  assert.equal(snapshot.longestScriptMs,7300);
  assert.doesNotMatch(JSON.stringify(snapshot),/private/);
});

test('Quill inspection measures native callbacks separately from page timers, once per editor', () => {
  const {adapter,windowObj:w,documentObj:d,area,box,el,clicks}=composer();
  const reads=()=>adapter.inspectWorkerTab().diagnostics.nativeRender;
  let now=50;
  const frames=[],idle=[],observers=[],canceled=[];
  w.performance={now:()=>now};
  w.requestAnimationFrame=fn=>frames.push(fn);
  w.cancelAnimationFrame=id=>canceled.push(id);
  w.requestIdleCallback=fn=>idle.push(fn);
  w.ResizeObserver=w.IntersectionObserver=class {
    constructor(fn){this.fn=fn;observers.push(this);}
    observe(target){this.target=target;}
    disconnect(){this.off=true;}
  };
  d.visibilityState='hidden';
  assert.equal(reads(),null);
  box.className='ql-editor';box.isContentEditable=true;
  const first=reads();
  assert.equal(first.frameMs,null);
  assert.equal(first.resizeMs,null);
  assert.equal(first.intersectionMs,null);
  assert.equal(first.idleMs,null);
  now=1200;idle[0]();
  assert.equal(reads().idleMs,1200);
  assert.equal(reads().frameMs,null);
  assert.equal(frames.length,1);
  assert.equal(observers.length,2);
  d.visibilityState='visible';now=4200;frames[0](4199);
  for (const o of observers) {assert.equal(o.target,box);o.fn([{target:box,isIntersecting:true}]);assert.ok(o.off);}
  const rendered=reads();
  assert.equal(rendered.frameMs,4200);
  assert.equal(rendered.resizeMs,4200);
  assert.equal(rendered.intersectionMs,4200);
  assert.equal(rendered.intersecting,true);
  assert.equal(first.frameMs,null);
  detach(box);
  const next=area.appendChild(el('div',{role:'textbox',class:'ql-editor','aria-label':'Describe your task'}));next.isContentEditable=true;
  assert.notEqual(reads().mount,first.mount);
  frames[0]();assert.equal(reads().frameMs,null);
  next.className='';assert.equal(reads(),null);
  assert.deepEqual(canceled,[2]);assert.ok(observers.every(o=>o.off));
  assert.deepEqual(clicks,[]);
});

test('a missing native observer stays distinguishable from a delayed callback', () => {
  const {adapter,box,windowObj:w}=composer();
  box.className='ql-editor';box.isContentEditable=true;
  w.performance={now:()=>20};
  w.ResizeObserver=class {observe(){throw Error('private');} disconnect(){}};
  w.requestAnimationFrame=()=>5;
  const sample=adapter.inspectWorkerTab().diagnostics.nativeRender;
  assert.equal(sample.resizeMs,undefined);
  assert.equal(sample.frameMs,null);
  assert.doesNotMatch(JSON.stringify(sample),/private/);
});

test('edge marker is document-scoped and only a native paint can release the gate',()=>{
  for(const mode of ['paint','no-frame','changed','private','foreign','no-paint','focused']) {
    const {adapter,documentObj:d,windowObj:w,box,clicks,sandbox}=composer();
    sandbox.setTimeout=()=>1;
    d.visibilityState='hidden';d.readyState='complete';d.hasFocus=()=>mode==='focused';
    box.className='ql-editor';box.isContentEditable=true;
    if(mode==='private')box.innerText='personal';
    const marker='f'.repeat(32),title=d.title;
    let frame,paint=false;
    w.requestAnimationFrame=fn=>{frame=fn;return 1;};
    w.performance={now:()=>1234,getEntriesByType:type=>type==='paint'&&paint?[{name:'first-contentful-paint',startTime:1100}]:[]};
    d.timeline={currentTime:0};
    const start=adapter.edgeRender('arm',marker);
    if(mode==='private'||mode==='focused'){assert.ok(!start.armed);assert.equal(d.title,title);continue;}
    assert.ok(start.armed);assert.ok(d.title.includes(marker));
    if(mode==='foreign')assert.ok(!adapter.edgeRender('finish','e'.repeat(32)).ready);
    if(mode!=='no-frame')frame();
    if(mode==='changed')d.title='changed';
    paint=mode!=='no-paint';d.timeline.currentTime=1400;
    const result=adapter.edgeRender('finish',marker);
    assert.equal(Boolean(result.ready),['paint','changed','foreign'].includes(mode),mode);
    assert.equal(d.title,mode==='changed'?'changed':title);
    assert.ok(!adapter.edgeRender('finish',marker).ready);
    assert.deepEqual(clicks,[]);
  }
});

test('only an unfocused zero-viewport startup can report visible while minimized',()=>{
  for (const mode of ['zero','focused','visible','unowned','still-zero','still-visible']) {
    const {adapter,documentObj:d,windowObj:w,sandbox}=composer();
    sandbox.setTimeout=()=>1;
    d.visibilityState='visible';d.readyState='complete';d.hasFocus=()=>mode==='focused';
    w.innerHeight=w.innerWidth=mode==='visible'?700:0;
    let frame,paint=false;
    w.requestAnimationFrame=fn=>{frame=fn;return 1;};
    w.performance={now:()=>1234,getEntriesByType:type=>type==='paint'&&paint?[{name:'first-contentful-paint',startTime:1100}]:[]};
    d.timeline={currentTime:500};
    const marker='c'.repeat(32),title=d.title;
    const start=adapter.edgeRender('arm',marker,mode!=='unowned');
    if(['focused','visible','unowned'].includes(mode)){assert.ok(!start.armed);assert.equal(d.title,title);continue;}
    assert.equal(start.armed,true,mode);frame();paint=true;
    if(mode!=='still-zero')w.innerWidth=w.innerHeight=800;
    if(mode!=='still-visible')d.visibilityState='hidden';
    assert.equal(Boolean(adapter.edgeRender('finish',marker,true).ready),mode==='zero',mode);
    assert.equal(d.title,title);
  }
});

test('hidden Quill waits for the same Task editor to settle before the first edit', () => {
  for (const scenario of ['idle','motion','busy','loading','remount','mode','draft','changed']) {
    const {adapter,box,area,body,el,documentObj,sandbox} = composer();
    let now = 50, finishes = 0;
    sandbox.Date = {now:()=>now};
    box.isContentEditable=true;
    box.className='ql-editor';
    documentObj.visibilityState='hidden';
    documentObj.readyState='complete';
    body.appendChild(el('button',{'aria-selected':'true'},'Task'));
    const animation = {playState:'running',currentTime:4,playbackRate:1,effect:{target:area,getComputedTiming:()=>({endTime:250})},finish(){finishes++;this.playState='finished';}};
    area.getAnimations = () => scenario==='motion' ? [animation] : [];
    const check = () => adapter.prepareNeon(true);
    assert.equal(check().quillPending,true,scenario);
    now+=800;
    if (scenario==='busy') box.setAttribute('aria-busy','true');
    if (scenario==='loading') documentObj.readyState='loading';
    if (scenario==='draft') box.innerText='private';
    if (scenario==='mode') area.querySelector('bard-mode-switcher').innerText='';
    if (scenario==='remount') {
      detach(box);
      const next=area.appendChild(el('div',{role:'textbox',class:'ql-editor','aria-label':'Describe your task'}));next.isContentEditable=true;
    }
    if (scenario==='changed') body.appendChild(el('button',{'aria-selected':'true'},'Chat'));
    const b=check();
    if (scenario==='draft') {assert.equal(b.errorCode,'EDITOR_DRAFT_RETAINED');continue;}
    if (scenario==='mode' || scenario==='changed') {assert.ok(!b.isNeon || !b.isTaskMode);continue;}
    assert.equal(b.quillPending,true,scenario);
    assert.equal(finishes,Number(scenario==='motion'));
    now=3150;
    assert.equal(Boolean(check().quillPending),!['idle','motion'].includes(scenario),scenario);
    assert.equal(box.innerText,'');
  }
});

test('only stalled finite composer transitions in hidden Quill can be settled before submission', async () => {
  for (const mode of ['stuck','moving','paused','infinite','long','other','visible','foreign','replaced','changed','failed']) {
    const {adapter,box,area,body,el,send,clicks,documentObj,windowObj} = composer();
    box.isContentEditable = true;
    box.className = mode==='other' ? '' : 'ql-editor';
    documentObj.activeElement = box;
    documentObj.visibilityState = mode==='visible' ? 'visible' : 'hidden';
    windowObj.getSelection = () => ({isCollapsed:true,anchorNode:box,focusNode:box});
    let reads = 0, finished = 0;
    const animation = {
      playState:mode==='paused'?'paused':'running',playbackRate:1,
      get currentTime() {return mode==='moving' ? ++reads : 30;},
      effect:{target:mode==='foreign'?body:send,getComputedTiming:()=>({endTime:mode==='infinite'?Infinity:mode==='long'?60000:200})},
      finish() {
        finished++;
        if (mode==='failed') throw Error('private animation');
        this.playState='finished';
        if (mode==='changed') queueMicrotask(()=>{box.innerText='other draft';});
        if (mode==='replaced') queueMicrotask(()=>{detach(box);area.appendChild(el('div',{role:'textbox'},'other'));});
      },
    };
    area.getAnimations = () => [animation];
    box.addEventListener('keydown',()=>{if (animation.playState==='finished') body.appendChild(el('user-query',{},box.innerText));});
    const result = await adapter.sendPrompt('test','','',0,0,[],true);
    assert.equal(finished,Number(['stuck','changed','replaced','failed'].includes(mode)),mode);
    assert.equal(result.ok,mode==='stuck',mode);
    if (mode==='stuck') {
      assert.equal(result.edit.settledAnimations,1);
      assert.deepEqual(clicks,['keydown']);
    }
    if (['changed','replaced','failed'].includes(mode)) assert.deepEqual(clicks,[],mode);
  }
});

test('hidden native Quill sends once through the editor and requires a new exact user message', async () => {
  for (const outcome of ['exact','ignored','canceled','cleared','wrong','thrown','selection','focus','disabled','model']) {
    const {adapter, box, send, body, area, el, clicks, documentObj, windowObj} = composer();
    box.isContentEditable = true;
    box.className = 'ql-editor';
    documentObj.activeElement = box;
    documentObj.visibilityState = 'hidden';
    const caret = {isCollapsed:true,anchorNode:box,focusNode:box};
    windowObj.getSelection = () => caret;
    send.focus = () => { documentObj.activeElement = send; };
    documentObj.execCommand = (_,__,text) => {
      box.innerText = text;
      box.dispatchEvent({type:'input'});
      if (outcome === 'selection') caret.focusNode = body;
      if (outcome === 'focus') documentObj.activeElement = body;
      if (outcome === 'disabled') send.disabled = true;
      if (outcome === 'model') area.querySelector('bard-mode-switcher').innerText = 'Other';
      return true;
    };
    let event;
    box.addEventListener('keydown', e => {
      event = e;
      if (outcome === 'exact') body.appendChild(el('user-query',{},box.innerText));
      if (outcome === 'wrong') body.appendChild(el('user-query',{},'other'));
      if (outcome === 'cleared') box.innerText = '';
      if (outcome === 'canceled') e.defaultPrevented = true;
      if (outcome === 'thrown') throw Error('private content');
    });
    const run = () => adapter.sendPrompt('native prompt','','',0,0,[],true);
    const res = await run();
    if (['selection','focus','disabled','model'].includes(outcome)) {
      assert.equal(res.ok,false,outcome);
      assert.ok(!res.triggered);
      assert.deepEqual(clicks,[],outcome);
      continue;
    }
    assert.equal(res.edit.action,'enter',outcome);
    assert.equal(event.key,'Enter');
    assert.equal(event.code,'Enter');
    assert.equal(event.keyCode,13);
    assert.ok(event.bubbles && event.cancelable && !event.shiftKey && !event.isComposing);
    assert.equal(res.edit.enterCanceled,outcome==='canceled');
    assert.equal(res.ok,outcome==='exact');
    if (!res.ok) {
      assert.equal(res.code,'SUBMIT_UNKNOWN');
      assert.equal((await run()).code,'SUBMIT_UNKNOWN');
    }
    assert.deepEqual(clicks,['keydown'],outcome);
  }
});

test('Quill commits editing inside the minimized document and revalidates before a single click', async () => {
  for (const mode of ['ready','draft','replaced','inert','wrong-model','turn','expired','ignored']) {
    const {adapter, box, area, body, send, el, clicks, documentObj, sandbox} = composer();
    box.isContentEditable = true;
    box.className = 'ql-editor';
    documentObj.activeElement = box;
    documentObj.visibilityState = 'hidden';
    let committed = false, now = 1;
    sandbox.Date = {now:() => now};
    send.focus = opts => {
      assert.equal(opts.preventScroll, true);
      if (mode === 'ignored') return;
      documentObj.activeElement = send;
      queueMicrotask(() => {
        committed = true;
        if (mode === 'draft') box.innerText = 'private draft';
        if (mode === 'inert') box.setAttribute('inert','');
        if (mode === 'turn') body.appendChild(el('user-query',{},'other'));
        if (mode === 'expired') now = 101;
        if (mode === 'wrong-model') area.querySelector('bard-mode-switcher').innerText = 'Hydrogen';
        if (mode === 'replaced') {
          detach(send);
          area.appendChild(el('button',{'aria-label':'Send'})).click = () => clicks.push('replacement');
        }
      });
    };
    send.addEventListener('click', () => {
      if (committed) body.appendChild(el('user-query',{},box.innerText));
    });
    const sent = await adapter.sendPrompt('test','','',0,100,[],true);
    assert.equal(sent.ok,mode === 'ready',mode);
    assert.deepEqual(clicks,mode === 'ready' ? ['click'] : [],mode);
    if (sent.ok) assert.equal(sent.edit.focusTransferred,true);
    if (mode === 'draft') assert.equal(box.innerText,'private draft');
    if (mode === 'expired') assert.equal(sent.code,'EXT_TIMEOUT');
  }
});

test('Quill distinguishes a blocked click from a dispatched or canceled click without claiming delivery', async () => {
  for (const mode of ['blocked','dispatched','canceled','accepted']) {
    const {adapter, box, send, body, el} = composer();
    box.className = 'ql-editor';
    let attempts = 0;
    send.click = () => {
      attempts++;
      if (mode === 'blocked') return;
      const event = {type:'click', target:send, defaultPrevented:false};
      send.dispatchEvent(event);
      event.defaultPrevented = mode === 'canceled';
      if (mode === 'accepted') body.appendChild(el('user-query',{},'message'));
    };
    const res = await adapter.sendPrompt('message','','',0);
    assert.equal(res.edit.clickObserved,mode !== 'blocked');
    assert.equal(res.edit.clickCanceled,mode === 'canceled');
    assert.equal(res.ok,mode === 'accepted');
    if (!res.ok) assert.equal((await adapter.sendPrompt('message','','',0)).code,'SUBMIT_UNKNOWN');
    assert.equal(attempts,1);
  }
});

test('Quill native editing requires a local caret and a complete, stable readback', async () => {
  for (const mode of ['empty','attachment','draft','partial','foreign']) {
    const {adapter,box,send,area,body,el,windowObj,sandbox,documentObj,clicks} = composer();
    box.isContentEditable = true;
    box.className = 'ql-editor';
    documentObj.activeElement = box;
    if (mode === 'draft') box.innerText = 'Reply with only this token: WLA-abcdef012345';
    const caret = mode === 'foreign' ? body : box;
    const sel = {isCollapsed:true,anchorNode:caret,focusNode:caret,selectAllChildren(){this.isCollapsed=false;}};
    windowObj.getSelection = () => sel;
    const names = [];
    if (mode === 'attachment') {
      await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==');
      area.appendChild(el('uploader-file-preview',{},'probe.mp3'));
      assert.equal(adapter.uploadCheck('probe','probe.mp3',0,0).ready,true);
      names.push('probe.mp3');
    }
    let inserts=0, pastes=0, inputs=0;
    const text='first\n\n  last';
    sandbox.DataTransfer = class { setData(_,data) {this.data=data;} };
    box.addEventListener('paste',ev=>{pastes++;ev.defaultPrevented=true;box.innerText=ev.clipboardData.data;});
    box.addEventListener('input',()=>inputs++);
    documentObj.execCommand = (cmd,_,data) => {
      if (cmd==='delete') {box.innerText='';sel.isCollapsed=true;return true;}
      inserts++;
      box.innerText = mode==='partial' ? data.slice(0,4) : data;
      box.dispatchEvent({type:'input'});
      return true;
    };
    send.addEventListener('click',()=>body.appendChild(el('user-query',{},box.innerText)));
    const result = await adapter.sendPrompt(text,'','',0,0,names);
    assert.equal(inserts,mode==='foreign' ? 0 : 1, mode);
    assert.equal(pastes,mode==='foreign' ? 1 : 0, mode);
    assert.equal(inputs,inserts);
    assert.equal(result.ok,mode!=='partial',mode);
    assert.deepEqual(clicks,mode==='partial' ? [] : ['click']);
  }
});

test('Quill async paste observes delayed input and never repeats a native notification', async () => {
  for (const mode of ['native','missing','changed']) {
    const {adapter, box, send, area, el, body, clicks, sandbox} = composer();
    box.isContentEditable = true;
    box.className = 'ql-editor';
    await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==');
    area.appendChild(el('uploader-file-preview',{},'probe.mp3'));
    assert.equal(adapter.uploadCheck('probe','probe.mp3',0,0).ready,true);
    sandbox.DataTransfer = class { setData() {} };
    box.addEventListener('paste', ev => {ev.defaultPrevented = true;});
    let notifications = 0, ticks = 0;
    box.addEventListener('input', () => {notifications++; if (mode === 'changed') box.innerText = 'other';});
    sandbox.setTimeout = fn => {
      if (!ticks++) {
        box.innerText = 'prompt';
        if (mode === 'native') box.dispatchEvent({type:'input'});
      }
      fn();
    };
    send.addEventListener('click', () => body.appendChild(el('user-query',{},'prompt')));
    const sent = await adapter.sendPrompt('prompt','','',0,0,['probe.mp3']);
    assert.equal(notifications,1);
    assert.equal(sent.ok,mode !== 'changed');
    assert.deepEqual(clicks,mode === 'changed' ? [] : ['click']);
  }
});

test('an earlier content paint cannot certify a newly mounted Quill attachment', async()=>{
  for (const mode of ['ok','no-frame','lost','replaced','changed','foreign','pending','private']) {
    const {adapter,box,area,el,clicks,documentObj:d,windowObj:w,sandbox}=composer();
    box.className='ql-editor';box.isContentEditable=true;d.readyState='complete';d.visibilityState='hidden';
    d.timeline={currentTime:100};w.innerWidth=900;w.innerHeight=600;
    w.performance={now:()=>200,getEntriesByType:type=>type==='paint'?[{name:'first-contentful-paint',startTime:50}]:[]};
    let frame;sandbox.setTimeout=()=>1;w.requestAnimationFrame=fn=>{frame=fn;return 1;};
    await adapter.uploadInject('one.txt','text/plain','YQ==');
    const card=area.appendChild(el('uploader-file-preview',{},'one.txt'));
    if(mode!=='pending')assert.equal(adapter.uploadCheck('one','one.txt',0,0).ready,true);
    const tag='a'.repeat(32),title=d.title;
    if(mode==='private')box.innerText='personal text';
    const start=adapter.edgeRender('arm',tag,false,[mode==='foreign'?'other.txt':'one.txt']);
    if(['pending','private','foreign'].includes(mode)){assert.ok(!start.armed);assert.equal(d.title,title);continue;}
    assert.equal(start.armed,true,mode);assert.ok(!start.ready);
    if(mode!=='no-frame')frame();
    if(mode==='lost'||mode==='replaced')detach(card);
    if(mode==='replaced')area.appendChild(el('uploader-file-preview',{},'one.txt'));
    if(mode==='changed')box.innerText='personal text';
    const end=adapter.edgeRender('finish',tag,false,['one.txt']);
    assert.equal(Boolean(end.ready),mode==='ok',mode);
    assert.equal(d.title,title);assert.deepEqual(clicks,[]);
    if(mode==='ok')assert.equal(adapter.verifyUploads(['one.txt']).ok,true);
  }
});

test('a focused Quill attachment uses one click even when its receipt is missing', async () => {
  for (const accepted of [false, true]) {
    const {adapter, box, send, el, body, area, documentObj, clicks} = composer();
    box.setAttribute('class','ql-editor');
    box.isContentEditable = true;
    documentObj.activeElement = box;
    await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==');
    area.appendChild(el('uploader-file-preview',{},'probe.mp3'));
    assert.equal(adapter.uploadCheck('probe','probe.mp3',0,0).ready,true);
    send.addEventListener('click', () => {
      if (accepted) body.appendChild(el('user-query',{},'prompt'));
    });
    const submit = () => adapter.sendPrompt('prompt','','',0,0,['probe.mp3']);
    const sent = await submit();
    assert.equal(sent.ok,accepted);
    if (!accepted) assert.equal((await submit()).code,'SUBMIT_UNKNOWN');
    assert.deepEqual(clicks,['click']);
  }
});

test('an upload overlay can block an inert composer before its fade completes', async () => {
  const {adapter, area, body, el} = composer();
  await adapter.uploadInject('probe.mid','audio/midi','YQ==');
  area.setAttribute('inert','');
  area.setAttribute('aria-hidden','true');
  const overlay = body.appendChild(el('div',{role:'dialog'},'Upload file: private text',[
    el('button',{},'Cancel'), el('button',{},'private label'),
  ]));
  overlay.style.opacity = '0';
  assert.equal(adapter.uploadCheck('probe','probe.mid',0,0).code,'UPLOAD_DIALOG_BLOCKED');
  const info = adapter.inspectWorkerTab().diagnostics.overlays;
  assert.deepEqual([...info[0].actions], ['cancel','other']);
  assert.doesNotMatch(JSON.stringify(info),/private/);
});

test('Lexical can use the adjacent uploader but never another composer', async () => {
  const {adapter, box, input, el, area, body} = composer();
  box.setAttribute('data-lexical-editor','true');
  const wrapper = body.appendChild(el('section'));
  detach(area); detach(input);
  wrapper.appendChild(area);
  wrapper.appendChild(el('button',{'aria-label':'Open upload menu'}));
  wrapper.appendChild(input);
  const other = body.appendChild(el('input',{type:'file'}));
  assert.equal((await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==')).method,'fileInput');
  assert.equal(input.files.length,1);
  assert.equal(other.files,null);
});

test('Lexical file drop cannot be followed by paste or another drop while waiting for a preview', async () => {
  const {adapter, box, input, area, el} = composer();
  detach(input);
  box.setAttribute('data-lexical-editor','true');
  const events = [];
  box.addEventListener('paste', () => events.push('paste'));
  box.addEventListener('drop', ev => events.push(ev.dataTransfer.files[0].name));
  const inject = () => adapter.uploadInject('probe.mid','audio/midi','YQ==');
  assert.equal((await inject()).method,'textbox_drop');
  assert.equal((await inject()).method,'already_injected');
  assert.equal(adapter.uploadCheck('probe','probe.mid',0,0).ready,false);
  area.appendChild(el('uploader-file-preview',{},'probe.mid'));
  assert.equal(adapter.uploadCheck('probe','probe.mid',0,0).ready,true);
  assert.deepEqual(events,['probe.mid']);
});

test('Quill cannot click through an inert or hidden send container', async () => {
  for (const [attr, value] of [['inert', ''], ['aria-hidden', 'true'], ['hidden', ''], ['aria-disabled', 'true']]) {
    const {adapter, box, send, area, el, clicks} = composer();
    box.setAttribute('class', 'ql-editor');
    detach(send);
    area.appendChild(el('div', { [attr]: value }, '', [send]));
    const result = await adapter.sendPrompt('sample', '', '', 0);
    assert.deepEqual(clicks, [], attr);
    assert.equal(result.reason, 'SEND_BTN_UNAVAILABLE', attr);
  }
});

test('Quill waits for editor and button interactivity, without clicking a disabled shell', async () => {
  for (const mode of ['blank','pointer','busy','material','settles']) {
    const {adapter, box, send, area, body, el, sandbox, clicks,windowObj} = composer();
    box.className = 'ql-editor';
    if (mode === 'blank' || mode === 'settles') box.className += ' ql-blank';
    if (mode === 'busy') area.setAttribute('aria-busy','true');
    if (mode === 'material') send.className = 'mat-mdc-button-disabled';
    const style = windowObj.getComputedStyle;
    windowObj.getComputedStyle = node => ({...style(node),pointerEvents: mode === 'pointer' && node === send ? 'none':'auto'});
    let ticks = 0, at = 0;
    sandbox.setTimeout = fn => {
      if (++ticks === 12 && mode === 'settles') box.className = 'ql-editor';
      fn();
    };
    send.addEventListener('click', () => {at=ticks; body.appendChild(el('user-query',{},'new'));});
    const sent = await adapter.sendPrompt('new','','',0);
    assert.deepEqual(clicks,mode==='settles' ? ['click'] : [],mode);
    if (mode==='settles') assert.ok(sent.acknowledged && at>=13);
    else assert.equal(sent.code,'SEND_BTN_UNAVAILABLE');
  }
});

test('Quill button may mount late and be replaced before becoming stable', async () => {
  const { adapter, box, send, el, body, area, sandbox, clicks } = composer();
  box.setAttribute('class', 'ql-editor');
  send.disabled = true;
  let ticks = 0;
  sandbox.setTimeout = fn => {
    if (++ticks === 11) send.disabled = false;
    if (ticks === 12) {
      detach(send);
      const replacement = area.appendChild(el('button', {'aria-label': 'Send'}));
      replacement.addEventListener('click', () => {
        clicks.push('replacement');
        body.appendChild(el('user-query', {}, 'next'));
      });
    }
    fn();
  };
  assert.equal((await adapter.sendPrompt('next', '', '', 0)).acknowledged, true);
  assert.deepEqual(clicks, ['replacement']);
});

test('temporary double mount on a fresh page collapses to one exact user and a new response', async () => {
  for (const scenario of ['fresh', 'history', 'different', 'changed-id']) {
    const {adapter, body, el, send, windowObj} = composer();
    windowObj.location.pathname = '/app';
    if (scenario === 'history') body.appendChild(el('user-query', {}, 'previous'));
    const ghost = el('user-query', {}, 'placeholder');
    const first = el('user-query', scenario === 'changed-id' ? {id:'original'} : {}, 'query');
    send.addEventListener('click', () => { body.appendChild(ghost); body.appendChild(first); });
    assert.equal((await adapter.sendPrompt('query', '', '', scenario === 'history' ? 1 : 0)).ok, true);
    detach(first); detach(ghost);
    body.appendChild(el('user-query', {id:'live'}, scenario === 'different' ? 'other' : 'query'));
    body.appendChild(el('model-response', {}, '', [el('message-content', {}, 'answer')]));
    const poll = adapter.pollWorker(true);
    assert.equal(poll.responseBound, scenario === 'fresh', scenario);
    assert.equal(poll.msgText, scenario === 'fresh' ? 'answer' : '');
  }
});

test('the query fallback selector does not count a duplicate action or wrapper as a message', () => {
  const {adapter, body, el} = composer();
  const actual = el('user-query', {}, 'message');
  body.appendChild(el('div', {class:'user-query-container'}, '', [actual]));
  body.appendChild(el('button', {'data-test-id':'user-query-edit'}, 'edit'));
  const queries = adapter.queryUserQueries();
  assert.equal(queries.length, 1);
  assert.equal(queries[0], actual);
});

test("a uniquely acknowledged long turn survives SPA remount, an unrelated query does not", async () => {
  const { adapter, el, body, send } = composer();
  const text = "a".repeat(3660) + "\nWLA-123456789abc";
  const old = el("user-query", {}, text);
  send.addEventListener("click", () => body.appendChild(old));
  assert.equal((await adapter.sendPrompt(text, "", "", 0)).ok, true);
  detach(old);
  const live = body.appendChild(el("user-query", { "data-message-id": "new" }, text));
  body.appendChild(el("model-response", {}, "", [el("message-content", {}, "WLA-123456789abc")]));
  assert.equal(adapter.pollWorker(true).responseBound, true);
  live.setAttribute("data-message-id", "another");
  assert.equal(adapter.pollWorker(true).responseBound, false);
});

for (const prompt of ["a".repeat(44), "\u4e2d".repeat(3704), "x".repeat(4000), "  \u4e2d\u6587\r\n\r\n```js\r\n\tif (x) {\r\n    f();\r\n}\r\n```\r\n"]) {
  test(`full readback accepts ${prompt.length} characters${prompt.includes("\n") ? " with code and blank lines" : ""}`, async () => {
    const { send, adapter, body, el, clicks } = composer();
    send.addEventListener("click", () => {
      body.appendChild(el("user-query", {}, "", [
        el("div", {}, "You said"), el("div", { class: "query-text" }, prompt.replace(/\r\n/g, "\n")), el("button", {}, "Edit"),
      ]));
    });
    const sent = await adapter.sendPrompt(prompt, "ignored", "ignored", 0);
    assert.equal(sent.acknowledged, true);
    assert.deepEqual(clicks, ["click"]);
  });
}

test("identical ends and lengths cannot hide changed middle text or indentation", async () => {
  const prompt = `head${"a".repeat(1800)}\n    secret\n\n${"z".repeat(1890)}tail`;
  for (const bad of [prompt.replace("secret", "edited"), prompt.replace("    ", " "), prompt.replace("\n\n", "\n")]) {
    const { box, adapter, clicks } = composer();
    box.addEventListener("input", () => { box.innerText = bad; });
    const sent = await adapter.sendPrompt(prompt, "head", "tail", 0);
    assert.equal(sent.reason, "INJECT_INCOMPLETE");
    assert.doesNotMatch(JSON.stringify(sent), /secret|edited/);
    assert.deepEqual(clicks, []);
  }
});

test("Lexical contenteditable NBSP encoding of consecutive spaces is accepted without INJECT_INCOMPLETE", async () => {
  const prompt = 'results: {"stdout":"a  b   c\\nd  e"}';
  const { box, send, adapter, body, el, clicks } = composer();
  box.isContentEditable = true;
  box.setAttribute("data-lexical-editor", "true");
  box.addEventListener("paste", (ev) => {
    ev.preventDefault();
    box.innerText = prompt.replace(/  /g, " \u00a0");
  });
  send.addEventListener("click", () => {
    body.appendChild(el("user-query", {}, "", [
      el("div", { class: "query-text" }, prompt.replace(/  /g, " \u00a0")),
    ]));
    box.innerText = "";
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(sent.acknowledged, true, sent.reason);
  assert.deepEqual(clicks, ["click"]);
});

test("Lexical paragraph with inline span preserves leading and consecutive spaces without innerText collapsing", async () => {
  const prompt = "header\n  recast: JT_1314  ['a', 'b']\n    keys:  ['x']\n\ntail  ";
  const { box, send, adapter, body, el, clicks } = composer();
  box.isContentEditable = true;
  box.setAttribute("data-lexical-editor", "true");
  box.addEventListener("paste", (ev) => {
    ev.preventDefault();
    box.innerHTML = "";
    box.childNodes.length = 0;
    for (const line of prompt.split("\n")) {
      if (line === "") {
        box.appendChild(el("p", {}, "", [el("br")]));
      } else {
        const span = el("span", { "data-lexical-text": "true" }, line);
        const p = el("p", { dir: "ltr" }, "", [span]);
        // Simulate browser CSS innerText whitespace collapsing on <p><span>...</span></p>.
        Object.defineProperty(p, "innerText", {
          configurable: true,
          get() { return line.trim().replace(/ {2,}/g, " "); },
        });
        box.appendChild(p);
      }
    }
  });
  send.addEventListener("click", () => {
    body.appendChild(el("user-query", {}, "", [
      el("div", { class: "query-text" }, "", prompt.split("\n").map((line) =>
        el("p", { class: "query-text-line" }, line === "" ? "\u00a0" : line)
      )),
    ]));
    box.childNodes.length = 0;
    box.innerText = "";
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(sent.acknowledged, true, sent.reason);
  assert.deepEqual(clicks, ["click"]);
});

test("Lexical stripping U+200B zero-width spaces on paste is accepted while visible drops still fail", async () => {
  const prompt = "terms:\u200b  license\u200b\u200b text\n  ok\ufeff";
  const stripped = prompt.replace(/[\u200b\ufeff]/g, "");
  const { box, send, adapter, body, el, clicks } = composer();
  box.isContentEditable = true;
  box.setAttribute("data-lexical-editor", "true");
  box.addEventListener("paste", (ev) => {
    ev.preventDefault();
    box.innerHTML = "";
    box.childNodes.length = 0;
    for (const line of stripped.split("\n")) {
      box.appendChild(el("p", { dir: "ltr" }, "", [el("span", { "data-lexical-text": "true" }, line)]));
    }
  });
  send.addEventListener("click", () => {
    body.appendChild(el("user-query", {}, "", [
      el("div", { class: "query-text" }, "", stripped.split("\n").map((line) =>
        el("p", { class: "query-text-line" }, line)
      )),
    ]));
    box.childNodes.length = 0;
    box.innerText = "";
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(sent.acknowledged, true, sent.reason);
  assert.deepEqual(clicks, ["click"]);
  const oldUq = body.querySelector("user-query");
  if (oldUq) detach(oldUq);
  body.appendChild(el("user-query", {}, "", [
    el("div", { class: "query-text" }, "", stripped.split("\n").map((line) =>
      el("p", { class: "query-text-line" }, line)
    )),
  ]));
  body.appendChild(el("model-response", {}, "", [el("message-content", {}, "ZWSP_REMOUNT_OK")]));
  const polled = adapter.pollWorker(true);
  assert.equal(polled.responseBound, true);
  assert.equal(polled.msgText, "ZWSP_REMOUNT_OK");
});

test("re-render replaces editor and send control; only the current button can submit", async () => {
  const { adapter, box, send, clicks, body, el, area, sandbox } = composer();
  let ticks = 0;
  sandbox.setTimeout = (fn) => {
    ticks++;
    if (ticks === 1) {
      detach(box);
      area.appendChild(el("div", { role: "textbox", "aria-label": "Describe your task" }, "new"));
    }
    if (ticks === 2) {
      detach(send);
      area.appendChild(el("button", { "aria-label": "Send" })).click = () => clicks.push("replacement");
    }
    if (ticks === 6) body.appendChild(el("user-query", {}, "new"));
    fn();
  };
  const sent = await adapter.sendPrompt("new", "", "", 0);
  assert.equal(sent.ok, true, sent.reason);
  assert.deepEqual(clicks, ["replacement"]);
});

test("cleared box, active Stop, unrelated message and lost receipt never allow a retry", async () => {
  const { box, send, body, el, adapter, clicks, area } = composer();
  send.addEventListener("click", () => {
    box.innerText = "";
    area.appendChild(el("button", { "aria-label": "Stop generating" }));
    body.appendChild(el("user-query", {}, "private other prompt"));
    body.appendChild(el("div", { role: "alert" }, "private toast"));
    body.appendChild(el("div", { role: "dialog" }, "private dialog", [el("button", {}, "Continue")]));
    throw new Error("private event error");
  });
  const sent = await adapter.sendPrompt("private expected prompt", "private", "prompt", 0);
  assert.equal(sent.reason, "SUBMIT_UNKNOWN");
  assert.equal(sent.hasStop, true);
  assert.equal(sent.boxLeft, 0);
  assert.doesNotMatch(JSON.stringify(sent), /private/);
  await adapter.sendPrompt("private expected prompt", "", "", 1);
  assert.deepEqual(clicks, ["click"]);
});

test("same-text remount without a new identity is not a receipt", async () => {
  const { body, el, adapter, send, clicks } = composer();
  const old = body.appendChild(el("user-query", {}, "repeat"));
  send.addEventListener("click", () => {
    detach(old);
    body.appendChild(el("user-query", {}, "repeat"));
  });
  assert.equal((await adapter.sendPrompt("repeat", "", "", 1)).reason, "SUBMIT_UNKNOWN");
  assert.equal((await adapter.sendPrompt("repeat", "", "", 1)).reason, "SUBMIT_UNKNOWN");
  assert.deepEqual(clicks, ["click"]);
});

test("deadline crossing during editor stabilization prevents the only click", async () => {
  const { adapter, sandbox, clicks } = composer();
  let now = 5;
  sandbox.Date = { now: () => now };
  sandbox.setTimeout = (fn, ms) => { now += ms; fn(); };
  const sent = await adapter.sendPrompt("late", "", "", 0, 300, []);
  assert.equal(sent.reason, "EXT_TIMEOUT");
  assert.deepEqual(clicks, []);
});

test("ordinary Cancel, stop recording, and dialog Stop are not generation controls", async () => {
  const { area, body, el, adapter, box } = composer();
  for (const label of ["Cancel", "Cancel upload", "Stop recording"]) area.appendChild(el("button", { "aria-label": label }));
  body.appendChild(el("dialog", {}, "", [el("button", { "aria-label": "Stop generating" })]));
  assert.equal(adapter.sendGate().ok, true);
  assert.equal(adapter.pollWorker(true).hasStop, false);
  assert.equal((await adapter.stopWorker()).stopped, false);
  box.innerText = "draft";
  area.appendChild(el("button", { "aria-label": "Stop generating" }));
  assert.equal((await adapter.sendPrompt("new", "", "", 0)).code, "WORKER_BUSY");
  assert.equal(box.innerText, "draft");
  body.appendChild(el("dialog", {}, "Waiting for your input"));
  assert.equal(adapter.sendGate().code, "GEMINI_NEED_INPUT");
  body.appendChild(el("div", { role: "alert" }, "Quota exceeded: private"));
  assert.equal(adapter.sendGate().code, "QUOTA_EXHAUSTED");
  assert.doesNotMatch(JSON.stringify(adapter.sendGate()), /private/);
});

test("reply polling detects late quota notices without copying banner text", () => {
  for (const attrs of [{ role: "status" }, { role: "dialog" }, { class: "quota-banner" }, { role: "alert" }]) {
    const { body, el, adapter } = composer();
    assert.equal(adapter.pollWorker(false).alerts.length, 0);
    body.appendChild(el("div", attrs, "Quota exceeded: private"));
    const poll = adapter.pollWorker(false);
    assert.equal(poll.alerts[0], "QUOTA_EXHAUSTED");
    assert.doesNotMatch(JSON.stringify(poll), /private/);
  }
});

test("upload requires a newly injected exact target in this composer", async () => {
  const { body, area, el, adapter } = composer();
  const name = "sample.mp3";
  area.appendChild(el("uploader-file-preview", {}, name));
  const inj = await adapter.uploadInject(name, "audio/mpeg", "YQ==");
  assert.equal(inj.beforePreviewCount, 1);
  const check = () => adapter.uploadCheck("sample", name, 1, 0);
  assert.equal(check().ready, false);
  area.appendChild(el("uploader-file-preview", {}, "sample.mid"));
  area.appendChild(el("uploader-file-preview", {}, "xsample.mp3"));
  body.appendChild(el("input-area-v2", {}, "", [el("uploader-file-preview", {}, name)]));
  body.appendChild(el("user-query", {}, "", [el("uploader-file-preview", {}, name)]));
  assert.equal(check().previewCount, 3);
  assert.equal(check().ready, false);
  assert.equal(adapter.verifyUploads([name]).ok, false);
  assert.equal(adapter.verifyUploads([]).ok, false);
});

test("multiple file inputs: only the primary composer uploader receives the audio", async () => {
  const { adapter, input, area, el } = composer();
  const accept = Array.from({length: 187}, (_, n) => `.ext${n}`).join(',');
  input.setAttribute('accept', accept);
  const image = area.appendChild(el('input', {type:'file', accept:'image/png,image/jpeg'}));
  const primary = el('input', {type:'file', accept});
  primary.multiple = true;
  area.appendChild(el('images-files-uploader', {}, '', [primary]));
  const changed = [];
  for (const field of [primary,input,image]) field.addEventListener('change',()=>changed.push(field));
  assert.equal((await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==')).method,'fileInput');
  assert.deepEqual(changed,[primary]);
  assert.equal(adapter.uploadCheck('probe','probe.mp3',0,0).ready,false);
  area.appendChild(el('uploader-file-preview',{},'MP3\nprobe\nRemove file'));
  assert.equal(adapter.uploadCheck('probe','probe.mp3',0,0).ready,true);
});

test("an image-only chooser must not capture MP3 files", async () => {
  const { adapter, input, area, el } = composer();
  input.setAttribute('accept','image/*');
  const audio = area.appendChild(el('input', { type:'file', accept:'.wav, audio/*' }));
  let audioChanges=0;
  input.addEventListener('change',()=>assert.fail('image uploader received audio'));
  audio.addEventListener('change',()=>audioChanges++);
  const res=await adapter.uploadInject('probe.mp3','audio/mpeg','YQ==');
  assert.equal(res.method,'fileInput');
  assert.equal(audioChanges,1);
});

test("missing input, failed file assignment, unacknowledged paste and rejection are distinct", async () => {
  const { input, box, area, body, el, adapter } = composer();
  const inject = () => adapter.uploadInject("private.mp3", "audio/mpeg", "YQ==");
  Object.defineProperty(input, "files", { get: () => [], set: () => {} });
  assert.equal((await inject()).code, "UPLOAD_INJECT_FAILED");
  detach(input);
  detach(box);
  assert.equal((await inject()).code, "FILE_INPUT_NOT_FOUND");
  area.appendChild(box);
  assert.equal((await inject()).method, "textbox_paste");
  const check = () => adapter.uploadCheck("private", "private.mp3", 0, 0);
  assert.equal(check().code, "UPLOAD_INJECT_UNCONFIRMED");
  area.appendChild(el("uploader-file-preview", {}, "private.mp3"));
  body.appendChild(el("div", { role: "alert" }, "Unsupported file: private.mp3"));
  assert.equal(check().code, "UPLOAD_REJECTED");
  assert.equal(check().ready, false);
  assert.doesNotMatch(JSON.stringify(check()), /private/);
});

test("recognize a new attachment chip by exact accessible name, never an older matching chip", async () => {
  const { adapter, area, el } = composer();
  const old = area.appendChild(el('button', { 'aria-label': 'Remove attachment: \u201cold.mp3\u201d' }));
  await adapter.uploadInject('old.mp3', 'audio/mpeg', 'YQ==');
  assert.equal(adapter.uploadCheck('old', 'old.mp3', 1, 0).ready, false);
  detach(old);
  await adapter.uploadInject('probe.mp3', 'audio/mpeg', 'YQ==');
  area.appendChild(el('file-chip', {}, '', [el('button', { 'aria-label': 'Remove attachment: \u201cprobe.mp3\u201d' })]));
  assert.equal(adapter.uploadCheck('probe', 'probe.mp3', 0, 0).ready, true);
});

test('attachment names are not upload errors or progress, while real alerts still block submission', async () => {
  for (const name of ['error-report.txt','rejected-samples.txt','unsupported.csv','processing notes.txt','\u4e0a\u4f20\u5931\u8d25\u8bb0\u5f55.txt']) {
    for (const split of [true,false]) {
      const {adapter,area,el,body} = composer();
      const stem = name.slice(0,name.lastIndexOf('.'));
      const ext = name.slice(name.lastIndexOf('.')+1);
      await adapter.uploadInject(name,'text/plain','YQ==');
      const card = area.appendChild(el('uploader-file-preview',{},split ? `${ext}\n${stem}` : name,[
        el('button',{'aria-label':`Remove attachment: \u201c${name}\u201d`}),
      ]));
      const check = () => adapter.uploadCheck(stem,name,0,0);
      assert.equal(check().ready,true,name);
      assert.equal(adapter.verifyUploads([name]).ok,true,name);
      const alert = body.appendChild(el('div',{role:'alert'},`Upload failed: ${name}`));
      assert.equal(check().code,'UPLOAD_REJECTED');
      detach(alert);
      assert.equal(check().ready,true);
      card.appendChild(el('div',{},'Upload failed'));
      assert.equal(adapter.verifyUploads([name]).code,'UPLOAD_REJECTED');
    }
  }
});

test('attachment input event exceptions after assignment are not pre-action refusals', async () => {
  const {adapter,input} = composer();
  input.addEventListener('change',()=>{throw Error('private fixture');});
  const reply = await adapter.uploadInject('one.txt','text/plain','YQ==');
  assert.equal(reply.code,'UPLOAD_UNKNOWN');
  assert.doesNotMatch(JSON.stringify(reply),/private/);
});

test("audio preview uses separate extension and stem lines on the same card", async () => {
  const { adapter, area, el } = composer();
  await adapter.uploadInject('probe.mp3', 'audio/mpeg', 'YQ==');
  const stem = area.appendChild(el('uploader-file-preview', {}, 'MID\nprobe'));
  const ext = area.appendChild(el('uploader-file-preview', {}, 'MP3\nother'));
  assert.equal(adapter.uploadCheck('probe', 'probe.mp3', 0, 0).ready, false);
  detach(stem);
  detach(ext);
  area.appendChild(el('uploader-file-preview', {}, 'MP3\nprobe\nRemove file'));
  assert.equal(adapter.uploadCheck('probe', 'probe.mp3', 0, 0).ready, true);
  assert.equal(adapter.verifyUploads(['probe.mp3']).ok, true);
});

test("two uploads complete separately, never repeat, and must both survive prompt injection", async () => {
  const { input, area, box, el, adapter, body, clicks } = composer();
  const names = ["sample.mid", "sample.mp3"];
  const cards = [];
  input.addEventListener("change", () => {
    const card = el("uploader-file-preview", { "aria-busy": "true" }, "", [
      el("span", { title: input.files[0].name }),
    ]);
    cards.push(area.appendChild(card));
  });
  body.appendChild(el("model-response", {}, "Loading attachment..."));
  for (const name of names) {
    const inj = await adapter.uploadInject(name, "audio/mpeg", "YQ==");
    const check = () => adapter.uploadCheck("sample", name, inj.beforePreviewCount, inj.beforeImgCount);
    assert.equal(check().code, "UPLOAD_PROCESSING");
    assert.equal(check().ready, false);
    cards.at(-1).setAttribute("aria-busy", "false");
    assert.equal(check().ready, true);
    assert.equal((await adapter.uploadInject(name, "audio/mpeg", "YQ==")).method, "already_injected");
  }
  assert.equal(cards.length, 2);
  assert.equal(adapter.verifyUploads(names).ok, true);
  assert.equal(adapter.verifyUploads([names[1]]).ok, false);
  cards[1].setAttribute("aria-busy", "true");
  assert.equal(adapter.verifyUploads(names).code, "UPLOAD_PROCESSING");
  cards[1].setAttribute("aria-busy", "false");
  box.addEventListener("input", () => detach(cards[0]));
  const sent = await adapter.sendPrompt("send", "", "", 0, 0, names);
  assert.equal(sent.reason, "UPLOAD_PREVIEW_LOST");
  assert.deepEqual(clicks, []);
});

test('Lexical groups two same-stem attachments under one persistent preview UL', async () => {
  for (const attrs of [{'data-test-id':'file-preview-list'}, {class:'file-chip-list'}]) {
    const {adapter, box, area, el, send, body, clicks} = composer();
    box.setAttribute('data-lexical-editor','true');
    const list = area.appendChild(el('ul',attrs));
    const row = name => list.appendChild(el('li',{},'',[
      el('div',{},'', [el('span',{title:name},name),el('div',{},'', [el('button',{'aria-label':`Remove ${name}`})])]),
    ]));
    const names = ['probe.mid','probe.mp3'];
    await adapter.uploadInject(names[0],'audio/midi','YQ==');
    const first = row(names[0]);
    assert.equal(adapter.uploadCheck('probe',names[0],0,0).ready,true);
    const next = await adapter.uploadInject(names[1],'audio/mpeg','YQ==');
    assert.equal(next.beforePreviewCount,1);
    const check = () => adapter.uploadCheck('probe',names[1],1,0);
    assert.equal(check().ready,false);
    const second = row(names[1]);
    second.setAttribute('aria-busy','true');
    assert.equal(check().code,'UPLOAD_PROCESSING');
    second.setAttribute('aria-busy','false');
    assert.equal(check().ready,true);
    assert.equal(check().previewCount,2);
    assert.equal(adapter.verifyUploads(names).ok,true);
    detach(first);
    assert.equal(adapter.verifyUploads(names).code,'UPLOAD_PREVIEW_LOST');
    row(names[0]);
    send.addEventListener('click', () => {detach(list); body.appendChild(el('user-query',{},'hello'));});
    assert.equal((await adapter.sendPrompt('hello','','',0,0,names)).acknowledged,true);
    assert.deepEqual(clicks,['click']);
  }
});

test("both targets survive a composer redraw with grouped chips and split filename labels", async () => {
  const { area, el, adapter, send, body } = composer();
  const names = ["clean.mid", "clean.mp3"];
  const group = area.appendChild(el("div", { class: "file-preview-container" }, "", [
    el("div", { class: "file-preview-chip", hidden: "" }),
  ]));
  const addCard = (ext) => group.appendChild(el("uploader-file-preview", {}, "", [
    el("div", { class: "file-name" }, "clean"), el("div", { class: "file-type" }, ext),
  ]));
  for (const name of names) {
    const inj = await adapter.uploadInject(name, "audio/mpeg", "YQ==");
    addCard(name.split(".")[1].toUpperCase());
    const checked = adapter.uploadCheck("clean", name, inj.beforePreviewCount, 0);
    assert.equal(checked.ready, true);
  }
  group.innerHTML = "";
  addCard("MID");
  addCard("MP3");
  assert.equal(adapter.verifyUploads(names).ok, true);
  send.addEventListener("click", () => {
    detach(group);
    body.appendChild(el("user-query", {}, "send"));
  });
  assert.equal((await adapter.sendPrompt("send", "", "", 0, 0, names)).ok, true);
  assert.equal(adapter.verifyUploads([]).ok, true);
});

test("virtualized identical turns use distinct message identities; stale and foreign replies are hidden", async () => {
  const { body, el, adapter, send } = composer();
  const oldUser = body.appendChild(el("user-query", { "data-turn-id": "1" }, "again"));
  const answer = (id) => el("model-response", { "data-turn-id": id }, "", [el("message-content", {}, "same reply")]);
  const oldReply = body.appendChild(answer("1"));
  send.addEventListener("click", () => {
    detach(oldUser);
    body.appendChild(el("user-query", { "data-turn-id": "2" }, "again"));
  });
  assert.equal((await adapter.sendPrompt("again", "", "", 1)).ok, true);
  assert.equal(adapter.pollWorker(true).respReady, false);
  detach(oldReply);
  body.appendChild(oldReply);
  assert.equal(adapter.pollWorker(true).msgText, "");
  detach(oldReply);
  const wrong = body.appendChild(answer("3"));
  assert.equal(adapter.pollWorker(true).respReady, false);
  detach(wrong);
  body.appendChild(answer("2"));
  const reply = adapter.pollWorker(true);
  assert.equal(reply.responseBound, true);
  assert.equal(reply.msgText, "same reply");
  assert.equal(reply.respCount, 1);
  detach(body.querySelector("user-query"));
  assert.equal(adapter.pollWorker(true).responseBound, true);
  body.appendChild(el("user-query", { "data-turn-id": "3" }, "again"));
  body.appendChild(answer("3"));
  assert.equal(adapter.pollWorker(true).msgText, "");
});

test("shell paragraphs preserve Python indentation and blank lines through stable extraction", async () => {
  const { body, el, adapter, send } = composer();
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, "test")));
  assert.equal((await adapter.sendPrompt("test", "", "", 0)).ok, true);
  const lines = ["@@SH", "python - <<'PY'", "if True:", "    if True:", "        print(42)", "", "", "if True:", "\tprint(1)", "PY", "@@END"];
  const paragraphs = lines.map((line) => el("p", {}, "", [el("span", {}, line)]));
  paragraphs.splice(3, 0, el("p", { "aria-hidden": "true" }, "unrelated"));
  const resp = body.appendChild(el("model-response", {}, "", [el("message-content", {}, "", [
    el("p", {}, "Before"), ...paragraphs, el("p", {}, "After"),
  ])]));
  const expected = `Before\n\n${lines.join("\n")}\n\nAfter`;
  assert.equal(adapter.extractResponseMessageText(resp), expected);
  assert.equal(adapter.pollWorker(true).msgText, "");
  assert.equal(adapter.pollWorker(true).msgText, expected);
});

test("a shell block split between response parts keeps indentation without changing prose or inventing an end marker", () => {
  const { body, el, adapter } = composer();
  const content = (s) => el("message-content", {}, "", [el("p", {}, s)]);
  const resp = body.appendChild(el("model-response", {}, "", [
    content("  one  "), content("  two  "), content("@@SH timeout=30s"),
    content("python - <<'PY'\nif True:"), content("    print(1)"),
  ]));
  const first = "one\n\ntwo\n\n@@SH timeout=30s\npython - <<'PY'\nif True:\n    print(1)";
  assert.equal(adapter.extractResponseMessageText(resp), first);
  resp.appendChild(content("PY\n@@END"));
  resp.appendChild(content("  next  "));
  assert.equal(adapter.extractResponseMessageText(resp), `${first}\nPY\n@@END\n\nnext`);
});

test("shell layout state stays inside the reply and leaves labelled examples and inline directives alone", () => {
  const { body, el, adapter } = composer();
  const reply = (...parts) => body.appendChild(el("model-response", {}, "", parts));
  const part = (text) => el("message-content", {}, text);
  const para = (text) => el("message-content", {}, "", [el("p", {}, text)]);
  const open = reply(part("@@SH\nif true; then"), para("    echo ok"));
  assert.equal(adapter.extractResponseMessageText(open), "@@SH\nif true; then\n    echo ok");
  const example = el("message-content", {}, "", [el("pre", {}, "", [el("code", { class: "language-python" }, "@@SH\n    sample")])]);
  const other = reply(example, para("  after  "), para("@@SH echo hi @@END"), para("  prose  "));
  assert.equal(adapter.extractResponseMessageText(other), "```python\n@@SH\n    sample\n```\n\nafter\n\n@@SH echo hi @@END\n\nprose");
});

test("toolbar, thought text, and empty placeholders cannot become a reply", () => {
  const { body, el, adapter } = composer();
  body.appendChild(el("user-query", {}, "test"));
  const content = el("message-content", {}, "", [el("div", { role: "toolbar" }, "private actions")]);
  const resp = body.appendChild(el("model-response", {}, "", [
    el("model-thoughts", {}, "", [el("message-content", {}, "private thoughts")]),
    el("div", { class: "response-actions" }, "private controls"), content,
  ]));
  const empty = adapter.pollWorker(true);
  assert.equal(empty.state, "running");
  assert.doesNotMatch(JSON.stringify(empty), /private/);
  content.appendChild(el("div", { class: "markdown" }, "Done\nCopy\nthumb_up"));
  assert.equal(adapter.extractResponseMessageText(resp), "Done\nCopy\nthumb_up");
  assert.doesNotMatch(JSON.stringify(adapter.pollWorker(false)), /thumb_up|private/);
});

test("a missing user anchor, an empty mount and an explicit empty completion stay distinct", async () => {
  const { body, el, adapter, send } = composer();
  body.appendChild(el("model-response", {}, "orphaned history"));
  assert.equal(adapter.pollWorker(true).respReady, false);
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, "go")));
  assert.equal((await adapter.sendPrompt("go", "", "", 0)).ok, true);
  const placeholder = body.appendChild(el("model-response", {}, "", [el("message-content")]));
  assert.equal(adapter.pollWorker(true).state, "running");
  detach(placeholder);
  const resp = body.appendChild(el("model-response", {}, "", [
    el("message-content"), el("span", { role: "status" }, "Completed"),
  ]));
  const empty = adapter.pollWorker(true);
  assert.equal(empty.state, "done");
  assert.equal(empty.responseBound, true);
  assert.equal(empty.msgText, "");
  assert.equal(empty.allText, "");
  resp.querySelector("message-content").innerText = "late content";
  assert.equal(adapter.pollWorker(true).msgText, "late content");
});

test("an inactive progress indicator in a collapsed thought does not mask a finished reply", async () => {
  const {body,el,adapter,send}=composer();
  send.addEventListener('click',()=>body.appendChild(el('user-query',{},'run')));
  assert.equal((await adapter.sendPrompt('run','','',0)).ok,true);
  const previous=el('div',{'aria-expanded':'false'},'', [el('span',{role:'progressbar'}),el('div',{},'Thinking')]);
  body.appendChild(el('model-response',{},'', [previous,el('message-content',{},'@@BRIDGE {"op":"read","path":"a"}')]));
  assert.equal(adapter.pollWorker(true).state,'running');
  assert.equal(adapter.pollWorker(true).state,'done');
  previous.setAttribute('aria-expanded','true');
  assert.equal(adapter.pollWorker(true).thinking,true);
  assert.equal(adapter.pollWorker(true).msgText,'');
});

test("tool output waits for unchanged content without thinking, waiting input, or active requests", async () => {
  const { body, el, adapter, send, runtime } = composer();
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, "run")));
  await adapter.sendPrompt("run", "", "", 0);
  const msg = el("message-content", {}, "@@SH\necho pa");
  const progress = el("span", { role: "progressbar" });
  const resp = body.appendChild(el("model-response", {}, "", [msg, progress]));
  const poll = () => adapter.pollWorker(true);
  assert.equal(poll().thinking, true);
  assert.equal(poll().msgText, "");
  detach(progress);
  const wait = resp.appendChild(el("div", { role: "status" }, "Waiting for your input"));
  assert.equal(poll().state, "waiting_input");
  detach(wait);
  runtime.getActiveFetchCount = () => 1;
  assert.equal(poll().state, "running");
  runtime.getActiveFetchCount = () => 0;
  assert.equal(poll().state, "running");
  msg.innerText = "@@SH\necho pass\n@@END";
  assert.equal(poll().state, "running");
  assert.equal(poll().msgText, msg.innerText);
});

test("blank query-text-line with Angular comment node alongside BR still matches submitted prompt", async () => {
  const { body, el, adapter, send } = composer();
  const prompt = "No local tools are available. Answer directly.\n\nHealth check only. Reply with exactly one line: WLA_PING_OK";
  send.addEventListener("click", () => {
    const blank = el("p", { class: "query-text-line" }, "", [el("br")]);
    blank.childNodes.push({ nodeType: 8, nodeValue: "" });
    const qt = el("div", { class: "query-text" }, "", [
      el("p", { class: "query-text-line" }, "No local tools are available. Answer directly."),
      blank,
      el("p", { class: "query-text-line" }, "Health check only. Reply with exactly one line: WLA_PING_OK"),
    ]);
    qt.childNodes.push({ nodeType: 8, nodeValue: "" });
    body.appendChild(el("user-query", {}, "", [qt]));
  });
  const res = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(res.ok, true);
  assert.equal(res.acknowledged, true);
});

test("prompt-file trailing newline trimmed by Gemini still acknowledges submission", async () => {
  const { body, el, adapter, send } = composer();
  const prompt = "Line one\n\nLine three\n";
  send.addEventListener("click", () => {
    const qt = el("div", { class: "query-text" }, "", [
      el("p", { class: "query-text-line" }, "Line one"),
      el("p", { class: "query-text-line" }, "", [el("br")]),
      el("p", { class: "query-text-line" }, "Line three"),
    ]);
    body.appendChild(el("user-query", {}, "", [qt]));
  });
  const res = await adapter.sendPrompt(prompt, "", "", 0);
  assert.equal(res.ok, true);
  assert.equal(res.acknowledged, true);
});

test("Task Mode intermediate progress narration waits in needs_flush until final content or completion chrome appears", async () => {
  const { body, el, adapter, send } = composer();
  send.addEventListener("click", () => body.appendChild(el("user-query", {}, "solve")));
  assert.equal((await adapter.sendPrompt("solve", "", "", 0)).ok, true);
  const content = el("message-content", {}, "", [
    el("p", {}, "Listening to your reference recording to prepare your response"),
    el("p", {}, "Formulating your JSON prediction object for the task"),
  ]);
  const resp = body.appendChild(el("model-response", {}, "", [content]));
  const mid = adapter.pollWorker(true);
  assert.equal(mid.state, "needs_flush");
  assert.equal(mid.progressNarration, true);
  assert.equal(mid.hasResponseActions, false);

  // Once final JSON content arrives, state transitions to done immediately even without chrome.
  content.appendChild(el("p", {}, '{"answer": [1, 2, 3]}'));
  const fin = adapter.pollWorker(true);
  assert.equal(fin.state, "done");
  assert.equal(fin.progressNarration, false);

  // If only progress-shaped text appears alongside response actions, completion chrome unlocks done.
  content.childNodes.pop();
  resp.appendChild(el("div", { class: "response-actions" }, "Copy"));
  const withActions = adapter.pollWorker(true);
  assert.equal(withActions.state, "done");
  assert.equal(withActions.hasResponseActions, true);
  assert.equal(withActions.progressNarration, false);
});

test("uploadCheck matches .md preview cards with human-readable type badge or stem-only label without false positives", async () => {
  for (const [labelText, expectReady] of [
    ["MARKDOWN\nproject_proposal", true],
    ["project_proposal\n\u79fb\u9664 project_proposal", true],
    ["PDF\nproject_proposal", false],
    ["project_proposal.pdf", false],
  ]) {
    const { adapter, area, el } = composer();
    await adapter.uploadInject("project_proposal.md", "text/markdown", "IyBoZWxsbw==");
    area.appendChild(el("uploader-file-preview", {}, labelText));
    const chk = adapter.uploadCheck("project_proposal", "project_proposal.md", 0, 0);
    assert.equal(chk.ready, expectReady, labelText);
    assert.equal(adapter.verifyUploads(["project_proposal.md"]).ok, expectReady, labelText);
  }
});

test("reloaded selfDraft on hidden Quill clicks send button instead of dispatching Enter", async () => {
  const { adapter, box, send, body, el, documentObj, clicks } = composer();
  const prompt = "x".repeat(4200);
  box.isContentEditable = true;
  box.className = "ql-editor";
  box.innerText = prompt;
  documentObj.visibilityState = "hidden";
  let enterCount = 0;
  box.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      enterCount++;
      ev.preventDefault();
    }
  });
  send.addEventListener("click", () => {
    body.appendChild(el("user-query", {}, "", [el("div", { class: "query-text" }, prompt)]));
    box.innerText = "";
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0, 0, [], true, true);
  assert.equal(sent.ok, true, sent.reason);
  assert.equal(sent.acknowledged, true);
  assert.equal(enterCount, 0, "selfDraft must not rely on synthetic Enter in hidden Quill");
  assert.deepEqual(clicks, ["click"]);
});

test("benign informational Got-it/Learn-more modal returns GEMINI_NOTICE_PENDING in edgeRender and is dismissible by prepareNeon", () => {
  const { adapter, body, el, documentObj, windowObj } = composer();
  documentObj.visibilityState = "hidden";
  documentObj.readyState = "complete";
  windowObj.innerWidth = 1200;
  windowObj.innerHeight = 600;
  let clickedGotIt = 0;
  const learnMore = el("button", {}, "\u4e86\u89e3\u8be6\u60c5");
  const gotIt = el("button", {}, "\u77e5\u9053\u4e86");
  gotIt.click = () => {
    clickedGotIt++;
    detach(dlg);
  };
  const dlg = body.appendChild(el("div", { role: "dialog" }, "Gemini \u4f7f\u7528\u8bf4\u660e", [learnMore, gotIt]));

  const edgeRes = adapter.edgeRender("arm", "a".repeat(32), true);
  assert.equal(edgeRes.code, "GEMINI_NOTICE_PENDING");

  const prep1 = adapter.prepareNeon(true);
  assert.equal(prep1.errorCode, "GEMINI_NOTICE_PENDING");
  assert.equal(prep1.clickedNotice, true);
  assert.equal(clickedGotIt, 1);

  // Permission / consent dialogs must NEVER be auto-dismissed.
  const permDlg = body.appendChild(el("div", { role: "dialog" }, "Agree to terms and allow permission", [
    el("button", {}, "Got it"),
  ]));
  assert.equal(adapter.edgeRender("arm", "b".repeat(32), true).code, "WORKER_PAGE_CHANGED");
  detach(permDlg);
});

test("uploadCheck matches ellipsized and truncated long filenames while rejecting mismatches and ambiguous prefixes", async () => {
  const longName = "wla_pack_bundle_20261225_very_long_audit_report.txt";
  const longStem = "wla_pack_bundle_20261225_very_long_audit_report";
  for (const [cardText, expectReady] of [
    ["TXT\nwla_pack_bundle_2026...\nRemove wla_pack_bundle_2026...", true],
    ["TXT\nwla_pack_bundle_2026\u2026\nRemove wla_pack_bundle_2026\u2026", true],
    ["TXT\nwla_pack_...report\nRemove wla_pack_...report", true],
    ["TXT\nwla_pack_bundle_2026122\nRemove wla_pack_bundle_2026122", true],
    ["PDF\nwla_pack_bundle_2026...", false],
    ["TXT\nother_file_name_2026...", false],
  ]) {
    const { adapter, area, el } = composer();
    await adapter.uploadInject(longName, "text/plain", "aGVsbG8=");
    area.appendChild(el("uploader-file-preview", {}, cardText));
    const chk = adapter.uploadCheck(longStem, longName, 0, 0);
    assert.equal(chk.ready, expectReady, cardText);
    assert.equal(adapter.verifyUploads([longName]).ok, expectReady, cardText);
  }

  // Two distinct uploads sharing the same truncated prefix must be rejected as ambiguous.
  const { adapter, area, el } = composer();
  const fileA = "wla_pack_bundle_shared_prefix_alpha.txt";
  const fileB = "wla_pack_bundle_shared_prefix_beta.txt";
  await adapter.uploadInject(fileA, "text/plain", "YQ==");
  await adapter.uploadInject(fileB, "text/plain", "Yg==");
  area.appendChild(el("uploader-file-preview", {}, "TXT\nwla_pack_bundle_shared_..."));
  assert.equal(adapter.uploadCheck("wla_pack_bundle_shared_prefix_alpha", fileA, 0, 0).ready, false);
  assert.equal(adapter.verifyUploads([fileA, fileB]).ok, false);
});

test("reuseSelfDraft never deletes the last prompt character when probe insertText is ignored", async () => {
  const { adapter, box, send, body, el, documentObj, windowObj, clicks } = composer();
  const prompt = "a".repeat(6084);
  box.isContentEditable = true;
  box.className = "ql-editor";
  box.innerText = prompt;
  documentObj.activeElement = box;
  documentObj.visibilityState = "hidden";
  send.focus = () => { documentObj.activeElement = send; };
  windowObj.getSelection = () => ({
    selectAllChildren() {},
    collapseToEnd() {},
    anchorNode: box,
    focusNode: box,
    isCollapsed: true,
  });
  let deletes = 0;
  documentObj.execCommand = (cmd) => {
    if (cmd === "insertText") return false; // Simulate Quill ignoring trailing probe space.
    if (cmd === "delete") {
      deletes++;
      box.innerText = box.innerText.slice(0, -1);
      return true;
    }
    return false;
  };
  send.addEventListener("click", () => {
    body.appendChild(el("user-query", {}, "", [el("div", { class: "query-text" }, box.innerText)]));
    box.innerText = "";
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0, 0, [], true, true);
  assert.equal(deletes, 0, "delete must not run if probe insertText did not lengthen box text");
  assert.equal(sent.ok, true, sent.reason);
  assert.equal(sent.acknowledged, true);
  assert.deepEqual(clicks, ["click"]);
});

test("empty focused Quill editor with null selection collapses caret into box for nativeQuill insertText", async () => {
  const { adapter, box, send, body, el, documentObj, windowObj, clicks } = composer();
  const prompt = "x".repeat(6200);
  box.isContentEditable = true;
  box.className = "ql-editor";
  documentObj.activeElement = box;
  documentObj.visibilityState = "hidden";
  const sel = {
    isCollapsed: false,
    anchorNode: null,
    focusNode: null,
    selectAllChildren(node) {
      this.anchorNode = node;
      this.focusNode = node;
    },
    collapseToEnd() {
      this.isCollapsed = true;
    },
  };
  windowObj.getSelection = () => sel;
  let inserts = 0;
  documentObj.execCommand = (cmd, _, text) => {
    if (cmd === "insertText") {
      inserts++;
      box.innerText = text;
      box.dispatchEvent({ type: "input" });
      return true;
    }
    return false;
  };
  box.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      body.appendChild(el("user-query", {}, "", [el("div", { class: "query-text" }, box.innerText)]));
      box.innerText = "";
    }
  });
  const sent = await adapter.sendPrompt(prompt, "", "", 0, 0, [], true);
  assert.equal(inserts, 1);
  assert.equal(sent.ok, true, sent.reason);
  assert.equal(sent.edit.nativeQuill, true);
  assert.deepEqual(clicks, ["keydown"]);
});

test("edgeRender recovery paints an existing conversation tab with an unsent draft while default mode still rejects it", () => {
  const { adapter, box, body, el, documentObj: d, windowObj: w, sandbox } = composer();
  sandbox.setTimeout = () => 1;
  box.className = "ql-editor";
  box.isContentEditable = true;
  box.innerText = "unsent long prompt";
  d.visibilityState = "hidden";
  d.readyState = "complete";
  d.timeline = { currentTime: 100 };
  w.innerWidth = 900;
  w.innerHeight = 600;
  w.performance = {
    now: () => 200,
    getEntriesByType: (type) => (type === "paint" ? [{ name: "first-contentful-paint", startTime: 50 }] : []),
  };
  body.appendChild(el("user-query", {}, "turn 1"));
  body.appendChild(el("model-response", {}, "", [el("message-content", {}, "reply 1")]));

  assert.equal(adapter.edgeRender("arm", "a".repeat(32), false, []).code, "WORKER_PAGE_CHANGED");

  let frame;
  w.requestAnimationFrame = (fn) => { frame = fn; return 1; };
  const arm = adapter.edgeRender("arm", "b".repeat(32), false, [], true);
  assert.equal(arm.armed, true);
  assert.equal(typeof frame, "function");
  frame();
  const fin = adapter.edgeRender("finish", "b".repeat(32), false, [], true);
  assert.equal(fin.ready, true);
  assert.equal(fin.frame, true);
});
