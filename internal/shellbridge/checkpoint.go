package shellbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	MaxCheckpointFileBytes     = 4 << 20 // 4 MiB per snapshotted file
	MaxCheckpointsPerSess      = 30
	MaxNonGitBaselineFiles     = 600      // Full in-memory baseline cap for non-git workspaces
	MaxNonGitBaselineTotalSize = 32 << 20 // 32 MiB total in-memory baseline cap for non-git workspaces
	MaxShellScanFiles          = 12000    // Safety bound for directory walk in huge repos
)

var checkpointSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".next":        true,
	".nuxt":        true,
	".cache":       true,
	"vendor":       true,
	".idea":        true,
	".vscode":      true,
}

type shellBaselineEntry struct {
	AbsPath     string
	RelPath     string
	Size        int64
	ModTimeNano int64
	Content     []byte // Populated upfront for dirty/untracked files (git) or small non-git workspaces
	HasContent  bool
	TooLarge    bool
}

type shellWorkspaceCapture struct {
	root        string
	gitRepoRoot string
	gitCommit   string
	truncated   bool
	entries     map[string]shellBaselineEntry // key: filepath.ToSlash(relPath) (lowercased on Windows lookup via lowerKey)
	lowerToKey  map[string]string
}

// FileSnapshot captures the pre-mutation state of one file during an agent turn.
type FileSnapshot struct {
	AbsPath    string `json:"absPath"`
	RelPath    string `json:"relPath"`
	Existed    bool   `json:"existed"`
	ContentB64 string `json:"contentB64,omitempty"`
	TooLarge   bool   `json:"tooLarge,omitempty"`
	Unreadable bool   `json:"unreadable,omitempty"`
	Size       int64  `json:"size,omitempty"`
}

// TurnCheckpoint persists all pre-mutation snapshots captured during one agent turn
// so multi-file edits can be cleanly rolled back in one action (using Recycle Bin for newly created files).
type TurnCheckpoint struct {
	ID         string         `json:"id"`
	SessionKey string         `json:"sessionKey"`
	Room       string         `json:"room,omitempty"`
	Actor      string         `json:"actor,omitempty"`
	Root       string         `json:"root"`
	Prompt     string         `json:"prompt,omitempty"`
	CreatedAt  string         `json:"createdAt"`
	RolledBack bool           `json:"rolledBack,omitempty"`
	Files      []FileSnapshot `json:"files"`

	mu           sync.Mutex
	seen         map[string]bool
	shellCapture *shellWorkspaceCapture
}

// CheckpointSummary is a lightweight listing view without raw file contents.
type CheckpointSummary struct {
	ID         string   `json:"id"`
	SessionKey string   `json:"sessionKey"`
	Room       string   `json:"room,omitempty"`
	Actor      string   `json:"actor,omitempty"`
	Root       string   `json:"root"`
	Prompt     string   `json:"prompt,omitempty"`
	CreatedAt  string   `json:"createdAt"`
	RolledBack bool     `json:"rolledBack,omitempty"`
	FileCount  int      `json:"fileCount"`
	Files      []string `json:"files"`
}

// RollbackResult summarizes what Rollback restored or recycled.
type RollbackResult struct {
	CheckpointID string   `json:"checkpointId"`
	Restored     []string `json:"restored,omitempty"`
	Recycled     []string `json:"recycled,omitempty"`
	Skipped      []string `json:"skipped,omitempty"`
}

// NewTurnCheckpoint initializes an empty in-memory checkpoint recorder for one turn.
func NewTurnCheckpoint(sessionKey, room, actor, root, prompt string) *TurnCheckpoint {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	p := strings.TrimSpace(prompt)
	if len(p) > 160 {
		p = truncateUTF8Bytes(p, 160) + "..."
	}
	return &TurnCheckpoint{
		ID:         "cp-" + hex.EncodeToString(buf[:]),
		SessionKey: sessionKey,
		Room:       room,
		Actor:      actor,
		Root:       root,
		Prompt:     p,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		seen:       make(map[string]bool),
	}
}

// RecordBeforeWrite snapshots absPath ONCE per turn before the first mutation touches it.
func (c *TurnCheckpoint) RecordBeforeWrite(absPath, relPath string) {
	if c == nil || strings.TrimSpace(absPath) == "" {
		return
	}
	cleanAbs := filepath.Clean(absPath)
	key := strings.ToLower(cleanAbs)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]bool)
	}
	if c.seen[key] {
		return
	}
	c.seen[key] = true

	snap := FileSnapshot{
		AbsPath: cleanAbs,
		RelPath: relPath,
	}
	info, err := os.Stat(cleanAbs)
	if err == nil && !info.IsDir() {
		snap.Existed = true
		snap.Size = info.Size()
		if info.Size() <= MaxCheckpointFileBytes {
			if raw, rErr := os.ReadFile(cleanAbs); rErr == nil {
				snap.ContentB64 = base64.StdEncoding.EncodeToString(raw)
			} else {
				snap.Unreadable = true
			}
		} else {
			snap.TooLarge = true
		}
	}
	c.Files = append(c.Files, snap)
}

// HasChanges reports whether any file mutation was captured in this turn.
func (c *TurnCheckpoint) HasChanges() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.Files) > 0
}

// BeginShellCapture snapshots the workspace baseline before the first @@SH command in a turn
// so mutations performed by WebGemini shell scripts (edits, creates, deletes) are captured for /rollback.
// Safe to call multiple times in the same turn; only the first call captures the baseline.
func (c *TurnCheckpoint) BeginShellCapture(ctx context.Context, root string) {
	if c == nil {
		return
	}
	root = strings.TrimSpace(root)
	if root == "" {
		root = c.Root
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	if info, statErr := os.Stat(absRoot); statErr != nil || !info.IsDir() {
		return
	}

	c.mu.Lock()
	if c.shellCapture != nil {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	capCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	sc := &shellWorkspaceCapture{
		root:       absRoot,
		entries:    make(map[string]shellBaselineEntry),
		lowerToKey: make(map[string]string),
	}

	// Only a successful status can identify files recoverable from the original commit.
	dirtyAbs := map[string]bool{}
	if top := detectGitTopLevel(capCtx, absRoot); top != "" {
		if head, err := checkpointGit(capCtx, top, "rev-parse", "--verify", "HEAD^{commit}").Output(); err == nil {
			if dirty, ok := listGitDirtyOrUntrackedAbs(capCtx, top); ok {
				sc.gitRepoRoot, sc.gitCommit = top, strings.TrimSpace(string(head))
				for _, p := range dirty {
					dirtyAbs[strings.ToLower(filepath.Clean(p))] = true
				}
			}
		}
	}

	fileCount := 0
	var preloadedBytes int64
	_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != absRoot && (checkpointSkipDirs[d.Name()] || isProtectedSegment(d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || isProtectedSegment(d.Name()) {
			return nil
		}
		fileCount++
		if fileCount > MaxShellScanFiles {
			sc.truncated = true
			return fs.SkipAll
		}
		info, iErr := d.Info()
		if iErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(absRoot, p)
		if rErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		cleanAbs := filepath.Clean(p)
		entry := shellBaselineEntry{
			AbsPath:     cleanAbs,
			RelPath:     relSlash,
			Size:        info.Size(),
			ModTimeNano: info.ModTime().UnixNano(),
		}

		needPreload := false
		if sc.gitCommit != "" {
			needPreload = dirtyAbs[strings.ToLower(cleanAbs)]
		} else if fileCount <= MaxNonGitBaselineFiles && preloadedBytes+info.Size() <= MaxNonGitBaselineTotalSize {
			needPreload = true
		}

		if needPreload {
			if info.Size() <= MaxCheckpointFileBytes {
				if raw, readErr := os.ReadFile(cleanAbs); readErr == nil {
					entry.Content = raw
					entry.HasContent = true
					preloadedBytes += int64(len(raw))
				}
			} else {
				entry.TooLarge = true
			}
		}

		sc.entries[relSlash] = entry
		sc.lowerToKey[strings.ToLower(relSlash)] = relSlash
		return nil
	})

	c.mu.Lock()
	if c.shellCapture == nil {
		c.shellCapture = sc
	}
	c.mu.Unlock()
}

// FinalizeShellCapture diffs the current workspace against the pre-shell baseline and records
// any files created, modified, or deleted by @@SH into the TurnCheckpoint, then releases the baseline.
func (c *TurnCheckpoint) FinalizeShellCapture(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	sc := c.shellCapture
	c.shellCapture = nil
	c.mu.Unlock()
	if sc == nil {
		return
	}

	diffCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	visited := make(map[string]bool, len(sc.entries))
	scanned := 0

	_ = filepath.WalkDir(sc.root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != sc.root && (checkpointSkipDirs[d.Name()] || isProtectedSegment(d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || isProtectedSegment(d.Name()) {
			return nil
		}
		scanned++
		if scanned > MaxShellScanFiles {
			return fs.SkipAll
		}
		info, iErr := d.Info()
		if iErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(sc.root, p)
		if rErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		cleanAbs := filepath.Clean(p)

		baseKey, exists := sc.lowerToKey[strings.ToLower(relSlash)]
		if !exists {
			// If baseline scan hit MaxShellScanFiles, unseen files may have pre-existed — never mark for recycle.
			if sc.truncated {
				return nil
			}
			// Newly created file during @@SH -> rollback will safely move it to Recycle Bin.
			c.recordSnapshot(FileSnapshot{
				AbsPath: cleanAbs,
				RelPath: relSlash,
				Existed: false,
			})
			return nil
		}
		visited[baseKey] = true
		base := sc.entries[baseKey]

		if !base.HasContent && info.Size() == base.Size && info.ModTime().UnixNano() == base.ModTimeNano {
			return nil
		}

		// Verify actual content changed so touch-only operations don't pollute checkpoints.
		curBytes, curErr := readSmallFile(cleanAbs, MaxCheckpointFileBytes)
		if base.HasContent {
			if curErr == nil && bytes.Equal(base.Content, curBytes) {
				return nil
			}
			c.recordSnapshot(FileSnapshot{
				AbsPath:    base.AbsPath,
				RelPath:    base.RelPath,
				Existed:    true,
				ContentB64: base64.StdEncoding.EncodeToString(base.Content),
				Size:       base.Size,
			})
			return nil
		}
		if base.TooLarge {
			c.recordSnapshot(FileSnapshot{
				AbsPath:  base.AbsPath,
				RelPath:  base.RelPath,
				Existed:  true,
				TooLarge: true,
				Size:     base.Size,
			})
			return nil
		}
		if sc.gitCommit != "" {
			if base.Size > MaxCheckpointFileBytes {
				c.recordSnapshot(FileSnapshot{
					AbsPath:  base.AbsPath,
					RelPath:  base.RelPath,
					Existed:  true,
					TooLarge: true,
					Size:     base.Size,
				})
				return nil
			}
			if headRaw, tooLarge, ok := sc.gitBaselineFile(diffCtx, base.AbsPath, MaxCheckpointFileBytes); ok {
				if tooLarge {
					c.recordSnapshot(FileSnapshot{
						AbsPath:  base.AbsPath,
						RelPath:  base.RelPath,
						Existed:  true,
						TooLarge: true,
						Size:     base.Size,
					})
					return nil
				}
				if curErr == nil && bytes.Equal(headRaw, curBytes) {
					return nil
				}
				c.recordSnapshot(FileSnapshot{
					AbsPath:    base.AbsPath,
					RelPath:    base.RelPath,
					Existed:    true,
					ContentB64: base64.StdEncoding.EncodeToString(headRaw),
					Size:       int64(len(headRaw)),
				})
				return nil
			}
		}
		return nil
	})

	// Detect files that existed before @@SH and were removed or moved away.
	for key, base := range sc.entries {
		if visited[key] {
			continue
		}
		if _, statErr := os.Stat(base.AbsPath); statErr == nil {
			continue
		}
		if base.HasContent {
			c.recordSnapshot(FileSnapshot{
				AbsPath:    base.AbsPath,
				RelPath:    base.RelPath,
				Existed:    true,
				ContentB64: base64.StdEncoding.EncodeToString(base.Content),
				Size:       base.Size,
			})
		} else if base.TooLarge {
			c.recordSnapshot(FileSnapshot{
				AbsPath:  base.AbsPath,
				RelPath:  base.RelPath,
				Existed:  true,
				TooLarge: true,
				Size:     base.Size,
			})
		} else if sc.gitCommit != "" {
			if base.Size > MaxCheckpointFileBytes {
				c.recordSnapshot(FileSnapshot{
					AbsPath:  base.AbsPath,
					RelPath:  base.RelPath,
					Existed:  true,
					TooLarge: true,
					Size:     base.Size,
				})
			} else if headRaw, tooLarge, ok := sc.gitBaselineFile(diffCtx, base.AbsPath, MaxCheckpointFileBytes); ok {
				if tooLarge {
					c.recordSnapshot(FileSnapshot{
						AbsPath:  base.AbsPath,
						RelPath:  base.RelPath,
						Existed:  true,
						TooLarge: true,
						Size:     base.Size,
					})
				} else {
					c.recordSnapshot(FileSnapshot{
						AbsPath:    base.AbsPath,
						RelPath:    base.RelPath,
						Existed:    true,
						ContentB64: base64.StdEncoding.EncodeToString(headRaw),
						Size:       int64(len(headRaw)),
					})
				}
			}
		}
	}
}

func (c *TurnCheckpoint) recordSnapshot(snap FileSnapshot) {
	if c == nil || strings.TrimSpace(snap.AbsPath) == "" {
		return
	}
	cleanAbs := filepath.Clean(snap.AbsPath)
	key := strings.ToLower(cleanAbs)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]bool)
	}
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	snap.AbsPath = cleanAbs
	c.Files = append(c.Files, snap)
}

func readSmallFile(absPath string, limit int64) ([]byte, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("too large")
	}
	return os.ReadFile(absPath)
}

func checkpointGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	return cmd
}

func detectGitTopLevel(ctx context.Context, dir string) string {
	cmd := checkpointGit(ctx, dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return ""
	}
	rel, err := filepath.Rel(top, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return top
}

func listGitDirtyOrUntrackedAbs(ctx context.Context, repoRoot string) ([]string, bool) {
	cmd := checkpointGit(ctx, repoRoot, "status", "--porcelain=v1", "-uall", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	var res []string
	parts := bytes.Split(out, []byte{0})
	for i := 0; i < len(parts); i++ {
		rec := parts[i]
		if len(rec) < 4 {
			continue
		}
		status := string(rec[:2])
		rel := string(rec[3:])
		if rel != "" {
			res = append(res, filepath.Join(repoRoot, filepath.FromSlash(rel)))
		}
		// Rename/copy entries carry an extra NUL-terminated source path.
		if strings.ContainsAny(status, "RC") && i+1 < len(parts) {
			i++
			srcRel := string(parts[i])
			if srcRel != "" {
				res = append(res, filepath.Join(repoRoot, filepath.FromSlash(srcRel)))
			}
		}
	}
	return res, true
}

func (sc *shellWorkspaceCapture) gitBaselineFile(ctx context.Context, absPath string, limit int64) (data []byte, tooLarge bool, ok bool) {
	rel, err := filepath.Rel(sc.gitRepoRoot, absPath)
	if err != nil || !filepath.IsLocal(rel) || sc.gitCommit == "" {
		return nil, false, false
	}
	spec := sc.gitCommit + ":" + filepath.ToSlash(rel)
	cmd := checkpointGit(ctx, sc.gitRepoRoot, "cat-file", "blob", spec)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, false
	}
	if err := cmd.Start(); err != nil {
		return nil, false, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(raw)) > limit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, true, true
	}
	waitErr := cmd.Wait()
	if readErr != nil || waitErr != nil {
		return nil, false, false
	}
	return raw, false, true
}

// Summarize returns a lightweight summary of c.
func (c *TurnCheckpoint) Summarize() CheckpointSummary {
	paths := make([]string, 0, len(c.Files))
	for _, f := range c.Files {
		label := f.RelPath
		if label == "" {
			label = filepath.Base(f.AbsPath)
		}
		if !f.Existed {
			label += " (new)"
		}
		paths = append(paths, label)
	}
	return CheckpointSummary{
		ID:         c.ID,
		SessionKey: c.SessionKey,
		Room:       c.Room,
		Actor:      c.Actor,
		Root:       c.Root,
		Prompt:     c.Prompt,
		CreatedAt:  c.CreatedAt,
		RolledBack: c.RolledBack,
		FileCount:  len(c.Files),
		Files:      paths,
	}
}

// CheckpointStore persists TurnCheckpoints under <dataDir>/checkpoints/.
type CheckpointStore struct {
	mu  sync.Mutex
	dir string
}

func NewCheckpointStore(dataDir string) *CheckpointStore {
	return &CheckpointStore{
		dir: filepath.Join(dataDir, "checkpoints"),
	}
}

func (s *CheckpointStore) filePath(id string) string {
	clean := strings.TrimSpace(id)
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.ReplaceAll(clean, "\\", "_")
	return filepath.Join(s.dir, clean+".json")
}

// Save writes cp to disk when it contains at least one captured file mutation.
func (s *CheckpointStore) Save(cp *TurnCheckpoint) error {
	if s == nil || cp == nil || !cp.HasChanges() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(s.filePath(cp.ID), append(raw, '\n')); err != nil {
		return err
	}
	return nil
}

// List returns checkpoint summaries (optionally filtered by sessionKey), newest first.
func (s *CheckpointStore) List(sessionKey string) []CheckpointSummary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	filter := strings.TrimSpace(sessionKey)
	var out []CheckpointSummary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if rErr != nil {
			continue
		}
		var cp TurnCheckpoint
		if json.Unmarshal(raw, &cp) != nil {
			continue
		}
		if filter != "" && !strings.EqualFold(cp.SessionKey, filter) {
			continue
		}
		out = append(out, cp.Summarize())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if len(out) > MaxCheckpointsPerSess {
		out = out[:MaxCheckpointsPerSess]
	}
	return out
}

// Rollback restores all files in checkpoint id (or the latest un-rolled-back checkpoint for sessionKey when id is empty).
// Newly created files are moved to the OS Recycle Bin via sendToRecycleBin (never hard-deleted).
func (s *CheckpointStore) Rollback(sessionKey, id string) (RollbackResult, error) {
	if s == nil {
		return RollbackResult{}, fmt.Errorf("CHECKPOINT_UNAVAILABLE")
	}
	targetID := strings.TrimSpace(id)
	if targetID == "" {
		list := s.List(sessionKey)
		for _, item := range list {
			if !item.RolledBack {
				targetID = item.ID
				break
			}
		}
	}
	if targetID == "" {
		return RollbackResult{}, fmt.Errorf("CHECKPOINT_NOT_FOUND: no rollback checkpoint available")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.filePath(targetID))
	if err != nil {
		return RollbackResult{}, fmt.Errorf("CHECKPOINT_NOT_FOUND: %q", targetID)
	}
	var cp TurnCheckpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return RollbackResult{}, fmt.Errorf("CHECKPOINT_CORRUPT: %w", err)
	}
	if strings.TrimSpace(id) == "" && cp.RolledBack {
		return RollbackResult{}, fmt.Errorf("CHECKPOINT_ALREADY_ROLLED_BACK: %q", cp.ID)
	}

	res := RollbackResult{CheckpointID: cp.ID}
	// Restore in reverse capture order.
	for i := len(cp.Files) - 1; i >= 0; i-- {
		f := cp.Files[i]
		label := f.RelPath
		if label == "" {
			label = f.AbsPath
		}
		if f.TooLarge {
			res.Skipped = append(res.Skipped, label+" (exceeded snapshot size cap)")
			continue
		}
		if f.Unreadable || (f.Existed && f.Size > 0 && strings.TrimSpace(f.ContentB64) == "") {
			res.Skipped = append(res.Skipped, label+" (original content unavailable; skipped to prevent truncation)")
			continue
		}
		if f.Existed {
			data, dErr := base64.StdEncoding.DecodeString(f.ContentB64)
			if dErr != nil {
				res.Skipped = append(res.Skipped, label+" (decode error)")
				continue
			}
			if err := os.MkdirAll(filepath.Dir(f.AbsPath), 0o755); err != nil {
				res.Skipped = append(res.Skipped, label+" ("+err.Error()+")")
				continue
			}
			if err := writeAtomic(f.AbsPath, data); err != nil {
				res.Skipped = append(res.Skipped, label+" ("+err.Error()+")")
				continue
			}
			res.Restored = append(res.Restored, label)
		} else {
			// File was newly created during this turn -> Recycle Bin only!
			if _, statErr := os.Stat(f.AbsPath); statErr == nil {
				if err := moveToRecycleBin(f.AbsPath); err != nil {
					res.Skipped = append(res.Skipped, label+" (recycle failed: "+err.Error()+")")
					continue
				}
				res.Recycled = append(res.Recycled, label)
			}
		}
	}

	cp.RolledBack = true
	if updated, err := json.MarshalIndent(&cp, "", "  "); err == nil {
		_ = writeAtomic(s.filePath(cp.ID), append(updated, '\n'))
	}
	return res, nil
}
