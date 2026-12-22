package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func TestRecoverMiddlewareIsolatesPanics(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	panicking := s.recoverMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom-handler")
	}))
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	panicking.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "INTERNAL_PANIC") {
		t.Fatalf("expected INTERNAL_PANIC envelope, got %s", rr.Body.String())
	}
}

func TestSelectStickyAccountEnforcesManualCapWithoutU0Fallback(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(&countingFakeExt{})

	pool := s.resolveAccountPool()
	u1 := 1
	pro := protocol.AccountPlanPro
	en := true
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		AuthUser: &u1,
		Plan:     &pro,
		Enabled:  &en,
	}); err != nil {
		t.Fatalf("Upsert acct-u1: %v", err)
	}
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("SwitchActive: %v", err)
	}
	maxConc := protocol.DefaultPoolMaxConcurrentPerAccount
	for i := 0; i < maxConc; i++ {
		if _, err := pool.SelectForWorker("slot-busy-"+string(rune('a'+i)), ""); err != nil {
			t.Fatalf("SelectForWorker %d: %v", i, err)
		}
	}

	// 5th concurrent slot must fail with ACCOUNT_AT_CAPACITY and NEVER silently fall back to /u/0.
	_, selErr := s.orchestrator().SelectStickyAccount("slot-overflow", nil, false)
	if selErr == nil || !strings.Contains(selErr.Error(), "ACCOUNT_AT_CAPACITY") {
		t.Fatalf("expected ACCOUNT_AT_CAPACITY error, got %v", selErr)
	}
}

type countingFakeExt struct {
	closeCalls atomic.Int32
}

func (f *countingFakeExt) Status() extbridge.Status {
	return verifiedDefaultStatus("")
}

func (f *countingFakeExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.close" {
		f.closeCalls.Add(1)
	}
	return json.RawMessage(`{"ok":true}`), ctx.Err()
}

func TestVerifyCloudDriftRespectsCanceledContext(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	fake := &countingFakeExt{}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	preRec := &state.WebLLMSessionRecord{
		SessionID:   "default:agent1",
		AccountID:   "acct-u1",
		AuthUser:    1,
		HasAuthUser: true,
		Messages: []state.WebLLMDBMessage{
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "hello"},
		},
	}
	sel := webLLMAccountSelection{AccountID: "acct-u1", AuthUser: 1, HasAuthUser: true}

	// Ensure a canceled user turn never triggers a destructive worker.close during cloud-drift check.
	driftRes, _ := s.orchestrator().VerifyCloudDrift(canceledCtx, fake, s.direct.WebLLMDB(), "default:agent1", "default:agent1", t.TempDir(), preRec, sel, true, "")
	if driftRes.Rebuilding {
		t.Fatalf("expected Rebuilding=false on canceled ctx, got %+v", driftRes)
	}
	if got := fake.closeCalls.Load(); got != 0 {
		t.Fatalf("expected 0 worker.close calls on canceled ctx, got %d", got)
	}
}

func TestValidateChromeProfileIDRejectsUnsafeAndReservedNames(t *testing.T) {
	for _, bad := range []string{"", "a", "default", "Default", "../escape", "pro 1", "pro/1", "-leading"} {
		if _, err := validateChromeProfileID(bad); err == nil {
			t.Fatalf("expected validateChromeProfileID(%q) to fail", bad)
		}
	}
	for _, good := range []string{"pro-1", "pro_2", "WorkAccount01"} {
		got, err := validateChromeProfileID(good)
		if err != nil || got != good {
			t.Fatalf("expected validateChromeProfileID(%q) to succeed, got %q err=%v", good, got, err)
		}
	}
}

type multiProfileFakeExt struct {
	probedProfiles []string
}

func (f *multiProfileFakeExt) Status() extbridge.Status {
	return extbridge.Status{
		Connected: true,
		Version:   "0.2.11",
		Profiles: []extbridge.ConnectedProfile{
			{ProfileID: "pro-1", Primary: true},
			{ProfileID: "pro-2"},
		},
	}
}

func (f *multiProfileFakeExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	m, _ := params.(map[string]any)
	pid, _ := m["profileId"].(string)
	switch method {
	case "accounts.scan":
		email := "pro1@example.com"
		if pid == "pro-2" {
			email = "pro2@example.com"
		}
		resp := map[string]any{
			"scannedCount":  1,
			"stoppedReason": "completed",
			"accounts": []map[string]any{
				{
					"profileId": pid,
					"authUser":  0,
					"signedIn":  true,
					"email":     email,
					"plan":      "pro",
					"isNeon":    true,
				},
			},
		}
		b, _ := json.Marshal(resp)
		return b, nil
	case "accounts.probe":
		f.probedProfiles = append(f.probedProfiles, pid)
		b, _ := json.Marshal(map[string]any{
			"profileId": pid,
			"authUser":  0,
			"signedIn":  true,
			"plan":      "pro",
			"isNeon":    true,
		})
		return b, nil
	default:
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func TestPassiveDiscoveryUsesConnectedProfileAndPreservesExistingBindings(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(&multiProfileFakeExt{})
	if isProfileConnected(s.resolveAccountExtBridge(), "") || isProfileConnected(s.resolveAccountExtBridge(), "default") {
		t.Fatal("named profiles do not imply a live default connection")
	}
	pool := s.resolveAccountPool()
	discover := func(pid string, payload string) {
		s.handleExtBridgeEvent(extbridge.EventRecord{Event: "account.discovered", ProfileID: pid, Payload: json.RawMessage(payload)})
	}
	const first = `{"profileId":"default","authUser":0,"email":"one@example.com","signedIn":true,"plan":"pro","isNeon":true}`
	discover("pro-1", first)
	discover("pro-2", first)
	discover("pro-2", `{"authUser":0,"email":"two@example.com","signedIn":true}`)
	discover("pro-1", `{"authUser":0,"email":"one@example.com","signedIn":true,"isNeon":false}`)
	one, ok := pool.Get("acct-pro-1")
	two, ok2 := pool.Get("acct-pro-2")
	if !ok || !ok2 || one.ProfileID != "pro-1" || two.ProfileID != "pro-2" || !one.IsNeon || two.Email != "two@example.com" {
		t.Fatalf("incorrect discovered accounts: %+v %+v", one, two)
	}
	pool.MarkCooldown(one.ID, "human verification", 30)
	discover("pro-1", first)
	if after, _ := pool.Get(one.ID); after.Status != protocol.AccountStatusCooldown {
		t.Fatal("passive tab discovery cleared cooldown")
	}
}

func TestMultiProfileScanAndProbeRoutePerProfile(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	fake := &multiProfileFakeExt{}
	s.setAccountExtBridgeForTest(fake)

	// 1. Scan all connected profiles -> imports both /u/0 accounts under pro-1 and pro-2.
	rrScan := httptest.NewRecorder()
	reqScan := httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/scan", strings.NewReader(`{"maxSlot":2}`))
	s.handleAccountPoolScan(rrScan, reqScan)
	if rrScan.Code != http.StatusOK {
		t.Fatalf("scan status=%d body=%s", rrScan.Code, rrScan.Body.String())
	}

	a1, ok1 := s.resolveAccountPool().Get("acct-pro-1")
	a2, ok2 := s.resolveAccountPool().Get("acct-pro-2")
	if !ok1 || !ok2 || a1.ProfileID != "pro-1" || a1.AuthUser != 0 || a2.ProfileID != "pro-2" || a2.AuthUser != 0 {
		t.Fatalf("expected acct-pro-1 and acct-pro-2 at /u/0, got a1=%+v(ok=%v) a2=%+v(ok=%v)", a1, ok1, a2, ok2)
	}

	// 2. Probe both isolated accounts -> each probe must route strictly to its own profileId.
	rrProbe := httptest.NewRecorder()
	reqProbe := httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/probe", strings.NewReader(`{"ids":["acct-pro-1","acct-pro-2"]}`))
	s.handleAccountPoolProbe(rrProbe, reqProbe)
	if rrProbe.Code != http.StatusOK {
		t.Fatalf("probe status=%d body=%s", rrProbe.Code, rrProbe.Body.String())
	}
	if len(fake.probedProfiles) != 2 {
		t.Fatalf("expected 2 profile-targeted probes, got %v", fake.probedProfiles)
	}
	seen := map[string]bool{}
	for _, p := range fake.probedProfiles {
		seen[p] = true
	}
	if !seen["pro-1"] || !seen["pro-2"] {
		t.Fatalf("expected probes for both pro-1 and pro-2, got %v", fake.probedProfiles)
	}
}

func TestDiscoverAndLaunchExistingChromeProfile(t *testing.T) {
	fakeUserData := t.TempDir()
	for _, dir := range []string{"Default", "Profile 1", "Profile 10", "Profile 2"} {
		if err := os.MkdirAll(filepath.Join(fakeUserData, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	localState := `{
		"profile": {
			"info_cache": {
				"Default": {"name": "Main", "user_name": "main.user@example.com", "is_ephemeral": false},
				"Profile 10": {"name": "Work Ten", "user_name": "ten@example.com", "is_ephemeral": false},
				"Profile 1": {"name": "Pro One", "user_name": "pro1@example.com", "is_ephemeral": false},
				"Profile 2": {"name": "Temp Guest", "user_name": "guest@example.com", "is_ephemeral": true},
				"Profile 99": {"name": "Deleted", "user_name": "gone@example.com", "is_ephemeral": false}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(fakeUserData, "Local State"), []byte(localState), 0o600); err != nil {
		t.Fatalf("write Local State: %v", err)
	}

	origUserDataFn := localChromeUserDataDirFunc
	origLaunchFn := launchChromeProcessFunc
	t.Cleanup(func() {
		localChromeUserDataDirFunc = origUserDataFn
		launchChromeProcessFunc = origLaunchFn
	})
	localChromeUserDataDirFunc = func() string { return fakeUserData }

	var capturedArgs []string
	launchChromeProcessFunc = func(_ string, args []string) (int, error) {
		capturedArgs = append([]string(nil), args...)
		return 4242, nil
	}

	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	// Enable email masking and verify discovered profiles sort naturally (Default, Profile 1, Profile 10)
	// while skipping ephemeral and missing directories.
	mask := true
	_, _ = s.resolveAccountPool().UpdatePolicy(protocol.AccountPolicyUpdateRequest{MaskEmails: &mask})
	profs := s.collectChromeProfiles()
	if len(profs) != 3 {
		t.Fatalf("expected 3 discovered existing Chrome profiles, got %d: %+v", len(profs), profs)
	}
	if profs[0].ChromeProfileDir != "Default" || profs[1].ChromeProfileDir != "Profile 1" || profs[2].ChromeProfileDir != "Profile 10" {
		t.Fatalf("expected natural order [Default, Profile 1, Profile 10], got [%s, %s, %s]",
			profs[0].ChromeProfileDir, profs[1].ChromeProfileDir, profs[2].ChromeProfileDir)
	}
	if strings.Contains(profs[1].EmailHint, "pro1@example.com") {
		t.Fatalf("expected EmailHint to be masked when MaskEmails=true, got %q", profs[1].EmailHint)
	}

	// Launch existing Profile 1 -> must pass --profile-directory=Profile 1 + ?wla_profile=chrome-profile-1 and NO --user-data-dir.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/profiles/launch", strings.NewReader(`{"chromeProfileDir":"Profile 1"}`))
	s.handleAccountPoolLaunchProfile(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("launch existing status=%d body=%s", rr.Code, rr.Body.String())
	}
	joined := strings.Join(capturedArgs, " ")
	if !strings.Contains(joined, "--profile-directory=Profile 1") || !strings.Contains(joined, "wla_profile=chrome-profile-1") {
		t.Fatalf("unexpected Chrome launch args: %v", capturedArgs)
	}
	if strings.Contains(joined, "--user-data-dir") || strings.Contains(joined, "--remote-debugging-port") {
		t.Fatalf("existing profile launch must NOT pass --user-data-dir or CDP flags: %v", capturedArgs)
	}

	// Path traversal / nonexistent chromeProfileDir must be rejected with 400.
	rrBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/profiles/launch", strings.NewReader(`{"chromeProfileDir":"../escape"}`))
	s.handleAccountPoolLaunchProfile(rrBad, reqBad)
	if rrBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal chromeProfileDir, got %d body=%s", rrBad.Code, rrBad.Body.String())
	}
}

func TestDiscoverLocalChromeProfilesDetectsInstalledExtensionAndSortsReadyFirst(t *testing.T) {
	fakeUserData := t.TempDir()
	fakeExtDir := t.TempDir()
	for _, dir := range []string{"Default", "Profile 1", "Profile 2"} {
		if err := os.MkdirAll(filepath.Join(fakeUserData, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	localState := `{
		"profile": {
			"info_cache": {
				"Default": {"name": "Main", "user_name": "main@example.com", "is_ephemeral": false},
				"Profile 1": {"name": "Pro One", "user_name": "pro1@example.com", "is_ephemeral": false},
				"Profile 2": {"name": "Disabled Ext", "user_name": "pro2@example.com", "is_ephemeral": false}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(fakeUserData, "Local State"), []byte(localState), 0o600); err != nil {
		t.Fatalf("write Local State: %v", err)
	}

	extID := computeChromeUnpackedExtID(fakeExtDir)
	secPrefsEnabled, _ := json.Marshal(map[string]any{
		"extensions": map[string]any{
			"settings": map[string]any{
				extID: map[string]any{
					"path":            fakeExtDir,
					"disable_reasons": []any{},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(fakeUserData, "Profile 1", "Secure Preferences"), secPrefsEnabled, 0o600); err != nil {
		t.Fatalf("write Profile 1 Secure Preferences: %v", err)
	}

	// Profile 2 has the extension disabled -> must NOT be marked ExtensionInstalled.
	secPrefsDisabled, _ := json.Marshal(map[string]any{
		"extensions": map[string]any{
			"settings": map[string]any{
				extID: map[string]any{
					"path":            fakeExtDir,
					"disable_reasons": []any{1},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(fakeUserData, "Profile 2", "Secure Preferences"), secPrefsDisabled, 0o600); err != nil {
		t.Fatalf("write Profile 2 Secure Preferences: %v", err)
	}

	// Default has an unrelated foreign extension -> must NOT be marked ExtensionInstalled.
	secPrefsForeign, _ := json.Marshal(map[string]any{
		"extensions": map[string]any{
			"settings": map[string]any{
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": map[string]any{
					"path":            filepath.Join(t.TempDir(), "other-ext"),
					"disable_reasons": []any{},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(fakeUserData, "Default", "Secure Preferences"), secPrefsForeign, 0o600); err != nil {
		t.Fatalf("write Default Secure Preferences: %v", err)
	}

	origUserDataFn := localChromeUserDataDirFunc
	origExtDirFn := resolveExtensionDirFunc
	t.Cleanup(func() {
		localChromeUserDataDirFunc = origUserDataFn
		resolveExtensionDirFunc = origExtDirFn
	})
	localChromeUserDataDirFunc = func() string { return fakeUserData }
	resolveExtensionDirFunc = func() string { return fakeExtDir }

	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	profs := s.collectChromeProfiles()
	if len(profs) != 3 {
		t.Fatalf("expected 3 profiles, got %d", len(profs))
	}
	// Profile 1 (extension installed) must sort first ahead of Default and Profile 2.
	if profs[0].ChromeProfileDir != "Profile 1" || !profs[0].ExtensionInstalled || profs[0].InstalledExtensionID != extID {
		t.Fatalf("expected Profile 1 first with ExtensionInstalled=true id=%s, got %+v", extID, profs[0])
	}
	if profs[1].ChromeProfileDir != "Default" || profs[1].ExtensionInstalled {
		t.Fatalf("expected Default second with ExtensionInstalled=false, got %+v", profs[1])
	}
	if profs[2].ChromeProfileDir != "Profile 2" || profs[2].ExtensionInstalled {
		t.Fatalf("expected Profile 2 third with ExtensionInstalled=false (disabled), got %+v", profs[2])
	}
}

type wakeableFakeExt struct {
	connected atomic.Bool
}

func (f *wakeableFakeExt) Status() extbridge.Status {
	if !f.connected.Load() {
		return extbridge.Status{Connected: false}
	}
	return extbridge.Status{
		Connected: true,
		Version:   "0.2.11",
		Profiles: []extbridge.ConnectedProfile{
			{ProfileID: "chrome-profile-1", Primary: true},
		},
	}
}

func (f *wakeableFakeExt) Call(_ context.Context, _ string, _ any) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}

func TestEnsureProfileConnectedAutoWakesClosedChromeProfile(t *testing.T) {
	fakeUserData := t.TempDir()
	fakeExtDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fakeUserData, "Profile 1"), 0o755); err != nil {
		t.Fatalf("mkdir Profile 1: %v", err)
	}
	localState := `{"profile":{"info_cache":{"Profile 1":{"name":"Pro One","user_name":"pro1@example.com","is_ephemeral":false}}}}`
	if err := os.WriteFile(filepath.Join(fakeUserData, "Local State"), []byte(localState), 0o600); err != nil {
		t.Fatalf("write Local State: %v", err)
	}
	extID := computeChromeUnpackedExtID(fakeExtDir)
	secPrefs, _ := json.Marshal(map[string]any{
		"extensions": map[string]any{
			"settings": map[string]any{
				extID: map[string]any{"path": fakeExtDir, "disable_reasons": []any{}},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(fakeUserData, "Profile 1", "Secure Preferences"), secPrefs, 0o600); err != nil {
		t.Fatalf("write Secure Preferences: %v", err)
	}

	origUserDataFn := localChromeUserDataDirFunc
	origExtDirFn := resolveExtensionDirFunc
	origLaunchFn := launchChromeProcessFunc
	origTimeout := profileWakeTimeout
	origPoll := profileWakePollInterval
	origAllowMock := allowAutoWakeOnMockForTest
	t.Cleanup(func() {
		localChromeUserDataDirFunc = origUserDataFn
		resolveExtensionDirFunc = origExtDirFn
		launchChromeProcessFunc = origLaunchFn
		profileWakeTimeout = origTimeout
		profileWakePollInterval = origPoll
		allowAutoWakeOnMockForTest = origAllowMock
		profileWakeMu.Lock()
		delete(profileWakeLastAt, "chrome-profile-1")
		profileWakeMu.Unlock()
	})
	localChromeUserDataDirFunc = func() string { return fakeUserData }
	resolveExtensionDirFunc = func() string { return fakeExtDir }
	profileWakeTimeout = 2 * time.Second
	profileWakePollInterval = 15 * time.Millisecond
	allowAutoWakeOnMockForTest = true

	fakeExt := &wakeableFakeExt{}
	var launchedArgs []string
	launchChromeProcessFunc = func(_ string, args []string) (int, error) {
		launchedArgs = append([]string(nil), args...)
		go func() {
			time.Sleep(40 * time.Millisecond)
			fakeExt.connected.Store(true)
		}()
		return 9999, nil
	}

	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(fakeExt)

	pid, user, pro := "chrome-profile-1", 0, "pro"
	if _, err := s.resolveAccountPool().Upsert(protocol.AccountUpsertRequest{ID: "acct-quiet", ProfileID: &pid, AuthUser: &user, Plan: &pro}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		handler http.HandlerFunc
		body    string
	}{
		{s.handleAccountPoolProbe, `{"accountId":"acct-quiet"}`},
		{s.handleAccountPoolOpen, `{"accountId":"acct-quiet","focused":false}`},
	} {
		rr := httptest.NewRecorder()
		tc.handler(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)))
		if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "EXT_NOT_CONNECTED") || len(launchedArgs) != 0 {
			t.Fatal("offline profile must stay closed", launchedArgs, rr.Body.String())
		}
	}
	if ok := s.ensureProfileConnected(context.Background(), "chrome-profile-1"); !ok {
		t.Fatalf("expected ensureProfileConnected to auto-wake chrome-profile-1")
	}
	joinedWake := strings.Join(launchedArgs, " ")
	if !strings.Contains(joinedWake, "--profile-directory=Profile 1") || !strings.Contains(joinedWake, "--no-startup-window") || strings.Contains(joinedWake, "https://") {
		t.Fatalf("expected silent background --no-startup-window launch without foreground URL, got %v", launchedArgs)
	}

	// Explicit background launch-profile must also stay silent with --no-startup-window.
	launchedArgs = nil
	rrBg := httptest.NewRecorder()
	s.handleAccountPoolLaunchProfile(rrBg, httptest.NewRequest(http.MethodPost, "/api/accounts/webllm/profiles/launch", strings.NewReader(`{"chromeProfileDir":"Profile 1","background":true}`)))
	if rrBg.Code != http.StatusOK {
		t.Fatalf("background launch-profile failed: %d %s", rrBg.Code, rrBg.Body.String())
	}
	joinedBg := strings.Join(launchedArgs, " ")
	if !strings.Contains(joinedBg, "--profile-directory=Profile 1") || !strings.Contains(joinedBg, "--no-startup-window") || strings.Contains(joinedBg, "https://") {
		t.Fatalf("expected background launch-profile to pass --no-startup-window without foreground URL, got %v", launchedArgs)
	}
}

type asyncBridgeFakeExt struct {
	sent        atomic.Bool
	enteredPoll chan struct{}
	releasePoll chan struct{}
	closeCalls  atomic.Int32
	closedSlot  atomic.Value
}

func (f *asyncBridgeFakeExt) Status() extbridge.Status {
	return verifiedDefaultStatus("0.2.11")
}

func (f *asyncBridgeFakeExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "worker.uploadFile":
		return json.RawMessage(`{"uploaded":true,"polls":2}`), nil
	case "worker.open":
		return json.RawMessage(`{"ok":true,"tabId":77}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"isNeon":true,"isTaskMode":true,"mode":"GeminiNeon"}`), nil
	case "worker.send":
		f.sent.Store(true)
		return json.RawMessage(`{"ok":true,"uqCount":1,"convId":"conv-async-1"}`), nil
	case "worker.poll":
		if !f.sent.Load() {
			return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"msgText":"","allText":""}`), nil
		}
		select {
		case f.enteredPoll <- struct{}{}:
		default:
		}
		select {
		case <-f.releasePoll:
			return json.RawMessage(`{"state":"done","respCount":1,"uqCount":1,"respReady":true,"hasStop":false,"activeFetches":0,"msgText":"final async answer","allText":"final async answer","convId":"conv-async-1"}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case "worker.inspect":
		return json.RawMessage(`{"exists":true,"alive":true,"url":"https://gemini.google.com/u/1/app/conv-async-1","actualAuthUser":1,"chatId":"conv-async-1","userCount":1,"modelCount":1,"lastModelTail":"final async answer"}`), nil
	case "worker.close":
		f.closeCalls.Add(1)
		if m, ok := params.(map[string]any); ok {
			if sl, ok := m["slot"].(string); ok {
				f.closedSlot.Store(sl)
			}
		}
		return json.RawMessage(`{"closed":true}`), nil
	default:
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func TestBridgeRunAsyncJobsActiveWorkersAndEphemeral(t *testing.T) {
	origPoll := webLLMPollIntervalNS.Load()
	webLLMPollIntervalNS.Store(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(origPoll) })

	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	// Configure active Pro account at /u/1 so non-default room:actor binds acct-u1.
	pool := s.resolveAccountPool()
	u1 := 1
	pro := protocol.AccountPlanPro
	en := true
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{
		ID:       "acct-u1",
		AuthUser: &u1,
		Plan:     &pro,
		Enabled:  &en,
	}); err != nil {
		t.Fatalf("Upsert acct-u1: %v", err)
	}
	if _, err := pool.SwitchActive("acct-u1"); err != nil {
		t.Fatalf("SwitchActive: %v", err)
	}

	fake := &asyncBridgeFakeExt{
		enteredPoll: make(chan struct{}, 4),
		releasePoll: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(fake.releasePoll) })
	defer release()
	s.setAccountExtBridgeForTest(fake)

	wsDir := t.TempDir()
	attachment := filepath.Join(wsDir, "sample.txt")
	if err := os.WriteFile(attachment, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"room":        "music-a",
		"attachments": []string{attachment},
		"actor":       "daw-researcher",
		"root":        wsDir,
		"prompt":      "summarize studio setup",
		"budgetMs":    30000,
		"async":       true,
		"ephemeral":   true,
		"readOnly":    true,
	})
	rrStart := httptest.NewRecorder()
	reqStart := httptest.NewRequest(http.MethodPost, "/api/bridge/run", strings.NewReader(string(body)))
	s.handleWGRun(rrStart, reqStart)
	if rrStart.Code != http.StatusAccepted {
		t.Fatalf("expected HTTP 202 Accepted for async run, got %d body=%s", rrStart.Code, rrStart.Body.String())
	}
	// Queued initial async response must NOT emit misleading `"authUser":0` before account selection.
	if strings.Contains(rrStart.Body.String(), `"authUser":0`) {
		t.Fatalf("queued async start response must omit unset authUser instead of zero value: %s", rrStart.Body.String())
	}
	var startEnv struct {
		OK   bool              `json:"ok"`
		Data BridgeJobSnapshot `json:"data"`
	}
	if err := json.Unmarshal(rrStart.Body.Bytes(), &startEnv); err != nil || !startEnv.OK || startEnv.Data.ID == "" {
		t.Fatalf("unexpected async start envelope: err=%v body=%s", err, rrStart.Body.String())
	}
	jobID := startEnv.Data.ID
	if startEnv.Data.AttachmentConfirmed {
		t.Fatal("queued job confirmed an upload before dispatch")
	}
	if !startEnv.Data.Ephemeral || !startEnv.Data.ReadOnly || !strings.HasPrefix(startEnv.Data.Actor, "daw-researcher-eph-") {
		t.Fatalf("expected isolated ephemeral readOnly actor, got %+v", startEnv.Data)
	}

	// Wait until worker reaches worker.poll so we can observe live /api/workers and /api/bridge/jobs/logs.
	select {
	case <-fake.enteredPoll:
	case <-time.After(30 * time.Second):
		job, _ := s.jobs.Get(jobID, false)
		t.Fatalf("worker.poll not reached: status=%s phase=%s error=%s", job.Status, job.Phase, job.Error)
	}

	rrPS := httptest.NewRecorder()
	s.handleWorkersList(rrPS, httptest.NewRequest(http.MethodGet, "/api/workers", nil))
	if rrPS.Code != http.StatusOK {
		t.Fatalf("handleWorkersList status=%d body=%s", rrPS.Code, rrPS.Body.String())
	}
	var psEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Count   int                `json:"count"`
			Workers []ActiveWorkerInfo `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrPS.Body.Bytes(), &psEnv); err != nil || psEnv.Data.Count != 1 {
		t.Fatalf("expected 1 active worker in /api/workers, got err=%v body=%s", err, rrPS.Body.String())
	}
	w0 := psEnv.Data.Workers[0]
	if w0.AccountID != "acct-u1" || w0.AuthUser == nil || *w0.AuthUser != 1 || w0.JobID != jobID || w0.Phase != "waiting_webllm" {
		t.Fatalf("unexpected active worker telemetry: %+v", w0)
	}

	// Verify /api/bridge/jobs/logs returns phase progression logs while running.
	rrLogs := httptest.NewRecorder()
	s.handleBridgeJobLogs(rrLogs, httptest.NewRequest(http.MethodGet, "/api/bridge/jobs/logs?id="+jobID+"&since=0", nil))
	if rrLogs.Code != http.StatusOK || !strings.Contains(rrLogs.Body.String(), "waiting_webllm") {
		t.Fatalf("expected waiting_webllm in job logs, status=%d body=%s", rrLogs.Code, rrLogs.Body.String())
	}

	// Release worker.poll and wait for completion.
	release()
	s.turnWG.Wait()
	var finalSnap BridgeJobSnapshot
	jobRequest(t, s, "status?id="+jobID, http.StatusOK, &finalSnap)
	if finalSnap.Status != "completed" || finalSnap.Result == nil || finalSnap.Result.Summary != "final async answer" {
		t.Fatalf("expected completed job with summary, got %+v", finalSnap)
	}
	if !finalSnap.AttachmentConfirmed {
		t.Fatal("job status lost the initial upload receipt after generation")
	}
	if finalSnap.AccountID != "acct-u1" || finalSnap.AuthUser == nil || *finalSnap.AuthUser != 1 {
		t.Fatalf("expected job account acct-u1 / u/1, got %+v", finalSnap)
	}
	// Ephemeral slot must be closed automatically on completion.
	if fake.closeCalls.Load() < 1 {
		t.Fatalf("expected worker.close to be called for ephemeral slot")
	}
	if got := len(s.workers.List()); got != 0 {
		t.Fatalf("expected 0 active workers after completion, got %d", got)
	}
}

func TestBridgeJobLightweightStatusFullStepAndSingleLineWorkerSummary(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	snap := s.jobs.Create("r", "a", "r:a", "ssh", "audit\ncode", false, true, "", "", nil)
	if snap.AuthUser != nil {
		t.Fatalf("expected nil AuthUser on queued job, got %v", *snap.AuthUser)
	}
	bigOut := strings.Repeat("0123456789", 100) // 1000 bytes
	s.jobs.AppendStep(snap.ID, protocol.DirectStep{
		Kind:      "shell",
		Op:        "sh",
		Command:   "echo line1\necho line2\n\techo line3",
		OK:        true,
		ElapsedMs: 55,
		Output:    bigOut,
	})

	// 1. Default status endpoint returns lightweight truncated preview + outputBytes.
	rrLight := httptest.NewRecorder()
	s.handleBridgeJobStatus(rrLight, httptest.NewRequest(http.MethodGet, "/api/bridge/jobs/status?id="+snap.ID, nil))
	if rrLight.Code != http.StatusOK {
		t.Fatalf("light status=%d body=%s", rrLight.Code, rrLight.Body.String())
	}
	var lightEnv struct {
		Data BridgeJobSnapshot `json:"data"`
	}
	if err := json.Unmarshal(rrLight.Body.Bytes(), &lightEnv); err != nil {
		t.Fatalf("unmarshal light: %v", err)
	}
	if len(lightEnv.Data.Steps) != 1 || !lightEnv.Data.Steps[0].OutputTruncated || lightEnv.Data.Steps[0].OutputBytes != 1000 || len(lightEnv.Data.Steps[0].Output) >= 300 {
		t.Fatalf("expected truncated preview in lightweight status, got %+v", lightEnv.Data.Steps)
	}

	// 2. full=1 returns full untruncated output.
	rrFull := httptest.NewRecorder()
	s.handleBridgeJobStatus(rrFull, httptest.NewRequest(http.MethodGet, "/api/bridge/jobs/status?id="+snap.ID+"&full=1", nil))
	var fullEnv struct {
		Data BridgeJobSnapshot `json:"data"`
	}
	_ = json.Unmarshal(rrFull.Body.Bytes(), &fullEnv)
	if len(fullEnv.Data.Steps) != 1 || fullEnv.Data.Steps[0].Output != bigOut || fullEnv.Data.Steps[0].OutputTruncated {
		t.Fatalf("expected full output with full=1, got truncated=%v len=%d", fullEnv.Data.Steps[0].OutputTruncated, len(fullEnv.Data.Steps[0].Output))
	}

	// 3. Dedicated step endpoint returns full single step output.
	rrStep := httptest.NewRecorder()
	s.handleBridgeJobStep(rrStep, httptest.NewRequest(http.MethodGet, "/api/bridge/jobs/step?id="+snap.ID+"&index=0", nil))
	if rrStep.Code != http.StatusOK || !strings.Contains(rrStep.Body.String(), bigOut) {
		t.Fatalf("expected full step output from /api/bridge/jobs/step, status=%d len=%d", rrStep.Code, rrStep.Body.Len())
	}

	// 4. Active worker RecordStep flattens multi-line commands to a single line.
	wid := s.workers.Register(ActiveWorkerInfo{Kind: "bridge", SessionKey: "r:a", Room: "r", Actor: "a", Slot: "r:a"})
	s.workers.RecordStep(wid, formatStepLogSummary(protocol.DirectStep{
		Kind:    "shell",
		Op:      "sh",
		Command: "nl -ba foo.py\n| sed -n '1,10p'",
		OK:      true,
	}))
	list := s.workers.List()
	if len(list) != 1 || strings.ContainsAny(list[0].LastStep, "\r\n") {
		t.Fatalf("expected single-line flattened LastStep, got %q", list[0].LastStep)
	}
}

func TestExplicitAccountIDAndCleanSandboxBootstrapIsolation(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(&countingFakeExt{})

	pool := s.resolveAccountPool()
	u1, u2 := 1, 2
	pro := protocol.AccountPlanPro
	en := true
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", AuthUser: &u1, Plan: &pro, Enabled: &en})
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u2", AuthUser: &u2, Plan: &pro, Enabled: &en})
	_ = pool.Delete("acct-u0")
	_, _ = pool.SwitchActive("acct-u1")

	// Explicit --account acct-u2 must route to acct-u2 even while acct-u1 is active in manual strategy.
	sel, selErr := s.orchestrator().SelectStickyAccountWithPreference("blind:judge", nil, false, "acct-u2")
	if selErr != nil || sel.AccountID != "acct-u2" || sel.AuthUser != 2 {
		t.Fatalf("expected explicit routing to acct-u2 (u/2), got %+v err=%v", sel, selErr)
	}

	// Sandbox/clean mode must NOT inject local AGENTS.md / webllm-bridge / host CWD into bootstrapPrompt.
	tc := &directWebLLMTurnCtx{
		room:  "blind",
		actor: "judge",
		mode:  "sandbox",
		clean: true,
	}
	s.buildDirectWebLLMBootstrap(context.Background(), tc, nil, protocol.DirectSession{Room: "blind", Actor: "judge", Mode: "sandbox"}, "Evaluate this audio clip.")
	if tc.bootstrapPrompt != "Evaluate this audio clip." || len(tc.injectedSources) != 0 {
		t.Fatalf("expected clean sandbox prompt without local bridge injection, got len=%d sources=%v", len(tc.bootstrapPrompt), tc.injectedSources)
	}
}

func TestEmptyModeSwitcherDoesNotPoisonAccountWithNotNeonCooldown(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	pool := s.resolveAccountPool()
	u1 := 1
	pro := protocol.AccountPlanPro
	en := true
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", AuthUser: &u1, Plan: &pro, Enabled: &en})
	pool.RecordSuccess("acct-u1")

	// Transient empty-mode error must NOT flip isNeon=false or put acct-u1 into 30m cooldown.
	s.reportWebLLMAccountOutcome("slot-1", "acct-u1", errors.New("NOT_NEON_TASK_MODE: worker.send: NOT_NEON_MODEL: refused send: model is not Neon (mode=)"))
	s.reportWebLLMAccountOutcome("slot-1", "acct-u1", errors.New("NOT_NEON_TASK_MODE: refused to send (code=NOT_NEON_TASK_MODE mode=)"))
	a, ok := pool.Get("acct-u1")
	if !ok || !a.IsNeon || a.Status == protocol.AccountStatusCooldown {
		t.Fatalf("empty mode= error must not poison confirmed Neon account, got %+v", a)
	}

	// Cross-profile probe mismatch must NOT clobber acct-u1's email or profileId.
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", Email: "dr@example.com"})
	_, _, mmErr := pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID: "acct-u1", ProfileID: "chrome-profile-1", AuthUser: 1,
		Email: "other@example.com", SignedIn: true, Plan: protocol.AccountPlanPro, IsNeon: false,
	}, true)
	if mmErr == nil {
		t.Fatalf("expected ACCOUNT_EMAIL_MISMATCH on cross-profile clobber probe")
	}
	aKeep, _ := pool.Get("acct-u1")
	if aKeep.Email != "dr@example.com" || aKeep.ProfileID != "" || aKeep.IsNeon || aKeep.Status != protocol.AccountStatusNeedsLogin {
		t.Fatalf("cross-profile probe corrupted acct-u1: %+v", aKeep)
	}
	if _, _, err := pool.ApplyProbeResult(protocol.AccountProbeResult{
		AccountID: "acct-u1", AuthUser: 1, ActualAuthUser: &u1, Email: aKeep.Email, SignedIn: true, IsNeon: true, Layout: "textbox",
	}, false); err != nil {
		t.Fatal(err)
	}

	// Genuine non-Neon mode (e.g. mode=Pro) must still mark not-Neon + cooldown, and ClearCooldown must recover it.
	s.reportWebLLMAccountOutcome("slot-1", "acct-u1", errors.New("NOT_NEON_MODEL: refused send: model is not Neon (mode=Pro)"))
	a2, _ := pool.Get("acct-u1")
	if a2.IsNeon || a2.Status != protocol.AccountStatusCooldown {
		t.Fatalf("explicit non-Neon mode=Pro should trigger cooldown + isNeon=false, got %+v", a2)
	}
	cleared, cErr := pool.ClearCooldown("acct-u1", true)
	if cErr != nil || cleared != 1 {
		t.Fatalf("ClearCooldown failed: cleared=%d err=%v", cleared, cErr)
	}
	a3, _ := pool.Get("acct-u1")
	if !a3.IsNeon || a3.Status != protocol.AccountStatusReady || a3.CooldownUntil != "" {
		t.Fatalf("expected acct-u1 fully recovered after ClearCooldown, got %+v", a3)
	}
}

func TestSessionPruneAndIdleTabCloseProtectsPinnedAndActive(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	// Seed two sessions: one unpinned cold session, one pinned session.
	_, _, g1, _, err := s.direct.PrepareAndBeginTurn("default", "cold-worker", state.DirectTurnPrepareOptions{
		Backend: protocol.BackendWebLLM, Title: "cold", CWD: t.TempDir(), FallbackCWD: t.TempDir(), Mode: "ssh", UserText: "hi",
	})
	if err != nil {
		t.Fatalf("seed cold-worker: %v", err)
	}
	s.direct.FinishTurn("default", "cold-worker", g1, "done", nil, "", false, nil, false, "", 10, false, "")

	_, _, g2, _, err := s.direct.PrepareAndBeginTurn("default", "pinned-worker", state.DirectTurnPrepareOptions{
		Backend: protocol.BackendWebLLM, Title: "pinned", CWD: t.TempDir(), FallbackCWD: t.TempDir(), Mode: "ssh", UserText: "hi",
	})
	if err != nil {
		t.Fatalf("seed pinned-worker: %v", err)
	}
	s.direct.FinishTurn("default", "pinned-worker", g2, "done", nil, "", false, nil, false, "", 10, false, "")
	_, _ = s.direct.SetPinned("default", "pinned-worker", true)

	// Prune with all=true (without includePinned) must archive cold-worker and keep pinned-worker.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/direct/prune", strings.NewReader(`{"all":true}`))
	s.handleDirectPrune(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("prune status=%d body=%s", rr.Code, rr.Body.String())
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			ArchivedCount     int      `json:"archivedCount"`
			ArchivedSessions  []string `json:"archivedSessions"`
			SkippedPinned     int      `json:"skippedPinned"`
			RemainingSessions int      `json:"remainingSessions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode prune response: %v", err)
	}
	if !env.OK || env.Data.ArchivedCount != 1 || env.Data.SkippedPinned != 1 || env.Data.RemainingSessions != 1 {
		t.Fatalf("unexpected prune result: %+v", env.Data)
	}
	if len(env.Data.ArchivedSessions) != 1 || env.Data.ArchivedSessions[0] != "default:cold-worker" {
		t.Fatalf("expected default:cold-worker archived, got %v", env.Data.ArchivedSessions)
	}
}

func TestAccountConcurrencyGuardAndJobStepRangesAndHistoryLimit(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.Shutdown(context.Background())

	pool := s.resolveAccountPool()
	u1, u2 := 1, 0
	pro := protocol.AccountPlanPro
	en := true
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", AuthUser: &u1, Plan: &pro, Enabled: &en})
	_, _ = pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u2", AuthUser: &u2, Plan: &pro, Enabled: &en})
	_ = pool.Delete("acct-u0")
	_, _ = pool.SwitchActive("acct-u1")

	// With maxConc=1, registering 1 active worker on acct-u1 must hit ACCOUNT_BUSY suggesting acct-u2.
	concOne := 1
	_, _ = pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{MaxConcurrentPerAccount: &concOne})
	wid := s.workers.Register(ActiveWorkerInfo{
		Kind: "bridge_async", JobID: "job-busy-1", SessionKey: "default:w-6",
		Room: "default", Actor: "w-6", Slot: "default:w-6", AccountID: "acct-u1",
	})
	defer s.workers.Unregister(wid)

	msg := s.checkAccountConcurrencyConflict("", "default", "w-7")
	if !strings.Contains(msg, "acct-u1") || !strings.Contains(msg, "--account acct-u2") || !strings.Contains(msg, "--allow-concurrent") {
		t.Fatalf("expected actionable ACCOUNT_BUSY conflict pointing to acct-u2, got %q", msg)
	}
	// Targeting idle acct-u2 must NOT conflict.
	if msg2 := s.checkAccountConcurrencyConflict("acct-u2", "default", "w-7"); msg2 != "" {
		t.Fatalf("expected no conflict on idle acct-u2, got %q", msg2)
	}

	// With maxConc=4 + least_busy across 2 accounts, up to 8 concurrent workers (4 per account)
	// must pass without conflict, and the 9th must report ACCOUNT_BUSY.
	concFour := 4
	stratLB := protocol.PoolStrategyLeastBusy
	_, _ = pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &stratLB, MaxConcurrentPerAccount: &concFour})
	var extraWids []string
	for i := 0; i < 3; i++ {
		extraWids = append(extraWids, s.workers.Register(ActiveWorkerInfo{
			Kind: "bridge_async", SessionKey: fmt.Sprintf("default:u1-%d", i),
			Room: "default", Actor: fmt.Sprintf("u1-%d", i), Slot: fmt.Sprintf("default:u1-%d", i), AccountID: "acct-u1",
		}))
	}
	for i := 0; i < 3; i++ {
		extraWids = append(extraWids, s.workers.Register(ActiveWorkerInfo{
			Kind: "bridge_async", SessionKey: fmt.Sprintf("default:u2-%d", i),
			Room: "default", Actor: fmt.Sprintf("u2-%d", i), Slot: fmt.Sprintf("default:u2-%d", i), AccountID: "acct-u2",
		}))
	}
	defer func() {
		for _, id := range extraWids {
			s.workers.Unregister(id)
		}
	}()
	// 4 on acct-u1 + 3 on acct-u2 = 7 active -> 8th worker must still be allowed.
	if msg8 := s.checkAccountConcurrencyConflict("", "default", "w-8"); msg8 != "" {
		t.Fatalf("expected 8th worker to be allowed under 4x2=8 capacity, got %q", msg8)
	}
	extraWids = append(extraWids, s.workers.Register(ActiveWorkerInfo{
		Kind: "bridge_async", SessionKey: "default:u2-3",
		Room: "default", Actor: "u2-3", Slot: "default:u2-3", AccountID: "acct-u2",
	}))
	// 4 on acct-u1 + 4 on acct-u2 = 8 active -> 9th worker must conflict.
	if msg9 := s.checkAccountConcurrencyConflict("", "default", "w-9"); msg9 == "" {
		t.Fatalf("expected 9th worker to hit ACCOUNT_BUSY when both accounts are at 4/4")
	}

	// Verify job step range query (1-2) and status --steps slice return full untruncated outputs.
	snap := s.jobs.Create("default", "worker-a", "default:worker-a", "ssh", "test", false, false, "", "", nil)
	bigOut := strings.Repeat("Z", 600)
	for i := 0; i < 4; i++ {
		s.jobs.AppendStep(snap.ID, protocol.DirectStep{
			Kind: "shell", Op: "sh", Command: "echo step", OK: true, Output: bigOut,
		})
	}
	rrStep := httptest.NewRecorder()
	s.handleBridgeJobStep(rrStep, httptest.NewRequest(http.MethodGet, "/api/bridge/jobs/step?id="+snap.ID+"&range=1-2", nil))
	if rrStep.Code != http.StatusOK || !strings.Contains(rrStep.Body.String(), bigOut) {
		t.Fatalf("expected full untruncated range 1-2, status=%d len=%d", rrStep.Code, rrStep.Body.Len())
	}

	// Verify /api/direct/history?limit=1 paginates to the last message.
	for i := 0; i < 3; i++ {
		_, _, g, _, _ := s.direct.PrepareAndBeginTurn("default", "hist-actor", state.DirectTurnPrepareOptions{
			Backend: protocol.BackendWebLLM, Title: "h", CWD: t.TempDir(), FallbackCWD: t.TempDir(), Mode: "ssh", UserText: "q",
		})
		s.direct.FinishTurn("default", "hist-actor", g, "ans", nil, "", false, nil, false, "", 1, false, "")
	}
	rrHist := httptest.NewRecorder()
	s.handleDirectHistory(rrHist, httptest.NewRequest(http.MethodGet, "/api/direct/history?room=default&actor=hist-actor&limit=2", nil))
	if rrHist.Code != http.StatusOK {
		t.Fatalf("history status=%d body=%s", rrHist.Code, rrHist.Body.String())
	}
	var histEnv struct {
		OK   bool                           `json:"ok"`
		Data protocol.DirectHistoryResponse `json:"data"`
	}
	_ = json.Unmarshal(rrHist.Body.Bytes(), &histEnv)
	if len(histEnv.Data.Messages) != 2 {
		t.Fatalf("expected limit=2 messages, got %d", len(histEnv.Data.Messages))
	}
}
