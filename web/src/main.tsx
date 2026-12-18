import { render } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { api, withTokenURL, type ChatSearchHit, type ExtStatus, type ThemeInfo, type UIPrefs } from "./api";
import { displayLabel, errorNotice, normalizeLang, tr, type Lang } from "./i18n";
import { formatLocalDateTime } from "./time";
import { ChatView } from "./views/ChatView";
import { AccountsView } from "./views/AccountsView";
import { SettingsView } from "./views/SettingsView";

type Tab = "chat" | "accounts" | "settings";
type SettingsSubTab = "general" | "runtime" | "rules" | "skills" | "plugins";

let appliedThemeVarKeys: string[] = [];

function applyTheme(themeId: string, themes: ThemeInfo[] = []) {
  const root = document.documentElement;
  for (const key of appliedThemeVarKeys) {
    root.style.removeProperty(key);
  }
  appliedThemeVarKeys = [];

  const existingStyle = document.getElementById("wla-custom-theme-css");
  if (existingStyle) existingStyle.remove();

  const custom = themes.find((t) => t.id === themeId && t.source !== "builtin");
  if (custom) {
    const baseAppearance = custom.appearance === "light" ? "light" : "dark";
    root.setAttribute("data-theme", baseAppearance);
    if (custom.cssVars) {
      for (const [k, v] of Object.entries(custom.cssVars)) {
        if (k.startsWith("--") && typeof v === "string" && v.trim()) {
          root.style.setProperty(k, v);
          appliedThemeVarKeys.push(k);
        }
      }
    }
    if (custom.customCss && custom.customCss.trim()) {
      const styleEl = document.createElement("style");
      styleEl.id = "wla-custom-theme-css";
      styleEl.textContent = custom.customCss;
      document.head.appendChild(styleEl);
    }
    return;
  }

  let effective = themeId;
  if (themeId === "system") {
    effective = window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  }
  root.setAttribute("data-theme", effective === "light" ? "light" : "dark");
}

function App() {
  const [tab, setTab] = useState<Tab>("accounts");
  const [settingsTab, setSettingsTab] = useState<SettingsSubTab>("rules");
  const [extStatus, setExtStatus] = useState<ExtStatus | null>(null);
  const [prefs, setPrefs] = useState<UIPrefs | null>(null);
  const [themes, setThemes] = useState<ThemeInfo[]>([]);
  const [providersRevision, setProvidersRevision] = useState(0);
  const [toast, setToast] = useState<string>("");
  const [searchOpen, setSearchOpen] = useState(false);
  const [searchQ, setSearchQ] = useState("");
  const [searchHits, setSearchHits] = useState<ChatSearchHit[]>([]);
  const searchTimerRef = useRef<number | null>(null);
  const searchAbortRef = useRef<AbortController | null>(null);

  const notify = (msg: string) => {
    setToast(msg);
    window.setTimeout(() => setToast((cur) => (cur === msg ? "" : cur)), 3600);
  };

  const refreshGlobal = async () => {
    try {
      const [ext, pr, th] = await Promise.all([
        api<ExtStatus>("GET", "/api/ext/status"),
        api<UIPrefs>("GET", "/api/prefs"),
        api<{ themes: ThemeInfo[] }>("GET", "/api/themes").catch(() => ({ themes: [] })),
      ]);
      const themeList = th.themes || [];
      setExtStatus(ext);
      setPrefs(pr);
      setThemes(themeList);
      applyTheme(pr.theme || "dark", themeList);
    } catch {
      setExtStatus((prev) => (prev ? { ...prev, connected: false } : { connected: false }));
    }
  };

  useEffect(() => {
    void refreshGlobal();
    const timer = window.setInterval(refreshGlobal, 10000);
    const es = new EventSource(withTokenURL("/api/events/stream"));
    es.addEventListener("prefs.changed", () => void refreshGlobal());
    es.addEventListener("providers.changed", () => setProvidersRevision(n => n + 1));
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setSearchOpen((v) => !v);
      } else if (e.key === "Escape") {
        setSearchOpen(false);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => {
      window.clearInterval(timer);
      if (searchTimerRef.current) window.clearTimeout(searchTimerRef.current);
      searchAbortRef.current?.abort();
      es.close();
      window.removeEventListener("keydown", onKey);
    };
  }, []);

  const runSearch = (q: string) => {
    setSearchQ(q);
    if (searchTimerRef.current) {
      window.clearTimeout(searchTimerRef.current);
      searchTimerRef.current = null;
    }
    searchAbortRef.current?.abort();
    if (!q.trim()) {
      setSearchHits([]);
      return;
    }
    searchTimerRef.current = window.setTimeout(async () => {
      const ac = new AbortController();
      searchAbortRef.current = ac;
      try {
        const res = await api<{ results: ChatSearchHit[] }>(
          "GET",
          `/api/chat/search?q=${encodeURIComponent(q.trim())}&limit=30`,
          undefined,
          { signal: ac.signal }
        );
        if (!ac.signal.aborted) {
          setSearchHits(res.results || []);
        }
      } catch {
        /* ignore canceled or transient */
      }
    }, 180);
  };

  const [locale, setLocale] = useState(navigator.language);
  const lang: Lang = normalizeLang(prefs?.language, locale);
  useEffect(() => {
    const update = () => setLocale(navigator.language);
    window.addEventListener("languagechange", update);
    return () => window.removeEventListener("languagechange", update);
  }, []);
  useEffect(() => {
    document.documentElement.lang = lang === "zh" ? "zh-CN" : "en";
  }, [lang]);

  const handleToggleLang = async () => {
    const nextLang: Lang = lang === "zh" ? "en" : "zh";
    try {
      const updated = await api<UIPrefs>("POST", "/api/prefs", { language: nextLang });
      setPrefs(updated);
      notify(nextLang === "zh" ? "\u754c\u9762\u8bed\u8a00\u5df2\u5207\u6362\u4e3a\u7b80\u4f53\u4e2d\u6587" : "Interface language switched to English");
    } catch (e: any) {
      notify(errorNotice(lang, e));
    }
  };

  return (
    <div class="app-shell">
      <nav class="nav-rail">
        <div class="brand-dot" title="WebNeon">WN</div>
        <button
          class={`nav-btn ${tab === "chat" ? "active" : ""}`}
          title={tr(lang, "Chat Workbench", "\u5bf9\u8bdd\u5de5\u4f5c\u53f0")}
          onClick={() => setTab("chat")}
        >
          <span>💬</span>
          <span class="nav-label">{tr(lang, "Chat", "\u5bf9\u8bdd")}</span>
        </button>
        <button
          class={`nav-btn ${tab === "accounts" ? "active" : ""}`}
          title={tr(lang, "WebNeon Slots & Chrome Extension", "WebNeon \u69fd\u4f4d\u4e0e Chrome \u6269\u5c55")}
          onClick={() => setTab("accounts")}
        >
          <span>🔌</span>
          <span class="nav-label">{tr(lang, "Bridge", "\u6865\u63a5")}</span>
          <span class={`status-dot ${extStatus?.connected ? "ok" : ""}`} />
        </button>
        <button
          class="nav-btn"
          title={tr(lang, "Global History Search (Ctrl+K)", "\u5168\u5c40\u5386\u53f2\u641c\u7d22 (Ctrl+K)")}
          onClick={() => setSearchOpen(true)}
        >
          <span>🔍</span>
          <span class="nav-label">{tr(lang, "Search", "\u641c\u7d22")}</span>
        </button>
        <div class="nav-spacer" />
        <button
          class="nav-btn"
          title={tr(lang, "Switch language (EN / \u4e2d\u6587)", "\u5207\u6362\u754c\u9762\u8bed\u8a00 (EN / \u4e2d\u6587)")}
          onClick={handleToggleLang}
        >
          <span style="font-size: 13px; font-weight: 700;">{lang === "zh" ? "\u4e2d" : "EN"}</span>
          <span class="nav-label">{lang === "zh" ? "\u8bed\u8a00" : "Lang"}</span>
        </button>
        <button
          class={`nav-btn ${tab === "settings" ? "active" : ""}`}
          title={tr(lang, "Rules, Skills, MCP & Preferences", "\u89c4\u5219、\u6280\u80fd、MCP \u4e0e\u504f\u597d\u8bbe\u7f6e")}
          onClick={() => setTab("settings")}
        >
          <span>⚙️</span>
          <span class="nav-label">{tr(lang, "Config", "\u914d\u7f6e")}</span>
        </button>
      </nav>

      <div style={tab === "chat" ? "display: contents;" : "display: none;"}>
        <ChatView
          lang={lang}
          visible={tab === "chat"}
          providersRevision={providersRevision}
          extConnected={!!extStatus?.connected}
          onNotify={notify}
          onGoAccounts={() => setTab("accounts")}
          onGoSettings={(sub) => {
            setSettingsTab(sub);
            setTab("settings");
          }}
        />
      </div>
      {tab === "accounts" && (
        <AccountsView
          lang={lang}
          extStatus={extStatus}
          prefs={prefs}
          onRefreshGlobal={refreshGlobal}
          onNotify={notify}
        />
      )}
      {tab === "settings" && (
        <SettingsView
          lang={lang}
          prefs={prefs}
          themes={themes}
          activeTab={settingsTab}
          onTabChange={setSettingsTab}
          onThemesChanged={(list) => {
            setThemes(list);
            applyTheme(prefs?.theme || "dark", list);
          }}
          onPrefsChanged={(p, list) => {
            const curThemes = list || themes;
            setPrefs(p);
            applyTheme(p.theme, curThemes);
          }}
          onNotify={notify}
        />
      )}

      {searchOpen && (
        <div class="modal-backdrop" onClick={() => setSearchOpen(false)}>
          <div class="modal-box" onClick={(e) => e.stopPropagation()}>
            <input
              class="input"
              style="width: 100%; font-size: 14px;"
              autoFocus
              placeholder={tr(lang, "Search active and archived conversations...", "\u641c\u7d22\u5f53\u524d\u53ca\u5f52\u6863\u5bf9\u8bdd\u8bb0\u5f55...")}
              value={searchQ}
              onInput={(e) => void runSearch((e.target as HTMLInputElement).value)}
            />
            <div style="overflow-y: auto; display: flex; flex-direction: column; gap: 6px; max-height: 55vh;">
              {searchHits.map((h, i) => (
                <div key={i} class="acct-card" style="padding: 8px 10px;">
                  <div class="conv-item-row">
                    <strong>{h.actor || h.sender}</strong>
                    <div class="form-row" style="gap: 6px;">
                      {h.timestamp && <span class="conv-meta">{formatLocalDateTime(h.timestamp)}</span>}
                      <span class="pill">{displayLabel(lang, h.scope)}</span>
                    </div>
                  </div>
                  <div style="font-size: 12.5px; color: var(--text-2);">{h.excerpt}</div>
                </div>
              ))}
              {searchQ.trim() && searchHits.length === 0 && (
                <div class="conv-meta" style="text-align: center; padding: 16px;">{tr(lang, "No matching messages", "\u672a\u627e\u5230\u5339\u914d\u6d88\u606f")}</div>
              )}
            </div>
          </div>
        </div>
      )}

      {toast && <div class="toast">{toast}</div>}
    </div>
  );
}

render(<App />, document.getElementById("root")!);
