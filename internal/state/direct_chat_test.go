package state

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
)

func TestDirectChatManagerWebLLMLocalDBLifecycle(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)
	mgr.Configure("room-wg", "wg-dev", protocol.BackendWebLLM, "engineer", tmp, "ssh", "")

	// Brand-new WebLLM session exposes truthful local_only summary with 0 messages.
	sess, _ := mgr.History("room-wg", "wg-dev")
	if sess.LocalDB == nil {
		t.Fatal("expected LocalDB summary attached on WebLLM session")
	}
	if sess.LocalDB.SyncStatus != WebLLMSyncLocalOnly || sess.LocalDB.MessageCount != 0 {
		t.Fatalf("unexpected initial LocalDB: %+v", sess.LocalDB)
	}

	// Simulate committed turn in WebLLMDB + DirectChatManager.
	_, _, gen, err := mgr.BeginTurn("room-wg", "wg-dev", "build local db", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	mgr.WebLLMDB().CommitTurn(WebLLMTurnCommitInput{
		SessionID:        DirectKey("room-wg", "wg-dev"),
		Room:             "room-wg",
		Actor:            "wg-dev",
		CWD:              tmp,
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatLOCAL1234",
		UserContent:      "build local db",
		AssistantContent: "local db implemented",
	})
	sess, _ = mgr.FinishTurn("room-wg", "wg-dev", gen, "local db implemented", nil, "chatLOCAL1234", true, nil, false, tmp, 50, false, "")
	if sess.LocalDB == nil || sess.LocalDB.MessageCount != 2 || sess.LocalDB.SyncStatus != WebLLMSyncSynced {
		t.Fatalf("unexpected LocalDB after FinishTurn: %+v", sess.LocalDB)
	}

	// Rename migrates LocalDB record cleanly.
	renamed, err := mgr.Rename("room-wg", "wg-dev", "wg-lead")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if renamed.LocalDB == nil || renamed.LocalDB.MessageCount != 2 {
		t.Fatalf("expected LocalDB preserved across Rename, got %+v", renamed.LocalDB)
	}

	// Archive clears active LocalDB; RestoreArchive re-imports messages into LocalDB as local_only.
	entry, err := mgr.Archive("room-wg", "wg-lead", "Proj", "done")
	if err != nil || entry == nil {
		t.Fatalf("Archive failed: entry=%v err=%v", entry, err)
	}
	if mgr.WebLLMDBSummary("room-wg", "wg-lead") != nil {
		t.Fatal("expected active LocalDB cleared after Archive")
	}
	restored, _, err := mgr.RestoreArchive(entry.ID)
	if err != nil {
		t.Fatalf("RestoreArchive: %v", err)
	}
	if restored.LocalDB == nil || restored.LocalDB.MessageCount != 2 || restored.LocalDB.SyncStatus != WebLLMSyncLocalOnly {
		t.Fatalf("expected LocalDB restored from archive as local_only, got %+v", restored.LocalDB)
	}

	// Reset clears LocalDB so next turn starts genuinely fresh.
	cleared := mgr.Reset("room-wg", "wg-lead")
	if cleared.LocalDB == nil || cleared.LocalDB.MessageCount != 0 || cleared.LocalDB.SyncStatus != WebLLMSyncLocalOnly {
		t.Fatalf("expected LocalDB reset to empty local_only, got %+v", cleared.LocalDB)
	}
}

func TestDirectChatNoGhostOnHistoryWindowsFilenameBakAndCompactionLock(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)

	// 1. History & Subscribe on nonexistent thread must NEVER create a ghost in List().
	sess, msgs := mgr.History("default", "ghost-actor")
	if sess.Actor != "ghost-actor" || len(msgs) != 0 {
		t.Fatalf("unexpected zero history: %+v len=%d", sess, len(msgs))
	}
	_, unsub := mgr.Subscribe("default", "ghost-sub")
	unsub()
	if got := mgr.List(); len(got) != 0 {
		t.Fatalf("History/Subscribe created ghost threads: %+v", got)
	}

	// 2. Windows illegal characters sanitized safely in file path.
	safe := sanitizeDirectFilename(`room:a*b?c"d<e>f|g/h\i`)
	for _, bad := range []string{"*", "?", `"`, "<", ">", "|", "/", `\`, ":"} {
		if strings.Contains(safe, bad) {
			t.Fatalf("sanitizeDirectFilename left illegal char %q in %q", bad, safe)
		}
	}

	// 3. SQLite WAL persistence across reload (and shared WebLLMDB storage without loose JSON writes).
	mgr.Configure("room-bak", "dev", protocol.BackendWebLLM, "engineer", tmp, "ssh", "")
	_, _, g1, err := mgr.BeginTurn("room-bak", "dev", "turn 1", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	mgr.FinishTurn("room-bak", "dev", g1, "reply 1", nil, "conv-1", true, nil, false, tmp, 10, false, "")
	mgr.Configure("room-bak", "dev", protocol.BackendWebLLM, "architect", tmp, "ssh", "")
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	reloaded := NewDirectChatManager(tmp)
	defer reloaded.Close()
	recSess, recMsgs := reloaded.History("room-bak", "dev")
	if len(recMsgs) != 2 || recSess.SessionID != "conv-1" || recSess.Title != "architect" {
		t.Fatalf("expected SQLite reload recovery, got msgs=%d sess=%+v", len(recMsgs), recSess)
	}
	if reloaded.WebLLMDB().Dir() != filepath.Join(tmp, sqliteDBFilename) {
		t.Fatalf("expected WebLLMDB to share SQLite DB path, got %q", reloaded.WebLLMDB().Dir())
	}

	// 4. FinishTurnAndLockAutoCompact atomically locks compacting at >= 400K tokens.
	big := strings.Repeat("\u6d4b", 610000)
	_, _, g2, err := reloaded.BeginTurn("room-bak", "dev", big, nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn big: %v", err)
	}
	_, _, locked := reloaded.FinishTurnAndLockAutoCompact("room-bak", "dev", g2, "ok", nil, "conv-1", true, nil, false, tmp, 10, false, "")
	if !locked {
		t.Fatal("expected FinishTurnAndLockAutoCompact to lock compacting at >= 400K")
	}
	if !reloaded.IsRunning("room-bak", "dev") {
		t.Fatal("expected IsRunning=true while compacting lock is held")
	}
	if _, _, _, err := reloaded.BeginTurn("room-bak", "dev", "race turn", nil, nil); err == nil || !strings.Contains(err.Error(), "TURN_IN_PROGRESS") {
		t.Fatalf("expected TURN_IN_PROGRESS during compaction lock, got %v", err)
	}
	reloaded.EndCompaction("room-bak", "dev")
	if reloaded.IsRunning("room-bak", "dev") {
		t.Fatal("expected IsRunning=false after EndCompaction")
	}

	// 5. RetractLastTurn on WebLLM clears Bootstrapped & SessionID so next turn rebuilds cleanly.
	retracted, removed := reloaded.RetractLastTurn("room-bak", "dev")
	if removed != 2 || retracted.Bootstrapped || retracted.SessionID != "" {
		t.Fatalf("expected WebLLM RetractLastTurn to reset cloud binding, got removed=%d sess=%+v", removed, retracted)
	}

	// 6. SwitchBackend resets SessionID & Bootstrapped when switching engines.
	reloaded.Configure("room-bak", "dev", protocol.BackendWebLLM, "", "", "", "")
	_, _, g3, _ := reloaded.BeginTurn("room-bak", "dev", "hi", nil, nil)
	reloaded.FinishTurn("room-bak", "dev", g3, "hello", nil, "conv-3", true, nil, false, tmp, 10, false, "")
	switched := reloaded.SwitchBackend("room-bak", "dev", "opencode")
	if switched.Backend != "opencode" || switched.Bootstrapped || switched.SessionID != "" {
		t.Fatalf("expected SwitchBackend to clear old session/bootstrap, got %+v", switched)
	}
}

func TestDirectInFlightStepsCachedAndClearedUnderRace(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)

	// 1. Nonexistent thread returns empty in-flight state without creating a ghost.
	ghostSess, ghostSteps, ghostDelta := mgr.InFlightSnapshot("default", "nobody")
	if ghostSess.Running || len(ghostSteps) != 0 || ghostDelta != "" {
		t.Fatalf("unexpected ghost in-flight state: sess=%+v steps=%+v delta=%q", ghostSess, ghostSteps, ghostDelta)
	}
	if len(mgr.List()) != 0 {
		t.Fatalf("InFlightSnapshot created ghost thread")
	}

	// 2. BeginTurn -> EmitStep / EmitDelta -> SubscribeWithSnapshot captures exact steps & delta.
	_, _, gen1, err := mgr.BeginTurn("default", "wg-live", "run checks", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	mgr.EmitStep("default", "wg-live", protocol.DirectStep{
		Kind: "shell", Command: "git status", OK: true, Output: "clean", Timestamp: "2026-12-07T04:00:01Z",
	})
	mgr.EmitStep("default", "wg-live", protocol.DirectStep{
		Kind: "shell", Command: "go test ./...", OK: true, Output: "PASS", Timestamp: "2026-12-07T04:00:02Z",
	})
	mgr.EmitDelta("default", "wg-live", "summarizing results...")

	ch, unsub, snapSess, snapSteps, snapDelta := mgr.SubscribeWithSnapshot("default", "wg-live")
	defer unsub()
	if !snapSess.Running || len(snapSteps) != 2 || snapDelta != "summarizing results..." {
		t.Fatalf("SubscribeWithSnapshot = running=%v steps=%d delta=%q", snapSess.Running, len(snapSteps), snapDelta)
	}
	if snapSteps[0].Command != "git status" || snapSteps[1].Command != "go test ./..." {
		t.Fatalf("unexpected snapshot step order: %+v", snapSteps)
	}

	// Concurrent EmitStep + SubscribeWithSnapshot stress under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		mgr.EmitStep("default", "wg-live", protocol.DirectStep{
			Kind: "shell", Command: "npm run build", OK: true, Timestamp: "2026-12-07T04:00:03Z",
		})
		mgr.EmitDelta("default", "wg-live", "build done")
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, u, _, _, _ := mgr.SubscribeWithSnapshot("default", "wg-live")
			u()
		}
	}()
	wg.Wait()

	// The live channel registered before EmitStep #3 must receive step #3 cleanly.
	gotStep3 := false
	deadline := time.After(time.Second)
	for !gotStep3 {
		select {
		case ev := <-ch:
			if ev.Type == "step" && ev.Step != nil && ev.Step.Command == "npm run build" {
				gotStep3 = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for live step #3 on subscriber channel")
		}
	}

	// 3. FinishTurn clears inFlightSteps and inFlightDelta.
	mgr.FinishTurn("default", "wg-live", gen1, "all green", nil, "s1", true, nil, false, tmp, 42, false, "")
	afterSess, afterSteps, afterDelta := mgr.InFlightSnapshot("default", "wg-live")
	if afterSess.Running || len(afterSteps) != 0 || afterDelta != "" {
		t.Fatalf("expected in-flight state cleared after FinishTurn, got running=%v steps=%d delta=%q", afterSess.Running, len(afterSteps), afterDelta)
	}

	// 4. Reset clears inFlightSteps and inFlightDelta while a turn is running.
	if _, _, _, err := mgr.BeginTurn("default", "wg-live", "turn 2", nil, nil); err != nil {
		t.Fatalf("BeginTurn 2: %v", err)
	}
	mgr.EmitStep("default", "wg-live", protocol.DirectStep{Kind: "shell", Command: "pwd", OK: true})
	mgr.EmitDelta("default", "wg-live", "working")
	mgr.Reset("default", "wg-live")
	resetSess, resetSteps, resetDelta := mgr.InFlightSnapshot("default", "wg-live")
	if resetSess.Running || len(resetSteps) != 0 || resetDelta != "" {
		t.Fatalf("expected in-flight state cleared after Reset, got running=%v steps=%d delta=%q", resetSess.Running, len(resetSteps), resetDelta)
	}

	// 5. PrepareAndBeginTurn clears prior state and RetractLastTurn clears in-flight state too.
	if _, _, _, _, err := mgr.PrepareAndBeginTurn("default", "wg-live", DirectTurnPrepareOptions{
		UserText: "turn 3",
		Backend:  protocol.BackendWebLLM,
	}); err != nil {
		t.Fatalf("PrepareAndBeginTurn: %v", err)
	}
	mgr.EmitStep("default", "wg-live", protocol.DirectStep{Kind: "shell", Command: "ls", OK: true})
	mgr.RetractLastTurn("default", "wg-live")
	retSess, retSteps, retDelta := mgr.InFlightSnapshot("default", "wg-live")
	if retSess.Running || len(retSteps) != 0 || retDelta != "" {
		t.Fatalf("expected in-flight state cleared after RetractLastTurn, got running=%v steps=%d delta=%q", retSess.Running, len(retSteps), retDelta)
	}
}
