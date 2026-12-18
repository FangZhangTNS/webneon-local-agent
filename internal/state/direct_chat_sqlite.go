package state

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

type persistedDirectThread struct {
	Session  protocol.DirectSession   `json:"session"`
	Messages []protocol.DirectMessage `json:"messages"`
}

// DirectPersistHealth exposes SQLite write health telemetry for diagnostics and tests.
type DirectPersistHealth struct {
	WriteErrorCount int64  `json:"writeErrorCount"`
	LastWriteErr    string `json:"lastWriteErr,omitempty"`
	LastWriteErrAt  string `json:"lastWriteErrAt,omitempty"`
}

// SQLiteStore returns the underlying SQLite WAL single-source-of-truth store (may be nil on open failure).
func (m *DirectChatManager) SQLiteStore() *SQLiteStore {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sqlStore
}

// WebLLMDB returns the local WebLLM conversation truth database owned by this manager.
func (m *DirectChatManager) WebLLMDB() *WebLLMDB {
	if m == nil {
		return nil
	}
	return m.wgDB
}

// WebLLMDBSummary returns the current local DB summary for (room, actor), or nil if none exists.
func (m *DirectChatManager) WebLLMDBSummary(room, actor string) *protocol.DirectLocalDBSummary {
	if m == nil || m.wgDB == nil {
		return nil
	}
	return m.wgDB.Summary(DirectKey(room, actor))
}

func (m *DirectChatManager) attachLocalDBLocked(s *protocol.DirectSession) {
	if s == nil {
		return
	}
	var convMsgs int
	if th, ok := m.threads[s.Key]; ok && th != nil {
		convMsgs = countConversationMessages(th.messages)
	}
	if m.wgDB != nil {
		if sum := m.wgDB.Summary(s.Key); sum != nil {
			cp := *sum
			if cp.MessageCount == 0 && convMsgs > 0 {
				cp.MessageCount = convMsgs
			}
			s.LocalDB = &cp
			if s.MessageCount == 0 && cp.MessageCount > 0 {
				s.MessageCount = cp.MessageCount
			}
			return
		}
	}
	if strings.EqualFold(strings.TrimSpace(s.Backend), protocol.BackendWebLLM) {
		s.LocalDB = &protocol.DirectLocalDBSummary{
			SessionID:    s.Key,
			SyncStatus:   WebLLMSyncLocalOnly,
			MessageCount: convMsgs,
		}
		return
	}
	s.LocalDB = nil
}

// sanitizeDirectFilename removes all Windows-illegal filename characters
// (* ? " < > | : / \ and control chars) while preserving deterministic readability.
func sanitizeDirectFilename(key string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(key) {
		switch {
		case r == ':':
			b.WriteString("__")
		case r < 0x20 || r == 0x7f || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || r == '/' || r == '\\' || r == ' ':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	safe := strings.TrimRight(b.String(), ". ")
	if safe == "" {
		return "session"
	}
	return safe
}

func readDirectThreadFile(path string) (persistedDirectThread, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return persistedDirectThread{}, false
	}
	var disk persistedDirectThread
	if json.Unmarshal(raw, &disk) != nil || strings.TrimSpace(disk.Session.Actor) == "" {
		return persistedDirectThread{}, false
	}
	return disk, true
}

func bumpRevLocked(th *directThread) {
	if th == nil {
		return
	}
	if th.session.Rev < 1 {
		th.session.Rev = 1
	} else {
		th.session.Rev++
	}
}

func (m *DirectChatManager) loadAll() {
	if m.sqlStore == nil {
		return
	}
	loaded, err := m.sqlStore.LoadAllThreads(maxDirectMessages)
	if err != nil {
		slog.Warn("direct_chat sqlite loadAll failed", "err", err)
		return
	}
	for _, item := range loaded {
		key := DirectKey(item.Session.Room, item.Session.Actor)
		sess := item.Session
		sess.Key = key
		sess.Running = false
		sess.Compacting = false
		if sess.Rev < 1 {
			sess.Rev = 1
		}
		sess.MessageCount = item.TotalMessages
		sess.UnreadCount = item.UnreadCount
		th := &directThread{
			session:       sess,
			messages:      item.HotMessages,
			totalMessages: item.TotalMessages,
			maxSeq:        item.MaxSeq,
			evictedChars:  item.EvictedChars,
			evictedTokens: item.EvictedTokens,
		}
		recomputeContextStatsLocked(th)
		m.threads[key] = th
	}
}

// PersistHealth returns SQLite write error telemetry for DirectChatManager.
func (m *DirectChatManager) PersistHealth() DirectPersistHealth {
	if m == nil {
		return DirectPersistHealth{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return DirectPersistHealth{
		WriteErrorCount: m.writeErrorCount,
		LastWriteErr:    m.lastWriteErr,
		LastWriteErrAt:  m.lastWriteErrAt,
	}
}

func (m *DirectChatManager) recordPersistErrLocked(op, key string, err error) {
	if err == nil {
		return
	}
	m.writeErrorCount++
	m.lastWriteErr = fmt.Sprintf("%s(%s): %v", op, key, err)
	m.lastWriteErrAt = time.Now().UTC().Format(time.RFC3339)
	slog.Error("direct_chat sqlite persist failed", "op", op, "key", key, "count", m.writeErrorCount, "err", err)
}

func appendHotMessageLocked(th *directThread, msg protocol.DirectMessage) {
	th.messages = append(th.messages, msg)
	th.totalMessages++
	if msg.Seq > th.maxSeq {
		th.maxSeq = msg.Seq
	}
	if len(th.messages) > maxDirectMessages {
		excess := len(th.messages) - maxDirectMessages
		for i := 0; i < excess; i++ {
			c, t := directMessageContextSize(th.messages[i])
			th.evictedChars += c
			th.evictedTokens += t
		}
		th.messages = th.messages[excess:]
	}
}

func (m *DirectChatManager) prepareSessionForPersistLocked(th *directThread) protocol.DirectSession {
	sess := th.session
	sess.Running = false
	sess.Compacting = false
	if sess.Rev < 1 {
		sess.Rev = 1
	}
	if th.totalMessages < len(th.messages) {
		th.totalMessages = len(th.messages)
	}
	sess.MessageCount = th.totalMessages
	sess.UnreadCount = m.unreadCountLocked(th)
	return sess
}

func (m *DirectChatManager) saveLocked(th *directThread) error {
	if th == nil || th.session.Actor == "" || m.sqlStore == nil {
		return nil
	}
	sess := m.prepareSessionForPersistLocked(th)
	if err := m.sqlStore.UpsertThread(sess); err != nil {
		m.recordPersistErrLocked("UpsertThread", sess.Key, err)
		return err
	}
	return nil
}

func (m *DirectChatManager) saveAppendMessageLocked(th *directThread, msg protocol.DirectMessage) error {
	if th == nil || th.session.Actor == "" || m.sqlStore == nil {
		return nil
	}
	sess := m.prepareSessionForPersistLocked(th)
	if err := m.sqlStore.AppendThreadMessage(sess, msg); err != nil {
		m.recordPersistErrLocked("AppendThreadMessage", sess.Key, err)
		return err
	}
	return nil
}

func (m *DirectChatManager) saveUpdateMessageLocked(th *directThread, msg protocol.DirectMessage) error {
	if th == nil || th.session.Actor == "" || m.sqlStore == nil {
		return nil
	}
	sess := m.prepareSessionForPersistLocked(th)
	if err := m.sqlStore.UpdateMessageAndThread(sess, msg); err != nil {
		m.recordPersistErrLocked("UpdateMessageAndThread", sess.Key, err)
		return err
	}
	return nil
}

func (m *DirectChatManager) saveReplaceMessagesLocked(th *directThread) error {
	if th == nil || th.session.Actor == "" || m.sqlStore == nil {
		return nil
	}
	sess := m.prepareSessionForPersistLocked(th)
	if err := m.sqlStore.ReplaceThreadAndMessages(sess, th.messages); err != nil {
		m.recordPersistErrLocked("ReplaceThreadAndMessages", sess.Key, err)
		return err
	}
	return nil
}

func (m *DirectChatManager) loadFullMessagesLocked(th *directThread) []protocol.DirectMessage {
	if th == nil {
		return []protocol.DirectMessage{}
	}
	if m.sqlStore != nil && th.totalMessages > len(th.messages) {
		if all, err := m.sqlStore.LoadThreadMessages(th.session.Key); err == nil {
			return all
		}
	}
	msgs := make([]protocol.DirectMessage, len(th.messages))
	for i, msg := range th.messages {
		msgs[i] = cloneDirectMessage(msg)
	}
	return msgs
}
