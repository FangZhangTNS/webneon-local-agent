import { useEffect, useRef, useState } from "preact/hooks";
import {
  api,
  withTokenURL,
  type ApprovalRequest,
  type DirectArchiveGroup,
  type DirectMessage,
  type DirectSession,
  type DirectStep,
  type LLMProviderSummary,
  type Project,
} from "../api";
import { renderMarkdown } from "../markdown";
import { displayLabel, errorNotice, tr, type Lang } from "../i18n";
import { formatLocalDateTime, formatLocalTime } from "../time";

interface Props {
  lang: Lang;
  visible: boolean;
  providersRevision: number;
  extConnected: boolean;
  onNotify: (msg: string) => void;
  onGoAccounts: () => void;
  onGoSettings: (tab: "general" | "runtime" | "rules" | "skills" | "plugins") => void;
}

export function ChatView({ lang, visible, providersRevision, extConnected, onNotify, onGoAccounts, onGoSettings }: Props) {
  const [projects, setProjects] = useState<Project[]>([]);
  const [activeProjectId, setActiveProjectId] = useState<string>("");
  const [projectPending, setProjectPending] = useState(true);
  const [sessions, setSessions] = useState<DirectSession[]>([]);
  const [archives, setArchives] = useState<DirectArchiveGroup[]>([]);
  const [railTab, setRailTab] = useState<"active" | "archives">("active");
  const [filter, setFilter] = useState("");
  const [selectedActor, setSelectedActor] = useState<string>("");
  const [selectedRoom, setSelectedRoom] = useState<string>("default");
  const [currentSess, setCurrentSess] = useState<DirectSession | null>(null);
  const [messages, setMessages] = useState<DirectMessage[]>([]);
  const [liveSteps, setLiveSteps] = useState<DirectStep[]>([]);
  const [liveDelta, setLiveDelta] = useState<string>("");
  const [draft, setDraft] = useState("");
  const [attachments, setAttachments] = useState<string[]>([]);
  const [sending, setSending] = useState(false);
  const [providers, setProviders] = useState<LLMProviderSummary[]>([]);
  const [pendingApprovals, setPendingApprovals] = useState<ApprovalRequest[]>([]);
  const [expandedProcessMap, setExpandedProcessMap] = useState<Record<string, boolean>>({});
  const [copiedKey, setCopiedKey] = useState<string>("");

  const copyToClipboard = async (text: string, key: string, toastMsg?: string) => {
    const val = String(text || "");
    if (!val) return false;
    let ok = false;
    try {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
        await navigator.clipboard.writeText(val);
        ok = true;
      }
    } catch {
      /* fallback below */
    }
    if (!ok) {
      try {
        const ta = document.createElement("textarea");
        ta.value = val;
        ta.style.position = "fixed";
        ta.style.left = "-9999px";
        document.body.appendChild(ta);
        ta.select();
        ok = document.execCommand("copy");
        document.body.removeChild(ta);
      } catch {
        ok = false;
      }
    }
    if (ok) {
      setCopiedKey(key);
      window.setTimeout(() => setCopiedKey((cur) => (cur === key ? "" : cur)), 1800);
      if (toastMsg) onNotify(toastMsg);
    } else {
      onNotify(tr(lang, "Copy failed", "\u590d\u5236\u5931\u8d25"));
    }
    return ok;
  };

  const handleMessagesPaneClick = (e: MouseEvent) => {
    const target = e.target as HTMLElement | null;
    const btn = target?.closest?.("button[data-copy-code]") as HTMLButtonElement | null;
    if (!btn) return;
    const wrap = btn.closest(".md-code-wrap");
    const codeEl = wrap?.querySelector("pre code");
    const codeText = codeEl?.textContent || "";
    if (!codeText) return;
    void copyToClipboard(codeText, `code-${Date.now()}`).then((ok) => {
      if (!ok) return;
      const prev = tr(lang, "Copy", "\u590d\u5236");
      btn.textContent = tr(lang, "✓ Copied", "✓ \u5df2\u590d\u5236");
      window.setTimeout(() => {
        btn.textContent = prev;
      }, 1500);
    });
  };

  const toggleProcessPanel = (msgId: string) => {
    setExpandedProcessMap((prev) => ({ ...prev, [msgId]: !prev[msgId] }));
  };

  const summarizeOps = (steps: DirectStep[]): string => {
    const counts: Record<string, number> = {};
    for (const st of steps) {
      const k = (st.op || st.kind || "step").toLowerCase();
      counts[k] = (counts[k] || 0) + 1;
    }
    return Object.entries(counts)
      .map(([k, n]) => `${k} ×${n}`)
      .join(" · ");
  };

  const flattenCmd = (raw?: string): string =>
    String(raw || "")
      .replace(/\s+/g, " ")
      .trim();
  const listEndRef = useRef<HTMLDivElement>(null);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const selectedActorRef = useRef<string>(selectedActor);
  const selectedRoomRef = useRef<string>(selectedRoom);
  const messagesCountRef = useRef<number>(messages.length);
  const historyAbortRef = useRef<AbortController | null>(null);
  const historyGenRef = useRef<number>(0);
  const approvalsAbortRef = useRef<AbortController | null>(null);
  const sessionRequest = useRef(0);
  const projectBusy = useRef(true);
  const retryProjectLoad = useRef(false);
  messagesCountRef.current = messages.length;

  const isSelected = (room: string, actor: string) =>
    selectedRoomRef.current === room && selectedActorRef.current === actor;

  const selectSession = (room: string, actor: string) => {
    if (isSelected(room, actor)) return;
    selectedActorRef.current = actor;
    selectedRoomRef.current = room;
    historyAbortRef.current?.abort();
    approvalsAbortRef.current?.abort();
    setCurrentSess(null);
    setMessages([]);
    setSelectedRoom(room);
    setSelectedActor(actor);
  };

  const loadProjects = async () => {
    retryProjectLoad.current = false;
    try {
      const data = await api<{ activeProjectId?: string; projects: Project[] }>("GET", "/api/projects");
      setProjects(data.projects || []);
      setActiveProjectId(data.activeProjectId || "");
      selectSession(data.activeProjectId || "default", "");
      projectBusy.current = false;
      setProjectPending(false);
    } catch (e: any) {
      retryProjectLoad.current = true;
      onNotify(errorNotice(lang, e));
    }
  };

  const loadSessions = async () => {
    const request = ++sessionRequest.current;
    try {
      const data = await api<{ sessions: DirectSession[] }>("GET", "/api/direct/sessions");
      if (request === sessionRequest.current) setSessions(data.sessions || []);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const loadArchives = async () => {
    try {
      const data = await api<{ groups: DirectArchiveGroup[] }>("GET", "/api/direct/archives");
      setArchives(data.groups || []);
    } catch {
      /* ignore */
    }
  };

  const loadHistory = async (room: string, actor: string) => {
    if (!actor || !isSelected(room, actor)) return;
    historyAbortRef.current?.abort();
    const ac = new AbortController();
    historyAbortRef.current = ac;
    const gen = ++historyGenRef.current;
    try {
      const q = new URLSearchParams({ room: room || "default", actor });
      const data = await api<{
        session: DirectSession;
        messages: DirectMessage[];
        liveSteps?: DirectStep[];
        liveDelta?: string;
      }>(
        "GET",
        `/api/direct/history?${q.toString()}`,
        undefined,
        { signal: ac.signal }
      );
      if (ac.signal.aborted || gen !== historyGenRef.current) return;
      if (selectedActorRef.current !== actor || (selectedRoomRef.current || "default") !== (room || "default")) return;
      setCurrentSess(data.session);
      setMessages((data.messages || []).filter((m) => !m.retracted));
      if (data.session.running) {
        if (Array.isArray(data.liveSteps)) setLiveSteps(data.liveSteps);
        if (typeof data.liveDelta === "string") setLiveDelta(data.liveDelta);
      } else {
        setLiveSteps([]);
        setLiveDelta("");
      }
    } catch (e: any) {
      if (e?.name === "AbortError" || ac.signal.aborted) return;
      onNotify(errorNotice(lang, e));
    }
  };

  useEffect(() => {
    if (!visible) return;
    const ac = new AbortController();
    void api<{ providers: LLMProviderSummary[] }>("GET", "/api/providers", undefined, { signal: ac.signal })
      .then(data => {
        if (!ac.signal.aborted) setProviders((data.providers || []).filter(p => p.enabled));
      }).catch(() => {});
    return () => ac.abort();
  }, [visible, providersRevision]);

  const loadApprovals = async (room: string, actor: string) => {
    approvalsAbortRef.current?.abort();
    if (!actor) {
      setPendingApprovals([]);
      return;
    }
    const ac = new AbortController();
    approvalsAbortRef.current = ac;
    try {
      const q = new URLSearchParams({ room: room || "default", actor });
      const data = await api<{ pending: ApprovalRequest[] }>(
        "GET",
        `/api/approvals?${q.toString()}`,
        undefined,
        { signal: ac.signal }
      );
      if (ac.signal.aborted) return;
      if (selectedActorRef.current !== actor || (selectedRoomRef.current || "default") !== (room || "default")) return;
      setPendingApprovals(data.pending || []);
    } catch {
      /* ignore */
    }
  };

  const handleApprovalDecision = async (id: string, decision: "allow_once" | "allow_session" | "deny") => {
    try {
      await api("POST", "/api/approvals/decide", { id, decision });
      setPendingApprovals((prev) => prev.filter((item) => item.id !== id));
      onNotify(tr(lang, `Approval ${decision.replace("_", " ")}`, { allow_once: "\u5df2\u5141\u8bb8\u4e00\u6b21", allow_session: "\u672c\u6b21\u4f1a\u8bdd\u5185\u5141\u8bb8", deny: "\u5df2\u62d2\u7edd" }[decision]));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSwitchBackend = async (nextBackend: string) => {
    if (!selectedActor) return;
    const cmdArg = nextBackend === "webllm" ? "webllm" : nextBackend.replace(/^provider:/, "");
    try {
      await api("POST", "/api/direct/command", {
        room: selectedRoom,
        actor: selectedActor,
        command: `/provider ${cmdArg}`,
      });
      await loadHistory(selectedRoom, selectedActor);
      await loadSessions();
      onNotify(tr(lang, `Backend switched to ${nextBackend}`, `\u5df2\u5207\u6362\u540e\u7aef\uff1a${nextBackend}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  useEffect(() => {
    void loadProjects();
    void loadSessions();
    void loadArchives();
    const timer = window.setInterval(() => {
      if (retryProjectLoad.current) void loadProjects();
      return loadSessions();
    }, 8000);
    return () => window.clearInterval(timer);
  }, []);

  useEffect(() => {
    if (projectPending || projectBusy.current || selectedActorRef.current) return;
    const first = sessions.find(s => !activeProjectId || s.room === activeProjectId);
    if (first) selectSession(first.room || "default", first.actor);
  }, [projectPending, activeProjectId, sessions]);

  useEffect(() => {
    setLiveSteps([]);
    setLiveDelta("");
    setPendingApprovals([]);
    if (!selectedActor) {
      setCurrentSess(null);
      setMessages([]);
      return;
    }
    const room = selectedRoom || "default";
    const actor = selectedActor;
    void loadHistory(room, actor);
    void loadApprovals(room, actor);

    let disposed = false;
    let es: EventSource | null = null;
    let retryTimer: number | null = null;
    let backoffMs = 1500;

    const connect = () => {
      if (disposed) return;
      const q = new URLSearchParams({ room, actor });
      const sock = new EventSource(withTokenURL(`/api/direct/stream?${q.toString()}`));
      es = sock;
      sock.onopen = () => {
        if (disposed || !isSelected(room, actor)) return;
        backoffMs = 1500;
        // Clear in-flight buffers before server replays current inFlightSteps/inFlightDelta on connect.
        setLiveSteps([]);
        setLiveDelta("");
      };
      sock.onmessage = (ev) => {
        if (disposed || !isSelected(room, actor)) return;
        try {
          const msg = JSON.parse(ev.data);
          if (msg.session?.actor && msg.session.actor !== actor) return;
          if (msg.session) setCurrentSess(msg.session);
          if (msg.type === "step" && msg.step) {
            setLiveSteps((prev) => [...prev, msg.step]);
          } else if (msg.type === "delta" && typeof msg.delta === "string") {
            setLiveDelta(msg.delta);
          } else if (msg.type === "approval_requested" && msg.approval) {
            const req = msg.approval as ApprovalRequest;
            setPendingApprovals((prev) => (prev.some((p) => p.id === req.id) ? prev : [...prev, req]));
          } else if (msg.type === "approval_resolved" && msg.approval?.id) {
            setPendingApprovals((prev) => prev.filter((p) => p.id !== msg.approval.id));
          } else if (msg.type === "session" && msg.session) {
            if (!msg.session.running) {
              setLiveSteps([]);
              setLiveDelta("");
              if (typeof msg.session.messageCount === "number" && msg.session.messageCount !== messagesCountRef.current) {
                void loadHistory(room, actor);
                void loadSessions();
              }
            }
          } else if (msg.type === "message" || msg.type === "done" || msg.type === "error" || msg.type === "cleared") {
            setLiveSteps([]);
            setLiveDelta("");
            void loadHistory(room, actor);
            void loadSessions();
          }
        } catch {
          /* ignore */
        }
      };
      sock.onerror = () => {
        if (disposed) return;
        if (sock.readyState === EventSource.CLOSED) {
          if (retryTimer) window.clearTimeout(retryTimer);
          const delay = backoffMs;
          backoffMs = Math.min(15000, Math.round(backoffMs * 1.8));
          retryTimer = window.setTimeout(connect, delay);
        }
      };
    };

    connect();
    return () => {
      disposed = true;
      if (retryTimer) window.clearTimeout(retryTimer);
      es?.close();
    };
  }, [selectedRoom, selectedActor]);

  useEffect(() => {
    listEndRef.current?.scrollIntoView({ behavior: "smooth" });
  }, [messages.length, liveSteps.length, liveDelta]);

  const handleAddProject = async () => {
    if (projectBusy.current) return;
    projectBusy.current = true;
    setProjectPending(true);
    try {
      const picked = await api<{ path?: string; canceled?: boolean }>("POST", "/api/dialog/pick", {
        mode: "dir",
        title: tr(lang, "Select a project directory", "\u9009\u62e9\u9879\u76ee\u76ee\u5f55"),
      });
      if (picked.canceled || !picked.path) return;
      const proj = await api<Project>("POST", "/api/projects", { path: picked.path });
      await api("POST", "/api/projects/use", { id: proj.id });
      setProjects(prev => [...prev.filter(p => p.id !== proj.id), proj]);
      setActiveProjectId(proj.id);
      selectSession(proj.id, "");
      onNotify(tr(lang, `Added and switched to project: ${proj.name}`, `\u5df2\u6dfb\u52a0\u5e76\u5207\u6362\u5230\u9879\u76ee\uff1a${proj.name}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    } finally {
      projectBusy.current = false;
      setProjectPending(false);
    }
  };

  const handleSelectProject = async (projId: string) => {
    if (projectBusy.current) return;
    projectBusy.current = true;
    setProjectPending(true);
    try {
      await api("POST", "/api/projects/use", { id: projId || "default" });
      setActiveProjectId(projId);
      const first = sessions.find(s => !projId || s.room === projId);
      selectSession(first?.room || projId || "default", first?.actor || "");
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    } finally {
      projectBusy.current = false;
      setProjectPending(false);
    }
  };

  const handleNewChat = async () => {
    const name = window.prompt(tr(lang, "New session name (e.g. coder-1):", "\u65b0\u4f1a\u8bdd\u540d\u79f0\uff08\u4f8b\u5982 coder-1\uff09\uff1a"), `agent-${sessions.length + 1}`);
    if (!name || !name.trim()) return;
    const actor = name.trim();
    const targetRoom = activeProjectId || "default";
    const activeProj = projects.find((p) => p.id === targetRoom);
    try {
      await api("POST", "/api/direct/command", { room: targetRoom, actor, command: `/mode ${activeProj?.defaultMode || "ssh"}` });
      if (activeProj?.path) {
        await api("POST", "/api/direct/command", { room: targetRoom, actor, command: `/cwd ${activeProj.path}` });
      }
      if (projectBusy.current || !isSelected(selectedRoom, selectedActor)) return;
      selectSession(targetRoom, actor);
      await loadSessions();
      await loadHistory(targetRoom, actor);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleFork = async () => {
    if (!selectedActor) return;
    const nextName = window.prompt(tr(lang, "Fork session name (clones history and local DB):", "\u5206\u53c9\u4f1a\u8bdd\u540d\u79f0\uff08\u4f1a\u590d\u5236\u5386\u53f2\u8bb0\u5f55\u548c\u672c\u5730\u6570\u636e\u5e93\uff09\uff1a"), `${selectedActor}-fork`);
    if (!nextName || !nextName.trim()) return;
    try {
      const res = await api<{ session: DirectSession }>("POST", "/api/direct/fork", {
        room: selectedRoom || "default",
        fromActor: selectedActor,
        newActor: nextName.trim(),
      });
      if (projectBusy.current || !isSelected(selectedRoom, selectedActor)) return;
      selectSession(res.session.room || "default", res.session.actor);
      await loadSessions();
      await loadHistory(res.session.room || "default", res.session.actor);
      onNotify(tr(lang, `Forked ${selectedActor} into ${res.session.actor}`, `\u5df2\u4ece ${selectedActor} \u5206\u53c9\u51fa ${res.session.actor}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleTogglePin = async () => {
    if (!selectedActor || !currentSess) return;
    try {
      await api("POST", "/api/direct/pin", {
        room: selectedRoom || "default",
        actor: selectedActor,
        pinned: !currentSess.pinned,
      });
      await loadHistory(selectedRoom, selectedActor);
      await loadSessions();
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSend = async () => {
    if (sending || projectBusy.current || !isSelected(selectedRoom, selectedActor) || (activeProjectId && selectedRoom !== activeProjectId)) return;
    const text = draft.trim();
    if (!text) return;
    const actor = selectedActor || "web-gemini";
    const room = selectedRoom || "default";
    const savedAttachments = attachments.slice();
    const defaultMode = !selectedActor ? projects.find(p => p.id === room)?.defaultMode : undefined;
    if (!selectedActor && !/^\/help(?:\s|$)/i.test(text)) selectSession(room, actor);
    setDraft("");
    setSending(true);
    try {
      if (text.startsWith("/")) {
        const res = await api<{ output: string; markdown?: string; localOnly?: boolean; session?: DirectSession }>("POST", "/api/direct/command", {
          room,
          actor,
          command: text,
        });
        const cmdTok = text.split(/\s+/)[0].toLowerCase();
        const builtins = new Set([
          "/clear", "/new", "/reset", "/compact", "/rollback", "/fork", "/cwd", "/cd", "/mode",
          "/provider", "/backend", "/policy", "/security",
          "/abort", "/stop", "/undo", "/retract", "/rename", "/archive", "/export", "/help",
        ]);
        if (builtins.has(cmdTok) || res.localOnly) {
          const nextActor = (cmdTok === "/fork" || cmdTok === "/rename") && res.session?.actor ? res.session.actor : actor;
          if (isSelected(room, actor)) {
            selectSession(room, cmdTok === "/archive" ? "" : nextActor);
          }
          onNotify(res.output || tr(lang, "Command executed", "\u547d\u4ee4\u5df2\u6267\u884c"));
          if (cmdTok !== "/archive") {
            await loadHistory(room, nextActor);
          }
          await loadSessions();
          await loadArchives();
        } else {
          // Custom Plugin Command or Prompt Template expanded -> send to active backend!
          await api("POST", "/api/direct/send", {
            room,
            actor,
            message: res.output,
            mode: res.markdown || defaultMode,
            backend: currentSess?.backend,
            wait: false,
          });
          await loadHistory(room, actor);
          await loadSessions();
        }
      } else {
        setAttachments([]);
        await api("POST", "/api/direct/send", {
          room,
          actor,
          message: text,
          attachments: savedAttachments,
          mode: defaultMode,
          backend: currentSess?.backend,
          wait: false,
        });
        await loadHistory(room, actor);
        await loadSessions();
      }
    } catch (e: any) {
      if (isSelected(room, actor)) {
        setDraft(prev => prev || text);
        if (savedAttachments.length > 0) setAttachments(prev => prev.length ? prev : savedAttachments);
      }
      onNotify(errorNotice(lang, e));
    } finally {
      setSending(false);
    }
  };

  const handleAbort = async () => {
    if (!selectedActor) return;
    try {
      await api("POST", "/api/direct/abort", { room: selectedRoom, actor: selectedActor });
      onNotify(tr(lang, "Abort signal sent", "\u5df2\u53d1\u9001\u4e2d\u6b62\u4fe1\u53f7"));
      await loadHistory(selectedRoom, selectedActor);
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleToggleMode = async () => {
    if (!selectedActor) return;
    const next = (currentSess?.mode || "ssh") === "ssh" ? "sandbox" : "ssh";
    try {
      await api("POST", "/api/direct/command", {
        room: selectedRoom,
        actor: selectedActor,
        command: `/mode ${next}`,
      });
      await loadHistory(selectedRoom, selectedActor);
      onNotify(tr(lang, `Mode switched to ${next.toUpperCase()}`, `\u5df2\u5207\u6362\u6a21\u5f0f\uff1a${next.toUpperCase()}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handlePickCwd = async () => {
    if (!selectedActor) return;
    try {
      const picked = await api<{ path?: string; canceled?: boolean }>("POST", "/api/dialog/pick", {
        mode: "dir",
        title: tr(lang, "Select local shell working directory", "\u9009\u62e9\u672c\u5730 Shell \u5de5\u4f5c\u76ee\u5f55"),
      });
      if (!picked.canceled && picked.path) {
        await api("POST", "/api/direct/command", {
          room: selectedRoom,
          actor: selectedActor,
          command: `/cwd ${picked.path}`,
        });
        await loadHistory(selectedRoom, selectedActor);
        onNotify(tr(lang, `Working directory set to ${picked.path}`, `\u5de5\u4f5c\u76ee\u5f55\u5df2\u8bbe\u4e3a ${picked.path}`));
      }
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleSlashQuick = async (cmd: string) => {
    if (!selectedActor) return;
    try {
      const res = await api<{ output: string; markdown?: string }>("POST", "/api/direct/command", {
        room: selectedRoom,
        actor: selectedActor,
        command: cmd,
      });
      if (cmd === "/export" && res.markdown) {
        const blob = new Blob([res.markdown], { type: "text/markdown;charset=utf-8" });
        const a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = `${selectedActor}.md`;
        a.click();
      }
      onNotify(res.output || tr(lang, "Done", "\u5df2\u5b8c\u6210"));
      if (cmd === "/archive") {
        if (isSelected(selectedRoom, selectedActor)) selectSession(selectedRoom, "");
      } else {
        await loadHistory(selectedRoom, selectedActor);
      }
      await loadSessions();
      await loadArchives();
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleCloseCurrentTab = async () => {
    if (!selectedActor) return;
    try {
      const res = await api<{ closed?: boolean }>("POST", "/api/direct/close", {
        room: selectedRoom,
        actor: selectedActor,
      });
      onNotify(
        res.closed
          ? tr(lang, `Closed Chrome worker tab for ${selectedActor} (history preserved)`, `\u5df2\u5173\u95ed ${selectedActor} \u7684\u6d4f\u89c8\u5668\u6807\u7b7e\uff08\u5386\u53f2\u5df2\u4fdd\u7559\uff0c\u7eed\u804a\u81ea\u52a8\u6062\u590d\uff09`)
          : tr(lang, `No open Chrome tab found for ${selectedActor}`, `${selectedActor} \u5f53\u524d\u6ca1\u6709\u6253\u5f00\u7684\u6d4f\u89c8\u5668\u6807\u7b7e`)
      );
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleCloseAllIdleTabs = async () => {
    try {
      const res = await api<{ closedCount?: number; closedWindows?: number }>("POST", "/api/direct/close", {
        all: true,
      });
      onNotify(
        tr(
          lang,
          `Closed ${res.closedCount || 0} idle Chrome tab(s) (${res.closedWindows || 0} window(s))`,
          `\u5df2\u5173\u95ed ${res.closedCount || 0} \u4e2a\u7a7a\u95f2\u6d4f\u89c8\u5668\u6807\u7b7e\uff08${res.closedWindows || 0} \u4e2a\u7a97\u53e3\uff09`
        )
      );
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handlePruneColdSessions = async () => {
    try {
      const res = await api<{ archivedCount?: number; closedTabsCount?: number; closedWindows?: number }>("POST", "/api/direct/prune", {
        idleMinutes: 30,
      });
      onNotify(
        tr(
          lang,
          `Archived ${res.archivedCount || 0} cold session(s) & closed ${res.closedTabsCount || 0} idle Chrome tab(s)`,
          `\u5df2\u5f52\u6863 ${res.archivedCount || 0} \u4e2a\u51b7\u4f1a\u8bdd\u5e76\u5173\u95ed ${res.closedTabsCount || 0} \u4e2a\u7a7a\u95f2\u6d4f\u89c8\u5668\u6807\u7b7e`
        )
      );
      await loadSessions();
      await loadArchives();
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleCaptureDesktop = async () => {
    try {
      const res = await api<{ path?: string; filePath?: string }>("POST", "/api/screenshot/capture", {});
      const p = res.filePath || res.path;
      if (p) {
        setAttachments((prev) => [...prev, p]);
        onNotify(tr(lang, "Desktop screenshot attached", "\u5df2\u9644\u52a0\u684c\u9762\u622a\u56fe"));
      }
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handlePickFile = async () => {
    try {
      const picked = await api<{ path?: string; canceled?: boolean }>("POST", "/api/dialog/pick", {
        mode: "file",
        title: tr(lang, "Select local file to attach", "\u9009\u62e9\u8981\u9644\u52a0\u7684\u672c\u5730\u6587\u4ef6"),
      });
      if (!picked.canceled && picked.path) {
        setAttachments((prev) => [...prev, picked.path!]);
      }
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const handleRestoreArchive = async (id: string) => {
    try {
      const res = await api<{ session: DirectSession }>("POST", "/api/direct/archives/restore", { id });
      if (!projectBusy.current && isSelected(selectedRoom, selectedActor) && (!activeProjectId || res.session.room === activeProjectId)) {
        setRailTab("active");
        const room = res.session.room || "default";
        if (isSelected(room, res.session.actor)) await loadHistory(room, res.session.actor);
        else selectSession(room, res.session.actor);
      }
      await loadSessions();
      await loadArchives();
      onNotify(tr(lang, `Restored session ${res.session.actor}`, `\u5df2\u6062\u590d\u4f1a\u8bdd ${res.session.actor}`));
    } catch (e: any) {
      onNotify(errorNotice(lang, e));
    }
  };

  const filteredSessions = sessions.filter((s) => {
    if (activeProjectId && s.room !== activeProjectId) return false;
    if (!filter.trim()) return true;
    const q = filter.toLowerCase();
    return s.actor.toLowerCase().includes(q) || (s.lastMessage || "").toLowerCase().includes(q);
  });

  const tokRatio = currentSess && currentSess.contextLimit > 0
    ? Math.min(100, Math.round((currentSess.estimatedTokens / currentSess.contextLimit) * 100))
    : 0;

  return (
    <div class="main-area">
      <aside class="conv-rail">
        <div class="rail-head">
          <div class="rail-head-top">
            <span class="rail-title">{tr(lang, "WebNeon Chats", "WebNeon \u5bf9\u8bdd")}</span>
            <button class="btn primary sm" disabled={projectPending} onClick={handleNewChat}>{tr(lang, "+ New", "+ \u65b0\u5efa")}</button>
          </div>
          <div class="form-row" style="gap: 4px; flex-wrap: nowrap;">
            <select
              class="select"
              style="flex: 1; min-width: 0; padding: 5px 8px; font-size: 12px;"
              value={activeProjectId}
              disabled={projectPending}
              onChange={(e) => void handleSelectProject((e.target as HTMLSelectElement).value)}
              title={tr(lang, "Switch active project workspace", "\u5207\u6362\u5f53\u524d\u9879\u76ee\u5de5\u4f5c\u533a")}
            >
              <option value="">{tr(lang, "All Projects / Default", "\u5168\u90e8\u9879\u76ee / \u9ed8\u8ba4")}</option>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>📁 {p.name} ({p.sessionCount || 0})</option>
              ))}
            </select>
            <button class="btn sm" disabled={projectPending} title={tr(lang, "Add project directory", "\u6dfb\u52a0\u9879\u76ee\u76ee\u5f55")} onClick={handleAddProject}>{tr(lang, "+ Project", "+ \u9879\u76ee")}</button>
          </div>
          <input
            class="rail-search"
            placeholder={tr(lang, "Filter sessions...", "\u7b5b\u9009\u4f1a\u8bdd...")}
            value={filter}
            onInput={(e) => setFilter((e.target as HTMLInputElement).value)}
          />
        </div>

        <div class="rail-tabs">
          <button class={`rail-tab ${railTab === "active" ? "active" : ""}`} onClick={() => setRailTab("active")}>
            {tr(lang, "Active", "\u8fdb\u884c\u4e2d")} ({sessions.length})
          </button>
          <button
            class={`rail-tab ${railTab === "archives" ? "active" : ""}`}
            onClick={() => { setRailTab("archives"); void loadArchives(); }}
          >
            {tr(lang, "Archived", "\u5df2\u5f52\u6863")} ({archives.reduce((n, g) => n + g.count, 0)})
          </button>
        </div>

        {railTab === "active" && sessions.length > 0 && (
          <div style="display: flex; gap: 6px; padding: 6px 10px 4px; border-bottom: 1px solid var(--border);">
            <button
              class="btn sm"
              style="flex: 1; font-size: 11px; padding: 4px 6px;"
              title={tr(lang, "Close all idle Chrome worker tabs (active jobs & SQLite history are safe)", "\u5173\u95ed\u6240\u6709\u7a7a\u95f2 Chrome \u5de5\u4f5c\u6807\u7b7e\uff08\u4e0d\u4e2d\u65ad\u8fd0\u884c\u4e2d\u4efb\u52a1\uff0c\u4e0d\u4e22\u5386\u53f2\uff09")}
              onClick={() => void handleCloseAllIdleTabs()}
            >
              {tr(lang, "Close Idle Tabs", "\u5173\u7a7a\u95f2\u6807\u7b7e")}
            </button>
            <button
              class="btn sm"
              style="flex: 1; font-size: 11px; padding: 4px 6px;"
              title={tr(lang, "Archive unpinned sessions idle >30m and close their Chrome tabs", "\u5c06\u95f2\u7f6e >30 \u5206\u949f\u4e14\u672a\u7f6e\u9876\u7684\u51b7\u4f1a\u8bdd\u5f52\u6863\u5e76\u5173\u95ed\u6807\u7b7e")}
              onClick={() => void handlePruneColdSessions()}
            >
              {tr(lang, "Archive Cold", "\u5f52\u6863\u51b7\u4f1a\u8bdd")}
            </button>
          </div>
        )}

        <div class="rail-list">
          {railTab === "active" ? (
            filteredSessions.length === 0 ? (
              <div class="empty-state" style="padding: 24px 8px; font-size: 12px;">
                {tr(lang, 'No sessions yet. Click "+ New" or send a message on the right to start.', '\u6682\u65e0\u4f1a\u8bdd\u3002\u70b9\u51fb "+ \u65b0\u5efa" \u6216\u5728\u53f3\u4fa7\u76f4\u63a5\u53d1\u9001\u6d88\u606f\u5f00\u59cb\u3002')}
              </div>
            ) : (
              filteredSessions.map((s) => (
                <div
                  key={s.key}
                  class={`conv-item ${s.actor === selectedActor && s.room === selectedRoom ? "active" : ""}`}
                  onClick={() => { if (!projectBusy.current) selectSession(s.room || "default", s.actor); }}
                >
                  <div class="conv-item-row">
                    <span class="conv-name">{s.pinned ? "📌 " : ""}{s.actor}</span>
                    <span class={`pill ${s.running ? "warn" : s.mode === "sandbox" ? "" : "accent"}`}>
                      {s.running ? tr(lang, "Running", "\u8fd0\u884c\u4e2d") : (s.mode || "ssh").toUpperCase()}
                    </span>
                  </div>
                  <div class="conv-meta">{s.lastMessage || s.cwd || tr(lang, "Idle", "\u7a7a\u95f2")}</div>
                </div>
              ))
            )
          ) : (
            archives.map((g) => (
              <div key={g.project}>
                <div class="conv-meta" style="padding: 6px 6px 2px; font-weight: 600;">{g.projectLabel}</div>
                {g.items.map((it) => (
                  <div key={it.id} class="conv-item">
                    <div class="conv-item-row">
                      <span class="conv-name">{it.actor}</span>
                      <button class="btn sm" onClick={() => handleRestoreArchive(it.id)}>{tr(lang, "Restore", "\u6062\u590d")}</button>
                    </div>
                    <div class="conv-meta">{it.messageCount} {tr(lang, "msgs", "\u6761\u6d88\u606f")} · {formatLocalDateTime(it.archivedAt)}</div>
                  </div>
                ))}
              </div>
            ))
          )}
        </div>
      </aside>

      <section class="chat-main">
        {!extConnected && <div class="hint-banner form-row">
          {tr(lang, "Chrome extension disconnected.", "Chrome \u6269\u5c55\u672a\u8fde\u63a5\u3002")}
          <button class="btn sm" onClick={onGoAccounts}>{tr(lang, "Open Bridge setup", "\u6253\u5f00\u6865\u63a5\u5411\u5bfc")}</button>
        </div>}
        <header class="chat-header">
          <div class="chat-header-left">
            <strong style="font-size: 14.5px; color: var(--text-strong);">
              {selectedActor || "web-gemini"}
            </strong>
            <button
              class={`pill ${(currentSess?.mode || "ssh") === "ssh" ? "accent" : ""}`}
              style="cursor: pointer;"
              title={tr(lang, "Toggle between Local Shell (SSH) and browser-only Sandbox", "\u5207\u6362\u672c\u5730 Shell (SSH) \u4e0e\u7eaf\u6c99\u7bb1\u6a21\u5f0f")}
              onClick={handleToggleMode}
            >
              {(currentSess?.mode || "ssh") === "ssh" ? tr(lang, "⚡ Local Shell (SSH)", "⚡ \u672c\u5730 Shell (SSH)") : tr(lang, "🧪 Sandbox", "🧪 \u6c99\u7bb1\u6a21\u5f0f")}
            </button>
            {(providers.length > 0 || currentSess?.backend?.startsWith("provider:")) && (
              <select
                class="select"
                style="padding: 3px 8px; font-size: 12px;"
                title={tr(lang, "Switch active LLM backend for this session", "\u5207\u6362\u5f53\u524d\u4f1a\u8bdd\u4f7f\u7528\u7684\u540e\u7aef\u5f15\u64ce")}
                value={currentSess?.backend || "webllm"}
                onChange={(e) => void handleSwitchBackend((e.target as HTMLSelectElement).value)}
              >
                <option value="webllm">{tr(lang, "WebNeon (Browser)", "WebNeon\uff08\u6d4f\u89c8\u5668\uff09")}</option>
                {currentSess?.backend?.startsWith("provider:") && !providers.some(p => `provider:${p.id}` === currentSess.backend) && (
                  <option disabled value={currentSess.backend}>{currentSess.backend} · {tr(lang, "Unavailable", "\u4e0d\u53ef\u7528")}</option>
                )}
                {providers.map((p) => (
                  <option key={p.id} value={`provider:${p.id}`}>
                    API: {p.name || p.id} ({p.defaultModel || p.kind})
                  </option>
                ))}
              </select>
            )}
            <button class="pill cwd-chip" title={currentSess?.cwd || tr(lang, "Select working directory", "\u9009\u62e9\u5de5\u4f5c\u76ee\u5f55")} onClick={handlePickCwd}>
              📁 {currentSess?.cwd || tr(lang, "Select working directory", "\u9009\u62e9\u5de5\u4f5c\u76ee\u5f55")}
            </button>
            {currentSess?.localDb && (
              <span class={`pill ${currentSess.localDb.syncStatus === "synced" ? "ok" : currentSess.localDb.syncStatus === "recovered" ? "accent" : ""}`}>
                {tr(lang, "DB:", "\u6570\u636e\u5e93\uff1a")} {displayLabel(lang, currentSess.localDb.syncStatus)}
                {currentSess.localDb.recoveryCount > 0 ? ` (${tr(lang, "recovered", "\u5df2\u6062\u590d")} ×${currentSess.localDb.recoveryCount})` : ""}
              </span>
            )}
          </div>

          <div class="chat-header-right">
            <span class={`pill ${tokRatio >= 75 ? "warn" : ""}`} title={tr(lang, "Auto-compacts into a fresh session at 80% threshold", "\u8fbe\u5230 80% \u9608\u503c\u65f6\u81ea\u52a8\u65e0\u635f\u538b\u7f29\u5e76\u6362\u65b0\u4f1a\u8bdd")}>
              {tr(lang, "Context", "\u4e0a\u4e0b\u6587")} {Math.round((currentSess?.estimatedTokens || 0) / 1000)}K ({tokRatio}%)
            </span>
            <button class="btn sm" onClick={handleFork} title={tr(lang, "Clone this session into a new branch (/fork)", "\u5206\u652f\u514b\u9686\u5f53\u524d\u4f1a\u8bdd (/fork)")}>{tr(lang, "Fork", "\u5206\u652f")}</button>
            <button class="btn sm" onClick={handleTogglePin} title={tr(lang, "Pin or unpin session", "\u7f6e\u9876\u6216\u53d6\u6d88\u7f6e\u9876")}>{currentSess?.pinned ? tr(lang, "Unpin", "\u53d6\u6d88\u7f6e\u9876") : tr(lang, "Pin", "\u7f6e\u9876")}</button>
            <button class="btn sm" onClick={() => handleSlashQuick("/compact")} title={tr(lang, "Compact context into a fresh session", "\u538b\u7f29\u4e0a\u4e0b\u6587\u5e76\u6362\u65b0\u4f1a\u8bdd")}>{tr(lang, "Compact", "\u538b\u7f29")}</button>
            <button class="btn sm" onClick={() => handleSlashQuick("/undo")} title={tr(lang, "Undo last turn", "\u64a4\u56de\u4e0a\u4e00\u8f6e")}>{tr(lang, "Undo", "\u64a4\u56de")}</button>
            <button class="btn sm" onClick={() => handleSlashQuick("/export")} title={tr(lang, "Export Markdown", "\u5bfc\u51fa Markdown")}>{tr(lang, "Export", "\u5bfc\u51fa")}</button>
            <button class="btn sm" onClick={() => void handleCloseCurrentTab()} title={tr(lang, "Close Chrome worker tab without losing chat history", "\u5173\u95ed\u5f53\u524d\u4f1a\u8bdd\u7684\u6d4f\u89c8\u5668\u6807\u7b7e\uff08\u4fdd\u7559\u5386\u53f2\uff0c\u4e0b\u6b21\u7eed\u804a\u81ea\u52a8\u6062\u590d\uff09")}>{tr(lang, "Close Tab", "\u5173\u6807\u7b7e")}</button>
            <button class="btn sm" onClick={() => handleSlashQuick("/archive")} title={tr(lang, "Close tab and archive finished session", "\u5173\u95ed\u6807\u7b7e\u5e76\u5f52\u6863\u5df2\u7ed3\u675f\u4f1a\u8bdd")}>{tr(lang, "Archive", "\u5f52\u6863")}</button>
          </div>
        </header>

        <div class="messages-pane" onClick={handleMessagesPaneClick}>
          {messages.length === 0 && !currentSess?.running ? (
            <div class="onboarding-wrap">
              <div class="card">
                <h2 class="card-title">WebNeon</h2>
                <p>{tr(lang, "Delegate from your local agent through wla. Check the connection and copy setup instructions on Bridge. Rules and worker skills are optional.", "\u8bf7\u5728\u672c\u5730\u4e3b Agent \u4e2d\u901a\u8fc7 wla \u59d4\u6d3e\u4efb\u52a1\u3002\u5728\u6865\u63a5\u9875\u68c0\u67e5\u8fde\u63a5\u5e76\u590d\u5236\u63a5\u5165\u6307\u4ee4\u3002\u89c4\u5219\u548c\u7f51\u9875\u7aef\u6280\u80fd\u5747\u4e3a\u53ef\u9009\u9879\u3002")}</p>
                <div class="form-row">
                  <button class="btn primary" onClick={onGoAccounts}>{tr(lang, "Bridge setup and readiness", "\u6865\u63a5\u914d\u7f6e\u4e0e\u5c31\u7eea\u68c0\u67e5")}</button>
                  <button class="btn sm" onClick={handlePickCwd}>{tr(lang, "Select project folder", "\u9009\u62e9\u9879\u76ee\u76ee\u5f55")}</button>
                  <button class="btn sm" onClick={() => onGoSettings("runtime")}>{tr(lang, "Policy & MCP", "\u5b89\u5168\u7b56\u7565\u4e0e MCP")}</button>
                </div>
              </div>
            </div>
          ) : (
            messages.map((m) => {
              const hasSteps = !!(m.steps && m.steps.length > 0);
              const failedSteps = hasSteps ? m.steps!.filter((s) => !s.ok).length : 0;
              const stepsExpanded = !!expandedProcessMap[m.id];
              const isUser = m.role === "user";

              if (isUser) {
                return (
                  <div key={m.id} class="msg-row user">
                    <div class="msg-bubble">
                      <div class="md-body" dangerouslySetInnerHTML={{ __html: renderMarkdown(m.content || "", lang) }} />
                    </div>
                    <div class="msg-meta">
                      <span>{tr(lang, "You", "\u4f60")}</span>
                      <button
                        type="button"
                        class={`copy-mini-btn ${copiedKey === `msg-${m.id}` ? "copied" : ""}`}
                        onClick={() => void copyToClipboard(m.content || "", `msg-${m.id}`)}
                        title={tr(lang, "Copy message", "\u590d\u5236\u6d88\u606f")}
                      >
                        {copiedKey === `msg-${m.id}` ? tr(lang, "✓ Copied", "✓ \u5df2\u590d\u5236") : tr(lang, "Copy", "\u590d\u5236")}
                      </button>
                      <span title={formatLocalDateTime(m.timestamp, true)}>{formatLocalTime(m.timestamp)}</span>
                    </div>
                  </div>
                );
              }

              return (
                <div key={m.id} class={`msg-row ${m.role}`}>
                  <div class="msg-stack">
                    {hasSteps && (
                      <div class="process-panel" id={`proc-${m.id}`}>
                        <div class="process-panel-head" onClick={() => toggleProcessPanel(m.id)}>
                          <div class="process-panel-title">
                            <span>{stepsExpanded ? "▾" : "▸"}</span>
                            <span>
                              {tr(
                                lang,
                                `Process & Tool Calls (${m.steps!.length})`,
                                `\u6267\u884c\u8fc7\u7a0b\u4e0e\u5de5\u5177\u8c03\u7528\uff08${m.steps!.length} \u6b65\uff09`
                              )}
                            </span>
                            <span class="pill" style="font-weight: 500;">{summarizeOps(m.steps!)}</span>
                            {failedSteps > 0 ? (
                              <span class="pill bad">{tr(lang, `${failedSteps} failed`, `${failedSteps} \u6b65\u5931\u8d25`)}</span>
                            ) : (
                              <span class="pill ok">{tr(lang, "All OK", "\u5168\u90e8\u901a\u8fc7")}</span>
                            )}
                          </div>
                          <span class="conv-meta">
                            {stepsExpanded ? tr(lang, "Hide steps", "\u6536\u8d77\u8fc7\u7a0b") : tr(lang, "Show steps", "\u5c55\u5f00\u8fc7\u7a0b")}
                          </span>
                        </div>
                        {stepsExpanded && (
                          <div class="process-panel-body">
                            <div class="steps-list">
                              {m.steps!.map((st, idx) => (
                                <details key={idx} class="step-card">
                                  <summary>
                                    <span class="step-summary-left">
                                      <span class={st.ok ? "step-status-ok" : "step-status-fail"}>{st.ok ? "✓" : "✗"}</span>
                                      <span style="color: #94a3b8;">#{idx + 1}</span>
                                      <span class="step-op-tag">{st.op || st.kind}</span>
                                      <span class="step-cmd-inline">{flattenCmd(st.command || st.cwd || "")}</span>
                                    </span>
                                    <span style="color: #94a3b8; flex-shrink: 0;">
                                      {!st.ok && typeof st.exitCode === "number" ? `exit=${st.exitCode} · ` : ""}
                                      {st.elapsedMs ? `${st.elapsedMs}ms` : ""}
                                    </span>
                                  </summary>
                                  <div class="step-detail-bar">
                                    <span>{st.cwd ? `CWD: ${st.cwd}` : st.op || st.kind}</span>
                                    <div class="form-row" style="gap: 4px;">
                                      {st.command && (
                                        <button
                                          type="button"
                                          class={`copy-mini-btn ${copiedKey === `st-cmd-${m.id}-${idx}` ? "copied" : ""}`}
                                          onClick={(e) => {
                                            e.stopPropagation();
                                            void copyToClipboard(st.command || "", `st-cmd-${m.id}-${idx}`);
                                          }}
                                        >
                                          {copiedKey === `st-cmd-${m.id}-${idx}` ? "✓" : tr(lang, "Copy cmd", "\u590d\u5236\u547d\u4ee4")}
                                        </button>
                                      )}
                                      {(st.output || st.error) && (
                                        <button
                                          type="button"
                                          class={`copy-mini-btn ${copiedKey === `st-out-${m.id}-${idx}` ? "copied" : ""}`}
                                          onClick={(e) => {
                                            e.stopPropagation();
                                            void copyToClipboard(st.output || st.error || "", `st-out-${m.id}-${idx}`);
                                          }}
                                        >
                                          {copiedKey === `st-out-${m.id}-${idx}` ? "✓" : tr(lang, "Copy output", "\u590d\u5236\u8f93\u51fa")}
                                        </button>
                                      )}
                                    </div>
                                  </div>
                                  {st.command && st.command.includes("\n") && <pre>$ {st.command}</pre>}
                                  {(st.output || st.error) && <pre>{st.output || st.error}</pre>}
                                </details>
                              ))}
                            </div>
                          </div>
                        )}
                      </div>
                    )}

                    <div class="final-answer-card">
                      <div class="final-answer-head">
                        <div class="form-row" style="gap: 8px;">
                          <span class="final-answer-label">
                            {m.role === "system"
                              ? tr(lang, "ℹ System Notice", "ℹ \u7cfb\u7edf\u6d88\u606f")
                              : tr(lang, "✦ Final Output", "✦ \u6700\u7ec8\u8f93\u51fa")}
                          </span>
                          {hasSteps && (
                            <button
                              type="button"
                              class="copy-mini-btn"
                              onClick={() => toggleProcessPanel(m.id)}
                              title={tr(lang, "Toggle intermediate tool call steps", "\u5c55\u5f00/\u6536\u8d77\u4e2d\u95f4\u5de5\u5177\u8c03\u7528\u8fc7\u7a0b")}
                            >
                              ⚙ {tr(lang, `${m.steps!.length} tool step(s)`, `${m.steps!.length} \u6b65\u5de5\u5177\u8c03\u7528`)} ·{" "}
                              {stepsExpanded ? tr(lang, "Hide", "\u6536\u8d77") : tr(lang, "Inspect", "\u67e5\u770b")}
                            </button>
                          )}
                        </div>
                        <button
                          type="button"
                          class={`copy-mini-btn ${copiedKey === `msg-${m.id}` ? "copied" : ""}`}
                          onClick={() => void copyToClipboard(m.content || "", `msg-${m.id}`, tr(lang, "Copied Markdown to clipboard", "\u5df2\u590d\u5236 Markdown \u5230\u526a\u8d34\u677f"))}
                          title={tr(lang, "Copy full Markdown output", "\u4e00\u952e\u590d\u5236\u5b8c\u6574 Markdown \u8f93\u51fa")}
                        >
                          {copiedKey === `msg-${m.id}` ? tr(lang, "✓ Copied", "✓ \u5df2\u590d\u5236") : tr(lang, "📋 Copy", "📋 \u4e00\u952e\u590d\u5236")}
                        </button>
                      </div>
                      <div class="final-answer-body">
                        <div class="md-body" dangerouslySetInnerHTML={{ __html: renderMarkdown(m.content || "", lang) }} />
                        {m.error && <div class="msg-error">{m.error}</div>}
                      </div>
                    </div>
                  </div>
                  <div class="msg-meta">
                    <span>{selectedActor || "web-gemini"}</span>
                    {m.elapsedMs ? <span>{(m.elapsedMs / 1000).toFixed(1)}s</span> : null}
                    {hasSteps && (
                      <button
                        type="button"
                        class="copy-mini-btn"
                        onClick={() => {
                          setExpandedProcessMap((prev) => ({ ...prev, [m.id]: true }));
                          document.getElementById(`proc-${m.id}`)?.scrollIntoView({ behavior: "smooth", block: "nearest" });
                        }}
                      >
                        ⚙ {tr(lang, `View ${m.steps!.length} step(s)`, `\u67e5\u770b ${m.steps!.length} \u6b65\u8fc7\u7a0b`)}
                      </button>
                    )}
                    <button
                      type="button"
                      class={`copy-mini-btn ${copiedKey === `msg-bot-${m.id}` ? "copied" : ""}`}
                      onClick={() => void copyToClipboard(m.content || "", `msg-bot-${m.id}`, tr(lang, "Copied Markdown to clipboard", "\u5df2\u590d\u5236 Markdown \u5230\u526a\u8d34\u677f"))}
                    >
                      {copiedKey === `msg-bot-${m.id}` ? tr(lang, "✓ Copied", "✓ \u5df2\u590d\u5236") : tr(lang, "Copy Markdown", "\u590d\u5236\u5168\u6587")}
                    </button>
                    {m.checkpointId && (
                      <button
                        type="button"
                        class="copy-mini-btn"
                        title={tr(lang, `Rollback files modified in this turn (${m.checkpointId})`, `\u56de\u6eda\u672c\u8f6e\u4fee\u6539\u7684\u6587\u4ef6 (${m.checkpointId})`)}
                        onClick={() => void handleSlashQuick(`/rollback ${m.checkpointId}`)}
                      >
                        {tr(lang, "↩ Rollback Files", "↩ \u56de\u6eda\u6587\u4ef6")}
                      </button>
                    )}
                    <span title={formatLocalDateTime(m.timestamp, true)}>{formatLocalTime(m.timestamp)}</span>
                  </div>
                </div>
              );
            })
          )}

          {(currentSess?.running || liveSteps.length > 0 || liveDelta) && (
            <div class="msg-row assistant">
              <div class="msg-stack">
                <div class="process-panel">
                  <div class="process-panel-head" style="cursor: default;">
                    <div class="process-panel-title">
                      <span>⏳</span>
                      <span>
                        {tr(
                          lang,
                          `Executing Process · ${liveSteps.length} tool step(s) completed`,
                          `\u6b63\u5728\u6267\u884c\u8fc7\u7a0b · \u5df2\u5b8c\u6210 ${liveSteps.length} \u6b65\u5de5\u5177\u8c03\u7528`
                        )}
                      </span>
                    </div>
                    <span class="pill warn">{tr(lang, "In Progress", "\u8fd0\u884c\u4e2d")}</span>
                  </div>
                  <div class="process-panel-body">
                    {liveSteps.length > 0 ? (
                      <div class="steps-list">
                        {liveSteps.map((st, idx) => (
                          <details key={idx} class="step-card" open={idx === liveSteps.length - 1}>
                            <summary>
                              <span class="step-summary-left">
                                <span class={st.ok ? "step-status-ok" : "step-status-fail"}>{st.ok ? "✓" : "✗"}</span>
                                <span style="color: #94a3b8;">#{idx + 1}</span>
                                <span class="step-op-tag">{st.op || st.kind}</span>
                                <span class="step-cmd-inline">{flattenCmd(st.command || st.cwd || "")}</span>
                              </span>
                              <span style="color: #94a3b8; flex-shrink: 0;">{st.elapsedMs ? `${st.elapsedMs}ms` : ""}</span>
                            </summary>
                            {(st.output || st.error) && <pre>{st.output || st.error}</pre>}
                          </details>
                        ))}
                      </div>
                    ) : (
                      <div class="conv-meta" style="padding: 4px 2px;">
                        {tr(lang, "Waiting for WebNeon response or next local tool step...", "\u6b63\u5728\u7b49\u5f85 WebNeon \u54cd\u5e94\u6216\u4e0b\u4e00\u6b65\u672c\u5730\u5de5\u5177\u8c03\u7528...")}
                      </div>
                    )}

                    {liveDelta && (() => {
                      const isToolDirective = /(?:^|\n)\s*@@(?:SH|BRIDGE|TOOL|MCP|SKILL|SUBAGENT|UPLOAD|DOWNLOAD)\b/.test(liveDelta);
                      return (
                        <div class="live-stream-box">
                          <div class="live-stream-head">
                            <span>
                              {isToolDirective
                                ? tr(lang, "⚡ Generating Tool Directive (Process)", "⚡ \u6b63\u5728\u751f\u6210\u5de5\u5177\u8c03\u7528\u6307\u4ee4\uff08\u8fc7\u7a0b\uff0c\u975e\u6700\u7ec8\u8f93\u51fa\uff09")
                                : tr(lang, "💬 Live Streaming Preview (Process — not final yet)", "💬 \u5b9e\u65f6\u6d41\u5f0f\u9884\u89c8\uff08\u751f\u6210\u4e2d\uff0c\u975e\u6700\u7ec8\u8f93\u51fa\uff09")}
                            </span>
                            <span class="conv-meta">{tr(lang, `${liveDelta.length} chars`, `${liveDelta.length} \u4e2a\u5b57\u7b26`)}</span>
                          </div>
                          <div class="live-stream-body">
                            {isToolDirective ? (
                              <pre style="margin: 0; font-family: var(--font-mono); font-size: 12px; white-space: pre-wrap;">{liveDelta}</pre>
                            ) : (
                              <div class="md-body" dangerouslySetInnerHTML={{ __html: renderMarkdown(liveDelta, lang) }} />
                            )}
                          </div>
                        </div>
                      );
                    })()}
                  </div>
                </div>
              </div>
            </div>
          )}
          {pendingApprovals.length > 0 && (
            <div style="display: flex; flex-direction: column; gap: 8px; margin: 8px 0;">
              {pendingApprovals.map((ap) => (
                <div key={ap.id} class="card" style="border-color: var(--warn); background: var(--warn-weak);">
                  <div class="conv-item-row">
                    <strong style="color: var(--text-strong);">
                      {tr(lang, "Approval Required", "\u9700\u8981\u5ba1\u6279")} · [{ap.op}]
                    </strong>
                    <span class={`pill ${ap.risk === "high" ? "danger" : "warn"}`}>
                      {tr(lang, "Risk:", "\u98ce\u9669:")} {displayLabel(lang, ap.risk)}
                    </span>
                  </div>
                  <div class="conv-meta" style="white-space: normal;">
                    {ap.reason} {ap.cwd ? `· CWD: ${ap.cwd}` : ""}
                  </div>
                  <pre style="margin: 6px 0; padding: 8px; border-radius: 6px; background: var(--bg-1); font-size: 12px; overflow-x: auto; white-space: pre-wrap;">
                    {(ap.detail || ap.summary).split("\n").map((line, i) => {
                      const color = line.startsWith("+") && !line.startsWith("+++")
                        ? "var(--ok, #22c55e)"
                        : line.startsWith("-") && !line.startsWith("---")
                        ? "var(--danger, #ef4444)"
                        : line.startsWith("@@")
                        ? "var(--accent-text, #60a5fa)"
                        : "inherit";
                      return <div key={i} style={`color: ${color};`}>{line || " "}</div>;
                    })}
                  </pre>
                  <div class="form-row">
                    <button class="btn primary sm" onClick={() => void handleApprovalDecision(ap.id, "allow_once")}>{tr(lang, "Allow Once", "\u4ec5\u5141\u8bb8\u672c\u6b21")}</button>
                    <button class="btn sm" onClick={() => void handleApprovalDecision(ap.id, "allow_session")}>{tr(lang, "Allow for Session", "\u672c\u4f1a\u8bdd\u653e\u884c")}</button>
                    <button class="btn danger sm" onClick={() => void handleApprovalDecision(ap.id, "deny")}>{tr(lang, "Deny", "\u62d2\u7edd")}</button>
                  </div>
                </div>
              ))}
            </div>
          )}
          <div ref={listEndRef} />
        </div>

        <div class="composer-wrap">
          <div class="composer-inner">
            {attachments.length > 0 && (
              <div class="attach-strip">
                {attachments.map((p, idx) => (
                  <span key={idx} class="pill">
                    📎 {p.split(/[\\/]/).pop()}
                    <button aria-label={tr(lang, `Remove attachment: ${p}`, `\u79fb\u9664\u9644\u4ef6\uff1a${p}`)}
                      style="border:none;background:none;color:inherit;cursor:pointer;padding:0 2px;"
                      onClick={() => setAttachments((prev) => prev.filter((_, i) => i !== idx))}
                    >×</button>
                  </span>
                ))}
              </div>
            )}
            <div class="composer-box">
              <textarea
                class="composer-textarea"
                placeholder={tr(
                  lang,
                  "Type an instruction for the local shell, or a slash command like /compact, /rollback, /cwd, /mode (Enter to send, Shift+Enter for newline)",
                  "\u8f93\u5165\u6307\u4ee4\u7ed9 WebNeon \u672c\u5730\u5de5\u4f5c\u533a\uff0c\u6216\u8f93\u5165 /compact\u3001/rollback\u3001/cwd\u3001/mode \u7b49\u659c\u6760\u547d\u4ee4\uff08Enter \u53d1\u9001\uff0cShift+Enter \u6362\u884c\uff09"
                )}
                value={draft}
                onInput={(e) => setDraft((e.target as HTMLTextAreaElement).value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                    e.preventDefault();
                    if (!sending && !currentSess?.running) {
                      void handleSend();
                    }
                  }
                }}
              />
              <div class="composer-toolbar">
                <div class="composer-tools">
                  <button class="btn sm" onClick={handlePickFile}>{tr(lang, "📎 Attach", "📎 \u9644\u4ef6")}</button>
                  <button class="btn sm" onClick={handleCaptureDesktop}>{tr(lang, "📷 Screenshot", "📷 \u622a\u5c4f")}</button>
                  <input ref={fileInputRef} type="file" style="display:none;" />
                </div>
                <div class="composer-tools">
                  {currentSess?.running ? (
                    <button class="btn danger" onClick={handleAbort}>{tr(lang, "Stop", "\u505c\u6b62")}</button>
                  ) : (
                    <button class="btn primary" disabled={projectPending || sending || !draft.trim()} onClick={handleSend}>
                      {tr(lang, "Send ↵", "\u53d1\u9001 ↵")}
                    </button>
                  )}
                </div>
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>
  );
}
