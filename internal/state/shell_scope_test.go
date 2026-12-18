package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPersistentShellFollowsWorkspaceRoot(t *testing.T) {
	m := &DirectChatManager{threads: make(map[string]*directThread)}
	a, b := t.TempDir(), t.TempDir()
	sub := filepath.Join(a, "nested")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	x, err := m.EnsureShell("room", "actor", a)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.SetCWD(sub); err != nil {
		t.Fatal(err)
	}
	if y, err := m.EnsureShell("room", "actor", a); err != nil || y != x || y.CWD() != sub {
		t.Fatal("same workspace lost cwd", err)
	}
	if z, err := m.EnsureShell("room", "actor", b); err != nil || z == x || z.CWD() != b || x.CWD() != sub {
		t.Fatal("workspace change reused or mutated the old shell", err)
	}
}
