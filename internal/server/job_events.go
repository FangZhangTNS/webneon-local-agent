package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

const bridgeEventPageSize = 256

type jobEventPage struct {
	ID          string                 `json:"id"`
	Status      string                 `json:"status"`
	NextSeq     int                    `json:"nextSeq"`
	EarliestSeq int                    `json:"earliestSeq"`
	HasMore     bool                   `json:"hasMore"`
	Events      []state.BridgeJobEvent `json:"events"`
}

var errEventGap = errors.New("event cursor is outside the retained contiguous history")

func (m *bridgeJobManager) events(id string, since int) (jobEventPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	page := jobEventPage{ID: id, NextSeq: since, Events: []state.BridgeJobEvent{}}
	j, err := m.lookupLocked(id)
	if err != nil {
		return page, err
	}
	if m.store == nil {
		return page, errors.New("job events unavailable")
	}
	page.Status = j.snap.Status
	events, earliest, err := m.store.BridgeJobEvents(id, since, bridgeEventPageSize)
	if err != nil {
		return page, err
	}
	page.EarliestSeq = earliest
	last := j.snap.LastSeq
	if earliest == 0 {
		page.EarliestSeq = last + 1
	}
	if since > last || since < page.EarliestSeq-1 {
		return page, errEventGap
	}
	for i, event := range events {
		if event.Seq != since+i+1 {
			page.EarliestSeq = event.Seq
			return page, errEventGap
		}
	}
	if len(events) != min(last-since, bridgeEventPageSize) {
		page.EarliestSeq = last + 1
		return page, errEventGap
	}
	page.Events = events
	page.NextSeq += len(events)
	page.HasMore = page.NextSeq < last
	return page, nil
}

func (s *Server) handleBridgeJobEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	id, ok := s.jobQueryID(w, r)
	if !ok {
		return
	}
	since := 0
	if q := r.URL.Query(); q.Has("since") {
		n, err := strconv.Atoi(strings.TrimSpace(q.Get("since")))
		if err != nil || n < 0 || len(q["since"]) != 1 {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "since must be a non-negative integer")
			return
		}
		since = n
	}
	page, err := s.jobs.events(id, since)
	if errors.Is(err, errEventGap) {
		writeJSON(w, http.StatusConflict, protocol.APIEnvelope{Data: page, Error: &protocol.APIError{Code: "EVENT_GAP", Message: err.Error()}})
		return
	}
	if err != nil {
		s.jobReadError(w, r, id, err)
		return
	}
	writeOK(w, page)
}

// The account progress path uses the bounded hot list. Explicit job history
// queries also include evicted and restarted jobs in admission order.
func (m *bridgeJobManager) history(status string) ([]BridgeJobSnapshot, error) {
	if m.store == nil {
		return m.List(status), nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	status = strings.ToLower(strings.TrimSpace(status))
	filter := status
	if status == "unknown" {
		// An uncommitted terminal event leaves a running row in the journal.
		filter = ""
	}
	rows, err := m.store.BridgeJobSnapshots(filter, -1)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]BridgeJobSnapshot, 0, len(rows))
	for _, raw := range rows {
		j, err := m.observedJobLocked(raw)
		if err != nil {
			return nil, err
		}
		if status != "" && j.snap.Status != status {
			continue
		}
		if !j.expiresAt.IsZero() && !now.Before(j.expiresAt) {
			continue
		}
		out = append(out, m.snapshotLocked(j, now, false, true))
	}
	return out, nil
}
