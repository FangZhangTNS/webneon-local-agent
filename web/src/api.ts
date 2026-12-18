export interface DirectStep {
  kind: string;
  op?: string;
  command?: string;
  cwd?: string;
  exitCode?: number;
  elapsedMs?: number;
  ok: boolean;
  output?: string;
  error?: string;
  timestamp: string;
}

export interface DirectMessage {
  id: string;
  seq: number;
  role: "user" | "assistant" | "system";
  content: string;
  attachments?: string[];
  steps?: DirectStep[];
  checkpointId?: string;
  retracted?: boolean;
  elapsedMs?: number;
  aborted?: boolean;
  error?: string;
  timestamp: string;
}

export interface DirectLocalDBSummary {
  sessionId?: string;
  accountId?: string;
  authUser: number;
  hasAuthUser?: boolean;
  cloudUrl?: string;
  cloudChatId?: string;
  messageCount: number;
  totalChars: number;
  estimatedTokens: number;
  syncStatus: string;
  recoveryCount: number;
  lastRecoveryReason?: string;
}

export interface DirectSession {
  key: string;
  room: string;
  actor: string;
  title?: string;
  backend: string;
  cwd?: string;
  mode?: string;
  bootstrapped: boolean;
  compactionCount?: number;
  localDb?: DirectLocalDBSummary;
  onlineStatus?: string;
  estimatedTokens: number;
  contextLimit: number;
  autoCompactThreshold?: number;
  running: boolean;
  compacting?: boolean;
  turns: number;
  messageCount: number;
  lastMessage?: string;
  updatedAt?: string;
  pinned?: boolean;
  unreadCount?: number;
}

export interface DirectArchiveEntry {
  id: string;
  project: string;
  projectLabel: string;
  room: string;
  actor: string;
  turns: number;
  messageCount: number;
  lastMessage?: string;
  archivedAt: string;
}

export interface DirectArchiveGroup {
  project: string;
  projectLabel: string;
  count: number;
  items: DirectArchiveEntry[];
}

export interface WebLLMAccount {
  id: string;
  label: string;
  email?: string;
  profileId?: string;
  authUser: number;
  status: string;
  cooldownUntil?: string;
  priority: number;
  totalTurns: number;
  failCount: number;
  enabled: boolean;
  plan?: string;
  planEvidence?: string;
  isNeon?: boolean;
  activeWorkers?: string[];
  verifiedConcurrency?: number;
  layout?: string;
  progress?: { jobId: string; phase: string; turn: number; queueMs: number; updatedAt: string; causeCode?: string }[];
  lastVerifiedAt?: string;
  lastCheckedAt?: string;
  introPage?: boolean;
  verificationRequired?: boolean;
  bindingError?: string;
}

export interface ChromeProfileInfo {
  buildVerified?: boolean;
  buildId?: string;
  profileId: string;
  source?: "chrome" | "isolated" | "connected";
  label?: string;
  emailHint?: string;
  chromeProfileDir?: string;
  profileDir?: string;
  isolated: boolean;
  connected: boolean;
  extensionInstalled?: boolean;
  installedExtensionId?: string;
  primary?: boolean;
  extensionId?: string;
  version?: string;
  connectedAt?: string;
  lastSeenAt?: string;
  accountCount?: number;
}

export interface PoolPolicy {
  strategy: string;
  activeAccountId: string;
  autoFailover: boolean;
  skipFree: boolean;
  cooldownMinutes: number;
  maxConcurrentPerAccount: number;
  maskEmails: boolean;
}

export interface AccountPoolSnapshot {
  accounts: WebLLMAccount[];
  policy: PoolPolicy;
  stats: {
    total: number;
    healthy: number;
    active: number;
    busy: number;
    cooldown: number;
    exhausted: number;
    needsLogin: number;
    disabled: number;
    activeWorkers: number;
  };
  extConnected: boolean;
  extVersion?: string;
  profiles?: ChromeProfileInfo[];
  updatedAt: string;
}

export interface ExtStatus {
  addr?: string;
  connected: boolean;
  version?: string;
  extensionId?: string;
  profiles?: Array<{
    profileId: string;
    profileLabel?: string;
    extensionId?: string;
    version?: string;
    connectedAt?: string;
    lastSeenAt?: string;
    primary?: boolean;
  }>;
  defaultProfileConflict?: boolean;
  defaultProfileConflictHint?: string;
  lastOriginRejectAt?: string;
  lastOriginRejectId?: string;
  lastOriginRejectHint?: string;
  portConflict?: boolean;
  preferredAddr?: string;
  authEnabled?: boolean;
  domContracts?: {
    healthy: boolean;
    status: string;
    adapterVersion?: string;
    alertCount: number;
  };
}

export interface UIPrefs {
  theme: string;
  language: "auto" | "zh" | "en";
  alwaysOnTop: boolean;
  version?: string;
  stateDir?: string;
  extensionDir?: string;
  cliPath?: string;
  hostSkillDir?: string;
  expectedExtensionVersion?: string;
  updateManifestUrl?: string;
}

export interface ThemeInfo {
  id: string;
  name: string;
  source: "builtin" | "pi-theme" | "pi-package" | "custom";
  scope: "builtin" | "global" | "project" | "pi";
  appearance: "dark" | "light" | "system";
  cssVars?: Record<string, string>;
  customCss?: string;
  preview?: string[];
  path?: string;
}

export interface NodeRuntimeInfo {
  available: boolean;
  path?: string;
  version?: string;
  major?: number;
  supportsStripTs: boolean;
}

export interface RegisteredSkill {
  name: string;
  description: string;
  path: string;
}

export interface ChatSearchHit {
  scope: string;
  room: string;
  actor?: string;
  sender: string;
  archiveId?: string;
  excerpt: string;
  timestamp: string;
}

export interface Project {
  id: string;
  name: string;
  path: string;
  defaultMode: string;
  description?: string;
  pinned?: boolean;
  active?: boolean;
  isGitRepo?: boolean;
  hasAgentsMd?: boolean;
  pluginCount?: number;
  promptCount?: number;
  sessionCount?: number;
}

export interface PluginTool {
  name: string;
  description?: string;
  command?: string;
  readOnly?: boolean;
  runtime?: string;
  entry?: string;
}

export interface PluginCommand {
  name: string;
  description?: string;
  template?: string;
  mode?: string;
  runtime?: string;
  entry?: string;
}

export interface PluginInfo {
  name: string;
  version?: string;
  description?: string;
  kind?: "native" | "pi-package" | "pi-extension";
  scope: "global" | "project" | "pi";
  enabled: boolean;
  tools?: PluginTool[];
  commands?: PluginCommand[];
  hooks?: {
    beforeTurn?: string;
    afterTurn?: string;
    beforeShell?: string;
    afterShell?: string;
  };
  piHookEvents?: string[];
  themes?: string[];
  extensions?: string[];
  runtimeWarning?: string;
  path: string;
}

export interface PromptTemplate {
  name: string;
  description?: string;
  scope: "global" | "project" | "pi";
  body: string;
  path: string;
}

export interface LLMProviderSummary {
  id: string;
  name: string;
  kind: "openai" | "anthropic" | "gemini" | "ollama";
  baseUrl?: string;
  defaultModel?: string;
  hasApiKey: boolean;
  apiKeyHint?: string;
  timeoutSec?: number;
  enabled: boolean;
}

export interface SecurityPolicy {
  mode: "auto" | "ask" | "read-only";
  approvalTimeoutSec: number;
  allowShellPrefixes?: string[];
  denyPatterns?: string[];
}

export interface ApprovalRequest {
  id: string;
  sessionKey: string;
  room?: string;
  actor?: string;
  op: string;
  summary: string;
  detail?: string;
  cwd?: string;
  risk: "low" | "medium" | "high";
  reason?: string;
  createdAt: string;
  expiresAt: string;
}

export interface MCPServerSummary {
  name: string;
  transport: "stdio" | "http";
  command?: string;
  argsCount?: number;
  urlSafe?: string;
  envKeys?: string[];
  headerKeys?: string[];
  enabled: boolean;
  source: string;
  managed?: boolean;
}

export interface MCPTool {
  server: string;
  name: string;
  qualifiedName: string;
  description?: string;
  readOnlyHint?: boolean;
}

export interface SubagentRecord {
  id: string;
  parentRoom?: string;
  parentActor?: string;
  role: string;
  prompt: string;
  status: string;
  backend?: string;
  model?: string;
  cwd?: string;
  worktreePath?: string;
  readOnly?: boolean;
  turns: number;
  opsExecuted: number;
  diffStat?: string;
  summary?: string;
  error?: string;
  startedAt: string;
  finishedAt?: string;
  elapsedMs?: number;
}

let cachedToken = "";

export function getAuthToken(): string {
  if (cachedToken) return cachedToken;
  const params = new URLSearchParams(window.location.search);
  const fromQuery = params.get("token") || "";
  if (fromQuery) {
    cachedToken = fromQuery;
  }
  return cachedToken;
}

export async function api<T = any>(
  method: string,
  path: string,
  body?: unknown,
  opts?: { signal?: AbortSignal }
): Promise<T> {
  const headers: Record<string, string> = {};
  const tok = getAuthToken();
  if (tok) headers["X-WLA-Token"] = tok;
  if (body !== undefined) headers["Content-Type"] = "application/json";

  const resp = await fetch(path, {
    method,
    headers,
    credentials: "same-origin",
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal: opts?.signal,
  });
  const payload = await resp.json().catch(() => null);
  if (!resp.ok || !payload || !payload.ok) {
    const msg =
      payload?.error?.message ||
      payload?.message ||
      `HTTP ${resp.status}`;
    throw Object.assign(new Error(msg), { code: payload?.error?.code, status: resp.status });
  }
  return payload.data as T;
}

export function withTokenURL(path: string): string {
  const tok = getAuthToken();
  if (!tok) return path;
  const sep = path.includes("?") ? "&" : "?";
  return `${path}${sep}token=${encodeURIComponent(tok)}`;
}
