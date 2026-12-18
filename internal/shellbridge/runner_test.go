package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type scriptedPollExt struct {
	mu        sync.Mutex
	prePoll   map[string]any
	polls     []map[string]any
	pollIndex int
	sent      bool
	sendCount int
	stopCalls int
	stopSlot  string
	convID    string
	onPoll    func(idx int)
}

func (s *scriptedPollExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch method {
	case "worker.open":
		return json.RawMessage(`{"slot":"s","windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.stop":
		s.stopCalls++
		if m, ok := params.(map[string]any); ok {
			s.stopSlot, _ = m["slot"].(string)
		}
		return json.RawMessage(`{"stopped":true}`), nil
	case "worker.send":
		s.sent = true
		s.sendCount++
		cid := s.convID
		if cid == "" {
			cid = "conv-test"
		}
		out, _ := json.Marshal(map[string]any{"convId": cid})
		return out, nil
	case "worker.poll":
		if !s.sent {
			if s.prePoll == nil {
				return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"msgText":""}`), nil
			}
			out, _ := json.Marshal(s.prePoll)
			return out, nil
		}
		idx := s.pollIndex
		if s.onPoll != nil {
			s.onPoll(idx)
		}
		s.pollIndex++
		if len(s.polls) == 0 {
			return json.RawMessage(`{"state":"running","hasStop":true,"thinking":true}`), nil
		}
		if idx >= len(s.polls) {
			idx = len(s.polls) - 1
		}
		out, _ := json.Marshal(s.polls[idx])
		return out, nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestRunnerPrePollCaptchaStopsBeforeSend(t *testing.T) {
	ext := &scriptedPollExt{prePoll: map[string]any{"state": "captcha"}}
	r := NewRunner(ext, nil, RoomHooks{})
	_, _, err := r.sendAndWait(context.Background(), "slot-verify", "hello", time.Second, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "GEMINI_CAPTCHA") || ext.sendCount != 0 || ext.stopCalls != 0 {
		t.Fatalf("err=%v sends=%d stops=%d", err, ext.sendCount, ext.stopCalls)
	}
}

func TestRunnerSendAndWaitNormalDone(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-normal",
		prePoll: map[string]any{
			"state":     "idle",
			"respCount": 0,
			"uqCount":   0,
			"msgText":   "",
		},
		polls: []map[string]any{
			{
				"state":         "running",
				"hasStop":       true,
				"thinking":      true,
				"respCount":     1,
				"uqCount":       1,
				"msgText":       "",
				"activeFetches": 1,
				"latestStep":    "Thinking",
			},
			{
				"state":         "done",
				"hasStop":       false,
				"thinking":      false,
				"respCount":     1,
				"uqCount":       1,
				"msgText":       "final normal answer",
				"activeFetches": 0,
			},
		},
	}

	var logs []string
	r := NewRunner(ext, ws, RoomHooks{
		Log: func(stream, line string) {
			logs = append(logs, stream+": "+line)
		},
	})

	reply, convID, err := r.sendAndWait(context.Background(), "slot-normal", "hello", 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "final normal answer" {
		t.Fatalf("reply = %q, want %q", reply, "final normal answer")
	}
	if convID != "conv-normal" {
		t.Fatalf("convID = %q, want %q", convID, "conv-normal")
	}
	foundDiag := false
	for _, line := range logs {
		if strings.Contains(line, "poll diag state=") && strings.Contains(line, "activeFetches=") {
			foundDiag = true
			break
		}
	}
	if !foundDiag {
		t.Fatalf("expected structured poll diag log, got: %v", logs)
	}
}

func TestRunnerSendAndWaitDoneWhenRespCountReused(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-reused",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 3,
			"uqCount":   3,
			"msgText":   "previous turn reply",
		},
		polls: []map[string]any{
			// First poll still shows previous turn's unchanged DOM; must NOT return stale text.
			{
				"state":     "done",
				"respCount": 3,
				"uqCount":   3,
				"msgText":   "previous turn reply",
			},
			// Virtualization can keep both counts unchanged. Only the adapter can
			// establish that the new node follows this turn's accepted query.
			{
				"state":         "done",
				"respCount":     3,
				"uqCount":       3,
				"responseBound": true,
				"msgText":       "fresh turn reply after virtual scroll",
			},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	reply, _, err := r.sendAndWait(context.Background(), "slot-reused", "next prompt", 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "fresh turn reply after virtual scroll" {
		t.Fatalf("reply = %q, want fresh turn reply after virtual scroll", reply)
	}
	if ext.pollIndex < 2 {
		t.Fatalf("expected stale first poll to be skipped, got pollIndex=%d", ext.pollIndex)
	}
}

func TestRunnerSendAndWaitNeedsFlushSilentStableFallback(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-flush",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 1,
			"uqCount":   1,
			"msgText":   "turn 1 reply",
		},
		polls: []map[string]any{
			// Active fetch still in progress: must NOT start silent-stable clock yet.
			{
				"state":         "needs_flush",
				"hasStop":       false,
				"thinking":      false,
				"respCount":     2,
				"uqCount":       2,
				"msgText":       "",
				"allText":       "WG_DONE T-004 partial",
				"activeFetches": 1,
			},
			// Fetch done, candidate text stable across subsequent polls with respCount >= uqCount.
			{
				"state":         "needs_flush",
				"hasStop":       false,
				"thinking":      false,
				"respCount":     2,
				"uqCount":       2,
				"msgText":       "",
				"allText":       "WG_DONE T-004 complete",
				"activeFetches": 0,
			},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	r.silentStableAfter = 35 * time.Millisecond

	reply, convID, err := r.sendAndWait(context.Background(), "slot-flush", "continue", 2*time.Second, 8*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "WG_DONE T-004 complete" {
		t.Fatalf("reply = %q, want %q", reply, "WG_DONE T-004 complete")
	}
	if convID != "conv-flush" {
		t.Fatalf("convID = %q, want conv-flush", convID)
	}
}

func TestRunnerSendAndWaitSilentStableResetsOnTextGrowth(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-grow",
		prePoll: map[string]any{
			"state":     "idle",
			"respCount": 0,
			"msgText":   "",
		},
		polls: []map[string]any{
			{"state": "running", "hasStop": false, "thinking": true, "respCount": 1, "msgText": "chunk-1", "activeFetches": 0},
			{"state": "running", "hasStop": false, "thinking": true, "respCount": 1, "msgText": "chunk-1 chunk-2", "activeFetches": 0},
			{"state": "running", "hasStop": false, "thinking": true, "respCount": 1, "msgText": "chunk-1 chunk-2 final", "activeFetches": 0},
			{"state": "needs_flush", "respCount": 1, "msgText": "chunk-1 chunk-2 final"},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	r.silentStableAfter = 40 * time.Millisecond

	reply, _, err := r.sendAndWait(context.Background(), "slot-grow", "stream", 2*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "chunk-1 chunk-2 final" {
		t.Fatalf("reply = %q, want full final chunk without premature truncation", reply)
	}
}

func TestRunnerSendAndWaitUQCountAdvancedWithIdenticalText(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-same-txt",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 2,
			"uqCount":   2,
			"msgText":   "ACK",
		},
		polls: []map[string]any{
			// Turn 3 user-query mounted before model-response: must NOT return previous turn's ACK.
			{
				"state":     "done",
				"respCount": 2,
				"uqCount":   3,
				"msgText":   "ACK",
			},
			// New model-response mounted with identical text "ACK": now safe to complete.
			{
				"state":     "done",
				"respCount": 3,
				"uqCount":   3,
				"msgText":   "ACK",
			},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	reply, _, err := r.sendAndWait(context.Background(), "slot-same", "confirm again", 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "ACK" {
		t.Fatalf("reply = %q, want ACK", reply)
	}
	if ext.pollIndex < 2 {
		t.Fatalf("expected stale uqCount>respCount poll to be skipped, got pollIndex=%d", ext.pollIndex)
	}
}

func TestRunnerSendAndWaitTurn2WaitsForNewModelResponse(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-b030",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 1,
			"uqCount":   1,
			"msgText":   "turn 1 reply",
		},
		polls: []map[string]any{
			// B-030: Turn 2 user-query mounted (uqCount == baseUQCount+1) while respCount == baseRespCount
			// and msgText still holds turn 1 reply. Must NOT return turn 1 reply!
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   2,
				"msgText":   "turn 1 reply",
			},
			// Even if msgText flickers before respCount catches up with uqCount, wait for respCount >= uqCount.
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   2,
				"msgText":   "stale interim text",
			},
			// Turn 2 model-response mounted and finished.
			{
				"state":     "done",
				"respCount": 2,
				"uqCount":   2,
				"msgText":   "turn 2 final reply",
			},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	reply, convID, err := r.sendAndWait(context.Background(), "slot-b030", "turn 2 prompt", 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if convID != "conv-b030" {
		t.Fatalf("convID = %q, want conv-b030", convID)
	}
	if reply != "turn 2 final reply" {
		t.Fatalf("reply = %q, want %q", reply, "turn 2 final reply")
	}
	if ext.pollIndex < 3 {
		t.Fatalf("expected polls with uqCount>respCount to be ignored, got pollIndex=%d", ext.pollIndex)
	}
}

func TestRunnerSendAndWaitSilentStableBlocksWhenUQCountExceedsRespCount(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-b030-silent",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 1,
			"uqCount":   1,
			"msgText":   "turn 1 reply",
		},
		polls: []map[string]any{
			// Even when msgText differs from baseMsgText and hasStop=false, activeFetches=0
			// persists longer than silentStableAfter (25ms), uqCount (2) > respCount (1)
			// MUST block silent-stable fallback!
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			{"state": "running", "hasStop": false, "activeFetches": 0, "respCount": 1, "uqCount": 2, "msgText": "stale different text"},
			// Once the new model-response mounts (respCount == uqCount == 2), silent-stable may settle.
			{"state": "needs_flush", "hasStop": false, "activeFetches": 0, "respCount": 2, "uqCount": 2, "msgText": "turn 2 settled reply"},
		},
	}

	r := NewRunner(ext, ws, RoomHooks{})
	r.silentStableAfter = 25 * time.Millisecond

	reply, convID, err := r.sendAndWait(context.Background(), "slot-b030-silent", "turn 2", 2*time.Second, 8*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if convID != "conv-b030-silent" {
		t.Fatalf("convID = %q, want conv-b030-silent", convID)
	}
	if reply != "turn 2 settled reply" {
		t.Fatalf("reply = %q, want %q", reply, "turn 2 settled reply")
	}
	if ext.pollIndex < 7 {
		t.Fatalf("expected silent-stable to wait until respCount>=uqCount, got pollIndex=%d", ext.pollIndex)
	}
}

func TestRunnerConcurrentRunsAndContextCancelSafe(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 6)

	// 3 concurrent completing runs.
	for i := 0; i < 3; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ext := &scriptedPollExt{
				convID: fmt.Sprintf("conv-ok-%d", i),
				polls: []map[string]any{
					{"state": "running", "hasStop": true, "thinking": true, "respCount": 1, "activeFetches": 1},
					{"state": "done", "hasStop": false, "thinking": false, "respCount": 1, "uqCount": 1, "msgText": fmt.Sprintf("ok-%d", i)},
				},
			}
			r := NewRunner(ext, ws, RoomHooks{})
			res, runErr := r.Run(context.Background(), RunConfig{
				Slot:               fmt.Sprintf("slot-ok-%d", i),
				Prompt:             "hi",
				Mode:               "sandbox",
				AllowNaturalFinish: true,
				PollInterval:       5 * time.Millisecond,
				TurnTimeout:        2 * time.Second,
			})
			if runErr != nil {
				errs <- fmt.Errorf("ok run %d failed: %w", i, runErr)
				return
			}
			if res.Summary != fmt.Sprintf("ok-%d", i) {
				errs <- fmt.Errorf("ok run %d summary=%q, want ok-%d", i, res.Summary, i)
			}
		}()
	}

	// 3 concurrent runs cancelled mid-poll.
	for i := 0; i < 3; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ext := &scriptedPollExt{
				convID: fmt.Sprintf("conv-cancel-%d", i),
				polls: []map[string]any{
					{"state": "running", "hasStop": true, "thinking": true, "respCount": 1, "activeFetches": 1},
				},
				onPoll: func(idx int) {
					if idx >= 1 {
						cancel()
					}
				},
			}
			r := NewRunner(ext, ws, RoomHooks{})
			_, runErr := r.Run(ctx, RunConfig{
				Slot:               fmt.Sprintf("slot-cancel-%d", i),
				Prompt:             "wait",
				Mode:               "sandbox",
				AllowNaturalFinish: true,
				PollInterval:       5 * time.Millisecond,
				TurnTimeout:        5 * time.Second,
			})
			if !errors.Is(runErr, context.Canceled) {
				errs <- fmt.Errorf("cancel run %d err=%v, want context.Canceled", i, runErr)
			}
		}()
	}

	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestRunnerPollDiagLogThrottled(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-diag",
		prePoll: map[string]any{
			"state":     "done",
			"respCount": 2,
			"uqCount":   2,
			"msgText":   "old",
		},
		polls: []map[string]any{
			{"state": "running", "hasStop": true, "thinking": true, "respCount": 2, "uqCount": 3, "msgLen": 10, "activeFetches": 1},
			{"state": "running", "hasStop": true, "thinking": true, "respCount": 2, "uqCount": 3, "msgLen": 20, "activeFetches": 1},
			{"state": "running", "hasStop": true, "thinking": true, "respCount": 2, "uqCount": 3, "msgLen": 30, "activeFetches": 1},
			{"state": "done", "hasStop": false, "thinking": false, "respCount": 3, "uqCount": 3, "msgText": "done now", "activeFetches": 0},
		},
	}

	var diagLines []string
	r := NewRunner(ext, ws, RoomHooks{
		Log: func(_ string, line string) {
			if strings.HasPrefix(line, "poll diag ") {
				diagLines = append(diagLines, line)
			}
		},
	})
	r.pollDiagInterval = 1 * time.Hour

	reply, _, err := r.sendAndWait(context.Background(), "slot-diag", "go", 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("sendAndWait failed: %v", err)
	}
	if reply != "done now" {
		t.Fatalf("reply = %q, want done now", reply)
	}
	if len(diagLines) != 1 {
		t.Fatalf("expected throttled single diag line within 1h interval, got %d: %v", len(diagLines), diagLines)
	}
	for _, wantField := range []string{"state=running", "hasStop=true", "thinking=true", "respCount=2", "baseRespCount=2", "msgLen=10", "activeFetches=1"} {
		if !strings.Contains(diagLines[0], wantField) {
			t.Fatalf("diag line %q missing %q", diagLines[0], wantField)
		}
	}
}

func TestResolveTransferPathBlocksProtectedParentSegments(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		filepath.Join(".git", "config"),
		filepath.Join(".git", "hooks", "pre-commit"),
		filepath.Join("credentials", "token.json"),
		".env",
		filepath.Join("sub", "server.pem"),
		filepath.Join("src", "main.go"),
	} {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := NewShellSession(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(&scriptedPollExt{}, ws, RoomHooks{})

	blocked := []string{
		filepath.Join(root, ".git", "config"),
		filepath.Join(".git", "config"),
		filepath.Join(".git", "hooks", "pre-commit"),
		filepath.Join(root, "credentials", "token.json"),
		".env",
		filepath.Join("sub", "server.pem"),
	}
	for _, p := range blocked {
		if _, _, err := r.resolveTransferPath("ssh", sh, p, true); err == nil {
			t.Errorf("expected PATH_PROTECTED error for %q (mustExist=true), got nil", p)
		} else if !strings.Contains(err.Error(), "PATH_PROTECTED") {
			t.Errorf("expected PATH_PROTECTED for %q, got %v", p, err)
		}
		if _, _, err := r.resolveTransferPath("ssh", sh, p, false); err == nil {
			t.Errorf("expected PATH_PROTECTED error for %q (mustExist=false), got nil", p)
		}
	}

	// Normal source file must still be allowed.
	if _, _, err := r.resolveTransferPath("ssh", sh, filepath.Join("src", "main.go"), true); err != nil {
		t.Fatalf("expected src/main.go allowed, got %v", err)
	}
}

func TestSendAndWaitCallsWorkerStopOnContextCancel(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ext := &scriptedPollExt{
		convID: "conv-stop",
		polls: []map[string]any{
			{"state": "running", "hasStop": true, "thinking": true, "respCount": 0, "uqCount": 1},
		},
		onPoll: func(idx int) {
			if idx >= 1 {
				cancel()
			}
		},
	}
	r := NewRunner(ext, ws, RoomHooks{})
	_, _, runErr := r.sendAndWait(ctx, "slot-stop-me", "long task", 5*time.Second, 5*time.Millisecond)
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", runErr)
	}
	ext.mu.Lock()
	calls := ext.stopCalls
	slot := ext.stopSlot
	ext.mu.Unlock()
	if calls != 1 || slot != "slot-stop-me" {
		t.Fatalf("expected 1 worker.stop call for slot-stop-me, got calls=%d slot=%q", calls, slot)
	}
}

func TestDefaultGeminiURLMatchesExtension(t *testing.T) {
	if DefaultGeminiURL != "https://gemini.google.com/app" {
		t.Fatalf("DefaultGeminiURL = %q, want https://gemini.google.com/app", DefaultGeminiURL)
	}
}

func TestRunnerAttachmentsRejectProtectedSegmentsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	envFile := filepath.Join(root, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCfg := filepath.Join(root, ".git", "config")
	if err := os.MkdirAll(filepath.Dir(gitCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitCfg, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envSymlink := filepath.Join(root, "innocent.png")
	if err := os.Symlink(envFile, envSymlink); err != nil {
		t.Fatalf("os.Symlink failed: %v", err)
	}

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	ext := &scriptedPollExt{
		polls: []map[string]any{
			{"state": "done", "respCount": 1, "uqCount": 1, "msgText": "ok"},
		},
	}
	r := NewRunner(ext, ws, RoomHooks{})

	for _, bad := range []string{envFile, gitCfg, envSymlink} {
		_, runErr := r.Run(context.Background(), RunConfig{
			Slot:               "slot-att-protect",
			Prompt:             "inspect",
			Attachments:        []string{bad},
			Mode:               "sandbox",
			AllowNaturalFinish: true,
			PollInterval:       5 * time.Millisecond,
			TurnTimeout:        2 * time.Second,
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "PATH_PROTECTED") {
			t.Fatalf("expected PATH_PROTECTED for attachment %q, got %v", bad, runErr)
		}
	}
}

func TestResolveTransferPathBlocksDeepNonexistentAncestorThroughGitSymlink(t *testing.T) {
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitLink := filepath.Join(root, "meta")
	if err := os.Symlink(gitDir, gitLink); err != nil {
		t.Fatalf("os.Symlink failed: %v", err)
	}
	danglingGitLink := filepath.Join(root, "dangling-meta")
	if err := os.Symlink(filepath.Join(gitDir, "future-sub"), danglingGitLink); err != nil {
		t.Fatalf("os.Symlink dangling failed: %v", err)
	}

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := NewShellSession(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(&scriptedPollExt{}, ws, RoomHooks{})

	// Deep non-existent nested path whose existing ancestor is a symlink to .git MUST be blocked.
	deepTarget := filepath.Join("meta", "newdir", "nested", "hook.sh")
	if _, _, err := r.resolveTransferPath("ssh", sh, deepTarget, false); err == nil || !strings.Contains(err.Error(), "PATH_PROTECTED") {
		t.Fatalf("expected PATH_PROTECTED for %q, got %v", deepTarget, err)
	}

	// Dangling symlink targeting inside .git MUST also be blocked.
	danglingTarget := filepath.Join("dangling-meta", "deep", "payload.sh")
	if _, _, err := r.resolveTransferPath("ssh", sh, danglingTarget, false); err == nil || !strings.Contains(err.Error(), "PATH_PROTECTED") {
		t.Fatalf("expected PATH_PROTECTED for dangling target %q, got %v", danglingTarget, err)
	}

	// Normal non-existent nested output path inside workspace MUST still succeed.
	okTarget := filepath.Join("exports", "2026", "report.docx")
	if _, _, err := r.resolveTransferPath("ssh", sh, okTarget, false); err != nil {
		t.Fatalf("expected normal nested path %q allowed, got %v", okTarget, err)
	}
}

func TestRunnerTurnPacingAppliesBetweenTurns(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-pacing",
		polls: []map[string]any{
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   1,
				"msgText":   "@@SH echo hi @@END",
			},
			{"state": "done", "respCount": 1, "uqCount": 1, "msgText": "@@SH echo hi @@END"},
			// Turn 2 pre-poll sees Turn 1 DOM state before the second send.
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   1,
				"msgText":   "@@SH echo hi @@END",
			},
			{
				"state":     "done",
				"respCount": 2,
				"uqCount":   2,
				"msgText":   "all done",
			},
		},
	}
	r := NewRunner(ext, ws, RoomHooks{})
	start := time.Now()
	res, err := r.Run(context.Background(), RunConfig{
		Slot:               "pacing-slot",
		Prompt:             "test pacing",
		Mode:               "ssh",
		AllowNaturalFinish: true,
		MaxTurns:           4,
		PollInterval:       5 * time.Millisecond,
		TurnTimeout:        5 * time.Second,
		TurnPacingMin:      60 * time.Millisecond,
		TurnPacingMax:      80 * time.Millisecond,
		LaunchStagger:      0,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Turns != 2 {
		t.Fatalf("expected 2 turns, got %d", res.Turns)
	}
	if elapsed < 55*time.Millisecond {
		t.Fatalf("expected inter-turn pacing >= 55ms, got %v", elapsed)
	}
}

func TestRunnerConcurrentStaggerSpreadsLaunches(t *testing.T) {
	if accountStaggerKey("p1", "/app") == accountStaggerKey("p2", "/app") ||
		accountStaggerKey("", "/u/0/app") != accountStaggerKey("default", "/app") {
		t.Fatal("stagger must be scoped to the browser profile and login slot")
	}
	gate := &launchStaggerGate{nextSlot: make(map[string]time.Time)}
	const workers = 3
	const spacing = 40 * time.Millisecond

	var mu sync.Mutex
	var timestamps []time.Time
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := gate.reserve(context.Background(), "u/9", spacing); err != nil {
				t.Errorf("reserve failed: %v", err)
				return
			}
			mu.Lock()
			timestamps = append(timestamps, time.Now())
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(timestamps) != workers {
		t.Fatalf("expected %d timestamps, got %d", workers, len(timestamps))
	}
	span := timestamps[len(timestamps)-1].Sub(timestamps[0])
	if span < 70*time.Millisecond {
		t.Fatalf("expected staggered launch span >= 70ms across 3 workers, got %v", span)
	}
}

func TestRunnerMaxTurnsGuardAndHardCap(t *testing.T) {
	if DefaultMaxTurns != 15 {
		t.Fatalf("expected DefaultMaxTurns=15, got %d", DefaultMaxTurns)
	}
	if HardMaxTurns != 40 {
		t.Fatalf("expected HardMaxTurns=40, got %d", HardMaxTurns)
	}
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &scriptedPollExt{
		convID: "conv-guard",
		polls: []map[string]any{
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   1,
				"msgText":   "@@SH echo loop @@END",
			},
			{"state": "done", "respCount": 1, "uqCount": 1, "msgText": "@@SH echo loop @@END"},
			// Turn 2 pre-poll sees Turn 1 DOM state before the second send.
			{
				"state":     "done",
				"respCount": 1,
				"uqCount":   1,
				"msgText":   "@@SH echo loop @@END",
			},
			{
				"state":     "done",
				"respCount": 2,
				"uqCount":   2,
				"msgText":   "@@SH echo loop2 @@END",
			},
		},
	}
	r := NewRunner(ext, ws, RoomHooks{})
	_, runErr := r.Run(context.Background(), RunConfig{
		Slot:          "guard-slot",
		Prompt:        "test guard",
		Mode:          "ssh",
		MaxTurns:      2,
		PollInterval:  5 * time.Millisecond,
		TurnTimeout:   5 * time.Second,
		DisablePacing: true,
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "MAX_TURNS_REACHED") || !strings.Contains(runErr.Error(), "account safety") {
		t.Fatalf("expected MAX_TURNS_REACHED safety pause error, got %v", runErr)
	}
}
