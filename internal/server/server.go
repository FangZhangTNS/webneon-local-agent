package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/mcpclient"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/screenshot"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

//go:embed assets
var embeddedAssets embed.FS

type CaptureClip struct {
	X      float64
	Y      float64
	Width  float64
	Height float64
}

type Hooks struct {
	OnSetMode      func(mode protocol.WindowMode, activate bool) error
	OnSetTopmost   func(enabled bool) error
	OnSetTheme     func(theme string)
	OnNotify       func()
	OnCapture      func(clip *CaptureClip, fullPage bool) ([]byte, error)
	OnWindowStatus func() (hwnd uintptr, visible bool, iconic bool, appWindow bool)
	OnQuit         func()
}

type wgCancelEntry struct {
	id     uint64
	cancel context.CancelFunc
}

type Options struct {
	ListenAddr string // e.g. "127.0.0.1:7543" or "127.0.0.1:0" for tests
	DataDir    string // overrides ResolveAppPaths().ConfigDir when non-empty
	ExtPort    int    // overrides DefaultExtPort (17325) when > 0; -1 disables starting extbridge
}

type Server struct {
	token                  string
	hooks                  Hooks
	paths                  state.AppPaths
	prefs                  *state.Prefs
	extBridge              *extbridge.Bridge
	direct                 *state.DirectChatManager
	projects               *state.ProjectManager
	shots                  *screenshot.Engine
	llmStore               *llm.Store
	approvals              *approval.Broker
	mcpMgr                 *mcpclient.Manager
	checkpoints            *shellbridge.CheckpointStore
	subagentMu             sync.Mutex
	subagentSem            chan struct{}
	subagents              map[string]*subagentEntry
	accountMu              sync.RWMutex
	accountPool            *state.AccountPool
	accountExtOverride     accountExtBridge
	buildVersion           string
	buildCommit            string
	stageLogPath           string
	listener               net.Listener
	httpSrv                *http.Server
	httpCtx                context.Context
	cancelHTTP             context.CancelFunc
	turnWG                 sync.WaitGroup
	reaperWG               sync.WaitGroup
	shutdownOnce           sync.Once
	windowMu               sync.RWMutex
	windowMode             protocol.WindowMode
	alwaysOnTop            bool
	wgCancelMu             sync.Mutex
	wgCancelSeq            uint64
	wgCancels              map[string]wgCancelEntry
	domContractsMu         sync.RWMutex
	domContractAlerts      map[string]*DOMContractAlert
	domContractLastAlertAt string
	workers                *activeWorkerTracker
	jobs                   *bridgeJobManager
	jobLock                *os.File
	events                 *eventBroker
}

// New creates a WebNeon HTTP + WebSocket server bound to an
// explicit loopback address (defaulting to 127.0.0.1:7543 or WLA_PORT).
func New(prefs *state.Prefs, token string, hooks Hooks, opts ...Options) (*Server, error) {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	paths := state.ResolveAppPaths()
	if strings.TrimSpace(opt.DataDir) != "" {
		dir := filepath.Clean(opt.DataDir)
		paths.ConfigDir = dir
		paths.StateDir = dir
		paths.WebLLMHomeDir = state.ResolveWebLLMHome(dir)
		paths.WebLLMAgentsPath = filepath.Join(paths.WebLLMHomeDir, state.WebLLMHomeAgentsFilename)
		paths.SQLiteDBFile = filepath.Join(dir, "wla.db")
		paths.DirectDir = filepath.Join(dir, "direct")
		paths.DirectArchivesDir = filepath.Join(dir, "direct-archives")
		paths.WebLLMDBDir = filepath.Join(dir, "webllm-db")
		paths.CompactionsDir = filepath.Join(dir, "compactions")
		paths.AgentsDir = filepath.Join(dir, "agents")
		paths.AccountsFile = filepath.Join(dir, "webllm-accounts.json")
		paths.UIPrefsPath = filepath.Join(dir, "ui-prefs.json")
		paths.ScreenshotsDir = filepath.Join(dir, "screenshots")
		paths.StageLogFile = filepath.Join(dir, "stage.log")
	}

	if prefs == nil {
		var err error
		prefs, err = state.OpenPrefs(paths.UIPrefsPath)
		if err != nil {
			return nil, fmt.Errorf("open prefs: %w", err)
		}
	}

	listenAddr := strings.TrimSpace(opt.ListenAddr)
	if listenAddr == "" {
		port := protocol.DefaultHTTPPort
		if raw := strings.TrimSpace(os.Getenv("WLA_PORT")); raw != "" {
			if p, err := strconv.Atoi(raw); err == nil && p >= 0 && p <= 65535 {
				port = p
			}
		}
		listenAddr = fmt.Sprintf("127.0.0.1:%d", port)
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil && listenAddr != "127.0.0.1:0" {
		// Fall back to an ephemeral loopback port if default port is occupied.
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, fmt.Errorf("listen loopback: %w", err)
	}

	directMgr := state.NewDirectChatManager(paths.ConfigDir)
	jobs := newBridgeJobManager()
	jobLock, err := jobs.open(directMgr.SQLite())
	if err != nil {
		_ = directMgr.Close()
		_ = ln.Close()
		return nil, fmt.Errorf("open bridge jobs: %w", err)
	}
	var extBridge *extbridge.Bridge
	if opt.ExtPort >= 0 {
		if opt.ExtPort > 0 {
			if b, err := extbridge.Listen(fmt.Sprintf("127.0.0.1:%d", opt.ExtPort)); err == nil {
				extBridge = b
			}
		}
		if extBridge == nil {
			extBridge = startExtBridge()
		}
		applyStartupExtToken(extBridge)
	}

	events := newEventBroker()
	approvalBroker := approval.NewBroker(approval.OpenPolicyStore(paths.ConfigDir), func(evType string, payload any) {
		switch p := payload.(type) {
		case approval.Request:
			events.Publish(evType, map[string]any{
				"id":         p.ID,
				"sessionKey": p.SessionKey,
				"room":       p.Room,
				"actor":      p.Actor,
				"op":         p.Op,
				"risk":       p.Risk,
				"summary":    p.Summary,
			})
			directMgr.EmitApproval(p.Room, p.Actor, "approval_requested", p)
		case map[string]any:
			events.Publish(evType, p)
			room, _ := p["room"].(string)
			actor, _ := p["actor"].(string)
			directMgr.EmitApproval(room, actor, "approval_resolved", p)
		}
	})
	s := &Server{
		token:             token,
		hooks:             hooks,
		paths:             paths,
		prefs:             prefs,
		extBridge:         extBridge,
		direct:            directMgr,
		projects:          state.NewProjectManager(paths.ConfigDir, directMgr.SQLite()),
		shots:             screenshot.NewEngine(paths.ConfigDir),
		llmStore:          llm.OpenStore(paths.ConfigDir),
		approvals:         approvalBroker,
		mcpMgr:            mcpclient.NewManager(paths.ConfigDir),
		checkpoints:       shellbridge.NewCheckpointStore(paths.ConfigDir),
		subagentSem:       make(chan struct{}, shellbridge.MaxConcurrentSubagents),
		subagents:         make(map[string]*subagentEntry),
		accountPool:       state.NewAccountPool(paths.ConfigDir),
		buildVersion:      version.NormalizedVersion(),
		buildCommit:       version.NormalizedCommit(),
		stageLogPath:      paths.StageLogFile,
		windowMode:        protocol.ModeWindowed,
		alwaysOnTop:       prefs.Get().AlwaysOnTop,
		wgCancels:         make(map[string]wgCancelEntry),
		domContractAlerts: make(map[string]*DOMContractAlert),
		workers:           newActiveWorkerTracker(),
		jobs:              jobs,
		jobLock:           jobLock,
		events:            events,
		listener:          ln,
	}

	if s.extBridge != nil {
		s.extBridge.OnEvent(s.handleExtBridgeEvent)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/assets/", s.handleAssets)
	mux.HandleFunc("/avatars/", s.handleAvatars)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/events", s.withAuth(s.handleEventsStream))
	mux.HandleFunc("/api/events/stream", s.withAuth(s.handleEventsStream))
	mux.HandleFunc("/api/window/mode", s.withAuth(s.handleMode))
	mux.HandleFunc("/api/window/topmost", s.withAuth(s.handleTopmost))
	mux.HandleFunc("/api/quit", s.withAuth(s.handleQuit))
	mux.HandleFunc("/api/prefs", s.withAuth(s.handlePrefs))
	mux.HandleFunc("/api/dialog/pick", s.withAuth(s.handleDialogPick))
	mux.HandleFunc("/api/system/open-extension-dir", s.withAuth(s.handleOpenExtensionDir))
	mux.HandleFunc("/api/system/open-dir", s.withAuth(s.handleOpenManagedDir))
	mux.HandleFunc("/api/diag/bundle", s.withAuth(s.handleDiagBundle))
	mux.HandleFunc("/api/update/check", s.withAuth(s.handleUpdateCheck))

	// Extension bridge & account pool
	mux.HandleFunc("/api/ext/status", s.withAuth(s.handleExtStatus))
	mux.HandleFunc("/api/ext/auth", s.withAuth(s.handleExtAuth))
	mux.HandleFunc("/api/ext/contracts/clear", s.withAuth(s.handleExtContractsClear))
	mux.HandleFunc("/api/ext/reset-origin", s.withAuth(s.handleExtResetOrigin))
	mux.HandleFunc("/api/ext/rpc", s.withAuth(s.handleExtRPC))
	mux.HandleFunc("/api/ext/close", s.withAuth(s.handleExtClose))
	mux.HandleFunc("/api/ext/upload", s.withAuth(s.handleExtUpload))
	mux.HandleFunc("/api/ext/download", s.withAuth(s.handleExtDownload))
	mux.HandleFunc("/api/bridge/run", s.withAuth(s.handleWGRun))
	mux.HandleFunc("/api/bridge/ready", s.withAuth(s.handleBridgeReady))
	mux.HandleFunc("/api/bridge/jobs", s.withAuth(s.handleBridgeJobsList))
	mux.HandleFunc("/api/bridge/jobs/status", s.withAuth(s.handleBridgeJobStatus))
	mux.HandleFunc("/api/bridge/jobs/step", s.withAuth(s.handleBridgeJobStep))
	mux.HandleFunc("/api/bridge/jobs/logs", s.withAuth(s.handleBridgeJobLogs))
	mux.HandleFunc("/api/bridge/jobs/events", s.withAuth(s.handleBridgeJobEvents))
	mux.HandleFunc("/api/bridge/jobs/cancel", s.withAuth(s.handleBridgeJobCancel))
	mux.HandleFunc("/api/bridge/jobs/resume", s.withAuth(s.handleBridgeJobResume))
	mux.HandleFunc("/api/workers", s.withAuth(s.handleWorkersList))

	mux.HandleFunc("/api/accounts/webllm", s.withAuth(s.handleAccountPoolRoot))
	mux.HandleFunc("/api/accounts/webllm/delete", s.withAuth(s.handleAccountPoolDelete))
	mux.HandleFunc("/api/accounts/webllm/switch", s.withAuth(s.handleAccountPoolSwitch))
	mux.HandleFunc("/api/accounts/webllm/policy", s.withAuth(s.handleAccountPoolPolicy))
	mux.HandleFunc("/api/accounts/webllm/probe", s.withAuth(s.handleAccountPoolProbe))
	mux.HandleFunc("/api/accounts/webllm/scan", s.withAuth(s.handleAccountPoolScan))
	mux.HandleFunc("/api/accounts/webllm/open", s.withAuth(s.handleAccountPoolOpen))
	mux.HandleFunc("/api/accounts/webllm/batch", s.withAuth(s.handleAccountPoolBatch))
	mux.HandleFunc("/api/accounts/webllm/export", s.withAuth(s.handleAccountPoolExport))
	mux.HandleFunc("/api/accounts/webllm/import", s.withAuth(s.handleAccountPoolImport))
	mux.HandleFunc("/api/accounts/webllm/profiles", s.withAuth(s.handleAccountPoolProfiles))
	mux.HandleFunc("/api/accounts/webllm/profiles/launch", s.withAuth(s.handleAccountPoolLaunchProfile))
	mux.HandleFunc("/api/accounts/webllm/wake", s.withAuth(s.handleAccountPoolWake))
	mux.HandleFunc("/api/accounts/webllm/bind", s.withAuth(s.handleAccountPoolBind))
	mux.HandleFunc("/api/accounts/webllm/release", s.withAuth(s.handleAccountPoolRelease))
	mux.HandleFunc("/api/accounts/webllm/clear-cooldown", s.withAuth(s.handleAccountPoolClearCooldown))
	mux.HandleFunc("/api/accounts/webllm/clear-draft", s.withAuth(s.handleAccountPoolClearDraft))
	mux.HandleFunc("/api/accounts/webllm/", s.withAuth(s.handleAccountPoolItem))

	// Direct 1v1 WebLLM sessions
	mux.HandleFunc("/api/direct/sessions", s.withAuth(s.handleDirectSessions))
	mux.HandleFunc("/api/direct/history", s.withAuth(s.handleDirectHistory))
	mux.HandleFunc("/api/direct/send", s.withAuth(s.handleDirectSend))
	mux.HandleFunc("/api/direct/abort", s.withAuth(s.handleDirectAbort))
	mux.HandleFunc("/api/direct/command", s.withAuth(s.handleDirectCommand))
	mux.HandleFunc("/api/direct/stream", s.withAuth(s.handleDirectStream))
	mux.HandleFunc("/api/direct/archives", s.withAuth(s.handleDirectArchives))
	mux.HandleFunc("/api/direct/archive", s.withAuth(s.handleDirectArchiveCreate))
	mux.HandleFunc("/api/direct/archive/messages", s.withAuth(s.handleDirectArchiveMessages))
	mux.HandleFunc("/api/direct/archives/restore", s.withAuth(s.handleDirectArchiveRestore))
	mux.HandleFunc("/api/direct/rename", s.withAuth(s.handleDirectRename))
	mux.HandleFunc("/api/direct/retract", s.withAuth(s.handleDirectRetract))
	mux.HandleFunc("/api/direct/pin", s.withAuth(s.handleDirectPin))
	mux.HandleFunc("/api/direct/read", s.withAuth(s.handleDirectRead))
	mux.HandleFunc("/api/direct/avatar", s.withAuth(s.handleDirectAvatar))
	mux.HandleFunc("/api/direct/agent-rule", s.withAuth(s.handleDirectAgentRule))
	mux.HandleFunc("/api/direct/fork", s.withAuth(s.handleDirectFork))
	mux.HandleFunc("/api/direct/close", s.withAuth(s.handleDirectClose))
	mux.HandleFunc("/api/direct/prune", s.withAuth(s.handleDirectPrune))
	mux.HandleFunc("/api/direct/delete", s.withAuth(s.handleDirectDelete))
	mux.HandleFunc("/api/chat/search", s.withAuth(s.handleChatSearch))

	// Projects, plugins & prompt templates (pi-style framework)
	mux.HandleFunc("/api/projects", s.withAuth(s.handleProjects))
	mux.HandleFunc("/api/projects/use", s.withAuth(s.handleProjectsUse))
	mux.HandleFunc("/api/projects/delete", s.withAuth(s.handleProjectsDelete))
	mux.HandleFunc("/api/projects/active", s.withAuth(s.handleProjectsActive))
	mux.HandleFunc("/api/plugins", s.withAuth(s.handlePluginsList))
	mux.HandleFunc("/api/plugins/toggle", s.withAuth(s.handlePluginsToggle))
	mux.HandleFunc("/api/plugins/create", s.withAuth(s.handlePluginsCreate))
	mux.HandleFunc("/api/plugins/run-tool", s.withAuth(s.handlePluginsRunTool))
	mux.HandleFunc("/api/prompts", s.withAuth(s.handlePromptsList))
	mux.HandleFunc("/api/themes", s.withAuth(s.handleThemesList))

	// Agent Framework Core: Outbound LLM Providers, Security Approvals, Native MCP, Subagents
	mux.HandleFunc("/api/providers", s.withAuth(s.handleProviders))
	mux.HandleFunc("/api/providers/delete", s.withAuth(s.handleProvidersDelete))
	mux.HandleFunc("/api/providers/default", s.withAuth(s.handleProvidersDefault))
	mux.HandleFunc("/api/security/policy", s.withAuth(s.handleSecurityPolicy))
	mux.HandleFunc("/api/approvals", s.withAuth(s.handleApprovalsList))
	mux.HandleFunc("/api/approvals/decide", s.withAuth(s.handleApprovalsDecide))
	mux.HandleFunc("/api/mcp/servers", s.withAuth(s.handleMCPServers))
	mux.HandleFunc("/api/mcp/servers/delete", s.withAuth(s.handleMCPServersDelete))
	mux.HandleFunc("/api/mcp/tools", s.withAuth(s.handleMCPTools))
	mux.HandleFunc("/api/mcp/call", s.withAuth(s.handleMCPCall))
	mux.HandleFunc("/api/subagents", s.withAuth(s.handleSubagentsList))
	mux.HandleFunc("/api/subagents/spawn", s.withAuth(s.handleSubagentsSpawn))
	mux.HandleFunc("/api/subagents/cancel", s.withAuth(s.handleSubagentsCancel))
	mux.HandleFunc("/api/checkpoints", s.withAuth(s.handleCheckpointsList))
	mux.HandleFunc("/api/checkpoints/rollback", s.withAuth(s.handleCheckpointsRollback))

	// Rules, skills, screenshots
	mux.HandleFunc("/api/rules/global", s.withAuth(s.handleGlobalRule))
	mux.HandleFunc("/api/skills", s.withAuth(s.handleSkillsList))
	mux.HandleFunc("/api/skills/read", s.withAuth(s.handleSkillsRead))
	mux.HandleFunc("/api/skills/roots", s.withAuth(s.handleSkillsRoots))
	mux.HandleFunc("/api/skills/save", s.withAuth(s.handleSkillsSave))
	mux.HandleFunc("/api/skills/delete", s.withAuth(s.handleSkillsDelete))
	mux.HandleFunc("/api/screenshot/capture", s.withAuth(s.handleScreenshotCapture))
	mux.HandleFunc("/api/screenshot/upload", s.withAuth(s.handleScreenshotUpload))
	mux.HandleFunc("/api/screenshot/file/", s.withAuth(s.handleScreenshotFile))

	httpCtx, cancelHTTP := context.WithCancel(context.Background())
	s.httpCtx = httpCtx
	s.cancelHTTP = cancelHTTP
	s.httpSrv = &http.Server{
		Handler:           s.recoverMiddleware(s.guardHost(mux)),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
		BaseContext: func(net.Listener) context.Context {
			return httpCtx
		},
	}
	return s, nil
}

func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

func (s *Server) ExtPort() int {
	if s.extBridge == nil {
		return 0
	}
	_, portStr, err := net.SplitHostPort(s.extBridge.Status().Addr)
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(portStr)
	return p
}

func (s *Server) StageURL() string {
	if s.token == "" {
		return fmt.Sprintf("http://%s/", s.Addr())
	}
	return fmt.Sprintf("http://%s/?token=%s", s.Addr(), s.token)
}

func (s *Server) Start() {
	if s.httpCtx != nil {
		s.startIdleTabReaper(s.httpCtx)
		s.startJobExpiry(s.httpCtx)
	}
	go func() {
		_ = s.httpSrv.Serve(s.listener)
	}()
}

func (s *Server) Shutdown(ctx context.Context) error {
	var shutdownErr error
	s.shutdownOnce.Do(func() {
		if s.cancelHTTP != nil {
			s.cancelHTTP()
		}
		// Cancel all active turn/compaction runs and subagents first so blocked goroutines unblock promptly.
		s.wgCancelMu.Lock()
		cancels := make([]context.CancelFunc, 0, len(s.wgCancels))
		for k, entry := range s.wgCancels {
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
			}
			delete(s.wgCancels, k)
		}
		s.wgCancelMu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		if s.jobs != nil {
			s.jobs.CancelAll()
		}
		s.subagentMu.Lock()
		for _, entry := range s.subagents {
			if entry != nil && entry.cancel != nil {
				entry.cancel()
			}
		}
		s.subagentMu.Unlock()

		// Stop accepting new HTTP requests and drain active HTTP handlers.
		if s.httpSrv != nil {
			shutdownErr = s.httpSrv.Shutdown(ctx)
		}

		// Wait (bounded by ctx) for background turn goroutines to finish final SQLite writes before closing DB.
		done := make(chan struct{})
		go func() {
			s.turnWG.Wait()
			s.reaperWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}

		if s.mcpMgr != nil {
			s.mcpMgr.Close()
		}
		if s.extBridge != nil {
			_ = s.extBridge.Close(ctx)
		}
		if s.direct != nil {
			s.direct.Close()
		}
		if s.jobLock != nil {
			_ = s.jobLock.Close()
		}
	})
	return shutdownErr
}

type statusTrackingWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *statusTrackingWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusTrackingWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

func (w *statusTrackingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusTrackingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &statusTrackingWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("http handler panic recovered",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", fmt.Sprint(rec),
					"stack", string(debug.Stack()),
				)
				if !tw.wroteHeader {
					writeErr(tw, http.StatusInternalServerError, "INTERNAL_PANIC", "internal server error")
				}
			}
		}()
		next.ServeHTTP(tw, r)
	})
}

func (s *Server) guardHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.TrimSpace(r.Host)
		if host != "" && host != s.Addr() {
			if h, _, err := net.SplitHostPort(host); err != nil || (h != "127.0.0.1" && !strings.EqualFold(h, "localhost")) {
				writeErr(w, http.StatusForbidden, "FORBIDDEN_HOST", "host header must be loopback")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

const (
	authCookieName         = "wga_session"
	maxControlRequestBytes = 1 << 20 // 1 MiB
)

func tokenEqual(got, want string) bool {
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *Server) authorized(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.Addr() {
		return false
	}
	if s.token == "" {
		return true
	}
	if tokenEqual(r.Header.Get("X-WLA-Token"), s.token) {
		return true
	}
	if tokenEqual(r.Header.Get("X-webLLM-local-agent-Token"), s.token) {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		if tokenEqual(strings.TrimPrefix(auth, "Bearer "), s.token) {
			return true
		}
	}
	if tokenEqual(r.URL.Query().Get("token"), s.token) {
		return true
	}
	if c, err := r.Cookie(authCookieName); err == nil && tokenEqual(c.Value, s.token) {
		return true
	}
	return false
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid token")
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, env protocol.APIEnvelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(env)
}

func writeOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, protocol.APIEnvelope{OK: true, Data: data})
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, protocol.APIEnvelope{
		OK:    false,
		Error: &protocol.APIError{Code: code, Message: msg},
	})
}

func classifyErr(err error) (int, string) {
	if de, ok := protocol.AsDomainError(err); ok {
		status := de.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		code := strings.TrimSpace(de.Code)
		if code == "" {
			code = "BAD_REQUEST"
		}
		return status, code
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "ACCOUNT_NOT_FOUND"):
		return http.StatusNotFound, "ACCOUNT_NOT_FOUND"
	case strings.HasPrefix(msg, "ARCHIVE_NOT_FOUND"):
		return http.StatusNotFound, "ARCHIVE_NOT_FOUND"
	case strings.HasPrefix(msg, "ACTOR_ALREADY_RUNNING"):
		return http.StatusConflict, "ACTOR_ALREADY_RUNNING"
	case strings.HasPrefix(msg, "INVALID_ACTOR"):
		return http.StatusBadRequest, "INVALID_ACTOR"
	case strings.HasPrefix(msg, "INVALID_UPDATE_MANIFEST_URL"):
		return http.StatusBadRequest, "INVALID_UPDATE_MANIFEST_URL"
	case strings.HasPrefix(msg, "INVALID_THEME"), strings.HasPrefix(msg, "INVALID_LANGUAGE"):
		return http.StatusBadRequest, "INVALID_PREFS"
	case strings.HasPrefix(msg, "SENSITIVE_FILE_REJECTED"):
		return http.StatusForbidden, "SENSITIVE_FILE_REJECTED"
	case strings.HasPrefix(msg, "EMPTY_REPLY"):
		return http.StatusBadGateway, "EMPTY_REPLY"
	case strings.HasPrefix(msg, "PATH_ESCAPES"):
		return http.StatusForbidden, "PATH_ESCAPES"
	default:
		return http.StatusBadRequest, "BAD_REQUEST"
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", fmt.Sprintf("request body exceeds %d byte limit", limit))
			return false
		}
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return false
	}
	return true
}

func (s *Server) registerWGCancel(key string, cancel context.CancelFunc) uint64 {
	s.wgCancelMu.Lock()
	defer s.wgCancelMu.Unlock()
	s.wgCancelSeq++
	id := s.wgCancelSeq
	s.wgCancels[key] = wgCancelEntry{id: id, cancel: cancel}
	return id
}

func (s *Server) unregisterWGCancel(key string, id uint64) {
	s.wgCancelMu.Lock()
	defer s.wgCancelMu.Unlock()
	if cur, ok := s.wgCancels[key]; ok && cur.id == id {
		delete(s.wgCancels, key)
	}
}

func (s *Server) cancelWGRun(key string) bool {
	s.wgCancelMu.Lock()
	entry, ok := s.wgCancels[key]
	if ok {
		delete(s.wgCancels, key)
	}
	s.wgCancelMu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel()
		return true
	}
	return false
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.token != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     authCookieName,
			Value:    s.token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	}
	data, err := embeddedAssets.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, "desktop UI not built", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleAssets(w http.ResponseWriter, r *http.Request) {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/assets/")
	data, err := fs.ReadFile(sub, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(filepath.Ext(rel))
	if ct := mime.TypeByExtension(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleAvatars(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/avatars/")
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) ||
		strings.Contains(name, "..") || !strings.HasSuffix(strings.ToLower(name), ".webp") {
		http.NotFound(w, r)
		return
	}
	data, err := embeddedAssets.ReadFile("assets/avatars/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	extConnected := false
	extPort := 0
	extVer := ""
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		extConnected = st.Connected
		if _, pStr, err := net.SplitHostPort(st.Addr); err == nil {
			extPort, _ = strconv.Atoi(pStr)
		}
		extVer = st.Version
	}
	writeOK(w, map[string]any{
		"status":           "ok",
		"product":          "webllm-local-agent",
		"displayName":      version.Name,
		"release":          version.Release(),
		"version":          s.buildVersion,
		"cliContract":      "v1",
		"agentRulesOption": true,
		"commit":           s.buildCommit,
		"pid":              os.Getpid(),
		"addr":             s.Addr(),
		"extConnected":     extConnected,
		"extPort":          extPort,
		"extVersion":       extVer,
	})
}

func (s *Server) handleMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	var req protocol.ModeRequest
	if !decodeJSONBody(w, r, &req, maxControlRequestBytes) {
		return
	}
	mode, err := protocol.ParseWindowMode(string(req.Mode))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_MODE", err.Error())
		return
	}
	applied := false
	reason := ""
	if s.hooks.OnSetMode != nil {
		if err := s.hooks.OnSetMode(mode, req.Activate); err != nil {
			writeErr(w, http.StatusInternalServerError, "MODE_SWITCH_FAILED", err.Error())
			return
		}
		applied = true
	} else {
		reason = "desktop_window_unavailable"
	}
	s.windowMu.Lock()
	s.windowMode = mode
	s.windowMu.Unlock()
	writeOK(w, map[string]any{
		"windowMode": mode,
		"applied":    applied,
		"reason":     reason,
	})
}

func (s *Server) handleTopmost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	var req protocol.WindowTopmostRequest
	if !decodeJSONBody(w, r, &req, maxControlRequestBytes) {
		return
	}
	if s.hooks.OnSetTopmost != nil {
		if err := s.hooks.OnSetTopmost(req.Enabled); err != nil {
			writeErr(w, http.StatusInternalServerError, "TOPMOST_FAILED", err.Error())
			return
		}
	}
	s.windowMu.Lock()
	s.alwaysOnTop = req.Enabled
	s.windowMu.Unlock()
	writeOK(w, map[string]any{"alwaysOnTop": req.Enabled})
}

func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	writeOK(w, map[string]any{"quitting": true})
	if s.hooks.OnQuit != nil {
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("panic in OnQuit hook", "panic", fmt.Sprint(rec))
				}
			}()
			time.Sleep(60 * time.Millisecond)
			s.hooks.OnQuit()
		}()
	}
}
