package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestHTTPMCPClientJSONAndSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode rpc: %v", err)
		}
		w.Header().Set("Mcp-Session-Id", "sess-123")
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + fmt.Sprint(req.ID) + `,"result":{"protocolVersion":"2024-11-05","capabilities":{}}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			// Test SSE response framing.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"jsonrpc":"2.0","id":` + fmt.Sprint(req.ID) + `,"result":{"tools":[{"name":"echo","description":"Echo tool","annotations":{"readOnlyHint":true}}]}}` + "\n\n"))
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + fmt.Sprint(req.ID) + `,"result":{"content":[{"type":"text","text":"pong:hello"}]}}`))
		}
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir())
	defer mgr.Close()

	sum, err := mgr.UpsertServer(ServerConfig{
		Name:    "demo-http",
		URL:     srv.URL + "?token=should-hide",
		Headers: map[string]string{"Authorization": "Bearer fixture"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("UpsertServer: %v", err)
	}
	if strings.Contains(sum.URLSafe, "should-hide") {
		t.Fatalf("URLSafe leaked query token: %s", sum.URLSafe)
	}

	tools, err := mgr.ListTools(context.Background(), "", "demo-http")
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].QualifiedName != "demo-http.echo" || !tools[0].ReadOnlyHint {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	res, err := mgr.CallTool(context.Background(), "", "demo-http.echo", "", `{"msg":"hello"}`)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.Text != "pong:hello" {
		t.Fatalf("unexpected call result: %+v", res)
	}
}

// TestHelperMCPStdioServer acts as a real stdio JSON-RPC 2.0 MCP server when invoked as a subprocess.
func TestHelperMCPStdioServer(t *testing.T) {
	if os.Getenv("WLA_RUN_STDIO_MCP_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req jsonRPCRequest
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		if req.Method == "notifications/initialized" {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "add", "description": "Add two numbers"}}}
		case "tools/call":
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "42"}}}
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Println(string(out))
	}
	os.Exit(0)
}

func TestStdioMCPClientRoundTrip(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	mgr := NewManager(t.TempDir())
	defer mgr.Close()

	_, err = mgr.UpsertServer(ServerConfig{
		Name:    "demo-stdio",
		Command: exe,
		Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
		Env:     map[string]string{"WLA_RUN_STDIO_MCP_HELPER": "1"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("UpsertServer stdio: %v", err)
	}
	tools, err := mgr.ListTools(context.Background(), "", "demo-stdio")
	if err != nil {
		t.Fatalf("ListTools stdio: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "add" {
		t.Fatalf("unexpected stdio tools: %+v", tools)
	}
	res, err := mgr.CallTool(context.Background(), "", "demo-stdio", "add", `{"a":20,"b":22}`)
	if err != nil {
		t.Fatalf("CallTool stdio: %v", err)
	}
	if res.Text != "42" {
		t.Fatalf("expected 42, got %q", res.Text)
	}
}
