package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/mcpclient"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func doAuthedJSON(t *testing.T, baseURL, token, method, path string, body any, out any) {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, baseURL+path, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-WLA-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode response %s %s: %v", method, path, err)
	}
	if !env.OK {
		t.Fatalf("API %s %s failed: %+v", method, path, env.Error)
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			t.Fatalf("unmarshal data %s %s: %v", method, path, err)
		}
	}
}

func TestFrameworkEndToEndProviderApprovalMCPAndSubagent(t *testing.T) {
	// 1. Mock OpenAI-compatible provider: first call emits write_file, second call replies done.
	var callNum atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{
				"model":"mock-gpt",
				"choices":[{
					"finish_reason":"tool_calls",
					"message":{
						"role":"assistant",
						"content":"",
						"tool_calls":[{"id":"tc1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"created.txt\",\"content\":\"approved-ok\"}"}}]
					}
				}],
				"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"model":"mock-gpt",
			"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Done via native provider."}}],
			"usage":{"prompt_tokens":50,"completion_tokens":8,"total_tokens":58}
		}`))
	}))
	defer mockLLM.Close()

	// 2. Mock Streamable HTTP MCP server.
	mockMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{}}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"ping","description":"Ping tool"}]}}`))
		case "tools/call":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"mcp-pong"}]}}`))
		}
	}))
	defer mockMCP.Close()

	dataDir := t.TempDir()
	wsDir := t.TempDir()
	srv, err := New(nil, "test-token", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dataDir,
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.Start()
	defer srv.Shutdown(t.Context())
	baseURL := "http://" + srv.Addr()

	// Register outbound provider & set default.
	var pSum llm.ProviderSummary
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/providers", llm.ProviderConfig{
		ID:           "local-mock",
		Name:         "Local Mock",
		Kind:         llm.KindOpenAI,
		BaseURL:      mockLLM.URL + "/v1",
		APIKey:       "fixture-provider-key",
		DefaultModel: "mock-gpt",
		Enabled:      true,
	}, &pSum)
	if pSum.APIKeyHint == "fixture-provider-key" {
		t.Fatalf("provider summary leaked raw API key")
	}
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/providers/default", map[string]string{"id": "local-mock"}, nil)

	// Switch security policy to interactive "ask".
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/security/policy", approval.SecurityPolicy{
		Mode:               approval.ModeAsk,
		ApprovalTimeoutSec: 15,
	}, nil)

	// Send a turn using provider:local-mock; background goroutine approves write_file interactively.
	sendDone := make(chan protocol.DirectSendResponse, 1)
	go func() {
		var sendRes protocol.DirectSendResponse
		doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/direct/send", protocol.DirectSendRequest{
			Room:    "default",
			Actor:   "api-coder",
			Backend: "provider:local-mock",
			CWD:     wsDir,
			Mode:    "sandbox",
			Message: "Create created.txt",
			Wait:    true,
		}, &sendRes)
		sendDone <- sendRes
	}()

	var pendingID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var apRes struct {
			Pending []approval.Request `json:"pending"`
		}
		doAuthedJSON(t, baseURL, "test-token", http.MethodGet, "/api/approvals?room=default&actor=api-coder", nil, &apRes)
		if len(apRes.Pending) > 0 {
			pendingID = apRes.Pending[0].ID
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pendingID == "" {
		t.Fatalf("expected interactive approval request for write_file")
	}
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/approvals/decide", map[string]string{
		"id":       pendingID,
		"decision": "allow_once",
	}, nil)

	sendRes := <-sendDone
	if sendRes.Error != "" || sendRes.Assistant == nil || sendRes.Assistant.Content != "Done via native provider." {
		t.Fatalf("unexpected send response: %+v", sendRes)
	}
	raw, err := os.ReadFile(filepath.Join(wsDir, "created.txt"))
	if err != nil || string(raw) != "approved-ok" {
		t.Fatalf("expected created.txt='approved-ok', got %q err=%v", string(raw), err)
	}

	// Test native MCP server registration, tools/list, and tools/call.
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/mcp/servers", mcpclient.ServerConfig{
		Name:    "testmcp",
		URL:     mockMCP.URL,
		Enabled: true,
	}, nil)
	var mcpToolsRes struct {
		Tools []mcpclient.Tool `json:"tools"`
	}
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/mcp/tools", map[string]string{"server": "testmcp"}, &mcpToolsRes)
	if len(mcpToolsRes.Tools) != 1 || mcpToolsRes.Tools[0].Name != "ping" {
		t.Fatalf("unexpected MCP tools: %+v", mcpToolsRes.Tools)
	}
	var mcpCallRes mcpclient.CallResult
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/mcp/call", map[string]string{"server": "testmcp", "tool": "ping", "args": "{}"}, &mcpCallRes)
	if mcpCallRes.Text != "mcp-pong" {
		t.Fatalf("unexpected MCP call output: %+v", mcpCallRes)
	}

	// Test Subagent spawn via API (using default outbound provider, read-only).
	var subRes shellbridge.SubagentResult
	doAuthedJSON(t, baseURL, "test-token", http.MethodPost, "/api/subagents/spawn", shellbridge.SubagentRequest{
		Role:     "researcher",
		Prompt:   "Summarize workspace",
		CWD:      wsDir,
		ReadOnly: true,
	}, &subRes)
	if subRes.Status != "completed" || subRes.Summary != "Done via native provider." {
		t.Fatalf("unexpected subagent result: %+v", subRes)
	}
	var listSub struct {
		Subagents []shellbridge.SubagentRecord `json:"subagents"`
	}
	doAuthedJSON(t, baseURL, "test-token", http.MethodGet, "/api/subagents", nil, &listSub)
	if len(listSub.Subagents) != 1 || listSub.Subagents[0].ID != subRes.ID {
		t.Fatalf("unexpected subagents list: %+v", listSub.Subagents)
	}
}

func TestSubagentFiveConcurrentQueueCancelAndDeadlockPrevention(t *testing.T) {
	gate := make(chan struct{})
	var active, peak atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		active.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"mock-gpt",
			"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}
		}`))
	}))
	defer mockLLM.Close()

	srv, err := New(nil, "tok", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.Start()
	defer srv.Shutdown(t.Context())
	baseURL := "http://" + srv.Addr()
	wsDir := t.TempDir()

	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/providers", llm.ProviderConfig{
		ID:           "p1",
		Kind:         llm.KindOpenAI,
		BaseURL:      mockLLM.URL + "/v1",
		DefaultModel: "mock-gpt",
		Enabled:      true,
	}, nil)
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/providers/default", map[string]string{"id": "p1"}, nil)

	// 1. Launch 5 concurrent top-level subagents against the 4-slot semaphore.
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = srv.spawnSubagent(context.Background(), shellbridge.SubagentRequest{
				Role:     "worker",
				Prompt:   "task",
				CWD:      wsDir,
				ReadOnly: true,
				Depth:    1,
			})
		}(i)
	}

	// Wait until 4 are running and 1 is visibly queued in GET /api/subagents.
	var queuedID string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var list struct {
			Subagents []shellbridge.SubagentRecord `json:"subagents"`
		}
		doAuthedJSON(t, baseURL, "tok", http.MethodGet, "/api/subagents", nil, &list)
		runningCount, queuedCount := 0, 0
		for _, sub := range list.Subagents {
			switch sub.Status {
			case "running":
				runningCount++
			case "queued":
				queuedCount++
				queuedID = sub.ID
			}
		}
		if runningCount == 4 && queuedCount == 1 && active.Load() == 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if queuedID == "" {
		t.Fatalf("expected 4 running + 1 queued subagent, got active=%d", active.Load())
	}
	if peak.Load() > 4 {
		t.Fatalf("exceeded hard concurrency cap 4: peak=%d", peak.Load())
	}

	// 2. While 4/4 slots are full, a nested Depth=2 subagent must fail fast instead of deadlocking.
	nestedStart := time.Now()
	_, nestedErr := srv.spawnSubagent(context.Background(), shellbridge.SubagentRequest{
		Role:     "nested",
		Prompt:   "child task",
		CWD:      wsDir,
		ReadOnly: true,
		Depth:    2,
	})
	if nestedErr == nil || !strings.Contains(nestedErr.Error(), "SUBAGENT_POOL_SATURATED") {
		t.Fatalf("expected SUBAGENT_POOL_SATURATED for nested subagent, got %v", nestedErr)
	}
	if time.Since(nestedStart) > time.Second {
		t.Fatalf("nested subagent blocked unexpectedly: %v", time.Since(nestedStart))
	}

	// 3. Cancel the queued 5th subagent while it is still waiting.
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/subagents/cancel", map[string]string{"id": queuedID}, nil)

	// 4. Release the 4 running subagents and verify all goroutines finish cleanly.
	close(gate)
	wg.Wait()

	canceledCount := 0
	okCount := 0
	for _, e := range errs {
		if e == nil {
			okCount++
		} else {
			canceledCount++
		}
	}
	if okCount != 4 || canceledCount != 1 {
		t.Fatalf("expected 4 completed + 1 canceled, got ok=%d canceled=%d errs=%v", okCount, canceledCount, errs)
	}
}

func TestLosslessProviderCompactionAndCheckpointRollbackAPI(t *testing.T) {
	var turnIdx atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turnIdx.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Turn 1 tool call modifies target.txt
			_, _ = w.Write([]byte(`{"model":"mock-gpt","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"target.txt\",\"content\":\"v2\"}"}}]}}]}`))
		case 2:
			_, _ = w.Write([]byte(`{"model":"mock-gpt","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Updated target.txt to v2."}}]}`))
		case 3:
			_, _ = w.Write([]byte(`{"model":"mock-gpt","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Turn 2 reply."}}]}`))
		default:
			// Manual /compact LLM summarizer call
			_, _ = w.Write([]byte(`{"model":"mock-gpt","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"## Goal\nKeep target.txt tracked."}}]}`))
		}
	}))
	defer mockLLM.Close()

	wsDir := t.TempDir()
	targetPath := filepath.Join(wsDir, "target.txt")
	_ = os.WriteFile(targetPath, []byte("v1"), 0o644)

	srv, err := New(nil, "tok", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.Start()
	defer srv.Shutdown(t.Context())
	baseURL := "http://" + srv.Addr()

	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/providers", llm.ProviderConfig{
		ID:            "p-compact",
		Kind:          llm.KindOpenAI,
		BaseURL:       mockLLM.URL + "/v1",
		DefaultModel:  "mock-gpt",
		ContextWindow: 65536,
		Enabled:       true,
	}, nil)

	// Turn 1: writes target.txt -> produces checkpointId.
	var send1 protocol.DirectSendResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/direct/send", protocol.DirectSendRequest{
		Room: "default", Actor: "dev", Backend: "provider:p-compact", CWD: wsDir, Mode: "sandbox", Message: "update target", Wait: true,
	}, &send1)
	if send1.Assistant == nil || send1.Assistant.CheckpointID == "" {
		t.Fatalf("expected checkpointId attached to assistant message, got %+v", send1.Assistant)
	}

	// Turn 2: regular reply so we have 4 messages for /compact.
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/direct/send", protocol.DirectSendRequest{
		Room: "default", Actor: "dev", Backend: "provider:p-compact", CWD: wsDir, Mode: "sandbox", Message: "second turn", Wait: true,
	}, nil)

	// Trigger /compact: must use LLM structured summary, advance CompactedBeforeSeq, and keep all prior messages losslessly!
	var compRes protocol.DirectCommandResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/direct/command", protocol.DirectCommandRequest{
		Room: "default", Actor: "dev", Command: "/compact",
	}, &compRes)
	if compRes.Session.CompactedBeforeSeq <= 0 || !strings.Contains(compRes.Session.CompactionSummary, "## Goal") {
		t.Fatalf("expected lossless structured compaction cursor & summary, got %+v", compRes.Session)
	}
	var hist protocol.DirectHistoryResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodGet, "/api/direct/history?room=default&actor=dev", nil, &hist)
	if len(hist.Messages) < 5 {
		t.Fatalf("expected lossless history preserved (4 original + 1 compaction notice), got %d", len(hist.Messages))
	}

	// Trigger /rollback <checkpointId>: must restore target.txt back to "v1".
	var rbRes protocol.DirectCommandResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/direct/command", protocol.DirectCommandRequest{
		Room: "default", Actor: "dev", Command: "/rollback " + send1.Assistant.CheckpointID,
	}, &rbRes)
	after, _ := os.ReadFile(targetPath)
	if string(after) != "v1" {
		t.Fatalf("expected target.txt restored to v1 after /rollback, got %q", string(after))
	}
}
