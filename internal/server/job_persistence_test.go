package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

func openJobTestServer(t *testing.T, dir string) *Server {
	t.Helper()
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: dir, ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

func jobRequest(t *testing.T, s *Server, path string, code int, data any) string {
	t.Helper()
	rr := httptest.NewRecorder()
	if !strings.HasPrefix(path, "?") {
		path = "/" + path
	}
	r := httptest.NewRequest("GET", "http://"+s.Addr()+"/api/bridge/jobs"+path, nil)
	s.httpSrv.Handler.ServeHTTP(rr, r)
	if rr.Code != code {
		t.Fatalf("%s: expected %d, got %d: %.400s", path, code, rr.Code, rr.Body.String())
	}
	if data != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(env.Data, data); err != nil {
			t.Fatal(err)
		}
	}
	return rr.Body.String()
}

func TestDurableJobEvictionRestartAndContinuousHistory(t *testing.T) {
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	key := "test/one + two"
	req := bridgeRunRequest{Async: true, RequestID: key, Prompt: "snapshot", BudgetMs: 60000, DeadlineUnixMs: time.Now().Add(time.Minute).UnixMilli(), NonInteractive: true}
	job, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{Actor: "a", Slot: "s"}, nil)
	if err != nil || !created {
		t.Fatal(job, err)
	}
	id := job.ID
	s.jobs.UpdateAccount(id, "acct", "profile", 0, true)
	s.jobs.updateBinding(id, 123, 45, 67)
	s.jobs.UpdatePhase(id, 1, "attachments_ready", "")
	s.jobs.UpdateConv(id, "conv", "url")
	for i := range maxBridgeJobLogs + 1 {
		s.jobs.AppendLog(id, "stdout", fmt.Sprintf("log-%d", i))
	}
	for i := range maxBridgeJobSteps + 1 {
		s.jobs.AppendStep(id, protocol.DirectStep{Kind: "tool", Op: "read", Output: fmt.Sprintf("raw-%d%s", i, strings.Repeat("x", 300))})
	}
	s.jobs.finish(id, &shellbridge.RunResult{Summary: "summary", LastReply: "result", Turns: 2}, BridgeFailure{}, false)
	for range maxRetainedBridgeJobs {
		other := s.jobs.create(BridgeJobSnapshot{}, nil)
		if other.ID == "" {
			t.Fatal("failed admission")
		}
		s.jobs.finish(other.ID, nil, BridgeFailure{}, false)
	}
	if _, ok := s.jobs.jobs[id]; ok {
		t.Fatal("oldest job was not evicted")
	}
	for pass := range 2 {
		if pass == 1 {
			if err := s.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			s = openJobTestServer(t, dir)
		}
		var snap BridgeJobSnapshot
		jobRequest(t, s, "status?requestId="+url.QueryEscape(key), 200, &snap)
		if snap.ID != id || snap.Status != "completed" || snap.Result == nil || snap.Result.Summary != "summary" || snap.AuthUser == nil || *snap.AuthUser != 0 || snap.ConvID != "conv" || snap.Generation != 123 || !snap.NonInteractive || !snap.AttachmentConfirmed || snap.BudgetMs != req.BudgetMs || snap.DeadlineUnixMs != req.DeadlineUnixMs {
			t.Fatalf("lost job %s after pass %d", id, pass)
		}
		if len(snap.Steps) != maxBridgeJobSteps+1 || !snap.Steps[0].OutputTruncated || snap.Steps[0].OutputBytes != 305 {
			t.Fatal("missing step previews")
		}
		var step struct {
			Step  protocol.DirectStep
			Total int
		}
		jobRequest(t, s, "step?id="+id+"&index=0", 200, &step)
		if step.Total != maxBridgeJobSteps+1 || step.Step.Output != "raw-0"+strings.Repeat("x", 300) {
			t.Fatalf("step: %+v", step)
		}
		logs, next, status, ok := s.jobs.Logs(id, 0)
		if !ok || next != snap.LogCount || next != len(logs) || logs[1].Message != "log-0" || status != "completed" {
			t.Fatalf("logs=%d next=%d status=%s", len(logs), next, status)
		}
		for i, l := range logs {
			if l.Seq != i+1 {
				t.Fatalf("log cursor gap: %d at %d", l.Seq, i)
			}
		}
		var cursor int
		for {
			var page jobEventPage
			jobRequest(t, s, fmt.Sprintf("events?id=%s&since=%d", id, cursor), 200, &page)
			if page.EarliestSeq != 1 || page.ID != id || page.Status != "completed" || len(page.Events) == 0 || len(page.Events) > bridgeEventPageSize {
				t.Fatal("bad event page", page.NextSeq)
			}
			for _, e := range page.Events {
				cursor++
				if e.JobID != id || e.Seq != cursor || !json.Valid(e.Data) || e.Time == "" || e.Type == "" {
					t.Fatalf("event %d: %+v", cursor, e)
				}
			}
			if cursor != page.NextSeq || page.HasMore != (cursor < snap.LastSeq) {
				t.Fatal("cursor mismatch", cursor, page.NextSeq, page.HasMore)
			}
			if !page.HasMore {
				break
			}
		}
		if cursor != snap.LastSeq || cursor != snap.LogCount+4 {
			t.Fatalf("last cursor=%d, snap=%d logs=%d", cursor, snap.LastSeq, snap.LogCount)
		}
		if !strings.Contains(jobRequest(t, s, fmt.Sprintf("events?id=%s&since=%d", id, cursor), 200, nil), `"events":[]`) {
			t.Fatal("empty page is not an array")
		}
		var list struct{ Count int }
		jobRequest(t, s, "?status=completed", 200, &list)
		if list.Count != maxRetainedBridgeJobs+1 {
			t.Fatal("list truncated to cache", list.Count)
		}
		duplicate, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil)
		if created || err != nil || duplicate.ID != id || duplicate.LastSeq != cursor || duplicate.Result == nil {
			t.Fatal("observation replayed job", created, err)
		}
	}
}

func TestDurableJobOperationRecoveryAndCancel(t *testing.T) {
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	var calls atomic.Int32
	req := bridgeRunRequest{RequestID: "interrupted", Async: true, Prompt: "x"}
	j, _, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{ConvID: "original"}, func() { calls.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	s.jobs.UpdatePhase(j.ID, 1, "tool_start", "")
	var wg sync.WaitGroup
	var intents atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.jobs.RecordOperation(j.ID, 1, 1, "write", "hash", "started")
			if err == nil {
				intents.Add(1)
			} else if !errors.Is(err, state.ErrOperationConflict) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if intents.Load() != 1 {
		t.Fatal("reserved duplicate intent", intents.Load())
	}
	for range 2 {
		snap, _, ok := s.jobs.Cancel(j.ID)
		if !ok || !snap.CancelRequested || snap.Status != "running" || snap.Phase != "canceling" || snap.CleanupStatus == "completed" {
			t.Fatal(snap)
		}
	}
	if calls.Load() != 1 || s.jobs.RecordOperation(j.ID, 1, 2, "write", "hash", "started") == nil {
		t.Fatal("cancellation allowed further dispatch")
	}
	if other, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: dir, ExtPort: -1}); err == nil {
		other.Shutdown(context.Background())
		t.Fatal("second owner could recover a live execution")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = openJobTestServer(t, dir)
		var snap BridgeJobSnapshot
		jobRequest(t, s, "status?requestId=interrupted", 409, &snap)
		if snap.ID != j.ID || !snap.ReviewRequired || !snap.CancelRequested || snap.ErrorCode != "JOB_STATE_UNKNOWN" || snap.CauseCode != "OP_INTERRUPTED" || snap.CleanupStatus != "unknown" || snap.Status != "unknown" {
			t.Fatal(snap)
		}
		var page jobEventPage
		jobRequest(t, s, "events?id="+j.ID, 200, &page)
		if len(page.Events) != 6 || page.Events[3].Type != "cancel_requested" || page.Events[4].Type != "operation" || !strings.Contains(string(page.Events[4].Data), `"status":"unknown"`) || page.Events[5].Type != "recovery" {
			t.Fatal(page)
		}
		if _, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "JOB_STATE_UNKNOWN" {
			t.Fatal("unknown replayed", err)
		}
		rr := httptest.NewRecorder()
		s.handleBridgeJobResume(rr, httptest.NewRequest("POST", "/api/bridge/jobs/resume", strings.NewReader(`{"id":"`+j.ID+`"}`)))
		if rr.Code != 409 || !strings.Contains(rr.Body.String(), "JOB_REVIEW_REQUIRED") {
			t.Fatal(rr.Body.String())
		}
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDurableJobDigestBindsAttachmentAndOriginalBudget(t *testing.T) {
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	for _, k := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(k, dir)
	}
	p1, p2 := filepath.Join(dir, "wla-pack-123.md"), filepath.Join(dir, "wla-pack-456.md")
	for _, p := range []string{p1, p2} {
		if err := os.WriteFile(p, []byte("one"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := bridgeRunRequest{RequestID: "key", Prompt: "test", Async: true, Root: dir, Attachments: []string{p1}, BudgetMs: 1000, DeadlineUnixMs: 1010, Ephemeral: true}
	j, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{Slot: "generated-1"}, nil)
	if err != nil || !created || req.Attachments[0] != p1 {
		t.Fatal(j, err)
	}
	req.Mode, req.Actor, req.Room = " SSH ", " web-gemini ", protocol.DefaultTaskID
	req.Async, req.DeadlineUnixMs, req.Attachments = false, 9090, []string{p2}
	got, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{Slot: "generated-2"}, nil)
	if err != nil || created || got.ID != j.ID || got.DeadlineUnixMs != 1010 || got.Slot != "generated-1" {
		t.Fatal(got, err)
	}
	for _, mutate := range []func(*bridgeRunRequest){
		func(r *bridgeRunRequest) { r.BudgetMs++ },
		func(r *bridgeRunRequest) { r.NonInteractive = true },
		func(r *bridgeRunRequest) { r.Slot = "explicit" },
		func(r *bridgeRunRequest) { r.Prompt += "!" },
		func(r *bridgeRunRequest) {
			if err := os.WriteFile(p2, []byte("two"), 0600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		x := req
		mutate(&x)
		if _, created, err := s.claimBridgeJob(context.Background(), x, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "REQUEST_ID_CONFLICT" {
			t.Fatal("changed request accepted", err)
		}
	}
	req.Attachments = []string{filepath.Join(dir, "missing")}
	req.RequestID = "new-key"
	if _, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "ATTACHMENT_READ_FAILED" {
		t.Fatal(err)
	}
	jobRequest(t, s, "status?requestId=new-key", 404, nil)
}

func TestDurableJobRetentionAndLegacyLookup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WLA_JOB_RETENTION", "1h")
	s := openJobTestServer(t, dir)
	if err := s.jobs.store.SetMeta(bridgeRequestKey("legacy"), "job-old:hash"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"id=job-old", "requestId=legacy"} {
		if !strings.Contains(jobRequest(t, s, "status?"+q, 409, nil), "JOB_STATE_UNKNOWN") {
			t.Fatal("legacy replay risk")
		}
	}
	if got, created, err := s.claimBridgeJob(context.Background(), bridgeRunRequest{RequestID: "legacy"}, BridgeJobSnapshot{}, nil); created || got.ID != "job-old" || bridgeErrorCode(err) != "JOB_STATE_UNKNOWN" {
		t.Fatal(got, err)
	}
	req := bridgeRunRequest{RequestID: "expires", Prompt: "one"}
	j, _, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.jobs.Cancel(j.ID)
	s.jobs.finish(j.ID, nil, BridgeFailure{}, true)
	snap, ok := s.jobs.Get(j.ID, false)
	if !ok || snap.Status != "canceled" || !snap.CancelRequested || snap.CleanupStatus != "completed" || snap.ExpiresAt == "" {
		t.Fatal(snap)
	}
	if err := s.jobs.pruneLocked(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	for _, q := range []string{"status?requestId=expires", "status?id=" + j.ID, "step?id=" + j.ID + "&index=0", "events?id=" + j.ID, "logs?id=" + j.ID} {
		if !strings.Contains(jobRequest(t, s, q, 410, nil), "JOB_EXPIRED") {
			t.Fatal(q)
		}
	}
	if _, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "JOB_EXPIRED" {
		t.Fatal(err)
	}
	req.Prompt = "different"
	if _, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, nil); created || bridgeErrorCode(err) != "REQUEST_ID_CONFLICT" {
		t.Fatal(err)
	}
}

func TestDurableJobMinimalOrOptInBody(t *testing.T) {
	for _, retain := range []bool{false, true} {
		dir := t.TempDir()
		t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", fmt.Sprint(retain))
		s := openJobTestServer(t, dir)
		const secret = "private-body"
		j := s.jobs.create(BridgeJobSnapshot{Ephemeral: true, Prompt: secret}, nil)
		s.jobs.UpdatePhase(j.ID, 1, "prepare", secret)
		s.jobs.AppendLog(j.ID, "stdout", secret)
		s.jobs.AppendStep(j.ID, protocol.DirectStep{Op: "read", Output: secret, Command: secret})
		s.jobs.finish(j.ID, &shellbridge.RunResult{Summary: secret}, BridgeFailure{}, false)
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		s = openJobTestServer(t, dir)
		var snap BridgeJobSnapshot
		body := jobRequest(t, s, "status?id="+j.ID+"&full=1", 200, &snap)
		events := jobRequest(t, s, "events?id="+j.ID, 200, nil)
		if snap.Status != "completed" || snap.ResultOmitted == retain || (snap.Result != nil) != retain || (len(snap.Steps) > 0) != retain || strings.Contains(body, secret) != retain || strings.Contains(events, secret) != retain {
			t.Fatal(body, events)
		}
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", fmt.Sprint(!retain))
		s = openJobTestServer(t, dir)
		snap = BridgeJobSnapshot{}
		jobRequest(t, s, "status?id="+j.ID+"&full=1", 200, &snap)
		step, total, ok := s.jobs.GetStep(j.ID, 0)
		if snap.ResultOmitted == retain || (len(snap.Steps) == 1) != retain || total != 1 || ok != retain || (step.Output == secret) != retain {
			t.Fatalf("retention changed on reload: retain=%v snap=%+v step=%+v", retain, snap, step)
		}
	}
}

func TestDurableJobEventGapAndContractAuth(t *testing.T) {
	s := newTestServer(t, "token")
	j := s.jobs.create(BridgeJobSnapshot{}, nil)
	for range 4 {
		s.jobs.AppendLog(j.ID, "stdout", "test")
	}
	endpoint := "/api/bridge/jobs/events?id=" + j.ID
	if resp, body := doTestReq(t, s, http.MethodGet, "/health", "", nil); resp.StatusCode != 200 || !strings.Contains(string(body), `"cliContract":"v1"`) {
		t.Fatal(string(body))
	}
	for _, path := range []string{endpoint, "/api/bridge/ready"} {
		if resp, _ := doTestReq(t, s, http.MethodGet, path, "", nil); resp.StatusCode != 401 {
			t.Fatal("missing authentication", path)
		}
	}
	for _, query := range []string{"&since=-1", "&since=1&since=2", "&since=x", "&requestId=another"} {
		if resp, _ := doTestReq(t, s, http.MethodGet, endpoint+query, "token", nil); resp.StatusCode != 400 {
			t.Fatal(query, resp.StatusCode)
		}
	}
	db, err := sql.Open("sqlite", s.jobs.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM bridge_job_events WHERE job_id=? AND seq IN (1,4)`, j.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ since, earliest int }{{0, 2}, {2, 5}, {9, 2}} {
		resp, body := doTestReq(t, s, http.MethodGet, endpoint+fmt.Sprintf("&since=%d", tc.since), "token", nil)
		if resp.StatusCode != 409 || !strings.Contains(string(body), "EVENT_GAP") || !strings.Contains(string(body), fmt.Sprintf(`"earliestSeq":%d`, tc.earliest)) {
			t.Fatal(string(body))
		}
	}
}

type journalFakeExt struct {
	asyncBridgeFakeExt
	sends atomic.Int32
}

func (f *journalFakeExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.send" {
		f.sends.Add(1)
	}
	return f.asyncBridgeFakeExt.Call(ctx, method, params)
}

func TestDurableJobDisconnectedSubmitterDoesNotReplay(t *testing.T) {
	orig := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(orig) })
	t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", "true")
	t.Setenv("WLA_STAGGER_MS", "0")
	dir := t.TempDir()
	s := openJobTestServer(t, dir)
	f := &journalFakeExt{asyncBridgeFakeExt: asyncBridgeFakeExt{enteredPoll: make(chan struct{}, 1), releasePoll: make(chan struct{})}}
	s.setAccountExtBridgeForTest(f)
	req := bridgeRunRequest{RequestID: "client-gone", Async: true, Root: t.TempDir(), Prompt: "echo", Ephemeral: true, ReadOnly: true, Mode: "sandbox", BudgetMs: 20000}
	post := func(ctx context.Context) BridgeJobSnapshot {
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequestWithContext(ctx, "POST", "/api/bridge/run", nil), req)
		var env struct{ Data BridgeJobSnapshot }
		if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &env) != nil {
			t.Fatal(rr.Code, rr.Body.String())
		}
		return env.Data
	}
	ctx, disconnect := context.WithCancel(context.Background())
	j := post(ctx)
	disconnect()
	select {
	case <-f.enteredPoll:
	case <-time.After(5 * time.Second):
		t.Fatal("job did not outlive submission")
	}
	if dup := post(context.Background()); dup.ID != j.ID || dup.DeadlineUnixMs != j.DeadlineUnixMs {
		t.Fatal("in-flight duplicate", dup)
	}
	close(f.releasePoll)
	s.turnWG.Wait()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	s.setAccountExtBridgeForTest(f)
	got := post(context.Background())
	if got.ID != j.ID || got.TabID != 77 || got.Status != "completed" || got.Result == nil || got.Result.Summary != "final async answer" || f.sends.Load() != 1 {
		t.Fatalf("lost accepted result or replay: sends=%d snap=%+v", f.sends.Load(), got)
	}
}

func TestDurableJobOperationBoundariesAreAuthoritative(t *testing.T) {
	s := openJobTestServer(t, t.TempDir())
	for _, status := range []string{"failed", "completed", "unknown", "interrupted"} {
		j := s.jobs.create(BridgeJobSnapshot{}, nil)
		if err := s.jobs.RecordOperation(j.ID, 1, 1, "write", "digest", "started"); err != nil {
			t.Fatal(err)
		}
		if status != "interrupted" {
			if err := s.jobs.RecordOperation(j.ID, 1, 1, "write", "digest", status); err != nil {
				t.Fatal(err)
			}
			if err := s.jobs.RecordOperation(j.ID, 1, 1, "write", "digest", "started"); !errors.Is(err, state.ErrOperationConflict) {
				t.Fatal("duplicate operation", err)
			}
		}
		s.jobs.AppendStep(j.ID, protocol.DirectStep{Op: "write"})
		s.jobs.AppendStep(j.ID, protocol.DirectStep{Op: "read", Error: "not started"})
		s.jobs.finish(j.ID, &shellbridge.RunResult{Turns: 1}, BridgeFailure{}, false)
		snap, ok := s.jobs.Get(j.ID, false)
		uncertain := status == "interrupted" || status == "unknown"
		if !ok || snap.OpsExecuted != 1 || snap.Result.OpsExecuted != 1 || snap.ReviewRequired != uncertain || (uncertain && (snap.Status != "failed" || snap.ErrorCode != "OP_RECEIPT_UNKNOWN")) {
			t.Fatal(status, snap)
		}
		page, err := s.jobs.events(j.ID, 0)
		if err != nil || len(page.Events) != 6 || page.Events[5].Type != "terminal" {
			t.Fatal(page, err)
		}
	}
	for _, code := range []string{"OP_INTERRUPTED", "OP_RECEIPT_UNKNOWN"} {
		outer := protocol.NewDomainError("DEADLINE_EXCEEDED", 408, false, "", "deadline", fmt.Errorf("%s: lost operation", code))
		if !bridgeFailure(outer, "tool_start", shellbridge.RunResult{}).ReviewRequired {
			t.Fatal(code)
		}
	}
}
