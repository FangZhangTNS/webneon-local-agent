package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
)

func acctIntPtr(v int) *int       { return &v }
func acctBoolPtr(v bool) *bool    { return &v }
func acctStrPtr(v string) *string { return &v }

func TestAccountPoolSeedAndPersistence(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)

	snap := pool.Snapshot(true, "0.2.11")
	if len(snap.Accounts) != 1 {
		t.Fatalf("expected 1 seeded account, got %d", len(snap.Accounts))
	}
	seed := snap.Accounts[0]
	if seed.ID != "acct-u0" || seed.AuthUser != 0 || !seed.Enabled {
		t.Fatalf("unexpected seed account: %+v", seed)
	}
	if seed.Status != protocol.AccountStatusUnverified || snap.Stats.Unverified != 1 || snap.Stats.Healthy != 0 || snap.Stats.Active != 0 {
		t.Fatalf("expected unverified seed with no healthy or active accounts, got %+v", snap)
	}
	verified, created, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID: seed.ID, SignedIn: true, IsNeon: true, Layout: "textbox",
	}, false)
	if err != nil || created || verified.Status != protocol.AccountStatusActive {
		t.Fatalf("expected seeded active account after probe, got %+v created=%v err=%v", verified, created, err)
	}
	if stats := pool.Snapshot(true, "").Stats; stats.Active != 1 || stats.Healthy != 1 || stats.Unverified != 0 {
		t.Fatalf("expected active and healthy statistics after verification: %+v", stats)
	}
	if snap.Policy.ActiveAccountID != "acct-u0" {
		t.Fatalf("expected activeAccountId=acct-u0, got %q", snap.Policy.ActiveAccountID)
	}
	if snap.Policy.Strategy != protocol.PoolStrategyManual {
		t.Fatalf("expected default strategy=manual, got %q", snap.Policy.Strategy)
	}
	if snap.Policy.AutoFailover {
		t.Fatalf("expected default autoFailover=false, got true")
	}
	if snap.Policy.MaxConcurrentPerAccount != 4 {
		t.Fatalf("expected default maxConcurrentPerAccount=4, got %d", snap.Policy.MaxConcurrentPerAccount)
	}
	if !snap.Policy.SkipFree {
		t.Fatalf("expected default SkipFree=true, got false")
	}

	added, err := pool.Upsert(protocol.AccountUpsertRequest{
		Label:    "Work Account (u/1)",
		Email:    "demo-work@example.com",
		AuthUser: acctIntPtr(1),
		Priority: acctIntPtr(5),
		Tags:     []string{"prod", "work", "prod"},
		Notes:    acctStrPtr("primary work slot"),
	})
	if err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}
	if added.ID != "acct-u1" || len(added.Tags) != 2 {
		t.Fatalf("unexpected added account: %+v", added)
	}

	reloaded := NewAccountPool(dir)
	got, ok := reloaded.Get("acct-u1")
	if !ok {
		t.Fatalf("expected acct-u1 after reload from %s", filepath.Join(dir, webLLMAccountsFilename))
	}
	if got.Email != "demo-work@example.com" || got.Notes != "primary work slot" {
		t.Fatalf("reloaded account mismatch: %+v", got)
	}
}

func TestAccountPoolManualSwitchingAndConcurrencyLimit(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)

	_, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Label:    "Slot 1",
		Email:    "slot1@example.com",
		AuthUser: acctIntPtr(1),
	})
	if err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	_, err = pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u2",
		Label:    "Slot 2",
		Email:    "slot2@example.com",
		AuthUser: acctIntPtr(2),
	})
	if err != nil {
		t.Fatalf("upsert u2: %v", err)
	}

	// Unsupported strategies and autoFailover=true must be rejected.
	for _, badStrat := range []string{"priority", "round_robin"} {
		if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: acctStrPtr(badStrat)}); err == nil || !strings.Contains(err.Error(), "INVALID_STRATEGY") {
			t.Fatalf("expected INVALID_STRATEGY for %q, got %v", badStrat, err)
		}
	}
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{AutoFailover: acctBoolPtr(true)}); err == nil || !strings.Contains(err.Error(), "AUTO_FAILOVER_DISABLED") {
		t.Fatalf("expected AUTO_FAILOVER_DISABLED, got %v", err)
	}
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{MaxConcurrentPerAccount: acctIntPtr(protocol.MaxPoolConcurrentPerAccount + 1)}); err == nil || !strings.Contains(err.Error(), "INVALID_CONCURRENCY") {
		t.Fatalf("expected INVALID_CONCURRENCY above %d, got %v", protocol.MaxPoolConcurrentPerAccount, err)
	}

	// Default concurrency limit is 4 on the manually active account (acct-u0).
	for i := 0; i < 4; i++ {
		acct, err := pool.SelectForWorker(fmt.Sprintf("slot-%d", i), "")
		if err != nil || acct.ID != "acct-u0" {
			t.Fatalf("slot-%d expected acct-u0, got %+v err=%v", i, acct, err)
		}
	}
	// Reusing an already-bound slot does not consume extra capacity.
	reused, err := pool.SelectForWorker("slot-0", "")
	if err != nil || reused.ID != "acct-u0" {
		t.Fatalf("expected slot-0 reuse acct-u0, got %+v err=%v", reused, err)
	}
	// 5th distinct slot hits capacity (never spills over automatically to acct-u1/u2).
	if _, err := pool.SelectForWorker("slot-4", ""); err == nil || !strings.Contains(err.Error(), "ACCOUNT_AT_CAPACITY") {
		t.Fatalf("expected ACCOUNT_AT_CAPACITY on 5th slot, got %v", err)
	}
	for i := 0; i < 4; i++ {
		pool.ReleaseWorker(fmt.Sprintf("slot-%d", i))
	}

	// Manual switch redirects subsequent selections to acct-u2.
	if _, err := pool.SwitchActive("acct-u2"); err != nil {
		t.Fatalf("SwitchActive failed: %v", err)
	}
	man1, err := pool.SelectForWorker("man-1", "")
	if err != nil || man1.ID != "acct-u2" {
		t.Fatalf("expected manual pick acct-u2, got %+v err=%v", man1, err)
	}
	pool.MarkNeedsLogin("acct-u2", "signed out")
	pool.ReleaseWorker("man-1")
	if _, err := pool.SelectForWorker("man-2", ""); err == nil || !strings.Contains(err.Error(), "ACCOUNT_UNAVAILABLE") {
		t.Fatalf("expected ACCOUNT_UNAVAILABLE when active account is unavailable, got %v", err)
	}
}

func TestAccountPoolCooldownRecoveryAndNoAutoFailover(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)

	baseTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	curTime := baseTime
	pool.now = func() time.Time { return curTime }

	_, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Label:    "Backup 1",
		Email:    "backup1@example.com",
		AuthUser: acctIntPtr(1),
	})
	if err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	_, err = pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{
		CooldownMinutes: acctIntPtr(15),
	})
	if err != nil {
		t.Fatalf("update cooldown: %v", err)
	}

	picked, err := pool.SelectForWorker("room:w", "")
	if err != nil || picked.ID != "acct-u0" {
		t.Fatalf("expected acct-u0, got %+v err=%v", picked, err)
	}

	// FailoverWorker marks acct-u0 exhausted and releases slot, but NEVER auto-switches to acct-u1.
	_, err = pool.FailoverWorker("room:w", "acct-u0", "QUOTA_EXHAUSTED: limit reached")
	if err == nil || !strings.Contains(err.Error(), "AUTO_FAILOVER_DISABLED") {
		t.Fatalf("expected AUTO_FAILOVER_DISABLED, got %v", err)
	}
	u0, _ := pool.Get("acct-u0")
	if u0.Status != protocol.AccountStatusExhausted || u0.CooldownUntil == "" {
		t.Fatalf("expected acct-u0 exhausted with cooldown, got %+v", u0)
	}
	if pool.Policy().ActiveAccountID != "acct-u0" {
		t.Fatalf("expected activeAccountId to stay acct-u0 until manual switch, got %s", pool.Policy().ActiveAccountID)
	}

	// Manual switch to acct-u1 succeeds.
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("manual SwitchActive acct-u1 failed: %v", err)
	}
	pool.RecordSuccess("acct-u1")
	u1, _ := pool.Get("acct-u1")
	if u1.TotalTurns != 1 || u1.FailCount != 0 {
		t.Fatalf("expected acct-u1 turns=1 fail=0, got %+v", u1)
	}

	// Advance clock past 15-minute cooldown -> acct-u0 recovers to ready, active remains acct-u1 until switched back.
	curTime = baseTime.Add(16 * time.Minute)
	u0Rec, _ := pool.Get("acct-u0")
	if u0Rec.Status != protocol.AccountStatusReady {
		t.Fatalf("expected acct-u0 ready after cooldown, got %s", u0Rec.Status)
	}
	_, _ = pool.SwitchActive("acct-u0")
	recovered, err := pool.SelectForWorker("room:w2", "")
	if err != nil || recovered.ID != "acct-u0" {
		t.Fatalf("expected recovered acct-u0 after manual switch, got %+v err=%v", recovered, err)
	}
}

func TestAccountPoolBatchAndExportImport(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)

	_, _ = pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Label:    "Team Slot",
		Email:    "team-slot@example.com",
		AuthUser: acctIntPtr(1),
		Priority: acctIntPtr(20),
	})
	pool.MarkQuotaExhausted("acct-u1", "daily limit")

	n, err := pool.BatchAction([]string{"acct-u0", "acct-u1"}, "add_tag", "coding")
	if err != nil || n != 2 {
		t.Fatalf("batch add_tag: n=%d err=%v", n, err)
	}
	n, err = pool.BatchAction([]string{"acct-u1"}, "clear_cooldown", "")
	if err != nil || n != 1 {
		t.Fatalf("batch clear_cooldown: n=%d err=%v", n, err)
	}
	u1, _ := pool.Get("acct-u1")
	if u1.Status != protocol.AccountStatusReady || len(u1.Tags) != 1 || u1.Tags[0] != "coding" {
		t.Fatalf("unexpected u1 after batch: %+v", u1)
	}

	_, err = pool.BatchAction([]string{"acct-u1"}, "disable", "")
	if err != nil {
		t.Fatalf("batch disable: %v", err)
	}
	u1, _ = pool.Get("acct-u1")
	if u1.Enabled || u1.Status != protocol.AccountStatusDisabled {
		t.Fatalf("expected u1 disabled, got %+v", u1)
	}
	_, err = pool.BatchAction([]string{"acct-u1"}, "enable", "")
	if err != nil {
		t.Fatalf("batch enable: %v", err)
	}

	exported, err := pool.ExportJSON()
	if err != nil {
		t.Fatalf("ExportJSON failed: %v", err)
	}
	lower := strings.ToLower(string(exported))
	if strings.Contains(lower, "cookie") || strings.Contains(lower, "token") {
		t.Fatalf("export must never contain cookie/token fields: %s", string(exported))
	}

	dir2 := t.TempDir()
	pool2 := NewAccountPool(dir2)
	var parsed protocol.AccountPoolExport
	if err := json.Unmarshal(exported, &parsed); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	added, updated, skipped, err := pool2.ImportJSON(exported)
	if err != nil {
		t.Fatalf("ImportJSON failed: %v", err)
	}
	if added != 1 || updated != 1 || skipped != 0 {
		t.Fatalf("expected added=1 updated=1 skipped=0, got added=%d updated=%d skipped=%d", added, updated, skipped)
	}

	added2, updated2, _, err := pool2.ImportJSON(exported)
	if err != nil || added2 != 0 || updated2 != 2 {
		t.Fatalf("expected deduped re-import added=0 updated=2, got added=%d updated=%d err=%v", added2, updated2, err)
	}
}

func TestAccountPoolConcurrentRace(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)
	for i := 1; i <= 3; i++ {
		_, err := pool.Upsert(protocol.AccountUpsertRequest{
			Label:    fmt.Sprintf("Worker Slot %d", i),
			Email:    fmt.Sprintf("user%d@example.com", i),
			AuthUser: acctIntPtr(i),
			Priority: acctIntPtr(i * 10),
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			slot := fmt.Sprintf("slot-%d", id)
			for round := 0; round < 10; round++ {
				acct, err := pool.SelectForWorker(slot, "")
				if err == nil {
					pool.RecordSuccess(acct.ID)
				}
				_ = pool.Snapshot(true, "0.2.11")
				pool.ReleaseWorker(slot)
			}
		}(g)
	}
	wg.Wait()

	snap := pool.Snapshot(true, "0.2.11")
	if snap.Stats.ActiveWorkers != 0 {
		t.Fatalf("expected 0 active workers after all released, got %d", snap.Stats.ActiveWorkers)
	}
}

func TestAccountPoolPlanDetectionSkipFreeAndManualSelection(t *testing.T) {
	dir := t.TempDir()
	pool := NewAccountPool(dir)

	u0, created, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID:    "acct-u0",
		AuthUser:     0,
		SignedIn:     true,
		Email:        "free-user@example.com",
		Plan:         protocol.AccountPlanFree,
		PlanEvidence: "button:upgrade",
		IsNeon:       false,
	}, false)
	if err != nil || created {
		t.Fatalf("ApplyProbeResult u0 failed: created=%v err=%v", created, err)
	}
	if u0.Plan != protocol.AccountPlanFree || u0.PlanEvidence != "button:upgrade" || u0.IsNeon {
		t.Fatalf("unexpected u0 plan telemetry: %+v", u0)
	}

	// Re-probe returning unknown must NOT overwrite previously known plan/evidence.
	u0Again, _, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID: "acct-u0",
		AuthUser:  0,
		SignedIn:  true,
		Email:     "free-user@example.com",
		Plan:      protocol.AccountPlanUnknown,
		IsNeon:    false,
	}, false)
	if err != nil {
		t.Fatalf("ApplyProbeResult unknown failed: %v", err)
	}
	if u0Again.Plan != protocol.AccountPlanFree || u0Again.PlanEvidence != "button:upgrade" {
		t.Fatalf("unknown probe must not clobber existing plan: %+v", u0Again)
	}

	// Active slot is Free while skipFree=true -> returns NO_PAID_ACCOUNT.
	if _, err := pool.SelectForWorker("slot-free-only", ""); err == nil || !strings.Contains(err.Error(), "NO_PAID_ACCOUNT") {
		t.Fatalf("expected NO_PAID_ACCOUNT when active slot is Free and skipFree=true, got %v", err)
	}

	// Adding a paid slot does NOT auto-switch away from acct-u0 until user switches manually.
	_, err = pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Label:    "Pro Account",
		AuthUser: acctIntPtr(1),
		Plan:     acctStrPtr("pro"),
		IsNeon:   acctBoolPtr(true),
	})
	if err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	if pool.Policy().ActiveAccountID != "acct-u0" {
		t.Fatalf("expected active account to stay acct-u0 without manual switch, got %q", pool.Policy().ActiveAccountID)
	}
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("manual SwitchActive u1: %v", err)
	}
	p1, err := pool.SelectForWorker("tier-1", "")
	if err != nil || p1.ID != "acct-u1" {
		t.Fatalf("expected manually selected acct-u1, got %+v err=%v", p1, err)
	}

	// Disabling skipFree allows selecting Free u/0 after manual switch.
	_, _ = pool.SwitchActive("acct-u0")
	_, _ = pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{SkipFree: acctBoolPtr(false)})
	pFree, err := pool.SelectForWorker("tier-allow-free", "")
	if err != nil || pFree.ID != "acct-u0" {
		t.Fatalf("expected free acct-u0 when skipFree=false, got %+v err=%v", pFree, err)
	}
}

func TestAccountPoolLegacyMigrationAndBakRecovery(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, webLLMAccountsFilename)
	legacyJSON := `{
  "version": 1,
  "policy": {
    "strategy": "round_robin",
    "activeAccountId": "acct-u0",
    "autoFailover": true,
    "skipFree": false,
    "cooldownMinutes": 30,
    "maxConcurrentPerAccount": 9
  },
  "accounts": [
    {
      "id": "acct-u0",
      "label": "Free Main (u/0)",
      "email": "free@example.com",
      "authUser": 0,
      "status": "ready",
      "priority": 10,
      "enabled": true,
      "plan": "free"
    }
  ]
}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy json: %v", err)
	}

	// Legacy config migrates to manual-only, autoFailover=false, maxConcurrent<=4, SkipFree=true.
	pool := NewAccountPool(dir)
	pol := pool.Policy()
	if pol.Strategy != protocol.PoolStrategyManual {
		t.Fatalf("expected migrated strategy=manual, got %q", pol.Strategy)
	}
	if pol.AutoFailover {
		t.Fatalf("expected migrated autoFailover=false")
	}
	if pol.MaxConcurrentPerAccount != protocol.MaxPoolConcurrentPerAccount {
		t.Fatalf("expected clamped maxConcurrent=%d, got %d", protocol.MaxPoolConcurrentPerAccount, pol.MaxConcurrentPerAccount)
	}
	if !pol.SkipFree {
		t.Fatalf("expected legacy v1 config to migrate SkipFree=true")
	}

	// Explicit v2 SkipFree=false persists across reload.
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{SkipFree: acctBoolPtr(false)}); err != nil {
		t.Fatalf("disable skipFree: %v", err)
	}
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		Label:    "Slot 1",
		AuthUser: acctIntPtr(1),
		Plan:     acctStrPtr("pro"),
	}); err != nil {
		t.Fatalf("upsert u1: %v", err)
	}
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("switch active u1: %v", err)
	}
	reloaded := NewAccountPool(dir)
	if reloaded.Policy().SkipFree {
		t.Fatalf("expected explicit v2 SkipFree=false to be preserved after reload")
	}

	// Corrupt primary file -> reload recovers cleanly from .bak.
	if err := os.WriteFile(legacyPath, []byte("{corrupt truncated"), 0o600); err != nil {
		t.Fatalf("corrupt primary: %v", err)
	}
	recovered := NewAccountPool(dir)
	if _, ok := recovered.Get("acct-u1"); !ok {
		t.Fatalf("expected .bak fallback recovery to restore acct-u1")
	}
}

func TestLeastBusySkipsOfflineProfilesAndBalancesEightSlotsAcrossTwoAccounts(t *testing.T) {
	pool := NewAccountPool(t.TempDir())
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		AuthUser: acctIntPtr(1),
		Priority: acctIntPtr(10),
		Plan:     acctStrPtr("pro"),
		Enabled:  acctBoolPtr(true),
	})
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{
		ID:        "acct-u2",
		ProfileID: acctStrPtr("chrome-profile-1"),
		AuthUser:  acctIntPtr(0),
		Priority:  acctIntPtr(20),
		Plan:      acctStrPtr("pro"),
		Enabled:   acctBoolPtr(true),
	})
	_ = pool.Delete("acct-u0")
	strat := protocol.PoolStrategyLeastBusy
	maxConc := 4
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{
		Strategy:                &strat,
		MaxConcurrentPerAccount: &maxConc,
	}); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	// Only acct-u2 online -> must skip higher-priority offline acct-u1 and route 4 slots to acct-u2.
	onlyU2 := func(a protocol.WebLLMAccount) bool { return a.ID == "acct-u2" }
	for i := 0; i < 4; i++ {
		acct, err := pool.SelectForWorkerFiltered(fmt.Sprintf("slot-only-%d", i), "", onlyU2)
		if err != nil {
			t.Fatalf("slot %d failed: %v", i, err)
		}
		if acct.ID != "acct-u2" {
			t.Fatalf("slot %d expected acct-u2, got %s", i, acct.ID)
		}
	}
	if _, err := pool.SelectForWorkerFiltered("slot-only-overflow", "", onlyU2); err == nil {
		t.Fatalf("expected 5th slot on single online account to hit capacity")
	}
	for i := 0; i < 4; i++ {
		pool.ReleaseWorker(fmt.Sprintf("slot-only-%d", i))
	}

	// Both online -> 8 slots balanced 4 on acct-u1 + 4 on acct-u2, 9th fails with capacity.
	bothOnline := func(protocol.WebLLMAccount) bool { return true }
	counts := map[string]int{}
	for i := 0; i < 8; i++ {
		acct, err := pool.SelectForWorkerFiltered(fmt.Sprintf("slot-both-%d", i), "", bothOnline)
		if err != nil {
			t.Fatalf("slot %d failed: %v", i, err)
		}
		counts[acct.ID]++
	}
	if counts["acct-u1"] != 4 || counts["acct-u2"] != 4 {
		t.Fatalf("expected 4/4 split across 2 accounts, got %v", counts)
	}
	if _, err := pool.SelectForWorkerFiltered("slot-both-9", "", bothOnline); err == nil {
		t.Fatalf("expected 9th slot to fail with ACCOUNT_AT_CAPACITY")
	}
}
