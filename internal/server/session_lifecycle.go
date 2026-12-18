package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

const (
	defaultIdleTabTTLMinutes  = 15
	idleTabReaperPollInterval = 2 * time.Minute
)

// IdleTabReapResult summarizes Chrome worker tabs/windows reclaimed across all connected profiles.
type IdleTabReapResult struct {
	ClosedCount     int      `json:"closedCount"`
	ClosedSlots     []string `json:"closedSlots"`
	ClosedWindows   int      `json:"closedWindows"`
	RemainingSlots  []string `json:"remainingSlots"`
	ProfilesTouched int      `json:"profilesTouched"`
}

func configuredIdleTabTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WLA_IDLE_TAB_TTL_MINUTES"))
	if raw == "" {
		return time.Duration(defaultIdleTabTTLMinutes) * time.Minute
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return time.Duration(defaultIdleTabTTLMinutes) * time.Minute
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Minute
}

func (s *Server) activeProtectedSlots() []string {
	seen := make(map[string]struct{})
	add := func(slot string) {
		slot = strings.TrimSpace(slot)
		if slot != "" {
			seen[slot] = struct{}{}
		}
	}
	if s.workers != nil {
		for _, w := range s.workers.List() {
			add(w.Slot)
			if w.Room != "" && w.Actor != "" {
				add(w.Room + ":" + w.Actor)
			}
		}
	}
	if s.direct != nil {
		for _, sess := range s.direct.List() {
			if sess.Running || sess.Compacting {
				add(sess.WorkerSlot)
				add(sess.Room + ":" + sess.Actor)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for slot := range seen {
		out = append(out, slot)
	}
	return out
}

// closeIdleWebLLMWorkers reclaims idle (or all non-active) Chrome worker tabs across every connected profile.
func (s *Server) closeIdleWebLLMWorkers(idleTTL time.Duration, closeAll bool, force bool) IdleTabReapResult {
	res := IdleTabReapResult{
		ClosedSlots:    []string{},
		RemainingSlots: []string{},
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		return res
	}
	st := br.Status()
	if !st.Connected {
		return res
	}

	var exclude []string
	if !force {
		exclude = s.activeProtectedSlots()
	}

	profileIDs := make([]string, 0, len(st.Profiles)+1)
	seenProf := make(map[string]struct{})
	for _, p := range st.Profiles {
		pid := strings.TrimSpace(p.ProfileID)
		if pid == "" {
			continue
		}
		if _, dup := seenProf[pid]; dup {
			continue
		}
		seenProf[pid] = struct{}{}
		profileIDs = append(profileIDs, pid)
	}
	if len(profileIDs) == 0 {
		profileIDs = append(profileIDs, "")
	}

	for _, pid := range profileIDs {
		targetBR := br
		if pid != "" {
			targetBR = s.wrapExtForProfile(br, pid)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		var raw json.RawMessage
		var err error
		if closeAll {
			raw, err = targetBR.Call(ctx, "worker.close", map[string]any{
				"all":          true,
				"excludeSlots": exclude,
			})
		} else {
			raw, err = targetBR.Call(ctx, "worker.closeIdle", map[string]any{
				"idleMs":       idleTTL.Milliseconds(),
				"excludeSlots": exclude,
			})
		}
		cancel()
		if err != nil {
			continue
		}
		res.ProfilesTouched++
		var parsed struct {
			ClosedSlots     []string `json:"closedSlots"`
			ClosedCount     int      `json:"closedCount"`
			ClosedWindowIds []int    `json:"closedWindowIds"`
			RemainingSlots  []string `json:"remainingSlots"`
		}
		_ = json.Unmarshal(raw, &parsed)
		res.ClosedSlots = append(res.ClosedSlots, parsed.ClosedSlots...)
		if parsed.ClosedCount > 0 {
			res.ClosedCount += parsed.ClosedCount
		} else if len(parsed.ClosedSlots) > 0 {
			res.ClosedCount += len(parsed.ClosedSlots)
		}
		res.ClosedWindows += len(parsed.ClosedWindowIds)
		res.RemainingSlots = append(res.RemainingSlots, parsed.RemainingSlots...)
	}
	return res
}

func (s *Server) startIdleTabReaper(ctx context.Context) {
	ttl := configuredIdleTabTTL()
	if ttl <= 0 {
		return
	}
	s.reaperWG.Add(1)
	go func() {
		defer s.reaperWG.Done()
		ticker := time.NewTicker(idleTabReaperPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reap := s.closeIdleWebLLMWorkers(ttl, false, false)
				if reap.ClosedCount > 0 || reap.ClosedWindows > 0 {
					slog.Info("reclaimed idle chrome worker tabs",
						"closedTabs", reap.ClosedCount,
						"closedWindows", reap.ClosedWindows,
						"closedSlots", reap.ClosedSlots,
						"idleTTL", ttl.String(),
					)
				}
			}
		}
	}()
}

// handleDirectClose closes the Chrome browser tab(s) for a specific session or all idle sessions,
// without deleting the SQLite conversation history (next message seamlessly reopens the thread).
func (s *Server) handleDirectClose(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Room        string `json:"room,omitempty"`
		Actor       string `json:"actor,omitempty"`
		All         bool   `json:"all,omitempty"`
		IdleMinutes int    `json:"idleMinutes,omitempty"`
		Force       bool   `json:"force,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	actor := strings.TrimSpace(req.Actor)
	if actor != "" && !req.All {
		room := protocol.NormalizeTaskID(req.Room)
		slot := room + ":" + actor
		if s.direct != nil {
			if cur, ok := s.direct.PeekSession(room, actor); ok && strings.TrimSpace(cur.WorkerSlot) != "" {
				slot = strings.TrimSpace(cur.WorkerSlot)
			}
		}
		closed := s.closeWebLLMSlot(s.resolveAccountExtBridge(), slot)
		if !closed && slot != room+":"+actor {
			closed = s.closeWebLLMSlot(s.resolveAccountExtBridge(), room+":"+actor)
		}
		writeOK(w, map[string]any{
			"closed": closed,
			"room":   room,
			"actor":  actor,
			"slot":   slot,
		})
		return
	}

	if req.All {
		reap := s.closeIdleWebLLMWorkers(0, true, req.Force)
		writeOK(w, reap)
		return
	}

	mins := req.IdleMinutes
	if mins <= 0 {
		mins = defaultIdleTabTTLMinutes
	}
	reap := s.closeIdleWebLLMWorkers(time.Duration(mins)*time.Minute, false, req.Force)
	writeOK(w, reap)
}

// handleDirectPrune archives cold/idle sessions (older than idleMinutes, skipping running & pinned)
// and reclaims their Chrome worker tabs across all connected profiles.
func (s *Server) handleDirectPrune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IdleMinutes   int    `json:"idleMinutes,omitempty"`
		All           bool   `json:"all,omitempty"`
		IncludePinned bool   `json:"includePinned,omitempty"`
		Room          string `json:"room,omitempty"`
		Reason        string `json:"reason,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	mins := req.IdleMinutes
	if mins <= 0 && !req.All {
		mins = 30
	}
	cutoff := time.Now().UTC().Add(-time.Duration(mins) * time.Minute)
	filterRoom := strings.TrimSpace(req.Room)
	if filterRoom != "" {
		filterRoom = protocol.NormalizeTaskID(filterRoom)
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "pruned idle session"
	}

	archived := make([]string, 0)
	skippedRunning := 0
	skippedPinned := 0
	sessions := s.direct.List()
	for _, sess := range sessions {
		if filterRoom != "" && sess.Room != filterRoom {
			continue
		}
		if sess.Running || sess.Compacting || s.isActorBusy(sess.Room, sess.Actor) {
			skippedRunning++
			continue
		}
		if sess.Pinned && !req.IncludePinned {
			skippedPinned++
			continue
		}
		if !req.All {
			ts := strings.TrimSpace(sess.UpdatedAt)
			if parsed, err := time.Parse(time.RFC3339, ts); err == nil && parsed.After(cutoff) {
				continue
			}
		}
		if entry, err := s.archiveDirectSession(sess.Room, sess.Actor, reason); err == nil && entry != nil {
			archived = append(archived, sess.Room+":"+sess.Actor)
		}
	}

	// Also sweep any leftover idle/orphaned Chrome worker tabs across all connected profiles.
	var tabReap IdleTabReapResult
	if req.All {
		tabReap = s.closeIdleWebLLMWorkers(0, true, false)
	} else {
		tabReap = s.closeIdleWebLLMWorkers(time.Duration(mins)*time.Minute, false, false)
	}

	remaining := len(s.direct.List())
	writeOK(w, map[string]any{
		"archivedCount":     len(archived),
		"archivedSessions":  archived,
		"skippedRunning":    skippedRunning,
		"skippedPinned":     skippedPinned,
		"closedTabsCount":   tabReap.ClosedCount,
		"closedWindows":     tabReap.ClosedWindows,
		"closedSlots":       tabReap.ClosedSlots,
		"remainingSessions": remaining,
	})
}

// handleExtClose closes Chrome worker tabs/windows via extension bridge across all connected profiles.
func (s *Server) handleExtClose(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slot        string `json:"slot,omitempty"`
		All         bool   `json:"all,omitempty"`
		IdleMinutes int    `json:"idleMinutes,omitempty"`
		Force       bool   `json:"force,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	if slot := strings.TrimSpace(req.Slot); slot != "" {
		closed := s.closeWebLLMSlot(s.resolveAccountExtBridge(), slot)
		writeOK(w, map[string]any{
			"closed": closed,
			"slot":   slot,
		})
		return
	}
	if req.All {
		writeOK(w, s.closeIdleWebLLMWorkers(0, true, req.Force))
		return
	}
	mins := req.IdleMinutes
	if mins <= 0 {
		mins = defaultIdleTabTTLMinutes
	}
	writeOK(w, s.closeIdleWebLLMWorkers(time.Duration(mins)*time.Minute, false, req.Force))
}
