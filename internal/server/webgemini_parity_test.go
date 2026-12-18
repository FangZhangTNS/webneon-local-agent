package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/mcpclient"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

type mockWebGeminiExtBridge struct {
	mu          sync.Mutex
	sentPrompts []string
	replies     []string
	turn        int
}

func (m *mockWebGeminiExtBridge) Status() extbridge.Status {
	return verifiedDefaultStatus("test-ext")
}

func (m *mockWebGeminiExtBridge) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch method {
	case "worker.open":
		return json.RawMessage(`{"ok":true}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"task"}`), nil
	case "worker.send":
		if mp, ok := params.(map[string]any); ok {
			if p, ok := mp["prompt"].(string); ok {
				m.sentPrompts = append(m.sentPrompts, p)
			}
		}
		m.turn++
		return json.RawMessage(`{"convId":"conv-mock-sub","baseRespCount":0,"baseUQCount":0}`), nil
	case "worker.poll":
		if m.turn == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"respReady":true,"msgText":""}`), nil
		}
		reply := "subagent finished"
		if idx := m.turn - 1; idx < len(m.replies) {
			reply = m.replies[idx]
		}
		raw, _ := json.Marshal(map[string]any{
			"state":     "done",
			"respCount": m.turn,
			"uqCount":   m.turn,
			"respReady": true,
			"msgText":   reply,
		})
		return raw, nil
	case "worker.stop", "worker.close":
		return json.RawMessage(`{"ok":true}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestWebGeminiBootstrapInjectsMCPToolSchemasAndSubagentContext(t *testing.T) {
	t.Setenv("WLA_POLL_MS", "5")
	// Start a mock Streamable HTTP MCP server exposing one typed read-only tool.
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"docs-mcp","version":"1.0"}}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"search_docs","description":"Search indexed documentation","inputSchema":{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"number"}},"required":["query"]},"annotations":{"readOnlyHint":true}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{}}`))
		}
	}))
	defer mcpSrv.Close()

	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("PROJECT_RULE_WEBGEMINI_SENTINEL: Always verify tests.\n"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	srv, err := New(nil, "tok", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srv.Shutdown(context.Background())

	if _, err := srv.mcpMgr.UpsertServer(mcpclient.ServerConfig{
		Name:      "docs",
		Transport: "http",
		URL:       mcpSrv.URL,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertServer: %v", err)
	}

	// 1. Verify WebGemini bootstrap context includes exact MCP tool signature and read-only badge.
	tools := srv.discoverWebLLMMCPToolSummaries(context.Background(), wsDir)
	if len(tools) != 1 || tools[0].Server != "docs" || tools[0].Name != "search_docs" {
		t.Fatalf("unexpected WebLLM MCP tool summaries: %+v", tools)
	}
	boot := state.BuildWebLLMBootstrapContext(state.ContextInjectOptions{
		DataDir:      srv.paths.ConfigDir,
		WorkspaceDir: wsDir,
		Room:         "default",
		Actor:        "web-gemini",
		Backend:      protocol.BackendWebLLM,
		CWD:          wsDir,
		BridgeMode:   "ssh",
		MCPTools:     tools,
	}, "hello")
	if !strings.Contains(boot.Text, `@@MCP docs.search_docs {"limit"?: number, "query": string}`) {
		t.Fatalf("expected exact MCP tool schema in WebGemini bootstrap prompt, got:\n%s", boot.Text)
	}
	if !strings.Contains(boot.Text, "`[read-only]`") {
		t.Fatalf("expected [read-only] tag in WebGemini bootstrap prompt")
	}

	// 2. Verify WebGemini subagent receives full bootstrap (project AGENTS.md + MCP schemas + STRICT READ-ONLY MODE)
	// and blocks mutating @@SH commands when readOnly=true.
	mockExt := &mockWebGeminiExtBridge{
		replies: []string{
			"@@SH\necho bad > hacked.txt\n@@END",
			"Read-only subagent completed safely without mutations.",
		},
	}
	srv.accountMu.Lock()
	srv.accountExtOverride = mockExt
	srv.accountMu.Unlock()

	subRes, err := srv.spawnSubagent(context.Background(), shellbridge.SubagentRequest{
		ParentRoom:  "default",
		ParentActor: "web-gemini",
		Role:        "auditor",
		Prompt:      "inspect workspace",
		CWD:         wsDir,
		ReadOnly:    true,
		Provider:    protocol.BackendWebLLM,
		MaxTurns:    3,
		Depth:       1,
	})
	if err != nil {
		t.Fatalf("spawnSubagent on WebGemini failed: %v", err)
	}
	if subRes.Status != "completed" || !strings.Contains(subRes.Summary, "Read-only subagent completed") {
		t.Fatalf("unexpected WebGemini subagent result: %+v", subRes)
	}
	if len(mockExt.sentPrompts) < 2 {
		t.Fatalf("expected 2 turns (blocked @@SH + final summary), got %d prompts", len(mockExt.sentPrompts))
	}
	firstPrompt := mockExt.sentPrompts[0]
	if !strings.Contains(firstPrompt, "PROJECT_RULE_WEBGEMINI_SENTINEL") {
		t.Fatalf("expected project AGENTS.md injected into WebGemini subagent bootstrap prompt")
	}
	if !strings.Contains(firstPrompt, "docs.search_docs") {
		t.Fatalf("expected MCP tool schema injected into WebGemini subagent bootstrap prompt")
	}
	if !strings.Contains(firstPrompt, "STRICT READ-ONLY MODE") {
		t.Fatalf("expected STRICT READ-ONLY MODE notice in read-only WebGemini subagent prompt")
	}
	if !strings.Contains(mockExt.sentPrompts[1], "blocked in read-only subagent mode") {
		t.Fatalf("expected mutating @@SH blocked in read-only WebGemini subagent, got:\n%s", mockExt.sentPrompts[1])
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "hacked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("hacked.txt should never be created in read-only WebGemini subagent")
	}
}

func TestWebGeminiLosslessRolloverCompactionPreservesHistory(t *testing.T) {
	t.Setenv("WLA_WEBLLM_CONTEXT_LIMIT", "100000")
	t.Setenv("WLA_WEBLLM_COMPACT_THRESHOLD", "80000")
	if got := state.EffectiveWebLLMContextLimit(); got != 100000 {
		t.Fatalf("expected EffectiveWebLLMContextLimit=100000, got %d", got)
	}
	if got := state.EffectiveWebLLMAutoCompactThreshold(); got != 80000 {
		t.Fatalf("expected EffectiveWebLLMAutoCompactThreshold=80000, got %d", got)
	}

	wsDir := t.TempDir()
	srv, err := New(nil, "tok", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srv.Shutdown(context.Background())

	srv.direct.Configure("default", "web-gemini", protocol.BackendWebLLM, "WG", wsDir, "ssh", "")
	_, _, g1, err := srv.direct.BeginTurn("default", "web-gemini", "First user goal: refactor auth module", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 1: %v", err)
	}
	srv.direct.FinishTurn("default", "web-gemini", g1, "Completed auth refactor draft in internal/auth.go.", nil, "conv-1", true, nil, false, wsDir, 20, false, "")
	_, _, g2, err := srv.direct.BeginTurn("default", "web-gemini", "Second user turn: add unit tests for auth", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 2: %v", err)
	}
	srv.direct.FinishTurn("default", "web-gemini", g2, "Added unit tests and verified pass.", nil, "conv-1", true, nil, false, wsDir, 20, false, "")

	nextSess, summary, summaryPath, err := srv.rolloverCompactWebLLM(context.Background(), "default", "web-gemini", "manual test rollover")
	if err != nil {
		t.Fatalf("rolloverCompactWebLLM failed: %v", err)
	}
	if nextSess.Bootstrapped || nextSess.SessionID != "" {
		t.Fatalf("expected fresh session state after rollover, got bootstrapped=%v sessionId=%q", nextSess.Bootstrapped, nextSess.SessionID)
	}
	if nextSess.CompactedBeforeSeq != 4 {
		t.Fatalf("expected CompactedBeforeSeq=4, got %d", nextSess.CompactedBeforeSeq)
	}
	if nextSess.ContextLimit != 100000 || nextSess.AutoCompactThreshold != 80000 {
		t.Fatalf("expected custom WebLLM limits applied, got limit=%d thresh=%d", nextSess.ContextLimit, nextSess.AutoCompactThreshold)
	}
	if !strings.Contains(summary, "## Goal") || !strings.Contains(summary, "## Recent Verbatim Turns") {
		t.Fatalf("expected structured summary + recent verbatim turns handoff, got:\n%s", summary)
	}
	if summaryPath == "" {
		t.Fatalf("expected persisted compaction summary markdown file")
	}

	// Verify lossless history: all 4 original messages + 1 system rollover notice remain visible in History!
	_, msgs := srv.direct.History("default", "web-gemini")
	if len(msgs) != 5 {
		t.Fatalf("expected lossless WebGemini history (4 original + 1 rollover notice = 5), got %d", len(msgs))
	}
	if msgs[0].Content != "First user goal: refactor auth module" || msgs[4].Role != "system" {
		t.Fatalf("unexpected message ordering after lossless rollover: first=%+v last=%+v", msgs[0], msgs[4])
	}
}

func TestSkillsManageCRUDAndSafeOpenDirAPI(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("WLA_DATA_DIR", dataDir)
	t.Setenv("WLA_HOME", filepath.Join(dataDir, "wg-home"))

	srv, err := New(nil, "tok", Hooks{}, Options{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dataDir,
		ExtPort:    -1,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.Start()
	defer srv.Shutdown(context.Background())
	baseURL := "http://" + srv.Addr()

	// 1. Create a managed skill via /api/skills/save (without frontmatter -> auto-generated).
	var saveResp struct {
		OK   bool   `json:"ok"`
		Name string `json:"name"`
		Path string `json:"path"`
	}
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/skills/save", map[string]any{
		"name":        "wg-checklist",
		"description": "Verify WebGemini checklist",
		"content":     "# Steps\n1. Run verify.",
	}, &saveResp)
	if !saveResp.OK || saveResp.Name != "wg-checklist" {
		t.Fatalf("unexpected saveResp: %+v", saveResp)
	}

	// 2. Read it back -> must include auto YAML frontmatter and editable=true.
	var readResp skillsReadResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodGet, "/api/skills/read?name=wg-checklist", nil, &readResp)
	if !readResp.Editable || !strings.Contains(readResp.Content, "description: \"Verify WebGemini checklist\"") || !strings.Contains(readResp.Content, "# Steps") {
		t.Fatalf("unexpected readResp: %+v", readResp)
	}

	// 3. List skills -> must include wg-checklist and non-nil suggestedRoots.
	var listResp skillsListResponse
	doAuthedJSON(t, baseURL, "tok", http.MethodGet, "/api/skills", nil, &listResp)
	found := false
	for _, sk := range listResp.Skills {
		if sk.Name == "wg-checklist" && sk.Description == "Verify WebGemini checklist" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected wg-checklist in /api/skills list, got %+v", listResp.Skills)
	}

	// 4. Delete managed skill via Recycle Bin endpoint.
	var delResp struct {
		OK       bool   `json:"ok"`
		Recycled string `json:"recycled"`
	}
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/skills/delete", map[string]any{
		"name": "wg-checklist",
	}, &delResp)
	if !delResp.OK || delResp.Recycled == "" {
		t.Fatalf("unexpected delete response: %+v", delResp)
	}
	if _, statErr := os.Stat(saveResp.Path); !os.IsNotExist(statErr) {
		t.Fatalf("expected skill recycled from %s, statErr=%v", saveResp.Path, statErr)
	}

	// 5. Safe /api/system/open-dir uses whitelisted targets only.
	origOpen := openDirInExplorerFunc
	defer func() { openDirInExplorerFunc = origOpen }()
	var openedDir string
	openDirInExplorerFunc = func(dir string) error {
		openedDir = dir
		return nil
	}
	var openResp struct {
		OK  bool   `json:"ok"`
		Dir string `json:"dir"`
	}
	doAuthedJSON(t, baseURL, "tok", http.MethodPost, "/api/system/open-dir", map[string]any{
		"target": "skills",
	}, &openResp)
	if !openResp.OK || openedDir == "" || openedDir != openResp.Dir {
		t.Fatalf("unexpected open-dir response: resp=%+v opened=%q", openResp, openedDir)
	}
}
