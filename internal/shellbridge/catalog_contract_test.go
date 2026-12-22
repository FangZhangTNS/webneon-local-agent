package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"webllm-local-agent/internal/llm"
)

func TestDirectoryExamplesAndBackendParity(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("Overview\nTODO\nnotes"), 0600); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, d := range catalog {
		for _, key := range []string{d.Name, d.NativeName} {
			if key != "" {
				if seen[key] {
					t.Fatalf("duplicate tool %s", key)
				}
				seen[key] = true
			}
		}
		if _, err := ws.ValidateTools(d.Example, ""); err != nil {
			t.Fatalf("%s invalid example: %v", d.Name, err)
		}
		if !d.offline() {
			continue
		}
		var params map[string]json.RawMessage
		if err := json.Unmarshal(d.Example, &params); err != nil {
			t.Fatal(err)
		}
		delete(params, "op")
		raw, _ := json.Marshal(params)
		local, err := ws.CallTool(t.Context(), "review", d.Name, raw)
		if err != nil {
			t.Fatalf("%s: %v", d.Name, err)
		}
		expected, _ := json.Marshal(local.Data)
		provider := &scriptedProvider{id: "test", replies: []llm.ChatResponse{{ToolCalls: []llm.ToolCall{{ID: "a", Name: d.NativeName, Arguments: string(raw)}}}, {Content: "done"}}}
		native, err := NewProviderRunner(ws, RoomHooks{}).Run(t.Context(), ProviderRunConfig{Provider: provider, Prompt: "inspect", Preset: "review", Mode: "sandbox", MaxTurns: 2})
		if err != nil || native.OpsExecuted != 1 || len(native.Steps) < 1 || native.Steps[0].Output != string(expected) {
			t.Fatalf("%s native mismatch: %+v %v", d.Name, native, err)
		}
		ext := &scriptedPollExt{polls: []map[string]any{{"state": "done", "uqCount": 1, "respCount": 1, "msgText": "@@BRIDGE " + string(d.Example) + "\n@@DONE finished"}}}
		result, err := NewRunner(ext, ws, RoomHooks{}).Run(t.Context(), RunConfig{Mode: "sandbox", Preset: "review", Prompt: "inspect", MaxTurns: 1, PollInterval: time.Millisecond, TurnTimeout: time.Second})
		if err != nil || result.OpsExecuted != 1 || len(result.Steps) < 1 || result.Steps[0].Output != string(expected) {
			t.Fatalf("%s web mismatch: %+v %v", d.Name, result, err)
		}
	}
}

func TestToolPagesPreserveUTF8AndDoNotSkipResults(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&source, "\u6761\u76ee %d %s\n", i, strings.Repeat("<>\u4e2d\u6587", 18))
	}
	if err := os.WriteFile(filepath.Join(ws.Root, "notes.txt"), []byte(source.String()), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(op string, params map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(params)
		out, err := ws.CallTool(t.Context(), "review", op, raw)
		encoded, _ := json.Marshal(out)
		if err != nil || len(encoded) > MaxResultChars || !utf8.Valid(encoded) {
			t.Fatalf("%s: %d bytes %v", op, len(encoded), err)
		}
		return out.Data
	}
	var joined strings.Builder
	for line := 1; ; {
		data := call("read", map[string]any{"path": "notes.txt", "startLine": line})
		joined.WriteString(data["content"].(string))
		if data["truncated"] != true {
			break
		}
		next, ok := data["nextLine"].(int)
		if !ok || next <= line || next > 150 {
			t.Fatal("invalid read continuation", next)
		}
		line = next
	}
	if joined.String() != source.String() {
		t.Fatal("paged read changed content")
	}
	offset := 0
	for {
		data := call("search", map[string]any{"pattern": "\u6761\u76ee", "offset": offset, "contextLines": 2})
		for _, hit := range data["hits"].([]map[string]any) {
			offset++
			if hit["line"] != offset || hit["startLine"] != max(1, offset-2) || hit["endLine"] != min(151, offset+2) {
				t.Fatal("misaligned search hit", offset, hit)
			}
		}
		if data["truncated"] != true {
			break
		}
		if data["nextOffset"] != offset || offset == 0 || offset >= 150 {
			t.Fatal("invalid search continuation", offset)
		}
	}
	if offset != 150 {
		t.Fatal("missing search results", offset)
	}
}

func TestToolTimeoutDoesNotStartLaterWrites(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		r := NewRunner(nil, ws, RoomHooks{RunTool: func(ctx context.Context, _, _ string) (string, error) { <-ctx.Done(); return "", ctx.Err() }})
		var states, receipts []string
		cfg := RunConfig{StepTimeout: 2 * time.Second, OnOperation: func(_, _ int, _, _, status string) error { receipts = append(receipts, status); return nil }}
		var result RunResult
		cmds := []Command{{Op: "plugin.tool", Name: "slow"}, {Op: "append", Path: "side.txt", Content: "unexpected"}}
		_, err := r.runBatch(t.Context(), "test", cfg, "sandbox", nil, cmds, 1, &result, func(step BridgeStepEvent) { states = append(states, step.Status) })
		if !errors.Is(err, context.DeadlineExceeded) || result.OpsExecuted != 1 || time.Since(start) != 2*time.Second || strings.Join(states, ",") != "unknown,not_started" || strings.Join(receipts, ",") != "started,unknown" {
			t.Fatal(err, result, states, receipts)
		}
	})
	if _, err := os.Stat(filepath.Join(ws.Root, "side.txt")); !os.IsNotExist(err) {
		t.Fatal("write after timeout")
	}
}

func TestBatchValidationBeforeAnyWrite(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	first := `{"op":"write","path":"test.txt","content":"unexpected"}`
	for _, suffix := range []string{`{"op":"read","path":"../other"}`, `{"op":"read","path":"x","path":"y"}`, `{"op":"read","path":"x","invalid":1}`, `{"op":"sh","script":"pwd"}`, `{"op":"done"},` + first, strings.Repeat(first+",", 9) + first} {
		batch := "[" + first + "," + suffix + "]"
		if _, err := ws.ValidateTools([]byte(batch), "edit"); err == nil {
			t.Fatalf("accepted invalid batch %s", batch)
		}
		ext := &scriptedPollExt{polls: []map[string]any{{"state": "done", "uqCount": 1, "respCount": 1, "msgText": "@@BRIDGE " + batch}}}
		result, err := NewRunner(ext, ws, RoomHooks{}).Run(t.Context(), RunConfig{Mode: "sandbox", Preset: "edit", Prompt: "edit", MaxTurns: 1, PollInterval: time.Millisecond, TurnTimeout: time.Second})
		if err == nil || result.OpsExecuted != 0 || len(result.Steps) != 0 {
			t.Fatalf("%s executed: %+v %v", batch, result, err)
		}
	}
	p := &scriptedProvider{id: "test", replies: []llm.ChatResponse{{ToolCalls: []llm.ToolCall{{ID: "1", Name: "write_file", Arguments: `{"path":"test.txt","content":"bad"}`}, {ID: "2", Name: "read_file", Arguments: `{"path":"x","startLine":-1}`}}}}}
	result, err := NewProviderRunner(ws, RoomHooks{}).Run(t.Context(), ProviderRunConfig{Provider: p, Prompt: "test", Preset: "edit", Mode: "sandbox"})
	if err != nil || result.OpsExecuted != 0 {
		t.Fatal(result, err)
	}
	r := NewRunner(nil, ws, RoomHooks{})
	cmd := Command{Op: "write", Path: "test.txt", Content: "bad"}
	rejected := r.runOp(t.Context(), "slot", RunConfig{OnOperation: func(int, int, string, string, string) error { return fmt.Errorf("journal unavailable") }}, "sandbox", nil, cmd, 1, 1)
	if rejected.fatal == nil || rejected.ErrorCode != "OP_RECEIPT_UNKNOWN" {
		t.Fatal(rejected)
	}
	if _, err := os.Stat(filepath.Join(root, "test.txt")); !os.IsNotExist(err) {
		t.Fatal("write before validation or receipt")
	}
}

func TestReadOnlyStepTimeoutIsNonFatalAndSearchSkipsBinaryExts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "audio.wav"), []byte("MATCH_IN_WAV\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("MATCH_IN_TXT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ws.searchPage(t.Context(), Command{Pattern: "MATCH_IN_"})
	if err != nil {
		t.Fatal(err)
	}
	hits, _ := res["hits"].([]map[string]any)
	if len(hits) != 1 || hits[0]["path"] != "notes.txt" {
		t.Fatalf("expected only notes.txt hit (skipping .wav), got %+v", hits)
	}

	// Simulate an already-expired read-only step timeout while the parent job context is still alive.
	r := NewRunner(nil, ws, RoomHooks{})
	expiredStepCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	opCtx := context.WithValue(expiredStepCtx, readStepParentCtxKey{}, t.Context())
	out := r.runOp(opCtx, "slot", RunConfig{}, "sandbox", nil, Command{Op: "search", Pattern: "MATCH"}, 1, 1)
	if out.OK || out.fatal != nil || out.ErrorCode != "TOOL_TIMEOUT" {
		t.Fatalf("expected non-fatal TOOL_TIMEOUT on pre-expired read step, got %+v", out)
	}

	// Simulate mid-execution read-only step timeout: must return non-fatal TOOL_TIMEOUT and failed (not unknown) receipt.
	var receipts []string
	stepCtx, stepCancel := context.WithCancel(t.Context())
	wrapped := context.WithValue(stepCtx, readStepParentCtxKey{}, t.Context())
	cfg2 := RunConfig{OnOperation: func(_, _ int, _, _, status string) error {
		receipts = append(receipts, status)
		if status == "started" {
			stepCancel()
		}
		return nil
	}}
	out2 := r.runOp(wrapped, "slot", cfg2, "sandbox", nil, Command{Op: "search", Pattern: "MATCH"}, 1, 1)
	if out2.OK || out2.fatal != nil || out2.ErrorCode != "TOOL_TIMEOUT" {
		t.Fatalf("expected non-fatal TOOL_TIMEOUT on mid-execution read step, got %+v", out2)
	}
	if strings.Join(receipts, ",") != "started,failed" {
		t.Fatalf("expected started,failed receipts (not unknown), got %v", receipts)
	}
}
