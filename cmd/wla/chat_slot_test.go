package main

import (
	"os"
	"strings"
	"testing"
)

func TestRunPresetRejectsExplicitSlotBeforeSubmission(t *testing.T) {
	dir := runTestState(t)
	for _, preset := range []string{"review", "edit", "ask", "shell"} {
		for _, dry := range []string{"--dry-run", "--dry-run=false"} {
			code, out := captureCLIStdout(t, []string{"--contract", "v1", "run", dry, "--preset", preset, "--slot=old", "inspect"})
			if code != 2 || !strings.Contains(out, "INVALID_PRESET") || !strings.Contains(out, "--slot") {
				t.Fatalf("%s %s: %d %s", preset, dry, code, out)
			}
		}
	}
	if code, out := captureCLIStdout(t, []string{"--contract", "v1", "run", "--dry-run", "--preset=ask", "--slot=", "inspect"}); code != 2 || !strings.Contains(out, "--slot") {
		t.Fatalf("explicit empty slot: %d %s", code, out)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("rejected preset wrote files: %v %v", entries, err)
	}
}
