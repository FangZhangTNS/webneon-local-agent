package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

func requiresWorkerReview(code string) bool {
	switch code {
	case "OP_INTERRUPTED", "OP_RECEIPT_UNKNOWN", "JOB_STATE_UNKNOWN", "GEMINI_CAPTCHA", "SUBMIT_UNKNOWN", "UPLOAD_UNKNOWN", "SLOT_CHANGED", "CONVERSATION_CHANGED",
		"EDITOR_DRAFT_RETAINED", "EDITOR_CHANGED", "INJECT_INCOMPLETE",
		"AUTH_USER_MISMATCH", "TAB_WINDOW_MISMATCH", "WORKER_PAGE_CHANGED", "EXT_PROFILE_CHANGED",
		"WORKER_WINDOW_VISIBLE", "WORKER_WINDOW_DETACHED", "WORKER_RESET_TIMEOUT", "WORKER_RESET_PENDING",
		"WORKER_STATE_UNAVAILABLE", "CLEANUP_UNVERIFIED":
		return true
	}
	return false
}

func retainWorker(err error) bool {
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if requiresWorkerReview(bridgeErrorCode(cause)) {
			return true
		}
	}
	return false
}

// Close only the generation opened by this run, on its original profile.
type bridgeWorker struct {
	accountExtBridge
	jobs          *bridgeJobManager
	jobID         string
	maxConcurrent int
	ephemeral     bool
	activeSlots   func() []string
	opened        atomic.Bool
	generation    atomic.Int64
}

func (b *bridgeWorker) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := bridgeContextErr(ctx); err != nil {
		return nil, err
	}
	if generation := b.generation.Load(); method == "worker.inspect" && generation != 0 {
		p, ok := params.(map[string]any)
		if !ok || !b.opened.Load() {
			return nil, &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "worker no longer available"}
		}
		params = map[string]any{"slot": p["slot"], "generation": generation}
	}
	if method == "worker.open" && (b.maxConcurrent > 0 || b.activeSlots != nil || b.ephemeral) {
		if p, ok := params.(map[string]any); ok {
			cloned := make(map[string]any, len(p)+3)
			for k, v := range p {
				cloned[k] = v
			}
			if b.maxConcurrent > 0 {
				cloned["maxConcurrentPerAccount"] = b.maxConcurrent
			}
			if b.ephemeral {
				cloned["ephemeral"] = true
			}
			if b.activeSlots != nil {
				cloned["activeSlots"] = b.activeSlots()
			}
			params = cloned
		}
	}
	raw, err := b.accountExtBridge.Call(ctx, method, params)
	if err == nil && method == "worker.open" {
		var binding struct {
			Generation int64 `json:"generation"`
			TabID      int   `json:"tabId"`
			WindowID   int   `json:"windowId"`
		}
		if json.Unmarshal(raw, &binding) == nil {
			b.generation.Store(binding.Generation)
			b.opened.Store(true)
			b.jobs.updateBinding(b.jobID, binding.Generation, binding.TabID, binding.WindowID)
		}
	} else if method == "worker.close" {
		b.opened.Store(false)
	}
	return raw, err
}

func (b *bridgeWorker) close(ctx context.Context, slot string, recycle bool) {
	if !b.opened.Load() {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	p := map[string]any{"slot": slot, "recycle": recycle}
	if generation := b.generation.Load(); generation != 0 {
		p["generation"] = generation
	}
	raw, err := b.Call(cleanup, "worker.close", p)
	var receipt struct{ Closed bool }
	if err == nil && (json.Unmarshal(raw, &receipt) != nil || !receipt.Closed) {
		err = errors.New("CLEANUP_UNVERIFIED: worker release not confirmed")
	}
	if err != nil && b.jobs != nil && b.jobID != "" {
		b.jobs.mu.Lock()
		defer b.jobs.mu.Unlock()
		if j := b.jobs.jobs[b.jobID]; j != nil && j.snap.Status == "running" {
			j.snap.CleanupStatus = "unknown"
			j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			b.jobs.recordLocked(j, "cleanup", map[string]any{"status": "unknown", "errorCode": bridgeErrorCode(err)})
		}
	}
}

// BridgeFailure is shared by synchronous error envelopes and terminal job snapshots.
type BridgeFailure struct {
	ReviewRequired   bool   `json:"reviewRequired,omitempty"`
	ErrorCode        string `json:"errorCode,omitempty"`
	Error            string `json:"error,omitempty"`
	CauseCode        string `json:"causeCode,omitempty"`
	Stage            string `json:"stage,omitempty"`
	Retryable        bool   `json:"retryable"`
	MayHaveSubmitted bool   `json:"mayHaveSubmitted"`
}

// Convert the wall-clock cutoff once, before admission, retaining the monotonic clock for all waits.
func bridgeDeadline(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	now := time.Now()
	return now.Add(time.UnixMilli(ms).Sub(now))
}

func bridgeContext(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(parent)
	}
	return context.WithDeadline(parent, deadline)
}

func bridgeContextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
		return context.DeadlineExceeded
	}
	return nil
}

func bridgeRunError(ctx context.Context, err error) error {
	if stop := bridgeContextErr(ctx); stop != nil {
		code := "REQUEST_CANCELED"
		if errors.Is(stop, context.DeadlineExceeded) {
			code = "DEADLINE_EXCEEDED"
		}
		message := stop.Error()
		if err == nil {
			err = stop
		} else if err.Error() != message {
			message += ": " + err.Error()
		}
		return protocol.NewDomainError(code, http.StatusRequestTimeout, false, "", message, err)
	}
	return err
}

func bridgeErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if de, ok := protocol.AsDomainError(err); ok && de.Code != "" && de.Code != "WGBRIDGE_FAILED" {
		return de.Code
	}
	var rpc *extbridge.RPCError
	if errors.As(err, &rpc) && rpc.Code != "" {
		return rpc.Code
	}
	var op *shellbridge.OpError
	if errors.As(err, &op) && op.Code != "" {
		return op.Code
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if code := bridgeMessageCode(cause.Error()); code != "" {
			return code
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "DEADLINE_EXCEEDED"
	}
	if errors.Is(err, context.Canceled) {
		return "REQUEST_CANCELED"
	}
	if _, code := classifyErr(err); code != "BAD_REQUEST" {
		return code
	}
	return "WGBRIDGE_FAILED"
}

// Older runners return CODE: message or CODE (filename): message instead of a typed error.
func bridgeMessageCode(msg string) string {
	msg = strings.TrimSpace(msg)
	for _, prefix := range []string{"WGBRIDGE_FAILED:", "worker.send:", "worker.poll:", "worker.open:", "worker.prepareNeon:"} {
		msg = strings.TrimSpace(strings.TrimPrefix(msg, prefix))
	}
	code, _, _ := strings.Cut(msg, ":")
	code, _, _ = strings.Cut(code, " (")
	if len(code) > 80 || !strings.Contains(code, "_") || code == "WGBRIDGE_FAILED" {
		return ""
	}
	for _, c := range code {
		if c != '_' && !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			return ""
		}
	}
	return code
}

func bridgeStage(phase string) string {
	switch phase {
	case "", "starting", "opening":
		return "PREPARE"
	case "executing_ops", "tool_start", "tool_complete", "tool_unknown":
		return "TOOL"
	case "observe", "first_reply", "waiting_webllm":
		return "GENERATE"
	case "submit_unknown":
		return "SUBMIT"
	case "attachments_ready":
		return "UPLOAD"
	case "done":
		return "FINISH"
	}
	return strings.ToUpper(phase)
}

func bridgeFailure(err error, phase string, res shellbridge.RunResult) BridgeFailure {
	if err == nil {
		return BridgeFailure{}
	}
	f := BridgeFailure{ErrorCode: bridgeErrorCode(err), Error: err.Error(), Stage: bridgeStage(phase), ReviewRequired: retainWorker(err)}
	f.CauseCode = f.ErrorCode
	if de, ok := protocol.AsDomainError(err); ok {
		f.Retryable = de.Retryable
	} else {
		f.Retryable = extbridge.IsRetryableRPCError(err)
	}
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(cause) {
		if code := bridgeErrorCode(cause); code != "WGBRIDGE_FAILED" {
			f.CauseCode = code
		}
	}
	var rpc *extbridge.RPCError
	if errors.As(err, &rpc) && (rpc.Code == "SUBMIT_UNKNOWN" || rpc.Code == "UPLOAD_UNKNOWN") {
		if code := bridgeMessageCode(rpc.Message); code != "" {
			f.CauseCode = code
		}
	}
	switch code := f.ErrorCode; {
	case code == "SHELL_UNAVAILABLE", code == "WORKER_BUSY", code == "NO_TEXTBOX", code == "MODE_SWITCHER_MISSING", code == "NOT_NEON_TASK_MODE", code == "TASK_NOT_READY", code == "GEMINI_NOTICE_PENDING", code == "WORKER_SCRIPT_LOAD_FAILED":
		f.Stage = "PREPARE"
	case strings.HasPrefix(code, "INJECT_"), strings.HasPrefix(code, "EDITOR_"):
		f.Stage = "INJECT"
	case strings.HasPrefix(code, "ATTACHMENT_"), strings.HasPrefix(code, "UPLOAD_"), strings.Contains(f.Error, "ATTACHMENT_UPLOAD_FAILED"):
		f.Stage = "UPLOAD"
	case code == "SUBMIT_UNKNOWN", strings.HasPrefix(code, "SEND_"):
		f.Stage = "SUBMIT"
	case code == "EMPTY_REPLY":
		f.Stage = "EXTRACT"
	case code == "WEBLLM_TIMEOUT":
		f.Stage = "GENERATE"
	}
	f.MayHaveSubmitted = res.OpsExecuted > 0 || res.Turns > 1 || res.LastReply != "" || res.ConvID != "" ||
		f.Stage == "GENERATE" || f.Stage == "EXTRACT" || f.Stage == "TOOL" || f.Stage == "ACK" ||
		f.Stage == "RUNNING_PROVIDER" || f.Stage == "FINISH" || (f.Stage == "SUBMIT" && (f.ErrorCode == "DEADLINE_EXCEEDED" || f.ErrorCode == "REQUEST_CANCELED")) ||
		f.ErrorCode == "SUBMIT_UNKNOWN" || f.ErrorCode == "SEND_NOT_SUBMITTED" || f.CauseCode == "SUBMIT_UNKNOWN" || (rpc != nil && rpc.Code == "SUBMIT_UNKNOWN")
	if f.ErrorCode == "OP_INTERRUPTED" || f.ErrorCode == "OP_RECEIPT_UNKNOWN" || f.CauseCode == "OP_INTERRUPTED" || f.CauseCode == "OP_RECEIPT_UNKNOWN" {
		f.MayHaveSubmitted = true
	}
	if f.MayHaveSubmitted || f.ReviewRequired {
		f.Retryable = false
	}
	return f
}

func writeBridgeFailure(w http.ResponseWriter, err error, snap BridgeJobSnapshot) {
	status, code := classifyErr(err)
	if code == "BAD_REQUEST" {
		status = http.StatusBadGateway
		switch snap.ErrorCode {
		case "EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "EXT_BRIDGE_UNAVAILABLE":
			status = http.StatusServiceUnavailable
		case "INVALID_METHOD", "INVALID_ARGS", "EMPTY_PROMPT":
			status = http.StatusBadRequest
		case "EXT_TIMEOUT", "WEBLLM_TIMEOUT":
			status = http.StatusGatewayTimeout
		case "DEADLINE_EXCEEDED", "REQUEST_CANCELED":
			status = http.StatusRequestTimeout
		}
	}
	writeJSON(w, status, protocol.APIEnvelope{Error: &protocol.APIError{Code: snap.ErrorCode, Message: snap.Error}, Data: snap})
}

// Claim the key before dispatch. A compact SQLite receipt survives eviction and process loss;
// neither implies that the remote side failed to execute the request.
func (s *Server) claimBridgeJob(ctx context.Context, req bridgeRunRequest, snap BridgeJobSnapshot, cancel context.CancelFunc) (BridgeJobSnapshot, bool, error) {
	m := s.jobs
	store := m.store
	if store == nil {
		return snap, false, errors.New("request receipt store unavailable")
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	snap.RequestID, snap.DeadlineUnixMs, snap.BudgetMs = req.RequestID, req.DeadlineUnixMs, req.BudgetMs
	snap.Ephemeral, snap.Preset, snap.NonInteractive = req.Ephemeral, req.Preset, req.NonInteractive
	snap.Version, snap.Commit = s.buildVersion, s.buildCommit
	snap.BuildID, snap.ExtensionBuildID = version.SourceBuild, version.ExtensionBuild
	key, value := "", ""
	var err error
	if req.RequestID != "" {
		key = bridgeRequestKey(req.RequestID)
		value, err = store.BridgeReceipt(key)
		if err != nil {
			return snap, false, err
		}
	}
	// Previously admitted jobs remain observable after a change in the service environment.
	if value == "" {
		if err := checkPresetShell(req); err != nil {
			return snap, false, err
		}
	}
	// A duplicate after its original deadline may still read the receipt.
	hashCtx := ctx
	if value != "" && errors.Is(bridgeContextErr(ctx), context.DeadlineExceeded) {
		hashCtx = context.WithoutCancel(ctx)
	}
	_, savedDigest, _ := strings.Cut(value, ":")
	fingerprint, err := bridgeRequestFingerprint(hashCtx, req, savedDigest)
	if err != nil {
		return snap, false, err
	}
	snap.RequestDigest = fingerprint
	m.mu.Lock()
	defer m.mu.Unlock()
	if value == "" {
		if err := bridgeContextErr(ctx); err != nil {
			return snap, false, err
		}
		job, err := m.createLocked(ctx, snap, cancel, state.BridgeJobReceipt{Key: key, Digest: fingerprint, BudgetMs: req.BudgetMs, DeadlineMs: req.DeadlineUnixMs})
		if err == nil {
			return job, true, nil
		}
		if key == "" || !errors.Is(err, state.ErrJobConflict) {
			return snap, false, err
		}
		value, err = store.BridgeReceipt(key)
		if err != nil {
			return snap, false, err
		}
	}
	id, saved, _ := strings.Cut(value, ":")
	snap.ID = id
	j, readErr := m.lookupLocked(id)
	if readErr != nil && !errors.Is(readErr, state.ErrJobExpired) && !errors.Is(readErr, sql.ErrNoRows) {
		return snap, false, readErr
	}
	if !errors.Is(readErr, sql.ErrNoRows) && saved != fingerprint {
		return snap, false, protocol.NewDomainError("REQUEST_ID_CONFLICT", http.StatusConflict, false, "", "requestId already belongs to a different request", nil)
	}
	if errors.Is(readErr, state.ErrJobExpired) {
		return snap, false, protocol.NewDomainError("JOB_EXPIRED", http.StatusGone, false, "", "job data expired; do not resubmit", nil)
	}
	if j != nil {
		snap = m.snapshotLocked(j, time.Now(), false, false)
		if snap.Status != "unknown" {
			return snap, false, nil
		}
	}
	return snap, false, protocol.NewDomainError("JOB_STATE_UNKNOWN", http.StatusConflict, false, "", "job already accepted; outcome unavailable, do not resubmit", nil)
}
