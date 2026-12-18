import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export const contractsSource = fs.readFileSync(path.join(__dirname, "dom_contracts.js"), "utf8");
export const adapterSource = fs.readFileSync(path.join(__dirname, "dom_adapter.js"), "utf8");
export const bgSource = fs.readFileSync(path.join(__dirname, "background.js"), "utf8");
export const pageHookSource = fs.readFileSync(path.join(__dirname, "page_hook.js"), "utf8");
export const popupSource = fs.readFileSync(path.join(__dirname, "popup.js"), "utf8");
export const manifestJSON = JSON.parse(
  fs.readFileSync(path.join(__dirname, "manifest.json"), "utf8")
);

export class MockDataTransfer {
  constructor() {
    this._files = [];
    this.items = {
      add: (f) => this._files.push(f),
    };
  }
  get files() {
    return this._files;
  }
}

export class MockFile {
  constructor(parts, name, opts = {}) {
    this.parts = parts;
    this.name = name;
    this.type = opts.type || "";
  }
}

export class MockEvent {
  constructor(type, opts = {}) {
    this.type = type;
    Object.assign(this, opts);
  }
}

export class MockKeyboardEvent {
  constructor(type, opts = {}) {
    this.type = type;
    this.opts = opts;
    Object.assign(this, opts);
  }
}

/**
 * Shared lightweight DOM simulator with Shadow DOM, CSS selector matching,
 * document order comparison, click/paste/drop events, and blob/fetch hooks.
 */
export function createMockDOM({
  url,
  pathname,
  fetchImpl,
  onWindowOpen,
  execCommandInsert = true,
  withOverlayContainer = false,
} = {}) {
  const effectiveUrl =
    url || `https://gemini.google.com${pathname || "/u/0/app"}`;
  const parsedUrl = new URL(effectiveUrl);

  class MockNode {
    constructor(tag, attrs = {}, text = "") {
      this.nodeType = 1;
      this.tagName = tag.toUpperCase();
      this.attrs = new Map();
      for (const [k, v] of Object.entries(attrs)) {
        if (v !== undefined && v !== null) this.attrs.set(k.toLowerCase(), String(v));
      }
      this.children = [];
      this.childNodes = [];
      this.parentElement = null;
      this.shadowRoot = null;
      this._text = text;
      this._listeners = new Map();
      this.hidden = false;
      this.disabled = false;
      this.style = {};
      this.files = null;
      this.value = attrs.value !== undefined ? String(attrs.value) : "";
      this.naturalWidth = attrs.naturalWidth || 0;
      this.naturalHeight = attrs.naturalHeight || 0;
    }
    get className() {
      return this.attrs.get("class") || "";
    }
    set className(v) {
      this.attrs.set("class", String(v));
    }
    get id() {
      return this.attrs.get("id") || "";
    }
    get href() {
      return this.attrs.get("href") || "";
    }
    set href(v) {
      this.attrs.set("href", String(v));
    }
    get src() {
      return this.attrs.get("src") || "";
    }
    set src(v) {
      this.attrs.set("src", String(v));
    }
    get alt() {
      return this.attrs.get("alt") || "";
    }
    get innerText() {
      const childText = this.children.map((c) => c.innerText).filter(Boolean).join("\n");
      return [this._text, childText].filter(Boolean).join("\n");
    }
    set innerText(v) {
      this._text = String(v || "");
      this.children = [];
      this.childNodes = [];
    }
    get textContent() {
      return this.innerText;
    }
    set textContent(v) {
      this._text = String(v || "");
    }
    set innerHTML(v) {
      if (v === "") {
        this._text = "";
        this.children = [];
        this.childNodes = [];
      }
    }
    getAttribute(k) {
      const key = String(k).toLowerCase();
      return this.attrs.has(key) ? this.attrs.get(key) : null;
    }
    hasAttribute(k) {
      return this.attrs.has(String(k).toLowerCase());
    }
    setAttribute(k, v) {
      this.attrs.set(String(k).toLowerCase(), String(v));
    }
    appendChild(child) {
      child.parentElement = this;
      this.children.push(child);
      this.childNodes.push(child);
      return child;
    }
    attachShadow() {
      const sr = new MockNode("#shadow-root");
      sr.host = this;
      this.shadowRoot = sr;
      return sr;
    }
    addEventListener(type, fn) {
      if (!this._listeners.has(type)) this._listeners.set(type, []);
      this._listeners.get(type).push(fn);
    }
    dispatchEvent(ev) {
      for (const fn of this._listeners.get(ev.type) || []) {
        fn(ev);
      }
      return true;
    }
    click() {
      this.dispatchEvent({ type: "click", target: this, currentTarget: this });
    }
    focus() {}
    contains(target) {
      if (this === target) return true;
      for (const c of this.children) {
        if (c.contains(target)) return true;
      }
      if (this.shadowRoot && this.shadowRoot.contains(target)) return true;
      return false;
    }
    compareDocumentPosition(other) {
      if (!other || this === other) return 0;
      const flat = [];
      const walk = (n) => {
        flat.push(n);
        for (const c of n.children) walk(c);
      };
      walk(docRoot);
      const a = flat.indexOf(this);
      const b = flat.indexOf(other);
      if (a < 0 || b < 0) return 1;
      return b > a ? 4 : 2;
    }
    matchesSimple(part) {
      if (part === "*") return true;
      let rest = part.trim();
      const tagMatch = rest.match(/^[a-z0-9-]+/i);
      if (tagMatch) {
        if (this.tagName.toLowerCase() !== tagMatch[0].toLowerCase()) return false;
        rest = rest.slice(tagMatch[0].length);
      }
      while (rest.length > 0) {
        if (rest.startsWith(".")) {
          const m = rest.match(/^\.([a-z0-9_-]+)/i);
          if (!m) return false;
          const classes = this.className.split(/\s+/).filter(Boolean);
          if (!classes.includes(m[1])) return false;
          rest = rest.slice(m[0].length);
        } else if (rest.startsWith("[")) {
          const end = rest.indexOf("]");
          if (end < 0) return false;
          const expr = rest.slice(1, end).trim();
          rest = rest.slice(end + 1);
          const am = expr.match(
            /^([a-z0-9_-]+)\s*([*^$]?=)?\s*(?:["']([^"']*)["']|([^\s"']+))?$/i
          );
          if (!am) return false;
          const [, attrName, op, qVal, bareVal] = am;
          const actual = this.getAttribute(attrName);
          if (!op) {
            if (actual === null) return false;
          } else {
            const expected = qVal !== undefined ? qVal : bareVal || "";
            if (actual === null) return false;
            if (op === "=" && actual !== expected) return false;
            if (op === "*=" && !actual.includes(expected)) return false;
            if (op === "^=" && !actual.startsWith(expected)) return false;
            if (op === "$=" && !actual.endsWith(expected)) return false;
          }
        } else {
          return false;
        }
      }
      return true;
    }
    matchesSelectorChain(chain) {
      const parts = [];
      let curPart = "";
      let inBracket = 0;
      for (const ch of chain.trim()) {
        if (ch === "[") inBracket++;
        else if (ch === "]" && inBracket > 0) inBracket--;
        if (/\s/.test(ch) && inBracket === 0) {
          if (curPart) {
            parts.push(curPart);
            curPart = "";
          }
        } else {
          curPart += ch;
        }
      }
      if (curPart) parts.push(curPart);
      if (!parts.length) return false;
      if (!this.matchesSimple(parts[parts.length - 1])) return false;
      let cur = this.parentElement;
      for (let i = parts.length - 2; i >= 0; i--) {
        let matched = false;
        while (cur) {
          if (cur.matchesSimple(parts[i])) {
            matched = true;
            cur = cur.parentElement;
            break;
          }
          cur = cur.parentElement;
        }
        if (!matched) return false;
      }
      return true;
    }
    matches(selector) {
      return selector
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean)
        .some((s) => this.matchesSelectorChain(s));
    }
    closest(selector) {
      let cur = this;
      while (cur) {
        if (cur.matches && cur.matches(selector)) return cur;
        cur = cur.parentElement;
      }
      return null;
    }
    querySelectorAll(selector) {
      const out = [];
      const walk = (node) => {
        for (const c of node.children) {
          if (c.matches(selector)) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    }
    querySelector(selector) {
      return this.querySelectorAll(selector)[0] || null;
    }
    getBoundingClientRect() {
      return { width: 100, height: 32, top: 0, left: 0 };
    }
  }

  class MockAnchorElement extends MockNode {
    constructor(attrs = {}, text = "") {
      super("a", attrs, text);
    }
  }
  MockAnchorElement.prototype.click = function () {
    MockNode.prototype.click.call(this);
  };

  const docRoot = new MockNode("html");
  const body = new MockNode("body");
  docRoot.appendChild(body);
  let overlayContainer = null;
  if (withOverlayContainer) {
    overlayContainer = new MockNode("div", { class: "cdk-overlay-container" });
    body.appendChild(overlayContainer);
  }

  const el = (tag, attrs = {}, text = "", children = []) => {
    const n =
      tag.toLowerCase() === "a"
        ? new MockAnchorElement(attrs, text)
        : new MockNode(tag, attrs, text);
    for (const c of children) n.appendChild(c);
    return n;
  };

  const loc = {
    href: effectiveUrl,
    pathname: parsedUrl.pathname,
    hostname: parsedUrl.hostname,
    search: parsedUrl.search,
  };

  const RT_KEY = Symbol.for("wla.rt.v1");
  const rtInit = Object.assign(Object.create(null), {
    fetchLog: [],
    stats: { rafNative: 1 },
    hookInstalled: true,
    realVisibilityState: () => "hidden",
  });
  const windowObj = {
    open: onWindowOpen || (() => null),
    location: loc,
    addEventListener: () => {},
    requestAnimationFrame: () => 1,
    cancelAnimationFrame: () => {},
    fetch: fetchImpl || (async () => ({ ok: false, status: 404, headers: { get: () => "" }, arrayBuffer: async () => new ArrayBuffer(0) })),
    getComputedStyle: (node) => ({
      display: node.style.display || "block",
      visibility: node.style.visibility || "visible",
      opacity: node.style.opacity || "1",
    }),
  };
  Object.defineProperty(windowObj, RT_KEY, {
    value: rtInit,
    writable: false,
    enumerable: false,
    configurable: true,
  });

  const documentObj = {
    documentElement: docRoot,
    body,
    location: loc,
    defaultView: windowObj,
    title: "WebLLM",
    visibilityState: "visible",
    querySelectorAll: (sel) => docRoot.querySelectorAll(sel),
    querySelector: (sel) => docRoot.querySelector(sel),
    getElementById: (id) => docRoot.querySelectorAll("*").find((n) => n.id === id) || null,
    createElement: (tag) => el(tag),
    dispatchEvent: () => true,
    execCommand: (cmd, _ui, val) => {
      if (!execCommandInsert) return false;
      const rt = windowObj[RT_KEY];
      const box =
        rt && rt.contracts && typeof rt.contracts.queryContract === "function"
          ? rt.contracts.queryContract("composer.textbox", documentObj)
          : docRoot.querySelector('[role="textbox"]');
      if (cmd === "insertText" && box) {
        const normalized = String(val || "").replace(/\r\n?/g, "\n").replace(/[ \t]+/g, " ");
        if (box.tagName === "TEXTAREA" || box.tagName === "INPUT") {
          box.value = normalized;
        } else {
          box.innerText = normalized;
        }
      }
      return true;
    },
  };

  const objectUrls = new Map();
  let nextBlobId = 1;
  const mockURL = class extends URL {
    static createObjectURL(blob) {
      const u = `blob:https://gemini.google.com/mock-${nextBlobId++}`;
      objectUrls.set(u, blob);
      return u;
    }
    static revokeObjectURL(u) {
      objectUrls.delete(u);
    }
  };

  const defaultFetch = async (u) => {
    if (objectUrls.has(u)) {
      const b = objectUrls.get(u);
      return {
        ok: true,
        status: 200,
        headers: {
          get: (k) =>
            k.toLowerCase() === "content-type" ? b.type || "application/octet-stream" : "",
        },
        arrayBuffer: () => b.arrayBuffer(),
      };
    }
    return {
      ok: false,
      status: 404,
      headers: { get: () => "" },
      arrayBuffer: async () => new ArrayBuffer(0),
    };
  };

  return {
    docRoot,
    body,
    overlayContainer,
    el,
    windowObj,
    documentObj,
    MockAnchorElement,
    mockURL,
    fetchImpl: fetchImpl || defaultFetch,
  };
}

/**
 * Mounts dom_contracts.js and dom_adapter.js directly in a MAIN-world VM sandbox.
 * Eliminates fragile source-text slicing of background.js.
 */
export function mountPageRuntime(domEnv, { immediateTimers = false, chromeLanguage } = {}) {
  const sandbox = {
    window: domEnv.windowObj,
    globalThis: domEnv.windowObj,
    document: domEnv.documentObj,
    location: domEnv.windowObj.location,
    HTMLAnchorElement: domEnv.MockAnchorElement,
    URL: domEnv.mockURL,
    Blob,
    TextEncoder,
    Uint8Array,
    btoa,
    atob,
    Set,
    Map,
    Symbol,
    Object,
    Array,
    Date,
    Promise,
    RegExp,
    parseFloat,
    DataTransfer: MockDataTransfer,
    File: MockFile,
    Event: MockEvent,
    InputEvent: MockEvent,
    ClipboardEvent: MockEvent,
    DragEvent: MockEvent,
    KeyboardEvent: MockKeyboardEvent,
    fetch: domEnv.fetchImpl,
    setTimeout: immediateTimers
      ? (fn) => {
          fn();
          return 0;
        }
      : setTimeout,
    clearTimeout: immediateTimers ? () => {} : clearTimeout,
  };

  if (chromeLanguage) {
    sandbox.navigator = sandbox.window.navigator = { language: chromeLanguage, languages: [chromeLanguage] };
    sandbox.chrome = sandbox.window.chrome = { i18n: { getUILanguage: () => chromeLanguage } };
  }
  const ctx = vm.createContext(sandbox);
  vm.runInContext(contractsSource, ctx);
  vm.runInContext(adapterSource, ctx);

  const rt = domEnv.windowObj[Symbol.for("wla.rt.v1")];
  return {
    ctx,
    sandbox,
    runtime: rt,
    contracts: rt ? rt.contracts : null,
    adapter: rt ? rt.domAdapter : null,
  };
}

/**
 * Creates a full Chrome MV3 background.js VM test harness with mock chrome.* APIs,
 * WebSocket capture, and MAIN-world script injection wired to a MockDOM page context.
 */
export function createChromeBgEnv({
  domEnv,
  localStorageData = { port: 17325 },
  sessionData = {
    workerWindowIds: [10],
    slots: {
      slot1: { tabId: 101, windowId: 10, authUser: 1, createdAt: 1 },
    },
  },
  tabUrl = "https://gemini.google.com/u/1/app",
  mockExecuteScript = null,
  wsConnects = true,
} = {}) {
  const sentFrames = [];
  const wsUrls = [];
  const wsInstances = [];
  const localStore = { ...localStorageData };
  const sessionStore = {
    ...(sessionData.wla_worker_pending_v1 ? {wla_worker_pending_v1:structuredClone(sessionData.wla_worker_pending_v1)} : {}),
    workerWindowIds: [...(sessionData.workerWindowIds || [])],
    slots: JSON.parse(JSON.stringify(sessionData.slots || {})),
    warmPool: JSON.parse(JSON.stringify(sessionData.warmPool || [])),
  };

  let fileInjectionCount = 0;
  let injectedFilesLog = [];
  let injectedWorldsLog = [];
  let execScriptCount = 0;
  let messageHandler = null;
  const webReqListeners = {
    onBeforeRequest: [],
    onCompleted: [],
    onErrorOccurred: [],
  };
  const tabRemovedListeners = [];
  const tabUpdatedListeners = [];

  let pageCtx = null;
  if (domEnv) {
    pageCtx = vm.createContext({
      window: domEnv.windowObj,
      globalThis: domEnv.windowObj,
      document: domEnv.documentObj,
      location: domEnv.windowObj.location,
      HTMLAnchorElement: domEnv.MockAnchorElement,
      URL: domEnv.mockURL,
      Blob,
      TextEncoder,
      Uint8Array,
      btoa,
      atob,
      Set,
      Map,
      Symbol,
      Object,
      Array,
      Date,
      Promise,
      RegExp,
      parseFloat,
      Document: { prototype: { addEventListener: () => {} } },
      Window: { prototype: { addEventListener: () => {} } },
      performance: { now: () => 1 },
      DataTransfer: MockDataTransfer,
      File: MockFile,
      Event: MockEvent,
      InputEvent: MockEvent,
      ClipboardEvent: MockEvent,
      DragEvent: MockEvent,
      KeyboardEvent: MockKeyboardEvent,
      fetch: domEnv.fetchImpl,
      setTimeout,
      clearTimeout,
    });
  }

  const defaultExecuteScript = async (details) => {
    execScriptCount++;
    if (details.files && Array.isArray(details.files)) {
      fileInjectionCount++;
      injectedFilesLog.push([...details.files]);
      injectedWorldsLog.push(details.world || "ISOLATED");
      if (pageCtx) {
        for (const f of details.files) {
          if (f === "page_hook.js") vm.runInContext(pageHookSource, pageCtx);
          else if (f === "dom_contracts.js") vm.runInContext(contractsSource, pageCtx);
          else if (f === "dom_adapter.js") vm.runInContext(adapterSource, pageCtx);
        }
      }
      return [{ result: undefined }];
    }
    if (typeof details.func === "function" && pageCtx) {
      const fnInPage = vm.runInContext(`(${details.func.toString()})`, pageCtx);
      const result = await fnInPage(...(details.args || []));
      return [{ result }];
    }
    return [{ result: null }];
  };

  const chromeMock = {
    runtime: {
      id: "test-ext-mv3",
      getManifest: () => ({ version: manifestJSON.version }),
      onMessage: {
        addListener: (fn) => {
          messageHandler = fn;
        },
      },
      onInstalled: { addListener: () => {} },
      onStartup: { addListener: () => {} },
    },
    alarms: {
      get: async () => ({ name: "wla_ws_reconnect" }),
      create: async () => {},
      onAlarm: { addListener: () => {} },
    },
    storage: {
      local: {
        get: async (keys) => {
          if (!keys) return { ...localStore };
          const arr = Array.isArray(keys) ? keys : [keys];
          const out = {};
          for (const k of arr) {
            if (Object.prototype.hasOwnProperty.call(localStore, k)) {
              out[k] = structuredClone(localStore[k]);
            }
          }
          return out;
        },
        set: async (obj) => {
          Object.assign(localStore, structuredClone(obj));
        },
        remove: async (keys) => {
          const arr = Array.isArray(keys) ? keys : [keys];
          for (const k of arr) delete localStore[k];
        },
      },
      session: {
        get: async () => structuredClone(sessionStore),
        set: async (obj) => {
          Object.assign(sessionStore, structuredClone(obj));
        },
        remove: async key => { delete sessionStore[key]; },
      },
    },
    windows: {
      get: async (id) => ({ id, state: "minimized", focused: false }),
      create: async () => ({ id: 99, tabs: [{ id: 999 }] }),
      remove: async () => {},
    },
    tabs: {
      onUpdated: {
        addListener: (fn) => {
          tabUpdatedListeners.push(fn);
        },
      },
      onRemoved: {
        addListener: (fn) => {
          tabRemovedListeners.push(fn);
        },
      },
      get: async (id) => ({ id, windowId: 10, status: "complete", url: tabUrl }),
      remove: async () => {},
      update: async (id) => ({ id, windowId: 10, status: "complete", url: tabUrl }),
    },
    webRequest: {
      onBeforeRequest: {
        addListener: (fn) => {
          webReqListeners.onBeforeRequest.push(fn);
        },
      },
      onCompleted: {
        addListener: (fn) => {
          webReqListeners.onCompleted.push(fn);
        },
      },
      onErrorOccurred: {
        addListener: (fn) => {
          webReqListeners.onErrorOccurred.push(fn);
        },
      },
    },
    scripting: {
      executeScript: mockExecuteScript || defaultExecuteScript,
    },
  };

  class MockWS {
    static OPEN = 1;
    static CONNECTING = 0;
    constructor(u) {
      wsUrls.push(u);
      wsInstances.push(this);
      this.url = u;
      this.readyState = wsConnects ? 1 : 3;
      if (wsConnects) {
        setTimeout(() => {
          if (typeof this.onopen === "function") this.onopen();
        }, 0);
      }
    }
    send(raw) {
      sentFrames.push(JSON.parse(raw));
    }
    close(code = 1000, reason = "") {
      this.readyState = 3;
      if (typeof this.onclose === "function") {
        this.onclose({ code, reason });
      }
    }
    emitClose(code, reason = "") {
      this.readyState = 3;
      if (typeof this.onclose === "function") {
        this.onclose({ code, reason });
      }
    }
    emitMessage(obj) {
      if (typeof this.onmessage === "function") {
        this.onmessage({ data: typeof obj === "string" ? obj : JSON.stringify(obj) });
      }
    }
  }

  const bgCtx = vm.createContext({
    chrome: chromeMock,
    crypto: globalThis.crypto,
    WebSocket: MockWS,
    URL,
    Set,
    Map,
    Date,
    setTimeout,
    clearTimeout,
    setInterval: () => 0,
    clearInterval: () => {},
  });
  vm.runInContext(bgSource, bgCtx);

  const sendMessage = (req) =>
    new Promise((resolve) => {
      messageHandler(req, {}, resolve);
    });

  return {
    bgCtx,
    pageCtx,
    chromeMock,
    localStore,
    sessionStore,
    sentFrames,
    wsUrls,
    wsInstances,
    sendMessage,
    emitWebRequestStart: (details) => {
      for (const fn of webReqListeners.onBeforeRequest) fn(details);
    },
    emitWebRequestCompleted: (details) => {
      for (const fn of webReqListeners.onCompleted) fn(details);
    },
    emitWebRequestError: (details) => {
      for (const fn of webReqListeners.onErrorOccurred) fn(details);
    },
    emitTabRemoved: (tabId) => {
      for (const fn of tabRemovedListeners) fn(tabId);
    },
    emitTabUpdated: (tabId, changeInfo, tab) => {
      for (const fn of tabUpdatedListeners) fn(tabId, changeInfo, tab);
    },
    getFileInjectionCount: () => fileInjectionCount,
    getInjectedFilesLog: () => injectedFilesLog,
    getInjectedWorldsLog: () => injectedWorldsLog,
    getExecScriptCount: () => execScriptCount,
  };
}
