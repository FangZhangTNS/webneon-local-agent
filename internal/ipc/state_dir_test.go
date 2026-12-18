package ipc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRelativeStateDirAcrossLaunchDirectories(t *testing.T) {
	for _, key := range []string{"WLA_DATA_DIR", "WLA_STATE_DIR"} {
		t.Run(key, func(t *testing.T) {
			caller, bin := t.TempDir(), t.TempDir()
			t.Chdir(caller)
			t.Setenv("WLA_DATA_DIR", "")
			t.Setenv("WLA_STATE_DIR", "ignored")
			t.Setenv(key, `.`+string(filepath.Separator)+`state dir`)
			dir, err := StateDir()
			if err != nil || dir != filepath.Join(caller, "state dir") {
				t.Fatalf("caller state: %q, %v", dir, err)
			}
			parent, err := RuntimeFilePath()
			if err != nil {
				t.Fatal(err)
			}
			// Desktop and serve apply the forwarded --state-dir after changing directories.
			t.Chdir(bin)
			t.Setenv("WLA_DATA_DIR", dir)
			t.Setenv("WLA_STATE_DIR", dir)
			child, err := RuntimeFilePath()
			if err != nil || child != parent || child != filepath.Join(dir, "runtime.json") {
				t.Fatalf("runtime mismatch: %q, %q, %v", parent, child, err)
			}
			if entries, err := os.ReadDir(bin); err != nil || len(entries) != 0 {
				t.Fatalf("unexpected state beside executable: %v, %v", entries, err)
			}
		})
	}
}
