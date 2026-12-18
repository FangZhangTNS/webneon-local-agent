package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func TestJournalFailureStaysUnknownAfterEviction(t *testing.T) {
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	req := bridgeRunRequest{RequestID: "failed-terminal", Async: true, Prompt: "test", Root: t.TempDir()}
	j, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || !created {
		t.Fatal(j, err)
	}
	db, err := sql.Open("sqlite", s.jobs.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail_terminal BEFORE INSERT ON bridge_job_events WHEN NEW.type='terminal' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	s.jobs.finish(j.ID, &shellbridge.RunResult{Summary: "reply"}, BridgeFailure{}, false)
	if _, err := db.Exec(`DROP TRIGGER fail_terminal`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		var snap BridgeJobSnapshot
		jobRequest(t, s, "status?requestId="+req.RequestID, 409, &snap)
		if snap.ID != j.ID || snap.Status != "unknown" || snap.ErrorCode != "JOB_STATE_UNKNOWN" || !snap.ReviewRequired || snap.CleanupStatus != "unknown" {
			t.Fatal(snap)
		}
		for _, status := range []string{"", "running", "unknown"} {
			rows, err := s.jobs.history(status)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.ID == j.ID {
					found = true
					if row.Status != "unknown" || !row.ReviewRequired {
						t.Fatal(status, row)
					}
				}
			}
			if found != (status != "running") {
				t.Fatalf("filter=%q found=%v", status, found)
			}
		}
		if page, err := s.jobs.events(j.ID, 0); err != nil || page.Status != "unknown" {
			t.Fatal(page, err)
		}
		if _, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "JOB_STATE_UNKNOWN" {
			t.Fatal(created, err)
		}
	}
	check()
	for range maxRetainedBridgeJobs {
		other := s.jobs.create(BridgeJobSnapshot{}, nil)
		s.jobs.finish(other.ID, nil, BridgeFailure{}, false)
	}
	if s.jobs.jobs[j.ID] != nil {
		t.Fatal("failed receipt was not evicted")
	}
	check()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	check()
}

type resumeProbe struct {
	status extbridge.Status
	opens  []map[string]any
}

func (p *resumeProbe) Status() extbridge.Status { return p.status }

func (p *resumeProbe) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.open" {
		p.opens = append(p.opens, params.(map[string]any))
	}
	return nil, &extbridge.RPCError{Code: "EXT_NOT_CONNECTED", Message: "fixture"}
}

func TestResumeKeepsBindingBeforeReservation(t *testing.T) {
	t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", "true")
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	profile, slot, plan, enabled := "other", 0, "pro", true
	a, err := s.resolveAccountPool().Upsert(protocol.AccountUpsertRequest{ID: "acct-other", ProfileID: &profile, AuthUser: &slot, Plan: &plan, Enabled: &enabled})
	if err != nil {
		t.Fatal(err)
	}
	parent := BridgeJobSnapshot{Room: "test", Actor: "agent", Preset: "review", Root: t.TempDir(), Ephemeral: true,
		AccountID: a.ID, ProfileID: profile, HasAuthUser: true, AuthUser: &slot, ConvID: "conv-original", DeadlineUnixMs: time.Now().Add(time.Minute).UnixMilli()}
	add := func(snap BridgeJobSnapshot) string {
		j := s.jobs.create(snap, nil)
		if snap.CleanupStatus != "" {
			s.jobs.mu.Lock()
			s.jobs.jobs[j.ID].snap.CleanupStatus = snap.CleanupStatus
			s.jobs.mu.Unlock()
		}
		s.jobs.finish(j.ID, nil, BridgeFailure{}, false)
		return j.ID
	}
	resume := func(id string, status int, code string) BridgeJobSnapshot {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleBridgeJobResume(w, httptest.NewRequest("POST", "/api/bridge/jobs/resume", strings.NewReader(`{"id":"`+id+`","prompt":"continue"}`)))
		s.turnWG.Wait()
		var env struct {
			Data  BridgeJobSnapshot
			Error protocol.APIError
		}
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Error.Code != code {
			t.Fatalf("resume %s: %d %s", id, w.Code, w.Body)
		}
		return env.Data
	}
	for _, mutate := range []func(*BridgeJobSnapshot){
		func(j *BridgeJobSnapshot) { j.AccountID = "" },
		func(j *BridgeJobSnapshot) { j.ProfileID = "" },
		func(j *BridgeJobSnapshot) { j.AuthUser = nil },
		func(j *BridgeJobSnapshot) { j.HasAuthUser = false },
		func(j *BridgeJobSnapshot) { j.ConvURL = protocol.GeminiConvURL(1, j.ConvID) },
		func(j *BridgeJobSnapshot) { j.ConvURL = protocol.GeminiConvURL(slot, "different") },
		func(j *BridgeJobSnapshot) { j.CleanupStatus = "unknown" },
	} {
		bad := parent
		mutate(&bad)
		resume(add(bad), 409, "JOB_REVIEW_REQUIRED")
	}
	changed := parent
	changed.ProfileID = "another"
	resume(add(changed), 409, "ACCOUNT_MISMATCH")
	probe := &resumeProbe{}
	s.setAccountExtBridgeForTest(probe)
	legacy := parent
	legacy.ConvID, legacy.ConvURL = "", "https://gemini.google.com/u/0/app/"+parent.ConvID
	first := resume(add(legacy), 202, "")
	check := func(j BridgeJobSnapshot) {
		t.Helper()
		if j.AccountID != a.ID || j.ProfileID != profile || !j.HasAuthUser || j.AuthUser == nil || *j.AuthUser != slot || j.ConvID != parent.ConvID || j.ConvURL != protocol.GeminiConvURL(slot, parent.ConvID) || j.DeadlineUnixMs != parent.DeadlineUnixMs {
			t.Fatal(j)
		}
	}
	check(first)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	failed, ok := s.jobs.Get(first.ID, false)
	if !ok || failed.Status != "failed" || failed.ErrorCode != "EXT_NOT_CONNECTED" {
		t.Fatal(failed)
	}
	check(failed)
	probe.status = verifiedDefaultStatus("test")
	probe.status.Profiles = append(probe.status.Profiles, extbridge.ConnectedProfile{ProfileID: profile, BuildVerified: true})
	s.setAccountExtBridgeForTest(probe)
	second := resume(first.ID, 202, "")
	check(second)
	if second.ResumedFrom != first.ID || len(probe.opens) != 1 || probe.opens[0]["profileId"] != profile || probe.opens[0]["url"] != first.ConvURL {
		t.Fatal(second, probe.opens)
	}
	ws, err := shellbridge.NewWorkspace(parent.Root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.orchestrator().RunManagedBridgeTurn(t.Context(), ManagedBridgeTurnOptions{Room: parent.Room, Actor: parent.Actor, Slot: "changed", Workspace: ws,
		AccountID: a.ID, ExplicitGeminiURL: first.ConvURL, ResumeProfileID: "previous"})
	if bridgeErrorCode(err) != "ACCOUNT_MISMATCH" || len(probe.opens) != 1 || s.resolveAccountPool().Snapshot(true, "").Stats.ActiveWorkers != 0 {
		t.Fatal(err, probe.opens)
	}
}

func TestProviderOutputLimitKeepsPartialReport(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"partial reply"},"finish_reason":"length"}]}`)
	}))
	defer provider.Close()
	s := openJobTestServer(t, t.TempDir())
	_, err := s.llmStore.Upsert(llm.ProviderConfig{ID: "fixture", Name: "Fixture", Kind: llm.KindOpenAI, BaseURL: provider.URL + "/v1", DefaultModel: "test", Enabled: true, APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	req := bridgeRunRequest{Async: true, Root: root, Prompt: "test", Preset: "ask", Provider: "fixture", OutReport: filepath.Join(root, "partial.md")}
	w := httptest.NewRecorder()
	s.executeBridgeRunRequest(w, httptest.NewRequest("POST", "/api/bridge/run", nil), req)
	s.turnWG.Wait()
	var env struct{ Data BridgeJobSnapshot }
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &env) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	j, ok := s.jobs.Get(env.Data.ID, false)
	if !ok || j.Status != "failed" || j.ErrorCode != "PROVIDER_OUTPUT_TRUNCATED" || j.Retryable || !j.MayHaveSubmitted || j.Result == nil || j.Result.LastReply != "partial reply" || j.Result.Summary != "" || !strings.Contains(j.Result.Report, "status: partial") || !strings.Contains(j.Result.Report, j.Result.LastReply) {
		t.Fatal(j)
	}
}
