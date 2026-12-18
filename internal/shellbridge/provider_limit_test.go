package shellbridge

import (
	"strings"
	"testing"

	"webllm-local-agent/internal/llm"
)

func TestExplicitShellUnavailableStopsBothRunners(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"PATH", "ProgramFiles", "ProgramFiles(x86)", "HOME", "USERPROFILE", "WLA_BRIDGE_SHELL"} {
		t.Setenv(name, root)
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	p := &scriptedProvider{id: "fixture", replies: []llm.ChatResponse{{Content: "unexpected"}}}
	_, err = NewProviderRunner(ws, RoomHooks{}).Run(t.Context(), ProviderRunConfig{Provider: p, Preset: "shell", Prompt: "fixture"})
	if err == nil || !strings.HasPrefix(err.Error(), "SHELL_UNAVAILABLE:") || p.turn != 0 {
		t.Fatalf("provider turns=%d err=%v", p.turn, err)
	}
	ext := &mockExt{replies: []string{"unexpected"}}
	_, err = NewRunner(ext, ws, RoomHooks{}).Run(t.Context(), RunConfig{Preset: "shell", Prompt: "fixture", DisablePacing: true})
	if err == nil || !strings.HasPrefix(err.Error(), "SHELL_UNAVAILABLE:") || ext.sendCount != 0 {
		t.Fatalf("web sends=%d err=%v", ext.sendCount, err)
	}
}

func TestProviderOutputLimitStopsBeforeToolDispatch(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"length", "max_tokens", "MAX_TOKENS", "max_output_tokens"} {
		for _, withCall := range []bool{false, true} {
			reply := llm.ChatResponse{StopReason: reason, Content: "partial text", Usage: llm.Usage{TotalTokens: 123}}
			if withCall {
				reply.ToolCalls = []llm.ToolCall{{ID: "1", Name: "list_files", Arguments: `{}`}}
			}
			p := &scriptedProvider{id: "fixture", replies: []llm.ChatResponse{reply}}
			res, err := NewProviderRunner(ws, RoomHooks{}).Run(t.Context(), ProviderRunConfig{Provider: p, Prompt: "inspect", Preset: "review", Mode: "sandbox"})
			if err == nil || !strings.HasPrefix(err.Error(), "PROVIDER_OUTPUT_TRUNCATED:") || p.turn != 1 || res.LastReply != reply.Content || res.Summary != "" || res.Usage.TotalTokens != 123 || res.OpsExecuted != 0 || len(res.Steps) != 0 {
				t.Fatalf("reason=%s withCall=%v result=%+v err=%v", reason, withCall, res, err)
			}
		}
	}
}
