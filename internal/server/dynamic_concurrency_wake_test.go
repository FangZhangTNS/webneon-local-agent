package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
)

type dynamicProfileBridge struct {
	mu       sync.RWMutex
	profiles map[string]extbridge.ConnectedProfile
}

func (b *dynamicProfileBridge) Status() extbridge.Status {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]extbridge.ConnectedProfile, 0, len(b.profiles))
	for _, p := range b.profiles {
		out = append(out, p)
	}
	return extbridge.Status{
		Connected: len(out) > 0,
		Version:   "0.2.11",
		Profiles:  out,
	}
}

func (b *dynamicProfileBridge) Call(_ context.Context, _ string, _ any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (b *dynamicProfileBridge) connect(pid string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.profiles == nil {
		b.profiles = make(map[string]extbridge.ConnectedProfile)
	}
	b.profiles[pid] = extbridge.ConnectedProfile{ProfileID: pid, BuildVerified: true, BuildID: "test-build"}
}

func TestDynamicConcurrencyScalesTo32Across8ProAccounts(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())

	br := &dynamicProfileBridge{}
	s.setAccountExtBridgeForTest(br)
	pool := s.resolveAccountPool()
	_ = pool.Delete("acct-u0")
	strat := protocol.PoolStrategyLeastBusy
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &strat}); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 8; i++ {
		pid := fmt.Sprintf("chrome-profile-%d", i)
		br.connect(pid)
		id := fmt.Sprintf("acct-pro-%d", i)
		u := 0
		plan := protocol.AccountPlanPro
		en := true
		neon := true
		if _, err := pool.Upsert(protocol.AccountUpsertRequest{
			ID: id, ProfileID: &pid, AuthUser: &u, Plan: &plan, Enabled: &en, IsNeon: &neon,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
			AccountID: id, ProfileID: pid, AuthUser: 0, SignedIn: true, Plan: protocol.AccountPlanPro, IsNeon: true, Layout: "textbox",
		}, false); err != nil {
			t.Fatal(err)
		}
	}

	snap := s.accountPoolSnapshot()
	if snap.Stats.OnlineCapacity != 32 || snap.Stats.TotalProCapacity != 32 || snap.Stats.OfflineWakeablePro != 0 {
		t.Fatalf("expected 32/32 online/total Pro capacity, got %+v", snap.Stats)
	}

	// Reserve all 32 concurrent slots across 8 Pro accounts (4 each).
	counts := map[string]int{}
	for i := 0; i < 32; i++ {
		acct, _, err := s.reserveAccount(fmt.Sprintf("slot-%d", i), "", 0)
		if err != nil {
			t.Fatalf("reservation %d failed unexpectedly: %v", i, err)
		}
		counts[acct.ID]++
	}
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("acct-pro-%d", i)
		if counts[id] != 4 {
			t.Fatalf("expected 4 balanced reservations on %s, got %d", id, counts[id])
		}
	}
	// 33rd reservation must fail with ACCOUNT_AT_CAPACITY.
	if _, _, err := s.reserveAccount("slot-overflow", "", 0); bridgeErrorCode(err) != "ACCOUNT_AT_CAPACITY" {
		t.Fatalf("expected ACCOUNT_AT_CAPACITY on 33rd slot, got %v", err)
	}
}

func TestAutoWakeOfflineProProfileOnDispatchAndWakeAPI(t *testing.T) {
	dataDir := t.TempDir()
	isoDir := filepath.Join(dataDir, "chrome-profiles", "chrome-profile-16")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	isoDir2 := filepath.Join(dataDir, "chrome-profiles", "chrome-profile-18")
	if err := os.MkdirAll(isoDir2, 0o755); err != nil {
		t.Fatal(err)
	}

	origUserData := localChromeUserDataDirFunc
	origLaunch := launchChromeProcessFunc
	origAllowMock := allowAutoWakeOnMockForTest
	origTimeout := profileWakeTimeout
	origPoll := profileWakePollInterval
	t.Cleanup(func() {
		localChromeUserDataDirFunc = origUserData
		launchChromeProcessFunc = origLaunch
		allowAutoWakeOnMockForTest = origAllowMock
		profileWakeTimeout = origTimeout
		profileWakePollInterval = origPoll
		profileWakeMu.Lock()
		profileWakeLastAt = map[string]time.Time{}
		profileWakeMu.Unlock()
	})
	localChromeUserDataDirFunc = func() string { return t.TempDir() }
	allowAutoWakeOnMockForTest = true
	profileWakeTimeout = 2 * time.Second
	profileWakePollInterval = 20 * time.Millisecond

	br := &dynamicProfileBridge{}
	br.connect("chrome-profile-1")

	var launchMu sync.Mutex
	var wokenProfiles []string
	launchChromeProcessFunc = func(_ string, args []string) (int, error) {
		joined := strings.Join(args, " ")
		launchMu.Lock()
		if strings.Contains(joined, "chrome-profile-16") {
			wokenProfiles = append(wokenProfiles, "chrome-profile-16")
			br.connect("chrome-profile-16")
		}
		if strings.Contains(joined, "chrome-profile-18") {
			wokenProfiles = append(wokenProfiles, "chrome-profile-18")
			br.connect("chrome-profile-18")
		}
		launchMu.Unlock()
		return 12345, nil
	}

	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: dataDir, ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(br)

	pool := s.resolveAccountPool()
	_ = pool.Delete("acct-u0")
	strat := protocol.PoolStrategyLeastBusy
	_, _ = pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &strat})

	for _, item := range []struct{ id, pid string }{
		{"acct-pro-1", "chrome-profile-1"},
		{"acct-pro-16", "chrome-profile-16"},
		{"acct-pro-18", "chrome-profile-18"},
	} {
		u, plan, en, neon := 0, protocol.AccountPlanPro, true, true
		pid := item.pid
		_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: item.id, ProfileID: &pid, AuthUser: &u, Plan: &plan, Enabled: &en, IsNeon: &neon})
		_, _, _ = pool.ApplyProbeResult(protocol.AccountProbeResult{
			AccountID: item.id, ProfileID: pid, AuthUser: 0, SignedIn: true, Plan: protocol.AccountPlanPro, IsNeon: true, Layout: "textbox",
		}, false)
	}

	// Initially 1 online (4 capacity) + 2 offline wakeable Pro (8 additional capacity) = 12 total Pro capacity.
	snap := s.accountPoolSnapshot()
	if snap.Stats.OnlineCapacity != 4 || snap.Stats.TotalProCapacity != 12 || snap.Stats.OfflineWakeablePro != 2 {
		t.Fatalf("unexpected initial capacity stats: %+v", snap.Stats)
	}

	// Fill online acct-pro-1 to 4/4.
	for i := 0; i < 4; i++ {
		acct, _, err := s.reserveAccountWithWake(context.Background(), fmt.Sprintf("slot-on-%d", i), "", 0)
		if err != nil || acct.ID != "acct-pro-1" {
			t.Fatalf("slot %d expected acct-pro-1, got %+v err=%v", i, acct, err)
		}
	}
	// 5th concurrent task exceeds online capacity -> must auto-wake chrome-profile-16 silently!
	acct5, _, err := s.reserveAccountWithWake(context.Background(), "slot-wake-5", "", 0)
	if err != nil || acct5.ID != "acct-pro-16" {
		t.Fatalf("expected 5th slot to auto-wake acct-pro-16, got %+v err=%v", acct5, err)
	}

	// Explicit /api/accounts/webllm/wake via full server mux wakes remaining offline chrome-profile-18.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/wake", strings.NewReader(`{"allPro":true,"timeoutSec":5}`))
	req.Host = "127.0.0.1:7543"
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	s.httpSrv.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("wake API failed: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		OK   bool                         `json:"ok"`
		Data protocol.AccountWakeResponse `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || !resp.OK {
		t.Fatalf("decode wake response: %v %s", err, rr.Body.String())
	}
	if resp.Data.OnlineCapacity != 12 || resp.Data.TotalProCapacity != 12 || resp.Data.OfflineWakeablePro != 0 {
		t.Fatalf("expected 12/12 capacity after wake --all-pro, got %+v", resp.Data)
	}
}

func TestSerialAccountFlagRestrictsToSingleWorkerPerAccount(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())

	pool := s.resolveAccountPool()
	u, plan, en, neon := 0, protocol.AccountPlanPro, true, true
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u0", AuthUser: &u, Plan: &plan, Enabled: &en, IsNeon: &neon})
	wid := s.workers.Register(ActiveWorkerInfo{
		Kind: "bridge_async", JobID: "job-1", SessionKey: "default:w-1",
		Room: "default", Actor: "w-1", Slot: "default:w-1", AccountID: "acct-u0",
	})
	defer s.workers.Unregister(wid)

	// Default mode allows up to maxConc=4 on the same account without ACCOUNT_BUSY.
	if msg := s.checkAccountConcurrencyConflictWithMode("acct-u0", "default", "w-2", false); msg != "" {
		t.Fatalf("expected default concurrent mode to allow 2nd worker on acct-u0, got %q", msg)
	}
	// --serial-account enforces 1 worker per account and reports ACCOUNT_BUSY.
	if msg := s.checkAccountConcurrencyConflictWithMode("acct-u0", "default", "w-2", true); msg == "" {
		t.Fatalf("expected serialAccount=true to reject 2nd worker on acct-u0")
	}
}

func TestCollectChromeProfilesDoesNotShadowRealChromeProfileWithIsolatedDir(t *testing.T) {
	chromeRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(chromeRoot, "Profile 16"), 0o755); err != nil {
		t.Fatal(err)
	}
	localState := `{"profile":{"info_cache":{"Profile 16":{"name":"Pro16","user_name":"pro16@example.com"}}}}`
	if err := os.WriteFile(filepath.Join(chromeRoot, "Local State"), []byte(localState), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "chrome-profiles", "chrome-profile-16"), 0o755); err != nil {
		t.Fatal(err)
	}
	origUserData := localChromeUserDataDirFunc
	t.Cleanup(func() { localChromeUserDataDirFunc = origUserData })
	localChromeUserDataDirFunc = func() string { return chromeRoot }

	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: dataDir, ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())

	var found *protocol.ChromeProfileInfo
	for _, cp := range s.collectChromeProfiles() {
		if cp.ProfileID == "chrome-profile-16" {
			copied := cp
			found = &copied
			break
		}
	}
	if found == nil || found.Source != "chrome" || found.ChromeProfileDir != "Profile 16" || found.Isolated {
		t.Fatalf("expected real Chrome profile 'Profile 16' to win over isolated dir, got %+v", found)
	}
}

func TestTaskNotReadyAppliesShortCooldown(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())

	pool := s.resolveAccountPool()
	u, plan, en, neon := 0, protocol.AccountPlanPro, true, true
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u0", AuthUser: &u, Plan: &plan, Enabled: &en, IsNeon: &neon})
	_, _, _ = pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID: "acct-u0", AuthUser: 0, SignedIn: true, Plan: protocol.AccountPlanPro, IsNeon: true, Layout: "textbox",
	}, false)

	s.reportWebLLMAccountOutcome("slot-1", "acct-u0", fmt.Errorf("TASK_NOT_READY: worker.prepareNeon: refused to send"))
	got, ok := pool.Get("acct-u0")
	if !ok || got.Status != protocol.AccountStatusCooldown || got.CooldownUntil == "" {
		t.Fatalf("expected short cooldown after TASK_NOT_READY, got %+v", got)
	}
	until, err := time.Parse(time.RFC3339, got.CooldownUntil)
	if err != nil || time.Until(until) > 3*time.Minute {
		t.Fatalf("expected short ~2m cooldown, got CooldownUntil=%q err=%v", got.CooldownUntil, err)
	}
}
