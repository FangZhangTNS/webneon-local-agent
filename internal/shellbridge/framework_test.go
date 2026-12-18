package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"webllm-local-agent/internal/llm"
)

type scriptedProvider struct {
	id        string
	ctxWindow int
	replies   []llm.ChatResponse
	errs      []error
	turn      int
	seen      []llm.ChatRequest
}

func (p *scriptedProvider) ID() string             { return p.id }
func (p *scriptedProvider) Kind() llm.ProviderKind { return llm.KindOpenAI }
func (p *scriptedProvider) DefaultModel() string   { return "mock-model" }
func (p *scriptedProvider) ContextWindow(string) int {
	if p.ctxWindow > 0 {
		return p.ctxWindow
	}
	return 128000
}
func (p *scriptedProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.seen = append(p.seen, req)
	idx := p.turn
	p.turn++
	if idx < len(p.errs) && p.errs[idx] != nil {
		return llm.ChatResponse{}, p.errs[idx]
	}
	if idx >= len(p.replies) {
		return llm.ChatResponse{Content: "done"}, nil
	}
	return p.replies[idx], nil
}

func TestExtractCommandsMCPAndSubagent(t *testing.T) {
	reply := strings.Join([]string{
		`@@MCP context7.query-docs {"query":"hooks"}`,
		`@@TOOL mcp:github.get_issue {"number":7}`,
		`@@SUBAGENT {"role":"researcher","task":"inspect auth","readOnly":true,"isolate":"none"}`,
	}, "\n")
	cmds, err := ExtractCommands(reply)
	if err != nil {
		t.Fatalf("ExtractCommands: %v", err)
	}
	if len(cmds) != 3 {
		t.Fatalf("expected 3 cmds, got %d: %+v", len(cmds), cmds)
	}
	if cmds[0].Op != "mcp.call" || cmds[0].Name != "context7.query-docs" {
		t.Fatalf("unexpected cmd[0]: %+v", cmds[0])
	}
	if cmds[1].Op != "plugin.tool" || cmds[1].Name != "mcp:github.get_issue" {
		t.Fatalf("unexpected cmd[1]: %+v", cmds[1])
	}
	if cmds[2].Op != "subagent.spawn" || cmds[2].Role != "researcher" || !cmds[2].ReadOnly {
		t.Fatalf("unexpected cmd[2]: %+v", cmds[2])
	}
}

func TestProviderRunnerNativeToolCallingMCPSubagentAndApproval(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	prov := &scriptedProvider{
		id: "mock",
		replies: []llm.ChatResponse{
			{
				Model: "mock-model",
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "write_file", Arguments: `{"path":"hello.txt","content":"world"}`},
					{ID: "c2", Name: "mcp_call", Arguments: `{"server":"docs","tool":"search","argsJson":"{\"q\":\"go\"}"}`},
					{ID: "c3", Name: "spawn_subagent", Arguments: `{"role":"reviewer","task":"check hello.txt","readOnly":true}`},
				},
				Usage: llm.Usage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			},
			{
				Model:   "mock-model",
				Content: "All tasks completed.",
				Usage:   llm.Usage{InputTokens: 140, OutputTokens: 15, TotalTokens: 155},
			},
		},
	}

	var mcpCalled, subCalled bool
	pr := NewProviderRunner(ws, RoomHooks{
		Authorize: func(_ context.Context, _ AuthRequest) (bool, string) {
			return true, ""
		},
		CallMCP: func(_ context.Context, server, tool, _ string) (string, error) {
			mcpCalled = server == "docs" && tool == "search"
			return "doc-result", nil
		},
		SpawnSubagent: func(_ context.Context, req SubagentRequest) (SubagentResult, error) {
			subCalled = req.Role == "reviewer" && req.ReadOnly && req.Depth == 1
			return SubagentResult{ID: "sub-1", Role: req.Role, Status: "completed", Summary: "looks good"}, nil
		},
	})

	res, err := pr.Run(context.Background(), ProviderRunConfig{
		Provider:      prov,
		Room:          "default",
		Actor:         "coder",
		Root:          root,
		Prompt:        "create file and review",
		Mode:          "sandbox",
		AllowSubagent: true,
	})
	if err != nil {
		t.Fatalf("ProviderRunner.Run: %v", err)
	}
	if res.Summary != "All tasks completed." || res.Turns != 2 || res.OpsExecuted != 3 {
		t.Fatalf("unexpected run result: %+v", res)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 280 {
		t.Fatalf("unexpected aggregated usage: %+v", res.Usage)
	}
	if !mcpCalled || !subCalled {
		t.Fatalf("expected mcpCalled=%v subCalled=%v", mcpCalled, subCalled)
	}
	raw, rErr := os.ReadFile(filepath.Join(root, "hello.txt"))
	if rErr != nil || string(raw) != "world" {
		t.Fatalf("expected hello.txt='world', got %q err=%v", string(raw), rErr)
	}
}

func TestProviderRunnerParallelSubagentFanOut(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	prov := &scriptedProvider{
		id: "mock-fanout",
		replies: []llm.ChatResponse{
			{
				Model: "mock-model",
				ToolCalls: []llm.ToolCall{
					{ID: "s1", Name: "spawn_subagent", Arguments: `{"role":"r1","task":"t1","readOnly":true}`},
					{ID: "s2", Name: "spawn_subagent", Arguments: `{"role":"r2","task":"t2","readOnly":true}`},
					{ID: "s3", Name: "spawn_subagent", Arguments: `{"role":"r3","task":"t3","readOnly":true}`},
					{ID: "s4", Name: "spawn_subagent", Arguments: `{"role":"r4","task":"t4","readOnly":true}`},
					{ID: "s5", Name: "spawn_subagent", Arguments: `{"role":"r5","task":"t5","readOnly":true}`},
				},
			},
			{Model: "mock-model", Content: "All 5 subagents aggregated."},
		},
	}

	var cur, peak atomic.Int32
	pr := NewProviderRunner(ws, RoomHooks{
		SpawnSubagent: func(_ context.Context, req SubagentRequest) (SubagentResult, error) {
			n := cur.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(80 * time.Millisecond)
			cur.Add(-1)
			return SubagentResult{ID: "sub-" + req.Role, Role: req.Role, Status: "completed", Summary: "done-" + req.Role}, nil
		},
	})

	res, err := pr.Run(context.Background(), ProviderRunConfig{
		Provider:      prov,
		Room:          "default",
		Actor:         "lead",
		Root:          root,
		Prompt:        "fan out 5 tasks",
		Mode:          "sandbox",
		AllowSubagent: true,
	})
	if err != nil {
		t.Fatalf("ProviderRunner.Run: %v", err)
	}
	if peak.Load() < 2 {
		t.Fatalf("expected parallel fan-out (peak >= 2), got peak=%d", peak.Load())
	}
	if len(res.Steps) != 6 { // 5 tool steps + 1 final reply
		t.Fatalf("expected 6 steps, got %d", len(res.Steps))
	}
	// Verify original order preserved in recorded steps.
	for i, wantRole := range []string{"r1", "r2", "r3", "r4", "r5"} {
		if res.Steps[i].Command != wantRole {
			t.Fatalf("step %d order mismatch: want %s got %s", i, wantRole, res.Steps[i].Command)
		}
	}
}

func TestCompliantMultiStageCompactionPreservesToolPairsAndRecoversOverflow(t *testing.T) {
	big := strings.Repeat("line of output\n", 200)
	msgs := []llm.Message{
		{Role: "user", Content: "start"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Name: "read_file", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "t1", Name: "read_file", Content: big},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t2", Name: "read_file", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "t2", Name: "read_file", Content: big},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t3", Name: "read_file", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "t3", Name: "read_file", Content: big},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t4", Name: "read_file", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "t4", Name: "read_file", Content: big},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t5", Name: "read_file", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "t5", Name: "read_file", Content: big},
	}
	pruned, count := PruneOldToolOutputs(msgs, 4, 500)
	if count != 1 || !strings.HasPrefix(pruned[2].Content, "[pruned tool output:") {
		t.Fatalf("expected oldest tool output pruned, count=%d content=%q", count, pruned[2].Content[:40])
	}
	if pruned[4].Content != big {
		t.Fatalf("expected 4 most recent tool outputs kept verbatim")
	}

	older, recent := SplitMessagesForCompaction(msgs, 2000)
	if len(older) == 0 || len(recent) == 0 {
		t.Fatalf("expected non-empty split: older=%d recent=%d", len(older), len(recent))
	}
	if recent[0].Role == "tool" {
		t.Fatalf("invalid split: recent starts with orphaned tool message")
	}
	if lastOld := older[len(older)-1]; lastOld.Role == "assistant" && len(lastOld.ToolCalls) > 0 {
		t.Fatalf("invalid split: older ends with dangling assistant tool_calls")
	}

	root := t.TempDir()
	ws, _ := NewWorkspace(root)
	prov := &scriptedProvider{
		id:        "overflow-mock",
		ctxWindow: 128000,
		errs:      []error{errors.New("HTTP 400: context_length_exceeded: too many tokens"), nil, nil},
		replies: []llm.ChatResponse{
			{},
			{Content: "## Goal\nRecovered summary."},
			{Content: "Recovered cleanly after compaction."},
		},
	}
	pr := NewProviderRunner(ws, RoomHooks{})
	res, err := pr.Run(context.Background(), ProviderRunConfig{
		Provider: prov,
		Room:     "default",
		Actor:    "coder",
		Root:     root,
		History: []llm.Message{
			{Role: "user", Content: strings.Repeat("history-turn-1 ", 50)},
			{Role: "assistant", Content: strings.Repeat("answer-1 ", 50)},
			{Role: "user", Content: strings.Repeat("history-turn-2 ", 50)},
			{Role: "assistant", Content: strings.Repeat("answer-2 ", 50)},
		},
		Prompt: "continue now",
		Mode:   "sandbox",
	})
	if err != nil {
		t.Fatalf("expected overflow recovery to succeed, got %v", err)
	}
	if !res.Compacted || res.Summary != "Recovered cleanly after compaction." {
		t.Fatalf("unexpected overflow recovery result: %+v", res)
	}
}

func TestDynamicMCPToolSchemaExpansionDiffPreviewAndCheckpointRollback(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	origPath := filepath.Join(root, "app.txt")
	_ = os.WriteFile(origPath, []byte("line1\nold-value\nline3\n"), 0o644)

	cp := NewTurnCheckpoint("default:coder", "default", "coder", root, "edit and create")
	ws.Checkpoint = cp

	prov := &scriptedProvider{
		id: "mcp-diff-mock",
		replies: []llm.ChatResponse{
			{
				ToolCalls: []llm.ToolCall{
					{ID: "m1", Name: "mcp__docs__lookup", Arguments: `{"topic":"go"}`},
					{ID: "e1", Name: "edit_file", Arguments: `{"path":"app.txt","old":"old-value","new":"new-value"}`},
					{ID: "w1", Name: "write_file", Arguments: `{"path":"brand_new.txt","content":"hello"}`},
				},
			},
			{Content: "Updated app.txt and created brand_new.txt"},
		},
	}

	var sawEditDiff bool
	var sawReadOnlyMCP bool
	pr := NewProviderRunner(ws, RoomHooks{
		Authorize: func(_ context.Context, req AuthRequest) (bool, string) {
			if req.Op == "edit" && strings.Contains(req.Detail, "-old-value") && strings.Contains(req.Detail, "+new-value") {
				sawEditDiff = true
			}
			if req.Op == "mcp.call" && req.ReadOnlyHint {
				sawReadOnlyMCP = true
			}
			return true, ""
		},
		CallMCP: func(_ context.Context, server, tool, _ string) (string, error) {
			if server == "docs" && tool == "lookup" {
				return "go-doc-ok", nil
			}
			return "", errors.New("unexpected mcp target")
		},
	})

	_, err = pr.Run(context.Background(), ProviderRunConfig{
		Provider: prov,
		Room:     "default",
		Actor:    "coder",
		Root:     root,
		Prompt:   "lookup and edit",
		Mode:     "sandbox",
		ExtraMCPTools: []DynamicMCPTool{{
			Server:       "docs",
			MCPTool:      "lookup",
			Description:  "Lookup docs",
			InputSchema:  json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string"}}}`),
			ReadOnlyHint: true,
		}},
	})
	if err != nil {
		t.Fatalf("ProviderRunner.Run: %v", err)
	}
	if !sawEditDiff {
		t.Fatalf("expected unified diff preview in Authorize detail for edit_file")
	}
	if !sawReadOnlyMCP {
		t.Fatalf("expected ReadOnlyHint propagated from auto-expanded MCP tool")
	}

	cpStore := NewCheckpointStore(t.TempDir())
	if err := cpStore.Save(cp); err != nil {
		t.Fatalf("Save checkpoint: %v", err)
	}
	rb, err := cpStore.Rollback("default:coder", cp.ID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(rb.Restored) != 1 || len(rb.Recycled) != 1 {
		t.Fatalf("expected 1 restored + 1 recycled, got %+v", rb)
	}
	afterOrig, _ := os.ReadFile(origPath)
	if string(afterOrig) != "line1\nold-value\nline3\n" {
		t.Fatalf("app.txt was not restored: %q", string(afterOrig))
	}
	if _, statErr := os.Stat(filepath.Join(root, "brand_new.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected newly created brand_new.txt recycled on rollback")
	}
}
