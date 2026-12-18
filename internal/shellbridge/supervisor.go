package shellbridge

import (
	"context"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxFingerprintHashBytes = 64 * 1024

// FileFingerprint captures lightweight change metadata for a workspace file (no git required).
type FileFingerprint struct {
	Size      int64
	ModTimeNs int64
	HasHash   bool
	Hash      uint64
}

// WorkspaceDiff lists relative paths changed between two workspace snapshots.
type WorkspaceDiff struct {
	Added    []string `json:"added,omitempty"`
	Modified []string `json:"modified,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
}

func (d WorkspaceDiff) Empty() bool {
	return len(d.Added) == 0 && len(d.Modified) == 0 && len(d.Deleted) == 0
}

func (d WorkspaceDiff) Total() int {
	return len(d.Added) + len(d.Modified) + len(d.Deleted)
}

// FormatSummary renders a concise, human- and LLM-readable diff list.
func (d WorkspaceDiff) FormatSummary(limit int) string {
	if limit <= 0 {
		limit = 30
	}
	lines := make([]string, 0, min(d.Total(), limit)+1)
	addLines := func(prefix string, paths []string) {
		for _, p := range paths {
			if len(lines) >= limit {
				return
			}
			lines = append(lines, prefix+" "+p)
		}
	}
	addLines("[+]", d.Added)
	addLines("[M]", d.Modified)
	addLines("[-]", d.Deleted)
	if extra := d.Total() - len(lines); extra > 0 {
		lines = append(lines, fmt.Sprintf("... and %d more file(s)", extra))
	}
	return strings.Join(lines, "\n")
}

// SnapshotWorkspace scans all non-ignored files inside root without requiring git.
func SnapshotWorkspace(root string) (map[string]FileFingerprint, error) {
	return SnapshotWorkspaceWithCache(root, nil)
}

// SnapshotWorkspaceWithCache scans all non-ignored files inside root, reusing the
// previous snapshot's FNV-64a content hash whenever a file's (Size, ModTimeNs)
// metadata is unchanged so periodic polling avoids reading unchanged files from disk.
func SnapshotWorkspaceWithCache(root string, prev map[string]FileFingerprint) (map[string]FileFingerprint, error) {
	snap := make(map[string]FileFingerprint)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (searchSkipDirs[name] || isProtectedSegment(name) || strings.HasPrefix(name, ".ac-")) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || isProtectedSegment(name) {
			return nil
		}
		if strings.HasPrefix(name, ".ac-bridge-") || strings.HasPrefix(name, ".ac-tmp-") || isIgnoredNoiseFile(name) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		fp := FileFingerprint{
			Size:      info.Size(),
			ModTimeNs: info.ModTime().UnixNano(),
		}
		if prev != nil {
			if old, ok := prev[relSlash]; ok && old.Size == fp.Size && old.ModTimeNs == fp.ModTimeNs && (old.HasHash || fp.Size > maxFingerprintHashBytes) {
				snap[relSlash] = old
				return nil
			}
		}
		if info.Size() <= maxFingerprintHashBytes {
			if raw, readErr := os.ReadFile(p); readErr == nil {
				h := fnv.New64a()
				_, _ = h.Write(raw)
				fp.HasHash = true
				fp.Hash = h.Sum64()
			}
		}
		snap[relSlash] = fp
		return nil
	})
	return snap, err
}

func cloneSnapshot(src map[string]FileFingerprint) map[string]FileFingerprint {
	if src == nil {
		return nil
	}
	dst := make(map[string]FileFingerprint, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// DiffSnapshots computes sorted added/modified/deleted lists between two workspace snapshots.
func DiffSnapshots(prev, curr map[string]FileFingerprint) WorkspaceDiff {
	var diff WorkspaceDiff
	for path, cf := range curr {
		pf, existed := prev[path]
		if !existed {
			diff.Added = append(diff.Added, path)
		} else if pf.Size != cf.Size || pf.ModTimeNs != cf.ModTimeNs || (pf.HasHash && cf.HasHash && pf.Hash != cf.Hash) {
			diff.Modified = append(diff.Modified, path)
		}
	}
	for path := range prev {
		if _, exists := curr[path]; !exists {
			diff.Deleted = append(diff.Deleted, path)
		}
	}
	sort.Strings(diff.Added)
	sort.Strings(diff.Modified)
	sort.Strings(diff.Deleted)
	return diff
}

// MentionEvent is one incoming room mention for the supervised WebLLM actor.
type MentionEvent struct {
	Seq     uint64
	Actor   string
	Message string
}

// SupervisorCallbacks connects the supervisor loop to Room mentions, optional git enrichment,
// target actor behavior collection, workspace change broadcast, and wake execution.
type SupervisorCallbacks struct {
	ActiveCheck          func() bool // Optional: returns false when room or seat no longer exists (auto-stops supervisor)
	PollMentions         func(room, actor string, afterSeq uint64) (events []MentionEvent, latestSeq uint64, err error)
	CollectActorBehavior func(room, targetActor string, since time.Time) string
	OnWorkspaceDiff      func(room string, diff WorkspaceDiff)
	GitSummary           func(root string) (head string, summary string)
	RunBridge            func(ctx context.Context, prompt string, steer bool) (RunResult, error)
	OnWakePost           func(room, actor, summary string)
	Log                  func(stream, line string)
}

// SupervisorConfig configures one passive room+workspace/actor supervisor.
type SupervisorConfig struct {
	Room             string        `json:"room"`
	Actor            string        `json:"actor"`
	Backend          string        `json:"backend,omitempty"`
	Root             string        `json:"root"`
	TargetActor      string        `json:"targetActor,omitempty"`      // Optional: supervise a specific room participant
	WatchPaths       []string      `json:"watchPaths,omitempty"`       // Optional: specific relative files/globs (empty = whole project)
	BehaviorInterval time.Duration `json:"behaviorInterval,omitempty"` // Periodic push interval when TargetActor is set
	PollInterval     time.Duration `json:"pollInterval"`
	Debounce         time.Duration `json:"debounce"` // Quiet window after last file change before waking
	Cooldown         time.Duration `json:"cooldown"` // Minimum gap between automatic file-change wakes
	WatchFiles       bool          `json:"watchFiles"`
	WatchRoom        bool          `json:"watchRoom"`
}

// SupervisorStatus is the JSON-friendly live telemetry for one supervisor.
type SupervisorStatus struct {
	Key                  string   `json:"key"`
	Room                 string   `json:"room"`
	Actor                string   `json:"actor"`
	Backend              string   `json:"backend,omitempty"`
	Root                 string   `json:"root"`
	TargetActor          string   `json:"targetActor,omitempty"`
	WatchPaths           []string `json:"watchPaths,omitempty"`
	BehaviorIntervalSec  int      `json:"behaviorIntervalSec,omitempty"`
	Running              bool     `json:"running"`
	WatchFiles           bool     `json:"watchFiles"`
	WatchRoom            bool     `json:"watchRoom"`
	DebounceSec          int      `json:"debounceSec"`
	CooldownSec          int      `json:"cooldownSec"`
	EffectiveCooldownSec int      `json:"effectiveCooldownSec"`
	Throttled            bool     `json:"throttled,omitempty"`
	RecentWakes10m       int      `json:"recentWakes10m"`
	StartedAt            string   `json:"startedAt,omitempty"`
	LastWakeAt           string   `json:"lastWakeAt,omitempty"`
	LastReason           string   `json:"lastReason,omitempty"`
	LastSummary          string   `json:"lastSummary,omitempty"`
	LastError            string   `json:"lastError,omitempty"`
	LastEventSeq         uint64   `json:"lastEventSeq"`
	WakeCount            int      `json:"wakeCount"`
	PendingChange        bool     `json:"pendingChange"`
}

// Supervisor watches a workspace (or specific files), optional target actor behavior,
// and room mentions, automatically waking any supervising seat without relying on self-reporting.
type Supervisor struct {
	key string
	cfg SupervisorConfig
	cb  SupervisorCallbacks

	mu                sync.Mutex
	running           bool
	cancel            context.CancelFunc
	done              chan struct{}
	startedAt         time.Time
	lastWakeAt        time.Time
	lastBehaviorCheck time.Time
	wakeTimes         []time.Time
	lastReason        string
	lastSummary       string
	lastError         string
	lastEventSeq      uint64
	wakeCount         int
	hasSteered        bool
	baseSnap          map[string]FileFingerprint
	pendingSnap       map[string]FileFingerprint
	pendingSince      time.Time
	lastGitHead       string
}

// NewSupervisor initializes a Supervisor with current workspace + mention baselines
// so pre-existing files do not trigger an immediate false alarm.
func NewSupervisor(cfg SupervisorConfig, cb SupervisorCallbacks) (*Supervisor, error) {
	cfg.Room = strings.TrimSpace(cfg.Room)
	cfg.Actor = strings.TrimSpace(cfg.Actor)
	cfg.Root = strings.TrimSpace(cfg.Root)
	if cfg.Room == "" || cfg.Actor == "" || cfg.Root == "" {
		return nil, fmt.Errorf("room, actor, and root are required")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 3 * time.Second
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = 15 * time.Second
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Second
	}
	if cfg.TargetActor != "" && cfg.BehaviorInterval <= 0 {
		cfg.BehaviorInterval = 60 * time.Second
	}
	if !cfg.WatchFiles && !cfg.WatchRoom {
		cfg.WatchFiles = true
		cfg.WatchRoom = true
	}

	snap, err := SnapshotWorkspace(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("initial workspace snapshot: %w", err)
	}
	var initSeq uint64
	if cfg.WatchRoom && cb.PollMentions != nil {
		if _, latest, err := cb.PollMentions(cfg.Room, cfg.Actor, 0); err == nil {
			initSeq = latest
		}
	}
	var initHead string
	if cb.GitSummary != nil {
		initHead, _ = cb.GitSummary(cfg.Root)
	}

	return &Supervisor{
		key:               cfg.Room + ":" + cfg.Actor,
		cfg:               cfg,
		cb:                cb,
		baseSnap:          snap,
		lastEventSeq:      initSeq,
		lastGitHead:       initHead,
		lastBehaviorCheck: time.Now(),
	}, nil
}

func (s *Supervisor) log(stream, msg string) {
	if s.cb.Log != nil {
		s.cb.Log(stream, "[supervisor] "+msg)
	}
}

// Start launches the background watch loop.
func (s *Supervisor) Start(parent context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.done = make(chan struct{})
	s.running = true
	s.startedAt = time.Now()
	s.mu.Unlock()

	s.log("stdout", fmt.Sprintf("started room=%s actor=%s root=%s debounce=%s cooldown=%s",
		s.cfg.Room, s.cfg.Actor, s.cfg.Root, s.cfg.Debounce, s.cfg.Cooldown))

	go func() {
		defer func() {
			s.mu.Lock()
			s.running = false
			close(s.done)
			s.mu.Unlock()
			s.log("stdout", "stopped")
		}()
		ticker := time.NewTicker(s.cfg.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = s.Step(ctx, false)
			}
		}
	}()
}

// Stop terminates the background watch loop and waits for it to exit.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func isIgnoredNoiseFile(name string) bool {
	low := strings.ToLower(name)
	for _, suffix := range []string{".tmp", ".exe", ".dll", ".pdb", ".log", ".pyc", ".o", ".obj", ".map", ".ac.md"} {
		if strings.HasSuffix(low, suffix) {
			return true
		}
	}
	return false
}

func (s *Supervisor) recentWakes10mLocked(now time.Time) int {
	cutoff := now.Add(-10 * time.Minute)
	kept := s.wakeTimes[:0]
	for _, ts := range s.wakeTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.wakeTimes = kept
	return len(s.wakeTimes)
}

// effectiveCooldownLocked applies adaptive backoff when automatic file-change
// wakes happen frequently, preventing runaway token burn during active coding.
func (s *Supervisor) effectiveCooldownLocked(now time.Time) (time.Duration, bool) {
	recent := s.recentWakes10mLocked(now)
	cd := s.cfg.Cooldown
	switch {
	case recent >= 4:
		cd = min(cd*4, 5*time.Minute)
		return cd, true
	case recent >= 3:
		cd = min(cd*2, 3*time.Minute)
		return cd, true
	default:
		return cd, false
	}
}

// Status returns a thread-safe status snapshot.
func (s *Supervisor) Status() SupervisorStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	recent := s.recentWakes10mLocked(now)
	effCD, throttled := s.effectiveCooldownLocked(now)
	st := SupervisorStatus{
		Key:                  s.key,
		Room:                 s.cfg.Room,
		Actor:                s.cfg.Actor,
		Backend:              s.cfg.Backend,
		Root:                 s.cfg.Root,
		TargetActor:          s.cfg.TargetActor,
		WatchPaths:           append([]string(nil), s.cfg.WatchPaths...),
		BehaviorIntervalSec:  int(s.cfg.BehaviorInterval.Seconds()),
		Running:              s.running,
		WatchFiles:           s.cfg.WatchFiles,
		WatchRoom:            s.cfg.WatchRoom,
		DebounceSec:          int(s.cfg.Debounce.Seconds()),
		CooldownSec:          int(s.cfg.Cooldown.Seconds()),
		EffectiveCooldownSec: int(effCD.Seconds()),
		Throttled:            throttled,
		RecentWakes10m:       recent,
		LastReason:           s.lastReason,
		LastSummary:          s.lastSummary,
		LastError:            s.lastError,
		LastEventSeq:         s.lastEventSeq,
		WakeCount:            s.wakeCount,
		PendingChange:        s.pendingSnap != nil,
	}
	if !s.startedAt.IsZero() {
		st.StartedAt = s.startedAt.UTC().Format(time.RFC3339)
	}
	if !s.lastWakeAt.IsZero() {
		st.LastWakeAt = s.lastWakeAt.UTC().Format(time.RFC3339)
	}
	return st
}

// Step performs one check cycle. If forceImmediate is true (used by --once / tests),
// pending file changes wake immediately without waiting for debounce/cooldown.
func (s *Supervisor) Step(ctx context.Context, forceImmediate bool) (woke bool, err error) {
	if s.cb.ActiveCheck != nil && !s.cb.ActiveCheck() {
		s.log("stdout", "room or seat removed; auto-stopping supervisor to prevent token waste")
		s.mu.Lock()
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return false, nil
	}
	now := time.Now()
	var reasons []string
	var promptParts []string

	// 1. Check incoming Room @mentions (immediate wake, no debounce needed).
	if s.cfg.WatchRoom && s.cb.PollMentions != nil {
		s.mu.Lock()
		afterSeq := s.lastEventSeq
		s.mu.Unlock()

		mentions, latestSeq, mErr := s.cb.PollMentions(s.cfg.Room, s.cfg.Actor, afterSeq)
		if mErr == nil {
			s.mu.Lock()
			if latestSeq > s.lastEventSeq {
				s.lastEventSeq = latestSeq
			}
			s.mu.Unlock()
			if len(mentions) > 0 {
				reasons = append(reasons, fmt.Sprintf("mention(%d)", len(mentions)))
				var mb strings.Builder
				mb.WriteString("### New Room Mentions\n")
				for _, ev := range mentions {
					fmt.Fprintf(&mb, "- [seq=%d] **%s**: %s\n", ev.Seq, ev.Actor, strings.TrimSpace(ev.Message))
				}
				promptParts = append(promptParts, mb.String())
			}
		}
	}

	// 2. Check workspace files (works with OR without git) with quiet-debounce & cooldown.
	// Debounce/cooldown only gates file-change reasons and MUST NEVER swallow already-collected @mentions.
	var currSnap map[string]FileFingerprint
	fileReady := false
	hasPendingFiles := false
	if s.cfg.WatchFiles {
		var cache map[string]FileFingerprint
		if !forceImmediate {
			s.mu.Lock()
			if s.pendingSnap != nil {
				cache = s.pendingSnap
			} else {
				cache = s.baseSnap
			}
			s.mu.Unlock()
		}
		var snapErr error
		currSnap, snapErr = SnapshotWorkspaceWithCache(s.cfg.Root, cache)
		if snapErr == nil {
			s.mu.Lock()
			baseDiff := filterWorkspaceDiff(DiffSnapshots(s.baseSnap, currSnap), s.cfg.WatchPaths)
			gitHead := ""
			gitInfo := ""
			if s.cb.GitSummary != nil {
				gitHead, gitInfo = s.cb.GitSummary(s.cfg.Root)
			}
			gitCommitChanged := len(s.cfg.WatchPaths) == 0 && gitHead != "" && s.lastGitHead != "" && gitHead != s.lastGitHead

			if !baseDiff.Empty() || gitCommitChanged {
				if forceImmediate || gitCommitChanged {
					// Commit happened or caller forced immediate check: wake now.
					fileReady = true
				} else if s.pendingSnap == nil {
					// First observation of file edits: start quiet debounce timer.
					s.pendingSnap = currSnap
					s.pendingSince = now
					hasPendingFiles = true
				} else if !filterWorkspaceDiff(DiffSnapshots(s.pendingSnap, currSnap), s.cfg.WatchPaths).Empty() {
					// Files are still actively being modified: reset quiet timer.
					s.pendingSnap = currSnap
					s.pendingSince = now
					hasPendingFiles = true
				} else if now.Sub(s.pendingSince) < s.cfg.Debounce {
					// Waiting for quiet window to elapse.
					hasPendingFiles = true
				} else if effCD, _ := s.effectiveCooldownLocked(now); !s.lastWakeAt.IsZero() && now.Sub(s.lastWakeAt) < effCD {
					// Cooldown (with adaptive anti-storm backoff) active between consecutive automatic file wakes.
					hasPendingFiles = true
				} else {
					fileReady = true
				}
				if fileReady {
					s.pendingSnap = nil
					s.pendingSince = time.Time{}
					if gitHead != "" {
						s.lastGitHead = gitHead
					}
				}
				s.mu.Unlock()

				if fileReady {
					if !baseDiff.Empty() && s.cb.OnWorkspaceDiff != nil {
						s.cb.OnWorkspaceDiff(s.cfg.Room, baseDiff)
					}
					if gitCommitChanged {
						reasons = append(reasons, "git_commit")
					}
					if !baseDiff.Empty() {
						reasons = append(reasons, fmt.Sprintf("files(%d)", baseDiff.Total()))
					}
					var fb strings.Builder
					fb.WriteString("### Workspace Changes Auto-Sync\n")
					if !baseDiff.Empty() {
						fb.WriteString("Changed files:\n```\n")
						fb.WriteString(baseDiff.FormatSummary(30))
						fb.WriteString("\n```\n")
					}
					if gitInfo != "" {
						fb.WriteString("Git summary:\n```\n")
						fb.WriteString(gitInfo)
						fb.WriteString("\n```\n")
					}
					promptParts = append(promptParts, fb.String())
				}
			} else {
				// Changes reverted back to baseline.
				s.pendingSnap = nil
				s.pendingSince = time.Time{}
				s.mu.Unlock()
			}
		}
	}

	// 3. Periodic behavior check for a supervised TargetActor (if configured).
	// If actor-attributed file edits cannot be detected, workspace file diff above still fires.
	if s.cfg.TargetActor != "" && s.cb.CollectActorBehavior != nil {
		s.mu.Lock()
		since := s.lastBehaviorCheck
		due := forceImmediate || s.cfg.BehaviorInterval <= 0 || now.Sub(since) >= s.cfg.BehaviorInterval
		if due {
			s.lastBehaviorCheck = now
		}
		s.mu.Unlock()
		if due {
			if behavior := strings.TrimSpace(s.cb.CollectActorBehavior(s.cfg.Room, s.cfg.TargetActor, since)); behavior != "" {
				reasons = append(reasons, "actor("+s.cfg.TargetActor+")")
				promptParts = append(promptParts, fmt.Sprintf("### Periodic Activity Summary (@%s)\n%s\n", s.cfg.TargetActor, behavior))
			}
		}
	}

	if len(reasons) == 0 {
		return false, nil
	}

	reasonStr := strings.Join(reasons, "+")
	s.log("stdout", "waking supervisor reason="+reasonStr)

	prompt := fmt.Sprintf(
		"You are the resident supervisor **%s** for room `%s`. The system captured the following updates automatically:\n\n%s\n"+
			"Use `@@SH ... @@END` as needed to inspect changed files and run checks, or `@@UPLOAD <path>` to upload files for inspection.\n"+
			"Note: posting to the room is explicit; plain replies are not posted automatically. "+
			"If everything looks good and no update is needed, finish this turn quietly. "+
			"If you need to report findings or notify another actor, invoke `wla` from `@@SH` (room `%s`, actor `%s`).",
		s.cfg.Actor, s.cfg.Room, strings.Join(promptParts, "\n"), s.cfg.Room, s.cfg.Actor,
	)

	s.mu.Lock()
	steer := s.hasSteered
	freshCache := currSnap
	if freshCache == nil {
		freshCache = s.baseSnap
	}
	s.mu.Unlock()

	var runRes RunResult
	var runErr error
	if s.cb.RunBridge != nil {
		runRes, runErr = s.cb.RunBridge(ctx, prompt, steer)
	}

	// Self-loop guard: fold workspace modifications made during WebLLM's turn
	// into the baseline so its own edits never re-trigger the supervisor.
	freshSnap, freshErr := SnapshotWorkspaceWithCache(s.cfg.Root, freshCache)
	var freshHead string
	if s.cb.GitSummary != nil {
		freshHead, _ = s.cb.GitSummary(s.cfg.Root)
	}

	s.mu.Lock()
	if freshErr == nil {
		if !hasPendingFiles || fileReady {
			s.baseSnap = freshSnap
			s.pendingSnap = nil
			s.pendingSince = time.Time{}
		} else if currSnap != nil {
			// Mention woke the supervisor while user file edits are still in debounce/cooldown:
			// preserve the unreported pending edits while folding WebLLM's own turn edits.
			turnDiff := DiffSnapshots(currSnap, freshSnap)
			if !turnDiff.Empty() {
				newBase := cloneSnapshot(s.baseSnap)
				newPend := cloneSnapshot(s.pendingSnap)
				for _, p := range turnDiff.Added {
					newBase[p] = freshSnap[p]
					if newPend != nil {
						newPend[p] = freshSnap[p]
					}
				}
				for _, p := range turnDiff.Modified {
					newBase[p] = freshSnap[p]
					if newPend != nil {
						newPend[p] = freshSnap[p]
					}
				}
				for _, p := range turnDiff.Deleted {
					delete(newBase, p)
					if newPend != nil {
						delete(newPend, p)
					}
				}
				s.baseSnap = newBase
				s.pendingSnap = newPend
			}
		}
	}
	if freshHead != "" {
		s.lastGitHead = freshHead
	}
	wakeNow := time.Now()
	s.lastWakeAt = wakeNow
	s.wakeTimes = append(s.wakeTimes, wakeNow)
	_ = s.recentWakes10mLocked(wakeNow)
	s.lastReason = reasonStr
	s.wakeCount++
	if runErr != nil {
		s.lastError = runErr.Error()
	} else {
		s.lastError = ""
		s.hasSteered = true
		s.lastSummary = runRes.Summary
	}
	// Advance mention seq past any room.post WebLLM itself just wrote.
	if s.cfg.WatchRoom && s.cb.PollMentions != nil {
		if _, latest, err := s.cb.PollMentions(s.cfg.Room, s.cfg.Actor, s.lastEventSeq); err == nil && latest > s.lastEventSeq {
			s.lastEventSeq = latest
		}
	}
	s.mu.Unlock()

	if runErr == nil && !runRes.PostedToRoom && s.cb.OnWakePost != nil && strings.TrimSpace(runRes.Summary) != "" {
		s.cb.OnWakePost(s.cfg.Room, s.cfg.Actor, runRes.Summary)
	}
	return true, runErr
}

// SupervisorManager owns all active room supervisors inside the Stage process.
type SupervisorManager struct {
	mu    sync.Mutex
	items map[string]*Supervisor
}

func NewSupervisorManager() *SupervisorManager {
	return &SupervisorManager{items: make(map[string]*Supervisor)}
}

func (m *SupervisorManager) Start(parent context.Context, cfg SupervisorConfig, cb SupervisorCallbacks) (SupervisorStatus, error) {
	sup, err := NewSupervisor(cfg, cb)
	if err != nil {
		return SupervisorStatus{}, err
	}
	m.mu.Lock()
	if old, exists := m.items[sup.key]; exists {
		delete(m.items, sup.key)
		m.mu.Unlock()
		old.Stop()
		m.mu.Lock()
	}
	m.items[sup.key] = sup
	m.mu.Unlock()

	sup.Start(parent)
	return sup.Status(), nil
}

func (m *SupervisorManager) Stop(room, actor string, all bool) []string {
	m.mu.Lock()
	var targets []*Supervisor
	var keys []string
	if all {
		for k, sup := range m.items {
			keys = append(keys, k)
			targets = append(targets, sup)
			delete(m.items, k)
		}
	} else {
		key := strings.TrimSpace(room) + ":" + strings.TrimSpace(actor)
		if sup, ok := m.items[key]; ok {
			keys = append(keys, key)
			targets = append(targets, sup)
			delete(m.items, key)
		}
	}
	m.mu.Unlock()
	for _, sup := range targets {
		sup.Stop()
	}
	sort.Strings(keys)
	return keys
}

func (m *SupervisorManager) StatusList() []SupervisorStatus {
	m.mu.Lock()
	list := make([]SupervisorStatus, 0, len(m.items))
	for _, sup := range m.items {
		list = append(list, sup.Status())
	}
	m.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	return list
}

func (m *SupervisorManager) StopRoom(room string) []string {
	room = strings.TrimSpace(room)
	if room == "" {
		return nil
	}
	m.mu.Lock()
	var targets []*Supervisor
	var keys []string
	for k, sup := range m.items {
		if sup.cfg.Room == room {
			keys = append(keys, k)
			targets = append(targets, sup)
			delete(m.items, k)
		}
	}
	m.mu.Unlock()
	for _, sup := range targets {
		sup.Stop()
	}
	sort.Strings(keys)
	return keys
}

func filterWorkspaceDiff(diff WorkspaceDiff, watchPaths []string) WorkspaceDiff {
	if len(watchPaths) == 0 {
		return diff
	}
	filterList := func(items []string) []string {
		var out []string
		for _, p := range items {
			if matchWatchPaths(p, watchPaths) {
				out = append(out, p)
			}
		}
		return out
	}
	return WorkspaceDiff{
		Added:    filterList(diff.Added),
		Modified: filterList(diff.Modified),
		Deleted:  filterList(diff.Deleted),
	}
}

func matchWatchPaths(relSlash string, patterns []string) bool {
	norm := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(relSlash), "./"), "/")
	lowNorm := strings.ToLower(norm)
	base := strings.ToLower(filepath.Base(norm))
	for _, raw := range patterns {
		pat := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./"), "/")
		if pat == "" {
			continue
		}
		lowPat := strings.ToLower(pat)
		if lowNorm == lowPat {
			return true
		}
		if strings.HasSuffix(lowPat, "/") && strings.HasPrefix(lowNorm, lowPat) {
			return true
		}
		if strings.HasPrefix(lowNorm, lowPat+"/") {
			return true
		}
		if ok, _ := filepath.Match(lowPat, lowNorm); ok {
			return true
		}
		if !strings.Contains(lowPat, "/") {
			if ok, _ := filepath.Match(lowPat, base); ok {
				return true
			}
		}
	}
	return false
}

func (m *SupervisorManager) StopAll() {
	_ = m.Stop("", "", true)
}
