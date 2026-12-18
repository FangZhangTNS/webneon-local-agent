package shellbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webllm-local-agent/internal/llm"
)

func TestCheckpointNeverTruncatesUnreadableFile(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	target := filepath.Join(wsDir, "important.txt")
	if err := os.WriteFile(target, []byte("precious data that must survive"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}

	store := NewCheckpointStore(dataDir)
	cp := NewTurnCheckpoint("default:a", "default", "a", wsDir, "edit")
	cp.Files = []FileSnapshot{
		{
			AbsPath:    target,
			RelPath:    "important.txt",
			Existed:    true,
			Size:       31,
			ContentB64: "", // Simulates unreadable capture or legacy empty payload
			Unreadable: true,
		},
	}
	if err := store.Save(cp); err != nil {
		t.Fatalf("Save: %v", err)
	}

	res, err := store.Rollback("default:a", cp.ID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(res.Restored) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("expected unreadable snapshot to be skipped, got restored=%v skipped=%v", res.Restored, res.Skipped)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile after rollback: %v", err)
	}
	if string(after) != "precious data that must survive" {
		t.Fatalf("file was truncated/corrupted on rollback: %q", string(after))
	}
}

func TestSplitMessagesForCompactionBreaksSingleUserToolLoop(t *testing.T) {
	// Single user message followed by 6 large assistant+tool atomic groups.
	msgs := []llm.Message{
		{Role: "user", Content: "Inspect the entire repository and fix everything."},
	}
	largeOut := strings.Repeat("line of diagnostic log output\n", 150) // ~1200+ tokens each
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					{ID: "tc-" + string(rune('a'+i)), Name: "shell", Arguments: `{"command":"go test ./..."}`},
				},
			},
			llm.Message{
				Role:       "tool",
				ToolCallID: "tc-" + string(rune('a'+i)),
				Name:       "shell",
				Content:    largeOut,
			},
		)
	}

	older, recent := SplitMessagesForCompaction(msgs, 2500)
	if len(older) < 5 {
		t.Fatalf("expected single-user long tool loop to split into older (>=5 msgs), got older=%d recent=%d", len(older), len(recent))
	}
	if len(recent) == 0 || recent[0].Role != "assistant" {
		t.Fatalf("expected recent tail to preserve atomic assistant+tool group, got len=%d firstRole=%v", len(recent), recent[0].Role)
	}
}

func TestShellSessionHealsDeletedCWD(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "ephemeral-subdir")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sh, err := NewShellSession(child)
	if err != nil {
		t.Skipf("no host shell available: %v", err)
	}
	if err := os.Remove(child); err != nil {
		t.Fatalf("remove temp subdir: %v", err)
	}

	res := sh.Run(context.Background(), "echo healed-ok")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "healed-ok") {
		t.Fatalf("expected shell session to heal deleted CWD and succeed, got %+v", res)
	}
	if filepath.Clean(sh.CWD()) != filepath.Clean(parent) {
		t.Fatalf("expected healed CWD=%q, got %q", parent, sh.CWD())
	}
}

type emptyReplyExtStub struct {
	sent bool
}

func (s *emptyReplyExtStub) Call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	switch method {
	case "worker.open":
		return json.RawMessage(`{"ok":true,"tabId":1}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"isNeon":true,"isTaskMode":true,"mode":"GeminiNeon"}`), nil
	case "worker.send":
		s.sent = true
		return json.RawMessage(`{"ok":true,"uqCount":1}`), nil
	case "worker.poll":
		if !s.sent {
			return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"msgText":"","allText":""}`), nil
		}
		return json.RawMessage(`{"state":"done","respCount":1,"uqCount":1,"respReady":true,"hasStop":false,"activeFetches":0,"msgText":"","allText":"","convId":"c-empty"}`), nil
	default:
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func TestRunnerRejectsEmptyReplyAndReportsPhases(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	var phases []string
	r := NewRunner(&emptyReplyExtStub{}, ws, RoomHooks{})
	_, runErr := r.Run(context.Background(), RunConfig{
		Slot:               "test:empty",
		Room:               "test",
		Actor:              "empty",
		Root:               ws.Root,
		Prompt:             "say hello",
		AllowNaturalFinish: true,
		DisablePacing:      true,
		PollInterval:       5 * time.Millisecond,
		OnPhase: func(_ int, phase, _ string) {
			phases = append(phases, phase)
		},
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "EMPTY_REPLY") {
		t.Fatalf("expected EMPTY_REPLY error for 0-byte response, got %v", runErr)
	}
	joined := strings.Join(phases, ",")
	if !strings.Contains(joined, "opening") || !strings.Contains(joined, "waiting_webllm") {
		t.Fatalf("expected opening & waiting_webllm phase callbacks, got %v", phases)
	}
}

func TestShellSessionExecutesLargeHeredocViaTempScript(t *testing.T) {
	wsDir := t.TempDir()
	sh, err := NewShellSession(wsDir)
	if err != nil {
		t.Skipf("no host shell available: %v", err)
	}
	if sh.Kind() != "git-bash" && sh.Kind() != "bash" && sh.Kind() != "sh" {
		t.Skipf("POSIX heredoc test requires bash/sh, got %s", sh.Kind())
	}
	// Construct an ~18KB heredoc (3x larger than the old ~6KB command-line failure threshold).
	var body strings.Builder
	for i := 0; i < 450; i++ {
		body.WriteString("x = '0123456789abcdef0123456789abcdef'\n")
	}
	script := "cat << 'EOF' > large_script.py\n" + body.String() + "EOF\nwc -l large_script.py"
	res := sh.Run(context.Background(), script)
	if res.ExitCode != 0 || res.Error != "" {
		t.Fatalf("large heredoc failed: exit=%d err=%q stderr=%q", res.ExitCode, res.Error, res.Stderr)
	}
	raw, rErr := os.ReadFile(filepath.Join(wsDir, "large_script.py"))
	if rErr != nil {
		t.Fatalf("ReadFile large_script.py: %v", rErr)
	}
	if len(raw) != body.Len() {
		t.Fatalf("expected %d bytes written, got %d", body.Len(), len(raw))
	}

	// Oversized script > MaxShellScriptBytes must return explicit PAYLOAD_TOO_LARGE.
	huge := strings.Repeat("a", MaxShellScriptBytes+10)
	overRes := sh.Run(context.Background(), huge)
	if overRes.ExitCode == 0 || !strings.Contains(overRes.Error, "PAYLOAD_TOO_LARGE") {
		t.Fatalf("expected PAYLOAD_TOO_LARGE, got exit=%d err=%q", overRes.ExitCode, overRes.Error)
	}
}

func TestDetectUploadMimeTypeAndOpLogLine(t *testing.T) {
	if got := DetectUploadMimeType("piano.flac", []byte("fLaC\x00\x00\x00")); got != "audio/flac" {
		t.Fatalf("expected audio/flac for .flac, got %q", got)
	}
	if got := DetectUploadMimeType("mix.mp3", []byte{0xff, 0xfb}); got != "audio/mpeg" {
		t.Fatalf("expected audio/mpeg for .mp3, got %q", got)
	}
	if got := DetectUploadMimeType("clip.wav", []byte("RIFF")); got != "audio/wav" {
		t.Fatalf("expected audio/wav for .wav, got %q", got)
	}

	failLine := formatOpLogLine("sh", OpResult{OK: true, Op: "sh", Data: map[string]any{"exitCode": 1}})
	if !strings.Contains(failLine, "ok=false") || !strings.Contains(failLine, "exit=1") {
		t.Fatalf("nonzero shell exit must log ok=false exit=1, got %q", failLine)
	}
	okLine := formatOpLogLine("sh", OpResult{OK: true, Op: "sh", Data: map[string]any{"exitCode": 0}})
	if !strings.Contains(okLine, "ok=true") || !strings.Contains(okLine, "exit=0") {
		t.Fatalf("zero shell exit must log ok=true exit=0, got %q", okLine)
	}
}
