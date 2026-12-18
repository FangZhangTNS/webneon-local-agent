import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { runInNewContext } from "node:vm";
import { transformSync } from "esbuild";
import * as jsx from "preact/jsx-runtime";
import katex from "katex";

function load(file, imports = {}, globals = {}) {
  const src = readFileSync(new URL(`./src/${file}`, import.meta.url), "utf8");
  const { code } = transformSync(src, { format: "cjs", loader: "tsx", jsx: "automatic", jsxImportSource: "preact" });
  const module = { exports: {} };
  runInNewContext(code, { module, exports: module.exports, require: key => imports[key], ...globals });
  return module.exports;
}

const i18n = load("i18n.ts", {}, { navigator: { language: "zh-CN" } });
test("desktop locale follows the WebView unless an explicit language is saved", () => {
  for (const tag of ["zh", "zh-Hans", "zh-CN", "ZH_cn", "zh-TW"]) {
    assert.equal(i18n.normalizeLang("auto", tag), "zh");
    assert.equal(i18n.normalizeLang("en", tag), "en");
  }
  for (const tag of ["en-US", "en-GB", "fr", "zhx", ""]) {
    assert.equal(i18n.normalizeLang("auto", tag), "en");
    assert.equal(i18n.normalizeLang("zh", tag), "zh");
  }
  assert.equal(i18n.normalizeLang(), "zh");
  assert.equal(i18n.displayLabel("zh", "needs_login"), "\u9700\u767b\u5f55");
  assert.equal(i18n.displayLabel("zh", "EXT_FUTURE_CODE"), "EXT_FUTURE_CODE");
  const failure = { code: "SUBMIT_UNKNOWN", message: "lost acknowledgement" };
  assert.equal(i18n.errorNotice("en", failure), failure.message);
  assert.match(i18n.errorNotice("zh", failure), /\u4e0d\u8981\u91cd\u53d1.*SUBMIT_UNKNOWN: lost acknowledgement/);
});

test("code controls follow UI language without translating code or changing escaping", () => {
  const { renderMarkdown } = load("markdown.ts", { "./i18n": i18n, katex });
  for (const end of ["", "\n``` "]) {
    const src = "```js\nconst s = '<b>Copy</b>';" + end;
    for (const lang of ["en", "zh"]) {
      const out = renderMarkdown(src, lang);
      assert.ok(out.includes(lang === "zh" ? 'title="\u590d\u5236\u4ee3\u7801">\u590d\u5236<' : 'title="Copy code">Copy<'));
      assert.ok(out.includes("&lt;b&gt;Copy&lt;/b&gt;"));
    }
  }
});

// Exercise the shipped components without opening a browser or touching a real account.
function fixture(lang, code, count = 2, overrides = {}) {
  const profiles = Array.from({ length: count }, (_, i) => ({ profileId: `p${i}`, connected: true, buildVerified: true }));
  const ready = code === "READY";
  const account = { id: "sample", profileId: "p0", enabled: true, status: ready ? "active" : "unverified",
    isNeon: ready, lastCheckedAt: ready ? "2026-01-01" : "", layout: ready ? "test" : "" };
  const pool = { profiles, policy: { activeAccountId: account.id }, accounts: [account], stats: { total: 1 } };
  const calls = [], copies = [], state = [], refs = [], storage = new Map();
  let cursor, effects;
  const window = { setInterval(fn) { this.tick = fn; }, clearInterval() {}, setTimeout, clearTimeout, confirm: () => false };
  const localStorage = { getItem: k => storage.get(k), setItem: (k, v) => storage.set(k, v) };
  const hooks = {
    useState(init) {
      const id = cursor++;
      if (!(id in state)) state[id] = init;
      return [state[id], value => { state[id] = value; }];
    },
    useRef(init) { return refs[cursor++] ??= { current: init }; },
    useEffect(cb) { effects.push(cb); },
  };
  async function api(method, path, body) {
    calls.push({ method, path, body });
    if (overrides[path]) return overrides[path](pool);
    if (path === "/api/bridge/ready?preset=review") {
      if (code === "SERVICE_OFFLINE") throw new Error("offline");
      return { ready, code, accountId: account.id, profileId: account.profileId };
    }
    if (path === "/api/accounts/webllm") return pool;
    if (path === "/api/ext/auth") return body?.action === "generate" ? { enabled: true, token: "fixture-value" } : { enabled: false };
    return { snapshot: pool, added: 0, updated: 0, results: [] };
  }
  const imports = { "preact/hooks": hooks, "preact/jsx-runtime": jsx, "../api": { api } };
  const navigator = { language: "en-US", clipboard: { writeText: text => copies.push(text) } };
  const globals = { AbortController, window, navigator, localStorage };
  imports["../i18n"] = i18n;
  imports["./HostSetup"] = load("views/HostSetup.tsx", imports, globals);
  const { AccountsView } = load("views/AccountsView.tsx", imports, globals);
  const prefs = { cliPath: "demo folder/bin/wla.exe", hostSkillDir: "demo folder/host-skills/webneon", extensionDir: "demo folder/extension" };
  function render(component = AccountsView, props = {}) {
    cursor = 0;
    effects = [];
    const nodes = [], text = [];
    function walk(v) {
      if (Array.isArray(v)) return v.forEach(walk);
      if (typeof v === "string") text.push(v);
      if (!v?.props) return;
      if (typeof v.type === "function") return walk(v.type(v.props));
      nodes.push(v);
      walk(v.props.children);
    }
    walk(component({ lang, prefs, extStatus: { connected: count > 0, profiles }, onRefreshGlobal() {}, onNotify() {}, ...props }));
    return { text: text.join(" "), nodes, button: name => nodes.find(n => n.type === "button" && n.props.children === name)?.props };
  }
  render();
  effects.forEach(cb => cb());
  function settings(activeTab) {
    state.length = 0;
    imports["../time"] = load("time.ts");
    const { SettingsView } = load("views/SettingsView.tsx", imports, globals);
    return render(SettingsView, { activeTab, themes: [] });
  }
  return { calls, copies, render, settings, window, prefs, posts: () => calls.filter(c => c.method === "POST") };
}

const settle = () => new Promise(resolve => setImmediate(resolve));
test("new extension token is copied once without rendering it in text", async () => {
  const f = fixture("en", "EXT_NOT_CONNECTED", 0);
  await settle();
  await f.render().button("Generate").onClick();
  const ui = f.render();
  assert.ok(!ui.text.includes("fixture-value"));
  assert.ok(ui.nodes.some(n => n.props.type === "password" && n.props.value === "fixture-value"));
  await ui.button("Copy once").onClick();
  assert.deepEqual(f.copies, ["fixture-value"]);
  assert.ok(!f.render().button("Copy once"));
  assert.equal(f.posts().length, 1);
});
for (const lang of ["en", "zh"]) {
  test(`${lang}: provider, MCP, plugins and language settings`, async () => {
    const f = fixture(lang, "EXT_NOT_CONNECTED", 0);
    await settle();
    const zh = lang === "zh";
    const runtime = f.settings("runtime");
    assert.ok(runtime.text.includes(zh ? "\u5916\u90e8\u6a21\u578b\u670d\u52a1" : "Outbound LLM Providers"));
    assert.ok(runtime.nodes.some(n => n.props.placeholder === (zh ? "\u670d\u52a1\u5668\u540d\u79f0" : "Server name")));
    assert.ok(f.settings("plugins").text.includes(zh ? "\u6307\u4ee4\u6a21\u677f" : "Prompt Templates"));
    assert.ok(f.settings("general").text.includes(zh ? "\u8ddf\u968f\u7cfb\u7edf" : "Follow system"));
    assert.equal(f.posts().length, 0);
  });
  test(`${lang}: setup is passive, host handoff, preview confirmation and collapse`, async () => {
    for (const code of ["EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "ACCOUNT_NOT_VERIFIED", "NO_PAID_ACCOUNT", "NO_HEALTHY_ACCOUNT", "ACCOUNT_AT_CAPACITY", "SERVICE_OFFLINE", "STORE_UNAVAILABLE"]) {
      const f = fixture(lang, code, code === "EXT_NOT_CONNECTED" ? 0 : 2);
      await settle();
      const { text } = f.render();
      for (const part of [code, "chrome://extensions", "manifest.json", f.prefs.extensionDir, lang === "en" ? "Awaiting verification" : "\u7b49\u5f85\u9a8c\u8bc1"]) assert.ok(text.includes(part), part);
      assert.equal(f.posts().length, 0);
    }
    const f = fixture(lang, "READY");
    await settle();
    const ui = f.render();
    assert.ok(!ui.text.includes("chrome://extensions"));
    await ui.button(lang === "en" ? "Copy setup instructions" : "\u590d\u5236\u4e3b Agent \u63a5\u5165\u6307\u4ee4").onClick();
    for (const field of [f.prefs.cliPath, f.prefs.hostSkillDir, "--dry-run", '--account "sample"', "references"]) assert.ok(f.copies[0].includes(field));
    assert.ok(!f.copies[0].includes("--self-test"));
    ui.button(lang === "en" ? "My local agent returned a read-only preview" : "\u6211\u5df2\u6536\u5230\u4e3b Agent \u7684\u53ea\u8bfb\u9884\u89c8").onClick();
    assert.ok(!f.render().text.includes("CLI"));
    f.render().button(lang === "en" ? "Show setup guide" : "\u5c55\u5f00\u5411\u5bfc").onClick();
    assert.ok(f.render().text.includes("chrome://extensions"));
    assert.equal(f.posts().length, 0);
  });
}

test("scans are scoped, empty results actionable, probes targeted, removal confirmed", async () => {
  const f = fixture("en", "ACCOUNT_NOT_VERIFIED");
  await settle();
  const ui = f.render();
  assert.ok(ui.button("Scan accounts").disabled);
  await ui.button("Scan all connected profiles").onClick();
  assert.equal(f.posts().length, 0);
  ui.nodes.find(n => n.props["aria-label"] === "Chrome profile").props.onChange({ currentTarget: { value: "p1" } });
  await f.render().button("Scan accounts").onClick();
  assert.equal(f.posts()[0].body.profileId, "p1");
  assert.match(f.render().text, /No accounts imported/);
  await f.render().button("Verify account").onClick();
  assert.equal(f.posts()[1].body.accountId, "sample");
  f.render().button("Remove").onClick();
  f.render().button("Cancel").onClick();
  assert.equal(f.posts().length, 2);
  f.render().button("Remove").onClick();
  await f.render().button("Confirm removal").onClick();
  assert.equal(f.posts()[2].path, "/api/accounts/webllm/delete");
  const single = fixture("en", "ACCOUNT_NOT_VERIFIED", 1);
  await settle();
  await single.render().button("Scan accounts").onClick();
  assert.equal(single.posts()[0].body.profileId, "p0");
});

test("a slow account refresh cannot overwrite a later scan result", async () => {
  const stale = Promise.withResolvers();
  let reads = 0, previous;
  const f = fixture("en", "ACCOUNT_NOT_VERIFIED", 1, {
    "/api/accounts/webllm":pool => ++reads === 1 ? pool : stale.promise,
    "/api/accounts/webllm/scan":pool => {
      previous = pool;
      return {added:0, updated:0, snapshot:{...pool,accounts:[{...pool.accounts[0],bindingError:"AUTH_USER_MISMATCH"}]}};
    },
  });
  await settle();
  f.window.tick();
  await f.render().button("Scan accounts").onClick();
  stale.resolve(previous);
  await settle();
  assert.match(f.render().text, /AUTH_USER_MISMATCH/);
});

function chatFixture(lang, overrides = {}) {
  const hooks = [], calls = [], streams = [], notices = [];
  let index, effects, tick, nodes, dirty;
  const props = {lang, visible:true, providersRevision:0, extConnected:true, onNotify:msg => notices.push(msg)};
  const model = {
    projects: [{id:"a",name:"A",defaultMode:"ssh"},{id:"b",name:"B",defaultMode:"sandbox"}],
    sessions: [{room:"a",actor:"dev",backend:"provider:old",key:"a:dev"}],
    providers: [],
  };
  const window = {setInterval(fn) { tick = fn; }, clearInterval() {}, clearTimeout, setTimeout};
  class EventSource {
    constructor(url) { this.url = url; streams.push(this); }
    close() { this.closed = true; }
  }
  const hooksApi = {
    useState(initial) {
      const i = index++;
      if (!(i in hooks)) hooks[i] = initial;
      return [hooks[i], value => {
        const next = typeof value === "function" ? value(hooks[i]) : value;
        if (next !== hooks[i]) dirty = true;
        hooks[i] = next;
      }];
    },
    useRef(initial) { return hooks[index++] ??= {current:initial}; },
    useEffect(fn, deps) {
      const i = index++, prev = hooks[i];
      if (!prev || deps.some((v, j) => v !== prev.deps[j])) effects.push(() => {
        prev?.cleanup?.();
        hooks[i] = {deps, cleanup:fn()};
      });
    },
  };
  async function api(method, path, body, opts) {
    calls.push({method, path, body, opts});
    const url = new URL(path, "http://fixture.invalid");
    if (overrides[url.pathname]) return overrides[url.pathname](model, body);
    if (path === "/api/projects") return method === "GET" ? {activeProjectId:"a", projects:model.projects} : model.projects[1];
    if (path === "/api/dialog/pick") return {path:"B"};
    if (path === "/api/direct/sessions") return {sessions:model.sessions.slice()};
    if (path === "/api/providers") return {providers:model.providers.slice()};
    if (url.pathname === "/api/direct/history") {
      const {room,actor} = Object.fromEntries(url.searchParams);
      return {session:model.sessions.find(s => s.actor === actor && s.room === room) || {room,actor}, messages:[]};
    }
    return {};
  }
  const {ChatView} = load("views/ChatView.tsx", {
    "preact/hooks":hooksApi, "preact/jsx-runtime":jsx, "../i18n":i18n,
    "../api":{api,withTokenURL:path => path}, "../time":load("time.ts"), "../markdown":{renderMarkdown:s => s},
  }, {window,EventSource,URLSearchParams,AbortController});
  async function render(changes = {}) {
    Object.assign(props, changes);
    for (let i=0; i<12; i++) {
      index = 0; effects = []; nodes = []; dirty = false;
      function walk(n) {
        if (Array.isArray(n)) return n.forEach(walk);
        if (!n?.props) return;
        nodes.push(n);
        walk(n.props.children);
      }
      walk(ChatView(props));
      effects.forEach(run => run());
      await settle();
      if (!dirty) return;
    }
    assert.fail("chat did not settle");
  }
  const find = (type, predicate = () => true) => nodes.find(n => n.type === type && predicate(n.props))?.props;
  return {model, calls, notices, streams, render, find, tick:() => tick(),
    select:id => find("select").onChange({target:{value:id}}),
    async send(text) {
      find("textarea").onInput({target:{value:text}});
      await render();
      return find("button", p => String(p.children).includes("↵")).onClick();
    },
    sends:() => calls.filter(c => c.path === "/api/direct/send").map(c => c.body),
  };
}

for (const lang of ["en", "zh"]) {
  test(`${lang}: session polling, pending selection and stale events cannot redirect the first send in an empty project`, async () => {
    const pending = Promise.withResolvers();
    const f = chatFixture(lang, {"/api/projects/use":() => pending.promise});
    await f.render();
    const old = f.streams.at(-1);
    assert.match(old.url, /room=a&actor=dev/);
    f.select("b");
    await f.send("pending");
    assert.equal(f.sends().length, 0);
    pending.resolve({id:"b"});
    await settle();
    await f.render();
    assert.equal(old.closed, true);
    old.onmessage({data:JSON.stringify({type:"session",session:f.model.sessions[0]})});
    await f.tick();
    await f.render();
    assert.equal(f.find("select").value, "b");
    await f.send("new task");
    const [sent] = f.sends();
    assert.equal(sent.room, "b");
    assert.equal(sent.actor, "web-gemini");
    assert.equal(sent.mode, "sandbox");
    assert.equal(sent.backend, undefined);
  });

  test(`${lang}: help in an empty sandbox project preserves its first send mode`, async () => {
    const f = chatFixture(lang, {"/api/direct/command":() => ({localOnly:true, output:"help"})});
    await f.render();
    await f.select("b");
    await f.render();
    await f.send("/help");
    await f.render();
    await f.send("new task");
    assert.equal(f.sends().length, 1);
    assert.equal(f.sends()[0].room, "b");
    assert.equal(f.sends()[0].mode, "sandbox");
  });

  test(`${lang}: rename follows the returned session for history, events and the next message`, async () => {
    const f = chatFixture(lang, {"/api/direct/command":model => {
      const session = {...model.sessions[0],actor:"reviewer",key:"a:reviewer"};
      model.sessions = [session];
      return {session};
    }});
    await f.render();
    const before = f.calls.length;
    await f.send("/rename reviewer");
    await f.render();
    assert.match(f.streams.at(-1).url, /room=a&actor=reviewer/);
    assert.ok(!f.calls.slice(before).some(c => c.path.includes("actor=dev")));
    await f.send("continue");
    assert.equal(f.sends()[0].actor, "reviewer");
    assert.equal(f.sends()[0].backend, "provider:old");
  });
}

test("active project loads after global sessions; adding a project clears the previous actor", async () => {
  const initial = Promise.withResolvers();
  const f = chatFixture("en", {"/api/projects":(model, body) => body ? {id:"c",name:"C",defaultMode:"ssh"} : initial.promise});
  await f.render();
  assert.equal(f.streams.length, 0);
  initial.resolve({activeProjectId:"b",projects:f.model.projects});
  await settle();
  await f.render();
  assert.equal(f.streams.length, 0);
  f.select("a");
  await settle();
  await f.render();
  assert.match(f.streams.at(-1).url, /room=a&actor=dev/);
  await f.find("button", p => p.children === "+ Project").onClick();
  await f.render();
  await f.send("new project");
  assert.equal(f.sends()[0].room, "c");
  assert.equal(f.sends()[0].actor, "web-gemini");
});

test("a delayed rename cannot take selection back from another project", async () => {
  const pending = Promise.withResolvers();
  const f = chatFixture("en", {"/api/direct/command":() => pending.promise});
  await f.render();
  const command = f.send("/rename reviewer");
  await settle();
  f.select("b");
  await settle();
  await f.render();
  pending.resolve({session:{actor:"reviewer",room:"a"}});
  await command;
  await f.render();
  await f.send("stay here");
  assert.equal(f.sends()[0].room, "b");
  assert.equal(f.sends()[0].actor, "web-gemini");
});

test("provider changes refresh visible chat, including tab return and out-of-order responses", async () => {
  const stale = Promise.withResolvers();
  let count = 0;
  const f = chatFixture("en", {"/api/providers":model => ++count === 1 ? stale.promise : {providers:model.providers}});
  await f.render();
  await f.render({visible:false});
  f.model.providers = [{id:"new",enabled:true}];
  await f.render({visible:true});
  const option = id => f.find("option", p => p.value === `provider:${id}`);
  assert.ok(option("new"));
  stale.resolve({providers:[{id:"stale",enabled:true}]});
  await settle();
  await f.render();
  assert.ok(!option("stale") && option("new"));
  f.model.providers = [];
  await f.render({providersRevision:1});
  assert.ok(!option("new"));
  assert.equal(option("old").disabled, true);
  assert.ok(f.find("option", p => p.value === "webllm"));
});
