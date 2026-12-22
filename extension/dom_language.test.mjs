import test from "node:test";
import assert from "node:assert/strict";
import { createMockDOM, mountPageRuntime } from "./test_dom_harness.mjs";

const pages = {
  "en-US": {
    login: "Sign in to Gemini", captcha: "Verify you are human",
    chat: "Chat mode", task: "Task mode", ask: "Ask Gemini", describe: "Enter your task",
    upload: "Attach files", remove: "Remove attachment: ", loading: "Uploading file...", failed: "Upload error",
    cancel: "Cancel upload", allow: "Allow once", add: "Add photos and files",
    voice: "Voice input", send: "Send message", recording: "Stop recording", stop: "Cancel responding",
    generating: "Generating response...", waiting: "Waiting for input", done: "Done", prompt: "Read the file",
  },
  "zh-CN": {
    login: "\u767b\u5f55 Gemini", captcha: "\u8bf7\u9a8c\u8bc1\u60a8\u662f\u771f\u4eba",
    chat: "\u804a\u5929\u6a21\u5f0f", task: "\u4efb\u52a1\u6a21\u5f0f", ask: "\u95ee\u95eeGemini", describe: "\u63cf\u8ff0\u60a8\u7684\u4efb\u52a1",
    upload: "\u9644\u52a0\u6587\u4ef6", remove: "\u79fb\u9664\u9644\u4ef6\uff1a", loading: "\u6587\u4ef6\u4e0a\u4f20\u4e2d...", failed: "\u4e0a\u4f20\u51fa\u9519",
    cancel: "\u53d6\u6d88\u4e0a\u4f20\u6587\u4ef6", allow: "\u4ec5\u5141\u8bb8\u4e00\u6b21", add: "\u6dfb\u52a0\u7167\u7247\u548c\u6587\u4ef6",
    voice: "\u8bed\u97f3\u8f93\u5165", send: "\u53d1\u9001\u6d88\u606f", recording: "\u505c\u6b62\u5f55\u97f3", stop: "\u53d6\u6d88\u56de\u590d",
    generating: "\u6b63\u5728\u751f\u6210\u56de\u590d...", waiting: "\u6b63\u5728\u7b49\u5f85\u60a8\u7684\u8f93\u5165", done: "\u5b8c\u6210", prompt: "\u8bfb\u53d6\u6587\u4ef6",
  },
};

function page(chromeLanguage, lang) {
  const env = createMockDOM();
  env.docRoot.lang = lang;
  env.docRoot.setAttribute("lang", lang);
  const { adapter, sandbox } = mountPageRuntime(env, { chromeLanguage, immediateTimers: true });
  assert.equal(sandbox.chrome.i18n.getUILanguage(), chromeLanguage);
  assert.equal(sandbox.navigator.language, chromeLanguage);
  assert.equal(sandbox.document.documentElement.lang, lang);
  return { ...env, adapter };
}

for (const chromeLanguage of ["en-US", "zh-CN"]) {
  for (const [lang, ui] of Object.entries(pages)) {
    const label = `Chrome ${chromeLanguage}, Gemini ${lang}`;

    test(`${label}: accessible sign-in label and verification gate`, () => {
      const { el, body, adapter } = page(chromeLanguage, lang);
      body.appendChild(el("model-response", {}, "", [el("button", { "aria-label": ui.login })]));
      assert.equal(adapter.probeGeminiTab().signedOut, false);
      assert.equal(adapter.sendGate().code, "NO_TEXTBOX");
      const login = body.appendChild(el("div", { role: "button", "aria-label": ui.login }));
      login.addEventListener("click", () => assert.fail("unexpected login click"));
      assert.equal(adapter.probeGeminiTab().signedOut, true);
      assert.equal(adapter.inspectWorkerTab().signedOut, true);
      assert.equal(adapter.prepareNeon().signedOut, true);
      assert.equal(adapter.sendGate().code, "GEMINI_LOGIN_REQUIRED");
      body.appendChild(el("div", { role: "textbox", "aria-label": ui.describe }));
      assert.equal(adapter.probeGeminiTab().signedIn, true);
      assert.equal(adapter.inspectWorkerTab().signedOut, false);
      body.appendChild(el("dialog", {}, ui.captcha));
      assert.equal(adapter.prepareNeon().captcha, true);
      assert.equal(adapter.sendGate().code, "GEMINI_CAPTCHA");
    });

    test(`${label}: switch from Chat once, wait for the Task placeholder and require Neon`, () => {
      const { el, body, adapter } = page(chromeLanguage, lang);
      body.appendChild(el("uploader-file-preview", {}, "", [el("button", { "aria-label": ui.task })]));
      assert.equal(adapter.probeGeminiTab().hasTaskToggle, false);
      const chat = el("button", { role: "tab", "aria-selected": "true" }, ui.chat);
      const task = el("button", { role: "tab", "aria-selected": "false", "aria-label": ui.task }, "task_alt");
      const box = el("div", { role: "textbox", "data-placeholder": ui.ask });
      const mode = el("bard-mode-switcher", {}, "Neon");
      body.appendChild(el("input-area-v2", {}, "", [chat, task, box, mode]));
      let clicks = 0;
      task.addEventListener("click", () => {
        clicks++;
        chat.setAttribute("aria-selected", "false");
        task.setAttribute("aria-selected", "true");
      });
      box.innerText = ui.prompt;
      assert.equal(adapter.prepareNeon(true).errorCode, "EDITOR_DRAFT_RETAINED");
      assert.equal(clicks, 0);
      box.innerText = "";
      assert.equal(adapter.probeGeminiTab().hasTaskToggle, true);
      assert.equal(adapter.inspectWorkerTab().diagnostics.chatSelected, true);
      assert.equal(adapter.sendGate().code, "NOT_NEON_TASK_MODE");
      assert.equal(adapter.prepareNeon().clickedTask, true);
      assert.equal(adapter.prepareNeon().isTaskMode, false);
      assert.equal(clicks, 1);
      task.hidden = true;
      box.setAttribute("data-placeholder", ui.describe);
      assert.equal(adapter.probeGeminiTab().taskReady, true);
      assert.equal(adapter.prepareNeon().layout, "input-v2");
      assert.equal(adapter.prepareNeon().isTaskMode, true);
      assert.equal(adapter.sendGate().ok, true);
      chat.setAttribute("aria-selected", "true");
      assert.equal(adapter.sendGate().code, "NOT_NEON_TASK_MODE");
      chat.setAttribute("aria-selected", "false");
      mode.innerText = "Carbon";
      assert.equal(adapter.sendGate().ok, false);
    });

    test(`${label}: upload, acknowledge one send, stop only generation and recognize completion`, async () => {
      const { el, body, adapter } = page(chromeLanguage, lang);
      const menu = el("button");
      const cancel = el("button");
      cancel.addEventListener("click", () => assert.fail("unexpected upload cancellation"));
      const area = body.appendChild(el("input-area-v2", {}, "", [cancel, menu, el("bard-mode-switcher", {}, "Neon")]));
      for (const entry of [ui.add, ui.upload]) {
        menu.setAttribute("aria-label", entry);
        assert.equal(adapter.contractProbe().contracts["upload.entry"].ok, true);
      }
      cancel.setAttribute("aria-label", ui.cancel);
      const box = el("div", { role: "textbox", "aria-placeholder": ui.describe });
      const input = el("input", { type: "file" });
      menu.addEventListener("click", () => {
        area.appendChild(input);
        area.appendChild(box);
      });
      const name = "sample.txt";
      assert.equal((await adapter.uploadInject(name, "text/plain", "YQ==")).method, "fileInput");
      assert.equal(input.files[0].name, name);
      const upload = () => adapter.uploadCheck("sample", name, 0, 0);
      area.appendChild(el("file-chip", {}, "", [el("button", { "aria-label": `${ui.remove}\u201c${name}\u201d` })]));
      const status = area.appendChild(el("div", { role: "status" }, ui.loading));
      assert.equal(upload().code, "UPLOAD_PROCESSING");
      status.innerText = ui.failed;
      assert.equal(upload().code, "UPLOAD_REJECTED");
      status.innerText = "";
      assert.equal(upload().ready, true);
      const voice = area.appendChild(el("button", { "aria-label": ui.voice }));
      assert.equal(adapter.contractProbe().contracts["composer.sendBtn"].matchedBy, "empty-composer-mic");
      voice.className = "send-button";
      voice.addEventListener("click", () => assert.fail("voice input is not send"));
      assert.equal(adapter.inspectWorkerTab().diagnostics.sendEnabled, false);
      const send = area.appendChild(el("button", { "aria-label": ui.send }));
      assert.match(adapter.contractProbe().contracts["composer.sendBtn"].matchedBy, /^primary/);
      const recording = area.appendChild(el("button", { "aria-label": ui.recording }));
      recording.addEventListener("click", () => assert.fail("recording is not generation"));
      body.appendChild(el("dialog", {}, "", [el("button", { "aria-label": ui.stop })]));
      assert.equal((await adapter.stopWorker()).stopped, false);
      let clicks = 0;
      send.addEventListener("click", () => {
        clicks++;
        body.appendChild(el("user-query", {}, box.innerText));
        box.innerText = "";
      });
      const sent = await adapter.sendPrompt(ui.prompt, "", "", 0, 0, [name], true);
      assert.equal(sent.acknowledged, true, sent.code);
      assert.equal(clicks, 1);
      const stop = area.appendChild(el("button", { "aria-label": ui.stop }));
      stop.addEventListener("click", () => { stop.hidden = true; });
      assert.equal(adapter.pollWorker(true).hasStop, true);
      assert.equal(adapter.sendGate().code, "WORKER_BUSY");
      assert.equal((await adapter.stopWorker()).stopped, true);
      assert.equal(stop.hidden, true);
      const step = el("div", { role: "status" }, ui.generating);
      const content = el("message-content", {}, ui.done);
      body.appendChild(el("model-response", {}, "", [step, content]));
      const poll = () => adapter.pollWorker(true);
      assert.equal(poll().thinking, true);
      assert.equal(poll().hasDoneWord, false);
      step.innerText = ui.waiting;
      assert.equal(poll().state, "waiting_input");
      assert.equal(adapter.sendGate().code, "GEMINI_NEED_INPUT");
      content.innerText = "";
      step.innerText = ui.done;
      assert.equal(poll().state, "done");
      assert.equal(poll().latestStep, "completed");
      content.innerText = ui.waiting;
      assert.equal(poll().state, "done");
      assert.equal(poll().msgText, ui.waiting);
      const allow = el("button", { "aria-label": ui.allow });
      allow.addEventListener("click", () => assert.fail("unexpected permission grant"));
      body.appendChild(el("dialog", {}, "", [allow]));
      assert.equal(poll().state, "waiting_input");
      assert.equal(adapter.sendGate().code, "GEMINI_NEED_INPUT");
    });
  }
}

test("mode switcher recognizes Helium, Chinese element names, and Selected model prefix", () => {
  const { el, body, adapter } = page("zh-CN", "zh-CN");
  const mode = el("bard-mode-switcher", { "aria-label": "Selected model: Helium" }, "Heliumkeyboard_arrow_down");
  const box = el("div", { role: "textbox", "aria-label": "\u63cf\u8ff0\u60a8\u7684\u4efb\u52a1" });
  body.appendChild(el("input-area-v2", {}, "", [box, mode]));
  assert.equal(adapter.probeGeminiTab().mode, "Helium");
  mode.setAttribute("aria-label", "");
  mode.innerText = "\u6c26keyboard_arrow_down";
  assert.equal(adapter.probeGeminiTab().mode, "\u6c26");
  mode.innerText = "\u6c16";
  assert.equal(adapter.probeGeminiTab().isNeon, true);
});

test("minimized 0x0 viewport probe still collects non-hidden sidebar tier badges", () => {
  const { el, body, adapter } = page("en-US", "en-US");
  const badge = el("span", {}, "Pro");
  badge.getBoundingClientRect = () => ({ left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 });
  const hiddenBadge = el("span", { hidden: true }, "Ultra");
  const acctBtn = el("button", { "aria-label": "Google Account: user@example.com" }, "", [badge, hiddenBadge]);
  body.appendChild(el("aside", {}, "", [acctBtn]));
  body.appendChild(el("div", { role: "textbox", "aria-label": "Enter your task" }));
  const probe = adapter.probeGeminiTab();
  const texts = probe.planSignals.badgeCandidates.map((b) => b.text);
  assert.ok(texts.includes("Pro"), `expected Pro badge in 0x0 viewport, got ${JSON.stringify(texts)}`);
  assert.ok(!texts.includes("Ultra"), "hidden badge must still be ignored");
});
