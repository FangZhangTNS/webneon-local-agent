// Embedded Node.js sidecar host for loading pi-coding-agent compatible extensions
// (.js / .mjs / .ts on Node 22+ strip-types or via jiti fallback).
// Communicates via JSON on stdin and emits a single marked JSON line on stdout.
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { createRequire } from "node:module";

const RESULT_PREFIX = "__WLA_PI_JSON__:";

// Redirect extension console.log calls to stderr so stdout stays strictly structured.
console.log = (...args) => console.error(...args);

async function readStdinJSON() {
  const chunks = [];
  for await (const chunk of process.stdin) {
    chunks.push(chunk);
  }
  const raw = Buffer.concat(chunks).toString("utf8").trim();
  if (!raw) return {};
  return JSON.parse(raw);
}

function emitResult(obj) {
  process.stdout.write(RESULT_PREFIX + JSON.stringify(obj) + "\n");
}

function normalizeTextResult(res) {
  if (res === undefined || res === null) return "";
  if (typeof res === "string") return res;
  if (Array.isArray(res.content)) {
    const parts = [];
    for (const item of res.content) {
      if (!item) continue;
      if (typeof item === "string") parts.push(item);
      else if (item.type === "text" && typeof item.text === "string") parts.push(item.text);
      else parts.push(JSON.stringify(item));
    }
    return parts.join("\n").trim();
  }
  if (typeof res.output === "string") return res.output;
  if (typeof res.text === "string") return res.text;
  try {
    return JSON.stringify(res, null, 2);
  } catch {
    return String(res);
  }
}

async function loadExtensionFactory(entryPath) {
  const abs = path.resolve(entryPath);
  const fileURL = pathToFileURL(abs).href;
  let mod = null;
  let importErr = null;
  try {
    mod = await import(fileURL);
  } catch (err) {
    importErr = err;
  }
  if (!mod) {
    // Fallback to jiti if installed alongside the extension or in parent node_modules.
    try {
      const req = createRequire(abs);
      const jitiMod = req("jiti");
      const createJiti = jitiMod.createJiti || jitiMod.default || jitiMod;
      const jiti = typeof createJiti === "function" ? createJiti(abs) : null;
      if (jiti && typeof jiti.import === "function") {
        mod = await jiti.import(abs);
      } else if (typeof jiti === "function") {
        mod = jiti(abs);
      }
    } catch (_) {
      // ignore fallback error and rethrow original
    }
  }
  if (!mod) {
    throw importErr || new Error(`failed to import extension: ${abs}`);
  }
  const factory =
    typeof mod === "function"
      ? mod
      : typeof mod.default === "function"
        ? mod.default
        : typeof mod.activate === "function"
          ? mod.activate
          : null;
  if (!factory) {
    throw new Error(`extension ${path.basename(abs)} does not export a default function(pi)`);
  }
  return factory;
}

function createHostContext(cwd) {
  const notifications = [];
  const sentMessages = [];
  const ui = {
    notify(msg, level = "info") {
      notifications.push({ level: String(level || "info"), message: String(msg || "") });
    },
    setStatus() {},
    setWidget() {},
    setFooter() {},
    setHeader() {},
    setTitle() {},
    setWorkingMessage() {},
    setEditorText() {},
    getEditorText() {
      return "";
    },
    setTheme() {
      return { success: false, error: "desktop themes are managed via WLA settings" };
    },
    getAllThemes() {
      return [];
    },
    async select() {
      return undefined;
    },
    async confirm() {
      return false;
    },
    async input() {
      return undefined;
    },
    async editor() {
      return undefined;
    },
  };
  const ctx = {
    cwd: cwd || process.cwd(),
    hasUI: false,
    ui,
    isIdle: () => true,
    abort() {},
    sessionManager: {
      getEntries: () => [],
      getBranch: () => [],
      getLeafId: () => "",
    },
  };
  return { ctx, notifications, sentMessages };
}

function createExtensionAPI(sentMessages) {
  const tools = new Map();
  const commands = new Map();
  const handlers = new Map();
  const flags = new Map();
  const eventListeners = new Map();

  const api = {
    on(eventName, fn) {
      if (typeof eventName !== "string" || typeof fn !== "function") return;
      const key = eventName.trim();
      if (!handlers.has(key)) handlers.set(key, []);
      handlers.get(key).push(fn);
    },
    registerTool(defOrName, maybeDef) {
      let def = defOrName;
      if (typeof defOrName === "string" && maybeDef && typeof maybeDef === "object") {
        def = { ...maybeDef, name: defOrName };
      }
      if (!def || typeof def !== "object" || !def.name) return;
      tools.set(String(def.name).trim(), def);
    },
    registerCommand(name, def) {
      if (typeof name !== "string" || !name.trim()) return;
      const clean = name.trim().replace(/^\/+/, "");
      if (typeof def === "function") {
        commands.set(clean, { name: clean, description: "", handler: def });
      } else if (def && typeof def === "object") {
        commands.set(clean, { name: clean, ...def });
      }
    },
    registerFlag(name, def) {
      if (typeof name === "string" && name.trim()) {
        flags.set(name.trim(), def && "default" in def ? def.default : undefined);
      }
    },
    getFlag(name) {
      return flags.get(String(name || "").trim());
    },
    registerShortcut() {},
    registerMessageRenderer() {},
    registerProvider() {},
    unregisterProvider() {},
    sendMessage(msg) {
      sentMessages.push(msg);
    },
    sendUserMessage(content) {
      sentMessages.push({ role: "user", content });
    },
    appendEntry() {},
    setSessionName() {},
    getSessionName() {
      return "";
    },
    setLabel() {},
    getActiveTools() {
      return [...tools.keys()];
    },
    getAllTools() {
      return [...tools.values()].map((t) => ({ name: t.name, description: t.description || "" }));
    },
    setActiveTools() {},
    getCommands() {
      return [...commands.values()].map((c) => ({ name: c.name, description: c.description || "" }));
    },
    events: {
      on(ev, fn) {
        if (!eventListeners.has(ev)) eventListeners.set(ev, []);
        eventListeners.get(ev).push(fn);
      },
      emit(ev, data) {
        for (const fn of eventListeners.get(ev) || []) {
          try {
            fn(data);
          } catch (_) {}
        }
      },
    },
  };

  return { api, tools, commands, handlers };
}

async function main() {
  const req = await readStdinJSON();
  const action = String(req.action || "inspect").trim();
  const entry = String(req.entry || "").trim();
  const cwd = String(req.cwd || process.cwd()).trim();

  if (!entry || !fs.existsSync(entry)) {
    emitResult({ ok: false, error: `extension entry not found: ${entry}` });
    return;
  }

  const factory = await loadExtensionFactory(entry);
  const { ctx, notifications, sentMessages } = createHostContext(cwd);
  const { api, tools, commands, handlers } = createExtensionAPI(sentMessages);

  await Promise.resolve(factory(api));

  if (action === "inspect") {
    emitResult({
      ok: true,
      tools: [...tools.values()].map((t) => ({
        name: String(t.name || ""),
        description: String(t.description || t.label || ""),
        readOnly: Boolean(t.readOnly),
      })),
      commands: [...commands.values()].map((c) => ({
        name: String(c.name || ""),
        description: String(c.description || ""),
        template: typeof c.template === "string" ? c.template : "",
        hasHandler: typeof c.handler === "function",
      })),
      hooks: [...handlers.keys()],
    });
    return;
  }

  if (action === "run_tool") {
    const targetName = String(req.toolName || "").trim();
    let tool = tools.get(targetName);
    if (!tool) {
      for (const [k, v] of tools.entries()) {
        if (k.toLowerCase() === targetName.toLowerCase()) {
          tool = v;
          break;
        }
      }
    }
    if (!tool || typeof tool.execute !== "function") {
      emitResult({ ok: false, error: `TOOL_NOT_FOUND: ${targetName}` });
      return;
    }
    let params = {};
    const rawArgs = String(req.argsJSON || "").trim();
    if (rawArgs) {
      try {
        params = JSON.parse(rawArgs);
      } catch {
        params = { input: rawArgs };
      }
    }
    const ac = new AbortController();
    const callId = `wla-${Date.now()}`;
    const res = await Promise.resolve(tool.execute(callId, params, ac.signal, () => {}, ctx));
    emitResult({
      ok: true,
      output: normalizeTextResult(res),
      notifications,
    });
    return;
  }

  if (action === "run_command") {
    const targetName = String(req.commandName || "").trim().replace(/^\/+/, "");
    let cmd = commands.get(targetName);
    if (!cmd) {
      for (const [k, v] of commands.entries()) {
        if (k.toLowerCase() === targetName.toLowerCase()) {
          cmd = v;
          break;
        }
      }
    }
    if (!cmd) {
      emitResult({ ok: false, error: `COMMAND_NOT_FOUND: /${targetName}` });
      return;
    }
    if (typeof cmd.handler === "function") {
      const ret = await Promise.resolve(cmd.handler(String(req.commandArgs || ""), ctx));
      const parts = [];
      const retTxt = normalizeTextResult(ret);
      if (retTxt) parts.push(retTxt);
      for (const m of sentMessages) {
        const t = normalizeTextResult(m && typeof m === "object" ? m.content ?? m : m);
        if (t) parts.push(t);
      }
      for (const n of notifications) {
        if (n.message) parts.push(n.message);
      }
      emitResult({
        ok: true,
        output: parts.join("\n").trim(),
        sendAsPrompt: sentMessages.some((m) => m && m.role === "user"),
      });
      return;
    }
    emitResult({ ok: true, output: String(cmd.template || ""), sendAsPrompt: true });
    return;
  }

  if (action === "run_hook") {
    const events = Array.isArray(req.hookEvents)
      ? req.hookEvents
      : req.hookEvent
        ? [String(req.hookEvent)]
        : [];
    const payload = req.payload && typeof req.payload === "object" ? req.payload : {};
    let blocked = false;
    let reason = "";
    const appendParts = [];

    for (const evName of events) {
      const list = handlers.get(evName) || [];
      for (const fn of list) {
        const ret = await Promise.resolve(fn(payload, ctx));
        if (!ret || typeof ret !== "object") continue;
        if (typeof ret.appendContext === "string" && ret.appendContext.trim()) {
          appendParts.push(ret.appendContext.trim());
        }
        if (typeof ret.systemPrompt === "string" && ret.systemPrompt.trim()) {
          appendParts.push(ret.systemPrompt.trim());
        }
        if (ret.message && typeof ret.message === "object" && typeof ret.message.content === "string" && ret.message.content.trim()) {
          appendParts.push(ret.message.content.trim());
        }
        if (ret.block === true) {
          blocked = true;
          if (typeof ret.reason === "string" && ret.reason.trim()) {
            reason = ret.reason.trim();
          }
          break;
        }
      }
      if (blocked) break;
    }

    emitResult({
      ok: true,
      block: blocked,
      reason,
      appendContext: appendParts.join("\n").trim(),
    });
    return;
  }

  emitResult({ ok: false, error: `unsupported action: ${action}` });
}

main().catch((err) => {
  emitResult({
    ok: false,
    error: err && err.message ? String(err.message) : String(err),
  });
  process.exitCode = 1;
});
