package shellbridge

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorMultiWakePersistenceAndAdaptiveBackoff(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "app.py")
	if err := os.WriteFile(target, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wakes := 0
	sup, err := NewSupervisor(SupervisorConfig{
		Room:         "room-multi",
		Actor:        "wg-watch",
		Root:         root,
		PollInterval: 5 * time.Millisecond,
		Debounce:     10 * time.Millisecond,
		Cooldown:     10 * time.Second,
		WatchFiles:   true,
		WatchRoom:    false,
	}, SupervisorCallbacks{
		RunBridge: func(_ context.Context, _ string, _ bool) (RunResult, error) {
			wakes++
			return RunResult{Summary: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	// Simulate 3 separate consecutive wakes (verifies supervisor persists across multiple wakes).
	for i := 1; i <= 3; i++ {
		payload := make([]byte, i+2)
		for k := range payload {
			payload[k] = byte('a' + i)
		}
		if err := os.WriteFile(target, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		woke, err := sup.Step(context.Background(), true)
		if err != nil || !woke {
			t.Fatalf("wake #%d expected woke=true err=nil, got woke=%v err=%v", i, woke, err)
		}
	}

	st := sup.Status()
	if st.WakeCount != 3 || wakes != 3 {
		t.Fatalf("expected 3 wakes, got wakeCount=%d wakes=%d", st.WakeCount, wakes)
	}
	if st.RecentWakes10m != 3 {
		t.Fatalf("expected RecentWakes10m=3, got %d", st.RecentWakes10m)
	}
	if !st.Throttled || st.EffectiveCooldownSec <= st.CooldownSec {
		t.Fatalf("expected adaptive backoff throttling after 3 wakes, got throttled=%v eff=%d base=%d",
			st.Throttled, st.EffectiveCooldownSec, st.CooldownSec)
	}
}

func TestSupervisorAutoStopsWhenSeatRemoved(t *testing.T) {
	root := t.TempDir()
	var active atomic.Bool
	active.Store(true)
	sup, err := NewSupervisor(SupervisorConfig{
		Room:         "room-stop",
		Actor:        "wg-kicked",
		Root:         root,
		PollInterval: 10 * time.Millisecond,
		Debounce:     10 * time.Millisecond,
		Cooldown:     10 * time.Millisecond,
		WatchFiles:   true,
	}, SupervisorCallbacks{
		ActiveCheck: func() bool { return active.Load() },
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	sup.Start(context.Background())
	if !sup.Status().Running {
		t.Fatal("expected supervisor running")
	}
	active.Store(false)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !sup.Status().Running {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	sup.Stop()
	t.Fatal("supervisor did not auto-stop after ActiveCheck returned false")
}

func TestSnapshotIgnoresBuildNoise(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "build", "out.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.exe"), []byte("bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "debug.log"), []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := SnapshotWorkspace(root)
	if err != nil {
		t.Fatalf("SnapshotWorkspace: %v", err)
	}
	if len(snap) != 1 {
		t.Fatalf("expected only main.go in snapshot, got %v", snap)
	}
	if _, ok := snap["main.go"]; !ok {
		t.Fatalf("main.go missing from snapshot: %v", snap)
	}
}

func TestSupervisorDetectsSameSizeSameMtimeOverwrite(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "app.py")
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if err := os.WriteFile(target, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	wakes := 0
	sup, err := NewSupervisor(SupervisorConfig{
		Room:         "room-same-mtime",
		Actor:        "wg-watch",
		Root:         root,
		PollInterval: 5 * time.Millisecond,
		Debounce:     10 * time.Millisecond,
		Cooldown:     10 * time.Second,
		WatchFiles:   true,
		WatchRoom:    false,
	}, SupervisorCallbacks{
		RunBridge: func(_ context.Context, _ string, _ bool) (RunResult, error) {
			wakes++
			return RunResult{Summary: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	// Unchanged file must not trigger a wake.
	if woke, err := sup.Step(context.Background(), true); err != nil || woke {
		t.Fatalf("unchanged file expected woke=false err=nil, got woke=%v err=%v", woke, err)
	}

	// Overwrite with identical byte length (3 bytes) and forced identical mtime -> MUST wake!
	if err := os.WriteFile(target, []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if woke, err := sup.Step(context.Background(), true); err != nil || !woke {
		t.Fatalf("same-size same-mtime overwrite #1 expected woke=true err=nil, got woke=%v err=%v", woke, err)
	}

	// Rewriting identical content with identical mtime must NOT spuriously wake.
	if err := os.WriteFile(target, []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if woke, err := sup.Step(context.Background(), true); err != nil || woke {
		t.Fatalf("identical content rewrite expected woke=false err=nil, got woke=%v err=%v", woke, err)
	}

	// Second same-size same-mtime overwrite with different content -> MUST wake again!
	if err := os.WriteFile(target, []byte("ccc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if woke, err := sup.Step(context.Background(), true); err != nil || !woke {
		t.Fatalf("same-size same-mtime overwrite #2 expected woke=true err=nil, got woke=%v err=%v", woke, err)
	}
	if wakes != 2 {
		t.Fatalf("expected 2 total wakes, got %d", wakes)
	}
}
