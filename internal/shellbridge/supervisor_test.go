package shellbridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSupervisorNonGitFileChangeDebounceAndSelfLoopGuard(t *testing.T) {
	// Plain folder with NO .git directory at all.
	root := t.TempDir()
	initial := filepath.Join(root, "draft.md")
	if err := os.WriteFile(initial, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var prompts []string
	var steers []bool
	sup, err := NewSupervisor(SupervisorConfig{
		Room:       "room-nogit",
		Actor:      "web-gemini",
		Root:       root,
		Debounce:   40 * time.Millisecond,
		Cooldown:   10 * time.Millisecond,
		WatchFiles: true,
		WatchRoom:  false,
	}, SupervisorCallbacks{
		RunBridge: func(_ context.Context, prompt string, steer bool) (RunResult, error) {
			prompts = append(prompts, prompt)
			steers = append(steers, steer)
			// Simulate WebLLM writing a review file via Bridge during its turn!
			_ = os.WriteFile(filepath.Join(root, "wg_review.md"), []byte("reviewed ok\n"), 0o644)
			return RunResult{Summary: "REVIEW_DONE"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	// Step 1: No changes yet -> must NOT wake.
	if woke, err := sup.Step(context.Background(), false); err != nil || woke {
		t.Fatalf("unexpected wake on clean workspace: woke=%v err=%v", woke, err)
	}

	// Step 2: Modify draft.md & add script.py -> first Step starts debounce (must not wake immediately).
	if err := os.WriteFile(initial, []byte("v2 changed content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.py"), []byte("print(42)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if woke, err := sup.Step(context.Background(), false); err != nil || woke {
		t.Fatalf("expected debounce wait before wake: woke=%v err=%v", woke, err)
	}
	if !sup.Status().PendingChange {
		t.Fatal("expected PendingChange=true during debounce")
	}

	// Step 3: After quiet window elapses -> wakes once with both file paths!
	time.Sleep(60 * time.Millisecond)
	woke, err := sup.Step(context.Background(), false)
	if err != nil || !woke {
		t.Fatalf("expected wake after debounce: woke=%v err=%v", woke, err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "[M] draft.md") || !strings.Contains(prompts[0], "[+] script.py") {
		t.Fatalf("unexpected wake prompt: %+v", prompts)
	}
	if steers[0] {
		t.Fatal("first wake should have steer=false")
	}

	// Step 4: Self-loop guard — wg_review.md was written DURING WebLLM's turn,
	// so the next Step must NOT wake WebLLM again!
	time.Sleep(60 * time.Millisecond)
	if woke2, err := sup.Step(context.Background(), false); err != nil || woke2 {
		t.Fatalf("self-write triggered loop! woke=%v err=%v", woke2, err)
	}
	if sup.Status().WakeCount != 1 {
		t.Fatalf("wakeCount = %d, want 1", sup.Status().WakeCount)
	}
}

func TestSupervisorMentionWakesImmediatelyAndSteers(t *testing.T) {
	root := t.TempDir()
	seq := uint64(5)
	var incoming []MentionEvent
	var wokePrompts []string
	var steers []bool

	sup, err := NewSupervisor(SupervisorConfig{
		Room:       "room-m",
		Actor:      "web-gemini",
		Root:       root,
		WatchFiles: false,
		WatchRoom:  true,
	}, SupervisorCallbacks{
		PollMentions: func(_, _ string, afterSeq uint64) ([]MentionEvent, uint64, error) {
			var out []MentionEvent
			for _, ev := range incoming {
				if ev.Seq > afterSeq {
					out = append(out, ev)
				}
			}
			return out, seq, nil
		},
		RunBridge: func(_ context.Context, prompt string, steer bool) (RunResult, error) {
			wokePrompts = append(wokePrompts, prompt)
			steers = append(steers, steer)
			return RunResult{Summary: "ACK"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Add mention seq=6 -> immediate wake
	seq = 6
	incoming = append(incoming, MentionEvent{Seq: 6, Actor: "leader", Message: "@web-gemini please check"})
	if woke, err := sup.Step(context.Background(), false); err != nil || !woke {
		t.Fatalf("mention 1 did not wake: woke=%v err=%v", woke, err)
	}
	// Second mention seq=7 -> steers existing slot (steer=true)
	seq = 7
	incoming = append(incoming, MentionEvent{Seq: 7, Actor: "leader", Message: "@web-gemini follow up"})
	if woke, err := sup.Step(context.Background(), false); err != nil || !woke {
		t.Fatalf("mention 2 did not wake: woke=%v err=%v", woke, err)
	}
	if len(steers) != 2 || steers[0] || !steers[1] {
		t.Fatalf("steers = %+v, want [false true]", steers)
	}
	if !strings.Contains(wokePrompts[1], "follow up") {
		t.Fatalf("second wake prompt missing message: %s", wokePrompts[1])
	}
}

func TestSupervisorMentionNotSwallowedDuringFileDebounceAndCooldown(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "work.go")
	if err := os.WriteFile(target, []byte("package work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	seq := uint64(10)
	var incoming []MentionEvent
	var wokePrompts []string

	sup, err := NewSupervisor(SupervisorConfig{
		Room:       "room-both",
		Actor:      "web-gemini",
		Root:       root,
		Debounce:   5 * time.Second, // long debounce so files stay pending
		Cooldown:   5 * time.Second, // long cooldown
		WatchFiles: true,
		WatchRoom:  true,
	}, SupervisorCallbacks{
		PollMentions: func(_, _ string, afterSeq uint64) ([]MentionEvent, uint64, error) {
			var out []MentionEvent
			for _, ev := range incoming {
				if ev.Seq > afterSeq {
					out = append(out, ev)
				}
			}
			return out, seq, nil
		},
		RunBridge: func(_ context.Context, prompt string, _ bool) (RunResult, error) {
			wokePrompts = append(wokePrompts, prompt)
			return RunResult{Summary: "HANDLED"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	// 1. Modify a file (enters debounce window) AND send an @mention in the same tick.
	if err := os.WriteFile(target, []byte("package work\n// edit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seq = 11
	incoming = append(incoming, MentionEvent{Seq: 11, Actor: "leader", Message: "@web-gemini urgent question 1"})

	woke, err := sup.Step(context.Background(), false)
	if err != nil || !woke {
		t.Fatalf("mention during debounce first-observation was swallowed! woke=%v err=%v", woke, err)
	}
	if len(wokePrompts) != 1 || !strings.Contains(wokePrompts[0], "urgent question 1") {
		t.Fatalf("unexpected wake prompt: %+v", wokePrompts)
	}
	if !strings.Contains(wokePrompts[0], "@@SH") || strings.Contains(wokePrompts[0], "@@BRIDGE") {
		t.Fatalf("supervisor prompt should use @@SH protocol instead of legacy @@BRIDGE: %s", wokePrompts[0])
	}
	if !sup.Status().PendingChange {
		t.Fatal("expected unreported file edit to remain pending after mention-only wake")
	}

	// 2. While still inside debounce + cooldown window, another @mention arrives -> MUST wake immediately!
	seq = 12
	incoming = append(incoming, MentionEvent{Seq: 12, Actor: "leader", Message: "@web-gemini urgent question 2"})
	woke2, err := sup.Step(context.Background(), false)
	if err != nil || !woke2 {
		t.Fatalf("mention during active debounce/cooldown was swallowed! woke=%v err=%v", woke2, err)
	}
	if len(wokePrompts) != 2 || !strings.Contains(wokePrompts[1], "urgent question 2") {
		t.Fatalf("second mention wake prompt mismatch: %+v", wokePrompts)
	}
}

func TestSnapshotWorkspaceWithCacheReusesUnchangedMetadata(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "doc.txt")
	fixedTime := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	if err := os.WriteFile(f, []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	snap1, err := SnapshotWorkspaceWithCache(root, nil)
	if err != nil {
		t.Fatalf("snap1: %v", err)
	}
	origFP := snap1["doc.txt"]
	if !origFP.HasHash {
		t.Fatalf("expected hash computed on initial scan, got %+v", origFP)
	}

	// Overwrite with same size and forced identical mtime: cached scan MUST reuse old hash without re-reading disk.
	if err := os.WriteFile(f, []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	snap2, err := SnapshotWorkspaceWithCache(root, snap1)
	if err != nil {
		t.Fatalf("snap2: %v", err)
	}
	if snap2["doc.txt"].Hash != origFP.Hash {
		t.Fatalf("expected cached hash reuse when (Size, ModTimeNs) unchanged: got %x want %x", snap2["doc.txt"].Hash, origFP.Hash)
	}

	// Changing mtime invalidates cache and recomputes hash from disk.
	newTime := fixedTime.Add(2 * time.Second)
	if err := os.Chtimes(f, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	snap3, err := SnapshotWorkspaceWithCache(root, snap1)
	if err != nil {
		t.Fatalf("snap3: %v", err)
	}
	if snap3["doc.txt"].Hash == origFP.Hash {
		t.Fatalf("expected hash recomputation after mtime change, still got %x", snap3["doc.txt"].Hash)
	}
}

func TestSupervisorSkipsOnWakePostWhenAlreadyPostedToRoom(t *testing.T) {
	root := t.TempDir()
	seq := uint64(1)
	var incoming []MentionEvent
	var wakePosts []string
	postedFlag := true

	sup, err := NewSupervisor(SupervisorConfig{
		Room:       "room-dedup",
		Actor:      "web-gemini",
		Root:       root,
		WatchFiles: false,
		WatchRoom:  true,
	}, SupervisorCallbacks{
		PollMentions: func(_, _ string, afterSeq uint64) ([]MentionEvent, uint64, error) {
			var out []MentionEvent
			for _, ev := range incoming {
				if ev.Seq > afterSeq {
					out = append(out, ev)
				}
			}
			return out, seq, nil
		},
		RunBridge: func(_ context.Context, _ string, _ bool) (RunResult, error) {
			return RunResult{
				Summary:      "review complete",
				PostedToRoom: postedFlag,
			}, nil
		},
		OnWakePost: func(_, _, summary string) {
			wakePosts = append(wakePosts, summary)
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	// Turn 1: RunResult.PostedToRoom == true -> OnWakePost MUST NOT fire again.
	seq = 2
	incoming = append(incoming, MentionEvent{Seq: 2, Actor: "leader", Message: "@web-gemini check 1"})
	if woke, err := sup.Step(context.Background(), false); err != nil || !woke {
		t.Fatalf("step 1 failed: woke=%v err=%v", woke, err)
	}
	if len(wakePosts) != 0 {
		t.Fatalf("expected 0 OnWakePost calls when PostedToRoom=true, got %v", wakePosts)
	}

	// Turn 2: RunResult.PostedToRoom == false -> OnWakePost MUST fire once.
	postedFlag = false
	seq = 3
	incoming = append(incoming, MentionEvent{Seq: 3, Actor: "leader", Message: "@web-gemini check 2"})
	if woke, err := sup.Step(context.Background(), false); err != nil || !woke {
		t.Fatalf("step 2 failed: woke=%v err=%v", woke, err)
	}
	if len(wakePosts) != 1 || wakePosts[0] != "review complete" {
		t.Fatalf("expected 1 OnWakePost call when PostedToRoom=false, got %v", wakePosts)
	}
}
