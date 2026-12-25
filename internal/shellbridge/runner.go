package shellbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/llm"
)

const (
	DefaultGeminiURL         = "https://gemini.google.com/app"
	DefaultMaxTurns          = 15
	HardMaxTurns             = 40
	DefaultTurnTimeout       = 10 * time.Minute
	DefaultOpenRPCTimeout    = 45 * time.Second
	DefaultPrepareRPCTimeout = 90 * time.Second
	DefaultEdgeRPCTimeout    = 15 * time.Second
	DefaultSendRPCTimeout    = 60 * time.Second
	DefaultPollRPCTimeout    = 20 * time.Second
	DefaultNoResponseTimeout = 90 * time.Second
	DefaultSilentStableAfter = 18 * time.Second
	DefaultPollDiagInterval  = 15 * time.Second
	DefaultTurnPacingMin     = 1500 * time.Millisecond
	DefaultTurnPacingMax     = 3500 * time.Millisecond
	DefaultLaunchStagger     = 2000 * time.Millisecond
	MaxSandboxUpload         = 25 << 20
	MaxSandboxDownload       = 50 << 20
)

type launchStaggerGate struct {
	mu       sync.Mutex
	nextSlot map[string]time.Time
}

var globalStaggerGate = &launchStaggerGate{
	nextSlot: make(map[string]time.Time),
}

// reserve waits until the per-account stagger window opens so concurrent workers
// on the same login slot never fire requests in the exact same millisecond.
func (g *launchStaggerGate) reserve(ctx context.Context, key string, spacing time.Duration) error {
	if spacing <= 0 {
		return nil
	}
	if key == "" {
		key = "default"
	}
	g.mu.Lock()
	now := time.Now()
	target := now
	if prev, ok := g.nextSlot[key]; ok && prev.After(now) {
		target = prev
	}
	jitterMax := spacing / 4
	if jitterMax > 500*time.Millisecond {
		jitterMax = 500 * time.Millisecond
	}
	jitter := time.Duration(0)
	if jitterMax > 0 {
		jitter = time.Duration(rand.Int63n(int64(jitterMax) + 1))
	}
	g.nextSlot[key] = target.Add(spacing + jitter)
	g.mu.Unlock()

	wait := time.Until(target)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func envDurationMS(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms < 0 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

func envIntPositive(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func accountStaggerKey(profileID, targetURL string) string {
	prefix := strings.TrimSpace(profileID)
	if prefix == "" {
		prefix = "default"
	}
	prefix += ":u/"
	idx := strings.Index(targetURL, "/u/")
	if idx < 0 {
		return prefix + "0"
	}
	rest := targetURL[idx+3:]
	end := strings.IndexAny(rest, "/?#")
	if end >= 0 {
		rest = rest[:end]
	}
	if rest == "" {
		return prefix + "0"
	}
	return prefix + rest
}

func waitHumanPacing(ctx context.Context, minD, maxD time.Duration) error {
	if minD <= 0 && maxD <= 0 {
		return nil
	}
	if maxD < minD {
		maxD = minD
	}
	delay := minD
	if span := maxD - minD; span > 0 {
		delay += time.Duration(rand.Int63n(int64(span) + 1))
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ExtCaller abstracts *extbridge.Bridge for clean unit testing.
type ExtCaller interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// DispatchRequest is emitted when WebLLM invokes task.dispatch.
type DispatchRequest struct {
	Room    string
	From    string
	Target  string
	Backend string
	Title   string
	Prompt  string
	Wait    bool
}

// DispatchResult is returned back to WebLLM in @@RESULT after task.dispatch.
type DispatchResult struct {
	Mode      string `json:"mode"` // "queued" or "executed"
	Target    string `json:"target"`
	Backend   string `json:"backend,omitempty"`
	ExitCode  int    `json:"exitCode"`
	DiffStat  string `json:"diffStat,omitempty"`
	ReplyTail string `json:"replyTail,omitempty"`
	Note      string `json:"note,omitempty"`
}

// RoomHooks connects bridge collaboration ops to the live WebNeon Store/Server.
type RoomHooks struct {
	Context       func(room, actor string, sinceCursor bool, maxTokens int) (any, error)
	Post          func(room, actor, message string, mentions []string, status string) (any, error)
	Dispatch      func(ctx context.Context, req DispatchRequest) (DispatchResult, error)
	ReadSkill     func(name string) (content string, path string, err error)
	RunTool       func(ctx context.Context, name, argsJSON string) (output string, err error)
	CallMCP       func(ctx context.Context, server, tool, argsJSON string) (output string, err error)
	SpawnSubagent func(ctx context.Context, req SubagentRequest) (SubagentResult, error)
	Authorize     func(ctx context.Context, req AuthRequest) (allowed bool, reason string)
	BeforeShell   func(ctx context.Context, script, cwd string) (blocked bool, reason string)
	AfterShell    func(ctx context.Context, script, cwd string, exitCode int, stdout string)
	Log           func(stream, line string)
}

// RunConfig configures one Bridge session against a WebLLM Neon slot.
type RunConfig struct {
	Preset              string
	NonInteractive      bool
	OnOperation         func(turn, index int, op, digest, status string) error
	Slot                string
	Room                string
	Actor               string
	Root                string
	Prompt              string
	BootstrapPrompt     string   // Optional pre-composed bootstrap context; when set, replaces legacy BuildPrompt
	Attachments         []string // Optional host file paths uploaded after openAndPrepareWorker succeeds
	Bindings            []AttachmentBinding
	GeminiURL           string
	ProfileID           string
	Mode                string // "ssh" (default: host Linux-style shell) | "sandbox" (workspace-only legacy JSON)
	Steer               bool   // If true, continue inside an already-open conversation slot
	Ephemeral           bool   // Ephemeral isolated run (fresh /app tab may clear stale persisted drafts)
	AllowDispatch       bool
	AllowNaturalFinish  bool   // If true, a reply with no @@SH/@@BRIDGE commands finishes the turn naturally
	ReadOnly            bool   // Enforce read-only policy (e.g. for read-only subagents)
	RestrictRoot        bool   // Enforce strict path/CWD/env containment within Root
	TranscodeAudio      string // Optional audio transcode target ("mp3" | "wav" | "none") applied to turn-1 attachments & @@UPLOAD
	SubagentDepth       int
	MaxTurns            int
	TurnTimeout         time.Duration
	PollInterval        time.Duration
	StepTimeout         time.Duration // Optional per-@@SH command timeout (defaults to DefaultShellTimeout = 120s)
	IdleTimeout         time.Duration // Optional silent/no-output watchdog timeout for @@SH commands (0 = disabled)
	TurnPacingMin       time.Duration // Optional minimum inter-turn human pacing delay (default 1.5s)
	TurnPacingMax       time.Duration // Optional maximum inter-turn human pacing delay (default 3.5s)
	LaunchStagger       time.Duration // Optional per-account launch stagger interval (default 2s)
	DisablePacing       bool          // Disable inter-turn pacing and launch stagger (e.g. for unit tests)
	Shell               *ShellSession // Optional persistent host shell reused across direct-chat turns
	ContextBudgetTokens int           // Optional remaining token budget before compaction; dynamically tightens @@RESULT size
	OnStep              func(step BridgeStepEvent)
	OnDelta             func(text string)                           // Optional live streaming preview emitted as WebGemini DOM response grows
	OnPhase             func(turn int, phase string, detail string) // Optional live progress hook for observability (wla ps / jobs)
	OnConvID            func(convID string)                         // Optional callback fired as soon as WebGemini conversation ID is observed
}

// RunResult summarizes a completed Bridge run.
type RunResult struct {
	Report            string            `json:"report,omitempty"`
	ReportError       string            `json:"reportError,omitempty"`
	Slot              string            `json:"slot"`
	ConvID            string            `json:"convId,omitempty"`
	Model             string            `json:"model,omitempty"`
	Turns             int               `json:"turns"`
	OpsExecuted       int               `json:"opsExecuted"`
	PostedToRoom      bool              `json:"postedToRoom,omitempty"`
	CWD               string            `json:"cwd,omitempty"`
	Shell             string            `json:"shell,omitempty"`
	Steps             []BridgeStepEvent `json:"steps,omitempty"`
	Usage             *llm.Usage        `json:"usage,omitempty"`
	Compacted         bool              `json:"compacted,omitempty"`
	CompactionSummary string            `json:"compactionSummary,omitempty"`
	Summary           string            `json:"summary"`
	LastReply         string            `json:"lastReply"`
}

// Runner drives the WebLLM Neon Bridge v2 loop directly in Go via ExtCaller.
type Runner struct {
	ext                ExtCaller
	ws                 *Workspace
	hooks              RoomHooks
	silentStableAfter  time.Duration
	pollDiagInterval   time.Duration
	noResponseTimeout  time.Duration
	openRPCTimeout     time.Duration
	prepareRPCTimeout  time.Duration
	edgeRPCTimeout     time.Duration
	sendRPCTimeout     time.Duration
	pollRPCTimeout     time.Duration
	binding            workerBinding
	quillStart         bool
	clearFreshDraft    bool
	pendingAttachments int
	edgeShow           func(context.Context, string) error
	lastBoundReply     replySample
	phase              func(phase, detail string)
}

func (r *Runner) callWorkerWithTimeout(ctx context.Context, timeout time.Duration, method string, params map[string]any) (json.RawMessage, error) {
	if timeout <= 0 {
		return r.callWorker(ctx, method, params)
	}
	rpcCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.callWorker(rpcCtx, method, params)
}

func rpcTimeoutOrDefault(override, fallback time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	return fallback
}

// NewRunner creates a Bridge v2 runner rooted at ws.
func NewRunner(ext ExtCaller, ws *Workspace, hooks RoomHooks) *Runner {
	return &Runner{ext: ext, ws: ws, hooks: hooks}
}

func (r *Runner) log(stream, msg string) {
	if r.hooks.Log != nil {
		r.hooks.Log(stream, msg)
	}
}

func isRecoverableWorkerError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "showing error page") || strings.Contains(msg, "chrome-error://")
}

// Request a minimized worker before navigation; changing z-order after load is too late.
// On transient Chrome error pages, it closes the broken slot and retries once automatically.
func (r *Runner) openAndPrepareWorker(ctx context.Context, slot, geminiURL string, fresh bool) error {
	r.quillStart = false
	var retired workerBinding
	for attempt := 0; attempt < 2; attempt++ {
		openRes, err := r.callWorkerWithTimeout(ctx, rpcTimeoutOrDefault(r.openRPCTimeout, DefaultOpenRPCTimeout), "worker.open", map[string]any{
			"slot":        slot,
			"url":         geminiURL,
			"windowState": "minimized",
			"freshWorker": fresh,
			"edgeRender":  edgeSupported,
		})
		if err != nil {
			return fmt.Errorf("worker.open: %w", err)
		}
		var openMeta struct {
			workerBinding
			WindowState   string `json:"windowState"`
			Focused       bool   `json:"focused"`
			NeedsViewport bool   `json:"needsViewport"`
		}
		if err := json.Unmarshal(openRes, &openMeta); err != nil {
			return fmt.Errorf("worker.open: %w", err)
		}
		if attempt > 0 && (openMeta.TabID <= 0 || openMeta.TabID == retired.TabID || openMeta.WindowID <= 0 ||
			openMeta.Generation <= 0 || openMeta.Generation == retired.Generation ||
			(retired.AuthUser != nil && (openMeta.AuthUser == nil || *retired.AuthUser != *openMeta.AuthUser))) {
			return &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "replacement page identity is unverified"}
		}
		if err := r.binding.observe(openMeta.workerBinding); err != nil {
			return err
		}
		r.report("prepare", fmt.Sprintf("tabId=%d windowId=%d generation=%d", r.binding.TabID, r.binding.WindowID, r.binding.Generation))
		if err := ctx.Err(); err != nil {
			return err
		}
		if openMeta.Focused || (openMeta.WindowState != "" && openMeta.WindowState != "minimized") {
			return &extbridge.RPCError{Code: "WORKER_WINDOW_VISIBLE", Message: "worker window must stay minimized"}
		}

		deferredEdge := false
		if edgeSupported && openMeta.NeedsViewport {
			if err := r.renderAtEdge(ctx, slot, 0, showWorkerEdge); err != nil {
				if rpcCode(err) == "GEMINI_NOTICE_PENDING" {
					deferredEdge = true
				} else {
					return err
				}
			}
		}
		prepParams := map[string]any{
			"slot":        slot,
			"maxAttempts": 36,
		}
		if r.clearFreshDraft {
			prepParams["clearFreshDraft"] = true
		}
		prepRaw, err := r.callWorkerWithTimeout(ctx, rpcTimeoutOrDefault(r.prepareRPCTimeout, DefaultPrepareRPCTimeout), "worker.prepareNeon", prepParams)
		if err != nil {
			if attempt == 0 && isRecoverableWorkerError(err) && rpcCode(err) == "EXT_RPC_ERROR" {
				retired = r.binding
				if retired.TabID <= 0 || retired.WindowID <= 0 || retired.Generation <= 0 {
					return &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "original page identity is unverified"}
				}
				r.log("stderr", "worker.prepareNeon: browser error page; replacing worker once")
				closed, closeErr := r.callWorkerWithTimeout(ctx, 10*time.Second, "worker.close", map[string]any{"slot": slot})
				if closeErr != nil {
					return fmt.Errorf("worker.close: %w", closeErr)
				}
				var receipt struct {
					Closed          bool
					TabID, WindowID int
				}
				if json.Unmarshal(closed, &receipt) != nil || !receipt.Closed || receipt.TabID != r.binding.TabID || receipt.WindowID != r.binding.WindowID {
					return &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "cannot verify release of the original page"}
				}
				r.report("replace_before_submit", "cause=BROWSER_ERROR_PAGE")
				fresh = true
				r.binding = workerBinding{}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(1500 * time.Millisecond):
				}
				continue
			}
			return fmt.Errorf("worker.prepareNeon: %w", err)
		}
		var prep struct {
			workerBinding
			Ready      bool   `json:"ready"`
			QuillStart bool   `json:"quillStart"`
			ErrorCode  string `json:"errorCode"`
		}
		if err := json.Unmarshal(prepRaw, &prep); err != nil {
			return fmt.Errorf("worker.prepareNeon: %w", err)
		}
		if !prep.Ready {
			if prep.ErrorCode == "" {
				prep.ErrorCode = "NOT_NEON_TASK_MODE"
			}
			return &extbridge.RPCError{Code: prep.ErrorCode, Message: "worker.prepareNeon: refused to send"}
		}
		if err := r.binding.observe(prep.workerBinding); err != nil {
			return err
		}
		r.quillStart = edgeSupported && prep.QuillStart && r.binding.ConvID == ""
		if deferredEdge || r.quillStart {
			return r.renderAtEdge(ctx, slot, 0, showWorkerEdge)
		}
		return nil
	}
	return errors.New("worker.prepareNeon: exhausted self-heal retries")
}

// Run executes the multi-turn Bridge v2 loop until WebLLM emits `done` or hits MaxTurns.
func (r *Runner) Run(ctx context.Context, cfg RunConfig) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	if r.ext == nil {
		return RunResult{}, errors.New("EXT_NOT_CONNECTED: extension bridge is nil")
	}
	if r.ws == nil {
		return RunResult{}, errors.New("INVALID_ARGS: workspace is required")
	}
	if !ValidPreset(cfg.Preset) {
		return RunResult{}, errors.New("INVALID_ARGS: invalid preset")
	}
	slot := strings.TrimSpace(cfg.Slot)
	if slot == "" {
		slot = strings.TrimSpace(cfg.Room) + ":" + strings.TrimSpace(cfg.Actor)
		if slot == ":" {
			slot = "wg-bridge"
		}
	}
	geminiURL := strings.TrimSpace(cfg.GeminiURL)
	if geminiURL == "" {
		geminiURL = DefaultGeminiURL
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = envIntPositive("WLA_MAX_TURNS", DefaultMaxTurns)
	}
	if maxTurns > HardMaxTurns {
		r.log("stderr", fmt.Sprintf("maxTurns=%d exceeds safety hard cap (%d); clamping to %d", maxTurns, HardMaxTurns, HardMaxTurns))
		maxTurns = HardMaxTurns
	}
	turnTimeout := cfg.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = DefaultTurnTimeout
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = 2500 * time.Millisecond
	}

	// Fast unit tests use sub-200ms poll intervals without explicit pacing; real runs apply human pacing & stagger.
	fastTestMode := cfg.PollInterval > 0 && cfg.PollInterval < 200*time.Millisecond
	pacingMin := cfg.TurnPacingMin
	pacingMax := cfg.TurnPacingMax
	staggerInterval := cfg.LaunchStagger
	if !cfg.DisablePacing && !fastTestMode {
		if pacingMin == 0 && pacingMax == 0 {
			pacingMin = envDurationMS("WLA_PACING_MIN_MS", DefaultTurnPacingMin)
			pacingMax = envDurationMS("WLA_PACING_MAX_MS", DefaultTurnPacingMax)
		}
		if staggerInterval == 0 {
			staggerInterval = envDurationMS("WLA_STAGGER_MS", DefaultLaunchStagger)
		}
	}
	if cfg.DisablePacing {
		pacingMin, pacingMax, staggerInterval = 0, 0, 0
	}
	staggerKey := accountStaggerKey(cfg.ProfileID, geminiURL)

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "ssh"
	}
	var shellSess *ShellSession
	if mode == "ssh" && (cfg.Preset == "" || cfg.Preset == "shell") {
		if cfg.Shell != nil {
			shellSess = cfg.Shell
		} else {
			startDir := strings.TrimSpace(cfg.Root)
			if startDir == "" && r.ws != nil {
				startDir = r.ws.Root
			}
			sh, shErr := NewShellSession(startDir)
			if shErr != nil {
				if cfg.Preset == "shell" && !cfg.ReadOnly {
					return RunResult{}, shErr
				}
				r.log("stderr", "shell session unavailable, falling back to sandbox mode: "+shErr.Error())
				mode = "sandbox"
			} else {
				shellSess = sh
			}
		}
		if shellSess != nil {
			shellSess.configureTurn(cfg.StepTimeout, cfg.IdleTimeout, cfg.RestrictRoot, r.ws.Root)
		}
	}

	// A Runner may be reused concurrently. Binding and phase state belong to one run.
	local := *r
	r = &local
	var phaseMu sync.Mutex
	reportPhase := func(turn int, phase, detail string) {
		phaseMu.Lock()
		defer phaseMu.Unlock()
		if cfg.OnPhase != nil {
			cfg.OnPhase(turn, phase, detail)
		} else {
			r.log("stdout", fmt.Sprintf("turn=%d phase=%s %s", turn, phase, detail))
		}
	}
	r.phase = func(phase, detail string) { reportPhase(1, phase, detail) }

	r.log("stdout", fmt.Sprintf("bridge start mode=%s steer=%v", mode, cfg.Steer))
	reportPhase(0, "opening", "opening browser worker tab & verifying Neon")

	r.clearFreshDraft = cfg.Ephemeral && !cfg.Steer && !strings.Contains(geminiURL, "/app/")
	firstCtx := extbridge.WithTurn(ctx, 1)
	if err := r.openAndPrepareWorker(firstCtx, slot, geminiURL, len(cfg.Attachments) > 0 && !cfg.Steer); err != nil {
		return RunResult{}, err
	}

	// Upload any attached screenshots/files AFTER prepareNeon succeeds so mode switches never drop uploads.
	if len(cfg.Bindings) != 0 && len(cfg.Bindings) != len(cfg.Attachments) {
		return RunResult{}, fmt.Errorf("ATTACHMENT_CHANGED: attachment count differs from the accepted request")
	}
	confirmed := 0
	for idx, att := range cfg.Attachments {
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}
		attPath := strings.TrimSpace(att)
		if attPath == "" {
			continue
		}
		r.report("upload", fmt.Sprintf("attachment=%d/%d stage=prepare", idx+1, len(cfg.Attachments)))
		var binding AttachmentBinding
		if len(cfg.Bindings) > 0 {
			binding = cfg.Bindings[idx]
		}
		uploadFilename, raw, err := binding.UploadBytes(firstCtx, attPath, cfg.TranscodeAudio)
		if err != nil {
			return RunResult{}, err
		}
		if _, upErr := r.upload(firstCtx, slot, uploadFilename, raw); upErr != nil {
			return RunResult{}, fmt.Errorf("ATTACHMENT_UPLOAD_FAILED (%d): %w", idx+1, upErr)
		}
		confirmed++
	}
	if confirmed > 0 && r.quillStart {
		if err := r.renderAtEdge(firstCtx, slot, confirmed, showWorkerEdge); err != nil {
			return RunResult{}, err
		}
	}
	if confirmed > 0 && confirmed == len(cfg.Attachments) {
		r.report("attachments_ready", fmt.Sprintf("confirmed=%d", confirmed))
	}

	var nextPrompt string
	if cfg.Preset != "" || cfg.ReadOnly && !cfg.Steer && cfg.BootstrapPrompt == "" {
		task := cfg.Prompt
		if strings.TrimSpace(cfg.BootstrapPrompt) != "" {
			task = cfg.BootstrapPrompt
		}
		if cfg.Preset == "ask" {
			nextPrompt = "No local tools are available. Answer directly.\n\n" + task
		} else {
			nextPrompt = toolPrompt(task, func(d ToolDefinition) bool { return r.available(d, cfg, mode, false, false) })
		}
	} else if cfg.Steer {
		nextPrompt = BuildSteerPrompt(cfg.Prompt)
	} else if strings.TrimSpace(cfg.BootstrapPrompt) != "" {
		nextPrompt = cfg.BootstrapPrompt
	} else if mode == "sandbox" {
		nextPrompt = toolPrompt(cfg.Prompt, func(d ToolDefinition) bool { return r.available(d, cfg, mode, false, false) })
	} else {
		nextPrompt = BuildPrompt(cfg.Prompt, cfg.AllowDispatch)
	}

	var res RunResult
	res.Slot = slot
	if shellSess != nil {
		res.CWD = shellSess.CWD()
		res.Shell = shellSess.Kind()
	}
	missedCmdTurns := 0

	emitStep := func(step BridgeStepEvent) {
		res.Steps = append(res.Steps, step)
		if cfg.OnStep != nil {
			cfg.OnStep(step)
		}
	}

	if r.ws != nil && r.ws.Checkpoint != nil {
		defer r.ws.Checkpoint.FinalizeShellCapture(ctx)
	}

	loopTokensUsed := 0
	budgetNoticeSent := false
	deadline, timed := ctx.Deadline()
	nextReminder := 4 * time.Minute

	for turn := 1; turn <= maxTurns; turn++ {
		if err := budgetErr(ctx); err != nil {
			return res, err
		}
		turnCtx := extbridge.WithTurn(ctx, turn)
		r.phase = func(phase, detail string) { reportPhase(turn, phase, detail) }
		if turn > 1 {
			if err := waitHumanPacing(ctx, pacingMin, pacingMax); err != nil {
				return res, err
			}
		}
		if err := globalStaggerGate.reserve(ctx, staggerKey, staggerInterval); err != nil {
			return res, err
		}
		if turn > 1 && turn == maxTurns {
			if cfg.Preset != "" || mode == "sandbox" && cfg.AllowNaturalFinish {
				nextPrompt += fmt.Sprintf("\n[Bridge Notice: Turn %d/%d is your FINAL turn. Return the requested final answer only, without tool commands.]", maxTurns, maxTurns)
			} else if mode == "ssh" {
				nextPrompt += fmt.Sprintf("\n[Bridge Notice: Turn %d/%d is your FINAL turn. Do NOT emit more @@SH commands; present your final answer now.]", maxTurns, maxTurns)
			} else {
				nextPrompt += fmt.Sprintf("\n[Bridge Notice: Turn %d/%d is your FINAL turn. Do NOT emit read/search/list ops; emit `room.post` (if needed) and `@@BRIDGE {\"op\":\"done\",\"summary\":\"...\"}` now.]", maxTurns, maxTurns)
			}
		} else if timed && shellSess != nil && !cfg.ReadOnly && turn > 1 && nextReminder > 0 {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return res, context.DeadlineExceeded
			}
			if remaining <= nextReminder {
				nextPrompt += fmt.Sprintf("\n[Bridge deadline: %ds remaining at dispatch. Save any requested deliverables now, before optional refinements. Do not repeat completed operations.]", remaining/time.Second)
				nextReminder = 2 * time.Minute
				if remaining <= nextReminder {
					nextReminder = 0
				}
			}
		}
		res.Turns = turn
		loopTokensUsed += EstimateTextTokens(nextPrompt)
		reportPhase(turn, "waiting_webllm", fmt.Sprintf("turn %d/%d waiting for WebGemini reply", turn, maxTurns))
		reply, convID, err := r.sendAndWaitWithDelta(turnCtx, slot, nextPrompt, turnTimeout, pollInterval, cfg.OnDelta)
		if convID != "" && convID != res.ConvID {
			res.ConvID = convID
			if cfg.OnConvID != nil {
				cfg.OnConvID(convID)
			}
		}
		if err != nil {
			return res, err
		}
		if err := budgetErr(ctx); err != nil {
			return res, err
		}
		loopTokensUsed += EstimateTextTokens(reply)
		res.LastReply = reply
		r.log("stdout", fmt.Sprintf("turn %d reply chars=%d", turn, len(reply)))

		cmds, parseErr := extractCommands(reply, true)
		if parseErr == nil {
			parseErr = r.checkBatch(cmds, cfg, mode, shellSess, false)
		}
		if parseErr != nil {
			reportPhase(turn, "batch_rejected", "no tools started")
			nextPrompt = FormatResults([]OpResult{{
				OK:        false,
				Op:        "parse",
				Status:    "not_started",
				ErrorCode: "INVALID_CMD",
				Error:     parseErr.Error(),
			}}, MaxResultChars)
			continue
		}
		if len(cmds) == 0 {
			trimmedReply := strings.TrimSpace(reply)
			if trimmedReply == "" {
				return res, errors.New("EMPTY_REPLY: WebLLM returned an empty 0-byte response")
			}
			if cfg.Preset != "" || cfg.AllowNaturalFinish || mode == "ssh" {
				res.Summary = trimmedReply
				reportPhase(turn, "done", "completed")
				emitStep(BridgeStepEvent{Kind: "reply", OK: true, Output: res.Summary})
				return res, nil
			}
			missedCmdTurns++
			if missedCmdTurns >= 2 {
				res.Summary = trimmedReply
				reportPhase(turn, "done", "completed")
				return res, nil
			}
			nextPrompt = "No @@SH or @@BRIDGE command found. Emit `@@SH ... @@END` (or `@@BRIDGE {...}`), or finish directly with your summary."
			continue
		}
		missedCmdTurns = 0
		reportPhase(turn, "executing_ops", fmt.Sprintf("turn %d/%d executing %d local op(s)", turn, maxTurns, len(cmds)))

		results, err := r.runBatch(turnCtx, slot, cfg, mode, shellSess, cmds, turn, &res, emitStep)
		if err != nil && strings.HasPrefix(err.Error(), "APPROVAL_DENIED:") {
			reportPhase(turn, "batch_rejected", "no tools started")
			nextPrompt = FormatResults([]OpResult{{Op: "batch", Status: "not_started", ErrorCode: "APPROVAL_DENIED", Error: err.Error()}}, MaxResultChars)
			continue
		}
		if err != nil {
			return res, err
		}
		if err := budgetErr(ctx); err != nil {
			return res, err
		}
		if last := results[len(results)-1]; last.Op == "done" && last.OK {
			doneSummary := strings.TrimSpace(cmds[len(cmds)-1].Summary)
			if doneSummary == "" {
				doneSummary = strings.TrimSpace(reply)
			}
			if doneSummary == "" {
				return res, errors.New("EMPTY_REPLY: WebLLM finished with an empty 0-byte summary")
			}
			res.Summary = doneSummary
			reportPhase(turn, "done", "completed")
			emitStep(BridgeStepEvent{Kind: "reply", OK: true, Output: res.Summary})
			return res, nil
		}

		resultCap := MaxResultChars
		budgetWarning := ""
		if cfg.ContextBudgetTokens > 0 {
			pct := (loopTokensUsed * 100) / cfg.ContextBudgetTokens
			if pct >= 85 {
				resultCap = 4000
				if !budgetNoticeSent {
					budgetNoticeSent = true
					budgetWarning = fmt.Sprintf(
						"\n[Bridge Context Budget Notice: ~%d/%d remaining tokens used in this run (~%d%%). Tool outputs are now tightly capped; finish your current step and summarize concisely so auto-compaction can roll over cleanly.]",
						loopTokensUsed, cfg.ContextBudgetTokens, pct,
					)
				}
			} else if pct >= 70 {
				resultCap = 10000
			}
		}
		nextPrompt = FormatShellResults(results, resultCap) + budgetWarning
	}

	return res, fmt.Errorf("MAX_TURNS_REACHED: paused after %d consecutive auto-turns for account safety; send a follow-up message to continue", maxTurns)
}

func (r *Runner) sendAndWait(
	ctx context.Context,
	slot, prompt string,
	turnTimeout, pollInterval time.Duration,
) (reply string, convID string, err error) {
	return r.sendAndWaitWithDelta(ctx, slot, prompt, turnTimeout, pollInterval, nil)
}

func (r *Runner) sendAndWaitWithDelta(
	ctx context.Context,
	slot, prompt string,
	turnTimeout, pollInterval time.Duration,
	onDelta func(text string),
) (reply string, convID string, err error) {
	silentStableAfter := r.silentStableAfter
	if silentStableAfter <= 0 {
		silentStableAfter = DefaultSilentStableAfter
	}
	pollDiagInterval := r.pollDiagInterval
	if pollDiagInterval <= 0 {
		pollDiagInterval = DefaultPollDiagInterval
	}

	turnCtx, cancel := context.WithTimeout(ctx, turnTimeout)
	defer cancel()
	var submitBefore time.Time
	if deadline, ok := ctx.Deadline(); ok && pollInterval > 0 {
		// A stable reply requires two observations after the send.
		submitBefore = deadline.Add(-pollInterval).Add(-pollInterval)
	}
	base, requireBound, err := r.submit(turnCtx, slot, prompt, submitBefore)
	if err != nil {
		return "", r.binding.ConvID, err
	}
	start := time.Now()
	r.report("generate", "waiting for current response")
	lastDelta := ""
	consecutivePollErrors := 0
	noResponseTimeout := r.noResponseTimeout
	if noResponseTimeout <= 0 && turnTimeout >= 2*time.Minute {
		noResponseTimeout = DefaultNoResponseTimeout
	}
	var lastDiagAt time.Time
	var stable replySample
	var stableSince, firstReply, idleNoResponseSince time.Time
	for budgetErr(turnCtx) == nil {
		if waitHumanPacing(turnCtx, pollInterval, pollInterval) != nil {
			break
		}
		st, pollErr := r.pollWorker(turnCtx, slot)
		if budgetErr(turnCtx) != nil {
			break
		}
		if pollErr != nil {
			stableSince = time.Time{}
			idleNoResponseSince = time.Time{}
			consecutivePollErrors++
			if !canResumePoll(pollErr, r.binding) || consecutivePollErrors >= 5 {
				return "", r.binding.ConvID, fmt.Errorf("worker.poll: %w", pollErr)
			}
			r.report("observe", fmt.Sprintf("code=%s attempt=%d", rpcCode(pollErr), consecutivePollErrors))
			continue
		}
		consecutivePollErrors = 0
		current := st.current(base, requireBound)
		now := time.Now()
		if lastDiagAt.IsZero() || now.Sub(lastDiagAt) >= pollDiagInterval {
			lastDiagAt = now
			msgLen := st.MsgLen
			if msgLen == 0 {
				msgLen = len(st.MsgText)
			}
			r.log("stdout", fmt.Sprintf(
				"poll diag state=%s hasStop=%v thinking=%v respCount=%d baseRespCount=%d uqCount=%d baseUQCount=%d msgLen=%d activeFetches=%d current=%v",
				st.State, st.HasStop, st.Thinking, st.RespCount, base.RespCount, st.UQCount, base.UQCount, msgLen, st.ActiveFetches, current,
			))
		}
		if !current {
			stableSince = time.Time{}
			if st.busy() {
				idleNoResponseSince = time.Time{}
			} else if noResponseTimeout > 0 {
				if idleNoResponseSince.IsZero() {
					idleNoResponseSince = now
				} else if now.Sub(idleNoResponseSince) >= noResponseTimeout {
					return "", r.binding.ConvID, fmt.Errorf("WEBLLM_TIMEOUT: no generation activity or response observed for %s", noResponseTimeout.Round(time.Second))
				}
			}
			continue
		}
		idleNoResponseSince = time.Time{}
		if firstReply.IsZero() {
			firstReply = now
			r.report("first_reply", fmt.Sprintf("firstReplyMs=%d", now.Sub(start).Milliseconds()))
		}
		if txt := strings.TrimSpace(st.MsgText); onDelta != nil && txt != "" && txt != lastDelta {
			lastDelta = txt
			onDelta(txt)
		}
		sample, grace, ok := st.sample(pollInterval, silentStableAfter)
		if !ok {
			stableSince = time.Time{}
			continue
		}
		if stableSince.IsZero() || sample != stable {
			stable, stableSince = sample, now
			continue
		}
		if now.Sub(stableSince) < grace {
			continue
		}
		r.report("extract", fmt.Sprintf("extractMs=%d bytes=%d", now.Sub(firstReply).Milliseconds(), len(sample.text)))
		if budgetErr(turnCtx) != nil {
			break
		}
		if sample.text == "" {
			return "", r.binding.ConvID, errors.New("EMPTY_REPLY: current response has no message body")
		}
		r.lastBoundReply = replySample{}
		if st.Generation != 0 && st.ResponseBound != nil && *st.ResponseBound {
			r.lastBoundReply = sample
		}
		return sample.text, r.binding.ConvID, nil
	}
	// Only acknowledged turns reach this cleanup. Preserve the job/turn and
	// binding, but give the cancellation RPC its own short lifetime.
	if consecutivePollErrors == 0 {
		stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		_, stopErr := r.callWorker(stopCtx, "worker.stop", map[string]any{"slot": slot})
		r.log("stdout", fmt.Sprintf("phase=cleanup stop=%v firstReply=%v", stopErr == nil, !firstReply.IsZero()))
	}
	if err := budgetErr(ctx); err != nil {
		return "", r.binding.ConvID, err
	}
	return "", r.binding.ConvID, fmt.Errorf("WEBLLM_TIMEOUT: timed out waiting for turn reply (firstReply=%v)", !firstReply.IsZero())
}

func (r *Runner) executeOp(ctx context.Context, slot string, cfg RunConfig, mode string, shellSess *ShellSession, cmd Command) OpResult {
	wrap := func(data map[string]any, err error) OpResult {
		if err == nil {
			return OpResult{OK: true, Op: cmd.Op, Data: data}
		}
		var oe *OpError
		if errors.As(err, &oe) {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: oe.Code, Error: oe.Message}
		}
		if cmd.Op == "upload_to_sandbox" {
			return OpResult{Op: cmd.Op, ErrorCode: rpcCode(err), Error: err.Error(), fatal: err}
		}
		return OpResult{OK: false, Op: cmd.Op, ErrorCode: "OP_FAILED", Error: err.Error()}
	}

	if err := budgetErr(ctx); err != nil {
		return wrap(nil, err)
	}
	d, known := DescribeTool(cmd.Op)
	if !known || !r.available(d, cfg, mode, false, cmd.readOnlyMCP) {
		return OpResult{Op: cmd.Op, ErrorCode: "TOOL_DENIED", Error: "tool is unavailable"}
	}
	curCWD := r.ws.Root
	if shellSess != nil {
		curCWD = shellSess.CWD()
	}
	if r.hooks.Authorize != nil {
		if req := r.authorization(cmd, cfg, curCWD); req != nil {
			ok, reason := r.hooks.Authorize(ctx, *req)
			if err := budgetErr(ctx); err != nil {
				return wrap(nil, err)
			}
			if !ok {
				if strings.HasPrefix(reason, "APPROVAL_REQUIRED") {
					return OpResult{Op: cmd.Op, ErrorCode: "APPROVAL_REQUIRED", Error: reason, fatal: errors.New(reason)}
				}
				return OpResult{Op: cmd.Op, ErrorCode: "APPROVAL_DENIED", Error: reason}
			}
		}
	}

	switch cmd.Op {
	case "sh":
		if mode != "ssh" || shellSess == nil {
			return OpResult{
				OK:        false,
				Op:        "sh",
				ErrorCode: "SHELL_DISABLED",
				Error:     "host shell is disabled in sandbox mode; switch to ssh mode or use workspace @@BRIDGE ops",
			}
		}

		if r.hooks.BeforeShell != nil {
			if blocked, reason := r.hooks.BeforeShell(ctx, cmd.Script, shellSess.CWD()); blocked {
				return OpResult{
					OK:        false,
					Op:        "sh",
					ErrorCode: "PLUGIN_HOOK_BLOCKED",
					Error:     reason,
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return wrap(nil, err)
		}
		if r.ws != nil && r.ws.Checkpoint != nil {
			r.ws.Checkpoint.BeginShellCapture(ctx, r.ws.Root)
		}
		shOpts := ShellRunOptions{}
		if cmd.TimeoutSec > 0 {
			shOpts.Timeout = time.Duration(cmd.TimeoutSec) * time.Second
		}
		if cmd.IdleTimeoutSec > 0 {
			shOpts.IdleTimeout = time.Duration(cmd.IdleTimeoutSec) * time.Second
		}
		shRes := shellSess.RunWithOptions(ctx, cmd.Script, shOpts)
		if r.hooks.AfterShell != nil && ctx.Err() == nil {
			r.hooks.AfterShell(ctx, cmd.Script, shRes.CWD, shRes.ExitCode, shRes.Stdout)
		}
		data := map[string]any{
			"command":   shRes.Command,
			"shell":     shRes.Shell,
			"cwd":       shRes.CWD,
			"exitCode":  shRes.ExitCode,
			"stdout":    shRes.Stdout,
			"stderr":    shRes.Stderr,
			"elapsedMs": shRes.ElapsedMs,
			"truncated": shRes.Truncated,
		}
		if shRes.Blocked {
			return OpResult{OK: false, Op: "sh", Data: data, ErrorCode: "SAFE_DELETE_GUARD", Error: shRes.Error}
		}
		if shRes.Error != "" {
			errCode := "SHELL_ERROR"
			if strings.HasPrefix(shRes.Error, "PAYLOAD_TOO_LARGE") {
				errCode = "PAYLOAD_TOO_LARGE"
			}
			return OpResult{OK: false, Op: "sh", Data: data, ErrorCode: errCode, Error: shRes.Error}
		}
		if shRes.ExitCode != 0 {
			return OpResult{Op: "sh", Data: data, ErrorCode: "EXIT_NONZERO", Error: fmt.Sprintf("exit code %d", shRes.ExitCode)}
		}
		return OpResult{OK: true, Op: "sh", Data: data}

	case "plugin.tool":
		if r.hooks.RunTool == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "TOOL_UNAVAILABLE", Error: "plugin tool runner hook not configured"}
		}
		out, err := r.hooks.RunTool(ctx, cmd.Name, cmd.Content)
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, Data: map[string]any{"name": cmd.Name, "output": out}, ErrorCode: "TOOL_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{"name": cmd.Name, "output": out}}

	case "mcp.call":
		target := strings.TrimSpace(cmd.Name)
		srv := strings.TrimSpace(cmd.Server)
		tool := strings.TrimSpace(cmd.Tool)
		if target == "" && srv != "" {
			if tool != "" {
				target = srv + "." + tool
			} else {
				target = srv
			}
		}

		if r.hooks.CallMCP == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "MCP_UNAVAILABLE", Error: "native MCP client hook not configured"}
		}
		if srv == "" {
			srv = target
		}
		out, err := r.hooks.CallMCP(ctx, srv, tool, cmd.Content)
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, Data: map[string]any{"target": target, "output": out}, ErrorCode: "MCP_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{"target": target, "output": out}}

	case "subagent.spawn":
		if r.hooks.SpawnSubagent == nil || cfg.SubagentDepth >= MaxSubagentDepth {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "SUBAGENT_DISABLED", Error: "subagent delegation is unavailable or max depth reached"}
		}
		prompt := strings.TrimSpace(cmd.Prompt)
		if prompt == "" {
			prompt = strings.TrimSpace(cmd.Task)
		}
		if prompt == "" {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "INVALID_CMD", Error: "prompt/task is required for subagent.spawn"}
		}
		role := strings.TrimSpace(cmd.Role)
		if role == "" {
			role = "worker"
		}
		ro := cmd.ReadOnly || cfg.ReadOnly

		subRes, err := r.hooks.SpawnSubagent(ctx, SubagentRequest{
			ParentRoom:  cfg.Room,
			ParentActor: cfg.Actor,
			Role:        role,
			Prompt:      prompt,
			CWD:         curCWD,
			ReadOnly:    ro,
			Isolate:     strings.TrimSpace(cmd.Isolate),
			Provider:    strings.TrimSpace(cmd.Provider),
			Model:       strings.TrimSpace(cmd.Model),
			MaxTurns:    cmd.MaxTurns,
			Depth:       cfg.SubagentDepth + 1,
		})
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "SUBAGENT_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{
			"id":           subRes.ID,
			"role":         subRes.Role,
			"status":       subRes.Status,
			"backend":      subRes.Backend,
			"cwd":          subRes.CWD,
			"worktreePath": subRes.WorktreePath,
			"readOnly":     subRes.ReadOnly,
			"turns":        subRes.Turns,
			"opsExecuted":  subRes.OpsExecuted,
			"diffStat":     subRes.DiffStat,
			"summary":      subRes.Summary,
			"elapsedMs":    subRes.ElapsedMs,
		}}

	case "skill.read":
		if r.hooks.ReadSkill == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "SKILL_UNAVAILABLE", Error: "skill reader hook not configured"}
		}
		content, resolved, err := r.hooks.ReadSkill(cmd.Name)
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "SKILL_NOT_FOUND", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{
			"name":    cmd.Name,
			"path":    resolved,
			"content": content,
		}}

	case "list":
		return wrap(r.ws.list(cmd.Path, cmd.Offset, cmd.Limit))
	case "stat":
		return wrap(r.ws.Stat(cmd.Path))
	case "read":
		return wrap(r.ws.readRange(ctx, FileRange{Path: cmd.Path, StartLine: cmd.StartLine, EndLine: cmd.EndLine, Offset: cmd.Offset}, MaxResultChars-512))
	case "read_many":
		return wrap(r.ws.readMany(ctx, cmd.Files))
	case "glob":
		return wrap(r.ws.glob(ctx, cmd))
	case "patch.preview", "patch.check":
		return wrap(r.ws.preview(cmd))
	case "search":
		return wrap(r.ws.searchPage(ctx, cmd))
	case "write":
		return wrap(r.ws.write(ctx, cmd.Path, cmd.Content))
	case "append":
		return wrap(r.ws.appendFile(ctx, cmd.Path, cmd.Content))
	case "edit":
		return wrap(r.ws.edit(ctx, cmd.Path, cmd.Old, cmd.New))
	case "move":
		return wrap(r.ws.move(ctx, cmd.From, cmd.To))
	case "recycle":
		return wrap(r.ws.recycle(ctx, cmd.Path))

	case "upload_to_sandbox":

		uploadMode := mode
		if cfg.RestrictRoot {
			uploadMode = "sandbox"
		}
		return wrap(r.opUploadToSandbox(ctx, slot, uploadMode, shellSess, cmd.Path, cfg.TranscodeAudio))

	case "save_from_sandbox":
		dest := strings.TrimSpace(cmd.DestPath)
		if dest == "" {
			dest = strings.TrimSpace(cmd.Path)
		}

		if cfg.RestrictRoot {
			mode = "sandbox"
		}
		return wrap(r.opSaveFromSandbox(ctx, slot, mode, shellSess, dest, cmd.URL, cmd.Name, cmd.Overwrite))

	case "room.context":
		if r.hooks.Context == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "ROOM_UNAVAILABLE", Error: "room context hook not configured"}
		}
		data, err := r.hooks.Context(cfg.Room, cfg.Actor, cmd.SinceCursor, cmd.MaxTokens)
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "ROOM_CONTEXT_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{"context": data}}

	case "room.post":
		if r.hooks.Post == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "ROOM_UNAVAILABLE", Error: "room post hook not configured"}
		}
		if strings.TrimSpace(cmd.Message) == "" {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "INVALID_CMD", Error: "message is required"}
		}
		data, err := r.hooks.Post(cfg.Room, cfg.Actor, cmd.Message, cmd.Mentions, cmd.Status)
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "ROOM_POST_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{"posted": data}}

	case "task.dispatch":
		if !cfg.AllowDispatch || r.hooks.Dispatch == nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "DISPATCH_DISABLED", Error: "task.dispatch is disabled for this session"}
		}
		if strings.TrimSpace(cmd.Prompt) == "" {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "INVALID_CMD", Error: "prompt is required for task.dispatch"}
		}
		waitVal := true
		if cmd.Wait != nil {
			waitVal = *cmd.Wait
		}
		dRes, err := r.hooks.Dispatch(ctx, DispatchRequest{
			Room:    cfg.Room,
			From:    cfg.Actor,
			Target:  strings.TrimSpace(cmd.Target),
			Backend: strings.TrimSpace(cmd.Backend),
			Title:   strings.TrimSpace(cmd.Title),
			Prompt:  strings.TrimSpace(cmd.Prompt),
			Wait:    waitVal,
		})
		if err != nil {
			return OpResult{OK: false, Op: cmd.Op, ErrorCode: "DISPATCH_FAILED", Error: err.Error()}
		}
		return OpResult{OK: true, Op: cmd.Op, Data: map[string]any{
			"mode":      dRes.Mode,
			"target":    dRes.Target,
			"backend":   dRes.Backend,
			"exitCode":  dRes.ExitCode,
			"diffStat":  dRes.DiffStat,
			"replyTail": dRes.ReplyTail,
			"note":      dRes.Note,
		}}

	default:
		return OpResult{OK: false, Op: cmd.Op, ErrorCode: "OP_UNSUPPORTED", Error: fmt.Sprintf("unknown op %q", cmd.Op)}
	}
}

func (r *Runner) resolveTransferPath(mode string, shellSess *ShellSession, rawPath string, mustExist bool) (abs string, label string, err error) {
	if mode != "ssh" || shellSess == nil {
		return r.ws.Resolve(rawPath, mustExist)
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", &OpError{Code: "INVALID_PATH", Message: "path is required"}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(shellSess.CWD(), p)
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return "", "", &OpError{Code: "INVALID_PATH", Message: err.Error()}
	}
	if isProtectedSegment(absPath) {
		return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(absPath))}
	}
	if mustExist {
		if _, statErr := os.Stat(absPath); statErr != nil {
			return "", "", &OpError{Code: "NOT_FOUND", Message: statErr.Error()}
		}
		if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil && isProtectedSegment(resolved) {
			return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(resolved))}
		}
	} else {
		if resolvedSelf, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil && isProtectedSegment(resolvedSelf) {
			return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(resolvedSelf))}
		} else if evalErr != nil {
			if target, rlErr := os.Readlink(absPath); rlErr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(absPath), target)
				}
				if isProtectedSegment(filepath.Clean(target)) {
					return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(target))}
				}
			}
		}
		// Walk upward to the nearest existing ancestor so MkdirAll can never traverse
		// a symlink pointing into a protected directory (e.g. .git or credentials).
		cur := filepath.Dir(absPath)
		for {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr == nil {
				if isProtectedSegment(resolved) {
					return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(resolved))}
				}
				break
			}
			if target, rlErr := os.Readlink(cur); rlErr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				if isProtectedSegment(filepath.Clean(target)) {
					return "", "", &OpError{Code: "PATH_PROTECTED", Message: fmt.Sprintf("protected path %q cannot be transferred", filepath.ToSlash(target))}
				}
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return absPath, filepath.ToSlash(absPath), nil
}

func (r *Runner) opUploadToSandbox(ctx context.Context, slot, mode string, shellSess *ShellSession, rel, transcodeAudio string) (map[string]any, error) {
	abs, relSlash, err := r.resolveTransferPath(mode, shellSess, rel, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, &OpError{Code: "NOT_FOUND", Message: err.Error()}
	}
	if info.IsDir() {
		return nil, &OpError{Code: "IS_DIR", Message: "cannot upload a directory"}
	}
	uploadPath := abs
	filename := filepath.Base(abs)
	transcoded := false
	if tcMode := strings.ToLower(strings.TrimSpace(transcodeAudio)); tcMode != "" && tcMode != "none" {
		tPath, tCleanup, _, tErr := PrepareAudioFileContext(ctx, abs, tcMode)
		if tErr != nil {
			return nil, &OpError{Code: "TRANSCODE_FAILED", Message: tErr.Error()}
		}
		if tPath != abs {
			defer tCleanup()
			uploadPath = tPath
			stem := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
			if stem == "" {
				stem = "audio"
			}
			filename = stem + "." + tcMode
			transcoded = true
			if tInfo, sErr := os.Stat(uploadPath); sErr == nil {
				info = tInfo
			}
		}
	}
	if info.Size() > MaxSandboxUpload {
		return nil, &OpError{Code: "TOO_LARGE", Message: "file exceeds 25 MiB sandbox upload cap"}
	}
	f, err := os.Open(uploadPath)
	if err != nil {
		return nil, err
	}
	raw, err := readUpload(ctx, f)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	up, err := r.upload(ctx, slot, filename, raw)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"path":       relSlash,
		"filename":   filename,
		"bytes":      len(raw),
		"attached":   true,
		"transcoded": transcoded,
		"upload":     up,
	}, nil
}

func sanitizeArtifactFilename(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	base := filepath.Base(s)
	base = strings.TrimSpace(strings.Trim(base, `"'`))
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	// Replace characters invalid in Windows filenames.
	repl := strings.NewReplacer("<", "_", ">", "_", ":", "_", "\"", "_", "|", "_", "?", "_", "*", "_")
	base = strings.TrimSpace(repl.Replace(base))
	if base == "" || base == "." || base == ".." {
		return ""
	}
	return base
}

func isRetryableArtifactError(err error) bool {
	if err == nil {
		return false
	}
	return rpcCode(err) == "ARTIFACT_HTTP_ERROR"
}

func (r *Runner) opSaveFromSandbox(ctx context.Context, slot, mode string, shellSess *ShellSession, destRel, urlArg, nameArg string, overwrite bool) (map[string]any, error) {
	rawDest := strings.TrimSpace(destRel)
	if rawDest == "" {
		return nil, &OpError{Code: "INVALID_PATH", Message: "destination path is required"}
	}
	endsWithSep := strings.HasSuffix(rawDest, "/") || strings.HasSuffix(rawDest, `\`) || rawDest == "."

	abs, relSlash, err := r.resolveTransferPath(mode, shellSess, rawDest, false)
	if err != nil {
		return nil, err
	}
	isDirDest := endsWithSep
	if !isDirDest {
		if st, statErr := os.Stat(abs); statErr == nil && st.IsDir() {
			isDirDest = true
		}
	}

	trimmedName := strings.TrimSpace(nameArg)
	preferredName := ""
	if trimmedName == "" && !isDirDest {
		preferredName = filepath.Base(abs)
	}

	if !isDirDest && !overwrite {
		if _, statErr := os.Stat(abs); statErr == nil {
			return nil, &OpError{Code: "TARGET_EXISTS", Message: fmt.Sprintf("%q already exists (set overwrite:true)", relSlash)}
		}
	}

	callParams := map[string]any{
		"slot": slot,
		"url":  strings.TrimSpace(urlArg),
		"name": trimmedName,
	}
	if preferredName != "" {
		callParams["preferredName"] = preferredName
	}

	var rawRes json.RawMessage
	for attempt := 0; attempt < 2; attempt++ {
		rawRes, err = r.callWorker(ctx, "worker.fetchArtifact", callParams)
		if err == nil {
			break
		}
		if attempt == 0 && isRetryableArtifactError(err) {
			r.log("stderr", "worker.fetchArtifact: HTTP error; retrying once")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(600 * time.Millisecond):
			}
			continue
		}
		return nil, err
	}

	var fetched struct {
		Filename string `json:"filename"`
		Source   string `json:"source"`
		Base64   string `json:"base64"`
	}
	if err := json.Unmarshal(rawRes, &fetched); err != nil || fetched.Base64 == "" {
		return nil, &OpError{Code: "ARTIFACT_EMPTY", Message: "extension returned empty artifact"}
	}
	data, err := base64.StdEncoding.DecodeString(fetched.Base64)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSandboxDownload {
		return nil, &OpError{Code: "TOO_LARGE", Message: fmt.Sprintf("artifact exceeds %d MiB limit", MaxSandboxDownload>>20)}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if isDirDest {
		chosenName := sanitizeArtifactFilename(trimmedName)
		if chosenName == "" {
			chosenName = sanitizeArtifactFilename(fetched.Filename)
		}
		if chosenName == "" {
			chosenName = "artifact.bin"
		}
		joinedDest := filepath.Join(rawDest, chosenName)
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return nil, err
		}
		abs, relSlash, err = r.resolveTransferPath(mode, shellSess, joinedDest, false)
		if err != nil {
			return nil, err
		}
		if !overwrite {
			if _, statErr := os.Stat(abs); statErr == nil {
				return nil, &OpError{Code: "TARGET_EXISTS", Message: fmt.Sprintf("%q already exists (set overwrite:true)", relSlash)}
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, err
	}
	if r.ws != nil && r.ws.Checkpoint != nil {
		r.ws.Checkpoint.RecordBeforeWrite(abs, relSlash)
	}
	bak := r.ws.backupBeforeWrite(abs, relSlash)
	if err := writeAtomicContext(ctx, abs, data); err != nil {
		return nil, err
	}
	// Only publish a local artifact reference after resolving the final path.
	if mode == "ssh" && r.ws != nil {
		if rel, err := filepath.Rel(r.ws.Root, abs); err == nil && filepath.IsLocal(rel) {
			if _, canonical, err := r.ws.Resolve(rel, true); err == nil {
				relSlash = canonical
			}
		}
	}
	return map[string]any{
		"destPath": relSlash,
		"sha256":   fmt.Sprintf("%x", sha256.Sum256(data)),
		"bytes":    len(data),
		"source":   fetched.Source,
		"filename": fetched.Filename,
		"backup":   bak,
	}, nil
}

// DetectUploadMimeType resolves an accurate MIME type for uploaded host attachments,
// including audio/code/text formats that Windows registry or http.DetectContentType
// otherwise misclassify as application/octet-stream (notably .flac).
func DetectUploadMimeType(filename string, raw []byte) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".flac":
		return "audio/flac"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".opus":
		return "audio/opus"
	case ".aif", ".aiff":
		return "audio/aiff"
	case ".webm":
		return "video/webm"
	case ".mp4":
		return "video/mp4"
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "text/yaml; charset=utf-8"
	case ".csv":
		return "text/csv; charset=utf-8"
	case ".py", ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".rs", ".c", ".h", ".cpp", ".hpp", ".java", ".sh", ".ps1", ".sql", ".toml", ".ini", ".txt", ".log":
		return "text/plain; charset=utf-8"
	}
	if mt := mime.TypeByExtension(ext); mt != "" {
		return mt
	}
	if bytes.IndexByte(raw, 0) < 0 && utf8.Valid(raw) {
		return "text/plain; charset=utf-8"
	}
	return http.DetectContentType(raw)
}

func formatOpLogLine(op string, opRes OpResult) string {
	if op == "sh" {
		exitCode := 0
		hasExit := false
		if opRes.Data != nil {
			switch v := opRes.Data["exitCode"].(type) {
			case int:
				exitCode = v
				hasExit = true
			case float64:
				exitCode = int(v)
				hasExit = true
			}
		}
		if !opRes.OK {
			if hasExit {
				return fmt.Sprintf("op=%s ok=false exit=%d err=%s", op, exitCode, opRes.ErrorCode)
			}
			return fmt.Sprintf("op=%s ok=false err=%s", op, opRes.ErrorCode)
		}
		if hasExit && exitCode != 0 {
			return fmt.Sprintf("op=%s ok=false exit=%d err=EXIT_NONZERO", op, exitCode)
		}
		return fmt.Sprintf("op=%s ok=true exit=0", op)
	}
	return fmt.Sprintf("op=%s ok=%v err=%s", op, opRes.OK, opRes.ErrorCode)
}
