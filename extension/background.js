// WebNeon Chrome MV3 Bridge Service Worker
// Connects directly via WebSocket to local WebNeon Stage (ws://127.0.0.1:17325/ws).
// Zero CDP, zero Chrome Profile access, zero cookie extraction, zero focus stealing.

const DEFAULT_PORT = 17325;
const DEFAULT_GEMINI_URL = "https://gemini.google.com/app";
const ADAPTER_VERSION = "2026.12.v1";
const ADAPTER_NOT_READY_SENTINEL = "__WLA_ADAPTER_NOT_READY__";
const DEFAULT_MAX_SLOTS_PER_ACCOUNT = 4;
const MAX_SLOTS_PER_PROFILE_CAP = 32;
const IDLE_EPHEMERAL_EVICT_MS = 2 * 60 * 1000;
const STALE_REVIEW_EVICT_MS = 30 * 60 * 1000;
const PING_INTERVAL_MS = 20000;
const WS_ACTIVITY_TIMEOUT_MS = 55000;
const ACCOUNT_DISCOVER_DEBOUNCE_MS = 3000;
const ACCOUNT_DISCOVER_COOLDOWN_MS = 60000;
const MAX_CONSECUTIVE_EMPTY_SLOTS = 2;
const RECONNECT_ALARM = "wla_ws_reconnect";
const WS_CLOSE_AUTH_FAILED = 4001;
const ACTIVE_REQ_STALE_MS = 30 * 60 * 1000;
const WS_CONNECT_STALE_MS = 15000;
const RPC_URL_RE = /StreamGenerate|batchexecute|BardFrontendService/i;
const VALID_PROFILE_ID_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]{1,47}$/;

let cachedProfileId = "";
let cachedInstanceId = "";

async function getOrCreateInstanceId() {
  if (cachedInstanceId) return cachedInstanceId;
  try {
    const res = await chrome.storage.local.get(["instanceId"]);
    if (res && typeof res.instanceId === "string" && res.instanceId.trim()) {
      cachedInstanceId = res.instanceId.trim();
      return cachedInstanceId;
    }
  } catch (_) {}
  let rand = "";
  try {
    if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
      rand = crypto.randomUUID().replace(/-/g, "").slice(0, 12);
    }
  } catch (_) {}
  if (!rand) {
    rand = `${Date.now().toString(36)}${Math.random().toString(36).slice(2, 8)}`.slice(0, 12);
  }
  cachedInstanceId = rand;
  try {
    await chrome.storage.local.set({ instanceId: rand });
  } catch (_) {}
  return cachedInstanceId;
}

function normalizeProfileId(raw) {
  const s = String(raw || "").trim();
  if (!s || /^default$/i.test(s)) return "";
  return VALID_PROFILE_ID_RE.test(s) ? s : "";
}

function extractWlaProfileFromUrl(rawUrl) {
  if (!rawUrl || typeof rawUrl !== "string") return "";
  try {
    const u = new URL(rawUrl);
    const direct = normalizeProfileId(u.searchParams.get("wla_profile"));
    if (direct) return direct;
    const cont = u.searchParams.get("continue");
    if (cont) {
      const cu = new URL(cont);
      return normalizeProfileId(cu.searchParams.get("wla_profile"));
    }
  } catch (_) {}
  return "";
}

// Passive read-only webRequest tracker keyed by tabId -> Map<requestId, {startedAt, url}>.
// Replaces in-page window.fetch wrapping so page JS prototypes remain untouched.
const tabActiveRequests = new Map();
const tabRequestLogCounts = new Map();
const turnRequests = new Map();

function trackTabRequestStart(tabId, requestId, url) {
  const path = String(url || '').split(/[?#]/, 1)[0];
  if (typeof tabId !== "number" || tabId < 0 || !requestId || !RPC_URL_RE.test(path)) {
    return;
  }
  const now = Date.now();
  let reqMap = tabActiveRequests.get(tabId);
  if (!reqMap) {
    reqMap = new Map();
    tabActiveRequests.set(tabId, reqMap);
  }
  for (const [id, rec] of reqMap.entries()) {
    if (!rec || now - rec.startedAt > ACTIVE_REQ_STALE_MS) {
      reqMap.delete(id);
    }
  }
  const generating = /StreamGenerate/i.test(path);
  reqMap.set(String(requestId), { startedAt: now, generating });
  const turn = turnRequests.get(tabId);
  if (turn) {
    if (generating) turn.generationRequest = true;
    else if (/batchexecute/i.test(path)) turn.batchRequests++;
  }
  tabRequestLogCounts.set(tabId, (tabRequestLogCounts.get(tabId) || 0) + 1);
}

function trackTabRequestEnd(tabId, requestId) {
  if (typeof tabId !== "number" || tabId < 0 || !requestId) return;
  const reqMap = tabActiveRequests.get(tabId);
  if (!reqMap) return;
  reqMap.delete(String(requestId));
  if (reqMap.size === 0) {
    tabActiveRequests.delete(tabId);
  }
}

function clearTabRequestStats(tabId) {
  if (typeof tabId !== "number" || tabId < 0) return;
  tabActiveRequests.delete(tabId);
  tabRequestLogCounts.delete(tabId);
  turnRequests.delete(tabId);
}

function recordTurnRequests(info, evidence) {
  const turn = turnRequests.get(info.tabId);
  if (!turn || turn.generation !== info.generation) return;
  evidence.generationRequest = turn.generationRequest;
  evidence.batchRequests = turn.batchRequests;
}

function getTabActiveRequestCount(tabId, generationOnly = false) {
  if (typeof tabId !== "number" || tabId < 0) return 0;
  const reqMap = tabActiveRequests.get(tabId);
  if (!reqMap) return 0;
  const now = Date.now();
  for (const [id, rec] of reqMap.entries()) {
    if (!rec || now - rec.startedAt > ACTIVE_REQ_STALE_MS) {
      reqMap.delete(id);
    }
  }
  if (reqMap.size === 0) {
    tabActiveRequests.delete(tabId);
    return 0;
  }
  return generationOnly ? [...reqMap.values()].filter((rec) => rec.generating).length : reqMap.size;
}

if (typeof chrome !== "undefined" && chrome.webRequest) {
  const filter = { urls: ["https://gemini.google.com/*"] };
  if (chrome.webRequest.onBeforeRequest && typeof chrome.webRequest.onBeforeRequest.addListener === "function") {
    chrome.webRequest.onBeforeRequest.addListener(
      (details) => {
        if (details) trackTabRequestStart(details.tabId, details.requestId, details.url);
      },
      filter
    );
  }
  if (chrome.webRequest.onCompleted && typeof chrome.webRequest.onCompleted.addListener === "function") {
    chrome.webRequest.onCompleted.addListener(
      (details) => {
        if (details) trackTabRequestEnd(details.tabId, details.requestId);
      },
      filter
    );
  }
  if (chrome.webRequest.onErrorOccurred && typeof chrome.webRequest.onErrorOccurred.addListener === "function") {
    chrome.webRequest.onErrorOccurred.addListener(
      (details) => {
        if (details) trackTabRequestEnd(details.tabId, details.requestId);
      },
      filter
    );
  }
}
if (typeof chrome !== "undefined" && chrome.tabs && chrome.tabs.onRemoved && typeof chrome.tabs.onRemoved.addListener === "function") {
  chrome.tabs.onRemoved.addListener((tabId) => {
    clearTabRequestStats(tabId);
  });
}

let contractHydrationGraceMs = 2400;
let contractHydrationPollMs = 300;

let ws = null;
let wsState = "disconnected";
let pingTimer = null;
let reconnectTimer = null;
let lastPongAt = 0;
let lastError = "";
let lastCloseCode = 0;
let lastCloseReason = "";
let lastContractProbe = null;
const slotContractProbes = new Map();

// Serializes all read-modify-write operations on chrome.storage.session state.slots / workerWindowIds.
let stateLockTail = Promise.resolve();

function withStateLock(fn) {
  const prev = stateLockTail;
  let release;
  stateLockTail = new Promise((resolve) => {
    release = resolve;
  });
  return prev
    .then(
      () => Promise.resolve().then(fn),
      () => Promise.resolve().then(fn)
    )
    .finally(() => {
      release();
    });
}

const windowOps = new Map();
const activeSlots = new Set();
const pendingUploads = new Map();
const pendingRenders = new Map();

function uploadNames(slot, info) {
  const record = pendingUploads.get(slot);
  return record && sameBinding(record.binding, info) ? record.names : [];
}

function uploadUnconfirmed(slot, info) {
  return (info.uploadCount || 0) !== uploadNames(slot, info).length;
}

let lastGeneration = 0;
function nextGeneration() {
  lastGeneration = Math.max(Date.now() * 1000, lastGeneration + 1);
  return lastGeneration;
}

function checkBudget(params) {
  if (params.socket && (params.socket !== ws || params.socket.readyState !== WebSocket.OPEN)) {
    throw makeErr("EXT_DISCONNECTED", "request connection changed");
  }
  if (params.deadlineUnixMs && Date.now() >= params.deadlineUnixMs) {
    throw makeErr("EXT_TIMEOUT", "request deadline reached");
  }
  if (params.expectedProfile && params.expectedProfile !== (cachedProfileId || "default")) {
    throw makeErr("EXT_PROFILE_CHANGED", "request profile no longer matches");
  }
}

// Queue only operations that can change the active tab. Never wait on this queue under the state lock.
function withWindowOp(windowId, params, fn) {
  const start = Date.now();
  const prev = windowOps.get(windowId) || Promise.resolve();
  const run = prev.then(() => {
    const waited = Date.now() - start;
    if (params.evidence) params.evidence.lockWaitMs = (params.evidence.lockWaitMs || 0) + waited;
    if (params.deadlineUnixMs && Date.now() >= params.deadlineUnixMs) {
      if (params.evidence) params.evidence.stage = "QUEUE";
      throw makeErr("WINDOW_QUEUE_TIMEOUT", "deadline reached while waiting for the worker window");
    }
    checkBudget(params);
    return fn();
  });
  const release = () => {
    if (windowOps.get(windowId) === tail) windowOps.delete(windowId);
  };
  const tail = run.then(release, release);
  windowOps.set(windowId, tail);
  return run;
}

function sameBinding(cur, info) {
  return cur && cur.tabId === info.tabId && cur.windowId === info.windowId &&
    cur.authUser === info.authUser && cur.generation === info.generation;
}

async function validateWorker(slot, info, params) {
  checkBudget(params);
  const cur = (await loadState()).slots[slot];
  if (!sameBinding(cur, info) || (params.generation && params.generation !== cur.generation)) {
    throw makeErr("SLOT_CHANGED", "worker binding changed");
  }
  const tab = await chrome.tabs.get(info.tabId);
  if (!tab || tab.windowId !== info.windowId) throw makeErr("TAB_WINDOW_MISMATCH", "worker tab moved");
  const url = assertTabNotBlockedUrl(tab);
  if (url && !/^chrome-error:/.test(url)) {
    const page = parseDiscoverableGeminiTab(url);
    if (!page && !/^https:\/\/gemini\.google\.com\/(?:[?#]|$)/.test(url)) {
      throw makeErr("WORKER_PAGE_CHANGED", "worker left the workspace");
    }
    if (page && info.authUser != null && page.authUser !== info.authUser) {
      throw makeErr("AUTH_USER_MISMATCH", "worker account changed");
    }
    const expectedChat = cur.chatId || params.convId;
    if (expectedChat && extractChatIdFromUrl(url) !== expectedChat) {
      throw makeErr("CONVERSATION_CHANGED", "worker conversation changed");
    }
  }
  if (params.evidence) Object.assign(params.evidence, { windowId: info.windowId, tabId: info.tabId, generation: info.generation });
  checkBudget(params);
  return cur;
}

function withActiveWorker(slot, info, params, fn) {
  return withWindowOp(info.windowId, params, async () => {
    let cur;
    try {
      cur = await validateWorker(slot, info, params);
    } catch (err) {
      if (err.code === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
      throw err;
    }
    await activateWorkerTabSilently(cur.tabId, cur.windowId, cur.ownsWindow !== false);
    if (cur.ownsWindow !== false && (await chrome.tabs.get(cur.tabId)).active === false) {
      throw makeErr("WORKER_INACTIVE", "worker lost activation before page operation");
    }
    checkBudget(params);
    return fn();
  });
}

async function updateBinding(slot, info, changes) {
  return withStateLock(async () => {
    const state = await loadState();
    if (!sameBinding(state.slots[slot], info)) throw makeErr("SLOT_CHANGED", "worker binding changed");
    Object.assign(state.slots[slot], changes);
    await saveState(state);
  });
}

async function guardPageAction(slot, info, params, reservation, rollback) {
  await updateBinding(slot, info, reservation);
  try {
    await validateWorker(slot, info, params);
    await requireBackgroundWindow(info.windowId);
    const tab = await chrome.tabs.get(info.tabId);
    if (tab?.pendingUrl || !matchesManagedPage(tab, info)) throw makeErr('WORKER_PAGE_CHANGED', 'page changed during reservation');
    if (tab.active === false) throw makeErr('WORKER_INACTIVE', 'worker lost activation during reservation');
    checkBudget(params);
  } catch (err) {
    await updateBinding(slot, info, rollback);
    throw err;
  }
}

// Capture package bytes once per service-worker lifetime, including scripts injected on demand.
const buildFingerprint = (async () => {
  try {
    const files = ["manifest.json", "background.js", "dom_contracts.js", "dom_adapter.js", "page_hook.js"];
    const parts = await Promise.all(files.map(async (name) => {
      const res = await fetch(chrome.runtime.getURL(name));
      if (!res.ok) throw new Error("missing package file");
      return res.arrayBuffer();
    }));
    const digest = await crypto.subtle.digest("SHA-256", await new Blob(parts).arrayBuffer());
    return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
  } catch (_) { return ""; }
})();

async function buildInfo() {
  return {
    buildId: await buildFingerprint,
    adapterVersion: ADAPTER_VERSION,
    browserVersion: typeof navigator === "undefined" ? "" : navigator.userAgent.match(/Chrome\/([\d.]+)/)?.[1] || "",
    capabilities: ["window-queue", "single-submit", "upload-check", "rpc-evidence", "deadline", "idle-reload", "notice-check", "minimized-workers"],
  };
}

function getExtensionVersion() {
  try {
    const manifest =
      typeof chrome !== "undefined" &&
      chrome.runtime &&
      typeof chrome.runtime.getManifest === "function"
        ? chrome.runtime.getManifest()
        : null;
    if (manifest && manifest.version) {
      return String(manifest.version).trim();
    }
  } catch (_) {}
  return "";
}

async function getBridgeConfig() {
  let port = DEFAULT_PORT;
  let extToken = "";
  let profileId = cachedProfileId;
  try {
    const res = await chrome.storage.local.get(["port", "extToken", "profileId"]);
    const p = Number(res && res.port);
    if (Number.isInteger(p) && p >= 1024 && p <= 65535) {
      port = p;
    }
    if (res && typeof res.extToken === "string") {
      extToken = res.extToken.trim();
    }
    if (res && typeof res.profileId === "string") {
      profileId = normalizeProfileId(res.profileId);
      cachedProfileId = profileId;
    }
  } catch (_) {}
  return { port, extToken, profileId };
}

async function setProfileId(rawProfileId) {
  const text = String(rawProfileId || "").trim();
  if (text && !/^default$/i.test(text) && !VALID_PROFILE_ID_RE.test(text)) {
    throw makeErr("INVALID_PROFILE_ID", "profileId must be 2-48 ASCII letters, digits, '-' or '_'");
  }
  const normalized = normalizeProfileId(text);
  cachedProfileId = normalized;
  if (normalized) {
    await chrome.storage.local.set({ profileId: normalized });
  } else if (typeof chrome.storage.local.remove === "function") {
    await chrome.storage.local.remove(["profileId"]);
  } else {
    await chrome.storage.local.set({ profileId: "" });
  }
  return normalized;
}

async function adoptProfileIdFromUrl(rawUrl) {
  const candidate = extractWlaProfileFromUrl(rawUrl);
  if (!candidate) return "";
  const cfg = await getBridgeConfig();
  if (cfg.profileId === candidate) {
    return candidate;
  }
  await setProfileId(candidate);
  if (ws && ws.readyState === WebSocket.OPEN) {
    const socket = ws;
    const helloFrame = {
      type: "hello",
      ...await buildInfo(),
      instanceId: await getOrCreateInstanceId(),
      extensionId: chrome.runtime.id,
      version: getExtensionVersion(),
      profileId: candidate,
      ts: Date.now(),
    };
    if (cfg.extToken) {
      helloFrame.token = cfg.extToken;
    }
    if (socket === ws && candidate === cachedProfileId) sendJSON(helloFrame);
  }
  return candidate;
}

async function bootstrapProfileIdFromOpenTabs() {
  try {
    const cfg = await getBridgeConfig();
    if (cfg.profileId) return cfg.profileId;
    if (typeof chrome === "undefined" || !chrome.tabs || typeof chrome.tabs.query !== "function") {
      return "";
    }
    const tabs = await chrome.tabs.query({});
    for (const tab of tabs || []) {
      const candidate = extractWlaProfileFromUrl((tab && (tab.url || tab.pendingUrl)) || "");
      if (candidate) {
        await setProfileId(candidate);
        return candidate;
      }
    }
  } catch (_) {}
  return "";
}

async function setExtToken(rawToken) {
  const trimmed = String(rawToken || "").trim();
  if (trimmed) {
    await chrome.storage.local.set({ extToken: trimmed });
  } else if (typeof chrome.storage.local.remove === "function") {
    await chrome.storage.local.remove(["extToken"]);
  } else {
    await chrome.storage.local.set({ extToken: "" });
  }
  return trimmed;
}

async function setBridgePort(rawPort) {
  const text = String(rawPort ?? "").trim();
  const parsed = text === "" ? DEFAULT_PORT : Number(text);
  if (!Number.isInteger(parsed) || parsed < 1024 || parsed > 65535) {
    throw makeErr("INVALID_PORT", "port must be an integer between 1024 and 65535");
  }
  await chrome.storage.local.set({ port: parsed });
  return parsed;
}

const WORKER_STATE_LOCAL_KEY = "wla_worker_state_v1";
const WORKER_PENDING_KEY = 'wla_worker_pending_v1';

async function loadState() {
  try {
    let state = await chrome.storage.session.get(['workerWindowIds', 'slots', 'warmPool', WORKER_PENDING_KEY]);
    const pending = state[WORKER_PENDING_KEY];
    if (pending || !Object.keys(state).length) {
      const local = await chrome.storage.local.get([WORKER_STATE_LOCAL_KEY]);
      const committed = local[WORKER_STATE_LOCAL_KEY];
      if (pending) {
        if (typeof pending.id !== 'string' || !pending.id) throw Error('invalid pending state');
        state = committed?.commitId === pending.id ? committed : pending.previous;
      } else {
        if (!Object.hasOwn(local, WORKER_STATE_LOCAL_KEY)) return {workerWindowIds: [], slots: {}, warmPool: []};
        state = committed;
      }
    }
    const {workerWindowIds, slots, warmPool = []} = state;
    if (!Array.isArray(workerWindowIds) || !workerWindowIds.every(Number.isInteger) ||
        !slots || typeof slots !== 'object' || Array.isArray(slots) || !Array.isArray(warmPool) ||
        [...Object.values(slots), ...warmPool].some(t => !Number.isInteger(t?.tabId) || !Number.isInteger(t?.windowId))) {
      throw Error('invalid worker state');
    }
    return {workerWindowIds, slots, warmPool};
  } catch (_) {
    throw makeErr('WORKER_STATE_UNAVAILABLE', 'cannot read worker state');
  }
}

async function saveState(state) {
  const payload = {
    workerWindowIds: Array.isArray(state.workerWindowIds) ? state.workerWindowIds : [],
    slots: state.slots && typeof state.slots === "object" ? state.slots : {},
    warmPool: Array.isArray(state.warmPool) ? state.warmPool : [],
  };
  try {
    const previous = await loadState();
    const id = crypto.randomUUID();
    await chrome.storage.session.set({...payload, [WORKER_PENDING_KEY]: {id, previous}});
    try {
      await chrome.storage.local.set({[WORKER_STATE_LOCAL_KEY]: {...payload, commitId:id}});
    } catch (err) {
      await chrome.storage.session.set({...previous, [WORKER_PENDING_KEY]:null}).catch(() => {});
      throw err;
    }
    await chrome.storage.session.remove(WORKER_PENDING_KEY).catch(() => {});
  } catch (_) {
    throw makeErr('WORKER_STATE_UNAVAILABLE', 'cannot persist worker state');
  }
}

async function syncWorkerState() {
  const state = await loadState();
  const before = JSON.stringify(state);
  await pruneState(state);
  const local = await chrome.storage.local.get([WORKER_STATE_LOCAL_KEY]).catch(() => {
    throw makeErr('WORKER_STATE_UNAVAILABLE', 'cannot verify worker state');
  });
  const saved = local[WORKER_STATE_LOCAL_KEY];
  const current = JSON.stringify(state);
  if (before !== current || !saved || current !== JSON.stringify({
    workerWindowIds:saved.workerWindowIds, slots:saved.slots, warmPool:saved.warmPool,
  })) await saveState(state);
  return state;
}

let wsConnectGen = 0;
let wsConnectStartedAt = 0;

function sendJSON(obj) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    try {
      ws.send(JSON.stringify(obj));
      return true;
    } catch (err) {
      lastError = String((err && err.message) || err || "ws.send failed");
      const broken = ws;
      ws = null;
      wsState = "disconnected";
      lastPongAt = 0;
      wsConnectStartedAt = 0;
      stopPing();
      try {
        broken.close(4000, "send failed");
      } catch (_) {}
      scheduleReconnect(1500);
    }
  }
  return false;
}

function stopPing() {
  if (pingTimer) {
    clearInterval(pingTimer);
    pingTimer = null;
  }
}

function scheduleReconnect(delayMs = 2500) {
  if (reconnectTimer) clearTimeout(reconnectTimer);
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    connectWS();
  }, delayMs);
}

async function connectWS() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (ws) {
    const isStaleOpen =
      ws.readyState === WebSocket.OPEN &&
      lastPongAt > 0 &&
      Date.now() - lastPongAt > WS_ACTIVITY_TIMEOUT_MS;
    const isStaleConnecting =
      ws.readyState === WebSocket.CONNECTING &&
      wsConnectStartedAt > 0 &&
      Date.now() - wsConnectStartedAt > WS_CONNECT_STALE_MS;
    if (isStaleOpen || isStaleConnecting) {
      lastError = isStaleOpen
        ? `WebSocket pong timeout (> ${WS_ACTIVITY_TIMEOUT_MS}ms)`
        : `WebSocket connect timeout (> ${WS_CONNECT_STALE_MS}ms)`;
      const stale = ws;
      ws = null;
      wsState = "disconnected";
      lastPongAt = 0;
      wsConnectStartedAt = 0;
      stopPing();
      try {
        stale.close(4000, isStaleOpen ? "pong timeout" : "connect timeout");
      } catch (_) {}
    } else if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
      return;
    }
  }
  const gen = ++wsConnectGen;
  await bootstrapProfileIdFromOpenTabs();
  const { port, extToken, profileId } = await getBridgeConfig();
  if (gen !== wsConnectGen) {
    return;
  }
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
    return;
  }
  const url = profileId
    ? `ws://127.0.0.1:${port}/ws?profileId=${encodeURIComponent(profileId)}`
    : `ws://127.0.0.1:${port}/ws`;
  wsState = "connecting";
  wsConnectStartedAt = Date.now();
  try {
    const prev = ws;
    const socket = new WebSocket(url);
    ws = socket;
    if (prev && prev !== socket) {
      try {
        prev.close(4000, "replaced");
      } catch (_) {}
    }

    socket.onopen = async () => {
      if (ws !== socket) {
        try {
          socket.close(4000, "superseded");
        } catch (_) {}
        return;
      }
      wsState = "connected";
      wsConnectStartedAt = 0;
      lastPongAt = Date.now();
      if (lastCloseCode !== WS_CLOSE_AUTH_FAILED) {
        lastError = "";
      }
      const instanceId = await getOrCreateInstanceId();
      const build = await buildInfo();
      if (ws !== socket) return;
      const helloFrame = {
        type: "hello",
        ...build,
        extensionId: chrome.runtime.id,
        version: getExtensionVersion(),
        instanceId,
        ts: Date.now(),
      };
      if (profileId) {
        helloFrame.profileId = profileId;
      }
      if (extToken) {
        helloFrame.token = extToken;
      }
      sendJSON(helloFrame);
      stopPing();
      pingTimer = setInterval(() => {
        if (ws !== socket || socket.readyState !== WebSocket.OPEN) return;
        if (lastPongAt > 0 && Date.now() - lastPongAt > WS_ACTIVITY_TIMEOUT_MS) {
          lastError = `WebSocket pong timeout (> ${WS_ACTIVITY_TIMEOUT_MS}ms)`;
          ws = null;
          wsState = "disconnected";
          lastPongAt = 0;
          wsConnectStartedAt = 0;
          stopPing();
          try {
            socket.close(4000, "pong timeout");
          } catch (_) {}
          scheduleReconnect(1000);
          return;
        }
        sendJSON({ type: "ping", ts: Date.now() });
      }, PING_INTERVAL_MS);
    };

    socket.onmessage = async (ev) => {
      if (ws !== socket) return;
      let msg;
      try {
        msg = JSON.parse(String(ev.data || ""));
      } catch (_) {
        return;
      }
      if (!msg || typeof msg !== "object") return;
      lastPongAt = Date.now();
      if (msg.type === "hello_ack") {
        lastCloseCode = 0;
        lastCloseReason = "";
        lastError = "";
        if (msg.ok === false) return;
        if (typeof msg.assignedProfileId === "string" && msg.assignedProfileId.trim()) {
          const assigned = normalizeProfileId(msg.assignedProfileId);
          if (assigned && assigned !== cachedProfileId) {
            try {
              await setProfileId(assigned);
            } catch (_) {}
          }
        }
        if (ws === socket && (!msg.profileId || normalizeProfileId(msg.profileId) === cachedProfileId)) {
          accountDiscoverCache.clear();
          discoverySocket = socket;
          await discoverOpenGeminiTabs(socket);
        }
        return;
      }
      if (msg.type === "pong") {
        return;
      }
      if (msg.type === "req") {
        await handleRPC(msg, socket);
      }
    };

    socket.onerror = () => {
      if (ws !== socket) return;
      if (lastCloseCode !== WS_CLOSE_AUTH_FAILED) {
        lastError = `WebSocket error on ${url}`;
      }
    };

    socket.onclose = (ev) => {
      const code = ev && typeof ev.code === "number" ? ev.code : 0;
      const reason = ev && typeof ev.reason === "string" ? ev.reason : "";
      if (ws === socket) {
        ws = null;
        wsState = "disconnected";
        lastPongAt = 0;
        wsConnectStartedAt = 0;
        lastCloseCode = code;
        lastCloseReason = reason;
        if (code === WS_CLOSE_AUTH_FAILED) {
          lastError = reason ? `AUTH_FAILED: ${reason}` : "AUTH_FAILED";
        }
        stopPing();
        scheduleReconnect(code === WS_CLOSE_AUTH_FAILED ? 5000 : 2500);
      }
    };
  } catch (err) {
    wsState = "disconnected";
    wsConnectStartedAt = 0;
    lastError = String(err);
    scheduleReconnect(3000);
  }
}

async function handleRPC(msg, socket = ws) {
  const { id, method, params } = msg;
  const evidence = {};
  const reply = (data) => {
    if (ws === socket) sendJSON({ type: "res", id, evidence, ...data });
  };
  try {
    const result = await dispatchRPC(method, { ...params, socket, evidence,
      deadlineUnixMs: msg.deadlineUnixMs || 0, expectedProfile: msg.profileId || cachedProfileId || "default" });
    reply({ ok: true, result });
  } catch (err) {
    const code = err && err.code ? String(err.code) : "EXT_RPC_ERROR";
    const message = err && err.message ? String(err.message) : String(err);
    reply({ ok: false, errorCode: code, error: message });
  }
}

function makeErr(code, message) {
  const e = new Error(message);
  e.code = code;
  return e;
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function lookupWorkerTab(info) {
  try {
    return await chrome.tabs.get(info.tabId);
  } catch (err) {
    if (/^(?:no such tab|tab not found|no tab with id: \d+\.?)$/i.test(err?.message)) return null;
    const tabs = await chrome.tabs.query?.({windowId: info.windowId}).catch(() => null);
    if (Array.isArray(tabs) && !tabs.some(t => t.id === info.tabId)) return null;
    throw makeErr('WORKER_STATE_UNAVAILABLE', 'cannot verify worker tab');
  }
}

async function pruneState(state) {
  const aliveWins = [];
  for (const wid of state.workerWindowIds || []) {
    try {
      await chrome.windows.get(wid);
      aliveWins.push(wid);
    } catch (_) {}
  }
  state.workerWindowIds = aliveWins;
  for (const [slotId, info] of Object.entries(state.slots)) {
    const tab = await lookupWorkerTab(info);
    if (!tab || tab.windowId !== info.windowId) {
      forgetReleasedSlot(state, slotId);
      continue;
    }
    if (info.ownsWindow !== false && !state.workerWindowIds.includes(info.windowId)) {
      state.workerWindowIds.push(info.windowId);
    }
  }
  const activeTabIds = new Set(
    Object.values(state.slots || {})
      .map((s) => s && s.tabId)
      .filter((id) => typeof id === "number")
  );
  const aliveWarm = [];
  for (const entry of Array.isArray(state.warmPool) ? state.warmPool : []) {
    if (!entry || typeof entry.tabId !== "number" || activeTabIds.has(entry.tabId)) continue;
    const tab = await lookupWorkerTab(entry);
    if (!matchesManagedPage(tab, entry)) continue;
    aliveWarm.push(entry);
    if (entry.ownsWindow !== false && !state.workerWindowIds.includes(entry.windowId)) {
      state.workerWindowIds.push(entry.windowId);
    }
  }
  state.warmPool = aliveWarm;
  const owned = new Set([...Object.values(state.slots), ...aliveWarm].filter(info => info.ownsWindow !== false).map(info => info.windowId));
  state.workerWindowIds = state.workerWindowIds.filter(id => owned.has(id));
  return state;
}

function isBackgroundWindow(win) {
  return win?.state === "minimized" && !win.focused;
}

async function requireBackgroundWindow(windowId) {
  if (!isBackgroundWindow(await chrome.windows.get(windowId))) {
    throw makeErr("WORKER_WINDOW_VISIBLE", "Worker window is visible; background operation stopped");
  }
}

// Share only dedicated, minimized windows. Never lower or minimize a window the user restored.
async function findWorkerHost(state) {
  if (!chrome.windows || typeof chrome.windows.getAll !== "function") {
    return null;
  }
  try {
    const workerSet = new Set(state.workerWindowIds);
    for (const entry of [...Object.values(state.slots || {}), ...(state.warmPool || [])]) {
      if (entry.edgeExclusive || entry.needsViewport || entry.submitUnknown || entry.draftReview || entry.resetPending || entry.uploadCount) {
        workerSet.delete(entry.windowId);
      }
    }
    if (workerSet.size === 0) return null;
    const wins = await chrome.windows.getAll({ populate: false, windowTypes: ["normal"] });
    const worker = (wins || []).find(
      (w) =>
        w &&
        w.id != null &&
        workerSet.has(w.id) &&
        !w.incognito &&
        isBackgroundWindow(w) &&
        (!w.type || w.type === "normal")
    );
    return worker ?? null;
  } catch (_) {
    return null;
  }
}

async function createBackgroundWindow(url, edgeRender = false, excluded) {
  // Chrome gives a tab born in a minimized window a 0x0 viewport. Move only
  // our own inactive blank tab, before navigating it to the requested page.
  const windows = await chrome.windows.getAll({ windowTypes: ["normal"] });
  excluded ??= await withStateLock(async () => (await loadState()).workerWindowIds);
  const hosts = windows.filter(w => Number.isInteger(w.id) && !excluded.includes(w.id) && !w.incognito && w.type === 'normal' && w.state !== 'fullscreen');
  const host = hosts.find(w => !w.focused && w.state !== 'minimized') ??
    hosts.find(w => w.state === 'minimized') ?? hosts[0];
  if (!host && edgeRender && parseDiscoverableGeminiTab(url) && /^\/(?:u\/\d+\/)?app\/?$/.test(new URL(url).pathname)) {
    const win = await chrome.windows.create({url, focused:false, state:'minimized'});
    await requireBackgroundWindow(win.id);
    return {...win, needsViewport:true};
  }
  if (!host) throw makeErr('WORKER_VIEWPORT_UNAVAILABLE', 'No open Chrome window with a viewport');
  const blank = await chrome.tabs.create({ windowId: host.id, url: 'about:blank', active: false });
  if (!blank?.id || blank.active !== false || blank.windowId !== host.id) throw makeErr('TAB_WINDOW_MISMATCH', 'Blank tab not in background');
  let win;
  try {
    await waitTabComplete(blank.id, 3000);
    const tab = await chrome.tabs.get(blank.id);
    if (tab.active !== false || tab.status !== 'complete' || tab.windowId !== host.id || tab.url !== 'about:blank' || tab.pendingUrl) {
      throw makeErr('TAB_WINDOW_MISMATCH', 'Blank tab changed before transfer');
    }
    win = await chrome.windows.create({ tabId: blank.id, focused: false, state: 'minimized' });
  } catch (err) {
    const tab = await chrome.tabs.get(blank.id).catch(() => null);
    if (tab && tab.active === false && tab.windowId === host.id && tab.url === 'about:blank' && !tab.pendingUrl) {
      await chrome.tabs.remove(tab.id).catch(() => {});
    }
    throw err;
  }
  if (!win?.id) throw makeErr("TAB_CREATE_FAILED", "Missing background window");
  await requireBackgroundWindow(win.id);
  const tab = await chrome.tabs.get(blank.id);
  if (tab.windowId !== win.id || tab.url !== 'about:blank' || tab.pendingUrl || win.tabs?.[0]?.id !== blank.id) {
    throw makeErr('TAB_WINDOW_MISMATCH', 'Worker tab changed during transfer');
  }
  if (url !== 'about:blank') {
    await chrome.tabs.update(blank.id, { url });
    await requireBackgroundWindow(win.id);
  }
  return win;
}

async function createWorkerTab(state, url, edgeRender = false) {
  const exclusive = edgeRender && !extractChatIdFromUrl(url);
  const host = exclusive ? null : await findWorkerHost(state);
  const win = host ?? await createBackgroundWindow(url, edgeRender, state.workerWindowIds);
  const tab = host ? await chrome.tabs.create({ windowId: win.id, url, active: false }) : win.tabs?.[0];
  if (!tab?.id) throw makeErr("TAB_CREATE_FAILED", "failed to create background worker tab");
  if (tab.windowId != null && tab.windowId !== win.id) throw makeErr("TAB_WINDOW_MISMATCH", "worker tab moved");
  if (!state.workerWindowIds.includes(win.id)) state.workerWindowIds.push(win.id);
  return { tabId: tab.id, windowId: win.id, ownsWindow: true, ...(exclusive ? {edgeExclusive:true} : {}),
    ...(win.needsViewport ? {needsViewport:true} : {}) };
}

async function waitForWorkerCommit(tabId) {
  const updates = chrome.tabs.onUpdated;
  if (!updates?.removeListener) return sleep(100);
  let wake;
  const committed = new Promise(resolve => { wake = resolve; });
  const changed = (id, change) => {
    if (id === tabId && (change.url || change.status === 'complete')) wake();
  };
  updates.addListener(changed);
  try {
    await Promise.race([committed,sleep(150)]);
  } finally { updates.removeListener(changed); }
}

async function waitTabComplete(tabId, timeoutMs = 20000, opened, params = {}) {
  const deadline = Date.now() + timeoutMs;
  let initPending = opened?.kind === 'created' && opened.info.ownsWindow === true;
  let documentId;
  while (Date.now() < deadline) {
    checkBudget(params);
    const tab = await chrome.tabs.get(tabId);
    if (tab && tab.status === "complete" && !tab.pendingUrl && !(initPending && tab.url === 'about:blank')) return tab;
    if ((initPending || documentId) && tab?.status === 'loading' && !tab.pendingUrl && tab.url === opened.targetUrl && matchesManagedPage(tab, opened.info)) {
      initPending = false;
      const cur = (await loadState()).slots[opened.slot];
      if (sameBinding(cur, opened.info) && cur.ownsWindow !== false && isBackgroundWindow(await chrome.windows.get(cur.windowId))) {
        const latest = await chrome.tabs.get(tabId);
        checkBudget(params);
        if (latest?.status === 'loading' && !latest.pendingUrl && latest.url === opened.targetUrl && matchesManagedPage(latest, cur)) {
          if (!documentId) {
            const frames = await injectPageHook(tabId, true).catch(() => null);
            const main = frames?.find(frame => frame.frameId === 0);
            documentId = main?.documentId;
            if (params.evidence) params.evidence.earlyHook = Boolean(main);
          } else {
            const frames = await chrome.scripting.executeScript({
              target:{tabId,documentIds:[documentId]},world:'MAIN',injectImmediately:true,
              func:() => window[Symbol.for('wla.rt.v1')]?.flushDueFrames?.(),
            }).catch(() => null);
            const count = frames?.find(f => f.frameId === 0 && f.documentId === documentId)?.result;
            if (!Number.isSafeInteger(count) || count < 0) documentId = null;
            else if (params.evidence) params.evidence.startupFrames = (params.evidence.startupFrames || 0) + count;
          }
        }
      } else documentId = null;
    } else documentId = null;
    if (initPending) await waitForWorkerCommit(tabId);
    else await sleep(documentId ? 100 : 300);
  }
  const last = await chrome.tabs.get(tabId);
  if (initPending && last?.url === 'about:blank') throw makeErr('WORKER_RESET_TIMEOUT', 'worker navigation did not commit');
  return last;
}

// Only the selected tab inside a minimized worker window may change.
async function activateWorkerTabSilently(tabId, expectedWindowId, ownsWindow = true) {
  const tab = await chrome.tabs.get(tabId);
  if (!tab || (expectedWindowId != null && tab.windowId !== expectedWindowId)) {
    throw makeErr("TAB_WINDOW_MISMATCH", "refused to activate tab outside expected window");
  }
  if (!ownsWindow) throw makeErr("WORKER_WINDOW_DETACHED", "Worker no longer owns the window");
  await requireBackgroundWindow(tab.windowId);
  if (!tab.active) {
    await chrome.tabs.update(tabId, { active: true });
    await sleep(250);
    await requireBackgroundWindow(tab.windowId);
  }
}

function isRecoverableTabError(err) {
  if (err && (err.code === "GEMINI_CAPTCHA" || err.code === "GEMINI_LOGIN_REQUIRED")) {
    return false;
  }
  const msg = String((err && err.message) || err || "");
  if (/google\.com\/sorry|accounts\.google\.com/i.test(msg)) {
    return false;
  }
  return /showing error page|chrome-error|ERR_|Cannot access|Frame with ID 0/i.test(msg);
}

function assertTabNotBlockedUrl(tab) {
  const curUrl = (tab && (tab.url || tab.pendingUrl)) || "";
  if (/google\.com\/sorry/i.test(curUrl)) {
    throw makeErr("GEMINI_CAPTCHA", "Google CAPTCHA detected");
  }
  if (/accounts\.google\.com/i.test(curUrl)) {
    throw makeErr("GEMINI_LOGIN_REQUIRED", "Chrome account is not signed in to Gemini");
  }
  return curUrl;
}

// Leave verification tabs in place for manual review, outside automated cleanup.
async function detachCaptchaWindow(slot, info) {
  if (slot) {
    await withStateLock(async () => {
      const state = await pruneState(await loadState());
      const cur = state.slots[slot];
      if (!sameBinding(cur, info)) return;
      pendingUploads.delete(slot);
      const wid = (cur && cur.windowId) != null ? cur.windowId : info && info.windowId;
      const tid = (cur && cur.tabId) != null ? cur.tabId : info && info.tabId;
      delete state.slots[slot];
      clearSlotContractProbe(slot, tid);
      if (tid != null) {
        clearTabRequestStats(tid);
      }
      if (wid != null) {
        for (const other of [...Object.values(state.slots), ...(state.warmPool || [])]) {
          if (other && other.windowId === wid) other.ownsWindow = false;
        }
        state.workerWindowIds = state.workerWindowIds.filter((id) => id !== wid);
      }
      await saveState(state);
    });
  }
}

async function surfaceCaptchaWindow(slot, info) {
  await detachCaptchaWindow(slot, info);
  throw makeErr(
    "GEMINI_CAPTCHA",
    "Human verification required; the Chrome tab was retained for manual review"
  );
}

// Injects minimal visibility/rAF anti-throttle hook into MAIN world (worker tabs only).
async function injectPageHook(tabId, injectImmediately = false) {
  return chrome.scripting.executeScript({
    target: { tabId },
    world: "MAIN",
    injectImmediately,
    files: ["page_hook.js"],
  });
}

// Injects dom_contracts.js and dom_adapter.js into the target world (defaults to ISOLATED
// so everyday DOM operations stay completely isolated from the page's MAIN JS environment).
async function injectAdapterFiles(tabId, world = "ISOLATED") {
  await chrome.scripting.executeScript({
    target: { tabId },
    world,
    files: ["dom_contracts.js", "dom_adapter.js"],
  });
}

// Single-IPC adapter invocation (ISOLATED world by default):
// Checks contract + adapter versions inline via the non-enumerable Symbol runtime
// in one executeScript round-trip on warm tabs; on cold tabs injects modules once and retries.
async function execAdapter(tabId, method, args = [], opts = {}) {
  const world = opts && opts.world === "MAIN" ? "MAIN" : "ISOLATED";
  const ensureHook = opts && opts.ensureHook !== undefined ? Boolean(opts.ensureHook) : world === "ISOLATED";
  const expectedContractsVer = ADAPTER_VERSION;
  const expectedAdapterVer = getExtensionVersion();

  const invoke = () =>
    chrome.scripting.executeScript({
      target: { tabId },
      world,
      func: (m, a, cVer, aVer, sentinel) => {
        const rt = typeof window !== "undefined" ? window[Symbol.for("wla.rt.v1")] : null;
        const C = rt ? rt.contracts : null;
        const A = rt ? rt.domAdapter : null;
        if (!C || C.version !== cVer || !A || (aVer && A.version !== aVer) || typeof A[m] !== "function") {
          return { __wlaSentinel: sentinel };
        }
        return A[m](...(Array.isArray(a) ? a : []));
      },
      args: [method, args, expectedContractsVer, expectedAdapterVer, ADAPTER_NOT_READY_SENTINEL],
    });

  let results = await invoke();
  if (!results || !results.length) {
    throw makeErr("EXEC_EMPTY", `executeScript returned empty on tab ${tabId}`);
  }
  const first = results[0].result;
  if (first && typeof first === "object" && first.__wlaSentinel === ADAPTER_NOT_READY_SENTINEL) {
    if (ensureHook) {
      await injectPageHook(tabId);
    }
    await injectAdapterFiles(tabId, world);
    results = await invoke();
    if (!results || !results.length) {
      throw makeErr("EXEC_EMPTY", `executeScript returned empty on tab ${tabId} after injection`);
    }
    const second = results[0].result;
    if (second && typeof second === "object" && second.__wlaSentinel === ADAPTER_NOT_READY_SENTINEL) {
      throw makeErr("ADAPTER_UNAVAILABLE", `dom_adapter.${method} unavailable on tab ${tabId}`);
    }
    return second;
  }
  return first;
}

function isValidContractProbeResult(res) {
  return Boolean(
    res &&
      typeof res === "object" &&
      (res.status === "ok" || res.status === "degraded" || res.status === "broken") &&
      typeof res.adapterVersion === "string" &&
      res.contracts &&
      typeof res.contracts === "object"
  );
}

function clearSlotContractProbe(slot, tabId) {
  if (slot) {
    slotContractProbes.delete(slot);
  }
  if (tabId !== undefined && tabId !== null) {
    slotContractProbes.delete(`tab:${tabId}`);
  }
}

function resolveStartupSendAlert(slot, tabId, sent) {
  const probe = slotContractProbes.get(slot);
  if (!probe?.alerted || probe.tabId !== tabId || sent?.acknowledged !== true ||
      !["worker.open", "worker.prepareNeon"].includes(probe.trigger) ||
      probe.failedCritical?.length !== 1 || probe.failedCritical[0] !== "composer.sendBtn" ||
      probe.failedWarn?.length || probe.fallbackMatches?.length) return;
  const payload = { slot, tabId, contract: "composer.sendBtn", status: "ok", trigger: "worker.send.ack" };
  if (sendJSON({ type: "event", event: "worker.contractResolved", payload, ts: Date.now() })) {
    slotContractProbes.delete(slot);
    if (lastContractProbe === probe) lastContractProbe = null;
  }
}

function recordAndDispatchContractProbe(tabId, probe, meta = {}) {
  if (!isValidContractProbeResult(probe)) {
    return probe;
  }
  const slotKey = meta.slot || `tab:${tabId}`;
  const prevRecord = slotContractProbes.get(slotKey);
  const hadAlert = Boolean(prevRecord && (prevRecord.alerted || prevRecord.status !== "ok"));
  const emittedAlert = Boolean(meta.emitAlert && probe.status !== "ok");
  const record = {
    slot: meta.slot || "",
    tabId,
    trigger: meta.trigger || "probe",
    ...probe,
    alerted: emittedAlert || (hadAlert && probe.status !== "ok"),
  };
  lastContractProbe = record;
  slotContractProbes.set(slotKey, record);
  if (emittedAlert) {
    sendJSON({
      type: "event",
      event: "worker.contractAlert",
      payload: record,
      ts: Date.now(),
    });
  } else if (probe.status === "ok" && hadAlert) {
    record.alerted = false;
    sendJSON({
      type: "event",
      event: "worker.contractResolved",
      payload: record,
      ts: Date.now(),
    });
  }
  return probe;
}

async function executeRawContractProbe(tabId) {
  try {
    return await execAdapter(tabId, "contractProbe", []);
  } catch (_) {
    return {
      ok: false,
      adapterVersion: ADAPTER_VERSION,
      status: "broken",
      url: "",
      contracts: {},
      failedCritical: ["contracts.not_loaded"],
      failedWarn: [],
      fallbackMatches: [],
      probedAt: new Date().toISOString(),
    };
  }
}

async function runContractProbeOnTab(tabId, meta = {}) {
  const probe = await executeRawContractProbe(tabId);
  return recordAndDispatchContractProbe(tabId, probe, meta);
}

async function silentContractProbe(tabId, slot, trigger, opts = {}) {
  try {
    const tab = await chrome.tabs.get(tabId);
    const tabUrl = (tab && (tab.url || tab.pendingUrl)) || "";
    if (
      !tabUrl ||
      !/gemini\.google\.com/i.test(tabUrl) ||
      /^chrome-error:\/\//i.test(tabUrl) ||
      tabUrl.includes("/sorry")
    ) {
      return null;
    }
    const hydrateGraceMs = Math.max(0, Number(opts && opts.hydrateGraceMs) || 0);
    if (hydrateGraceMs > 0) {
      const deadline = Date.now() + hydrateGraceMs;
      let probe = await executeRawContractProbe(tabId);
      while (
        isValidContractProbeResult(probe) &&
        probe.status === "broken" &&
        Date.now() < deadline
      ) {
        const remaining = deadline - Date.now();
        await sleep(Math.min(contractHydrationPollMs, Math.max(10, remaining)));
        probe = await executeRawContractProbe(tabId);
      }
      return recordAndDispatchContractProbe(tabId, probe, { slot, trigger, emitAlert: true });
    }
    return await runContractProbeOnTab(tabId, { slot, trigger, emitAlert: true });
  } catch (_) {
    return null;
  }
}

async function resolveSlotLocked(slotId) {
  const state = await pruneState(await loadState());
  const info = state.slots[slotId];
  if (!info || !info.tabId) {
    throw makeErr("SLOT_NOT_FOUND", `unknown worker slot: ${slotId}`);
  }
  const now = Date.now();
  if (!info.lastUsedAt || now - info.lastUsedAt >= 5000) {
    info.lastUsedAt = now;
    state.slots[slotId] = info;
    await saveState(state);
  }
  return { state, info };
}

async function resolveSlot(slotId) {
  return withStateLock(() => resolveSlotLocked(slotId));
}

function appendWorkerMarker(rawUrl) {
  // Never append synthetic query parameters to target URLs; strip legacy ?pageId=none&pli=1
  // which can trigger Google /sorry CAPTCHA on cold worker tabs.
  const u = new URL(rawUrl || DEFAULT_GEMINI_URL);
  if (/gemini\.google\.com$/i.test(u.hostname)) {
    u.searchParams.delete("pageId");
    u.searchParams.delete("pli");
  }
  return u.toString();
}

function normalizeAuthUser(raw, fallback = 0) {
  if (raw === undefined || raw === null || raw === "") return fallback;
  const n = Number(raw);
  if (!Number.isInteger(n) || n < 0 || n > 20) return fallback;
  return n;
}

function extractAuthUserFromUrl(rawUrl) {
  return parseDiscoverableGeminiTab(rawUrl)?.authUser ?? null;
}

function extractChatIdFromUrl(rawUrl) {
  if (!rawUrl || typeof rawUrl !== "string") return "";
  const m = rawUrl.match(/\/app\/([a-zA-Z0-9_-]+)/);
  return m ? m[1] : "";
}

async function renderingStats(info) {
  const frames = await chrome.scripting.executeScript({
    target:{tabId:info.tabId},world:'MAIN',
    func:()=>{
      const s=window[Symbol.for('wla.rt.v1')]?.stats;
      return s && {failedScripts:s.failedScripts,rafNative:s.rafNative,rafFallback:s.rafFallback,hookMs:s.hookMs,hookScripts:s.hookScripts};
    },
  }).catch(()=>null);
  const stats = frames?.find(f=>f.frameId===0)?.result;
  const out = {};
  for (const k of ['failedScripts','rafNative','rafFallback','hookMs','hookScripts']) {
    if (Number.isSafeInteger(stats?.[k]) && stats[k] >= 0) out[k] = stats[k];
  }
  return out;
}

// Read-only DOM fingerprint of an existing WebLLM worker tab (zero focus steal, zero CDP).
async function inspectWorkerTabDOM(tabId) {
  return execAdapter(tabId, "inspectWorkerTab", []);
}

function buildGeminiAppUrl(authUser, rawUrl = "") {
  const slot = normalizeAuthUser(authUser, 0);
  if (rawUrl && typeof rawUrl === "string") {
    try {
      const u = new URL(rawUrl);
      if (/gemini\.google\.com$/i.test(u.hostname)) {
        u.searchParams.delete("pageId");
        u.searchParams.delete("pli");
        if (slot === 0) {
          if (/^\/u\/\d+\/(.*)$/.test(u.pathname)) {
            u.pathname = u.pathname.replace(/^\/u\/\d+\//, "/");
          } else if (u.pathname === "/") {
            u.pathname = "/app";
          }
        } else {
          if (/\/u\/\d+\//.test(u.pathname)) {
            u.pathname = u.pathname.replace(/\/u\/\d+\//, `/u/${slot}/`);
          } else if (u.pathname === "/" || u.pathname === "/app") {
            u.pathname = `/u/${slot}/app`;
          } else if (u.pathname.startsWith("/app/")) {
            u.pathname = `/u/${slot}${u.pathname}`;
          }
        }
        return u.toString();
      }
      return rawUrl;
    } catch (_) {}
  }
  return slot === 0
    ? "https://gemini.google.com/app"
    : `https://gemini.google.com/u/${slot}/app`;
}

// Must be called inside withStateLock. Initiates navigation/recreation and persists state,
// returning needsWaitTabComplete so the caller awaits waitTabComplete() OUTSIDE withStateLock.
async function switchSlotAuthUserIfNeeded(state, slot, info, desiredAuthUser, rawUrl = "") {
  if (desiredAuthUser === null || desiredAuthUser === undefined) {
    return { switched: false, info, needsWaitTabComplete: false };
  }
  const targetSlot = normalizeAuthUser(desiredAuthUser, 0);
  if (info.submitUnknown || info.uploadCount) throw makeErr("SLOT_PENDING", "cannot navigate away from a pending action");
  const currentSlot = typeof info.authUser === "number" ? info.authUser : null;
  if (currentSlot === targetSlot) {
    return { switched: false, info, needsWaitTabComplete: false };
  }
  const targetUrl = appendWorkerMarker(buildGeminiAppUrl(targetSlot, rawUrl));
  try {
    await chrome.tabs.update(info.tabId, { url: targetUrl });
    info.authUser = targetSlot;
    info.generation = nextGeneration();
    info.chatId = extractChatIdFromUrl(targetUrl);
    pendingUploads.delete(slot);
    info.lastUsedAt = Date.now();
    state.slots[slot] = info;
    await saveState(state);
    return { switched: true, info, needsWaitTabComplete: true };
  } catch (err) {
    if (err?.code === 'WORKER_STATE_UNAVAILABLE') throw err;
    const otherUsesWindow = Object.entries(state.slots || {}).some(
      ([k, v]) => k !== slot && v && v.windowId === info.windowId
    ) || state.warmPool.some(w => w.windowId === info.windowId);
    if (!await removeIdleTab(info)) throw makeErr('CLEANUP_UNVERIFIED', 'cannot release previous worker');
    if (!otherUsesWindow) {
      state.workerWindowIds = state.workerWindowIds.filter((id) => id !== info.windowId);
    }
    const worker = await createWorkerTab(state, targetUrl);
    const now = Date.now();
    const nextInfo = {
      generation: nextGeneration(), chatId: extractChatIdFromUrl(targetUrl),
      ...worker,
      authUser: targetSlot,
      createdAt: now,
      lastUsedAt: now,
    };
    state.slots[slot] = nextInfo;
    await saveState(state);
    return { switched: true, info: nextInfo, needsWaitTabComplete: true };
  }
}

async function findReusableGeminiTab(authUser) {
  try {
    const tabs = await chrome.tabs.query({ url: "https://gemini.google.com/*" });
    for (const tab of tabs) {
      if (!tab || !tab.id || !tab.url) continue;
      if (/^chrome-error:\/\//i.test(tab.url) || tab.url.includes("/sorry")) continue;
      const foundSlot = extractAuthUserFromUrl(tab.url);
      if (foundSlot === authUser) return tab;
    }
  } catch (_) {}
  return null;
}

const ICON_LIGATURE_PREFIX_RE =
  /^(?:spark|sparkles|auto_awesome|diamond|star|stars|kid_star|grade|workspace_premium|flare|gemini_spark|temp_preferences_custom|magic_button|rocket_launch|crown|add_circle|bolt)\s+(?=\S)/i;

function cleanPlanText(raw) {
  let s = String(raw || "")
    .replace(/[\u200B-\u200D\uFEFF\uFE0E\uFE0F]/g, "")
    .replace(/[\u2720-\u274B\u2605\u2606\u2B50\u2022\u00B7]/g, " ")
    .replace(/\s+/g, " ")
    .trim();
  while (ICON_LIGATURE_PREFIX_RE.test(s)) {
    const next = s.replace(ICON_LIGATURE_PREFIX_RE, "").trim();
    if (!next || next === s) break;
    s = next;
  }
  return s;
}

function isUpgradePromoSignal(text, ariaLabel, href) {
  const combined = cleanPlanText(`${text || ""} ${ariaLabel || ""}`);
  const link = String(href || "");
  if (
    /\u5347\u7ea7\u5230|\u5347\u7ea7\u81f3|\u5347\u7ea7\u4e3a|\u7acb\u5373\u5347\u7ea7|\u9a6c\u4e0a\u5347\u7ea7|\u5347\u7ea7\u4f1a\u5458|\u5347\u7ea7\u5957\u9910|\u5347\u7ea7\u65b9\u6848|\u5347\u7ea7\u8d26\u6237|\u5347\u7ea7\u8d26\u53f7|\u5347\u7ea7|\u8bd5\u7528|\u514d\u8d39\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a|\u8d2d\u4e70|\u7acb\u5373\u4f53\u9a8c|\bupgrade\b|\bupsell\b|\btry\s+(?:gemini|google\s+ai)\b|\bsubscribe\b|\bget\s+(?:google\s+)?ai\b|\bget\s+gemini\b|\bswitch\s+to\b|\bunlock\b|\bmanage\s+plan\b|\bsee\s+plans\b|\bexplore\s+plans?\b/i.test(
      combined
    )
  ) {
    return true;
  }
  if (
    /\/(upgrade|upsell|subscriptions?|plans?|explore-plan)(?:\/|\?|$|#)|one\.google\.com\/(?:about\/ai-premium|explore-plan|plans|u\/\d+\/explore-plan)/i.test(
      link
    )
  ) {
    return true;
  }
  return false;
}

function isModelPickerText(text) {
  const t = cleanPlanText(text);
  if (!t) return false;
  if (/\b\d+\.\d+\b/.test(t)) return true;
  if (/\b(flash|fast|thinking|nano|exp|experimental|preview)\b/i.test(t)) return true;
  if (/\u5feb\u901f|\u601d\u8003|\u63a8\u7406|\u6a21\u578b|\u9009\u62e9\u6a21\u578b|model/i.test(t)) return true;
  return false;
}

function matchCurrentTierBadge(rawText, allowShortAdvanced = false) {
  const t = cleanPlanText(rawText);
  if (!t || t.length > 48) return null;
  if (isUpgradePromoSignal(t, "", "")) return null;
  if (isModelPickerText(t)) return null;

  if (/^(?:google\s+)?(?:gemini\s+)?(?:ai\s+)?ultra(?:\s*(?:\u4f1a\u5458|\u7248|plan|tier))?$/i.test(t)) {
    return { plan: "ultra", evidence: `badge:${t}` };
  }
  if (
    /^(?:google\s+)?(?:gemini\s+)?(?:ai\s+)?pro(?:\s*(?:\u4f1a\u5458|\u7248|plan|tier))?$/i.test(t) ||
    /^gemini\s+advanced$/i.test(t) ||
    (allowShortAdvanced && /^advanced$/i.test(t))
  ) {
    return { plan: "pro", evidence: `badge:${t}` };
  }
  if (/^(?:google\s+)?(?:gemini\s+)?(?:ai\s+)?plus(?:\s*(?:\u4f1a\u5458|\u7248|plan|tier))?$/i.test(t)) {
    return { plan: "plus", evidence: `badge:${t}` };
  }
  return null;
}

// Pure read-only subscription tier classifier (zero guessing, strict promo-vs-badge separation).
// Returns { plan: "ultra"|"pro"|"plus"|"free"|"unknown", planEvidence: string }.
function detectAccountPlan(signals) {
  if (!signals || signals.signedIn === false || signals.captcha) {
    return { plan: "unknown", planEvidence: "" };
  }

  const badges = Array.isArray(signals.badgeCandidates) ? signals.badgeCandidates : [];
  const ctas = Array.isArray(signals.ctaButtons) ? signals.ctaButtons : [];
  const acctLabels = Array.isArray(signals.accountLabels) ? signals.accountLabels : [];

  let foundUltra = null;
  let foundPro = null;
  let foundPlus = null;

  for (const item of badges) {
    if (!item) continue;
    const text = cleanPlanText(item.text || "");
    const aria = cleanPlanText(item.ariaLabel || "");
    const href = String(item.href || "");
    if (item.isUpgradeControl || item.isModelPicker) continue;
    if (isUpgradePromoSignal(text, aria, href)) continue;

    const candidates = [text, aria].filter(Boolean);
    for (const cand of candidates) {
      const hit = matchCurrentTierBadge(cand, Boolean(item.inHeader || item.isBadgeNode));
      if (!hit) continue;
      if (hit.plan === "ultra" && !foundUltra) foundUltra = hit;
      else if (hit.plan === "pro" && !foundPro) foundPro = hit;
      else if (hit.plan === "plus" && !foundPlus) foundPlus = hit;
    }
  }

  if (foundUltra) return { plan: "ultra", planEvidence: foundUltra.evidence };
  if (foundPro) return { plan: "pro", planEvidence: foundPro.evidence };
  if (foundPlus) return { plan: "plus", planEvidence: foundPlus.evidence };

  for (const rawLabel of acctLabels) {
    const label = cleanPlanText(rawLabel);
    if (!label || isUpgradePromoSignal(label, "", "")) continue;
    if (/\bgoogle\s+ai\s+ultra\b|\bgemini\s+ultra\b/i.test(label)) {
      return { plan: "ultra", planEvidence: `account:${label.slice(0, 48)}` };
    }
    if (/\bgoogle\s+ai\s+pro\b|\bgemini\s+advanced\b/i.test(label)) {
      return { plan: "pro", planEvidence: `account:${label.slice(0, 48)}` };
    }
    if (/\bgoogle\s+ai\s+plus\b|\bgemini\s+plus\b/i.test(label)) {
      return { plan: "plus", planEvidence: `account:${label.slice(0, 48)}` };
    }
  }

  const upgradeSignals = [];
  for (const cta of ctas) {
    if (!cta) continue;
    const text = cleanPlanText(cta.text || "");
    const aria = cleanPlanText(cta.ariaLabel || "");
    const href = String(cta.href || "");
    const label = text || aria;
    if (!label && !href) continue;
    if (isUpgradePromoSignal(text, aria, href)) {
      upgradeSignals.push({ text, aria, href, label: label || href });
    }
  }
  for (const item of badges) {
    if (!item || !item.isUpgradeControl) continue;
    const text = cleanPlanText(item.text || "");
    const aria = cleanPlanText(item.ariaLabel || "");
    const label = text || aria;
    if (label && isUpgradePromoSignal(text, aria, item.href || "")) {
      upgradeSignals.push({ text, aria, href: String(item.href || ""), label });
    }
  }

  let freeCtaHit = null;
  let ultraUpgradeHit = null;
  for (const sig of upgradeSignals) {
    const combined = `${sig.text} ${sig.aria}`.trim();
    const shortLabel = (sig.text || sig.aria || "Upgrade").slice(0, 40);
    const hasUltra = /\bultra\b/i.test(combined);
    const isManageOnly =
      /(?:\u7ba1\u7406|manage)/i.test(combined) && !/(?:\u5347\u7ea7|\bupgrade\b)/i.test(combined);

    if (
      /(?:\u5347\u7ea7\u5230|\u5347\u7ea7\u81f3|\u5347\u7ea7\u4e3a|\u5347\u7ea7|upgrade(?:\s+to)?|try|get|subscribe(?:\s+to)?)\s*(?:google\s+)?(?:gemini\s+)?(?:ai\s+)?ultra\b/i.test(
        combined
      ) &&
      !/(?:pro|plus|advanced)/i.test(combined)
    ) {
      if (!ultraUpgradeHit) {
        ultraUpgradeHit = {
          plan: "pro",
          planEvidence: "upgrade-to:Ultra => Pro",
        };
      }
      continue;
    }

    if (isManageOnly) {
      continue;
    }

    const targetsPaidTier =
      /(?:\u5347\u7ea7\u5230|\u5347\u7ea7\u81f3|\u5347\u7ea7\u4e3a|\u5347\u7ea7|\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a|upgrade(?:\s+to)?|try|get|subscribe(?:\s+to)?)\s*(?:google\s+one\s+)?(?:google\s+)?(?:gemini\s+)?(?:ai\s+)?(?:pro|plus|advanced)\b/i.test(
        combined
      ) ||
      /(?:\u5347\u7ea7\u5230|\u5347\u7ea7\u81f3|\u5347\u7ea7\u4e3a|\u5347\u7ea7|\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a|upgrade(?:\s+to)?|try|get)\s*(?:google\s+ai|google\s+one|gemini\s+advanced|gemini\s*\u4f1a\u5458)/i.test(
        combined
      );
    const genericZhUpgrade =
      !hasUltra &&
      (/\u5347\u7ea7|\u514d\u8d39\u8bd5\u7528/.test(combined) ||
        /(?:^|\s)(?:\u7acb\u5373|\u9a6c\u4e0a)?(?:\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a)(?:\u4f1a\u5458|\u5957\u9910|\u65b9\u6848|\u7248\u672c|\u8d26\u53f7|\u8d26\u6237|\u4f53\u9a8c)?(?:\s|$)/.test(
          sig.text
        ) ||
        /(?:^|\s)(?:\u7acb\u5373|\u9a6c\u4e0a)?(?:\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a)(?:\u4f1a\u5458|\u5957\u9910|\u65b9\u6848|\u7248\u672c|\u8d26\u53f7|\u8d26\u6237|\u4f53\u9a8c)?(?:\s|$)/.test(
          sig.aria
        ));
    const genericEnUpgrade =
      !hasUltra &&
      /\b(?:upgrade(?:\s+now|\s+plan|\s+account|\s+to)?|try\s+gemini|get\s+(?:google\s+)?ai|subscribe(?:\s+now)?)\b/i.test(
        combined
      );
    const explicitUpgradeHref =
      !hasUltra &&
      !/(?:\bultra\b|\bmanage\b|\u7ba1\u7406)/i.test(sig.href) &&
      /(?:\/(?:upgrade|upsell|explore-plan)(?:\/|\?|$|#)|one\.google\.com\/(?:about\/ai-premium|explore-plan\/gemini|u\/\d+\/explore-plan\/gemini))/i.test(
        sig.href
      );

    if (targetsPaidTier || genericZhUpgrade || genericEnUpgrade || explicitUpgradeHref) {
      if (!freeCtaHit) {
        freeCtaHit = {
          plan: "free",
          planEvidence:
            explicitUpgradeHref && !targetsPaidTier && !genericZhUpgrade && !genericEnUpgrade
              ? `link:${shortLabel}`
              : `button:${shortLabel}`,
        };
      }
    }
  }

  if (freeCtaHit) return freeCtaHit;
  if (ultraUpgradeHit) return ultraUpgradeHit;

  return { plan: "unknown", planEvidence: "" };
}

async function probeGeminiTabDOM(tabId, opts = {}) {
  const dom = await execAdapter(tabId, "probeGeminiTab", [], {
    world: "ISOLATED",
    ensureHook: Boolean(opts && opts.ensureHook),
  });
  if (!dom) return dom;
  const planInfo = detectAccountPlan(dom.planSignals);
  return {
    hydrated: dom.hydrated,
    layout: dom.layout || "",
    captcha: dom.captcha,
    signedIn: dom.signedIn,
    signedOut: Boolean(dom.signedOut),
    error: dom.error || "",
    hasTaskToggle: Boolean(dom.hasTaskToggle),
    taskReady: Boolean(dom.taskReady),
    actualAuthUser: dom.actualAuthUser,
    email: dom.email,
    displayName: dom.displayName,
    mode: dom.mode,
    isNeon: dom.isNeon,
    plan: planInfo.plan,
    planEvidence: planInfo.planEvidence,
    quotaExhausted: dom.quotaExhausted,
    quotaBanner: dom.quotaBanner,
    url: dom.url,
  };
}

async function probeAuthUserSlot(authUser, sharedProbeWindowId = null) {
  const slot = normalizeAuthUser(authUser, 0);
  const targetUrl = buildGeminiAppUrl(slot);
  const probeUrl = appendWorkerMarker(targetUrl);
  const checkedAt = new Date().toISOString();

  let tabId = null;
  let tempTabId = null;
  let tempWindowId = null;
  let retainProbe = false;
  const isChallenge = (url) => /^https:\/\/(?:[\w-]+\.)*google\.com\/sorry(?:[/?]|$)/i.test(url || "");

  try {
    const existing = await findReusableGeminiTab(slot);
    if (existing && existing.id) {
      tabId = existing.id;
    } else if (sharedProbeWindowId != null) {
      const tab = await chrome.tabs.create({
        windowId: sharedProbeWindowId,
        url: probeUrl,
        active: false,
      });
      tabId = tab.id;
      tempTabId = tab.id;
    } else {
      const win = await createBackgroundWindow(probeUrl, true);
      tempWindowId = win.id;
      tabId = win.tabs?.[0]?.id;
      if (!tabId) throw makeErr("PROBE_TAB_FAILED", `failed to create probe tab for u/${slot}`);
    }

    const isGeminiHostUrl = (u) => {
      try {
        const parsed = new URL(String(u || ""));
        return parsed.protocol === "https:" && parsed.hostname.toLowerCase() === "gemini.google.com";
      } catch (_) {
        return false;
      }
    };
    const isSignInRedirect = (u) => {
      try {
        const parsed = new URL(String(u || ""));
        if (parsed.hostname.toLowerCase() === "accounts.google.com") return true;
        return /\/ServiceLogin|\/InteractiveLogin/i.test(parsed.pathname);
      } catch (_) {
        return /accounts\.google\.com|\/ServiceLogin|\/InteractiveLogin/i.test(String(u || ""));
      }
    };
    const isRestrictedRedirect = (u) => {
      try {
        const parsed = new URL(String(u || ""));
        return (
          parsed.hostname.toLowerCase() === "myaccount.google.com" ||
          /\/restrictions\//i.test(parsed.pathname)
        );
      } catch (_) {
        return /myaccount\.google\.com\/restrictions/i.test(String(u || ""));
      }
    };
    const makeSignedOutResult = (urlVal, errMsg = "") => ({
      authUser: slot,
      ...(cachedProfileId ? { profileId: cachedProfileId } : {}),
      actualAuthUser: null,
      signedIn: false,
      signedOut: isSignInRedirect(urlVal),
      email: "",
      displayName: "",
      mode: "",
      isNeon: false,
      plan: "unknown",
      planEvidence: "",
      quotaExhausted: false,
      quotaBanner: "",
      captcha: false,
      ...(errMsg ? { error: errMsg } : {}),
      url: urlVal,
      checkedAt,
    });
    const makeOffOriginResult = (urlVal) => {
      if (isChallenge(urlVal)) {
        retainProbe = true;
        return { ...makeSignedOutResult(urlVal), captcha: true };
      }
      const reason = isRestrictedRedirect(urlVal)
        ? `account restricted redirect: ${urlVal}`
        : `unexpected redirect URL: ${urlVal}`;
      return makeSignedOutResult(urlVal, reason);
    };

    const loadDeadline = Date.now() + 14000;
    let curTab = await chrome.tabs.get(tabId);
    while (Date.now() < loadDeadline) {
      curTab = await chrome.tabs.get(tabId);
      const curUrl = curTab.url || curTab.pendingUrl || "";
      if (isSignInRedirect(curUrl)) {
        return makeSignedOutResult(curUrl);
      }
      if (isRestrictedRedirect(curUrl)) {
        return makeOffOriginResult(curUrl);
      }
      if (curTab.status === "complete") break;
      await sleep(300);
    }

    curTab = await chrome.tabs.get(tabId);
    const finalUrl = curTab.url || "";
    if (!finalUrl || finalUrl === "about:blank") return makeSignedOutResult("", "PROBE_NAVIGATION_TIMEOUT");
    if (finalUrl.startsWith("chrome-error:")) return makeSignedOutResult("", "PROBE_ERROR_PAGE");
    if (isSignInRedirect(finalUrl)) {
      return makeSignedOutResult(finalUrl);
    }
    if (!isGeminiHostUrl(finalUrl)) {
      return makeOffOriginResult(finalUrl);
    }

    let dom = null;
    for (let attempt = 0; attempt < 14; attempt++) {
      try {
        const liveTab = await chrome.tabs.get(tabId);
        const liveUrl = (liveTab && (liveTab.url || liveTab.pendingUrl)) || "";
        if (isSignInRedirect(liveUrl)) {
          return makeSignedOutResult(liveUrl);
        }
        if (liveUrl && !isGeminiHostUrl(liveUrl)) {
          return makeOffOriginResult(liveUrl);
        }
        dom = await probeGeminiTabDOM(tabId, { ensureHook: tempTabId != null || tempWindowId != null });
        if (dom && (isSignInRedirect(dom.url) || dom.signedOut || dom.error)) {
          break;
        }
        const planResolved = Boolean(dom && dom.plan && dom.plan !== "unknown");
        if (
          dom &&
          (dom.captcha || dom.quotaExhausted ||
            (dom.layout && dom.email && planResolved) ||
            (!dom.signedIn && dom.hydrated && attempt >= 2) ||
            (dom.layout && dom.signedIn && planResolved && attempt >= 3) ||
            (dom.layout && dom.signedIn && dom.email && attempt >= 10) ||
            (dom.signedIn && dom.hydrated && !dom.isNeon && !dom.layout && attempt >= 8))
        ) {
          break;
        }
      } catch (err) {
        const errMsg = String((err && err.message) || err || "");
        if (/showing error page|chrome-error:/i.test(errMsg)) return makeSignedOutResult("", "PROBE_ERROR_PAGE");
        if (/Cannot access contents of url|Extension manifest must request permission/i.test(errMsg)) {
          const latestTab = await chrome.tabs.get(tabId).catch(() => null);
          const latestUrl = (latestTab && (latestTab.url || latestTab.pendingUrl)) || finalUrl;
          return makeOffOriginResult(latestUrl);
        }
        if (attempt >= 12) {
          throw err;
        }
      }
      await sleep(600);
    }

    if (!dom) {
      throw makeErr("PROBE_EMPTY", `unable to read DOM for u/${slot}`);
    }
    retainProbe = Boolean(dom.captcha);

    // Gemini defaults to Chat mode on fresh /u/N/app pages; verify real Neon Task Mode
    // by clicking the Tasks toggle inside a background temp tab (never clicking user tabs).
    const isTempProbeTab = tempTabId != null || tempWindowId != null;
    if (dom.signedIn && !dom.captcha && !dom.quotaExhausted && !dom.isNeon) {
      let verifyTabId = isTempProbeTab ? tabId : null;
      let verifyTempWinId = null;
      let verifyTempTabId = null;
      try {
        if (verifyTabId == null) {
          if (sharedProbeWindowId != null) {
            const vt = await chrome.tabs.create({
              windowId: sharedProbeWindowId,
              url: probeUrl,
              active: false,
            });
            verifyTabId = vt && vt.id != null ? vt.id : null;
            verifyTempTabId = verifyTabId;
          } else {
            const vw = await createBackgroundWindow(probeUrl, true);
            verifyTempWinId = vw.id;
            verifyTabId = vw.tabs?.[0]?.id ?? null;
          }
          if (verifyTabId != null) {
            await waitTabComplete(verifyTabId, 12000);
          }
        }
        if (verifyTabId != null) {
          const prepare = async () => {
            const tab = await chrome.tabs.get(verifyTabId);
            return withWindowOp(tab.windowId, {}, async () => {
              const current = await chrome.tabs.get(verifyTabId);
              if (isChallenge(current.url)) return { captcha: true };
              if (current.windowId !== tab.windowId || parseDiscoverableGeminiTab(current.url)?.authUser !== slot) return null;
              await requireBackgroundWindow(current.windowId);
              return execAdapter(verifyTabId, "prepareNeon", [], { ensureHook: true });
            });
          };
          const ready = p => p?.isTaskMode && p.isNeon && p.layout && !p.clickedTask && !p.clickedModeSwitcher && !p.clickedNeonOption;
          let prep;
          for (let i = 0; i < 24; i++) {
            prep = await prepare();
            if (!prep || prep.captcha || prep.signedOut || prep.quotaExhausted || prep.errorCode === "GEMINI_CAPTCHA" || ready(prep)) break;
            if (i < 23) await sleep(600);
          }
          if (prep?.captcha || prep?.errorCode === "GEMINI_CAPTCHA") {
            dom.captcha = true;
          } else if (prep?.quotaExhausted) {
            dom.quotaExhausted = true;
          } else if (prep?.signedOut) {
            dom.signedIn = false;
            dom.signedOut = true;
          } else if (ready(prep)) {
            dom.layout = prep.layout;
            dom.isNeon = true;
            dom.taskReady = true;
            if (prep.mode) {
              dom.mode = prep.mode;
            }
            for (let r = 0; r < 3 && (!dom.plan || dom.plan === "unknown" || !dom.email); r++) {
              const refreshed = await probeGeminiTabDOM(verifyTabId, { ensureHook: false }).catch(() => null);
              if (refreshed) {
                if (refreshed.plan && refreshed.plan !== "unknown") {
                  dom.plan = refreshed.plan;
                  dom.planEvidence = refreshed.planEvidence || "";
                }
                if (!dom.email && refreshed.email) {
                  dom.email = refreshed.email;
                }
                if (!dom.displayName && refreshed.displayName) {
                  dom.displayName = refreshed.displayName;
                }
              }
              if ((!dom.plan || dom.plan === "unknown" || !dom.email) && r < 2) {
                await sleep(500);
              }
            }
          }
        }
      } catch (err) {
        if (['WORKER_WINDOW_VISIBLE', 'WORKER_VIEWPORT_UNAVAILABLE', 'TAB_WINDOW_MISMATCH'].includes(err?.code)) throw err;
        // Keep original conservative probe result if verification fails.
      } finally {
        if (verifyTabId != null) {
          const current = await chrome.tabs.get(verifyTabId).catch(() => null);
          if (isChallenge(current?.url)) dom.captcha = true;
          if (verifyTabId === tabId) retainProbe = Boolean(dom.captcha);
          else if (!dom.captcha && (verifyTempWinId != null || verifyTempTabId != null)) {
            await chrome.tabs.remove(verifyTabId).catch(() => {});
          }
        }
      }
    }

    return {
      authUser: slot,
      ...(cachedProfileId ? { profileId: cachedProfileId } : {}),
      actualAuthUser: dom.actualAuthUser ?? parseDiscoverableGeminiTab(dom.url || finalUrl)?.authUser ?? null,
      layout: dom.layout || "",
      signedIn: Boolean(dom.signedIn),
      signedOut: Boolean(dom.signedOut),
      email: dom.email || "",
      displayName: dom.displayName || "",
      mode: dom.mode || "",
      isNeon: Boolean(dom.isNeon),
      taskReady: Boolean(dom.taskReady),
      plan: dom.plan || "unknown",
      planEvidence: dom.planEvidence || "",
      quotaExhausted: Boolean(dom.quotaExhausted),
      quotaBanner: dom.quotaBanner || "",
      captcha: Boolean(dom.captcha),
      ...(dom.error ? { error: dom.error } : {}),
      url: dom.url || finalUrl,
      checkedAt,
    };
  } finally {
    if (!retainProbe && tabId != null && (tempWindowId != null || tempTabId != null)) {
      const current = await chrome.tabs.get(tabId).catch(() => null);
      if (current && !isChallenge(current.url)) {
        const wins = tempWindowId != null && typeof chrome.windows?.getAll === "function"
          ? await chrome.windows.getAll({ windowTypes: ["normal"] }).catch(() => [])
          : null;
        if (tempWindowId != null && Array.isArray(wins) && wins.length <= 1) {
          // Keep the lone minimized anchor window on about:blank so Chrome does not unload the profile mid-RPC.
          await chrome.tabs.update(tabId, { url: "about:blank" }).catch(() => {});
        } else {
          await chrome.tabs.remove(tabId).catch(() => {});
        }
      }
    }
  }
}

// Must be called inside withStateLock to prevent concurrent worker.open races and orphan windows.
async function openWorkerSlotLocked(params) {
  const slot = String(params.slot || "default").trim();
  const hasExplicitAuthUser =
    params.authUser !== undefined && params.authUser !== null && params.authUser !== "";
  const desiredAuthUser = hasExplicitAuthUser
    ? normalizeAuthUser(params.authUser, 0)
    : extractAuthUserFromUrl(params.url);
  const effectiveAuthUser = desiredAuthUser !== null ? desiredAuthUser : 0;
  const targetUrl = appendWorkerMarker(
    buildGeminiAppUrl(effectiveAuthUser, params.url || "")
  );
  const state = await pruneState(await loadState());
  if (state.slots[slot]) {
    let existing = state.slots[slot];
    if (existing.submitUnknown) throw makeErr("SUBMIT_UNKNOWN", "previous submission requires review");
    if (existing.ownsWindow === false) throw makeErr("WORKER_WINDOW_DETACHED", "Worker no longer owns the window");
    await requireBackgroundWindow(existing.windowId);
    if (!existing.generation) existing.generation = nextGeneration();
    let switchedAccount = false;
    let needsWaitTabComplete = false;
    if (desiredAuthUser !== null && existing.authUser !== desiredAuthUser) {
      const sw = await switchSlotAuthUserIfNeeded(
        state,
        slot,
        existing,
        desiredAuthUser,
        params.url || ""
      );
      switchedAccount = sw.switched;
      existing = sw.info;
      needsWaitTabComplete = Boolean(sw.needsWaitTabComplete);
    } else {
      existing.lastUsedAt = Date.now();
      state.slots[slot] = existing;
      await saveState(state);
    }
    return {
      kind: "existing",
      slot,
      switchedAccount,
      needsWaitTabComplete,
      effectiveAuthUser,
      targetUrl,
      info: existing,
    };
  }

  const rawMaxConc = Number(params.maxConcurrentPerAccount);
  const maxPerAccount = Number.isFinite(rawMaxConc) && rawMaxConc >= 1
    ? Math.min(Math.floor(rawMaxConc), 16)
    : DEFAULT_MAX_SLOTS_PER_ACCOUNT;
  const hasActiveSlotSet = Array.isArray(params.activeSlots);
  const activeSlotSet = hasActiveSlotSet
    ? new Set(params.activeSlots.map((s) => String(s || "").trim()).filter(Boolean))
    : null;

  const isEvictableSlot = (slotId, info) => {
    if (!info || slotId === slot) return false;
    if (windowOps.has(info.windowId)) return false;
    if (getTabActiveRequestCount(info.tabId) > 0) return false;
    const ageMs = Date.now() - Number(info.lastUsedAt || info.createdAt || 0);
    const isEphemeralSlot = Boolean(info.ephemeral) || /-eph-/.test(slotId);
    if (info.submitUnknown || info.draftReview) {
      // Retain recent review-flagged tabs for inspection, but reclaim abandoned ephemeral tabs after 30m.
      if (!(hasActiveSlotSet && !activeSlotSet.has(slotId) && isEphemeralSlot && ageMs >= STALE_REVIEW_EVICT_MS)) {
        return false;
      }
    }
    if (hasActiveSlotSet) {
      return !activeSlotSet.has(slotId);
    }
    return isEphemeralSlot && ageMs >= IDLE_EPHEMERAL_EVICT_MS;
  };

  const evictOldestIdleSlot = async (sameUserOnly) => {
    const candidates = Object.entries(state.slots || {})
      .filter(([slotId, info]) => {
        if (!isEvictableSlot(slotId, info)) return false;
        if (sameUserOnly && normalizeAuthUser(info.authUser, 0) !== effectiveAuthUser) return false;
        return true;
      })
      .sort((a, b) => Number(a[1].lastUsedAt || a[1].createdAt || 0) - Number(b[1].lastUsedAt || b[1].createdAt || 0));
    for (const [slotId, info] of candidates) {
      const removed = await removeIdleTab(info);
      if (!removed) continue;
      forgetReleasedSlot(state, slotId);
      const stillUsed =
        Object.values(state.slots || {}).some((v) => v && v.windowId === info.windowId) ||
        (state.warmPool || []).some((v) => v && v.windowId === info.windowId);
      if (!stillUsed) {
        state.workerWindowIds = (state.workerWindowIds || []).filter((id) => id !== info.windowId);
      }
      await saveState(state);
      return true;
    }
    return false;
  };

  const countSlotsForAuthUser = () =>
    Object.values(state.slots || {}).filter(
      (info) => info && normalizeAuthUser(info.authUser, 0) === effectiveAuthUser
    ).length;

  while (countSlotsForAuthUser() >= maxPerAccount) {
    if (!await evictOldestIdleSlot(true)) {
      throw makeErr(
        "MAX_SLOTS_REACHED",
        `concurrent slot limit (${maxPerAccount}) reached for u/${effectiveAuthUser}; close an idle slot first`
      );
    }
  }
  while (Object.keys(state.slots || {}).length >= MAX_SLOTS_PER_PROFILE_CAP) {
    if (!await evictOldestIdleSlot(false)) {
      throw makeErr(
        "MAX_SLOTS_REACHED",
        `profile slot safety cap (${MAX_SLOTS_PER_PROFILE_CAP}) reached; close an idle slot first`
      );
    }
  }

  // Reuse only the tab and window. A new conversation needs a new document.
  const wantsSpecificChat = Boolean(extractChatIdFromUrl(targetUrl));
  if (!params.freshWorker && !wantsSpecificChat && Array.isArray(state.warmPool) && state.warmPool.length > 0) {
    let warmIdx = -1;
    for (const [index, entry] of state.warmPool.entries()) {
      if (!entry || entry.ownsWindow === false || entry.needsViewport || windowOps.has(entry.windowId) ||
          normalizeAuthUser(entry.authUser, 0) !== effectiveAuthUser) continue;
      if (params.edgeRender === true || entry.edgeExclusive) {
        const win = await chrome.windows.get(entry.windowId, {populate:true});
        const tab = win.tabs?.[0];
        if (win.id !== entry.windowId || !isBackgroundWindow(win) || win.tabs?.length !== 1 ||
            !tab.active || tab.pendingUrl || !matchesManagedPage(tab, entry)) continue;
      }
      warmIdx = index;
      break;
    }
    if (warmIdx >= 0) {
      await requireBackgroundWindow(state.warmPool[warmIdx].windowId);
      const [warm] = state.warmPool.splice(warmIdx, 1);
      const now = Date.now();
      const recycledInfo = {
        generation: nextGeneration(),
        recycled: true,
        resetPending: true,
        tabId: warm.tabId,
        windowId: warm.windowId,
        ownsWindow: warm.ownsWindow !== false,
        ...(params.edgeRender === true || warm.edgeExclusive ? {edgeExclusive:true} : {}),
        ...(params.ephemeral === true ? {ephemeral:true} : {}),
        authUser: effectiveAuthUser,
        createdAt: warm.parkedAt || now,
        lastUsedAt: now,
      };
      if (recycledInfo.ownsWindow && warm.windowId != null && !state.workerWindowIds.includes(warm.windowId)) {
        state.workerWindowIds.push(warm.windowId);
      }
      state.slots[slot] = recycledInfo;
      await saveState(state);
      return {
        kind: "recycled",
        slot,
        switchedAccount: false,
        needsWaitTabComplete: false,
        parked: warm,
        effectiveAuthUser,
        targetUrl,
        info: recycledInfo,
      };
    }
  }

  // Keep total managed worker tabs (active + warmPool) within the dynamic per-profile budget
  // by evicting the oldest warm idle tab before spawning a new one.
  const maxManagedTabs = Math.min(
    MAX_SLOTS_PER_PROFILE_CAP,
    Math.max(maxPerAccount, Object.keys(state.slots).length + 1)
  );
  while (
    Object.keys(state.slots).length + (state.warmPool ? state.warmPool.length : 0) >=
      maxManagedTabs &&
    state.warmPool &&
    state.warmPool.length > 0
  ) {
    const index = state.warmPool.findIndex(entry => !windowOps.has(entry.windowId));
    if (index < 0) throw makeErr('SLOT_BUSY', 'all parked windows are busy');
    const [evicted] = state.warmPool.splice(index, 1);
    if (!evicted) continue;
    const stillUsed =
      Object.values(state.slots || {}).some((v) => v && v.windowId === evicted.windowId) ||
      state.warmPool.some((v) => v && v.windowId === evicted.windowId);
    if (!await removeIdleTab(evicted)) throw makeErr('CLEANUP_UNVERIFIED', 'could not release parked worker');
    if (!stillUsed) {
      state.workerWindowIds = state.workerWindowIds.filter((id) => id !== evicted.windowId);
    }
  }

  const worker = await createWorkerTab(state, targetUrl, params.edgeRender === true);
  const now = Date.now();
  const createdInfo = {
    generation: nextGeneration(), chatId: extractChatIdFromUrl(targetUrl),
    ...worker,
    ...(params.ephemeral === true ? {ephemeral:true} : {}),
    authUser: effectiveAuthUser,
    createdAt: now,
    lastUsedAt: now,
  };
  state.slots[slot] = createdInfo;
  try {
    await saveState(state);
  } catch (err) {
    if (params.evidence) Object.assign(params.evidence, {tabId:worker.tabId,windowId:worker.windowId,generation:createdInfo.generation});
    const win = await chrome.windows.get(worker.windowId).catch(() => null);
    const tab = await chrome.tabs.get(worker.tabId).catch(() => null);
    const initial = tab?.url === targetUrl || (tab?.url === 'about:blank' && tab.pendingUrl === targetUrl);
    const owned = worker.ownsWindow && isBackgroundWindow(win) && initial && tab.id === worker.tabId &&
      tab.windowId === worker.windowId && (!tab.pendingUrl || tab.pendingUrl === targetUrl);
    const removed = owned && await chrome.tabs.remove(worker.tabId).then(() => true, () => false);
    if (!removed) {
      throw makeErr('CLEANUP_UNVERIFIED', 'worker state not saved; could not verify release of the new tab');
    }
    clearTabRequestStats(worker.tabId);
    throw err;
  }
  return {
    kind: "created",
    slot,
    switchedAccount: false,
    needsWaitTabComplete: true,
    effectiveAuthUser,
    targetUrl,
    info: createdInfo,
  };
}

function matchesManagedPage(tab, info) {
  if (!tab || tab.id !== info.tabId || tab.windowId !== info.windowId) return false;
  const urls = [tab.url, tab.pendingUrl].filter(Boolean);
  return urls.length > 0 && urls.every(url => {
    const page = parseDiscoverableGeminiTab(url);
    return page && (info.authUser == null || info.authUser === page.authUser) &&
      (!info.chatId || extractChatIdFromUrl(url) === info.chatId);
  });
}

async function resetRecycledWorker(opened, params) {
  const { info, slot, parked } = opened;
  const url = buildGeminiAppUrl(info.authUser);
  await withActiveWorker(slot, info, params, async () => {
    const previous = await execAdapter(info.tabId, "workerDocument", [true]);
    if (previous?.code === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
    if (!previous?.marked || getTabActiveRequestCount(info.tabId, true)) {
      throw makeErr(previous?.code || "WORKER_BUSY", "parked page is not idle");
    }
    await validateWorker(slot, info, params);
    const tab = await chrome.tabs.get(info.tabId);
    if (!matchesManagedPage(tab, parked) || tab.pendingUrl) {
      throw makeErr("WORKER_PAGE_CHANGED", "parked page changed before navigation");
    }
    checkBudget(params);
    if (tab.url === url) await chrome.tabs.reload(info.tabId);
    else await chrome.tabs.update(info.tabId, { url });
  });
  // A complete tab can still be the outgoing document until navigation commits.
  const end = Date.now() + 20000;
  while (Date.now() < end) {
    checkBudget(params);
    const tab = await chrome.tabs.get(info.tabId);
    if (!tab || tab.windowId !== info.windowId) throw makeErr("TAB_WINDOW_MISMATCH", "recycled tab moved");
    if (tab.status === "complete" && !tab.pendingUrl) {
      const current = parseDiscoverableGeminiTab(tab.url);
      if (/google\.com\/sorry/i.test(tab.url)) await surfaceCaptchaWindow(slot, info);
      assertTabNotBlockedUrl(tab);
      if (!current || current.authUser !== info.authUser) throw makeErr("WORKER_PAGE_CHANGED", "unexpected navigation");
      const state = await execAdapter(info.tabId, "workerDocument", []).catch(err => {
        if (!isRecoverableTabError(err)) throw err;
        return null;
      });
      if (state?.code === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
      if (state?.code) throw makeErr(state.code, "recycled tab was not reset");
      if (state?.ready) {
        if (!/^\/(?:u\/\d+\/)?app\/?$/.test(new URL(tab.url).pathname)) {
          throw makeErr("CONVERSATION_CHANGED", "new conversation did not open at the app root");
        }
        await silentContractProbe(info.tabId, slot, "worker.open", { hydrateGraceMs: contractHydrationGraceMs });
        await validateWorker(slot, info, params);
        const finalTab = await chrome.tabs.get(info.tabId);
        if (finalTab.status !== "complete" || finalTab.pendingUrl || finalTab.url !== tab.url) continue;
        const final = await execAdapter(info.tabId, "workerDocument", []);
        if (final?.code === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
        if (!final?.ready) throw makeErr(final?.code || "WORKER_RESET_PENDING", "recycled document changed");
        await validateWorker(slot, info, params);
        await updateBinding(slot, info, { resetPending: false });
        return finalTab;
      }
    }
    await sleep(250);
  }
  throw makeErr("WORKER_RESET_TIMEOUT", "new document did not become ready");
}

async function removeIdleTab(info) {
  if (!Number.isInteger(info.tabId)) return false;
  const win = await chrome.windows.get(info.windowId).catch(() => null);
  if (!isBackgroundWindow(win)) return false;
  const tab = await chrome.tabs.get(info.tabId).catch(() => null);
  if (tab?.pendingUrl || !matchesManagedPage(tab, info)) return false;
  try {
    await chrome.tabs.remove(info.tabId);
    return true;
  } catch (_) { return false; }
}

async function closePlannedTabs(plan) {
  const removed = new Set();
  const wid = plan.windowId;
  const win = await chrome.windows.get(wid, { populate: true }).catch(() => null);
  if (!isBackgroundWindow(win)) return { removed };
  const ids = new Map(plan.tabsToClose.filter(t => t.windowId === wid).map(t => [t.tabId, t]));
  if (!ids.size) return { removed };
  if (plan.windowsToClose.includes(wid) && win.tabs?.length === ids.size &&
      win.tabs.every(t => !t.pendingUrl && ids.has(t.id) && matchesManagedPage(t, ids.get(t.id)))) {
    try {
      await chrome.windows.remove(wid);
      return { removed: new Set(ids.keys()), closedWindowId: wid };
    } catch (_) {}
  }
  for (const info of ids.values()) if (await removeIdleTab(info)) removed.add(info.tabId);
  return { removed };
}

function forgetReleasedSlot(state, slot) {
  const info = state.slots[slot];
  pendingUploads.delete(slot);
  clearSlotContractProbe(slot, info.tabId);
  clearTabRequestStats(info.tabId);
  delete state.slots[slot];
}

function dropUnusedWindow(state, wid) {
  if (![...Object.values(state.slots), ...state.warmPool].some(t => t.windowId === wid && t.ownsWindow !== false)) {
    state.workerWindowIds = state.workerWindowIds.filter(id => id !== wid);
  }
}

async function closeInactiveWorkers(params, idleMs) {
  const excluded = new Set(Array.isArray(params.excludeSlots) ? params.excludeSlots.map(s => String(s).trim()) : []);
  const cutoff = Date.now() - idleMs;
  for (const name of activeSlots) excluded.add(name);
  const snapshot = await withStateLock(() => loadState().then(pruneState));
  const windows = new Set([...Object.values(snapshot.slots), ...snapshot.warmPool].map(t => t.windowId));
  const closedSlots = [], closedWindowIds = [];
  let closedCount = 0;
  for (const wid of windows) {
    if (windowOps.has(wid)) continue;
    await withWindowOp(wid, params, () => withStateLock(async () => {
      const state = await loadState();
      const slots = Object.entries(state.slots).filter(([name, info]) => info.windowId === wid && !excluded.has(name) &&
        !activeSlots.has(name) && !pendingRenders.has(name) && sameBinding(snapshot.slots[name], info) && !info.submitUnknown && !info.draftReview &&
        !info.uploadCount && !info.resetPending && (!idleMs || (info.lastUsedAt || info.createdAt || 0) <= cutoff));
      const warm = state.warmPool.filter(t => t.windowId === wid && (!idleMs || (t.parkedAt || 0) <= cutoff) &&
        snapshot.warmPool.some(old => sameBinding(old, t) && old.parkedAt === t.parkedAt));
      const tabsToClose = [...slots.map(([, t]) => t), ...warm];
      if (!tabsToClose.length) return;
      for (const [name] of slots) activeSlots.add(name);
      try {
        checkBudget(params);
        const { removed, closedWindowId } = await closePlannedTabs({ windowId: wid, tabsToClose, windowsToClose: state.workerWindowIds });
        closedCount += removed.size;
        if (closedWindowId != null) closedWindowIds.push(closedWindowId);
        for (const [name, info] of slots) {
          if (!removed.has(info.tabId)) continue;
          forgetReleasedSlot(state, name);
          closedSlots.push(name);
        }
        for (const t of warm) if (removed.has(t.tabId)) clearTabRequestStats(t.tabId);
        state.warmPool = state.warmPool.filter(t => !removed.has(t.tabId));
        dropUnusedWindow(state, wid);
        await saveState(state);
      } finally {
        for (const [name] of slots) activeSlots.delete(name);
      }
    }));
  }
  const remainingSlots = await withStateLock(async () => Object.keys((await loadState()).slots));
  return { closedSlots, closedWindowIds, closedCount, remainingSlots };
}

let reloadPending = false;
let activeRPCs = 0;
async function dispatchRPC(method, params) {
  if (reloadPending) throw makeErr("EXT_RELOADING", "extension is reloading");
  activeRPCs++;
  try {
    return await dispatchChecked(method, params);
  } finally { activeRPCs--; }
}

async function dispatchChecked(method, params) {
  checkBudget(params);
  if (!method.startsWith("worker.") || (method === "worker.close" && params.all) || method === "worker.closeIdle" || method === "worker.inspect" || method === "worker.contractProbe") {
    return runRPC(method, params);
  }
  const slot = String(params.slot || "default").trim();
  if (activeSlots.has(slot)) throw makeErr("SLOT_BUSY", "an operation is in progress on this slot");
  const render = pendingRenders.get(slot);
  const finishing = method === 'worker.edgeRender' && params.phase === 'finish';
  if (render && (!finishing || params.marker !== render.marker || params.generation !== render.binding.generation)) {
    throw makeErr('SLOT_BUSY', 'worker rendering is in progress');
  }
  if (finishing && !render) throw makeErr('WORKER_PAGE_CHANGED', 'render session expired');
  activeSlots.add(slot);
  try {
    if (method !== "worker.close") {
      const bound = (await loadState()).slots[slot];
      if (bound?.resetPending) throw makeErr("WORKER_RESET_PENDING", "recycled worker requires review");
      if (method !== 'worker.poll' && bound?.draftReview) throw makeErr(bound.draftReview, 'editor requires review');
      if (method !== "worker.poll" && bound?.submitUnknown) throw makeErr("SUBMIT_UNKNOWN", "previous submission requires review");
      if (method !== 'worker.poll' && bound && uploadUnconfirmed(slot, bound)) throw makeErr('UPLOAD_UNKNOWN', 'previous upload requires review');
    }
    const result = await runRPC(method, params);
    if (params.evidence && result) {
      if (result.windowState) {
        params.evidence.backgroundWindow = result.windowState === "minimized" &&
          (result.windowFocused ?? result.focused) === false;
      }
      for (const k of ["tabId", "windowId", "generation", "polls", "activeFetches"]) {
        if (Number.isSafeInteger(result[k])) params.evidence[k] = result[k];
      }
    }
    return result;
  } finally {
    if (finishing) {
      clearTimeout(render.timer);
      pendingRenders.delete(slot);
    }
    activeSlots.delete(slot);
  }
}

async function runRPC(method, params) {
  const evidence = params.evidence || {};
  switch (method) {
    case "profile.setId": {
      const nextId = String(params.newProfileId || "").trim();
      const saved = await setProfileId(nextId);
      setTimeout(() => { forceReconnectWS().catch(() => {}); }, 150);
      return { ok: true, profileId: saved };
    }
    case "extension.reloadIdle": {
      if (!params.profileId || params.profileId !== (cachedProfileId || "default") || !params.buildId || params.buildId !== (await buildInfo()).buildId) {
        throw makeErr("EXT_PROFILE_CHANGED", "reload requires the current profile and loaded build");
      }
      const state = await withStateLock(syncWorkerState);
      checkBudget(params);
      if (activeRPCs !== 1 || activeSlots.size || Object.keys(state.slots).length || pendingUploads.size) {
        throw makeErr("SLOT_BUSY", "active or retained worker prevents reload");
      }
      reloadPending = true;
      setTimeout(() => chrome.runtime.reload(), 250);
      return { scheduled: true };
    }
    case "ping": {
      const state = await withStateLock(syncWorkerState);
      return {
        pong: true,
        ...await buildInfo(),
        extensionId: chrome.runtime.id,
        version: getExtensionVersion(),
        workerWindowIds: state.workerWindowIds,
        slots: state.slots,
        warmPoolCount: Array.isArray(state.warmPool) ? state.warmPool.length : 0,
      };
    }

    case "windows.summary": {
      const state = await withStateLock(() => loadState().then(pruneState));
      const workerSet = new Set(state.workerWindowIds);
      const wins = await chrome.windows.getAll({ populate: true });
      return {
        workerWindowIds: state.workerWindowIds,
        windows: wins.map((w) => ({
          id: w.id,
          state: w.state,
          focused: Boolean(w.focused),
          tabCount: Array.isArray(w.tabs) ? w.tabs.length : 0,
          isWorkerWindow: workerSet.has(w.id),
        })),
      };
    }

    case "worker.open": {
      evidence.stage = "OPEN";
      const opened = await withStateLock(() => openWorkerSlotLocked(params));
      const { generation } = opened.info;
      if (opened.needsWaitTabComplete) {
        await waitTabComplete(opened.info.tabId, 20000, opened, params);
      }
      if (opened.kind === "recycled") {
        const recInfo = opened.info;
        const tab = await resetRecycledWorker(opened, params);
        const win = await chrome.windows.get(tab.windowId);
        const currentUrl = (tab && tab.url) || opened.targetUrl;
        return {
          slot: opened.slot,
          reused: true,
          fromWarmPool: true,
          generation,
          newChatMethod: "new_document",
          switchedAccount: false,
          authUser: opened.effectiveAuthUser,
          actualAuthUser: extractAuthUserFromUrl(currentUrl),
          url: currentUrl,
          chatId: extractChatIdFromUrl(currentUrl),
          windowId: tab.windowId,
          tabId: tab.id,
          ownsWindow: recInfo.ownsWindow !== false,
          windowState: win.state,
          focused: Boolean(win.focused),
          windowBounds:
            win && typeof win.width === "number" && typeof win.height === "number"
              ? { left: Number(win.left) || 0, top: Number(win.top) || 0, width: win.width, height: win.height }
              : null,
        };
      }

      if (opened.kind === "existing") {
        const existing = opened.info;
        const tab = await chrome.tabs.get(existing.tabId);
        const win = await chrome.windows.get(tab.windowId);
        const currentUrl = tab.url || "";
        let snapshot = null;
        if (
          currentUrl &&
          /gemini\.google\.com/i.test(currentUrl) &&
          !/^chrome-error:\/\//i.test(currentUrl)
        ) {
          try {
            snapshot = await inspectWorkerTabDOM(existing.tabId);
          } catch (_) {}
          await silentContractProbe(existing.tabId, opened.slot, "worker.open", {
            hydrateGraceMs: opened.needsWaitTabComplete ? contractHydrationGraceMs : 0,
          });
        }
        return {
          slot: opened.slot,
          reused: !opened.switchedAccount,
          needsViewport: Boolean(existing.needsViewport),
          generation,
          switchedAccount: opened.switchedAccount,
          authUser:
            typeof existing.authUser === "number" ? existing.authUser : opened.effectiveAuthUser,
          actualAuthUser:
            snapshot && snapshot.actualAuthUser !== undefined
              ? snapshot.actualAuthUser
              : extractAuthUserFromUrl(currentUrl),
          url: (snapshot && snapshot.url) || currentUrl,
          chatId: (snapshot && snapshot.chatId) || extractChatIdFromUrl(currentUrl),
          windowId: tab.windowId,
          tabId: tab.id,
          ownsWindow: existing.ownsWindow !== false,
          windowState: win.state,
          focused: Boolean(win.focused),
          windowBounds:
            win && typeof win.width === "number" && typeof win.height === "number"
              ? { left: Number(win.left) || 0, top: Number(win.top) || 0, width: win.width, height: win.height }
              : null,
          snapshot,
        };
      }

      const latestTab = await chrome.tabs.get(opened.info.tabId);
      const latestWin = await chrome.windows.get(opened.info.windowId);
      const openedUrl = (latestTab && latestTab.url) || opened.targetUrl;
      if (!opened.info.needsViewport) await silentContractProbe(opened.info.tabId, opened.slot, "worker.open", {
        hydrateGraceMs: contractHydrationGraceMs,
      });

      return {
        slot: opened.slot,
        reused: false,
        needsViewport: Boolean(opened.info.needsViewport),
        generation,
        switchedAccount: false,
        authUser: opened.effectiveAuthUser,
        actualAuthUser: extractAuthUserFromUrl(openedUrl),
        url: openedUrl,
        chatId: extractChatIdFromUrl(openedUrl),
        windowId: opened.info.windowId,
        tabId: opened.info.tabId,
        ownsWindow: opened.info.ownsWindow !== false,
        windowState: latestWin.state,
        focused: Boolean(latestWin.focused),
        windowBounds:
          latestWin && typeof latestWin.width === "number" && typeof latestWin.height === "number"
            ? { left: Number(latestWin.left) || 0, top: Number(latestWin.top) || 0, width: latestWin.width, height: latestWin.height }
            : null,
      };
    }

    case "worker.inspect": {
      const slot = String(params.slot || "default").trim();
      const lookup = await withStateLock(async () => {
        const state = await pruneState(await loadState());
        const info = state.slots[slot];
        if (!info || !info.tabId) {
          return { missing: true, reason: "SLOT_NOT_FOUND" };
        }
        const tab = await lookupWorkerTab(info);
        if (tab) return { missing: false, info, tab };
        forgetReleasedSlot(state, slot);
        await saveState(state);
        return { missing: true, reason: "TAB_CLOSED" };
      });
      if (lookup.missing) {
        return {
          exists: false,
          alive: false,
          slot,
          reason: lookup.reason,
        };
      }
      const { info, tab } = lookup;
      if (params.generation && params.generation !== info.generation) throw makeErr('SLOT_CHANGED', 'stale inspection');
      const tabUrl = tab.url || tab.pendingUrl || "";
      const slotAuthUser = typeof info.authUser === "number" ? info.authUser : null;
      if (/^chrome-error:\/\//i.test(tabUrl)) {
        return {
          exists: true,
          alive: false,
          slot,
          tabId: info.tabId,
          windowId: info.windowId,
          slotAuthUser,
          actualAuthUser: extractAuthUserFromUrl(tabUrl),
          url: tabUrl,
          chatId: "",
          errorPage: true,
          reason: "ERROR_PAGE",
        };
      }
      if (/accounts\.google\.com/i.test(tabUrl)) {
        return {
          exists: true,
          alive: false,
          slot,
          tabId: info.tabId,
          windowId: info.windowId,
          slotAuthUser,
          actualAuthUser: extractAuthUserFromUrl(tabUrl),
          url: tabUrl,
          chatId: "",
          signedOut: true,
          reason: "SIGNED_OUT_REDIRECT",
        };
      }
      if (tabUrl && !/gemini\.google\.com/i.test(tabUrl)) {
        return {
          exists: true,
          alive: false,
          slot,
          tabId: info.tabId,
          windowId: info.windowId,
          slotAuthUser,
          actualAuthUser: extractAuthUserFromUrl(tabUrl),
          url: tabUrl,
          chatId: "",
          reason: "NON_GEMINI_URL",
        };
      }
      await validateWorker(slot, info, params);
      const dom = await inspectWorkerTabDOM(info.tabId);
      if (dom?.diagnostics?.quill && info.ownsWindow === true) dom.diagnostics.scheduling = await renderingStats(info);
      await validateWorker(slot, info, params);
      return {
        exists: true,
        alive: Boolean(!dom.captcha && !dom.signedOut && !dom.errorPage),
        generation: info.generation,
        slot,
        tabId: info.tabId,
        windowId: info.windowId,
        slotAuthUser,
        ...dom,
      };
    }

    case 'worker.edgeRender': {
      evidence.stage = 'PREPARE';
      const {phase, marker, generation} = params;
      const slot = String(params.slot || '').trim();
      if (!slot || !generation || !['arm','finish'].includes(phase) || !/^[a-f0-9]{32}$/.test(marker)) {
        throw makeErr('INVALID_PARAMS', 'edge render requires a bound worker');
      }
      const {info} = await resolveSlot(slot);
      return withWindowOp(info.windowId, params, async () => {
        const current = await validateWorker(slot, info, params);
        const count = params.attachmentCount ?? 0;
        const names = uploadNames(slot, current);
        if (!Number.isSafeInteger(count) || count !== names.length || count !== (current.uploadCount || 0) ||
            (count && (!current.edgeExclusive || current.needsViewport))) {
          throw makeErr('UPLOAD_TARGET_MISMATCH', 'rendering requires confirmed attachments from this worker');
        }
        const render = pendingRenders.get(slot);
        if (phase === 'finish' && (!sameBinding(render?.binding, current) || render.count !== count)) {
          throw makeErr('WORKER_PAGE_CHANGED', 'render binding changed');
        }
        const checkWindow = async binding => {
          const win = await chrome.windows.get(binding.windowId, {populate:true});
          const tab = win.tabs?.[0];
          if (!binding.ownsWindow || binding.chatId || win.id !== binding.windowId || !isBackgroundWindow(win) ||
              win.tabs?.length !== 1 || !tab.active || tab.pendingUrl || !matchesManagedPage(tab, binding) ||
              !/^\/(?:u\/\d+\/)?app\/?$/.test(new URL(tab.url).pathname)) {
            throw makeErr('WORKER_PAGE_CHANGED', 'rendering requires an exclusive minimized app tab');
          }
          checkBudget(params);
        };
        await checkWindow(current);
        const result = await execAdapter(info.tabId, 'edgeRender', [phase,marker,Boolean(current.needsViewport),names]);
        await checkWindow(await validateWorker(slot, info, params));
        if (result?.code) throw makeErr(result.code, 'worker rendering could not be verified');
        if (phase === 'arm' && result?.armed === true) {
          const pending = {marker, binding:current, count};
          pending.timer = setTimeout(() => {
            if (pendingRenders.get(slot) === pending) pendingRenders.delete(slot);
          }, 10000);
          pendingRenders.set(slot, pending);
        }
        if (result?.ready && current.needsViewport) await updateBinding(slot,info,{needsViewport:false});
        if (phase === 'finish') {
          evidence.edgeFrame = result?.frame === true;
          evidence.contentMs = result?.contentMs;
          evidence.timelineMs = result?.timelineMs;
        }
        return {...result, generation, tabId:info.tabId, windowId:info.windowId, windowState:'minimized', focused:false};
      });
    }

    case "worker.windowState": {
      const target = String(params.state || "minimized");
      const slot = String(params.slot || "").trim();
      if (!["minimized", "normal"].includes(target)) {
        throw makeErr("INVALID_STATE", `unsupported window state: ${target}`);
      }
      const state = await withStateLock(() => loadState().then(pruneState));
      const info = slot ? state.slots[slot] : Object.values(state.slots).find(s => s.ownsWindow !== false);
      const wid = info?.ownsWindow !== false ? info?.windowId : null;
      if (wid == null) {
        throw makeErr("NO_WORKER_WINDOW", "no dedicated worker window exists");
      }
      const updateInfo =
        target === "minimized" ? { state: "minimized" } : { state: "normal", focused: false };
      const owner = slot || Object.keys(state.slots).find(key => state.slots[key] === info);
      const win = await withWindowOp(wid, params, async () => {
        const current = await validateWorker(owner, info, params);
        if (pendingRenders.has(owner) || (!slot && activeSlots.has(owner) && owner !== 'default')) {
          throw makeErr('SLOT_BUSY', 'worker operation in progress');
        }
        if (current.submitUnknown || current.draftReview || current.resetPending || uploadUnconfirmed(owner, current)) {
          throw makeErr('SLOT_PENDING', 'worker requires review');
        }
        if (current.ownsWindow === false) throw makeErr('NO_WORKER_WINDOW', 'window was detached');
        return chrome.windows.update(wid, updateInfo);
      });
      return {
        windowId: win.id,
        windowState: win.state,
        focused: Boolean(win.focused),
      };
    }

    case "worker.prepare":
    case "worker.prepareNeon": {
      evidence.stage = "PREPARE";
      const slot = String(params.slot || "default").trim();
      const maxAttempts = Number(params.maxAttempts) || 36;
      const hasAuthUser =
        params.authUser !== undefined && params.authUser !== null && params.authUser !== "";
      const desiredAuthUser = hasAuthUser ? normalizeAuthUser(params.authUser, 0) : null;

      const resolved = await withStateLock(async () => {
        const state = await pruneState(await loadState());
        let info = state.slots[slot];
        let needsWaitTabComplete = false;
        if (!info && hasAuthUser) {
          return { missing: true };
        } else if (info && hasAuthUser && info.authUser !== desiredAuthUser) {
          if (info.ownsWindow === false) throw makeErr("WORKER_WINDOW_DETACHED", "Worker no longer owns the window");
          await requireBackgroundWindow(info.windowId);
          const sw = await switchSlotAuthUserIfNeeded(state, slot, info, desiredAuthUser);
          info = sw.info;
          needsWaitTabComplete = Boolean(sw.needsWaitTabComplete);
        }
        if (!info || !info.tabId) {
          throw makeErr("SLOT_NOT_FOUND", `unknown worker slot: ${slot}`);
        }
        return { info, needsWaitTabComplete };
      });
      if (resolved.missing) {
        await runRPC("worker.open", { ...params, slot, authUser: desiredAuthUser });
        return runRPC("worker.prepareNeon", { ...params, authUser: undefined });
      }
      const info = resolved.info;
      if (resolved.needsWaitTabComplete) {
        await waitTabComplete(info.tabId, 20000);
      }
      const reload = async () => {
        if (info.uploadCount) throw makeErr("UPLOAD_PENDING", "cannot reload a page with attachments");
        await withActiveWorker(slot, info, params, () => chrome.tabs.reload(info.tabId));
        await waitTabComplete(info.tabId, 20000);
        await sleep(1500);
      };
      let last = {};
      let reloads = 0;
      let readyChecks = 0;
      let clearedFreshDraft = false;
      const allowClearFreshDraft = Boolean(params.clearFreshDraft) && !info.chatId;
      for (let i = 0; i < maxAttempts; i++) {
        let st;
        try {
          const curTab = await chrome.tabs.get(info.tabId);
          const curUrl = assertTabNotBlockedUrl(curTab);
          if (curTab && /^chrome-error:\/\//i.test(curUrl)) {
            throw new Error("Frame with ID 0 is showing error page");
          }
          st = await withActiveWorker(slot, info, params, () => execAdapter(info.tabId, "prepareNeon", [true]));
        } catch (err) {
          if (err && err.code === "GEMINI_CAPTCHA") {
            await surfaceCaptchaWindow(slot, info);
          }
          if (isRecoverableTabError(err) && reloads < 2) {
            readyChecks = 0;
            reloads++;
            await reload();
            continue;
          }
          throw err;
        }

        last = st;
        if (st.errorCode === 'EDITOR_DRAFT_RETAINED' && allowClearFreshDraft && !clearedFreshDraft) {
          const snap = await withActiveWorker(slot, info, params, () => execAdapter(info.tabId, "inspectWorkerTab", [])).catch(() => null);
          if (snap && !snap.chatId && Number(snap.userCount || 0) === 0 && Number(snap.respCount || 0) === 0 && !snap.captcha) {
            clearedFreshDraft = true;
            const cleared = await withActiveWorker(slot, info, params, () => execAdapter(info.tabId, "clearDraft", [])).catch(() => null);
            if (cleared?.cleared) {
              await sleep(300);
              continue;
            }
          }
        }
        if (st.errorCode === 'EDITOR_DRAFT_RETAINED' || st.errorCode === 'EDITOR_CHANGED') {
          await updateBinding(slot, info, {draftReview: st.errorCode});
          throw makeErr(st.errorCode, 'editor requires review before preparation');
        }
        if (st.settledAnimations) evidence.settledAnimations = (evidence.settledAnimations || 0) + st.settledAnimations;
        if (!st.isTaskMode || !st.isNeon || st.clickedTask || st.clickedModeSwitcher || st.clickedNeonOption || st.clickedNotice) readyChecks = 0;
        if (st.clickedNotice) evidence.noticeDismissed = true;
        if (st.errorCode === "GEMINI_NOTICE_PENDING") {
          if (i === maxAttempts - 1) throw makeErr("GEMINI_NOTICE_PENDING", "workspace notice remains visible");
          await sleep(450);
          continue;
        }
        if (st.captcha) {
          await surfaceCaptchaWindow(slot, info);
        }
        if (st.errorCode === "GEMINI_LANDING_PAGE") {
          throw makeErr(st.errorCode, "Open the Gemini app from the introduction page first");
        }
        if (st.signedOut) {
          throw makeErr("GEMINI_LOGIN_REQUIRED", "Chrome account is not signed in to Gemini");
        }
        if (st.quotaExhausted) {
          throw makeErr("QUOTA_EXHAUSTED", "Gemini quota exhausted on this account");
        }
        if (st.quillPending) {
          readyChecks = 0;
          if (i === 8 && reloads < 1 && !info.uploadCount) {
            reloads++;
            await reload();
            continue;
          }
          await sleep(500);
          continue;
        }
        if (st.isTaskMode && st.isNeon) {
          if (st.clickedTask || st.clickedModeSwitcher || st.clickedNeonOption) {
            readyChecks = 0;
            await sleep(500);
            continue;
          }
          if (info.recycled && ++readyChecks < 4) {
            await sleep(500);
            continue;
          }
          await silentContractProbe(info.tabId, slot, "worker.prepareNeon");
          if (st.quillStart) {
            await validateWorker(slot,info,params);
            const stats = await renderingStats(info);
            await validateWorker(slot,info,params);
            Object.assign(evidence,stats);
            if (stats.failedScripts) return {ready:false,slot,generation:info.generation,errorCode:'WORKER_SCRIPT_LOAD_FAILED'};
          }
          const win = await chrome.windows.get(info.windowId);
          return {
            ready: true,
            generation: info.generation,
            slot,
            tabId: info.tabId,
            windowId: info.windowId,
            windowState: win.state,
            windowFocused: Boolean(win.focused),
            ...st,
          };
        }
        // If mode switcher is completely missing halfway through polling, reload the tab once so SPA hydrates.
        if (!st.mode && i === 6 && reloads < 1) {
          reloads++;
          await reload();
          continue;
        }
        await sleep(st.clickedTask || st.clickedModeSwitcher || st.clickedNeonOption ? 450 : 1200);
      }

      await silentContractProbe(info.tabId, slot, "worker.prepareNeon");
      const win = await chrome.windows.get(info.windowId);
      const errCode = last?.quillPending || (last?.isNeon && !last.isTaskMode) ? "TASK_NOT_READY" : last?.mode ? "NOT_NEON_TASK_MODE" : "MODE_SWITCHER_MISSING";
      return {
        ready: false,
        slot,
        tabId: info.tabId,
        windowId: info.windowId,
        windowState: win.state,
        windowFocused: Boolean(win.focused),
        ...last,
        errorCode: errCode,
      };
    }

    case "worker.uploadFile": {
      evidence.stage = "UPLOAD";
      const slot = String(params.slot || "default").trim();
      const filename = String(params.filename || "").trim();
      const mimeType = String(params.mimeType || "application/octet-stream").trim();
      const b64 = String(params.base64 || "").trim();
      if (!filename || !b64) {
        throw makeErr("INVALID_ARGS", "filename and base64 are required");
      }
      const { info } = await resolveSlot(slot);
      const names = uploadNames(slot, info);
      if (info.uploadCount !== undefined && info.uploadCount !== names.length) {
        throw makeErr("UPLOAD_UNKNOWN", "pending upload metadata unavailable");
      }
      if (names.includes(filename)) throw makeErr("UPLOAD_DUPLICATE", "attachment already present");
      const refuse = async (code, message) => {
        await updateBinding(slot, info, {uploadCount: names.length});
        throw makeErr(code, message);
      };
      const injectRes = await withActiveWorker(slot, info, params, async () => {
        await guardPageAction(slot, info, params, {uploadCount: names.length + 1}, {uploadCount: names.length});
        try {
          return await execAdapter(info.tabId, "uploadInject", [filename, mimeType, b64]);
        } catch (_) {
          throw makeErr('UPLOAD_UNKNOWN', 'attachment injection receipt unavailable');
        }
      });
      if (injectRes && injectRes.reason === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
      evidence.uploadMethod = injectRes?.method;
      if (injectRes?.ok !== true) {
        if (injectRes?.ok === false && ['FILE_INPUT_NOT_FOUND','UPLOAD_INJECT_FAILED','UPLOAD_REJECTED'].includes(injectRes.reason)) {
          return refuse(injectRes.reason, 'attachment injection refused');
        }
        throw makeErr('UPLOAD_UNKNOWN', 'invalid attachment injection receipt');
      }

      const beforePreviewCount = Number(injectRes.beforePreviewCount || 0);
      const beforeImgCount = Number(injectRes.beforeImgCount || 0);
      const stem = filename.replace(/\.[^.]+$/, "") || filename;
      // Fail fast at 40 polls (~48s) if no preview appears, but allow up to 100 polls (~120s)
      // when a preview is visible and still uploading large attachments over slow links.
      const maxIdlePolls = 40;
      const maxActivePolls = 100;
      let lastChk = {};
      for (let poll = 0; poll < maxActivePolls; poll++) {
        await sleep(1200);
        let chk;
        try {
          await validateWorker(slot, info, params);
          chk = await execAdapter(info.tabId, 'uploadCheck', [stem, filename, beforePreviewCount, beforeImgCount]);
          await validateWorker(slot, info, params);
        } catch (err) {
          if (err?.code === 'GEMINI_CAPTCHA') await surfaceCaptchaWindow(slot, info);
          const cause = /^[A-Z_]{2,48}$/.test(err?.code) ? err.code : 'UPLOAD_CHECK_FAILED';
          throw makeErr('UPLOAD_UNKNOWN', `${cause}: attachment preview unavailable`);
        }
        lastChk = chk || {};
        evidence.polls = poll + 1;
        evidence.previews = Number(lastChk.previewCount || 0);
        if (lastChk.reason === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
        if (lastChk.code === 'UPLOAD_DIALOG_BLOCKED' && poll >= 8) throw makeErr('UPLOAD_UNKNOWN', 'UPLOAD_DIALOG_BLOCKED: attachment preview unavailable');
        if (lastChk.rejected === true || lastChk.code === "UPLOAD_REJECTED") {
          return refuse('UPLOAD_REJECTED', 'page rejected the attachment');
        }
        if (typeof chk?.ready !== 'boolean') throw makeErr('UPLOAD_UNKNOWN', 'invalid attachment preview receipt');
        if (chk.ready && !chk.loading && !chk.code) {
          pendingUploads.set(slot, {binding:info, names:[...names, filename]});
          return {
            uploaded: true,
            slot,
            filename,
            stem,
            polls: poll + 1,
            chips: chk.chips,
            previewCount: chk.previewCount,
            imgCount: chk.imgCount,
          };
        }
        if (
          chk &&
          Array.isArray(chk.alerts) &&
          chk.alerts.some((a) =>
            /error|failed|unable to|couldn't|cannot|unsupported|too large|\u5931\u8d25|\u65e0\u6cd5/i.test(a)
          )
        ) {
          return refuse('UPLOAD_FAILED', 'page rejected the attachment');
        }
        const activeUpload = Boolean(lastChk.loading || lastChk.previewDelta || evidence.previews > beforePreviewCount);
        if (poll + 1 >= maxIdlePolls && !activeUpload) {
          break;
        }
      }
      throw makeErr('UPLOAD_UNKNOWN', `UPLOAD_TIMEOUT: previews=${evidence.previews}, polls=${evidence.polls}`);
    }

    case "worker.listArtifacts": {
      const slot = String(params.slot || "default").trim();
      const { info } = await resolveSlot(slot);
      await validateWorker(slot, info, params);
      return execAdapter(info.tabId, "listArtifacts", []);
    }

    case "worker.fetchArtifact": {
      const slot = String(params.slot || "default").trim();
      const targetUrl = String(params.url || "").trim();
      const targetName = String(params.name || "").trim();
      const preferredName = String(params.preferredName || "").trim();
      const { info } = await resolveSlot(slot);
      let fetched = await withActiveWorker(slot, info, params, async () => {
        const args = [targetUrl, targetName, preferredName];
        const first = await execAdapter(info.tabId, "fetchArtifact", args);
        if (first?.ok || first?.code !== "ARTIFACT_NOT_FOUND") return first;
        return execAdapter(info.tabId, "fetchArtifact", args, { world: "MAIN", ensureHook: false });
      });

      // Service-worker fetch fallback if in-page fetch hit CORS on a captured external download URL.
      if (
        fetched &&
        !fetched.ok &&
        fetched.code === "ARTIFACT_PAGE_FETCH_FAILED" &&
        fetched.capturedUrl &&
        /^https?:\/\//i.test(fetched.capturedUrl)
      ) {
        try {
          const swResp = await fetch(fetched.capturedUrl, { credentials: "include" });
          if (swResp.ok) {
            const buf = new Uint8Array(await swResp.arrayBuffer());
            if (buf.byteLength > 0) {
              let bin = "";
              for (let i = 0; i < buf.length; i += 0x8000) {
                bin += String.fromCharCode(...buf.subarray(i, i + 0x8000));
              }
              fetched = {
                ok: true,
                source: "service_worker_fallback",
                filename: fetched.filename || targetName || preferredName || "artifact.bin",
                mimeType: swResp.headers.get("content-type") || "application/octet-stream",
                bytes: buf.byteLength,
                base64: btoa(bin),
              };
            }
          }
        } catch (swErr) {
          fetched = {
            ...fetched,
            error: `${fetched.error}; service-worker fallback also failed: ${String(
              swErr && swErr.message ? swErr.message : swErr
            )}`,
          };
        }
      }

      if (!fetched || !fetched.ok) {
        throw makeErr(
          (fetched && fetched.code) || "ARTIFACT_NOT_FOUND",
          (fetched && fetched.error) || "artifact fetch failed"
        );
      }
      return {
        filename: fetched.filename,
        source: fetched.source,
        mimeType: fetched.mimeType || "",
        bytes: fetched.bytes || 0,
        base64: fetched.base64,
      };
    }

    case "worker.send": {
      evidence.stage = "PREPARE";
      const slot = String(params.slot || "default").trim();
      const prompt = String(params.prompt || "");
      evidence.promptChars = prompt.length;
      if (!prompt.trim()) {
        throw makeErr("EMPTY_PROMPT", "prompt is required");
      }
      const hasAuthUser =
        params.authUser !== undefined && params.authUser !== null && params.authUser !== "";
      const desiredAuthUser = hasAuthUser ? normalizeAuthUser(params.authUser, 0) : null;
      const { info } = await resolveSlot(slot);
      if (hasAuthUser && info.authUser !== desiredAuthUser) {
        throw makeErr("AUTH_USER_MISMATCH", "prepare the requested account before sending");
      }
      if (info.submitUnknown) throw makeErr("SUBMIT_UNKNOWN", "previous submission requires review");
      const names = uploadNames(slot, info);
      if ((info.uploadCount || 0) !== names.length) throw makeErr("UPLOAD_UNKNOWN", "attachment state requires review");
      return withActiveWorker(slot, info, params, async () => {
        let gate = null;
        const checkGate = () => execAdapter(info.tabId, 'sendGate', [null, true]);
        const isTransientSendGate = (g) =>
          Boolean(
            g &&
              (g.code === "MODE_SWITCHER_MISSING" ||
                g.code === "NO_TEXTBOX" ||
                g.code === "WORKER_BUSY")
          );
        for (let attempt = 0; attempt < 6; attempt++) {
          checkBudget(params);
          gate = await checkGate();
          if (gate && gate.ok) break;
          if (!isTransientSendGate(gate) || attempt >= 5) break;
          await sleep(400);
        }
        // If Gemini drifted to a non-Neon model (e.g. Hydrogen/Carbon) mid-session or after
        // upload/re-render, attempt to switch back to Neon via prepareNeon before refusing.
        // Hard Neon gate remains intact: sendGate MUST re-verify ok=true (Neon) to proceed.
        if (
          gate &&
          !gate.ok &&
          (gate.code === "NOT_NEON_MODEL" || gate.code === "NOT_NEON_TASK_MODE" || gate.code === "GEMINI_NOTICE_PENDING")
        ) {
          for (let swAttempt = 0; swAttempt < 4; swAttempt++) {
            checkBudget(params);
            let prep = null;
            try {
              prep = await execAdapter(info.tabId, "prepareNeon", [true]);
            } catch (_) {
              break;
            }
            if (prep && prep.captcha) await surfaceCaptchaWindow(slot, info);
            if (prep?.errorCode === 'EDITOR_DRAFT_RETAINED' || prep?.errorCode === 'EDITOR_CHANGED') {
              gate = {ok:false, code:prep.errorCode};
              break;
            }
            if (prep?.clickedNotice) evidence.noticeDismissed = true;
            if (prep?.errorCode === "GEMINI_NOTICE_PENDING") { await sleep(450); continue; }
            if (prep && (prep.signedOut || prep.quotaExhausted)) {
              break;
            }
            if (prep?.quillPending) { gate = {ok:false,code:'TASK_NOT_READY'}; break; }
            if (prep && prep.isTaskMode && prep.isNeon) {
              gate = await checkGate();
              if (gate && gate.ok) break;
            }
            if (!prep || (!prep.clickedTask && !prep.clickedModeSwitcher && !prep.clickedNeonOption)) {
              break;
            }
            await sleep(450);
          }
          if (!gate?.ok && !['EDITOR_DRAFT_RETAINED','EDITOR_CHANGED','TASK_NOT_READY'].includes(gate?.code)) {
            try {
              gate = await checkGate();
            } catch (_) {}
          }
        }
        // If a long conversation tab temporarily lost its mode switcher or textbox during SPA re-render,
        // reload the SAME conversation tab once (preserving convId) and re-check the hard Neon gate.
        // Never reload a fresh /app tab (no convId) or a tab with pending uploaded attachments,
        // because reloading wipes the attachment and exits Task mode.
        if (
          gate &&
          !gate.ok &&
          (gate.code === "MODE_SWITCHER_MISSING" || gate.code === "NO_TEXTBOX") &&
          !gate.hasAttachmentChip && !names.length
        ) {
          try {
            const curTab = await chrome.tabs.get(info.tabId);
            const curUrl = (curTab && (curTab.url || curTab.pendingUrl)) || "";
            if (/^https:\/\/gemini\.google\.com\//i.test(curUrl) && Boolean(extractChatIdFromUrl(curUrl))) {
              await chrome.tabs.reload(info.tabId);
              await waitTabComplete(info.tabId, 20000);
              await sleep(1200);
              for (let attempt = 0; attempt < 6; attempt++) {
                gate = await checkGate();
                if (gate && gate.ok) break;
                if (!isTransientSendGate(gate) || attempt >= 5) break;
                await sleep(500);
              }
            }
          } catch (_) {}
        }
        if (!gate || !gate.ok) {
          if (gate?.code === 'EDITOR_DRAFT_RETAINED' || gate?.code === 'EDITOR_CHANGED') {
            await updateBinding(slot, info, {draftReview: gate.code});
          }
          if (gate && gate.code === "GEMINI_CAPTCHA") {
            await surfaceCaptchaWindow(slot, info);
          }
          throw makeErr(
            (gate && gate.code) || "SEND_GATE_REFUSED",
            (gate && gate.reason) || "send gate failed"
          );
        }

        const lines = prompt
          .split(/\r?\n/)
          .map((s) => s.trim())
          .filter(Boolean);
        const headFp = (lines[0] || "").slice(0, 40);
        const tailFp = (lines[lines.length - 1] || "").slice(-40);

        await validateWorker(slot, info, params);
        if (names.length) {
          evidence.stage = "UPLOAD";
          const ready = await execAdapter(info.tabId, "verifyUploads", [names]);
          if (ready?.code === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
          if (!ready?.ok) throw makeErr(ready?.code || "UPLOAD_LOST", "required attachment no longer ready");
        }
        await requireBackgroundWindow(info.windowId);
        evidence.stage = "INJECT";
        evidence.beforeQueries = Number(gate.uqCount || 0);
        await guardPageAction(slot, info, params, {submitUnknown: true}, {submitUnknown: false});
        let sent;
        try {
          checkBudget(params);
          turnRequests.set(info.tabId, { generation: info.generation, generationRequest: false, batchRequests: 0 });
          sent = await execAdapter(info.tabId, "sendPrompt", [
            prompt, headFp, tailFp, gate.uqCount, params.deadlineUnixMs || 0, names, true,
          ]);
        } catch (_) {
          throw makeErr("SUBMIT_UNKNOWN", "submission receipt unavailable");
        } finally {
          recordTurnRequests(info, evidence);
        }
        // Safe single-reload recovery when an occluded existing-conversation tab leaves the send button frozen
        // without ever clicking Send (sent.triggered is strictly false, zero double-submit risk).
        if (sent?.ok === false && !sent.triggered && (sent.reason || sent.code) === "SEND_BTN_UNAVAILABLE" && !names.length) {
          try {
            const curTab = await chrome.tabs.get(info.tabId).catch(() => null);
            const curUrl = (curTab && curTab.url) || "";
            if (/^https:\/\/gemini\.google\.com\//i.test(curUrl) && Boolean(extractChatIdFromUrl(curUrl))) {
              await updateBinding(slot, info, { submitUnknown: false, draftReview: "" });
              await chrome.tabs.reload(info.tabId);
              await waitTabComplete(info.tabId, 20000);
              await sleep(1200);
              let retryGate = null;
              for (let a = 0; a < 8; a++) {
                retryGate = await checkGate();
                if (retryGate && (retryGate.ok || retryGate.code === "EDITOR_DRAFT_RETAINED")) break;
                if (!isTransientSendGate(retryGate) || a >= 7) break;
                await sleep(500);
              }
              const retrySelfDraft = retryGate?.code === "EDITOR_DRAFT_RETAINED";
              if ((retryGate?.ok || retrySelfDraft) && Number(retryGate.uqCount || 0) === evidence.beforeQueries) {
                await requireBackgroundWindow(info.windowId);
                await guardPageAction(slot, info, params, { submitUnknown: true }, { submitUnknown: false });
                try {
                  checkBudget(params);
                  turnRequests.set(info.tabId, { generation: info.generation, generationRequest: false, batchRequests: 0 });
                  sent = await execAdapter(info.tabId, "sendPrompt", [
                    prompt, headFp, tailFp, retryGate.uqCount, params.deadlineUnixMs || 0, names, true, retrySelfDraft,
                  ]);
                } catch (_) {
                  throw makeErr("SUBMIT_UNKNOWN", "submission receipt unavailable after reload retry");
                } finally {
                  recordTurnRequests(info, evidence);
                }
              }
            }
          } catch (retryErr) {
            if (retryErr?.code === "SUBMIT_UNKNOWN") throw retryErr;
          }
        }
        evidence.boxLeft = Number(sent?.boxLeft ?? sent?.boxLen ?? 0);
        if (sent?.edit) {
          const edit = sent.edit;
          evidence.editMethod = edit.method;
          evidence.submitAction = edit.action;
          evidence.editFlags = (edit.contentEditable ? 1 : 0) | (edit.inputObserved ? 2 : 0) | (edit.focus ? 4 : 0) |
            (edit.immediateExact ? 8 : 0) | (edit.settledExact ? 16 : 0) | (edit.fallback ? 32 : 0) |
            (edit.visibility === "visible" ? 64 : 0) | (edit.clickFailed ? 128 : 0);
          evidence.firstLength = Number(edit.firstLength || 0);
          evidence.quill = edit.quill === true;
          evidence.settledAnimations = Number(edit.settledAnimations || 0);
          evidence.sendBlock = Number(edit.sendBlock || 0);
          evidence.hadDraft = edit.initialLength > 0;
          if (typeof edit.focusTransferred === 'boolean') evidence.focusTransferred = edit.focusTransferred;
          if (typeof edit.clickObserved === 'boolean') evidence.clickObserved = edit.clickObserved;
          if (typeof edit.enterCanceled === 'boolean') evidence.enterCanceled = edit.enterCanceled;
          if (edit.enterFailed === true) evidence.enterFailed = true;
          evidence.clickCanceled = edit.clickCanceled === true;
        }
        if (sent?.doubled) evidence.doubled = true;
        if (sent?.nbspOnly) evidence.nbspOnly = true;
        if (Number.isInteger(sent?.mismatchAt)) evidence.mismatchOffset = sent.mismatchAt + 1;
        evidence.afterQueries = Number(sent?.uqCount || 0);
        if (sent?.ok !== true || sent.acknowledged !== true) {
          const reason = sent?.ok === false && !sent.triggered ? sent.reason || sent.code || "SUBMIT_UNKNOWN" : "SUBMIT_UNKNOWN";
          if (reason === "GEMINI_CAPTCHA") await surfaceCaptchaWindow(slot, info);
          if (reason === "SUBMIT_UNKNOWN" && sent?.captcha) await detachCaptchaWindow(slot, info);
          if (reason === "SUBMIT_UNKNOWN") evidence.stage = "SUBMIT";
          else {
            const draftReview = ['EDITOR_DRAFT_RETAINED', 'EDITOR_CHANGED', 'INJECT_INCOMPLETE'].includes(reason) ? reason : '';
            await updateBinding(slot, info, { submitUnknown: false, draftReview });
          }
          if (reason === "SEND_BTN_UNAVAILABLE" || reason === "SUBMIT_UNKNOWN") {
            await silentContractProbe(info.tabId, slot, "worker.send.failed");
          }
          throw makeErr(reason, `stage=${evidence.stage}, expected=${prompt.length}, boxLeft=${evidence.boxLeft}, queries=${evidence.beforeQueries}->${evidence.afterQueries}`);
        }
        evidence.stage = "ACK";
        evidence.accepted = true;
        const chatId = sent.convId || info.chatId || "";
        try {
          await updateBinding(slot, info, { submitUnknown: false, uploadCount: 0, chatId });
        } catch (err) {
          const cause = err?.code === 'SLOT_CHANGED' ? 'SLOT_CHANGED' : 'WORKER_STATE_UNAVAILABLE';
          throw makeErr('SUBMIT_UNKNOWN', `${cause}: page acknowledged but worker state was not committed`);
        }
        pendingUploads.delete(slot);
        resolveStartupSendAlert(slot, info.tabId, sent);
        const win = await chrome.windows.get(info.windowId).catch(() => ({}));
        return {
          slot,
          generation: info.generation,
          tabId: info.tabId,
          windowId: info.windowId,
          windowState: win.state,
          windowFocused: Boolean(win.focused),
          baseRespCount: gate.respCount,
          baseUQCount: gate.uqCount,
          baseMsgText: gate.msgText || "",
          ...sent,
        };
      });
    }

    case "worker.contractProbe": {
      const hasExplicitTabId =
        params.tabId !== undefined &&
        params.tabId !== null &&
        params.tabId !== "" &&
        Number.isInteger(Number(params.tabId));
      let slot = String(params.slot || "").trim();
      if (hasExplicitTabId && !slot) {
        const state = await loadState();
        slot = Object.keys(state.slots).find(key => state.slots[key].tabId === Number(params.tabId));
        if (!slot) throw makeErr('SLOT_NOT_FOUND', 'not a managed tab');
      }
      slot ||= 'default';
      const { info } = await resolveSlot(slot);
      if (hasExplicitTabId && info.tabId !== Number(params.tabId)) throw makeErr('SLOT_CHANGED', 'tab does not belong to slot');
      await validateWorker(slot, info, params);
      const probe = await executeRawContractProbe(info.tabId);
      await validateWorker(slot, info, params);
      return recordAndDispatchContractProbe(info.tabId, probe, {
        slot,
        trigger: "rpc",
        emitAlert: Boolean(params.emitAlert),
      });
    }

    case "worker.stop": {
      const slot = String(params.slot || "default").trim();
      const { info } = await resolveSlot(slot);
      const res = await withActiveWorker(slot, info, params, () => execAdapter(info.tabId, "stopWorker", []));
      return { slot, ...(res || {}) };
    }

    case "worker.retract": {
      const slot = String(params.slot || "default").trim();
      const { info } = await resolveSlot(slot);
      const res = await withActiveWorker(slot, info, params, () => execAdapter(info.tabId, "retractWorker", []));
      if (params.resetSlot) {
        await runRPC("worker.close", { ...params, slot, all: false, recycle: false });
      }
      return { slot, ...(res || {}) };
    }

    case "worker.poll": {
      evidence.stage = "GENERATE";
      const slot = String(params.slot || "default").trim();
      const includeText = params.includeText !== false;
      const { info } = await resolveSlot(slot);
      const uploadUnknown = uploadUnconfirmed(slot, info);
      const passive = params.readOnly || info.submitUnknown || info.draftReview || uploadUnknown;
      const activate = !passive && Boolean(params.activate);
      const pollOnce = () => execAdapter(info.tabId, "pollWorker", [includeText]);
      await validateWorker(slot, info, params);
      let polled = activate ? await withActiveWorker(slot, info, params, pollOnce) : await pollOnce();
      if (polled.state === "needs_flush" && !passive) {
        polled = await withActiveWorker(slot, info, params, async () => {
          await sleep(500);
          return pollOnce();
        });
      }

      if (polled.state === "captcha") {
        await withWindowOp(info.windowId, {}, () => detachCaptchaWindow(slot, info));
        return { slot, tabId: info.tabId, windowId: info.windowId, ...polled };
      }
      const win = await chrome.windows.get(info.windowId);
      const emptyComposer = !polled.uqCount && !polled.respCount && !polled.chatId && !info.chatId && !polled.hasStop && !polled.thinking;
      const bgActiveFetches = getTabActiveRequestCount(info.tabId, emptyComposer);
      if (emptyComposer && bgActiveFetches > 0) polled.generating = true;
      evidence.userCount = Number(polled.uqCount || 0);
      evidence.responseCount = Number(polled.respCount || 0);
      evidence.responseBound = !info.submitUnknown && !uploadUnknown && Boolean(polled.responseBound);
      const bgFetchLogCount = tabRequestLogCounts.get(info.tabId) || 0;
      recordTurnRequests(info, evidence);
      const effectiveActiveFetches = Math.max(Number(polled && polled.activeFetches) || 0, bgActiveFetches);
      let effectiveState = polled && polled.state;
      // Guard against false-positive completion while passive chrome.webRequest still observes live StreamGenerate RPCs.
      if (effectiveActiveFetches > 0 && (effectiveState === "done" || effectiveState === "needs_flush")) {
        effectiveState = "running";
      }
      await validateWorker(slot, info, params);
      if (info.submitUnknown) evidence.stage = 'SUBMIT';
      else if (uploadUnknown) evidence.stage = 'UPLOAD';
      else if (effectiveState === "done") evidence.stage = "EXTRACT";
      evidence.replyChars = (polled.msgText || polled.allText || "").length;
      const chatId = extractChatIdFromUrl(polled.path);
      if (chatId && !info.chatId && !info.submitUnknown && !info.draftReview && !uploadUnknown) await updateBinding(slot, info, { chatId });
      return {
        slot,
        generation: info.generation,
        tabId: info.tabId,
        windowId: info.windowId,
        windowState: win.state,
        windowFocused: Boolean(win.focused),
        ...polled,
        state: info.submitUnknown ? 'submit_unknown' : uploadUnknown ? 'upload_unknown' : effectiveState,
        ...(info.submitUnknown || uploadUnknown ? {observedState: effectiveState, reviewRequired: true, responseBound: false, respReady: false} : {}),
        activeFetches: effectiveActiveFetches,
        fetchLogCount: Math.max(Number(polled && polled.fetchLogCount) || 0, bgFetchLogCount),
      };
    }

    case "worker.close": {
      evidence.stage = "CLEANUP";
      if (params.all) {
        return { ...await closeInactiveWorkers(params, 0), orphanWindowIds: [] };
      }
      const slot = String(params.slot || "").trim();
      const wantsRecycle = Boolean(params.recycle);
      const original = (await loadState()).slots[slot];
      if (!original) return { closed: false, slot };
      const target = await withWindowOp(original.windowId, params, () => withStateLock(async () => {
        const state = await pruneState(await loadState());
        const info = state.slots[slot];
        if (!info) {
          clearSlotContractProbe(slot, null);
          return null;
        }
        if (!sameBinding(info, original) || (params.generation && info.generation !== params.generation)) throw makeErr("SLOT_CHANGED", "stale close request");
        if (info.resetPending && (params.reviewed !== true || !params.generation)) return { retained: true, reason: "WORKER_RESET_PENDING" };
        if (info.draftReview && (params.reviewed !== true || !params.generation)) return { retained: true, reason: info.draftReview };
        if (info.submitUnknown && (params.reviewed !== true || !params.generation)) return { retained: true };
        if (uploadUnconfirmed(slot, info) && (params.reviewed !== true || !params.generation)) return {retained:true, reason:'UPLOAD_UNKNOWN'};
        checkBudget(params);
        if (wantsRecycle && info.ownsWindow !== false && !info.needsViewport && !info.resetPending && !info.draftReview && !info.uploadCount && !info.submitUnknown && typeof info.tabId === "number") {
          try {
            const tab = await chrome.tabs.get(info.tabId);
            const curUrl = String((tab && (tab.url || tab.pendingUrl)) || "");
            const healthyGemini = !tab.pendingUrl && matchesManagedPage(tab, info) && isBackgroundWindow(await chrome.windows.get(info.windowId));
            const authUser = normalizeAuthUser(info.authUser, 0);
            const alreadyHasWarmForAuth = (state.warmPool || []).some(
              (w) => w && normalizeAuthUser(w.authUser, 0) === authUser
            );
            if (healthyGemini && !alreadyHasWarmForAuth) {
              forgetReleasedSlot(state, slot);
              state.warmPool = Array.isArray(state.warmPool) ? state.warmPool : [];
              state.warmPool.push({
                chatId: extractChatIdFromUrl(curUrl),
                tabId: info.tabId,
                windowId: info.windowId,
                ownsWindow: info.ownsWindow !== false,
                ...(info.edgeExclusive ? {edgeExclusive:true} : {}),
                authUser,
                parkedAt: Date.now(),
              });
              if (info.ownsWindow !== false && info.windowId != null && !state.workerWindowIds.includes(info.windowId)) {
                state.workerWindowIds.push(info.windowId);
              }
              await saveState(state);
              return { tabId: info.tabId, windowId: info.windowId, recycled: true };
            }
          } catch (err) {
            if (err?.code === 'WORKER_STATE_UNAVAILABLE') throw err;
          }
        }
        const { removed } = await closePlannedTabs({ windowId: info.windowId, tabsToClose: [info], windowsToClose: state.workerWindowIds });
        if (!removed.has(info.tabId)) return { retained: true, reason: 'CLEANUP_UNVERIFIED' };
        forgetReleasedSlot(state, slot);
        dropUnusedWindow(state, info.windowId);
        await saveState(state);
        return { tabId: info.tabId, windowId: info.windowId };
      }));
      if (!target) {
        return { closed: false, slot };
      }
      if (target.retained) return { closed: false, slot, reason: target.reason || "SUBMIT_UNKNOWN" };
      if (target.recycled) {
        return { closed: true, recycled: true, slot, tabId: target.tabId, windowId: target.windowId };
      }
      return { closed: true, slot, tabId: target.tabId, windowId: target.windowId };
    }

    case "worker.closeIdle": {
      evidence.stage = "CLEANUP";
      const rawIdleMs = Number(params.idleMs);
      const idleMs = Number.isFinite(rawIdleMs) && rawIdleMs >= 0 ? rawIdleMs : 15 * 60 * 1000;
      return closeInactiveWorkers(params, idleMs);
    }

    case "worker.clearDraft": {
      const slot = String(params.slot || "").trim();
      const state = await loadState();
      const info = slot ? state.slots[slot] : null;
      if (!info || info.tabId == null) throw makeErr("NO_WORKER_TAB", `worker slot "${slot}" not found`);
      const res = await execAdapter(info.tabId, "clearDraft", []);
      if (res?.cleared) {
        await updateBinding(slot, info, { draftReview: "" }).catch(() => {});
      }
      return { slot, tabId: info.tabId, ...res };
    }

    case "accounts.probe": {
      const authUser = normalizeAuthUser(params.authUser, 0);
      return probeAuthUserSlot(authUser, null);
    }

    case "accounts.scan": {
      const maxSlot = Math.min(9, Math.max(0, normalizeAuthUser(params.maxSlot, 4)));
      const accounts = [];
      const seenEmails = new Set();
      const seenActualSlots = new Set();
      let scannedCount = 0;
      let stoppedReason = "completed";
      let consecutiveEmpty = 0;
      let sharedProbeWinId = null;
      let keepAnchorWindow = false;

      try {
        for (let u = 0; u <= maxSlot; u++) {
          scannedCount++;
          const existing = await findReusableGeminiTab(u);
          if (!existing && sharedProbeWinId == null) {
            try {
              const win = await createBackgroundWindow("about:blank");
              sharedProbeWinId = win.id;
            } catch (err) {
              if (err?.code !== "WORKER_VIEWPORT_UNAVAILABLE") throw err;
              const win = await chrome.windows.create({ url: "about:blank", focused: false, state: "minimized" });
              await requireBackgroundWindow(win.id);
              sharedProbeWinId = win.id;
              keepAnchorWindow = true;
            }
          }

          let res;
          try {
            res = await probeAuthUserSlot(u, sharedProbeWinId);
          } catch (probeErr) {
            res = {
              authUser: u,
              actualAuthUser: null,
              signedIn: false,
              email: "",
              displayName: "",
              mode: "",
              isNeon: false,
              plan: "unknown",
              planEvidence: "",
              quotaExhausted: false,
              quotaBanner: "",
              captcha: false,
              error: String((probeErr && probeErr.message) || probeErr || "probe failed"),
              url: buildGeminiAppUrl(u),
              checkedAt: new Date().toISOString(),
            };
          }
          if (res.captcha) {
            accounts.push(res);
            stoppedReason = "captcha";
            break;
          }
          if (!res.signedIn) {
            if (res.signedOut && !res.error) {
              accounts.push({ ...res, error: "GEMINI_LOGIN_REQUIRED" });
            } else if (u === 0 || res.error === "GEMINI_LANDING_PAGE") {
              accounts.push(res);
            }
            consecutiveEmpty++;
            if (consecutiveEmpty >= MAX_CONSECUTIVE_EMPTY_SLOTS) {
              stoppedReason = "signed_out";
              break;
            }
            continue;
          }
          consecutiveEmpty = 0;

          const emailKey = (res.email || "").trim().toLowerCase();
          const duplicate = emailKey && seenEmails.has(emailKey);
          const redirected = res.actualAuthUser != null && res.actualAuthUser !== u;
          if (duplicate || redirected) {
            // Report the requested slot without importing the redirect destination a second time.
            accounts.push({ authUser: u, actualAuthUser: res.actualAuthUser, profileId: res.profileId,
              checkedAt: res.checkedAt, signedIn: false, error: redirected ? "AUTH_USER_MISMATCH" : "ACCOUNT_EMAIL_MISMATCH" });
            if (!duplicate && !seenActualSlots.has(res.actualAuthUser)) continue;
            stoppedReason = duplicate ? "duplicate_email" : "redirected_to_existing_slot";
            break;
          }

          if (emailKey) seenEmails.add(emailKey);
          seenActualSlots.add(u);
          accounts.push(res);
        }
      } finally {
        if (sharedProbeWinId != null && !keepAnchorWindow) {
          try {
            const tabs = await chrome.tabs.query({ windowId: sharedProbeWinId });
            if (tabs.length === 1 && tabs[0].url === "about:blank") await chrome.tabs.remove(tabs[0].id);
          } catch (_) {}
        }
      }

      return {
        accounts,
        scannedCount,
        stoppedReason,
      };
    }

    case "accounts.open": {
      const authUser = normalizeAuthUser(params.authUser, 0);
      const focused = params.focused !== false;
      const targetUrl = buildGeminiAppUrl(authUser);
      const state = await withStateLock(() => loadState().then(pruneState));
      const workerWinSet = new Set(state.workerWindowIds || []);

      const existingTabs = await chrome.tabs.query({ url: "https://gemini.google.com/*" });
      const userTab = existingTabs.find((t) => {
        if (!t || !t.id || workerWinSet.has(t.windowId)) return false;
        const foundSlot = extractAuthUserFromUrl(t.url || "");
        return foundSlot === authUser;
      });
      if (userTab && userTab.id) {
        if (focused) {
          await chrome.tabs.update(userTab.id, { active: true });
          try {
            await chrome.windows.update(userTab.windowId, { focused: true });
          } catch (_) {}
        }
        return {
          authUser,
          url: userTab.url || targetUrl,
          tabId: userTab.id,
          windowId: userTab.windowId,
          reused: true,
        };
      }

      const wins = await chrome.windows.getAll({ windowTypes: ["normal"] });
      const normalWin = wins.find((w) => !workerWinSet.has(w.id));
      if (normalWin && normalWin.id != null) {
        const tab = await chrome.tabs.create({
          windowId: normalWin.id,
          url: targetUrl,
          active: focused,
        });
        if (focused) {
          try {
            await chrome.windows.update(normalWin.id, { focused: true });
          } catch (_) {}
        }
        return {
          authUser,
          url: targetUrl,
          tabId: tab.id,
          windowId: normalWin.id,
          reused: false,
        };
      }

      const newWin = focused ? await chrome.windows.create({ url: targetUrl, focused }) : await createBackgroundWindow(targetUrl);
      const tab = newWin.tabs && newWin.tabs[0];
      return {
        authUser,
        url: targetUrl,
        tabId: tab ? tab.id : 0,
        windowId: newWin.id,
        reused: false,
      };
    }

    default:
      throw makeErr("UNKNOWN_METHOD", `unknown RPC method: ${method}`);
  }
}

function forceReconnectWS() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (ws) {
    const prev = ws;
    ws = null;
    wsState = "disconnected";
    lastPongAt = 0;
    stopPing();
    try {
      prev.close();
    } catch (_) {}
  }
  return connectWS();
}

// Popup status / reconnect / port & token configuration messaging
chrome.runtime.onMessage.addListener((req, _sender, sendResponse) => {
  if (!req || typeof req !== "object") return false;
  if (req.type === 'editor_delay') {
    if (!_sender?.tab || _sender.id !== chrome.runtime.id || !Number.isInteger(req.ms) || req.ms < 0 || req.ms > 1000) return false;
    setTimeout(() => sendResponse({elapsed:true}),req.ms);
    return true;
  }
  if (req.type === "get_status") {
    Promise.all([getBridgeConfig(), loadState()]).then(([cfg, state]) => {
      sendResponse({
        wsState,
        port: cfg.port,
        profileId: cfg.profileId || "",
        hasExtToken: Boolean(cfg.extToken),
        lastError,
        lastCloseCode,
        lastCloseReason,
        extensionId: chrome.runtime.id,
        workerWindowIds: state.workerWindowIds || [],
        slotCount: Object.keys(state.slots || {}).length,
        adapterVersion: ADAPTER_VERSION,
        lastContractProbe,
      });
    }).catch(() => sendResponse({ wsState, lastError: 'WORKER_STATE_UNAVAILABLE', slotCount: 'unknown', workerWindowIds: ['unknown'] }));
    return true;
  }
  if (req.type === "set_profile_id") {
    setProfileId(req.profileId)
      .then((savedProfileId) => {
        lastCloseCode = 0;
        lastCloseReason = "";
        lastError = "";
        return forceReconnectWS().then(() => sendResponse({ ok: true, profileId: savedProfileId }));
      })
      .catch((err) =>
        sendResponse({ ok: false, error: err && err.message ? err.message : String(err) })
      );
    return true;
  }
  if (req.type === "reconnect") {
    lastCloseCode = 0;
    lastCloseReason = "";
    lastError = "";
    forceReconnectWS().then(() => sendResponse({ ok: true }));
    return true;
  }
  if (req.type === "set_ext_token") {
    setExtToken(req.token)
      .then((saved) => {
        lastCloseCode = 0;
        lastCloseReason = "";
        lastError = "";
        return forceReconnectWS().then(() => sendResponse({ ok: true, hasExtToken: Boolean(saved) }));
      })
      .catch((err) => sendResponse({ ok: false, error: String(err) }));
    return true;
  }
  if (req.type === "set_port") {
    setBridgePort(req.port)
      .then((savedPort) => {
        lastCloseCode = 0;
        lastCloseReason = "";
        lastError = "";
        return forceReconnectWS().then(() => sendResponse({ ok: true, port: savedPort }));
      })
      .catch((err) =>
        sendResponse({ ok: false, error: err && err.message ? err.message : String(err) })
      );
    return true;
  }
  return false;
});

// Passive auto-discovery of newly signed-in user tabs (skips managed worker windows and tabs).
const accountDiscoverTimers = new Map();
const accountDiscoverCache = new Map();
let discoverySocket = null;

function parseDiscoverableGeminiTab(rawUrl) {
  if (!rawUrl || typeof rawUrl !== "string") return null;
  let url;
  try {
    url = new URL(rawUrl);
  } catch (_) {
    return null;
  }
  if (url.origin !== "https://gemini.google.com") return null;
  const slot = url.pathname.match(/^\/u\/(\d+)\//);
  if (!slot && !/^\/app(?:\/|$)/.test(url.pathname)) return null;
  const hints = url.searchParams.getAll("authuser");
  if (hints.length > 1) return null;
  const hint = hints[0] ?? null;
  if (hint !== null && (!/^\d+$/.test(hint) || (slot && Number(hint) !== Number(slot[1])))) return null;
  const authUser = normalizeAuthUser(slot ? slot[1] : hint ?? 0, null);
  if (authUser === null) return null;
  return { authUser, url: rawUrl };
}

async function discoverOpenGeminiTabs(socket) {
  if (typeof chrome.tabs.query !== "function") return;
  const tabs = await chrome.tabs.query({ url: "https://gemini.google.com/*" }).catch(() => []);
  for (const tab of tabs) {
    if (ws !== socket) return;
    if (tab.discarded || tab.status === "loading" || !Number.isInteger(tab.id)) continue;
    const parsed = parseDiscoverableGeminiTab(tab.url);
    if (!parsed || accountDiscoverCache.has(parsed.authUser)) continue;
    await runAccountDiscovery(tab.id, parsed.authUser, socket);
  }
}

async function runAccountDiscovery(tabId, expectedAuthUser, socket = discoverySocket) {
  if (!socket || socket !== ws || socket.readyState !== WebSocket.OPEN) return;
  const profileId = cachedProfileId;
  try {
    const tab = await chrome.tabs.get(tabId);
    if (!tab || !tab.url || tab.discarded) return;
    const parsed = parseDiscoverableGeminiTab(tab.url);
    if (!parsed || parsed.authUser !== expectedAuthUser) return;

    const state = await loadState();
    const workerWinSet = new Set(state.workerWindowIds || []);
    if (workerWinSet.has(tab.windowId)) return;
    if ((state.warmPool || []).some((info) => info && info.tabId === tabId)) return;
    for (const info of Object.values(state.slots || {})) {
      if (info && info.tabId === tabId) return;
    }

    const dom = await probeGeminiTabDOM(tabId);
    if (ws !== socket || profileId !== cachedProfileId || !dom || dom.captcha || dom.signedOut) return;
    if (!dom.hydrated || !dom.signedIn || !dom.email) return;
    if (dom.url && parseDiscoverableGeminiTab(dom.url)?.authUser !== expectedAuthUser) return;
    if (dom.actualAuthUser != null && dom.actualAuthUser !== expectedAuthUser) return;

    const payload = {
      authUser: parsed.authUser,
      ...(profileId ? { profileId } : {}),
      email: dom.email || "",
      displayName: dom.displayName || "",
      plan: dom.plan || "unknown",
      planEvidence: dom.planEvidence || "",
      isNeon: Boolean(dom.isNeon),
      signedIn: Boolean(dom.signedIn),
      quotaExhausted: Boolean(dom.quotaExhausted),
    };

    const fingerprint = JSON.stringify([
      payload.authUser,
      payload.email,
      payload.displayName,
      payload.plan,
      payload.planEvidence,
      payload.isNeon,
      payload.signedIn,
      payload.quotaExhausted,
    ]);
    const now = Date.now();
    const prev = accountDiscoverCache.get(parsed.authUser);
    if (
      prev &&
      prev.fingerprint === fingerprint &&
      now - prev.lastSentAt < ACCOUNT_DISCOVER_COOLDOWN_MS
    ) {
      return;
    }
    const sent = sendJSON({
      type: "event",
      event: "account.discovered",
      payload,
      ts: now,
    });
    if (sent) accountDiscoverCache.set(parsed.authUser, { fingerprint, lastSentAt: now });
  } catch (_) {
    // Best-effort passive discovery; ignore closed tabs or transient script injection errors.
  }
}

if (chrome.tabs && chrome.tabs.onUpdated && typeof chrome.tabs.onUpdated.addListener === "function") {
  chrome.tabs.onUpdated.addListener((tabId, changeInfo, tab) => {
    const candidateUrl = (changeInfo && changeInfo.url) || (tab && tab.url) || "";
    if (candidateUrl) {
      adoptProfileIdFromUrl(candidateUrl).catch(() => {});
    }
    if (!changeInfo || (changeInfo.status !== "complete" && !changeInfo.url)) return;
    const parsed = parseDiscoverableGeminiTab(candidateUrl);
    if (!parsed) return;

    const existingTimer = accountDiscoverTimers.get(tabId);
    if (existingTimer) {
      clearTimeout(existingTimer);
    }
    const timerId = setTimeout(() => {
      accountDiscoverTimers.delete(tabId);
      runAccountDiscovery(tabId, parsed.authUser);
    }, ACCOUNT_DISCOVER_DEBOUNCE_MS);
    accountDiscoverTimers.set(tabId, timerId);
  });
}

async function ensureReconnectAlarm() {
  try {
    if (!chrome.alarms) return;
    const existing = await chrome.alarms.get(RECONNECT_ALARM);
    if (!existing) {
      await chrome.alarms.create(RECONNECT_ALARM, { periodInMinutes: 0.5 });
    }
  } catch (_) {}
}

const MUTE_NOTIFICATIONS_KEY = "muteGeminiNotifications";

async function applyGeminiNotificationPolicy(explicitMute) {
  try {
    if (
      !chrome.contentSettings ||
      !chrome.contentSettings.notifications ||
      typeof chrome.contentSettings.notifications.set !== "function"
    ) {
      return;
    }
    let mute = true;
    if (typeof explicitMute === "boolean") {
      mute = explicitMute;
      if (chrome.storage && chrome.storage.local) {
        await chrome.storage.local.set({ [MUTE_NOTIFICATIONS_KEY]: mute });
      }
    } else if (chrome.storage && chrome.storage.local) {
      const saved = await chrome.storage.local.get([MUTE_NOTIFICATIONS_KEY]);
      if (typeof saved[MUTE_NOTIFICATIONS_KEY] === "boolean") {
        mute = saved[MUTE_NOTIFICATIONS_KEY];
      }
    }
    if (mute) {
      await new Promise((resolve) => {
        try {
          chrome.contentSettings.notifications.set(
            { primaryPattern: "https://gemini.google.com/*", setting: "block" },
            () => resolve()
          );
        } catch (_) {
          resolve();
        }
      });
    } else if (typeof chrome.contentSettings.notifications.clear === "function") {
      await new Promise((resolve) => {
        try {
          chrome.contentSettings.notifications.clear({}, () => resolve());
        } catch (_) {
          resolve();
        }
      });
    }
  } catch (_) {}
}

ensureReconnectAlarm();
applyGeminiNotificationPolicy();
chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === RECONNECT_ALARM) {
    connectWS();
  }
});

chrome.runtime.onInstalled.addListener(() => {
  ensureReconnectAlarm();
  applyGeminiNotificationPolicy();
  connectWS();
});
chrome.runtime.onStartup.addListener(() => {
  ensureReconnectAlarm();
  applyGeminiNotificationPolicy();
  connectWS();
});
connectWS();
