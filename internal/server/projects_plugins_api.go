package server

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

func (s *Server) buildWGRunHooks(wsRoot string, logFn func(stream, line string), withAgents *bool) shellbridge.RoomHooks {
	dataDir := s.paths.ConfigDir
	return shellbridge.RoomHooks{
		Log: logFn,
		ReadSkill: func(name string) (string, string, error) {
			return state.ReadRegisteredSkill(name, dataDir, wsRoot)
		},
		RunTool: func(ctx context.Context, name, argsJSON string) (string, error) {
			return state.RunPluginTool(ctx, dataDir, wsRoot, name, argsJSON)
		},
		CallMCP: func(ctx context.Context, serverName, toolName, argsJSON string) (string, error) {
			res, err := s.mcpMgr.CallTool(ctx, wsRoot, serverName, toolName, argsJSON)
			if err != nil {
				return "", err
			}
			if res.IsError {
				return res.Text, protocol.NewDomainError("MCP_TOOL_ERROR", http.StatusBadRequest, false, protocol.AccountActionNone, res.Text, nil)
			}
			return res.Text, nil
		},
		SpawnSubagent: func(ctx context.Context, req shellbridge.SubagentRequest) (shellbridge.SubagentResult, error) {
			req.WithAgents = withAgents
			return s.spawnSubagent(ctx, req)
		},
		Authorize: func(ctx context.Context, req shellbridge.AuthRequest) (bool, string) {
			if s.approvals == nil {
				if req.ForceReadOnly && !req.ReadOnlyHint {
					return false, "blocked in read-only mode"
				}
				return true, ""
			}
			return s.approvals.Evaluate(ctx, approval.EvalInput{
				SessionKey:    req.SessionKey,
				Room:          req.Room,
				Actor:         req.Actor,
				Op:            req.Op,
				Summary:       req.Summary,
				Detail:        req.Detail,
				CWD:           req.CWD,
				ReadOnlyHint:  req.ReadOnlyHint,
				ForceReadOnly: req.ForceReadOnly,
			})
		},
		BeforeShell: func(ctx context.Context, script, cwd string) (bool, string) {
			hr := state.RunPluginHooks(ctx, dataDir, wsRoot, "beforeShell", map[string]any{
				"script": script,
				"cwd":    cwd,
			})
			return hr.Blocked, hr.Reason
		},
		AfterShell: func(ctx context.Context, script, cwd string, exitCode int, stdout string) {
			_ = state.RunPluginHooks(ctx, dataDir, wsRoot, "afterShell", map[string]any{
				"script":   script,
				"cwd":      cwd,
				"exitCode": exitCode,
				"stdout":   truncatePreviewText(stdout, 1000),
			})
		},
	}
}

// --- Projects HTTP API ---

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		counts := map[string]int{}
		if s.direct != nil {
			for _, sess := range s.direct.List() {
				counts[sess.Room]++
			}
		}
		writeOK(w, s.projects.List(counts))
	case http.MethodPost:
		var req protocol.ProjectUpsertRequest
		if !decodeJSONBody(w, r, &req, maxControlRequestBytes) {
			return
		}
		proj, err := s.projects.Upsert(req)
		if err != nil {
			writeStateError(w, err)
			return
		}
		if s.events != nil {
			s.events.Publish("projects.changed", map[string]any{"projectId": proj.ID})
		}
		writeOK(w, proj)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or POST required")
	}
}

func (s *Server) handleProjectsUse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	proj, err := s.projects.SetActive(req.ID)
	if err != nil {
		writeStateError(w, err)
		return
	}
	if s.events != nil {
		s.events.Publish("projects.changed", map[string]any{"activeProjectId": proj.ID})
	}
	writeOK(w, proj)
}

func (s *Server) handleProjectsDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	deletedID, err := s.projects.Delete(req.ID)
	if err != nil {
		writeStateError(w, err)
		return
	}
	if s.events != nil {
		s.events.Publish("projects.changed", map[string]any{"deletedId": deletedID})
	}
	writeOK(w, map[string]any{"deletedId": deletedID})
}

func (s *Server) handleProjectsActive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	activeID := s.projects.ActiveProjectID()
	if activeID != "" {
		if p, ok := s.projects.Find(activeID); ok {
			writeOK(w, p)
			return
		}
	}
	writeOK(w, protocol.Project{ID: protocol.DefaultTaskID, Name: "Default", DefaultMode: "ssh", Active: true})
}

// --- Direct Session Fork & Safe Delete ---

func (s *Server) handleDirectFork(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectForkRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	sess, err := s.direct.Fork(room, req.FromActor, req.TargetRoom, req.NewActor, req.UpToSeq)
	if err != nil {
		writeStateError(w, err)
		return
	}
	s.enrichDirectSessionFromSeat(&sess)
	writeOK(w, map[string]any{"session": sess})
}

func (s *Server) handleDirectDelete(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectDeleteRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	entry, err := s.archiveDirectSession(room, strings.TrimSpace(req.Actor), "safe-delete backup")
	if err != nil {
		writeStateError(w, err)
		return
	}
	writeOK(w, map[string]any{"deleted": true, "backupArchive": entry})
}

// --- Plugins & Prompt Templates HTTP API ---

func (s *Server) resolveQueryWorkspace(r *http.Request) string {
	if r != nil {
		if cwd := strings.TrimSpace(r.URL.Query().Get("cwd")); cwd != "" {
			return cwd
		}
		if projID := strings.TrimSpace(r.URL.Query().Get("project")); projID != "" && s.projects != nil {
			if p, ok := s.projects.Find(projID); ok {
				return p.Path
			}
		}
	}
	if s.projects != nil {
		if activeID := s.projects.ActiveProjectID(); activeID != "" {
			if p, ok := s.projects.Find(activeID); ok {
				return p.Path
			}
		}
	}
	return ""
}

func (s *Server) handlePluginsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	ws := s.resolveQueryWorkspace(r)
	plugins := state.DiscoverPluginsDetailed(s.paths.ConfigDir, ws)
	prompts := state.DiscoverPrompts(s.paths.ConfigDir, ws)
	writeOK(w, map[string]any{
		"pluginsDir":  state.WebLLMPluginsDir(s.paths.ConfigDir),
		"promptsDir":  state.WebLLMPromptsDir(s.paths.ConfigDir),
		"themesDir":   state.WebLLMThemesDir(s.paths.ConfigDir),
		"piHome":      state.PiAgentHomeDir(),
		"nodeRuntime": state.DetectNodeRuntime(),
		"workspace":   ws,
		"plugins":     plugins,
		"prompts":     prompts,
	})
}

func (s *Server) handlePluginsToggle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if err := state.SetPluginEnabled(s.paths.ConfigDir, req.Name, req.Enabled); err != nil {
		writeStateError(w, err)
		return
	}
	writeOK(w, map[string]any{"name": req.Name, "enabled": req.Enabled})
}

func (s *Server) handlePluginsCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Scope   string `json:"scope,omitempty"` // "global" | "project"
		Project string `json:"project,omitempty"`
		CWD     string `json:"cwd,omitempty"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	baseDir := state.WebLLMPluginsDir(s.paths.ConfigDir)
	if strings.EqualFold(strings.TrimSpace(req.Scope), "project") {
		ws := strings.TrimSpace(req.CWD)
		if ws == "" && req.Project != "" && s.projects != nil {
			if p, ok := s.projects.Find(req.Project); ok {
				ws = p.Path
			}
		}
		if ws == "" && s.projects != nil {
			if activeID := s.projects.ActiveProjectID(); activeID != "" {
				if p, ok := s.projects.Find(activeID); ok {
					ws = p.Path
				}
			}
		}
		if ws == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_PROJECT", "project workspace directory is required for project-scoped plugin")
			return
		}
		baseDir = filepath.Join(ws, ".webllm", "plugins")
	}
	manifestPath, err := state.CreatePluginScaffold(baseDir, req.Name)
	if err != nil {
		writeStateError(w, err)
		return
	}
	writeOK(w, map[string]any{"name": req.Name, "path": manifestPath})
}

func (s *Server) handlePluginsRunTool(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tool string `json:"tool"`
		Args string `json:"args,omitempty"`
		CWD  string `json:"cwd,omitempty"`
	}
	if !readPost(w, r, &req, 1<<20) {
		return
	}
	ws := strings.TrimSpace(req.CWD)
	if ws == "" {
		ws = s.resolveQueryWorkspace(r)
	}
	out, err := state.RunPluginTool(r.Context(), s.paths.ConfigDir, ws, req.Tool, req.Args)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "TOOL_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{"tool": req.Tool, "output": out})
}

func (s *Server) handlePromptsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	ws := s.resolveQueryWorkspace(r)
	prompts := state.DiscoverPrompts(s.paths.ConfigDir, ws)
	writeOK(w, map[string]any{
		"promptsDir": state.WebLLMPromptsDir(s.paths.ConfigDir),
		"workspace":  ws,
		"prompts":    prompts,
	})
}

func (s *Server) handleThemesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	ws := s.resolveQueryWorkspace(r)
	themes := state.DiscoverThemes(s.paths.ConfigDir, ws)
	active := "dark"
	if s.prefs != nil {
		active = s.prefs.Get().Theme
	}
	piThemesDir := ""
	if piHome := state.PiAgentHomeDir(); piHome != "" {
		piThemesDir = filepath.Join(piHome, "themes")
	}
	writeOK(w, map[string]any{
		"themesDir":   state.WebLLMThemesDir(s.paths.ConfigDir),
		"piThemesDir": piThemesDir,
		"activeTheme": active,
		"workspace":   ws,
		"themes":      themes,
	})
}
