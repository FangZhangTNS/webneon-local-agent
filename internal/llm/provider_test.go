package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOpenAIProviderToolCallingAndUsage(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if req["model"] != "gpt-test" {
			t.Fatalf("unexpected model: %v", req["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"gpt-test",
			"choices":[{
				"finish_reason":"tool_calls",
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[{
						"id":"call_1",
						"type":"function",
						"function":{"name":"read_file","arguments":"{\"path\":\"README.md\"}"}
					}]
				}
			}],
			"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}
		}`))
	}))
	defer srv.Close()

	t.Setenv("WLA_TEST_OPENAI_KEY", "fixture-provider-key")
	p, err := NewProvider(ProviderConfig{
		ID:           "oa",
		Kind:         KindOpenAI,
		BaseURL:      srv.URL + "/v1",
		APIKey:       "env:WLA_TEST_OPENAI_KEY",
		DefaultModel: "gpt-test",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	resp, err := p.Chat(context.Background(), ChatRequest{
		System:   "You are helpful.",
		Messages: []Message{{Role: "user", Content: "Read README"}},
		Tools:    []ToolDef{{Name: "read_file", Description: "Read file"}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotAuth != "Bearer "+"fixture-provider-key" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.TotalTokens != 150 || resp.Usage.InputTokens != 120 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestAnthropicAndGeminiDrivers(t *testing.T) {
	antSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "ant-key" {
			t.Fatalf("missing x-api-key")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"claude-test",
			"stop_reason":"tool_use",
			"content":[
				{"type":"text","text":"Checking file"},
				{"type":"tool_use","id":"toolu_1","name":"list_files","input":{"path":"."}}
			],
			"usage":{"input_tokens":50,"output_tokens":20}
		}`))
	}))
	defer antSrv.Close()

	ap, err := NewProvider(ProviderConfig{
		ID:           "ant",
		Kind:         KindAnthropic,
		BaseURL:      antSrv.URL,
		APIKey:       "ant-key",
		DefaultModel: "claude-test",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider anthropic: %v", err)
	}
	aresp, err := ap.Chat(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "ls"}},
		Tools:    []ToolDef{{Name: "list_files"}},
	})
	if err != nil {
		t.Fatalf("anthropic Chat: %v", err)
	}
	if len(aresp.ToolCalls) != 1 || aresp.ToolCalls[0].Name != "list_files" || aresp.Usage.TotalTokens != 70 {
		t.Fatalf("unexpected anthropic response: %+v", aresp)
	}

	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "gem-key" {
			t.Errorf("missing x-goog-api-key header: got=%q", r.Header.Get("x-goog-api-key"))
		}
		if strings.Contains(r.URL.RawQuery, "gem-key") {
			t.Errorf("gemini api key must not leak in URL query: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{
				"finishReason":"STOP",
				"content":{"parts":[
					{"functionCall":{"name":"search_files","args":{"pattern":"TODO"}}}
				]}
			}],
			"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":10,"totalTokenCount":50}
		}`))
	}))
	defer gemSrv.Close()

	gp, err := NewProvider(ProviderConfig{
		ID:           "gem",
		Kind:         KindGemini,
		BaseURL:      gemSrv.URL,
		APIKey:       "gem-key",
		DefaultModel: "gemini-2.5-pro",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider gemini: %v", err)
	}
	gresp, err := gp.Chat(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "find todo"}},
		Tools:    []ToolDef{{Name: "search_files"}},
	})
	if err != nil {
		t.Fatalf("gemini Chat: %v", err)
	}
	if len(gresp.ToolCalls) != 1 || gresp.ToolCalls[0].Name != "search_files" || gresp.Usage.TotalTokens != 50 {
		t.Fatalf("unexpected gemini response: %+v", gresp)
	}
}

func TestStorePersistenceAndSecretMasking(t *testing.T) {
	dir := t.TempDir()
	st := OpenStore(dir)
	sum, err := st.Upsert(ProviderConfig{
		ID:           "my-openai",
		Kind:         KindOpenAI,
		APIKey:       "fixture-provider-key",
		DefaultModel: "gpt-4o-mini",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if sum.APIKeyHint == "fixture-provider-key" || !strings.Contains(sum.APIKeyHint, "...") {
		t.Fatalf("expected masked api key hint, got %q", sum.APIKeyHint)
	}
	if err := st.SetDefault("my-openai"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}

	reloaded := OpenStore(dir)
	list, defID := reloaded.ListSummaries()
	if defID != "my-openai" || len(list) != 1 {
		t.Fatalf("unexpected reload state: def=%q len=%d", defID, len(list))
	}
}

func TestOpenAIStreamingRetryAndVision(t *testing.T) {
	var attempts atomic.Int32
	var sawImageURL bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if rawBytes, _ := json.Marshal(req); strings.Contains(string(rawBytes), "data:image/png;base64,iVBOR") {
			sawImageURL = true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"world\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"model\":\"gpt-4o\",\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":5,\"total_tokens\":25}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		ID:           "oa-stream",
		Kind:         KindOpenAI,
		BaseURL:      srv.URL + "/v1",
		DefaultModel: "gpt-4o",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	var deltas []string
	resp, err := p.Chat(context.Background(), ChatRequest{
		Messages: []Message{{
			Role:    "user",
			Content: "Describe screenshot",
			Images:  []ImageAttachment{{Filename: "s.png", MimeType: "image/png", Base64: "iVBORw0KGgo="}},
		}},
		OnDelta: func(chunk string) {
			deltas = append(deltas, chunk)
		},
	})
	if err != nil {
		t.Fatalf("Chat streaming+retry: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 1 retry (2 total attempts), got %d", attempts.Load())
	}
	if !sawImageURL {
		t.Fatalf("expected vision image_url payload in request")
	}
	if resp.Content != "Hello world" || len(deltas) != 2 || resp.Usage.TotalTokens != 25 {
		t.Fatalf("unexpected stream result: resp=%+v deltas=%v", resp, deltas)
	}
}

func TestInferContextWindowAndOverflowDetection(t *testing.T) {
	if w := InferContextWindow(KindAnthropic, "claude-3-7-sonnet", 0); w != 200000 {
		t.Fatalf("expected 200000 for claude, got %d", w)
	}
	if w := InferContextWindow(KindOllama, "qwen2.5-coder", 0); w != 32768 {
		t.Fatalf("expected 32768 for ollama qwen, got %d", w)
	}
	if w := InferContextWindow(KindOpenAI, "custom", 65536); w != 65536 {
		t.Fatalf("expected explicit 65536, got %d", w)
	}
	if !IsContextOverflowError(errors.New("HTTP 400: maximum context length exceeded")) {
		t.Fatalf("expected overflow detection true")
	}
	if IsContextOverflowError(errors.New("HTTP 401: unauthorized")) {
		t.Fatalf("expected overflow detection false for auth error")
	}
}
