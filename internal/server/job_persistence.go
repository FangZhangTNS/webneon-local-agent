package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

// A second daemon must not recover jobs whose owner is still executing tools.
func (m *bridgeJobManager) open(store *state.SQLiteStore) (*os.File, error) {
	if store == nil {
		return nil, errors.New("SQLite job store unavailable")
	}
	m.store = store
	m.retention = 7 * 24 * time.Hour
	if raw := strings.TrimSpace(os.Getenv("WLA_JOB_RETENTION")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 || (d > 0 && d < time.Millisecond) {
			return nil, errors.New("WLA_JOB_RETENTION must be 0 or a duration of at least 1ms")
		}
		m.retention = d
	}
	if raw := strings.TrimSpace(os.Getenv("WLA_JOB_RETAIN_EPHEMERAL")); raw != "" {
		retain, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, errors.New("WLA_JOB_RETAIN_EPHEMERAL must be a boolean")
		}
		m.retainEphemeral = retain
	}
	f, err := os.OpenFile(store.Path()+".jobs.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockJobFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock job store: %w", err)
	}
	if err = store.InitBridgeJobs(); err == nil {
		err = m.recoverJobs()
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (m *bridgeJobManager) recoverJobs() error {
	now := time.Now()
	if err := m.store.ExpireBridgeJobs(now); err != nil {
		return err
	}
	rows, err := m.store.BridgeJobSnapshots("running", -1)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		j, err := decodeJob(raw)
		if err != nil {
			return err
		}
		pending, err := m.store.PendingBridgeOperations(j.snap.ID)
		if err != nil {
			return err
		}
		for _, op := range pending {
			op.Status = "unknown"
			if err := m.operationLocked(j, op); err != nil {
				return err
			}
		}
		// Neither a queued phase nor a conversation ID proves that dispatch was
		// impossible. Recovery is observation-only, including canceled workers.
		s := &j.snap
		s.Status, s.CleanupStatus = "unknown", "unknown"
		s.LastPhase = nonEmptyStr(s.LastPhase, s.Phase)
		s.Phase = "interrupted"
		s.ErrorCode, s.Error = "JOB_STATE_UNKNOWN", "server interrupted before a terminal receipt; review the last action, do not resubmit"
		s.ReviewRequired, s.MayHaveSubmitted, s.Retryable = true, true, false
		switch {
		case j.unknownOp || s.CauseCode == "OP_INTERRUPTED" || s.LastPhase == "tool_unknown":
			s.CauseCode = "OP_INTERRUPTED"
		case s.Stage == "SUBMIT":
			s.CauseCode = "SUBMIT_UNKNOWN"
		case s.Stage == "UPLOAD" && !s.AttachmentConfirmed:
			s.CauseCode = "UPLOAD_UNKNOWN"
		default:
			s.CauseCode = nonEmptyStr(s.CauseCode, "SERVER_INTERRUPTED")
		}
		s.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		m.setExpiry(j, now)
		if err := m.saveLocked(context.Background(), j, "recovery", map[string]any{"status": s.Status, "stage": s.Stage, "errorCode": s.ErrorCode, "causeCode": s.CauseCode, "reviewRequired": true}, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *bridgeJobManager) setExpiry(j *bridgeJob, now time.Time) {
	if m.retention > 0 {
		j.expiresAt = now.Add(m.retention)
		j.snap.ExpiresAt = j.expiresAt.UTC().Format(time.RFC3339Nano)
	}
}

func (s *Server) startJobExpiry(ctx context.Context) {
	if s.jobs == nil || s.jobs.store == nil {
		return
	}
	s.reaperWG.Add(1)
	go func() {
		defer s.reaperWG.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				s.jobs.mu.Lock()
				if err := s.jobs.pruneLocked(now); err != nil {
					slog.Error("expire jobs", "err", err)
				}
				s.jobs.mu.Unlock()
			}
		}
	}()
}

func (m *bridgeJobManager) pruneLocked(now time.Time) error {
	if err := m.store.ExpireBridgeJobs(now); err != nil {
		return err
	}
	kept := m.order[:0]
	for _, id := range m.order {
		j := m.jobs[id]
		if !j.expiresAt.IsZero() && !now.Before(j.expiresAt) {
			delete(m.jobs, id)
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
	return nil
}

// Keep step bodies out of the hot snapshot: a log append must cost O(1) in
// prior output bytes. The cursor is published only after the transaction commits.
func (m *bridgeJobManager) saveLocked(ctx context.Context, j *bridgeJob, kind string, data any, claim *state.BridgeJobReceipt, op *state.BridgeOperation) error {
	if j.storeErr != nil {
		return j.storeErr
	}
	if m.store == nil {
		j.snap.LastSeq++
		return nil
	}
	s := j.snap
	s.Steps = nil
	s.LogCount = j.logSeq
	s.LastSeq++
	if !j.startedAt.IsZero() {
		end := j.finishedAt
		if end.IsZero() {
			end = time.Now()
		}
		s.ElapsedMs = end.Sub(j.startedAt).Milliseconds()
		if !j.queuedAt.IsZero() {
			s.QueueMs += end.Sub(j.queuedAt).Milliseconds()
		}
	}
	if j.omitBodies {
		s.Prompt, s.Detail, s.Error, s.OutReport, s.ConvURL = "", "", "", "", ""
		s.Result, s.ResultOmitted = nil, true
	}
	c := state.BridgeJobChange{BridgeJobEvent: state.BridgeJobEvent{JobID: s.ID, Seq: s.LastSeq, Time: s.UpdatedAt, Type: kind}, Status: s.Status, Operation: op}
	if !j.expiresAt.IsZero() {
		c.ExpiresMs = j.expiresAt.UnixMilli()
	}
	if log, ok := data.(jobLogData); ok {
		c.LogSeq = log.Seq
		if j.omitBodies {
			log.Message = ""
			data = log
		}
		if kind == "step" && !j.omitBodies {
			c.StepNo = s.StepCount
			step, err := json.Marshal(j.snap.Steps[len(j.snap.Steps)-1])
			if err != nil {
				return err
			}
			c.Step = step
		}
	}
	var err error
	if c.Data, err = json.Marshal(data); err != nil {
		return err
	}
	if c.Snapshot, err = json.Marshal(s); err != nil {
		return err
	}
	if err := m.store.SaveBridgeJob(ctx, c, claim); err != nil {
		return err
	}
	j.snap.LastSeq = s.LastSeq
	return nil
}

func (m *bridgeJobManager) failLocked(j *bridgeJob, err error) {
	if j.storeErr != nil {
		return
	}
	j.storeErr = err
	slog.Error("job journal write failed", "id", j.snap.ID, "err", err)
	j.markJournalFailure()
	if j.cancel != nil {
		j.cancel()
		j.cancel = nil
	}
}

func (j *bridgeJob) markJournalFailure() {
	j.snap.Status, j.snap.CleanupStatus = "unknown", "unknown"
	j.snap.BridgeFailure = BridgeFailure{ReviewRequired: true, MayHaveSubmitted: true, Stage: j.snap.Stage, ErrorCode: "JOB_STATE_UNKNOWN", CauseCode: "OP_RECEIPT_UNKNOWN", Error: "job journal write failed; review before continuing"}
	// The failed terminal transaction did not start the database retention clock.
	j.expiresAt, j.snap.ExpiresAt = time.Time{}, ""
}

func (m *bridgeJobManager) recordLocked(j *bridgeJob, kind string, data any) {
	if err := m.saveLocked(context.Background(), j, kind, data, nil, nil); err != nil {
		m.failLocked(j, err)
	}
}

type jobLogData struct {
	BridgeJobLogEntry
	Stage               string `json:"stage,omitempty"`
	Status              string `json:"status,omitempty"`
	ErrorCode           string `json:"errorCode,omitempty"`
	CauseCode           string `json:"causeCode,omitempty"`
	ReviewRequired      bool   `json:"reviewRequired,omitempty"`
	CleanupStatus       string `json:"cleanupStatus,omitempty"`
	AttachmentConfirmed bool   `json:"attachmentConfirmed,omitempty"`
	StepIndex           *int   `json:"stepIndex,omitempty"`
	Op                  string `json:"op,omitempty"`
	OK                  *bool  `json:"ok,omitempty"`
	StepStatus          string `json:"stepStatus,omitempty"`
	OutputBytes         int    `json:"outputBytes,omitempty"`
}

func (m *bridgeJobManager) recordLogLocked(j *bridgeJob, kind string) {
	d := jobLogData{BridgeJobLogEntry: j.logs[len(j.logs)-1], Stage: j.snap.Stage, Status: j.snap.Status}
	switch kind {
	case "phase":
		d.Stage = bridgeStage(d.Phase)
		d.AttachmentConfirmed = j.snap.AttachmentConfirmed
	case "terminal":
		d.ErrorCode, d.CauseCode, d.ReviewRequired, d.CleanupStatus = j.snap.ErrorCode, j.snap.CauseCode, j.snap.ReviewRequired, j.snap.CleanupStatus
	case "step":
		i := j.snap.StepCount - 1
		st := j.snap.Steps[len(j.snap.Steps)-1]
		d.StepIndex, d.Op, d.OK, d.OutputBytes = &i, st.Op, &st.OK, st.OutputBytes
		d.StepStatus = st.Status
	}
	m.recordLocked(j, kind, d)
}

func (m *bridgeJobManager) updateBinding(id string, generation int64, tab, window int) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.snap.Status != "running" {
		return
	}
	j.snap.Generation, j.snap.TabID, j.snap.WindowID = generation, tab, window
	j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	m.recordLocked(j, "binding", map[string]any{"generation": generation, "tabId": tab, "windowId": window})
}

// RecordOperation must succeed before dispatch. A repeated start, even with the
// same digest, cannot authorize another execution of the operation.
func (m *bridgeJobManager) RecordOperation(id string, turn, index int, op, digest, status string) error {
	if id == "" || m == nil {
		return state.ErrOperationConflict
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.snap.Status != "running" || m.store == nil || turn < 0 || index < 0 || op == "" || digest == "" {
		return state.ErrOperationConflict
	}
	if status == "started" && (j.snap.CancelRequested || j.unknownOp) {
		return state.ErrOperationConflict
	}
	err := m.operationLocked(j, state.BridgeOperation{Turn: turn, Index: index, Op: op, Digest: digest, Status: status})
	if err != nil && !errors.Is(err, state.ErrOperationConflict) {
		m.failLocked(j, err)
	}
	return err
}

func (m *bridgeJobManager) operationLocked(j *bridgeJob, op state.BridgeOperation) error {
	prev := j.snap
	j.snap.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if op.Status == "started" {
		j.snap.OpsExecuted = j.startedOps + 1
	}
	if op.Status == "unknown" {
		j.snap.ReviewRequired, j.snap.MayHaveSubmitted, j.snap.CauseCode = true, true, "OP_INTERRUPTED"
	}
	if err := m.saveLocked(context.Background(), j, "operation", op, nil, &op); err != nil {
		j.snap = prev
		return err
	}
	key := [2]int{op.Turn, op.Index}
	if op.Status == "started" {
		j.startedOps++
		if j.pending == nil {
			j.pending = make(map[[2]int]state.BridgeOperation)
		}
		j.pending[key] = op
	} else {
		delete(j.pending, key)
		if op.Status == "unknown" {
			j.unknownOp = true
		}
	}
	return nil
}

func decodeJob(raw []byte) (*bridgeJob, error) {
	j := &bridgeJob{}
	if err := json.Unmarshal(raw, &j.snap); err != nil {
		return nil, err
	}
	if j.snap.ID == "" || j.snap.LastSeq < 1 {
		return nil, errors.New("invalid job snapshot")
	}
	j.logSeq = j.snap.LogCount
	// Retention is fixed at admission, including for jobs recovered under a new policy.
	j.omitBodies = j.snap.ResultOmitted
	if j.snap.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339Nano, j.snap.ExpiresAt)
		if err != nil {
			return nil, err
		}
		j.expiresAt = exp
	}
	return j, nil
}

func (m *bridgeJobManager) observedJobLocked(raw []byte) (*bridgeJob, error) {
	j, err := decodeJob(raw)
	if err != nil {
		return nil, err
	}
	if hot := m.jobs[j.snap.ID]; hot != nil {
		return hot, nil
	}
	// Startup recovers interrupted jobs before admission. Live owners are never
	// evicted, so a cold running row is a stale receipt after a journal failure.
	if j.snap.Status == "running" {
		j.markJournalFailure()
	}
	return j, nil
}

func (m *bridgeJobManager) lookupLocked(id string) (*bridgeJob, error) {
	j := m.jobs[id]
	if j == nil {
		if m.store == nil {
			return nil, sql.ErrNoRows
		}
		raw, err := m.store.BridgeJob(id)
		if err != nil {
			return nil, err
		}
		j, err = m.observedJobLocked(raw)
		if err != nil {
			return nil, err
		}
	}
	if !j.expiresAt.IsZero() && !time.Now().Before(j.expiresAt) {
		if err := m.pruneLocked(time.Now()); err != nil {
			return nil, err
		}
		return nil, state.ErrJobExpired
	}
	return j, nil
}

func (m *bridgeJobManager) stepsLocked(j *bridgeJob, start, end int) ([]protocol.DirectStep, error) {
	if start < 0 || start > end || end >= j.snap.StepCount {
		return nil, sql.ErrNoRows
	}
	offset := j.snap.StepCount - len(j.snap.Steps)
	if start >= offset {
		return append([]protocol.DirectStep(nil), j.snap.Steps[start-offset:end-offset+1]...), nil
	}
	if m.store == nil || j.omitBodies {
		return nil, sql.ErrNoRows
	}
	rows, err := m.store.BridgeJobSteps(j.snap.ID, start, end)
	if err != nil {
		return nil, err
	}
	if len(rows) != end-start+1 {
		return nil, errors.New("incomplete job step history")
	}
	steps := make([]protocol.DirectStep, len(rows))
	for i, raw := range rows {
		if err := json.Unmarshal(raw, &steps[i]); err != nil {
			return nil, err
		}
	}
	return steps, nil
}

func (m *bridgeJobManager) readSnapshot(id string, full bool) (BridgeJobSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.lookupLocked(id)
	if err != nil {
		return BridgeJobSnapshot{}, err
	}
	if len(j.snap.Steps) < j.snap.StepCount && !j.omitBodies && m.store != nil && j.storeErr == nil {
		cp := *j
		cp.snap.Steps, err = m.stepsLocked(j, 0, j.snap.StepCount-1)
		if err != nil {
			return BridgeJobSnapshot{}, err
		}
		j = &cp
	}
	return m.snapshotLocked(j, time.Now(), full, false), nil
}

func (s *Server) jobReadError(w http.ResponseWriter, r *http.Request, id string, err error) {
	if errors.Is(err, state.ErrJobExpired) {
		writeErr(w, http.StatusGone, "JOB_EXPIRED", "job data expired; request receipt retained")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		if store := s.jobs.store; store != nil && strings.HasPrefix(id, "job-") && len(id) <= 64 && !strings.ContainsAny(id, ":\x00") {
			known, e := store.HasBridgeReceipt(r.Context(), id)
			if e != nil {
				writeErr(w, http.StatusServiceUnavailable, "REQUEST_STORE_FAILED", "job receipt unavailable")
				return
			}
			if known {
				writeUnknownJob(w, BridgeJobSnapshot{ID: id, RequestID: strings.TrimSpace(r.URL.Query().Get("requestId"))})
				return
			}
		}
		writeErr(w, http.StatusNotFound, "JOB_NOT_FOUND", "job not found: "+id)
		return
	}
	writeErr(w, http.StatusServiceUnavailable, "REQUEST_STORE_FAILED", "job history unavailable")
}

func writeUnknownJob(w http.ResponseWriter, snap BridgeJobSnapshot) {
	snap.Status, snap.ErrorCode, snap.ReviewRequired, snap.MayHaveSubmitted = "unknown", "JOB_STATE_UNKNOWN", true, true
	snap.Error = nonEmptyStr(snap.Error, "previously accepted job has no confirmed outcome; do not resubmit")
	writeJSON(w, http.StatusConflict, protocol.APIEnvelope{Data: snap, Error: &protocol.APIError{Code: snap.ErrorCode, Message: snap.Error}})
}
