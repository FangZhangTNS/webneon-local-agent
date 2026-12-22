// WebNeon Page DOM Contract Registry & Shared Adapter
// Runs in Chrome MV3 ISOLATED world by default (non-enumerable Symbol runtime) and Node.js tests.
(function (globalScope) {
  "use strict";

  const ADAPTER_VERSION = "2026.12.v1";
  const RT_KEY = Symbol.for("wla.rt.v1");

  function getRuntime(host) {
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
  }

  const rt = getRuntime(globalScope);

  // Idempotent guard for MAIN-world re-injection.
  if (
    rt &&
    rt.contracts &&
    rt.contracts.version === ADAPTER_VERSION &&
    rt.contracts.composerRoot &&
    typeof module === "undefined"
  ) {
    return;
  }

  const DOM_CONTRACTS = Object.freeze({
    "composer.textbox": Object.freeze({
      id: "composer.textbox",
      severity: "critical",
      required: "always",
      primary: Object.freeze(['[role="textbox"]']),
      fallback: Object.freeze([
        'rich-textarea [contenteditable="true"]',
        'input-area-v2 [contenteditable="true"]',
        'textarea[aria-label]',
      ]),
    }),
    "composer.sendBtn": Object.freeze({
      id: "composer.sendBtn",
      severity: "critical",
      required: "always",
      primary: Object.freeze([
        'button[aria-label="Send message"]',
        'button[aria-label="Send"]',
        'button[aria-label="\u53d1\u9001"]',
        'button[aria-label="\u63d0\u4ea4"]',
        'button[aria-label="Submit"]',
        'button[aria-label="\u53d1\u9001\u63d0\u793a"]',
        'button[aria-label="Send prompt"]',
        'button[aria-label="\u53d1\u9001\u6d88\u606f"]',
        'button[aria-label="\u53d1\u9001\u63d0\u793a\u8bcd"]',
      ]),
      fallback: Object.freeze([
        'input-area-v2 button.send-button',
        'input-area-v2 button.submit',
        'button[data-test-id*="send"]',
        'button[data-test-id*="submit"]',
        'input-area-v2 .send-button-container button',
        'button[aria-label*="Send"]',
        'button[aria-label*="\u53d1\u9001"]',
        'button[aria-label*="\u63d0\u4ea4"]',
        'button[aria-label*="Submit"]',
        'button[mattooltip*="Send"]',
        'button[mattooltip*="\u53d1\u9001"]',
        'input-area-v2 button[type="submit"]',
        'input-area-v2 button:has(mat-icon[fonticon="send"])',
        'input-area-v2 button:has(mat-icon[data-mat-icon-name="send"])',
      ]),
    }),
    "composer.stopBtn": Object.freeze({
      id: "composer.stopBtn",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze([
        'button[aria-label*="Stop"]',
        'button[data-test-id="stop-button"]',
        'button[data-test-id*="stop-generat"]',
        'button[data-test-id*="stop-response"]',
        'button[aria-label*="\u505c\u6b62"]',
        'button[aria-label*="Cancel generat"]',
        'button[aria-label*="\u53d6\u6d88\u751f\u6210"]',
        'button[aria-label="Cancel responding"]',
        'button[aria-label="\u53d6\u6d88\u56de\u590d"]',
        'button[aria-label="\u53d6\u6d88\u56de\u7b54"]',
      ]),
      fallback: Object.freeze([
        'input-area-v2 button.stop',
        '.send-button-container button.stop',
        'button[aria-label="Cancel response"]',
      ]),
    }),
    "mode.switcher": Object.freeze({
      id: "mode.switcher",
      severity: "warn",
      required: "always",
      primary: Object.freeze([
        'bard-mode-switcher',
        '[data-test-id*="mode-switcher"]',
      ]),
      fallback: Object.freeze([
        '[class*="model-picker"]',
        '[class*="mode-picker"]',
        '[class*="mode-switcher"]',
      ]),
    }),
    "turn.userQuery": Object.freeze({
      id: "turn.userQuery",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze(['user-query']),
      fallback: Object.freeze([
        '[data-test-id*="user-query"]',
        '.user-query-container',
      ]),
    }),
    "turn.modelResponse": Object.freeze({
      id: "turn.modelResponse",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze(['model-response']),
      fallback: Object.freeze([
        '[data-test-id*="model-response"]',
        '.model-response-container',
      ]),
    }),
    "turn.messageContent": Object.freeze({
      id: "turn.messageContent",
      severity: "warn",
      required: "contextual",
      requiredWhenParent: "turn.modelResponse",
      primary: Object.freeze(['message-content']),
      fallback: Object.freeze([
        'model-response .markdown',
        '[data-test-id*="message-content"]',
        '[data-test-id*="model-response"] .markdown',
        '.model-response-container .markdown',
      ]),
    }),
    "upload.entry": Object.freeze({
      id: "upload.entry",
      severity: "warn",
      required: "always",
      primary: Object.freeze([
        'images-files-uploader input[type="file"]',
        'input-area-v2 input[type="file"]',
        'button[aria-label*="Upload"]',
        'button[aria-label*="upload"]',
        'button[aria-label*="Add file"]',
        'button[aria-label*="Attach"]',
        'button[aria-label*="\u4e0a\u4f20"]',
        'button[aria-label*="\u6dfb\u52a0\u6587\u4ef6"]',
        'button[aria-label*="\u9644\u52a0\u6587\u4ef6"]',
        'button[aria-label*="\u6dfb\u52a0\u9644\u4ef6"]',
        'button[aria-label*="Add photos and files"]',
        'button[aria-label*="\u6dfb\u52a0\u7167\u7247\u548c\u6587\u4ef6"]',
      ]),
      fallback: Object.freeze([
        'input[type="file"]',
        'images-files-uploader button',
        '[data-test-id*="upload"]',
        'uploader-file-preview',
      ]),
    }),
    "upload.preview": Object.freeze({
      id: "upload.preview",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze([
        'uploader-file-preview',
        '[data-test-id*="file-preview"]',
      ]),
      fallback: Object.freeze([
        '.file-preview-container',
        '.file-preview-chip',
      ]),
    }),
    "artifact.generatedFile": Object.freeze({
      id: "artifact.generatedFile",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze([
        'generated-file',
        'generated-file-senna-preview',
      ]),
      fallback: Object.freeze([
        '[data-test-id*="generated-file"]',
        '[data-test-id*="file-chip"]',
      ]),
    }),
    "artifact.generatedImage": Object.freeze({
      id: "artifact.generatedImage",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze([
        'generated-image',
        'single-image',
      ]),
      fallback: Object.freeze([
        'download-generated-image-button',
        'model-response img.image',
      ]),
    }),
    "artifact.canvasChip": Object.freeze({
      id: "artifact.canvasChip",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze(['immersive-entry-chip']),
      fallback: Object.freeze(['[data-test-id*="immersive-entry"]']),
    }),
    "artifact.sidePanel": Object.freeze({
      id: "artifact.sidePanel",
      severity: "warn",
      required: "contextual",
      primary: Object.freeze([
        'immersive-panel',
        'code-immersive-panel',
        'response-artifact-panel',
        'extended-response-panel',
      ]),
      fallback: Object.freeze(['generated-file-senna-preview']),
    }),
  });

  const DEFAULT_MAX_DEPTH = 6;
  const DEFAULT_MAX_NODES = 2500;

  const CHROME_RESPONSE_LINES = new Set([
    "Gemini said",
    "Show thinking",
    "Hide thinking",
    "Completed",
    "Done",
    "Copy",
    "Gemini \u8bf4",
    "\u663e\u793a\u601d\u8def",
    "\u9690\u85cf\u601d\u8def",
    "\u5df2\u5b8c\u6210",
    "\u5b8c\u6210",
    "\u590d\u5236",
  ]);

  const MESSAGE_ANCESTOR_SEL = [
    ...DOM_CONTRACTS["turn.modelResponse"].primary,
    ...DOM_CONTRACTS["turn.modelResponse"].fallback,
    ...DOM_CONTRACTS["turn.userQuery"].primary,
    ...DOM_CONTRACTS["turn.userQuery"].fallback,
    ...DOM_CONTRACTS["turn.messageContent"].primary,
    '[data-test-id*="message-content"]',
  ].join(", ");

  const MESSAGE_WITH_CODE_ANCESTOR_SEL = `${MESSAGE_ANCESTOR_SEL}, pre, code`;

  const MODE_EXCLUDED_SEL = [
    "header",
    "nav",
    "bard-sidenav",
    "aside",
    MESSAGE_ANCESTOR_SEL,
    ...DOM_CONTRACTS["upload.preview"].primary,
    ...DOM_CONTRACTS["upload.preview"].fallback,
  ].join(", ");

  // Explicit mode.switcher custom elements (<bard-mode-switcher>) may live inside a responsive
  // mobile <header> when a minimized worker window renders at narrow viewport width; still exclude
  // sidebars, navigation lists, chat messages, and upload previews.
  const MODE_SWITCHER_EXCLUDED_SEL = [
    "nav",
    "bard-sidenav",
    "aside",
    MESSAGE_ANCESTOR_SEL,
    ...DOM_CONTRACTS["upload.preview"].primary,
    ...DOM_CONTRACTS["upload.preview"].fallback,
  ].join(", ");

  const MODE_LABEL_RE = /Neon|Helium|Hydrogen|Carbon|Orchestrator|\b(?:Pro|Fast|Flash|Thinking)\b|\u6c16|\u6c26|\u6c22|\u78b3|\u5feb\u901f|\u601d\u8003/i;
  const MODE_ICON_LIGATURE_RE =
    /(?:keyboard_arrow_down|keyboard_arrow_up|expand_more|expand_less|arrow_drop_down|chevron_right|chevron_left|unfold_more|auto_awesome)|\b(?:check|spark|sparkles)\b/gi;

  function getContractSelector(contractId, includeFallback) {
    const c = DOM_CONTRACTS[contractId];
    if (!c) return "";
    if (includeFallback === false) return c.primary.join(", ");
    return [...c.primary, ...c.fallback].join(", ");
  }

  /**
   * Bounded deep CSS query across Light DOM and open Shadow DOM roots.
   * Enforces maxDepth and maxNodes limits and tracks visited roots to prevent hangs/cycles.
   */
  function queryAllDeep(root, selector, opts) {
    const maxDepth =
      opts && typeof opts.maxDepth === "number" && opts.maxDepth >= 0
        ? opts.maxDepth
        : DEFAULT_MAX_DEPTH;
    const maxNodes =
      opts && typeof opts.maxNodes === "number" && opts.maxNodes > 0
        ? opts.maxNodes
        : DEFAULT_MAX_NODES;

    const seen = new Set();
    const visitedRoots = new Set();
    const out = [];
    let scannedNodes = 0;

    const visit = (node, depth) => {
      if (!node || typeof node.querySelectorAll !== "function") return;
      if (depth > maxDepth || scannedNodes >= maxNodes || out.length >= maxNodes) return;
      if (visitedRoots.has(node)) return;
      visitedRoots.add(node);

      try {
        const matched = node.querySelectorAll(selector);
        for (let i = 0; i < matched.length && out.length < maxNodes; i++) {
          const el = matched[i];
          if (!seen.has(el)) {
            seen.add(el);
            out.push(el);
          }
        }
      } catch (_) {}

      if (depth >= maxDepth || scannedNodes >= maxNodes || out.length >= maxNodes) return;
      if (node.shadowRoot) {
        visit(node.shadowRoot, depth + 1);
      }
      try {
        const all = node.querySelectorAll("*");
        for (let i = 0; i < all.length && scannedNodes < maxNodes && out.length < maxNodes; i++) {
          scannedNodes++;
          const el = all[i];
          if (el && el.shadowRoot) {
            visit(el.shadowRoot, depth + 1);
          }
        }
      } catch (_) {}
    };

    visit(root, 0);
    return out;
  }

  function querySelectorList(targetRoot, selector, opts) {
    const useDeep = opts && opts.deep === true;
    const allowDeepFallback = !opts || opts.deep !== false;
    const includeSelf = Boolean(opts && opts.includeSelf);
    const maxDepth =
      opts && typeof opts.maxDepth === "number" ? opts.maxDepth : DEFAULT_MAX_DEPTH;
    const maxNodes =
      opts && typeof opts.maxNodes === "number" ? opts.maxNodes : DEFAULT_MAX_NODES;

    const out = [];
    const seen = new Set();
    const pushUnique = (el) => {
      if (el && !seen.has(el)) {
        seen.add(el);
        out.push(el);
      }
    };

    if (includeSelf && targetRoot && typeof targetRoot.matches === "function") {
      try {
        if (targetRoot.matches(selector)) {
          pushUnique(targetRoot);
        }
      } catch (_) {}
    }

    if (useDeep) {
      for (const el of queryAllDeep(targetRoot, selector, { maxDepth, maxNodes })) {
        pushUnique(el);
      }
      return out;
    }

    try {
      const light = targetRoot.querySelectorAll(selector);
      for (let i = 0; i < light.length; i++) {
        pushUnique(light[i]);
      }
    } catch (_) {}

    if (out.length === 0 && allowDeepFallback) {
      for (const el of queryAllDeep(targetRoot, selector, { maxDepth, maxNodes })) {
        pushUnique(el);
      }
    }
    return out;
  }

  /**
   * Declarative primary -> fallback contract lookup.
   * Tries all primary selectors first (deduplicated in priority order); if none match
   * (after optional opts.filter), falls back sequentially through contract.fallback.
   */
  function queryAllContract(contractId, root, opts) {
    const contract = DOM_CONTRACTS[contractId];
    const targetRoot = root || (typeof document !== "undefined" ? document : null);
    if (!contract || !targetRoot || typeof targetRoot.querySelectorAll !== "function") {
      return [];
    }
    const filter = opts && typeof opts.filter === "function" ? opts.filter : null;
    const includeFallback = !opts || opts.includeFallback !== false;
    const collectAllFallback = Boolean(opts && opts.collectAllFallback);

    const primaryHits = [];
    const seenPrimary = new Set();
    for (let i = 0; i < contract.primary.length; i++) {
      const hits = querySelectorList(targetRoot, contract.primary[i], opts);
      for (const el of hits) {
        if (seenPrimary.has(el)) continue;
        seenPrimary.add(el);
        if (!filter || filter(el)) {
          primaryHits.push(el);
        }
      }
    }
    if (primaryHits.length > 0 || !includeFallback) {
      return primaryHits;
    }

    const fallbackHits = [];
    const seenFallback = new Set();
    for (let j = 0; j < contract.fallback.length; j++) {
      const hits = querySelectorList(targetRoot, contract.fallback[j], opts);
      const matchedThis = [];
      for (const el of hits) {
        if (seenFallback.has(el)) continue;
        seenFallback.add(el);
        if (!filter || filter(el)) {
          matchedThis.push(el);
        }
      }
      if (matchedThis.length > 0) {
        if (!collectAllFallback) {
          return matchedThis;
        }
        for (const el of matchedThis) {
          fallbackHits.push(el);
        }
      }
    }
    return fallbackHits;
  }

  function queryContract(contractId, root, opts) {
    const hits = queryAllContract(contractId, root, opts);
    return hits.length > 0 ? hits[0] : null;
  }

  function isVisibleEl(el) {
    if (!el || el.nodeType !== 1) return false;
    if (el.hidden || (el.getAttribute && el.getAttribute("aria-hidden") === "true")) {
      return false;
    }
    try {
      const win =
        (el.ownerDocument && el.ownerDocument.defaultView) ||
        (typeof window !== "undefined" ? window : globalScope);
      if (win && typeof win.getComputedStyle === "function") {
        const st = win.getComputedStyle(el);
        if (
          !st ||
          st.display === "none" ||
          st.visibility === "hidden" ||
          parseFloat(st.opacity || "1") === 0
        ) {
          return false;
        }
      }
      if (typeof el.getBoundingClientRect === "function") {
        const rect = el.getBoundingClientRect();
        if (!rect || rect.width <= 0 || rect.height <= 0) return false;
      }
    } catch (_) {
      return false;
    }
    return true;
  }

  function isInsideMessage(el, includeCode) {
    if (!el || typeof el.closest !== "function") return false;
    return Boolean(el.closest(includeCode ? MESSAGE_WITH_CODE_ANCESTOR_SEL : MESSAGE_ANCESTOR_SEL));
  }

  function composerRoot(box) {
    if (!box) return null;
    return box.closest('input-area-v2, form, [data-test-id="composer"], .composer') ||
      box.closest('.text-input-field, .input-area-container, [class*="input-area"]') || null;
  }

  function isActiveStopBtn(btn) {
    if (!btn || btn.disabled || (btn.getAttribute && btn.getAttribute("aria-disabled") === "true")) {
      return false;
    }
    if (isInsideMessage(btn) || !isVisibleEl(btn) || btn.closest(
      `dialog, [role="dialog"], [role="alertdialog"], nav, aside, bard-sidenav, [hidden], [aria-hidden="true"], images-files-uploader, ${getContractSelector("upload.preview")}`
    )) return false;
    const label = (btn.getAttribute("aria-label") || "").trim();
    if (/^(?:(?:stop|cancel) (?:generating(?: (?:a |the )?response)?|generation|response|responding)|(?:\u505c\u6b62|\u53d6\u6d88)(?:\u751f\u6210(?:\u56de\u590d|\u56de\u7b54|\u5185\u5bb9)?|\u56de\u7b54|\u56de\u590d))$/i.test(label)) return true;
    if (label && !/^(?:stop|\u505c\u6b62)$/i.test(label)) return false;
    return Boolean(composerRoot(btn) || btn.closest(".send-button-container")) &&
      btn.matches(getContractSelector("composer.stopBtn"));
  }

  function findActiveStopBtn(doc, box) {
    const d = doc || (typeof document !== "undefined" ? document : null);
    if (!d || typeof d.querySelectorAll !== "function") return null;
    const root = composerRoot(box || queryContract("composer.textbox", d, {
      filter: (el) => !isInsideMessage(el) && isVisibleEl(el),
    }));
    return queryContract("composer.stopBtn", d, {
      filter: (btn) => isActiveStopBtn(btn) && (!root || !composerRoot(btn) || root.contains(btn)),
    });
  }

  function stripActionToolbar(raw) {
    return String(raw || "").replace(/\r\n?/g, "\n")
      .replace(/(?:^|\n)\s*thumb_up\s+thumb_down\s+content_copy\s+more_horiz\s*$/, "");
  }

  function cleanAllResponseText(raw) {
    if (!raw) return "";
    const lines = stripActionToolbar(raw).split("\n");
    let start = 0;
    while (start < lines.length && (!lines[start].trim() || CHROME_RESPONSE_LINES.has(lines[start].trim()))) {
      start++;
    }
    let end = lines.length - 1;
    while (end >= start && (!lines[end].trim() || CHROME_RESPONSE_LINES.has(lines[end].trim()))) {
      end--;
    }
    return stripActionToolbar(lines.slice(start, end + 1).join("\n")).trim();
  }

  function isModeIconNode(node) {
    if (!node || node.nodeType !== 1) return false;
    const tag = String(node.tagName || "").toLowerCase();
    if (tag === "mat-icon" || tag === "svg" || tag === "style" || tag === "script") return true;
    if (node.getAttribute && node.getAttribute("aria-hidden") === "true") return true;
    const cls = typeof node.className === "string" ? node.className : "";
    return /\b(?:google-symbols|material-icons|material-symbols|mat-icon)\b/i.test(cls);
  }

  function cleanModeText(raw) {
    return String(raw || "")
      .replace(/^(?:Selected\s+model\s*:\s*|\u5df2\u9009\u6a21\u578b\s*[:\uff1a]\s*)/i, "")
      .replace(MODE_ICON_LIGATURE_RE, " ")
      .replace(/\s+/g, " ")
      .trim();
  }

  function extractModeTextNodes(el) {
    if (!el) return "";
    const parts = [];
    const walk = (node, depth) => {
      if (!node || depth > 8) return;
      if (node.nodeType === 3) {
        const v = String(node.nodeValue || "").trim();
        if (v) parts.push(v);
        return;
      }
      if (node.nodeType !== 1) return;
      if (node !== el && isModeIconNode(node)) return;
      if (node.shadowRoot && node.shadowRoot.childNodes) {
        for (const child of node.shadowRoot.childNodes) {
          walk(child, depth + 1);
        }
      }
      for (const child of node.childNodes || []) {
        walk(child, depth + 1);
      }
    };
    walk(el, 0);
    return cleanModeText(parts.join(" "));
  }

  /**
   * Extract the active mode label from a mode-switcher element, remaining resilient in
   * minimized/hidden Chrome worker windows where layout-dependent `innerText` can return "".
   */
  function getModeLabel(el) {
    if (!el) return "";
    const candidates = [
      cleanModeText(el.innerText || ""),
      cleanModeText(el.getAttribute ? el.getAttribute("aria-label") : ""),
      extractModeTextNodes(el),
      cleanModeText(el.textContent || ""),
    ].filter(Boolean);
    const modeHit = candidates.find((t) => t.length < 48 && MODE_LABEL_RE.test(t));
    if (modeHit) return modeHit;
    return candidates[0] || "";
  }

  function findModeButton(doc) {
    const d = doc || (typeof document !== "undefined" ? document : null);
    if (!d || typeof d.querySelectorAll !== "function") return null;
    const matchesModeLabel = (b, allowHeader) => {
      const excl = allowHeader ? MODE_SWITCHER_EXCLUDED_SEL : MODE_EXCLUDED_SEL;
      if (!b || (b.closest && b.closest(excl))) return false;
      const t = getModeLabel(b);
      return t.length > 0 && t.length < 48 && MODE_LABEL_RE.test(t);
    };

    const switchers = queryAllContract("mode.switcher", d, { collectAllFallback: true });
    for (const sw of switchers) {
      if (typeof sw.matches === "function" && sw.matches('button, [role="button"]') && matchesModeLabel(sw, true)) {
        return sw;
      }
      if (typeof sw.querySelectorAll === "function") {
        const innerBtns = queryAllDeep(sw, 'button, [role="button"]', { maxDepth: 4, maxNodes: 200 });
        const inner = innerBtns.find((b) => matchesModeLabel(b, true));
        if (inner) return inner;
      }
      // Inside active/locked Task threads, bard-mode-switcher may render a static label without a button role.
      if (matchesModeLabel(sw, true)) {
        return sw;
      }
    }

    const buttons = [...d.querySelectorAll('button, [role="button"]')];
    const legacy = buttons.find((b) => b.closest("input-area-v2") && matchesModeLabel(b, false));
    if (legacy) return legacy;

    const box = queryContract("composer.textbox", d, {
      filter: (el) => isVisibleEl(el) && !el.closest(MODE_EXCLUDED_SEL),
    });
    let root = box && box.parentElement;
    for (let depth = 0; root && depth < 8; depth++, root = root.parentElement) {
      if (root.matches('body, html, main, [role="main"]')) break;
      const controls = root.querySelectorAll('button, [role="button"], [role="combobox"], [aria-haspopup]');
      for (const el of controls) {
        if (box.contains(el) || el.contains(box) || !isVisibleEl(el) || !matchesModeLabel(el, false)) continue;
        if (el.closest('[role="menu"], [role="listbox"], [role="dialog"], [role="option"], [role="menuitem"], [contenteditable="true"]')) continue;
        if (/^(?:Gemini\s*)?(?:Neon|Helium|Hydrogen|Carbon|Orchestrator|Fast|Flash|Thinking|Pro|\u6c16|\u6c26|\u6c22|\u78b3|\u5feb\u901f|\u601d\u8003)$/i.test(getModeLabel(el))) return el;
      }
    }
    return null;
  }

  function evaluateContractProbe(doc, opts) {
    const d = doc || (typeof document !== "undefined" ? document : null);
    const probeOpts = opts || {};
    const maxDepth =
      typeof probeOpts.maxDepth === "number" ? probeOpts.maxDepth : DEFAULT_MAX_DEPTH;
    const maxNodes =
      typeof probeOpts.maxNodes === "number" ? probeOpts.maxNodes : DEFAULT_MAX_NODES;
    const requireContextual = Boolean(probeOpts.requireContextual);

    const contracts = {};
    const failedCritical = [];
    const failedWarn = [];
    const fallbackMatches = [];

    const matchContract = (contract) => {
      if (!d) {
        return {
          ok: false,
          severity: contract.severity,
          matchedBy: null,
          count: 0,
        };
      }
      for (let i = 0; i < contract.primary.length; i++) {
        const hits = queryAllDeep(d, contract.primary[i], { maxDepth, maxNodes })
          .filter((el) => contract.id !== "composer.stopBtn" || isActiveStopBtn(el));
        if (hits.length > 0) {
          return {
            ok: true,
            severity: contract.severity,
            matchedBy: `primary[${i}]`,
            count: hits.length,
          };
        }
      }
      for (let j = 0; j < contract.fallback.length; j++) {
        const hits = queryAllDeep(d, contract.fallback[j], { maxDepth, maxNodes })
          .filter((el) => contract.id !== "composer.stopBtn" || isActiveStopBtn(el));
        if (hits.length > 0) {
          return {
            ok: true,
            severity: contract.severity,
            matchedBy: `fallback[${j}]`,
            count: hits.length,
            usedFallback: true,
          };
        }
      }
      return {
        ok: false,
        severity: contract.severity,
        matchedBy: null,
        count: 0,
      };
    };

    const allContracts = Object.values(DOM_CONTRACTS);
    for (const contract of allContracts) {
      contracts[contract.id] = matchContract(contract);
    }

    if (!contracts["mode.switcher"].ok && findModeButton(d)) {
      contracts["mode.switcher"] = { ok: true, severity: "warn", matchedBy: "composer-control", count: 1 };
    }

    // Modern Gemini Web hides the Send button while the composer textbox is empty
    // and renders a microphone/dictation button in its place until text is entered.
    // Avoid false-positive critical contract alerts on an idle empty composer while
    // keeping broken-page detection strict when textbox or composer chrome is missing.
    if (
      d &&
      contracts["composer.textbox"] &&
      contracts["composer.textbox"].ok &&
      contracts["composer.sendBtn"] &&
      !contracts["composer.sendBtn"].ok
    ) {
      const boxHits = queryAllContract("composer.textbox", d);
      const box = boxHits[0] || null;
      const boxEmpty =
        !box ||
        String(box.value !== undefined ? box.value : box.innerText || box.textContent || "").trim().length === 0;
      if (boxEmpty) {
        const micHits = queryAllDeep(
          d,
          'input-area-v2 speech-dictation-mic-button, input-area-v2 button[aria-label*="Microphone"], input-area-v2 button[aria-label*="microphone"], input-area-v2 button[aria-label*="Voice input"], input-area-v2 button[aria-label*="voice input"], input-area-v2 button[aria-label*="\u9ea6\u514b\u98ce"], input-area-v2 button[aria-label*="\u8bed\u97f3"], input-area-v2 button.speech_dictation_mic_button',
          { maxDepth, maxNodes }
        );
        if (micHits.length > 0) {
          contracts["composer.sendBtn"] = {
            ok: true,
            severity: DOM_CONTRACTS["composer.sendBtn"].severity,
            matchedBy: "empty-composer-mic",
            count: micHits.length,
          };
        }
      }
    }

    for (const contract of allContracts) {
      const res = contracts[contract.id];
      const isAlways = contract.required === "always" || requireContextual;
      const parentMatched =
        contract.requiredWhenParent &&
        contracts[contract.requiredWhenParent] &&
        contracts[contract.requiredWhenParent].ok;
      const enforced = isAlways || Boolean(parentMatched);

      if (!res.ok) {
        if (enforced) {
          if (contract.severity === "critical") {
            failedCritical.push(contract.id);
          } else {
            failedWarn.push(contract.id);
          }
        }
      } else if (res.usedFallback && enforced) {
        fallbackMatches.push(contract.id);
      }
    }

    let status = "ok";
    if (failedCritical.length > 0) {
      status = "broken";
    } else if (failedWarn.length > 0 || fallbackMatches.length > 0) {
      status = "degraded";
    }

    const url =
      (d && d.location && d.location.href) ||
      (typeof location === "object" && location && location.href) ||
      (globalScope && globalScope.location && globalScope.location.href) ||
      "";

    return {
      ok: status !== "broken",
      adapterVersion: ADAPTER_VERSION,
      status,
      url: String(url || ""),
      contracts,
      failedCritical,
      failedWarn,
      fallbackMatches,
      probedAt: new Date().toISOString(),
    };
  }

  /**
   * Single-tab FIFO idempotent download lock stored in the non-enumerable Symbol runtime.
   * Prevents concurrent fetchArtifact executions from interleaving monkey-patches
   * of window.open, HTMLAnchorElement.prototype.click, and URL.createObjectURL/revokeObjectURL.
   */
  function getDownloadLockHost(win) {
    return win || (typeof window !== "undefined" ? window : globalScope);
  }

  function acquireArtifactDownloadLock(win) {
    const host = getDownloadLockHost(win);
    const hostRt = getRuntime(host);
    if (!hostRt.artifactDownloadLock || typeof hostRt.artifactDownloadLock !== "object") {
      hostRt.artifactDownloadLock = {
        tail: Promise.resolve(),
        active: false,
        depth: 0,
      };
    }
    const lock = hostRt.artifactDownloadLock;
    const prev = lock.tail || Promise.resolve();
    let releaseFn;
    const current = new Promise((resolve) => {
      releaseFn = resolve;
    });
    lock.tail = prev.then(
      () => current,
      () => current
    );

    const onAcquired = () => {
      lock.active = true;
      lock.depth = (lock.depth || 0) + 1;
      let released = false;
      return () => {
        if (released) return;
        released = true;
        lock.depth = Math.max(0, (lock.depth || 1) - 1);
        if (lock.depth === 0) lock.active = false;
        releaseFn();
      };
    };

    return prev.then(onAcquired, onAcquired);
  }

  async function withArtifactDownloadLock(fn, win) {
    const release = await acquireArtifactDownloadLock(win);
    try {
      return await fn();
    } finally {
      release();
    }
  }

  const api = {
    version: ADAPTER_VERSION,
    ADAPTER_VERSION,
    DOM_CONTRACTS,
    DEFAULT_MAX_DEPTH,
    DEFAULT_MAX_NODES,
    getContractSelector,
    queryAllDeep,
    queryContract,
    queryAllContract,
    isVisibleEl,
    isInsideMessage,
    composerRoot,
    isActiveStopBtn,
    findActiveStopBtn,
    stripActionToolbar,
    cleanAllResponseText,
    getModeLabel,
    findModeButton,
    evaluateContractProbe,
    acquireArtifactDownloadLock,
    withArtifactDownloadLock,
  };

  if (rt) {
    rt.contracts = api;
  }
  if (typeof module === "object" && module && module.exports) {
    module.exports = api;
  }
})(typeof globalThis !== "undefined" ? globalThis : typeof window !== "undefined" ? window : this);
