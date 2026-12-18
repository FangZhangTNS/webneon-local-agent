package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
)

func newTestServer(t *testing.T, token string) *Server {
	t.Helper()
	dir := t.TempDir()
	srv, err := New(nil, token, Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dir,
		ExtPort:    -1, // disable real WS bind in unit tests
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

func doTestReq(t *testing.T, srv *Server, method, path, token string, body any) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req, err := http.NewRequest(method, "http://"+srv.Addr()+path, &buf)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	if token != "" {
		req.Header.Set("X-WLA-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp, out.Bytes()
}

func TestServerHealthAndTokenAuth(t *testing.T) {
	srv := newTestServer(t, "secret-token-123")

	resp, raw := doTestReq(t, srv, http.MethodGet, "/health", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status=%d body=%s", resp.StatusCode, raw)
	}

	resp, _ = doTestReq(t, srv, http.MethodGet, "/api/ext/status", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/ext/status = %d, want 401", resp.StatusCode)
	}

	resp, raw = doTestReq(t, srv, http.MethodGet, "/api/ext/status", "secret-token-123", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/ext/status = %d body=%s", resp.StatusCode, raw)
	}
}

func TestServerCoreEndpointsSmoke(t *testing.T) {
	srv := newTestServer(t, "")

	// 1. Account pool CRUD
	authU := 1
	resp, raw := doTestReq(t, srv, http.MethodPost, "/api/accounts/webllm", "", protocol.AccountUpsertRequest{
		ID:       "ultra-main",
		Label:    "Ultra Main",
		AuthUser: &authU,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upsert account: %d %s", resp.StatusCode, raw)
	}

	resp, raw = doTestReq(t, srv, http.MethodGet, "/api/accounts/webllm", "", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("ultra-main")) {
		t.Fatalf("list accounts: %d %s", resp.StatusCode, raw)
	}

	// 2. Direct sessions & slash command
	resp, raw = doTestReq(t, srv, http.MethodPost, "/api/direct/command", "", protocol.DirectCommandRequest{
		Actor:   "agent-1",
		Command: "/mode sandbox",
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("sandbox")) {
		t.Fatalf("/api/direct/command: %d %s", resp.StatusCode, raw)
	}

	resp, raw = doTestReq(t, srv, http.MethodGet, "/api/direct/sessions", "", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("agent-1")) {
		t.Fatalf("/api/direct/sessions: %d %s", resp.StatusCode, raw)
	}

	// 3. Prefs, Diag, Skills, Search
	for _, ep := range []string{"/api/prefs", "/api/diag/bundle", "/api/skills", "/api/chat/search?q=hello", "/api/update/check"} {
		resp, raw = doTestReq(t, srv, http.MethodGet, ep, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", ep, resp.StatusCode, raw)
		}
	}
}
