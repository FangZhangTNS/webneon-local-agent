import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";
import contracts from "./dom_contracts.js";
import adapter from "./dom_adapter.js";
import {
  contractsSource,
  adapterSource,
  bgSource,
  popupSource,
  manifestJSON,
  createMockDOM,
  mountPageRuntime,
  createChromeBgEnv,
} from "./test_dom_harness.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));

test("1. DOM_CONTRACTS registry completeness & MAIN-world idempotent mount (contracts + dom_adapter)", () => {
  assert.equal(contracts.ADAPTER_VERSION, "2026.12.v1");
  assert.equal(contracts.version, "2026.12.v1");
  assert.equal(adapter.version, manifestJSON.version);

  const expectedIds = [
    "composer.textbox",
    "composer.sendBtn",
    "composer.stopBtn",
    "mode.switcher",
    "turn.userQuery",
    "turn.modelResponse",
    "turn.messageContent",
    "upload.entry",
    "upload.preview",
    "artifact.generatedFile",
    "artifact.generatedImage",
    "artifact.canvasChip",
    "artifact.sidePanel",
  ];
  for (const id of expectedIds) {
    const entry = contracts.DOM_CONTRACTS[id];
    assert.ok(entry, `missing contract: ${id}`);
    assert.equal(entry.id, id);
    assert.ok(
      entry.severity === "critical" || entry.severity === "warn",
      `invalid severity on ${id}`
    );
    assert.ok(Array.isArray(entry.primary) && entry.primary.length > 0, `empty primary on ${id}`);
    assert.ok(Array.isArray(entry.fallback) && entry.fallback.length > 0, `empty fallback on ${id}`);
  }

  // Verify MAIN-world IIFE mount, idempotent skip, and zero enumerable window fingerprints
  const RT_KEY = Symbol.for("wla.rt.v1");
  const win = {};
  const ctx = vm.createContext({
    window: win,
    globalThis: win,
    Set,
    Map,
    Symbol,
    Object,
    Array,
    Date,
    Promise,
    RegExp,
    parseFloat,
  });
  vm.runInContext(contractsSource, ctx);
  vm.runInContext(adapterSource, ctx);
  const rt = win[RT_KEY];
  assert.ok(rt && rt.contracts, "Symbol runtime contracts must be mounted");
  assert.equal(rt.contracts.version, "2026.12.v1");
  assert.ok(rt && rt.domAdapter, "Symbol runtime domAdapter must be mounted");
  assert.equal(rt.domAdapter.version, manifestJSON.version);
  assert.deepEqual(Object.keys(win), [], "window must not expose enumerable fingerprint properties");
  assert.deepEqual(Object.getOwnPropertyNames(win), [], "window must not expose named fingerprint properties");

  const firstContractsRef = rt.contracts;
  const firstAdapterRef = rt.domAdapter;
  vm.runInContext(contractsSource, ctx);
  vm.runInContext(adapterSource, ctx);
  assert.equal(win[RT_KEY].contracts, firstContractsRef, "contracts re-injection must be idempotent");
  assert.equal(win[RT_KEY].domAdapter, firstAdapterRef, "dom_adapter re-injection must be idempotent");
});

test("2. queryAllDeep enforces maxDepth, maxNodes, and breaks Shadow DOM cycles", () => {
  const { body, el, documentObj } = createMockDOM();

  let curRoot = body;
  for (let depth = 1; depth <= 10; depth++) {
    const host = el("div", { class: `host-d${depth}` });
    curRoot.appendChild(host);
    const sr = host.attachShadow();
    sr.appendChild(el("span", { class: "deep-marker", "data-depth": String(depth) }, `d${depth}`));
    curRoot = sr;
  }

  const boundedDefault = contracts.queryAllDeep(documentObj, ".deep-marker");
  assert.equal(boundedDefault.length, 6, "default maxDepth=6 must stop at depth 6");

  const bounded2 = contracts.queryAllDeep(documentObj, ".deep-marker", {
    maxDepth: 2,
    maxNodes: 2500,
  });
  assert.equal(bounded2.length, 2, "custom maxDepth=2 must return only first 2 shadow levels");

  const hostA = el("div", { class: "cycle-a" });
  const srA = hostA.attachShadow();
  const hostB = el("div", { class: "cycle-b" });
  srA.appendChild(hostB);
  const srB = hostB.attachShadow();
  const backHost = el("div", { class: "cycle-back" });
  backHost.shadowRoot = srA;
  srB.appendChild(backHost);
  srB.appendChild(el("span", { class: "cycle-hit" }, "hit"));
  body.appendChild(hostA);

  const cycleHits = contracts.queryAllDeep(hostA, ".cycle-hit", { maxDepth: 20, maxNodes: 500 });
  assert.equal(
    cycleHits.length,
    1,
    "cyclic shadowRoot must terminate cleanly without infinite recursion"
  );

  const wideHost = el("div", { class: "wide-host" });
  for (let i = 0; i < 120; i++) {
    wideHost.appendChild(el("div", { class: "wide-item" }, String(i)));
  }
  const capped = contracts.queryAllDeep(wideHost, ".wide-item", { maxDepth: 6, maxNodes: 25 });
  assert.equal(capped.length, 25, "maxNodes=25 must cap returned items");
});

test("3. evaluateContractProbe tri-state: ok, degraded, and broken", () => {
  const envOk = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  envOk.body.appendChild(
    envOk.el("input-area-v2", {}, "", [
      envOk.el("div", { role: "textbox", "aria-label": "Describe your task" }),
      envOk.el("button", { "aria-label": "Send message" }),
      envOk.el("bard-mode-switcher", {}, "", [envOk.el("button", {}, "GeminiNeon")]),
      envOk.el("button", { "aria-label": "Open upload file menu" }),
    ])
  );
  const resOk = contracts.evaluateContractProbe(envOk.documentObj);
  assert.equal(resOk.ok, true);
  assert.equal(resOk.adapterVersion, "2026.12.v1");
  assert.equal(resOk.status, "ok");
  assert.equal(resOk.contracts["composer.textbox"].matchedBy, "primary[0]");
  assert.equal(resOk.contracts["composer.sendBtn"].matchedBy, "primary[0]");
  assert.equal(resOk.contracts["mode.switcher"].matchedBy, "primary[0]");
  assert.equal(resOk.contracts["upload.entry"].ok, true);
  assert.deepEqual(resOk.failedCritical, []);
  assert.deepEqual(resOk.failedWarn, []);

  const envDegraded = createMockDOM({ url: "https://gemini.google.com/u/1/app/conv12345678" });
  envDegraded.body.appendChild(
    envDegraded.el("input-area-v2", {}, "", [
      envDegraded.el("div", { role: "textbox" }),
      envDegraded.el("button", { "aria-label": "Send message" }),
      envDegraded.el("button", { "aria-label": "Upload file" }),
    ])
  );
  envDegraded.body.appendChild(
    envDegraded.el("model-response", {}, "plain answer without message-content")
  );
  const resDeg = contracts.evaluateContractProbe(envDegraded.documentObj);
  assert.equal(resDeg.ok, true);
  assert.equal(resDeg.status, "degraded");
  assert.deepEqual(resDeg.failedCritical, []);
  assert.ok(
    resDeg.failedWarn.includes("mode.switcher"),
    "missing mode.switcher must be reported in failedWarn"
  );
  assert.ok(
    resDeg.failedWarn.includes("turn.messageContent"),
    "model-response lacking message-content must warn"
  );

  const envFallback = createMockDOM();
  envFallback.body.appendChild(
    envFallback.el("input-area-v2", {}, "", [
      envFallback.el("div", { contenteditable: "true" }),
      envFallback.el("button", { "aria-label": "\u53d1\u9001" }),
      envFallback.el("bard-mode-switcher", {}, "", [envFallback.el("button", {}, "GeminiNeon")]),
      envFallback.el("button", { "aria-label": "\u4e0a\u4f20\u6587\u4ef6" }),
    ])
  );
  const resFb = contracts.evaluateContractProbe(envFallback.documentObj);
  assert.equal(resFb.ok, true);
  assert.equal(resFb.status, "degraded");
  assert.match(resFb.contracts["composer.textbox"].matchedBy, /^fallback\[/);
  assert.ok(resFb.fallbackMatches.includes("composer.textbox"));

  const envBroken = createMockDOM();
  envBroken.body.appendChild(envBroken.el("div", { class: "empty-shell" }, "Loading..."));
  const resBroken = contracts.evaluateContractProbe(envBroken.documentObj);
  assert.equal(resBroken.ok, false);
  assert.equal(resBroken.status, "broken");
  assert.ok(resBroken.failedCritical.includes("composer.textbox"));
  assert.ok(resBroken.failedCritical.includes("composer.sendBtn"));
});

test("4. Concurrent dom_adapter.fetchArtifact uses Symbol download lock and never pollutes prototypes", async () => {
  const payloadA = Buffer.from("CONCURRENT_FILE_A_BYTES");
  const payloadB = Buffer.from("CONCURRENT_FILE_B_BYTES");
  const urlA = "https://contribution.usercontent.google.com/download?id=fileA";
  const urlB = "https://contribution.usercontent.google.com/download?id=fileB";

  const env = createMockDOM({
    fetchImpl: async (url) => {
      await new Promise((r) => setTimeout(r, url === urlA ? 40 : 10));
      const buf = url === urlA ? payloadA : payloadB;
      return {
        ok: true,
        status: 200,
        headers: { get: () => "application/octet-stream" },
        arrayBuffer: async () =>
          buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength),
      };
    },
  });
  const { body, el, windowObj, documentObj, MockAnchorElement, mockURL } = env;

  const origWindowOpen = windowObj.open;
  const origAnchorClick = MockAnchorElement.prototype.click;
  const origCreateObjectURL = mockURL.createObjectURL;
  const origRevokeObjectURL = mockURL.revokeObjectURL;

  const btnA = el("button", { "aria-label": "\u4e0b\u8f7d" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  btnA.addEventListener("click", () => {
    setTimeout(() => {
      windowObj.open(urlA, "_blank");
    }, 35);
  });
  const btnB = el("button", { "aria-label": "\u4e0b\u8f7d" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  btnB.addEventListener("click", () => {
    setTimeout(() => {
      const blob = new Blob([payloadB], { type: "application/pdf" });
      const blobUrl = mockURL.createObjectURL(blob);
      const a = documentObj.createElement("a");
      a.href = blobUrl;
      a.setAttribute("download", "report_b.pdf");
      a.click();
      mockURL.revokeObjectURL(blobUrl);
    }, 15);
  });

  body.appendChild(
    el("model-response", {}, "", [
      el("generated-file", {}, "", [
        el("div", { class: "file-name-lr", title: "doc_a.docx" }, "doc_a"),
        btnA,
      ]),
      el("generated-file", {}, "", [
        el("div", { class: "file-name-lr", title: "report_b.pdf" }, "report_b"),
        btnB,
      ]),
    ])
  );

  const runtime = mountPageRuntime(env);
  const rt = windowObj[Symbol.for("wla.rt.v1")];
  assert.ok(rt && rt.contracts, "contracts should be mounted in Symbol runtime");
  assert.ok(rt && rt.domAdapter, "dom_adapter should be mounted in Symbol runtime");

  const [resA, resB] = await Promise.all([
    runtime.adapter.fetchArtifact("", "doc_a.docx", ""),
    runtime.adapter.fetchArtifact("", "report_b.pdf", ""),
  ]);

  assert.equal(resA.ok, true, `resA failed: ${resA.error}`);
  assert.equal(resB.ok, true, `resB failed: ${resB.error}`);
  assert.equal(Buffer.from(resA.base64, "base64").toString(), "CONCURRENT_FILE_A_BYTES");
  assert.equal(Buffer.from(resB.base64, "base64").toString(), "CONCURRENT_FILE_B_BYTES");

  assert.equal(windowObj.open, origWindowOpen, "window.open must be restored cleanly");
  assert.equal(
    MockAnchorElement.prototype.click,
    origAnchorClick,
    "HTMLAnchorElement.prototype.click must be restored cleanly"
  );
  assert.equal(mockURL.createObjectURL, origCreateObjectURL, "URL.createObjectURL must be restored");
  assert.equal(mockURL.revokeObjectURL, origRevokeObjectURL, "URL.revokeObjectURL must be restored");
  assert.equal(rt.artifactDownloadLock.active, false);
  assert.equal(rt.artifactDownloadLock.depth, 0);
});

test("5. worker.contractProbe RPC, single-IPC warm execAdapter, idempotent injection, and worker.contractAlert on broken DOM", async () => {
  const domEnv = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  domEnv.body.appendChild(domEnv.el("div", { class: "broken-shell" }, "broken"));

  const bg = createChromeBgEnv({ domEnv });
  await new Promise((r) => setTimeout(r, 15));

  const openRes = await bg.bgCtx.dispatchRPC("worker.open", { slot: "slot1", authUser: 1 });
  assert.equal(openRes.slot, "slot1");
  assert.equal(bg.getFileInjectionCount(), 2, "page_hook.js (MAIN) + dom_contracts/dom_adapter (ISOLATED) injected once");
  assert.deepEqual(bg.getInjectedFilesLog()[0], ["page_hook.js"]);
  assert.equal(bg.getInjectedWorldsLog()[0], "MAIN");
  assert.deepEqual(bg.getInjectedFilesLog()[1], ["dom_contracts.js", "dom_adapter.js"]);
  assert.equal(bg.getInjectedWorldsLog()[1], "ISOLATED");
  assert.equal(
    bg.bgCtx.appendWorkerMarker("https://gemini.google.com/u/1/app").includes("_ac_worker"),
    false,
    "worker URL must not include synthetic _ac_worker query parameter"
  );

  const alertFrame = bg.sentFrames.find(
    (f) => f.type === "event" && f.event === "worker.contractAlert"
  );
  assert.ok(alertFrame, "broken DOM during worker.open must push worker.contractAlert event");
  assert.equal(alertFrame.payload.status, "broken");
  assert.equal(alertFrame.payload.adapterVersion, "2026.12.v1");
  assert.ok(alertFrame.payload.failedCritical.includes("composer.textbox"));

  const execBefore = bg.getExecScriptCount();
  const probeBySlot = await bg.bgCtx.dispatchRPC("worker.contractProbe", { slot: "slot1" });
  assert.equal(probeBySlot.status, "broken");
  assert.equal(probeBySlot.adapterVersion, "2026.12.v1");
  assert.equal(bg.getFileInjectionCount(), 2, "warm tab must not re-inject modules");
  assert.equal(
    bg.getExecScriptCount() - execBefore,
    1,
    "warm tab RPC must execute in a single executeScript IPC"
  );

  const probeByTab = await bg.bgCtx.dispatchRPC("worker.contractProbe", { tabId: 101 });
  assert.equal(probeByTab.status, "broken");
  assert.equal(bg.getFileInjectionCount(), 2);

  const statusResp = await bg.sendMessage({ type: "get_status" });
  assert.equal(statusResp.adapterVersion, "2026.12.v1");
  assert.ok(statusResp.lastContractProbe);
  assert.equal(statusResp.lastContractProbe.status, "broken");
});

test("6. Primary selectors broken -> probe reports degraded, yet dom_adapter business paths succeed via fallback contracts", async () => {
  const env = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  const { body, el } = env;

  // Build a DOM where EVERY primary selector is broken, and ONLY fallback selectors exist!
  const fallbackBox = el("div", { contenteditable: "true", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" });
  const fallbackSendBtn = el("button", { class: "send-button" }, "Go");
  const fallbackStopBtn = el("button", { class: "stop" }, "Halt");
  fallbackStopBtn.style.display = "none"; // initially inactive

  let sendCount = 0;
  fallbackSendBtn.addEventListener("click", () => {
    sendCount++;
    fallbackBox.innerText = "";
    body.appendChild(el("div", { "data-test-id": "user-query-turn2" }, "fallback prompt body"));
  });

  body.appendChild(
    el("input-area-v2", {}, "", [
      fallbackBox,
      fallbackSendBtn,
      fallbackStopBtn,
      el("div", { class: "model-picker-wrap" }, "", [el("button", {}, "GeminiNeon")]),
      el("input", { type: "file" }),
    ])
  );
  body.appendChild(el("div", { "data-test-id": "user-query-turn1" }, "turn 1 user"));
  body.appendChild(
    el("div", { "data-test-id": "model-response-turn1" }, "", [
      el("div", { "data-test-id": "message-content-turn1" }, "turn 1 assistant answer"),
    ])
  );

  const runtime = mountPageRuntime(env, { immediateTimers: true });

  // 1) Probe reports degraded (NOT broken) with fallbackMatches
  const probe = runtime.adapter.contractProbe();
  assert.equal(probe.ok, true);
  assert.equal(probe.status, "degraded");
  assert.deepEqual([...probe.failedCritical], []);
  assert.ok(probe.fallbackMatches.includes("composer.textbox"));
  assert.ok(probe.fallbackMatches.includes("composer.sendBtn"));
  assert.ok(probe.fallbackMatches.includes("mode.switcher"));

  // 2) prepareNeon works via fallback textbox + fallback mode.switcher
  const prep = runtime.adapter.prepareNeon();
  assert.equal(prep.signedOut, false);
  assert.equal(prep.isNeon, true);
  assert.equal(prep.isTaskMode, true);
  assert.equal(prep.mode, "GeminiNeon");

  // 3) inspectWorkerTab reads fallback turns & message content
  const inspected = runtime.adapter.inspectWorkerTab();
  assert.equal(inspected.signedOut, false);
  assert.equal(inspected.userCount, 1);
  assert.equal(inspected.modelCount, 1);
  assert.equal(inspected.lastModelTail, "turn 1 assistant answer");

  // 4) sendGate succeeds (no NO_TEXTBOX!) and captures baseline turns
  const gate = runtime.adapter.sendGate();
  assert.equal(gate.ok, true, `sendGate should succeed on fallback DOM: ${gate.reason}`);
  assert.equal(gate.uqCount, 1);
  assert.equal(gate.respCount, 1);
  assert.equal(gate.msgText, "turn 1 assistant answer");

  // 5) sendPrompt injects into fallback textbox and clicks fallback send button
  const sent = await runtime.adapter.sendPrompt(
    "fallback prompt body",
    "fallback prompt",
    "prompt body",
    1
  );
  assert.equal(sent.ok, true, `sendPrompt should succeed on fallback DOM: ${sent.reason}`);
  assert.equal(sendCount, 1);
  assert.equal(sent.uqCount, 2);

  // 6) pollWorker detects fallback stopBtn when visible, and done when hidden with fallback response
  fallbackStopBtn.style.display = "block";
  const pollRunning = runtime.adapter.pollWorker(true);
  assert.equal(pollRunning.hasStop, true);
  assert.equal(pollRunning.state, "running");

  fallbackStopBtn.style.display = "none";
  body.appendChild(
    el("div", { "data-test-id": "model-response-turn2" }, "", [
      el("div", { "data-test-id": "message-content-turn2" }, "turn 2 fallback reply"),
    ])
  );
  const pollDone = runtime.adapter.pollWorker(true);
  assert.equal(pollDone.hasStop, false);
  assert.equal(pollDone.state, "done");
  assert.equal(pollDone.msgText, "turn 2 fallback reply");
});

test("7. WebSocket hello handshake attaches optional extToken and supports popup set_ext_token updates", async () => {
  // Case A: No extToken configured -> hello frame omits token
  const bgNoTok = createChromeBgEnv({ localStorageData: { port: 17325 } });
  await new Promise((r) => setTimeout(r, 15));
  const helloNoTok = bgNoTok.sentFrames.find((f) => f.type === "hello");
  assert.ok(helloNoTok, "initial hello frame must be sent");
  assert.equal("token" in helloNoTok, false, "hello frame must omit token when unconfigured");
  assert.equal(bgNoTok.wsUrls[0], "ws://127.0.0.1:17325/ws");
  const stA = await bgNoTok.sendMessage({ type: "get_status" });
  assert.equal(stA.hasExtToken, false);

  // Case B: extToken configured in chrome.storage.local -> hello.token matches Go WireMessage.Token
  const bgWithTok = createChromeBgEnv({
    localStorageData: { port: 17325, extToken: "  secret-bridge-token-123  " },
  });
  await new Promise((r) => setTimeout(r, 15));
  const helloWithTok = bgWithTok.sentFrames.find((f) => f.type === "hello");
  assert.ok(helloWithTok, "hello frame must be sent when extToken is set");
  assert.equal(helloWithTok.token, "secret-bridge-token-123");
  assert.equal(
    bgWithTok.wsUrls[0],
    "ws://127.0.0.1:17325/ws",
    "WS URL should stay clean without leaking token"
  );
  const stB = await bgWithTok.sendMessage({ type: "get_status" });
  assert.equal(stB.hasExtToken, true);

  // Case C: Popup updates extToken via set_ext_token -> saves + reconnects with new hello.token
  const setResp = await bgWithTok.sendMessage({
    type: "set_ext_token",
    token: "rotated-token-456",
  });
  assert.equal(setResp.ok, true);
  assert.equal(setResp.hasExtToken, true);
  assert.equal(bgWithTok.localStore.extToken, "rotated-token-456");
  await new Promise((r) => setTimeout(r, 15));
  const hellosAfterRotate = bgWithTok.sentFrames.filter((f) => f.type === "hello");
  assert.equal(hellosAfterRotate.length, 2);
  assert.equal(hellosAfterRotate[1].token, "rotated-token-456");

  // Case D: Popup clears extToken -> removes from storage + reconnects without token
  const clearResp = await bgWithTok.sendMessage({ type: "set_ext_token", token: "   " });
  assert.equal(clearResp.ok, true);
  assert.equal(clearResp.hasExtToken, false);
  assert.equal("extToken" in bgWithTok.localStore, false);
  await new Promise((r) => setTimeout(r, 15));
  const hellosAfterClear = bgWithTok.sentFrames.filter((f) => f.type === "hello");
  assert.equal(hellosAfterClear.length, 3);
  assert.equal("token" in hellosAfterClear[2], false);
});

test("8. Extension version SSOT: manifest.json === dom_adapter.js === internal/version/version.go", () => {
  const goVersionSrc = fs.readFileSync(
    path.join(__dirname, "..", "internal", "version", "version.go"),
    "utf8"
  );
  const match = goVersionSrc.match(/^\s*Version\s*=\s*"([^"]+)"/m);
  assert.ok(match, "missing product version");
  assert.match(goVersionSrc, /ExpectedExtensionVersion\s*=\s*Version\b/);
  assert.equal(manifestJSON.name, "WebNeon Bridge");
  assert.equal(manifestJSON.version_name, "V" + manifestJSON.version.replace(/\.0$/, ""));
  const goExpectedExtVersion = match[1];

  assert.equal(
    manifestJSON.version,
    adapter.EXT_VERSION,
    "manifest.json version must match dom_adapter.js EXT_VERSION"
  );
  assert.equal(
    manifestJSON.version,
    goExpectedExtVersion,
    "manifest.json version must match internal/version/version.go ExpectedExtensionVersion"
  );
  assert.equal(
    /DEFAULT_EXT_VERSION/.test(bgSource),
    false,
    "background.js must read version from chrome.runtime.getManifest().version without hardcoded drift constant"
  );
});

test("9. contractAlert hydration grace avoids false alarms, emits worker.contractResolved on recovery, and cleans slotContractProbes on close", async () => {
  // Part A: Newly opened slot hydrates mid-grace-window -> NO false worker.contractAlert
  const domHydrate = createMockDOM({ url: "https://gemini.google.com/u/0/app" });
  domHydrate.body.appendChild(domHydrate.el("div", { class: "loading" }, "Loading..."));

  const bgA = createChromeBgEnv({
    domEnv: domHydrate,
    sessionData: { workerWindowIds: [], slots: {} },
    tabUrl: "https://gemini.google.com/u/0/app",
  });
  vm.runInContext("contractHydrationGraceMs = 200; contractHydrationPollMs = 25;", bgA.bgCtx);
  bgA.bgCtx.createBackgroundWindow = async () => ({id:10, tabs:[{id:999, windowId:10}]});
  await new Promise((r) => setTimeout(r, 15));

  // Hydrate the SPA DOM 40ms after worker.open starts
  setTimeout(() => {
    domHydrate.body.appendChild(
      domHydrate.el("input-area-v2", {}, "", [
        domHydrate.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
        domHydrate.el("button", { "aria-label": "\u53d1\u9001" }),
        domHydrate.el("bard-mode-switcher", {}, "", [domHydrate.el("button", {}, "GeminiNeon")]),
        domHydrate.el("button", { "aria-label": "\u4e0a\u4f20\u6587\u4ef6" }),
      ])
    );
  }, 40);

  await bgA.bgCtx.dispatchRPC("worker.open", { slot: "fresh-slot", authUser: 0 });
  const falseAlerts = bgA.sentFrames.filter(
    (f) => f.type === "event" && f.event === "worker.contractAlert"
  );
  assert.equal(falseAlerts.length, 0, "hydrated SPA within grace window must not emit false contractAlert");

  // Part B: Broken slot emits worker.contractAlert, then emits worker.contractResolved once when healed
  const domHeal = createMockDOM({ url: "https://gemini.google.com/u/1/app" });
  domHeal.body.appendChild(domHeal.el("div", { class: "broken-shell" }, "broken"));
  const bgB = createChromeBgEnv({ domEnv: domHeal });
  await new Promise((r) => setTimeout(r, 15));

  await bgB.bgCtx.dispatchRPC("worker.open", { slot: "slot1", authUser: 1 });
  assert.equal(
    bgB.sentFrames.filter((f) => f.type === "event" && f.event === "worker.contractAlert").length,
    1,
    "broken existing slot must emit worker.contractAlert"
  );
  assert.equal(
    vm.runInContext('slotContractProbes.has("slot1")', bgB.bgCtx),
    true
  );

  // Heal DOM so critical + warn contracts match primary selectors -> status === "ok"
  domHeal.body.appendChild(
    domHeal.el("input-area-v2", {}, "", [
      domHeal.el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u4efb\u52a1" }),
      domHeal.el("button", { "aria-label": "\u53d1\u9001" }),
      domHeal.el("bard-mode-switcher", {}, "", [domHeal.el("button", {}, "GeminiNeon")]),
      domHeal.el("button", { "aria-label": "\u4e0a\u4f20\u6587\u4ef6" }),
    ])
  );
  const recovered = await bgB.bgCtx.silentContractProbe(101, "slot1", "worker.prepareNeon");
  assert.equal(recovered.status, "ok");

  const resolvedFrames = bgB.sentFrames.filter(
    (f) => f.type === "event" && f.event === "worker.contractResolved"
  );
  assert.equal(resolvedFrames.length, 1, "healing from prior alert must push worker.contractResolved");
  assert.equal(resolvedFrames[0].payload.slot, "slot1");
  assert.equal(resolvedFrames[0].payload.status, "ok");

  // Subsequent ok probe must NOT spam duplicate worker.contractResolved
  await bgB.bgCtx.silentContractProbe(101, "slot1", "worker.prepareNeon");
  assert.equal(
    bgB.sentFrames.filter((f) => f.type === "event" && f.event === "worker.contractResolved").length,
    1,
    "already-resolved slot must not emit duplicate contractResolved"
  );

  // Part C: Closing slot removes entry from slotContractProbes (no memory leak)
  await bgB.bgCtx.dispatchRPC("worker.close", { slot: "slot1" });
  assert.equal(
    vm.runInContext('slotContractProbes.has("slot1")', bgB.bgCtx),
    false,
    "worker.close must delete slot entry from slotContractProbes"
  );
});

test("only an acknowledged send clears the same tab's isolated startup send-button alert", async () => {
  for (const scenario of ["accepted", "missing-ack", "wrong-tab", "other-failure", "unknown", "send-failed"]) {
    const { bgCtx: bg, sentFrames } = createChromeBgEnv();
    await new Promise(resolve => setTimeout(resolve, 15));
    const failedCritical = ["composer.sendBtn"];
    if (scenario === "other-failure") failedCritical.push("composer.textbox");
    const probe = { status: "broken", adapterVersion: "2026.12.v1", contracts: {}, failedCritical };
    bg.recordAndDispatchContractProbe(scenario === "wrong-tab" ? 102 : 101, probe, {
      slot: "slot1", trigger: scenario === "send-failed" ? "worker.send.failed" : "worker.prepareNeon", emitAlert: true,
    });
    bg.silentContractProbe = async () => {};
    bg.execAdapter = async (_, method) => {
      if (method === "sendGate") return { ok: true, uqCount: 0 };
      assert.equal(method, "sendPrompt");
      if (scenario === "unknown") return { ok: false, reason: "SUBMIT_UNKNOWN" };
      return { ok: true, acknowledged: scenario !== "missing-ack", uqCount: 1 };
    };
    const send = () => bg.dispatchRPC("worker.send", { slot: "slot1", prompt: "private fixture" });
    if (scenario === "unknown" || scenario === "missing-ack") await assert.rejects(send(), { code: "SUBMIT_UNKNOWN" });
    else await send();
    if (scenario === "accepted") await send();
    const recovered = sentFrames.filter(f => f.event === "worker.contractResolved");
    assert.equal(recovered.length, Number(scenario === "accepted"), scenario);
    if (recovered.length) {
      assert.deepEqual(recovered[0].payload, { slot: "slot1", tabId: 101, contract: "composer.sendBtn", status: "ok", trigger: "worker.send.ack" });
    }
  }
});

test("10. WebSocket close 4001 exposes AUTH_FAILED status, set_port persists & reconnects, and popup renders auth guide", async () => {
  const bg = createChromeBgEnv({ localStorageData: { port: 17325, extToken: "bad-tok" } });
  await new Promise((r) => setTimeout(r, 15));

  // Simulate Stage closing WS with RFC 6455 close code 4001 ("AUTH_FAILED")
  const sock1 = bg.wsInstances[0];
  assert.ok(sock1, "expected initial WebSocket instance");
  sock1.emitClose(4001, "AUTH_FAILED");

  const stAuthFail = await bg.sendMessage({ type: "get_status" });
  assert.equal(stAuthFail.wsState, "disconnected");
  assert.equal(stAuthFail.lastCloseCode, 4001);
  assert.equal(stAuthFail.lastCloseReason, "AUTH_FAILED");
  assert.match(stAuthFail.lastError, /AUTH_FAILED/);

  // Verify popup formatHint displays clear token auth message instead of the localized label
  const popupElements = new Map();
  const makePopupEl = (id) => {
    const obj = {
      id,
      textContent: "",
      className: "",
      title: "",
      value: "",
      disabled: false,
      open: false,
      addEventListener: () => {},
    };
    popupElements.set(id, obj);
    return obj;
  };
  for (const id of [
    "version",
    "wsState",
    "port",
    "workerWin",
    "slots",
    "contractStatus",
    "err",
    "reconnectBtn",
    "advancedSection",
    "wsPortInput",
    "savePortBtn",
    "resetPortBtn",
    "portStatus",
    "extTokenInput",
    "saveTokenBtn",
    "clearTokenBtn",
    "tokenStatus",
  ]) {
    makePopupEl(id);
  }
  const popupCtx = vm.createContext({
    document: { getElementById: (id) => popupElements.get(id) || null },
    chrome: {
      runtime: {
        lastError: null,
        getManifest: () => manifestJSON,
        sendMessage: (_req, cb) => cb && cb(stAuthFail),
      },
      storage: {
        local: {
          get: (_keys, cb) => cb && cb({ port: 17325, extToken: "bad-tok" }),
        },
      },
    },
    setTimeout: () => 0,
    setInterval: () => 0,
    Number,
    String,
    Array,
    Boolean,
  });
  vm.runInContext(popupSource, popupCtx);
  assert.equal(popupElements.get("version").textContent, manifestJSON.version_name);
  const authHint = popupCtx.formatHint(stAuthFail);
  assert.equal(
    authHint.text,
    "Token authentication failed. Check the bridge token configured for WebNeon."
  );
  assert.equal(
    popupElements.get("err").textContent,
    "Token authentication failed. Check the bridge token configured for WebNeon."
  );
  assert.equal(popupElements.get("advancedSection").open, true, "4001 auth failure should auto-expand advanced section");

  // Verify set_port validates, persists to chrome.storage.local, clears 4001, and reconnects to new port
  const badPortResp = await bg.sendMessage({ type: "set_port", port: 80 });
  assert.equal(badPortResp.ok, false);

  const okPortResp = await bg.sendMessage({ type: "set_port", port: 18444 });
  assert.equal(okPortResp.ok, true);
  assert.equal(okPortResp.port, 18444);
  assert.equal(bg.localStore.port, 18444);
  assert.equal(bg.wsUrls[bg.wsUrls.length - 1], "ws://127.0.0.1:18444/ws");

  // hello_ack clears any prior close code/reason
  const sock2 = bg.wsInstances[bg.wsInstances.length - 1];
  await new Promise((r) => setTimeout(r, 15));
  sock2.emitMessage({ type: "hello_ack", ok: true });
  const stConnected = await bg.sendMessage({ type: "get_status" });
  assert.equal(stConnected.port, 18444);
  assert.equal(stConnected.lastCloseCode, 0);
  assert.equal(stConnected.lastCloseReason, "");
});
