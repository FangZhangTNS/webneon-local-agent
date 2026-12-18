package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
)

func TestEphemeralPresetsLeaveNoLocalTranscript(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WLA_DATA_DIR", dir)
	t.Setenv("WLA_HOME", t.TempDir())
	t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", "false")
	t.Setenv("WLA_TARGET_URL", "https://gemini.google.com/u/2/app/previous")
	t.Setenv("WLA_STAGGER_MS", "0")
	old := webLLMPollIntervalNS.Swap(int64(10 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	s := openJobTestServer(t, dir)
	for _, preset := range []string{"ask", "review", "edit", "shell"} {
		fake := &mockWebGeminiExtBridge{}
		s.setAccountExtBridgeForTest(fake)
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), bridgeRunRequest{
			Root: t.TempDir(), Prompt: "EPHEMERAL_FIXTURE_42", Preset: preset, BudgetMs: 20000,
		})
		if rr.Code != 200 || len(fake.sentPrompts) != 1 {
			t.Fatalf("%s: %d %s", preset, rr.Code, rr.Body.String())
		}
		rows, err := s.direct.SQLite().LoadAllWebLLMSessions()
		if err != nil || len(rows) != 0 {
			t.Fatalf("%s retained a transcript: %d, %v", preset, len(rows), err)
		}
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, dir)
	rows, err := s.jobs.history("")
	if err != nil || len(rows) != 4 {
		t.Fatalf("lost receipts: %d, %v", len(rows), err)
	}
	for _, job := range rows {
		if !job.ResultOmitted || job.Prompt != "" || job.Status != "completed" {
			t.Fatal("incorrect retention", job.ID)
		}
	}
}

func TestGeneratedBridgeTokenReturnedOnlyOnce(t *testing.T) {
	t.Setenv("WLA_DATA_DIR", t.TempDir())
	t.Setenv("WLA_EXT_TOKEN", "")
	br, err := extbridge.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close(context.Background())
	s := &Server{extBridge: br}
	request := func(method, body string) extAuthResponse {
		w := httptest.NewRecorder()
		s.handleExtAuth(w, httptest.NewRequest(method, "/api/ext/auth", strings.NewReader(body)))
		var env struct{ Data extAuthResponse }
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &env) != nil {
			t.Fatal("invalid response", w.Code)
		}
		return env.Data
	}
	created := request("POST", `{"action":"generate"}`)
	status := request("GET", "")
	if !created.Enabled || created.Token == "" || created.Token != br.AuthToken() || status.Token != "" || status.TokenPreview != maskTokenPreview(created.Token) {
		t.Fatal("expected a one-time token followed by a masked preview")
	}
	if request("POST", `{"action":"set","token":"local-fixture"}`).Token != "" {
		t.Fatal("custom token echoed")
	}
}
