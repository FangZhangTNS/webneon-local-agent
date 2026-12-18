package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/mcpclient"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

type subagentEntry struct {
	rec    shellbridge.SubagentRecord
	cancel context.CancelFunc
}

func (s *Server) activeMCPServerNames(wsRoot string) []string {
	if s.mcpMgr == nil {
		return nil
	}
	var names []string
	for _, srv := range s.mcpMgr.ListSummaries(wsRoot) {
		if srv.Enabled {
			names = append(names, srv.Name)
		}
	}
	return names
}

// discoverDynamicMCPTools queries cached tools/list for WLA-managed and project-scoped MCP servers
// with a tight timeout so native ProviderRunner exposes exact JSON Schemas without cold-starting
// unrelated host-global MCP servers on every turn.
func (s *Server) discoverDynamicMCPTools(ctx context.Context, wsRoot string) []shellbridge.DynamicMCPTool {
	if s.mcpMgr == nil {
		return nil
	}
	servers := s.mcpMgr.ListSummaries(wsRoot)
	var enabled []string
	for _, srv := range servers {
		if srv.Enabled && (srv.Managed || srv.Source == "project/.mcp.json") {
			enabled = append(enabled, srv.Name)
		}
	}
	if len(enabled) == 0 {
		return nil
	}
	var mu sync.Mutex
	var out []shellbridge.DynamicMCPTool
	var wg sync.WaitGroup
	for _, srvName := range enabled {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("panic in discoverDynamicMCPTools", "server", name, "panic", fmt.Sprint(rec))
				}
			}()
			tCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			tools, err := s.mcpMgr.ListToolsCached(tCtx, wsRoot, name, 5*time.Minute)
			if err != nil || len(tools) == 0 {
				return
			}
			mu.Lock()
			for _, t := range tools {
				out = append(out, shellbridge.DynamicMCPTool{
					ToolName:     shellbridge.SanitizeMCPFunctionName(name, t.Name),
					Server:       name,
					MCPTool:      t.Name,
					Description:  t.Description,
					InputSchema:  t.InputSchema,
					ReadOnlyHint: t.ReadOnlyHint,
				})
			}
			mu.Unlock()
		}(srvName)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].ToolName < out[j].ToolName })
	return out
}

// discoverWebLLMMCPToolSummaries converts cached dynamic MCP tool definitions into compact,
// secret-free schema signatures injected into WebGemini bootstrap prompts for @@MCP calls.
func (s *Server) discoverWebLLMMCPToolSummaries(ctx context.Context, wsRoot string) []state.MCPToolSummary {
	dyn := s.discoverDynamicMCPTools(ctx, wsRoot)
	if len(dyn) == 0 {
		return nil
	}
	out := make([]state.MCPToolSummary, 0, len(dyn))
	for _, t := range dyn {
		out = append(out, state.MCPToolSummary{
			Server:        t.Server,
			Name:          t.MCPTool,
			Description:   t.Description,
			ParamsSummary: formatCompactMCPSchema(t.InputSchema),
			ReadOnly:      t.ReadOnlyHint,
		})
	}
	return out
}

func formatCompactMCPSchema(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || len(schema) == 0 {
		return "{}"
	}
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return "{}"
	}
	reqSet := map[string]bool{}
	if reqRaw, ok := schema["required"].([]any); ok {
		for _, item := range reqRaw {
			if s, ok := item.(string); ok {
				reqSet[s] = true
			}
		}
	} else if reqStrs, ok := schema["required"].([]string); ok {
		for _, s := range reqStrs {
			reqSet[s] = true
		}
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		typ := "any"
		if pm, ok := props[k].(map[string]any); ok {
			if t, ok := pm["type"].(string); ok && strings.TrimSpace(t) != "" {
				typ = t
			}
		}
		opt := "?"
		if reqSet[k] {
			opt = ""
		}
		parts = append(parts, fmt.Sprintf("%q%s: %s", k, opt, typ))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// --- Code Checkpoints & Turn Rollback HTTP API ---

func (s *Server) handleCheckpointsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	sessKey := ""
	room := strings.TrimSpace(r.URL.Query().Get("room"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	if actor != "" {
		sessKey = state.DirectKey(room, actor)
	}
	writeOK(w, map[string]any{
		"checkpoints": s.checkpoints.List(sessKey),
	})
}

func (s *Server) handleCheckpointsRollback(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Room         string `json:"room,omitempty"`
		Actor        string `json:"actor,omitempty"`
		CheckpointID string `json:"checkpointId,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	sessKey := ""
	if strings.TrimSpace(req.Actor) != "" {
		sessKey = state.DirectKey(req.Room, req.Actor)
	}
	res, err := s.checkpoints.Rollback(sessKey, req.CheckpointID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "ROLLBACK_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}

// --- Outbound LLM Providers HTTP API (never an inbound proxy) ---

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, defID := s.llmStore.ListSummaries()
		writeOK(w, map[string]any{
			"defaultProviderId": defID,
			"providers":         list,
		})
	case http.MethodPost:
		var req llm.ProviderConfig
		if !decodeJSONBody(w, r, &req, 256<<10) {
			return
		}
		summary, err := s.llmStore.Upsert(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_PROVIDER", err.Error())
			return
		}
		if s.events != nil {
			s.events.Publish("providers.changed", map[string]any{"providerId": summary.ID})
		}
		writeOK(w, summary)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or POST required")
	}
}

func (s *Server) handleProvidersDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if err := s.llmStore.Delete(req.ID); err != nil {
		writeErr(w, http.StatusNotFound, "PROVIDER_NOT_FOUND", err.Error())
		return
	}
	if s.events != nil {
		s.events.Publish("providers.changed", map[string]any{"deletedId": req.ID})
	}
	writeOK(w, map[string]any{"deletedId": req.ID})
}

func (s *Server) handleProvidersDefault(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if err := s.llmStore.SetDefault(req.ID); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_PROVIDER", err.Error())
		return
	}
	writeOK(w, map[string]any{"defaultProviderId": strings.TrimSpace(req.ID)})
}

// --- Security Policy & Interactive Approval HTTP API ---

func (s *Server) handleSecurityPolicy(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeOK(w, s.approvals.Policy())
	case http.MethodPost:
		var req approval.SecurityPolicy
		if !decodeJSONBody(w, r, &req, 64<<10) {
			return
		}
		updated, err := s.approvals.UpdatePolicy(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
			return
		}
		if s.events != nil {
			s.events.Publish("security.policy.changed", map[string]any{
				"mode":               updated.Mode,
				"approvalTimeoutSec": updated.ApprovalTimeoutSec,
			})
		}
		writeOK(w, updated)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or POST required")
	}
}

func (s *Server) handleApprovalsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	sessKey := ""
	room := strings.TrimSpace(r.URL.Query().Get("room"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	if actor != "" {
		sessKey = protocol.NormalizeTaskID(room) + ":" + actor
	}
	writeOK(w, map[string]any{
		"policy":  s.approvals.Policy(),
		"pending": s.approvals.Pending(sessKey),
	})
}

func (s *Server) handleApprovalsDecide(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string            `json:"id"`
		Decision approval.Decision `json:"decision"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if err := s.approvals.Decide(req.ID, req.Decision); err != nil {
		writeErr(w, http.StatusBadRequest, "APPROVAL_DECIDE_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{"id": req.ID, "decision": req.Decision})
}

// --- Native MCP Client HTTP API ---

func (s *Server) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ws := s.resolveQueryWorkspace(r)
		writeOK(w, map[string]any{
			"workspace": ws,
			"servers":   s.mcpMgr.ListSummaries(ws),
		})
	case http.MethodPost:
		var req mcpclient.ServerConfig
		if !decodeJSONBody(w, r, &req, 256<<10) {
			return
		}
		summary, err := s.mcpMgr.UpsertServer(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "MCP_INVALID_CONFIG", err.Error())
			return
		}
		writeOK(w, summary)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or POST required")
	}
}

func (s *Server) handleMCPServersDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if err := s.mcpMgr.DeleteServer(req.Name); err != nil {
		writeErr(w, http.StatusNotFound, "MCP_SERVER_NOT_FOUND", err.Error())
		return
	}
	writeOK(w, map[string]any{"deleted": req.Name})
}

func (s *Server) handleMCPTools(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Server string `json:"server"`
		CWD    string `json:"cwd,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	ws := strings.TrimSpace(req.CWD)
	if ws == "" {
		ws = s.resolveQueryWorkspace(r)
	}
	tools, err := s.mcpMgr.ListTools(r.Context(), ws, req.Server)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "MCP_LIST_TOOLS_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"server": req.Server,
		"tools":  tools,
	})
}

func (s *Server) handleMCPCall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Server string `json:"server"`
		Tool   string `json:"tool,omitempty"`
		Args   string `json:"args,omitempty"`
		CWD    string `json:"cwd,omitempty"`
	}
	if !readPost(w, r, &req, 1<<20) {
		return
	}
	ws := strings.TrimSpace(req.CWD)
	if ws == "" {
		ws = s.resolveQueryWorkspace(r)
	}
	res, err := s.mcpMgr.CallTool(r.Context(), ws, req.Server, req.Tool, req.Args)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "MCP_CALL_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}

// --- Subagent Orchestration & HTTP API ---

func (s *Server) handleSubagentsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	s.subagentMu.Lock()
	items := make([]shellbridge.SubagentRecord, 0, len(s.subagents))
	for _, e := range s.subagents {
		items = append(items, e.rec)
	}
	s.subagentMu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].StartedAt > items[j].StartedAt })
	writeOK(w, map[string]any{
		"maxConcurrent": shellbridge.MaxConcurrentSubagents,
		"subagents":     items,
	})
}

func (s *Server) handleSubagentsSpawn(w http.ResponseWriter, r *http.Request) {
	var req shellbridge.SubagentRequest
	if !readPost(w, r, &req, 512<<10) {
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "prompt is required")
		return
	}
	if strings.TrimSpace(req.CWD) == "" {
		req.CWD = s.resolveQueryWorkspace(r)
	}
	res, err := s.spawnSubagent(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "SUBAGENT_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleSubagentsCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	s.subagentMu.Lock()
	entry, ok := s.subagents[strings.TrimSpace(req.ID)]
	var cancel context.CancelFunc
	if ok {
		cancel = entry.cancel
	}
	s.subagentMu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "SUBAGENT_NOT_FOUND", fmt.Sprintf("subagent %q not found", req.ID))
		return
	}
	if cancel != nil {
		cancel()
	}
	writeOK(w, map[string]any{"id": req.ID, "canceled": true})
}

const maxSubagentHistory = 100

func (s *Server) spawnSubagent(ctx context.Context, req shellbridge.SubagentRequest) (retRes shellbridge.SubagentResult, retErr error) {
	if req.Depth > shellbridge.MaxSubagentDepth {
		return shellbridge.SubagentResult{}, fmt.Errorf("SUBAGENT_DEPTH_EXCEEDED: max depth is %d", shellbridge.MaxSubagentDepth)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return shellbridge.SubagentResult{}, fmt.Errorf("INVALID_ARGS: prompt is required")
	}

	start := time.Now()
	subID := shellbridge.NewSubagentID()
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "worker"
	}
	cwd := resolveValidDir(req.CWD, s.resolveRoomCWD(req.ParentRoom))
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var repoRoot, wtPath string
	runCWD := cwd
	parentRoom := nonEmptyStr(req.ParentRoom, protocol.DefaultTaskID)
	defer func() {
		if s.approvals != nil {
			s.approvals.ClearSession(state.DirectKey(parentRoom, subID))
		}
		if rec := recover(); rec != nil {
			slog.Error("panic in spawnSubagent", "id", subID, "role", role, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			if wtPath != "" {
				if strings.TrimSpace(shellbridge.CollectGitDiffStat(context.Background(), wtPath)) == "" {
					shellbridge.RemoveGitWorktree(repoRoot, wtPath)
				}
			}
			errMsg := fmt.Sprintf("subagent internal panic: %v", rec)
			s.finishSubagentRecord(subID, "failed", "", "", 0, 0, "", "", nil, start, errMsg)
			retErr = fmt.Errorf("SUBAGENT_PANIC: %v", rec)
			retRes = shellbridge.SubagentResult{
				ID:        subID,
				Role:      role,
				Status:    "failed",
				CWD:       runCWD,
				ReadOnly:  req.ReadOnly,
				Error:     errMsg,
				ElapsedMs: time.Since(start).Milliseconds(),
			}
		}
	}()

	// Register immediately as "queued" BEFORE waiting for a concurrency slot so
	// callers and UI can observe queued subagents and cancel them while waiting.
	rec := shellbridge.SubagentRecord{
		ID:          subID,
		ParentRoom:  req.ParentRoom,
		ParentActor: req.ParentActor,
		Role:        role,
		Prompt:      truncatePreviewText(req.Prompt, 300),
		Status:      "queued",
		CWD:         cwd,
		ReadOnly:    req.ReadOnly,
		Depth:       req.Depth,
		StartedAt:   start.UTC().Format(time.RFC3339),
	}
	s.subagentMu.Lock()
	s.subagents[subID] = &subagentEntry{rec: rec, cancel: cancel}
	s.subagentMu.Unlock()

	if s.events != nil {
		s.events.Publish("subagent.queued", map[string]any{
			"id":          rec.ID,
			"role":        rec.Role,
			"parentRoom":  rec.ParentRoom,
			"parentActor": rec.ParentActor,
			"status":      rec.Status,
		})
	}

	// Acquire bounded concurrency semaphore (hard cap 4).
	// Nested subagents (Depth > 1) are spawned by a parent already holding a semaphore slot:
	// never block-wait on the same semaphore or all-full nested trees would deadlock.
	if req.Depth > 1 {
		select {
		case s.subagentSem <- struct{}{}:
			defer func() { <-s.subagentSem }()
		default:
			err := fmt.Errorf("SUBAGENT_POOL_SATURATED: nested subagent cannot block while all %d slots are occupied (deadlock prevention)", shellbridge.MaxConcurrentSubagents)
			s.finishSubagentRecord(subID, "failed", "", "", 0, 0, "", "", nil, start, err.Error())
			return shellbridge.SubagentResult{ID: subID, Role: role, Status: "failed", CWD: cwd, ReadOnly: req.ReadOnly, Error: err.Error(), ElapsedMs: time.Since(start).Milliseconds()}, err
		}
	} else {
		select {
		case s.subagentSem <- struct{}{}:
			defer func() { <-s.subagentSem }()
		case <-subCtx.Done():
			err := subCtx.Err()
			s.finishSubagentRecord(subID, "canceled", "", "", 0, 0, "", "", nil, start, err.Error())
			return shellbridge.SubagentResult{ID: subID, Role: role, Status: "canceled", CWD: cwd, ReadOnly: req.ReadOnly, Error: err.Error(), ElapsedMs: time.Since(start).Milliseconds()}, err
		}
	}

	if strings.EqualFold(strings.TrimSpace(req.Isolate), "worktree") && !req.ReadOnly {
		var wtErr error
		repoRoot, wtPath, wtErr = shellbridge.CreateGitWorktree(subCtx, cwd, subID)
		if wtErr != nil {
			s.finishSubagentRecord(subID, "failed", "", "", 0, 0, "", "", nil, start, wtErr.Error())
			return shellbridge.SubagentResult{ID: subID, Role: role, Status: "failed", CWD: cwd, Error: wtErr.Error(), ElapsedMs: time.Since(start).Milliseconds()}, wtErr
		}
		runCWD = wtPath
	}

	ws, err := shellbridge.NewWorkspace(runCWD)
	if err != nil {
		if wtPath != "" {
			shellbridge.RemoveGitWorktree(repoRoot, wtPath)
		}
		s.finishSubagentRecord(subID, "failed", "", "", 0, 0, "", "", nil, start, err.Error())
		return shellbridge.SubagentResult{ID: subID, Role: role, Status: "failed", CWD: runCWD, Error: err.Error(), ElapsedMs: time.Since(start).Milliseconds()}, fmt.Errorf("INVALID_CWD: %w", err)
	}

	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = shellbridge.DefaultSubagentMaxTurn
	}
	if maxTurns > shellbridge.HardSubagentMaxTurn {
		maxTurns = shellbridge.HardSubagentMaxTurn
	}

	s.subagentMu.Lock()
	if entry, ok := s.subagents[subID]; ok {
		entry.rec.Status = "running"
		entry.rec.CWD = runCWD
		entry.rec.WorktreePath = wtPath
		rec = entry.rec
	}
	s.subagentMu.Unlock()

	if s.events != nil {
		s.events.Publish("subagent.started", map[string]any{
			"id":          rec.ID,
			"role":        rec.Role,
			"parentRoom":  rec.ParentRoom,
			"parentActor": rec.ParentActor,
			"status":      rec.Status,
		})
	}

	// Select outbound Provider if explicitly requested or configured as default; otherwise use WebLLM bridge.
	var provider llm.Provider
	var providerCfg llm.ProviderConfig
	backendLabel := protocol.BackendWebLLM
	if !strings.EqualFold(strings.TrimSpace(req.Provider), protocol.BackendWebLLM) {
		if p, cfg, pErr := s.llmStore.Resolve(req.Provider); pErr == nil {
			provider = p
			providerCfg = cfg
			backendLabel = "provider:" + cfg.ID
		} else if strings.TrimSpace(req.Provider) != "" {
			s.finishSubagentRecord(subID, "failed", backendLabel, "", 0, 0, "", "", nil, start, pErr.Error())
			if wtPath != "" {
				shellbridge.RemoveGitWorktree(repoRoot, wtPath)
			}
			return shellbridge.SubagentResult{}, pErr
		}
	}

	var runRes shellbridge.RunResult
	var runErr error
	hooks := s.buildWGRunHooks(runCWD, nil, req.WithAgents)
	if strings.TrimSpace(req.ParentActor) != "" && hooks.Authorize != nil {
		baseAuth := hooks.Authorize
		parentActor := strings.TrimSpace(req.ParentActor)
		hooks.Authorize = func(aCtx context.Context, aReq shellbridge.AuthRequest) (bool, string) {
			aReq.Room = parentRoom
			aReq.Actor = parentActor
			aReq.SessionKey = state.DirectKey(parentRoom, parentActor)
			prefix := fmt.Sprintf("[subagent:%s/%s] ", role, subID)
			if !strings.HasPrefix(aReq.Summary, prefix) {
				aReq.Summary = prefix + aReq.Summary
			}
			return baseAuth(aCtx, aReq)
		}
	}

	if provider != nil {
		sysCtx := state.BuildProviderSystemPrompt(state.ContextInjectOptions{
			WithAgents:   req.WithAgents,
			DataDir:      s.paths.ConfigDir,
			WorkspaceDir: runCWD,
			Room:         req.ParentRoom,
			Actor:        role,
			Backend:      backendLabel,
			CWD:          runCWD,
			BridgeMode:   "ssh",
		}, s.activeMCPServerNames(runCWD))
		roleHeader := fmt.Sprintf("Subagent role: %s (id=%s, readOnly=%v). Complete the delegated task concisely and return a factual summary.\n\n", role, subID, req.ReadOnly)
		pr := shellbridge.NewProviderRunner(ws, hooks)
		runRes, runErr = pr.Run(subCtx, shellbridge.ProviderRunConfig{
			Provider:      provider,
			Model:         nonEmptyStr(req.Model, providerCfg.DefaultModel),
			Room:          nonEmptyStr(req.ParentRoom, protocol.DefaultTaskID),
			Actor:         subID,
			Root:          runCWD,
			SystemPrompt:  roleHeader + sysCtx.Text,
			ExtraMCPTools: s.discoverDynamicMCPTools(subCtx, runCWD),
			Prompt:        req.Prompt,
			Mode:          "ssh",
			ReadOnly:      req.ReadOnly,
			AllowSubagent: req.Depth < shellbridge.MaxSubagentDepth,
			SubagentDepth: req.Depth,
			MaxTurns:      maxTurns,
		})
	} else {
		br := s.resolveAccountExtBridge()
		if br == nil || !br.Status().Connected {
			runErr = protocol.ErrExtNotConnected("subagent requires either a configured LLM provider or a connected Chrome extension bridge")
		} else {
			slot := "subagent:" + subID
			sel, selErr := s.acquireWebLLMSlotWithWait(subCtx, slot)
			if selErr != nil {
				runErr = selErr
			} else {
				defer s.resolveAccountPool().HoldWorker(slot, sel.AccountID)()
				worker := &bridgeWorker{accountExtBridge: s.wrapExtForProfile(br, sel.ProfileID)}
				defer func() {
					if retainWorker(runErr) {
						return
					}
					worker.close(subCtx, slot, false)
				}()
				roNotice := ""
				if req.ReadOnly {
					roNotice = "\nSTRICT READ-ONLY MODE: Do NOT create, modify, move, or delete any files. Any mutating command will be blocked by the bridge.\n"
				}
				rolePrompt := fmt.Sprintf("[Subagent role=%s id=%s readOnly=%v]%s\nComplete the following delegated task independently and provide a concise, factual final summary.\n\n%s",
					role, subID, req.ReadOnly, roNotice, req.Prompt)
				injected := state.BuildWebLLMBootstrapContext(state.ContextInjectOptions{
					WithAgents:   req.WithAgents,
					DataDir:      s.paths.ConfigDir,
					WorkspaceDir: runCWD,
					Room:         nonEmptyStr(req.ParentRoom, protocol.DefaultTaskID),
					Actor:        role,
					Title:        "Subagent " + role,
					Backend:      protocol.BackendWebLLM,
					CWD:          runCWD,
					BridgeMode:   "ssh",
					MCPTools:     s.discoverWebLLMMCPToolSummaries(subCtx, runCWD),
				}, rolePrompt)
				runner := shellbridge.NewRunner(worker, ws, hooks)
				runRes, runErr = runner.Run(subCtx, shellbridge.RunConfig{
					Slot:               slot,
					Room:               nonEmptyStr(req.ParentRoom, protocol.DefaultTaskID),
					Actor:              subID,
					Root:               runCWD,
					Prompt:             rolePrompt,
					BootstrapPrompt:    injected.Text,
					GeminiURL:          sel.GeminiURL,
					ProfileID:          sel.ProfileID,
					Mode:               "ssh",
					ReadOnly:           req.ReadOnly,
					SubagentDepth:      req.Depth,
					AllowNaturalFinish: true,
					MaxTurns:           maxTurns,
					PollInterval:       getWebLLMPollInterval(),
				})
				s.reportWebLLMAccountOutcome(slot, sel.AccountID, runErr)
			}
		}
	}

	diffStat := ""
	if wtPath != "" {
		diffStat = shellbridge.CollectGitDiffStat(context.Background(), wtPath)
		// Clean up untouched temporary worktrees automatically; keep modified ones for parent inspection.
		if strings.TrimSpace(diffStat) == "" {
			shellbridge.RemoveGitWorktree(repoRoot, wtPath)
			wtPath = ""
		}
	}

	status := "completed"
	errStr := ""
	if runErr != nil {
		if subCtx.Err() != nil {
			status = "canceled"
		} else {
			status = "failed"
		}
		errStr = runErr.Error()
	}
	summary := strings.TrimSpace(runRes.Summary)
	if summary == "" {
		summary = strings.TrimSpace(runRes.LastReply)
	}
	s.finishSubagentRecord(subID, status, backendLabel, runRes.Model, runRes.Turns, runRes.OpsExecuted, diffStat, summary, runRes.Usage, start, errStr)

	result := shellbridge.SubagentResult{
		ID:           subID,
		Role:         role,
		Status:       status,
		Backend:      backendLabel,
		Model:        runRes.Model,
		CWD:          runCWD,
		WorktreePath: wtPath,
		ReadOnly:     req.ReadOnly,
		Turns:        runRes.Turns,
		OpsExecuted:  runRes.OpsExecuted,
		DiffStat:     diffStat,
		Summary:      summary,
		Usage:        runRes.Usage,
		ElapsedMs:    time.Since(start).Milliseconds(),
		Error:        errStr,
	}
	return result, runErr
}

func (s *Server) acquireWebLLMSlotWithWait(ctx context.Context, slot string) (webLLMAccountSelection, error) {
	// If accounts are configured and temporarily at concurrency capacity (e.g. parent + 3 subagents = 4),
	// wait smoothly up to 15s for a slot to free up instead of failing immediately or deadlocking forever.
	waitCtx, waitCancel := context.WithTimeout(ctx, 15*time.Second)
	defer waitCancel()
	for {
		acct, acctURL, selErr := s.selectWebLLMAccountForSlot(slot, "")
		if selErr == nil {
			return webLLMAccountSelection{
				AccountID:   acct.ID,
				ProfileID:   nonEmptyStr(acct.ProfileID, "default"),
				AuthUser:    acct.AuthUser,
				HasAuthUser: true,
				GeminiURL:   acctURL,
			}, nil
		}
		if strings.Contains(selErr.Error(), "ACCOUNT_AT_CAPACITY") {
			timer := time.NewTimer(300 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return webLLMAccountSelection{}, ctx.Err()
			case <-waitCtx.Done():
				timer.Stop()
				return webLLMAccountSelection{}, selErr
			case <-timer.C:
				continue
			}
		}
		return s.orchestrator().SelectStickyAccount(slot, nil, false)
	}
}

func (s *Server) finishSubagentRecord(
	id, status, backend, model string,
	turns, ops int,
	diffStat, summary string,
	usage *llm.Usage,
	start time.Time,
	errStr string,
) {
	s.subagentMu.Lock()
	var snapshot shellbridge.SubagentRecord
	if entry, ok := s.subagents[id]; ok {
		entry.cancel = nil
		entry.rec.Status = status
		entry.rec.Backend = backend
		entry.rec.Model = model
		entry.rec.Turns = turns
		entry.rec.OpsExecuted = ops
		entry.rec.DiffStat = diffStat
		entry.rec.Summary = truncatePreviewText(summary, 600)
		entry.rec.Usage = usage
		entry.rec.Error = errStr
		entry.rec.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		entry.rec.ElapsedMs = time.Since(start).Milliseconds()
		snapshot = entry.rec
	}
	if len(s.subagents) > maxSubagentHistory {
		type finItem struct {
			id         string
			finishedAt string
		}
		var finished []finItem
		for k, e := range s.subagents {
			if e != nil && e.rec.FinishedAt != "" && k != id {
				finished = append(finished, finItem{id: k, finishedAt: e.rec.FinishedAt})
			}
		}
		sort.Slice(finished, func(i, j int) bool { return finished[i].finishedAt < finished[j].finishedAt })
		excess := len(s.subagents) - maxSubagentHistory
		for i := 0; i < excess && i < len(finished); i++ {
			delete(s.subagents, finished[i].id)
		}
	}
	s.subagentMu.Unlock()
	if s.events != nil && snapshot.ID != "" {
		s.events.Publish("subagent.finished", map[string]any{
			"id":          snapshot.ID,
			"role":        snapshot.Role,
			"status":      snapshot.Status,
			"parentRoom":  snapshot.ParentRoom,
			"parentActor": snapshot.ParentActor,
			"elapsedMs":   snapshot.ElapsedMs,
		})
	}
}

// --- Direct Chat execution via Outbound Native LLM Provider ---

func parseProviderBackend(backend string) (string, bool) {
	b := strings.TrimSpace(backend)
	if strings.HasPrefix(strings.ToLower(b), "provider:") {
		return strings.TrimSpace(b[len("provider:"):]), true
	}
	return "", false
}

func (s *Server) executeDirectProvider(
	ctx context.Context,
	sess protocol.DirectSession,
	turnGen uint64,
	userMsgID, userText string,
	hasRenameNotice bool,
	req protocol.DirectSendRequest,
	start time.Time,
) protocol.DirectMessage {
	room, actor := sess.Room, sess.Actor
	providerID, _ := parseProviderBackend(sess.Backend)
	provider, providerCfg, err := s.llmStore.Resolve(providerID)
	if err != nil {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", sess.Bootstrapped, nil, false, "", false, err)
	}

	wsRoot := resolveValidDir(sess.CWD, s.resolveRoomCWD(room), req.CallerCWD)
	if wsRoot == "" {
		homeDir, _ := os.UserHomeDir()
		workDir, _ := os.Getwd()
		wsRoot = resolveValidDir(homeDir, workDir, os.TempDir())
	}
	ws, wsErr := shellbridge.NewWorkspace(wsRoot)
	if wsErr != nil {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", sess.Bootstrapped, nil, false, "", false, fmt.Errorf("INVALID_CWD: %w", wsErr))
	}
	turnCP := shellbridge.NewTurnCheckpoint(state.DirectKey(room, actor), room, actor, ws.Root, userText)
	ws.Checkpoint = turnCP

	model := nonEmptyStr(req.Model, nonEmptyStr(sess.Model, providerCfg.DefaultModel))
	ctxWindow := provider.ContextWindow(model)
	s.direct.SetContextWindow(room, actor, ctxWindow)

	mode := sess.Mode
	if mode == "" {
		mode = "ssh"
	}
	var shellSess *shellbridge.ShellSession
	if mode == "ssh" {
		if sh, shErr := s.direct.EnsureShell(room, actor, ws.Root); shErr == nil {
			shellSess = sh
		} else {
			mode = "sandbox"
		}
	}

	// Build uncompacted conversation messages from SQLite thread history (seq > CompactedBeforeSeq).
	latestSess, histMsgs := s.direct.History(room, actor)
	llmHistory := make([]llm.Message, 0, len(histMsgs))
	lastHistSeq := latestSess.CompactedBeforeSeq
	for _, m := range histMsgs {
		if m.Retracted || m.ID == userMsgID || m.Seq <= latestSess.CompactedBeforeSeq {
			continue
		}
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Content)
		if txt == "" {
			continue
		}
		llmHistory = append(llmHistory, llm.Message{
			Role:    m.Role,
			Content: txt,
		})
		if m.Seq > lastHistSeq {
			lastHistSeq = m.Seq
		}
	}

	hookRes := state.RunPluginHooks(ctx, s.paths.ConfigDir, ws.Root, "beforeTurn", map[string]any{
		"room":     room,
		"actor":    actor,
		"prompt":   userText,
		"mode":     mode,
		"cwd":      ws.Root,
		"provider": providerCfg.ID,
	})
	if hookRes.Blocked {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", sess.Bootstrapped, nil, false, "", false,
			protocol.NewDomainError("PLUGIN_HOOK_BLOCKED", http.StatusForbidden, false, protocol.AccountActionNone, hookRes.Reason, nil))
	}
	if hookRes.AppendContext != "" {
		userText = userText + "\n\n[Plugin Context]\n" + hookRes.AppendContext
	}

	sysCtx := state.BuildProviderSystemPrompt(state.ContextInjectOptions{
		WithAgents:   req.WithAgents,
		DataDir:      s.paths.ConfigDir,
		WorkspaceDir: ws.Root,
		Room:         room,
		Actor:        actor,
		Title:        sess.Title,
		Backend:      sess.Backend,
		CWD:          ws.Root,
		BridgeMode:   mode,
	}, s.activeMCPServerNames(ws.Root))

	userText, images, err := providerAttachments(ctx, userText, req.Attachments, nil)
	if err != nil {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", sess.Bootstrapped, nil, false, "", false, err)
	}
	extraMCP := s.discoverDynamicMCPTools(ctx, ws.Root)

	var streamMu sync.Mutex
	var streamBuf strings.Builder
	var collectedSteps []protocol.DirectStep
	pr := shellbridge.NewProviderRunner(ws, s.buildWGRunHooks(ws.Root, nil, req.WithAgents))
	res, runErr := pr.Run(ctx, shellbridge.ProviderRunConfig{
		Provider:          provider,
		Model:             model,
		Room:              room,
		Actor:             actor,
		Root:              ws.Root,
		SystemPrompt:      sysCtx.Text,
		CompactionSummary: latestSess.CompactionSummary,
		History:           llmHistory,
		Prompt:            userText,
		Images:            images,
		ExtraMCPTools:     extraMCP,
		Mode:              mode,
		AllowSubagent:     true,
		MaxTurns:          req.MaxTurns,
		Shell:             shellSess,
		OnDelta: func(chunk string) {
			streamMu.Lock()
			streamBuf.WriteString(chunk)
			snapshot := streamBuf.String()
			streamMu.Unlock()
			s.direct.EmitDelta(room, actor, snapshot)
		},
		OnStep: func(st shellbridge.BridgeStepEvent) {
			if st.Kind == "reply" {
				return
			}
			// Reset streamed preview buffer between tool turns so next assistant reply renders cleanly.
			streamMu.Lock()
			streamBuf.Reset()
			streamMu.Unlock()
			ds := protocol.DirectStep{
				Kind:      st.Kind,
				Op:        st.Op,
				Command:   st.Command,
				CWD:       st.CWD,
				ExitCode:  st.ExitCode,
				ElapsedMs: st.ElapsedMs,
				OK:        st.OK,
				Output:    st.Output,
				Error:     st.Error,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			}
			collectedSteps = append(collectedSteps, ds)
			s.direct.EmitStep(room, actor, ds)
		},
	})

	cpID := ""
	if turnCP.HasChanges() && s.checkpoints != nil {
		if s.checkpoints.Save(turnCP) == nil {
			cpID = turnCP.ID
		}
	}

	_ = state.RunPluginHooks(ctx, s.paths.ConfigDir, ws.Root, "afterTurn", map[string]any{
		"room":       room,
		"actor":      actor,
		"cwd":        ws.Root,
		"turns":      res.Turns,
		"ops":        res.OpsExecuted,
		"hasError":   runErr != nil,
		"provider":   providerCfg.ID,
		"checkpoint": cpID,
		"replyTail":  truncatePreviewText(res.LastReply, 400),
	})

	if runErr != nil {
		aborted := ctx.Err() != nil
		partial := res.Summary
		if bridgeErrorCode(runErr) == "PROVIDER_OUTPUT_TRUNCATED" {
			partial = res.LastReply
		}
		outMsg := s.finishDirectWebLLMError(room, actor, turnGen, req, start, partial, collectedSteps, "", true, sysCtx.Sources, hasRenameNotice, res.CWD, aborted, runErr)
		if cpID != "" {
			s.direct.AttachMessageMeta(room, actor, outMsg.ID, cpID, res.Model, 0, 0)
			outMsg.CheckpointID = cpID
		}
		return outMsg
	}
	reply := strings.TrimSpace(res.Summary)
	if reply == "" {
		reply = strings.TrimSpace(res.LastReply)
	}
	_, outMsg := s.direct.FinishTurn(room, actor, turnGen, reply, collectedSteps, "", true, sysCtx.Sources, hasRenameNotice, res.CWD, time.Since(start).Milliseconds(), false, "")
	inTok, outTok := 0, 0
	if res.Usage != nil {
		inTok = res.Usage.InputTokens
		outTok = res.Usage.OutputTokens
		outMsg.InputTokens = inTok
		outMsg.OutputTokens = outTok
	}
	if res.Model != "" {
		outMsg.Model = res.Model
	}
	if cpID != "" {
		outMsg.CheckpointID = cpID
	}
	s.direct.AttachMessageMeta(room, actor, outMsg.ID, cpID, outMsg.Model, inTok, outTok)

	// Persist in-loop compaction summary & advance lossless cursor when compaction occurred during the run.
	if res.Compacted && strings.TrimSpace(res.CompactionSummary) != "" && lastHistSeq > latestSess.CompactedBeforeSeq {
		if _, err := s.direct.ArchiveSnapshot(room, actor, latestSess.RoomTitle, "auto-compact"); err != nil {
			slog.Warn("provider compaction skipped", "err", err)
			return outMsg
		}
		sumPath := saveCompactionSummaryDoc(s.paths.ConfigDir, latestSess, "Auto-compaction within native provider loop", res.CompactionSummary)
		_, _ = s.direct.ApplyStructuredCompaction(room, actor, res.CompactionSummary, lastHistSeq, sumPath, "Auto-compaction triggered by model context window budget")
	}
	return outMsg
}
