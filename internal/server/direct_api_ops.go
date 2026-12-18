package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func (s *Server) handleDirectCommand(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectCommandRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	raw := strings.TrimSpace(req.Command)
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "command is required")
		return
	}
	parts := strings.Fields(raw)
	cmd := strings.ToLower(parts[0])
	arg := strings.TrimSpace(strings.TrimPrefix(raw, parts[0]))

	switch cmd {
	case "/clear", "/new", "/reset":
		cur, _ := s.direct.History(room, actor)
		slot := nonEmptyStr(cur.WorkerSlot, room+":"+actor)
		s.cancelWGRunKey(room, actor)
		if s.approvals != nil {
			s.approvals.ClearSession(state.DirectKey(room, actor))
		}
		if cur.Backend == protocol.BackendWebLLM {
			s.stopWebLLMWorker(slot)
			s.closeWebLLMSlot(s.resolveAccountExtBridge(), slot)
		}
		sess := s.direct.Reset(room, actor)
		s.enrichDirectSessionFromSeat(&sess)
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  "Session cleared. The next turn will open a fresh conversation and re-inject context.",
			Session: sess,
		})
	case "/compact":
		cur, _ := s.direct.History(room, actor)
		s.enrichDirectSessionFromSeat(&cur)
		if strings.EqualFold(cur.Backend, protocol.BackendWebLLM) && cur.Bootstrapped {
			if !s.direct.TryBeginCompaction(room, actor) {
				writeStateError(w, protocol.ErrTurnInProgress("This session is currently running a turn or compacting. Wait for completion or click Stop first."))
				return
			}
			defer s.direct.EndCompaction(room, actor)
			nextSess, _, summaryPath, compErr := s.rolloverCompactWebLLM(r.Context(), room, actor, "Manual /compact rollover into a fresh session")
			if compErr != nil {
				writeErr(w, http.StatusInternalServerError, "COMPACT_FAILED", compErr.Error())
				return
			}
			out := "Previous browser session closed and compaction summary generated. The next turn will open a fresh session with all SKILL and AGENTS.md rules reloaded."
			if summaryPath != "" {
				out += "\nSummary file: " + summaryPath
			}
			writeOK(w, protocol.DirectCommandResponse{
				OK:      true,
				Command: cmd,
				Output:  out,
				Session: nextSess,
			})
			return
		}
		if _, isProv := parseProviderBackend(cur.Backend); isProv {
			if !s.direct.TryBeginCompaction(room, actor) {
				writeStateError(w, protocol.ErrTurnInProgress("This session is currently running a turn or compacting. Wait for completion or click Stop first."))
				return
			}
			defer s.direct.EndCompaction(room, actor)
			nextSess, compacted, summaryPath, compErr := s.compactProviderSession(r.Context(), room, actor, "Manual /compact structured summarization")
			if compErr != nil {
				writeErr(w, http.StatusInternalServerError, "COMPACT_FAILED", compErr.Error())
				return
			}
			outMsg := "Too few uncompacted turns in this session; compaction not needed."
			if compacted > 0 {
				outMsg = fmt.Sprintf("Compacted %d earlier messages via structured LLM summary (history preserved losslessly; recent turns kept verbatim).", compacted)
				if summaryPath != "" {
					outMsg += "\nSummary file: " + summaryPath
				}
			}
			writeOK(w, protocol.DirectCommandResponse{
				OK:        true,
				Command:   cmd,
				LocalOnly: true,
				Output:    outMsg,
				Session:   nextSess,
			})
			return
		}
		sess, compacted, err := s.direct.Compact(room, actor, 6)
		if err != nil {
			writeStateError(w, err)
			return
		}
		outMsg := "Too few turns in this session; compaction not needed."
		if compacted > 0 {
			outMsg = fmt.Sprintf("Compacted %d earlier messages while keeping recent turns.", compacted)
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  outMsg,
			Session: sess,
		})
	case "/cwd", "/cd":
		curSess, _ := s.direct.History(room, actor)
		if arg == "" {
			writeOK(w, protocol.DirectCommandResponse{OK: true, Command: cmd, Output: "Current CWD: " + curSess.CWD, Session: curSess})
			return
		}
		targetDir := arg
		if !filepath.IsAbs(targetDir) && curSess.CWD != "" {
			targetDir = filepath.Join(curSess.CWD, targetDir)
		}
		abs, err := filepath.Abs(targetDir)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_CWD", err.Error())
			return
		}
		if info, statErr := os.Stat(abs); statErr != nil || !info.IsDir() {
			writeErr(w, http.StatusBadRequest, "INVALID_CWD", fmt.Sprintf("directory does not exist: %s", abs))
			return
		}
		sess := s.direct.Configure(room, actor, "", "", abs, "", "")
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  "CWD changed to " + abs,
			Session: sess,
		})
	case "/mode":
		mode := strings.ToLower(strings.TrimSpace(arg))
		if mode != "ssh" && mode != "sandbox" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "usage: /mode ssh | /mode sandbox")
			return
		}
		sess := s.direct.Configure(room, actor, "", "", "", mode, "")
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  "Bridge mode set to " + mode,
			Session: sess,
		})
	case "/provider", "/backend":
		fields := strings.Fields(arg)
		curSess, _ := s.direct.History(room, actor)
		if len(fields) == 0 {
			writeOK(w, protocol.DirectCommandResponse{
				OK:        true,
				Command:   cmd,
				LocalOnly: true,
				Output:    fmt.Sprintf("Current backend: %s (model: %s). Usage: /provider webllm | /provider <id> [model]", nonEmptyStr(curSess.Backend, protocol.BackendWebLLM), nonEmptyStr(curSess.Model, "default")),
				Session:   curSess,
			})
			return
		}
		target := strings.TrimSpace(fields[0])
		modelOverride := ""
		if len(fields) >= 2 {
			modelOverride = strings.TrimSpace(fields[1])
		}
		nextBackend := protocol.BackendWebLLM
		if !strings.EqualFold(target, protocol.BackendWebLLM) {
			provID := strings.TrimPrefix(strings.TrimPrefix(target, "provider:"), "PROVIDER:")
			if _, cfg, err := s.llmStore.Resolve(provID); err != nil {
				writeErr(w, http.StatusBadRequest, "INVALID_PROVIDER", err.Error())
				return
			} else {
				nextBackend = "provider:" + cfg.ID
				if modelOverride == "" {
					modelOverride = cfg.DefaultModel
				}
			}
		}
		sess := s.direct.Configure(room, actor, nextBackend, "", "", "", modelOverride)
		writeOK(w, protocol.DirectCommandResponse{
			OK:        true,
			Command:   cmd,
			LocalOnly: true,
			Output:    fmt.Sprintf("Session backend switched to %s (model: %s)", nextBackend, nonEmptyStr(sess.Model, "default")),
			Session:   sess,
		})
	case "/policy", "/security":
		curSess, _ := s.direct.History(room, actor)
		if strings.TrimSpace(arg) == "" {
			pol := s.approvals.Policy()
			writeOK(w, protocol.DirectCommandResponse{
				OK:        true,
				Command:   cmd,
				LocalOnly: true,
				Output:    fmt.Sprintf("Security policy: mode=%s timeout=%ds. Usage: /policy auto|ask|read-only", pol.Mode, pol.ApprovalTimeoutSec),
				Session:   curSess,
			})
			return
		}
		pol := s.approvals.Policy()
		mode, err := approval.NormalizeMode(arg)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
			return
		}
		pol.Mode = mode
		updated, err := s.approvals.UpdatePolicy(pol)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
			return
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:        true,
			Command:   cmd,
			LocalOnly: true,
			Output:    fmt.Sprintf("Security policy updated to mode=%s", updated.Mode),
			Session:   curSess,
		})
	case "/abort", "/stop":
		prev, _ := s.direct.PeekSession(room, actor)
		slot := nonEmptyStr(prev.WorkerSlot, room+":"+actor)
		aborted := s.direct.Abort(room, actor)
		s.stopWebLLMWorker(slot)
		if s.cancelWGRunKey(room, actor) {
			aborted = true
		}
		sess, _ := s.direct.History(room, actor)
		msg := "No active turn."
		if aborted {
			msg = "Active turn aborted."
		}
		writeOK(w, protocol.DirectCommandResponse{OK: true, Command: cmd, Output: msg, Session: sess})
	case "/undo", "/retract":
		sess, removed := s.retractDirectTurn(room, actor)
		outMsg := "No messages available to undo."
		if removed > 0 {
			outMsg = fmt.Sprintf("Undid %d messages from the last turn.", removed)
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  outMsg,
			Session: sess,
		})
	case "/rename":
		newName := strings.TrimSpace(arg)
		if newName == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "usage: /rename <newName>")
			return
		}
		sess, err := s.renameDirectAgent(room, actor, newName)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "RENAME_FAILED", err.Error())
			return
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  fmt.Sprintf("Renamed %s -> %s (cache preserved; notice queued for next message).", actor, newName),
			Session: sess,
		})
	case "/archive":
		entry, err := s.archiveDirectSession(room, actor, arg)
		if err != nil {
			writeStateError(w, err)
			return
		}
		msg := "Session archived into project collection."
		if entry != nil {
			msg = fmt.Sprintf("Archived under project %q (%s).", entry.ProjectLabel, entry.ID)
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  msg,
			Session: protocol.DirectSession{Room: room, Actor: actor},
		})
	case "/export":
		md := s.direct.ExportMarkdown(room, actor)
		sess, _ := s.direct.History(room, actor)
		writeOK(w, protocol.DirectCommandResponse{
			OK:       true,
			Command:  cmd,
			Output:   fmt.Sprintf("Exported %d characters of Markdown transcript.", len(md)),
			Markdown: md,
			Session:  sess,
		})
	case "/fork":
		newName := strings.TrimSpace(arg)
		if newName == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "usage: /fork <new-session-name>")
			return
		}
		forked, err := s.direct.Fork(room, actor, room, newName, 0)
		if err != nil {
			writeStateError(w, err)
			return
		}
		s.enrichDirectSessionFromSeat(&forked)
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  fmt.Sprintf("Forked %s into new branch session %s (%d messages preserved).", actor, newName, forked.MessageCount),
			Session: forked,
		})
	case "/rollback":
		sess, _ := s.direct.History(room, actor)
		res, err := s.checkpoints.Rollback(state.DirectKey(room, actor), strings.TrimSpace(arg))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "ROLLBACK_FAILED", err.Error())
			return
		}
		out := fmt.Sprintf("Rolled back checkpoint %s: restored %d file(s), recycled %d new file(s).", res.CheckpointID, len(res.Restored), len(res.Recycled))
		if len(res.Skipped) > 0 {
			out += fmt.Sprintf(" Skipped: %s", strings.Join(res.Skipped, ", "))
		}
		writeOK(w, protocol.DirectCommandResponse{
			OK:        true,
			Command:   cmd,
			LocalOnly: true,
			Output:    out,
			Session:   sess,
		})
	case "/help":
		sess, _ := s.direct.History(room, actor)
		writeOK(w, protocol.DirectCommandResponse{
			OK:      true,
			Command: cmd,
			Output:  "Slash commands: /clear · /compact · /rollback [cp-id] · /fork <name> · /undo · /rename <name> · /archive · /cwd <dir> · /mode ssh|sandbox · /provider webllm|<id> [model] · /policy auto|ask|read-only · /abort · /export · or any custom /<plugin-command> / /<prompt-template>",
			Session: sess,
		})
	default:
		// Check pi-style custom Plugin Commands and Prompt Templates (*.md)
		curSess, _ := s.direct.History(room, actor)
		wsDir := resolveValidDir(curSess.CWD, s.resolveRoomCWD(room))
		projName := room
		if s.projects != nil {
			if p, ok := s.projects.Find(room); ok && p.Name != "" {
				projName = p.Name
			}
		}
		out, modeOverride, sendAsPrompt, matched, execErr := state.ExecuteSlashCommand(r.Context(), s.paths.ConfigDir, wsDir, projName, cmd, arg)
		if execErr != nil {
			writeErr(w, http.StatusBadRequest, "COMMAND_FAILED", execErr.Error())
			return
		}
		if matched {
			writeOK(w, protocol.DirectCommandResponse{
				OK:        true,
				Command:   cmd,
				Output:    out,
				Markdown:  modeOverride, // optional mode override hint for caller
				LocalOnly: !sendAsPrompt,
				Session:   curSess,
			})
			return
		}
		writeErr(w, http.StatusBadRequest, "UNKNOWN_COMMAND", fmt.Sprintf("unknown slash command %q; try /help", cmd))
	}
}

func (s *Server) retractDirectTurn(room, actor string) (protocol.DirectSession, int) {
	room = protocol.NormalizeTaskID(strings.TrimSpace(room))
	actor = strings.TrimSpace(actor)
	sess, _ := s.direct.History(room, actor)
	s.enrichDirectSessionFromSeat(&sess)
	s.cancelWGRunKey(room, actor)
	br := s.resolveAccountExtBridge()
	if sess.Backend == protocol.BackendWebLLM && br != nil && br.Status().Connected {
		slot := nonEmptyStr(sess.WorkerSlot, room+":"+actor)
		profileID := s.resolveProfileIDForSession(room, actor, slot)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = callExtWithProfile(ctx, br, profileID, "worker.retract", map[string]any{
			"slot":      slot,
			"resetSlot": true,
		})
		cancel()
	}
	updated, removed := s.direct.RetractLastTurn(room, actor)
	s.enrichDirectSessionFromSeat(&updated)
	return updated, removed
}

func (s *Server) renameDirectAgent(room, oldActor, newActor string) (protocol.DirectSession, error) {
	sess, err := s.direct.Rename(room, oldActor, newActor)
	if err != nil {
		return protocol.DirectSession{}, err
	}
	s.enrichDirectSessionFromSeat(&sess)
	return sess, nil
}

func (s *Server) archiveDirectSession(room, actor, reason string) (*protocol.DirectArchiveEntry, error) {
	return s.archiveDirectSessionWithOpts(room, actor, reason, true)
}

func (s *Server) archiveDirectSessionWithOpts(room, actor, reason string, closeTab bool) (*protocol.DirectArchiveEntry, error) {
	room = protocol.NormalizeTaskID(strings.TrimSpace(room))
	actor = strings.TrimSpace(actor)
	slot := room + ":" + actor
	projectLabel := ""
	if s.projects != nil {
		if p, ok := s.projects.Find(room); ok && strings.TrimSpace(p.Name) != "" {
			projectLabel = p.Name
		}
	}
	if s.direct != nil {
		if cur, ok := s.direct.PeekSession(room, actor); ok {
			if strings.TrimSpace(cur.WorkerSlot) != "" {
				slot = strings.TrimSpace(cur.WorkerSlot)
			}
			if projectLabel == "" && strings.TrimSpace(cur.CWD) != "" {
				projectLabel = filepath.Base(filepath.Clean(cur.CWD))
			}
		}
	}
	if projectLabel == "" {
		projectLabel = room
	}
	if closeTab {
		s.stopWebLLMWorker(slot)
		s.closeWebLLMSlot(s.resolveAccountExtBridge(), slot)
		if slot != room+":"+actor {
			s.closeWebLLMSlot(s.resolveAccountExtBridge(), room+":"+actor)
		}
	}
	s.cancelWGRunKey(room, actor)
	if s.approvals != nil {
		s.approvals.ClearSession(state.DirectKey(room, actor))
	}
	return s.direct.Archive(room, actor, projectLabel, reason)
}

func (s *Server) handleDirectArchives(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	writeOK(w, s.direct.ListArchives())
}

func (s *Server) handleDirectArchiveCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Room   string `json:"room,omitempty"`
		Actor  string `json:"actor"`
		Reason string `json:"reason,omitempty"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	entry, err := s.archiveDirectSession(room, strings.TrimSpace(req.Actor), req.Reason)
	if err != nil {
		writeStateError(w, err)
		return
	}
	writeOK(w, map[string]any{"archived": entry != nil, "entry": entry})
}

func (s *Server) handleDirectArchiveMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	archiveID := strings.TrimSpace(r.URL.Query().Get("id"))
	if archiveID == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id query parameter is required")
		return
	}
	entry, sess, msgs, err := s.direct.ReadArchive(archiveID)
	if err != nil {
		writeStateError(w, err)
		return
	}
	if msgs == nil {
		msgs = []protocol.DirectMessage{}
	}
	writeOK(w, struct {
		OK         bool                     `json:"ok"`
		ID         string                   `json:"id"`
		Title      string                   `json:"title"`
		Actor      string                   `json:"actor"`
		Room       string                   `json:"room"`
		Backend    string                   `json:"backend"`
		ArchivedAt string                   `json:"archivedAt"`
		Messages   []protocol.DirectMessage `json:"messages"`
	}{
		OK:         true,
		ID:         nonEmptyStr(entry.ID, archiveID),
		Title:      nonEmptyStr(entry.Title, sess.Title),
		Actor:      nonEmptyStr(entry.Actor, sess.Actor),
		Room:       nonEmptyStr(entry.Room, sess.Room),
		Backend:    nonEmptyStr(entry.Backend, sess.Backend),
		ArchivedAt: entry.ArchivedAt,
		Messages:   msgs,
	})
}

func (s *Server) handleDirectArchiveRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	sess, msgs, err := s.direct.RestoreArchive(req.ID)
	if err != nil {
		writeStateError(w, err)
		return
	}
	s.enrichDirectSessionFromSeat(&sess)
	writeOK(w, protocol.DirectHistoryResponse{Session: sess, Messages: msgs})
}

func (s *Server) handleDirectRename(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectRenameRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	sess, err := s.renameDirectAgent(room, req.OldActor, req.NewActor)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "RENAME_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{"session": sess})
}

func (s *Server) handleDirectRetract(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectRetractRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if msgID := strings.TrimSpace(req.MessageID); msgID != "" {
		if actor == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
			return
		}
		sess, msg, ok := s.direct.RetractMessage(room, actor, msgID, "user")
		s.enrichDirectSessionFromSeat(&sess)
		removed := 0
		if ok {
			removed = 1
		}
		resp := map[string]any{
			"session":            sess,
			"removed":            removed,
			"retractedMessageId": msgID,
		}
		if msg != nil {
			resp["message"] = msg
		}
		writeOK(w, resp)
		return
	}
	sess, removed := s.retractDirectTurn(room, actor)
	writeOK(w, map[string]any{"session": sess, "removed": removed})
}

func (s *Server) handleDirectPin(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectPinRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	sess, ok := s.direct.SetPinned(room, actor, req.Pinned)
	if !ok {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	s.enrichDirectSessionFromSeat(&sess)
	writeOK(w, map[string]any{"session": sess})
}

func (s *Server) handleDirectRead(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectReadRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	sess, _ := s.direct.MarkRead(room, actor, req.Seq)
	s.enrichDirectSessionFromSeat(&sess)
	writeOK(w, map[string]any{"session": sess})
}

func validateDirectAvatarURL(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "default") || strings.EqualFold(v, "reset") {
		return v, true
	}
	if strings.ContainsAny(v, "\r\n\x00") {
		return "", false
	}
	low := strings.ToLower(v)
	switch {
	case strings.HasPrefix(low, "data:image/"):
		return v, true
	case strings.HasPrefix(low, "https://"), strings.HasPrefix(low, "http://"):
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return "", false
		}
		return v, true
	case strings.HasPrefix(v, "/api/"), strings.HasPrefix(v, "/avatars/"):
		if strings.HasPrefix(v, "//") || strings.Contains(v, "..") {
			return "", false
		}
		return v, true
	default:
		return "", false
	}
}

func (s *Server) handleDirectAvatar(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Room      string `json:"room,omitempty"`
		Actor     string `json:"actor"`
		AvatarURL string `json:"avatarUrl"`
	}
	if !readPost(w, r, &req, 4<<20) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "actor is required")
		return
	}
	avatarVal, ok := validateDirectAvatarURL(req.AvatarURL)
	if !ok {
		writeErr(w, http.StatusBadRequest, "INVALID_AVATAR_URL", "avatarUrl must be empty, data:image/, https://, http://, or /api/...")
		return
	}
	if strings.HasPrefix(strings.ToLower(avatarVal), "data:image/") && s.shots != nil {
		if saved, err := s.shots.SaveDataURL(avatarVal); err == nil {
			avatarVal = saved.URL
		}
	}
	sess := s.direct.SetAvatarURL(room, actor, avatarVal)
	s.enrichDirectSessionFromSeat(&sess)
	writeOK(w, map[string]any{"session": sess})
}

func (s *Server) handleDirectAgentRule(w http.ResponseWriter, r *http.Request) {
	agent := strings.TrimSpace(r.URL.Query().Get("agent"))
	if r.Method == http.MethodGet {
		if agent == "" {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "agent query parameter is required")
			return
		}
		p := state.AgentRuleFilePath("", agent)
		raw, _ := os.ReadFile(p)
		writeOK(w, map[string]any{"agent": agent, "path": p, "content": string(raw)})
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET, POST, or PUT required")
		return
	}
	var req struct {
		Agent   string `json:"agent"`
		Content string `json:"content"`
	}
	if !decodeJSONBody(w, r, &req, maxGlobalRuleBodyBytes) {
		return
	}
	if strings.TrimSpace(req.Agent) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "agent is required")
		return
	}
	p := state.AgentRuleFilePath("", req.Agent)
	updatedAt, status, wCode, wMsg := writeRuleFileWithBackup(p, req.Content)
	if status != 0 {
		writeErr(w, status, wCode, wMsg)
		return
	}
	writeOK(w, map[string]any{"agent": req.Agent, "path": p, "bytes": len(req.Content), "updatedAt": updatedAt})
}
