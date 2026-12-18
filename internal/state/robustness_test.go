package state

import (
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
)

func TestHeldTurnOutlivesTTLAndKeepsConcurrentPause(t *testing.T) {
	p := NewAccountPool(t.TempDir())
	now := time.Now()
	p.now = func() time.Time { return now }
	a, err := p.SelectForWorker("long", "")
	if err != nil {
		t.Fatal(err)
	}
	release := p.HoldWorker("long", a.ID)
	now = now.Add(30 * time.Minute)
	p.ReleaseWorker("long")
	if _, err := p.ReserveWorker("another", a.ID, nil, func(protocol.WebLLMAccount) int { return 1 }); err == nil {
		t.Fatal("live worker lost its lease")
	}
	p.MarkCooldown(a.ID, "GEMINI_CAPTCHA", 1)
	p.RecordSuccess(a.ID)
	release()
	now = now.Add(2 * time.Minute)
	if _, err := p.SelectForWorker("blocked", a.ID); err == nil {
		t.Fatal("captcha cleared by success or time")
	}
	if s := p.Snapshot(true, ""); s.Stats.ActiveWorkers != 0 {
		t.Fatal("leaked lease")
	}
}

func TestAccountPoolSlotLeaseTTLExpiresAndReclaims(t *testing.T) {
	pool := NewAccountPool(t.TempDir())
	curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	pool.now = func() time.Time { return curTime }
	pool.leaseTTL = 5 * time.Minute

	u1 := 1
	pro := protocol.AccountPlanPro
	en := true
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		AuthUser: &u1,
		Plan:     &pro,
		Enabled:  &en,
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("SwitchActive: %v", err)
	}

	// Fill all 4 slots and intentionally leak them without ReleaseWorker.
	for i := 0; i < protocol.DefaultPoolMaxConcurrentPerAccount; i++ {
		if _, err := pool.SelectForWorker("leaked-"+string(rune('0'+i)), ""); err != nil {
			t.Fatalf("SelectForWorker %d: %v", i, err)
		}
	}
	if _, err := pool.SelectForWorker("overflow", ""); err == nil {
		t.Fatalf("expected ACCOUNT_AT_CAPACITY while leases are active")
	}

	// Advance clock past lease TTL -> stale bindings are auto-reclaimed.
	curTime = curTime.Add(6 * time.Minute)
	acct, err := pool.SelectForWorker("fresh-worker", "")
	if err != nil {
		t.Fatalf("expected stale leases to expire and reclaim, got err: %v", err)
	}
	if acct.ID != "acct-u1" || len(acct.ActiveWorkers) != 1 || acct.ActiveWorkers[0] != "fresh-worker" {
		t.Fatalf("unexpected reclaimed workers: %+v", acct.ActiveWorkers)
	}
}

func TestDirectChatForkPersistsFullMessagesAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	mgr := NewDirectChatManager(dir)
	_, _, gen1, err := mgr.BeginTurn("default", "src-agent", "hello 1", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 1: %v", err)
	}
	mgr.FinishTurn("default", "src-agent", gen1, "reply 1", nil, "", true, nil, false, "", 10, false, "")
	_, _, gen2, err := mgr.BeginTurn("default", "src-agent", "hello 2", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 2: %v", err)
	}
	mgr.FinishTurn("default", "src-agent", gen2, "reply 2", nil, "", true, nil, false, "", 10, false, "")

	forkSess, err := mgr.Fork("default", "src-agent", "default", "fork-agent", 0)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forkSess.MessageCount != 4 {
		t.Fatalf("expected 4 forked messages, got %d", forkSess.MessageCount)
	}
	if forkSess.WorkerSlot == "" || forkSess.WorkerSlot == "default:src-agent" {
		t.Fatalf("unexpected forked WorkerSlot: %q", forkSess.WorkerSlot)
	}
	_ = mgr.Close()

	// Reopen from SQLite and verify every message survived restart.
	mgr2 := NewDirectChatManager(dir)
	defer mgr2.Close()
	sess, msgs := mgr2.History("default", "fork-agent")
	if sess.MessageCount != 4 || len(msgs) != 4 {
		t.Fatalf("expected 4 messages after restart, got session=%d msgs=%d", sess.MessageCount, len(msgs))
	}
	if msgs[0].Content != "hello 1" || msgs[3].Content != "reply 2" {
		t.Fatalf("unexpected reloaded fork messages: %+v", msgs)
	}
}

func TestDirectChatResetClearsCompactionBoundary(t *testing.T) {
	mgr := NewDirectChatManager(t.TempDir())
	defer mgr.Close()

	_, _, gen, err := mgr.BeginTurn("default", "agent-a", "turn one", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	mgr.FinishTurn("default", "agent-a", gen, "reply one", nil, "", true, nil, false, "", 10, false, "")
	mgr.ApplyRolloverCompaction("default", "agent-a", "## Goal\nOld summary", "/tmp/sum.md", "test")

	resetSess := mgr.Reset("default", "agent-a")
	if resetSess.CompactedBeforeSeq != 0 || resetSess.CompactionSummary != "" || resetSess.PendingCompactionSummary != "" || resetSess.CompactionCount != 0 {
		t.Fatalf("Reset did not clear compaction fields: %+v", resetSess)
	}
}

func TestDirectChatRenameMigratesSubscriberCleanup(t *testing.T) {
	mgr := NewDirectChatManager(t.TempDir())
	defer mgr.Close()

	mgr.Configure("default", "old-name", protocol.BackendWebLLM, "", "", "ssh", "")
	_, unsub := mgr.Subscribe("default", "old-name")

	if _, err := mgr.Rename("default", "old-name", "new-name"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	unsub()

	mgr.mu.Lock()
	remaining := len(mgr.subs)
	mgr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 subscriber buckets after Rename + unsub, got %d", remaining)
	}
}

func TestAccountPoolMultiProfileU0CoexistenceAndEmailMigration(t *testing.T) {
	pool := NewAccountPool(t.TempDir())

	// Seed an existing default-profile account (previously degraded to non-Neon due to banned /u/0).
	u1 := 1
	pro := protocol.AccountPlanPro
	en := true
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Email:    "pro1@example.com",
		AuthUser: &u1,
		Plan:     &pro,
		Enabled:  &en,
	}); err != nil {
		t.Fatalf("Upsert acct-u1: %v", err)
	}
	pool.MarkNotNeon("acct-u1", "NOT_NEON_TASK_MODE")

	// Probe the SAME email from isolated Chrome profile "pro-1" at /u/0 with Neon restored ->
	// must seamlessly migrate acct-u1 into ProfileID="pro-1", AuthUser=0, IsNeon=true without duplicating!
	migrated, created1, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		ProfileID: "pro-1",
		AuthUser:  0,
		SignedIn:  true,
		Email:     "pro1@example.com",
		Plan:      protocol.AccountPlanPro,
		IsNeon:    true,
	}, true)
	if err != nil {
		t.Fatalf("ApplyProbeResult pro-1: %v", err)
	}
	if created1 {
		t.Fatalf("expected email-matched migration instead of creating duplicate")
	}
	if migrated.ID != "acct-u1" || migrated.ProfileID != "pro-1" || migrated.AuthUser != 0 || !migrated.IsNeon {
		t.Fatalf("unexpected migrated account: %+v", migrated)
	}

	// Probe a second isolated Chrome profile "pro-2" ALSO at /u/0 -> must coexist without colliding!
	acct2, created2, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		ProfileID: "pro-2",
		AuthUser:  0,
		SignedIn:  true,
		Email:     "pro2@example.com",
		Plan:      protocol.AccountPlanPro,
		IsNeon:    true,
	}, true)
	if err != nil {
		t.Fatalf("ApplyProbeResult pro-2: %v", err)
	}
	if !created2 || acct2.ID != "acct-pro-2" || acct2.ProfileID != "pro-2" || acct2.AuthUser != 0 {
		t.Fatalf("unexpected pro-2 account: created=%v acct=%+v", created2, acct2)
	}

	// Both isolated /u/0 accounts must coexist alongside the untouched default-profile acct-u0.
	a1, ok1 := pool.Get("acct-u1")
	a2, ok2 := pool.Get("acct-pro-2")
	if !ok1 || !ok2 || a1.ProfileID != "pro-1" || a1.AuthUser != 0 || a2.ProfileID != "pro-2" || a2.AuthUser != 0 {
		t.Fatalf("expected pro-1 and pro-2 /u/0 accounts to coexist cleanly, got a1=%+v (ok=%v) a2=%+v (ok=%v)", a1, ok1, a2, ok2)
	}
}

func TestWebLLMDBPendingUserMessageBindsActiveAccountImmediately(t *testing.T) {
	dir := t.TempDir()
	mgr := NewDirectChatManager(dir)
	wgDB := mgr.WebLLMDB()
	if wgDB == nil {
		t.Fatalf("expected WebLLMDB to be initialized")
	}

	// Brand-new non-default room:actor session must bind active Pro accountId & authUser immediately on turn start.
	wgDB.AppendPendingUserMessageWithAccount("music-a:daw-researcher", "music-a", "daw-researcher", dir, "music-a", "analyze mix", "acct-u1", 1, true, "m-1")
	rec, ok := wgDB.Get("music-a:daw-researcher")
	if !ok || rec == nil || rec.AccountID != "acct-u1" || rec.AuthUser != 1 || !rec.HasAuthUser {
		t.Fatalf("expected immediate account binding acct-u1 / u/1, got ok=%v rec=%+v", ok, rec)
	}
	_ = mgr.Close()

	// Reopen SQLite and verify the binding persisted even before CommitTurn ran.
	mgr2 := NewDirectChatManager(dir)
	defer mgr2.Close()
	reloaded, ok := mgr2.WebLLMDB().Get("music-a:daw-researcher")
	if !ok || reloaded == nil {
		t.Fatalf("expected reloaded webllm_sessions record")
	}
	if reloaded.AccountID != "acct-u1" || reloaded.AuthUser != 1 || !reloaded.HasAuthUser {
		t.Fatalf("expected persisted acct-u1 / u/1 after reload, got %+v", reloaded)
	}
}

func TestDirectChatHistoryWithLiveExposesInFlightSteps(t *testing.T) {
	mgr := NewDirectChatManager(t.TempDir())
	defer mgr.Close()

	_, _, gen, err := mgr.BeginTurn("music-a", "daw-researcher", "check files", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	mgr.EmitStep("music-a", "daw-researcher", protocol.DirectStep{
		Kind:      "shell",
		Op:        "shell.exec",
		Command:   "ls -la",
		OK:        true,
		ElapsedMs: 42,
	})
	mgr.EmitDelta("music-a", "daw-researcher", "Inspecting audio project...")

	sess, msgs, liveSteps, liveDelta := mgr.HistoryWithLive("music-a", "daw-researcher")
	if !sess.Running || len(msgs) != 1 {
		t.Fatalf("expected running session with 1 user msg, got running=%v msgs=%d", sess.Running, len(msgs))
	}
	if len(liveSteps) != 1 || liveSteps[0].Command != "ls -la" {
		t.Fatalf("expected 1 live step in HistoryWithLive, got %+v", liveSteps)
	}
	if liveDelta != "Inspecting audio project..." {
		t.Fatalf("unexpected liveDelta: %q", liveDelta)
	}

	mgr.FinishTurn("music-a", "daw-researcher", gen, "done", liveSteps, "", true, nil, false, "", 100, false, "")
	sessAfter, msgsAfter, liveAfter, deltaAfter := mgr.HistoryWithLive("music-a", "daw-researcher")
	if sessAfter.Running || len(liveAfter) != 0 || deltaAfter != "" {
		t.Fatalf("expected live steps/delta cleared after FinishTurn, got running=%v steps=%d delta=%q", sessAfter.Running, len(liveAfter), deltaAfter)
	}
	if len(msgsAfter) != 2 || len(msgsAfter[1].Steps) != 1 {
		t.Fatalf("expected persisted step on assistant message, got %+v", msgsAfter)
	}
}

func TestAccountPoolLeastBusyDistributesConcurrentWorkers(t *testing.T) {
	pool := NewAccountPool(t.TempDir())
	u1, u2 := 1, 2
	pro := protocol.AccountPlanPro
	en := true
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", AuthUser: &u1, Plan: &pro, Enabled: &en}); err != nil {
		t.Fatalf("Upsert acct-u1: %v", err)
	}
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u2", AuthUser: &u2, Plan: &pro, Enabled: &en}); err != nil {
		t.Fatalf("Upsert acct-u2: %v", err)
	}
	_, _ = pool.SwitchActive("acct-u1")
	strat := protocol.PoolStrategyLeastBusy
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &strat}); err != nil {
		t.Fatalf("UpdatePolicy least_busy: %v", err)
	}

	first, err := pool.SelectForWorker("job-a", "")
	if err != nil || first.ID != "acct-u1" {
		t.Fatalf("expected 1st concurrent job on active acct-u1, got %+v err=%v", first, err)
	}
	second, err := pool.SelectForWorker("job-b", "")
	if err != nil || second.ID != "acct-u2" {
		t.Fatalf("expected 2nd concurrent job to spread to idle acct-u2 under least_busy, got %+v err=%v", second, err)
	}
	// Explicit preference still routes to requested account.
	explicit, err := pool.SelectForWorker("job-c", "acct-u2")
	if err != nil || explicit.ID != "acct-u2" {
		t.Fatalf("expected explicit acct-u2 selection, got %+v err=%v", explicit, err)
	}
}
