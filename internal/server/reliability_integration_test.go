package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

func TestContractRecoveryMatchesProfileSlotTabAndContract(t *testing.T) {
	s := &Server{}
	push := func(profile, event, payload string) {
		s.handleExtBridgeEvent(extbridge.EventRecord{ProfileID: profile, Event: "worker." + event, Payload: json.RawMessage(payload)})
	}
	alert := `{"slot":"same","tabId":101,"trigger":"worker.prepareNeon","status":"broken","failedCritical":["composer.sendBtn"]}`
	push("a", "contractAlert", alert)
	push("b", "contractAlert", alert)
	push("a", "contractAlert", `{"slot":"same","tabId":101,"status":"broken","failedCritical":["composer.textbox"]}`)
	for _, invalid := range []string{`{`, `{}`, `{"slot":"same","status":"broken","tabId":101}`, `{"slot":"SAME","status":"ok","tabId":101}`, `{"slot":"same","status":"ok","tabId":102}`} {
		push("a", "contractResolved", invalid)
	}
	if got := s.domContractsHealth().AlertCount; got != 3 {
		t.Fatalf("unrelated alerts merged or cleared: %d", got)
	}
	ack := `{"slot":"same","tabId":101,"contract":"composer.sendBtn","status":"ok","trigger":"worker.send.ack"}`
	push("a", "contractResolved", ack)
	push("a", "contractResolved", ack)
	if got := s.domContractsHealth().AlertCount; got != 2 {
		t.Fatal(got)
	}
	push("a", "contractResolved", `{"slot":"same","tabId":101,"status":"ok"}`)
	h := s.domContractsHealth()
	if h.AlertCount != 1 || h.Alerts[0].Contract != "composer.sendBtn" || h.Healthy {
		t.Fatalf("expected only the other profile's send alert: %+v", h)
	}
	push("b", "contractResolved", ack)
	if !s.domContractsHealth().Healthy {
		t.Fatal("matching recovery failed")
	}
}

func TestStickyTurnNeverSpillsToAnotherProfile(t *testing.T) {
	t.Setenv("WLA_TARGET_URL", "")
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(&countingFakeExt{})
	pool := s.resolveAccountPool()
	u, plan := 0, "pro"
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u0", AuthUser: &u, Plan: &plan}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.SwitchActive("acct-u0"); err != nil {
		t.Fatal(err)
	}
	strategy := protocol.PoolStrategyLeastBusy
	if _, err := pool.UpdatePolicy(protocol.AccountPolicyUpdateRequest{Strategy: &strategy}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.orchestrator().SelectStickyAccount("continuation", &state.WebLLMSessionRecord{AccountID: "removed"}, true); err == nil {
		t.Fatal("continuation silently moved to the healthy account")
	}
	if _, bound := pool.AccountForSlot("continuation"); bound {
		t.Fatal("unexpected lease after refusal")
	}
}

type batchThenQuotaWorker struct {
	mockWebGeminiExtBridge
	server *Server
	active []ActiveWorkerInfo
}

func (w *batchThenQuotaWorker) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.poll" {
		switch w.turn {
		case 1:
			return json.RawMessage(`{"state":"done","respCount":1,"uqCount":1,"responseBound":true,"respReady":true,"msgText":"@@BRIDGE [{\"op\":\"read\",\"path\":\"missing.txt\"},{\"op\":\"read\",\"path\":\"later.txt\"}]"}`), nil
		case 2:
			w.active = w.server.workers.List()
			return json.RawMessage(`{"state":"idle","alerts":["QUOTA_EXHAUSTED"]}`), nil
		}
	}
	if method == "worker.close" {
		return json.RawMessage(`{"closed":true}`), nil
	}
	return w.mockWebGeminiExtBridge.Call(ctx, method, params)
}

func TestWorkerCountsStartedOpsAndReportsQuota(t *testing.T) {
	t.Setenv("WLA_STAGGER_MS", "0")
	old := webLLMPollIntervalNS.Swap(int64(5 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	s := openJobTestServer(t, t.TempDir())
	fake := &batchThenQuotaWorker{server: s}
	s.setAccountExtBridgeForTest(fake)
	rr := httptest.NewRecorder()
	s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), bridgeRunRequest{
		Root: t.TempDir(), Preset: "review", Prompt: "test", BudgetMs: 15000,
	})
	var env struct{ Data BridgeJobSnapshot }
	if json.Unmarshal(rr.Body.Bytes(), &env) != nil || env.Data.ErrorCode != "QUOTA_EXHAUSTED" || !env.Data.MayHaveSubmitted || env.Data.Retryable || fake.turn != 2 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if len(fake.active) != 1 || fake.active[0].OpsExecuted != 1 || env.Data.OpsExecuted != 1 || !strings.Contains(fake.sentPrompts[1], "not_started") {
		t.Fatal(fake.active, env.Data.OpsExecuted, fake.sentPrompts[1])
	}
	if acct, ok := s.resolveAccountPool().Get(fake.active[0].AccountID); !ok || acct.Status != protocol.AccountStatusExhausted {
		t.Fatal("quota did not reach account pool", acct.Status)
	}
}

func TestInterruptedWorkerRetention(t *testing.T) {
	for _, code := range []string{"AUTH_USER_MISMATCH", "TAB_WINDOW_MISMATCH", "CONVERSATION_CHANGED", "WORKER_PAGE_CHANGED", "SUBMIT_UNKNOWN", "UPLOAD_UNKNOWN", "WORKER_WINDOW_VISIBLE", "WORKER_WINDOW_DETACHED"} {
		err := protocol.NewDomainError("DEADLINE_EXCEEDED", 408, false, "", "deadline", &extbridge.RPCError{Code: code})
		if !retainWorker(err) || !bridgeFailure(err, "submit", shellbridge.RunResult{}).ReviewRequired {
			t.Fatalf("lost %s beneath deadline", code)
		}
	}
	if retainWorker(nil) || retainWorker(context.DeadlineExceeded) {
		t.Fatal("ordinary cleanup should remain enabled")
	}
}

func TestResumeRefusesUncertainDeliveryUnderDeadline(t *testing.T) {
	s := &Server{jobs: newBridgeJobManager()}
	for _, failure := range []BridgeFailure{
		{ErrorCode: "DEADLINE_EXCEEDED", CauseCode: "UPLOAD_UNKNOWN"},
		{ErrorCode: "REQUEST_CANCELED", CauseCode: "EXT_DISCONNECTED", ReviewRequired: true},
		{ErrorCode: "CONVERSATION_CHANGED"},
		{ErrorCode: "WORKER_RESET_TIMEOUT"},
		{ErrorCode: "WORKER_STATE_UNAVAILABLE"},
		{ErrorCode: "DEADLINE_EXCEEDED", CauseCode: "CLEANUP_UNVERIFIED"},
		{ErrorCode: "EDITOR_DRAFT_RETAINED"},
		{ErrorCode: "DEADLINE_EXCEEDED", CauseCode: "EDITOR_CHANGED"},
		{ErrorCode: "INJECT_INCOMPLETE"},
		{ErrorCode: "DEADLINE_EXCEEDED", CauseCode: "WORKER_RESET_PENDING"},
	} {
		job := s.jobs.create(BridgeJobSnapshot{ConvID: "old-chat"}, func() {})
		s.jobs.finish(job.ID, nil, failure, false)
		rr := httptest.NewRecorder()
		s.handleBridgeJobResume(rr, httptest.NewRequest("POST", "/api/bridge/jobs/resume", strings.NewReader(`{"id":"`+job.ID+`"}`)))
		if rr.Code != 409 || !strings.Contains(rr.Body.String(), "JOB_REVIEW_REQUIRED") {
			t.Fatalf("unexpected resume response: %d %s", rr.Code, rr.Body.String())
		}
	}
}

type resetTimeoutExt struct {
	asyncBridgeFakeExt
	opened int
}

func (f *resetTimeoutExt) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.open" {
		f.opened++
		return nil, &extbridge.RPCError{Code: "WORKER_RESET_TIMEOUT", Message: "new document did not become ready"}
	}
	return f.asyncBridgeFakeExt.Call(ctx, method, params)
}

func TestResetTimeoutKeepsReviewWithoutClaimingSubmission(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	fake := &resetTimeoutExt{}
	s.setAccountExtBridgeForTest(fake)
	req := bridgeRunRequest{Async: true, RequestID: "reset-once", Slot: "reset-once", Room: "probe", Actor: "test",
		Ephemeral: true, ReadOnly: true, Mode: "sandbox", Root: t.TempDir(), Prompt: "echo"}
	post := func() string {
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), req)
		var body struct{ Data BridgeJobSnapshot }
		if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.Data.ID == "" {
			t.Fatal(rr.Code, rr.Body.String())
		}
		return body.Data.ID
	}
	id := post()
	until := time.Now().Add(5 * time.Second)
	for len(s.jobs.List("running")) != 0 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	job, ok := s.jobs.Get(id, false)
	if !ok || job.Status != "failed" || job.ErrorCode != "WORKER_RESET_TIMEOUT" || job.Stage != "PREPARE" ||
		!job.ReviewRequired || job.CleanupStatus != "review" || job.Retryable || job.MayHaveSubmitted || job.OpsExecuted != 0 {
		t.Fatalf("reset: status=%s cleanup=%s failure=%+v", job.Status, job.CleanupStatus, job.BridgeFailure)
	}
	if post() != id || fake.opened != 1 || fake.sent.Load() || fake.closeCalls.Load() != 0 ||
		len(s.workers.List()) != 0 || s.resolveAccountPool().Snapshot(false, "").Stats.ActiveWorkers != 0 {
		t.Fatal("unexpected replay, cleanup or lease after reset timeout")
	}
}

type generationProbe struct{ countingFakeExt }

func (f *generationProbe) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "worker.open" {
		return json.RawMessage(`{"generation":1234}`), nil
	}
	p := params.(map[string]any)
	if p["generation"] != int64(1234) || p["profileId"] != "original" || p["slot"] != "slot" {
		return nil, fmt.Errorf("unbound %s: %v", method, p)
	}
	return f.countingFakeExt.Call(ctx, method, params)
}

func TestPostTurnInspectionAndCleanupStayOnOriginalGeneration(t *testing.T) {
	s := &Server{}
	f := &generationProbe{}
	worker := &bridgeWorker{accountExtBridge: s.wrapExtForProfile(f, "original")}
	ctx := context.Background()
	if _, err := worker.Call(ctx, "worker.open", map[string]any{"slot": "slot"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.inspectWebLLMCloudSlot(ctx, worker, "slot"); err != nil {
		t.Fatal(err)
	}
	worker.close(ctx, "slot", false)
	if _, err := s.inspectWebLLMCloudSlot(ctx, worker, "slot"); bridgeErrorCode(err) != "SLOT_CHANGED" || f.closeCalls.Load() != 1 {
		t.Fatalf("stale observation: %v, close calls: %d", err, f.closeCalls.Load())
	}
}

func TestWorkerStateFailureSeparatesGuardFromLostCommit(t *testing.T) {
	for _, ack := range []bool{false, true} {
		err := &extbridge.RPCError{Code: "WORKER_STATE_UNAVAILABLE", Message: "cannot persist worker state"}
		if ack {
			err.Code, err.Message = "SUBMIT_UNKNOWN", "WORKER_STATE_UNAVAILABLE: page acknowledged but worker state was not committed"
		}
		f := bridgeFailure(err, "submit", shellbridge.RunResult{Turns: 1})
		if f.MayHaveSubmitted != ack || !f.ReviewRequired || f.Retryable || f.CauseCode != "WORKER_STATE_UNAVAILABLE" {
			t.Fatalf("ack=%v: %+v", ack, f)
		}
	}
}

func TestDraftRefusalRequiresReviewWithoutSubmission(t *testing.T) {
	for _, code := range []string{"EDITOR_DRAFT_RETAINED", "EDITOR_CHANGED", "INJECT_INCOMPLETE"} {
		err := &extbridge.RPCError{Code: code, Retryable: true}
		f := bridgeFailure(err, "submit", shellbridge.RunResult{Turns: 1})
		if !retainWorker(err) || !f.ReviewRequired || f.Retryable || f.MayHaveSubmitted || f.Stage != "INJECT" {
			t.Fatalf("%s: %+v", code, f)
		}
	}
}

func TestPreClickFailureAttribution(t *testing.T) {
	for code, stage := range map[string]string{"WORKER_BUSY": "PREPARE", "INJECT_INCOMPLETE": "INJECT"} {
		f := bridgeFailure(&extbridge.RPCError{Code: code, Message: "probe"}, "waiting_webllm", shellbridge.RunResult{Turns: 1})
		if f.Stage != stage || f.MayHaveSubmitted {
			t.Fatalf("%s: %+v", code, f)
		}
	}
}

func TestRequestReceiptConcurrentClaimConflictAndRestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *Server {
		s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: dir, ExtPort: -1})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	req := bridgeRunRequest{Async: true, Ephemeral: true, RequestID: "request-1", Prompt: "one"}
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, func() {})
			if err != nil || snap.ID == "" {
				t.Errorf("claim: %v %v", snap, err)
			}
			if created {
				ids <- snap.ID
			}
		}()
	}
	wg.Wait()
	if len(ids) != 1 {
		t.Fatalf("created %d jobs for one key", len(ids))
	}
	id := <-ids
	req.Prompt = "two"
	if _, _, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, func() {}); bridgeErrorCode(err) != "REQUEST_ID_CONFLICT" {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Shutdown(context.Background())
	req.Prompt = "one"
	snap, created, err := s.claimBridgeJob(context.Background(), req, BridgeJobSnapshot{}, func() {})
	if created || snap.ID != id || bridgeErrorCode(err) != "JOB_STATE_UNKNOWN" {
		t.Fatalf("replayed after restart: %v %v", snap, err)
	}
	for _, tc := range []struct {
		query, code string
		status      int
	}{
		{id, "JOB_STATE_UNKNOWN", 409}, {id + "&steps=1", "JOB_STATE_UNKNOWN", 409},
		{id + "0", "JOB_NOT_FOUND", 404}, {"job-%25", "JOB_NOT_FOUND", 404},
	} {
		rr := httptest.NewRecorder()
		s.handleBridgeJobStatus(rr, httptest.NewRequest("GET", "/api/bridge/jobs/status?id="+tc.query, nil))
		if rr.Code != tc.status || !strings.Contains(rr.Body.String(), tc.code) {
			t.Errorf("%s: %d %s", tc.query, rr.Code, rr.Body.String())
		}
	}
}

func TestAsyncDeadlineReleasesWorkerAndPreservesReceipt(t *testing.T) {
	origPoll := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(origPoll) })
	t.Setenv("WLA_STAGGER_MS", "0")
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	fake := &asyncBridgeFakeExt{enteredPoll: make(chan struct{}, 2), releasePoll: make(chan struct{})}
	s.setAccountExtBridgeForTest(fake)
	req := bridgeRunRequest{Async: true, RequestID: "cutoff", Room: "probe", Actor: "test", Ephemeral: true, ReadOnly: true, Mode: "sandbox", Root: t.TempDir(), Prompt: "echo", DeadlineUnixMs: time.Now().Add(1500 * time.Millisecond).UnixMilli()}
	post := func() BridgeJobSnapshot {
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), req)
		var body struct {
			Data BridgeJobSnapshot `json:"data"`
		}
		if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
			t.Fatal(rr.Code, rr.Body.String())
		}
		return body.Data
	}
	job := post()
	select {
	case <-fake.enteredPoll:
	case <-time.After(3 * time.Second):
		state, _ := s.jobs.Get(job.ID, false)
		t.Fatalf("no poll reached: %+v", state)
	}
	if other := post(); other.ID != job.ID {
		t.Fatal("duplicate job")
	}
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		state, _ := s.jobs.Get(job.ID, false)
		if state.Status != "running" {
			if state.ErrorCode != "DEADLINE_EXCEEDED" || !state.MayHaveSubmitted || state.Retryable || state.DeadlineUnixMs != req.DeadlineUnixMs {
				t.Fatalf("bad terminal receipt: %+v", state)
			}
			if len(s.workers.List()) != 0 || s.resolveAccountPool().Snapshot(false, "").Stats.ActiveWorkers != 0 {
				t.Fatal("leaked worker or lease")
			}
			if post().ID != job.ID {
				t.Fatal("late retry created a new job")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not enforce the cutoff")
}

func TestCapacityRequiresCompleteMatchedWorkloads(t *testing.T) {
	l := profileLimits{profiles: map[string]extbridge.ConnectedProfile{"p": {BrowserVersion: "v1", BuildID: "ext", BuildVerified: true}}, serverBuild: "server", verifiedAt: "now"}
	a := protocol.WebLLMAccount{ID: "acct", ProfileID: "p", Plan: "pro", Layout: "inline", IsNeon: true}
	var rows []map[string]any
	for _, load := range []string{"echo44", "echo3704", "echo4000", "mp3", "midi-mp3", "read3"} {
		rows = append(rows, map[string]any{"config": map[string]any{"accountId": "acct", "profileId": "p", "plan": "pro", "layout": "inline", "buildId": "server", "extensionBuildId": "ext", "browserVersion": "v1", "probeSha256": strings.Repeat("a", 64)}, "suite": "gradient", "load": load, "topology": "4x2", "cohort": strings.Repeat("a", 64), "admitted": 20, "firstSuccess": 19, "completedWaves": 3, "releaseEligible": true, "peakInFlight": 8})
		data, _ := json.Marshal(map[string]any{"cumulative": rows})
		if err := json.Unmarshal(data, &l.report); err != nil {
			t.Fatal(err)
		}
		if len(rows) < 6 && l.limit(a) != 1 {
			t.Fatal("partial evidence upgraded capacity")
		}
	}
	if l.limit(a) != 2 {
		t.Fatal("valid release not recognized")
	}
	a.Layout = "changed"
	if l.limit(a) != 1 {
		t.Fatal("reused evidence after layout change")
	}
	a.Layout = "inline"
	l.serverBuild = "different"
	if l.limit(a) != 1 {
		t.Fatal("reused stale release evidence")
	}
}

func TestProfileReservationIsAtomicAcrossAccounts(t *testing.T) {
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	s.setAccountExtBridgeForTest(&countingFakeExt{})
	pool := s.resolveAccountPool()
	u, plan := 1, "pro"
	if _, err := pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-u1", AuthUser: &u, Plan: &plan}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := s.reserveAccount(fmt.Sprint("test-", i), fmt.Sprint("acct-u", i%2), 0)
			if err != nil && !strings.Contains(err.Error(), "ACCOUNT_AT_CAPACITY") {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if count := pool.Snapshot(true, "").Stats.ActiveWorkers; count != 1 {
		t.Fatalf("reserved %d without multi-lane capacity evidence", count)
	}
	if _, err := pool.ReserveWorker("trial", "acct-u1", nil, func(protocol.WebLLMAccount) int { return 4 }); err == nil {
		t.Fatal("a trial must not raise the shared limit of an existing production lease")
	}
}

type interleavedProbe struct {
	mu      sync.Mutex
	sent    map[string]int
	closed  map[string]int
	started chan string
	release chan struct{}
}

func (*interleavedProbe) Status() extbridge.Status {
	return extbridge.Status{Connected: true, Profiles: []extbridge.ConnectedProfile{
		{ProfileID: "p0", BuildVerified: true}, {ProfileID: "p1", BuildVerified: true},
	}}
}

func (b *interleavedProbe) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p := params.(map[string]any)
	slot := p["slot"].(string)
	i, err := strconv.Atoi(strings.TrimPrefix(slot, "probe-"))
	if err != nil || p["profileId"] != fmt.Sprintf("p%d", i/4) {
		return nil, fmt.Errorf("profile mismatch for %s", slot)
	}
	generation := int64(i + 1)
	if method != "worker.open" && p["generation"] != generation {
		return nil, fmt.Errorf("missing or changed generation on %s for %s", method, slot)
	}
	reply := map[string]any{"generation": generation, "tabId": i + 10, "windowId": i/4 + 1, "actualAuthUser": 0}
	switch method {
	case "worker.open":
	case "worker.prepareNeon":
		reply["ready"] = true
	case "worker.send":
		if p["prompt"] != slot {
			return nil, fmt.Errorf("wrong prompt for %s", slot)
		}
		b.mu.Lock()
		b.sent[slot]++
		b.mu.Unlock()
		b.started <- slot
		reply["acknowledged"] = true
	case "worker.poll":
		b.mu.Lock()
		sent := b.sent[slot] != 0
		b.mu.Unlock()
		reply["state"] = "idle"
		if sent {
			select {
			case <-b.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			reply["state"], reply["msgText"] = "done", slot
			reply["respReady"], reply["responseBound"] = true, true
			reply["uqCount"], reply["respCount"] = 1, 1
		}
	case "worker.inspect":
		reply["exists"], reply["alive"] = true, true
	case "worker.close":
		b.mu.Lock()
		b.closed[slot]++
		b.mu.Unlock()
		reply["closed"] = true
	default:
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	return json.Marshal(reply)
}

func TestEightInterleavedAsyncProbesStayBound(t *testing.T) {
	orig := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(orig) })
	s, err := New(nil, "", Hooks{}, Options{ListenAddr: "127.0.0.1:0", DataDir: t.TempDir(), ExtPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	b := &interleavedProbe{sent: map[string]int{}, closed: map[string]int{}, started: make(chan string, 16), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(b.release) })
	defer release()
	s.setAccountExtBridgeForTest(b)
	pool := s.resolveAccountPool()
	for _, pid := range []string{"p0", "p1"} {
		user, pro, yes := 0, "pro", true
		if _, err := pool.Upsert(protocol.AccountUpsertRequest{ID: "acct-" + pid, ProfileID: &pid, AuthUser: &user, Plan: &pro, IsNeon: &yes, Enabled: &yes}); err != nil {
			t.Fatal(err)
		}
	}
	// The overlap barrier includes durable admission for all eight workers.
	deadline := time.Now().Add(time.Minute)
	jobs := map[string]string{}
	for i := range 8 {
		slot := fmt.Sprintf("probe-%d", i)
		req := bridgeRunRequest{Async: true, Ephemeral: true, Clean: true, ReadOnly: true, RestrictRoot: true,
			AllowConcurrent: true, ProbeLanes: 4, Room: "probe", Actor: "test", Mode: "sandbox", Root: t.TempDir(),
			AccountID: fmt.Sprintf("acct-p%d", i/4), RequestID: slot, Slot: slot, Prompt: slot, DeadlineUnixMs: deadline.UnixMilli()}
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), req)
		var body struct{ Data BridgeJobSnapshot }
		if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.Data.ID == "" {
			t.Fatal(rr.Code, rr.Body.String())
		}
		jobs[slot] = body.Data.ID
	}
	for range 8 {
		select {
		case <-b.started:
		case <-time.After(time.Until(deadline)):
			for _, j := range s.jobs.List("") {
				t.Log(j.Slot, j.Status, j.Phase, j.Error)
			}
			t.Fatal("eight workers did not overlap")
		}
	}
	if len(s.workers.List()) != 8 || pool.Snapshot(true, "").Stats.ActiveWorkers != 8 {
		t.Fatal("missing reservation during overlap")
	}
	if _, _, err := s.reserveAccount("probe-extra", "acct-p0", 4); bridgeErrorCode(err) != "ACCOUNT_AT_CAPACITY" {
		t.Fatalf("ninth worker: %v", err)
	}
	release()
	for len(s.jobs.List("running")) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for slot, id := range jobs {
		j, ok := s.jobs.Get(id, false)
		if !ok || j.Status != "completed" || j.RequestID != slot || j.Result == nil || j.Result.LastReply != slot ||
			j.AccountID != "acct-"+j.ProfileID || b.sent[slot] != 1 || b.closed[slot] != 1 {
			t.Errorf("slot=%s status=%s err=%s sent=%d closed=%d", slot, j.Status, j.Error, b.sent[slot], b.closed[slot])
		}
	}
	if len(s.workers.List()) != 0 || pool.Snapshot(true, "").Stats.ActiveWorkers != 0 {
		t.Fatal("leaked workers or reservations")
	}
}
