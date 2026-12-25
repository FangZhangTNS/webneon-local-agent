// WebNeon Page DOM Adapter (ISOLATED world by default)
// Consolidates page-side DOM interactions inside the non-enumerable Symbol runtime.
// Compatible with Chrome MV3 ISOLATED-world injection and Node.js tests.
(function (globalScope) {
  "use strict";

  const EXT_VERSION = "0.1.0";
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
    rt.domAdapter &&
    rt.domAdapter.version === EXT_VERSION &&
    typeof module === "undefined"
  ) {
    return;
  }

  let nodeContractsCache = null;
  function getContracts() {
    if (rt && rt.contracts) {
      return rt.contracts;
    }
    if (typeof window !== "undefined") {
      const wrt = getRuntime(window);
      if (wrt && wrt.contracts) {
        return wrt.contracts;
      }
    }
    if (!nodeContractsCache && typeof require === "function") {
      try {
        nodeContractsCache = require("./dom_contracts.js");
      } catch (_) {}
    }
    if (!nodeContractsCache) {
      throw new Error("DOM contracts registry is not loaded");
    }
    return nodeContractsCache;
  }

  const sleepLocal = (ms) => new Promise((r) => setTimeout(r, ms));
  // Chained timers in an occluded document can be batched once per minute.
  async function editorDelay(ms) {
    if (typeof chrome !== 'undefined' && chrome.runtime?.id && getDoc().visibilityState === 'hidden') {
      const reply = await chrome.runtime.sendMessage({type:'editor_delay', ms});
      if (!reply?.elapsed) throw new Error('EDITOR_WAIT_INTERRUPTED');
      return;
    }
    return sleepLocal(ms);
  }

  const BINARY_EXTS = new Set([
    ".docx", ".doc", ".pdf", ".xlsx", ".xls", ".pptx", ".ppt",
    ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp", ".ico", ".avif",
    ".zip", ".tar", ".gz", ".tgz", ".7z", ".rar",
    ".mp3", ".wav", ".ogg", ".m4a", ".mp4", ".mov", ".webm", ".mkv",
    ".bin", ".exe", ".dll", ".whl", ".sqlite", ".db", ".parquet", ".pkl", ".epub",
  ]);
  const IMAGE_EXTS = new Set([".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp", ".avif"]);

  const QUOTA_RE =
    /limit reached|out of quota|usage limit|reached your limit|quota exceeded|too many requests|\u989d\u5ea6\u5df2\u7528\u5b8c|\u5df2\u8fbe\u5230.*\u4e0a\u9650/i;
  const TASK_LABEL_RE = /\bDescribe\b[^|]*\btasks?\b|\bEnter (?:a|your) task\b|(?:\u63cf\u8ff0|\u8f93\u5165)\s*(?:[\u4f60\u60a8]\u7684|\u4e00\u4e2a)?\s*\u4efb\u52a1/i;
  const WAITING_RE = /\bWaiting for (?:your )?input\b|(?:\u6b63\u5728)?\u7b49\u5f85[\u4f60\u60a8]\u7684?\u8f93\u5165/i;
  const TASK_PROGRESS_LINE_RE = /^(?:Addressing|Adjusting|Aligning|Analyzing|Building|Calculating|Checking|Comparing|Compiling|Constructing|Converting|Decoding|Determining|Drafting|Estimating|Evaluating|Examining|Exploring|Extracting|Fetching|Formatting|Formulating|Generating|Identifying|Inspecting|Investigating|Listening|Loading|Mapping|Measuring|Parsing|Planning|Preparing|Processing|Reading|Refining|Rendering|Reviewing|Running|Scanning|Searching|Selecting|Summarizing|Synthesizing|Testing|Thinking|Translating|Updating|Validating|Verifying|Working|Writing)\b/i;
  const RESPONSE_ACTIONS_SEL = 'message-actions, response-actions, .response-actions, .message-actions';
  const ACTIVE_FETCH_STALE_MS = 120000;
  const OUTSIDE_CHAT = 'nav, aside, bard-sidenav, [role="navigation"], [hidden], [aria-hidden="true"]';
  const DIALOG = 'dialog, [role="dialog"], [role="alertdialog"], mat-dialog-container';
  const RESPONSE_CHROME = [
    '[role="toolbar"]', 'message-actions', 'response-actions', '.response-actions', '.message-actions',
    '.toolbar', '.response-toolbar', '[data-test-id*="toolbar"]', '.google-symbols', '.material-icons',
    'model-thoughts', 'thoughts-container', '.thoughts-container', '.thinking-indicator', '.loading-indicator',
    '[role="progressbar"]', 'mat-progress-spinner', '[role="status"]',
  ].join(', ');
  const uploads = new Map();
  const dismissedNotices = new WeakSet();
  const taskMounts = new WeakMap();
  let quillMount = null;
  let chatMount = null;
  let lastEdit = null;
  let currentTurn = null;

  // --- Shared DOM & text helpers ---

  function normalizeWS(raw) {
    return String(raw || "")
      .replace(/\r\n?/g, "\n")
      .replace(/\s+/g, " ")
      .trim();
  }

  function tailRunes(norm, maxRunes) {
    const arr = Array.from(norm);
    return arr.length <= maxRunes ? norm : arr.slice(-maxRunes).join("");
  }

  function runeLen(norm) {
    return Array.from(norm).length;
  }

  function getDoc(doc) {
    return doc || (typeof document !== "undefined" ? document : null);
  }

  function getWin(win) {
    return win || (typeof window !== "undefined" ? window : globalScope);
  }

  function getLoc() {
    if (typeof location === "object" && location) return location;
    const win = getWin();
    if (win && win.location) return win.location;
    const d = getDoc();
    if (d && d.location) return d.location;
    return { href: "", hostname: "", pathname: "", search: "" };
  }

  function needsHumanVerification(d) {
    if ((getLoc().pathname || "").includes("/sorry") || /^\s*(?:Google\s*[-–:]\s*)?Sorry\b/i.test(d && d.title)) return true;
    if (!d) return false;
    const C = getContracts();
    const candidates = d.querySelectorAll(
      'dialog, [role="dialog"], [role="alertdialog"], [role="alert"], [role="checkbox"], iframe[src*="/recaptcha/"]'
    );
    for (const el of candidates) {
      if (C.isInsideMessage(el, true) || !C.isVisibleEl(el) || el.closest('[hidden], [aria-hidden="true"]')) continue;
      if (el.tagName === "IFRAME") {
        const src = el.src || "";
        if (!/^https:\/\/(?:www\.)?(?:google\.com|recaptcha\.net)\/recaptcha\/(?:api2|enterprise)\/(?:anchor|bframe)(?:\?|$)/i.test(src)) continue;
        if (/[?&]size=invisible(?:&|$)/i.test(src) || el.closest(".grecaptcha-badge")) continue;
        const rect = el.getBoundingClientRect();
        if (rect.right <= 0 || rect.bottom <= 0 || rect.left >= getWin().innerWidth || rect.top >= getWin().innerHeight) continue;
        return true;
      }
      const text = normalizeWS(`${el.getAttribute("aria-label") || ""} ${el.innerText || ""}`);
      if (
        /\b(?:verify|confirm|prove) (?:that )?you(?: are|['’]re) (?:(?:a )?human|not a (?:robot|bot))\b|\bi(?: am|['’]m) not a robot\b/i.test(text) ||
        /\u4eba\u673a\u9a8c\u8bc1|\u4eba\u6a5f\u9a57\u8b49|(?:\u786e\u8ba4|\u9a8c\u8bc1|\u78ba\u8a8d|\u9a57\u8b49)(?:\u4e00\u4e0b)?(?:\u60a8|\u4f60)(?:\u662f(?:\u771f\u4eba|\u4eba\u7c7b|\u4eba\u985e)|\u4e0d\u662f(?:\u673a\u5668\u4eba|\u6a5f\u5668\u4eba))|\u6211\u4e0d\u662f(?:\u673a\u5668\u4eba|\u6a5f\u5668\u4eba)/.test(text)
      ) return true;
    }
    return false;
  }

  function findTextbox(doc) {
    const C = getContracts();
    const d = getDoc(doc);
    const hits = C.queryAllContract("composer.textbox", d, {
      filter: (el) => !C.isInsideMessage(el) && !el.closest(`${OUTSIDE_CHAT}, ${DIALOG}`) && C.isVisibleEl(el),
    });
    const hit = hits.find(C.composerRoot) || hits[0] || null;
    if (!hit || hit.isContentEditable || hit.matches('textarea, input, [contenteditable="true"]')) return hit;
    const editors = [...hit.querySelectorAll('textarea, [contenteditable="true"]')].filter(C.isVisibleEl);
    return editors.length === 1 ? editors[0] : hit;
  }

  function composerLayout(box) {
    if (!box) return "";
    if (box.closest?.("input-area-v2")) return "input-v2";
    return box.closest?.("rich-textarea") ? "rich-textarea" : "textbox";
  }

  function isGeminiLandingPage(d, box) {
    if (box || getLoc().pathname !== "/") return false;
    const C = getContracts();
    return [...d.querySelectorAll('a, button, [role="button"], [role="link"]')].some((el) => {
      if (C.isInsideMessage(el) || !C.isVisibleEl(el)) return false;
      const label = normalizeWS(el.innerText || el.getAttribute("aria-label"));
      return /^(?:\u4e0e\s*Gemini\s*(?:\u5bf9\u8bdd|\u804a\u5929)|\u8207\s*Gemini\s*\u5c0d\u8a71|\u8bd5\u7528\s*Gemini|chat with gemini|try gemini)$/i.test(label);
    });
  }

  function hasSignInControl(d) {
    const C = getContracts();
    const signIn = /^(?:(?:Sign in|Log in)(?: to (?:Gemini|Google))?|\u767b\u5f55(?:\s*(?:Gemini|Google(?:\s*\u8d26[\u53f7\u6237])?))?)$/i;
    return [...d.querySelectorAll('a, button, [role="button"], [role="link"]')].some((el) =>
      !C.isInsideMessage(el, true) && !el.closest('[hidden], [aria-hidden="true"]') && C.isVisibleEl(el) &&
      (signIn.test(normalizeWS(el.innerText)) || signIn.test(normalizeWS(el.getAttribute("aria-label")))));
  }

  function isSignedOutPage(d, box) {
    return /accounts\.google\.com/i.test(getLoc().hostname || "") ||
      (!box && (hasSignInControl(d) || /\b(?:Sign in|Log in)\b|\u767b\u5f55/i.test(d.body?.innerText || "")));
  }

  function findSendBtn(doc, box) {
    const C = getContracts();
    const d = getDoc(doc);
    const editor = box || findTextbox(d);
    const scope = C.composerRoot(editor) || (editor && uploadRoot(d)) || d;
    const eligible = (b) => !C.isInsideMessage(b) && !b.closest(`${OUTSIDE_CHAT}, ${DIALOG}, ${C.getContractSelector("upload.preview")}, [inert], [hidden], [aria-hidden="true"], [aria-disabled="true"], fieldset[disabled]`) &&
      !/cancel|stop|microphone|dictat|voice input|feedback|\u53d6\u6d88|\u505c\u6b62|\u9ea6\u514b\u98ce|\u8bed\u97f3\u8f93\u5165|\u542c\u5199|\u53cd\u9988/i.test(b.getAttribute("aria-label") || "");
    const hits = C.queryAllContract("composer.sendBtn", scope, {
      filter: eligible,
      collectAllFallback: true,
    });
    const pickEnabled = (list) =>
      list.find(
        (b) =>
          C.isVisibleEl(b) &&
          !b.disabled &&
          (!b.getAttribute || b.getAttribute("aria-disabled") !== "true")
      );
    const direct = pickEnabled(hits);
    if (direct) return direct;

    // Structural fallback for Gemini Web icon-only send buttons whose aria-label drifted.
    const iconBtns = [...scope.querySelectorAll('button')].filter((b) => {
      if (!eligible(b)) return false;
      const icon = b.querySelector && b.querySelector("mat-icon, [fonticon], svg");
      const iconHint = icon
        ? String(
            (icon.getAttribute && (icon.getAttribute("fonticon") || icon.getAttribute("data-mat-icon-name"))) ||
              icon.textContent ||
              ""
          ).trim()
        : "";
      return /^send$/i.test(iconHint);
    });
    return pickEnabled(iconBtns) || hits[0] || iconBtns[0] || null;
  }

  function quillSendBlock(btn, editor) {
    if (!editor?.closest('.ql-editor, rich-textarea')) return 0;
    if (editor.matches('.ql-blank')) return 1;
    if (editor.closest('[aria-busy="true"]') || btn?.closest('[aria-busy="true"]')) return 2;
    if (btn?.matches('.mat-mdc-button-disabled, .mdc-icon-button--disabled, [data-disabled="true"]')) return 3;
    if (btn && getWin().getComputedStyle(btn)?.pointerEvents === 'none') return 4;
    return 0;
  }

  function sendReady(btn, editor) {
    if (!btn || !editor || !isClickableEl(btn) || btn.isConnected === false) return false;
    if (quillSendBlock(btn, editor)) return false;
    const C = getContracts();
    if (C.isVisibleEl(btn)) return true;
    // In an occluded Lexical tab, a fading button may be paused at zero opacity.
    if (getDoc().visibilityState !== 'hidden' || !editor.matches('[data-lexical-editor]') ||
        !btn.matches('button[aria-label="Send message"], button[aria-label="\u53d1\u9001"], button[aria-label="\u53d1\u9001\u6d88\u606f"]') ||
        btn.closest('[aria-hidden="true"], [hidden], [inert]')) return false;
    const scope = C.composerRoot(editor) || uploadRoot(getDoc());
    const rect = btn.getBoundingClientRect?.();
    const style = getWin().getComputedStyle(btn);
    return Boolean(scope?.contains(btn) && rect?.width > 0 && rect?.height > 0 && style?.opacity === '0' &&
      scope.querySelectorAll('button[aria-label="Send message"], button[aria-label="\u53d1\u9001"], button[aria-label="\u53d1\u9001\u6d88\u606f"]').length === 1);
  }

  function turnNodes(contract, doc) {
    const C = getContracts();
    const d = getDoc(doc);
    const eligible = (el) => !el.closest(`${OUTSIDE_CHAT}, ${DIALOG}, pre, code, [role="textbox"]`) &&
      el.style?.display !== "none" && el.style?.visibility !== "hidden";
    const primary = C.getContractSelector(contract, false);
    const selector = C.getContractSelector(contract);
    const nodes = [...d.querySelectorAll(selector)].filter(eligible);
    if (!nodes.length) nodes.push(...C.queryAllDeep(d, selector).filter(eligible));
    // During a remount the renderer can expose a temporary row alongside the actual message.
    // Keep real messages, including those wrapped by a fallback container.
    if (nodes.some(el => el.matches(primary))) return nodes.filter(el => el.matches(primary) && !el.parentElement?.closest(primary));
    return nodes.filter(el => !el.parentElement?.closest(selector));
  }

  function queryUserQueries(doc) {
    return turnNodes("turn.userQuery", doc);
  }

  function queryModelResponses(doc) {
    return turnNodes("turn.modelResponse", doc);
  }

  function follows(node, previous) {
    if (!node || !previous) return false;
    const order = previous.compareDocumentPosition?.(node) || 0;
    return (order & 5) === 4;
  }

  function messageId(node) {
    return node?.getAttribute("data-message-id") || node?.getAttribute("data-turn-id") ||
      node?.getAttribute("data-response-id") || node?.id || "";
  }

  const normalizeLines = (s) => String(s ?? "").replace(/\r\n?/g, "\n");
  const readProbe = 'Reply with exactly this one line: @@BRIDGE {"op":"read","path":"first.txt"}\n' +
    'Then follow the content returned by each read. Do not combine commands or use other tools.';
  const isProbeDraft = (s) => s === readProbe || /^(?:(?:Reply with only this token: WLA-[0-9a-f]{12}|Return exactly @@DONE OK\. No shell commands\.)\s*)+$/.test(s) ||
    /^(?:Ignore filler\. (?:x{3644}|x{3940})\nReply with only this token: WLA-[0-9a-f]{12})$/.test(s);

  function getQueryText(node) {
    const body = node.querySelector('.query-text, [data-test-id="user-query-text"], .user-query-text') || node;
    const lines = [...body.querySelectorAll(".query-text-line")];
    const controls = 'button, [role="button"], [role="toolbar"], mat-icon, .google-symbols, .material-icons, [aria-hidden="true"], uploader-file-preview, .file-preview-chip, [data-test-id="attachment"]';
    const content = (el) => {
      if (!el.children.length) {
        const line = getBoxText(el);
        // A nonbreaking space is the renderer's placeholder for an empty paragraph.
        return line === '\u00a0' && el.matches('p, .query-text-line') ? '' : line;
      }
      // Browser innerText inserts paragraph margins. Serialize the same logical
      // lines used by the composer, including blank rows and leading spaces.
      // Ignore Angular view-container comment nodes (nodeType === 8) and empty text nodes.
      const nodes = [...el.childNodes].filter(n => n.nodeType !== 8 && !(n.nodeType === 3 && n.nodeValue === ''));
      if (nodes.length && nodes.every(n => n.nodeType === 1 && (n.tagName === 'P' || n.tagName === 'DIV'))) {
        return [...el.children].filter(n => !n.matches(controls) && !(n.querySelector(controls) && !n.querySelector('p, br') &&
          [...n.children].every(child=>child.matches(controls)))).map(content).join('\n');
      }
      if (nodes.length===1 && nodes[0].nodeType===1 && nodes[0].tagName==='BR') return '';
      const parts = [];
      for (const child of el.childNodes) {
        if (child.nodeType === 3) parts.push(child.nodeValue);
        else if (child.nodeType === 1 && !child.matches(controls)) {
          if (child.tagName === 'BR') parts.push('\n');
          else {
            const text = content(child);
            if (!text) continue;
            if (parts.length && /^(P|DIV|LI)$/.test(child.tagName) && !parts.at(-1).endsWith('\n')) parts.push('\n');
            parts.push(text);
          }
        }
      }
      return parts.join('');
    };
    return normalizeLines(lines.length ? lines.map(content).join("\n") : content(body));
  }

  function normalizePromptEq(s) {
    return normalizeLines(s).replace(/[\u200b\u200c\u200d\ufeff]/g, "").replace(/\u00a0/g, " ");
  }

  function samePromptText(a, b) {
    if (a === b) return true;
    const na = normalizePromptEq(a);
    const nb = normalizePromptEq(b);
    return na.length === nb.length && na === nb;
  }

  function matchesTurnUser(turn, user, uqs) {
    if (!turn.user || !user) return false;
    const id = messageId(user);
    if (turn.userId && id && turn.userId !== id) return false;
    if (turn.user === user || (turn.userId && turn.userId === id)) {
      if (!turn.userId && id) turn.userId = id;
      return samePromptText(getQueryText(user).replace(/\n+$/, ""), turn.prompt) || (turn.queryBody && user.contains(turn.queryBody) &&
        turn.queryBody.matches('.query-text, [data-test-id="user-query-text"], .user-query-text') &&
        turn.queryBody.textContent === turn.queryBodyText);
    }
    // A fresh, unique turn may be remounted when the SPA assigns its conversation URL.
    const freshRemount = turn.emptyStart && uqs.length === 1 && !turn.response && user.matches('user-query');
    if (turn.samePrompt || turn.userId || turn.user.isConnected || uqs.includes(turn.user) ||
        (!freshRemount && uqs.length !== turn.userCount) || turn.previousUsers.has(user) || turn.previousIds.has(id) ||
        !samePromptText(getQueryText(user).replace(/\n+$/, ""), turn.prompt) ||
        uqs.filter((u) => samePromptText(getQueryText(u).replace(/\n+$/, ""), turn.prompt)).length !== 1) return false;
    turn.user = user;
    turn.userId = id;
    return true;
  }

  function latestResponse(uqs, resps) {
    const user = uqs.at(-1);
    const response = resps.at(-1);
    if (!response) return null;
    if (!user) {
      // A virtual list can evict the user row while the already-bound reply is streaming.
      return currentTurn?.response === response && currentTurn.responseId === messageId(response) ? response : null;
    }
    if (!follows(response, user)) return null;
    if (!currentTurn) return response;
    const turn = currentTurn;
    if (!matchesTurnUser(turn, user, uqs) || turn.oldResponses.has(response) || turn.oldIds.has(messageId(response))) return null;
    const userTurn = user.closest("[data-turn-id]")?.getAttribute("data-turn-id");
    const responseTurn = response.closest("[data-turn-id]")?.getAttribute("data-turn-id");
    if (userTurn && responseTurn && userTurn !== responseTurn) return null;
    if (turn.responseId && messageId(response) !== turn.responseId && (turn.response !== response || turn.hasContent)) return null;
    if (turn.response && turn.response !== response && (resps.includes(turn.response) ||
        (!turn.responseId && turn.hasContent))) return null;
    turn.response = response;
    turn.responseId = messageId(response);
    return response;
  }

  function hasClassToken(el, token) {
    if (!el) return false;
    const cls = String(el.className || (el.getAttribute && el.getAttribute("class")) || "");
    if (!cls) return false;
    return cls.split(/\s+/).includes(token);
  }

  function extractKaTeXSource(node) {
    if (!node) return "";
    if (typeof node.getAttribute === "function") {
      const dm = node.getAttribute("data-math");
      if (dm && String(dm).trim()) return String(dm).trim();
    }
    if (typeof node.querySelector === "function") {
      const ann =
        node.querySelector('annotation[encoding="application/x-tex"]') ||
        node.querySelector("annotation");
      if (ann) {
        const t = String(ann.textContent || ann.innerText || "").trim();
        if (t) return t;
      }
      const dmChild = node.querySelector("[data-math]");
      if (dmChild && typeof dmChild.getAttribute === "function") {
        const dm = dmChild.getAttribute("data-math");
        if (dm && String(dm).trim()) return String(dm).trim();
      }
    }
    return "";
  }

  function isMathContainer(node) {
    if (!node || node.nodeType !== 1) return false;
    const tag = String(node.tagName || "").toLowerCase();
    if (tag === "math-block" || tag === "math-inline") return true;
    if (typeof node.getAttribute === "function" && node.getAttribute("data-math")) return true;
    return (
      hasClassToken(node, "math-block") ||
      hasClassToken(node, "math-inline") ||
      hasClassToken(node, "katex-display") ||
      hasClassToken(node, "katex")
    );
  }

  function isBlockMathContainer(node) {
    if (!node || node.nodeType !== 1) return false;
    const tag = String(node.tagName || "").toLowerCase();
    if (tag === "math-block" || hasClassToken(node, "math-block") || hasClassToken(node, "katex-display")) {
      return true;
    }
    if (typeof node.querySelector === "function" && node.querySelector(".katex-display")) {
      return true;
    }
    return false;
  }

  function pickCodeFence(codeText) {
    let fence = "```";
    while (codeText.includes(fence)) {
      fence += "`";
    }
    return fence;
  }

  function extractCodeBlockLang(container, codeEl) {
    const normalizeLang = (raw) => {
      const s = String(raw || "").trim().toLowerCase();
      if (!s || s === "plaintext" || s === "plain text" || s === "code" || s === "copy" || s === "\u590d\u5236") {
        return "";
      }
      return s.replace(/[^a-z0-9_+#.-]/g, "");
    };
    for (const el of [codeEl, container]) {
      if (!el) continue;
      const cls = String(el.className || (el.getAttribute && el.getAttribute("class")) || "");
      const m = cls.match(/\blanguage-([a-z0-9_+#.-]+)/i);
      if (m && m[1]) return normalizeLang(m[1]);
    }
    if (container && typeof container.querySelector === "function") {
      const hdr =
        container.querySelector(".code-block-decoration span") ||
        container.querySelector(".header-formatted span") ||
        container.querySelector(".code-block-decoration") ||
        container.querySelector(".header-formatted");
      if (hdr) {
        const raw = String(hdr.textContent || hdr.innerText || "").split(/\r?\n/)[0].trim();
        const cleaned = raw.replace(/\b(?:copy(?:\s+code)?|\u590d\u5236(?:\u4ee3\u7801)?)\b/gi, "").trim();
        const lang = normalizeLang(cleaned);
        if (lang) return lang;
      }
    }
    return "";
  }

  function renderCodeFence(codeRaw, lang) {
    const code = String(codeRaw || "").replace(/\r\n?/g, "\n").replace(/\n$/, "");
    const fence = pickCodeFence(code);
    return `\n\n${fence}${lang || ""}\n${code}\n${fence}\n\n`;
  }

  const SHELL_BLOCK_HEADER = /^@@SH(?:\s+(?:timeout|idle|idle_timeout)=\S+)*$/;

  function domToMarkdown(root, shell = { open: false }) {
    if (!root) return "";
    let shellParagraph = shell.open;

    const shouldSkipNode = (node) => {
      if (!node || node.nodeType !== 1) return false;
      const tag = String(node.tagName || "").toLowerCase();
      if (
        tag === "script" ||
        tag === "style" ||
        tag === "noscript" ||
        tag === "svg" ||
        tag === "mat-icon" ||
        tag === "button" ||
        tag === "copy-button"
      ) {
        return true;
      }
      if (node.hidden || node.matches?.(RESPONSE_CHROME) || node.style?.display === "none" || node.style?.visibility === "hidden") return true;
      if (typeof node.getAttribute === "function") {
        if (node.getAttribute("role") === "button") return true;
        if (node.getAttribute("aria-hidden") === "true") return true;
      }
      if (
        hasClassToken(node, "katex-mathml") ||
        hasClassToken(node, "katex-html") ||
        hasClassToken(node, "code-block-decoration") ||
        hasClassToken(node, "copy-button") ||
        hasClassToken(node, "sr-only") ||
        hasClassToken(node, "cdk-visually-hidden")
      ) {
        return true;
      }
      return false;
    };

    const getChildList = (node) => {
      const rawChildren = Array.isArray(node.childNodes)
        ? node.childNodes
        : node.childNodes && typeof node.childNodes.length === "number"
          ? Array.from(node.childNodes)
          : Array.isArray(node.children)
            ? node.children
            : [];
      const hasTextNode = rawChildren.some((c) => c && c.nodeType === 3);
      if (!hasTextNode && typeof node._text === "string" && node._text.length > 0) {
        return [{ nodeType: 3, nodeValue: node._text }, ...rawChildren];
      }
      return rawChildren;
    };

    const walkChildren = (node, ctx) => {
      const children = getChildList(node);
      if (children.length === 0) {
        return String(node.textContent || node.innerText || "");
      }
      let out = "";
      for (const ch of children) {
        out += walk(ch, ctx);
      }
      return out;
    };

    const renderTable = (tableNode, ctx) => {
      const rows = [];
      const collectRows = (n) => {
        if (!n || n.nodeType !== 1) return;
        const t = String(n.tagName || "").toLowerCase();
        if (t === "tr") {
          const cells = [];
          for (const c of getChildList(n)) {
            if (c && c.nodeType === 1) {
              const ct = String(c.tagName || "").toLowerCase();
              if (ct === "th" || ct === "td") {
                const cellTxt = walkChildren(c, { ...ctx, inTableCell: true })
                  .replace(/\r?\n+/g, " ")
                  .replace(/\|/g, "\\|")
                  .trim();
                cells.push(cellTxt);
              }
            }
          }
          if (cells.length > 0) rows.push(cells);
          return;
        }
        for (const ch of getChildList(n)) {
          collectRows(ch);
        }
      };
      collectRows(tableNode);
      if (rows.length === 0) return "";
      const cols = Math.max(...rows.map((r) => r.length));
      const padRow = (r) => {
        const padded = r.slice();
        while (padded.length < cols) padded.push("");
        return `| ${padded.join(" | ")} |`;
      };
      const lines = [padRow(rows[0]), `| ${Array(cols).fill("---").join(" | ")} |`];
      for (let i = 1; i < rows.length; i++) {
        lines.push(padRow(rows[i]));
      }
      return `\n\n${lines.join("\n")}\n\n`;
    };

    const walk = (node, ctx) => {
      if (!node) return "";
      if (node.nodeType === 3) {
        const raw = String(node.nodeValue || "");
        if (ctx.inPre) return raw;
        return raw.replace(/\r\n?/g, "\n");
      }
      if (node.nodeType !== 1) return "";

      // KaTeX / MathML extraction must run BEFORE aria-hidden skip, because visual KaTeX spans are aria-hidden.
      if (isMathContainer(node)) {
        const tex = extractKaTeXSource(node);
        if (tex) {
          return isBlockMathContainer(node) ? `\n\n$$\n${tex}\n$$\n\n` : `$${tex}$`;
        }
        return "";
      }

      if (shouldSkipNode(node)) return "";

      const tag = String(node.tagName || "").toLowerCase();

      // Gemini <code-block> wrapper: extract language from decoration header + verbatim code from <pre>/<code>.
      if (tag === "code-block" || hasClassToken(node, "code-block")) {
        const codeEl =
          (typeof node.querySelector === "function" &&
            (node.querySelector("pre code") || node.querySelector("code") || node.querySelector("pre"))) ||
          null;
        if (codeEl) {
          const lang = extractCodeBlockLang(node, codeEl);
          const codeTxt = String(codeEl.textContent || codeEl.innerText || "");
          return renderCodeFence(codeTxt, lang);
        }
      }

      if (tag === "pre") {
        const codeEl =
          (typeof node.querySelector === "function" && node.querySelector("code")) || node;
        const lang = extractCodeBlockLang(node, codeEl);
        const codeTxt = String(codeEl.textContent || codeEl.innerText || "");
        return renderCodeFence(codeTxt, lang);
      }

      if (tag === "code") {
        const raw = String(node.textContent || node.innerText || "");
        if (!raw) return "";
        if (raw.includes("\n")) {
          const lang = extractCodeBlockLang(null, node);
          return renderCodeFence(raw, lang);
        }
        const tick = raw.includes("`") ? "``" : "`";
        const pad = tick.length > 1 ? " " : "";
        return `${tick}${pad}${raw}${pad}${tick}`;
      }

      if (/^h[1-6]$/.test(tag)) {
        const level = Number(tag[1]);
        const body = walkChildren(node, ctx).replace(/\s+/g, " ").trim();
        return body ? `\n\n${"#".repeat(level)} ${body}\n\n` : "";
      }

      if (tag === "br") return "\n";
      if (tag === "hr") return "\n\n---\n\n";

      if (tag === "strong" || tag === "b") {
        const body = walkChildren(node, ctx).trim();
        return body ? `**${body}**` : "";
      }
      if (tag === "em" || tag === "i") {
        const body = walkChildren(node, ctx).trim();
        return body ? `*${body}*` : "";
      }
      if (tag === "del" || tag === "s") {
        const body = walkChildren(node, ctx).trim();
        return body ? `~~${body}~~` : "";
      }
      if (tag === "a") {
        const label = walkChildren(node, ctx).trim();
        const href = String(
          node.href || (typeof node.getAttribute === "function" && node.getAttribute("href")) || ""
        ).trim();
        if (href && /^(?:https?:|mailto:)/i.test(href) && label && label !== href) {
          return `[${label}](${href})`;
        }
        return label || href;
      }

      if (tag === "blockquote") {
        const body = walkChildren(node, ctx).trim();
        if (!body) return "";
        const quoted = body
          .split("\n")
          .map((l) => (l.trim() ? `> ${l}` : ">"))
          .join("\n");
        return `\n\n${quoted}\n\n`;
      }

      if (tag === "ul" || tag === "ol") {
        const ordered = tag === "ol";
        const depth = ctx.listDepth || 0;
        let idx = 1;
        const lines = [];
        for (const ch of getChildList(node)) {
          if (!ch || ch.nodeType !== 1) continue;
          if (String(ch.tagName || "").toLowerCase() !== "li") continue;
          const marker = ordered ? `${idx++}. ` : "- ";
          const indent = "  ".repeat(depth);
          const itemBody = walkChildren(ch, { ...ctx, listDepth: depth + 1 }).trim();
          if (!itemBody) continue;
          const itemLines = itemBody.split("\n");
          const first = `${indent}${marker}${itemLines[0]}`;
          const rest = itemLines
            .slice(1)
            .map((l) => (l ? `${indent}  ${l}` : ""))
            .join("\n");
          lines.push(rest ? `${first}\n${rest}` : first);
        }
        if (lines.length === 0) return "";
        return depth === 0 ? `\n\n${lines.join("\n")}\n\n` : `\n${lines.join("\n")}`;
      }

      if (tag === "table") {
        return renderTable(node, ctx);
      }

      if (tag === "p") {
        const raw = walkChildren(node, ctx);
        const body = raw.trim();
        if (!ctx.listDepth && !ctx.inTableCell && (shellParagraph || body.includes("@@SH"))) {
          const inside = shellParagraph;
          for (const line of raw.split("\n")) {
            if (line.trim() === "@@END") shellParagraph = false;
            else if (SHELL_BLOCK_HEADER.test(line.trim())) shellParagraph = true;
          }
          if (inside || shellParagraph) {
            return (inside ? "" : "\n\n") + raw + (shellParagraph ? "\n" : "\n\n");
          }
        }
        return body ? `\n\n${body}\n\n` : "";
      }

      if (tag === "div" || tag === "section" || tag === "article") {
        const body = walkChildren(node, ctx);
        if (!body.trim()) return "";
        return ctx.listDepth > 0 || ctx.inTableCell ? body : `\n${body}\n`;
      }

      return walkChildren(node, ctx);
    };

    const rawMd = walk(root, { listDepth: 0, inPre: false, inTableCell: false });
    // Collapse 3+ consecutive newlines outside fenced code blocks without touching code contents.
    const lines = rawMd.replace(/\r\n?/g, "\n").split("\n");
    const continuation = shell.open;
    const out = [];
    let inFence = false;
    let fenceChar = "";
    let fenceLen = 0;
    let blankRun = 0;
    for (const line of lines) {
      const trimmed = line.trim();
      if (!inFence && (shell.open || SHELL_BLOCK_HEADER.test(trimmed))) {
        shell.open = trimmed !== "@@END";
        blankRun = 0;
        out.push(line);
        continue;
      }
      const fm = trimmed.match(/^(`{3,}|~{3,})/);
      if (!inFence && fm) {
        inFence = true;
        fenceChar = fm[1][0];
        fenceLen = fm[1].length;
        blankRun = 0;
        out.push(line);
        continue;
      }
      if (inFence) {
        out.push(line);
        if (
          trimmed.length >= fenceLen &&
          trimmed.split("").every((c) => c === fenceChar)
        ) {
          inFence = false;
        }
        continue;
      }
      if (trimmed === "") {
        blankRun++;
        if (blankRun <= 1) out.push("");
      } else {
        blankRun = 0;
        out.push(line.replace(/[ \t]+$/, ""));
      }
    }
    const text = out.join("\n");
    return continuation ? text.replace(/^\n+/, "").trimEnd() : text.trim();
  }

  function responseContent(resp) {
    if (!resp) return { message: "", fallback: "" };
    const C = getContracts();
    const selector = C.getContractSelector("turn.messageContent");
    const blocks = [...resp.querySelectorAll(selector)];
    if (!blocks.length) blocks.push(...C.queryAllDeep(resp, selector));
    const shell = { open: false };
    const parts = [];
    for (const el of blocks) {
      if (el.closest(`${RESPONSE_CHROME}, ${OUTSIDE_CHAT}, button, [role="button"]`) || el.parentElement?.closest(selector)) continue;
      const separator = shell.open ? "\n" : "\n\n";
      const part = domToMarkdown(el, shell);
      if (part) parts.push(separator, part);
    }
    // An empty content block is a placeholder, not permission to read surrounding chrome.
    const message = C.stripActionToolbar(parts.join("")).trim();
    const fallback = blocks.length ? "" : C.cleanAllResponseText(domToMarkdown(resp));
    return { message, fallback };
  }

  function extractResponseMessageText(resp) {
    return responseContent(resp).message;
  }

  function collectTurnStats(doc) {
    const d = getDoc(doc);

    const uqs = queryUserQueries(d);
    let userChars = 0;
    let lastUserTail = "";
    let lastUserLen = 0;
    for (let i = 0; i < uqs.length; i++) {
      const norm = normalizeWS(uqs[i].innerText || "");
      const len = runeLen(norm);
      userChars += len;
      if (i === uqs.length - 1) {
        lastUserLen = len;
        lastUserTail = tailRunes(norm, 120);
      }
    }

    const resps = queryModelResponses(d);
    let modelChars = 0;
    let lastModelTail = "";
    let lastModelLen = 0;
    for (let i = 0; i < resps.length; i++) {
      const resp = resps[i];
      const { message, fallback } = responseContent(resp);
      const rawTxt = message || fallback;
      const norm = normalizeWS(rawTxt);
      const len = runeLen(norm);
      modelChars += len;
      if (i === resps.length - 1) {
        lastModelLen = len;
        lastModelTail = tailRunes(norm, 120);
      }
    }

    return {
      uqs,
      resps,
      userCount: uqs.length,
      modelCount: resps.length,
      respCount: resps.length,
      userChars,
      modelChars,
      totalChars: userChars + modelChars,
      lastUserTail,
      lastUserLen,
      lastModelTail,
      lastModelLen,
    };
  }

  function uploadRoot(d) {
    const C = getContracts();
    const box = findTextbox(d);
    const root = C.composerRoot(box);
    if (box?.matches('[data-lexical-editor]')) {
      for (let el = box.parentElement; el && !el.matches('main, body, html, [role="main"]'); el = el.parentElement) {
        if (el.querySelector('user-query, model-response') || el.querySelectorAll('[role="textbox"], [data-lexical-editor]').length > 1) break;
        if (el.querySelector('input[type="file"]') && el.querySelector(C.getContractSelector('upload.entry', false))) return el;
      }
    }
    if (root) return root;
    if (box) {
      for (let parent = box.parentElement; parent && !parent.matches('main, body, html, [role="main"]'); parent = parent.parentElement) {
        if (parent.querySelector(`${C.getContractSelector("upload.entry")}, ${C.getContractSelector("upload.preview")}, button`)) return parent;
      }
      return box;
    }
    const areas = [...d.querySelectorAll("input-area-v2")].filter((area) => !C.isInsideMessage(area) && C.isVisibleEl(area));
    return areas.length === 1 ? areas[0] : null;
  }

  function uploadSnapshot(d, target = "") {
    const C = getContracts();
    const root = uploadRoot(d);
    const selector = C.getContractSelector("upload.preview");
    const visible = (el) => !C.isInsideMessage(el) && !el.closest(`${OUTSIDE_CHAT}, [role="textbox"], [contenteditable="true"]`) && C.isVisibleEl(el);
    const previews = C.queryAllDeep(root, selector).filter((node) => {
      if (!visible(node)) return false;
      // Some layouts wrap several individual cards inside one preview container.
      if (node.matches(".file-preview-container") && node.querySelector("uploader-file-preview, .file-preview-chip")) return false;
      const parent = node.parentElement?.closest(selector);
      return !parent || (parent.matches(".file-preview-container") && node.matches("uploader-file-preview, .file-preview-chip"));
    });
    // Lexical keeps the same preview list when appending another file. Track each row independently.
    const listRows = (el) => [...el.children].filter(child => child.matches('li, [role="listitem"]'));
    const images = C.queryAllDeep(root, 'img[src^="blob:"], img[src^="data:"]').filter(visible);
    const cards = previews.flatMap(node => {
      if (!node.matches('ul, ol, [role="list"]')) return [node];
      return listRows(node).filter(visible);
    });
    cards.push(...images.filter((img) => !img.closest(selector)));
    const names = new Set(uploads.keys());
    if (target) names.add(target);
    if (names.size) {
      const candidates = C.queryAllDeep(root, '[data-file-name], [title], [aria-label], .file-name, .file-name-lr, [data-test-id*="file-name"], [class*="file-name"], [class*="attachment-name"]');
      for (const el of candidates) {
        if (!visible(el) || el.closest(selector) || el.querySelector('[role="textbox"], textarea, input[type="file"]')) continue;
        const card = el.closest('li, [role="listitem"]') || el.closest('file-chip, file-preview, attachment-chip, [data-test-id*="file-chip"], [class*="attachment-chip"], [class*="file-chip"], [class*="file-card"], [class*="preview-item"]') || el;
        if (card.matches('ul, ol, [role="list"]')) continue;
        if (!root.contains(card) || card === root || !visible(card) || cards.some((node) => node === card || node.contains(card) || card.contains(node))) continue;
        if ([...names].some((name) => matchesPreview(card, name))) cards.push(card);
      }
    }
    return { root, cards, previewCount: cards.filter((node) => !images.includes(node)).length, imgCount: images.length };
  }

  function previewLabels(node) {
    const parts = [];
    for (const child of [node, ...node.querySelectorAll('[aria-label], [title], [alt], [data-file-name], .file-name, .file-name-lr')]) {
      for (const key of ["title", "aria-label", "alt", "data-file-name"]) parts.push(child.getAttribute(key) || "");
      parts.push(...(child.innerText || "").split(/\r?\n/));
    }
    return parts.map((s) => s.trim()).filter(Boolean);
  }

  function previewName(label) {
    return label.replace(/^(?:(?:remove|close|delete|preview)(?: (?:file|attachment))?[ :]+|(?:\u79fb\u9664|\u5220\u9664|\u5173\u95ed|\u9884\u89c8)(?:\u6587\u4ef6|\u9644\u4ef6)?[\uff1a:\s]*)/i, '').replace(/^[\u201c"「](.*)[\u201d"」]$/, '$1');
  }

  const FILE_TYPE_ALIASES = Object.freeze({
    md: ["md", "markdown", "text", "plain", "\u6587\u672c"],
    markdown: ["markdown", "md", "text", "plain", "\u6587\u672c"],
    txt: ["txt", "text", "plain", "\u6587\u672c"],
    yml: ["yml", "yaml"],
    yaml: ["yaml", "yml"],
    jpg: ["jpg", "jpeg", "image", "\u56fe\u7247"],
    jpeg: ["jpeg", "jpg", "image", "\u56fe\u7247"],
    png: ["png", "image", "\u56fe\u7247"],
    webp: ["webp", "image", "\u56fe\u7247"],
    py: ["py", "python"],
    js: ["js", "javascript"],
    mjs: ["mjs", "js", "javascript"],
    ts: ["ts", "typescript"],
    tsx: ["tsx", "typescript"],
    jsx: ["jsx", "javascript"],
    sh: ["sh", "bash", "shell"],
    json: ["json"],
    csv: ["csv"],
    pdf: ["pdf"],
    doc: ["doc", "docx", "word"],
    docx: ["docx", "doc", "word"],
    xls: ["xls", "xlsx", "excel"],
    xlsx: ["xlsx", "xls", "excel"],
    ppt: ["ppt", "pptx"],
    pptx: ["pptx", "ppt"],
    mp3: ["mp3", "audio", "\u97f3\u9891"],
    wav: ["wav", "audio", "\u97f3\u9891"],
    flac: ["flac", "audio", "\u97f3\u9891"],
    ogg: ["ogg", "audio", "\u97f3\u9891"],
    m4a: ["m4a", "audio", "\u97f3\u9891"],
    mid: ["mid", "midi"],
    midi: ["midi", "mid"],
  });

  const KNOWN_EXT_TOKENS = new Set(Object.values(FILE_TYPE_ALIASES).flat());

  function extMatches(rawBadge, expectedExt) {
    const b = String(rawBadge || "").trim().toLowerCase().replace(/^\./, "");
    const e = String(expectedExt || "").trim().toLowerCase().replace(/^\./, "");
    if (!b || !e) return false;
    if (b === e) return true;
    const aliases = FILE_TYPE_ALIASES[e];
    return Boolean(aliases && aliases.includes(b));
  }

  function matchesTruncatedName(raw, name, expectedStem) {
    const s = String(raw || "").trim();
    if (!s || !name) return false;
    const candidates = [s];
    const stripped = previewName(s);
    if (stripped && stripped !== s) candidates.push(stripped);
    for (const c of candidates) {
      const mid = c.match(/^(.+?)(?:\.{3}|\u2026)(.+)$/);
      if (mid) {
        const prefix = mid[1].trim();
        const suffix = mid[2].trim();
        if (prefix.length >= 4 && suffix.length >= 2 && prefix.length + suffix.length >= 8) {
          if ((expectedStem && expectedStem.startsWith(prefix) && expectedStem.endsWith(suffix)) ||
              (name.startsWith(prefix) && name.endsWith(suffix))) {
            return true;
          }
        }
        continue;
      }
      const end = c.match(/^(.+?)(?:\.{3}|\u2026)$/);
      if (end) {
        const prefix = end[1].trim();
        if (prefix.length >= 6 && ((expectedStem && expectedStem.startsWith(prefix)) || name.startsWith(prefix))) {
          return true;
        }
        continue;
      }
      if (expectedStem && c.length >= 12 && expectedStem.length > c.length && expectedStem.startsWith(c)) {
        return true;
      }
    }
    return false;
  }

  function matchesPreview(node, name) {
    if (!name) return false;
    const dot = name.lastIndexOf('.');
    const expectedStem = dot > 0 ? name.slice(0, dot) : "";
    const expectedExt = dot > 0 ? name.slice(dot + 1).toLowerCase() : "";
    const stem = node.querySelector('.file-name, .file-name-lr, [data-test-id="file-name"]')?.innerText?.trim();
    const ext = node.querySelector('.file-type, .file-type-lr, [data-test-id="file-type"]')?.innerText?.trim();
    if (stem && ext && (
      `${stem}.${ext.toLowerCase()}` === name ||
      (expectedStem && stem === expectedStem && extMatches(ext, expectedExt))
    )) return true;
    const labels = previewLabels(node);
    const isSingleCard =
      node.matches('uploader-file-preview, .file-preview-chip, file-chip, attachment-chip') &&
      !node.querySelector('uploader-file-preview, .file-preview-chip, file-chip, attachment-chip');
    const hasMatchingExt =
      Boolean(ext && extMatches(ext, expectedExt)) ||
      labels.some(label => extMatches(label, expectedExt));
    const hasConflictingExt =
      Boolean(ext && !extMatches(ext, expectedExt)) ||
      labels.some((label) => {
        const low = label.toLowerCase();
        if (expectedStem && low.startsWith(expectedStem.toLowerCase() + ".")) {
          return !extMatches(low.slice(expectedStem.length + 1), expectedExt);
        }
        return KNOWN_EXT_TOKENS.has(low) && !extMatches(low, expectedExt);
      });
    if (dot > 0 && isSingleCard && labels.includes(expectedStem)) {
      if (hasMatchingExt) return true;
      // Some Gemini file cards (e.g. .md) omit the raw extension token and show only stem + action label.
      // Accept an exact stem match only when no conflicting extension token is present and the stem is unique.
      const sharedStemInUploads = [...uploads.keys()].some((k) => {
        if (k === name) return false;
        const kd = k.lastIndexOf('.');
        return kd > 0 && k.slice(0, kd) === expectedStem;
      });
      if (!hasConflictingExt && !sharedStemInUploads) return true;
    }
    if (dot > 0 && isSingleCard && !hasConflictingExt && (hasMatchingExt || !ext)) {
      const candidateLabels = stem ? [stem, ...labels] : labels;
      const matchedLabel = candidateLabels.find((label) => matchesTruncatedName(label, name, expectedStem));
      if (matchedLabel) {
        const ambiguousInUploads = [...uploads.keys()].some((k) => {
          if (k === name) return false;
          const kd = k.lastIndexOf('.');
          const kStem = kd > 0 ? k.slice(0, kd) : "";
          const kExt = kd > 0 ? k.slice(kd + 1).toLowerCase() : "";
          const kExtOk = !hasMatchingExt || extMatches(expectedExt, kExt) || (ext && extMatches(ext, kExt));
          return kExtOk && matchesTruncatedName(matchedLabel, k, kStem);
        });
        if (!ambiguousInUploads) return true;
      }
    }
    const title = node.querySelector('.title, .file-name, .file-name-lr, [data-test-id="file-name"]');
    if (title && [title.getAttribute('title'), title.textContent?.trim()].includes(name)) return true;
    return labels.some(label => label === name || previewName(label) === name);
  }

  function extractChromeQuotaInfo(doc) {
    const C = getContracts();
    const d = getDoc(doc);
    const alertEls = [
      ...d.querySelectorAll(
        '[role="alert"], [role="dialog"], [role="status"], .mat-mdc-snack-bar-label, simple-snack-bar, .quota-banner'
      ),
    ].filter((el) => !C.isInsideMessage(el, true) && C.isVisibleEl(el) &&
      !el.closest(`${OUTSIDE_CHAT}, [role="textbox"], [contenteditable="true"]`) && !el.querySelector('[role="textbox"], [contenteditable="true"]'));
    const chromeText = alertEls
      .map((el) => (el.innerText || "").trim())
      .filter(Boolean)
      .join("\n");
    const quotaExhausted = QUOTA_RE.test(chromeText);
    const quotaBanner = quotaExhausted ? "QUOTA_EXHAUSTED" : "";
    return { quotaExhausted, quotaBanner };
  }

  function getBoxText(box) {
    if (!box) return "";
    const tag = String(box.tagName || "").toUpperCase();
    if ((tag === "TEXTAREA" || tag === "INPUT") && typeof box.value === "string") {
      return box.value;
    }
    // Quill and Lexical use one paragraph per line and a single BR for an empty paragraph.
    // Lexical wraps line text in inline <span data-lexical-text="true"> elements, so
    // reading n.innerText collapses leading/trailing/consecutive spaces under CSS rules.
    const BLOCK_ROW_CHILD = /^(P|DIV|LI|BLOCKQUOTE|PRE|H[1-6]|UL|OL|TABLE|TR)$/;
    const readInlineRow = (node) => {
      let out = "";
      const kids = [...node.childNodes];
      for (let i = 0; i < kids.length; i++) {
        const c = kids[i];
        if (c.nodeType === 3) {
          out += c.nodeValue || "";
        } else if (c.nodeType === 1) {
          const ct = String(c.tagName || "").toUpperCase();
          if (ct === "BR") {
            const isTrailingPlaceholder = i === kids.length - 1 && out.length > 0 && !out.endsWith("\n");
            if (!isTrailingPlaceholder) out += "\n";
          } else if (BLOCK_ROW_CHILD.test(ct)) {
            return null;
          } else {
            const sub = readInlineRow(c);
            if (sub === null) return null;
            out += sub;
          }
        }
      }
      return out;
    };
    const rows = [...box.childNodes];
    if (rows.length === 1 && rows[0].tagName === "BR") return "";
    if (rows.length && rows.every((n) => n.tagName === "P" || n.tagName === "DIV")) {
      return rows.map((n) => {
        if (n.childNodes.length === 1 && n.childNodes[0].tagName === "BR") return "";
        if (n.children.length === 0) return n.textContent;
        const inline = readInlineRow(n);
        return inline !== null ? inline : n.innerText;
      }).join("\n");
    }
    if (rows.length && rows.every((n) => n.nodeType === 3)) return box.textContent;
    return box.innerText || "";
  }

  function getBoxLabel(box) {
    if (!box || typeof box.getAttribute !== "function") return "";
    const parent = box.parentElement?.closest('[role="textbox"]');
    return (
      (box.getAttribute("aria-label") || parent?.getAttribute("aria-label") || "") +
      " | " +
      (box.getAttribute("data-placeholder") || box.getAttribute("placeholder") || box.getAttribute("aria-placeholder") || "")
    );
  }

  function bytesToBase64(uint8) {
    let bin = "";
    for (let i = 0; i < uint8.length; i += 0x8000) {
      bin += String.fromCharCode(...uint8.subarray(i, i + 0x8000));
    }
    return btoa(bin);
  }

  // --- Shared Artifact Helpers (used by BOTH listArtifacts & fetchArtifact) ---

  function isClickableEl(el) {
    if (!el || el.disabled || (el.getAttribute && el.getAttribute("aria-disabled") === "true")) {
      return false;
    }
    if (el.hidden || (el.getAttribute && el.getAttribute("aria-hidden") === "true")) {
      return false;
    }
    try {
      const win = getWin();
      if (win && typeof win.getComputedStyle === "function") {
        const st = win.getComputedStyle(el);
        if (st && (st.display === "none" || st.visibility === "hidden")) return false;
      }
    } catch (_) {}
    return true;
  }

  function isVisibleMenuEl(el) {
    if (!isClickableEl(el)) return false;
    try {
      const win = getWin();
      const d = getDoc();
      if (win && typeof win.getComputedStyle === "function") {
        const st = win.getComputedStyle(el);
        if (st && parseFloat(st.opacity || "1") === 0) return false;
      }
      if (typeof el.getBoundingClientRect === "function") {
        const r = el.getBoundingClientRect();
        if (r && r.width === 0 && r.height === 0 && !el.offsetParent) {
          const bodyRect =
            d && d.body && d.body.getBoundingClientRect ? d.body.getBoundingClientRect() : null;
          if (bodyRect && bodyRect.width > 0 && bodyRect.height > 0) return false;
        }
      }
    } catch (_) {}
    return true;
  }

  function getIconNames(el) {
    const C = getContracts();
    return C.queryAllDeep(el, "mat-icon, .google-symbols, .material-icons, [fonticon]")
      .map((i) =>
        String(
          i.getAttribute("fonticon") ||
            i.getAttribute("data-mat-icon-name") ||
            i.innerText ||
            i.textContent ||
            ""
        )
          .trim()
          .toLowerCase()
      )
      .filter(Boolean);
  }

  function getTooltipText(el, doc) {
    const d = getDoc(doc);
    const descId = el && el.getAttribute ? el.getAttribute("aria-describedby") : "";
    if (!descId || !d || typeof d.getElementById !== "function") return "";
    return descId
      .split(/\s+/)
      .map((id) => {
        const tip = id ? d.getElementById(id) : null;
        return tip ? String(tip.textContent || "").trim() : "";
      })
      .filter(Boolean)
      .join(" ");
  }

  function baseNameOf(p) {
    const s = String(p || "").trim();
    if (!s) return "";
    const parts = s.split(/[\\/]/);
    return (parts[parts.length - 1] || "").trim();
  }

  function extractExt(name) {
    const b = baseNameOf(name).split("?")[0];
    const m = b.match(/(\.[a-z0-9]{1,8})$/i);
    return m ? m[1].toLowerCase() : "";
  }

  function stripExt(name) {
    const b = baseNameOf(name);
    const ext = extractExt(b);
    return ext ? b.slice(0, -ext.length) : b;
  }

  function extractGeneratedFileName(card, doc) {
    const C = getContracts();
    const titled = C.queryAllDeep(card, ".file-name-lr[title], .title[title], [title]")
      .map((e) => String(e.getAttribute("title") || "").trim())
      .filter(Boolean);
    const titledWithExt = titled.find((t) => /\.[a-z0-9]{1,8}$/i.test(t));
    if (titledWithExt) return titledWithExt;

    for (const el of [card, ...C.queryAllDeep(card, "[aria-describedby]")]) {
      const tip = getTooltipText(el, doc);
      if (tip && /\.[a-z0-9]{1,8}$/i.test(tip)) return tip;
    }

    const nameEl = C.queryAllDeep(card, ".file-name-lr, .title, [data-test-id*='file-name']")[0];
    const typeEl = C.queryAllDeep(card, ".file-type-lr, .file-type, [data-test-id*='file-type']")[0];
    const rawName = nameEl ? String(nameEl.innerText || nameEl.textContent || "").trim() : "";
    const rawType = typeEl ? String(typeEl.innerText || typeEl.textContent || "").trim().toLowerCase() : "";
    if (rawName) {
      if (/\.[a-z0-9]{1,8}$/i.test(rawName)) return rawName;
      if (rawType && /^[a-z0-9]{1,8}$/i.test(rawType)) return `${rawName}.${rawType}`;
      return rawName;
    }

    for (const btn of C.queryAllDeep(card, "button, [role='button']")) {
      const aria = String(btn.getAttribute("aria-label") || "").trim();
      const m = aria.match(/(?:\u6253\u5f00|\u4e0b\u8f7d|Open|Download)[\uff1a:\s\u201c"']*([^\u201d"'\n]+?)[\u201d"']*$/i);
      if (m && m[1]) {
        const cleaned = m[1].trim();
        if (cleaned) {
          if (/\.[a-z0-9]{1,8}$/i.test(cleaned)) return cleaned;
          if (rawType && /^[a-z0-9]{1,8}$/i.test(rawType)) return `${cleaned}.${rawType}`;
          return cleaned;
        }
      }
    }
    return titled[0] || "";
  }

  function isDriveOrCloudExport(text) {
    const s = String(text || "");
    if (/\u4e0b\u8f7d\s*(pdf|pptx|docx|xlsx|csv|md|txt|\u4ee3\u7801|\u6587\u4ef6|\.[a-z0-9]+)/i.test(s)) return false;
    if (/download\s*(pdf|pptx|docx|xlsx|csv|md|txt|code|file|\.[a-z0-9]+)/i.test(s)) return false;
    return /\u4e91\u7aef\u786c\u76d8|google\s*(drive|docs|slides|sheets)|\u5bfc\u51fa\u5230\s*google|export\s+to\s+(drive|docs|slides|sheets)|add\s+to\s+drive|\u6dfb\u52a0\u5230\u4e91\u7aef\u786c\u76d8|export_slides|export_md_drive|export_latex_drive/i.test(
      s
    );
  }

  function isDownloadButton(btn, requireClickable) {
    if (requireClickable && !isClickableEl(btn)) return false;
    const aria = String(btn.getAttribute("aria-label") || "").trim();
    const txt = String(btn.innerText || btn.textContent || "").trim();
    const tid = String(btn.getAttribute("data-test-id") || "").trim();
    const cls = String(btn.className || "");
    const val = String(btn.getAttribute("value") || "").trim();
    const icons = getIconNames(btn);
    if (isDriveOrCloudExport(`${aria} ${txt} ${val}`)) return false;
    if (icons.some((ic) => ic === "drive" || ic === "add_to_drive" || ic === "slides")) return false;
    return (
      icons.some((ic) => ic === "download" || ic === "file_download" || ic === "save_alt") ||
      /^download/i.test(val) ||
      /download-button|download-icon-button|download-generated-image/i.test(`${tid} ${cls}`) ||
      /\u4e0b\u8f7d|download/i.test(`${aria} ${txt}`)
    );
  }

  function isExportButton(btn, requireClickable) {
    if (requireClickable && !isClickableEl(btn)) return false;
    const aria = String(btn.getAttribute("aria-label") || "").trim();
    const txt = String(btn.innerText || btn.textContent || "").trim();
    const icons = getIconNames(btn);
    return (
      icons.includes("file_export") ||
      /^(\u5bfc\u51fa|Export)$/i.test(txt) ||
      /^(\u5bfc\u51fa|Export)$/i.test(aria) ||
      (/\u5bfc\u51fa|export/i.test(`${aria} ${txt}`) && icons.includes("keyboard_arrow_down"))
    );
  }

  function isOpenButton(btn, requireClickable) {
    if (requireClickable && !isClickableEl(btn)) return false;
    const aria = String(btn.getAttribute("aria-label") || "").trim();
    const txt = String(btn.innerText || btn.textContent || "").trim();
    const cls = String(btn.className || "");
    return /\bopen-button\b/.test(cls) || /^(\u6253\u5f00|Open)$/i.test(txt) || /^(\u6253\u5f00|Open)[\u201c"\s]/i.test(aria);
  }

  function collectArtifactScopes(doc) {
    const C = getContracts();
    const d = getDoc(doc);
    const resps = queryModelResponses(d);
    const scopes = [];
    for (let i = resps.length - 1; i >= 0; i--) {
      scopes.push({ root: resps[i], respIdx: i, isExtraPanel: false });
    }
    const sidePanelSel = C.getContractSelector("artifact.sidePanel", true);
    const extraPanels = C.queryAllDeep(d, sidePanelSel).filter(
      (el) => !resps.some((r) => typeof r.contains === "function" && r.contains(el))
    );
    for (const panel of extraPanels) {
      scopes.push({ root: panel, respIdx: resps.length, isExtraPanel: true });
    }
    return { resps, scopes };
  }

  function isCandidateArtifactImage(im) {
    if (!im) return false;
    const src = String(im.src || (im.getAttribute && im.getAttribute("src")) || "");
    if (!src || /drive-thirdparty\.googleusercontent\.com|\.svg(\?|$)/i.test(src)) return false;
    return (
      src.startsWith("blob:") ||
      src.startsWith("data:") ||
      (im.naturalWidth || 0) >= 64 ||
      /image/i.test(im.className || "")
    );
  }

  /**
   * Unified 4-category (+ optional action button) artifact scanner shared by
   * listArtifacts() and fetchArtifact(). Uses dom_contracts.js primary -> fallback chains.
   */
  function scanArtifacts(doc, opts) {
    const C = getContracts();
    const d = getDoc(doc);
    const requireClickable = Boolean(opts && opts.requireClickable);
    const includeActionButtons = Boolean(opts && opts.includeActionButtons);

    const { resps, scopes } = collectArtifactScopes(d);
    const candidates = [];
    const links = [];
    const seenElements = new Set();
    const diag = {
      respCount: resps.length,
      generatedFiles: [],
      generatedImages: [],
      links: [],
      canvasChips: [],
      candidateButtons: [],
      codeBlockCount: 0,
      attempts: [],
    };

    const excludedActionAncestors = [
      C.getContractSelector("artifact.generatedFile", true),
      C.getContractSelector("artifact.generatedImage", true),
      C.getContractSelector("artifact.canvasChip", true),
    ]
      .filter(Boolean)
      .join(", ");

    for (const scope of scopes) {
      // 1. <generated-file> / <generated-file-senna-preview> (or fallback contract matches)
      const fileCards = C.queryAllContract("artifact.generatedFile", scope.root, {
        deep: true,
        collectAllFallback: true,
        includeSelf: scope.isExtraPanel,
      });
      for (const card of fileCards) {
        if (seenElements.has(card)) continue;
        if (card.tagName && card.tagName.toLowerCase() === "generated-file-senna-preview") {
          const parentGF = card.closest && card.closest("generated-file");
          if (parentGF && seenElements.has(parentGF)) continue;
        }
        seenElements.add(card);
        const btns = C.queryAllDeep(card, "button, [role='button']");
        const downloadBtn = btns.find((b) => isDownloadButton(b, requireClickable)) || null;
        const exportBtn = btns.find((b) => isExportButton(b, requireClickable)) || null;
        const openBtn =
          btns.find((b) => isOpenButton(b, requireClickable)) ||
          (!downloadBtn && !exportBtn ? C.queryAllDeep(card, ".chip-lr.clickable, .chip-lr")[0] || null : null);
        const innerLink =
          C.queryAllDeep(card, "a[href]").find((a) => {
            const h = String(a.href || a.getAttribute("href") || "");
            return h && !/^(javascript:|#)/i.test(h);
          }) || null;
        const filename = extractGeneratedFileName(card, d);
        const hasPreview =
          (card.tagName && card.tagName.toLowerCase() === "generated-file-senna-preview") ||
          C.queryAllDeep(card, "generated-file-senna-preview, .senna-preview-container").length > 0;
        const cardInfo = {
          kind: "generated_file",
          respIdx: scope.respIdx,
          tag: card.tagName ? card.tagName.toLowerCase() : "",
          el: card,
          filename,
          ext: extractExt(filename),
          hasPreview,
          downloadBtn,
          exportBtn,
          openBtn,
          directUrl: innerLink ? String(innerLink.href || innerLink.getAttribute("href") || "") : "",
        };
        candidates.push(cardInfo);
        diag.generatedFiles.push({
          respIdx: scope.respIdx,
          filename,
          hasPreview,
          hasDownloadBtn: Boolean(downloadBtn),
          hasExportBtn: Boolean(exportBtn),
          hasOpenBtn: Boolean(openBtn),
        });
      }

      // 2. Downloadable <a href> links
      for (const a of C.queryAllDeep(scope.root, "a[href]")) {
        if (seenElements.has(a)) continue;
        const href = String(a.href || a.getAttribute("href") || "").trim();
        const dl = String(a.getAttribute("download") || "").trim();
        const text = String(a.innerText || a.getAttribute("aria-label") || "").trim();
        const hasFileExtUrl =
          /\.[a-z0-9]{1,6}(\?|$)/i.test(href) && !/\.(html?|php|aspx?)(\?|$)/i.test(href);
        const downloadable =
          a.hasAttribute("download") ||
          /^(blob:|data:)/i.test(href) ||
          /googleusercontent|usercontent\.google\.com|drive\.google\.com\/(uc|file)|download/i.test(href) ||
          hasFileExtUrl;
        if (!downloadable || /^(javascript:|#)/i.test(href)) continue;
        seenElements.add(a);
        const fname = dl || (/\.[a-z0-9]{1,8}$/i.test(text) ? text : baseNameOf(href.split("?")[0]));
        links.push({ href, download: dl, text: text.slice(0, 120), respIdx: scope.respIdx });
        candidates.push({
          kind: "anchor_link",
          respIdx: scope.respIdx,
          tag: "a",
          el: a,
          filename: fname || text,
          listFilename: dl || text.slice(0, 120),
          ext: extractExt(fname || text || href.split("?")[0]),
          directUrl: href,
          matchText: `${dl} ${text} ${href}`,
        });
        diag.links.push({ respIdx: scope.respIdx, download: dl, text: text.slice(0, 60) });
      }

      // 3. <generated-image> / <single-image> (or fallback download-generated-image-button / img.image)
      const imgCards = C.queryAllContract("artifact.generatedImage", scope.root, {
        deep: true,
        collectAllFallback: true,
      });
      for (const imgCard of imgCards) {
        if (seenElements.has(imgCard)) continue;
        const lowTag = imgCard.tagName ? imgCard.tagName.toLowerCase() : "";
        if (lowTag === "single-image") {
          const parentGI = imgCard.closest && imgCard.closest("generated-image");
          if (parentGI && seenElements.has(parentGI)) continue;
        }
        seenElements.add(imgCard);
        const img =
          lowTag === "img" && isCandidateArtifactImage(imgCard)
            ? imgCard
            : C.queryAllDeep(
                imgCard,
                "img.image, img[src^='blob:'], img[src*='googleusercontent'], img"
              ).find(isCandidateArtifactImage) || null;
        const imgButtons =
          lowTag === "button"
            ? [imgCard]
            : C.queryAllDeep(imgCard, "download-generated-image-button button, button");
        const downloadBtn = imgButtons.find((b) => isDownloadButton(b, requireClickable)) || null;
        if (!img && !downloadBtn) continue;
        const alt = img ? String(img.alt || "").replace(/^[\uff0c,\s]+/, "").trim().slice(0, 60) : "";
        const filename = alt ? `${alt}.png` : `gemini-image-${scope.respIdx + 1}.png`;
        candidates.push({
          kind: "generated_image",
          respIdx: scope.respIdx,
          tag: lowTag || "generated-image",
          el: imgCard,
          filename,
          ext: ".png",
          directUrl: img && img.src ? String(img.src) : "",
          downloadBtn,
        });
        diag.generatedImages.push({
          respIdx: scope.respIdx,
          filename,
          hasImg: Boolean(img && img.src),
          hasDownloadBtn: Boolean(downloadBtn),
        });
      }

      // 4. Canvas / Immersive entry chips
      const chips = C.queryAllContract("artifact.canvasChip", scope.root, {
        deep: true,
        collectAllFallback: true,
      });
      for (const chip of chips) {
        if (seenElements.has(chip)) continue;
        seenElements.add(chip);
        const title = String(
          chip.getAttribute("title") || chip.getAttribute("aria-label") || chip.innerText || ""
        )
          .trim()
          .split("\n")[0]
          .slice(0, 120);
        const openBtn = C.queryAllDeep(chip, "button, [role='button']").find(isClickableEl) || chip;
        candidates.push({
          kind: "canvas_chip",
          respIdx: scope.respIdx,
          tag: chip.tagName ? chip.tagName.toLowerCase() : "immersive-entry-chip",
          el: chip,
          filename: title,
          ext: extractExt(title),
          openBtn,
        });
        diag.canvasChips.push({ respIdx: scope.respIdx, title });
      }

      // 5. Standalone export/download buttons (fetchArtifact only)
      if (includeActionButtons) {
        for (const btn of C.queryAllDeep(scope.root, "button, [role='button']")) {
          if (seenElements.has(btn)) continue;
          if (btn.closest && excludedActionAncestors && btn.closest(excludedActionAncestors)) {
            continue;
          }
          const isDl = isDownloadButton(btn, requireClickable);
          const isExp = isExportButton(btn, requireClickable);
          if (!isDl && !isExp) continue;
          seenElements.add(btn);
          const label = String(btn.getAttribute("aria-label") || btn.innerText || btn.textContent || "")
            .trim()
            .slice(0, 80);
          candidates.push({
            kind: "action_button",
            respIdx: scope.respIdx,
            tag: btn.tagName ? btn.tagName.toLowerCase() : "button",
            el: btn,
            filename: label,
            ext: extractExt(label),
            downloadBtn: isDl ? btn : null,
            exportBtn: isExp ? btn : null,
          });
          if (diag.candidateButtons.length < 10) {
            diag.candidateButtons.push({ respIdx: scope.respIdx, label, isDl, isExp });
          }
        }
      }
    }

    return { resps, candidates, links, diag };
  }

  // --- Public MAIN-world Adapter Operations ---

  function contractProbe(opts) {
    const C = getContracts();
    return C.evaluateContractProbe(getDoc(), opts);
  }

  function composerTransitions(box) {
    const root = box && getContracts().composerRoot(box);
    if (!root?.getAnimations) return [];
    return root.getAnimations({subtree:true}).filter(a => {
      const target = a.effect?.target;
      if (!target || !root.contains(target) || a.playState !== 'running' || a.playbackRate <= 0 ||
          !Number.isFinite(a.currentTime) || target.closest(`${DIALOG}, ${getContracts().getContractSelector('upload.preview')}`)) return false;
      const end = a.effect.getComputedTiming?.().endTime;
      return end > 0 && end <= 2000;
    });
  }

  function settleTransitions(box, previous) {
    let count = 0;
    for (const animation of composerTransitions(box)) {
      if (previous.get(animation) !== animation.currentTime) continue;
      animation.finish();
      count++;
    }
    return count;
  }

  function renderTiming(d) {
    const perf = getWin().performance;
    if (!perf?.getEntriesByType) return null;
    const nav = perf.getEntriesByType('navigation')[0];
    const resources = perf.getEntriesByType('resource');
    const scripts = resources.filter(e => e.initiatorType === 'script');
    const ms = v => Number.isFinite(v) ? Math.round(v) : null;
    return {
      nowMs:ms(perf.now()), timelineMs:ms(d.timeline?.currentTime),
      responseMs:ms(nav?.responseStart), domMs:ms(nav?.domContentLoadedEventEnd), loadMs:ms(nav?.loadEventEnd),
      contentMs:ms(perf.getEntriesByType('paint').find(e=>e.name==='first-contentful-paint')?.startTime),
      scripts:scripts.length, failed:resources.filter(e=>e.responseStatus >= 400).length,
      slowScripts:scripts.filter(e=>e.duration>2000).slice(0,8).map(e=>({
        start:ms(e.startTime), end:ms(e.responseEnd), duration:ms(e.duration), status:e.responseStatus || 0,
        app:/^https:\/\/gemini\.google\.com\//i.test(e.name), static:/^https:\/\/www\.gstatic\.com\//i.test(e.name),
        transferred:e.transferSize>0,decoded:e.decodedBodySize>0,
      })),
      longestScriptMs:ms(scripts.reduce((m,e)=>Math.max(m,e.duration),0)),
      resources:resources.length, lastResourceMs:ms(resources.reduce((m,e)=>Math.max(m,e.responseEnd || 0),0)),
    };
  }

  let renderProbe = null, renderMount = 0;
  function nativeRenderSample(editor, send) {
    const w = getWin();
    const box = editor?.matches('.ql-editor') && editor.isContentEditable ? editor : null;
    if (renderProbe && renderProbe.box !== box) {
      for (const stop of renderProbe.cancel) stop();
      renderProbe = null;
    }
    if (!box || !w.performance?.now) return null;
    const now = () => Math.round(w.performance.now());
    if (!renderProbe) {
      const sample = {mount:++renderMount, startMs:now()};
      const cancel = [];
      renderProbe = {box, send, sample, cancel};
      for (const [key,request,abort] of [['frameMs','requestAnimationFrame','cancelAnimationFrame'],['idleMs','requestIdleCallback','cancelIdleCallback']]) {
        if (!w[request]) continue;
        try {
          sample[key] = null;
          const id = w[request](() => { sample[key] = now(); });
          cancel.push(() => { if (sample[key] === null) w[abort]?.(id); });
        } catch (_) { delete sample[key]; }
      }
      for (const [key,Observer] of [['resizeMs',w.ResizeObserver],['intersectionMs',w.IntersectionObserver]]) {
        if (!Observer) continue;
        try {
          sample[key] = null;
          const observer = new Observer(entries => {
            const entry = entries.find(e => e.target === box);
            if (!entry || sample[key] !== null) return;
            sample[key] = now();
            if (key === 'intersectionMs') sample.intersecting = entry.isIntersecting;
            observer.disconnect();
          });
          observer.observe(box);
          cancel.push(() => observer.disconnect());
        } catch (_) { delete sample[key]; }
      }
    }
    return {...renderProbe.sample, sameButton:send === renderProbe.send};
  }

  function inspectWorkerTab() {
    const loc = getLoc();
    const d = getDoc();
    const href = loc.href || "";
    const path = loc.pathname || "";
    const slotMatch = path.match(/\/u\/(\d+)(?:\/|$)/);
    const actualAuthUser = slotMatch ? Number(slotMatch[1]) : null;
    const chatMatch = path.match(/\/app\/([a-zA-Z0-9_-]{8,})/);
    const chatId = chatMatch ? chatMatch[1] : "";

    const captcha = needsHumanVerification(d);
    const stats = collectTurnStats(d);
    const editor = findTextbox(d);
    const signedOut = isSignedOutPage(d, editor);
    const latestQuery = stats.uqs.length ? getQueryText(stats.uqs.at(-1)) : '';
    const progress = generationSignals(d, stats.resps.at(-1));
    const send = editor && findSendBtn(d, editor);
    const controls = taskControls(d);
    return {
      diagnostics: {
        progress,
        paint:renderTiming(d),
        nativeRender:nativeRenderSample(editor, send),
        innerWidth: getWin().innerWidth, innerHeight: getWin().innerHeight,
        editorCandidates: getContracts().queryAllContract('composer.textbox', d).slice(0, 3).map(el => ({
          lexical: el.matches('[data-lexical-editor]'), visible: getContracts().isVisibleEl(el),
          outside: Boolean(el.closest(OUTSIDE_CHAT)), dialog: Boolean(el.closest(DIALOG)),
          inMessage: getContracts().isInsideMessage(el), inert: Boolean(el.closest('[inert]')),
          opacity: getWin().getComputedStyle(el)?.opacity,
        })),
        overlays: uploadOverlays(d),
        pageFileInputs: [...d.querySelectorAll('input[type="file"]')].filter(el=>!getContracts().isInsideMessage(el)).length,
        editor: editor?.tagName, contentEditable: Boolean(editor?.isContentEditable),
        quill: Boolean(editor?.closest('.ql-editor, rich-textarea')), textarea: Boolean(editor?.matches('textarea')),
        lexical: Boolean(editor?.matches('[data-lexical-editor]')), proseMirror: Boolean(editor?.matches('.ProseMirror')),
        blocks: [...(editor?.children || [])].slice(0, 3).map(el=>el.tagName),
        editorLength: getBoxText(editor).length, probeDraft: isProbeDraft(getBoxText(editor)), editorFocused: Boolean(editor && d.activeElement === editor),
        documentFocused: d.hasFocus?.(), visibility: d.visibilityState, readyState: d.readyState,
        taskSelected: controls.taskSelected, chatSelected: controls.chatSelected, notice: Boolean(keepInMindButton(d)),
        sendEnabled: sendReady(send, editor), sendBlock: quillSendBlock(send, editor), previews: uploadSnapshot(d).cards.length,
        transitions: composerTransitions(editor).slice(0,8).map(a => ({
          send:Boolean(send && (a.effect.target.contains(send) || send.contains(a.effect.target))),
          pending:a.pending, elapsed:Math.round(a.currentTime), duration:Math.round(a.effect.getComputedTiming().endTime),
        })),
        sendVisible: getContracts().isVisibleEl(send), sendSize: send ? [send.offsetWidth,send.offsetHeight] : [],
        sendOpacity: send ? getWin().getComputedStyle(send)?.opacity : null,
        fileInputs: getContracts().queryAllDeep(uploadRoot(d), 'input[type="file"]').map((input) => {
          const types = (input.getAttribute('accept') || '').toLowerCase().split(',').map(t => t.trim()).filter(Boolean);
          return { uploader: Boolean(input.closest('images-files-uploader')), multiple: Boolean(input.multiple), disabled: Boolean(input.disabled),
            capture: input.hasAttribute?.('capture'), count: types.length, hasAudio: types.some(t => t.startsWith('audio/') || t==='.mp3'),
            hasMidi: types.some(t=>t.includes('midi') || t==='.mid'), imagesOnly: types.length>0 && types.every(t => t.startsWith('image/')) };
        }),
        upload: [...uploads.entries()].map(([name, record]) => {
          const root = uploadRoot(d);
          const hit = (el) => [el.textContent,el.getAttribute("title"),el.getAttribute("aria-label")].some((s) => s?.includes(name));
          const paths = [];
          for (const node of root?.querySelectorAll('*') || []) {
            if (!hit(node) || [...node.children].some(hit) || getContracts().isInsideMessage(node)) continue;
            const parts = [];
            for (let el=node; el && el!==root && parts.length<5; el=el.parentElement) {
              const tags = String(el.className || '').split(/\s+/).filter((c) => /^(?:[a-z]+-)*(?:upload|uploader|preview|attachment|chip|file|name|title|container|button|label|content|text|icon|wrapper|item)(?:-[a-z]+)*$/.test(c) && !c.includes(name)).slice(0,3);
              parts.push([el.tagName, ...tags].join('.'));
            }
            paths.push(parts.join('>'));
            if (paths.length===3) break;
          }
          const cards = uploadSnapshot(d).cards.map(card => ({
            tag:card.tagName, match:matchesPreview(card,name), labelLengths:previewLabels(card).map(x=>x.length).slice(0,8),
            hasStem:previewLabels(card).some(x=>x===name.replace(/\.[^\.]+$/,"")),
            hasExt:previewLabels(card).some(x=>x.toLowerCase()===name.split('.').at(-1).toLowerCase()),
            hasName:previewLabels(card).some(x=>x.includes(name)),
          }));
          return {method:record.method, injected:record.injected, seen:record.seen, confirmed:record.confirmed, root:root?.tagName,cards,
            inRoot:Boolean(root?.textContent?.includes(name)), inBody:Boolean(d.body?.textContent?.includes(name)), paths};
        }),
        dialogs: [...d.querySelectorAll(DIALOG)].filter((el) => getContracts().isVisibleEl(el)).length,
        dialogTypes: [...d.querySelectorAll(DIALOG)].filter(el=>getContracts().isVisibleEl(el) && !getContracts().isInsideMessage(el,true)).map(el=>{
          const text = normalizeWS(el.innerText || el.textContent);
          return { hasEditor:Boolean(el.querySelector('[role="textbox"], textarea, [contenteditable="true"]')),
            hasGotIt: /Got it|\u77e5\u9053\u4e86|\u4e86\u89e3\u4e86/i.test(text), hasTask:/\bTasks?\b|\u4efb\u52a1|\u4efb\u52d9/i.test(text),
            keepInMind:/Keep in mind|\u8bf7\u6ce8\u610f|\u8acb\u6ce8\u610f|\u8bf7\u7262\u8bb0|\u8acb\u8a18\u4f4f/i.test(text),
            privacy:/Privacy Notice|\u9690\u79c1|\u96b1\u79c1/i.test(text), quota:QUOTA_RE.test(text),
            permissions:/allow|permission|\u6388\u6743|\u5141\u8bb8|\u6b0a\u9650|\u6743\u9650/i.test(text), buttons:el.querySelectorAll('button').length };
        }).slice(0, 3),
        edit: lastEdit, turn: currentTurn ? {
          ackCount: currentTurn.userCount, initialEmpty: currentTurn.emptyStart, userConnected: Boolean(currentTurn.user?.isConnected),
          userHadId: Boolean(currentTurn.userId), responseHadId: Boolean(currentTurn.responseId),
          userSame: stats.uqs.at(-1) === currentTurn.user, userIdSame: Boolean(currentTurn.userId && currentTurn.userId === messageId(stats.uqs.at(-1))),
          userExact: Boolean(stats.uqs.length && latestQuery === currentTurn.prompt),
          userLength: latestQuery.length,
          userMismatch: stats.uqs.length ? currentTurn.prompt.split('').findIndex((c,i) => c !== latestQuery[i]) : -1,
          blankFillers: latestQuery.split('\n').filter(line => line === '\u00a0').length,
          blankSpaces: latestQuery.split('\n').filter(line => line === ' ').length,
          userLines: latestQuery.split('\n').length,
          expectedLines: currentTurn.prompt.split('\n').length,
          userPresent: latestQuery.includes(currentTurn.prompt),
          userWhitespaceOnly: normalizeWS(latestQuery) === normalizeWS(currentTurn.prompt),
          newResponse: Boolean(stats.resps.length && !currentTurn.oldResponses.has(stats.resps.at(-1))),
          responseSame: Boolean(currentTurn.response && currentTurn.response === stats.resps.at(-1)),
          responseAfter: follows(stats.resps.at(-1), stats.uqs.at(-1)), userAck: Boolean(currentTurn.user),
        } : null,
      },
      url: href,
      path,
      actualAuthUser,
      chatId,
      captcha,
      signedOut,
      errorPage: false,
      userCount: stats.userCount,
      modelCount: stats.modelCount,
      respCount: stats.respCount,
      userChars: stats.userChars,
      modelChars: stats.modelChars,
      totalChars: stats.totalChars,
      lastUserTail: stats.lastUserTail,
      lastUserLen: stats.lastUserLen,
      lastModelTail: stats.lastModelTail,
      lastModelLen: stats.lastModelLen,
    };
  }

  function probeGeminiTab() {
    const C = getContracts();
    const loc = getLoc();
    const d = getDoc();
    const win = getWin();
    const href = loc.href || "";
    const host = loc.hostname || "";
    const path = loc.pathname || "";
    const slotMatch = path.match(/\/u\/(\d+)(?:\/|$)/);
    const actualAuthUser = slotMatch ? Number(slotMatch[1]) : null;

    if (needsHumanVerification(d)) {
      return {
        hydrated: true,
        captcha: true,
        signedIn: false,
        actualAuthUser,
        email: "",
        displayName: "",
        mode: "",
        isNeon: false,
        quotaExhausted: false,
        quotaBanner: "",
        planSignals: null,
        url: href,
      };
    }

    if (/accounts\.google\.com/i.test(host)) {
      return {
        hydrated: true,
        captcha: false,
        signedIn: false,
        signedOut: true,
        actualAuthUser,
        email: "",
        displayName: "",
        mode: "",
        isNeon: false,
        quotaExhausted: false,
        quotaBanner: "",
        planSignals: null,
        url: href,
      };
    }

    const insideMsg = (el) => C.isInsideMessage(el, true);
    const isHiddenEl = (el) => {
      if (!el || el.nodeType !== 1) return true;
      if (el.hidden || (el.hasAttribute && el.hasAttribute("hidden")) || el.getAttribute("aria-hidden") === "true") return true;
      try {
        const st = win && typeof win.getComputedStyle === "function" ? win.getComputedStyle(el) : null;
        if (st && (st.display === "none" || st.visibility === "hidden")) return true;
      } catch (_) {}
      return false;
    };
    const isIconNode = (node) => {
      if (!node || node.nodeType !== 1) return false;
      const tag = (node.tagName || "").toLowerCase();
      if (tag === "mat-icon" || tag === "svg" || tag === "style" || tag === "script") return true;
      if (node.getAttribute && node.getAttribute("aria-hidden") === "true") return true;
      const cls = typeof node.className === "string" ? node.className : "";
      return /\b(google-symbols|material-icons|material-symbols|mat-icon|icon)\b/i.test(cls);
    };
    const extractCleanText = (el) => {
      if (!el) return "";
      const parts = [];
      const walk = (node, depth) => {
        if (!node || depth > 8) return;
        if (node.nodeType === 3) {
          const v = (node.nodeValue || "").trim();
          if (v) parts.push(v);
          return;
        }
        if (node.nodeType !== 1) return;
        if (node !== el && (isIconNode(node) || isHiddenEl(node))) return;
        for (const child of node.childNodes || []) {
          walk(child, depth + 1);
        }
      };
      walk(el, 0);
      const clean = parts.join(" ").replace(/\s+/g, " ").trim();
      if (clean) return clean;
      return (el.innerText || el.textContent || "").replace(/\s+/g, " ").trim();
    };
    const extractAttrLabel = (el) => {
      if (!el || !el.getAttribute) return "";
      return [
        el.getAttribute("aria-label") || "",
        el.getAttribute("title") || "",
        el.getAttribute("mattooltip") || "",
        el.getAttribute("data-tooltip") || "",
      ]
        .map((s) => s.replace(/\s+/g, " ").trim())
        .filter(Boolean)
        .join(" ");
    };
    const queryBounded = (selector, maxNodes = 400) =>
      C.queryAllDeep(d, selector, { maxDepth: 4, maxNodes });

    const emailRe = /[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}/;
    let email = "";
    let displayName = "";
    const accountLabels = [];

    const acctEls = [
      ...d.querySelectorAll(
        'a[aria-label*="@"], button[aria-label*="@"], [aria-label*="Google Account"], [aria-label*="Google \u8d26\u53f7"], [aria-label*="Google \u8d26\u6237"], [data-email], [title*="@"]'
      ),
    ].filter((el) => !insideMsg(el));

    for (const el of acctEls) {
      const attrs = [
        el.getAttribute("data-email") || "",
        el.getAttribute("aria-label") || "",
        el.getAttribute("title") || "",
      ];
      for (const raw of attrs) {
        if (raw && raw.trim().length <= 120) {
          accountLabels.push(raw.trim());
        }
        const m = raw.match(emailRe);
        if (m && !email) {
          email = m[0].trim();
          const cleaned = raw
            .replace(/^Google\s*(Account|\u8d26\u53f7|\u8d26\u6237)\s*[:\uff1a]?\s*/i, "")
            .replace(email, "")
            .replace(/[()\uff08\uff09<>]/g, " ")
            .replace(/\s+/g, " ")
            .trim();
          if (cleaned && cleaned.length <= 48 && !/google/i.test(cleaned)) {
            displayName = cleaned;
          }
        }
      }
    }

    const box = findTextbox(d);
    const bodyText = (d.body && d.body.innerText) || "";
    const landing = isGeminiLandingPage(d, box);
    const signedOut = !box && !email && hasSignInControl(d);
    const signedIn = !landing && !signedOut && Boolean(box || email);

    const modeBtn = C.findModeButton(d);
    const mode = modeBtn
      ? (typeof C.getModeLabel === "function"
          ? C.getModeLabel(modeBtn)
          : (modeBtn.innerText || modeBtn.getAttribute("aria-label") || modeBtn.textContent || "").trim())
      : "";
    const { task, chatSelected, taskSelected } = taskControls(d);
    const hasTaskToggle = Boolean(task);
    const taskReady = !chatSelected && !keepInMindButton(d) && (taskSelected || TASK_LABEL_RE.test(getBoxLabel(box)) || /\/app\/[a-zA-Z0-9_-]{8,}/.test(path));
    const isNeon = taskReady && /(?:Neon|\u6c16)/i.test(mode);

    const promoRe =
      /\u5347\u7ea7|\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a|\u8d2d\u4e70|\u7acb\u5373\u4f53\u9a8c|\bupgrade\b|\bupsell\b|\btry\s+(?:gemini|google\s+ai)\b|\bsubscribe\b|\bget\s+(?:google\s+)?ai\b|\bget\s+gemini\b|\bexplore\s+plans?\b/i;
    const promoHrefRe =
      /\/(upgrade|upsell|subscriptions?|plans?|explore-plan)(?:\/|\?|$|#)|one\.google\.com\/(?:about\/ai-premium|explore-plan|plans|u\/\d+\/explore-plan)/i;
    const tierKeywordRe = /\b(ultra|pro|plus|advanced)\b|\u5347\u7ea7|upgrade|\u8bd5\u7528|\u8ba2\u9605|\u5f00\u901a/i;
    const modePickerAncestorSel = `${C.getContractSelector("mode.switcher", true)}, [data-test-id*="model"]`;

    const badgeCandidates = [];
    const seenBadges = new Set();
    const accountBadges = new Set();
    const sidebar = 'aside, nav, bard-sidenav, [role="navigation"], [class*="sidebar"], [class*="sidenav"]';
    for (const account of acctEls) {
      if (!account.closest(sidebar) || isHiddenEl(account)) continue;
      const card = account.closest('button, a, [role="button"], [class*="account"], [class*="profile"]') || account;
      for (const label of card.querySelectorAll("span, div, small, p")) {
        if (!label.children.length && !isHiddenEl(label) && /^(?:Pro|Plus|Ultra)$/i.test(extractCleanText(label))) {
          accountBadges.add(label);
        }
      }
    }
    const badgeSelector = [
      "header *",
      "nav *",
      '[role="banner"] *',
      ".pill-ui-logo-container",
      ".pill-ui-logo-container *",
      "top-bar-actions",
      "top-bar-actions *",
      "upsell-button",
      "upsell-button *",
      "bard-upsell-button",
      "bard-upsell-button *",
      "g1-dynamic-upsell-button",
      "g1-dynamic-upsell-button *",
      '[data-test-id*="pill"]',
      '[data-test-id*="badge"]',
      '[data-test-id*="plan"]',
      '[data-test-id*="tier"]',
      '[data-test-id*="subscription"]',
      '[data-test-id*="upgrade"]',
      '[data-test-id*="upsell"]',
      '[class*="pill"]',
      '[class*="badge"]',
      '[class*="tier"]',
      '[class*="plan"]',
      '[class*="logo"]',
      '[class*="upgrade"]',
      '[class*="upsell"]',
    ].join(", ");

    for (const el of [...accountBadges, ...queryBounded(badgeSelector, 400)]) {
      if (badgeCandidates.length >= 80) break;
      if (insideMsg(el) || isHiddenEl(el)) continue;
      if (el.children && el.children.length > 5) continue;
      const text = extractCleanText(el);
      const ariaLabel = extractAttrLabel(el);
      if (!text && !ariaLabel) continue;
      if (text.length > 64 && ariaLabel.length > 80) continue;
      if (!tierKeywordRe.test(`${text} ${ariaLabel}`)) continue;

      const ancestorCtrl = el.closest(
        'a, button, [role="button"], [role="link"], upsell-button, bard-upsell-button, g1-dynamic-upsell-button'
      );
      const ctrlText = ancestorCtrl ? extractCleanText(ancestorCtrl) : "";
      const ctrlAria = ancestorCtrl ? extractAttrLabel(ancestorCtrl) : "";
      const ctrlHref = ancestorCtrl ? ancestorCtrl.getAttribute("href") || "" : "";
      const isUpgradeControl = Boolean(
        promoRe.test(`${text} ${ariaLabel} ${ctrlText} ${ctrlAria}`) || promoHrefRe.test(ctrlHref)
      );
      const isModelPicker = Boolean(
        (modeBtn && (el === modeBtn || modeBtn.contains(el))) || el.closest(modePickerAncestorSel)
      );
      const inHeader = Boolean(
        el.closest('header, nav, [role="banner"], top-bar-actions, .pill-ui-logo-container') ||
          (typeof el.getBoundingClientRect === "function" && el.getBoundingClientRect().top <= 160)
      );
      const cls = typeof el.className === "string" ? el.className : "";
      const testId = el.getAttribute("data-test-id") || "";
      const isBadgeNode = accountBadges.has(el) || /pill|badge|tier|plan|logo/i.test(`${cls} ${testId}`);

      const dedupKey = `${text}|${ariaLabel}|${isUpgradeControl ? 1 : 0}|${isModelPicker ? 1 : 0}`;
      if (seenBadges.has(dedupKey)) continue;
      seenBadges.add(dedupKey);
      badgeCandidates.push({
        text: text.slice(0, 64),
        ariaLabel: ariaLabel.slice(0, 80),
        href: ctrlHref.slice(0, 160),
        isUpgradeControl,
        isModelPicker,
        inHeader,
        isBadgeNode,
      });
    }

    const ctaButtons = [];
    const seenCtas = new Set();
    const ctrlSelector = [
      "a",
      "button",
      '[role="button"]',
      '[role="link"]',
      "upsell-button",
      "bard-upsell-button",
      "g1-dynamic-upsell-button",
      '[data-test-id*="upsell"]',
      '[data-test-id*="upgrade"]',
      '[class*="upsell"]',
      '[class*="upgrade"]',
    ].join(", ");
    for (const el of queryBounded(ctrlSelector, 400)) {
      if (ctaButtons.length >= 40) break;
      if (insideMsg(el) || isHiddenEl(el)) continue;
      const text = extractCleanText(el);
      const ariaLabel = extractAttrLabel(el);
      const hrefAttr = el.getAttribute("href") || "";
      if (text.length > 80 && ariaLabel.length > 96) continue;
      if (!promoRe.test(`${text} ${ariaLabel}`) && !promoHrefRe.test(hrefAttr)) continue;
      const key = `${text}|${ariaLabel}|${hrefAttr}`;
      if (seenCtas.has(key)) continue;
      seenCtas.add(key);
      ctaButtons.push({
        text: text.slice(0, 80),
        ariaLabel: ariaLabel.slice(0, 96),
        href: hrefAttr.slice(0, 160),
      });
    }

    const { quotaExhausted, quotaBanner } = extractChromeQuotaInfo(d);
    const hydrated = Boolean(signedIn || signedOut || bodyText.trim().length > 40);
    return {
      hydrated,
      captcha: false,
      ...(landing ? { error: "GEMINI_LANDING_PAGE" } : {}),
      layout: composerLayout(box),
      signedIn,
      signedOut,
      actualAuthUser,
      email,
      displayName,
      mode,
      isNeon,
      taskReady,
      hasTaskToggle,
      quotaExhausted,
      quotaBanner,
      planSignals: {
        signedIn,
        captcha: false,
        badgeCandidates,
        ctaButtons,
        accountLabels: accountLabels.slice(0, 12),
      },
      url: href,
    };
  }

  function generationSignals(d, lastResp) {
    const C = getContracts();
    const stopBtn = C.findActiveStopBtn(d, findTextbox(d));
    const msgContentSel = `${C.getContractSelector("turn.messageContent", true)}, pre, code`;
    const extractRespStatusText = (root) => {
      if (!root) return "";
      const parts = [];
      const walk = (node, depth) => {
        if (!node || depth > 10) return;
        if (node.nodeType === 3) {
          const v = (node.nodeValue || "").trim();
          if (v) parts.push(v);
          return;
        }
        if (node.nodeType !== 1) return;
        const tag = (node.tagName || "").toLowerCase();
        if (
          tag === "message-content" ||
          tag === "pre" ||
          tag === "code" ||
          tag === "style" ||
          tag === "script" ||
          (node !== root && typeof node.matches === "function" && node.matches(msgContentSel))
        ) {
          return;
        }
        if (node !== root && (!C.isVisibleEl(node) || node.matches('button, [role="toolbar"], mat-icon, model-thoughts, [aria-hidden="true"], [aria-expanded="false"]'))) return;
        if (node.childNodes.length === 0 && node.innerText) parts.push(node.innerText.trim());
        for (const child of node.childNodes || []) {
          walk(child, depth + 1);
        }
      };
      walk(root, 0);
      return parts.join("\n").trim();
    };

    const respStatusText = extractRespStatusText(lastResp);
    const progress = '[role="progressbar"], mat-progress-spinner, .thinking-indicator, .loading-indicator, [aria-busy="true"], [data-is-streaming="true"]';
    const progressNodes = lastResp ? [lastResp,...lastResp.querySelectorAll(progress)].filter(el => el.matches(progress) &&
      !el.closest('pre, code, [role="toolbar"], button, [aria-hidden="true"], [aria-expanded="false"], [hidden]') && C.isVisibleEl(el)) : [];
    const hasActiveProgress = progressNodes.length > 0;
    const hasActiveThinkingLabel =
      /^(?:Thinking|Deep thinking|Generating(?: (?:a )?response)?|\u6b63\u5728(?:\u6df1\u5165)?\u601d\u8003|\u6b63\u5728\u751f\u6210(?:\u56de\u590d|\u56de\u7b54|\u5185\u5bb9)?)(?:\.{3}|\u2026)?$/im.test(respStatusText);
    const thinking = Boolean(stopBtn) || hasActiveProgress || hasActiveThinkingLabel;

    const dialogText = [...d.querySelectorAll(`${DIALOG}, [role="status"]`)]
      .filter((el) => !C.isInsideMessage(el) && !el.closest(OUTSIDE_CHAT) && C.isVisibleEl(el))
      .map((el) => (el.innerText || "").trim())
      .join("\n");
    const waiting = WAITING_RE.test(respStatusText) || WAITING_RE.test(dialogText);

    const allowBtn =
      [...d.querySelectorAll("button")].find(
        (b) =>
          !b.disabled &&
          b.getAttribute("aria-disabled") !== "true" &&
          !b.closest(`${msgContentSel}, ${OUTSIDE_CHAT}`) &&
          (lastResp?.contains(b) || (!C.isInsideMessage(b) && b.closest(DIALOG))) &&
          C.isVisibleEl(b) &&
          /^(?:Allow once|(?:\u4ec5)?\u5141\u8bb8\u4e00\u6b21)$/i.test(normalizeWS(b.innerText || b.getAttribute("aria-label")))
      ) || null;

    const hasDoneWord = /^(?:Completed|Done|\u5df2?\u5b8c\u6210)$/im.test(respStatusText);
    return { hasStop: Boolean(stopBtn), thinking, waiting: Boolean(waiting || allowBtn), hasDoneWord, hasActiveThinkingLabel,
      progress: progressNodes.slice(0,4).map(el => ({ tag:el.tagName, role:el.getAttribute('role')==='progressbar', busy:el.getAttribute('aria-busy')==='true',
        streaming:el.getAttribute('data-is-streaming')==='true', loading:el.matches('.loading-indicator'), thought:Boolean(el.closest('model-thoughts, thoughts-container, .thoughts-container')) })) };
  }

  function hasTerminalResponseActions(resp, C) {
    if (!resp) return false;
    const nodes = [...resp.querySelectorAll(RESPONSE_ACTIONS_SEL)];
    return nodes.some((el) => !el.closest('pre, code, model-thoughts, thoughts-container, .thoughts-container') && C.isVisibleEl(el));
  }

  function isTaskProgressNarration(msg) {
    const raw = String(msg || "").trim();
    if (!raw || raw.length > 2000) return false;
    if (/[{}\[\]`]|^\s*(?:@@|[-*#>]|\d+\.)/m.test(raw)) return false;
    const lines = raw.split(/\n+/).map((s) => s.trim()).filter(Boolean);
    if (!lines.length || lines.length > 16) return false;
    return lines.every((line) => line.length <= 200 && !/[.!?:;]$/.test(line) && TASK_PROGRESS_LINE_RE.test(line));
  }

  function pollWorker(wantText) {
    const C = getContracts();
    const loc = getLoc();
    const d = getDoc();
    const win = getWin();
    const path = loc.pathname || "";
    if (needsHumanVerification(d)) return { state: "captcha", path };
    const uqs = queryUserQueries(d);
    const uqCount = uqs.length;
    const resps = queryModelResponses(d);
    const lastResp = latestResponse(uqs, resps);
    const respReady = Boolean(lastResp);
    const { message: msgTxt, fallback: cleanedAllTxt } = responseContent(lastResp);
    const { hasStop, thinking, waiting, hasDoneWord } = generationSignals(d, lastResp);
    const hasResponseActions = hasTerminalResponseActions(lastResp, C);
    const alerts = [...d.querySelectorAll('[role="alert"], simple-snack-bar')]
      .filter((el) => !C.isInsideMessage(el) && C.isVisibleEl(el))
      .filter((el) => !QUOTA_RE.test(el.innerText)).map(() => "PAGE_ALERT");
    if (extractChromeQuotaInfo(d).quotaExhausted) alerts.unshift("QUOTA_EXHAUSTED");

    const winRt = getRuntime(win) || Object.create(null);
    const fetchLog = Array.isArray(winRt.fetchLog) ? winRt.fetchLog : [];
    let activeFetches;
    if (typeof winRt.getActiveFetchCount === "function") {
      activeFetches = Number(winRt.getActiveFetchCount()) || 0;
    } else {
      const nowMs = Date.now();
      activeFetches = fetchLog.filter((r) => {
        if (!r || r.done !== false) return false;
        const lastAct = Number(r.lastActivityAt || r.startedAt || r.ts || 0);
        if (lastAct > 0 && nowMs - lastAct > ACTIVE_FETCH_STALE_MS) return false;
        return true;
      }).length;
    }
    const href = loc.href || "";
    const chatMatch = path.match(/\/app\/([a-zA-Z0-9_-]{8,})/);
    const slotMatch = path.match(/\/u\/(\d+)(?:\/|$)/);
    // A tool directive may span multiple asynchronous content blocks. Never deliver a
    // changing command to the execution loop, even during a gap in generation signals.
    const text = msgTxt || cleanedAllTxt;
    const isDirective = /^\s*@@[A-Z]/m.test(text);
    const settled = !isDirective || (currentTurn && currentTurn.sample === text);
    // Task Mode emits short present-participle progress lines between sub-steps while
    // generation signals and active fetches briefly drop to zero. Hold them in needs_flush
    // until final content, a Completed status word, or response footer actions appear.
    const progressNarration = Boolean(
      respReady && msgTxt && !hasDoneWord && !hasResponseActions && isTaskProgressNarration(msgTxt)
    );
    if (currentTurn) {
      if (text) currentTurn.hasContent = true;
      currentTurn.sample = !thinking && !waiting && !activeFetches && isDirective ? text : "";
    }
    let state = "running";
    if (waiting) state = "waiting_input";
    else if (!thinking && !activeFetches && settled) {
      if (respReady && msgTxt) state = progressNarration ? "needs_flush" : "done";
      else if (respReady && cleanedAllTxt) state = "needs_flush";
      else if (respReady && hasDoneWord) state = "done";
      else if (!currentTurn && !uqCount && !resps.length) state = "idle";
    }
    const exposeAllText = wantText && state === "needs_flush";

    return {
      state,
      url: href,
      path,
      chatId: chatMatch ? chatMatch[1] : "",
      actualAuthUser: slotMatch ? Number(slotMatch[1]) : null,
      hookInstalled: Boolean(winRt.hookInstalled),
      realVis:
        typeof winRt.realVisibilityState === "function"
          ? winRt.realVisibilityState()
          : "no_hook",
      spoofedVis: d.visibilityState,
      hasStop,
      thinking,
      waiting,
      hasDoneWord,
      hasResponseActions,
      progressNarration,
      uqCount,
      respCount: resps.length,
      respReady,
      responseBound: Boolean(currentTurn && respReady),
      msgLen: msgTxt.length,
      allLen: (msgTxt || cleanedAllTxt).length,
      latestStep: waiting ? "waiting_input" : thinking ? "generating" : hasDoneWord ? "completed" : "",
      msgText: wantText && respReady && (!isDirective || state === "done") ? msgTxt : "",
      allText: exposeAllText ? cleanedAllTxt : "",
      allTextPreview: exposeAllText ? cleanedAllTxt.slice(0, 500) : "",
      alerts,
      rafStats: winRt.stats || null,
      activeFetches,
      fetchLogCount: fetchLog.length,
      fetchTotalBytes: fetchLog.reduce((acc, r) => acc + (r.bytes || 0), 0),
    };
  }

  function listArtifacts() {
    const C = getContracts();
    const d = getDoc();
    const { resps, candidates, links } = scanArtifacts(d, {
      requireClickable: false,
      includeActionButtons: false,
    });

    const artifacts = candidates.map((c) => {
      if (c.kind === "generated_file") {
        return {
          kind: "generated_file",
          respIdx: c.respIdx,
          tag: c.tag,
          filename: c.filename,
          ext: c.ext,
          hasPreview: c.hasPreview,
          hasDownloadBtn: Boolean(c.downloadBtn),
          hasExportBtn: Boolean(c.exportBtn),
          hasOpenBtn: Boolean(c.openBtn),
        };
      }
      if (c.kind === "anchor_link") {
        return {
          kind: "anchor_link",
          respIdx: c.respIdx,
          tag: "a",
          filename: c.listFilename || c.filename,
          ext: c.ext,
          href: String(c.directUrl || "").slice(0, 160),
        };
      }
      if (c.kind === "generated_image") {
        return {
          kind: "generated_image",
          respIdx: c.respIdx,
          tag: c.tag,
          filename: c.filename,
          ext: c.ext,
          hasDirectImg: Boolean(c.directUrl),
          hasDownloadBtn: Boolean(c.downloadBtn),
        };
      }
      return {
        kind: c.kind,
        respIdx: c.respIdx,
        tag: c.tag,
        filename: c.filename,
        ext: c.ext,
      };
    });

    const last = resps.length ? resps[resps.length - 1] : null;
    const codeBlocks = last
      ? C.queryAllDeep(last, "pre code, code-block").map((el, index) => {
          const text = String(el.innerText || el.textContent || "").trim();
          const cls = String(el.className || "");
          return {
            index,
            lang: cls.slice(0, 60),
            length: text.length,
            preview: text.slice(0, 120),
          };
        })
      : [];

    return { respCount: resps.length, artifacts, links, codeBlocks };
  }

  async function fetchArtifact(urlArg, nameArg, preferredNameArg) {
    const C = getContracts();
    const d = getDoc();
    const win = getWin();
    const loc = getLoc();

    const strictName = String(nameArg || "").trim();
    const softName = String(preferredNameArg || "").trim();
    const hintName = strictName || softName;
    const requestedExt = extractExt(hintName);
    const wantsBinary = Boolean(requestedExt && BINARY_EXTS.has(requestedExt));
    const wantsImage = Boolean(requestedExt && IMAGE_EXTS.has(requestedExt));

    const parseContentDispositionFilename = (headerVal) => {
      const raw = String(headerVal || "");
      if (!raw) return "";
      const star = raw.match(/filename\*\s*=\s*(?:UTF-8''|utf-8'')([^;\r\n]+)/i);
      if (star && star[1]) {
        try {
          return decodeURIComponent(star[1].trim().replace(/^["']|["']$/g, ""));
        } catch (_) {}
      }
      const plain = raw.match(/filename\s*=\s*"([^"]+)"|filename\s*=\s*([^;\r\n]+)/i);
      if (plain) return String(plain[1] || plain[2] || "").trim().replace(/^["']|["']$/g, "");
      return "";
    };

    const extFromMime = (mime) => {
      const m = String(mime || "").split(";")[0].trim().toLowerCase();
      const map = {
        "application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
        "application/pdf": ".pdf",
        "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": ".xlsx",
        "application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
        "image/png": ".png",
        "image/jpeg": ".jpg",
        "image/webp": ".webp",
        "image/gif": ".gif",
        "text/csv": ".csv",
        "text/markdown": ".md",
        "text/plain": ".txt",
        "application/json": ".json",
        "application/zip": ".zip",
      };
      return map[m] || "";
    };

    const decodeDataUrl = (dataUrl) => {
      const comma = dataUrl.indexOf(",");
      if (comma < 0) throw new Error("malformed data URL");
      const meta = dataUrl.slice(5, comma);
      const body = dataUrl.slice(comma + 1);
      const mimeType = meta.split(";")[0] || "application/octet-stream";
      if (/;base64/i.test(meta)) {
        const bin = atob(body);
        const out = new Uint8Array(bin.length);
        for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
        return { bytes: out, mimeType };
      }
      return { bytes: new TextEncoder().encode(decodeURIComponent(body)), mimeType };
    };

    const fetchUrlBytes = async (url, fallbackName, blobMap) => {
      const resolved = String(url || "").trim();
      if (!resolved) {
        return { ok: false, code: "ARTIFACT_EMPTY_URL", error: "empty artifact URL" };
      }
      if (blobMap && blobMap.has(resolved)) {
        const blob = blobMap.get(resolved);
        const buf = new Uint8Array(await blob.arrayBuffer());
        if (!buf.byteLength) {
          return { ok: false, code: "ARTIFACT_EMPTY", error: "captured blob is empty" };
        }
        const mimeType = blob.type || "application/octet-stream";
        const fname = fallbackName || `artifact${extFromMime(mimeType) || ".bin"}`;
        return { ok: true, filename: fname, mimeType, bytes: buf };
      }
      if (/^data:/i.test(resolved)) {
        const { bytes, mimeType } = decodeDataUrl(resolved);
        if (!bytes.byteLength) {
          return { ok: false, code: "ARTIFACT_EMPTY", error: "data URL payload is empty" };
        }
        const fname = fallbackName || `artifact${extFromMime(mimeType) || ".bin"}`;
        return { ok: true, filename: fname, mimeType, bytes };
      }
      let resp;
      let ctrl = null;
      let fetchTimer = null;
      try {
        const fetchOpts = { credentials: "include" };
        if (typeof AbortController === "function") {
          ctrl = new AbortController();
          fetchOpts.signal = ctrl.signal;
          fetchTimer = setTimeout(() => {
            try {
              ctrl.abort();
            } catch (_) {}
          }, 45000);
        }
        resp = await fetch(resolved, fetchOpts);
      } catch (err) {
        if (fetchTimer) clearTimeout(fetchTimer);
        return {
          ok: false,
          code: "ARTIFACT_PAGE_FETCH_FAILED",
          capturedUrl: resolved,
          filename: fallbackName || "",
          error: "in-page fetch failed",
        };
      }
      if (!resp.ok) {
        if (fetchTimer) clearTimeout(fetchTimer);
        return {
          ok: false,
          code: "ARTIFACT_HTTP_ERROR",
          capturedUrl: resolved,
          filename: fallbackName || "",
          error: `HTTP ${resp.status}`,
        };
      }
      const contentType =
        resp.headers && resp.headers.get ? String(resp.headers.get("content-type") || "") : "";
      const disp =
        resp.headers && resp.headers.get ? String(resp.headers.get("content-disposition") || "") : "";
      let buf;
      try {
        buf = new Uint8Array(await resp.arrayBuffer());
      } catch (err) {
        return {
          ok: false,
          code: "ARTIFACT_PAGE_FETCH_FAILED",
          capturedUrl: resolved,
          filename: fallbackName || "",
          error: "in-page body read failed",
        };
      } finally {
        if (fetchTimer) clearTimeout(fetchTimer);
      }
      if (!buf.byteLength) {
        return { ok: false, code: "ARTIFACT_EMPTY", error: "fetched artifact body is empty" };
      }
      if (wantsBinary && /text\/html/i.test(contentType)) {
        return {
          ok: false,
          code: "ARTIFACT_HTML_RESPONSE",
          capturedUrl: resolved,
          filename: fallbackName || "",
          error: "expected binary but received HTML",
        };
      }
      const cdName = parseContentDispositionFilename(disp);
      const fname =
        cdName || fallbackName || `artifact${extFromMime(contentType) || requestedExt || ".bin"}`;
      return { ok: true, filename: fname, mimeType: contentType || "application/octet-stream", bytes: buf };
    };

    if (urlArg) {
      const res = await fetchUrlBytes(urlArg, strictName || softName || "artifact.bin", null);
      if (!res.ok) return res;
      return {
        ok: true,
        source: "artifact_url",
        filename: res.filename,
        mimeType: res.mimeType,
        bytes: res.bytes.byteLength,
        base64: bytesToBase64(res.bytes),
      };
    }

    const { resps, candidates, diag } = scanArtifacts(d, {
      requireClickable: true,
      includeActionButtons: true,
    });

    const scoreCandidate = (cand) => {
      const filter = (strictName || softName).toLowerCase();
      const filterBase = baseNameOf(filter);
      const filterStem = stripExt(filterBase);
      const filterExt = extractExt(filterBase);

      const candName = baseNameOf(cand.filename || "").toLowerCase();
      const candStem = stripExt(candName);
      const candExt = (cand.ext || extractExt(candName)).toLowerCase();
      const matchHaystack = `${candName} ${String(cand.matchText || "").toLowerCase()}`;

      if (filterExt && !IMAGE_EXTS.has(filterExt) && cand.kind === "generated_image") {
        return -1000;
      }

      let score = 0;
      let nameMatched = false;
      if (filterBase) {
        if (candName && candName === filterBase) {
          score += 1000;
          nameMatched = true;
        } else if (candName && (candName.includes(filterBase) || filterBase.includes(candName))) {
          score += 750;
          nameMatched = true;
        } else if (filterStem.length >= 2 && candStem && candStem === filterStem) {
          score += 600;
          nameMatched = true;
        } else if (
          filterStem.length >= 2 &&
          (candStem.includes(filterStem) ||
            filterStem.includes(candStem) ||
            matchHaystack.includes(filterStem))
        ) {
          score += 380;
          nameMatched = true;
        }
        if (filterExt && candExt && filterExt === candExt) {
          score += 200;
          nameMatched = true;
        } else if (filterExt && candExt && filterExt !== candExt) {
          score -= 250;
        }
      }

      if (strictName && !nameMatched && cand.kind !== "action_button") {
        return -500;
      }

      if (cand.kind === "generated_file") {
        score += cand.hasPreview || cand.downloadBtn ? 90 : 75;
      } else if (cand.kind === "anchor_link") {
        score += 70;
      } else if (cand.kind === "canvas_chip") {
        score += 55;
      } else if (cand.kind === "action_button") {
        score += 45;
      } else if (cand.kind === "generated_image") {
        score += wantsImage ? 120 : 20;
      }

      score += (cand.respIdx + 1) * 2;
      return score;
    };

    const ranked = candidates
      .map((c) => ({ cand: c, score: scoreCandidate(c) }))
      .filter((x) => x.score > -100)
      .sort((a, b) => b.score - a.score);

    const runWithDownloadCapture = (fn) =>
      C.withArtifactDownloadLock(async () => {
        const captured = [];
        const blobMap = new Map();
        const deferredRevokes = [];

        const origWindowOpen = win.open;
        const origAnchorClick =
          typeof HTMLAnchorElement !== "undefined" ? HTMLAnchorElement.prototype.click : null;
        const origCreateObjectURL =
          typeof URL !== "undefined" && URL.createObjectURL ? URL.createObjectURL : null;
        const origRevokeObjectURL =
          typeof URL !== "undefined" && URL.revokeObjectURL ? URL.revokeObjectURL : null;

        const recordCapture = (via, rawUrl, filename) => {
          const s = String(rawUrl || "").trim();
          if (!s || /^(javascript:|#)/i.test(s)) return false;
          let abs = s;
          try {
            abs = new URL(s, loc.href).href;
          } catch (_) {}
          captured.push({ via, url: abs, filename: String(filename || "").trim() });
          return true;
        };

        try {
          win.open = function (url) {
            if (url && recordCapture("window.open", url, "")) {
              return null;
            }
            return origWindowOpen ? origWindowOpen.apply(this, arguments) : null;
          };
          if (origAnchorClick) {
            HTMLAnchorElement.prototype.click = function () {
              const href = String(
                this.href || (this.getAttribute && this.getAttribute("href")) || ""
              ).trim();
              const dl = this.getAttribute ? this.getAttribute("download") : null;
              if (
                href &&
                (dl !== null || /^(blob:|data:)|download|googleusercontent|usercontent/i.test(href))
              ) {
                recordCapture("anchor.click", href, dl || "");
                return;
              }
              return origAnchorClick.apply(this, arguments);
            };
          }
          if (origCreateObjectURL) {
            URL.createObjectURL = function (obj) {
              const u = origCreateObjectURL.call(URL, obj);
              if (u && obj && typeof obj.arrayBuffer === "function") {
                blobMap.set(u, obj);
              }
              return u;
            };
          }
          if (origRevokeObjectURL) {
            URL.revokeObjectURL = function (u) {
              if (blobMap.has(u)) {
                deferredRevokes.push(u);
                return;
              }
              return origRevokeObjectURL.call(URL, u);
            };
          }

          await fn({ captured, blobMap });
          return { captured, blobMap };
        } finally {
          win.open = origWindowOpen;
          if (origAnchorClick) HTMLAnchorElement.prototype.click = origAnchorClick;
          if (origCreateObjectURL) URL.createObjectURL = origCreateObjectURL;
          if (origRevokeObjectURL) {
            URL.revokeObjectURL = origRevokeObjectURL;
            for (const u of deferredRevokes) {
              try {
                origRevokeObjectURL.call(URL, u);
              } catch (_) {}
            }
          }
          try {
            d.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
          } catch (_) {}
        }
      }, win);

    const findOpenMenuItems = (cardRoot) => {
      const selectors = [
        ".cdk-overlay-container button",
        ".cdk-overlay-container [role='menuitem']",
        ".cdk-overlay-container [role='option']",
        ".cdk-overlay-container [role='button']",
        ".cdk-overlay-container gem-menu-item",
        "[role='menu'] button",
        "[role='menu'] [role='menuitem']",
        "[role='menu'] [role='button']",
        "[role='menu'] gem-menu-item",
        "gem-popover button",
        "gem-popover [role='menuitem']",
        "gem-popover [role='button']",
        "gem-popover gem-menu-item",
      ].join(", ");
      const found = C.queryAllDeep(d, selectors);
      if (cardRoot) {
        for (const el of C.queryAllDeep(
          cardRoot,
          "gem-popover button, [role='menuitem'], gem-menu-item"
        )) {
          if (!found.includes(el)) found.push(el);
        }
      }
      return found.filter(isVisibleMenuEl);
    };

    const pickDownloadMenuItem = (items, beforeSet) => {
      const fresh = items.filter((el) => !beforeSet.has(el));
      const pool = fresh.length ? fresh : items;
      const scored = [];
      for (const el of pool) {
        const aria = String(el.getAttribute("aria-label") || "").trim();
        const txt = String(el.innerText || el.textContent || "").trim();
        const val = String(el.getAttribute("value") || "").trim();
        const icons = getIconNames(el);
        const combo = `${aria} ${txt} ${val}`;
        if (!combo && !icons.length) continue;
        if (
          isDriveOrCloudExport(combo) ||
          icons.some((ic) => ic === "drive" || ic === "add_to_drive" || ic === "slides")
        ) {
          continue;
        }
        let s = 0;
        if (icons.some((ic) => ic === "download" || ic === "file_download" || ic === "save_alt"))
          s += 300;
        if (/^download/i.test(val)) s += 300;
        if (/\u4e0b\u8f7d|download/i.test(combo)) s += 250;
        if (requestedExt) {
          const extWord = requestedExt.slice(1);
          if (new RegExp(`(^|[^a-z0-9])${extWord}([^a-z0-9]|$)`, "i").test(combo)) {
            s += 200;
          }
        }
        if (s > 0) {
          const clickTarget =
            (el.tagName && el.tagName.toLowerCase() === "gem-menu-item" && el.querySelector("button")) ||
            el;
          scored.push({ el: clickTarget, score: s });
        }
      }
      scored.sort((a, b) => b.score - a.score);
      return scored.length ? scored[0].el : null;
    };

    const triggerExportAndDownload = async (exportBtn, cardRoot, captured) => {
      const beforeItems = new Set(findOpenMenuItems(cardRoot));
      exportBtn.click();
      let dlItem = null;
      for (let i = 0; i < 16; i++) {
        if (captured.length > 0) return true;
        await sleepLocal(120);
        const items = findOpenMenuItems(cardRoot);
        dlItem = pickDownloadMenuItem(items, beforeItems);
        if (dlItem) break;
      }
      if (!dlItem) return false;
      dlItem.click();
      for (let i = 0; i < 30; i++) {
        if (captured.length > 0) return true;
        await sleepLocal(120);
      }
      return captured.length > 0;
    };

    const sidePanelSel = C.getContractSelector("artifact.sidePanel", true);
    let lastPageFetchErr = null;
    for (const { cand } of ranked.slice(0, 6)) {
      const fallbackName = cand.filename || strictName || softName || "artifact.bin";

      if (cand.directUrl) {
        const res = await fetchUrlBytes(cand.directUrl, fallbackName, null);
        if (res.ok) {
          return {
            ok: true,
            source: cand.kind,
            filename: res.filename,
            mimeType: res.mimeType,
            bytes: res.bytes.byteLength,
            base64: bytesToBase64(res.bytes),
          };
        }
        diag.attempts.push({ kind: cand.kind, filename: cand.filename, directUrlErr: res.error });
        if (res.code === "ARTIFACT_PAGE_FETCH_FAILED" && res.capturedUrl) {
          lastPageFetchErr = res;
        }
      }

      if (cand.downloadBtn || cand.exportBtn || cand.openBtn) {
        let captureOutcome = null;
        await runWithDownloadCapture(async ({ captured: cap, blobMap: blobs }) => {
          if (cand.downloadBtn) {
            cand.downloadBtn.click();
            for (let i = 0; i < 28; i++) {
              if (cap.length > 0) break;
              await sleepLocal(120);
            }
          }
          if (cap.length === 0 && cand.exportBtn) {
            await triggerExportAndDownload(cand.exportBtn, cand.el, cap);
          }
          if (cap.length === 0 && cand.openBtn) {
            const prevPanels = new Set(C.queryAllDeep(d, sidePanelSel));
            cand.openBtn.click();
            for (let i = 0; i < 24; i++) {
              if (cap.length > 0) break;
              await sleepLocal(140);
              const searchRoots = [cand.el];
              for (const p of C.queryAllDeep(d, sidePanelSel)) {
                if (!prevPanels.has(p) && !searchRoots.includes(p)) searchRoots.push(p);
              }
              let foundDl = null;
              let foundExp = null;
              let foundRoot = cand.el;
              for (const r of searchRoots) {
                const btns = C.queryAllDeep(r, "button, [role='button']");
                foundDl = btns.find((b) => isDownloadButton(b, true)) || null;
                foundExp = btns.find((b) => isExportButton(b, true)) || null;
                if (foundDl || foundExp) {
                  foundRoot = r;
                  break;
                }
              }
              if (foundDl) {
                foundDl.click();
                for (let j = 0; j < 25; j++) {
                  if (cap.length > 0) break;
                  await sleepLocal(120);
                }
                break;
              }
              if (foundExp) {
                await triggerExportAndDownload(foundExp, foundRoot, cap);
                break;
              }
            }
          }
          if (cap.length > 0) {
            const hit = cap[cap.length - 1];
            captureOutcome = {
              hit,
              fetched: await fetchUrlBytes(hit.url, hit.filename || fallbackName, blobs),
            };
          }
        });

        if (captureOutcome && captureOutcome.fetched && captureOutcome.fetched.ok) {
          const f = captureOutcome.fetched;
          return {
            ok: true,
            source: `${cand.kind}:${captureOutcome.hit.via}`,
            filename: f.filename,
            mimeType: f.mimeType,
            bytes: f.bytes.byteLength,
            base64: bytesToBase64(f.bytes),
          };
        }
        if (captureOutcome && captureOutcome.fetched) {
          diag.attempts.push({
            kind: cand.kind,
            filename: cand.filename,
            via: captureOutcome.hit.via,
            err: captureOutcome.fetched.error,
          });
          if (
            captureOutcome.fetched.code === "ARTIFACT_PAGE_FETCH_FAILED" &&
            captureOutcome.fetched.capturedUrl
          ) {
            lastPageFetchErr = captureOutcome.fetched;
          }
        } else {
          diag.attempts.push({
            kind: cand.kind,
            filename: cand.filename,
            err: "clicked card/button but no download URL or blob was captured",
          });
        }
      }
    }

    if (lastPageFetchErr) return lastPageFetchErr;

    const last = resps.length ? resps[resps.length - 1] : null;
    if (last) {
      const blocks = C.queryAllDeep(last, "pre code, code-block");
      diag.codeBlockCount = blocks.length;
      if (blocks.length && !wantsBinary) {
        let chosen = blocks[blocks.length - 1];
        if (strictName) {
          const match = blocks.find((b) =>
            String(b.innerText || b.textContent || "").includes(strictName)
          );
          if (match) chosen = match;
        }
        const content = String(chosen.innerText || chosen.textContent || "").replace(/\r\n/g, "\n");
        if (content.trim()) {
          const encoded = new TextEncoder().encode(content);
          return {
            ok: true,
            source: "code_block",
            filename: strictName || softName || "snippet.txt",
            mimeType: "text/plain; charset=utf-8",
            bytes: encoded.byteLength,
            base64: bytesToBase64(encoded),
          };
        }
      }
    }

    const diagnostics = {
      respCount: diag.respCount, generatedFiles: diag.generatedFiles.length,
      generatedImages: diag.generatedImages.length, links: diag.links.length,
      canvasChips: diag.canvasChips.length, codeBlocks: diag.codeBlockCount, attempts: diag.attempts.length,
    };
    const summaryParts = Object.entries(diagnostics).map(([key, value]) => `${key}=${value}`);
    return {
      ok: false,
      code: "ARTIFACT_NOT_FOUND",
      error: `no downloadable artifact matched; DOM summary: ${summaryParts.join(", ")}`,
      diagnostics,
    };
  }

  function keepInMindButton(d) {
    const C = getContracts();
    const gotItRe = /^(?:Got it|\u77e5\u9053\u4e86|\u6211\u77e5\u9053\u4e86|\u6211\u77e5\u9053\u4e86\u3002|\u4e86\u89e3\u4e86)$/i;
    const learnMoreRe = /^(?:Learn more|\u4e86\u89e3\u8be6\u60c5|\u77ad\u89e3\u8a73\u60c5)$/i;
    for (const btn of d.querySelectorAll('button, [role="button"]')) {
      if (!gotItRe.test(normalizeWS(btn.innerText || btn.getAttribute("aria-label")))) continue;
      if (!isClickableEl(btn) || !C.isVisibleEl(btn) || C.isInsideMessage(btn, true) ||
          btn.closest(`${OUTSIDE_CHAT}, a, [role="textbox"], [contenteditable="true"], [role="menu"]`)) continue;
      let card = btn.parentElement;
      for (let depth = 0; card && depth < 7; depth++, card = card.parentElement) {
        if (card.matches('main, body, html, [role="main"]') || card.querySelector('user-query, model-response, input, textarea, iframe, [role="textbox"], [contenteditable="true"]')) break;
        const text = normalizeWS(card.innerText);
        if (text.length > 1200) break;
        if ((/\bKeep in mind\b/i.test(text) && /Gemini is AI and can make mistakes/i.test(text) && /Privacy Notice/i.test(text)) ||
            (/\u8bf7\u6ce8\u610f|\u8acb\u6ce8\u610f|\u8bf7\u7262\u8bb0|\u8acb\u8a18\u4f4f/.test(text) && /Gemini.*(?:\u53ef\u80fd\u4f1a\u51fa\u9519|\u53ef\u80fd\u6703\u51fa\u932f|\u53ef\u80fd\u4f1a\u72af\u9519|\u53ef\u80fd\u6703\u72af\u932f)/i.test(text) && /\u9690\u79c1\u58f0\u660e|\u96b1\u79c1\u6b0a\u8072\u660e/.test(text))) return btn;
        if (card.matches(DIALOG)) {
          // Benign Gemini informational modal ("Got it" + optional "Learn more", no permissions/login/captcha/quota).
          const btns = [...card.querySelectorAll('button, [role="button"]')].filter((b) => C.isVisibleEl(b));
          const allBenignButtons = btns.length >= 1 && btns.length <= 2 && btns.every((b) => {
            const lbl = normalizeWS(b.innerText || b.getAttribute("aria-label"));
            return gotItRe.test(lbl) || learnMoreRe.test(lbl);
          });
          if (allBenignButtons && text.length <= 600 && !QUOTA_RE.test(text) &&
              !/\b(?:sign in|log in|captcha|verify|permission|allow|agree|accept)\b|\u767b\u5f55|\u767b\u5165|\u6388\u6743|\u6743\u9650|\u6b0a\u9650|\u540c\u610f/i.test(text)) {
            return btn;
          }
          break;
        }
      }
    }
    return null;
  }

  function taskControls(d) {
    const C = getContracts();
    const excluded = `header, ${OUTSIDE_CHAT}, ${DIALOG}, [role="textbox"], [contenteditable="true"], ${C.getContractSelector("upload.preview")}`;
    const controls = [...d.querySelectorAll('button, [role="tab"], [role="radio"], [role="button"]')]
      .filter((e) => !e.closest(excluded) && !C.isInsideMessage(e, true) && C.isVisibleEl(e));
    const taskLabel = /^(?:Tasks?(?: mode)?|\u4efb[\u52a1\u52d9](?:\u6a21\u5f0f)?)$/i;
    const chatLabel = /^(?:Chat(?: mode)?|(?:\u804a\u5929|\u5bf9\u8bdd|\u5c0d\u8a71)(?:\u6a21\u5f0f)?)$/i;
    const label = (e) => {
      const text = normalizeWS(e.innerText);
      return taskLabel.test(text) || chatLabel.test(text) ? text : normalizeWS(e.getAttribute("aria-label"));
    };
    const chosen = (e) => ["aria-pressed", "aria-selected", "aria-checked"].some((k) => e?.getAttribute(k) === "true") ||
      e?.getAttribute("data-state") === "active" || /(?:^|\s)(?:active|selected|is-active|mat-button-toggle-checked)(?:\s|$)/.test(e?.className || "");
    const task = controls.find((e) => taskLabel.test(label(e)));
    const chat = controls.find((e) => chatLabel.test(label(e)));
    return { task, chatSelected: chosen(chat), taskSelected: chosen(task) };
  }

  function hasProtectedDraft(box) {
    const text = normalizeLines(getBoxText(box));
    return Boolean(text && (!isProbeDraft(text) || !(box.isContentEditable || box.matches('textarea, input'))));
  }

  function editorBlocked(box) {
    return box.closest('[inert], [aria-disabled="true"], [aria-readonly="true"], fieldset[disabled]');
  }

  function prepareNeon(protectDraft = false) {
    const C = getContracts();
    const loc = getLoc();
    const d = getDoc();
    const win = getWin();
    const path = loc.pathname || "";
    if (needsHumanVerification(d)) {
      return { captcha: true, path };
    }

    const box = findTextbox(d);
    if (isGeminiLandingPage(d, box)) return { errorCode: "GEMINI_LANDING_PAGE", path };
    const signedOut = isSignedOutPage(d, box);
    if (signedOut) return { signedOut: true, path };
    if (extractChromeQuotaInfo(d).quotaExhausted) return { quotaExhausted: true, path };
    if (protectDraft && hasProtectedDraft(box)) {
      quillMount = null;
      return { errorCode: 'EDITOR_DRAFT_RETAINED', path };
    }
    const notice = keepInMindButton(d);
    if (notice) {
      const clickedNotice = !dismissedNotices.has(notice);
      if (clickedNotice) {
        dismissedNotices.add(notice);
        notice.click();
      }
      return { path, clickedNotice, isNeon: false, isTaskMode: false, errorCode: "GEMINI_NOTICE_PENDING" };
    }
    const lbl = getBoxLabel(box);

    const controls = taskControls(d);
    const taskBtn = controls.task;
    const inExistingConv = /\/app\/[a-zA-Z0-9_-]{8,}/.test(path);
    const isTaskModeNow = !controls.chatSelected && (inExistingConv || TASK_LABEL_RE.test(lbl) || controls.taskSelected);
    let clickedTask = false;
    if (taskBtn && isClickableEl(taskBtn) && !isTaskModeNow) {
      if (protectDraft && !inExistingConv && box?.matches('.ql-editor') && box.isContentEditable &&
          (d.visibilityState === 'hidden' || chatMount?.box === box)) {
        quillMount = null;
        const pending = {path,quillPending:true,isTaskMode:false,isNeon:false};
        if (d.visibilityState !== 'hidden' || d.readyState !== 'complete' || editorBlocked(box) ||
            box.closest('[aria-busy="true"]') || composerBlock(d,box) || uploads.size || uploadSnapshot(d).cards.length) return pending;
        const motion = composerTransitions(box);
        if (motion.length) {
          const now = Date.now();
          if (chatMount?.box !== box || chatMount.task !== taskBtn) {
            chatMount = {box,task:taskBtn,since:now,motion:new Map(motion.map(a=>[a,a.currentTime]))};
          } else if (now - chatMount.since >= 500) {
            try { pending.settledAnimations = settleTransitions(box,chatMount.motion); }
            catch (_) { return {errorCode:'EDITOR_CHANGED',path}; }
            chatMount.since = now;
            chatMount.motion = new Map(composerTransitions(box).map(a=>[a,a.currentTime]));
          }
          return pending;
        }
      }
      chatMount = null;
      taskBtn.click();
      clickedTask = true;
    }

    const finalLbl = clickedTask ? getBoxLabel(findTextbox(d) || box) : lbl;
    // Wait until the Task Mode composer finishes mounting (placeholder leaves default Chat copy)
    // before declaring prepareNeon ready, so immediate file uploads are not dropped mid-transition.
    const isDefaultChatLbl = /Ask\s+Gemini|\u95ee\u95ee\s*Gemini|\u5411\s*Gemini\s*\u63d0\u95ee/i.test(finalLbl);
    const updated = clickedTask ? taskControls(d) : controls;
    if (box && updated.taskSelected && !updated.chatSelected && !clickedTask) {
      if (!taskMounts.has(box)) taskMounts.set(box,Date.now());
    } else if (box) taskMounts.delete(box);
    const stableTask = box && taskMounts.has(box) && Date.now() - taskMounts.get(box) >= 3000 &&
      !box.closest('[aria-busy="true"]') && d.readyState === 'complete' && !needsHumanVerification(d);
    const isTaskMode = !updated.chatSelected && (inExistingConv || TASK_LABEL_RE.test(finalLbl) || (updated.taskSelected && (!isDefaultChatLbl || stableTask)));
    const findNeonMenuOption = () => {
      const menuSel =
        '.cdk-overlay-container [role="menuitem"], .cdk-overlay-container [role="menuitemradio"], .cdk-overlay-container [role="option"], .cdk-overlay-container button, [role="menu"] [role="menuitem"], [role="menu"] [role="menuitemradio"], [role="listbox"] [role="option"], button.mat-mdc-menu-item';
      const items = C.queryAllDeep(d, menuSel, { maxDepth: 6, maxNodes: 250 });
      return (
        items.find((el) => {
          if (!el || C.isInsideMessage(el)) return false;
          if (el.disabled || String(el.getAttribute && el.getAttribute("aria-disabled")) === "true") {
            return false;
          }
          const txt = String(el.innerText || el.textContent || "").replace(/\s+/g, " ").trim();
          const aria = String((el.getAttribute && el.getAttribute("aria-label")) || "").trim();
          return /(?:\bNeon\b|\u6c16)/i.test(txt) || /(?:\bNeon\b|\u6c16)/i.test(aria);
        }) || null
      );
    };

    const readMode = () => {
      const btn = C.findModeButton(d);
      const txt = btn
        ? (typeof C.getModeLabel === "function"
            ? C.getModeLabel(btn)
            : (btn.innerText || btn.getAttribute("aria-label") || btn.textContent || "").trim())
        : "";
      return { btn, txt };
    };

    let { btn: modeBtn, txt: modeText } = readMode();
    let isNeon = /(?:Neon|\u6c16)/i.test(modeText);
    let clickedModeSwitcher = false;
    let clickedNeonOption = false;

    // If Tasks mode defaulted or drifted to a non-Neon model (e.g. Hydrogen/Carbon),
    // including inside an existing conversation where the per-turn model switcher is still
    // interactive, open the mode picker and select Neon explicitly; still enforce the hard
    // Neon gate afterward.
    if (isTaskMode && !isNeon) {
      let neonOpt = findNeonMenuOption();
      if (neonOpt && typeof neonOpt.click === "function") {
        neonOpt.click();
        clickedNeonOption = true;
      } else if (modeBtn) {
        const trigger =
          (typeof modeBtn.matches === "function" && modeBtn.matches('button, [role="button"]')
            ? modeBtn
            : C.queryAllDeep(modeBtn, 'button, [role="button"]', { maxDepth: 4, maxNodes: 40 })[0]) ||
          modeBtn;
        const triggerDisabled = Boolean(
          trigger &&
            (trigger.disabled ||
              (trigger.getAttribute && trigger.getAttribute("aria-disabled") === "true"))
        );
        if (trigger && !triggerDisabled && typeof trigger.click === "function") {
          trigger.click();
          clickedModeSwitcher = true;
          neonOpt = findNeonMenuOption();
          if (neonOpt && typeof neonOpt.click === "function") {
            neonOpt.click();
            clickedNeonOption = true;
          }
        }
      }
      if (clickedNeonOption || clickedModeSwitcher) {
        const next = readMode();
        modeBtn = next.btn;
        modeText = next.txt;
        isNeon = /(?:Neon|\u6c16)/i.test(modeText);
      }
    }

    const { quotaExhausted } = extractChromeQuotaInfo(d);
    let modeDiag = null;
    if (!modeText) {
      try {
        const rawSwitchers = C.queryAllContract("mode.switcher", d, { collectAllFallback: true }).slice(0, 4);
        const composerBtns = [];
        try {
          let anc = box && box.parentElement;
          for (let dep = 0; anc && dep < 6; dep++, anc = anc.parentElement) {
            if (anc.matches && anc.matches('body, html, main, [role="main"]')) break;
            const btns = anc.querySelectorAll ? [...anc.querySelectorAll('button, [role="button"], [role="combobox"], [aria-haspopup]')] : [];
            if (btns.length >= 2) {
              for (const b of btns.slice(0, 10)) {
                composerBtns.push({
                  tag: String(b.tagName || "").toLowerCase(),
                  text: String(b.textContent || "").replace(/\s+/g, " ").trim().slice(0, 36),
                  aria: String((b.getAttribute && b.getAttribute("aria-label")) || "").trim().slice(0, 36),
                  vis: C.isVisibleEl(b),
                });
              }
              break;
            }
          }
        } catch (_) {}
        modeDiag = {
          innerWidth: win && typeof win.innerWidth === "number" ? win.innerWidth : null,
          innerHeight: win && typeof win.innerHeight === "number" ? win.innerHeight : null,
          switcherCount: rawSwitchers.length,
          switchers: rawSwitchers.map((sw) => ({
            tag: String(sw.tagName || "").toLowerCase(),
            inHeader: Boolean(sw.closest && sw.closest("header")),
            hasText: Boolean(sw.textContent?.trim()),
            hasLabel: Boolean(sw.getAttribute("aria-label")),
            text: String(sw.textContent || "").replace(/\s+/g, " ").trim().slice(0, 48),
            aria: String((sw.getAttribute && sw.getAttribute("aria-label")) || "").trim().slice(0, 48),
          })),
          composerButtons: composerBtns,
        };
      } catch (_) {}
    }

    let quillPending = false, settledAnimations = 0;
    if (protectDraft && !inExistingConv && box?.matches('.ql-editor') && box.isContentEditable &&
        d.visibilityState === 'hidden' && isTaskMode && isNeon && !clickedTask && !clickedModeSwitcher && !clickedNeonOption &&
        !uploads.size && !uploadSnapshot(d).cards.length) {
      const root = C.composerRoot(box);
      const now = Date.now();
      if (d.readyState !== 'complete' || editorBlocked(box) || box.closest('[aria-busy="true"]') || composerBlock(d,box)) {
        quillMount = null;
      } else if (quillMount?.box !== box || quillMount.root !== root || quillMount.mode !== modeBtn) {
        quillMount = {box,root,mode:modeBtn,since:now,motion:new Map(composerTransitions(box).map(a => [a,a.currentTime]))};
      } else if (now - quillMount.since >= 500 && quillMount.motion.size) {
        try { settledAnimations = settleTransitions(box, quillMount.motion); }
        catch (_) { quillMount = null; return {errorCode:'EDITOR_CHANGED',path}; }
        quillMount.motion.clear();
      }
      quillPending = !quillMount || now - quillMount.since < 3000 || settledAnimations > 0;
    } else if (protectDraft) quillMount = null;
    const winRt = getRuntime(win) || Object.create(null);
    return {
      quillPending, settledAnimations,
      layout: composerLayout(findTextbox(d)),
      quillStart:!inExistingConv && Boolean(box?.matches('.ql-editor')) && d.visibilityState === 'hidden',
      captcha: false,
      signedOut,
      path,
      hookInstalled: Boolean(winRt.hookInstalled),
      realVis:
        typeof winRt.realVisibilityState === "function"
          ? winRt.realVisibilityState()
          : "no_hook",
      spoofedVis: d.visibilityState,
      lbl: finalLbl,
      isTaskMode,
      clickedTask,
      clickedModeSwitcher,
      clickedNeonOption,
      mode: modeText,
      isNeon,
      errorCode: modeText ? (isTaskMode && isNeon ? "" : "NOT_NEON_TASK_MODE") : "MODE_SWITCHER_MISSING",
      ...(modeDiag ? { modeDiag } : {}),
      quotaExhausted,
      rafStats: winRt.stats || null,
    };
  }

  async function uploadInject(fname, mtype, rawB64) {
    const C = getContracts();
    const d = getDoc();
    const fail = (code) => ({ ok: false, code, reason: code });
    if (needsHumanVerification(d)) return fail("GEMINI_CAPTCHA");
    if (!fname || !rawB64) return fail("UPLOAD_INJECT_FAILED");
    const existing = uploads.get(fname);
    if (existing) {
      const { beforePreviewCount, beforeImgCount } = existing;
      const status = uploadCheck("", fname, beforePreviewCount, beforeImgCount);
      if (status.rejected || status.code === "UPLOAD_PREVIEW_LOST") return fail(status.code);
      return { ok: true, method: "already_injected", beforePreviewCount, beforeImgCount };
    }
    const findInput = () => {
      const root = uploadRoot(d);
      if (!root) return null;
      const inputs = C.queryAllDeep(root, 'input[type="file"]').filter(el => !C.isInsideMessage(el) && !el.disabled);
      const allowed = (el) => {
        const accept = String(el.getAttribute('accept') || '').trim().toLowerCase();
        return !accept || accept.split(',').some(t => {
          const token = t.trim();
          return token === '*/*' || token === '*' || token === mtype || (token.endsWith('/*') && mtype.startsWith(token.slice(0,-1))) ||
            (token.startsWith('.') && fname.toLowerCase().endsWith(token));
        });
      };
      const compatible = inputs.filter(allowed);
      const primary = inputs.filter(el => el.closest('images-files-uploader') && !el.hasAttribute?.('capture'));
      const multiType = primary.find(el => el.multiple && !String(el.getAttribute('accept') || '').split(',').every(t => t.trim().startsWith('image/')));
      return primary.find(allowed) || compatible.find(el => el.multiple && !el.hasAttribute?.('capture')) || compatible[0] || multiType || null;
    };

    let input = findInput();
    if (!input) {
      const uploadBtnRe =
        /Upload|Add (?:photos and )?file|Attach|\u4e0a\u4f20\u548c\u5de5\u5177|\u6253\u5f00\u4e0a\u4f20(?:\u6587\u4ef6)?\u83dc\u5355|\u6dfb\u52a0(?:\u7167\u7247\u548c)?\u6587\u4ef6|\u4e0a\u4f20\u6587\u4ef6|\u9644\u52a0\u6587\u4ef6|\u9644\u4ef6|^\u4e0a\u4f20$/i;
      const matchesUploadTrigger = (e) => {
        if (C.isInsideMessage(e) || !isClickableEl(e) || e.closest(C.getContractSelector("upload.preview"))) return false;
        const label = [
          e.innerText || "",
          e.getAttribute("aria-label") || "",
          e.getAttribute("title") || "",
        ]
          .join(" ")
          .trim();
        return uploadBtnRe.test(label) && !/\b(?:cancel|stop|remove|delete)\b|\u53d6\u6d88|\u505c\u6b62|\u79fb\u9664|\u5220\u9664/i.test(label);
      };
      const menuBtn = C.queryAllDeep(uploadRoot(d), 'button, [role="button"]').find(matchesUploadTrigger);
      if (menuBtn && !findTextbox(d)) {
        menuBtn.click();
        await sleepLocal(600);
      }
      input = findInput();
    }

    const box = findTextbox(d);
    if (needsHumanVerification(d)) return fail("GEMINI_CAPTCHA");
    if (!input && !box) return fail("FILE_INPUT_NOT_FOUND");
    const before = uploadSnapshot(d, fname);
    const counts = { beforePreviewCount: before.previewCount, beforeImgCount: before.imgCount };
    const useDrop = !input && box?.matches('[data-lexical-editor]') && typeof DragEvent === 'function';
    const record = {
      ...counts, cards: new Set(before.cards), matches: before.cards.filter((node) => matchesPreview(node, fname)).length,
      injected: false, seen: false, confirmed: false, method: input ? "fileInput" : useDrop ? 'textbox_drop' : 'textbox_paste',
    };
    try {
      const bin = atob(rawB64);
      const bytes = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
      const file = new File([bytes], fname, { type: mtype });
      const dt = new DataTransfer();
      dt.items.add(file);
      const fileEntered = (files) => files?.length === 1 && files[0].name === file.name &&
        files[0].size === file.size && files[0].type === file.type && files[0].lastModified === file.lastModified;
      if (input) {
        input.files = dt.files;
        if (!fileEntered(input.files)) return fail("UPLOAD_INJECT_FAILED");
        record.injected = true;
        uploads.set(fname, record);
        input.dispatchEvent(new Event("input", { bubbles: true }));
        input.dispatchEvent(new Event("change", { bubbles: true }));
      } else if (useDrop) {
        const event = new DragEvent('drop', { bubbles:true, composed:true, cancelable:true, dataTransfer:dt });
        if (!fileEntered(event.dataTransfer?.files)) return fail('UPLOAD_INJECT_FAILED');
        uploads.set(fname, record);
        record.injected = !box.dispatchEvent(event) || event.defaultPrevented === true;
      } else {
        box.focus();
        const ev = new ClipboardEvent("paste", { bubbles: true, composed: true, cancelable: true, clipboardData: dt });
        if (!fileEntered(ev.clipboardData?.files)) return fail("UPLOAD_INJECT_FAILED");
        uploads.set(fname, record);
        // A delayed paste must not be followed by a second upload via drop.
        record.injected = !box.dispatchEvent(ev) || ev.defaultPrevented === true;
      }
      return { ok: true, method: record.method, bytes: bytes.length, ...counts };
    } catch (_) {
      return fail(uploads.has(fname) ? 'UPLOAD_UNKNOWN' : 'UPLOAD_INJECT_FAILED');
    }
  }

  function uploadStatus(snapshot) {
    const C = getContracts();
    const { root, cards } = snapshot;
    const visible = (el) => C.isVisibleEl(el) && !C.isInsideMessage(el) && !el.closest(`${OUTSIDE_CHAT}, [role="textbox"], [contenteditable="true"]`);
    const status = C.queryAllDeep(root, '[role="status"], [role="alert"], .upload-status, .upload-error').filter(visible);
    const labels = status.flatMap(previewLabels);
    for (const card of cards) {
      const parts = previewLabels(card);
      const names = new Set();
      const matchedUploads = [];
      for (const name of uploads.keys()) {
        if (!matchesPreview(card, name)) continue;
        names.add(name);
        const dot = name.lastIndexOf('.');
        const stem = dot > 0 ? name.slice(0, dot) : "";
        if (dot > 0) {
          names.add(stem);
        }
        matchedUploads.push([name, stem]);
      }
      labels.push(...parts.filter(s =>
        !names.has(s) &&
        !names.has(previewName(s)) &&
        !matchedUploads.some(([name, stem]) => matchesTruncatedName(s, name, stem))
      ));
    }
    const loading = labels.some((s) => /^(?:(?:loading|uploading|processing|preparing|scanning)(?:\s+(?:attachment|image|audio|file)s?)?\b|(?:\u6587\u4ef6|\u9644\u4ef6)?(?:\u6b63\u5728(?:\u52a0\u8f7d|\u4e0a\u4f20|\u5904\u7406|\u51c6\u5907|\u626b\u63cf)|(?:\u52a0\u8f7d|\u5904\u7406|\u4e0a\u4f20)\u4e2d))/i.test(s) && !/\.[a-z0-9]{1,8}$/i.test(s)) ||
      C.queryAllDeep(root, 'mat-progress-spinner, mat-progress-bar, [role="progressbar"], [aria-busy="true"], [data-state="processing"], [data-state="uploading"]').some(visible);
    const alerts = [...getDoc().querySelectorAll('[role="alert"], simple-snack-bar, .mat-mdc-snack-bar-label')]
      .filter(visible).map((el) => el.innerText || "");
    const rejected = [...labels, ...alerts].some((s) => /upload failed|failed to upload|unable to upload|couldn['\u2019]t upload|cannot upload|unsupported|not supported|too large|upload error|^error\b|rejected|\u4e0a\u4f20(?:\u6587\u4ef6)?(?:\u5931\u8d25|\u51fa\u9519)|\u65e0\u6cd5\u4e0a\u4f20|\u4e0d\u652f\u6301|\u6587\u4ef6[\u8fc7\u592a]\u5927|\u62d2\u7edd\u4e0a\u4f20/i.test(s)) ||
      C.queryAllDeep(root, '.upload-error, [data-state="error"], [data-state="rejected"]').some(visible);
    return { loading, rejected };
  }

  function uploadOverlays(d) {
    const C = getContracts();
    return [...d.querySelectorAll(`${DIALOG}, [aria-modal="true"], .cdk-overlay-pane, [role="menu"]`)]
      .filter(el => !C.isInsideMessage(el, true)).slice(0, 5).map(el => {
        const text = normalizeWS(el.textContent);
        const buttons = [...el.querySelectorAll('button')];
        const actions = buttons.slice(0, 5).map(btn => {
          const label = normalizeWS(btn.innerText || btn.textContent || btn.getAttribute('aria-label'));
          return /^(?:cancel|close|dismiss|ok|continue|allow|agree|I agree|I understand|accept|got it|next|upload|upload files?|confirm|learn more|turn on|not now|\u53d6\u6d88|\u5173\u95ed|\u786e\u5b9a|\u7ee7\u7eed|\u5141\u8bb8|\u540c\u610f|\u6211\u77e5\u9053\u4e86|\u77e5\u9053\u4e86|\u4e0a\u4f20|\u4e0a\u4f20\u6587\u4ef6|\u786e\u8ba4|\u4e86\u89e3\u8be6\u60c5|\u5f00\u542f|\u6682\u4e0d)$/i.test(label) ? label.toLowerCase() : 'other';
        });
        return {visible:C.isVisibleEl(el), hidden:Boolean(el.closest(OUTSIDE_CHAT)), modal:el.matches('[aria-modal="true"],dialog,[role="dialog"]'),
          notice:/Keep in mind|Privacy Notice|\u9690\u79c1\u58f0\u660e|\u8acb\u6ce8\u610f/i.test(text), rights:/copyright|rights|own the|permission|\u7248\u6743|\u6743\u9650|\u6743\u5229/i.test(text),
          terms:/terms|policy|agree|consent|\u540c\u610f|\u6761\u6b3e|\u653f\u7b56/i.test(text), activity:/activity|history|save.*chat|\u8bb0\u5f55|\u6d3b\u52a8/i.test(text),
          upload:/upload|file|\u4e0a\u4f20|\u6587\u4ef6/i.test(text), unsupported:/unsupported|not supported|\u4e0d\u652f\u6301/i.test(text),
          actions, buttons:buttons.length, textLength:text.length, opacity:getWin().getComputedStyle(el)?.opacity};
      });
  }

  function uploadCheck(targetStem, targetName, beforePreviewCount, beforeImgCount) {
    const d = getDoc();
    if (needsHumanVerification(d)) return { ready: false, reason: "GEMINI_CAPTCHA", code: "GEMINI_CAPTCHA" };
    const inert = Boolean(d.querySelector('[role="textbox"]')?.closest('[inert]'));
    if (!findTextbox(d) && uploadOverlays(d).some(el => !el.hidden && (el.visible || (inert && el.upload && el.buttons)))) {
      return {ready:false,code:"UPLOAD_DIALOG_BLOCKED",reason:"UPLOAD_DIALOG_BLOCKED"};
    }
    const snapshot = uploadSnapshot(d);
    const { cards, previewCount, imgCount } = snapshot;
    const { loading, rejected } = uploadStatus(snapshot);
    const record = uploads.get(targetName);
    const hits = cards.filter((node) => matchesPreview(node, targetName));
    const hasNameOrStem = hits.length > 0;
    const delta = Boolean(record && hits.length > record.matches && hits.some((node) => !record.cards.has(node)) &&
      cards.length > record.cards.size && (previewCount > record.beforePreviewCount || imgCount > record.beforeImgCount));
    if (delta) record.seen = true;
    const ready = delta && !loading && !rejected && hits.length === 1;
    if (record) record.confirmed = ready;
    const code = rejected ? "UPLOAD_REJECTED" : loading ? "UPLOAD_PROCESSING" : ready ? "" : hits.length > 1 ? "UPLOAD_TARGET_MISMATCH" :
      record?.seen ? "UPLOAD_PREVIEW_LOST" : record?.injected ? "UPLOAD_PREVIEW_PENDING" : "UPLOAD_INJECT_UNCONFIRMED";
    return {
      loading, ready, rejected, code, reason: code,
      injected: Boolean(record?.injected || delta),
      previewDelta: delta,
      hasNameOrStem,
      hasStem: hasNameOrStem,
      previewCount,
      beforePreviewCount: beforePreviewCount || 0,
      imgCount,
      beforeImgCount: beforeImgCount || 0,
      chips: cards.map((node) => hits.includes(node) ? "target" : "other"),
      alerts: rejected ? ["UPLOAD_FAILED"] : [],
    };
  }

  function verifyUploads(names) {
    const d = getDoc();
    if (needsHumanVerification(d)) return { ok: false, code: "GEMINI_CAPTCHA" };
    const snapshot = uploadSnapshot(d);
    if (!Array.isArray(names) || new Set(names).size !== names.length) return { ok: false, code: "UPLOAD_TARGET_MISMATCH" };
    if (!names.length && !snapshot.cards.length && !uploads.size) return { ok: true, code: "" };
    const { loading, rejected } = uploadStatus(snapshot);
    if (rejected || loading) return { ok: false, code: rejected ? "UPLOAD_REJECTED" : "UPLOAD_PROCESSING" };
    const matched = new Set();
    for (const name of names) {
      const record = uploads.get(name);
      const hits = snapshot.cards.filter((node) => matchesPreview(node, name));
      if (!record?.confirmed || !hits.length || record.cards.has(hits[0])) return { ok: false, code: "UPLOAD_PREVIEW_LOST" };
      if (hits.length !== 1 || matched.has(hits[0])) return { ok: false, code: "UPLOAD_TARGET_MISMATCH" };
      matched.add(hits[0]);
    }
    if (matched.size !== snapshot.cards.length || matched.size !== uploads.size) return { ok: false, code: "UPLOAD_TARGET_MISMATCH" };
    return { ok: true, code: "" };
  }

  function composerBlock(d, box) {
    if (needsHumanVerification(d)) return "GEMINI_CAPTCHA";
    if (/accounts\.google\.com/i.test(getLoc().hostname || "") || (!box && hasSignInControl(d))) return "GEMINI_LOGIN_REQUIRED";
    if (isGeminiLandingPage(d, box)) return "GEMINI_LANDING_PAGE";
    if (extractChromeQuotaInfo(d).quotaExhausted) return "QUOTA_EXHAUSTED";
    if (keepInMindButton(d)) return "GEMINI_NOTICE_PENDING";
    const lastUser = queryUserQueries(d).at(-1);
    const lastResp = queryModelResponses(d).at(-1);
    const signals = generationSignals(d, lastUser && (!lastResp || !follows(lastResp, lastUser)) ? null : lastResp);
    if (signals.waiting) return "GEMINI_NEED_INPUT";
    if (signals.thinking) return "WORKER_BUSY";
    if (!box || box.disabled || box.readOnly || box.getAttribute("aria-disabled") === "true") return "NO_TEXTBOX";
    return "";
  }

  function sendGate(initialMode = null, protectDraft = false) {
    const C = getContracts();
    const d = getDoc();
    const path = getLoc().pathname || "";
    const box = findTextbox(d);
    const code = composerBlock(d, box);
    const hasAttachmentChip = uploadSnapshot(d).cards.length > 0;
    if (code) return { ok: false, code, reason: code, hasAttachmentChip: hasAttachmentChip || uploads.size > 0 };
    if (protectDraft && hasProtectedDraft(box)) return { ok: false, code: 'EDITOR_DRAFT_RETAINED', uqCount: queryUserQueries(d).length };
    const lbl = getBoxLabel(box);
    const { taskSelected: activeTaskToggle, chatSelected } = taskControls(d);
    if (chatSelected) return { ok: false, code: "NOT_NEON_TASK_MODE", reason: "Chat is selected" };

    let modeBtn = C.findModeButton(d);
    // Expanded Lexical composers can hide the model picker. Only the original,
    // still-mounted picker with a live Neon label can attest the selection.
    if (!modeBtn && initialMode && box.matches('[data-lexical-editor]') && initialMode.isConnected &&
        !initialMode.closest(`${DIALOG}, ${OUTSIDE_CHAT}, [role="menu"], [role="listbox"]`) &&
        !C.isInsideMessage(initialMode) && !box.contains(initialMode) &&
        /^(?:Gemini\s*)?Neon$/i.test(C.getModeLabel(initialMode))) modeBtn = initialMode;
    const modeText = modeBtn
      ? (typeof C.getModeLabel === "function"
          ? C.getModeLabel(modeBtn)
          : (modeBtn.innerText || modeBtn.getAttribute("aria-label") || modeBtn.textContent || "").trim())
      : "";
    const isNeon = /(?:Neon|\u6c16)/i.test(modeText);

    const isTaskMode =
      TASK_LABEL_RE.test(lbl) || activeTaskToggle || (hasAttachmentChip && isNeon);
    const inExistingConv = /\/app\/[a-zA-Z0-9_-]{8,}/.test(path);
    if (!modeText) {
      return {
        ok: false,
        code: "MODE_SWITCHER_MISSING",
        reason: "refused send: mode switcher not rendered yet",
        transient: true,
        hasAttachmentChip: hasAttachmentChip || uploads.size > 0,
      };
    }
    if (!inExistingConv && (!isTaskMode || !isNeon)) {
      return {
        ok: false,
        code: "NOT_NEON_TASK_MODE",
        reason: `refused send: isTaskMode=${isTaskMode}, isNeon=${isNeon}`,
      };
    }
    if (!isNeon) {
      return {
        ok: false,
        code: "NOT_NEON_MODEL",
        reason: "refused send: model is not Neon",
      };
    }

    const resps = queryModelResponses(d);
    const lastResp = resps.length ? resps[resps.length - 1] : null;
    const { message, fallback } = responseContent(lastResp);

    return {
      ok: true,
      modeText,
      lbl,
      uqCount: queryUserQueries(d).length,
      respCount: resps.length,
      msgText: message || fallback,
    };
  }

  async function sendPrompt(rawPrompt, head, tail, beforeUqCount, deadlineUnixMs = 0, names = [], requireMode = false, selfDraft = false) {
    const C = getContracts();
    const d = getDoc();
    const win = getWin();
    const loc = getLoc();
    const fail = (code, diag = {}) => ({ ok: false, code, reason: code, ...diag });
    const expired = () => deadlineUnixMs > 0 && Date.now() >= deadlineUnixMs;
    const expected = normalizeLines(rawPrompt);
    if (expired()) return fail("EXT_TIMEOUT");
    if (!expected.trim()) return fail("EMPTY_PROMPT");
    let box = findTextbox(d);
    const blocked = composerBlock(d, box);
    if (blocked) return fail(blocked);
    if (currentTurn && !currentTurn.user) return fail("SUBMIT_UNKNOWN", { triggered: true });
    const initialUser = queryUserQueries(d).at(-1);
    const initialMode = C.findModeButton(d);
    const initialPath = loc.pathname;
    const normalizeBox = (s) => normalizeLines(s).replace(/[\u200b\u200c\u200d\ufeff]/g, "").replace(/\u00a0/g, " ");
    const expectedNorm = normalizeBox(expected);
    const checkBox = () => {
      if (!box) return false;
      const actual = normalizeLines(getBoxText(box));
      if (actual === expected) return true;
      const actualNorm = normalizeBox(actual);
      return actualNorm.length === expectedNorm.length && actualNorm === expectedNorm;
    };
    const reuseSelfDraft = Boolean(selfDraft && checkBox());
    if (requireMode) {
      const gate = sendGate();
      if (!gate.ok && !(reuseSelfDraft && gate.code === 'EDITOR_DRAFT_RETAINED')) return fail(gate.code);
      if (gate.uqCount !== beforeUqCount) return fail('TURN_CHANGED');
    }

    if (!reuseSelfDraft && hasProtectedDraft(box)) return fail('EDITOR_DRAFT_RETAINED', {boxLen:getBoxText(box).length});
    if (editorBlocked(box)) return fail('NO_TEXTBOX');
    if (typeof box.focus === "function") box.focus();
    if (findTextbox(d) !== box || editorBlocked(box) || loc.pathname !== initialPath) return fail('EDITOR_CHANGED');
    const notifyInput = (editor) => editor.dispatchEvent(new InputEvent("input", {
      bubbles: true, composed: true, inputType: "insertReplacementText", data: null,
    }));
    let method = reuseSelfDraft ? "selfDraft" : "execCommand";
    const formField = box.matches("textarea, input");
    const initialText = normalizeLines(getBoxText(box));
    lastEdit = { method, contentEditable: Boolean(box.isContentEditable), editor: box.tagName, expectedLength: expected.length, initialLength: initialText.length };
    if (!reuseSelfDraft && hasProtectedDraft(box)) return fail('EDITOR_DRAFT_RETAINED', {edit:lastEdit, boxLen:initialText.length});
    if (!reuseSelfDraft && box.isContentEditable && initialText) {
      const sel = win.getSelection?.();
      if (!sel || d.activeElement !== box) return fail("EDITOR_NOT_FOCUSED", { edit: lastEdit });
      const selectDraft = () => {
        const walker = d.createTreeWalker?.(box, 4);
        let first, last;
        for (let n = walker?.nextNode(); n; n = walker.nextNode()) {
          if (!n.length) continue;
          first ||= n;
          last = n;
        }
        if (first && last && sel.setBaseAndExtent) sel.setBaseAndExtent(first, 0, last, last.length);
        else sel.selectAllChildren(box);
        return box.contains(sel.anchorNode) && box.contains(sel.focusNode) && !sel.isCollapsed;
      };
      if (!selectDraft()) return fail("EDITOR_SELECTION_FAILED", { edit: lastEdit });
      await editorDelay(120);
      if (!box.contains(sel.anchorNode) || !box.contains(sel.focusNode) || sel.isCollapsed) return fail("EDITOR_SELECTION_FAILED", { edit: lastEdit });
      if (expired()) return fail("EXT_TIMEOUT");
      if (findTextbox(d) !== box || editorBlocked(box) || loc.pathname !== initialPath || d.activeElement !== box ||
          normalizeLines(getBoxText(box)) !== initialText) return fail("EDITOR_CHANGED", {edit:lastEdit});
      const handled = !box.dispatchEvent(new InputEvent('beforeinput', { bubbles:true, composed:true, cancelable:true, inputType:'deleteContentBackward' }));
      if (findTextbox(d) !== box || editorBlocked(box) || d.activeElement !== box) return fail('EDITOR_CHANGED', {edit:lastEdit});
      if (!handled && normalizeLines(getBoxText(box)) === initialText && selectDraft()) d.execCommand("delete", false, null);
      await editorDelay(350);
      if (expired()) return fail("EXT_TIMEOUT");
      if (findTextbox(d) !== box || editorBlocked(box) || loc.pathname !== initialPath) return fail('EDITOR_CHANGED', {edit:lastEdit});
      const block = composerBlock(d, box);
      if (block) return fail(block);
      if (queryUserQueries(d).at(-1) !== initialUser) return fail("TURN_CHANGED");
      if (normalizeLines(getBoxText(box)) === initialText && selectDraft() && d.activeElement === box && typeof sel.deleteFromDocument === 'function') {
        sel.deleteFromDocument();
        box.dispatchEvent(new InputEvent('input', {bubbles:true, composed:true, inputType:'deleteContentBackward'}));
        await editorDelay(400);
        if (expired()) return fail('EXT_TIMEOUT');
        if (findTextbox(d) !== box || queryUserQueries(d).at(-1) !== initialUser) return fail('EDITOR_CHANGED');
      }
      const left = getBoxText(box).length;
      if (left) return fail("EDITOR_DRAFT_RETAINED", { edit: lastEdit, boxLen: left });
      box.focus();
      if (findTextbox(d) !== box || editorBlocked(box) || getBoxText(box) || d.activeElement !== box) return fail('EDITOR_CHANGED', {edit:lastEdit});
    }
    let nativeInput = false;
    const observed = () => { nativeInput = true; };
    box.addEventListener("input", observed, true);
    try {
    if (reuseSelfDraft) {
      // Touch Quill's model at the end of the retained draft only when the probe space
      // actually enters the editor; never run an unconditional delete that could strip a char.
      const sel = win.getSelection?.();
      if (box.isContentEditable && sel && d.activeElement === box && typeof d.execCommand === 'function') {
        sel.selectAllChildren(box);
        sel.collapseToEnd();
        const beforeTouchLen = normalizeLines(getBoxText(box)).length;
        try {
          d.execCommand("insertText", false, " ");
          if (normalizeLines(getBoxText(box)).length > beforeTouchLen) {
            d.execCommand("delete", false, null);
          }
        } catch (_) {}
      }
      notifyInput(box);
    } else if (formField) {
        const setValue = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(box), "value")?.set;
        if (setValue) setValue.call(box, expected);
        else box.value = expected;
        method = "nativeValue";
        notifyInput(box);
      } else {
        // Quill can render an asynchronous paste without emitting an editor input event.
        // Use a single browser edit when the caret is provably inside the empty Quill editor.
        const selection = box.isContentEditable && box.matches('.ql-editor') ? win.getSelection?.() : null;
        if (selection && d.activeElement === box && !getBoxText(box) &&
            typeof selection.selectAllChildren === 'function' && typeof selection.collapseToEnd === 'function' &&
            (!selection.anchorNode || !selection.focusNode ||
              selection.anchorNode.isConnected === false || selection.focusNode.isConnected === false ||
              (box.contains(selection.anchorNode) && box.contains(selection.focusNode) && !selection.isCollapsed))) {
          try {
            selection.selectAllChildren(box);
            selection.collapseToEnd();
          } catch (_) {}
        }
        const nativeQuill = Boolean(selection?.isCollapsed && d.activeElement === box &&
          box.contains(selection.anchorNode) && box.contains(selection.focusNode) && !getBoxText(box) &&
          typeof d.execCommand === 'function');
        if (!nativeQuill && box.isContentEditable && typeof DataTransfer.prototype.setData === "function") {
          const dt = new DataTransfer();
          dt.setData("text/plain", expected);
          const event = new ClipboardEvent("paste", { bubbles: true, composed: true, cancelable: true, clipboardData: dt });
          if (!box.dispatchEvent(event) || event.defaultPrevented || nativeInput || getBoxText(box)) method = "paste";
        }
        if (method === "execCommand" && (!d.activeElement || d.activeElement === box || box.contains(d.activeElement))) {
          lastEdit.nativeQuill = nativeQuill;
          d.execCommand?.("insertText", false, expected);
        }
      }
    } catch (_) {
      // Re-read below; an editor may implement only the direct DOM path.
    }
    const originalBox = box;
    const immediate = normalizeLines(getBoxText(box));
    Object.assign(lastEdit, { method, immediateExact: immediate === expected, focus: d.activeElement === box });
    try {
      if (!nativeInput && method === "execCommand" && checkBox()) notifyInput(box);
      await editorDelay(method === 'paste' ? 550 : 250);
    } finally {
      originalBox.removeEventListener?.('input', observed, true);
      lastEdit.inputObserved = nativeInput;
    }
    box = findTextbox(d);
    lastEdit.settledExact = checkBox();
    if (!nativeInput && method === 'paste' && !expired() && box === originalBox && checkBox() &&
        box.matches('.ql-editor') && (names.length || initialText) && !composerBlock(d,box) &&
        queryUserQueries(d).at(-1) === initialUser) {
      notifyInput(box);
      lastEdit.notified = true;
      await editorDelay(350);
      box = findTextbox(d);
      if (!checkBox()) return fail('EDITOR_CHANGED', {edit:lastEdit, boxLen:getBoxText(box).length});
    }

    if (!checkBox()) {
      if (expired()) return fail("EXT_TIMEOUT");
      const block = composerBlock(d, box);
      if (block) return fail(block);
      if (queryUserQueries(d).at(-1) !== initialUser) return fail("TURN_CHANGED");
      const actual = normalizeLines(getBoxText(box));
      lastEdit.firstLength = actual.length;
      if (box !== originalBox || editorBlocked(box) || immediate !== actual || loc.pathname !== initialPath) {
        return fail('EDITOR_CHANGED', {edit:lastEdit, boxLen:actual.length});
      }
      const collapsed = expected.replace(/[ \t]+/g, ' ');
      if (nativeInput || method !== 'execCommand' || (actual && (lastEdit.nativeQuill || actual !== collapsed))) {
        return fail('INJECT_INCOMPLETE', { method, boxLen:lastEdit.firstLength, edit:lastEdit });
      }
      method = "domParagraphs";
      lastEdit.fallback = true;
      const tag = String(box.tagName || "").toUpperCase();
      if (tag === "TEXTAREA" || tag === "INPUT") {
        box.value = expected;
      } else {
        box.innerHTML = "";
        for (const line of expected.split("\n")) {
          const p = d.createElement("p");
          if (line.length === 0) p.appendChild(d.createElement("br"));
          else p.textContent = line;
          box.appendChild(p);
        }
      }
      notifyInput(box);
      await editorDelay(300);
      box = findTextbox(d);
    }

    // Wait for a stable editor across renders, including the mic-to-send swap.
    let sendBtn = null;
    let stableBox = checkBox() ? box : null;
    let previousButton = null;
    const quill = Boolean(box?.closest('.ql-editor, rich-textarea'));
    lastEdit.quill = quill;
    const motionRoot = quill && d.visibilityState === 'hidden' && box === originalBox && checkBox() ? C.composerRoot(box) : null;
    const motion = new Map(motionRoot ? composerTransitions(box).map(a => [a, a.currentTime]) : []);
    for (let waitTry = 0; waitTry < (quill ? 28 : 8); waitTry++) {
      await editorDelay(waitTry < 4 ? 150 : 400);
      if (expired()) return fail("EXT_TIMEOUT");
      box = findTextbox(d);
      const block = composerBlock(d, box);
      if (block && block !== "NO_TEXTBOX") return fail(block);
      if (motionRoot && d.visibilityState === 'hidden' && box === originalBox && C.composerRoot(box) === motionRoot) {
        for (const anim of composerTransitions(box)) {
          if (!motion.has(anim)) motion.set(anim, anim.currentTime);
        }
      }
      if ((waitTry === 3 || waitTry === 8 || waitTry === 16) && motion.size && d.visibilityState === 'hidden' && box === originalBox &&
          C.composerRoot(box) === motionRoot && !block && !editorBlocked(box) && checkBox() &&
          loc.pathname === initialPath && queryUserQueries(d).at(-1) === initialUser) {
        try { lastEdit.settledAnimations = (lastEdit.settledAnimations || 0) + settleTransitions(box, motion); }
        catch (_) { return fail('EDITOR_CHANGED', {edit:lastEdit}); }
        if (lastEdit.settledAnimations) {
          stableBox = previousButton = null;
          continue;
        }
      }
      if (waitTry === 6 && quill && !block && !editorBlocked(box) && checkBox() &&
          !sendReady(findSendBtn(d, box), box) && loc.pathname === initialPath &&
          queryUserQueries(d).at(-1) === initialUser) {
        notifyInput(box);
        lastEdit.notified = true;
      }
      sendBtn = !block && !editorBlocked(box) && checkBox() ? findSendBtn(d, box) : null;
      if (quill) lastEdit.sendBlock ||= quillSendBlock(sendBtn, box);
      const ready = stableBox === box && sendReady(sendBtn, box);
      if (ready && (!quill || (sendBtn === previousButton && waitTry >= (names.length || initialText ? 12 : 4)))) break;
      previousButton = ready ? sendBtn : null;
      stableBox = checkBox() ? box : null;
      sendBtn = null;
    }
    if (!checkBox()) {
      const actual = normalizeLines(getBoxText(box));
      return fail("INJECT_INCOMPLETE", { method, boxLen: actual.length, rawLen: expected.length, edit: lastEdit,
        doubled: actual === expected + expected, nbspOnly: actual.replace(/\u00a0/g, " ") === expected,
        mismatchAt: Array.from(expected).findIndex((c, i) => c !== actual[i]) });
    }
    if (!sendBtn) return fail("SEND_BTN_UNAVAILABLE", { method, hasBtn: Boolean(findSendBtn(d, box)), edit:lastEdit, boxLen:getBoxText(box).length });
    // Reloaded selfDraft tabs already have an enabled send button; clicking it avoids
    // Quill swallowing synthetic Enter keydown without submitting.
    const useEnter = quill && lastEdit.nativeQuill && !reuseSelfDraft && !lastEdit.fallback && d.visibilityState === 'hidden';
    if (useEnter && reuseSelfDraft && box.isContentEditable) {
      box.focus();
      const sel = win.getSelection?.();
      if (sel) {
        sel.selectAllChildren(box);
        sel.collapseToEnd();
      }
    }
    if (!useEnter && quill && d.visibilityState === 'hidden' && d.activeElement === box && box.isContentEditable) {
      if (loc.pathname !== initialPath || queryUserQueries(d).at(-1) !== initialUser) return fail('TURN_CHANGED');
      try { sendBtn.focus({preventScroll:true}); } catch (_) {}
      await editorDelay(150);
      if (expired()) return fail('EXT_TIMEOUT');
      if (loc.pathname !== initialPath || queryUserQueries(d).at(-1) !== initialUser) return fail('TURN_CHANGED');
      lastEdit.focusTransferred = d.activeElement === sendBtn;
      if (!lastEdit.focusTransferred || findTextbox(d) !== box || editorBlocked(box) || !checkBox() ||
          findSendBtn(d, box) !== sendBtn || !sendReady(sendBtn, box)) {
        return fail('EDITOR_CHANGED', {edit:lastEdit, boxLen:getBoxText(box).length});
      }
    }
    if (initialMode || requireMode) {
      let gate = sendGate(initialMode);
      // A Lexical expansion may remount the model picker after the paste. Observe only.
      for (let i = 0; gate.code === 'MODE_SWITCHER_MISSING' && i < 12; i++) {
        await editorDelay(350);
        if (expired()) return fail('EXT_TIMEOUT');
        if (loc.pathname !== initialPath || queryUserQueries(d).at(-1) !== initialUser) return fail('TURN_CHANGED');
        if (findTextbox(d) !== box || !checkBox()) return fail('EDITOR_CHANGED', {edit:lastEdit});
        gate = sendGate(initialMode);
      }
      if (!gate.ok) return fail(gate.code, {edit:lastEdit, boxLen:getBoxText(box).length});
      if (loc.pathname !== initialPath) return fail('TURN_CHANGED');
      if (findTextbox(d) !== box || !checkBox()) return fail('EDITOR_CHANGED', {edit:lastEdit});
      if (editorBlocked(box) || (lastEdit.focusTransferred && (d.activeElement !== sendBtn || findSendBtn(d, box) !== sendBtn))) {
        return fail('EDITOR_CHANGED', {edit:lastEdit, boxLen:getBoxText(box).length});
      }
      sendBtn = findSendBtn(d, box);
      if (!sendReady(sendBtn, box)) return fail('SEND_BTN_UNAVAILABLE', {edit:lastEdit, boxLen:expected.length});
    }
    const before = queryUserQueries(d);
    if (before.at(-1) !== initialUser || (typeof beforeUqCount === "number" && before.length !== beforeUqCount)) {
      return fail("TURN_CHANGED");
    }
    const expectedQuery = expected.replace(/\n+$/, "");
    const previousIds = new Set(before.map(messageId).filter(Boolean));
    const samePrompt = before.some((node) => samePromptText(getQueryText(node).replace(/\n+$/, ""), expectedQuery));
    const oldResponses = queryModelResponses(d);
    const turn = {
      prompt: expectedQuery, user: null, samePrompt, previousUsers: new WeakSet(before), previousIds, oldResponses: new WeakSet(oldResponses),
      emptyStart: !before.length && !oldResponses.length && !/\/app\/[a-zA-Z0-9_-]+/.test(loc.pathname || ''),
      oldIds: new Set(oldResponses.map(messageId).filter(Boolean)),
    };
    const verified = verifyUploads(names);
    if (!verified.ok) return fail(verified.code);
    let enter;
    if (useEnter) {
      const selection = win.getSelection?.();
      if (box !== originalBox || d.activeElement !== box || !selection?.isCollapsed ||
          !box.contains(selection.anchorNode) || !box.contains(selection.focusNode) ||
          d.visibilityState !== 'hidden' || !box.isContentEditable || !box.matches('.ql-editor') ||
          !checkBox() || !sendReady(sendBtn, box) || loc.pathname !== initialPath) {
        return fail('EDITOR_CHANGED', {edit:lastEdit, boxLen:getBoxText(box).length});
      }
      enter = new KeyboardEvent('keydown', {
        key:'Enter', code:'Enter', keyCode:13, which:13, bubbles:true, composed:true, cancelable:true,
      });
    }
    if (currentTurn && !currentTurn.user) return fail("SUBMIT_UNKNOWN", { triggered: true });
    if (expired()) return fail("EXT_TIMEOUT");
    currentTurn = turn;
    Object.assign(lastEdit, { sendVisible: C.isVisibleEl(sendBtn), sendEnabled: isClickableEl(sendBtn), visibility: d.visibilityState, focused: d.hasFocus?.() });
    if (enter) {
      lastEdit.action = 'enter';
      try { box.dispatchEvent(enter); } catch (_) { lastEdit.enterFailed = true; }
      lastEdit.enterCanceled = Boolean(enter.defaultPrevented);
    } else {
      lastEdit.action = 'click';
      let clickEvent;
      const observeClick = event => { if (event.target === sendBtn) clickEvent = event; };
      sendBtn.addEventListener('click', observeClick, true);
      try { sendBtn.click(); } catch (_) { lastEdit.clickFailed = true; }
      finally {
        sendBtn.removeEventListener?.('click', observeClick, true);
        lastEdit.clickObserved = Boolean(clickEvent);
        lastEdit.clickCanceled = Boolean(clickEvent?.defaultPrevented);
      }
    }
    let uqs = before;
    let captcha = false;
    for (let i = 0; i <= 24; i++) {
      if (i) await editorDelay(Math.min(250, deadlineUnixMs > 0 ? Math.max(0, deadlineUnixMs - Date.now()) : 250));
      captcha = needsHumanVerification(d);
      if (captcha) break;
      uqs = queryUserQueries(d);
      const latest = uqs.at(-1);
      const id = messageId(latest);
      if (latest && !before.includes(latest) && !previousIds.has(id)) {
        const rendered = getQueryText(latest).replace(/\n+$/, "");
        const renderedNorm = normalizeBox(rendered);
        const expectedQueryNorm = normalizeBox(expectedQuery);
        const matchedQuery = rendered === expectedQuery || (renderedNorm.length === expectedQueryNorm.length && renderedNorm === expectedQueryNorm);
        if (matchedQuery) {
          // A same-text remount without an old anchor or a distinct stable id is ambiguous.
          const advanced = !initialUser || follows(latest, initialUser) || !samePrompt ||
            (id && previousIds.size === before.length);
          if (advanced) {
            turn.user = latest;
            turn.userId = id;
            turn.userCount = uqs.length;
            turn.queryBody = latest.querySelector('.query-text, [data-test-id="user-query-text"], .user-query-text');
            turn.queryBodyText = turn.queryBody?.textContent;
            uploads.clear();
            break;
          }
        }
      }
      if (expired()) break;
    }
    const boxLeft = getBoxText(findTextbox(d)).length;
    const stopBtn = C.findActiveStopBtn(d);
    if (!turn.user) {
      return fail("SUBMIT_UNKNOWN", {
        triggered: true, method, attempts: [lastEdit.action], boxLeft, expectedLen: expected.length, edit: lastEdit,
        uqCount: uqs.length, beforeUqCount: before.length, hasStop: Boolean(stopBtn), captcha,
      });
    }
    const stats = collectTurnStats(d);
    const href = loc.href || "";
    const path = loc.pathname || "";
    const m = path.match(/\/app\/([a-zA-Z0-9_-]+)/);
    const slotMatch = path.match(/\/u\/(\d+)(?:\/|$)/);

    return {
      ok: true,
      method,
      continued: false,
      triggered: true,
      acknowledged: true,
      edit: lastEdit,
      boxLeft,
      uqCount: stats.userCount,
      userCount: stats.userCount,
      respCount: stats.respCount,
      modelCount: stats.modelCount,
      userChars: stats.userChars,
      modelChars: stats.modelChars,
      totalChars: stats.totalChars,
      lastUserTail: stats.lastUserTail,
      lastUserLen: stats.lastUserLen,
      lastModelTail: stats.lastModelTail,
      lastModelLen: stats.lastModelLen,
      hasStop: Boolean(stopBtn),
      url: href,
      path,
      actualAuthUser: slotMatch ? Number(slotMatch[1]) : null,
      convId: m ? m[1] : "",
      chatId: m ? m[1] : "",
      realVis:
        typeof (getRuntime(win) || {}).realVisibilityState === "function"
          ? getRuntime(win).realVisibilityState()
          : "no_hook",
      spoofedVis: d.visibilityState,
      rafStats: (getRuntime(win) || {}).stats || null,
    };
  }

  async function stopWorker() {
    const C = getContracts();
    const d = getDoc();
    const stopBtn = C.findActiveStopBtn(d);
    if (stopBtn) {
      stopBtn.click();
      await sleepLocal(250);
      return { stopped: true, method: "button" };
    }
    return { stopped: false, method: "none" };
  }

  async function retractWorker() {
    const C = getContracts();
    const d = getDoc();
    let stopped = false;
    const stopBtn = C.findActiveStopBtn(d);
    if (stopBtn) {
      stopBtn.click();
      stopped = true;
      await sleepLocal(300);
    }
    const uqs = queryUserQueries(d);
    const lastUq = uqs.length ? uqs[uqs.length - 1] : null;
    if (!lastUq) {
      return {
        stopped,
        retracted: false,
        canEdit: false,
        editOpened: false,
        uqCount: 0,
        reason: "NO_USER_QUERY",
        fallbackRequired: true,
      };
    }

    const deleteSelector = [
      'button[aria-label*="Delete"]',
      'button[aria-label*="Remove"]',
      'button[mattooltip*="Delete"]',
      'button[aria-label*="\u5220\u9664"]',
      'button[aria-label*="\u64a4\u56de"]',
      'button[mattooltip*="\u5220\u9664"]',
    ].join(", ");
    const deleteBtn =
      C.queryAllDeep(lastUq, deleteSelector).find((b) => isClickableEl(b)) || null;
    if (deleteBtn) {
      deleteBtn.click();
      await sleepLocal(300);
      const afterCount = queryUserQueries(d).length;
      if (afterCount < uqs.length) {
        return {
          stopped,
          retracted: true,
          method: "delete_button",
          canEdit: false,
          editOpened: false,
          uqCount: afterCount,
          reason: "",
          fallbackRequired: false,
        };
      }
    }

    const editSelector = [
      'button[aria-label*="Edit"]',
      'button[mattooltip*="Edit"]',
      'button[aria-label*="\u7f16\u8f91"]',
      'button[mattooltip*="\u7f16\u8f91"]',
    ].join(", ");
    const editBtn =
      C.queryAllDeep(lastUq, editSelector).find((b) => isClickableEl(b)) || null;
    if (editBtn) {
      editBtn.click();
      await sleepLocal(250);
      const editInput = C.queryAllDeep(
        lastUq,
        'textarea, [role="textbox"], [contenteditable="true"]'
      )[0];
      const editOpened = Boolean(editInput);
      return {
        stopped,
        retracted: false,
        method: editOpened ? "edit_opened" : "edit_clicked",
        canEdit: true,
        editOpened,
        uqCount: queryUserQueries(d).length,
        reason: "NATIVE_DELETE_UNSUPPORTED_EDIT_ONLY",
        fallbackRequired: true,
      };
    }

    return {
      stopped,
      retracted: false,
      method: stopped ? "stop_only" : "none",
      canEdit: false,
      editOpened: false,
      uqCount: uqs.length,
      reason: "NO_RETRACT_CONTROL",
      fallbackRequired: true,
    };
  }

  // The isolated-world marker survives SPA transitions, but not a document navigation.
  function workerDocument(markOutgoing = false) {
    const d = getDoc();
    if (needsHumanVerification(d)) return { code: "GEMINI_CAPTCHA" };
    if (markOutgoing) {
      const signals = generationSignals(d, queryModelResponses(d).at(-1));
      if (signals.thinking || signals.waiting) return { code: "WORKER_BUSY" };
      if (getBoxText(findTextbox(d))) return { code: "EDITOR_DRAFT_RETAINED" };
      if (uploadSnapshot(d).cards.length || uploads.size) return { code: "UPLOAD_PENDING" };
      rt.outgoingDocument = true;
      return { marked: true };
    }
    if (rt.outgoingDocument || d.readyState !== "complete") return { ready: false };
    if (currentTurn || queryUserQueries(d).length || queryModelResponses(d).length) return { code: "CONVERSATION_CHANGED" };
    return { ready: true };
  }

  let edgeSession = null;
  function edgeRender(phase, marker, needsViewport = false, names = [], recovery = false) {
    const d = getDoc(), w = getWin();
    const previous = edgeSession;
    if (phase === 'finish') {
      if (!previous || previous.marker !== marker) return {code:'WORKER_PAGE_CHANGED'};
      previous.release();
    } else if (previous || phase !== 'arm' || !/^[a-f0-9]{32}$/.test(marker)) return {code:'WORKER_BUSY'};
    const box = findTextbox(d);
    const zeroStartup = phase === 'arm' && needsViewport && w.innerWidth === 0 && w.innerHeight === 0 && d.visibilityState === 'visible';
    const visibleDialogs = [...d.querySelectorAll(DIALOG)].filter(el => getContracts().isVisibleEl(el));
    if ((!zeroStartup && d.visibilityState !== 'hidden') || d.hasFocus?.() || d.readyState !== 'complete' ||
        (!recovery && (currentTurn || queryUserQueries(d).length || queryModelResponses(d).length)) ||
        (recovery && currentTurn && !currentTurn.user) || needsHumanVerification(d)) return {code:'WORKER_PAGE_CHANGED'};
    if (visibleDialogs.length) {
      const noticeBtn = keepInMindButton(d);
      if (noticeBtn && visibleDialogs.every(el => el.contains(noticeBtn))) {
        return {code:'GEMINI_NOTICE_PENDING'};
      }
      return {code:'WORKER_PAGE_CHANGED'};
    }
    if (!recovery && box && hasProtectedDraft(box)) return {code:'EDITOR_DRAFT_RETAINED'};
    const verified = verifyUploads(names);
    if (!verified.ok) return {code:verified.code};
    const cards = names.length ? uploadSnapshot(d).cards : [];
    if (!needsViewport && (!box?.matches('.ql-editor') || !box.isContentEditable || !sendGate(null, !recovery).ok)) {
      return {code:'EDITOR_CHANGED'};
    }
    const paint = renderTiming(d);
    if (phase === 'finish') {
      if (!needsViewport && previous.box !== box) return {code:'EDITOR_CHANGED'};
      if (previous.cards.length !== cards.length || cards.some(card => !previous.cards.includes(card))) return {code:'UPLOAD_PREVIEW_LOST'};
      const ready = previous.frame && paint?.contentMs > 0 && paint.timelineMs > 0 &&
        (!needsViewport || (w.innerWidth > 0 && w.innerHeight > 0));
      return {ready, frame:previous.frame, contentMs:paint?.contentMs, timelineMs:paint?.timelineMs};
    }
    if (!recovery && !names.length && paint?.contentMs > 0 && paint.timelineMs > 0 && w.innerWidth > 0 && w.innerHeight > 0) return {ready:true};
    const title = d.title, tag = 'WLA-' + marker;
    const session = {marker,box,cards,frame:false,release(){
      if (edgeSession !== session) return;
      edgeSession = null;
      clearTimeout(session.timer);
      if (!session.frame) w.cancelAnimationFrame(session.id);
      if (d.title === tag) d.title = title;
    }};
    edgeSession = session;
    session.id = w.requestAnimationFrame(() => {session.frame = true;});
    session.timer = setTimeout(session.release, 10000);
    d.title = tag;
    return {armed:true};
  }

  async function clearDraft() {
    const d = getDoc();
    const win = getWin();
    const box = findTextbox(d);
    if (!box) return { cleared: false, reason: "NO_TEXTBOX" };
    const beforeLen = getBoxText(box).length;
    if (!beforeLen) return { cleared: true, beforeLen: 0, afterLen: 0 };
    if (typeof box.focus === "function") box.focus();
    if (box.matches("textarea, input")) {
      const setValue = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(box), "value")?.set;
      if (setValue) setValue.call(box, "");
      else box.value = "";
      box.dispatchEvent(new InputEvent("input", { bubbles: true, composed: true, inputType: "deleteContentBackward" }));
    } else if (box.isContentEditable) {
      const sel = win.getSelection?.();
      if (sel) {
        sel.selectAllChildren(box);
        box.dispatchEvent(new InputEvent("beforeinput", { bubbles: true, composed: true, cancelable: true, inputType: "deleteContentBackward" }));
        try { d.execCommand?.("delete", false, null); } catch (_) {}
        if (getBoxText(box).length && typeof sel.deleteFromDocument === "function") {
          sel.selectAllChildren(box);
          sel.deleteFromDocument();
        }
      }
      if (getBoxText(box).length) {
        box.innerHTML = "<p><br></p>";
      }
      box.dispatchEvent(new InputEvent("input", { bubbles: true, composed: true, inputType: "deleteContentBackward" }));
    }
    await editorDelay(250);
    return { cleared: getBoxText(findTextbox(d)).length === 0, beforeLen, afterLen: getBoxText(findTextbox(d)).length };
  }

  const api = {
    version: EXT_VERSION,
    EXT_VERSION,
    contractProbe,
    inspectWorkerTab,
    probeGeminiTab,
    pollWorker,
    listArtifacts,
    fetchArtifact,
    prepareNeon,
    uploadInject,
    uploadCheck,
    verifyUploads,
    sendGate,
    sendPrompt,
    clearDraft,
    stopWorker,
    retractWorker,
    workerDocument,
    edgeRender,
    // Shared helpers exported for targeted tests
    findTextbox,
    findSendBtn,
    queryUserQueries,
    queryModelResponses,
    extractResponseMessageText,
    domToMarkdown,
    extractGeneratedFileName,
    scanArtifacts,
  };

  if (rt) {
    rt.domAdapter = api;
  }
  if (typeof module === "object" && module && module.exports) {
    module.exports = api;
  }
})(typeof globalThis !== "undefined" ? globalThis : typeof window !== "undefined" ? window : this);
