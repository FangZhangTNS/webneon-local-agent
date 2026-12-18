package shellbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/llm"
)

const (
	MaxSubagentDepth       = 2
	DefaultSubagentMaxTurn = 10
	HardSubagentMaxTurn    = 20
	MaxConcurrentSubagents = 4
)

// AuthRequest is passed to RoomHooks.Authorize before running mutating or risky tools.
type AuthRequest struct {
	SessionKey    string
	Room          string
	Actor         string
	Op            string
	Summary       string
	Detail        string
	CWD           string
	ReadOnlyHint  bool
	ForceReadOnly bool
}

// SubagentRequest defines one delegated sub-task spawned by a parent agent or API caller.
type SubagentRequest struct {
	WithAgents  *bool  `json:"withAgents,omitempty"`
	ParentRoom  string `json:"parentRoom,omitempty"`
	ParentActor string `json:"parentActor,omitempty"`
	Role        string `json:"role,omitempty"`
	Prompt      string `json:"prompt"`
	CWD         string `json:"cwd,omitempty"`
	ReadOnly    bool   `json:"readOnly,omitempty"`
	Isolate     string `json:"isolate,omitempty"` // "none" (default) | "worktree"
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	MaxTurns    int    `json:"maxTurns,omitempty"`
	Depth       int    `json:"depth,omitempty"`
}

// SubagentResult summarizes the completed output of one delegated subagent.
type SubagentResult struct {
	ID           string     `json:"id"`
	Role         string     `json:"role"`
	Status       string     `json:"status"` // "completed" | "failed" | "canceled"
	Backend      string     `json:"backend,omitempty"`
	Model        string     `json:"model,omitempty"`
	CWD          string     `json:"cwd,omitempty"`
	WorktreePath string     `json:"worktreePath,omitempty"`
	ReadOnly     bool       `json:"readOnly,omitempty"`
	Turns        int        `json:"turns"`
	OpsExecuted  int        `json:"opsExecuted"`
	DiffStat     string     `json:"diffStat,omitempty"`
	Summary      string     `json:"summary"`
	Usage        *llm.Usage `json:"usage,omitempty"`
	ElapsedMs    int64      `json:"elapsedMs"`
	Error        string     `json:"error,omitempty"`
}

// SubagentRecord tracks live and recent subagents for observability and cancellation.
type SubagentRecord struct {
	ID           string     `json:"id"`
	ParentRoom   string     `json:"parentRoom,omitempty"`
	ParentActor  string     `json:"parentActor,omitempty"`
	Role         string     `json:"role"`
	Prompt       string     `json:"prompt"`
	Status       string     `json:"status"` // "queued" | "running" | "completed" | "failed" | "canceled"
	Backend      string     `json:"backend,omitempty"`
	Model        string     `json:"model,omitempty"`
	CWD          string     `json:"cwd,omitempty"`
	WorktreePath string     `json:"worktreePath,omitempty"`
	ReadOnly     bool       `json:"readOnly,omitempty"`
	Depth        int        `json:"depth,omitempty"`
	Turns        int        `json:"turns"`
	OpsExecuted  int        `json:"opsExecuted"`
	DiffStat     string     `json:"diffStat,omitempty"`
	Summary      string     `json:"summary,omitempty"`
	Usage        *llm.Usage `json:"usage,omitempty"`
	Error        string     `json:"error,omitempty"`
	StartedAt    string     `json:"startedAt"`
	FinishedAt   string     `json:"finishedAt,omitempty"`
	ElapsedMs    int64      `json:"elapsedMs,omitempty"`
}

// NewSubagentID generates a short unique subagent run identifier.
func NewSubagentID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return "sub-" + hex.EncodeToString(buf[:])
}

// CreateGitWorktree creates a detached temporary git worktree under os.TempDir()
// so a write-enabled subagent can work in isolation without touching the parent working tree.
func CreateGitWorktree(ctx context.Context, repoDir, subID string) (repoRoot string, worktreePath string, err error) {
	if strings.TrimSpace(repoDir) == "" {
		return "", "", fmt.Errorf("WORKTREE_UNAVAILABLE: workspace directory is empty")
	}
	rootCmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	rootCmd.Dir = repoDir
	out, err := rootCmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("WORKTREE_NOT_GIT: %s is not a git repository", repoDir)
	}
	repoRoot = strings.TrimSpace(string(out))
	if repoRoot == "" {
		return "", "", fmt.Errorf("WORKTREE_NOT_GIT: failed to resolve git root")
	}
	baseDir := filepath.Join(os.TempDir(), "wla-worktrees")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "", "", err
	}
	wtPath := filepath.Join(baseDir, subID)
	addCmd := exec.CommandContext(ctx, "git", "worktree", "add", "--detach", wtPath, "HEAD")
	addCmd.Dir = repoRoot
	if addOut, addErr := addCmd.CombinedOutput(); addErr != nil {
		return "", "", fmt.Errorf("WORKTREE_CREATE_FAILED: %v (%s)", addErr, strings.TrimSpace(string(addOut)))
	}
	return repoRoot, wtPath, nil
}

// CollectGitDiffStat returns a compact status + diff stat summary for a git directory.
func CollectGitDiffStat(ctx context.Context, dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	c1, cancel1 := context.WithTimeout(ctx, 8*time.Second)
	defer cancel1()
	statusCmd := exec.CommandContext(c1, "git", "status", "--short")
	statusCmd.Dir = dir
	statusOut, err := statusCmd.Output()
	if err != nil {
		return ""
	}
	diffCmd := exec.CommandContext(c1, "git", "diff", "--stat")
	diffCmd.Dir = dir
	diffOut, _ := diffCmd.Output()
	st := strings.TrimSpace(string(statusOut))
	df := strings.TrimSpace(string(diffOut))
	if st == "" && df == "" {
		return ""
	}
	if st != "" && df != "" {
		return st + "\n" + df
	}
	if st != "" {
		return st
	}
	return df
}

// RemoveGitWorktree detaches and removes an empty/temporary worktree created by CreateGitWorktree.
func RemoveGitWorktree(repoRoot, wtPath string) {
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(wtPath) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "worktree", "remove", "--force", wtPath)
	cmd.Dir = repoRoot
	_ = cmd.Run()
}
