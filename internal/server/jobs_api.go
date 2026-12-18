package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

const (
	maxRetainedBridgeJobs   = 200
	maxBridgeJobLogs        = 1000
	maxBridgeJobSteps       = 200
	lightweightStepMaxRunes = 200
)

func authUserPtr(authUser int, hasAuthUser bool) *int {
	if !hasAuthUser {
		return nil
	}
	u := authUser
	return &u
}

func flattenSingleLine(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	flat := strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return flat
	}
	return truncatePreviewText(flat, maxRunes)
}

func compactStepPreview(st protocol.DirectStep) protocol.DirectStep {
	cp := st
	origLen := len(cp.Output)
	if origLen > 0 {
		cp.OutputBytes = origLen
		r := []rune(cp.Output)
		if len(r) > lightweightStepMaxRunes {
			cp.Output = string(r[:lightweightStepMaxRunes]) + "…"
			cp.OutputTruncated = true
		}
	}
	return cp
}

// ActiveWorkerInfo describes one currently executing WebLLM turn for `wla ps` / GET /api/workers.
type ActiveWorkerInfo struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // "direct" | "bridge" | "bridge_async" | "provider" | "provider_async"
	JobID       string `json:"jobId,omitempty"`
	SessionKey  string `json:"sessionKey"`
	Room        string `json:"room"`
	Actor       string `json:"actor"`
	Slot        string `json:"slot"`
	AccountID   string `json:"accountId,omitempty"`
	ProfileID   string `json:"profileId,omitempty"`
	AuthUser    *int   `json:"authUser,omitempty"`
	HasAuthUser bool   `json:"hasAuthUser,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Turn        int    `json:"turn"`
	Phase       string `json:"phase"`
	Stage       string `json:"stage,omitempty"`
	Detail      string `json:"detail,omitempty"`
	OpsExecuted int    `json:"opsExecuted"`
	LastStep    string `json:"lastStep,omitempty"`
	StartedAt   string `json:"startedAt"`
	UpdatedAt   string `json:"updatedAt"`
	ElapsedMs   int64  `json:"elapsedMs"`
}

type activeWorkerEntry struct {
	info      ActiveWorkerInfo
	startedAt time.Time
}

type activeWorkerTracker struct {
	mu      sync.Mutex
	seq     uint64
	workers map[string]*activeWorkerEntry
}

func newActiveWorkerTracker() *activeWorkerTracker {
	return &activeWorkerTracker{
		workers: make(map[string]*activeWorkerEntry),
	}
}

func (t *activeWorkerTracker) Register(info ActiveWorkerInfo) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	id := fmt.Sprintf("w-%d", t.seq)
	now := time.Now().UTC()
	info.ID = id
	if info.Phase == "" {
		info.Phase = "starting"
	}
	info.Detail = flattenSingleLine(info.Detail, 120)
	info.LastStep = flattenSingleLine(info.LastStep, 120)
	info.StartedAt = now.Format(time.RFC3339)
	info.UpdatedAt = info.StartedAt
	info.ElapsedMs = 0
	t.workers[id] = &activeWorkerEntry{
		info:      info,
		startedAt: now,
	}
	return id
}

func (t *activeWorkerTracker) UpdatePhase(id string, turn int, phase, detail string) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.workers[id]
	if !ok {
		return
	}
	if turn > 0 {
		e.info.Turn = turn
	}
	if strings.TrimSpace(phase) != "" {
		e.info.Phase = strings.TrimSpace(phase)
		e.info.Stage = bridgeStage(phase)
		if phase == "generate" {
			e.info.Phase = "waiting_webllm"
		}
	}
	e.info.Detail = flattenSingleLine(detail, 120)
	e.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
}

func (t *activeWorkerTracker) UpdateAccount(id, accountID, profileID string, authUser int, hasAuthUser bool) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.workers[id]
	if !ok {
		return
	}
	e.info.AccountID = strings.TrimSpace(accountID)
	e.info.ProfileID = strings.TrimSpace(profileID)
	e.info.AuthUser = authUserPtr(authUser, hasAuthUser)
	e.info.HasAuthUser = hasAuthUser
	e.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
}

type operationRecorder func(turn, index int, op, digest, status string) error

func (t *activeWorkerTracker) trackOperations(id string, record operationRecorder) operationRecorder {
	if t == nil || id == "" {
		return record
	}
	return func(turn, index int, op, digest, status string) error {
		if record != nil {
			if err := record(turn, index, op, digest, status); err != nil {
				return err
			}
		}
		if status == "started" {
			t.mu.Lock()
			if e := t.workers[id]; e != nil {
				e.info.OpsExecuted++
				e.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			}
			t.mu.Unlock()
		}
		return nil
	}
}

func (t *activeWorkerTracker) RecordStep(id, summary string) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.workers[id]
	if !ok {
		return
	}
	e.info.LastStep = flattenSingleLine(summary, 120)
	e.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
}

func (t *activeWorkerTracker) Unregister(id string) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.workers, id)
}

func (t *activeWorkerTracker) List() []ActiveWorkerInfo {
	if t == nil {
		return []ActiveWorkerInfo{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().UTC()
	out := make([]ActiveWorkerInfo, 0, len(t.workers))
	for _, e := range t.workers {
		cp := e.info
		if e.info.AuthUser != nil {
			u := *e.info.AuthUser
			cp.AuthUser = &u
		}
		cp.ElapsedMs = now.Sub(e.startedAt).Milliseconds()
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// BridgeJobLogEntry is one timestamped progress/log line attached to an async bridge job.
type BridgeJobLogEntry struct {
	JobID     string `json:"jobId,omitempty"`
	Turn      int    `json:"turn,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Seq       int    `json:"seq"`
	Stream    string `json:"stream"` // "phase" | "step" | "stdout" | "stderr" | "delta"
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
}

// BridgeJobSnapshot is the API view of one async `POST /api/bridge/run` job.
type BridgeJobSnapshot struct {
	Preset              string                 `json:"preset,omitempty"`
	NonInteractive      bool                   `json:"nonInteractive,omitempty"`
	BudgetMs            int64                  `json:"budgetMs,omitempty"`
	Version             string                 `json:"version,omitempty"`
	Commit              string                 `json:"commit,omitempty"`
	BuildID             string                 `json:"buildId,omitempty"`
	ExtensionBuildID    string                 `json:"expectedExtensionBuildId,omitempty"`
	RequestDigest       string                 `json:"requestDigest,omitempty"`
	LastSeq             int                    `json:"lastSeq"`
	ExpiresAt           string                 `json:"expiresAt,omitempty"`
	CancelRequested     bool                   `json:"cancelRequested,omitempty"`
	CleanupStatus       string                 `json:"cleanupStatus,omitempty"`
	ResultOmitted       bool                   `json:"resultOmitted,omitempty"`
	Generation          int64                  `json:"generation,omitempty"`
	TabID               int                    `json:"tabId,omitempty"`
	WindowID            int                    `json:"windowId,omitempty"`
	AttachmentConfirmed bool                   `json:"attachmentConfirmed,omitempty"`
	RestrictRoot        bool                   `json:"restrictRoot,omitempty"`
	QueueMs             int64                  `json:"queueMs"`
	ID                  string                 `json:"id"`
	RequestID           string                 `json:"requestId,omitempty"`
	DeadlineUnixMs      int64                  `json:"deadlineUnixMs,omitempty"`
	Status              string                 `json:"status"` // "running" | "completed" | "failed" | "canceled" | "unknown"
	Room                string                 `json:"room"`
	Actor               string                 `json:"actor"`
	Slot                string                 `json:"slot"`
	Root                string                 `json:"root,omitempty"`
	OutReport           string                 `json:"outReport,omitempty"`
	ConvID              string                 `json:"convId,omitempty"`
	ConvURL             string                 `json:"convUrl,omitempty"`
	ResumedFrom         string                 `json:"resumedFrom,omitempty"`
	MaxTurns            int                    `json:"maxTurns,omitempty"`
	StepTimeoutSec      int                    `json:"stepTimeoutSec,omitempty"`
	IdleTimeoutSec      int                    `json:"idleTimeoutSec,omitempty"`
	Clean               bool                   `json:"clean,omitempty"`
	WithAgents          *bool                  `json:"withAgents,omitempty"`
	Ephemeral           bool                   `json:"ephemeral,omitempty"`
	ReadOnly            bool                   `json:"readOnly,omitempty"`
	Provider            string                 `json:"provider,omitempty"`
	Model               string                 `json:"model,omitempty"`
	Mode                string                 `json:"mode,omitempty"`
	Prompt              string                 `json:"prompt,omitempty"`
	AccountID           string                 `json:"accountId,omitempty"`
	ProfileID           string                 `json:"profileId,omitempty"`
	AuthUser            *int                   `json:"authUser,omitempty"`
	HasAuthUser         bool                   `json:"hasAuthUser,omitempty"`
	Turn                int                    `json:"turn"`
	Phase               string                 `json:"phase,omitempty"`
	LastPhase           string                 `json:"lastPhase,omitempty"`
	Detail              string                 `json:"detail,omitempty"`
	OpsExecuted         int                    `json:"opsExecuted"`
	Steps               []protocol.DirectStep  `json:"steps,omitempty"`
	StepCount           int                    `json:"stepCount,omitempty"`
	Result              *shellbridge.RunResult `json:"result,omitempty"`
	BridgeFailure
	LogCount   int    `json:"logCount"`
	StartedAt  string `json:"startedAt"`
	UpdatedAt  string `json:"updatedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	ElapsedMs  int64  `json:"elapsedMs"`
}

type bridgeJob struct {
	expiresAt  time.Time
	pending    map[[2]int]state.BridgeOperation
	startedOps int
	unknownOp  bool
	omitBodies bool
	storeErr   error
	queuedAt   time.Time
	snap       BridgeJobSnapshot
	startedAt  time.Time
	finishedAt time.Time
	logSeq     int
	logs       []BridgeJobLogEntry
	cancel     context.CancelFunc
}

type bridgeJobManager struct {
	store           *state.SQLiteStore
	retention       time.Duration
	retainEphemeral bool
	mu              sync.Mutex
	order           []string
	jobs            map[string]*bridgeJob
}

func newBridgeJobManager() *bridgeJobManager {
	return &bridgeJobManager{
		jobs: make(map[string]*bridgeJob),
	}
}

func (m *bridgeJobManager) Create(room, actor, slot, mode, prompt string, ephemeral, readOnly bool, provider, model string, cancel context.CancelFunc) BridgeJobSnapshot {
	return m.create(BridgeJobSnapshot{
		Room: room, Actor: actor, Slot: slot, Mode: mode, Prompt: prompt,
		Ephemeral: ephemeral, ReadOnly: readOnly, Provider: provider, Model: model,
	}, cancel)
}

func (m *bridgeJobManager) create(snap BridgeJobSnapshot, cancel context.CancelFunc) BridgeJobSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, err := m.createLocked(context.Background(), snap, cancel, state.BridgeJobReceipt{})
	if err != nil {
		slog.Error("create bridge job", "err", err)
	}
	return job
}

func (m *bridgeJobManager) createLocked(ctx context.Context, snap BridgeJobSnapshot, cancel context.CancelFunc, receipt state.BridgeJobReceipt) (BridgeJobSnapshot, error) {
	now := time.Now()
	if snap.ID == "" {
		snap.ID = fmt.Sprintf("job-%d-%s", now.UnixMilli(), rand.Text())
	}
	snap.Status, snap.Phase = "running", "queued"
	snap.Stage, snap.CleanupStatus = "QUEUED", "pending"
	snap.Prompt = flattenSingleLine(snap.Prompt, 240)
	snap.Provider, snap.Model = strings.TrimSpace(snap.Provider), strings.TrimSpace(snap.Model)
	snap.StartedAt = now.UTC().Format(time.RFC3339Nano)
	snap.UpdatedAt = snap.StartedAt
	j := &bridgeJob{startedAt: now, queuedAt: now, cancel: cancel, snap: snap}
	j.omitBodies = snap.ResultOmitted || snap.Ephemeral && !m.retainEphemeral
	if err := m.saveLocked(ctx, j, "accepted", map[string]any{"status": snap.Status, "stage": snap.Stage, "phase": snap.Phase, "deadlineUnixMs": snap.DeadlineUnixMs}, &receipt, nil); err != nil {
		return BridgeJobSnapshot{}, err
	}
	m.jobs[snap.ID] = j
	m.order = append(m.order, snap.ID)
	m.evictLocked()
	return m.snapshotLocked(j, now, false, false), nil
}

func (m *bridgeJobManager) evictLocked() {
	if len(m.order) <= maxRetainedBridgeJobs {
		return
	}
	kept := make([]string, 0, len(m.order))
	needDrop := len(m.order) - maxRetainedBridgeJobs
	for _, id := range m.order {
		j := m.jobs[id]
		if needDrop > 0 && j != nil && j.snap.Status != "running" {
			delete(m.jobs, id)
			needDrop--
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
}

func (m *bridgeJobManager) snapshotLocked(j *bridgeJob, now time.Time, full bool, omitSteps bool) BridgeJobSnapshot {
	cp := j.snap
	if !j.queuedAt.IsZero() {
		cp.QueueMs += now.Sub(j.queuedAt).Milliseconds()
	}
	cp.LogCount = j.logSeq
	if j.snap.AuthUser != nil {
		u := *j.snap.AuthUser
		cp.AuthUser = &u
	}
	if omitSteps {
		cp.Steps = nil
	} else if len(j.snap.Steps) > 0 {
		if full {
			cp.Steps = make([]protocol.DirectStep, len(j.snap.Steps))
			for i, st := range j.snap.Steps {
				st.OutputBytes = len(st.Output)
				cp.Steps[i] = st
			}
		} else {
			cp.Steps = make([]protocol.DirectStep, len(j.snap.Steps))
			for i, st := range j.snap.Steps {
				cp.Steps[i] = compactStepPreview(st)
			}
		}
	}
	if j.snap.Result != nil {
		rcp := *j.snap.Result
		if !full {
			// Avoid duplicating large raw step outputs inside result.steps in lightweight mode.
			rcp.Steps = nil
		}
		cp.Result = &rcp
	}
	if j.startedAt.IsZero() {
		return cp
	}
	if !j.finishedAt.IsZero() {
		cp.ElapsedMs = j.finishedAt.Sub(j.startedAt).Milliseconds()
	} else {
		cp.ElapsedMs = now.Sub(j.startedAt).Milliseconds()
	}
	return cp
}

func (m *bridgeJobManager) AppendLog(id, stream, msg string) {
	msg = strings.TrimSpace(msg)
	if m == nil || id == "" || msg == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	now := time.Now().UTC()
	j.logSeq++
	j.logs = append(j.logs, BridgeJobLogEntry{
		JobID: id, Turn: j.snap.Turn, Phase: j.snap.Phase,
		Seq:       j.logSeq,
		Stream:    stream,
		Message:   msg,
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if len(j.logs) > maxBridgeJobLogs {
		j.logs = j.logs[len(j.logs)-maxBridgeJobLogs:]
	}
	j.snap.UpdatedAt = now.Format(time.RFC3339Nano)
	m.recordLogLocked(j, "log")
}

func (m *bridgeJobManager) UpdatePhase(id string, turn int, phase, detail string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	now := time.Now().UTC()
	if turn > 0 {
		j.snap.Turn = turn
	}
	if strings.TrimSpace(phase) != "" && j.snap.Phase != "canceling" {
		if phase == "attachments_ready" {
			j.snap.AttachmentConfirmed = true
		}
		if phase == "queued" && j.queuedAt.IsZero() {
			j.queuedAt = time.Now()
		}
		if phase != "queued" && !j.queuedAt.IsZero() {
			j.snap.QueueMs += time.Since(j.queuedAt).Milliseconds()
			j.queuedAt = time.Time{}
		}
		j.snap.Phase = strings.TrimSpace(phase)
		if phase != "cleanup" {
			j.snap.LastPhase = j.snap.Phase
			j.snap.Stage = bridgeStage(phase)
		}
	}
	if phase == "cleanup" {
		j.snap.CleanupStatus = "running"
	}
	j.snap.Detail = flattenSingleLine(detail, 120)
	j.snap.UpdatedAt = now.Format(time.RFC3339Nano)
	msg := phase
	if j.snap.Turn > 0 {
		msg = fmt.Sprintf("turn %d: %s", j.snap.Turn, msg)
	}
	if j.snap.Detail != "" {
		msg += " (" + j.snap.Detail + ")"
	}
	j.logSeq++
	j.logs = append(j.logs, BridgeJobLogEntry{
		JobID: id, Turn: j.snap.Turn, Phase: phase,
		Seq:       j.logSeq,
		Stream:    "phase",
		Message:   msg,
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if len(j.logs) > maxBridgeJobLogs {
		j.logs = j.logs[len(j.logs)-maxBridgeJobLogs:]
	}
	m.recordLogLocked(j, "phase")
}

func (m *bridgeJobManager) UpdateAccount(id, accountID, profileID string, authUser int, hasAuthUser bool) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	j.snap.AccountID = strings.TrimSpace(accountID)
	j.snap.ProfileID = strings.TrimSpace(profileID)
	j.snap.AuthUser = authUserPtr(authUser, hasAuthUser)
	j.snap.HasAuthUser = hasAuthUser
	j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	m.recordLocked(j, "account", map[string]any{"accountId": j.snap.AccountID, "profileId": j.snap.ProfileID, "authUser": j.snap.AuthUser})
}

func (m *bridgeJobManager) UpdateConv(id, convID, convURL string) {
	if m == nil || id == "" {
		return
	}
	convID = strings.TrimSpace(convID)
	convURL = strings.TrimSpace(convURL)
	if convID == "" && convURL == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	if convID != "" {
		j.snap.ConvID = convID
	}
	if convURL != "" {
		j.snap.ConvURL = convURL
	}
	j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	m.recordLocked(j, "conversation", map[string]any{"turn": j.snap.Turn, "convId": j.snap.ConvID})
}

func (m *bridgeJobManager) AppendStep(id string, step protocol.DirectStep) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	now := time.Now().UTC()
	if step.Timestamp == "" {
		step.Timestamp = now.Format(time.RFC3339)
	}
	step.OutputBytes = len(step.Output)
	j.snap.Steps = append(j.snap.Steps, step)
	if len(j.snap.Steps) > maxBridgeJobSteps {
		j.snap.Steps = j.snap.Steps[len(j.snap.Steps)-maxBridgeJobSteps:]
	}
	j.snap.StepCount++
	if j.startedOps == 0 && step.Status != "not_started" && step.Op != "parse" && step.Op != "done" && step.Kind != "notice" && step.Kind != "log" {
		j.snap.OpsExecuted++
	}
	j.snap.UpdatedAt = now.Format(time.RFC3339Nano)
	summary := formatStepLogSummary(step)
	j.logSeq++
	j.logs = append(j.logs, BridgeJobLogEntry{
		JobID: id, Turn: j.snap.Turn, Phase: j.snap.Phase,
		Seq:       j.logSeq,
		Stream:    "step",
		Message:   summary,
		Timestamp: now.Format(time.RFC3339Nano),
	})
	if len(j.logs) > maxBridgeJobLogs {
		j.logs = j.logs[len(j.logs)-maxBridgeJobLogs:]
	}
	m.recordLogLocked(j, "step")
}

func (m *bridgeJobManager) finish(id string, res *shellbridge.RunResult, failure BridgeFailure, canceled bool) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.snap.Status != "running" {
		return
	}
	for _, op := range j.pending {
		op.Status = "unknown"
		if err := m.operationLocked(j, op); err != nil {
			m.failLocked(j, err)
			return
		}
	}
	now := time.Now()
	if j.unknownOp {
		failure.ReviewRequired, failure.MayHaveSubmitted, failure.Retryable = true, true, false
		failure.ErrorCode = nonEmptyStr(failure.ErrorCode, "OP_RECEIPT_UNKNOWN")
		failure.CauseCode = nonEmptyStr(failure.CauseCode, "OP_INTERRUPTED")
		failure.Error = nonEmptyStr(failure.Error, "operation completion is unconfirmed; review before continuing")
		failure.Stage = nonEmptyStr(failure.Stage, "TOOL")
	}
	if requiresWorkerReview(failure.ErrorCode) || requiresWorkerReview(failure.CauseCode) {
		failure.ReviewRequired, failure.Retryable = true, false
	}
	j.finishedAt = now
	if !j.queuedAt.IsZero() {
		j.snap.QueueMs += now.Sub(j.queuedAt).Milliseconds()
		j.queuedAt = time.Time{}
	}
	j.cancel = nil
	j.snap.FinishedAt = now.UTC().Format(time.RFC3339Nano)
	j.snap.UpdatedAt = j.snap.FinishedAt
	j.snap.BridgeFailure = failure
	if j.snap.CleanupStatus != "unknown" {
		j.snap.CleanupStatus = "completed"
		if failure.ReviewRequired {
			j.snap.CleanupStatus = "review"
		}
	}
	m.setExpiry(j, now)
	if j.snap.LastPhase == "" {
		j.snap.LastPhase = j.snap.Phase
	}
	if res != nil {
		rcp := *res
		j.snap.Result = &rcp
		if rcp.Turns > j.snap.Turn {
			j.snap.Turn = rcp.Turns
		}
		if j.startedOps != 0 {
			rcp.OpsExecuted = j.startedOps
		} else if rcp.OpsExecuted > j.snap.OpsExecuted {
			j.snap.OpsExecuted = rcp.OpsExecuted
		}
	}
	switch {
	case canceled:
		j.snap.Status = "canceled"
		j.snap.Phase = "canceled"
		j.snap.ErrorCode = nonEmptyStr(failure.ErrorCode, "JOB_CANCELED")
		j.snap.Error = nonEmptyStr(failure.Error, "job canceled")
	case failure.ErrorCode != "":
		j.snap.Status = "failed"
		j.snap.Phase = "failed"
	default:
		j.snap.Status = "completed"
		j.snap.Phase = "done"
		j.snap.Stage = "FINISH"
	}
	j.logSeq++
	endMsg := "status=" + j.snap.Status
	if j.snap.Error != "" {
		endMsg += " error=" + j.snap.Error
	}
	j.logs = append(j.logs, BridgeJobLogEntry{
		JobID: id, Turn: j.snap.Turn, Phase: j.snap.Phase,
		Seq:       j.logSeq,
		Stream:    "phase",
		Message:   endMsg,
		Timestamp: now.UTC().Format(time.RFC3339Nano),
	})
	if len(j.logs) > maxBridgeJobLogs {
		j.logs = j.logs[len(j.logs)-maxBridgeJobLogs:]
	}
	m.recordLogLocked(j, "terminal")
	m.evictLocked()
}

func (m *bridgeJobManager) Get(id string, full bool) (BridgeJobSnapshot, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return BridgeJobSnapshot{}, false
	}
	snap, err := m.readSnapshot(strings.TrimSpace(id), full)
	return snap, err == nil
}

func (m *bridgeJobManager) GetStep(id string, index int) (protocol.DirectStep, int, bool) {
	steps, _, _, total, ok := m.GetStepRange(id, index, index)
	if !ok {
		return protocol.DirectStep{}, total, false
	}
	return steps[0], total, true
}

func (m *bridgeJobManager) GetStepRange(id string, start, end int) ([]protocol.DirectStep, int, int, int, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return nil, 0, 0, 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.lookupLocked(strings.TrimSpace(id))
	if err != nil {
		return nil, 0, 0, 0, false
	}
	total := j.snap.StepCount
	if total == 0 || start < 0 || start >= total {
		return nil, 0, 0, total, false
	}
	if end < start {
		end = start
	}
	if end >= total {
		end = total - 1
	}
	out, err := m.stepsLocked(j, start, end)
	return out, start, end, total, err == nil
}

func parseStepRangeParam(raw string) (start int, end int, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, false
	}
	if a, b, hasDash := strings.Cut(s, "-"); hasDash {
		si, err1 := strconv.Atoi(strings.TrimSpace(a))
		ei, err2 := strconv.Atoi(strings.TrimSpace(b))
		if err1 != nil || err2 != nil || si < 0 || ei < si {
			return 0, 0, false
		}
		return si, ei, true
	}
	idx, err := strconv.Atoi(s)
	if err != nil || idx < 0 {
		return 0, 0, false
	}
	return idx, idx, true
}

func (m *bridgeJobManager) Logs(id string, since int) ([]BridgeJobLogEntry, int, string, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return nil, 0, "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.lookupLocked(strings.TrimSpace(id))
	if err != nil {
		return nil, 0, "", false
	}
	if m.store != nil && since < j.logSeq-len(j.logs) {
		rows, err := m.store.BridgeJobLogs(j.snap.ID, since)
		if err != nil {
			return nil, 0, "", false
		}
		logs := make([]BridgeJobLogEntry, len(rows))
		for i, raw := range rows {
			if json.Unmarshal(raw, &logs[i]) != nil {
				return nil, 0, "", false
			}
		}
		return logs, j.logSeq, j.snap.Status, true
	}
	out := make([]BridgeJobLogEntry, 0, len(j.logs))
	for _, entry := range j.logs {
		if entry.Seq > since {
			out = append(out, entry)
		}
	}
	return out, j.logSeq, j.snap.Status, true
}

func (m *bridgeJobManager) List(statusFilter string) []BridgeJobSnapshot {
	if m == nil {
		return []BridgeJobSnapshot{}
	}
	statusFilter = strings.ToLower(strings.TrimSpace(statusFilter))
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	out := make([]BridgeJobSnapshot, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		j := m.jobs[m.order[i]]
		if j == nil || (!j.expiresAt.IsZero() && !now.Before(j.expiresAt)) {
			continue
		}
		if statusFilter != "" && j.snap.Status != statusFilter {
			continue
		}
		out = append(out, m.snapshotLocked(j, now, false, true))
	}
	return out
}

func (m *bridgeJobManager) Cancel(id string) (BridgeJobSnapshot, string, bool) {
	if m == nil || strings.TrimSpace(id) == "" {
		return BridgeJobSnapshot{}, "", false
	}
	m.mu.Lock()
	j, err := m.lookupLocked(strings.TrimSpace(id))
	if err != nil {
		m.mu.Unlock()
		return BridgeJobSnapshot{}, "", false
	}
	var cancelFn context.CancelFunc
	if j.snap.Status == "running" && !j.snap.CancelRequested {
		cancelFn = j.cancel
		j.cancel = nil
		if j.snap.LastPhase == "" {
			j.snap.LastPhase = j.snap.Phase
		}
		j.snap.CancelRequested = true
		j.snap.Phase = "canceling"
		j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		m.recordLocked(j, "cancel_requested", map[string]any{"phase": j.snap.Phase, "status": j.snap.Status, "cleanupStatus": j.snap.CleanupStatus})
	}
	snap := m.snapshotLocked(j, time.Now(), false, false)
	m.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	return snap, snap.Slot, true
}

func (m *bridgeJobManager) CancelAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j != nil && j.cancel != nil {
			cancels = append(cancels, j.cancel)
		}
	}
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func formatStepLogSummary(st protocol.DirectStep) string {
	label := nonEmptyStr(st.Op, st.Kind)
	cmd := flattenSingleLine(st.Command, 96)
	status := "ok"
	if !st.OK {
		status = fmt.Sprintf("fail(exit=%d)", st.ExitCode)
	}
	if cmd != "" {
		return fmt.Sprintf("[%s] %s (%s, %dms)", label, cmd, status, st.ElapsedMs)
	}
	return fmt.Sprintf("[%s] (%s, %dms)", label, status, st.ElapsedMs)
}

func (s *Server) handleWorkersList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	workers := s.workers.List()
	writeOK(w, map[string]any{
		"workers": workers,
		"count":   len(workers),
	})
}

func (s *Server) handleBridgeJobsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	status := r.URL.Query().Get("status")
	jobs, err := s.jobs.history(status)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "REQUEST_STORE_FAILED", "job history unavailable")
		return
	}
	writeOK(w, map[string]any{
		"jobs":  jobs,
		"count": len(jobs),
	})
}

func (s *Server) handleBridgeJobStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	id, ok := s.jobQueryID(w, r)
	if !ok {
		return
	}
	fullParam := strings.TrimSpace(r.URL.Query().Get("full"))
	full := fullParam == "1" || strings.EqualFold(fullParam, "true")
	stepsRangeRaw := strings.TrimSpace(r.URL.Query().Get("steps"))
	snap, err := s.jobs.readSnapshot(id, full && stepsRangeRaw == "")
	if err != nil {
		s.jobReadError(w, r, id, err)
		return
	}
	if snap.Status == "unknown" {
		writeUnknownJob(w, snap)
		return
	}
	if stepsRangeRaw != "" {
		start, end, valid := parseStepRangeParam(stepsRangeRaw)
		if !valid {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "steps must be an index or start-end range (e.g. 20 or 19-27)")
			return
		}
		sliced, actualStart, actualEnd, _, sliceOK := s.jobs.GetStepRange(id, start, end)
		if sliceOK {
			snap.Steps = sliced
			snap.Detail = fmt.Sprintf("steps %d-%d (full)", actualStart, actualEnd)
		} else {
			snap.Steps = []protocol.DirectStep{}
		}
		writeOK(w, snap)
		return
	}
	writeOK(w, snap)
}

func (s *Server) handleBridgeJobStep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id query parameter is required")
		return
	}
	if rangeRaw := strings.TrimSpace(r.URL.Query().Get("range")); rangeRaw != "" {
		start, end, valid := parseStepRangeParam(rangeRaw)
		if !valid {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "range must be an index or start-end (e.g. 19-27)")
			return
		}
		steps, actualStart, actualEnd, total, ok := s.jobs.GetStepRange(id, start, end)
		if !ok {
			if _, err := s.jobs.readSnapshot(id, false); err != nil {
				s.jobReadError(w, r, id, err)
				return
			}
			writeErr(w, http.StatusNotFound, "STEP_NOT_FOUND", fmt.Sprintf("step range %s out of range (total=%d)", rangeRaw, total))
			return
		}
		writeOK(w, map[string]any{
			"id":    id,
			"start": actualStart,
			"end":   actualEnd,
			"total": total,
			"steps": steps,
		})
		return
	}
	idxStr := strings.TrimSpace(r.URL.Query().Get("index"))
	idx, err := strconv.Atoi(idxStr)
	if idxStr == "" || err != nil || idx < 0 {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "non-negative integer index or range query parameter is required")
		return
	}
	st, total, ok := s.jobs.GetStep(id, idx)
	if !ok {
		if _, err := s.jobs.readSnapshot(id, false); err != nil {
			s.jobReadError(w, r, id, err)
			return
		}
		writeErr(w, http.StatusNotFound, "STEP_NOT_FOUND", fmt.Sprintf("step index %d out of range (total=%d)", idx, total))
		return
	}
	writeOK(w, map[string]any{
		"id":    id,
		"index": idx,
		"total": total,
		"step":  st,
	})
}

func (s *Server) handleBridgeJobLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id query parameter is required")
		return
	}
	since := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			since = n
		}
	}
	logs, nextSeq, status, ok := s.jobs.Logs(id, since)
	if !ok {
		_, err := s.jobs.readSnapshot(id, false)
		s.jobReadError(w, r, id, err)
		return
	}
	writeOK(w, map[string]any{
		"id":      id,
		"status":  status,
		"since":   since,
		"nextSeq": nextSeq,
		"logs":    logs,
	})
}

func (s *Server) handleBridgeJobCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id is required")
		return
	}
	snap, _, ok := s.jobs.Cancel(id)
	if !ok {
		_, err := s.jobs.readSnapshot(id, false)
		s.jobReadError(w, r, id, err)
		return
	}
	if snap.Status == "unknown" {
		writeUnknownJob(w, snap)
		return
	}
	// The owner stops its worker before releasing the slot. A detached stop can hit its next tenant.
	writeOK(w, snap)
}
