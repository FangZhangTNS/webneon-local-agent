// Injected on demand ONLY into managed worker tabs by background.js (MAIN world).
// Never auto-injected into normal browsing tabs; stores all runtime state under a
// non-enumerable Symbol container and leaves window.fetch untouched (network activity
// is observed passively from the extension service worker via chrome.webRequest).
(() => {
  const RT_KEY = Symbol.for("wla.rt.v1");
  const getRuntime = (host) => {
    if (!host || typeof host !== "object") return null;
    if (!host[RT_KEY] || typeof host[RT_KEY] !== "object") {
      try {
        Object.defineProperty(host, RT_KEY, {
          value: Object.create(null),
          writable: false,
          enumerable: false,
          configurable: true,
        });
      } catch (_) {
        host[RT_KEY] = Object.create(null);
      }
    }
    return host[RT_KEY];
  };

  const rt = getRuntime(window);
  if (!rt || rt.hookInstalled) {
    return;
  }
  rt.hookInstalled = true;

  // 1. Preserve native visibility getter so diagnostics can observe real window state.
  const visDesc = Object.getOwnPropertyDescriptor(Document.prototype, "visibilityState");
  const hiddenDesc = Object.getOwnPropertyDescriptor(Document.prototype, "hidden");
  const nativeVisGetter = visDesc && typeof visDesc.get === "function" ? visDesc.get : null;
  const nativeHiddenGetter = hiddenDesc && typeof hiddenDesc.get === "function" ? hiddenDesc.get : null;

  rt.realVisibilityState = () => {
    try {
      return nativeVisGetter ? nativeVisGetter.call(document) : "unknown";
    } catch (_) {
      return "error";
    }
  };
  rt.realHidden = () => {
    try {
      return nativeHiddenGetter ? Boolean(nativeHiddenGetter.call(document)) : false;
    } catch (_) {
      return false;
    }
  };

  // Keep minimized worker tabs rendering without visibility throttling.
  try {
    Object.defineProperty(Document.prototype, "visibilityState", {
      configurable: true,
      enumerable: true,
      get() {
        return "visible";
      },
    });
    Object.defineProperty(Document.prototype, "hidden", {
      configurable: true,
      enumerable: true,
      get() {
        return false;
      },
    });
    Object.defineProperty(Document.prototype, "webkitVisibilityState", {
      configurable: true,
      enumerable: true,
      get() {
        return "visible";
      },
    });
    Object.defineProperty(Document.prototype, "webkitHidden", {
      configurable: true,
      enumerable: true,
      get() {
        return false;
      },
    });
  } catch (_) {}

  const BLOCKED_EVENTS = new Set([
    "visibilitychange",
    "webkitvisibilitychange",
    "pagehide",
  ]);
  const origDocAdd = Document.prototype.addEventListener;
  Document.prototype.addEventListener = function (type, listener, options) {
    if (BLOCKED_EVENTS.has(String(type))) {
      return;
    }
    return origDocAdd.call(this, type, listener, options);
  };
  const origWinAdd = Window.prototype.addEventListener;
  Window.prototype.addEventListener = function (type, listener, options) {
    if (BLOCKED_EVENTS.has(String(type))) {
      return;
    }
    return origWinAdd.call(this, type, listener, options);
  };

  // 2. requestAnimationFrame anti-throttle fallback for minimized worker windows.
  const stats = {
    hookMs: Math.round(performance.now()),
    hookScripts: document.scripts?.length || 0,
    rafNative: 0,
    rafFallback: 0,
    failedScripts: 0,
  };
  rt.stats = stats;
  window.addEventListener?.('error', event => {
    const el = event.target;
    if (el?.tagName === 'SCRIPT' && !el.async && /^https:\/\/(?:gemini\.google\.com|www\.gstatic\.com)\//i.test(el.src)) {
      stats.failedScripts++;
    }
  }, true);

  const origRAF = window.requestAnimationFrame.bind(window);
  const origCAF = window.cancelAnimationFrame.bind(window);
  // Start synthetic IDs well above normal native rAF IDs so cancelAnimationFrame(oldNativeId) never collides.
  let nextSyntheticId = 0x40000000;
  const pendingRaf = new Map();

  rt.flushDueFrames = () => {
    if (!rt.realHidden()) return 0;
    const now = performance.now();
    let count = 0;
    for (const entry of [...pendingRaf.values()]) {
      if (!entry.canceled && now >= entry.due) {
        entry.run(true, now);
        count++;
      }
    }
    return count;
  };

  window.requestAnimationFrame = function (cb) {
    if (typeof cb !== "function") {
      return origRAF(cb);
    }
    const id = nextSyntheticId++;
    let done = false;
    const entry = { nativeId: 0, timerId: 0, canceled: false };
    pendingRaf.set(id, entry);

    const run = (isFallback, ts) => {
      if (done || entry.canceled) return;
      done = true;
      pendingRaf.delete(id);
      clearTimeout(entry.timerId);
      if (isFallback) {
        stats.rafFallback++;
        try {
          origCAF(entry.nativeId);
        } catch (_) {}
      } else {
        stats.rafNative++;
      }
      try {
        cb(ts);
      } catch (err) {
        setTimeout(() => {
          throw err;
        }, 0);
      }
    };

    entry.due = performance.now() + 65;
    entry.run = run;
    entry.nativeId = origRAF((ts) => run(false, ts));
    entry.timerId = setTimeout(() => run(true, performance.now()), 65);
    return id;
  };

  window.cancelAnimationFrame = function (id) {
    const entry = pendingRaf.get(id);
    if (!entry) {
      return origCAF(id);
    }
    entry.canceled = true;
    pendingRaf.delete(id);
    clearTimeout(entry.timerId);
    try {
      origCAF(entry.nativeId);
    } catch (_) {}
  };

  // 3. Silence desktop notification popups emitted by Gemini Task mode on every tool-loop turn.
  // Only modifies worker tabs where page_hook.js is explicitly injected; adds zero enumerable window keys.
  try {
    if ("Notification" in window) {
      const SilentNotification = function SilentNotification() {
        return {
          close() {},
          addEventListener() {},
          removeEventListener() {},
          dispatchEvent() {
            return false;
          },
        };
      };
      try {
        Object.defineProperty(SilentNotification, "permission", {
          configurable: true,
          enumerable: false,
          get() {
            return "denied";
          },
        });
      } catch (_) {}
      SilentNotification.requestPermission = () => Promise.resolve("denied");
      Object.defineProperty(window, "Notification", {
        configurable: true,
        enumerable: false,
        writable: true,
        value: SilentNotification,
      });
    }
    if (
      typeof ServiceWorkerRegistration === "function" &&
      ServiceWorkerRegistration.prototype &&
      typeof ServiceWorkerRegistration.prototype.showNotification === "function"
    ) {
      Object.defineProperty(ServiceWorkerRegistration.prototype, "showNotification", {
        configurable: true,
        enumerable: false,
        writable: true,
        value: function () {
          return Promise.resolve();
        },
      });
    }
  } catch (_) {}
})();
