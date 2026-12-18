import { useEffect, useState } from "preact/hooks";
import {
  api,
  type LLMProviderSummary,
  type MCPServerSummary,
  type MCPTool,
  type NodeRuntimeInfo,
  type PluginInfo,
  type Project,
  type PromptTemplate,
  type RegisteredSkill,
  type SecurityPolicy,
  type SubagentRecord,
  type ThemeInfo,
  type UIPrefs,
} from "../api";
import { displayLabel, errorNotice, normalizeLang, releaseLabel, tr, type Lang } from "../i18n";
import { formatLocalDate } from "../time";

type SettingsTab = "general" | "runtime" | "rules" | "skills" | "plugins";

interface Props {
  lang: Lang;
  prefs: UIPrefs | null;
  themes: ThemeInfo[];
  activeTab: SettingsTab;
  onTabChange: (tab: SettingsTab) => void;
  onThemesChanged: (list: ThemeInfo[]) => void;
  onPrefsChanged: (p: UIPrefs, themes?: ThemeInfo[]) => void;
  onNotify: (msg: string) => void;
}

const GLOBAL_AGENTS_TEMPLATE = `# Global WebNeon Agent Rules

## Communication & Working Style
- Reply concisely and directly in the user's language; keep technical identifiers in English.
- Inspect existing code before proposing edits; verify changes by running builds/tests.

## Safety & Workspace Hygiene
- Never hard-delete files; always move obsolete files to the OS Recycle Bin.
- Never commit secrets, .env files, tokens, or personal credentials.
- Prefer minimal, well-scoped changes over speculative abstractions.
`;

const PROJECT_AGENTS_TEMPLATE = `# Project AGENTS.md

## Architecture & Key Paths
- Main entry points: (fill in key packages/directories)
- Config & state files: (fill in relevant config paths)

## Build, Test & Verification
- Typecheck / lint: \`...\`
- Full test suite: \`...\`

## Project-Specific Conventions
- Keep changes minimal and covered by unit tests.
- Document breaking config or schema changes clearly.
`;

function estimateRoughTokens(text: string): number {
  if (!text) return 0;
  let cjk = 0;
  let ascii = 0;
  for (let i = 0; i < text.length; i++) {
    if (text.charCodeAt(i) > 0x7f) cjk++;
    else ascii++;
  }
  return Math.max(1, Math.ceil((cjk * 2) / 3 + ascii / 4));
}

export function SettingsView({ lang, prefs, themes, activeTab, onTabChange, onThemesChanged, onPrefsChanged, onNotify }: Props) {
  const tab = activeTab;
  const setTab = onTabChange;
  const [providers, setProviders] = useState<LLMProviderSummary[]>([]);
  const [defaultProviderId, setDefaultProviderId] = useState("");
  const [provId, setProvId] = useState("");
  const [provKind, setProvKind] = useState<"openai" | "anthropic" | "gemini" | "ollama">("openai");
  const [provBaseUrl, setProvBaseUrl] = useState("");
  const [provModel, setProvModel] = useState("");
  const [provKey, setProvKey] = useState("");
  const [secPolicy, setSecPolicy] = useState<SecurityPolicy>({ mode: "auto", approvalTimeoutSec: 180 });
  const [mcpServers, setMcpServers] = useState<MCPServerSummary[]>([]);
  const [mcpToolsMap, setMcpToolsMap] = useState<Record<string, MCPTool[]>>({});
  const [mcpName, setMcpName] = useState("");
  const [mcpCommand, setMcpCommand] = useState("");
  const [mcpArgs, setMcpArgs] = useState("");
  const [mcpUrl, setMcpUrl] = useState("");
  const [subagents, setSubagents] = useState<SubagentRecord[]>([]);
  const [ruleKind, setRuleKind] = useState<"webllm" | "project">("webllm");
  const [projectCwd, setProjectCwd] = useState("");
  const [projects, setProjects] = useState<Project[]>([]);
  const [rulePath, setRulePath] = useState("");
  const [ruleContent, setRuleContent] = useState("");
  const [savedRuleContent, setSavedRuleContent] = useState("");
  const [ruleDiscovered, setRuleDiscovered] = useState<string[]>([]);
  const [skills, setSkills] = useState<RegisteredSkill[]>([]);
  const [skillRoots, setSkillRoots] = useState<string[]>([]);
  const [activeSkillRoots, setActiveSkillRoots] = useState<string[]>([]);
  const [suggestedRoots, setSuggestedRoots] = useState<string[]>([]);
  const [managedSkillsDir, setManagedSkillsDir] = useState("");
  const [skillFilter, setSkillFilter] = useState("");
  const [newRoot, setNewRoot] = useState("");
  const [selectedSkill, setSelectedSkill] = useState<{
    name: string;
    path: string;
    content: string;
    savedContent: string;
    editable: boolean;
  } | null>(null);
  const [creatingSkill, setCreatingSkill] = useState(false);
  const [draftSkillName, setDraftSkillName] = useState("");
  const [draftSkillDesc, setDraftSkillDesc] = useState("");
  const [draftSkillBody, setDraftSkillBody] = useState("");
  const [plugins, setPlugins] = useState<PluginInfo[]>([]);
  const [prompts, setPrompts] = useState<PromptTemplate[]>([]);
  const [pluginsDir, setPluginsDir] = useState("");
  const [promptsDir, setPromptsDir] = useState("");
  const [nodeRuntime, setNodeRuntime] = useState<NodeRuntimeInfo | null>(null);
  const [newPluginName, setNewPluginName] = useState("");

  const loadProjectsForRules = async (): Promise<Project[]> => {
    try {
      const data = await api<{ activeProjectId?: string; projects: Project[] }>("GET", "/api/projects");
      const list = data.projects || [];
      setProjects(list);
      return list;
    } catch {
      return [];
    }
  };

  const loadRule = async (kind: "webllm" | "project", cwd = "") => {
    if (kind === "project" && !cwd.trim()) {
      setRulePath("");
      setRuleContent("");
      setSavedRuleContent("");
      setRuleDiscovered([]);
      return;
    }
    try {
      const q = new URLSearchParams({ kind });
      if (cwd.trim()) q.set("cwd", cwd.trim());
      const data = await api<{ path: string; content: string; discovered?: string[] }>("GET", `/api/rules/global?${q.toString()}`);
      setRulePath(data.path || "");
      const body = data.content || "";
      setRuleContent(body);
      setSavedRuleContent(body);
      setRuleDiscovered(data.discovered || []);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const loadSkills = async () => {
    try {
      const data = await api<{
        webLLMSkillsDir?: string;
        roots?: string[];
        skills: RegisteredSkill[];
        externalRoots: string[];
        suggestedRoots?: string[];
      }>("GET", "/api/skills");
      setSkills(data.skills || []);
      setSkillRoots(data.externalRoots || []);
      setActiveSkillRoots(data.roots || []);
      setSuggestedRoots(data.suggestedRoots || []);
      setManagedSkillsDir(data.webLLMSkillsDir || "");
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const openSkillDetail = async (name: string) => {
    try {
      const data = await api<{ name: string; path: string; content: string; editable?: boolean }>(
        "GET",
        `/api/skills/read?name=${encodeURIComponent(name)}`
      );
      setCreatingSkill(false);
      setSelectedSkill({
        name: data.name,
        path: data.path,
        content: data.content || "",
        savedContent: data.content || "",
        editable: !!data.editable,
      });
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleOpenManagedDir = async (target: "skills" | "rules" | "state" | "extension" | "project", projectId = "") => {
    try {
      const res = await api<{ dir: string }>("POST", "/api/system/open-dir", { target, projectId });
      onNotify(tr(lang, `Opened: ${res.dir}`, `\u5df2\u6253\u5f00\uff1a${res.dir}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const loadThemes = async () => {
    try {
      const data = await api<{ themes: ThemeInfo[] }>("GET", "/api/themes");
      onThemesChanged(data.themes || []);
    } catch {
      /* ignore */
    }
  };

  const loadPlugins = async () => {
    try {
      const data = await api<{
        pluginsDir: string;
        promptsDir: string;
        nodeRuntime?: NodeRuntimeInfo;
        plugins: PluginInfo[];
        prompts: PromptTemplate[];
      }>("GET", "/api/plugins");
      setPlugins(data.plugins || []);
      setPrompts(data.prompts || []);
      setPluginsDir(data.pluginsDir || "");
      setPromptsDir(data.promptsDir || "");
      if (data.nodeRuntime) setNodeRuntime(data.nodeRuntime);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const loadRuntime = async () => {
    try {
      const [pData, sData, mData, subData] = await Promise.all([
        api<{ defaultProviderId?: string; providers: LLMProviderSummary[] }>("GET", "/api/providers"),
        api<SecurityPolicy>("GET", "/api/security/policy"),
        api<{ servers: MCPServerSummary[] }>("GET", "/api/mcp/servers"),
        api<{ subagents: SubagentRecord[] }>("GET", "/api/subagents"),
      ]);
      setProviders(pData.providers || []);
      setDefaultProviderId(pData.defaultProviderId || "");
      setSecPolicy(sData || { mode: "auto", approvalTimeoutSec: 180 });
      setMcpServers(mData.servers || []);
      setSubagents(subData.subagents || []);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  useEffect(() => {
    if (tab === "general") void loadThemes();
    if (tab === "runtime") void loadRuntime();
    if (tab === "rules") {
      void (async () => {
        const list = await loadProjectsForRules();
        if (ruleKind === "project") {
          let targetCwd = projectCwd.trim();
          if (!targetCwd && list.length > 0) {
            const active = list.find((p) => p.active) || list[0];
            targetCwd = active.path;
            setProjectCwd(targetCwd);
          }
          await loadRule("project", targetCwd);
        } else {
          await loadRule("webllm", "");
        }
      })();
    }
    if (tab === "skills") void loadSkills();
    if (tab === "plugins") void loadPlugins();
  }, [tab, ruleKind]);

  const handlePatchPrefs = async (patch: Partial<UIPrefs>) => {
    try {
      const next = await api<UIPrefs>("POST", "/api/prefs", patch);
      onPrefsChanged(next, themes);
      onNotify(tr(normalizeLang(next.language), "Settings saved", "\u8bbe\u7f6e\u5df2\u4fdd\u5b58"));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSaveRule = async () => {
    if (ruleKind === "project" && !projectCwd.trim()) {
      onNotify(tr(lang, "Select or browse a project directory first", "\u8bf7\u5148\u9009\u62e9\u9879\u76ee\u76ee\u5f55"));
      return;
    }
    try {
      const q = new URLSearchParams({ kind: ruleKind });
      if (projectCwd.trim()) q.set("cwd", projectCwd.trim());
      await api("POST", `/api/rules/global?${q.toString()}`, {
        kind: ruleKind,
        cwd: projectCwd.trim(),
        content: ruleContent,
      });
      setSavedRuleContent(ruleContent);
      onNotify(tr(lang, "AGENTS.md saved (previous version backed up to .bak)", "\u5df2\u4fdd\u5b58 AGENTS.md\uff0c\u4e0a\u4e00\u7248\u5df2\u5907\u4efd\u4e3a .bak"));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handlePickRuleProjectDir = async () => {
    try {
      const picked = await api<{ path?: string; canceled?: boolean }>("POST", "/api/dialog/pick", {
        mode: "dir",
        title: tr(lang, "Select project directory for AGENTS.md", "\u9009\u62e9 AGENTS.md \u6240\u5728\u7684\u9879\u76ee\u76ee\u5f55"),
      });
      if (!picked.canceled && picked.path) {
        setProjectCwd(picked.path);
        await loadRule("project", picked.path);
      }
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handlePickExternalSkillDir = async () => {
    try {
      const picked = await api<{ path?: string; canceled?: boolean }>("POST", "/api/dialog/pick", {
        mode: "dir",
        title: tr(lang, "Select an external skills folder to mount", "\u9009\u62e9\u8981\u6302\u8f7d\u7684\u5916\u90e8\u6280\u80fd\u76ee\u5f55"),
      });
      if (!picked.canceled && picked.path) {
        if (!skillRoots.some((r) => r.toLowerCase() === picked.path!.toLowerCase())) {
          await handleSaveSkillRoots([...skillRoots, picked.path]);
        } else {
          onNotify(tr(lang, "Directory is already mounted", "\u8be5\u76ee\u5f55\u5df2\u6302\u8f7d"));
        }
      }
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleCreateSkill = async () => {
    const name = draftSkillName.trim();
    if (!name) return;
    try {
      const res = await api<{ name: string; path: string }>("POST", "/api/skills/save", {
        name,
        description: draftSkillDesc.trim(),
        content: draftSkillBody,
      });
      setCreatingSkill(false);
      setDraftSkillName("");
      setDraftSkillDesc("");
      setDraftSkillBody("");
      await loadSkills();
      await openSkillDetail(res.name);
      onNotify(tr(lang, `Created skill "${res.name}"`, `\u5df2\u521b\u5efa\u6280\u80fd\u300c${res.name}\u300d`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSaveSelectedSkill = async () => {
    if (!selectedSkill || !selectedSkill.editable) return;
    try {
      await api("POST", "/api/skills/save", {
        name: selectedSkill.name,
        content: selectedSkill.content,
      });
      setSelectedSkill((cur) => (cur ? { ...cur, savedContent: cur.content } : cur));
      await loadSkills();
      onNotify(tr(lang, `Saved skill "${selectedSkill.name}"`, `\u5df2\u4fdd\u5b58\u6280\u80fd\u300c${selectedSkill.name}\u300d`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleDeleteSelectedSkill = async () => {
    if (!selectedSkill || !selectedSkill.editable) return;
    if (!window.confirm(tr(lang, `Move skill "${selectedSkill.name}" to the OS Recycle Bin?`, `\u5c06\u6280\u80fd\u300c${selectedSkill.name}\u300d\u79fb\u5230\u7cfb\u7edf\u56de\u6536\u7ad9\uff1f`))) return;
    try {
      await api("POST", "/api/skills/delete", { name: selectedSkill.name });
      const deletedName = selectedSkill.name;
      setSelectedSkill(null);
      await loadSkills();
      onNotify(tr(lang, `Moved skill "${deletedName}" to Recycle Bin`, `\u5df2\u5c06\u6280\u80fd\u300c${deletedName}\u300d\u79fb\u5230\u56de\u6536\u7ad9`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleExportDiag = async () => {
    try {
      const bundle = await api("GET", "/api/diag/bundle");
      const blob = new Blob([JSON.stringify(bundle, null, 2)], { type: "application/json" });
      const a = document.createElement("a");
      a.href = URL.createObjectURL(blob);
      a.download = `wla-diag-${formatLocalDate()}.json`;
      a.click();
      onNotify(tr(lang, "Sanitized diagnostic bundle exported", "\u5df2\u5bfc\u51fa\u8131\u654f\u8bca\u65ad\u5305"));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSaveSkillRoots = async (roots: string[]) => {
    try {
      await api("POST", "/api/skills/roots", { externalRoots: roots });
      setSkillRoots(roots);
      await loadSkills();
      onNotify(tr(lang, "External skill directories updated", "\u5916\u90e8\u6280\u80fd\u76ee\u5f55\u5df2\u66f4\u65b0"));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  return (
    <div class="page-scroll">
      <div class="page-container">
        <div class="form-row">
          <button class={`btn ${tab === "rules" ? "primary" : ""}`} onClick={() => setTab("rules")}>{tr(lang, "AGENTS.md Rules", "AGENTS.md \u89c4\u5219")}</button>
          <button class={`btn ${tab === "skills" ? "primary" : ""}`} onClick={() => setTab("skills")}>{tr(lang, "Skills Registry", "Skills \u6280\u80fd\u5e93")}</button>
          <button class={`btn ${tab === "runtime" ? "primary" : ""}`} onClick={() => setTab("runtime")}>{tr(lang, "Policy, MCP & Providers", "\u5b89\u5168\u7b56\u7565、MCP \u4e0e\u6a21\u578b")}</button>
          <button class={`btn ${tab === "plugins" ? "primary" : ""}`} onClick={() => setTab("plugins")}>{tr(lang, "Plugins & Prompts", "\u63d2\u4ef6\u4e0e\u6307\u4ee4\u6a21\u677f")}</button>
          <button class={`btn ${tab === "general" ? "primary" : ""}`} onClick={() => setTab("general")}>{tr(lang, "General & Diagnostics", "\u5e38\u89c4\u4e0e\u8bca\u65ad")}</button>
        </div>

        {tab === "runtime" && (
          <>
            <div class="card">
              <h2 class="card-title">{tr(lang, "Security Policy & Interactive Approvals", "\u5b89\u5168\u7b56\u7565\u4e0e\u4ea4\u4e92\u5ba1\u6279")}</h2>
              <div class="form-row">
                <label style="display: flex; align-items: center; gap: 8px;">
                  {tr(lang, "Execution Mode", "\u6267\u884c\u6a21\u5f0f")}
                  <select
                    class="select"
                    value={secPolicy.mode}
                    onChange={async (e) => {
                      const mode = (e.target as HTMLSelectElement).value as SecurityPolicy["mode"];
                      try {
                        const updated = await api<SecurityPolicy>("POST", "/api/security/policy", { ...secPolicy, mode });
                        setSecPolicy(updated);
                        onNotify(tr(lang, `Security policy set to ${updated.mode}`, `\u5b89\u5168\u7b56\u7565\u5df2\u8bbe\u4e3a${displayLabel(lang, updated.mode)}`));
                      } catch (err: any) {
                        onNotify(errorNotice(lang, err));
                      }
                    }}
                  >
                    <option value="auto">{tr(lang, "Auto (Recycle-Only & path guards)", "\u81ea\u52a8\uff08\u4fdd\u7559\u56de\u6536\u7ad9\u5220\u9664\u4e0e\u654f\u611f\u8def\u5f84\u62a4\u680f\uff09")}</option>
                    <option value="ask">{tr(lang, "Ask (Interactive approval for medium/high risk)", "\u8be2\u95ee\uff08\u4e2d/\u9ad8\u98ce\u9669\u64cd\u4f5c\u5f39\u7a97\u5ba1\u6279\uff09")}</option>
                    <option value="read-only">{tr(lang, "Read-Only (Block writes & mutating shell)", "\u53ea\u8bfb\uff08\u62e6\u622a\u5199\u5165\u4e0e\u53d8\u66f4\u7c7b\u547d\u4ee4\uff09")}</option>
                  </select>
                </label>
                <span class="conv-meta">{tr(lang, "Approval timeout:", "\u5ba1\u6279\u8d85\u65f6:")} {secPolicy.approvalTimeoutSec || 180}s</span>
              </div>
            </div>

            <div class="card">
              <div class="card-head">
                <h2 class="card-title">{tr(lang, "Outbound LLM Providers", "\u5916\u90e8\u6a21\u578b\u670d\u52a1")} ({providers.length})</h2>
                <button class="btn sm" onClick={() => void loadRuntime()}>{tr(lang, "Refresh", "\u5237\u65b0")}</button>
              </div>
              <div class="conv-meta">{tr(lang, "Connect an external API for native tool calls. Store keys locally or reference an environment variable with env:VAR. This does not expose a proxy.", "\u8fde\u63a5\u5916\u90e8 API \u4ee5\u4f7f\u7528\u539f\u751f\u5de5\u5177\u8c03\u7528\u3002\u5bc6\u94a5\u53ef\u4fdd\u5b58\u5728\u672c\u5730\uff0c\u6216\u901a\u8fc7 env:VAR \u5f15\u7528\u73af\u5883\u53d8\u91cf\u3002\u6b64\u529f\u80fd\u4e0d\u63d0\u4f9b\u53cd\u5411\u4ee3\u7406\u3002")}</div>
              <div class="form-row">
                <input class="input" placeholder={tr(lang, "ID (e.g. openai)", "ID\uff08\u5982 openai\uff09")} value={provId} onInput={(e) => setProvId((e.target as HTMLInputElement).value)} />
                <select class="select" value={provKind} onChange={(e) => setProvKind((e.target as HTMLSelectElement).value as any)}>
                  <option value="openai">{tr(lang, "OpenAI / Compatible", "OpenAI \u6216\u517c\u5bb9\u63a5\u53e3")}</option>
                  <option value="anthropic">Anthropic</option>
                  <option value="gemini">Gemini API</option>
                  <option value="ollama">{tr(lang, "Ollama (Local)", "Ollama\uff08\u672c\u5730\uff09")}</option>
                </select>
                <input class="input" placeholder={tr(lang, "Default model", "\u9ed8\u8ba4\u6a21\u578b")} value={provModel} onInput={(e) => setProvModel((e.target as HTMLInputElement).value)} />
              </div>
              <div class="form-row">
                <input class="input" style="flex: 1;" placeholder={tr(lang, "Base URL (optional)", "\u63a5\u53e3\u5730\u5740\uff08\u53ef\u9009\uff09")} value={provBaseUrl} onInput={(e) => setProvBaseUrl((e.target as HTMLInputElement).value)} />
                <input class="input" style="flex: 1;" placeholder={tr(lang, "API Key or env:OPENAI_API_KEY", "API \u5bc6\u94a5\u6216 env:OPENAI_API_KEY")} value={provKey} onInput={(e) => setProvKey((e.target as HTMLInputElement).value)} />
                <button
                  class="btn primary sm"
                  disabled={!provId.trim()}
                  onClick={async () => {
                    try {
                      await api("POST", "/api/providers", {
                        id: provId.trim(),
                        name: provId.trim(),
                        kind: provKind,
                        baseUrl: provBaseUrl.trim(),
                        defaultModel: provModel.trim(),
                        apiKey: provKey.trim(),
                        enabled: true,
                      });
                      setProvId(""); setProvBaseUrl(""); setProvModel(""); setProvKey("");
                      await loadRuntime();
                      onNotify(tr(lang, "Outbound provider saved", "\u5df2\u4fdd\u5b58\u6a21\u578b\u670d\u52a1\u914d\u7f6e"));
                    } catch (e: any) {
                      onNotify(errorNotice(lang, e));
                    }
                  }}
                >{tr(lang, "+ Save Provider", "+ \u4fdd\u5b58\u670d\u52a1")}</button>
              </div>
              <div class="grid-cards">
                {providers.map((p) => (
                  <div key={p.id} class="acct-card">
                    <div class="conv-item-row">
                      <strong>{p.id} {defaultProviderId === p.id ? tr(lang, "(Default)", "\uff08\u9ed8\u8ba4\uff09") : ""}</strong>
                      <div class="form-row" style="gap: 4px;">
                        <span class="pill">{p.kind}</span>
                        <button
                          class="btn sm"
                          onClick={async () => {
                            await api("POST", "/api/providers/default", { id: defaultProviderId === p.id ? "" : p.id });
                            await loadRuntime();
                          }}
                        >{defaultProviderId === p.id ? tr(lang, "Unset Default", "\u53d6\u6d88\u9ed8\u8ba4") : tr(lang, "Set Default", "\u8bbe\u4e3a\u9ed8\u8ba4")}</button>
                        <button
                          class="btn danger sm"
                          onClick={async () => {
                            await api("POST", "/api/providers/delete", { id: p.id });
                            await loadRuntime();
                          }}
                        >{tr(lang, "Delete", "\u5220\u9664")}</button>
                      </div>
                    </div>
                    <div class="conv-meta">{tr(lang, "Model:", "\u6a21\u578b\uff1a")} {p.defaultModel || "-"} · {tr(lang, "Key:", "\u5bc6\u94a5\uff1a")} {p.apiKeyHint || tr(lang, "(none)", "\uff08\u65e0\uff09")}</div>
                    {p.baseUrl && <div class="conv-meta">{p.baseUrl}</div>}
                  </div>
                ))}
              </div>
            </div>

            <div class="card">
              <h2 class="card-title">{tr(lang, "Native MCP Servers", "\u539f\u751f MCP \u670d\u52a1\u5668")} ({mcpServers.length})</h2>
              <div class="form-row">
                <input class="input" placeholder={tr(lang, "Server name", "\u670d\u52a1\u5668\u540d\u79f0")} value={mcpName} onInput={(e) => setMcpName((e.target as HTMLInputElement).value)} />
                <input class="input" placeholder={tr(lang, "Stdio command (e.g. npx)", "\u6807\u51c6\u8f93\u5165\u8f93\u51fa\u547d\u4ee4\uff08\u5982 npx\uff09")} value={mcpCommand} onInput={(e) => setMcpCommand((e.target as HTMLInputElement).value)} />
                <input class="input" placeholder={tr(lang, "Args (space separated)", "\u53c2\u6570\uff08\u7a7a\u683c\u5206\u9694\uff09")} value={mcpArgs} onInput={(e) => setMcpArgs((e.target as HTMLInputElement).value)} />
                <input class="input" placeholder={tr(lang, "or HTTP URL", "\u6216 HTTP \u5730\u5740")} value={mcpUrl} onInput={(e) => setMcpUrl((e.target as HTMLInputElement).value)} />
                <button
                  class="btn primary sm"
                  disabled={!mcpName.trim() || (!mcpCommand.trim() && !mcpUrl.trim())}
                  onClick={async () => {
                    try {
                      await api("POST", "/api/mcp/servers", {
                        name: mcpName.trim(),
                        command: mcpCommand.trim(),
                        args: mcpArgs.trim() ? mcpArgs.trim().split(/\s+/) : [],
                        url: mcpUrl.trim(),
                        enabled: true,
                      });
                      setMcpName(""); setMcpCommand(""); setMcpArgs(""); setMcpUrl("");
                      await loadRuntime();
                      onNotify(tr(lang, "MCP server saved", "\u5df2\u4fdd\u5b58 MCP \u670d\u52a1\u5668"));
                    } catch (e: any) {
                      onNotify(errorNotice(lang, e));
                    }
                  }}
                >{tr(lang, "+ Add MCP", "+ \u6dfb\u52a0 MCP")}</button>
              </div>
              <div class="grid-cards">
                {mcpServers.map((srv) => (
                  <div key={srv.name} class="acct-card">
                    <div class="conv-item-row">
                      <strong>{srv.name}</strong>
                      <div class="form-row" style="gap: 4px;">
                        <span class="pill">{srv.transport}</span>
                        <span class="pill">{displayLabel(lang, srv.source)}</span>
                        <button
                          class="btn sm"
                          onClick={async () => {
                            try {
                              const res = await api<{ tools: MCPTool[] }>("POST", "/api/mcp/tools", { server: srv.name });
                              setMcpToolsMap((prev) => ({ ...prev, [srv.name]: res.tools || [] }));
                              onNotify(tr(lang, `${srv.name}: ${(res.tools || []).length} tool(s)`, `${srv.name}\uff1a${(res.tools || []).length} \u4e2a\u5de5\u5177`));
                            } catch (e: any) {
                              onNotify(errorNotice(lang, e));
                            }
                          }}
                        >{tr(lang, "List Tools", "\u5217\u51fa\u5de5\u5177")}</button>
                        {srv.managed && (
                          <button
                            class="btn danger sm"
                            onClick={async () => {
                              await api("POST", "/api/mcp/servers/delete", { name: srv.name });
                              await loadRuntime();
                            }}
                          >{tr(lang, "Delete", "\u5220\u9664")}</button>
                        )}
                      </div>
                    </div>
                    <div class="conv-meta">{srv.transport === "http" ? srv.urlSafe : srv.command}</div>
                    {mcpToolsMap[srv.name] && (
                      <div class="conv-meta" style="white-space: normal;">
                        {tr(lang, "Tools", "\u5de5\u5177")} ({mcpToolsMap[srv.name].length}): {mcpToolsMap[srv.name].map((t) => t.name).join(", ") || tr(lang, "none", "\u65e0")}
                      </div>
                    )}
                  </div>
                ))}
              </div>
            </div>

            <div class="card">
              <h2 class="card-title">{tr(lang, "Subagents", "\u5b50 Agent")} ({subagents.length})</h2>
              {subagents.length === 0 ? (
                <div class="conv-meta">{tr(lang, "No runs yet. Delegate with @@SUBAGENT or the native spawn_subagent tool.", "\u6682\u65e0\u8fd0\u884c\u8bb0\u5f55\u3002\u4e3b Agent \u53ef\u901a\u8fc7 @@SUBAGENT \u6216\u539f\u751f\u5de5\u5177 spawn_subagent \u59d4\u6d3e\u4efb\u52a1\u3002")}</div>
              ) : (
                <div style="display: flex; flex-direction: column; gap: 6px;">
                  {subagents.map((sub) => (
                    <div key={sub.id} class="acct-card" style="padding: 9px 12px;">
                      <div class="conv-item-row">
                        <strong>{sub.id} · {sub.role}</strong>
                        <div class="form-row" style="gap: 4px;">
                          <span class={`pill ${sub.status === "completed" ? "ok" : sub.status === "running" || sub.status === "queued" ? "warn" : ""}`}>{displayLabel(lang, sub.status)}</span>
                          {sub.readOnly && <span class="pill">{tr(lang, "read-only", "\u53ea\u8bfb")}</span>}
                          {(sub.status === "running" || sub.status === "queued") && (
                            <button
                              class="btn danger sm"
                              onClick={async () => {
                                await api("POST", "/api/subagents/cancel", { id: sub.id });
                                await loadRuntime();
                              }}
                            >{tr(lang, "Cancel", "\u53d6\u6d88")}</button>
                          )}
                        </div>
                      </div>
                      <div class="conv-meta">{sub.backend || "webllm"} · {tr(lang, `turns=${sub.turns} · ops=${sub.opsExecuted}`, `${sub.turns} \u8f6e · ${sub.opsExecuted} \u6b21\u64cd\u4f5c`)} · {sub.elapsedMs || 0}ms</div>
                      {sub.worktreePath && <div class="conv-meta">{tr(lang, "Worktree:", "\u5de5\u4f5c\u6811\uff1a")} <code>{sub.worktreePath}</code></div>}
                    </div>
                  ))}
                </div>
              )}
            </div>
          </>
        )}

        {tab === "general" && (
          <div class="card">
            <h2 class="card-title">{tr(lang, "Desktop Preferences & Runtime", "\u684c\u9762\u504f\u597d\u4e0e\u8fd0\u884c\u65f6\u4fe1\u606f")}</h2>
            <div class="form-row">
              <label style="display: flex; align-items: center; gap: 8px;">
                {tr(lang, "Language", "\u754c\u9762\u8bed\u8a00")}
                <select
                  class="select"
                  value={prefs?.language || "auto"}
                  onChange={(e) => handlePatchPrefs({ language: (e.target as HTMLSelectElement).value as UIPrefs["language"] })}
                >
                  <option value="auto">{tr(lang, "Follow system", "\u8ddf\u968f\u7cfb\u7edf")}</option>
                  <option value="en">English</option>
                  <option value="zh">{"\u7b80\u4f53\u4e2d\u6587"}</option>
                </select>
              </label>
              <label style="display: flex; align-items: center; gap: 8px;">
                {tr(lang, "Theme", "\u4e3b\u9898")}
                <select
                  class="select"
                  value={prefs?.theme || "dark"}
                  onChange={(e) => handlePatchPrefs({ theme: (e.target as HTMLSelectElement).value })}
                >
                  <optgroup label={tr(lang, "Built-in", "\u5185\u7f6e\u4e3b\u9898")}>
                    <option value="dark">{tr(lang, "Dark (Default)", "\u6df1\u8272\uff08\u9ed8\u8ba4\uff09")}</option>
                    <option value="light">{tr(lang, "Light", "\u6d45\u8272")}</option>
                    <option value="system">{tr(lang, "System", "\u8ddf\u968f\u7cfb\u7edf")}</option>
                  </optgroup>
                  {themes.some((t) => t.source !== "builtin") && (
                    <optgroup label={tr(lang, "Compatible Pi Themes", "\u517c\u5bb9 Pi \u4e3b\u9898")}>
                      {themes
                        .filter((t) => t.source !== "builtin")
                        .map((t) => (
                          <option key={t.id} value={t.id}>
                            {t.name} ({displayLabel(lang, t.scope)})
                          </option>
                        ))}
                    </optgroup>
                  )}
                </select>
              </label>
              <label style="display: flex; align-items: center; gap: 6px; cursor: pointer;">
                <input
                  type="checkbox"
                  checked={!!prefs?.alwaysOnTop}
                  onChange={(e) => handlePatchPrefs({ alwaysOnTop: (e.target as HTMLInputElement).checked })}
                />
                {tr(lang, "Always on top", "\u7a97\u53e3\u7f6e\u9876")}
              </label>
            </div>
            <div style="font-size: 12.5px; color: var(--text-2); display: flex; flex-direction: column; gap: 4px;">
              <div>WebNeon <code>{releaseLabel(prefs?.version)}</code> ({tr(lang, "expected Chrome extension", "\u5339\u914d Chrome \u6269\u5c55")} <code>{releaseLabel(prefs?.expectedExtensionVersion)}</code>)</div>
              <div>{tr(lang, "State directory:", "\u6570\u636e\u76ee\u5f55:")} <code>{prefs?.stateDir || "~/.webllm-local-agent"}</code></div>
              <div>{tr(lang, "Extension directory:", "\u6269\u5c55\u76ee\u5f55:")} <code>{prefs?.extensionDir || "-"}</code></div>
            </div>
            <div class="form-row">
              <button class="btn" onClick={handleExportDiag}>{tr(lang, "Export Sanitized Diagnostic Bundle (JSON)", "\u5bfc\u51fa\u8131\u654f\u8bca\u65ad\u5305 (JSON)")}</button>
            </div>
          </div>
        )}

        {tab === "rules" && (
          <div class="card">
            <div class="card-head">
              <div>
                <h2 class="card-title">{tr(lang, "AGENTS.md Rules", "AGENTS.md \u89c4\u5219\u6ce8\u5165")}</h2>
                <div class="conv-meta" style="white-space: normal; margin-top: 2px;">
                  {tr(
                    lang,
                    "New GUI chats load rules by default. CLI tasks require --with-agents. Precedence: ~/.webllm/AGENTS.md → <project>/AGENTS.md → AGENTS.local.md.",
                    "GUI \u666e\u901a\u65b0\u4f1a\u8bdd\u9ed8\u8ba4\u6ce8\u5165\u89c4\u5219\uff0cCLI \u9700\u52a0 --with-agents\u3002\u751f\u6548\u987a\u5e8f\uff1a~/.webllm/AGENTS.md → <\u9879\u76ee>/AGENTS.md → AGENTS.local.md\u3002"
                  )}
                </div>
              </div>
              <div class="form-row">
                <button class={`btn sm ${ruleKind === "webllm" ? "primary" : ""}`} onClick={() => setRuleKind("webllm")}>
                  {tr(lang, "Global ~/.webllm/AGENTS.md", "\u5168\u5c40 ~/.webllm/AGENTS.md")}
                </button>
                <button class={`btn sm ${ruleKind === "project" ? "primary" : ""}`} onClick={() => setRuleKind("project")}>
                  {tr(lang, "Project AGENTS.md", "\u9879\u76ee AGENTS.md")}
                </button>
              </div>
            </div>

            {ruleKind === "project" && (
              <div class="form-row">
                {projects.length > 0 && (
                  <select
                    class="select"
                    value={projects.some((p) => p.path === projectCwd) ? projectCwd : ""}
                    onChange={(e) => {
                      const chosen = (e.target as HTMLSelectElement).value;
                      if (chosen) {
                        setProjectCwd(chosen);
                        void loadRule("project", chosen);
                      }
                    }}
                  >
                    <option value="">{tr(lang, "Pick a registered project...", "\u9009\u62e9\u5df2\u6ce8\u518c\u9879\u76ee...")}</option>
                    {projects.map((p) => (
                      <option key={p.id} value={p.path}>📁 {p.name} — {p.path}</option>
                    ))}
                  </select>
                )}
                <input
                  class="input"
                  style="flex: 1; min-width: 220px;"
                  placeholder={tr(lang, "Project root directory...", "\u8f93\u5165\u6216\u6d4f\u89c8\u9879\u76ee\u6839\u76ee\u5f55...")}
                  value={projectCwd}
                  onInput={(e) => setProjectCwd((e.target as HTMLInputElement).value)}
                />
                <button class="btn sm" onClick={handlePickRuleProjectDir}>{tr(lang, "Browse...", "\u6d4f\u89c8...")}</button>
                <button class="btn sm" disabled={!projectCwd.trim()} onClick={() => void loadRule("project", projectCwd)}>{tr(lang, "Load", "\u52a0\u8f7d")}</button>
              </div>
            )}

            <div class="form-row" style="justify-content: space-between;">
              <div class="conv-meta" style="white-space: normal;">
                {tr(lang, "Active file:", "\u5f53\u524d\u6587\u4ef6:")} <code>{rulePath || (ruleKind === "project" ? tr(lang, "(select a project directory above)", "\uff08\u8bf7\u5148\u5728\u4e0a\u65b9\u9009\u62e9\u9879\u76ee\u76ee\u5f55\uff09") : "-")}</code>
              </div>
              <div class="form-row" style="gap: 6px;">
                <span class="pill">{ruleContent.length} {tr(lang, "chars", "\u5b57\u7b26")} · ~{estimateRoughTokens(ruleContent)} tokens</span>
                {ruleContent !== savedRuleContent && <span class="pill warn">{tr(lang, "Unsaved changes", "\u6709\u672a\u4fdd\u5b58\u4fee\u6539")}</span>}
              </div>
            </div>

            {ruleKind === "project" && ruleDiscovered.length > 0 && (
              <div class="conv-meta" style="white-space: normal;">
                {tr(lang, "Active inheritance chain:", "\u5b9e\u9645\u751f\u6548\u89c4\u5219\u94fe:")} {ruleDiscovered.map((p) => `\`${p}\``).join(" → ")}
              </div>
            )}

            <textarea
              class="code-editor"
              style="min-height: 320px;"
              placeholder={ruleKind === "webllm"
                ? tr(lang, 'Write your global WebNeon rules here, or click "Insert Starter Template" below...', "\u5728\u6b64\u7f16\u5199\u5168\u5c40 WebNeon \u89c4\u5219\uff0c\u6216\u70b9\u51fb\u4e0b\u65b9「\u63d2\u5165\u63a8\u8350\u6a21\u677f」...")
                : tr(lang, "Select a project folder above, then write project-specific build/test/architecture rules here...", "\u5148\u5728\u4e0a\u65b9\u9009\u62e9\u9879\u76ee\u76ee\u5f55\uff0c\u518d\u7f16\u5199\u8be5\u9879\u76ee\u7684\u6784\u5efa/\u6d4b\u8bd5/\u67b6\u6784\u89c4\u8303...")}
              value={ruleContent}
              onInput={(e) => setRuleContent((e.target as HTMLTextAreaElement).value)}
              onKeyDown={(e) => {
                if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
                  e.preventDefault();
                  void handleSaveRule();
                }
              }}
            />
            <div class="form-row" style="justify-content: space-between;">
              <div class="form-row">
                <button
                  class="btn primary"
                  disabled={ruleKind === "project" && !projectCwd.trim()}
                  onClick={handleSaveRule}
                >{tr(lang, "Save Rules (Ctrl+S)", "\u4fdd\u5b58\u89c4\u5219 (Ctrl+S)")}</button>
                <button
                  class="btn sm"
                  onClick={() => {
                    const tpl = ruleKind === "webllm" ? GLOBAL_AGENTS_TEMPLATE : PROJECT_AGENTS_TEMPLATE;
                    if (ruleContent.trim() && !window.confirm(tr(lang, "Replace current editor text with starter template?", "\u786e\u5b9a\u7528\u63a8\u8350\u6a21\u677f\u8986\u76d6\u5f53\u524d\u7f16\u8f91\u5668\u5185\u5bb9\u5417\uff1f"))) return;
                    setRuleContent(tpl);
                  }}
                >{tr(lang, "Insert Starter Template", "\u63d2\u5165\u63a8\u8350\u6a21\u677f")}</button>
              </div>
              <div class="form-row">
                {ruleKind === "webllm" && (
                  <button class="btn sm" onClick={() => void handleOpenManagedDir("rules")}>{tr(lang, "Open Folder", "\u6253\u5f00\u76ee\u5f55")}</button>
                )}
                {ruleKind === "project" && projects.find((p) => p.path === projectCwd) && (
                  <button
                    class="btn sm"
                    onClick={() => void handleOpenManagedDir("project", projects.find((p) => p.path === projectCwd)!.id)}
                  >{tr(lang, "Open Project Folder", "\u6253\u5f00\u9879\u76ee\u76ee\u5f55")}</button>
                )}
              </div>
            </div>
          </div>
        )}

        {tab === "skills" && (
          <div class="card">
            <div class="card-head">
              <div>
                <h2 class="card-title">{tr(lang, `Skills Registry (${skills.length})`, `Skills \u6280\u80fd\u5e93\uff08${skills.length}\uff09`)}</h2>
                <div class="conv-meta" style="white-space: normal; margin-top: 2px;">
                  {tr(
                    lang,
                    "WebNeon sees every registered skill's name & description in its bootstrap index and loads full manuals on demand via @@SKILL <name>.",
                    "WebNeon \u5728\u4f1a\u8bdd\u521d\u59cb\u5316\u7d22\u5f15\u4e2d\u53ef\u89c1\u6240\u6709\u6280\u80fd\u540d\u79f0\u4e0e\u7b80\u4ecb\uff0c\u5e76\u5728\u9700\u8981\u65f6\u901a\u8fc7 @@SKILL <name> \u6309\u9700\u8bfb\u53d6\u5b8c\u6574\u624b\u518c\u3002"
                  )}
                </div>
              </div>
              <div class="form-row">
                <button
                  class="btn primary sm"
                  onClick={() => {
                    setCreatingSkill((v) => !v);
                    setSelectedSkill(null);
                  }}
                >{creatingSkill ? tr(lang, "Close Form", "\u6536\u8d77\u8868\u5355") : tr(lang, "+ New Skill", "+ \u65b0\u5efa\u6280\u80fd")}</button>
                <button class="btn sm" onClick={() => void handleOpenManagedDir("skills")}>{tr(lang, "Open Skills Folder", "\u6253\u5f00\u6280\u80fd\u76ee\u5f55")}</button>
              </div>
            </div>

            <div class="conv-meta" style="white-space: normal;">
              {tr(lang, "Managed directory:", "\u6258\u7ba1\u76ee\u5f55:")} <code>{managedSkillsDir || "~/.webllm/skills"}</code>
              {activeSkillRoots.length > 1 && tr(lang, ` · Scanning ${activeSkillRoots.length} root(s)`, ` · \u6b63\u5728\u626b\u63cf ${activeSkillRoots.length} \u4e2a\u76ee\u5f55`)}
            </div>

            <div class="form-row">
              <input
                class="input"
                style="flex: 1;"
                placeholder={tr(lang, "Mount external skill directory (e.g. ~/.claude/skills or ~/.gemini/config/skills)", "\u6302\u8f7d\u5916\u90e8\u6280\u80fd\u76ee\u5f55\uff08\u5982 ~/.claude/skills \u6216 ~/.gemini/config/skills\uff09")}
                value={newRoot}
                onInput={(e) => setNewRoot((e.target as HTMLInputElement).value)}
              />
              <button class="btn sm" onClick={handlePickExternalSkillDir}>{tr(lang, "Browse...", "\u6d4f\u89c8...")}</button>
              <button
                class="btn primary sm"
                disabled={!newRoot.trim()}
                onClick={() => {
                  const next = [...skillRoots, newRoot.trim()];
                  setNewRoot("");
                  void handleSaveSkillRoots(next);
                }}
              >{tr(lang, "Mount", "\u6302\u8f7d")}</button>
            </div>

            {suggestedRoots.length > 0 && (
              <div class="form-row" style="gap: 6px;">
                <span class="conv-meta">{tr(lang, "Detected on this PC:", "\u68c0\u6d4b\u5230\u672c\u673a\u5df2\u6709\u76ee\u5f55:")}</span>
                {suggestedRoots.map((sr) => (
                  <button
                    key={sr}
                    class="btn sm"
                    onClick={() => void handleSaveSkillRoots([...skillRoots, sr])}
                    title={tr(lang, `Mount ${sr}`, `\u6302\u8f7d ${sr}`)}
                  >{tr(lang, "+ Mount", "+ \u6302\u8f7d")} {sr}</button>
                ))}
              </div>
            )}

            {skillRoots.length > 0 && (
              <div class="form-row" style="gap: 6px;">
                <span class="conv-meta">{tr(lang, "Mounted external roots:", "\u5df2\u6302\u8f7d\u5916\u90e8\u76ee\u5f55:")}</span>
                {skillRoots.map((r) => (
                  <span key={r} class="pill">
                    {r}
                    <button
                      style="border:none;background:none;color:inherit;cursor:pointer;"
                      title={tr(lang, "Unmount directory", "\u53d6\u6d88\u6302\u8f7d")}
                      onClick={() => handleSaveSkillRoots(skillRoots.filter((x) => x !== r))}
                    >×</button>
                  </span>
                ))}
              </div>
            )}

            {creatingSkill && (
              <div class="acct-card" style="gap: 10px; border-color: var(--accent);">
                <strong>{tr(lang, "Create Managed Skill (saved to ~/.webllm/skills/<name>/SKILL.md)", "\u65b0\u5efa\u6258\u7ba1\u6280\u80fd\uff08\u4fdd\u5b58\u81f3 ~/.webllm/skills/<name>/SKILL.md\uff09")}</strong>
                <div class="form-row">
                  <input
                    class="input"
                    placeholder={tr(lang, "Skill name (e.g. code-review)", "\u6280\u80fd\u540d\uff08\u5982 code-review\uff09")}
                    value={draftSkillName}
                    onInput={(e) => setDraftSkillName((e.target as HTMLInputElement).value)}
                  />
                  <input
                    class="input"
                    style="flex: 1;"
                    placeholder={tr(lang, "One-line trigger description (shown in WebNeon skill index)", "\u4e00\u53e5\u8bdd\u89e6\u53d1\u63cf\u8ff0\uff08\u663e\u793a\u5728 WebNeon \u6280\u80fd\u7d22\u5f15\u4e2d\uff09")}
                    value={draftSkillDesc}
                    onInput={(e) => setDraftSkillDesc((e.target as HTMLInputElement).value)}
                  />
                </div>
                <textarea
                  class="code-editor"
                  style="min-height: 180px;"
                  placeholder={tr(lang, "# Workflow Steps\n1. Inspect changed files via @@SH git diff\n2. Check edge cases and test coverage\n3. Report concise findings...", "# \u6267\u884c\u6b65\u9aa4\n1. \u901a\u8fc7 @@SH git diff \u68c0\u67e5\u53d8\u66f4\u6587\u4ef6\n2. \u6392\u67e5\u8fb9\u754c\u6761\u4ef6\u4e0e\u6d4b\u8bd5\u8986\u76d6\n3. \u8f93\u51fa\u7b80\u6d01\u7ed3\u8bba...")}
                  value={draftSkillBody}
                  onInput={(e) => setDraftSkillBody((e.target as HTMLTextAreaElement).value)}
                />
                <div class="form-row">
                  <button class="btn primary sm" disabled={!draftSkillName.trim()} onClick={handleCreateSkill}>
                    {tr(lang, "Save SKILL.md", "\u4fdd\u5b58 SKILL.md")}
                  </button>
                  <button class="btn sm" onClick={() => setCreatingSkill(false)}>{tr(lang, "Cancel", "\u53d6\u6d88")}</button>
                </div>
              </div>
            )}

            <div class="skill-split">
              <div style="display: flex; flex-direction: column; gap: 6px;">
                <input
                  class="input"
                  placeholder={tr(lang, "Filter skills...", "\u641c\u7d22\u6280\u80fd...")}
                  value={skillFilter}
                  onInput={(e) => setSkillFilter((e.target as HTMLInputElement).value)}
                />
                <div style="display: flex; flex-direction: column; gap: 5px; max-height: 400px; overflow-y: auto;">
                  {skills
                    .filter((sk) => {
                      const q = skillFilter.trim().toLowerCase();
                      if (!q) return true;
                      return sk.name.toLowerCase().includes(q) || (sk.description || "").toLowerCase().includes(q);
                    })
                    .map((sk) => (
                      <button
                        key={sk.name}
                        class={`skill-item ${selectedSkill?.name === sk.name ? "active" : ""}`}
                        onClick={() => void openSkillDetail(sk.name)}
                      >
                        <strong style="font-size: 13px; color: var(--text-strong);">{sk.name}</strong>
                        <span class="conv-meta" style="white-space: normal;">{sk.description || sk.path}</span>
                      </button>
                    ))}
                  {skills.length === 0 && (
                    <div class="conv-meta" style="padding: 12px 4px; white-space: normal;">
                      {tr(lang, "No skills found yet. Click + New Skill above or mount an existing local skill directory.", "\u6682\u65e0\u6280\u80fd\u3002\u70b9\u51fb\u4e0a\u65b9「+ \u65b0\u5efa\u6280\u80fd」\u6216\u6302\u8f7d\u672c\u673a\u5df2\u6709\u6280\u80fd\u76ee\u5f55\u3002")}
                    </div>
                  )}
                </div>
              </div>

              <div class="acct-card" style="min-height: 260px;">
                {selectedSkill ? (
                  <>
                    <div class="conv-item-row">
                      <strong>{selectedSkill.name}</strong>
                      <div class="form-row" style="gap: 5px;">
                        <span class={`pill ${selectedSkill.editable ? "ok" : ""}`}>
                          {selectedSkill.editable ? tr(lang, "Managed (editable)", "\u6258\u7ba1\u6280\u80fd\uff08\u53ef\u7f16\u8f91\uff09") : tr(lang, "External (read-only)", "\u5916\u90e8\u6302\u8f7d\uff08\u53ea\u8bfb\uff09")}
                        </span>
                        <button
                          class="btn sm"
                          onClick={async () => {
                            try {
                              await navigator.clipboard.writeText(`@@SKILL ${selectedSkill.name}`);
                              onNotify(tr(lang, `Copied "@@SKILL ${selectedSkill.name}"`, `\u5df2\u590d\u5236 "@@SKILL ${selectedSkill.name}"`));
                            } catch {
                              onNotify(tr(lang, `Use: @@SKILL ${selectedSkill.name}`, `\u4f7f\u7528\uff1a@@SKILL ${selectedSkill.name}`));
                            }
                          }}
                        >{tr(lang, "Copy @@SKILL", "\u590d\u5236 @@SKILL")}</button>
                      </div>
                    </div>
                    <div class="conv-meta" style="white-space: normal;">{tr(lang, "Path:", "\u8def\u5f84:")} <code>{selectedSkill.path}</code></div>
                    <textarea
                      class="code-editor"
                      style="min-height: 280px;"
                      readOnly={!selectedSkill.editable}
                      value={selectedSkill.content}
                      onInput={(e) => {
                        const val = (e.target as HTMLTextAreaElement).value;
                        setSelectedSkill((cur) => (cur ? { ...cur, content: val } : cur));
                      }}
                      onKeyDown={(e) => {
                        if (selectedSkill.editable && (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
                          e.preventDefault();
                          void handleSaveSelectedSkill();
                        }
                      }}
                    />
                    {selectedSkill.editable && (
                      <div class="form-row" style="justify-content: space-between;">
                        <div class="form-row">
                          <button class="btn primary sm" onClick={handleSaveSelectedSkill}>{tr(lang, "Save Skill (Ctrl+S)", "\u4fdd\u5b58\u6280\u80fd (Ctrl+S)")}</button>
                          {selectedSkill.content !== selectedSkill.savedContent && (
                            <span class="pill warn">{tr(lang, "Unsaved", "\u672a\u4fdd\u5b58")}</span>
                          )}
                        </div>
                        <button class="btn danger sm" onClick={handleDeleteSelectedSkill}>{tr(lang, "Move to Recycle Bin", "\u79fb\u5165\u56de\u6536\u7ad9")}</button>
                      </div>
                    )}
                  </>
                ) : (
                  <div class="empty-state" style="padding: 36px 12px;">
                    <div>{tr(lang, "Select a skill on the left to inspect or edit its SKILL.md.", "\u5728\u5de6\u4fa7\u9009\u62e9\u4e00\u4e2a\u6280\u80fd\u4ee5\u67e5\u770b\u6216\u7f16\u8f91\u5176 SKILL.md \u5185\u5bb9\u3002")}</div>
                    <div class="conv-meta" style="white-space: normal;">
                      {tr(lang, "Standard layout: <skill-name>/SKILL.md with YAML frontmatter (name & description).", "\u6807\u51c6\u76ee\u5f55\u7ed3\u6784\uff1a<skill-name>/SKILL.md\uff0c\u9876\u90e8\u5305\u542b YAML frontmatter\uff08name \u4e0e description\uff09\u3002")}
                    </div>
                  </div>
                )}
              </div>
            </div>
          </div>
        )}

        {tab === "plugins" && (
          <>
            <div class="card">
              <div class="card-head">
                <h2 class="card-title">{tr(lang, "Loaded Plugins", "\u5df2\u52a0\u8f7d\u7684\u63d2\u4ef6")} ({plugins.length})</h2>
                <div class="form-row">
                  <input
                    class="input"
                    placeholder={tr(lang, "New global plugin name (e.g. git-helper)", "\u5168\u5c40\u63d2\u4ef6\u540d\u79f0\uff08\u5982 git-helper\uff09")}
                    value={newPluginName}
                    onInput={(e) => setNewPluginName((e.target as HTMLInputElement).value)}
                  />
                  <button
                    class="btn primary sm"
                    disabled={!newPluginName.trim()}
                    onClick={async () => {
                      try {
                        const res = await api<{ path: string }>("POST", "/api/plugins/create", { name: newPluginName.trim(), scope: "global" });
                        setNewPluginName("");
                        await loadPlugins();
                        onNotify(tr(lang, `Scaffolded plugin at: ${res.path}`, `\u5df2\u5728\u6b64\u5904\u521b\u5efa\u63d2\u4ef6\uff1a${res.path}`));
                      } catch (e: any) {
                        onNotify(errorNotice(lang, e));
                      }
                    }}
                  >{tr(lang, "+ New Plugin", "+ \u65b0\u5efa\u63d2\u4ef6")}</button>
                </div>
              </div>
              <div class="conv-meta">
                {tr(lang, "Global plugins:", "\u5168\u5c40\u63d2\u4ef6\u76ee\u5f55\uff1a")} <code>{pluginsDir}</code> · {tr(lang, "Project plugins:", "\u9879\u76ee\u63d2\u4ef6\u76ee\u5f55\uff1a")} <code>&lt;project&gt;/.webllm/plugins/</code>
              <div>{tr(lang, "Supports native plugin.json and Pi extensions (package.json or *.ts).", "\u652f\u6301\u539f\u751f plugin.json \u548c Pi \u6269\u5c55\uff08package.json \u6216 *.ts\uff09\u3002")}</div>
              </div>
              {nodeRuntime && (
                <div class="form-row">
                  <span class={`pill ${nodeRuntime.available ? "ok" : "warn"}`}>
                    {tr(lang, "Pi Extension Sidecar:", "Pi \u6269\u5c55\u8f85\u52a9\u8fdb\u7a0b\uff1a")} {nodeRuntime.available ? `Node ${nodeRuntime.version}${nodeRuntime.supportsStripTs ? tr(lang, " (TS ready)", "\uff08\u652f\u6301 TS\uff09") : ""}` : tr(lang, "Node.js not found", "\u672a\u627e\u5230 Node.js")}
                  </span>
                </div>
              )}
              <div class="grid-cards">
                {plugins.map((pl) => (
                  <div key={pl.name} class="acct-card">
                    <div class="conv-item-row">
                      <strong>{pl.name} {pl.version ? `v${pl.version}` : ""}</strong>
                      <div class="form-row" style="gap: 4px;">
                        {pl.kind && <span class="pill">{pl.kind}</span>}
                        <span class="pill">{displayLabel(lang, pl.scope)}</span>
                        <button
                          class={`btn sm ${pl.enabled ? "primary" : ""}`}
                          onClick={async () => {
                            await api("POST", "/api/plugins/toggle", { name: pl.name, enabled: !pl.enabled });
                            await loadPlugins();
                            onNotify(tr(lang, `Plugin ${pl.name} ${pl.enabled ? "disabled" : "enabled"}`, `${pl.enabled ? "\u5df2\u505c\u7528" : "\u5df2\u542f\u7528"}\u63d2\u4ef6 ${pl.name}`));
                          }}
                        >{pl.enabled ? tr(lang, "Enabled", "\u5df2\u542f\u7528") : tr(lang, "Disabled", "\u5df2\u505c\u7528")}</button>
                      </div>
                    </div>
                    <div class="conv-meta" style="white-space: normal;">{pl.description || pl.path}</div>
                    <div class="conv-meta">
                      {tr(lang, "Tools:", "\u5de5\u5177\uff1a")} {pl.tools?.length || 0} · {tr(lang, "Commands:", "\u547d\u4ee4\uff1a")} {pl.commands?.length || 0}
                      {pl.themes?.length ? tr(lang, ` · Themes: ${pl.themes.length}`, ` · \u4e3b\u9898\uff1a${pl.themes.length}`) : ""}
                      {pl.piHookEvents?.length ? tr(lang, ` · Hooks: ${pl.piHookEvents.join(", ")}`, ` · \u94a9\u5b50\uff1a${pl.piHookEvents.join(", ")}`) : ""}
                    </div>
                    {pl.runtimeWarning && (
                      <div class="conv-meta" style="color: var(--warn); white-space: normal;">
                        {pl.runtimeWarning}
                      </div>
                    )}
                  </div>
                ))}
              </div>
              {plugins.length === 0 && <div class="conv-meta">{tr(lang, "No plugins installed. Enter a name and click + New Plugin to create a plugin.json with sample tools, commands and hooks.", "\u5c1a\u672a\u5b89\u88c5\u63d2\u4ef6\u3002\u8f93\u5165\u540d\u79f0\u5e76\u70b9\u51fb\u300c+ \u65b0\u5efa\u63d2\u4ef6\u300d\uff0c\u5373\u53ef\u751f\u6210\u5305\u542b\u5de5\u5177\u3001\u547d\u4ee4\u548c\u94a9\u5b50\u793a\u4f8b\u7684 plugin.json\u3002")}</div>}
            </div>

            <div class="card">
              <h2 class="card-title">{tr(lang, "Prompt Templates", "\u6307\u4ee4\u6a21\u677f")} ({prompts.length})</h2>
              <div class="conv-meta">{tr(lang, "Directory:", "\u76ee\u5f55\uff1a")} <code>{promptsDir}</code>
              <div>{tr(lang, "Add *.md files to register /<name> commands. Variables:", "\u6dfb\u52a0 *.md \u6587\u4ef6\u4ee5\u6ce8\u518c /<name> \u547d\u4ee4\u3002\u53ef\u7528\u53d8\u91cf\uff1a")} <code>{"{{args}}"}</code> / <code>{"{{cwd}}"}</code> / <code>{"{{project}}"}</code></div>
            </div>
              <div style="display: flex; flex-direction: column; gap: 6px;">
                {prompts.map((pt) => (
                  <div key={pt.name} class="acct-card" style="padding: 9px 12px;">
                    <div class="conv-item-row">
                      <strong>/{pt.name}</strong>
                      <span class="pill">{displayLabel(lang, pt.scope)}</span>
                    </div>
                    <div class="conv-meta">{pt.description || pt.path}</div>
                  </div>
                ))}
              </div>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
