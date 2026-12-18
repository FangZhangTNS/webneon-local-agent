package state

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

// ConversationMessageCount returns the number of user/assistant messages in the direct thread
// without creating a ghost thread entry.
func (m *DirectChatManager) ConversationMessageCount(room, actor string) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return 0
	}
	return countConversationMessages(th.messages)
}

func countConversationMessages(msgs []protocol.DirectMessage) int {
	n := 0
	for _, msg := range msgs {
		if msg.Role == "user" || msg.Role == "assistant" {
			n++
		}
	}
	return n
}

func (m *DirectChatManager) unreadCountLocked(th *directThread) int {
	if th == nil {
		return 0
	}
	if m.sqlStore != nil && th.totalMessages > len(th.messages) {
		if len(th.messages) == 0 || th.session.LastReadSeq < th.messages[0].Seq {
			if n, err := m.sqlStore.CountUnread(th.session.Key, th.session.LastReadSeq); err == nil {
				return n
			}
		}
	}
	return computeUnreadCount(th.messages, th.session.LastReadSeq)
}

func computeUnreadCount(messages []protocol.DirectMessage, lastReadSeq int) int {
	unread := 0
	for _, msg := range messages {
		if msg.Role != "user" && !msg.Retracted && msg.Seq > lastReadSeq {
			unread++
		}
	}
	return unread
}

func nextDirectSeqLocked(th *directThread) int {
	if th == nil {
		return 1
	}
	maxSeq := th.maxSeq
	if th.totalMessages > maxSeq {
		maxSeq = th.totalMessages
	}
	if len(th.messages) > maxSeq {
		maxSeq = len(th.messages)
	}
	if n := len(th.messages); n > 0 && th.messages[n-1].Seq > maxSeq {
		maxSeq = th.messages[n-1].Seq
	}
	return maxSeq + 1
}

func maxDirectSeqLocked(th *directThread) int {
	if th == nil {
		return 0
	}
	maxSeq := th.maxSeq
	for _, msg := range th.messages {
		if msg.Seq > maxSeq {
			maxSeq = msg.Seq
		}
	}
	return maxSeq
}

func lastVisibleMessageLocked(th *directThread) string {
	if th == nil {
		return ""
	}
	for i := len(th.messages) - 1; i >= 0; i-- {
		msg := th.messages[i]
		if msg.Retracted {
			continue
		}
		if strings.TrimSpace(msg.Content) != "" {
			return truncateOneLine(msg.Content, 160)
		}
		if strings.TrimSpace(msg.Error) != "" {
			return truncateOneLine("error: "+msg.Error, 160)
		}
	}
	return ""
}

func cloneDirectMessage(msg protocol.DirectMessage) protocol.DirectMessage {
	cp := msg
	if len(msg.Attachments) > 0 {
		cp.Attachments = append([]string(nil), msg.Attachments...)
	}
	if len(msg.Steps) > 0 {
		cp.Steps = append([]protocol.DirectStep(nil), msg.Steps...)
	}
	if msg.ReplyTo != nil {
		refCopy := *msg.ReplyTo
		cp.ReplyTo = &refCopy
	}
	return cp
}

// SanitizeMessageReplyRef normalizes a MessageReplyRef and caps Excerpt to <= 180 runes.
func SanitizeMessageReplyRef(ref *protocol.MessageReplyRef) *protocol.MessageReplyRef {
	if ref == nil {
		return nil
	}
	out := &protocol.MessageReplyRef{
		ID:      strings.TrimSpace(ref.ID),
		Seq:     ref.Seq,
		Actor:   strings.TrimSpace(ref.Actor),
		Excerpt: truncateOneLineMax(ref.Excerpt, 180),
	}
	if out.ID == "" && out.Seq == 0 && out.Actor == "" && out.Excerpt == "" {
		return nil
	}
	return out
}

func sanitizeReplyRefLocked(th *directThread, ref *protocol.MessageReplyRef) *protocol.MessageReplyRef {
	out := SanitizeMessageReplyRef(ref)
	if out == nil {
		return nil
	}
	if th != nil && (out.Actor == "" || out.Excerpt == "") && (out.ID != "" || out.Seq > 0) {
		for i := len(th.messages) - 1; i >= 0; i-- {
			cand := th.messages[i]
			if cand.Retracted {
				continue
			}
			matched := (out.ID != "" && cand.ID == out.ID) || (out.ID == "" && out.Seq > 0 && uint64(cand.Seq) == out.Seq)
			if !matched {
				continue
			}
			if out.Seq == 0 {
				out.Seq = uint64(cand.Seq)
			}
			if out.Actor == "" {
				if cand.Role == "user" {
					out.Actor = "user"
				} else if cand.Role == "assistant" {
					out.Actor = th.session.Actor
				} else {
					out.Actor = cand.Role
				}
			}
			if out.Excerpt == "" {
				out.Excerpt = truncateOneLineMax(cand.Content, 180)
			}
			break
		}
	}
	return out
}

// History returns a read-only snapshot of one direct thread.
// For nonexistent threads it returns a zero-value copy and NEVER inserts into m.threads.
func (m *DirectChatManager) History(room, actor string) (protocol.DirectSession, []protocol.DirectMessage) {
	sess, msgs, _, _ := m.HistoryWithLive(room, actor)
	return sess, msgs
}

// HistoryWithLive returns a read-only snapshot of one direct thread along with
// any in-flight tool/shell steps and live delta text when a turn is currently running.
func (m *DirectChatManager) HistoryWithLive(room, actor string) (protocol.DirectSession, []protocol.DirectMessage, []protocol.DirectStep, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		r := protocol.NormalizeTaskID(strings.TrimSpace(room))
		a := strings.TrimSpace(actor)
		s := protocol.DirectSession{
			Key:        key,
			Room:       r,
			Actor:      a,
			WorkerSlot: m.allocateWorkerSlotLocked(r, a, ""),
			Mode:       m.initialModeLocked(r),
		}
		if m.wgDB != nil {
			if sum := m.wgDB.Summary(key); sum != nil {
				s.LocalDB = sum
			}
		}
		return s, []protocol.DirectMessage{}, nil, ""
	}
	s := m.sessionSummaryLocked(th)
	msgs := m.loadFullMessagesLocked(th)
	var liveSteps []protocol.DirectStep
	liveDelta := ""
	if th.session.Running {
		if len(th.inFlightSteps) > 0 {
			liveSteps = append([]protocol.DirectStep(nil), th.inFlightSteps...)
		}
		liveDelta = th.inFlightDelta
	}
	return s, msgs, liveSteps, liveDelta
}

// DirectTurnPrepareOptions bundles optional session reset, configuration, and user message
// fields to be applied atomically in PrepareAndBeginTurn.
type DirectTurnPrepareOptions struct {
	NewSession  bool
	Backend     string
	Title       string
	CWD         string
	FallbackCWD string
	Mode        string
	Model       string
	UserText    string
	Attachments []string
	ReplyTo     *protocol.MessageReplyRef
	Cancel      context.CancelFunc
}

// PrepareAndBeginTurn atomically checks that no turn or compaction is active, optionally resets
// the session (when opts.NewSession is true), applies configuration updates, and starts the turn
// under a single mutex critical section so concurrent /api/direct/send requests can never clobber
// an in-flight turn's state or configuration. When opts.NewSession resets a WebLLM session,
// slotToClose is returned so the caller can close the retired Chrome worker slot safely.
func (m *DirectChatManager) PrepareAndBeginTurn(room, actor string, opts DirectTurnPrepareOptions) (protocol.DirectSession, protocol.DirectMessage, uint64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	if th.compacting {
		return m.sessionSummaryLocked(th), protocol.DirectMessage{}, 0, "", protocol.ErrTurnInProgress("This session is currently running 400K context auto-compaction. Please wait.")
	}
	if th.session.Running {
		return m.sessionSummaryLocked(th), protocol.DirectMessage{}, 0, "", protocol.ErrTurnInProgress("This session is currently running a turn. Wait for completion or click Stop first.")
	}

	slotToClose := ""
	if opts.NewSession {
		prevBackend := th.session.Backend
		prevSlot := strings.TrimSpace(th.session.WorkerSlot)
		if prevSlot == "" {
			prevSlot = th.session.Room + ":" + th.session.Actor
		}
		if strings.EqualFold(prevBackend, protocol.BackendWebLLM) || strings.EqualFold(strings.TrimSpace(opts.Backend), protocol.BackendWebLLM) {
			slotToClose = prevSlot
		}
		th.turnGen++
		th.messages = nil
		th.totalMessages = 0
		th.maxSeq = 0
		th.evictedChars = 0
		th.evictedTokens = 0
		th.inFlightSteps = nil
		th.inFlightDelta = ""
		th.session.SessionID = ""
		th.session.Bootstrapped = false
		th.session.BootstrapChars = 0
		th.session.BootstrapTokens = 0
		th.session.InjectedSources = nil
		th.session.CompactedBeforeSeq = 0
		th.session.CompactionSummary = ""
		th.session.PendingCompactionSummary = ""
		th.session.CompactionCount = 0
		th.session.LastCompactionPath = ""
		th.session.PendingRenameNotice = ""
		th.session.Turns = 0
		th.session.MessageCount = 0
		th.session.LastMessage = ""
		th.session.LastReadSeq = 0
		th.session.UnreadCount = 0
		th.session.ContextChars = 0
		th.session.EstimatedTokens = 0
		th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		bumpRevLocked(th)
		if m.wgDB != nil {
			m.wgDB.Reset(th.session.Key)
		}
		m.saveReplaceMessagesLocked(th)
		clearedSnap := m.sessionSummaryLocked(th)
		m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "cleared", Session: &clearedSnap})
	}

	applyConfigureLocked(th, opts.Backend, opts.Title, opts.CWD, opts.Mode, opts.Model)
	if strings.TrimSpace(th.session.CWD) == "" && strings.TrimSpace(opts.FallbackCWD) != "" {
		applyConfigureLocked(th, "", "", opts.FallbackCWD, "", "")
	}

	th.turnGen++
	gen := th.turnGen
	now := time.Now().UTC().Format(time.RFC3339)
	seq := nextDirectSeqLocked(th)
	msg := protocol.DirectMessage{
		ID:          fmt.Sprintf("m-%d-%d", time.Now().UnixNano(), seq),
		Seq:         seq,
		Role:        "user",
		Content:     strings.TrimSpace(opts.UserText),
		Attachments: append([]string(nil), opts.Attachments...),
		ReplyTo:     sanitizeReplyRefLocked(th, opts.ReplyTo),
		CWD:         th.session.CWD,
		Backend:     th.session.Backend,
		Timestamp:   now,
	}
	appendHotMessageLocked(th, msg)
	if seq > th.session.LastReadSeq {
		th.session.LastReadSeq = seq
	}
	th.session.Running = true
	th.inFlightSteps = nil
	th.inFlightDelta = ""
	th.session.UpdatedAt = now
	th.session.LastMessage = truncateOneLine(msg.Content, 160)
	th.session.MessageCount = th.totalMessages
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	th.cancel = opts.Cancel
	m.saveAppendMessageLocked(th, msg)

	s := m.sessionSummaryLocked(th)
	msgCopy := cloneDirectMessage(msg)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "message", Session: &s, Message: &msgCopy})
	return s, msgCopy, gen, slotToClose, nil
}

// BeginTurn atomically marks a thread running, appends the user message, and registers its cancel func.
func (m *DirectChatManager) BeginTurn(room, actor, userText string, attachments []string, cancel context.CancelFunc) (protocol.DirectSession, protocol.DirectMessage, uint64, error) {
	return m.BeginTurnWithReply(room, actor, userText, attachments, nil, cancel)
}

// BeginTurnWithReply atomically marks a thread running, appends the user message with an optional
// persisted ReplyTo reference, advances LastReadSeq to the new user message, and registers its cancel func.
func (m *DirectChatManager) BeginTurnWithReply(room, actor, userText string, attachments []string, replyTo *protocol.MessageReplyRef, cancel context.CancelFunc) (protocol.DirectSession, protocol.DirectMessage, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	if th.compacting {
		return m.sessionSummaryLocked(th), protocol.DirectMessage{}, 0, protocol.ErrTurnInProgress("This session is currently running 400K context auto-compaction. Please wait.")
	}
	if th.session.Running {
		return m.sessionSummaryLocked(th), protocol.DirectMessage{}, 0, protocol.ErrTurnInProgress("This session is currently running a turn. Wait for completion or click Stop first.")
	}
	th.turnGen++
	gen := th.turnGen
	now := time.Now().UTC().Format(time.RFC3339)
	seq := nextDirectSeqLocked(th)
	msg := protocol.DirectMessage{
		ID:          fmt.Sprintf("m-%d-%d", time.Now().UnixNano(), seq),
		Seq:         seq,
		Role:        "user",
		Content:     strings.TrimSpace(userText),
		Attachments: append([]string(nil), attachments...),
		ReplyTo:     sanitizeReplyRefLocked(th, replyTo),
		CWD:         th.session.CWD,
		Backend:     th.session.Backend,
		Timestamp:   now,
	}
	appendHotMessageLocked(th, msg)
	if seq > th.session.LastReadSeq {
		th.session.LastReadSeq = seq
	}
	th.session.Running = true
	th.inFlightSteps = nil
	th.inFlightDelta = ""
	th.session.UpdatedAt = now
	th.session.LastMessage = truncateOneLine(msg.Content, 160)
	th.session.MessageCount = th.totalMessages
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	th.cancel = cancel
	m.saveAppendMessageLocked(th, msg)

	s := m.sessionSummaryLocked(th)
	msgCopy := cloneDirectMessage(msg)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "message", Session: &s, Message: &msgCopy})
	return s, msgCopy, gen, nil
}

// EmitStep pushes a live Pi-style shell/tool execution card to subscribers.
func (m *DirectChatManager) EmitStep(room, actor string, step protocol.DirectStep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil || !th.session.Running {
		return
	}
	if step.Timestamp == "" {
		step.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if step.CWD != "" {
		th.session.CWD = step.CWD
	}
	th.inFlightSteps = append(th.inFlightSteps, step)
	if len(th.inFlightSteps) > maxInFlightSteps {
		th.inFlightSteps = th.inFlightSteps[len(th.inFlightSteps)-maxInFlightSteps:]
	}
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "step", Session: &s, Step: &step})
}

// EmitDelta streams incremental text/log chunks to subscribers.
func (m *DirectChatManager) EmitDelta(room, actor, delta string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil || !th.session.Running {
		return
	}
	th.inFlightDelta = delta
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "delta", Delta: delta})
}

// EmitApproval pushes an interactive security approval event to session SSE subscribers.
func (m *DirectChatManager) EmitApproval(room, actor, evType string, payload any) {
	if m == nil || strings.TrimSpace(actor) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return
	}
	m.broadcastLocked(th, protocol.DirectStreamEvent{
		Type:     evType,
		Approval: payload,
	})
}

// AttachMessageMeta persists post-turn metadata (checkpoint ID, model, real token counts) on a message.
func (m *DirectChatManager) AttachMessageMeta(room, actor, msgID, checkpointID, model string, inputToks, outputToks int) {
	if m == nil || strings.TrimSpace(msgID) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return
	}
	for i := len(th.messages) - 1; i >= 0; i-- {
		if th.messages[i].ID != msgID {
			continue
		}
		if checkpointID != "" {
			th.messages[i].CheckpointID = checkpointID
		}
		if model != "" {
			th.messages[i].Model = model
		}
		if inputToks > 0 {
			th.messages[i].InputTokens = inputToks
		}
		if outputToks > 0 {
			th.messages[i].OutputTokens = outputToks
		}
		m.saveUpdateMessageLocked(th, th.messages[i])
		return
	}
}

// FinishTurn commits the assistant reply, updates bootstrap/session state, and notifies subscribers.
// If gen does not match the thread's current turnGen (e.g. archived/reset/retracted while running), it is a safe no-op.
func (m *DirectChatManager) FinishTurn(
	room, actor string,
	gen uint64,
	content string,
	steps []protocol.DirectStep,
	sessionID string,
	bootstrapped bool,
	injectedSources []string,
	clearRenameNotice bool,
	newCWD string,
	elapsedMs int64,
	aborted bool,
	runErr string,
) (protocol.DirectSession, protocol.DirectMessage) {
	s, msg, _ := m.finishTurnInternal(room, actor, gen, content, steps, sessionID, bootstrapped, injectedSources, clearRenameNotice, newCWD, elapsedMs, aborted, runErr, false)
	return s, msg
}

// FinishTurnAndLockAutoCompact atomically finishes a turn and, if the updated context size
// hits the 400K proactive rollover compaction threshold, transitions the thread directly into
// the exclusive compacting state BEFORE releasing the mutex so no concurrent BeginTurn can slip in.
func (m *DirectChatManager) FinishTurnAndLockAutoCompact(
	room, actor string,
	gen uint64,
	content string,
	steps []protocol.DirectStep,
	sessionID string,
	bootstrapped bool,
	injectedSources []string,
	clearRenameNotice bool,
	newCWD string,
	elapsedMs int64,
	aborted bool,
	runErr string,
) (protocol.DirectSession, protocol.DirectMessage, bool) {
	return m.finishTurnInternal(room, actor, gen, content, steps, sessionID, bootstrapped, injectedSources, clearRenameNotice, newCWD, elapsedMs, aborted, runErr, true)
}

func (m *DirectChatManager) finishTurnInternal(
	room, actor string,
	gen uint64,
	content string,
	steps []protocol.DirectStep,
	sessionID string,
	bootstrapped bool,
	injectedSources []string,
	clearRenameNotice bool,
	newCWD string,
	elapsedMs int64,
	aborted bool,
	runErr string,
	lockIfAutoCompact bool,
) (protocol.DirectSession, protocol.DirectMessage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil || (gen > 0 && th.turnGen != gen) {
		return protocol.DirectSession{}, protocol.DirectMessage{Role: "assistant", Aborted: aborted, Error: strings.TrimSpace(runErr)}, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	seq := nextDirectSeqLocked(th)

	msg := protocol.DirectMessage{
		ID:        fmt.Sprintf("m-%d-%d", time.Now().UnixNano(), seq),
		Seq:       seq,
		Role:      "assistant",
		Content:   strings.TrimSpace(content),
		Steps:     steps,
		Backend:   th.session.Backend,
		Model:     th.session.Model,
		CWD:       th.session.CWD,
		ElapsedMs: elapsedMs,
		Aborted:   aborted,
		Error:     strings.TrimSpace(runErr),
		Timestamp: now,
	}
	if newCWD != "" {
		th.session.CWD = newCWD
		msg.CWD = newCWD
	}
	if sessionID != "" {
		th.session.SessionID = sessionID
	}
	if bootstrapped {
		th.session.Bootstrapped = true
	}
	if len(injectedSources) > 0 {
		th.session.InjectedSources = append([]string(nil), injectedSources...)
	}
	if clearRenameNotice {
		th.session.PendingRenameNotice = ""
	}
	appendHotMessageLocked(th, msg)
	th.session.Running = false
	th.inFlightSteps = nil
	th.inFlightDelta = ""
	th.session.Turns++
	th.session.UpdatedAt = now
	th.session.MessageCount = th.totalMessages
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	lockedForCompact := false
	if lockIfAutoCompact && !aborted && strings.TrimSpace(runErr) == "" &&
		th.session.Bootstrapped && th.session.AutoCompactThreshold > 0 &&
		th.session.EstimatedTokens >= th.session.AutoCompactThreshold {
		th.compacting = true
		th.session.Compacting = true
		lockedForCompact = true
	}
	if msg.Content != "" {
		th.session.LastMessage = truncateOneLine(msg.Content, 160)
	} else if msg.Error != "" {
		th.session.LastMessage = truncateOneLine("error: "+msg.Error, 160)
	}
	th.cancel = nil
	m.saveAppendMessageLocked(th, msg)

	s := m.sessionSummaryLocked(th)
	msgCopy := cloneDirectMessage(msg)
	evType := "done"
	if msg.Error != "" && !aborted {
		evType = "error"
	}
	m.broadcastLocked(th, protocol.DirectStreamEvent{
		Type:    evType,
		Session: &s,
		Message: &msgCopy,
		Error:   msg.Error,
	})
	return s, msgCopy, lockedForCompact
}

// Abort cancels any in-flight direct turn for (room, actor).
func (m *DirectChatManager) Abort(room, actor string) bool {
	m.mu.Lock()
	th, ok := m.threads[DirectKey(room, actor)]
	var cancel context.CancelFunc
	if ok && th != nil && th.cancel != nil {
		cancel = th.cancel
		th.cancel = nil
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// RecentWindowPrompt builds a compact transcript fallback for CLI backends that
// do not expose a native --resume session ID.
func (m *DirectChatManager) RecentWindowPrompt(room, actor, currentUserText string, maxPairs int) string {
	if maxPairs <= 0 {
		maxPairs = 6
	}
	_, msgs := m.History(room, actor)
	// Exclude the just-appended latest user message when summarizing prior history.
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
		msgs = msgs[:len(msgs)-1]
	}
	if len(msgs) == 0 {
		return currentUserText
	}
	limit := maxPairs * 2
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	var b strings.Builder
	b.WriteString("## Recent Conversation Context\n\n")
	for _, msg := range msgs {
		if msg.Retracted {
			continue
		}
		body := strings.TrimSpace(msg.Content)
		if body == "" {
			continue
		}
		if len(body) > 1200 {
			body = body[:1200] + "\n...[truncated]"
		}
		fmt.Fprintf(&b, "**%s**: %s\n\n", msg.Role, body)
	}
	b.WriteString("## New User Message\n\n")
	b.WriteString(strings.TrimSpace(currentUserText))
	b.WriteString("\n")
	return b.String()
}

// MarkRead advances a direct session's LastReadSeq cursor (to the latest message seq when seq <= 0),
// persists it, and broadcasts a session SSE update.
func (m *DirectChatManager) MarkRead(room, actor string, seq int) (protocol.DirectSession, bool) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return protocol.DirectSession{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		r := protocol.NormalizeTaskID(strings.TrimSpace(room))
		return protocol.DirectSession{
			Key:        key,
			Room:       r,
			Actor:      actor,
			WorkerSlot: r + ":" + actor,
			Mode:       "ssh",
		}, false
	}
	target := seq
	if target <= 0 {
		target = maxDirectSeqLocked(th)
	}
	if target > th.session.LastReadSeq {
		th.session.LastReadSeq = target
	}
	bumpRevLocked(th)
	m.saveLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, true
}

// RetractMessage marks a single direct message as retracted, clears its content/attachments/steps,
// updates LastMessage, persists to SQLite, and broadcasts message + session SSE events.
// Works both for messages in the in-memory hot window and for older messages persisted in SQLite.
func (m *DirectChatManager) RetractMessage(room, actor, messageID, by string) (protocol.DirectSession, *protocol.DirectMessage, bool) {
	actor = strings.TrimSpace(actor)
	messageID = strings.TrimSpace(messageID)
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		r := protocol.NormalizeTaskID(strings.TrimSpace(room))
		return protocol.DirectSession{
			Key:        key,
			Room:       r,
			Actor:      actor,
			WorkerSlot: r + ":" + actor,
			Mode:       "ssh",
		}, nil, false
	}
	if messageID == "" {
		return m.sessionSummaryLocked(th), nil, false
	}
	hotIdx := -1
	var targetMsg protocol.DirectMessage
	found := false
	for i := range th.messages {
		if th.messages[i].ID == messageID {
			hotIdx = i
			targetMsg = th.messages[i]
			found = true
			break
		}
	}
	if !found && m.sqlStore != nil && th.totalMessages > len(th.messages) {
		if dbMsg, dbOK, dbErr := m.sqlStore.GetMessageByID(th.session.Key, messageID); dbErr == nil && dbOK {
			targetMsg = dbMsg
			found = true
		}
	}
	if !found {
		return m.sessionSummaryLocked(th), nil, false
	}
	if targetMsg.Retracted {
		cp := cloneDirectMessage(targetMsg)
		return m.sessionSummaryLocked(th), &cp, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	retractedBy := strings.TrimSpace(by)
	if retractedBy == "" {
		retractedBy = "user"
	}
	origContent := strings.TrimSpace(targetMsg.Content)
	targetMsg.Retracted = true
	targetMsg.RetractedAt = now
	targetMsg.RetractedBy = retractedBy
	targetMsg.Content = ""
	targetMsg.Attachments = nil
	targetMsg.Steps = nil
	if hotIdx >= 0 {
		th.messages[hotIdx] = targetMsg
	}
	th.session.LastMessage = lastVisibleMessageLocked(th)
	th.session.UpdatedAt = now
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	if m.wgDB != nil {
		m.wgDB.RetractByDirectMessageID(th.session.Key, messageID, origContent)
	}
	m.saveUpdateMessageLocked(th, targetMsg)
	s := m.sessionSummaryLocked(th)
	cp := cloneDirectMessage(targetMsg)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "message", Session: &s, Message: &cp})
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, &cp, true
}

// RetractLastTurn removes the most recent user+assistant turn (or trailing user turn)
// from a direct session so the user can cleanly undo and re-send.
func (m *DirectChatManager) RetractLastTurn(room, actor string) (protocol.DirectSession, int) {
	m.Abort(room, actor)
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		r := protocol.NormalizeTaskID(strings.TrimSpace(room))
		a := strings.TrimSpace(actor)
		return protocol.DirectSession{
			Key:        key,
			Room:       r,
			Actor:      a,
			WorkerSlot: r + ":" + a,
			Mode:       "ssh",
		}, 0
	}
	th.turnGen++
	removed := 0
	var removedIDs []string
	removedAssistant := false
	if len(th.messages) > 0 && th.messages[len(th.messages)-1].Role == "assistant" {
		removedIDs = append(removedIDs, th.messages[len(th.messages)-1].ID)
		th.messages = th.messages[:len(th.messages)-1]
		removed++
		removedAssistant = true
	}
	if len(th.messages) > 0 && th.messages[len(th.messages)-1].Role == "user" {
		removedIDs = append(removedIDs, th.messages[len(th.messages)-1].ID)
		th.messages = th.messages[:len(th.messages)-1]
		removed++
	}
	th.totalMessages -= removed
	if th.totalMessages < len(th.messages) {
		th.totalMessages = len(th.messages)
	}
	if removedAssistant && th.session.Turns > 0 {
		th.session.Turns--
	}
	if th.totalMessages == 0 {
		th.maxSeq = 0
		th.session.Bootstrapped = false
		th.session.BootstrapChars = 0
		th.session.BootstrapTokens = 0
		th.session.SessionID = ""
	} else {
		if n := len(th.messages); n > 0 {
			th.maxSeq = th.messages[n-1].Seq
		}
		if removed > 0 && strings.EqualFold(th.session.Backend, protocol.BackendWebLLM) {
			// Cloud conversation still held the retracted turn; force next WebLLM turn
			// to open a clean cloud conversation hydrated from Local DB truth.
			th.session.Bootstrapped = false
			th.session.SessionID = ""
		}
	}
	th.session.Running = false
	th.inFlightSteps = nil
	th.inFlightDelta = ""
	th.session.MessageCount = th.totalMessages
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	th.session.LastMessage = lastVisibleMessageLocked(th)
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if removed > 0 && m.wgDB != nil && strings.EqualFold(th.session.Backend, protocol.BackendWebLLM) {
		m.wgDB.RetractLastTurn(th.session.Key)
	}
	if m.sqlStore != nil {
		sessForDB := m.prepareSessionForPersistLocked(th)
		if err := m.sqlStore.DeleteMessagesByIDs(sessForDB, removedIDs); err != nil {
			slog.Warn("direct_chat sqlite DeleteMessagesByIDs failed", "key", th.session.Key, "err", err)
		}
	}
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, removed
}

// SearchDirectMessages queries SQLite directly for active non-retracted direct messages matching query.
func (m *DirectChatManager) SearchDirectMessages(query string, limit int) ([]SQLiteDirectSearchRow, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	sqlStore := m.sqlStore
	m.mu.Unlock()
	if sqlStore == nil {
		return nil, false
	}
	rows, err := sqlStore.SearchDirectMessages(query, limit)
	if err != nil {
		return nil, false
	}
	return rows, true
}
