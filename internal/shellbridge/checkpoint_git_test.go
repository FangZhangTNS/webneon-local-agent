package shellbridge

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellCheckpointGitBaseline(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("requires git")
	}
	for _, mode := range []string{"foreign-worktree", "head-moved", "dirty-index", "unreadable-index", "non-git", "deleted-and-committed"} {
		t.Run(mode, func(t *testing.T) {
			root, other := t.TempDir(), t.TempDir()
			git := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "core.autocrlf=false", "-c", "commit.gpgSign=false"}, args...)...)
				for _, kv := range os.Environ() {
					if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
						cmd.Env = append(cmd.Env, kv)
					}
				}
				cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %s: %v", args, out, err)
				}
			}
			write := func(dir, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			seed := func(dir string) {
				git(dir, "init", "-q")
				git(dir, "add", "app.txt")
				git(dir, "commit", "-qm", "baseline")
			}
			write(root, "original")
			if mode != "non-git" {
				seed(root)
			}
			if mode == "foreign-worktree" || mode == "non-git" {
				write(other, "unrelated")
				seed(other)
				t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
				t.Setenv("GIT_WORK_TREE", other)
			}
			want := "original"
			if mode == "dirty-index" || mode == "unreadable-index" {
				want = "uncommitted work"
				write(root, want)
				index := filepath.Join(other, "index")
				if mode == "dirty-index" {
					t.Setenv("GIT_INDEX_FILE", index)
				} else {
					index = filepath.Join(root, ".git", "index")
				}
				if err := os.WriteFile(index, []byte("invalid index"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cp := NewTurnCheckpoint("session", "", "", root, "edit")
			cp.BeginShellCapture(t.Context(), root)
			if mode == "deleted-and-committed" {
				if err := os.Rename(filepath.Join(root, "app.txt"), filepath.Join(other, "moved.txt")); err != nil {
					t.Fatal(err)
				}
			} else {
				write(root, "modified in turn")
			}
			if mode == "head-moved" || mode == "deleted-and-committed" {
				git(root, "commit", "-qam", "advance HEAD")
			}
			cp.FinalizeShellCapture(t.Context())
			if len(cp.Files) != 1 || cp.Files[0].RelPath != "app.txt" {
				t.Fatalf("missing original: %+v", cp.Summarize())
			}
			store := NewCheckpointStore(t.TempDir())
			if err := store.Save(cp); err != nil {
				t.Fatal(err)
			}
			if res, err := store.Rollback(cp.SessionKey, cp.ID); err != nil || len(res.Restored) != 1 {
				t.Fatal(res, err)
			}
			if got, err := os.ReadFile(filepath.Join(root, "app.txt")); err != nil || string(got) != want {
				t.Fatalf("restored %q, want %q: %v", got, want, err)
			}
		})
	}
}
