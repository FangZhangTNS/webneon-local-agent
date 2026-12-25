package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

var ephemeralActorSeq atomic.Uint64

// DefaultBridgeJobTimeout bounds jobs that omit --budget/--deadline-unix-ms so a stalled run
// cannot stay running indefinitely without notifying callers. Override via WLA_DEFAULT_JOB_TIMEOUT_SEC (0 disables).
const DefaultBridgeJobTimeout = 20 * time.Minute

func defaultBridgeJobTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WLA_DEFAULT_JOB_TIMEOUT_SEC"))
	if raw == "" {
		return DefaultBridgeJobTimeout
	}
	sec, err := strconv.Atoi(raw)
	if err != nil {
		return DefaultBridgeJobTimeout
	}
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec) * time.Second
}

type bridgeRunRequest struct {
	BudgetMs        int64    `json:"budgetMs,omitempty"`
	Preset          string   `json:"preset,omitempty"`
	NonInteractive  bool     `json:"nonInteractive,omitempty"`
	Room            string   `json:"room"`
	Actor           string   `json:"actor"`
	Slot            string   `json:"slot"`
	Root            string   `json:"root"`
	Prompt          string   `json:"prompt"`
	Attachments     []string `json:"attachments,omitempty"`
	GeminiURL       string   `json:"geminiUrl,omitempty"`
	AccountID       string   `json:"accountId,omitempty"`
	Mode            string   `json:"mode,omitempty"` // "ssh" (default) | "sandbox"
	Provider        string   `json:"provider,omitempty"`
	Model           string   `json:"model,omitempty"`
	ReadOnly        bool     `json:"readOnly,omitempty"`
	RestrictRoot    bool     `json:"restrictRoot,omitempty"`
	TranscodeAudio  string   `json:"transcodeAudio,omitempty"`
	Clean           bool     `json:"clean,omitempty"`
	WithAgents      *bool    `json:"withAgents,omitempty"`
	Steer           bool     `json:"steer,omitempty"`
	Async           bool     `json:"async,omitempty"`
	RequestID       string   `json:"requestId,omitempty"`
	DeadlineUnixMs  int64    `json:"deadlineUnixMs,omitempty"`
	Ephemeral       bool     `json:"ephemeral,omitempty"`
	AllowConcurrent bool     `json:"allowConcurrent,omitempty"`
	SerialAccount   bool     `json:"serialAccount,omitempty"`
	ProbeLanes      int      `json:"probeLanes,omitempty"`
	WaitSlotSec     int      `json:"waitSlotSec,omitempty"`
	AllowDispatch   *bool    `json:"allowDispatch,omitempty"`
	MaxTurns        int      `json:"maxTurns,omitempty"`
	StepTimeoutSec  int      `json:"stepTimeoutSec,omitempty"`
	IdleTimeoutSec  int      `json:"idleTimeoutSec,omitempty"`
	OutReport       string   `json:"outReport,omitempty"`
	ResumedFrom     string   `json:"resumedFrom,omitempty"`

	bindings []shellbridge.AttachmentBinding

	// Only a verified parent receipt can supply a resume binding.
	resumeProfileID string
	resumeAuthUser  *int
	resumeConvID    string
}

// handleWGRun executes a Go-native WebLLM SSH-Bridge session (or outbound provider run)
// directly over the Chrome MV3 extension bridge or configured llm.Provider.
// Supports `ephemeral: true`, `async: true`, `readOnly: true`, `attachments`, and `provider`/`model`.
func (s *Server) handleWGRun(w http.ResponseWriter, r *http.Request) {
	var wire struct {
		bridgeRunRequest
		Attachments json.RawMessage `json:"attachments"`
	}
	if !readPost(w, r, &wire, 4<<20) {
		return
	}
	// Only handleBridgeJobResume can establish a parent after validating its receipt.
	if wire.ResumedFrom != "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "resumedFrom is reserved for jobs resume; a new preset cannot inherit a URL or slot")
		return
	}
	if err := wire.decodeAttachments(wire.Attachments); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", err.Error())
		return
	}
	s.executeBridgeRunRequest(w, r, wire.bridgeRunRequest)
}

func (s *Server) executeBridgeRunRequest(w http.ResponseWriter, r *http.Request, req bridgeRunRequest) {
	if err := applyBridgeOptions(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", err.Error())
		return
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	if req.RequestID != "" && len(req.Attachments) > 0 && req.bindings == nil {
		req.bindings = make([]shellbridge.AttachmentBinding, len(req.Attachments))
	}
	if req.RequestID != "" && (!req.Async || len(req.RequestID) > 256 || strings.ContainsAny(req.RequestID, "\r\n\x00")) {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "requestId requires async and must be a single line of at most 256 bytes")
		return
	}
	if req.DeadlineUnixMs < 0 || req.DeadlineUnixMs > time.Now().Add(time.Duration(1<<63-1)).UnixMilli() {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "deadlineUnixMs is out of range")
		return
	}
	deadline := bridgeDeadline(req.DeadlineUnixMs)
	runDeadline := deadline
	if runDeadline.IsZero() {
		if fallback := defaultBridgeJobTimeout(); fallback > 0 {
			runDeadline = time.Now().Add(fallback)
		}
	}
	parent := r.Context()
	if req.Async {
		parent = s.httpCtx
		if parent == nil {
			parent = context.Background()
		}
	}
	if req.NonInteractive {
		parent = approval.WithNonInteractive(parent)
	}
	ctx, cancel := bridgeContext(parent, runDeadline)
	handedOff := false
	defer func() {
		if !handedOff {
			cancel()
		}
	}()
	reject := func(err error, jobID string) {
		failure := bridgeFailure(err, "queued", shellbridge.RunResult{})
		if failure.ErrorCode == "JOB_STATE_UNKNOWN" {
			failure.MayHaveSubmitted = true
		}
		writeBridgeFailure(w, err, BridgeJobSnapshot{ID: jobID, RequestID: req.RequestID, DeadlineUnixMs: req.DeadlineUnixMs, BridgeFailure: failure})
	}
	if req.RequestID == "" {
		if err := bridgeContextErr(ctx); err != nil {
			reject(err, "")
			return
		}
	}
	room := strings.TrimSpace(req.Room)
	if room == "" {
		room = protocol.DefaultTaskID
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "web-gemini"
	}
	slot := strings.TrimSpace(req.Slot)
	steer := req.Steer
	if req.Ephemeral {
		seq := ephemeralActorSeq.Add(1)
		actor = fmt.Sprintf("%s-eph-%d-%d", actor, time.Now().UnixNano(), seq)
		if slot == "" {
			slot = room + ":" + actor
		}
		if strings.TrimSpace(req.ResumedFrom) == "" {
			steer = false
		}
	}

	root := strings.TrimSpace(req.Root)
	if root == "" {
		root, _ = os.Getwd()
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "prompt is required")
		return
	}
	ws, err := shellbridge.NewWorkspace(root)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ROOT", err.Error())
		return
	}

	providerID := strings.TrimSpace(req.Provider)
	useProvider := providerID != "" && !strings.EqualFold(providerID, protocol.BackendWebLLM)
	if !useProvider {
		if err := shellbridge.ValidateUploadNames(req.Attachments, req.TranscodeAudio); err != nil {
			writeErr(w, http.StatusBadRequest, "UPLOAD_DUPLICATE", err.Error())
			return
		}
	}
	if useProvider {
		providerID = strings.TrimPrefix(strings.TrimPrefix(providerID, "provider:"), "PROVIDER:")
	}

	var providerCfg llm.ProviderConfig
	var llmProvider llm.Provider
	if useProvider {
		if s.llmStore == nil {
			writeErr(w, http.StatusServiceUnavailable, "PROVIDER_STORE_UNAVAILABLE", "provider store unavailable")
			return
		}
		p, cfg, pErr := s.llmStore.Resolve(providerID)
		if pErr != nil {
			writeErr(w, http.StatusBadRequest, "PROVIDER_RESOLVE_FAILED", pErr.Error())
			return
		}
		providerCfg = cfg
		llmProvider = p
	}

	if slot == "" && s.direct != nil {
		slot = strings.TrimSpace(s.direct.ResolveWorkerSlot(room, actor))
	}
	if slot == "" {
		slot = room + ":" + actor
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "ssh"
	}

	if req.ProbeLanes != 0 && ((req.ProbeLanes != 2 && req.ProbeLanes != 4) || !req.Async || !req.Ephemeral || !req.ReadOnly || !req.RestrictRoot || !req.Clean || mode != "sandbox" || req.AccountID == "" || req.GeminiURL != "" || useProvider || !strings.HasPrefix(req.RequestID, "probe-") || req.RequestID != slot || deadline.IsZero()) {
		writeErr(w, http.StatusBadRequest, "INVALID_PROBE", "probe lanes require an isolated read-only synthetic job")
		return
	}
	var waitUntil time.Time
	if req.WaitSlotSec > 0 {
		waitUntil = time.Now().Add(time.Duration(req.WaitSlotSec) * time.Second)
	}
	waitForSlot := func() error {
		if useProvider || (req.AllowConcurrent && !req.SerialAccount) || (strings.TrimSpace(req.GeminiURL) != "" && strings.TrimSpace(req.ResumedFrom) == "") {
			return bridgeContextErr(ctx)
		}
		busyMsg := s.checkAccountConcurrencyConflictWithMode(strings.TrimSpace(req.AccountID), room, actor, req.SerialAccount)
		if busyMsg != "" && req.WaitSlotSec > 0 {
			for busyMsg != "" && time.Now().Before(waitUntil) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(min(time.Second, time.Until(waitUntil))):
				}
				busyMsg = s.checkAccountConcurrencyConflictWithMode(strings.TrimSpace(req.AccountID), room, actor, req.SerialAccount)
			}
		}
		if busyMsg != "" {
			return protocol.NewDomainError("ACCOUNT_BUSY", http.StatusConflict, true, "", busyMsg, nil)
		}
		return bridgeContextErr(ctx)
	}

	writeReport := func(res *shellbridge.RunResult, body string) {
		if bridgeContextErr(ctx) != nil || strings.TrimSpace(req.OutReport) == "" || strings.TrimSpace(body) == "" {
			return
		}
		res.Report = body
		abs, err := filepath.Abs(req.OutReport)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(abs), 0o755)
		}
		if err == nil {
			err = bridgeContextErr(ctx)
		}
		if err == nil {
			err = atomicWriteFile(abs, []byte(body))
		}
		if err != nil {
			res.ReportError = "REPORT_WRITE_FAILED"
		}
	}
	writePartialReport := func(jobID, convID, convURL string, failure BridgeFailure, res *shellbridge.RunResult) {
		errCode, errMsg := failure.ErrorCode, failure.Error
		if bridgeContextErr(ctx) != nil || strings.TrimSpace(req.OutReport) == "" {
			return
		}
		var b strings.Builder
		b.WriteString("<!-- wla-report status: partial -->\n")
		b.WriteString("# Partial Run Report (`status: partial`)\n\n")
		if jobID != "" {
			fmt.Fprintf(&b, "- **Job ID**: `%s`\n", jobID)
		}
		fmt.Fprintf(&b, "- **Session**: `%s:%s`\n", room, actor)
		if convID != "" {
			fmt.Fprintf(&b, "- **Conv ID**: `%s`\n", convID)
		}
		if convURL != "" {
			fmt.Fprintf(&b, "- **Conv URL**: %s\n", convURL)
		}
		fmt.Fprintf(&b, "- **Turns Completed**: %d (ops=%d)\n", res.Turns, res.OpsExecuted)
		if errCode != "" || errMsg != "" {
			fmt.Fprintf(&b, "- **Stopped With**: `[%s]` %s\n", errCode, strings.TrimSpace(errMsg))
		}
		if jobID != "" && !failure.ReviewRequired && (convID != "" || convURL != "") {
			fmt.Fprintf(&b, "- **Resume Command**: `wla jobs resume %s`\n", jobID)
		}
		if last := strings.TrimSpace(res.LastReply); last != "" {
			b.WriteString("\n## Last Assistant Output\n\n")
			b.WriteString(last)
			b.WriteString("\n")
		}
		if len(res.Steps) > 0 {
			fmt.Fprintf(&b, "\n## Executed Steps (%d)\n\n", len(res.Steps))
			for i, st := range res.Steps {
				label := strings.TrimSpace(st.Op)
				if label == "" {
					label = st.Kind
				}
				status := "ok"
				if !st.OK {
					status = fmt.Sprintf("fail(exit=%d)", st.ExitCode)
				}
				cmdInline := flattenSingleLine(st.Command, 140)
				fmt.Fprintf(&b, "- `#%d` **[%s]** `%s` (%s, %dms, %dB)\n", i, label, cmdInline, status, st.ElapsedMs, len(st.Output))
			}
		}
		writeReport(res, b.String())
	}

	operationRecorder := func(jobID string) func(int, int, string, string, string) error {
		if jobID == "" {
			return nil
		}
		return func(turn, index int, op, digest, status string) error {
			return s.jobs.RecordOperation(jobID, turn, index, op, digest, status)
		}
	}
	runProviderTurn := func(
		ctx context.Context,
		jobID string,
		workerKind string,
		logLine func(stream, line string),
		onPhase func(turn int, phase, detail string),
		onStep func(st protocol.DirectStep),
	) (shellbridge.RunResult, error) {
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = strings.TrimSpace(providerCfg.DefaultModel)
		}
		sessionKey := state.DirectKey(room, actor)
		workerID := s.workers.Register(ActiveWorkerInfo{
			Kind:       workerKind,
			JobID:      jobID,
			SessionKey: sessionKey,
			Room:       room,
			Actor:      actor,
			Slot:       slot,
			AccountID:  "provider:" + providerCfg.ID,
			Mode:       mode,
			Phase:      "running_provider",
			Detail:     nonEmptyStr(model, providerCfg.ID),
		})
		defer s.workers.Unregister(workerID)
		if onPhase != nil {
			onPhase(1, "running_provider", nonEmptyStr(model, providerCfg.ID))
		}

		promptText, images, err := providerAttachments(ctx, req.Prompt, req.Attachments, req.bindings)
		if err != nil {
			return shellbridge.RunResult{}, err
		}
		var systemPrompt string
		var extraMCP []shellbridge.DynamicMCPTool
		inject := state.ContextInjectOptions{
			Preset:       req.Preset,
			WithAgents:   req.WithAgents,
			DataDir:      s.paths.ConfigDir,
			WorkspaceDir: ws.Root,
			Room:         room,
			Actor:        actor,
			Backend:      "provider:" + providerCfg.ID,
			CWD:          ws.Root,
			BridgeMode:   mode,
			ReadOnly:     req.ReadOnly,
		}
		if !req.Clean && (req.Preset == "" || req.Preset == "shell") {
			var servers []string
			if req.Preset == "" {
				servers = s.activeMCPServerNames(ws.Root)
				extraMCP = s.discoverDynamicMCPTools(ctx, ws.Root)
			}
			systemPrompt = state.BuildProviderSystemPrompt(inject, servers).Text
		} else if req.WithAgents != nil && *req.WithAgents {
			systemPrompt = state.BuildAgentRules(inject).Text
		}

		var shellSess *shellbridge.ShellSession
		if err := bridgeContextErr(ctx); err != nil {
			return shellbridge.RunResult{}, err
		}
		if mode == "ssh" && s.direct != nil {
			if sh, shErr := s.direct.EnsureShell(room, actor, ws.Root); shErr == nil {
				shellSess = sh
			}
		}

		if err := bridgeContextErr(ctx); err != nil {
			return shellbridge.RunResult{}, err
		}

		pr := shellbridge.NewProviderRunner(ws, s.buildWGRunHooks(ws.Root, logLine, req.WithAgents))
		res, runErr := pr.Run(ctx, shellbridge.ProviderRunConfig{
			StepTimeout:    time.Duration(req.StepTimeoutSec) * time.Second,
			IdleTimeout:    time.Duration(req.IdleTimeoutSec) * time.Second,
			RestrictRoot:   req.RestrictRoot,
			Provider:       llmProvider,
			Model:          model,
			Room:           room,
			Actor:          actor,
			Root:           ws.Root,
			SystemPrompt:   systemPrompt,
			Preset:         req.Preset,
			NonInteractive: req.NonInteractive,
			OnOperation:    s.workers.trackOperations(workerID, operationRecorder(jobID)),
			Prompt:         promptText,
			Images:         images,
			ExtraMCPTools:  extraMCP,
			Mode:           mode,
			ReadOnly:       req.ReadOnly,
			AllowSubagent:  req.Preset == "" && !req.NonInteractive,
			MaxTurns:       req.MaxTurns,
			Shell:          shellSess,
			OnStep: func(st shellbridge.BridgeStepEvent) {
				if st.Kind == "reply" {
					return
				}
				ds := protocol.DirectStep{
					Status:    st.Status,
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
				s.workers.RecordStep(workerID, formatStepLogSummary(ds))
				if onStep != nil {
					onStep(ds)
				}
			},
		})
		if runErr != nil {
			return res, runErr
		}
		if strings.TrimSpace(res.Summary) == "" && strings.TrimSpace(res.LastReply) == "" {
			return res, fmt.Errorf("EMPTY_REPLY: provider returned an empty 0-byte response")
		}
		return res, nil
	}

	execute := func(snap *BridgeJobSnapshot) (res shellbridge.RunResult, runErr error) {
		jobID := snap.ID
		defer func() {
			runErr = bridgeRunError(ctx, runErr)
			snap.BridgeFailure = bridgeFailure(runErr, snap.Phase, res)
			if runErr != nil {
				writePartialReport(jobID, nonEmptyStr(res.ConvID, snap.ConvID), snap.ConvURL, snap.BridgeFailure, &res)
			} else {
				writeReport(&res, res.Summary+"\n")
				if res.ReportError != "" {
					runErr = errors.New("REPORT_WRITE_FAILED: export report.md with jobs artifacts")
					snap.BridgeFailure = bridgeFailure(runErr, "done", res)
				}
			}
		}()
		if err := bridgeContextErr(ctx); err != nil {
			return res, err
		}
		if err := waitForSlot(); err != nil {
			return res, err
		}
		if req.Ephemeral {
			defer func() {
				_, _ = s.archiveDirectSessionWithOpts(room, actor, "ephemeral auto-archive", false)
			}()
		}
		logFn := func(stream, line string) { s.jobs.AppendLog(jobID, stream, line) }
		phaseFn := func(turn int, phase, detail string) {
			if phase != "cleanup" {
				snap.Turn, snap.Phase, snap.Detail = turn, phase, flattenSingleLine(detail, 120)
			}
			s.jobs.UpdatePhase(jobID, turn, phase, detail)
		}
		stepFn := func(st protocol.DirectStep) { s.jobs.AppendStep(jobID, st) }
		kind := "bridge"
		if useProvider {
			kind = "provider"
		}
		if req.Async {
			kind += "_async"
		}
		phaseFn(0, "prepare", "")
		if useProvider {
			return runProviderTurn(ctx, jobID, kind, logFn, phaseFn, stepFn)
		}
		return s.orchestrator().RunManagedBridgeTurn(ctx, ManagedBridgeTurnOptions{
			Preset: req.Preset, NonInteractive: req.NonInteractive, OnOperation: operationRecorder(jobID),
			Room:              room,
			Actor:             actor,
			Slot:              slot,
			JobID:             jobID,
			WorkerKind:        kind,
			Ephemeral:         req.Ephemeral,
			Workspace:         ws,
			Prompt:            req.Prompt,
			Attachments:       req.Attachments,
			Bindings:          req.bindings,
			ExplicitGeminiURL: strings.TrimSpace(req.GeminiURL),
			ResumeProfileID:   req.resumeProfileID,
			ProbeLanes:        req.ProbeLanes,
			AllowConcurrent:   req.AllowConcurrent,
			WaitUntil:         waitUntil,
			AccountID:         strings.TrimSpace(req.AccountID),
			Mode:              mode,
			ReadOnly:          req.ReadOnly,
			RestrictRoot:      req.RestrictRoot,
			TranscodeAudio:    strings.TrimSpace(req.TranscodeAudio),
			Clean:             req.Clean,
			WithAgents:        req.WithAgents,
			Steer:             steer,
			AllowDispatch:     false,
			AllowNatural:      true,
			MaxTurns:          req.MaxTurns,
			StepTimeoutSec:    req.StepTimeoutSec,
			IdleTimeoutSec:    req.IdleTimeoutSec,
			LogLine:           logFn,
			OnPhase:           phaseFn,
			OnStep:            stepFn,
			OnAccount: func(accountID, profileID string, authUser int, hasAuthUser bool) {
				snap.AccountID, snap.ProfileID = accountID, profileID
				snap.AuthUser, snap.HasAuthUser = authUserPtr(authUser, hasAuthUser), hasAuthUser
				s.jobs.UpdateAccount(jobID, accountID, profileID, authUser, hasAuthUser)
			},
			OnConvID: func(convID, convURL string) {
				snap.ConvID, snap.ConvURL = convID, convURL
				s.jobs.UpdateConv(jobID, convID, convURL)
			},
		})
	}
	snap := BridgeJobSnapshot{
		Preset: req.Preset, NonInteractive: req.NonInteractive,
		RequestID: req.RequestID, DeadlineUnixMs: req.DeadlineUnixMs, Phase: "queued",
		Room: room, Actor: actor, Slot: slot, Mode: mode, Root: ws.Root,
		Ephemeral: req.Ephemeral, ReadOnly: req.ReadOnly, RestrictRoot: req.RestrictRoot, Provider: providerID, Model: req.Model,
		OutReport: strings.TrimSpace(req.OutReport), MaxTurns: req.MaxTurns, Clean: req.Clean,
		WithAgents:     req.WithAgents,
		StepTimeoutSec: req.StepTimeoutSec, IdleTimeoutSec: req.IdleTimeoutSec,
		ResumedFrom: strings.TrimSpace(req.ResumedFrom), ConvURL: strings.TrimSpace(req.GeminiURL),
	}
	if snap.ResumedFrom != "" {
		// Persist identity before queueing: the extension can be offline before OnAccount.
		snap.AccountID, snap.ProfileID = req.AccountID, req.resumeProfileID
		snap.AuthUser, snap.HasAuthUser, snap.ConvID = req.resumeAuthUser, true, req.resumeConvID
	}
	if req.Async || s.jobs != nil && s.jobs.store != nil {
		snap.Prompt = req.Prompt
		job, created, claimErr := s.claimBridgeJob(ctx, req, snap, cancel)
		if claimErr != nil {
			if _, ok := protocol.AsDomainError(claimErr); !ok && !errors.Is(claimErr, context.DeadlineExceeded) && !errors.Is(claimErr, context.Canceled) {
				claimErr = protocol.NewDomainError("REQUEST_STORE_FAILED", http.StatusServiceUnavailable, false, "", "unable to reserve request ID", claimErr)
			}
			reject(claimErr, job.ID)
			return
		}
		if !req.Async {
			if !created {
				reject(errors.New("JOB_STATE_UNKNOWN: conflicting synchronous reservation"), job.ID)
				return
			}
			defer func() {
				if rec := recover(); rec != nil {
					s.jobs.finish(job.ID, nil, BridgeFailure{ErrorCode: "INTERNAL_PANIC", Error: "interrupted synchronous execution", ReviewRequired: true}, false)
					panic(rec)
				}
			}()
			res, runErr := execute(&job)
			s.jobs.UpdateConv(job.ID, res.ConvID, "")
			s.jobs.finish(job.ID, &res, job.BridgeFailure, errors.Is(runErr, context.Canceled))
			final, ok := s.jobs.Get(job.ID, false)
			if !ok || final.Status == "unknown" {
				writeUnknownJob(w, job)
				return
			}
			if runErr != nil {
				writeBridgeFailure(w, runErr, final)
				return
			}
			if final.Status != "completed" {
				writeBridgeFailure(w, errors.New(final.Error), final)
				return
			}
			writeOK(w, res)
			return
		}
		if created {
			handedOff = true
			s.turnWG.Add(1)
			go func(job BridgeJobSnapshot) {
				defer s.turnWG.Done()
				defer cancel()
				defer func() {
					if rec := recover(); rec != nil {
						slog.Error("async bridge job panic recovered", "jobId", job.ID, "panic", rec, "stack", string(debug.Stack()))
						failure := bridgeFailure(fmt.Errorf("INTERNAL_PANIC: %v", rec), job.Phase, shellbridge.RunResult{})
						s.jobs.finish(job.ID, nil, failure, false)
					}
				}()
				res, runErr := execute(&job)
				s.jobs.UpdateConv(job.ID, res.ConvID, "")
				s.jobs.finish(job.ID, &res, job.BridgeFailure, errors.Is(runErr, context.Canceled))
			}(job)
		}
		writeJSON(w, http.StatusAccepted, protocol.APIEnvelope{OK: true, Data: job})
		return
	}
	res, err := execute(&snap)
	if err != nil {
		snap.LastPhase, snap.Status, snap.Result = snap.Phase, "failed", &res
		snap.OpsExecuted = res.OpsExecuted
		writeBridgeFailure(w, err, snap)
		return
	}
	writeOK(w, res)
}

func (s *Server) checkAccountConcurrencyConflict(explicitAccountID, room, actor string) string {
	return s.checkAccountConcurrencyConflictWithMode(explicitAccountID, room, actor, false)
}

func (s *Server) checkAccountConcurrencyConflictWithMode(explicitAccountID, room, actor string, serialAccount bool) string {
	if s.workers == nil {
		return ""
	}
	activeWorkers := s.workers.List()
	if len(activeWorkers) == 0 {
		return ""
	}
	pool := s.resolveAccountPool()
	if pool == nil {
		return ""
	}
	snap := s.accountPoolSnapshot()
	if len(snap.Accounts) == 0 {
		return ""
	}
	activeByAcct := make(map[string][]ActiveWorkerInfo)
	sessionKey := state.DirectKey(room, actor)
	for _, w := range activeWorkers {
		if w.AccountID == "" || strings.HasPrefix(w.AccountID, "provider:") {
			continue
		}
		if w.SessionKey == sessionKey {
			continue
		}
		activeByAcct[w.AccountID] = append(activeByAcct[w.AccountID], w)
	}
	if len(activeByAcct) == 0 {
		return ""
	}

	maxConc := snap.Policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if maxConc > protocol.MaxPoolConcurrentPerAccount {
		maxConc = protocol.MaxPoolConcurrentPerAccount
	}
	if serialAccount {
		maxConc = 1
	}

	br := s.resolveAccountExtBridge()
	hasProfileList := br != nil && len(br.Status().Profiles) > 0

	targetID := strings.TrimSpace(explicitAccountID)
	if targetID == "" {
		if snap.Policy.Strategy == protocol.PoolStrategyLeastBusy {
			// In least_busy mode, only conflict when EVERY healthy connected eligible paid account
			// has already reached maxConc AND no wakeable offline Pro profile can expand capacity.
			hasCapacityPaid := false
			for _, a := range snap.Accounts {
				if !a.Enabled || a.Status == protocol.AccountStatusDisabled || a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted || a.Status == protocol.AccountStatusNeedsLogin {
					continue
				}
				if snap.Policy.SkipFree && protocol.NormalizeAccountPlan(a.Plan) == protocol.AccountPlanFree {
					continue
				}
				if hasProfileList && !isProfileConnected(br, a.ProfileID) {
					continue
				}
				if len(activeByAcct[a.ID]) < maxConc {
					hasCapacityPaid = true
					break
				}
				if targetID == "" {
					targetID = a.ID
				}
			}
			if hasCapacityPaid {
				return ""
			}
			if len(s.wakeableOfflineProAccounts()) > 0 {
				return ""
			}
		} else {
			targetID = strings.TrimSpace(snap.Policy.ActiveAccountID)
			if targetID == "" {
				for _, a := range snap.Accounts {
					if a.Enabled && a.Status != protocol.AccountStatusDisabled && a.Status != protocol.AccountStatusCooldown && a.Status != protocol.AccountStatusExhausted && a.Status != protocol.AccountStatusNeedsLogin {
						if !snap.Policy.SkipFree || protocol.NormalizeAccountPlan(a.Plan) != protocol.AccountPlanFree {
							targetID = a.ID
							break
						}
					}
				}
			}
		}
	}
	if targetID == "" {
		return ""
	}
	busyList := activeByAcct[targetID]
	if len(busyList) < maxConc {
		return ""
	}
	first := busyList[0]
	var idleAlts []string
	for _, a := range snap.Accounts {
		if a.ID == targetID || !a.Enabled {
			continue
		}
		if a.Status == protocol.AccountStatusDisabled || a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted || a.Status == protocol.AccountStatusNeedsLogin {
			continue
		}
		if snap.Policy.SkipFree && !protocol.IsPaidAccountPlan(a.Plan) {
			continue
		}
		if hasProfileList && !isProfileConnected(br, a.ProfileID) {
			continue
		}
		if len(activeByAcct[a.ID]) < maxConc {
			idleAlts = append(idleAlts, a.ID)
		}
	}
	hint := "check `wla ps` or pass `--wait-slot 15m` to queue; `--allow-concurrent` cannot exceed policy maxConcurrentPerAccount"
	if len(idleAlts) > 0 {
		hint = fmt.Sprintf("for a new task check `--account %s`; %s", idleAlts[0], hint)
	}
	jobPart := ""
	if first.JobID != "" {
		jobPart = ", job=" + first.JobID
	}
	return fmt.Sprintf("account %s already has %d/%d active worker(s) (%s%s, session=%s); %s",
		targetID, len(busyList), maxConc, first.ID, jobPart, first.SessionKey, hint)
}

// handleBridgeJobResume resumes an interrupted/partial async job in its exact prior Gemini conversation URL.
func (s *Server) handleBridgeJobResume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID              string `json:"id"`
		Prompt          string `json:"prompt,omitempty"`
		Async           *bool  `json:"async,omitempty"`
		MaxTurns        int    `json:"maxTurns,omitempty"`
		OutReport       string `json:"outReport,omitempty"`
		AccountID       string `json:"accountId,omitempty"`
		AllowConcurrent bool   `json:"allowConcurrent,omitempty"`
		SerialAccount   bool   `json:"serialAccount,omitempty"`
		StepTimeoutSec  int    `json:"stepTimeoutSec,omitempty"`
		IdleTimeoutSec  int    `json:"idleTimeoutSec,omitempty"`
	}
	if !readPost(w, r, &req, 1<<20) {
		return
	}
	origID := strings.TrimSpace(req.ID)
	if origID == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id is required")
		return
	}
	orig, err := s.jobs.readSnapshot(origID, false)
	if err != nil {
		s.jobReadError(w, r, origID, err)
		return
	}
	if orig.ResultOmitted {
		writeErr(w, http.StatusConflict, "JOB_REVIEW_REQUIRED", "original workspace was not retained; cannot safely resume")
		return
	}
	if orig.Status == "running" {
		writeErr(w, http.StatusConflict, "JOB_STILL_RUNNING", fmt.Sprintf("job %s is still running; wait or cancel it before resuming", origID))
		return
	}
	if (orig.Status != "completed" && orig.Status != "failed" && orig.Status != "canceled") ||
		orig.CleanupStatus == "unknown" || orig.ReviewRequired || requiresWorkerReview(orig.ErrorCode) || requiresWorkerReview(orig.CauseCode) {
		writeErr(w, http.StatusConflict, "JOB_REVIEW_REQUIRED", "verify the previous action before starting another turn")
		return
	}
	convID := strings.TrimSpace(orig.ConvID)
	if convID == "" && orig.Result != nil {
		convID = strings.TrimSpace(orig.Result.ConvID)
	}
	convURL := strings.TrimSpace(orig.ConvURL)
	if convURL == "" && convID == "" {
		writeErr(w, http.StatusBadRequest, "NO_CONVERSATION_TO_RESUME", fmt.Sprintf("job %s has no recorded Gemini convId/convUrl to resume", origID))
		return
	}
	if strings.TrimSpace(orig.AccountID) == "" || strings.TrimSpace(orig.ProfileID) == "" || !orig.HasAuthUser || orig.AuthUser == nil ||
		*orig.AuthUser < 0 || *orig.AuthUser > protocol.MaxAuthUserSlot {
		writeErr(w, http.StatusConflict, "JOB_REVIEW_REQUIRED", "missing original account, profile or slot evidence")
		return
	}
	// Both /app and /u/0/app identify slot zero in existing receipts.
	if *orig.AuthUser == 0 {
		convURL = strings.Replace(convURL, "https://gemini.google.com/u/0/app/", "https://gemini.google.com/app/", 1)
	}
	if convID == "" {
		convID, _ = strings.CutPrefix(convURL, protocol.GeminiURLForAuthUser(*orig.AuthUser)+"/")
	}
	target := protocol.GeminiConvURL(*orig.AuthUser, convID)
	if convID == "" || strings.ContainsAny(convID, "/?#") || (convURL != "" && convURL != target) ||
		(orig.Result != nil && orig.Result.ConvID != "" && orig.Result.ConvID != convID) {
		writeErr(w, http.StatusConflict, "JOB_REVIEW_REQUIRED", "inconsistent conversation or slot evidence")
		return
	}

	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		prompt = "Continuing from the previous interrupted turn in this conversation: based on all prior findings and tool outputs above, please finish any remaining check and output the complete final report now."
	}
	asyncMode := true
	if req.Async != nil {
		asyncMode = *req.Async
	}
	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = orig.MaxTurns
	}
	if maxTurns <= 0 {
		maxTurns = 10
	}
	outReport := strings.TrimSpace(req.OutReport)
	if outReport == "" {
		outReport = orig.OutReport
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		accountID = orig.AccountID
	}
	if accountID != orig.AccountID {
		writeErr(w, http.StatusConflict, "ACCOUNT_MISMATCH", "resume requires the original account")
		return
	}
	a, ok := s.resolveAccountPool().Get(accountID)
	if !ok || nonEmptyStr(a.ProfileID, "default") != orig.ProfileID || a.AuthUser != *orig.AuthUser {
		writeErr(w, http.StatusConflict, "ACCOUNT_MISMATCH", "original profile or slot changed")
		return
	}
	stepTimeout := req.StepTimeoutSec
	if stepTimeout <= 0 {
		stepTimeout = orig.StepTimeoutSec
	}
	idleTimeout := req.IdleTimeoutSec
	if idleTimeout <= 0 {
		idleTimeout = orig.IdleTimeoutSec
	}

	s.executeBridgeRunRequest(w, r, bridgeRunRequest{
		Preset: orig.Preset, NonInteractive: orig.NonInteractive,
		Room:            orig.Room,
		Actor:           orig.Actor,
		Root:            orig.Root,
		Prompt:          prompt,
		GeminiURL:       target,
		AccountID:       accountID,
		resumeProfileID: orig.ProfileID,
		resumeAuthUser:  orig.AuthUser,
		resumeConvID:    convID,
		Mode:            orig.Mode,
		ReadOnly:        orig.ReadOnly,
		RestrictRoot:    orig.RestrictRoot,
		Clean:           orig.Clean,
		WithAgents:      orig.WithAgents,
		Steer:           true,
		Async:           asyncMode,
		Ephemeral:       orig.Ephemeral,
		AllowConcurrent: req.AllowConcurrent,
		SerialAccount:   req.SerialAccount,
		MaxTurns:        maxTurns,
		StepTimeoutSec:  stepTimeout,
		IdleTimeoutSec:  idleTimeout,
		OutReport:       outReport,
		ResumedFrom:     origID,
		DeadlineUnixMs:  orig.DeadlineUnixMs,
	})
}

func providerAttachments(ctx context.Context, prompt string, paths []string, bindings []shellbridge.AttachmentBinding) (string, []llm.ImageAttachment, error) {
	if len(bindings) != 0 && len(bindings) != len(paths) {
		return "", nil, fmt.Errorf("ATTACHMENT_CHANGED: attachment count differs from the accepted request")
	}
	if len(paths) == 0 {
		return prompt, nil, nil
	}
	var images []llm.ImageAttachment
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompt))
	added := 0
	total := 0
	for i, p := range paths {
		if err := bridgeContextErr(ctx); err != nil {
			return "", nil, err
		}
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		var binding shellbridge.AttachmentBinding
		if len(bindings) != 0 {
			binding = bindings[i]
		}
		raw, err := binding.Read(ctx, p)
		if err != nil {
			return "", nil, err
		}
		mimeType, err := shellbridge.ProviderAttachmentType(p, raw, total)
		if err != nil {
			return "", nil, err
		}
		if mimeType != "" {
			images = append(images, llm.ImageAttachment{Filename: filepath.Base(p), MimeType: mimeType, Base64: base64.StdEncoding.EncodeToString(raw)})
			continue
		}
		if added == 0 {
			b.WriteString("\n\n## Attached Context Files\n")
		}
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", filepath.Base(p), string(raw))
		added++
		total += len(raw)
	}
	return b.String(), images, nil
}
