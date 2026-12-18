package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiMergesParallelToolResponsesAndUsesHeaderAuth(t *testing.T) {
	var capturedBody map[string]any
	var capturedHeader string
	var capturedQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeader = r.Header.Get("x-goog-api-key")
		capturedQuery = r.URL.RawQuery
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"merged ok"}]}}],
			"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}
		}`))
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		ID:           "gem-merge",
		Kind:         KindGemini,
		BaseURL:      srv.URL,
		APIKey:       "secret-gem-key",
		DefaultModel: "gemini-2.5-pro",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := p.Chat(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: "user", Content: "check two files"},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{ID: "c1", Name: "read_file", Arguments: `{"path":"a.txt"}`},
					{ID: "c2", Name: "read_file", Arguments: `{"path":"b.txt"}`},
				},
			},
			{Role: "tool", ToolCallID: "c1", Name: "read_file", Content: `{"ok":true,"data":"A"}`},
			{Role: "tool", ToolCallID: "c2", Name: "read_file", Content: `{"ok":true,"data":"B"}`},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "merged ok" {
		t.Fatalf("unexpected content: %q", resp.Content)
	}
	if capturedHeader != "secret-gem-key" || strings.Contains(capturedQuery, "secret-gem-key") {
		t.Fatalf("expected key in header only, header=%q query=%q", capturedHeader, capturedQuery)
	}

	contents, _ := capturedBody["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 content turns (user, model, merged user tool responses), got %d: %+v", len(contents), contents)
	}
	lastTurn, _ := contents[2].(map[string]any)
	parts, _ := lastTurn["parts"].([]any)
	if lastTurn["role"] != "user" || len(parts) != 2 {
		t.Fatalf("expected 2 merged functionResponse parts in one user turn, got %+v", lastTurn)
	}
}

func TestAnthropicMergesConsecutiveUserMessagesAndRejectsStreamError(t *testing.T) {
	var capturedMsgs []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		capturedMsgs, _ = body["messages"].([]any)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"server busy\"}}\n\n"))
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		ID:           "anth-err",
		Kind:         KindAnthropic,
		BaseURL:      srv.URL,
		APIKey:       "sk-ant-test",
		DefaultModel: "claude-sonnet-4-5",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	_, err = p.Chat(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: "user", Content: "compacted summary"},
			{Role: "user", Content: "actual user prompt"},
		},
		OnDelta: func(string) {},
	})
	if err == nil || !strings.Contains(err.Error(), "PROVIDER_STREAM_ERROR") {
		t.Fatalf("expected PROVIDER_STREAM_ERROR, got %v", err)
	}
	if len(capturedMsgs) != 1 {
		t.Fatalf("expected consecutive user messages to merge into 1, got %d: %+v", len(capturedMsgs), capturedMsgs)
	}
}
