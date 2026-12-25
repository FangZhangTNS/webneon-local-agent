import test from "node:test";
import assert from "node:assert/strict";
import vm from "node:vm";
import {
  pageHookSource,
  createMockDOM,
  mountPageRuntime,
  createChromeBgEnv,
} from "./test_dom_harness.mjs";

function createHardeningEnv({ pathname = "/u/1/app", execCommandInsert = true } = {}) {
  const domEnv = createMockDOM({ pathname, execCommandInsert });
  const runtime = mountPageRuntime(domEnv, { immediateTimers: true });
  return {
    body: domEnv.body,
    el: domEnv.el,
    windowObj: domEnv.windowObj,
    documentObj: domEnv.documentObj,
    adapter: runtime.adapter,
    contracts: runtime.contracts,
  };
}

test("sidebar plan and inline model picker work without legacy Gemini components", async () => {
  const env = createMockDOM({ url: "https://gemini.google.com/app?wla_profile=demo-profile" });
  const { body, el } = env;
  body.appendChild(el("aside", {}, "", [
    el("a", { href: "/app/history" }, "Ultra"),
    el("button", { "aria-label": "Google Account: Demo (demo@example.com)" }, "", [
      el("span", {}, "Demo"), el("span", {}, "Pro"),
    ]),
  ]));
  const box = el("div", { role: "textbox", "aria-placeholder": "Describe a task" });
  const model = el("button", { "aria-haspopup": "menu" }, "Neon keyboard_arrow_down");
  body.appendChild(el("main", {}, "", [
    el("div", {}, "", [el("div", {}, "", [box]), model]),
    el("button", {}, "Chat"), el("button", { "aria-pressed": "true" }, "Task"),
  ]));
  const { adapter } = mountPageRuntime(env);
  const bg = createChromeBgEnv({ domEnv: env, wsConnects: false });
  const probe = await bg.bgCtx.probeGeminiTabDOM(101);
  assert.equal(probe.plan, "pro");
  assert.equal(probe.hasTaskToggle, true);
  assert.equal(probe.isNeon, true);
  assert.equal(adapter.contractProbe().contracts["mode.switcher"].ok, true);
  assert.equal(adapter.prepareNeon().isNeon, true);
  assert.equal(adapter.sendGate().ok, true);
  model.innerText = "Hydrogen";
  assert.equal(adapter.sendGate().ok, false);
  model.innerText = "";
  body.appendChild(el("button", {}, "Neon"));
  body.appendChild(el("aside", {}, "", [el("button", {}, "Neon")]));
  assert.equal(adapter.sendGate().code, "MODE_SWITCHER_MISSING");
});

test("Gemini introduction with a Google identity is not a ready workspace", async () => {
  const url = "https://gemini.google.com/?wla_profile=chrome-profile-23&pli=1";
  const env = createMockDOM({ url });
  const { body, el } = env;
  body.appendChild(el("button", { "aria-label": "Google Account: Demo (demo@example.com)" }));
  body.appendChild(el("a", { href: "/app" }, "\u4e0e Gemini \u5bf9\u8bdd"));
  const { adapter } = mountPageRuntime(env);
  const result = adapter.probeGeminiTab();
  assert.equal(result.signedIn, false);
  assert.equal(result.error, "GEMINI_LANDING_PAGE");
  assert.equal(adapter.sendGate().code, "GEMINI_LANDING_PAGE");
  const bg = createChromeBgEnv({ domEnv: env, tabUrl: url, wsConnects: false });
  await assert.rejects(bg.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "slot1", maxAttempts: 1 }),
    (err) => err.code === "GEMINI_LANDING_PAGE");
  body.appendChild(el("div", { role: "textbox", "aria-label": "Describe a task" }));
  assert.equal(adapter.probeGeminiTab().signedIn, true);
});

test("P0-3: prepareNeon & send gate ignore sidebar history pollution and bodyText Neon fallback", () => {
  // Case 1: Heavy account sidebar has a chat titled "Pro Plan Debug" BEFORE input-area,
  // while actual bard-mode-switcher is "GeminiNeon". Must detect isNeon=true!
  const env1 = createHardeningEnv({ pathname: "/u/1/app" });
  const { el, body, adapter } = env1;
  body.appendChild(
    el("bard-sidenav", {}, "", [
      el("nav", {}, "", [
        el("button", {}, "Pro Plan Debug"),
        el("button", {}, "Fast API notes"),
      ]),
    ])
  );
  body.appendChild(
    el("input-area-v2", {}, "", [
      el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
      el("bard-mode-switcher", {}, "", [el("button", {}, "GeminiNeon")]),
    ])
  );

  const prep1 = adapter.prepareNeon();
  assert.equal(prep1.isNeon, true);
  assert.equal(prep1.mode, "GeminiNeon");
  assert.equal(prep1.isTaskMode, true);

  const gate1 = adapter.sendGate();
  assert.equal(gate1.ok, true);
  assert.equal(gate1.modeText, "GeminiNeon");

  // Case 2: Non-Neon account whose sidebar mentions "Neon" in first 1500 chars of bodyText,
  // while actual mode switcher is "Pro". Must detect isNeon=false and refuse send!
  const env2 = createHardeningEnv({ pathname: "/u/2/app" });
  env2.body.appendChild(
    env2.el("header", {}, "", [env2.el("button", {}, "Gemini Neon Banner")])
  );
  env2.body.appendChild(
    env2.el("aside", {}, "", [env2.el("button", {}, "Neon test conversation")])
  );
  env2.body.appendChild(
    env2.el("input-area-v2", {}, "", [
      env2.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
      env2.el("div", { "data-test-id": "bard-mode-switcher" }, "", [
        env2.el("button", {}, "Pro"),
      ]),
    ])
  );

  const prep2 = env2.adapter.prepareNeon();
  assert.equal(prep2.isNeon, false);
  assert.equal(prep2.mode, "Pro");

  const gate2 = env2.adapter.sendGate();
  assert.equal(gate2.ok, false);
  assert.equal(gate2.code, "NOT_NEON_TASK_MODE");
});

test("fallback reply excludes the action toolbar without stripping literal icon names in content", () => {
  const { body, el, adapter, contracts } = createHardeningEnv();
  const toolbar = "thumb_up\nthumb_down\ncontent_copy\nmore_horiz";
  const raw = `WLA-P24-8302B4\n\n${toolbar}`;
  body.appendChild(el("user-query", {}, "echo"));
  body.appendChild(el("model-response", {}, raw));
  assert.equal(adapter.pollWorker(true).allText, "WLA-P24-8302B4");
  assert.equal(adapter.inspectWorkerTab().lastModelTail, "WLA-P24-8302B4");
  assert.equal(contracts.cleanAllResponseText("example\nthumb_up"), "example\nthumb_up");
  assert.equal(contracts.cleanAllResponseText(`${raw}\nend`), `${raw}\nend`);
});

test("P0-4 (Ext): inspectWorkerTabDOM aggregates all <message-content> blocks and cleans fallback innerText", () => {
  const env = createHardeningEnv({ pathname: "/u/1/app/conv12345678" });
  const { el, body, adapter } = env;
  body.appendChild(el("user-query", {}, "first prompt"));
  body.appendChild(
    el("model-response", {}, "", [
      el("message-content", {}, "Part A summary"),
      el("message-content", {}, "Part B final details"),
    ])
  );
  body.appendChild(el("user-query", {}, "second prompt"));
  body.appendChild(
    el("model-response", {}, "Gemini \u8bf4\nFallback answer without message-content\n\u5df2\u5b8c\u6210")
  );

  const snap = adapter.inspectWorkerTab();
  assert.equal(snap.modelCount, 2);
  assert.equal(snap.lastModelTail, "Fallback answer without message-content");
  assert.ok(
    snap.modelChars >=
      "Part A summary Part B final details".length +
        "Fallback answer without message-content".length
  );
});

test("P0-4 (Ext): switchSlotAuthUserIfNeeded does NOT block withStateLock during waitTabComplete", async () => {
  let resolveTabComplete;
  let tabCompleteCalled = false;

  const bg = createChromeBgEnv({
    wsConnects: false,
    sessionData: {
      workerWindowIds: [10],
      slots: {
        slotA: { tabId: 101, windowId: 10, authUser: 0, createdAt: 1 },
        slotB: { tabId: 202, windowId: 20, authUser: 1, createdAt: 1 },
      },
    },
    mockExecuteScript: async () => [
      {
        result: {
          url: "https://gemini.google.com/u/1/app",
          path: "/u/1/app",
          actualAuthUser: 1,
          chatId: "",
          captcha: false,
          signedOut: false,
          errorPage: false,
        },
      },
    ],
  });

  bg.chromeMock.tabs.get = async (id) => {
    if (id === 101 && tabCompleteCalled) {
      return { id: 101, windowId: 10, status: "complete", url: "https://gemini.google.com/u/2/app" };
    }
    return {
      id,
      windowId: id === 101 ? 10 : 20,
      status: "complete",
      url: "https://gemini.google.com/u/1/app",
    };
  };
  bg.chromeMock.tabs.update = async () => ({ id: 101, windowId: 10, status: "loading" });

  bg.bgCtx.waitTabComplete = () => {
    tabCompleteCalled = true;
    return new Promise((resolve) => {
      resolveTabComplete = resolve;
    });
  };

  let slotBDoneBeforeSlotA = false;
  let slotADone = false;

  const pA = bg.bgCtx.dispatchRPC("worker.open", { slot: "slotA", authUser: 2 }).then((res) => {
    slotADone = true;
    return res;
  });

  await new Promise((r) => setTimeout(r, 20));
  assert.equal(tabCompleteCalled, true, "slotA should be waiting in waitTabComplete");

  const resB = await bg.bgCtx.dispatchRPC("worker.inspect", { slot: "slotB" });
  assert.equal(resB.exists, true);
  assert.equal(resB.alive, true);
  slotBDoneBeforeSlotA = !slotADone;
  assert.equal(
    slotBDoneBeforeSlotA,
    true,
    "slotB worker.inspect must NOT be blocked by slotA waitTabComplete"
  );

  resolveTabComplete({ id: 101, windowId: 10, status: "complete" });
  const resA = await pA;
  assert.equal(resA.switchedAccount, true);
  assert.equal(resA.authUser, 2);
});

test("P0-5: worker.uploadFile handles image thumbnail previews, paste fallback, and message alert filtering", async () => {
  const env = createHardeningEnv();
  const { el, body, adapter } = env;

  const eventsReceived = [];
  const box = el("div", { role: "textbox" });
  const inputArea = el("input-area-v2", {}, "", [
    el("button", { "aria-label": "\u6253\u5f00\u4e0a\u4f20\u6587\u4ef6\u83dc\u5355" }),
    box,
  ]);
  box.addEventListener("paste", (ev) => {
    eventsReceived.push({ type: "paste", count: ev.clipboardData.files.length });
    inputArea.appendChild(
      el("div", { class: "file-preview-container" }, "", [
        el("img", { src: "blob:https://gemini.google.com/thumb-1", alt: "shot-paste.png" }),
      ])
    );
  });
  body.appendChild(inputArea);
  body.appendChild(
    el("model-response", {}, "", [el("div", { role: "alert" }, "\u4e0a\u6b21\u6267\u884c\u5931\u8d25 failed error")])
  );

  const inj = await adapter.uploadInject(
    "shot-paste.png",
    "image/png",
    Buffer.from([0x89, 0x50, 0x4e, 0x47]).toString("base64")
  );
  assert.equal(inj.ok, true);
  assert.equal(inj.method, "textbox_paste");
  assert.equal(inj.beforePreviewCount, 0);
  assert.equal(inj.beforeImgCount, 0);
  assert.equal(eventsReceived.length, 1);

  const chk = adapter.uploadCheck(
    "shot-paste",
    "shot-paste.png",
    inj.beforePreviewCount,
    inj.beforeImgCount
  );
  assert.equal(chk.ready, true);
  assert.equal(chk.loading, false);
  assert.equal(chk.previewCount, 1);
  assert.equal(chk.imgCount, 1);
  assert.equal(chk.hasNameOrStem, true);
  assert.deepEqual([...chk.alerts], [], "alerts inside model-response must be ignored");
});

test('load diagnostics count failed external scripts only and never retain resource names', () => {
  let capture;
  const win = {requestAnimationFrame:()=>1,cancelAnimationFrame(){},addEventListener(type,cb){if (type==='error') capture=cb;}};
  const ctx=vm.createContext({window:win,document:{scripts:[{},{}]},performance:{now:()=>42.2},Document:{prototype:{}},Window:{prototype:{}},setTimeout,clearTimeout});
  vm.runInContext(pageHookSource,ctx);
  const rt=win[Symbol.for('wla.rt.v1')];
  assert.equal(typeof capture,'function');
  for (const tagName of ['SCRIPT','SCRIPT','IMG','LINK',undefined]) capture({target:{tagName,src:'https://www.gstatic.com/private'},message:'private'});
  capture({target:{tagName:'SCRIPT',src:'https://example.org/private'}});
  capture({target:{tagName:'SCRIPT',async:true,src:'https://gemini.google.com/private'}});
  capture({target:{tagName:'SCRIPT'}});
  assert.equal(rt.stats.failedScripts,2);
  assert.equal(rt.stats.hookMs,42);
  assert.equal(rt.stats.hookScripts,2);
  assert.doesNotMatch(JSON.stringify(rt.stats),/private/);
});

test('suspended page timers cannot stall startup frames, replay them or drain the next frame recursively', () => {
  const native = [], timers = [], calls = [];
  let now = 0, hidden = true;
  const win = {requestAnimationFrame(cb){native.push(cb);return native.length;},cancelAnimationFrame(){}};
  const ctx = vm.createContext({window:win,document:{},Document:{prototype:{get hidden(){return hidden;}}},Window:{prototype:{}},
    setTimeout(fn){timers.push(fn);return timers.length;},clearTimeout(){},performance:{now:()=>now}});
  vm.runInContext(pageHookSource,ctx);
  const rt=win[Symbol.for('wla.rt.v1')];
  win.requestAnimationFrame(t=>{calls.push(t);win.requestAnimationFrame(next=>calls.push(next));});
  const canceled=win.requestAnimationFrame(()=>calls.push('canceled'));
  win.cancelAnimationFrame(canceled);
  now=20;
  assert.equal(rt.flushDueFrames(),0);
  now=300;
  assert.equal(rt.flushDueFrames(),1);
  assert.deepEqual(calls,[300]);
  now=450;hidden=false;
  assert.equal(rt.flushDueFrames(),0);
  hidden=true;
  assert.equal(rt.flushDueFrames(),1);
  for (const cb of native) cb(500);
  for (const fn of timers) fn();
  assert.deepEqual(calls,[300,450]);
  assert.equal(rt.stats.rafFallback,2);
});

test("P0-8: page_hook.js leaves window.fetch untouched and background webRequest tracks activeFetches cleanly", async () => {
  const RT_KEY = Symbol.for("wla.rt.v1");
  const now = Date.now();
  const env = createHardeningEnv({ pathname: "/u/1/app/conv99999999" });
  env.windowObj[RT_KEY].fetchLog = [
    { ts: now - 180000, startedAt: now - 180000, lastActivityAt: now - 150000, done: false, bytes: 10 },
    { ts: now - 5000, startedAt: now - 5000, lastActivityAt: now - 1000, done: false, bytes: 20 },
  ];
  env.body.appendChild(env.el("user-query", {}, "hi"));
  env.body.appendChild(
    env.el("model-response", {}, "", [env.el("message-content", {}, "hello")])
  );

  const poll = env.adapter.pollWorker(true);
  assert.equal(
    poll.activeFetches,
    1,
    "zombie >120s fetch must be excluded while fresh active fetch is counted"
  );

  // 1. Verify page_hook.js never wraps or modifies window.fetch.
  const origFetch = async () => ({ status: 200 });
  const hookWin = {
    location: { search: "" },
    addEventListener: () => {},
    requestAnimationFrame: () => 1,
    cancelAnimationFrame: () => {},
    fetch: origFetch,
  };
  const hookSandbox = {
    window: hookWin,
    location: hookWin.location,
    Document: { prototype: { addEventListener: () => {} } },
    Window: { prototype: { addEventListener: () => {} } },
    document: {},
    performance: { now: () => 1 },
    Symbol,
    Object,
    Set,
    Map,
    Date,
    setTimeout,
    clearTimeout,
  };
  const hookCtx = vm.createContext(hookSandbox);
  vm.runInContext(pageHookSource, hookCtx);
  assert.equal(hookWin.fetch, origFetch, "page_hook.js must not overwrite window.fetch");
  assert.ok(hookWin[RT_KEY] && hookWin[RT_KEY].hookInstalled, "page_hook must initialize Symbol runtime");
  assert.equal(Object.keys(hookWin).some((k) => k.startsWith("__ac")), false, "no __ac globals exposed");

  // 2. Verify background.js passive chrome.webRequest listener tracks active RPC requests and merges into worker.poll.
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app/conv99999999" });
  domEnv.body.appendChild(domEnv.el("user-query", {}, "hi"));
  domEnv.body.appendChild(
    domEnv.el("model-response", {}, "", [domEnv.el("message-content", {}, "hello")])
  );
  const bg = createChromeBgEnv({ domEnv, tabUrl: domEnv.windowObj.location.href });
  await new Promise((r) => setTimeout(r, 15));

  bg.emitWebRequestStart({
    tabId: 101,
    requestId: "req-1",
    url: "https://gemini.google.com/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate",
  });
  const pollActive = await bg.bgCtx.dispatchRPC("worker.poll", { slot: "slot1", includeText: true });
  assert.equal(pollActive.activeFetches, 1, "active webRequest must be reflected in worker.poll");
  assert.ok(pollActive.fetchLogCount >= 1, "fetchLogCount must increment on RPC request");

  bg.emitWebRequestCompleted({
    tabId: 101,
    requestId: "req-1",
    url: "https://gemini.google.com/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate",
  });
  const pollDone = await bg.bgCtx.dispatchRPC("worker.poll", { slot: "slot1", includeText: true });
  assert.equal(pollDone.activeFetches, 0, "completed webRequest must decrement activeFetches to 0");
});

test("P0-8: sendPrompt preserves whitespace and waits for acknowledgement after one click", async () => {
  const env = createHardeningEnv({ pathname: "/u/1/app/conv88888888" });
  const { el, body, adapter } = env;
  const box = el("div", { role: "textbox" });
  let sendClicks = 0;
  const sendBtn = el("button", { "aria-label": "\u53d1\u9001" });
  sendBtn.addEventListener("click", () => {
    sendClicks++;
  });
  body.appendChild(el("input-area-v2", {}, "", [box, sendBtn]));

  const rawPrompt = "Line 1   with   extra\r\n\r\nLine 2   tail";
  const res = await adapter.sendPrompt(rawPrompt, "Line 1   with   extra", "Line 2   tail", 0);
  assert.equal(res.ok, false);
  assert.equal(res.reason, "SUBMIT_UNKNOWN");
  assert.equal(res.code, "SUBMIT_UNKNOWN");
  assert.equal(sendClicks, 1);

  let clicks2 = 0;
  const env2 = createHardeningEnv({ pathname: "/u/1/app/conv88888888" });
  const box2 = env2.el("div", { role: "textbox" });
  const sendBtn2 = env2.el("button", { "aria-label": "Send message" });
  sendBtn2.addEventListener("click", () => {
    clicks2++;
    queueMicrotask(() => {
      box2.innerText = "";
      env2.body.appendChild(env2.el("user-query", {}, rawPrompt));
    });
  });
  env2.body.appendChild(env2.el("input-area-v2", {}, "", [box2, sendBtn2]));
  const res2 = await env2.adapter.sendPrompt(rawPrompt, "Line 1   with   extra", "Line 2   tail", 0);
  assert.equal(res2.ok, true);
  assert.equal(clicks2, 1);
  assert.equal(res2.uqCount, 1);
});

test("P0-8: dom_adapter.pollWorker uses compareDocumentPosition to avoid virtualization deadlock and stale reads", () => {
  const envA = createHardeningEnv({ pathname: "/u/1/app/conv77777777" });
  envA.body.appendChild(envA.el("user-query", {}, "turn 1"));
  envA.body.appendChild(envA.el("user-query", {}, "turn 2"));
  envA.body.appendChild(
    envA.el("model-response", {}, "", [envA.el("message-content", {}, "turn 2 answer")])
  );
  const pollA = envA.adapter.pollWorker(true);
  assert.equal(pollA.respReady, true);
  assert.equal(pollA.state, "done");
  assert.equal(pollA.msgText, "turn 2 answer");

  const envB = createHardeningEnv({ pathname: "/u/1/app/conv77777777" });
  envB.body.appendChild(
    envB.el("model-response", {}, "", [envB.el("message-content", {}, "stale turn 1 answer")])
  );
  envB.body.appendChild(envB.el("user-query", {}, "new turn 2 prompt"));
  const pollB = envB.adapter.pollWorker(true);
  assert.equal(pollB.respReady, false);
  assert.equal(pollB.state, "running");
  assert.equal(pollB.msgText, "");
});

test("M-02: dom_adapter.pollWorker reuses Symbol runtime getActiveFetchCount when available", () => {
  const RT_KEY = Symbol.for("wla.rt.v1");
  const env = createHardeningEnv({ pathname: "/u/0/app/conv55555555" });
  let helperCalled = 0;
  env.windowObj[RT_KEY].getActiveFetchCount = () => {
    helperCalled++;
    return 3;
  };
  env.windowObj[RT_KEY].fetchLog = [];
  env.body.appendChild(env.el("user-query", {}, "hi"));
  env.body.appendChild(
    env.el("model-response", {}, "", [env.el("message-content", {}, "answer")])
  );

  const poll = env.adapter.pollWorker(true);
  assert.equal(helperCalled, 1, "pollWorker must delegate to Symbol runtime getActiveFetchCount");
  assert.equal(poll.activeFetches, 3);
});

test("M-06: dom_adapter.retractWorker attempts delete/edit and returns structured reason + fallbackRequired", async () => {
  // Case 1: No user query
  const envEmpty = createHardeningEnv({ pathname: "/u/0/app" });
  const resEmpty = await envEmpty.adapter.retractWorker();
  assert.equal(resEmpty.retracted, false);
  assert.equal(resEmpty.reason, "NO_USER_QUERY");
  assert.equal(resEmpty.fallbackRequired, true);

  // Case 2: Edit-only Gemini UI -> clicks edit, detects inline editor, returns structured fallbackRequired
  const envEdit = createHardeningEnv({ pathname: "/u/0/app/conv11111111" });
  const uqEdit = envEdit.el("user-query", {}, "prompt to edit");
  let editClicked = false;
  const editBtn = envEdit.el("button", { "aria-label": "\u7f16\u8f91" }, "\u7f16\u8f91");
  editBtn.addEventListener("click", () => {
    editClicked = true;
    uqEdit.appendChild(envEdit.el("textarea", {}, "prompt to edit"));
  });
  uqEdit.appendChild(editBtn);
  envEdit.body.appendChild(uqEdit);

  const resEdit = await envEdit.adapter.retractWorker();
  assert.equal(editClicked, true);
  assert.equal(resEdit.retracted, false);
  assert.equal(resEdit.canEdit, true);
  assert.equal(resEdit.editOpened, true);
  assert.equal(resEdit.reason, "NATIVE_DELETE_UNSUPPORTED_EDIT_ONLY");
  assert.equal(resEdit.fallbackRequired, true);

  // Case 3: Delete button removes the user-query -> retracted: true, fallbackRequired: false
  const envDel = createHardeningEnv({ pathname: "/u/0/app/conv22222222" });
  const uqDel = envDel.el("user-query", {}, "prompt to delete");
  const delBtn = envDel.el("button", { "aria-label": "\u5220\u9664" }, "\u5220\u9664");
  delBtn.addEventListener("click", () => {
    const idx = envDel.body.children.indexOf(uqDel);
    if (idx >= 0) envDel.body.children.splice(idx, 1);
  });
  uqDel.appendChild(delBtn);
  envDel.body.appendChild(uqDel);

  const resDel = await envDel.adapter.retractWorker();
  assert.equal(resDel.retracted, true);
  assert.equal(resDel.method, "delete_button");
  assert.equal(resDel.fallbackRequired, false);
  assert.equal(resDel.uqCount, 0);

  // Case 4: No edit/delete control -> structured NO_RETRACT_CONTROL + fallbackRequired: true
  const envNone = createHardeningEnv({ pathname: "/u/0/app/conv33333333" });
  envNone.body.appendChild(envNone.el("user-query", {}, "plain prompt"));
  const resNone = await envNone.adapter.retractWorker();
  assert.equal(resNone.retracted, false);
  assert.equal(resNone.canEdit, false);
  assert.equal(resNone.reason, "NO_RETRACT_CONTROL");
  assert.equal(resNone.fallbackRequired, true);
});

test("English UI end-to-end: signed-out detection, Tasks/Neon gate, uploadCheck loading, pollWorker Completed/Gemini said, and retractWorker", async () => {
  // 1. Signed-out detection on English page ("Sign in" without textbox)
  const envOut = createHardeningEnv({ pathname: "/u/0/app" });
  envOut.body.appendChild(envOut.el("a", { href: "https://accounts.google.com" }, "Sign in"));
  const inspOut = envOut.adapter.inspectWorkerTab();
  assert.equal(inspOut.signedOut, true, "English Sign in page without textbox must be detected as signedOut");
  const prepOut = envOut.adapter.prepareNeon();
  assert.equal(prepOut.signedOut, true, "prepareNeon must detect English Sign in page as signedOut");

  // 2. Tasks mode toggle & Neon gate on English UI
  const envEn = createHardeningEnv({ pathname: "/u/0/app" });
  let tasksClicked = false;
  const tasksTab = envEn.el("button", { role: "tab", "aria-selected": "false" }, "Tasks");
  const box = envEn.el("div", { role: "textbox", "aria-label": "Ask Gemini" });
  tasksTab.addEventListener("click", () => {
    tasksClicked = true;
    tasksTab.setAttribute("aria-selected", "true");
    box.setAttribute("aria-label", "Describe your task");
  });
  const sendBtn = envEn.el("button", { "aria-label": "Send message" });
  const modeBtn = envEn.el("button", {}, "GeminiNeon");
  const modeSwitcher = envEn.el("bard-mode-switcher", {}, "", [modeBtn]);
  envEn.body.appendChild(envEn.el("input-area-v2", {}, "", [tasksTab, box, sendBtn, modeSwitcher]));

  const prep1 = envEn.adapter.prepareNeon();
  assert.equal(tasksClicked, true, "prepareNeon should click English Tasks button");
  assert.equal(prep1.isTaskMode, true);
  assert.equal(prep1.isNeon, true);

  const gate = envEn.adapter.sendGate();
  assert.equal(gate.ok, true, "English Tasks + Neon UI must pass sendGate");

  // 3. uploadCheck recognizes English "Loading attachment" state
  const envUp = createHardeningEnv({ pathname: "/u/0/app/conv99999999" });
  envUp.body.appendChild(envUp.el("input-area-v2", {}, "", [envUp.el("div", { role: "status" }, "Loading attachment...")]));
  const upLoading = envUp.adapter.uploadCheck("diagram", "diagram.png", 0, 0);
  assert.equal(upLoading.loading, true, "uploadCheck must detect English Loading attachment text");
  assert.equal(upLoading.ready, false);

  // 4. pollWorker handles English "Gemini said" & "Completed" fallback lines
  const envPoll = createHardeningEnv({ pathname: "/u/0/app/conv99999999" });
  envPoll.body.appendChild(envPoll.el("user-query", {}, "Summarize the diff"));
  envPoll.body.appendChild(
    envPoll.el("model-response", {}, "Gemini said\nAll checks passed.\nCompleted")
  );
  const pollRes = envPoll.adapter.pollWorker(true);
  assert.equal(pollRes.hasDoneWord, true, "pollWorker must detect English Completed line");
  assert.equal(pollRes.state, "needs_flush");
  assert.equal(pollRes.allText, "All checks passed.");
  assert.equal(pollRes.latestStep, "completed");

  // 5. retractWorker matches English Delete button
  const envRetract = createHardeningEnv({ pathname: "/u/0/app/conv99999999" });
  const uq = envRetract.el("user-query", {}, "prompt to remove");
  const delBtn = envRetract.el("button", { "aria-label": "Delete message" }, "Delete");
  delBtn.addEventListener("click", () => {
    const idx = envRetract.body.children.indexOf(uq);
    if (idx >= 0) envRetract.body.children.splice(idx, 1);
  });
  uq.appendChild(delBtn);
  envRetract.body.appendChild(uq);
  const retractRes = await envRetract.adapter.retractWorker();
  assert.equal(retractRes.retracted, true);
  assert.equal(retractRes.method, "delete_button");
});

test("accounts.scan skips off-origin restrictions redirect (even with continue=gemini.google.com) and continues to /u/1", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  const bg = createChromeBgEnv({ domEnv });
  await new Promise((r) => setTimeout(r, 15));

  let nextTabId = 200;
  const tabMap = new Map();
  let executeScriptCallsOnRestricted = 0;

  bg.chromeMock.tabs.query = async () => [];
  bg.bgCtx.createBackgroundWindow = async url => {
    const id = nextTabId++;
    tabMap.set(id, { id, windowId: 77, status: "complete", url });
    return { id: 77, tabs: [tabMap.get(id)] };
  };
  bg.chromeMock.windows.remove = async () => {};
  bg.chromeMock.tabs.create = async ({ url, windowId }) => {
    const id = nextTabId++;
    let effectiveUrl = url;
    if (/\/u\/0\//.test(url) || /^https:\/\/gemini\.google\.com\/app(?:$|\?)/i.test(url)) {
      effectiveUrl =
        "https://myaccount.google.com/restrictions/280?continue=https://gemini.google.com/app";
    } else if (/\/u\/2\//.test(url) || /\/u\/3\//.test(url)) {
      effectiveUrl = "https://accounts.google.com/ServiceLogin?continue=https://gemini.google.com/u/2/app";
    }
    const tab = { id, windowId, status: "complete", url: effectiveUrl };
    tabMap.set(id, tab);
    return tab;
  };
  bg.chromeMock.tabs.get = async (id) => tabMap.get(id) || { id, status: "complete", url: "about:blank" };
  bg.chromeMock.tabs.remove = async (id) => {
    tabMap.delete(id);
  };
  bg.chromeMock.scripting.executeScript = async ({ target }) => {
    const t = tabMap.get(target.tabId);
    if (t && /myaccount\.google\.com/i.test(t.url)) {
      executeScriptCallsOnRestricted++;
      throw new Error(`Cannot access contents of url "${t.url}". Extension manifest must request permission.`);
    }
    return [
      {
        result: {
          hydrated: true,
          captcha: false,
          signedIn: true,
          signedOut: false,
          actualAuthUser: 1,
          email: "pro.user@example.com",
          displayName: "Pro User",
          mode: "GeminiNeon",
          isNeon: true,
          planSignals: { badges: ["Pro"] },
          quotaExhausted: false,
          quotaBanner: "",
          url: "https://gemini.google.com/u/1/app",
        },
      },
    ];
  };

  const scanRes = await bg.bgCtx.dispatchRPC("accounts.scan", { maxSlot: 3 });
  assert.equal(
    executeScriptCallsOnRestricted,
    0,
    "must NEVER attempt executeScript on myaccount.google.com/restrictions URLs"
  );
  const slot0 = scanRes.accounts.find((a) => a.authUser === 0);
  const slot1 = scanRes.accounts.find((a) => a.authUser === 1);
  assert.ok(slot0 && slot0.signedIn === false, "slot 0 restricted redirect should be recorded as signedIn=false");
  assert.match(slot0.error || "", /restricted redirect/i);
  assert.ok(slot1 && slot1.signedIn === true && slot1.isNeon === true, "scan must continue and discover slot 1");
});

test("Multi-profile identity: adopts ?wla_profile from direct & SignIn continue URLs and sends profileId in hello & WS URL", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/0/app" });
  const bg = createChromeBgEnv({ domEnv });
  await new Promise((r) => setTimeout(r, 20));

  // Default profile starts without ?profileId= query param for backward compatibility.
  assert.equal(bg.wsUrls[0], "ws://127.0.0.1:17325/ws");
  const initialHello = bg.sentFrames.find((f) => f.type === "hello");
  assert.ok(initialHello && !initialHello.profileId, "default profile omits profileId in initial hello");

  // Simulate Chrome redirected to accounts.google.com SignIn with continue=https://gemini.google.com/u/0/app?wla_profile=pro-1
  bg.emitTabUpdated(
    55,
    {
      url: "https://accounts.google.com/v3/signin/identifier?continue=https%3A%2F%2Fgemini.google.com%2Fu%2F0%2Fapp%3Fwla_profile%3Dpro-1",
    },
    { id: 55 }
  );
  await new Promise((r) => setTimeout(r, 25));

  assert.equal(bg.localStore.profileId, "pro-1", "must persist adopted profileId in chrome.storage.local");
  const rekeyHello = bg.sentFrames.filter((f) => f.type === "hello").at(-1);
  assert.equal(rekeyHello.profileId, "pro-1", "must immediately send updated hello with profileId");

  // Popup set_profile_id updates profileId and reconnects with ?profileId=pro-2 in WS URL.
  const setRes = await bg.sendMessage({ type: "set_profile_id", profileId: "pro-2" });
  assert.equal(setRes.ok, true);
  assert.equal(setRes.profileId, "pro-2");
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(
    bg.wsUrls[bg.wsUrls.length - 1],
    "ws://127.0.0.1:17325/ws?profileId=pro-2",
    "reconnected WS URL must carry ?profileId=pro-2"
  );
  const st = await bg.sendMessage({ type: "get_status" });
  assert.equal(st.profileId, "pro-2");
});

test("passive discovery recognizes canonical Gemini URLs without guessing unrelated slots", () => {
  const { bgCtx } = createChromeBgEnv({ wsConnects: false });
  const parse = bgCtx.parseDiscoverableGeminiTab;
  assert.equal(parse("https://gemini.google.com/app")?.authUser, 0);
  assert.equal(parse("https://gemini.google.com/app/abc123?hl=zh-CN")?.authUser, 0);
  assert.equal(parse("https://gemini.google.com/u/2/app/abc123")?.authUser, 2);
  assert.equal(parse("https://gemini.google.com/u/21/app"), null);
  assert.equal(parse("https://gemini.google.com/app?authuser=another%40example.com"), null);
  assert.equal(parse("https://gemini.google.com/settings"), null);
  assert.equal(parse("https://example.org/app"), null);
});

test("discovery, opening and probing use the same numeric authuser and skip ambiguous tabs", async () => {
  const { bgCtx: bg, chromeMock: chrome } = createChromeBgEnv({ wsConnects: false });
  const paths = ["/settings", "/app?authuser=x", "/u/0/app?authuser=1", "/app?authuser=0&authuser=1",
    "/app/thread?hl=en&authuser=1", "/app?authuser=0", "/u/2/app"];
  const tabs = paths.map((path, i) => ({ id: i+1, windowId: 12, status: "complete", url: `https://gemini.google.com${path}` }));
  chrome.tabs.query = async () => tabs;
  chrome.tabs.get = async id => tabs[id-1];
  bg.probeGeminiTabDOM = async id => ({ signedIn: true, plan: "pro", layout: "textbox", email: `test${id}@example.com`, isNeon: true, url: tabs[id-1].url });
  for (const [user, id] of [[0,6],[1,5],[2,7]]) {
    assert.equal(bg.parseDiscoverableGeminiTab(tabs[id-1].url).authUser, user);
    const opened = await bg.dispatchRPC("accounts.open", {authUser:user, focused:false});
    assert.equal(opened.tabId, id);
    const result = await bg.dispatchRPC("accounts.probe", {authUser:user});
    assert.equal(result.actualAuthUser, user);
    assert.equal(result.email, `test${id}@example.com`);
  }
});

test("account scans report the failing slot before stopping and distinguish sign-out from an incomplete page", async () => {
  const { bgCtx: bg } = createChromeBgEnv({ wsConnects: false });
  bg.findReusableGeminiTab = async () => ({id:1});
  const ok = { signedIn: true, actualAuthUser: 0, email: "one@example.com", layout: "textbox", isNeon: true };
  for (const [next, reason, error] of [
    [{...ok, email: "ONE@example.com", actualAuthUser: 1}, "duplicate_email", "ACCOUNT_EMAIL_MISMATCH"],
    [{...ok, email: ""}, "redirected_to_existing_slot", "AUTH_USER_MISMATCH"],
    [ok, "duplicate_email", "AUTH_USER_MISMATCH"],
    [{signedIn:false, signedOut:true}, "completed", "GEMINI_LOGIN_REQUIRED"],
    [{signedIn:false, error:"PROBE_NAVIGATION_TIMEOUT"}, "completed", undefined],
    [{signedIn:false, signedOut:false}, "completed", undefined],
  ]) {
    bg.probeAuthUserSlot = async u => ({ authUser:u, ...(u === 0 ? ok : next) });
    const result = await bg.dispatchRPC("accounts.scan", {maxSlot:1});
    assert.equal(result.stoppedReason, reason);
    assert.equal(result.scannedCount, 2);
    assert.equal(result.accounts[0].email, ok.email);
    assert.equal(result.accounts.length, error ? 2 : 1);
    if (error) {
      assert.equal(result.accounts[1].authUser, 1);
      assert.equal(result.accounts[1].error, error);
      assert.equal(result.accounts[1].signedIn, false);
    }
  }
});

test("an already selected Neon page waits for the composer layout without clicking a user tab", async () => {
  const { bgCtx:bg, chromeMock:chrome } = createChromeBgEnv({wsConnects:false});
  const url = "https://gemini.google.com/app";
  chrome.tabs.query = async () => [{id:55, url}];
  chrome.tabs.get = async () => ({id:55, status:"complete", url});
  bg.sleep = async () => {};
  let reads = 0;
  bg.probeGeminiTabDOM = async () => ({url, signedIn:true, email:"one@example.com", plan:"pro", isNeon:true,
    layout: ++reads === 3 ? "rich-textarea" : ""});
  const result = await bg.dispatchRPC("accounts.probe", {authUser:0});
  assert.equal(reads, 3);
  assert.equal(result.layout, "rich-textarea");
  assert.equal(result.isNeon, true);
});

test("a forward redirect cannot make the real destination look like a duplicate", async () => {
  const {bgCtx:bg} = createChromeBgEnv({wsConnects:false});
  bg.findReusableGeminiTab = async () => ({id:1});
  bg.probeAuthUserSlot = async authUser => ({authUser, actualAuthUser:1, email:"one@example.com", signedIn:true});
  const scan = await bg.dispatchRPC("accounts.scan", {maxSlot:1});
  assert.equal(scan.accounts[0].error, "AUTH_USER_MISMATCH");
  assert.equal(scan.accounts[1].signedIn, true);
  assert.equal(scan.accounts[1].error, undefined);
});

test("hello acknowledgement discovers existing signed-in tabs once per slot and replays on reconnect", async () => {
  const bg = createChromeBgEnv();
  const tabs = [
    { id: 101, windowId: 10, url: "https://gemini.google.com/u/1/app" },
    { id: 201, windowId: 20, url: "https://gemini.google.com/app" },
    { id: 202, windowId: 20, url: "https://gemini.google.com/app/thread" },
    { id: 203, windowId: 20, url: "https://gemini.google.com/u/3/app" },
    { id: 204, windowId: 20, url: "https://gemini.google.com/u/4/app", discarded: true },
    { id: 205, windowId: 20, url: "https://gemini.google.com/u/5/app" },
  ];
  bg.chromeMock.tabs.query = async () => tabs;
  bg.chromeMock.tabs.get = async (id) => tabs.find((t) => t.id === id);
  const probes = [];
  bg.bgCtx.probeGeminiTabDOM = async (id) => {
    probes.push(id);
    return { hydrated: true, signedIn: id !== 205, email: `test${id}@example.com`, plan: "pro" };
  };
  const discovered = () => bg.sentFrames.filter((m) => m.event === "account.discovered");
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(discovered().length, 0);
  await bg.wsInstances[0].onmessage({ data: JSON.stringify({ type: "hello_ack", ok: true, assignedProfileId: "auto-first" }) });
  assert.equal(bg.localStore.profileId, "auto-first");
  assert.deepEqual(discovered().map((m) => [m.payload.profileId, m.payload.authUser]), [["auto-first", 0], ["auto-first", 3]]);
  assert.deepEqual(probes, [201, 203, 205]);
  await bg.sendMessage({ type: "reconnect" });
  await new Promise((r) => setTimeout(r, 20));
  await bg.wsInstances.at(-1).onmessage({ data: JSON.stringify({ type: "hello_ack", ok: true, profileId: "auto-first" }) });
  assert.equal(discovered().length, 4);
});

test("accounts.probe clicks Tasks toggle on temp tab to avoid false isNeon=false on default Chat-mode pages", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  const bg = createChromeBgEnv({ domEnv });
  bg.bgCtx.sleep = async () => {};
  await new Promise((r) => setTimeout(r, 15));

  let prepareCalls = 0;
  const closedTabs = [];
  bg.chromeMock.tabs.remove = async id => closedTabs.push(id);
  bg.chromeMock.tabs.query = async () => [];
  bg.bgCtx.createBackgroundWindow = async url => ({
    id: 88,
    tabs: [{ id: 880, windowId: 88, status: "complete", url }],
  });
  bg.chromeMock.windows.remove = async () => {};
  bg.chromeMock.tabs.get = async (id) => ({
    id,
    windowId: 88,
    status: "complete",
    url: "https://gemini.google.com/u/1/app",
  });
  bg.chromeMock.scripting.executeScript = async ({ args }) => {
    const method = Array.isArray(args) ? args[0] : "";
    if (method === "prepareNeon") {
      prepareCalls++;
      return [
        {
          result: {
            isNeon: true,
            isTaskMode: true,
            layout: prepareCalls === 1 ? "" : "input-v2",
            clickedTask: prepareCalls === 1,
            mode: "GeminiNeon",
          },
        },
      ];
    }
    return [
      {
        result: {
          hydrated: true,
          captcha: false,
          signedIn: true,
          signedOut: false,
          actualAuthUser: 1,
          email: "pro.chatmode@example.com",
          displayName: "Pro User",
          mode: "Pro",
          isNeon: false,
          hasTaskToggle: true,
          planSignals: { badges: ["Pro"] },
          quotaExhausted: false,
          quotaBanner: "",
          url: "https://gemini.google.com/u/1/app",
        },
      },
    ];
  };

  const probeRes = await bg.bgCtx.dispatchRPC("accounts.probe", { authUser: 1 });
  assert.equal(prepareCalls, 2);
  assert.equal(probeRes.layout, "input-v2");
  assert.equal(probeRes.isNeon, true, "verified Neon account must report isNeon=true");
  assert.equal(probeRes.mode, "GeminiNeon");
  assert.deepEqual(closedTabs, [880]);
});

test("P0-2: composer.sendBtn avoids false broken alert on empty-composer mic button and waits for async send swap", async () => {
  // 1. Empty composer displaying microphone button instead of send button must NOT alert status=broken.
  const envMic = createHardeningEnv({ pathname: "/u/1/app" });
  const micBtn = envMic.el("button", { "aria-label": "\u9ea6\u514b\u98ce" }, "");
  const emptyBox = envMic.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }, "");
  envMic.body.appendChild(envMic.el("input-area-v2", {}, "", [emptyBox, micBtn]));

  const probeMic = envMic.contracts.evaluateContractProbe(envMic.documentObj, envMic.windowObj);
  assert.equal(probeMic.contracts["composer.sendBtn"].ok, true);
  assert.equal(probeMic.contracts["composer.sendBtn"].matchedBy, "empty-composer-mic");
  assert.equal(probeMic.failedCritical.includes("composer.sendBtn"), false);

  // 2. Non-empty composer with NO send button must fail fast with SEND_BTN_UNAVAILABLE + diagnostics.
  const envBroken = createHardeningEnv({ pathname: "/u/1/app" });
  const boxBroken = envBroken.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }, "");
  envBroken.body.appendChild(envBroken.el("input-area-v2", {}, "", [boxBroken]));
  const resBroken = await envBroken.adapter.sendPrompt("hello world", "hello world", "hello world", 0);
  assert.equal(resBroken.ok, false);
  assert.equal(resBroken.reason, "SEND_BTN_UNAVAILABLE");

  // 3. Composer using mat-icon[fonticon="send"] injected asynchronously on input event must be found and clicked.
  const envAsync = createHardeningEnv({ pathname: "/u/1/app/conv55555555" });
  const boxAsync = envAsync.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }, "");
  const areaAsync = envAsync.el("input-area-v2", {}, "", [
    boxAsync,
    envAsync.el("button", { "aria-label": "Use microphone" }, ""),
  ]);
  envAsync.body.appendChild(areaAsync);

  let asyncSendClicked = false;
  boxAsync.addEventListener("input", () => {
    const submitBtn = envAsync.el("button", { class: "submit-icon-btn" }, "", [
      envAsync.el("mat-icon", { fonticon: "send" }, "send"),
    ]);
    submitBtn.addEventListener("click", () => {
      asyncSendClicked = true;
      boxAsync.innerText = "";
      envAsync.body.appendChild(envAsync.el("user-query", {}, "async prompt test"));
    });
    areaAsync.appendChild(submitBtn);
  });

  const resAsync = await envAsync.adapter.sendPrompt("async prompt test", "async prompt test", "async prompt test", 0);
  assert.equal(resAsync.ok, true);
  assert.equal(asyncSendClicked, true);
});

test("DOM-to-Markdown: preserves headings, fenced code blocks, lists, tables, and KaTeX without vertical glyph corruption", () => {
  const env = createHardeningEnv({ pathname: "/u/1/app/conv77777777" });
  const { el, body, adapter } = env;

  const mathBlock = el("div", { class: "math-block" }, "", [
    el("span", { class: "katex-display" }, "", [
      el("span", { class: "katex" }, "", [
        el("span", { class: "katex-mathml" }, "", [
          el("math", {}, "", [
            el("annotation", { encoding: "application/x-tex" }, "v(t) = v_0 + a t"),
          ]),
        ]),
        el("span", { class: "katex-html", "aria-hidden": "true" }, "", [
          el("span", {}, "v"),
          el("span", {}, "("),
          el("span", {}, "t"),
          el("span", {}, ")"),
        ]),
      ]),
    ]),
  ]);

  const inlineMath = el("span", { class: "math-inline", "data-math": "\\Delta t" }, "", [
    el("span", { class: "katex-html", "aria-hidden": "true" }, "Δt"),
  ]);

  const codeBlock = el("code-block", {}, "", [
    el("div", { class: "code-block-decoration" }, "", [
      el("span", {}, "Python"),
      el("button", { "aria-label": "Copy code" }, "Copy"),
    ]),
    el("pre", {}, "", [
      el("code", { class: "language-python" }, "def ramp(t):\n    return t * 2\n"),
    ]),
  ]);

  const listEl = el("ul", {}, "", [
    el("li", {}, "First item"),
    el("li", {}, "Second item"),
  ]);

  const tableEl = el("table", {}, "", [
    el("tr", {}, "", [el("th", {}, "Metric"), el("th", {}, "Value")]),
    el("tr", {}, "", [el("td", {}, "Latency"), el("td", {}, "12ms")]),
  ]);

  const mc = el("message-content", {}, "", [
    el("h3", {}, "8. Linear Tempo Formula"),
    el("p", {}, "Step size is ", [inlineMath]),
    mathBlock,
    codeBlock,
    listEl,
    tableEl,
  ]);

  body.appendChild(el("user-query", {}, "explain formula"));
  body.appendChild(el("model-response", {}, "", [mc]));

  const poll = adapter.pollWorker(true);
  assert.equal(poll.state, "done");
  assert.match(poll.msgText, /### 8\. Linear Tempo Formula/);
  assert.match(poll.msgText, /\$\$\nv\(t\) = v_0 \+ a t\n\$\$/);
  assert.match(poll.msgText, /\$\\Delta t\$/);
  assert.match(poll.msgText, /```python\ndef ramp\(t\):\n    return t \* 2\n```/);
  assert.match(poll.msgText, /- First item\n- Second item/);
  assert.match(poll.msgText, /\| Metric \| Value \|\n\| --- \| --- \|\n\| Latency \| 12ms \|/);
  assert.equal(poll.msgText.includes("Copy"), false, "Copy button chrome must be stripped");
  assert.equal(/\nv\n\(\nt\n\)/.test(poll.msgText), false, "katex-html vertical glyph garbage must be skipped");
});

test("sendGate: detects locked static bard-mode-switcher and classifies missing switcher as MODE_SWITCHER_MISSING instead of NOT_NEON_MODEL", () => {
  // 1. Existing Task conversation with static/non-button <bard-mode-switcher><span>GeminiNeon</span></bard-mode-switcher>
  const envStatic = createHardeningEnv({ pathname: "/u/1/app/conv99999999" });
  envStatic.body.appendChild(
    envStatic.el("input-area-v2", {}, "", [
      envStatic.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
      envStatic.el("bard-mode-switcher", {}, "", [envStatic.el("span", {}, "GeminiNeon")]),
    ])
  );
  const gateStatic = envStatic.adapter.sendGate();
  assert.equal(gateStatic.ok, true);
  assert.equal(gateStatic.modeText, "GeminiNeon");

  // 2. Transient unrendered switcher inside existing conv: still refuses send (hard Neon gate!),
  //    but returns MODE_SWITCHER_MISSING instead of falsely condemning account with NOT_NEON_MODEL.
  const envMissing = createHardeningEnv({ pathname: "/u/1/app/conv99999999" });
  envMissing.body.appendChild(
    envMissing.el("input-area-v2", {}, "", [
      envMissing.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
    ])
  );
  const gateMissing = envMissing.adapter.sendGate();
  assert.equal(gateMissing.ok, false);
  assert.equal(gateMissing.code, "MODE_SWITCHER_MISSING");
});

test("dedicated minimized worker windows avoid Windows occlusion + worker.closeIdle protects active slots and reclaims cold tabs", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  const bg = createChromeBgEnv({
    domEnv,
    sessionData: { workerWindowIds: [], slots: {} },
  });
  await new Promise((r) => setTimeout(r, 15));
  let nextWinId = 300;
  let nextTabId = 400;
  const openWindows = new Map();
  const openTabs = new Map();
  let windowsCreated = 0;
  const removedTabs = [];
  const removedWindows = [];

  bg.bgCtx.createBackgroundWindow = async url => {
    windowsCreated++;
    const wid = nextWinId++;
    const tid = nextTabId++;
    const tab = { id: tid, windowId: wid, url, status: "complete" };
    openTabs.set(tid, tab);
    openWindows.set(wid, { id: wid, state: "minimized", tabs: [tab] });
    return openWindows.get(wid);
  };
  bg.chromeMock.windows.get = async (wid) => {
    const w = openWindows.get(wid);
    if (!w) throw new Error("window not found");
    return w;
  };
  bg.chromeMock.windows.remove = async (wid) => {
    removedWindows.push(wid);
    openWindows.delete(wid);
    for (const [tid, t] of openTabs.entries()) {
      if (t.windowId === wid) openTabs.delete(tid);
    }
  };
  bg.chromeMock.tabs.create = async ({ windowId, url }) => {
    const tid = nextTabId++;
    const tab = { id: tid, windowId, url, status: "complete" };
    openTabs.set(tid, tab);
    const w = openWindows.get(windowId);
    if (w) w.tabs.push(tab);
    return tab;
  };
  bg.chromeMock.tabs.get = async (tid) => {
    const t = openTabs.get(tid);
    if (!t) throw new Error("tab not found");
    return t;
  };
  bg.chromeMock.tabs.remove = async (tid) => {
    removedTabs.push(tid);
    openTabs.delete(tid);
  };

  // Open two distinct slots: each must get its own dedicated minimized window (never active:false in an already-minimized window).
  const s1 = await bg.bgCtx.dispatchRPC("worker.open", { slot: "default:a", authUser: 1 });
  const s2 = await bg.bgCtx.dispatchRPC("worker.open", { slot: "default:b", authUser: 1 });
  assert.equal(windowsCreated, 2, "each concurrent slot must get its own dedicated minimized worker window");
  assert.notEqual(s1.windowId, s2.windowId);
  assert.notEqual(s1.tabId, s2.tabId);

  // Backdate both slots so they look idle, but exclude default:b (simulating an active worker).
  const rawState = await bg.chromeMock.storage.session.get(["workerWindowIds", "slots"]);
  rawState.slots["default:a"].lastUsedAt = Date.now() - 30 * 60 * 1000;
  rawState.slots["default:b"].lastUsedAt = Date.now() - 30 * 60 * 1000;
  await bg.chromeMock.storage.session.set({
    workerWindowIds: rawState.workerWindowIds,
    slots: rawState.slots,
  });

  const idleRes = await bg.bgCtx.dispatchRPC("worker.closeIdle", {
    idleMs: 15 * 60 * 1000,
    excludeSlots: ["default:b"],
  });
  assert.deepEqual([...idleRes.closedSlots], ["default:a"]);
  assert.deepEqual([...idleRes.remainingSlots], ["default:b"]);
  assert.equal(removedWindows.includes(s1.windowId), true, "cold slot dedicated window must be removed");
  assert.equal(removedWindows.includes(s2.windowId), false, "active slot window must stay open");

  // Once default:b is no longer excluded, worker.closeIdle closes it AND closes its window.
  const idleRes2 = await bg.bgCtx.dispatchRPC("worker.closeIdle", {
    idleMs: 15 * 60 * 1000,
    excludeSlots: [],
  });
  assert.deepEqual([...idleRes2.closedSlots], ["default:b"]);
  assert.deepEqual([...idleRes2.remainingSlots], []);
  assert.equal(removedWindows.includes(s2.windowId), true, "second slot window must close when idle");

  // Window shape alone does not prove ownership.
  const orphanClosed = [];
  bg.chromeMock.windows.getAll = async () => [
    { id: 700, state: "maximized", focused: false, tabs: [{ id: 701, url: "https://gemini.google.com/u/1/app" }] },
    { id: 710, state: "normal", focused: false, tabs: [{ id: 711, url: "https://gemini.google.com/u/1/app" }] },
    { id: 720, state: "minimized", focused: false, tabs: [{ id: 721, url: "https://github.com/" }] },
    { id: 730, state: "minimized", focused: false, tabs: [{ id: 731, url: "https://gemini.google.com/u/1/app/old" }] },
  ];
  bg.chromeMock.windows.remove = async (wid) => {
    orphanClosed.push(wid);
  };
  const closeAllRes = await bg.bgCtx.dispatchRPC("worker.close", { all: true });
  assert.deepEqual([...closeAllRes.orphanWindowIds], []);
  assert.deepEqual(orphanClosed, []);
});

test("worker.send reloads same Gemini tab once on persistent MODE_SWITCHER_MISSING and succeeds once Neon hydrates", async () => {
  let reloaded = 0;
  let sendGateCalls = 0;
  let sentPrompt = "";
  const bg = createChromeBgEnv({
    wsConnects: false,
    sessionData: {
      workerWindowIds: [10],
      slots: {
        "default:long": { tabId: 101, windowId: 10, authUser: 1, createdAt: 1, lastUsedAt: 1 },
      },
    },
    tabUrl: "https://gemini.google.com/u/1/app/conv27turns",
    mockExecuteScript: async ({ args }) => {
      const fn = args && args[0];
      if (fn === "sendGate") {
        sendGateCalls++;
        if (reloaded === 0) {
          return [{ result: { ok: false, code: "MODE_SWITCHER_MISSING", error: "mode switcher not rendered yet" } }];
        }
        return [{ result: { ok: true, modeText: "GeminiNeon" } }];
      }
      if (fn === "sendPrompt") {
        sentPrompt = args && args[1] && args[1][0];
        return [{ result: { ok: true, acknowledged: true, sent: true, convId: "conv27turns", baseRespCount: 27, baseUQCount: 27 } }];
      }
      return [{ result: { ok: true } }];
    },
  });
  bg.chromeMock.tabs.reload = async () => {
    reloaded++;
  };
  const res = await bg.bgCtx.dispatchRPC("worker.send", {
    slot: "default:long",
    prompt: "write final report",
  });
  assert.equal(reloaded, 1, "worker.send must reload the same tab once on persistent MODE_SWITCHER_MISSING");
  assert.ok(sendGateCalls >= 7, "must retry before and after reload");
  assert.equal(sentPrompt, "write final report");
  assert.equal(res.convId, "conv27turns");
});

test("notification silencer: page_hook neutralizes worker Notification and background blocks gemini.google.com contentSettings", async () => {
  // 1. page_hook.js silences window.Notification without exposing new enumerable window properties.
  let nativeNotifFired = false;
  function FakeNotification() {
    nativeNotifFired = true;
  }
  FakeNotification.permission = "granted";
  FakeNotification.requestPermission = async () => "granted";

  const hookDoc = { addEventListener() {} };
  const hookWin = {
    document: hookDoc,
    Document: { prototype: { addEventListener() {}, visibilityState: "hidden", hidden: true } },
    Window: { prototype: { addEventListener() {} } },
    addEventListener() {},
    requestAnimationFrame: (cb) => setTimeout(() => cb(Date.now()), 10),
    cancelAnimationFrame: (id) => clearTimeout(id),
    performance: { now: () => Date.now() },
    setTimeout,
    clearTimeout,
  };
  Object.defineProperty(hookWin, "Notification", {
    value: FakeNotification,
    configurable: true,
    enumerable: false,
    writable: true,
  });
  hookWin.window = hookWin;
  vm.runInNewContext(pageHookSource, hookWin);

  assert.equal(hookWin.Notification.permission, "denied");
  assert.equal(await hookWin.Notification.requestPermission(), "denied");
  const n = new hookWin.Notification("Gemini finished");
  assert.equal(nativeNotifFired, false, "native Notification must not fire in worker tab");
  assert.equal(typeof n.close, "function");

  // 2. background.js applies chrome.contentSettings.notifications block rule for https://gemini.google.com/*
  const appliedRules = [];
  const bg = createChromeBgEnv({ wsConnects: false });
  bg.chromeMock.contentSettings = {
    notifications: {
      set: (details, cb) => {
        appliedRules.push(details);
        if (cb) cb();
      },
      clear: (_details, cb) => {
        if (cb) cb();
      },
    },
  };
  await bg.bgCtx.applyGeminiNotificationPolicy(true);
  assert.equal(appliedRules.length, 1);
  assert.equal(appliedRules[0].primaryPattern, "https://gemini.google.com/*");
  assert.equal(appliedRules[0].setting, "block");
});

test("sendPrompt: does not submit by Enter after an unacknowledged click", async () => {
  const env = createHardeningEnv({ pathname: "/u/0/app", execCommandInsert: true });
  const { el, body, adapter } = env;
  const box = el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" });
  const sendBtn = el("button", { "aria-label": "\u53d1\u9001" });
  let enterSubmitted = false;
  box.addEventListener("keydown", (ev) => {
    if (ev && ev.key === "Enter" && !ev.shiftKey) {
      enterSubmitted = true;
      box.textContent = "";
      box.innerText = "";
      body.appendChild(el("user-query", {}, "hello world prompt"));
    }
  });
  body.appendChild(el("input-area-v2", {}, "", [box, sendBtn]));

  const res = await adapter.sendPrompt("hello world prompt", "hello", "prompt", 0);
  assert.equal(enterSubmitted, false);
  assert.equal(res.ok, false);
  assert.equal(res.reason, "SUBMIT_UNKNOWN");
  assert.equal(res.uqCount, 0);
});

test("minimized worker mode.switcher: getModeLabel/findModeButton fallback to textContent when innerText is empty and prepareNeon classifies MODE_SWITCHER_MISSING", async () => {
  // 1. Minimized Chrome window where layout-dependent innerText is "" while textContent has "Neon" + mat-icon ligature.
  const env = createHardeningEnv({ pathname: "/u/0/app" });
  const { el, body, adapter, contracts } = env;
  const switcherBtn = el("button", { "aria-label": "\u6253\u5f00\u6a21\u5f0f\u9009\u62e9\u5668" }, "", [
    el("span", {}, "Neon"),
    el("mat-icon", { "aria-hidden": "true" }, "keyboard_arrow_down"),
  ]);
  const switcher = el("bard-mode-switcher", {}, "", [switcherBtn]);
  // Simulate Blink minimized/display:none where innerText returns "" while textContent still holds the label + icon ligature
  Object.defineProperty(switcherBtn, "innerText", { get: () => "", configurable: true });
  Object.defineProperty(switcherBtn, "textContent", { get: () => "Neon\nkeyboard_arrow_down", configurable: true });
  Object.defineProperty(switcher, "innerText", { get: () => "", configurable: true });
  Object.defineProperty(switcher, "textContent", { get: () => "Neon\nkeyboard_arrow_down", configurable: true });
  body.appendChild(
    el("input-area-v2", {}, "", [
      el("div", { role: "textbox", "aria-label": "\u4e3a Gemini \u8f93\u5165\u63d0\u793a | \u63cf\u8ff0\u4efb\u52a1" }),
      switcher,
    ])
  );

  const found = contracts.findModeButton(env.documentObj);
  assert.ok(found, "findModeButton must locate bard-mode-switcher even when innerText is empty");
  assert.equal(contracts.getModeLabel(found), "Neon");
  const prep = adapter.prepareNeon();
  assert.equal(prep.mode, "Neon");
  assert.equal(prep.isNeon, true);
  assert.equal(prep.isTaskMode, true);
  assert.equal(prep.errorCode, "");
  const gate = adapter.sendGate();
  assert.equal(gate.ok, true);
  assert.equal(gate.modeText, "Neon");

  // 2. When bard-mode-switcher truly has no label yet, prepareNeon and background worker.prepareNeon return MODE_SWITCHER_MISSING cleanly.
  const envEmpty = createHardeningEnv({ pathname: "/u/0/app" });
  envEmpty.body.appendChild(
    envEmpty.el("input-area-v2", {}, "", [
      envEmpty.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
    ])
  );
  const prepEmpty = envEmpty.adapter.prepareNeon();
  assert.equal(prepEmpty.mode, "");
  assert.equal(prepEmpty.errorCode, "MODE_SWITCHER_MISSING");

  const bg = createChromeBgEnv({
    wsConnects: false,
    tabUrl: "https://gemini.google.com/app",
    sessionData: {
      workerWindowIds: [10],
      slots: {
        slotEmpty: { tabId: 101, windowId: 10, authUser: 0, createdAt: 1 },
      },
    },
    mockExecuteScript: async () => [
      {
        result: {
          captcha: false,
          signedOut: false,
          quotaExhausted: false,
          isTaskMode: true,
          isNeon: false,
          mode: "",
          errorCode: "MODE_SWITCHER_MISSING",
        },
      },
    ],
  });
  const bgRes = await bg.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "slotEmpty", maxAttempts: 1 });
  assert.equal(bgRes.ready, false);
  assert.equal(bgRes.errorCode, "MODE_SWITCHER_MISSING");

  // 3. Google /sorry CAPTCHA redirect must fail fast with GEMINI_CAPTCHA before executeScript (zero reloads/retries).
  let sorryReloads = 0;
  let sorryExecCalls = 0;
  const bgSorry = createChromeBgEnv({
    wsConnects: false,
    sessionData: {
      workerWindowIds: [10],
      slots: {
        slotSorry: { tabId: 101, windowId: 10, authUser: 0, createdAt: 1 },
      },
    },
    mockExecuteScript: async () => {
      sorryExecCalls++;
      throw new Error('Cannot access contents of url "https://www.google.com/sorry/index?continue=..."');
    },
  });
  bgSorry.chromeMock.tabs.get = async () => ({
    id: 101,
    windowId: 10,
    active: true,
    status: "complete",
    url: "https://www.google.com/sorry/index?continue=https://gemini.google.com/u/0/app",
  });
  bgSorry.chromeMock.tabs.reload = async () => {
    sorryReloads++;
  };
  await assert.rejects(
    () => bgSorry.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "slotSorry", maxAttempts: 3 }),
    (err) => err && err.code === "GEMINI_CAPTCHA"
  );
  assert.equal(sorryExecCalls, 0, "must not call executeScript on /sorry URL");
  assert.equal(sorryReloads, 0, "must never reload /sorry CAPTCHA tab");
});

test("inline human verification takes precedence over a busy composer and keeps the tab for manual review", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  const { el, body } = domEnv;
  const cancel = el("button", { "aria-label": "Cancel" });
  let clicks = 0;
  cancel.addEventListener("click", () => clicks++);
  body.appendChild(el("div", { role: "dialog" }, "\u8bf7\u9a8c\u8bc1\u60a8\u662f\u771f\u4eba", [cancel]));
  const bg = createChromeBgEnv({ domEnv, wsConnects: false });
  let focused = false;
  bg.chromeMock.windows.update = async (_, opts) => { focused = opts.focused; };
  await assert.rejects(
    () => bg.bgCtx.dispatchRPC("worker.send", { slot: "slot1", prompt: "hello" }),
    (err) => err.code === "GEMINI_CAPTCHA" && /manual/i.test(err.message)
  );
  assert.equal(clicks, 0);
  assert.equal(focused, false);
  assert.equal((await bg.bgCtx.dispatchRPC("worker.close", { slot: "slot1" })).closed, false);
});

test("verification ignores invisible badges, quoted text and ordinary generation controls", () => {
  const { el, body, adapter } = createHardeningEnv();
  const frame = el("iframe", { src: "https://www.google.com/recaptcha/api2/anchor?k=test" });
  frame.style.display = "none";
  body.appendChild(frame);
  body.appendChild(el("iframe", { src: "https://www.google.com/recaptcha/api2/anchor?size=invisible" }));
  body.appendChild(el("model-response", {}, "", [el("div", { role: "dialog" }, "Verify you're human")]));
  body.appendChild(el("button", { "aria-label": "Stop generating" }));
  assert.equal(adapter.sendGate().code, "WORKER_BUSY");
  frame.style.display = "block";
  assert.equal(adapter.inspectWorkerTab().captcha, true);
  assert.equal(adapter.probeGeminiTab().captcha, true);
  assert.equal(adapter.prepareNeon().captcha, true);
  assert.equal(adapter.sendGate().code, "GEMINI_CAPTCHA");
  assert.equal(adapter.pollWorker(true).state, "captcha");
});

test("verification during submit interrupts retries before any Continue action", async () => {
  const { el, body, adapter } = createHardeningEnv();
  const send = el("button", { "aria-label": "Send" });
  const cont = el("button", {}, "Continue");
  const actions = [];
  cont.addEventListener("click", () => actions.push("continue"));
  send.addEventListener("click", () => {
    actions.push("send");
    body.appendChild(el("div", { role: "alertdialog" }, "Verify you're human", [cont]));
  });
  body.appendChild(el("input-area-v2", {}, "", [el("div", { role: "textbox" }), send]));
  const sent = await adapter.sendPrompt("hello", "hello", "hello", 0);
  assert.equal(sent.reason, "SUBMIT_UNKNOWN");
  assert.equal(sent.captcha, true);
  assert.deepEqual(actions, ["send"]);
});

test("polling a challenge preserves its tab during shared-window idle cleanup", async () => {
  const domEnv = createMockDOM();
  domEnv.body.appendChild(domEnv.el("div", { role: "dialog" }, "I'm not a robot"));
  const bg = createChromeBgEnv({
    domEnv, wsConnects: false,
    sessionData: {
      workerWindowIds: [10],
      slots: { a: { tabId: 101, windowId: 10 }, b: { tabId: 102, windowId: 10 } },
    },
  });
  const removed = [];
  bg.chromeMock.windows.remove = async (id) => removed.push(`window:${id}`);
  bg.chromeMock.tabs.remove = async (id) => removed.push(`tab:${id}`);
  const poll = await bg.bgCtx.dispatchRPC("worker.poll", { slot: "a" });
  assert.equal(poll.state, "captcha");
  await bg.bgCtx.dispatchRPC("worker.closeIdle", { idleMs: 0 });
  assert.deepEqual(removed, ["tab:102"]);
});

test("buildGeminiAppUrl & appendWorkerMarker produce clean Gemini URLs without /u/0/ or pageId/pli params", () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/app" });
  const bg = createChromeBgEnv({ domEnv });

  assert.equal(bg.bgCtx.buildGeminiAppUrl(0), "https://gemini.google.com/app");
  assert.equal(bg.bgCtx.buildGeminiAppUrl(1), "https://gemini.google.com/u/1/app");
  assert.equal(
    bg.bgCtx.buildGeminiAppUrl(0, "https://gemini.google.com/u/0/app?pageId=none&pli=1"),
    "https://gemini.google.com/app"
  );
  assert.equal(
    bg.bgCtx.buildGeminiAppUrl(0, "https://gemini.google.com/u/0/app/chat12345678?pageId=none&pli=1"),
    "https://gemini.google.com/app/chat12345678"
  );
  assert.equal(
    bg.bgCtx.buildGeminiAppUrl(1, "https://gemini.google.com/app/chat12345678?pageId=none&pli=1"),
    "https://gemini.google.com/u/1/app/chat12345678"
  );
  assert.equal(
    bg.bgCtx.appendWorkerMarker("https://gemini.google.com/u/1/app?pageId=none&pli=1"),
    "https://gemini.google.com/u/1/app"
  );
});

test("warm worker pool reuses the tab with a new document and reclaims it on closeIdle", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/app/convOld123456" });
  const oldUq = domEnv.el("user-query", {}, "previous turn");
  domEnv.body.appendChild(oldUq);
  const tb = domEnv.el("div", { role: "textbox" });
  domEnv.body.appendChild(tb);
  let navigations = 0;

  let winCreates = 0;
  let winRemoves = 0;
  const tabMap = new Map();
  let nextWinId = 800;
  let nextTabId = 900;

  const bg = createChromeBgEnv({
    wsConnects: false,
    domEnv,
  });
  bg.bgCtx.createBackgroundWindow = async url => {
    winCreates++;
    const wid = nextWinId++;
    const tid = nextTabId++;
    const tab = { id: tid, windowId: wid, active: true, status: "complete", url };
    tabMap.set(tid, tab);
    return { id: wid, state: "minimized", focused: false, tabs: [tab] };
  };
  bg.chromeMock.windows.get = async (wid) => {
    for (const t of tabMap.values()) {
      if (t.windowId === wid) {
        return { id: wid, state: "minimized", focused: false, tabs: [t] };
      }
    }
    throw new Error("no such window");
  };
  bg.chromeMock.windows.remove = async (wid) => {
    winRemoves++;
    for (const [tid, t] of [...tabMap.entries()]) {
      if (t.windowId === wid) tabMap.delete(tid);
    }
  };
  bg.chromeMock.tabs.get = async (tid) => {
    const t = tabMap.get(tid);
    if (!t) throw new Error("no such tab");
    return { ...t, url: domEnv.windowObj.location.href };
  };
  bg.chromeMock.tabs.update = async (tid, props) => {
    const t = tabMap.get(tid);
    if (t && props.url) {
      navigations++;
      assert.equal(props.url, "https://gemini.google.com/app");
      t.url = domEnv.windowObj.location.href = props.url;
    }
    return t;
  };

  // 1. Open slotA -> creates 1 window.
  const openA = await bg.bgCtx.dispatchRPC("worker.open", { slot: "ephemeral:a", authUser: 0 });
  assert.equal(winCreates, 1);
  assert.equal(openA.reused, false);

  // 2. Close slotA with recycle=true -> parks in warmPool instead of removing the Chrome window.
  const closeA = await bg.bgCtx.dispatchRPC("worker.close", { slot: "ephemeral:a", recycle: true });
  assert.equal(closeA.closed, true);
  assert.equal(closeA.recycled, true);
  assert.equal(winRemoves, 0, "recycled worker window must stay alive in warmPool");

  // Chrome can briefly report complete for the old page even after the URL changed.
  const exec = bg.bgCtx.execAdapter;
  let reads = 0;
  bg.bgCtx.execAdapter = async (id, method, args) => {
    if (method !== 'workerDocument' || args[0]) return exec(id, method, args);
    if (++reads === 1) return exec(id, method, args);
    return { ready:true };
  };
  const openB = await bg.bgCtx.dispatchRPC("worker.open", { slot: "ephemeral:b", authUser: 0 });
  assert.equal(winCreates, 1, "must NOT cold-create a second Chrome window when warmPool has a match");
  assert.equal(openB.fromWarmPool, true);
  assert.equal(openB.newChatMethod, "new_document");
  assert.equal(navigations, 1);
  assert.equal(reads, 3);
  assert.equal(openA.tabId, openB.tabId);
  assert.notEqual(openA.generation, openB.generation);
  assert.equal(bg.sessionStore.slots['ephemeral:b'].resetPending, false);
  assert.equal(openB.windowId, openA.windowId);

  // 4. Recycle slotB back, then verify worker.closeIdle(idleMs=0) closes the parked warm window cleanly.
  const closeB = await bg.bgCtx.dispatchRPC("worker.close", { slot: "ephemeral:b", recycle: true });
  assert.equal(closeB.recycled, true);
  const idleRes = await bg.bgCtx.dispatchRPC("worker.closeIdle", { idleMs: 0 });
  assert.equal(idleRes.closedWindowIds.length, 1);
  assert.equal(winRemoves, 1, "worker.closeIdle must reclaim parked warmPool windows");
});

test("GEMINI_CAPTCHA detaches the tab without changing focus or window state", async () => {
  const windowUpdates = [];
  let windowRemoves = 0;
  const bg = createChromeBgEnv({
    wsConnects: false,
    sessionData: {
      workerWindowIds: [55],
      slots: {
        capSlot: { tabId: 501, windowId: 55, authUser: 0, createdAt: 1 },
      },
    },
  });
  bg.chromeMock.windows.get = async (wid) => ({ id: wid, state: "minimized", focused: false, tabs: [] });
  bg.chromeMock.windows.update = async (wid, opts) => {
    windowUpdates.push({ wid, opts });
    return { id: wid, state: opts.state || "normal", focused: Boolean(opts.focused) };
  };
  bg.chromeMock.windows.remove = async () => {
    windowRemoves++;
  };
  bg.chromeMock.tabs.get = async () => ({
    id: 501,
    windowId: 55,
    active: true,
    status: "complete",
    url: "https://www.google.com/sorry/index?continue=https://gemini.google.com/app",
  });
  bg.chromeMock.tabs.update = async (tid, opts) => windowUpdates.push({ tid, opts });

  await assert.rejects(
    () => bg.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "capSlot", maxAttempts: 2 }),
    (err) => err && err.code === "GEMINI_CAPTCHA" && /manual review/i.test(err.message)
  );
  assert.deepEqual(windowUpdates, []);

  // Automatic cleanup must not close the detached page.
  const closeAfter = await bg.bgCtx.dispatchRPC("worker.close", { slot: "capSlot" });
  assert.equal(closeAfter.closed, false);
  assert.equal(windowRemoves, 0, "must never close the surfaced CAPTCHA verification window");
});

test("concurrent workers share a minimized window even with a legacy normal request", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/app" });
  const tb = domEnv.el("div", { role: "textbox" });
  domEnv.body.appendChild(tb);
  const bg = createChromeBgEnv({
    wsConnects: false,
    domEnv,
    sessionData: { workerWindowIds: [], slots: {} },
  });

  const userWinId = 1000;
  const workerWinId = 2000;
  const createArgs = [];
  const winRemoves = [];
  const tabRemoves = [];
  const tabUpdates = [];
  const tabCreates = [];
  let nextTabId = 2100;
  const tabMap = new Map();
  let workerWinCreated = false;

  bg.chromeMock.windows.getAll = async () => {
    const wins = [{ id: userWinId, type: "normal", state: "maximized", focused: true, incognito: false }];
    if (workerWinCreated) {
      wins.push({ id: workerWinId, type: "normal", state: "minimized", focused: false, incognito: false });
    }
    return wins;
  };
  bg.chromeMock.windows.get = async (wid) => {
    if (wid === workerWinId && workerWinCreated) {
      return { id: wid, type: "normal", state: "minimized", focused: false, tabs: [...tabMap.values()] };
    }
    if (wid === userWinId) {
      return { id: wid, type: "normal", state: "maximized", focused: true, tabs: [{ id: 1001, windowId: userWinId, active: true }] };
    }
    throw new Error("window not found");
  };
  bg.chromeMock.windows.create = async (opts) => {
    createArgs.push(opts);
    workerWinCreated = true;
    const t = tabMap.get(opts.tabId);
    assert.equal(t.url, 'about:blank');
    assert.equal(t.active, false);
    Object.assign(t, { windowId: workerWinId, active: true });
    return { id: workerWinId, state: opts.state || "normal", focused: Boolean(opts.focused), tabs: [t] };
  };
  bg.chromeMock.windows.remove = async (wid) => {
    winRemoves.push(wid);
    if (wid === workerWinId) {
      workerWinCreated = false;
      tabMap.clear();
    }
  };
  bg.chromeMock.tabs.create = async ({ windowId, url, active }) => {
    tabCreates.push({ windowId, url, active });
    const tid = nextTabId++;
    const t = { id: tid, windowId, url, active: Boolean(active), status: "complete" };
    tabMap.set(tid, t);
    return t;
  };
  bg.chromeMock.tabs.get = async (tid) => {
    const t = tabMap.get(tid);
    if (!t) throw new Error("tab not found");
    return t;
  };
  bg.chromeMock.tabs.update = async (tid, props) => {
    tabUpdates.push({ tid, props });
    const t = tabMap.get(tid);
    assert.equal(t.windowId, workerWinId);
    if (props.url) t.url = props.url;
    if (t && props.active !== undefined) t.active = props.active;
    return t;
  };
  bg.chromeMock.tabs.remove = async (tid) => {
    tabRemoves.push(tid);
    tabMap.delete(tid);
  };

  const evidence = {};
  const openA = await bg.bgCtx.dispatchRPC("worker.open", { slot: "wla:a", authUser: 0, windowState: "normal", evidence });
  assert.equal(evidence.backgroundWindow, true);
  assert.equal(createArgs.length, 1);
  assert.equal(createArgs[0].state, "minimized");
  assert.deepEqual(Object.keys(createArgs[0]).sort(), ["focused", "state", "tabId"]);
  assert.equal(createArgs[0].focused, false);
  assert.equal(openA.windowId, workerWinId);

  const openB = await bg.bgCtx.dispatchRPC("worker.open", { slot: "wla:b", authUser: 0 });
  assert.equal(createArgs.length, 1, "concurrent slots must share the minimized WLA window");
  assert.equal(tabCreates.length, 2);
  assert.deepEqual(tabCreates[0], {windowId:userWinId, url:'about:blank', active:false});
  assert.equal(tabCreates[1].active, false);
  assert.equal(tabCreates[1].windowId, workerWinId);
  assert.equal(tabUpdates.length, 1);
  assert.equal(tabUpdates[0].props.active, undefined);
  assert.equal(openB.windowId, workerWinId);

  // Closing slot A with recycle=true parks it in warmPool; closing all removes only WLA window, NEVER userWinId.
  const rec = await bg.bgCtx.dispatchRPC("worker.close", { slot: "wla:a", recycle: true });
  assert.equal(rec.recycled, true);
  await bg.bgCtx.dispatchRPC("worker.close", { all: true });
  assert.deepEqual(winRemoves, [workerWinId], "must close ONLY WLA's own window and NEVER touch user's Chrome window");
});

test("prepareNeon recognizes Hydrogen/Carbon mode switcher and clicks dropdown to select Neon", () => {
  const env = createHardeningEnv({ pathname: "/app" });
  const { body, el, adapter } = env;
  const switcherBtn = el("button", {}, "Hydrogen");
  const switcher = el("bard-mode-switcher", {}, "", [switcherBtn]);
  const overlay = el("div", { class: "cdk-overlay-container" });
  body.appendChild(
    el("input-area-v2", {}, "", [
      el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
      switcher,
    ])
  );
  body.appendChild(overlay);

  let menuOpened = 0;
  let neonClicked = 0;
  switcherBtn.click = () => {
    menuOpened++;
    const neonItem = el("button", { role: "menuitem" }, "Neon");
    neonItem.click = () => {
      neonClicked++;
      switcherBtn.innerText = "Neon";
      switcherBtn.textContent = "Neon";
    };
    overlay.appendChild(neonItem);
  };

  const prep = adapter.prepareNeon();
  assert.equal(menuOpened, 1, "must open mode switcher dropdown when Tasks defaults to Hydrogen");
  assert.equal(neonClicked, 1, "must select Neon option from mode picker menu");
  assert.equal(prep.isTaskMode, true);
  assert.equal(prep.isNeon, true);
  assert.equal(prep.mode, "Neon");
  assert.equal(prep.errorCode, "");
});

test("worker.send auto-recovers from mid-session Hydrogen drift in existing conv, and still refuses if Neon unavailable", async () => {
  // Case 1: Existing conversation drifted to Hydrogen -> worker.send invokes prepareNeon -> selects Neon -> sends cleanly.
  const domEnv = createMockDOM({ url: "https://gemini.google.com/app/convMidSession99" });
  const { body, el } = domEnv;
  const switcherBtn = el("button", {}, "Hydrogen");
  const switcher = el("bard-mode-switcher", {}, "", [switcherBtn]);
  const overlay = el("div", { class: "cdk-overlay-container" });
  const tb = el("div", { role: "textbox", "aria-label": "\u63a5\u7740\u63d0\u95ee" });
  const sendBtn = el("button", { "aria-label": "\u53d1\u9001", "aria-disabled": "false" }, "\u53d1\u9001");
  let sentCount = 0;
  sendBtn.click = () => {
    sentCount++;
    tb.innerText = "";
    tb.textContent = "";
    const uq = el("user-query", {}, "hello neon");
    body.appendChild(uq);
  };
  body.appendChild(el("input-area-v2", {}, "", [tb, switcher, sendBtn]));
  body.appendChild(overlay);

  let dropdownClicks = 0;
  let neonClicks = 0;
  switcherBtn.click = () => {
    dropdownClicks++;
    const neonItem = el("button", { role: "menuitem" }, "Neon");
    neonItem.click = () => {
      neonClicks++;
      switcherBtn.innerText = "Neon";
      switcherBtn.textContent = "Neon";
    };
    overlay.appendChild(neonItem);
  };

  const bg = createChromeBgEnv({
    wsConnects: false,
    domEnv,
    tabUrl: "https://gemini.google.com/app/convMidSession99",
    sessionData: {
      workerWindowIds: [10],
      slots: {
        midSlot: { tabId: 101, windowId: 10, ownsWindow: true, authUser: 0, createdAt: 1 },
      },
    },
  });

  const res = await bg.bgCtx.dispatchRPC("worker.send", {
    slot: "midSlot",
    prompt: "hello neon",
  });
  assert.equal(dropdownClicks, 1, "worker.send must open mode picker when existing conv drifted to Hydrogen");
  assert.equal(neonClicks, 1, "worker.send must click Neon option");
  assert.equal(sentCount, 1, "must proceed to send once Neon is verified");
  assert.equal(res.ok, true);

  // Case 2: Existing conversation stuck on Hydrogen with NO Neon option available -> hard Neon gate MUST refuse.
  const domNoNeon = createMockDOM({ url: "https://gemini.google.com/app/convNoNeon99" });
  const swNoNeonBtn = domNoNeon.el("button", {}, "Hydrogen");
  const swNoNeon = domNoNeon.el("bard-mode-switcher", {}, "", [swNoNeonBtn]);
  const tb2 = domNoNeon.el("div", { role: "textbox", "aria-label": "\u63a5\u7740\u63d0\u95ee" });
  domNoNeon.body.appendChild(domNoNeon.el("input-area-v2", {}, "", [tb2, swNoNeon]));
  const bgNoNeon = createChromeBgEnv({
    wsConnects: false,
    domEnv: domNoNeon,
    tabUrl: "https://gemini.google.com/app/convNoNeon99",
    sessionData: {
      workerWindowIds: [10],
      slots: {
        noNeonSlot: { tabId: 101, windowId: 10, ownsWindow: true, authUser: 0, createdAt: 1 },
      },
    },
  });
  await assert.rejects(
    () => bgNoNeon.bgCtx.dispatchRPC("worker.send", { slot: "noNeonSlot", prompt: "must refuse" }),
    (err) => err && err.code === "NOT_NEON_MODEL"
  );
});

test("upload with-file-preview wrapper does not hide bard-mode-switcher or spoof uploadCheck, and worker.send never reloads fresh /app tab", async () => {
  // 1. Live Gemini Web adds `with-file-preview` to `div.text-input-field` wrapping BOTH
  //    the composer textbox and <bard-mode-switcher>. Must still detect Neon & pass sendGate,
  //    while non-Neon / non-Task regular chat remains strictly blocked.
  const env = createHardeningEnv({ pathname: "/u/0/app" });
  const { body, el, adapter } = env;
  const switcher = el("bard-mode-switcher", {}, "", [el("button", {}, "Neon")]);
  const taskToggle = el("button", { "aria-pressed": "true" }, "\u4efb\u52a1");
  const textField = el("div", { class: "text-input-field with-file-preview with-toolbox-drawer" }, "", [
    el("div", {
      role: "textbox",
      "aria-label": "\u4e3a Gemini \u8f93\u5165\u63d0\u793a",
      "data-placeholder": "\u8f93\u5165 @ \u53ef\u4f7f\u7528\u5173\u8054\u5e94\u7528、skill \u7b49\u66f4\u591a\u529f\u80fd",
    }),
    el("div", { class: "trailing-actions-wrapper with-model-picker" }, "", [switcher]),
    el("uploader-file-preview", { class: "file-preview-chip" }, "target.mp3"),
  ]);
  body.appendChild(el("input-area-v2", {}, "", [taskToggle, textField]));

  // prepareNeon must recognize aria-pressed="true" and NOT toggle Tasks OFF.
  let taskClicks = 0;
  taskToggle.click = () => {
    taskClicks++;
  };
  const prep = adapter.prepareNeon();
  assert.equal(taskClicks, 0, "must not re-click already-pressed Tasks toggle");
  assert.equal(prep.isTaskMode, true);
  assert.equal(prep.isNeon, true);
  assert.equal(prep.mode, "Neon");

  const gate = adapter.sendGate();
  assert.equal(gate.ok, true, `sendGate should allow Neon Task Mode inside with-file-preview: ${gate.reason}`);
  assert.equal(gate.modeText, "Neon");

  // 2. uploadCheck must NOT falsely report ready when only `div.text-input-field.with-file-preview` exists (no real chip),
  //    and must keep loading=true while chip child aria-label reports the localized label.
  const envNoChip = createHardeningEnv({ pathname: "/u/0/app" });
  envNoChip.body.appendChild(
    envNoChip.el("input-area-v2", {}, "", [
      envNoChip.el("div", { class: "text-input-field with-file-preview" }, "", [
        envNoChip.el("bard-mode-switcher", {}, "", [envNoChip.el("button", {}, "Neon")]),
      ]),
    ])
  );
  const chkNoChip = envNoChip.adapter.uploadCheck("target", "target.mp3", 0, 0);
  assert.equal(chkNoChip.ready, false, "with-file-preview composer wrapper alone must not count as an uploaded preview chip");
  assert.equal(chkNoChip.previewCount, 0);

  const envLoadingChip = createHardeningEnv({ pathname: "/u/0/app" });
  envLoadingChip.body.appendChild(
    envLoadingChip.el("input-area-v2", {}, "", [
      envLoadingChip.el("uploader-file-preview", { class: "file-preview-chip" }, "", [
        envLoadingChip.el("div", { "aria-label": "\u6b63\u5728\u52a0\u8f7d\u9644\u4ef6" }),
        envLoadingChip.el("button", { "aria-label": "close target" }),
      ]),
    ])
  );
  const chkLoading = envLoadingChip.adapter.uploadCheck("target", "target.mp3", 0, 0);
  assert.equal(chkLoading.loading, true, "chip aria-label \u6b63\u5728\u52a0\u8f7d\u9644\u4ef6 must keep uploadCheck loading=true");
  assert.equal(chkLoading.ready, false);

  // 2b. prepareNeon must NOT prematurely return isTaskMode=true while placeholder is still default the localized label
  //     even if aria-pressed="true", and must NOT re-click the already-pressed Tasks toggle.
  const envTransition = createHardeningEnv({ pathname: "/u/0/app" });
  const transToggle = envTransition.el("button", { "aria-pressed": "true" }, "\u4efb\u52a1");
  let transClicks = 0;
  transToggle.click = () => {
    transClicks++;
  };
  envTransition.body.appendChild(
    envTransition.el("input-area-v2", {}, "", [
      transToggle,
      envTransition.el("div", {
        role: "textbox",
        "aria-label": "\u4e3a Gemini \u8f93\u5165\u63d0\u793a",
        "data-placeholder": "\u95ee\u95ee Gemini",
      }),
      envTransition.el("bard-mode-switcher", {}, "", [envTransition.el("button", {}, "Neon")]),
    ])
  );
  const prepTrans = envTransition.adapter.prepareNeon();
  assert.equal(transClicks, 0, "must not double-click Tasks toggle while composer placeholder is transitioning");
  assert.equal(prepTrans.isTaskMode, false, "must wait for placeholder to leave default chat copy before returning ready");

  // 3. Regular chat with focused skill placeholder (not Task Mode, no attachment) must still be refused!
  const envRegular = createHardeningEnv({ pathname: "/u/0/app" });
  envRegular.body.appendChild(
    envRegular.el("input-area-v2", {}, "", [
      envRegular.el("button", { "aria-pressed": "false" }, "\u4efb\u52a1"),
      envRegular.el("div", { class: "text-input-field simplified-input-area" }, "", [
        envRegular.el("div", {
          role: "textbox",
          "aria-label": "\u4e3a Gemini \u8f93\u5165\u63d0\u793a",
          "data-placeholder": "\u8f93\u5165 @ \u53ef\u4f7f\u7528\u5173\u8054\u5e94\u7528、skill \u7b49\u66f4\u591a\u529f\u80fd",
        }),
        envRegular.el("bard-mode-switcher", {}, "", [envRegular.el("button", {}, "Neon")]),
      ]),
    ])
  );
  const regGate = envRegular.adapter.sendGate();
  assert.equal(regGate.ok, false, "regular chat (non-Task) must remain refused even if focused placeholder mentions skill");
  assert.equal(regGate.code, "NOT_NEON_TASK_MODE");

  // 4. background.js worker.send must NEVER reload a fresh /app tab (no convId) on MODE_SWITCHER_MISSING.
  let reloadCalls = 0;
  const bg = createChromeBgEnv({
    wsConnects: false,
    tabUrl: "https://gemini.google.com/u/0/app",
    sessionData: {
      workerWindowIds: [10],
      slots: {
        freshSlot: { tabId: 101, windowId: 10, authUser: 0, ownsWindow: true, createdAt: 1 },
      },
    },
    mockExecuteScript: async () => [
      {
        result: {
          ok: false,
          code: "MODE_SWITCHER_MISSING",
          reason: "refused send: mode switcher not rendered yet",
          transient: true,
          hasAttachmentChip: true,
        },
      },
    ],
  });
  bg.chromeMock.tabs.reload = async () => {
    reloadCalls++;
  };
  await assert.rejects(
    () => bg.bgCtx.dispatchRPC("worker.send", { slot: "freshSlot", prompt: "hello" }),
    (err) => err && err.code === "MODE_SWITCHER_MISSING"
  );
  assert.equal(reloadCalls, 0, "must never reload fresh /app tab or tab with attachment on MODE_SWITCHER_MISSING");
});

test("worker.open enforces maxConcurrentPerAccount per authUser and auto-evicts idle slots before MAX_SLOTS_REACHED", async () => {
  const bg = createChromeBgEnv({ wsConnects: false });
  let nextTabId = 200;
  let nextWinId = 30;
  const tabMap = new Map();
  const winMap = new Map([[1, { id: 1, state: "minimized", focused: false, type: "normal", incognito: false }]]);
  bg.chromeMock.windows.get = async (id) => {
    const w = winMap.get(id);
    if (!w) throw new Error(`No window with id: ${id}.`);
    return { ...w, tabs: [...tabMap.values()].filter((t) => t.windowId === id) };
  };
  bg.chromeMock.windows.getAll = async () =>
    [...winMap.values()].map((w) => ({ ...w, tabs: [...tabMap.values()].filter((t) => t.windowId === w.id) }));
  bg.chromeMock.windows.create = async (opts) => {
    const id = ++nextWinId;
    let tab;
    if (opts.tabId != null) {
      tab = tabMap.get(opts.tabId);
      tab.windowId = id;
      tab.active = true;
    } else {
      const tid = ++nextTabId;
      tab = { id: tid, windowId: id, url: opts.url || "about:blank", status: "complete", active: true };
      tabMap.set(tid, tab);
    }
    const win = { id, state: opts.state || "minimized", focused: false, type: "normal", incognito: false, tabs: [tab] };
    winMap.set(id, win);
    return win;
  };
  bg.chromeMock.tabs.get = async (id) => {
    const t = tabMap.get(id);
    if (!t) throw new Error(`No tab with id: ${id}.`);
    return t;
  };
  bg.chromeMock.tabs.create = async (opts) => {
    const tid = ++nextTabId;
    const t = { id: tid, windowId: opts.windowId, url: opts.url || "about:blank", status: "complete", active: Boolean(opts.active) };
    tabMap.set(tid, t);
    return t;
  };
  bg.chromeMock.tabs.update = async (id, u) => {
    const t = tabMap.get(id);
    Object.assign(t, u, { status: "complete" });
    return t;
  };
  bg.chromeMock.tabs.remove = async (id) => {
    tabMap.delete(id);
  };
  bg.bgCtx.silentContractProbe = async () => {};
  bg.bgCtx.waitTabComplete = async () => {};

  // 1. Open 4 slots on u/1 and 4 slots on u/2 in the same profile (8 total -> must succeed).
  for (let i = 0; i < 4; i++) {
    await bg.bgCtx.dispatchRPC("worker.open", {
      slot: `u1-${i}`,
      authUser: 1,
      maxConcurrentPerAccount: 4,
      ephemeral: true,
      activeSlots: ["u1-0", "u1-1", "u1-2", "u1-3"],
    });
  }
  for (let i = 0; i < 4; i++) {
    await bg.bgCtx.dispatchRPC("worker.open", {
      slot: `u2-${i}`,
      authUser: 2,
      maxConcurrentPerAccount: 4,
      ephemeral: true,
      activeSlots: ["u1-0", "u1-1", "u1-2", "u1-3", "u2-0", "u2-1", "u2-2", "u2-3"],
    });
  }

  // 2. Opening a 5th slot on u/1 while all 4 are active must reject with MAX_SLOTS_REACHED.
  await assert.rejects(
    () =>
      bg.bgCtx.dispatchRPC("worker.open", {
        slot: "u1-4",
        authUser: 1,
        maxConcurrentPerAccount: 4,
        activeSlots: ["u1-0", "u1-1", "u1-2", "u1-3"],
      }),
    (err) => err && err.code === "MAX_SLOTS_REACHED"
  );

  // 3. Once u1-0 is no longer in activeSlots, opening u1-4 auto-evicts u1-0 and succeeds.
  const opened = await bg.bgCtx.dispatchRPC("worker.open", {
    slot: "u1-4",
    authUser: 1,
    maxConcurrentPerAccount: 4,
    activeSlots: ["u1-1", "u1-2", "u1-3", "u1-4"],
  });
  assert.equal(opened.slot, "u1-4");
  const st = await bg.bgCtx.loadState();
  assert.equal(st.slots["u1-0"], undefined, "idle orphan slot u1-0 must be evicted");
  assert.ok(st.slots["u1-4"], "new slot u1-4 must be tracked");
  assert.equal(Object.keys(st.slots).length, 8, "both accounts retain 4 active slots each");
});

test("worker.prepareNeon clears persisted stale draft once on fresh /app tab when clearFreshDraft=true, and still refuses on existing conv", async () => {
  for (const hasConv of [false, true]) {
    let draftCleared = false;
    let prepCalls = 0;
    const bg = createChromeBgEnv({
      wsConnects: false,
      tabUrl: hasConv ? "https://gemini.google.com/u/1/app/abc12345678" : "https://gemini.google.com/u/1/app",
      sessionData: {
        workerWindowIds: [10],
        slots: {
          freshSlot: {
            tabId: 101,
            windowId: 10,
            authUser: 1,
            chatId: hasConv ? "abc12345678" : "",
            ownsWindow: true,
            createdAt: 1,
          },
        },
      },
    });
    bg.bgCtx.silentContractProbe = async () => {};
    bg.bgCtx.sleep = async () => {};
    bg.bgCtx.execAdapter = async (_tabId, method) => {
      if (method === "prepareNeon") {
        prepCalls++;
        if (!draftCleared) return { errorCode: "EDITOR_DRAFT_RETAINED" };
        return { isTaskMode: true, isNeon: true, mode: "Neon", layout: "input-v2" };
      }
      if (method === "inspectWorkerTab") {
        return { chatId: hasConv ? "abc12345678" : "", userCount: hasConv ? 1 : 0, respCount: hasConv ? 1 : 0, captcha: false };
      }
      if (method === "clearDraft") {
        draftCleared = true;
        return { cleared: true, beforeLen: 80, afterLen: 0 };
      }
      return {};
    };

    if (hasConv) {
      await assert.rejects(
        () => bg.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "freshSlot", clearFreshDraft: true }),
        (err) => err && err.code === "EDITOR_DRAFT_RETAINED"
      );
      assert.equal(draftCleared, false);
    } else {
      const res = await bg.bgCtx.dispatchRPC("worker.prepareNeon", { slot: "freshSlot", clearFreshDraft: true });
      assert.equal(res.ready, true);
      assert.equal(draftCleared, true);
      assert.equal(prepCalls, 2);
    }
  }
});
