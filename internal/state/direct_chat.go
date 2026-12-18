package state

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

const (
	maxDirectMessages = 400
	maxInFlightSteps  = 200
	directSubBufSize  = 64

	// WebLLMContextLimit is the empirical auto-compaction boundary observed on WebLLM (~500K tokens).
	WebLLMContextLimit = 500000
	// WebLLMAutoCompactThreshold triggers proactive rollover compaction at 80% of 500K (400K tokens)
	// so WebLLM's server-side dynamic compression never drops injected SKILL / AGENTS.md instructions.
	WebLLMAutoCompactThreshold = 400000
)

// EffectiveWebLLMContextLimit returns the configured WebLLM context window (default 500K,
// overrideable via WLA_WEBLLM_CONTEXT_LIMIT for different Gemini tiers).
func EffectiveWebLLMContextLimit() int {
	if raw := strings.TrimSpace(os.Getenv("WLA_WEBLLM_CONTEXT_LIMIT")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 16384 {
			return n
		}
	}
	return WebLLMContextLimit
}

// EffectiveWebLLMAutoCompactThreshold returns the proactive WebLLM rollover threshold
// (default 80% of EffectiveWebLLMContextLimit, overrideable via WLA_WEBLLM_COMPACT_THRESHOLD).
func EffectiveWebLLMAutoCompactThreshold() int {
	limit := EffectiveWebLLMContextLimit()
	if raw := strings.TrimSpace(os.Getenv("WLA_WEBLLM_COMPACT_THRESHOLD")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 8192 && n < limit {
			return n
		}
	}
	if limit == WebLLMContextLimit {
		return WebLLMAutoCompactThreshold
	}
	return (limit * 80) / 100
}

type directThread struct {
	session       protocol.DirectSession
	messages      []protocol.DirectMessage // bounded in-memory hot window (SQLite holds complete history)
	totalMessages int
	maxSeq        int
	evictedChars  int // cumulative chars of messages evicted beyond maxDirectMessages hot window
	evictedTokens int // cumulative estimated tokens of evicted messages (prevents 400K compaction misses)
	inFlightSteps []protocol.DirectStep
	inFlightDelta string
	shell         *shellbridge.ShellSession
	shellRoot     string
	cancel        context.CancelFunc
	turnGen       uint64
	compacting    bool
}

type directSubHandle struct {
	ch  chan protocol.DirectStreamEvent
	key string
}

// DirectChatManager owns persistent 1v1 Pi-style conversations across every
// connected CLI agent and WebLLM seat, backed by a pure-Go SQLite WAL
// single-source-of-truth database (`webllm-local-agent.db`), including host shell
// persistence, project-grouped session archives, cache-safe renames, local
// WebLLM truth DB, and SSE streaming.
type DirectChatManager struct {
	mu              sync.Mutex
	sqlStore        *SQLiteStore
	wgDB            *WebLLMDB
	threads         map[string]*directThread
	subs            map[string]map[*directSubHandle]struct{}
	writeErrorCount int64
	lastWriteErr    string
	lastWriteErrAt  string
}

// NewDirectChatManager initializes and loads persisted 1v1 threads and the local
// WebLLM truth database from the shared pure-Go SQLite WAL database under
// dataDir/webllm-local-agent.db (with lossless one-time cold migration from legacy
// direct/*.json, direct-archives/*/*.json, and webllm-db/*.json).
func NewDirectChatManager(dataDir string) *DirectChatManager {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	EnsureAgentRuleFiles(dataDir)

	sqlStore, err := OpenSQLiteStore(dataDir)
	if err != nil {
		slog.Warn("direct_chat sqlite open failed; running in degraded in-memory mode", "dataDir", dataDir, "err", err)
	}

	var wgDB *WebLLMDB
	if sqlStore != nil {
		wgDB = NewWebLLMDBWithSQLite(dataDir, sqlStore)
	} else {
		wgDB = NewWebLLMDB(dataDir)
	}

	m := &DirectChatManager{
		sqlStore: sqlStore,
		wgDB:     wgDB,
		threads:  make(map[string]*directThread),
		subs:     make(map[string]map[*directSubHandle]struct{}),
	}
	m.loadAll()
	return m
}

// Close cancels active turns and gracefully closes the SQLite WAL database handle.
func (m *DirectChatManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	var cancels []context.CancelFunc
	for _, th := range m.threads {
		if th != nil && th.cancel != nil {
			cancels = append(cancels, th.cancel)
			th.cancel = nil
		}
	}
	sqlStore := m.sqlStore
	wgDB := m.wgDB
	m.sqlStore = nil
	m.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	if wgDB != nil {
		_ = wgDB.Close()
	}
	if sqlStore != nil {
		return sqlStore.Close()
	}
	return nil
}

// DirectKey builds the canonical map key for a (room, actor) 1v1 session.
func DirectKey(room, actor string) string {
	r := protocol.NormalizeTaskID(strings.TrimSpace(room))
	a := strings.TrimSpace(actor)
	return r + ":" + a
}

func (m *DirectChatManager) workerSlotInUseLocked(slot string, excludeKey string) bool {
	slot = strings.TrimSpace(slot)
	if slot == "" {
		return false
	}
	for k, existing := range m.threads {
		if existing == nil || (excludeKey != "" && k == excludeKey) {
			continue
		}
		cur := strings.TrimSpace(existing.session.WorkerSlot)
		if cur == "" {
			cur = existing.session.Room + ":" + existing.session.Actor
		}
		if cur == slot {
			return true
		}
	}
	return false
}

func (m *DirectChatManager) allocateWorkerSlotLocked(room, actor string, excludeKey string) string {
	base := room + ":" + actor
	used := make(map[string]bool, len(m.threads))
	for k, existing := range m.threads {
		if existing == nil || (excludeKey != "" && k == excludeKey) {
			continue
		}
		slot := strings.TrimSpace(existing.session.WorkerSlot)
		if slot == "" {
			slot = existing.session.Room + ":" + existing.session.Actor
		}
		used[slot] = true
	}
	if !used[base] {
		return base
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s#%d", base, n)
		if !used[cand] {
			return cand
		}
	}
}

// ResolveWorkerSlot returns the existing thread's WorkerSlot if present, or the next
// collision-free WorkerSlot for (room, actor) without inserting a ghost thread entry.
func (m *DirectChatManager) ResolveWorkerSlot(room, actor string) string {
	r := protocol.NormalizeTaskID(strings.TrimSpace(room))
	a := strings.TrimSpace(actor)
	if m == nil {
		return r + ":" + a
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := DirectKey(room, actor)
	if th, ok := m.threads[key]; ok && th != nil {
		if slot := strings.TrimSpace(th.session.WorkerSlot); slot != "" {
			return slot
		}
		return th.session.Room + ":" + th.session.Actor
	}
	return m.allocateWorkerSlotLocked(r, a, "")
}

// Slash commands can create the thread before the first message arrives.
func (m *DirectChatManager) initialModeLocked(room string) string {
	if m.sqlStore != nil && !reservedProjectID(room) {
		projects, err := m.sqlStore.ListProjects()
		if err == nil {
			if p, ok, _ := MatchProject(projects, room); ok && p.DefaultMode == "sandbox" {
				return "sandbox"
			}
		}
	}
	return "ssh"
}

func (m *DirectChatManager) getOrCreateLocked(room, actor string) *directThread {
	key := DirectKey(room, actor)
	th, ok := m.threads[key]
	if ok {
		return th
	}
	r := protocol.NormalizeTaskID(strings.TrimSpace(room))
	a := strings.TrimSpace(actor)
	th = &directThread{
		session: protocol.DirectSession{
			Key:        key,
			Room:       r,
			Actor:      a,
			Rev:        1,
			WorkerSlot: m.allocateWorkerSlotLocked(r, a, ""),
			Mode:       m.initialModeLocked(r),
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		},
	}
	m.threads[key] = th
	return th
}

func (m *DirectChatManager) broadcastLocked(th *directThread, ev protocol.DirectStreamEvent) {
	if th == nil {
		return
	}
	ev.Key = th.session.Key
	for sub := range m.subs[th.session.Key] {
		select {
		case sub.ch <- ev:
		default:
			// Drop slow subscriber frame rather than blocking execution.
		}
	}
}

func (m *DirectChatManager) inFlightSnapshotLocked(room, actor string) (protocol.DirectSession, []protocol.DirectStep, string) {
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
		return s, nil, ""
	}
	s := m.sessionSummaryLocked(th)
	if !th.session.Running {
		return s, nil, ""
	}
	var steps []protocol.DirectStep
	if len(th.inFlightSteps) > 0 {
		steps = append([]protocol.DirectStep(nil), th.inFlightSteps...)
	}
	return s, steps, th.inFlightDelta
}

// InFlightSnapshot returns a copy of the session summary along with any cached
// in-flight steps and delta while a turn is running. It never creates a ghost thread.
func (m *DirectChatManager) InFlightSnapshot(room, actor string) (protocol.DirectSession, []protocol.DirectStep, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inFlightSnapshotLocked(room, actor)
}

// Subscribe attaches an SSE listener for one (room, actor) direct conversation
// without creating a ghost thread entry in m.threads.
func (m *DirectChatManager) Subscribe(room, actor string) (<-chan protocol.DirectStreamEvent, func()) {
	ch, cancel, _, _, _ := m.SubscribeWithSnapshot(room, actor)
	return ch, cancel
}

// SubscribeWithSnapshot atomically attaches an SSE listener and snapshots the current
// session plus any in-flight steps/delta under the same lock so reconnecting or switching
// back to a running session never misses or duplicates an in-flight step.
func (m *DirectChatManager) SubscribeWithSnapshot(room, actor string) (<-chan protocol.DirectStreamEvent, func(), protocol.DirectSession, []protocol.DirectStep, string) {
	key := DirectKey(room, actor)
	m.mu.Lock()
	if m.subs == nil {
		m.subs = make(map[string]map[*directSubHandle]struct{})
	}
	sub := &directSubHandle{
		ch:  make(chan protocol.DirectStreamEvent, directSubBufSize),
		key: key,
	}
	if m.subs[key] == nil {
		m.subs[key] = make(map[*directSubHandle]struct{})
	}
	m.subs[key][sub] = struct{}{}
	sess, steps, delta := m.inFlightSnapshotLocked(room, actor)
	m.mu.Unlock()

	cancel := func() {
		m.mu.Lock()
		if set := m.subs[sub.key]; set != nil {
			delete(set, sub)
			if len(set) == 0 {
				delete(m.subs, sub.key)
			}
		}
		m.mu.Unlock()
	}
	return sub.ch, cancel, sess, steps, delta
}

func (m *DirectChatManager) sessionSummaryLocked(th *directThread) protocol.DirectSession {
	s := th.session
	if s.Rev < 1 {
		s.Rev = 1
	}
	s.Compacting = th.compacting
	if th.totalMessages > len(th.messages) {
		s.MessageCount = th.totalMessages
	} else {
		s.MessageCount = len(th.messages)
	}
	s.UnreadCount = m.unreadCountLocked(th)
	m.attachLocalDBLocked(&s)
	return s
}

// List returns all known 1v1 sessions sorted with pinned first, then running, then most recent activity.
func (m *DirectChatManager) List() []protocol.DirectSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.DirectSession, 0, len(m.threads))
	for _, th := range m.threads {
		out = append(out, m.sessionSummaryLocked(th))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pinned != out[j].Pinned {
			return out[i].Pinned
		}
		if out[i].Pinned && out[i].PinnedAt != out[j].PinnedAt {
			return out[i].PinnedAt > out[j].PinnedAt
		}
		if out[i].Running != out[j].Running {
			return out[i].Running
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// DirectThreadSnapshot holds a deep-copied read-only snapshot of one active direct thread.
type DirectThreadSnapshot struct {
	Session  protocol.DirectSession
	Messages []protocol.DirectMessage
}

// SnapshotAllThreads returns deep-copied snapshots of all active direct threads for read-only search.
func (m *DirectChatManager) SnapshotAllThreads() []DirectThreadSnapshot {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DirectThreadSnapshot, 0, len(m.threads))
	for _, th := range m.threads {
		if th == nil {
			continue
		}
		out = append(out, DirectThreadSnapshot{
			Session:  m.sessionSummaryLocked(th),
			Messages: m.loadFullMessagesLocked(th),
		})
	}
	return out
}

// PeekSession returns a copy of an existing direct session without creating a ghost entry.
func (m *DirectChatManager) PeekSession(room, actor string) (protocol.DirectSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return protocol.DirectSession{}, false
	}
	return m.sessionSummaryLocked(th), true
}

// IsRunning reports whether (room, actor) currently has an active turn or compaction in flight
// without mutating m.threads.
func (m *DirectChatManager) IsRunning(room, actor string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return false
	}
	return th.session.Running || th.compacting
}

// SwitchBackend updates a thread's backend and resets engine-bound session/bootstrap state
// whenever the engine changes so the new engine initializes cleanly on the next turn.
func (m *DirectChatManager) SwitchBackend(room, actor, newBackend string) protocol.DirectSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	next := strings.TrimSpace(newBackend)
	if next != "" && !strings.EqualFold(th.session.Backend, next) {
		th.session.Backend = next
		th.session.SessionID = ""
		th.session.Bootstrapped = false
		th.session.BootstrapChars = 0
		th.session.BootstrapTokens = 0
		th.session.InjectedSources = nil
		recomputeContextStatsLocked(th)
	}
	bumpRevLocked(th)
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	m.saveLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s
}

func applyConfigureLocked(th *directThread, backend, title, cwd, mode, model string) {
	if b := strings.TrimSpace(backend); b != "" {
		th.session.Backend = b
	}
	if t := strings.TrimSpace(title); t != "" {
		th.session.Title = t
	}
	if c := strings.TrimSpace(cwd); c != "" {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			if abs, aErr := filepath.Abs(c); aErr == nil {
				c = abs
			}
			th.session.CWD = c
			if th.shell != nil && th.shellRoot != c {
				th.shell = nil
				th.shellRoot = ""
			} else if th.shell != nil {
				_ = th.shell.SetCWD(c)
			}
		}
	}
	if md := strings.ToLower(strings.TrimSpace(mode)); md == "ssh" || md == "sandbox" {
		th.session.Mode = md
	}
	if mod := strings.TrimSpace(model); mod != "" {
		th.session.Model = mod
	}
}

// Configure updates metadata (backend/title/cwd/mode/model) on a thread.
func (m *DirectChatManager) Configure(room, actor, backend, title, cwd, mode, model string) protocol.DirectSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	applyConfigureLocked(th, backend, title, cwd, mode, model)
	bumpRevLocked(th)
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	m.saveLocked(th)
	return m.sessionSummaryLocked(th)
}

// EnsureShell returns (or lazily creates) the persistent host shell for a WebLLM direct session.
func (m *DirectChatManager) EnsureShell(room, actor, initialCWD string) (*shellbridge.ShellSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	dir := strings.TrimSpace(initialCWD)
	if th.shell != nil && dir == "" {
		return th.shell, nil
	}
	if dir == "" {
		dir = th.session.CWD
	}
	if th.shell != nil {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		if abs == th.shellRoot {
			return th.shell, nil
		}
	}
	sh, err := shellbridge.NewShellSession(dir)
	if err != nil {
		return nil, err
	}
	th.shell = sh
	th.shellRoot = sh.CWD()
	th.session.CWD = sh.CWD()
	th.session.ShellKind = sh.Kind()
	return sh, nil
}

// Reset clears the message history and resets Bootstrapped + SessionID so the
// next message starts a brand-new session and re-injects bootstrap context cleanly.
func (m *DirectChatManager) Reset(room, actor string) protocol.DirectSession {
	m.Abort(room, actor)
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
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
	th.session.Running = false
	th.session.ContextChars = 0
	th.session.EstimatedTokens = 0
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	bumpRevLocked(th)
	if m.wgDB != nil {
		m.wgDB.Reset(th.session.Key)
	}
	m.saveReplaceMessagesLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "cleared", Session: &s})
	return s
}

// Delete removes a thread's runtime shell and aborts any running turn (on seat-rm).
// Non-empty threads are automatically archived into the project archive collection first.
func (m *DirectChatManager) Delete(room, actor string) {
	_, _ = m.Archive(room, actor, "", "session closed")
}

// SetAvatarURL sets or clears a custom avatar URL for a direct session.
func (m *DirectChatManager) SetAvatarURL(room, actor, avatarURL string) protocol.DirectSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	if avatarURL == "default" || avatarURL == "reset" {
		th.session.AvatarURL = ""
	} else {
		th.session.AvatarURL = strings.TrimSpace(avatarURL)
	}
	th.session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	bumpRevLocked(th)
	m.saveLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s
}

// SetPinned pins or unpins a direct session and persists + broadcasts the change.
func (m *DirectChatManager) SetPinned(room, actor string, pinned bool) (protocol.DirectSession, bool) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return protocol.DirectSession{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	th := m.getOrCreateLocked(room, actor)
	th.session.Pinned = pinned
	if pinned {
		th.session.PinnedAt = time.Now().UTC().Format(time.RFC3339)
	} else {
		th.session.PinnedAt = ""
	}
	bumpRevLocked(th)
	m.saveLocked(th)
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, true
}

// Rename changes an agent's name WITHOUT mutating any prior messages (protecting prompt cache).
// Instead, it queues a one-time notice ("Your actor name has been changed to ...") to be prepended to the next outgoing prompt.
func (m *DirectChatManager) Rename(room, oldActor, newActor string) (protocol.DirectSession, error) {
	oldActor = strings.TrimSpace(oldActor)
	newActor = strings.TrimSpace(newActor)
	if oldActor == "" || newActor == "" {
		return protocol.DirectSession{}, fmt.Errorf("INVALID_ACTOR: both oldActor and newActor are required")
	}
	if !validSeatActor(newActor) {
		return protocol.DirectSession{}, fmt.Errorf("INVALID_ACTOR: %q is not a valid actor name", newActor)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	oldKey := DirectKey(room, oldActor)
	newKey := DirectKey(room, newActor)
	if oldKey == newKey {
		th := m.getOrCreateLocked(room, oldActor)
		return m.sessionSummaryLocked(th), nil
	}
	if _, clash := m.threads[newKey]; clash {
		return protocol.DirectSession{}, fmt.Errorf("ACTOR_EXISTS: %q already has an active session in this room", newActor)
	}
	th := m.getOrCreateLocked(room, oldActor)
	if th.session.Running || th.compacting {
		return protocol.DirectSession{}, protocol.ErrTurnInProgress(fmt.Sprintf("cannot rename %q while a turn is running; abort first", oldActor))
	}
	if th.session.WorkerSlot == "" {
		th.session.WorkerSlot = th.session.Room + ":" + th.session.Actor
	}
	now := time.Now().UTC().Format(time.RFC3339)
	nextSess := th.session
	nextSess.Key = newKey
	nextSess.Actor = newActor
	nextSess.PendingRenameNotice = fmt.Sprintf("Your actor name has been changed to %s (previously: %s).", newActor, oldActor)
	nextSess.UpdatedAt = now
	if nextSess.Rev < 1 {
		nextSess.Rev = 1
	}
	nextSess.Rev++

	if m.sqlStore != nil {
		sessForDB := nextSess
		sessForDB.Running = false
		sessForDB.Compacting = false
		if err := m.sqlStore.RenameThread(oldKey, sessForDB); err != nil {
			slog.Warn("direct_chat sqlite RenameThread failed", "oldKey", oldKey, "newKey", newKey, "err", err)
			return protocol.DirectSession{}, fmt.Errorf("RENAME_PERSIST_FAILED: %w", err)
		}
	}

	delete(m.threads, oldKey)
	if oldSubs, ok := m.subs[oldKey]; ok {
		delete(m.subs, oldKey)
		if m.subs[newKey] == nil {
			m.subs[newKey] = make(map[*directSubHandle]struct{}, len(oldSubs))
		}
		for sub := range oldSubs {
			sub.key = newKey
			m.subs[newKey][sub] = struct{}{}
		}
	}
	th.session = nextSess
	m.threads[newKey] = th
	if m.wgDB != nil {
		m.wgDB.Rename(oldKey, newKey, newActor)
	}
	s := m.sessionSummaryLocked(th)
	m.broadcastLocked(th, protocol.DirectStreamEvent{Type: "session", Session: &s})
	return s, nil
}

// PeekRenameNotice reads any pending rename notice without clearing it so
// failed/aborted pre-flight turns never lose the rename preamble.
func (m *DirectChatManager) PeekRenameNotice(room, actor string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	th, ok := m.threads[DirectKey(room, actor)]
	if !ok || th == nil {
		return ""
	}
	return th.session.PendingRenameNotice
}

func truncateOneLine(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes]) + "…"
}

// truncateOneLineMax collapses whitespace and strictly bounds the output to <= maxRunes runes.
func truncateOneLineMax(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}
