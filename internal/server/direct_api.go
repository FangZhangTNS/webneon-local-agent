package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

var (
	webLLMInspectTimeoutNS      atomic.Int64
	webLLMInspectRetryTimeoutNS atomic.Int64
	webLLMInspectRetryDelayNS   atomic.Int64
)

func init() {
	webLLMInspectTimeoutNS.Store(int64(10 * time.Second))
	webLLMInspectRetryTimeoutNS.Store(int64(15 * time.Second))
	webLLMInspectRetryDelayNS.Store(int64(1500 * time.Millisecond))
}

func getWebLLMInspectTimeout() time.Duration {
	if d := time.Duration(webLLMInspectTimeoutNS.Load()); d > 0 {
		return d
	}
	return 10 * time.Second
}

func getWebLLMInspectRetryTimeout() time.Duration {
	if d := time.Duration(webLLMInspectRetryTimeoutNS.Load()); d > 0 {
		return d
	}
	return 15 * time.Second
}

func getWebLLMInspectRetryDelay() time.Duration {
	if d := time.Duration(webLLMInspectRetryDelayNS.Load()); d >= 0 {
		return d
	}
	return 1500 * time.Millisecond
}

func (s *Server) handleDirectSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	rawSessions := s.direct.List()
	sessions := make([]protocol.DirectSession, 0, len(rawSessions))
	for _, sess := range rawSessions {
		if sess.Backend == "" {
			sess.Backend = protocol.BackendWebLLM
		}
		s.attachDirectLocalDB(&sess)
		sess.OnlineStatus = s.computeOnlineStatus(sess)
		sanitizeDirectSessionForAPI(&sess)
		sessions = append(sessions, sess)
	}
	// Stable sort: pinned first (pinnedAt desc), then running, then updatedAt desc, then key.
	for i := 0; i < len(sessions); i++ {
		for j := i + 1; j < len(sessions); j++ {
			a, b := sessions[i], sessions[j]
			swap := false
			if a.Pinned != b.Pinned {
				swap = b.Pinned
			} else if a.Pinned && a.PinnedAt != b.PinnedAt {
				swap = b.PinnedAt > a.PinnedAt
			} else if a.Running != b.Running {
				swap = b.Running
			} else if a.UpdatedAt != b.UpdatedAt {
				swap = b.UpdatedAt > a.UpdatedAt
			} else {
				swap = b.Key < a.Key
			}
			if swap {
				sessions[i], sessions[j] = sessions[j], sessions[i]
			}
		}
	}

	dataDir := s.paths.ConfigDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = state.DefaultConfigDir()
	}
	_, wgPath := state.EnsureAgentRuleFiles(dataDir)
	var resp protocol.DirectSessionsResponse
	resp.Sessions = sessions
	resp.Config.DataDir = dataDir
	resp.Config.WebLLMAgentsPath = wgPath
	writeOK(w, resp)
}

func (s *Server) handleDirectHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	room := protocol.NormalizeTaskID(r.URL.Query().Get("room"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor query parameter is required")
		return
	}
	sess, msgs, liveSteps, liveDelta := s.direct.HistoryWithLive(room, actor)
	s.enrichDirectSessionFromSeat(&sess)
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if lim, err := strconv.Atoi(rawLimit); err == nil && lim > 0 && len(msgs) > lim {
			msgs = msgs[len(msgs)-lim:]
		}
	}
	for i := range msgs {
		if strings.TrimSpace(msgs[i].Error) != "" {
			msgs[i].Error = formatFriendlyDirectError(msgs[i].Error)
		}
	}
	writeOK(w, protocol.DirectHistoryResponse{
		Session:   sess,
		Messages:  msgs,
		LiveSteps: liveSteps,
		LiveDelta: liveDelta,
	})
}

func (s *Server) handleDirectStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	room := protocol.NormalizeTaskID(r.URL.Query().Get("room"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor query parameter is required")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "STREAM_UNSUPPORTED", "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub, sess, inFlightSteps, inFlightDelta := s.direct.SubscribeWithSnapshot(room, actor)
	defer unsub()

	// Emit current session snapshot immediately so UI syncs running/cwd state.
	s.enrichDirectSessionFromSeat(&sess)
	initEv := protocol.DirectStreamEvent{Type: "session", Key: sess.Key, Session: &sess}
	if b, err := json.Marshal(initEv); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	if sess.Running {
		for i := range inFlightSteps {
			st := inFlightSteps[i]
			stepEv := protocol.DirectStreamEvent{Type: "step", Key: sess.Key, Session: &sess, Step: &st}
			if b, err := json.Marshal(stepEv); err == nil {
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
		if inFlightDelta != "" {
			deltaEv := protocol.DirectStreamEvent{Type: "delta", Key: sess.Key, Delta: inFlightDelta}
			if b, err := json.Marshal(deltaEv); err == nil {
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	}
	if s.approvals != nil {
		for _, req := range s.approvals.Pending(sess.Key) {
			apEv := protocol.DirectStreamEvent{Type: "approval_requested", Key: sess.Key, Approval: req}
			if b, err := json.Marshal(apEv); err == nil {
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
	}

	rc := http.NewResponseController(w)
	writeSSE := func(frame string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := fmt.Fprint(w, frame)
		if err == nil {
			flusher.Flush()
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return err == nil
	}

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if !writeSSE(": ping\n\n") {
				return
			}
		case ev := <-ch:
			if ev.Session != nil {
				sessCopy := *ev.Session
				if ev.Type == "done" || ev.Type == "error" {
					sessCopy.Running = false
				}
				s.enrichDirectSessionFromSeat(&sessCopy)
				if ev.Type == "done" || ev.Type == "error" {
					sessCopy.Running = false
					if sessCopy.OnlineStatus == "working" {
						sessCopy.OnlineStatus = s.computeOnlineStatus(sessCopy)
					}
				}
				ev.Session = &sessCopy
			}
			if strings.TrimSpace(ev.Error) != "" {
				ev.Error = formatFriendlyDirectError(ev.Error)
			}
			if ev.Message != nil && strings.TrimSpace(ev.Message.Error) != "" {
				msgCopy := *ev.Message
				msgCopy.Error = formatFriendlyDirectError(msgCopy.Error)
				ev.Message = &msgCopy
			}
			if b, err := json.Marshal(ev); err == nil {
				if !writeSSE(fmt.Sprintf("data: %s\n\n", b)) {
					return
				}
			}
		}
	}
}

func (s *Server) handleDirectAbort(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectAbortRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	sess, _ := s.direct.History(room, actor)
	slot := nonEmptyStr(sess.WorkerSlot, room+":"+actor)
	aborted := s.direct.Abort(room, actor)
	s.stopWebLLMWorker(slot)
	if s.cancelWGRunKey(room, actor) {
		aborted = true
	}
	writeOK(w, protocol.DirectAbortResponse{
		Room:    room,
		Actor:   actor,
		Aborted: aborted,
		Message: "abort signal delivered",
	})
}

func (s *Server) enrichDirectSessionFromSeat(sess *protocol.DirectSession) {
	if sess == nil {
		return
	}
	if sess.Backend == "" {
		sess.Backend = protocol.BackendWebLLM
	}
	s.attachDirectLocalDB(sess)
	sess.OnlineStatus = s.computeOnlineStatus(*sess)
	sanitizeDirectSessionForAPI(sess)
}

const extNotConnectedFriendlyMsg = "Chrome extension is not connected. Load and enable the WebNeon extension in Chrome (open the extension directory from the Accounts tab)."

func formatFriendlyDirectErrorFromErr(err error) string {
	if err == nil {
		return ""
	}
	if de, ok := protocol.AsDomainError(err); ok {
		switch de.Code {
		case "EXT_NOT_CONNECTED":
			return extNotConnectedFriendlyMsg
		case "NO_PAID_ACCOUNT":
			return "No eligible paid account slot is available. Add or switch to a Plus / Pro / Ultra slot in Account Slots."
		case "NOT_NEON_TASK_MODE":
			return "Current browser worker tab is not in Task mode (Neon). Switch mode in the browser tab and retry."
		case "TURN_IN_PROGRESS":
			if msg := strings.TrimSpace(de.Message); msg != "" {
				return msg
			}
			return "This session is already running a turn. Wait for completion or click Stop first."
		case "GEMINI_LOGIN_REQUIRED":
			return "Browser session sign-in expired. Sign in again in Chrome and retry."
		case "QUOTA_EXHAUSTED":
			return "Current slot quota is exhausted. Switch to another available slot in Account Slots and retry."
		case "BACKEND_DISABLED":
			if msg := strings.TrimSpace(de.Message); msg != "" {
				return msg
			}
		}
	}
	return formatFriendlyDirectError(err.Error())
}

func formatFriendlyDirectError(raw string) string {
	msg := strings.TrimSpace(raw)
	if msg == "" {
		return ""
	}
	low := strings.ToLower(msg)
	if strings.HasPrefix(low, "error:") {
		msg = strings.TrimSpace(msg[len("error:"):])
		low = strings.ToLower(msg)
	}
	switch {
	case strings.Contains(low, "submit_unknown"):
		return "SUBMIT_UNKNOWN: Delivery is unconfirmed. Check the original conversation before resending."
	case strings.Contains(low, "upload_unknown"):
		return "UPLOAD_UNKNOWN: Attachment delivery is unconfirmed. Check the original tab before uploading again."
	case strings.Contains(low, "ext_not_connected") ||
		strings.Contains(low, "chrome extension is not connected") ||
		strings.Contains(low, "extension bridge not connected"):
		return extNotConnectedFriendlyMsg
	case strings.Contains(low, "no_paid_account"):
		return "No eligible paid account slot is available. Add or switch to a Plus / Pro / Ultra slot in Account Slots."
	case strings.Contains(low, "not_neon_task_mode"):
		return "Current browser worker tab is not in Task mode (Neon). Switch mode in the browser tab and retry."
	case strings.HasPrefix(low, "turn_in_progress:"):
		rest := strings.TrimSpace(msg[len("turn_in_progress:"):])
		if rest != "" {
			return rest
		}
		return "This session is already running a turn. Wait for completion or click Stop first."
	case strings.HasPrefix(low, "backend_summon_disabled:"):
		rest := strings.TrimSpace(msg[len("backend_summon_disabled:"):])
		if rest != "" {
			return rest
		}
	case strings.HasPrefix(low, "backend_unavailable:"):
		rest := strings.TrimSpace(msg[len("backend_unavailable:"):])
		if rest != "" {
			return rest
		}
	case strings.HasPrefix(low, "invalid_cwd:"):
		return "Working directory is invalid or does not exist. Use /cwd to select a valid directory."
	case strings.HasPrefix(low, "spawn_failed:"):
		rest := strings.TrimSpace(msg[len("spawn_failed:"):])
		if rest != "" {
			return "Failed to start local runtime process: " + rest
		}
	case low == "turn aborted":
		return "Turn aborted by user."
	}
	return msg
}

func sanitizeDirectSessionForAPI(sess *protocol.DirectSession) {
	if sess == nil {
		return
	}
	lm := strings.TrimSpace(sess.LastMessage)
	if lm == "" {
		return
	}
	low := strings.ToLower(lm)
	if strings.HasPrefix(low, "error:") ||
		strings.Contains(low, "ext_not_connected") ||
		strings.Contains(low, "port 17325") {
		sess.LastMessage = truncatePreviewText("Send failed: "+formatFriendlyDirectError(lm), 160)
	}
}

func (s *Server) attachDirectLocalDB(sess *protocol.DirectSession) {
	if sess == nil || s.direct == nil {
		return
	}
	convMsgs := s.direct.ConversationMessageCount(sess.Room, sess.Actor)
	if sum := s.direct.WebLLMDBSummary(sess.Room, sess.Actor); sum != nil {
		cp := *sum
		if cp.MessageCount == 0 && convMsgs > 0 {
			cp.MessageCount = convMsgs
		}
		sess.LocalDB = &cp
		if sess.MessageCount == 0 && cp.MessageCount > 0 {
			sess.MessageCount = cp.MessageCount
		}
		return
	}
	if strings.EqualFold(strings.TrimSpace(sess.Backend), protocol.BackendWebLLM) {
		sess.LocalDB = &protocol.DirectLocalDBSummary{
			SessionID:    state.DirectKey(sess.Room, sess.Actor),
			SyncStatus:   state.WebLLMSyncLocalOnly,
			MessageCount: convMsgs,
		}
	}
}

func isTransientInspectTimeoutErr(parentCtx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "slot_not_found") ||
		strings.Contains(low, "ext_not_connected") ||
		strings.Contains(low, "tab_not_found") ||
		strings.Contains(low, "window_not_found") {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(low, "ext_timeout") ||
		strings.Contains(low, "deadline exceeded") ||
		strings.Contains(low, "timeout")
}

func (s *Server) inspectWebLLMCloudSlot(ctx context.Context, br accountExtBridge, slot string) (*state.CloudInspectSnapshot, error) {
	if br == nil || !br.Status().Connected {
		return nil, protocol.ErrExtNotConnected("extension bridge not connected")
	}
	callOnce := func(timeout time.Duration) (*state.CloudInspectSnapshot, error) {
		inspectCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		raw, err := br.Call(inspectCtx, "worker.inspect", map[string]any{"slot": slot})
		if err != nil {
			return nil, err
		}
		var snap state.CloudInspectSnapshot
		if uErr := json.Unmarshal(raw, &snap); uErr != nil {
			return nil, fmt.Errorf("INVALID_INSPECT_JSON: %w", uErr)
		}
		return &snap, nil
	}

	snap, err := callOnce(getWebLLMInspectTimeout())
	if err != nil && isTransientInspectTimeoutErr(ctx, err) {
		delay := getWebLLMInspectRetryDelay()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, err
			case <-timer.C:
			}
		}
		return callOnce(getWebLLMInspectRetryTimeout())
	}
	return snap, err
}

func (s *Server) closeWebLLMSlot(br accountExtBridge, slot string) bool {
	return s.closeWebLLMSlotWithOpts(br, slot, false)
}

func (s *Server) closeWebLLMSlotWithOpts(br accountExtBridge, slot string, recycle bool) bool {
	slot = strings.TrimSpace(slot)
	if slot == "" || br == nil || !br.Status().Connected {
		return false
	}
	targetBR := br
	if _, alreadyScoped := br.(*profileScopedExtCaller); !alreadyScoped {
		targetBR = s.wrapExtForProfile(br, s.resolveProfileIDForSlot(slot))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	payload := map[string]any{"slot": slot}
	if recycle {
		payload["recycle"] = true
	}
	raw, err := targetBR.Call(ctx, "worker.close", payload)
	if err != nil {
		return false
	}
	var res struct {
		Closed bool `json:"closed"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.Closed
}

func (s *Server) computeOnlineStatus(sess protocol.DirectSession) string {
	if sess.Running || sess.Compacting {
		return "working"
	}
	if busy, _ := s.activeRunInfo(sess.Room, sess.Actor); busy {
		return "working"
	}
	if br := s.resolveAccountExtBridge(); br != nil && br.Status().Connected {
		return "direct-ready"
	}
	return "offline"
}

func (s *Server) stopWebLLMWorker(slot string) {
	br := s.resolveAccountExtBridge()
	if br == nil || !br.Status().Connected {
		return
	}
	targetBR := s.wrapExtForProfile(br, s.resolveProfileIDForSlot(slot))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, _ = targetBR.Call(ctx, "worker.stop", map[string]any{"slot": slot})
}

func nonEmptyStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func resolveValidDir(candidates ...string) string {
	for _, raw := range candidates {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		if abs, err := filepath.Abs(c); err == nil {
			c = abs
		}
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			return c
		}
	}
	return ""
}

func (s *Server) resolveRoomCWD(roomID string) string {
	if s != nil && s.projects != nil && strings.TrimSpace(roomID) != "" {
		if p, ok := s.projects.Find(roomID); ok && strings.TrimSpace(p.Path) != "" {
			return p.Path
		}
	}
	return ""
}

func resolveRoomDir(target string) string {
	t := strings.TrimSpace(target)
	if t == "" || strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") {
		return ""
	}
	info, err := os.Stat(t)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return t
	}
	return filepath.Dir(t)
}

func stripAconfHeaderLines(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.HasPrefix(l, "[aconf] summoned ") {
			continue
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func extractSessionIDFromJSONL(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		for _, k := range []string{"session_id", "sessionId", "thread_id"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}
