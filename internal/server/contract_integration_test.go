package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func TestPresetReadinessAndNonInteractiveBatch(t *testing.T) {
	s := openJobTestServer(t, t.TempDir())
	if _, err := s.approvals.UpdatePolicy(approval.SecurityPolicy{Mode: approval.ModeAsk}); err != nil {
		t.Fatal(err)
	}
	for _, preset := range []string{"review", "edit", "ask"} {
		rr := httptest.NewRecorder()
		s.handleBridgeReady(rr, httptest.NewRequest("GET", "/api/bridge/ready?preset="+preset, nil))
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), "EXT_NOT_CONNECTED") || len(s.jobs.List("")) != 0 || len(s.workers.List()) != 0 {
			t.Fatal(rr.Body.String())
		}
	}
	ctx, cancel := context.WithTimeout(approval.WithNonInteractive(t.Context()), time.Second)
	defer cancel()
	hooks := s.buildWGRunHooks(t.TempDir(), func(string, string) {}, nil)
	ok, reason := hooks.Authorize(ctx, shellbridge.AuthRequest{Op: "write", Detail: "file", SessionKey: "test"})
	if ok || !strings.HasPrefix(reason, "APPROVAL_REQUIRED") || len(s.approvals.Pending("")) != 0 || ctx.Err() != nil {
		t.Fatalf("non-interactive decision: %v %s", ok, reason)
	}
}

func TestShellReadinessPreservesAcceptedReceipts(t *testing.T) {
	root := t.TempDir()
	s := openJobTestServer(t, root)
	req := bridgeRunRequest{Preset: "shell", Root: root, RequestID: "accepted", Async: true, Prompt: "test"}
	if err := applyBridgeOptions(&req); err != nil {
		t.Fatal(err)
	}
	first, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || !created {
		t.Fatal(first, err)
	}
	s.jobs.finish(first.ID, &shellbridge.RunResult{Summary: "fixture"}, BridgeFailure{}, false)
	for _, name := range []string{"PATH", "ProgramFiles", "ProgramFiles(x86)", "HOME", "USERPROFILE", "WLA_BRIDGE_SHELL"} {
		t.Setenv(name, root)
	}
	got, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || created || got.ID != first.ID || got.Status != "completed" {
		t.Fatalf("old receipt changed: %+v %v", got, err)
	}
	req.RequestID = "unavailable"
	rr := httptest.NewRecorder()
	s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/", nil), req)
	var response struct{ Data BridgeJobSnapshot }
	if rr.Code != 503 || json.Unmarshal(rr.Body.Bytes(), &response) != nil || response.Data.ErrorCode != "SHELL_UNAVAILABLE" || response.Data.Stage != "PREPARE" || response.Data.MayHaveSubmitted || len(s.jobs.List("")) != 1 {
		t.Fatal(rr.Body.String())
	}
	jobRequest(t, s, "status?requestId=unavailable", 404, nil)
}

func TestDirectProjectDefaultsAndCallerDirectory(t *testing.T) {
	s := openJobTestServer(t, t.TempDir())
	project, err := s.projects.Upsert(protocol.ProjectUpsertRequest{Name: "Project B", Path: t.TempDir(), DefaultMode: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	caller := t.TempDir()
	for _, mode := range []string{"", "ssh", ""} {
		data, err := json.Marshal(protocol.DirectSendRequest{Room: project.ID, Actor: "local", Message: "test", Mode: mode, Wait: true, CWD: ".", CallerCWD: caller})
		if err != nil {
			t.Fatal(err)
		}
		prev, exists := s.direct.PeekSession(project.ID, "local")
		want := mode
		if want == "" {
			want = project.DefaultMode
			if exists {
				want = prev.Mode
			}
		}
		w := httptest.NewRecorder()
		s.handleDirectSend(w, httptest.NewRequest("POST", "/", strings.NewReader(string(data))))
		got, ok := s.direct.PeekSession(project.ID, "local")
		if w.Code != 200 || !ok || got.Mode != want || got.CWD != caller {
			t.Fatalf("%s: %+v", w.Body, got)
		}
	}
}

func TestUploadNamesRejectedBeforeAdmission(t *testing.T) {
	s := openJobTestServer(t, t.TempDir())
	for _, paths := range [][]string{{"before/report.txt", "after/report.txt"}, {"a/music.flac", "b/music.wav"}} {
		w := httptest.NewRecorder()
		s.executeBridgeRunRequest(w, httptest.NewRequest("POST", "/", nil), bridgeRunRequest{Root: t.TempDir(), Prompt: "compare", Attachments: paths, TranscodeAudio: "mp3"})
		if w.Code != 400 || !strings.Contains(w.Body.String(), "UPLOAD_DUPLICATE") || len(s.jobs.List("")) != 0 {
			t.Fatal(w.Body.String())
		}
	}
}

func TestDirectAndManagedAgentRules(t *testing.T) {
	t.Setenv("WLA_HOME", t.TempDir())
	t.Setenv("WLA_STAGGER_MS", "0")
	old := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("RULE_MARKER_42"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := shellbridge.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	s := openJobTestServer(t, t.TempDir())
	off, on := false, true
	for _, choice := range []*bool{nil, &off, &on} {
		tc := &directWebLLMTurnCtx{ws: ws, room: "default", actor: "test", mode: "ssh", withAgents: choice}
		s.buildDirectWebLLMBootstrap(t.Context(), tc, nil, protocol.DirectSession{}, "host task")
		if strings.Contains(tc.bootstrapPrompt, "RULE_MARKER_42") != (choice == nil || *choice) || !strings.Contains(tc.bootstrapPrompt, "Bridge Skill") {
			t.Fatal("direct prompt does not preserve GUI default, CLI choice or skills")
		}
	}
	req := bridgeRunRequest{Root: root, Prompt: "host task", WithAgents: &off, RequestID: "one"}
	first, err := bridgeRequestDigest(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.WithAgents = &on
	if second, err := bridgeRequestDigest(t.Context(), req); err != nil || first == second {
		t.Fatal("rule choice missing from request digest")
	}
	for _, preset := range []string{"shell", "review"} {
		for _, choice := range []*bool{&off, &on} {
			fake := &mockWebGeminiExtBridge{}
			s.setAccountExtBridgeForTest(fake)
			rr := httptest.NewRecorder()
			s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), bridgeRunRequest{
				Root: root, Prompt: "host task", Preset: preset, WithAgents: choice, BudgetMs: 20000,
			})
			if rr.Code != 200 || len(fake.sentPrompts) != 1 {
				t.Fatalf("%s: %d %s", preset, rr.Code, rr.Body.String())
			}
			p := fake.sentPrompts[0]
			if strings.Contains(p, "RULE_MARKER_42") != *choice || strings.Contains(p, "## Shell preset") != (preset == "shell") || strings.Contains(p, "@@SKILL") || strings.Contains(p, "@@MCP") || !strings.HasSuffix(strings.TrimSpace(p), "host task") {
				t.Fatalf("unexpected %s prompt, withAgents=%v", preset, *choice)
			}
		}
	}
}

func TestSynchronousReportAndJournalShareOneExecution(t *testing.T) {
	old := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	t.Setenv("WLA_STAGGER_MS", "0")
	t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", "true")
	dir, root := t.TempDir(), t.TempDir()
	s := openJobTestServer(t, dir)
	f := &journalFakeExt{asyncBridgeFakeExt: asyncBridgeFakeExt{releasePoll: make(chan struct{})}}
	close(f.releasePoll)
	s.setAccountExtBridgeForTest(f)
	path := filepath.Join(root, "report.md")
	withAgents := false
	req := bridgeRunRequest{Root: root, Prompt: "test", Preset: "ask", NonInteractive: true, OutReport: path, BudgetMs: 20000, WithAgents: &withAgents}
	rr := httptest.NewRecorder()
	s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), req)
	var out struct{ Data shellbridge.RunResult }
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || out.Data.Summary != "final async answer" || out.Data.Report != out.Data.Summary+"\n" {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != out.Data.Report {
		t.Fatalf("%s %v", raw, err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	rows, err := s.jobs.history("")
	if len(rows) != 1 || rows[0].WithAgents == nil || *rows[0].WithAgents {
		t.Fatal("lost explicit rule opt-out on restart")
	}
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" || rows[0].Result == nil || rows[0].Result.Report != out.Data.Report || rows[0].OpsExecuted != 0 || f.sends.Load() != 1 || f.closeCalls.Load() != 1 {
		t.Fatal(rows, err)
	}
}
