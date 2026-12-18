package state

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"webllm-local-agent/internal/protocol"
)

// OpenCodeCompactionPrompt instructs the retiring WebLLM session to stop all ongoing work immediately
// and emit an OpenCode-format structured continuation summary document before switching to a fresh session.
const OpenCodeCompactionPrompt = `[CONTEXT COMPACTION — STOP ALL ONGOING WORK IMMEDIATELY]
Your conversation context has reached the 80% safety threshold (400K / 500K tokens).
STOP all ongoing tasks immediately. Do NOT execute any @@SH, @@BRIDGE, @@SKILL, @@UPLOAD, or @@DOWNLOAD commands.

You are a helpful AI assistant tasked with summarizing conversations.
Provide a detailed prompt for continuing our conversation above.
Focus on information that would be helpful for continuing the conversation, including what we did, what we're doing, which files we're working on, and what we're going to do next considering the new session will not have access to our conversation.

When constructing the summary, stick to this exact Markdown template:
---
## Goal
[What goal(s) is the user trying to accomplish?]

## Instructions
- [What important instructions, constraints, or user preferences did the user give you that are relevant?]
- [If there is a plan or spec, include information about it so the next session can continue using it.]

## Discoveries
[What notable things were learned during this conversation that would be useful for the next session to know? Include exact file paths, commands, versions, root causes, and findings.]

## Accomplished
[What work has been completed, what work is still in progress, and what work is left?]

## Relevant files / directories
[Construct a structured list of relevant files that have been read, edited, or created that pertain to the task at hand. If all files in a directory are relevant, include the directory path.]
---

Output ONLY this structured compaction summary document in Markdown. Do NOT include any tool commands.`

// TryBeginCompaction acquires the exclusive compaction lock for (room, actor), returning false
// if a turn or another compaction is already in flight. When acquired, it exposes Compacting=true
// and broadcasts a session SSE event so clients can render live compaction status.
func (m *DirectChatManager) TryBeginCompaction(room, actor string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return false
	}
	if th.session.Running || th.compacting {
		return false
	}
	th.compacting = true
	th.session.Compacting = true
	bumpRevLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return true
}

// EndCompaction releases the compaction lock for (room, actor), clears Compacting,
// and broadcasts a session SSE update.
func (m *DirectChatManager) EndCompaction(room, actor string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if th, ok := m.threads[DirectKey(room, actor)]; ok && th != nil {
		if !th.compacting && !th.session.Compacting {
			return
		}
		th.compacting = false
		th.session.Compacting = false
		bumpRevLocked(th)
		s := m.sessionSummaryLocked(th)
		m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	}
}

// Compact summarizes older messages into one concise system block while keeping the last keepLast messages.
func (m *DirectChatManager) Compact(room, actor string, keepLast int) (protocol.DirectSession, int, error) {
	if keepLast <= 0 {
		keepLast = 6
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	if th.session.Running || th.compacting {
		return m.sessionSummaryLocked(th), 0, protocol.ErrTurnInProgress("")
	}
	allMsgs, err := m.archiveMessagesLocked(th)
	if err != nil {
		return m.sessionSummaryLocked(th), 0, err
	}
	if len(allMsgs) <= keepLast {
		return m.sessionSummaryLocked(th), 0, nil
	}
	if _, err := m.archiveSnapshotLocked(room, actor, th.session.RoomTitle, "local-compact"); err != nil {
		return m.sessionSummaryLocked(th), 0, err
	}
	before := *th
	oldMaxSeq := maxDirectSeqLocked(th)
	older := allMsgs[:len(allMsgs)-keepLast]
	recent := allMsgs[len(allMsgs)-keepLast:]
	var sum strings.Builder
	fmt.Fprintf(&sum, "[Compacted %d earlier messages]\n", len(older))
	for _, msg := range older {
		if msg.Retracted {
			continue
		}
		sum.WriteString(fmt.Sprintf("- %s: %s\n", msg.Role, truncateOneLine(msg.Content, 140)))
	}
	summaryMsg := protocol.DirectMessage{
		ID:        fmt.Sprintf("m-compact-%d", time.Now().UnixNano()),
		Seq:       1,
		Role:      "system",
		Content:   strings.TrimSpace(sum.String()),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	next := make([]protocol.DirectMessage, 0, keepLast+1)
	next = append(next, summaryMsg)
	for i, msg := range recent {
		msg.Seq = i + 2
		next = append(next, msg)
	}
	th.messages = next
	th.totalMessages = len(next)
	th.maxSeq = len(next)
	th.evictedChars = 0
	th.evictedTokens = 0
	if oldMaxSeq > 0 && th.session.LastReadSeq >= oldMaxSeq {
		th.session.LastReadSeq = len(th.messages)
	} else if th.session.LastReadSeq > len(th.messages) {
		th.session.LastReadSeq = len(th.messages)
	}
	th.session.MessageCount = th.totalMessages
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := m.saveReplaceMessagesLocked(th); err != nil {
		*th = before
		return m.sessionSummaryLocked(th), 0, err
	}
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, len(older), nil
}

func formatLocalExportTimestamp(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.Local().Format("2006-01-02 15:04:05 MST")
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.Local().Format("2006-01-02 15:04:05 MST")
	}
	return trimmed
}

// ExportMarkdown renders the entire direct conversation as clean Markdown.
func (m *DirectChatManager) ExportMarkdown(room, actor string) string {
	s, msgs := m.History(room, actor)
	var b strings.Builder
	fmt.Fprintf(&b, "# Direct Session — %s (%s)\n\n", s.Actor, s.Backend)
	fmt.Fprintf(&b, "- Room: `%s`\n- CWD: `%s`\n- Mode: `%s`\n- Turns: %d\n\n---\n\n", s.Room, s.CWD, s.Mode, s.Turns)
	for _, msg := range msgs {
		fmt.Fprintf(&b, "### %s (%s)\n\n", strings.ToUpper(msg.Role), formatLocalExportTimestamp(msg.Timestamp))
		for _, st := range msg.Steps {
			fmt.Fprintf(&b, "> `%s` (exit=%d, %dms)\n", truncateOneLine(st.Command, 120), st.ExitCode, st.ElapsedMs)
		}
		if len(msg.Steps) > 0 {
			b.WriteString("\n")
		}
		b.WriteString(msg.Content + "\n\n")
	}
	return b.String()
}

type persistedDirectArchive struct {
	Entry    protocol.DirectArchiveEntry `json:"entry"`
	Session  protocol.DirectSession      `json:"session"`
	Messages []protocol.DirectMessage    `json:"messages"`
}

func projectSlugFromSession(s protocol.DirectSession, projectLabel string) (slug string, label string) {
	label = strings.TrimSpace(projectLabel)
	if label == "" {
		label = strings.TrimSpace(s.RoomTitle)
	}
	if label == "" && strings.TrimSpace(s.CWD) != "" {
		label = filepath.Base(strings.TrimSpace(s.CWD))
	}
	if label == "" {
		label = nonEmpty(s.Room, "default")
	}
	slug = safeFilePart(label)
	if slug == "" {
		slug = "default"
	}
	return slug, label
}

func archiveReadError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.NewDomainError("ARCHIVE_NOT_FOUND", http.StatusNotFound, false, "", "archive not found", err)
	}
	return protocol.NewDomainError("ARCHIVE_READ_FAILED", http.StatusInternalServerError, false, "", "could not read complete conversation history", err)
}

func archiveWriteError(err error) error {
	if _, ok := protocol.AsDomainError(err); ok {
		return err
	}
	return protocol.NewDomainError("ARCHIVE_WRITE_FAILED", http.StatusInternalServerError, false, "", "could not save archive", err)
}

// A partial hot window is sufficient for display but cannot replace the source history.
func (m *DirectChatManager) archiveMessagesLocked(th *directThread) ([]protocol.DirectMessage, error) {
	if m.sqlStore == nil {
		return nil, archiveReadError(errSQLiteClosed)
	}
	expected := max(th.totalMessages, th.session.MessageCount, len(th.messages))
	if expected == len(th.messages) {
		return th.messages, nil
	}
	msgs, err := m.sqlStore.LoadThreadMessages(th.session.Key)
	if err != nil {
		return nil, archiveReadError(err)
	}
	if len(msgs) != expected {
		return nil, archiveReadError(fmt.Errorf("expected %d messages, read %d", expected, len(msgs)))
	}
	return msgs, nil
}

// Archive snapshots one direct conversation into the project-grouped archive collection
// (persisted in SQLite `direct_archives`) and removes it from active threads.
func (m *DirectChatManager) Archive(room, actor, projectLabel, reason string) (*protocol.DirectArchiveEntry, error) {
	m.Abort(room, actor)
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		return nil, nil
	}
	if th.compacting {
		return nil, protocol.ErrTurnInProgress("cannot archive session while context compaction is in progress")
	}
	fullMsgs, err := m.archiveMessagesLocked(th)
	if err != nil {
		return nil, err
	}
	var entry *protocol.DirectArchiveEntry
	if len(fullMsgs) > 0 {
		slug, label := projectSlugFromSession(th.session, projectLabel)
		now := time.Now().UTC()
		id := fmt.Sprintf("%s_%s_%s", safeFilePart(th.session.Room), safeFilePart(th.session.Actor), now.Format("20060102-150405.000"))
		e := protocol.DirectArchiveEntry{
			ID:           slug + "/" + id,
			Project:      slug,
			ProjectLabel: label,
			Room:         th.session.Room,
			Actor:        th.session.Actor,
			Backend:      th.session.Backend,
			Title:        th.session.Title,
			CWD:          th.session.CWD,
			Turns:        th.session.Turns,
			MessageCount: len(fullMsgs),
			LastMessage:  th.session.LastMessage,
			Reason:       strings.TrimSpace(reason),
			ArchivedAt:   now.Format(time.RFC3339),
		}
		sessCopy := th.session
		sessCopy.Running = false
		sessCopy.Compacting = false
		sessCopy.MessageCount = len(fullMsgs)
		e.Path = m.sqlStore.Path()
		if err := m.sqlStore.SaveArchive(e, sessCopy, fullMsgs, key); err != nil {
			return nil, archiveWriteError(err)
		}
		entry = &e
	} else if err := m.sqlStore.SaveArchive(protocol.DirectArchiveEntry{}, th.session, nil, key); err != nil {
		return nil, archiveWriteError(err)
	}
	th.turnGen++
	delete(m.threads, key)
	if m.wgDB != nil {
		m.wgDB.Reset(key)
	}
	return entry, nil
}

// ListArchives returns all archived direct sessions grouped into project collections.
func (m *DirectChatManager) ListArchives() protocol.DirectArchivesResponse {
	m.mu.Lock()
	sqlStore := m.sqlStore
	m.mu.Unlock()

	if sqlStore == nil {
		return protocol.DirectArchivesResponse{}
	}
	items, err := sqlStore.ListArchives()
	if err != nil {
		return protocol.DirectArchivesResponse{}
	}
	groupsMap := make(map[string]*protocol.DirectArchiveGroup)
	total := 0
	for _, item := range items {
		slug := nonEmpty(item.Project, "default")
		g, ok := groupsMap[slug]
		if !ok {
			g = &protocol.DirectArchiveGroup{
				Project:      slug,
				ProjectLabel: nonEmpty(item.ProjectLabel, slug),
			}
			groupsMap[slug] = g
		}
		g.Items = append(g.Items, item)
		g.Count = len(g.Items)
		total++
	}
	return buildSortedArchiveGroups(groupsMap, total)
}

func buildSortedArchiveGroups(groupsMap map[string]*protocol.DirectArchiveGroup, total int) protocol.DirectArchivesResponse {
	groups := make([]protocol.DirectArchiveGroup, 0, len(groupsMap))
	for _, g := range groupsMap {
		sort.Slice(g.Items, func(i, j int) bool { return g.Items[i].ArchivedAt > g.Items[j].ArchivedAt })
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if len(groups[i].Items) > 0 && len(groups[j].Items) > 0 {
			return groups[i].Items[0].ArchivedAt > groups[j].Items[0].ArchivedAt
		}
		return groups[i].Project < groups[j].Project
	})
	return protocol.DirectArchivesResponse{Groups: groups, Total: total}
}

func validateArchiveID(archiveID string) (string, error) {
	clean := strings.TrimSpace(strings.ReplaceAll(archiveID, `\`, "/"))
	proj, item, ok := strings.Cut(clean, "/")
	proj, item = strings.TrimSpace(proj), strings.TrimSpace(item)
	if !ok || !utf8.ValidString(clean) || strings.ContainsAny(clean, ":\x00") || strings.Contains(item, "/") ||
		strings.Trim(proj, ". ") == "" || strings.Trim(item, ". ") == "" ||
		filepath.Base(proj) != proj || filepath.Base(item) != item {
		return "", protocol.NewDomainError("INVALID_ARCHIVE_ID", http.StatusBadRequest, false, "", "expected <project>/<id> with two valid path components", nil)
	}
	return proj + "/" + item, nil
}

// ReadArchive reads an archived direct thread strictly read-only without modifying active threads or WebLLM DB.
func (m *DirectChatManager) ReadArchive(archiveID string) (protocol.DirectArchiveEntry, protocol.DirectSession, []protocol.DirectMessage, error) {
	cleanID, err := validateArchiveID(archiveID)
	if err != nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, err
	}
	m.mu.Lock()
	sqlStore := m.sqlStore
	m.mu.Unlock()
	entry, sess, msgs, dbErr := sqlStore.ReadArchive(cleanID)
	if dbErr != nil {
		return protocol.DirectArchiveEntry{}, protocol.DirectSession{}, nil, archiveReadError(dbErr)
	}
	outMsgs := make([]protocol.DirectMessage, len(msgs))
	copy(outMsgs, msgs)
	if entry.ID == "" {
		entry.ID = cleanID
	}
	return entry, sess, outMsgs, nil
}

var errArchiveRestoreConflict = protocol.NewDomainError("ARCHIVE_RESTORE_CONFLICT", http.StatusConflict, false, "",
	"active history conflicts with this archive; archive the active session before restoring", nil)

// The WebLLM cache and the direct thread must both remain unchanged until SQLite commits.
func (m *DirectChatManager) persistRestoreLocked(sess protocol.DirectSession, msgs []protocol.DirectMessage) error {
	db := m.wgDB
	if db == nil || !strings.EqualFold(sess.Backend, protocol.BackendWebLLM) {
		return m.sqlStore.restoreArchive(sess, msgs, nil)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.records[sess.Key].HasPriorHistory() {
		return errArchiveRestoreConflict
	}
	rec := &WebLLMSessionRecord{
		SessionID: sess.Key, Room: sess.Room, Actor: sess.Actor, CWD: sess.CWD,
		Project: nonEmpty(sess.RoomTitle, sess.Room), SyncStatus: WebLLMSyncLocalOnly,
		CompactionSummary: strings.TrimSpace(sess.PendingCompactionSummary),
	}
	for i, msg := range msgs {
		content := strings.TrimSpace(msg.Content)
		if msg.Retracted || (msg.Role != "user" && msg.Role != "assistant") || content == "" {
			continue
		}
		local := newDBMessage(i+1, msg.Role, content, "", false, nonEmpty(msg.Timestamp, sess.UpdatedAt))
		local.DirectMessageID = strings.TrimSpace(msg.ID)
		rec.Messages = append(rec.Messages, local)
	}
	if rec.CompactionSummary != "" {
		rec.CompactionBaselineIndex = len(rec.Messages)
	}
	if err := m.sqlStore.restoreArchive(sess, msgs, rec); err != nil {
		return err
	}
	db.records[sess.Key] = rec
	return nil
}

// RestoreArchive loads an archived thread back into active direct sessions losslessly.
func (m *DirectChatManager) RestoreArchive(archiveID string) (protocol.DirectSession, []protocol.DirectMessage, error) {
	cleanID, err := validateArchiveID(archiveID)
	if err != nil {
		return protocol.DirectSession{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, sess, archMsgs, dbErr := m.sqlStore.ReadArchive(cleanID)
	if dbErr != nil {
		return protocol.DirectSession{}, nil, archiveReadError(dbErr)
	}
	if entry.MessageCount > len(archMsgs) || sess.MessageCount > len(archMsgs) || strings.TrimSpace(sess.Actor) == "" {
		return protocol.DirectSession{}, nil, archiveReadError(errors.New("incomplete archive data"))
	}
	bundle := persistedDirectArchive{Entry: entry, Session: sess, Messages: archMsgs}
	key := DirectKey(bundle.Session.Room, bundle.Session.Actor)
	if prev := m.threads[key]; prev != nil {
		if prev.session.Running || prev.compacting || prev.session.Compacting {
			return protocol.DirectSession{}, nil, protocol.ErrTurnInProgress("cannot restore archive while active session is running or compacting")
		}
		if len(prev.messages) > 0 || prev.totalMessages > 0 || prev.session.MessageCount > 0 {
			return protocol.DirectSession{}, nil, errArchiveRestoreConflict
		}
		bundle.Session.Rev = max(prev.session.Rev, bundle.Session.Rev)
	}
	bundle.Session.Key = key
	bundle.Session.Running = false
	bundle.Session.Compacting = false
	bundle.Session.Bootstrapped = false // Re-inject fresh context when resumed after archive
	if slot := strings.TrimSpace(bundle.Session.WorkerSlot); slot == "" || m.workerSlotInUseLocked(slot, key) {
		bundle.Session.WorkerSlot = m.allocateWorkerSlotLocked(bundle.Session.Room, bundle.Session.Actor, key)
	}
	bundle.Session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	bundle.Session.MessageCount = len(bundle.Messages)
	bundle.Session.UnreadCount = computeUnreadCount(bundle.Messages, bundle.Session.LastReadSeq)
	hot := bundle.Messages
	evictedChars, evictedTokens := 0, 0
	if len(hot) > maxDirectMessages {
		excess := len(hot) - maxDirectMessages
		for i := 0; i < excess; i++ {
			c, t := directMessageContextSize(hot[i])
			evictedChars += c
			evictedTokens += t
		}
		hot = hot[excess:]
	}
	hotCopy := make([]protocol.DirectMessage, len(hot))
	for i, msg := range hot {
		hotCopy[i] = cloneDirectMessage(msg)
	}
	maxSeq := 0
	for _, msg := range bundle.Messages {
		if msg.Seq > maxSeq {
			maxSeq = msg.Seq
		}
	}
	th := &directThread{
		session:       bundle.Session,
		messages:      hotCopy,
		totalMessages: len(bundle.Messages),
		maxSeq:        maxSeq,
		evictedChars:  evictedChars,
		evictedTokens: evictedTokens,
	}
	recomputeContextStatsLocked(th)
	bumpRevLocked(th)
	if err := m.persistRestoreLocked(th.session, bundle.Messages); err != nil {
		if errors.Is(err, errArchiveRestoreConflict) {
			return protocol.DirectSession{}, nil, err
		}
		m.recordPersistErrLocked("RestoreArchive", key, err)
		return protocol.DirectSession{}, nil, protocol.NewDomainError("ARCHIVE_RESTORE_FAILED", http.StatusInternalServerError, false, "", "could not persist restored conversation", err)
	}
	m.threads[key] = th
	s := m.sessionSummaryLocked(th)
	msgs := make([]protocol.DirectMessage, len(bundle.Messages))
	for i, msg := range bundle.Messages {
		msgs[i] = cloneDirectMessage(msg)
	}
	return s, msgs, nil
}

// SearchDirectArchives queries SQLite directly for archived direct conversations matching query.
func (m *DirectChatManager) SearchDirectArchives(query string) ([]SQLiteArchiveRecord, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	sqlStore := m.sqlStore
	m.mu.Unlock()
	if sqlStore == nil {
		return nil, false
	}
	rows, err := sqlStore.SearchArchives(query)
	if err != nil {
		return nil, false
	}
	return rows, true
}

// RecordBootstrapChars records the one-time bootstrap preamble size (excluding
// userText, which BeginTurn already counts) so context stats are exact and never double-counted.
func (m *DirectChatManager) RecordBootstrapChars(room, actor, fullPrompt, userText string) {
	if strings.TrimSpace(fullPrompt) == "" {
		return
	}
	preambleChars := len([]rune(fullPrompt)) - len([]rune(strings.TrimSpace(userText)))
	if preambleChars < 0 {
		preambleChars = 0
	}
	preambleTokens := EstimateTokens(fullPrompt) - EstimateTokens(strings.TrimSpace(userText))
	if preambleTokens < 0 {
		preambleTokens = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	th.session.BootstrapChars = preambleChars
	th.session.BootstrapTokens = preambleTokens
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	m.saveLocked(th)
}

// EstimateTokens estimates LLM token count for mixed CJK + ASCII text
// (~1.5 runes/token for CJK, ~4 chars/token for ASCII).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk := 0
	ascii := 0
	for _, r := range text {
		if r > 0x7f {
			cjk++
		} else {
			ascii++
		}
	}
	toks := (cjk*2+2)/3 + (ascii+3)/4
	if toks == 0 && len(text) > 0 {
		return 1
	}
	return toks
}

func defaultContextLimitForBackend(backend string) int {
	b := strings.ToLower(strings.TrimSpace(backend))
	switch b {
	case protocol.BackendWebLLM, "gemini":
		return EffectiveWebLLMContextLimit()
	case "claude", "codex", "opencode", "pi":
		return 200000
	default:
		return 128000
	}
}

func autoCompactThresholdForLimit(backend string, limit int) int {
	if limit <= 0 {
		limit = defaultContextLimitForBackend(backend)
	}
	b := strings.ToLower(strings.TrimSpace(backend))
	if b == protocol.BackendWebLLM || b == "gemini" {
		if limit == EffectiveWebLLMContextLimit() {
			return EffectiveWebLLMAutoCompactThreshold()
		}
	}
	reserve := 16384
	if limit/5 < reserve {
		reserve = limit / 5
	}
	eightyPct := (limit * 80) / 100
	thresh := limit - reserve
	if eightyPct < thresh {
		thresh = eightyPct
	}
	if thresh < 4096 {
		thresh = (limit * 70) / 100
	}
	return thresh
}

func directMessageContextSize(msg protocol.DirectMessage) (chars int, tokens int) {
	chars = len([]rune(msg.Content))
	tokens = EstimateTokens(msg.Content)
	for _, st := range msg.Steps {
		chars += len([]rune(st.Command)) + len([]rune(st.Output)) + len([]rune(st.Error))
		tokens += EstimateTokens(st.Command) + EstimateTokens(st.Output) + EstimateTokens(st.Error)
	}
	return chars, tokens
}

func recomputeContextStatsLocked(th *directThread) {
	if th == nil {
		return
	}
	limit := th.session.CustomContextLimit
	if limit <= 0 {
		limit = defaultContextLimitForBackend(th.session.Backend)
	}
	var chars, tokens int
	if th.session.CompactedBeforeSeq > 0 {
		// Lossless cursor mode: count active compaction summary + only uncompacted messages (seq > CompactedBeforeSeq).
		chars = th.session.BootstrapChars + len([]rune(th.session.CompactionSummary))
		tokens = th.session.BootstrapTokens + EstimateTokens(th.session.CompactionSummary)
		for _, msg := range th.messages {
			if msg.Retracted || msg.Seq <= th.session.CompactedBeforeSeq || msg.Role == "system" {
				continue
			}
			c, t := directMessageContextSize(msg)
			chars += c
			tokens += t
		}
	} else {
		chars = th.session.BootstrapChars + th.evictedChars
		tokens = th.session.BootstrapTokens + th.evictedTokens
		for _, msg := range th.messages {
			if msg.Retracted {
				continue
			}
			c, t := directMessageContextSize(msg)
			chars += c
			tokens += t
		}
	}
	th.session.ContextChars = chars
	th.session.EstimatedTokens = tokens
	th.session.ContextLimit = limit
	th.session.AutoCompactThreshold = autoCompactThresholdForLimit(th.session.Backend, limit)
}

// SetContextWindow persists the active model's real context window for accurate compaction budgets.
func (m *DirectChatManager) SetContextWindow(room, actor string, contextWindow int) {
	if contextWindow < 4096 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	if th.session.CustomContextLimit == contextWindow {
		return
	}
	th.session.CustomContextLimit = contextWindow
	recomputeContextStatsLocked(th)
	bumpRevLocked(th)
	m.saveLocked(th)
}

// ApplyStructuredCompaction records an incremental structured compaction summary and advances
// CompactedBeforeSeq WITHOUT deleting historical messages from SQLite or the chat UI timeline.
func (m *DirectChatManager) ApplyStructuredCompaction(room, actor, summary string, compactedBeforeSeq int, summaryPath, reason string) (protocol.DirectSession, protocol.DirectMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	prevTokens := th.session.EstimatedTokens
	now := time.Now().UTC().Format(time.RFC3339)

	th.session.CompactionSummary = strings.TrimSpace(summary)
	if compactedBeforeSeq > th.session.CompactedBeforeSeq {
		th.session.CompactedBeforeSeq = compactedBeforeSeq
	}
	th.session.CompactionCount++
	if strings.TrimSpace(summaryPath) != "" {
		th.session.LastCompactionPath = strings.TrimSpace(summaryPath)
	}

	var notice strings.Builder
	fmt.Fprintf(&notice, "### Context Compacted (#%d — Lossless History Preserved)\n\n", th.session.CompactionCount)
	fmt.Fprintf(&notice, "- Reason: %s (before: ~%d tokens; compacted messages up to seq #%d; recent turns preserved verbatim)\n",
		nonEmpty(strings.TrimSpace(reason), "Context compaction"), prevTokens, th.session.CompactedBeforeSeq)
	if summaryPath != "" {
		fmt.Fprintf(&notice, "- Summary file: `%s`\n", summaryPath)
	}
	notice.WriteString("\n" + strings.TrimSpace(summary))

	seq := nextDirectSeqLocked(th)
	sysMsg := protocol.DirectMessage{
		ID:        fmt.Sprintf("m-compact-%d-%d", time.Now().UnixNano(), seq),
		Seq:       seq,
		Role:      "system",
		Content:   notice.String(),
		Backend:   th.session.Backend,
		CWD:       th.session.CWD,
		Timestamp: now,
	}
	appendHotMessageLocked(th, sysMsg)
	th.session.MessageCount = th.totalMessages
	th.session.UpdatedAt = now
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	m.saveAppendMessageLocked(th, sysMsg)

	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{
		Type:    "session",
		Session: &s,
		Message: &sysMsg,
	})
	return s, sysMsg
}

// ShouldAutoCompact reports whether (room, actor) has reached the proactive rollover compaction threshold
// (80% of 500K = 400K tokens for WebLLM).
func (m *DirectChatManager) ShouldAutoCompact(room, actor string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil || !th.session.Bootstrapped {
		return false
	}
	recomputeContextStatsLocked(th)
	thresh := th.session.AutoCompactThreshold
	return thresh > 0 && th.session.EstimatedTokens >= thresh
}

// PeekCompactionSummary returns the queued compaction summary waiting to be injected
// into the fresh WebLLM session (without clearing it until delivery succeeds).
func (m *DirectChatManager) PeekCompactionSummary(room, actor string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return ""
	}
	return strings.TrimSpace(th.session.PendingCompactionSummary)
}

// ClearCompactionSummary clears PendingCompactionSummary after the fresh session confirms receipt.
func (m *DirectChatManager) ClearCompactionSummary(room, actor string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil || th.session.PendingCompactionSummary == "" {
		return
	}
	th.session.PendingCompactionSummary = ""
	bumpRevLocked(th)
	m.saveLocked(th)
}

// ArchiveSnapshot saves a lossless backup copy of the current direct thread into SQLite `direct_archives`
// WITHOUT deleting the active thread (used right before rollover compaction).
func (m *DirectChatManager) ArchiveSnapshot(room, actor, projectHint, reason string) (*protocol.DirectArchiveEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.archiveSnapshotLocked(room, actor, projectHint, reason)
}

func (m *DirectChatManager) archiveSnapshotLocked(room, actor, projectHint, reason string) (*protocol.DirectArchiveEntry, error) {
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if !ok || th == nil {
		return nil, nil
	}
	now := time.Now().UTC()
	slug, label := projectSlugFromSession(th.session, projectHint)
	snapMsgs, err := m.archiveMessagesLocked(th)
	if err != nil {
		return nil, err
	}
	sourceCount := len(snapMsgs)
	if sourceCount == 0 {
		if err := m.sqlStore.saveArchive(protocol.DirectArchiveEntry{}, th.session, nil, "", 0); err != nil {
			return nil, archiveWriteError(err)
		}
		return nil, nil
	}
	snapLastMsg := th.session.LastMessage
	if th.session.Running && len(snapMsgs) > 1 && snapMsgs[len(snapMsgs)-1].Role == "user" {
		// Exclude the newly submitted in-flight user message from the retiring session's snapshot.
		snapMsgs = snapMsgs[:len(snapMsgs)-1]
		snapLastMsg = truncateOneLine(snapMsgs[len(snapMsgs)-1].Content, 160)
	}
	id := fmt.Sprintf("%s_%s_%s", safeFilePart(th.session.Room), safeFilePart(th.session.Actor), now.Format("20060102-150405.000"))
	e := protocol.DirectArchiveEntry{
		ID:           slug + "/" + id,
		Project:      slug,
		ProjectLabel: label,
		Room:         th.session.Room,
		Actor:        th.session.Actor,
		Backend:      th.session.Backend,
		Title:        th.session.Title,
		CWD:          th.session.CWD,
		Turns:        th.session.Turns,
		MessageCount: len(snapMsgs),
		LastMessage:  snapLastMsg,
		Reason:       strings.TrimSpace(reason),
		ArchivedAt:   now.Format(time.RFC3339),
	}
	sessCopy := th.session
	sessCopy.Running = false
	sessCopy.Compacting = false
	sessCopy.MessageCount = len(snapMsgs)
	sessCopy.LastMessage = snapLastMsg
	e.Path = m.sqlStore.Path()
	if err := m.sqlStore.saveArchive(e, sessCopy, snapMsgs, "", sourceCount); err != nil {
		return nil, archiveWriteError(err)
	}
	return &e, nil
}

// ApplyRolloverCompaction retires the old conversation context, resets Bootstrapped=false & SessionID="",
// queues summary for injection into the brand-new session (alongside fresh SKILL & AGENTS.md),
// and records a visible system compaction card in the thread timeline.
// When a turn is already in flight (pre-send rollover), the trailing user message is preserved.
func (m *DirectChatManager) ApplyRolloverCompaction(room, actor, summary, summaryPath, reason string) (protocol.DirectSession, protocol.DirectMessage) {
	return m.applyRolloverCompaction(room, actor, summary, summaryPath, reason, false)
}

// ApplyRolloverCompactionPreserveInFlight performs rollover compaction during an active pre-send turn,
// preserving the newly submitted in-flight user message and running state.
func (m *DirectChatManager) ApplyRolloverCompactionPreserveInFlight(room, actor, summary, summaryPath, reason string) (protocol.DirectSession, protocol.DirectMessage) {
	return m.applyRolloverCompaction(room, actor, summary, summaryPath, reason, true)
}

func (m *DirectChatManager) applyRolloverCompaction(room, actor, summary, summaryPath, reason string, preserveInFlight bool) (protocol.DirectSession, protocol.DirectMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	prevTokens := th.session.EstimatedTokens
	prevTurns := th.session.Turns
	now := time.Now().UTC().Format(time.RFC3339)

	// Determine the lossless compaction boundary WITHOUT wiping visible chat history.
	// During pre-send rollover, the trailing user message is still in flight for the fresh session,
	// so compact strictly up to the message BEFORE it.
	compactedBeforeSeq := maxDirectSeqLocked(th)
	hasInFlightUser := (preserveInFlight || th.session.Running) && len(th.messages) > 0 && th.messages[len(th.messages)-1].Role == "user"
	if hasInFlightUser {
		inFlightSeq := th.messages[len(th.messages)-1].Seq
		if inFlightSeq > 0 {
			compactedBeforeSeq = inFlightSeq - 1
		}
	}

	th.session.SessionID = ""
	th.session.Bootstrapped = false
	th.session.BootstrapChars = 0
	th.session.BootstrapTokens = 0
	th.session.InjectedSources = nil
	th.session.PendingCompactionSummary = strings.TrimSpace(summary)
	th.session.CompactionSummary = strings.TrimSpace(summary)
	if compactedBeforeSeq > th.session.CompactedBeforeSeq {
		th.session.CompactedBeforeSeq = compactedBeforeSeq
	}
	th.session.CompactionCount++
	th.session.LastCompactionPath = strings.TrimSpace(summaryPath)
	th.session.Turns = 0

	var notice strings.Builder
	fmt.Fprintf(&notice, "### Context Compacted and Rolled Over to Fresh Session (#%d — Lossless History Preserved)\n\n", th.session.CompactionCount)
	fmt.Fprintf(&notice, "- Trigger: %s (previous session ~%d tokens / %d turns; compacted up to seq #%d)\n",
		nonEmpty(strings.TrimSpace(reason), "Reached auto-compaction threshold"), prevTokens, prevTurns, th.session.CompactedBeforeSeq)
	if summaryPath != "" {
		fmt.Fprintf(&notice, "- Summary file: `%s`\n", summaryPath)
	}
	notice.WriteString("- Previous browser session was closed while preserving your complete chat history above; the next turn opens a **fresh WebGemini session** with fresh SKILL/AGENTS.md + the continuation summary below:\n\n")
	notice.WriteString(strings.TrimSpace(summary))

	seq := nextDirectSeqLocked(th)
	sysMsg := protocol.DirectMessage{
		ID:        fmt.Sprintf("m-rollover-%d-%d", time.Now().UnixNano(), seq),
		Seq:       seq,
		Role:      "system",
		Content:   notice.String(),
		Backend:   th.session.Backend,
		CWD:       th.session.CWD,
		Timestamp: now,
	}
	appendHotMessageLocked(th, sysMsg)
	th.session.MessageCount = th.totalMessages
	if !hasInFlightUser {
		th.session.LastMessage = truncateOneLine("Context compacted into a fresh session", 160)
	}
	th.session.UpdatedAt = now
	bumpRevLocked(th)
	recomputeContextStatsLocked(th)
	m.saveAppendMessageLocked(th, sysMsg)

	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{
		Type:    "session",
		Session: &s,
		Message: &sysMsg,
	})
	return s, sysMsg
}
