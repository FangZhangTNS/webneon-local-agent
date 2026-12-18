package state

import (
	"fmt"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

// SQLite returns the underlying shared SQLiteStore so ProjectManager and other
// subsystems share the exact same WAL connection with zero lock contention.
func (m *DirectChatManager) SQLite() *SQLiteStore {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sqlStore
}

// MostRecentSession returns the most recently updated non-empty session in room
// (or globally across all rooms if room is empty), powering `wla ask --continue / -c`.
func (m *DirectChatManager) MostRecentSession(room string) (protocol.DirectSession, bool) {
	if m == nil {
		return protocol.DirectSession{}, false
	}
	room = strings.TrimSpace(room)
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *directThread
	for _, th := range m.threads {
		if room != "" && !strings.EqualFold(th.session.Room, room) {
			continue
		}
		if best == nil || th.session.UpdatedAt > best.session.UpdatedAt {
			best = th
		}
	}
	if best == nil {
		return protocol.DirectSession{}, false
	}
	return m.sessionSummaryLocked(best), true
}

// Fork creates an independent pi-style session branch from (room, fromActor) into
// (targetRoom, newActor), copying active messages up to upToSeq (0 = all) and
// seeding a fresh WebLLMDB hydration baseline so the next turn on the fork
// seamlessly starts a brand-new Gemini Web tab with full branched context.
func (m *DirectChatManager) Fork(room, fromActor, targetRoom, newActor string, upToSeq int) (protocol.DirectSession, error) {
	fromActor = strings.TrimSpace(fromActor)
	newActor = strings.TrimSpace(newActor)
	if fromActor == "" || newActor == "" {
		return protocol.DirectSession{}, fmt.Errorf("INVALID_ACTOR: both fromActor and newActor are required")
	}
	if !validSeatActor(newActor) {
		return protocol.DirectSession{}, fmt.Errorf("INVALID_ACTOR: %q is not a valid session name", newActor)
	}
	normRoom := protocol.NormalizeTaskID(room)
	if strings.TrimSpace(targetRoom) == "" {
		targetRoom = normRoom
	} else {
		targetRoom = protocol.NormalizeTaskID(targetRoom)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	srcKey := DirectKey(normRoom, fromActor)
	dstKey := DirectKey(targetRoom, newActor)
	if srcKey == dstKey {
		return protocol.DirectSession{}, fmt.Errorf("INVALID_ACTOR: fork target must differ from source")
	}
	if _, exists := m.threads[dstKey]; exists {
		return protocol.DirectSession{}, fmt.Errorf("ACTOR_EXISTS: session %q already exists", newActor)
	}
	src, ok := m.threads[srcKey]
	if !ok {
		return protocol.DirectSession{}, fmt.Errorf("SESSION_NOT_FOUND: source session %q not found", fromActor)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	allSrcMsgs := m.loadFullMessagesLocked(src)
	clonedMsgs := make([]protocol.DirectMessage, 0, len(allSrcMsgs))
	seq := 0
	for _, msg := range allSrcMsgs {
		if msg.Retracted {
			continue
		}
		if upToSeq > 0 && msg.Seq > upToSeq {
			break
		}
		seq++
		cp := cloneDirectMessage(msg)
		cp.ID = fmt.Sprintf("fork-%d-%d", time.Now().UnixNano(), seq)
		cp.Seq = seq
		clonedMsgs = append(clonedMsgs, cp)
	}

	forkSess := src.session
	forkSess.Key = dstKey
	forkSess.Room = targetRoom
	forkSess.Actor = newActor
	forkSess.WorkerSlot = m.allocateWorkerSlotLocked(targetRoom, newActor, "")
	forkSess.SessionID = ""
	forkSess.Bootstrapped = false // Force fresh Gemini Web tab + SQLite hydration on first fork turn
	forkSess.BootstrapChars = 0
	forkSess.BootstrapTokens = 0
	forkSess.InjectedSources = nil
	forkSess.CompactedBeforeSeq = 0
	forkSess.CompactionSummary = ""
	forkSess.PendingCompactionSummary = ""
	forkSess.CompactionCount = 0
	forkSess.LastCompactionPath = ""
	forkSess.PendingRenameNotice = ""
	forkSess.Running = false
	forkSess.Compacting = false
	forkSess.Rev = 1
	forkSess.MessageCount = len(clonedMsgs)
	forkSess.LastReadSeq = seq
	forkSess.UnreadCount = 0
	forkSess.UpdatedAt = now
	forkSess.Pinned = false
	forkSess.PinnedAt = ""

	hot := clonedMsgs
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

	forkThread := &directThread{
		session:       forkSess,
		messages:      hotCopy,
		totalMessages: len(clonedMsgs),
		maxSeq:        seq,
		evictedChars:  evictedChars,
		evictedTokens: evictedTokens,
	}
	recomputeContextStatsLocked(forkThread)
	forkThread.session.LastMessage = lastVisibleMessageLocked(forkThread)

	if m.sqlStore != nil {
		sessForDB := m.prepareSessionForPersistLocked(forkThread)
		if err := m.sqlStore.ReplaceThreadAndMessages(sessForDB, clonedMsgs); err != nil {
			return protocol.DirectSession{}, fmt.Errorf("FORK_PERSIST_FAILED: %w", err)
		}
	}
	m.threads[dstKey] = forkThread

	// Seed WebLLMDB so the forked branch hydrates smoothly on its first turn.
	if m.wgDB != nil && len(clonedMsgs) > 0 {
		m.wgDB.ImportFromDirectMessages(forkThread.session, clonedMsgs)
	}

	summary := m.sessionSummaryLocked(forkThread)
	return summary, nil
}
