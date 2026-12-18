package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func verifiedDefaultStatus(version string) extbridge.Status {
	return extbridge.Status{Connected: true, Version: version, Profiles: []extbridge.ConnectedProfile{
		{ProfileID: "default", BuildVerified: true},
	}}
}

type accountProbeFixture struct {
	status extbridge.Status
	reply  string
}

func (f *accountProbeFixture) Status() extbridge.Status { return f.status }
func (f *accountProbeFixture) Call(_ context.Context, _ string, _ any) (json.RawMessage, error) {
	return json.RawMessage(f.reply), nil
}

func TestProbeMismatchInvalidatesRequestedAccount(t *testing.T) {
	dir := t.TempDir()
	old := localChromeUserDataDirFunc
	localChromeUserDataDirFunc = func() string { return dir }
	t.Cleanup(func() { localChromeUserDataDirFunc = old })
	s := &Server{accountPool: state.NewAccountPool(dir), paths: state.AppPaths{ConfigDir: dir}, jobs: newBridgeJobManager()}
	f := &accountProbeFixture{status: verifiedDefaultStatus("test")}
	s.setAccountExtBridgeForTest(f)
	probe := func(reply string) protocol.AccountProbeResponse {
		t.Helper()
		f.reply = reply
		w := httptest.NewRecorder()
		s.handleAccountPoolProbe(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"accountId":"acct-u0"}`)))
		var res struct{ Data protocol.AccountProbeResponse }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Data.Results) != 1 || len(res.Data.Snapshot.Accounts) != 1 {
			t.Fatalf("probe: %s", w.Body)
		}
		return res.Data
	}
	const good = `{"signedIn":true,"email":"one@example.com","isNeon":true,"layout":"textbox","actualAuthUser":0}`
	for _, tc := range []struct{ reply, code string }{
		{`{"email":"two@example.com","signedIn":true}`, "ACCOUNT_EMAIL_MISMATCH"},
		{`{"profileId":"other","accountId":"other"}`, "ACCOUNT_PROFILE_MISMATCH"},
		{`{"authUser":2,"actualAuthUser":0}`, "AUTH_USER_MISMATCH"},
		{`{"actualAuthUser":1}`, "AUTH_USER_MISMATCH"},
	} {
		if got := probe(good); got.Snapshot.Stats.Healthy != 1 || got.Results[0].Error != "" {
			t.Fatal(got)
		}
		got := probe(tc.reply)
		a := got.Snapshot.Accounts[0]
		if got.Results[0].Error != tc.code || a.LastError != tc.code || a.ID != "acct-u0" || a.Email != "one@example.com" || a.ProfileID != "" || a.AuthUser != 0 || a.VerifiedConcurrency != 0 || got.Snapshot.Stats.NeedsLogin != 1 {
			t.Fatalf("%s: %+v", tc.reply, got)
		}
		if _, _, err := s.reserveAccount("blocked", a.ID, 0); bridgeErrorCode(err) != "ACCOUNT_UNAVAILABLE" {
			t.Fatalf("%s: %v", tc.reply, err)
		}
	}
	if got := probe(good); got.Snapshot.Stats.Healthy != 1 {
		t.Fatal(got)
	}
	s.reportWebLLMAccountOutcome("running", "acct-u0", protocol.NewDomainError("DEADLINE_EXCEEDED", 408, false, "", "deadline", &extbridge.RPCError{Code: "AUTH_USER_MISMATCH"}))
	if a, _ := s.accountPool.Get("acct-u0"); a.BindingError != "AUTH_USER_MISMATCH" || a.IsNeon {
		t.Fatalf("worker mismatch left the account eligible: %+v", a)
	}
}

func TestScanInvalidatesOnlyObservedRegisteredSlots(t *testing.T) {
	dir := t.TempDir()
	old := localChromeUserDataDirFunc
	localChromeUserDataDirFunc = func() string { return dir }
	t.Cleanup(func() { localChromeUserDataDirFunc = old })
	for _, tc := range []struct {
		name, result, code string
	}{
		{"redirect", `{"authUser":1,"actualAuthUser":0,"error":"AUTH_USER_MISMATCH"}`, "AUTH_USER_MISMATCH"},
		{"duplicate", `{"authUser":1,"actualAuthUser":1,"error":"ACCOUNT_EMAIL_MISMATCH"}`, "ACCOUNT_EMAIL_MISMATCH"},
		{"signed out", `{"authUser":1,"error":"GEMINI_LOGIN_REQUIRED"}`, "GEMINI_LOGIN_REQUIRED"},
		{"timeout", `{"authUser":1,"error":"PROBE_NAVIGATION_TIMEOUT"}`, ""},
		{"not observed", `{"authUser":3,"error":"AUTH_USER_MISMATCH"}`, ""},
		{"older scan", `{"authUser":1,"error":"AUTH_USER_MISMATCH","checkedAt":"2025-01-01T00:00:00Z"}`, ""},
		{"older healthy scan", `{"authUser":1,"signedIn":true,"isNeon":true,"layout":"input-v2","email":"b@example.com","checkedAt":"2025-01-01T00:00:00Z"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			pool := state.NewAccountPool(root)
			s := &Server{accountPool: pool, paths: state.AppPaths{ConfigDir: root}, jobs: newBridgeJobManager()}
			f := &accountProbeFixture{status: verifiedDefaultStatus("test"), reply: `{"accounts":[` + tc.result + `]}`}
			s.setAccountExtBridgeForTest(f)
			var ids []string
			for i, email := range []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com"} {
				p := protocol.AccountProbeResult{AuthUser: i, Email: email, SignedIn: true, IsNeon: true, Layout: "textbox", Plan: "pro", CheckedAt: "2026-01-01T00:00:00Z"}
				if i == 3 {
					p.ProfileID, p.AuthUser = "other", 1
				}
				a, _, err := pool.ApplyProbeResult(p, true)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, a.ID)
			}
			for _, body := range []string{`{"profileId":"default","import":false}`, `{"profileId":"default","import":true}`} {
				w := httptest.NewRecorder()
				s.handleAccountPoolScan(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
				var reply struct{ Data protocol.AccountScanResponse }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Data.Added != 0 || reply.Data.Updated != 0 || len(reply.Data.Snapshot.Accounts) != len(ids) {
					t.Fatal(w.Body.String())
				}
				for i, id := range ids {
					a, ok := pool.Get(id)
					if !ok || (i == 1 && a.Email != "b@example.com") {
						t.Fatal(a)
					}
					if i == 1 && tc.code != "" && strings.Contains(body, "true") {
						if a.Status != protocol.AccountStatusNeedsLogin || a.LastError != tc.code || a.IsNeon || a.Layout != "" {
							t.Fatal(a)
						}
						if _, _, err := s.reserveAccount("blocked", id, 0); bridgeErrorCode(err) != "ACCOUNT_UNAVAILABLE" {
							t.Fatal(err)
						}
					} else if !a.IsNeon || a.Layout != "textbox" || a.BindingError != "" {
						t.Fatal(a)
					}
				}
			}
		})
	}
}

func TestReservationRequiresVerifiedProfileBuild(t *testing.T) {
	t.Setenv("WLA_TARGET_URL", "")
	s := openJobTestServer(t, t.TempDir())
	f := &accountProbeFixture{}
	s.setAccountExtBridgeForTest(f)
	p := s.resolveAccountPool()
	const id = "acct-u0"
	if _, _, err := p.ApplyProbeResult(protocol.AccountProbeResult{AccountID: id, SignedIn: true, IsNeon: true, Layout: "textbox", Plan: "pro"}, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status extbridge.Status
		code   string
	}{
		{extbridge.Status{Connected: true}, "EXT_NOT_CONNECTED"},
		{extbridge.Status{Profiles: verifiedDefaultStatus("").Profiles}, "EXT_NOT_CONNECTED"},
		{extbridge.Status{Connected: true, Profiles: []extbridge.ConnectedProfile{{ProfileID: "default"}, {ProfileID: "other", BuildVerified: true}}}, "EXT_PROFILE_NOT_CONNECTED"},
	} {
		f.status = tc.status
		w := httptest.NewRecorder()
		s.handleBridgeReady(w, httptest.NewRequest("GET", "/?accountId="+id, nil))
		if !strings.Contains(w.Body.String(), tc.code) {
			t.Fatal(w.Body.String())
		}
		for _, pref := range []string{"", id} {
			if _, _, err := s.reserveAccount("task", pref, 0); bridgeErrorCode(err) != tc.code {
				t.Fatalf("preferred=%q: %v", pref, err)
			}
		}
		if _, err := s.reserveURL("url", protocol.GeminiConvURL(0, "saved")); bridgeErrorCode(err) != tc.code {
			t.Fatalf("explicit URL: %v", err)
		}
		if _, _, err := s.reserveAccount("probe", id, 2); bridgeErrorCode(err) != tc.code {
			t.Fatalf("capacity probe: %v", err)
		}
		if p.Snapshot(true, "").Stats.ActiveWorkers != 0 {
			t.Fatal("failed reservation left a lease")
		}
	}
	strategy := protocol.PoolStrategyLeastBusy
	if _, err := p.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &strategy}); err != nil {
		t.Fatal(err)
	}
	other, _, err := p.ApplyProbeResult(protocol.AccountProbeResult{ProfileID: "other", SignedIn: true, IsNeon: true, Layout: "textbox"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.reserveAccount("eligible", "", 0); err != nil || got.ID != other.ID {
		t.Fatalf("expected verified profile, got %+v %v", got, err)
	}
	p.ReleaseWorker("eligible")
	if _, err := s.orchestrator().SelectStickyAccount("sticky", &state.WebLLMSessionRecord{AccountID: id}, true); bridgeErrorCode(err) != "EXT_PROFILE_NOT_CONNECTED" {
		t.Fatalf("sticky selection: %v", err)
	}
	if _, err := p.BatchAction([]string{id, other.ID}, "delete", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.orchestrator().SelectStickyAccount("empty", nil, false); bridgeErrorCode(err) != "NO_HEALTHY_ACCOUNT" {
		t.Fatalf("empty pool: %v", err)
	}
}

func TestPresetRejectsExplicitWorkerSlot(t *testing.T) {
	s := &Server{jobs: newBridgeJobManager()}
	w := httptest.NewRecorder()
	s.handleWGRun(w, httptest.NewRequest("POST", "/api/bridge/run", strings.NewReader(`{"preset":"review","prompt":"test","resumedFrom":"old","steer":true,"geminiUrl":"https://example.org/old"}`)))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "resumedFrom") || len(s.jobs.List("")) != 0 {
		t.Fatalf("unverified resume accepted: %d %s", w.Code, w.Body.String())
	}
	for _, preset := range []string{"review", "edit", "ask", "shell"} {
		for _, resumed := range []string{"", "client-supplied"} {
			w := httptest.NewRecorder()
			body := `{"preset":"` + preset + `","prompt":"test","slot":"old","resumedFrom":"` + resumed + `"}`
			s.handleWGRun(w, httptest.NewRequest("POST", "/api/bridge/run", strings.NewReader(body)))
			if w.Code != 400 || !strings.Contains(w.Body.String(), "INVALID_ARGS") || !strings.Contains(w.Body.String(), "slot") || len(s.jobs.List("")) != 0 {
				t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
			}
		}
		req := bridgeRunRequest{Preset: preset, ResumedFrom: "job-1", GeminiURL: protocol.GeminiConvURL(0, "saved"), Steer: true}
		if err := applyBridgeOptions(&req); err != nil || !req.Ephemeral || !req.Steer {
			t.Fatalf("resume %s: %+v %v", preset, req, err)
		}
	}
}
