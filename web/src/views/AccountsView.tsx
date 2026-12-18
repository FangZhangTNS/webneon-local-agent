import { useEffect, useRef, useState } from "preact/hooks";
import {
  api,
  type AccountPoolSnapshot,
  type ExtStatus,
  type UIPrefs,
} from "../api";
import { displayLabel, releaseLabel, tr, type Lang } from "../i18n";
import { HostSetup } from "./HostSetup";

interface Props {
  lang: Lang;
  extStatus: ExtStatus | null;
  prefs: UIPrefs | null;
  onRefreshGlobal: () => void;
  onNotify: (msg: string) => void;
}

interface Readiness {
  ready: boolean;
  code?: string;
  accountId?: string;
  profileId?: string;
}

function setupHint(lang: Lang, status: Readiness | null): string {
  if (!status) return tr(lang, "Checking local service...", "\u6b63\u5728\u68c0\u67e5\u672c\u5730\u670d\u52a1…");
  if (status.ready) return tr(lang, "Ready for a read-only task", "\u53ef\u4ee5\u63a5\u6536\u53ea\u8bfb\u4efb\u52a1");
  switch (status.code) {
    case "EXT_NOT_CONNECTED":
      return tr(lang, "Waiting for WebNeon Bridge. Complete step 1 in Chrome.", "\u7b49\u5f85 WebNeon Bridge \u8fde\u63a5\u3002\u8bf7\u5728 Chrome \u4e2d\u5b8c\u6210\u7b2c 1 \u6b65\u3002");
    case "EXT_PROFILE_NOT_CONNECTED":
      return tr(lang, "Open the selected Chrome profile. Check that its extension matches this package and reload it when idle.", "\u6253\u5f00\u6240\u9009\u8d26\u53f7\u5bf9\u5e94\u7684 Chrome \u914d\u7f6e\uff0c\u6838\u5bf9\u6269\u5c55\u6765\u81ea\u540c\u4e00\u5b89\u88c5\u5305\uff0c\u7a7a\u95f2\u65f6\u91cd\u65b0\u52a0\u8f7d\u3002");
    case "NO_PAID_ACCOUNT":
      return tr(lang, "No eligible paid account. Check the account plan and slot policy below.", "\u672a\u627e\u5230\u7b26\u5408\u6761\u4ef6\u7684\u4ed8\u8d39\u8d26\u53f7\u3002\u8bf7\u68c0\u67e5\u4e0b\u65b9\u8d26\u53f7\u7684\u5957\u9910\u548c\u9009\u62e9\u7b56\u7565\u3002");
    case "ACCOUNT_AT_CAPACITY":
      return tr(lang, "The slot is busy. Wait for the current job to finish.", "\u8d26\u53f7\u6b63\u5728\u6267\u884c\u4efb\u52a1\u3002\u8bf7\u7b49\u5f53\u524d\u4efb\u52a1\u7ed3\u675f\u3002");
    case "STORE_UNAVAILABLE":
      return tr(lang, "Check the data directory and run wla doctor.", "\u8bf7\u68c0\u67e5\u6570\u636e\u76ee\u5f55\u548c\u78c1\u76d8\u7a7a\u95f4\uff0c\u518d\u8fd0\u884c wla doctor\u3002");
    case "AUTH_REQUIRED":
      return tr(lang, "Reopen WebNeon from the matching installation to refresh authentication.", "\u8ba4\u8bc1\u5931\u8d25\uff0c\u8bf7\u4ece\u5bf9\u5e94\u5b89\u88c5\u76ee\u5f55\u91cd\u65b0\u6253\u5f00 WebNeon\u3002");
    case "CHECK_FAILED":
      return tr(lang, "Readiness check failed. Retry or inspect wla doctor.", "\u68c0\u67e5\u5931\u8d25\uff0c\u8bf7\u91cd\u65b0\u68c0\u67e5\u6216\u8fd0\u884c wla doctor \u67e5\u770b\u8be6\u60c5\u3002");
    case "SERVICE_OFFLINE":
      return tr(lang, "Cannot reach the local service. Check wla status and start it with wla ensure if offline.", "\u65e0\u6cd5\u8fde\u63a5\u672c\u5730\u670d\u52a1\u3002\u7528 wla status \u68c0\u67e5\uff0c\u79bb\u7ebf\u65f6\u8fd0\u884c wla ensure\u3002");
    case "ACCOUNT_NOT_VERIFIED":
    case "ACCOUNT_UNAVAILABLE":
    case "ACCOUNT_NOT_FOUND":
    case "NO_HEALTHY_ACCOUNT":
      return tr(lang, "Sign in, scan for accounts and verify the selected account in step 2.", "\u8bf7\u5728\u7b2c 2 \u6b65\u767b\u5f55\u3001\u626b\u63cf\u5e76\u68c0\u67e5\u6240\u9009\u8d26\u53f7\u3002");
    default:
      return tr(lang, "Run wla init to inspect the next setup step.", "\u8fd0\u884c wla init \u67e5\u770b\u4e0b\u4e00\u6b65\u64cd\u4f5c\u3002");
  }
}

export function AccountsView({ lang, extStatus, prefs, onRefreshGlobal, onNotify }: Props) {
  const [pool, setPool] = useState<AccountPoolSnapshot | null>(null);
  const poolRequest = useRef(0);
  const applySnapshot = (snapshot: AccountPoolSnapshot) => {
    // A GET started before a scan completed may still contain the old verification.
    poolRequest.current++;
    setPool(snapshot);
  };
  const [busy, setBusy] = useState(false);
  const [selectedProfile, selectProfile] = useState("");
  const [feedback, setFeedback] = useState("");
  const [guideOpen, setGuideOpen] = useState(false);
  const [pendingDelete, setPendingDelete] = useState("");
  const [checking, setChecking] = useState(false);
  const [confirmed, setConfirmed] = useState("");
  const showFailure = (e: { code?: string; message?: string }) => {
    const help = e.code === "EXT_SCAN_FAILED"
      ? tr(lang, "Scan failed. Check Chrome login and reconnect the extension.", "\u626b\u63cf\u5931\u8d25\uff0c\u8bf7\u68c0\u67e5 Chrome \u767b\u5f55\u72b6\u6001\u5e76\u91cd\u65b0\u8fde\u63a5\u6269\u5c55\u3002")
      : tr(lang, "Operation failed. Check the profile and account before trying again.", "\u64cd\u4f5c\u5931\u8d25\uff0c\u8bf7\u68c0\u67e5\u6d4f\u89c8\u5668\u914d\u7f6e\u548c\u8d26\u53f7\u72b6\u6001\u540e\u91cd\u8bd5\u3002");
    const msg = `${help} ${e.code || ""} ${e.message || ""}`;
    setFeedback(msg);
    onNotify(msg);
  };
  const [readiness, setReadiness] = useState<Readiness | null>(null);
  const request = useRef<AbortController | null>(null);
  const checkReady = async () => {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setChecking(true);
    const timeout = window.setTimeout(() => controller.abort(), 8000);
    try {
      const status = await api<Readiness>("GET", "/api/bridge/ready?preset=review", undefined, { signal: controller.signal });
      if (!controller.signal.aborted) setReadiness(status);
    } catch (e: any) {
      if (request.current === controller) setReadiness({ ready: false, code: e.status === 401 || e.status === 403 ? "AUTH_REQUIRED" : e.status ? "CHECK_FAILED" : "SERVICE_OFFLINE" });
    } finally {
      window.clearTimeout(timeout);
      if (request.current === controller) setChecking(false);
    }
  };
  useEffect(() => {
    void checkReady();
    return () => { request.current?.abort(); request.current = null; };
  }, [extStatus?.connected, extStatus?.extensionId, extStatus?.version, extStatus?.profiles?.length, pool?.policy.activeAccountId, pool?.policy.skipFree, pool?.stats.healthy, pool?.stats.activeWorkers, pool?.profiles?.map(p => `${p.profileId}:${p.connected}:${p.buildVerified}`).join(), pool?.accounts.map(a => `${a.id}:${a.status}:${a.lastCheckedAt}`).join()]);
  const [launchingProfile, setLaunchingProfile] = useState(false);
  const [newProfileId, setNewProfileId] = useState("pro-1");
  const [showAllChromeProfiles, setShowAllChromeProfiles] = useState(false);
  const [lastLaunched, setLastLaunched] = useState<{
    mode: string;
    profileId: string;
    chromeProfileDir?: string;
    profileDir?: string;
    extensionDir: string;
  } | null>(null);
  const [authTokenInput, setAuthTokenInput] = useState("");
  const [generatedToken, setGeneratedToken] = useState("");
  const [authBusy, setAuthBusy] = useState(false);
  useEffect(() => {
    if (!generatedToken) return;
    const timer = window.setTimeout(() => setGeneratedToken(""), 60000);
    return () => window.clearTimeout(timer);
  }, [generatedToken]);
  const [authInfo, setAuthInfo] = useState<{ enabled?: boolean; tokenPreview?: string; source?: string } | null>(null);

  const loadPool = async () => {
    const id = ++poolRequest.current;
    try {
      const [p, a] = await Promise.all([
        api<AccountPoolSnapshot>("GET", "/api/accounts/webllm"),
        api<any>("GET", "/api/ext/auth"),
      ]);
      if (id !== poolRequest.current) return;
      setPool(p);
      setAuthInfo(a);
    } catch (e: any) {
      if (id === poolRequest.current) showFailure(e);
    }
  };

  useEffect(() => {
    const timer = window.setInterval(() => {
      void loadPool();
    }, 5000);
    return () => window.clearInterval(timer);
  }, []);

  useEffect(() => {
    void loadPool();
  }, [extStatus?.connected, extStatus?.profiles?.length, extStatus?.extensionId]);

  const profiles = (pool?.profiles || []).filter(p => p.connected);
  const target = profiles.length === 1 ? profiles[0].profileId : profiles.find(p => p.profileId === selectedProfile)?.profileId;
  const handleScan = async (profileId?: string, all = false) => {
    if (busy || !extStatus?.connected || (!all && !profiles.some(p => p.profileId === profileId))) return;
    if (all && !window.confirm(tr(lang, "Scan and import accounts from ALL connected Chrome profiles?", "\u786e\u5b9a\u626b\u63cf\u5e76\u5bfc\u5165\u6240\u6709\u5df2\u8fde\u63a5 Chrome \u914d\u7f6e\u4e2d\u7684\u8d26\u53f7\uff1f"))) return;
    setBusy(true);
    setFeedback(tr(lang, "Scanning signed-in accounts. Keep Chrome open.", "\u6b63\u5728\u626b\u63cf\u5df2\u767b\u5f55\u8d26\u53f7\uff0c\u8bf7\u4fdd\u6301 Chrome \u5f00\u542f\u3002"));
    try {
      const body: Record<string, any> = { maxSlot: 8, import: true };
      if (profileId) body.profileId = profileId;
      const res = await api<any>("POST", "/api/accounts/webllm/scan", body);
      applySnapshot(res.snapshot);
      void checkReady();
      const count = res.added + res.updated;
      const msg = count ? tr(lang, `${count} accounts imported or updated. Select and verify the intended account.`, `\u5df2\u5bfc\u5165\u6216\u66f4\u65b0 ${count} \u4e2a\u8d26\u53f7\uff0c\u8bf7\u5728\u5217\u8868\u9009\u62e9\u5e76\u68c0\u67e5\u76ee\u6807\u8d26\u53f7\u3002`)
        : tr(lang, "No accounts imported. Verify the selected Chrome profile, sign in to Gemini, complete any verification and scan again.", "\u6ca1\u6709\u5bfc\u5165\u8d26\u53f7\u3002\u8bf7\u6838\u5bf9\u6240\u9009 Chrome \u914d\u7f6e\uff0c\u767b\u5f55 Gemini \u5e76\u5b8c\u6210\u4eba\u5de5\u9a8c\u8bc1\u540e\u91cd\u65b0\u626b\u63cf\u3002") + (res.stoppedReason ? ` (${res.stoppedReason})` : "");
      setFeedback(msg);
      onNotify(msg);
    } catch (e: any) {
      showFailure(e);
    } finally {
      setBusy(false);
    }
  };

  const handleLaunchProfile = async (rawId: string, chromeProfileDir?: string) => {
    const profileId = rawId.trim();
    const chromeDir = (chromeProfileDir || "").trim();
    if (!chromeDir && !profileId) {
      onNotify(tr(lang, "Enter a profile name such as pro-1 or pro-2", "\u8bf7\u8f93\u5165\u9694\u79bb\u914d\u7f6e\u540d\uff0c\u4f8b\u5982 pro-1 \u6216 pro-2"));
      return;
    }
    setLaunchingProfile(true);
    try {
      const payload: Record<string, string> = {};
      if (profileId) payload.profileId = profileId;
      if (chromeDir) payload.chromeProfileDir = chromeDir;
      const res = await api<{
        mode?: string;
        profileId: string;
        chromeProfileDir?: string;
        profileDir?: string;
        extensionDir: string;
      }>("POST", "/api/accounts/webllm/profiles/launch", payload);
      setLastLaunched({
        mode: res.mode || (chromeDir ? "chrome-existing" : "isolated"),
        profileId: res.profileId,
        chromeProfileDir: res.chromeProfileDir,
        profileDir: res.profileDir,
        extensionDir: res.extensionDir,
      });
      if (!chromeDir) {
        // Advance suggested name (pro-1 -> pro-2) for convenience.
        const m = res.profileId.match(/^([a-zA-Z_-]+?)(\d+)$/);
        if (m) {
          setNewProfileId(`${m[1]}${Number(m[2]) + 1}`);
        }
      }
      onNotify(
        chromeDir
          ? tr(
              lang,
              `Opened your Chrome profile "${chromeDir}" as "${res.profileId}". Once connected, click Scan Profile.`,
              `\u5df2\u6253\u5f00\u4f60\u7684 Chrome \u914d\u7f6e\u300c${chromeDir}\u300d\u5e76\u81ea\u52a8\u7ed1\u5b9a\u4e3a\u300c${res.profileId}\u300d\u3002\u8fde\u4e0a\u540e\u70b9\u51fb\u300c\u626b\u63cf\u6b64\u914d\u7f6e\u300d\u5373\u53ef\u3002`
            )
          : tr(
              lang,
              `Launched isolated Chrome profile "${res.profileId}". Sign in to ONE Google account there.`,
              `\u5df2\u542f\u52a8\u72ec\u7acb\u9694\u79bb Chrome \u914d\u7f6e\u300c${res.profileId}\u300d\u3002\u8bf7\u4ec5\u5728\u8be5\u7a97\u53e3\u767b\u5f55\u4e00\u4e2a Google \u8d26\u53f7\u3002`
            )
      );
      await loadPool();
      onRefreshGlobal();
    } catch (e: any) {
      showFailure(e);
    } finally {
      setLaunchingProfile(false);
    }
  };

  const handleProbe = async (accountId?: string) => {
    if (!accountId && !window.confirm(tr(lang, "Check every registered account in Chrome?", "\u786e\u5b9a\u5728 Chrome \u4e2d\u68c0\u67e5\u6240\u6709\u5df2\u6dfb\u52a0\u7684\u8d26\u53f7\uff1f"))) return;
    setBusy(true);
    setFeedback(tr(lang, "Checking account access…", "\u6b63\u5728\u68c0\u67e5\u8d26\u53f7\u6743\u9650…"));
    try {
      const res = await api<any>("POST", "/api/accounts/webllm/probe", accountId ? { accountId } : { all: true });
      applySnapshot(res.snapshot);
      void checkReady();
      const failed = !res.results?.length || res.results.some((r: {error?: string; signedIn?: boolean; isNeon?: boolean; layout?: string}) => r.error || !r.signedIn || !r.isNeon || !r.layout);
      const msg = failed ? tr(lang, "Check the account below for login, verification or Neon access issues.", "\u8bf7\u67e5\u770b\u4e0b\u65b9\u8d26\u53f7\u63d0\u793a\uff0c\u68c0\u67e5\u767b\u5f55\u3001\u4eba\u5de5\u9a8c\u8bc1\u548c Neon \u6743\u9650\u3002") : tr(lang, "Account checked. Verify readiness above.", "\u8d26\u53f7\u68c0\u67e5\u7ed3\u675f\uff0c\u8bf7\u67e5\u770b\u4e0a\u65b9\u5c31\u7eea\u72b6\u6001\u3002");
      onNotify(msg);
      setFeedback(msg);
    } catch (e: any) {
      showFailure(e);
    } finally {
      setBusy(false);
    }
  };

  const handleSwitch = async (accountId: string) => {
    try {
      const res = await api<any>("POST", "/api/accounts/webllm/switch", { accountId });
      applySnapshot(res.snapshot);
      onNotify(tr(lang, `Selected ${accountId}`, `\u5df2\u9009\u62e9\u8d26\u53f7 ${accountId}`));
    } catch (e: any) {
      showFailure(e);
    }
  };

  const handleDelete = async (id: string) => {
    if (pendingDelete !== id || busy) return;
    setBusy(true);
    try {
      const res = await api<any>("POST", "/api/accounts/webllm/delete", { id });
      applySnapshot(res.snapshot);
      onNotify(tr(lang, `Removed ${id} from WebNeon`, `\u5df2\u4ece WebNeon \u79fb\u9664 ${id}`));
    } catch (e: any) {
      showFailure(e);
    } finally {
      setPendingDelete("");
      setBusy(false);
    }
  };

  const handleOpenChrome = async (accountId: string) => {
    try {
      await api("POST", "/api/accounts/webllm/open", { accountId, focused: true });
      onNotify(tr(lang, "Opened account in Chrome", "\u5df2\u5728 Chrome \u6253\u5f00\u8d26\u53f7"));
    } catch (e: any) {
      showFailure(e);
    }
  };

  const handleUpdatePolicy = async (patch: Record<string, any>) => {
    try {
      const res = await api<any>("POST", "/api/accounts/webllm/policy", patch);
      applySnapshot(res.snapshot);
      onNotify(tr(lang, "Policy saved", "\u5df2\u4fdd\u5b58\u8d26\u53f7\u7b56\u7565"));
    } catch (e: any) {
      showFailure(e);
    }
  };

  const handleOpenExtDir = async () => {
    try {
      const res = await api<{ dir: string }>("POST", "/api/system/open-extension-dir", {});
      onNotify(tr(lang, `Opened ${res.dir}`, `\u5df2\u6253\u5f00 ${res.dir}`));
    } catch (e: any) {
      showFailure(e);
    }
  };

  const handleCopyExtDir = async () => {
    const dir = prefs?.extensionDir || "";
    if (!dir) {
      onNotify(tr(lang, "Extension folder unavailable", "\u6269\u5c55\u76ee\u5f55\u4e0d\u53ef\u7528"));
      return;
    }
    try {
      await navigator.clipboard.writeText(dir);
      onNotify(tr(lang, "Extension path copied", "\u5df2\u590d\u5236\u6269\u5c55\u8def\u5f84"));
    } catch {
      onNotify(dir);
    }
  };

  const handleResetPinnedOrigin = async () => {
    try {
      await api("POST", "/api/ext/reset-origin", {});
      onNotify(
        tr(
          lang,
          "Pinned extension origin cleared. Click Reconnect in your Chrome extension popup (or wait 2 seconds).",
          "\u5df2\u6e05\u9664\u6269\u5c55\u6765\u6e90\u9501\u5b9a\u3002\u8bf7\u5728 Chrome \u6269\u5c55\u5f39\u7a97\u70b9\u51fb\u300c\u91cd\u65b0\u8fde\u63a5\u300d\uff08Reconnect\uff09\uff0c\u6216\u7b49\u5f85 2 \u79d2\u81ea\u52a8\u91cd\u8fde\u3002"
        )
      );
      onRefreshGlobal();
      await loadPool();
    } catch (e: any) {
      showFailure(e);
    }
  };

  const handleExtAuthAction = async (action: "generate" | "set" | "clear") => {
    if (authBusy) return;
    setAuthBusy(true);
    try {
      const body: any = { action };
      if (action === "set") body.token = authTokenInput.trim();
      const { token, ...status } = await api<any>("POST", "/api/ext/auth", body);
      setAuthInfo(status);
      setGeneratedToken(action === "generate" ? token || "" : "");
      setAuthTokenInput("");
      onNotify(action === "clear" ? tr(lang, "Authentication disabled", "\u5df2\u5173\u95ed\u4ee4\u724c\u8ba4\u8bc1") : tr(lang, "Token updated. Paste it into the extension popup.", "\u5df2\u66f4\u65b0\u4ee4\u724c\uff0c\u8bf7\u7c98\u8d34\u5230\u6269\u5c55\u5f39\u7a97\u3002"));
      onRefreshGlobal();
    } catch (e: any) {
      showFailure(e);
    } finally {
      setAuthBusy(false);
    }
  };

  const planBadge = (plan?: string) => {
    switch ((plan || "").toLowerCase()) {
      case "ultra": return "accent";
      case "pro": return "ok";
      case "plus": return "ok";
      case "free": return "warn";
      default: return "";
    }
  };

  const readyOfflineProfiles = (pool?.profiles || []).filter(
    (p) => !p.connected && (Boolean(p.extensionInstalled) || (p.accountCount || 0) > 0)
  );
  const primaryReadyOffline = readyOfflineProfiles[0] || null;

  const ready = !!readiness?.ready && !!extStatus?.connected && !!readiness.accountId && !!readiness.profileId;
  const current = pool?.accounts.find(a => a.id === readiness?.accountId);
  const confirmationKey = JSON.stringify([prefs?.cliPath, readiness?.accountId, readiness?.profileId]);
  const savedKey = () => { try { return localStorage.getItem("webneon.preview") || ""; } catch { return ""; } };
  const done = ready && (confirmed || savedKey()) === confirmationKey;
  const togglePreview = () => {
    const value = done ? "pending" : confirmationKey;
    setConfirmed(value);
    try { localStorage.setItem("webneon.preview", value); } catch { /* session only */ }
    setGuideOpen(false);
  };
  const showGuide = !ready || guideOpen;
  const scan = <div class="form-row">
    {profiles.length > 1 && <select class="select" aria-label={tr(lang, "Chrome profile", "Chrome \u914d\u7f6e")} value={target || ""} onChange={e => selectProfile(e.currentTarget.value)}>
      <option value="">{tr(lang, "Choose a Chrome profile", "\u8bf7\u9009\u62e9 Chrome \u914d\u7f6e")}</option>
      {profiles.map(p => <option key={p.profileId} value={p.profileId}>{p.label || p.profileId} · {p.profileId}</option>)}
    </select>}
    <button class="btn primary sm" disabled={busy || !extStatus?.connected || !target} onClick={() => handleScan(target)}>{tr(lang, "Scan accounts", "\u626b\u63cf\u8d26\u53f7")}</button>
    {profiles.length > 1 && <button class="btn sm" disabled={busy || !extStatus?.connected} onClick={() => handleScan(undefined, true)}>{tr(lang, "Scan all connected profiles", "\u626b\u63cf\u6240\u6709\u5df2\u8fde\u63a5\u914d\u7f6e")}</button>}
  </div>;
  return (
    <div class="page-scroll">
      <div class="page-container">
        <div class="card">
          <div class="card-head">
            <h2 class="card-title">{ready ? tr(lang, "WebNeon · Bridge ready", "WebNeon · \u6865\u63a5\u5c31\u7eea") : tr(lang, "Set up WebNeon", "\u914d\u7f6e WebNeon")}</h2>
            <div class="form-row">
              {ready && <button class="btn sm" aria-expanded={guideOpen} onClick={() => setGuideOpen(!guideOpen)}>{guideOpen ? tr(lang, "Collapse guide", "\u6536\u8d77\u5411\u5bfc") : tr(lang, "Show setup guide", "\u5c55\u5f00\u5411\u5bfc")}</button>}
              <button class="btn sm" disabled={checking || busy} onClick={() => { onRefreshGlobal(); void loadPool(); void checkReady(); }}>{tr(lang, "Check readiness", "\u68c0\u67e5\u5c31\u7eea\u72b6\u6001")}</button>
            </div>
          </div>
          <div class="setup-result" role="status" aria-live="polite">
            <span class={`pill ${ready ? "ok" : "warn"}`}>{setupHint(lang, readiness?.ready && !ready ? null : readiness)}</span>
            {ready ? <code>{readiness?.accountId} · {readiness?.profileId}</code> : <code>{readiness?.code}</code>}
          </div>
          {ready && <div class="setup-result">
            <span>{tr(lang, "Local service online · Extension build verified · Neon available", "\u672c\u5730\u670d\u52a1\u5728\u7ebf · \u6269\u5c55\u7248\u672c\u5339\u914d · Neon \u53ef\u7528")}</span>
            <span>{tr(lang, "In use / limit", "\u5f53\u524d\u5360\u7528 / \u4e0a\u9650")} {current ? `${current.activeWorkers?.length || 0}/${current.verifiedConcurrency || 1}` : "—"}</span>
            <span>{done ? tr(lang, "Host preview confirmed by you", "\u4e3b Agent \u9884\u89c8\uff1a\u4f60\u5df2\u786e\u8ba4") : tr(lang, "Host preview pending", "\u4e3b Agent \u9884\u89c8\uff1a\u7b49\u5f85\u786e\u8ba4")}</span>
          </div>}
          {showGuide && <>
          <div class="setup-guide">
            <strong>{tr(lang, "1. Load the Chrome extension", "1. \u52a0\u8f7d Chrome \u6269\u5c55")}</strong>
            <p>{tr(lang, "Open chrome://extensions in your Neon profile. Enable Developer mode (\u5f00\u53d1\u8005\u6a21\u5f0f) and click Load unpacked (\u52a0\u8f7d\u5df2\u89e3\u538b\u7684\u6269\u5c55\u7a0b\u5e8f).", "\u5728\u4f7f\u7528 Neon \u7684 Chrome \u914d\u7f6e\u4e2d\u6253\u5f00 chrome://extensions\u3002\u5f00\u542f\u201c\u5f00\u53d1\u8005\u6a21\u5f0f\u201d\uff08Developer mode\uff09\uff0c\u70b9\u51fb\u201c\u52a0\u8f7d\u5df2\u89e3\u538b\u7684\u6269\u5c55\u7a0b\u5e8f\u201d\uff08Load unpacked\uff09\u3002")}</p>
            <div class="setup-path">
              <code>{prefs?.extensionDir || tr(lang, "Extension path unavailable. Run wla init to locate it.", "\u6682\u65f6\u65e0\u6cd5\u8bfb\u53d6\u8def\u5f84\u3002\u8fd0\u884c wla init \u67e5\u770b\u6269\u5c55\u4f4d\u7f6e\u3002")}</code>
              <button class="btn primary sm" disabled={!prefs?.extensionDir} onClick={handleCopyExtDir}>{tr(lang, "Copy Path", "\u590d\u5236\u8def\u5f84")}</button>
              <button class="btn sm" disabled={!prefs?.extensionDir} onClick={handleOpenExtDir}>{tr(lang, "Open Folder", "\u6253\u5f00\u6587\u4ef6\u5939")}</button>
            </div>
            <p>{tr(lang, "Choose the extension folder above. It must contain manifest.json. Keep it in place. Open the WebNeon Bridge popup and check for Connected.", "\u5728\u76ee\u5f55\u9009\u62e9\u6846\u7c98\u8d34\u4e0a\u65b9\u8def\u5f84\uff0c\u9009\u62e9\u5305\u542b manifest.json \u7684 extension \u6587\u4ef6\u5939\u3002\u4e0d\u8981\u9009\u62e9\u538b\u7f29\u5305\u3001\u5b89\u88c5\u6839\u76ee\u5f55\u6216\u5355\u4e2a\u6587\u4ef6\u3002\u52a0\u8f7d\u540e\u4fdd\u7559\u8be5\u76ee\u5f55\uff0c\u6253\u5f00 WebNeon Bridge \u6269\u5c55\u5f39\u7a97\uff0c\u786e\u8ba4\u663e\u793a Connected\u3002")}</p>
            <strong>{tr(lang, "2. Verify a Neon account", "2. \u786e\u8ba4 Neon \u8d26\u53f7")}</strong>
            <p>{tr(lang, "In the same profile, sign in at gemini.google.com and check that Neon task mode is available. Keep Chrome open. Scan for accounts, click Verify account, then Set Active if needed.", "\u5728\u540c\u4e00\u914d\u7f6e\u4e2d\u767b\u5f55 gemini.google.com\uff0c\u786e\u8ba4\u80fd\u4f7f\u7528 Neon \u4efb\u52a1\u6a21\u5f0f\u3002\u4fdd\u6301 Chrome \u5f00\u542f\uff0c\u626b\u63cf\u540e\u70b9\u51fb\u76ee\u6807\u8d26\u53f7\u7684\u201c\u68c0\u67e5\u6b64\u8d26\u53f7\u201d\uff0c\u901a\u8fc7\u540e\u6309\u9700\u70b9\u51fb\u201c\u8bbe\u4e3a\u6fc0\u6d3b\u201d\u3002")}</p>
            {scan}
            <p>{tr(lang, "Scanning imports signed-in accounts from the selected profile. Free accounts are skipped by default. Checking readiness sends no prompt.", "\u626b\u63cf\u5c06\u5bfc\u5165\u6240\u9009\u914d\u7f6e\u4e2d\u5df2\u767b\u5f55\u7684\u8d26\u53f7\u3002\u9ed8\u8ba4\u8df3\u8fc7 Free \u8d26\u53f7\u3002\u68c0\u67e5\u5c31\u7eea\u72b6\u6001\u4e0d\u4f1a\u53d1\u9001\u6d88\u606f\u3002")}</p>
            <div><button class="btn sm" onClick={() => document.getElementById("account-slots")?.scrollIntoView({ block: "start" })}>{tr(lang, "Go to accounts", "\u524d\u5f80\u8d26\u53f7\u5217\u8868")}</button></div>
          </div>
          </>}
          {feedback && <div class="hint-banner" role="status">{feedback}</div>}
          {(!done || guideOpen) && <HostSetup lang={lang} prefs={prefs} account={ready ? readiness?.accountId : undefined} onNotify={onNotify} />}
          {ready && (!done || guideOpen) && <div><button class="btn sm" disabled={!prefs?.cliPath} onClick={togglePreview}>{done ? tr(lang, "Reset preview confirmation", "\u91cd\u7f6e\u9884\u89c8\u786e\u8ba4") : tr(lang, "My local agent returned a read-only preview", "\u6211\u5df2\u6536\u5230\u4e3b Agent \u7684\u53ea\u8bfb\u9884\u89c8")}</button></div>}
        </div>
        <details class="bridge-options" open={!!extStatus?.lastOriginRejectHint && !extStatus?.connected}>
          <summary>{tr(lang, "Connection diagnostics and Chrome profiles", "\u8fde\u63a5\u8bca\u65ad\u4e0e Chrome \u914d\u7f6e\u7ba1\u7406")}</summary>
        <div class="card">
          <div class="card-head">
            <h2 class="card-title">{tr(lang, "Bridge connection", "\u6865\u63a5\u8fde\u63a5\u72b6\u6001")}</h2>
            <div class="form-row">
              <span class={`pill ${extStatus?.connected ? "ok" : primaryReadyOffline ? "accent" : "bad"}`}>
                {extStatus?.connected
                  ? tr(lang, `Connected ${releaseLabel(extStatus.version)}`, `\u5df2\u8fde\u63a5 ${releaseLabel(extStatus.version)}`)
                  : primaryReadyOffline
                    ? tr(lang, "Saved profile offline", "\u5df2\u4fdd\u5b58\u7684\u6d4f\u89c8\u5668\u914d\u7f6e\u79bb\u7ebf")
                    : tr(lang, "Disconnected", "\u672a\u8fde\u63a5")}
              </span>
              {!extStatus?.connected && primaryReadyOffline && (
                <button
                  class="btn primary sm"
                  disabled={launchingProfile}
                  onClick={() => handleLaunchProfile(primaryReadyOffline.profileId, primaryReadyOffline.chromeProfileDir)}
                >
                  {tr(
                    lang,
                    `Open ${primaryReadyOffline.label || primaryReadyOffline.chromeProfileDir || primaryReadyOffline.profileId}`,
                    `\u6253\u5f00\u6d4f\u89c8\u5668\uff08${primaryReadyOffline.label || primaryReadyOffline.chromeProfileDir || primaryReadyOffline.profileId}\uff09`
                  )}
                </button>
              )}
              <span class="pill">WS: {extStatus?.addr || "127.0.0.1:17325"}</span>
              {(extStatus?.profiles?.length || 0) > 0 && (
                <span class="pill ok">
                  {tr(lang, `Profiles: ${extStatus?.profiles?.length}`, `\u5df2\u8fde\u914d\u7f6e: ${extStatus?.profiles?.length}`)}
                </span>
              )}
              {extStatus?.domContracts && (
                <span class={`pill ${extStatus.domContracts.healthy ? "ok" : "warn"}`}>
                  {tr(lang, "DOM Contracts:", "DOM \u5951\u7ea6:")} {displayLabel(lang, extStatus.domContracts.status)}
                </span>
              )}
              <button class="btn primary sm" onClick={handleOpenExtDir}>{tr(lang, "Open Extension Dir", "\u6253\u5f00\u6269\u5c55\u76ee\u5f55")}</button>
              <button class="btn sm" onClick={handleCopyExtDir}>{tr(lang, "Copy Path", "\u590d\u5236\u8def\u5f84")}</button>
              <button class="btn sm" onClick={handleResetPinnedOrigin}>{tr(lang, "Reset Origin", "\u91cd\u7f6e Origin \u9501")}</button>
              <button class="btn sm" onClick={() => { onRefreshGlobal(); void loadPool(); }}>{tr(lang, "Refresh", "\u5237\u65b0")}</button>
            </div>
          </div>
          {extStatus?.lastOriginRejectHint && !extStatus?.connected && (
            <div class="hint-banner" style="margin-bottom: 10px; border-color: var(--danger, #f87171);">
              <strong>{tr(lang, "Extension Handshake Rejected (HTTP 403)", "\u6269\u5c55\u8fde\u63a5\u88ab\u62d2\uff08HTTP 403 Origin \u9501\u51b2\u7a81\uff09")}</strong>
              <div style="margin-top: 4px;">
                {extStatus.lastOriginRejectHint}
              </div>
              <div class="form-row" style="margin-top: 6px;">
                <button class="btn primary sm" onClick={handleResetPinnedOrigin}>
                  {tr(lang, "Reset Pinned Origin Now", "\u7acb\u5373\u91cd\u7f6e Origin \u9501")}
                </button>
              </div>
            </div>
          )}
          <details class="advanced-details" onToggle={e => { if (!e.currentTarget.open) setGeneratedToken(""); }}>
            <summary>
              {tr(
                lang,
                `Advanced: Optional WebSocket Token Auth (${authInfo?.enabled ? `Enabled: ${authInfo.tokenPreview}` : "Off — recommended default for local use"})`,
                `\u9ad8\u7ea7\u8bbe\u7f6e\uff1a\u53ef\u9009 WebSocket Token \u8ba4\u8bc1\uff08${authInfo?.enabled ? `\u5df2\u5f00\u542f\uff1a${authInfo.tokenPreview}` : "\u9ed8\u8ba4\u5173\u95ed — \u672c\u673a\u4f7f\u7528\u65e0\u9700\u914d\u7f6e"}\uff09`
              )}
            </summary>
            <div class="form-row" style="margin-top: 8px;">
              <input
                class="input"
                type="password"
                autoComplete="off"
                style="flex: 1;"
                placeholder={tr(lang, "Set custom WLA_EXT_TOKEN...", "\u8f93\u5165\u81ea\u5b9a\u4e49 WLA_EXT_TOKEN...")}
                value={authTokenInput}
                onInput={(e) => setAuthTokenInput((e.target as HTMLInputElement).value)}
              />
              <button class="btn sm" onClick={() => handleExtAuthAction("set")} disabled={authBusy || !authTokenInput.trim()}>{tr(lang, "Save Token", "\u4fdd\u5b58 Token")}</button>
              <button class="btn sm" disabled={authBusy} onClick={() => handleExtAuthAction("generate")}>{tr(lang, "Generate", "\u968f\u673a\u751f\u6210")}</button>
              <button class="btn sm" disabled={authBusy} onClick={() => handleExtAuthAction("clear")}>{tr(lang, "Clear", "\u6e05\u9664")}</button>
            </div>
            {generatedToken && <div class="hint-banner">
              <p>{tr(lang, "Copy within 60 seconds. Paste only into WebNeon Bridge > Advanced > Bridge Token and click Save & Reconnect. Closing this panel hides the value.", "\u8bf7\u5728 60 \u79d2\u5185\u590d\u5236\uff0c\u4ec5\u7c98\u8d34\u5230 WebNeon Bridge \u7684\u9ad8\u7ea7\u8bbe\u7f6e\uff08Advanced\uff09\u4e2d\u7684\u6865\u63a5\u4ee4\u724c\uff08Bridge Token\uff09\u680f\uff0c\u70b9\u51fb\u201c\u4fdd\u5b58\u5e76\u91cd\u8fde\u201d\u3002\u6536\u8d77\u540e\u9690\u85cf\u3002")}</p>
              <div class="form-row">
                <input class="input" type="password" readOnly autoComplete="off" aria-label={tr(lang, "Bridge Token", "\u6865\u63a5\u4ee4\u724c")} value={generatedToken} onFocus={e => e.currentTarget.select()} />
                <button class="btn sm" onClick={async () => {
                  try {
                    await navigator.clipboard.writeText(generatedToken);
                    setGeneratedToken("");
                    onNotify(tr(lang, "Copied. Paste into the extension now.", "\u5df2\u590d\u5236\uff0c\u8bf7\u7c98\u8d34\u5230\u6269\u5c55\u4e2d\u3002"));
                  } catch {
                    onNotify(tr(lang, "Clipboard unavailable. Select the field and copy manually.", "\u8bf7\u9009\u4e2d\u8f93\u5165\u6846\u624b\u52a8\u590d\u5236\u3002"));
                  }
                }}>{tr(lang, "Copy once", "\u590d\u5236\u4e00\u6b21")}</button>
                <button class="btn sm" onClick={() => setGeneratedToken("")}>{tr(lang, "Dismiss", "\u9690\u85cf")}</button>
              </div>
            </div>}
          </details>
        </div>

        <div class="card">
          <div class="card-head">
            <div>
              <h2 class="card-title">
                {tr(
                  lang,
                  "Chrome Profiles · Use Your Existing Profile or Launch an Isolated One",
                  "Chrome \u914d\u7f6e · \u76f4\u63a5\u590d\u7528\u5df2\u6709 Profile \u6216\u65b0\u5efa\u9694\u79bb Profile"
                )}
              </h2>
              <div class="conv-meta" style="white-space: normal; margin-top: 2px;">
                {tr(
                  lang,
                  "Path A (Recommended): Open any clean Chrome Profile you already have below — strictly read-only discovery, zero edits to Chrome files. Path B: Create a fresh WebNeon-managed isolated profile if you want a blank browser.",
                  "\u8def\u5f84 A\uff08\u63a8\u8350\uff09\uff1a\u76f4\u63a5\u70b9\u4e0b\u65b9\u4f60\u672c\u673a\u5df2\u6709\u7684\u5065\u5eb7 Chrome Profile\uff08\u4ec5\u53ea\u8bfb\u53d1\u73b0\u5217\u8868\uff0c\u7edd\u4e0d\u6539\u52a8\u4f60\u7684 Chrome \u6587\u4ef6\uff09\u3002\u8def\u5f84 B\uff1a\u4e5f\u53ef\u4ee5\u4e00\u952e\u65b0\u5efa\u7a7a\u767d\u9694\u79bb Profile\u3002"
                )}
              </div>
            </div>
            <div class="form-row">
              <button class="btn sm" onClick={handleCopyExtDir}>
                {tr(lang, "Copy Extension Path", "\u590d\u5236\u6269\u5c55\u8def\u5f84")}
              </button>
              <button class="btn sm" onClick={() => { void loadPool(); onRefreshGlobal(); }}>
                {tr(lang, "Refresh", "\u5237\u65b0")}
              </button>
            </div>
          </div>

          {extStatus?.defaultProfileConflict && (
            <div class="hint-banner" style="margin-bottom: 10px; border-color: var(--danger, #f87171);">
              <strong>{tr(lang, "Multiple Chrome profiles are fighting over the default bridge slot!", "\u68c0\u6d4b\u5230\u591a\u4e2a Chrome Profile \u6b63\u5728\u62a2\u5360\u540c\u4e00\u4e2a default \u8fde\u63a5\u69fd\uff01")}</strong>
              <div style="margin-top: 4px;">
                {tr(
                  lang,
                  'Two Chrome profiles both have the extension enabled without a unique Profile ID, causing reconnect ping-pong. Fix (pick one): click "Open & Bind" on your healthy Chrome profile below (auto-assigns an ID), OR open the extension popup -> Advanced -> set a Profile ID (e.g. pro-1), OR disable the extension in the unused Chrome profile.',
                  '\u4e24\u4e2a Chrome Profile \u90fd\u5f00\u4e86\u6269\u5c55\u4e14\u90fd\u6ca1\u8bbe Profile ID\uff0c\u5bfc\u81f4\u4e92\u76f8\u9876\u6389\u91cd\u8fde\u3002\u4e09\u9009\u4e00\u89e3\u51b3\uff1a① \u70b9\u4e0b\u65b9\u5065\u5eb7 Profile \u7684\u300c\u6253\u5f00\u5e76\u7ed1\u5b9a\u300d\uff08\u81ea\u52a8\u5206\u914d\u552f\u4e00 ID\uff09\uff1b② \u5728\u6269\u5c55\u56fe\u6807\u5f39\u7a97 → \u9ad8\u7ea7\u8bbe\u7f6e\uff08Advanced\uff09 \u91cc\u586b\u4e2a Profile ID\uff08\u5982 pro-1\uff09\uff1b③ \u628a\u65e5\u5e38\u4e0d\u7528\u7684\u90a3\u4e2a Profile \u91cc\u7684\u6269\u5c55\u5173\u6389\u3002'
                )}
              </div>
            </div>
          )}

          {lastLaunched && (
            <div class="hint-banner" style="margin-bottom: 10px;">
              <div>
                <strong>
                  {lastLaunched.mode === "chrome-existing"
                    ? tr(
                        lang,
                        `Opened your Chrome profile "${lastLaunched.chromeProfileDir}" (bound ID: ${lastLaunched.profileId})`,
                        `\u5df2\u6253\u5f00\u4f60\u7684 Chrome \u914d\u7f6e\u300c${lastLaunched.chromeProfileDir}\u300d\uff08\u81ea\u52a8\u7ed1\u5b9a ID\uff1a${lastLaunched.profileId}\uff09`
                      )
                    : tr(
                        lang,
                        `Isolated profile "${lastLaunched.profileId}" launched`,
                        `\u72ec\u7acb\u9694\u79bb\u914d\u7f6e\u300c${lastLaunched.profileId}\u300d\u5df2\u542f\u52a8`
                      )}
                </strong>
                {lastLaunched.profileDir && (
                  <>
                    {" · "}
                    <code>{lastLaunched.profileDir}</code>
                  </>
                )}
              </div>
              <div style="margin-top: 4px;">
                {tr(
                  lang,
                  "First time in this Chrome profile? Open chrome://extensions inside that window -> enable Developer mode -> Load unpacked:",
                  "\u9996\u6b21\u52a0\u8f7d\u65f6\uff0c\u5728\u521a\u6253\u5f00\u7684\u7a97\u53e3\u8bbf\u95ee chrome://extensions\uff0c\u5f00\u542f\u5f00\u53d1\u8005\u6a21\u5f0f\uff08Developer mode\uff09\uff0c\u70b9\u51fb\u52a0\u8f7d\u5df2\u89e3\u538b\u7684\u6269\u5c55\u7a0b\u5e8f\uff08Load unpacked\uff09\uff1a"
                )}{" "}
                <code>{lastLaunched.extensionDir || prefs?.extensionDir}</code>{" "}
                <button class="btn sm" style="margin-left: 6px;" onClick={handleCopyExtDir}>
                  {tr(lang, "Copy Path", "\u590d\u5236\u8def\u5f84")}
                </button>
                <button class="btn sm" style="margin-left: 6px;" onClick={handleOpenExtDir}>
                  {tr(lang, "Open Dir", "\u6253\u5f00\u76ee\u5f55")}
                </button>
              </div>
              <div style="margin-top: 4px;">
                {tr(
                  lang,
                  'Once the badge below turns "Connected", click "Scan Profile" to import your Pro account with Neon Task Mode intact.',
                  '\u6269\u5c55\u52a0\u8f7d\u540e\u8be5\u5361\u7247\u4f1a\u53d8\u4e3a\u300c\u5df2\u8fde\u63a5\u300d\uff0c\u518d\u70b9\u300c\u626b\u63cf\u6b64\u914d\u7f6e\u300d\u5373\u53ef\u5bfc\u5165\u5e76\u6062\u590d Neon \u4efb\u52a1\u6a21\u5f0f\u3002'
                )}
              </div>
            </div>
          )}

          {(() => {
            const allProfiles = pool?.profiles || [];
            const chromeProfiles = allProfiles.filter((p) => p.source === "chrome");
            const otherProfiles = allProfiles.filter((p) => p.source !== "chrome");
            const visibleChrome = showAllChromeProfiles ? chromeProfiles : chromeProfiles.slice(0, 6);
            return (
              <>
                {chromeProfiles.length > 0 && (
                  <div style="margin-bottom: 12px;">
                    <div class="conv-item-row" style="margin-bottom: 6px;">
                      <strong style="font-size: 12.5px; color: var(--text-strong);">
                        {tr(
                          lang,
                          `Path A · Your Existing Chrome Profiles (${chromeProfiles.length} detected, read-only)`,
                          `\u8def\u5f84 A · \u4f60\u672c\u673a\u5df2\u6709\u7684 Chrome Profile\uff08\u53ea\u8bfb\u53d1\u73b0 ${chromeProfiles.length} \u4e2a\uff09`
                        )}
                      </strong>
                      {chromeProfiles.length > 6 && (
                        <button
                          class="btn sm"
                          onClick={() => setShowAllChromeProfiles(!showAllChromeProfiles)}
                        >
                          {showAllChromeProfiles
                            ? tr(lang, "Show fewer", "\u6536\u8d77\u90e8\u5206")
                            : tr(lang, `Show all ${chromeProfiles.length}`, `\u5c55\u5f00\u5168\u90e8 ${chromeProfiles.length} \u4e2a`)}
                        </button>
                      )}
                    </div>
                    <div class="grid-cards">
                      {visibleChrome.map((prof) => {
                        const readyOffline = !prof.connected && (Boolean(prof.extensionInstalled) || (prof.accountCount || 0) > 0);
                        const pillCls = prof.connected ? "ok" : readyOffline ? "accent" : "";
                        const pillLabel = prof.connected
                          ? tr(lang, "Connected", "\u5df2\u8fde\u63a5")
                          : readyOffline
                            ? tr(lang, "Saved profile offline", "\u5df2\u4fdd\u5b58\u7684\u914d\u7f6e\u79bb\u7ebf")
                            : tr(lang, "Ext Not Installed", "\u672a\u5b89\u88c5\u6269\u5c55");
                        const openBtnLabel = prof.connected
                          ? tr(lang, "Open Window", "\u6253\u5f00\u7a97\u53e3")
                          : readyOffline
                            ? tr(lang, "Open Browser", "\u6253\u5f00\u6d4f\u89c8\u5668")
                            : tr(lang, "Open & Bind", "\u6253\u5f00\u5e76\u7ed1\u5b9a");
                        return (
                          <div key={prof.profileId} class={`acct-card ${prof.connected ? "active" : ""}`}>
                            <div class="conv-item-row">
                              <strong style="color: var(--text-strong);">{prof.label || prof.chromeProfileDir || prof.profileId}</strong>
                              <div class="form-row" style="gap: 4px;">
                                <span class="pill">{prof.chromeProfileDir}</span>
                                <span class={`pill ${pillCls}`}>
                                  {pillLabel}
                                </span>
                              </div>
                            </div>
                            <div class="conv-meta">
                              {prof.emailHint ? `${prof.emailHint} · ` : ""}
                              {tr(lang, "Accounts:", "\u5173\u8054\u8d26\u53f7:")} {prof.accountCount || 0}
                              {prof.version ? ` · ${tr(lang, "Ext", "\u6269\u5c55")} v${prof.version}` : readyOffline ? tr(lang, " · Auto-connects when Chrome opens", " · \u6253\u5f00\u8be5\u6d4f\u89c8\u5668\u540e\u81ea\u52a8\u8fde\u63a5") : ""}
                            </div>
                            <div class="form-row" style="margin-top: 4px;">
                              <button
                                class={`btn sm ${readyOffline ? "primary" : ""}`}
                                disabled={launchingProfile}
                                onClick={() => handleLaunchProfile(prof.profileId, prof.chromeProfileDir)}
                              >
                                {openBtnLabel}
                              </button>
                              <button
                                class={`btn sm ${prof.connected ? "primary" : ""}`}
                                disabled={busy || !prof.connected}
                                title={!prof.connected ? tr(lang, "Open this Chrome profile first to scan slots", "\u8bf7\u5148\u6253\u5f00\u8be5 Chrome \u6d4f\u89c8\u5668\u7a97\u53e3\u540e\u518d\u626b\u63cf") : ""}
                                onClick={() => handleScan(prof.profileId)}
                              >
                                {tr(lang, "Scan Profile", "\u626b\u63cf\u6b64\u914d\u7f6e")}
                              </button>
                            </div>
                          </div>
                        );
                      })}
                    </div>
                  </div>
                )}

                <div style="padding-top: 8px; border-top: 1px solid var(--border);">
                  <div class="conv-item-row" style="margin-bottom: 8px; flex-wrap: wrap; gap: 8px;">
                    <strong style="font-size: 12.5px; color: var(--text-strong);">
                      {tr(
                        lang,
                        "Path B · Blank Isolated Profile (WebNeon-managed --user-data-dir)",
                        "\u8def\u5f84 B · \u65b0\u5efa\u7a7a\u767d\u9694\u79bb Profile\uff08\u72ec\u7acb\u6570\u636e\u76ee\u5f55\uff0c\u5f7b\u5e95\u514d\u4e32\u8054\uff09"
                      )}
                    </strong>
                    <div class="form-row">
                      <input
                        class="input"
                        style="width: 140px;"
                        placeholder="pro-1"
                        value={newProfileId}
                        onInput={(e) => setNewProfileId((e.target as HTMLInputElement).value)}
                      />
                      <button
                        class="btn primary sm"
                        disabled={launchingProfile || !newProfileId.trim()}
                        onClick={() => handleLaunchProfile(newProfileId)}
                      >
                        {launchingProfile ? tr(lang, "Launching...", "\u542f\u52a8\u4e2d...") : tr(lang, "Launch Isolated Profile", "\u542f\u52a8\u7a7a\u767d\u9694\u79bb\u914d\u7f6e")}
                      </button>
                    </div>
                  </div>

                  {otherProfiles.length > 0 ? (
                    <div class="grid-cards">
                      {otherProfiles.map((prof) => (
                        <div key={prof.profileId} class={`acct-card ${prof.connected ? "active" : ""}`}>
                          <div class="conv-item-row">
                            <strong style="color: var(--text-strong);">{prof.profileId}</strong>
                            <div class="form-row" style="gap: 4px;">
                              <span class={`pill ${prof.isolated ? "accent" : ""}`}>
                                {prof.isolated ? tr(lang, "Isolated", "\u9694\u79bb\u914d\u7f6e") : tr(lang, "Connected Browser", "\u5df2\u8fde\u6d4f\u89c8\u5668")}
                              </span>
                              <span class={`pill ${prof.connected ? "ok" : "warn"}`}>
                                {prof.connected ? tr(lang, "Connected", "\u5df2\u8fde\u63a5") : tr(lang, "Offline", "\u79bb\u7ebf")}
                              </span>
                            </div>
                          </div>
                          <div class="conv-meta">
                            {tr(lang, "Accounts:", "\u5173\u8054\u8d26\u53f7:")} {prof.accountCount || 0}
                            {prof.version ? ` · ${tr(lang, "Ext", "\u6269\u5c55")} ${releaseLabel(prof.version)}` : ""}
                          </div>
                          {prof.profileDir && (
                            <div class="conv-meta" style="overflow: hidden; text-overflow: ellipsis;" title={prof.profileDir}>
                              {prof.profileDir}
                            </div>
                          )}
                          <div class="form-row" style="margin-top: 4px;">
                            {prof.isolated && (
                              <button
                                class="btn sm"
                                disabled={launchingProfile}
                                onClick={() => handleLaunchProfile(prof.profileId)}
                              >
                                {tr(lang, "Launch Chrome", "\u542f\u52a8\u6b64\u914d\u7f6e")}
                              </button>
                            )}
                            <button
                              class="btn primary sm"
                              disabled={busy || !prof.connected}
                              onClick={() => handleScan(prof.profileId)}
                            >
                              {tr(lang, "Scan Profile", "\u626b\u63cf\u6b64\u914d\u7f6e")}
                            </button>
                          </div>
                        </div>
                      ))}
                    </div>
                  ) : (
                    <div class="conv-meta" style="white-space: normal;">
                      {tr(
                        lang,
                        'Optional: if you prefer not to reuse any Chrome profile above, type a name like "pro-1" and click Launch Isolated Profile.',
                        '\u53ef\u9009\uff1a\u5982\u679c\u4e0d\u60f3\u590d\u7528\u4e0a\u9762\u7684\u5df2\u6709 Chrome Profile\uff0c\u4e5f\u53ef\u8f93\u5165\u5982\u300cpro-1\u300d\u540e\u4e00\u952e\u542f\u52a8\u7a7a\u767d\u9694\u79bb\u914d\u7f6e\u3002'
                      )}
                    </div>
                  )}
                </div>
              </>
            );
          })()}
        </div>

        </details>
        <div class="card" id="account-slots">
          <div class="card-head">
            <h2 class="card-title">{tr(lang, "Accounts", "\u8d26\u53f7\u7ba1\u7406")}</h2>
            <div class="form-row">
              {!showGuide && scan}
              <button class="btn" disabled={busy || !extStatus?.connected} onClick={() => handleProbe()}>
                {tr(lang, "Probe Health", "\u5065\u5eb7\u5de1\u68c0")}
              </button>
            </div>
          </div>

          {pool && <details class="advanced-details"><summary>{tr(lang, "Account policy, concurrency and privacy", "\u8d26\u53f7\u7b56\u7565\u3001\u5e76\u53d1\u4e0e\u9690\u79c1")}</summary>
            <div class="form-row" style="padding-bottom: 4px; border-bottom: 1px solid var(--border);">
              <span class="pill">{pool.policy.strategy === "least_busy" ? tr(lang, "Least busy", "\u4f18\u5148\u7a7a\u95f2\u8d26\u53f7") : tr(lang, "Manual selection", "\u624b\u52a8\u9009\u62e9\u69fd\u4f4d")}</span>
              <label style="font-size: 12.5px; display: flex; align-items: center; gap: 6px;">
                {tr(lang, "Max concurrency", "\u6700\u5927\u5e76\u53d1")}
                <select
                  class="select"
                  value={String(pool.policy.maxConcurrentPerAccount || 4)}
                  onChange={(e) => handleUpdatePolicy({ maxConcurrentPerAccount: Number((e.target as HTMLSelectElement).value) })}
                >
                  <option value="1">1</option>
                  <option value="2">2</option>
                  <option value="3">3</option>
                  <option value="4">{tr(lang, "4 (default)", "4\uff08\u9ed8\u8ba4\uff09")}</option>
                </select>
              </label>
              <label style="font-size: 12.5px; display: flex; align-items: center; gap: 5px; cursor: pointer;">
                <input
                  type="checkbox"
                  checked={pool.policy.skipFree}
                  onChange={(e) => handleUpdatePolicy({ skipFree: (e.target as HTMLInputElement).checked })}
                />
                {tr(lang, "Skip Free slots", "\u8df3\u8fc7 Free \u69fd\u4f4d")}
              </label>
              <label style="font-size: 12.5px; display: flex; align-items: center; gap: 5px; cursor: pointer;">
                <input
                  type="checkbox"
                  checked={pool.policy.maskEmails}
                  onChange={(e) => handleUpdatePolicy({ maskEmails: (e.target as HTMLInputElement).checked })}
                />
                {tr(lang, "Mask emails", "\u8131\u654f\u663e\u793a\u90ae\u7bb1")}
              </label>
            </div>
          </details>}

          <div class="grid-cards">
            {(pool?.accounts || []).map((a) => {
              const verified = !!(a.lastCheckedAt && a.layout && a.isNeon && !a.verificationRequired && !a.introPage && !a.bindingError);
              const isActive = verified && pool?.policy.activeAccountId === a.id;
              const profile = pool?.profiles?.find((p) => p.profileId === (a.profileId || "default"));
              return (
                <div key={a.id} class={`acct-card ${isActive ? "active" : ""}`}>
                  <div class="conv-item-row">
                    <strong style="color: var(--text-strong);">{!a.lastCheckedAt && a.label === "Default Slot (u/0)" ? tr(lang, "Default account (not scanned)", "\u9ed8\u8ba4\u8d26\u53f7\uff08\u672a\u626b\u63cf\uff09") : a.label || a.id}</strong>
                    <div class="form-row" style="gap: 4px;">
                      {a.profileId && <span class="pill accent">{a.profileId}</span>}
                      <span class={`pill ${planBadge(a.plan)}`}>{a.plan && a.plan !== "unknown" ? a.plan.toUpperCase() : displayLabel(lang, "unknown")}</span>
                      <span class={`pill ${verified && (a.status === "ready" || a.status === "active") ? "ok" : "warn"}`}>{!verified && ["active", "ready", "unverified"].includes(a.status) ? tr(lang, "Awaiting verification", "\u7b49\u5f85\u9a8c\u8bc1") : displayLabel(lang, a.status)}</span>
                    </div>
                  </div>
                  <div class="conv-meta">
                    {a.profileId ? `${tr(lang, "Profile", "\u914d\u7f6e")} ${a.profileId} · ` : ""}
                    {tr(lang, "Slot", "\u69fd\u4f4d")} /u/{a.authUser} · {a.email || tr(lang, "Email unavailable", "\u90ae\u7bb1\u672a\u8bfb\u53d6")}
                  </div>
                  <div class="conv-meta">
                    {tr(lang, "Task mode:", "\u4efb\u52a1\u6a21\u5f0f:")} {!a.lastCheckedAt ? "—" : a.isNeon ? tr(lang, "Yes", "\u662f") : tr(lang, "No", "\u5426")} · {tr(lang, "Turns:", "\u8f6e\u6b21:")} {a.totalTurns} · {tr(lang, "Active / limit:", "\u5360\u7528 / \u4e0a\u9650:")} {a.activeWorkers?.length || 0}/{verified ? a.verifiedConcurrency || 1 : "—"}
                  </div>
                  <div class="conv-meta">
                    {!profile?.connected ? tr(lang, "Offline", "\u79bb\u7ebf") : profile.buildVerified
                      ? `${releaseLabel(profile.version)} · ${profile.buildId?.slice(0, 10)}`
                      : tr(lang, "Reload extension to verify build", "\u8bf7\u91cd\u65b0\u52a0\u8f7d\u6269\u5c55\u4ee5\u6838\u5bf9\u7248\u672c")}
                    {a.lastVerifiedAt && ` · ${new Date(a.lastVerifiedAt).toLocaleString(lang === "zh" ? "zh-CN" : "en-US")}`}
                    {a.layout && ` · ${a.layout}`}
                  </div>
                  {a.progress?.map((p) => (
                    <div key={p.jobId} class="conv-meta" title={p.jobId}>
                    {new Date(p.updatedAt).toLocaleTimeString(lang === "zh" ? "zh-CN" : "en-US")} · {displayLabel(lang, p.phase)} · {tr(lang, "Turn", "\u8f6e\u6b21")} {p.turn} · {tr(lang, "Queue", "\u6392\u961f")} {(p.queueMs / 1000).toFixed(1)} s
                      {p.causeCode && ` · ${p.causeCode}`}
                    </div>
                  ))}
                  {a.bindingError ? <div class="hint-banner" role="alert">
                    {tr(lang, "Account binding changed. Dispatch paused. Restore the original sign-in in this Chrome profile, then verify the account again.", "\u8d26\u53f7\u7ed1\u5b9a\u4e0d\u5339\u914d\uff0c\u5df2\u6682\u505c\u6d3e\u5355\u3002\u8bf7\u5728\u6b64 Chrome \u914d\u7f6e\u4e2d\u6062\u590d\u539f\u8d26\u53f7\u767b\u5f55\uff0c\u518d\u70b9\u51fb\u201c\u68c0\u67e5\u6b64\u8d26\u53f7\u201d\u3002")}
                    <code> {a.bindingError}</code>
                  </div> : (a.introPage || a.verificationRequired || !a.isNeon || !["ready", "active", "busy"].includes(a.status)) && (
                    <div class="hint-banner">
                      {a.verificationRequired ? tr(lang, "Complete verification in Chrome and probe again.", "\u8bf7\u5728 Chrome \u4e2d\u5b8c\u6210\u4eba\u5de5\u9a8c\u8bc1\uff0c\u7136\u540e\u91cd\u65b0\u5de1\u68c0\u3002")
                        : a.introPage ? tr(lang, "Open the Gemini workspace and probe again.", "\u8bf7\u5148\u8fdb\u5165 Gemini \u5de5\u4f5c\u533a\uff0c\u7136\u540e\u91cd\u65b0\u5de1\u68c0\u3002")
                        : !a.lastCheckedAt ? tr(lang, "Connect the extension, sign in and scan accounts above.", "\u8bf7\u5148\u8fde\u63a5\u6269\u5c55\u3001\u767b\u5f55\uff0c\u518d\u5728\u4e0a\u65b9\u626b\u63cf\u8d26\u53f7\u3002")
                        : !a.isNeon ? tr(lang, "Task (Neon) not detected. Check the workspace and probe again.", "\u672a\u68c0\u6d4b\u5230 Task\uff08Neon\uff09\uff0c\u8bf7\u68c0\u67e5\u5de5\u4f5c\u533a\u540e\u91cd\u65b0\u5de1\u68c0\u3002")
                        : tr(lang, `Status: ${displayLabel(lang, a.status)}. Check sign-in or cooldown in Chrome, then click Verify account.`, `\u72b6\u6001\uff1a${displayLabel(lang, a.status)}\u3002\u8bf7\u5728 Chrome \u4e2d\u68c0\u67e5\u767b\u5f55\u6216\u51b7\u5374\u72b6\u6001\uff0c\u518d\u70b9\u51fb\u300c\u68c0\u67e5\u6b64\u8d26\u53f7\u300d\u3002`)}
                    </div>
                  )}
                  <div class="form-row" style="margin-top: 4px;">
                    {!isActive && (
                      <button class="btn primary sm" disabled={!verified || busy || !a.enabled || !profile?.buildVerified || (pool?.policy.skipFree && a.plan === "free")} onClick={() => handleSwitch(a.id)}>{tr(lang, "Set Active", "\u8bbe\u4e3a\u6fc0\u6d3b")}</button>
                    )}
                    {isActive && <span class="pill accent">{tr(lang, "Active Slot", "\u5f53\u524d\u6fc0\u6d3b")}</span>}
                    <button class="btn sm" disabled={busy || !profile?.connected || !profile.buildVerified} onClick={() => handleProbe(a.id)}>{tr(lang, "Verify account", "\u68c0\u67e5\u6b64\u8d26\u53f7")}</button>
                    <button class="btn sm" onClick={() => handleOpenChrome(a.id)}>{tr(lang, "Open in Chrome", "\u5728 Chrome \u6253\u5f00")}</button>
                    {pendingDelete === a.id ? <div class="hint-banner" role="alert">
                      <p>{tr(lang, `Remove ${a.id} from WebNeon? Your Chrome sign-in will stay intact.`, `\u786e\u8ba4\u4ece WebNeon \u79fb\u9664 ${a.id}\uff1fChrome \u767b\u5f55\u72b6\u6001\u4e0d\u53d7\u5f71\u54cd\u3002`)}</p>
                      <button class="btn sm" onClick={() => setPendingDelete("")}>{tr(lang, "Cancel", "\u53d6\u6d88")}</button>
                      <button class="btn danger sm" disabled={busy || !!a.activeWorkers?.length} onClick={() => handleDelete(a.id)}>{tr(lang, "Confirm removal", "\u786e\u8ba4\u79fb\u9664")}</button>
                    </div> : <button class="btn danger sm" disabled={busy || !!a.activeWorkers?.length} onClick={() => setPendingDelete(a.id)}>{tr(lang, "Remove", "\u79fb\u9664")}</button>}
                  </div>
                </div>
              );
            })}
          </div>
          {pool && pool.accounts.length === 0 && (
            <div class="empty-state" style="padding: 18px;">
              {tr(lang, "Connect the extension and scan accounts above.", "\u8bf7\u8fde\u63a5\u6269\u5c55\u5e76\u5728\u4e0a\u65b9\u626b\u63cf\u8d26\u53f7\u3002")}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
