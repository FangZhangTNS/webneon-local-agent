package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

func resolveSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), "env:") {
		envName := strings.TrimSpace(s[4:])
		if envName == "" {
			return ""
		}
		return strings.TrimSpace(os.Getenv(envName))
	}
	return s
}

func maskAPIKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "env:") {
		return s
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "..." + s[len(s)-4:]
}

func httpClientFor(timeoutSec int) *http.Client {
	if timeoutSec <= 0 {
		timeoutSec = 180
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	return &http.Client{Timeout: time.Duration(timeoutSec) * time.Second}
}

func readBodyLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}

// --- OpenAI / OpenAI-compatible / Ollama driver ---

type openAIProvider struct {
	cfg    ProviderConfig
	client *http.Client
}

func newOpenAIProvider(cfg ProviderConfig) *openAIProvider {
	return &openAIProvider{
		cfg:    cfg,
		client: httpClientFor(cfg.TimeoutSec),
	}
}

func (p *openAIProvider) ID() string           { return p.cfg.ID }
func (p *openAIProvider) Kind() ProviderKind   { return p.cfg.Kind }
func (p *openAIProvider) DefaultModel() string { return strings.TrimSpace(p.cfg.DefaultModel) }
func (p *openAIProvider) ContextWindow(model string) int {
	if strings.TrimSpace(model) == "" {
		model = p.DefaultModel()
	}
	return InferContextWindow(p.cfg.Kind, model, p.cfg.ContextWindow)
}

func (p *openAIProvider) endpointURL() string {
	base := strings.TrimRight(strings.TrimSpace(p.cfg.BaseURL), "/")
	if base == "" {
		if p.cfg.Kind == KindOllama {
			base = "http://127.0.0.1:11434/v1"
		} else {
			base = "https://api.openai.com/v1"
		}
	}
	if strings.HasSuffix(strings.ToLower(base), "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

func (p *openAIProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.DefaultModel()
	}
	if model == "" {
		return ChatResponse{}, fmt.Errorf("PROVIDER_MISSING_MODEL: provider %q has no model configured", p.cfg.ID)
	}

	var wireMsgs []map[string]any
	if sys := strings.TrimSpace(req.System); sys != "" {
		wireMsgs = append(wireMsgs, map[string]any{
			"role":    "system",
			"content": sys,
		})
	}
	for _, m := range req.Messages {
		item := map[string]any{
			"role": m.Role,
		}
		if len(m.Images) > 0 && m.Role == "user" {
			parts := make([]map[string]any, 0, len(m.Images)+1)
			if strings.TrimSpace(m.Content) != "" {
				parts = append(parts, map[string]any{
					"type": "text",
					"text": m.Content,
				})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": fmt.Sprintf("data:%s;base64,%s", img.MimeType, img.Base64),
					},
				})
			}
			item["content"] = parts
		} else if m.Content != "" || len(m.ToolCalls) == 0 {
			item["content"] = m.Content
		}
		if m.Role == "tool" {
			item["tool_call_id"] = m.ToolCallID
			if m.Name != "" {
				item["name"] = m.Name
			}
		}
		if len(m.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				args := strings.TrimSpace(tc.Arguments)
				if args == "" {
					args = "{}"
				}
				calls = append(calls, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": args,
					},
				})
			}
			item["tool_calls"] = calls
		}
		wireMsgs = append(wireMsgs, item)
	}

	streaming := req.OnDelta != nil
	payload := map[string]any{
		"model":    model,
		"messages": wireMsgs,
	}
	if streaming {
		payload["stream"] = true
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  json.RawMessage(defaultJSONSchema(t.Parameters)),
				},
			})
		}
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ChatResponse{}, err
	}
	resp, err := doWithRetry(ctx, p.client, p.cfg.ID, func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpointURL(), bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if streaming {
			httpReq.Header.Set("Accept", "text/event-stream, application/json")
		}
		if key := resolveSecret(p.cfg.APIKey); key != "" {
			httpReq.Header.Set("Authorization", "Bearer "+key)
		}
		for k, v := range p.cfg.Headers {
			if strings.TrimSpace(k) != "" {
				httpReq.Header.Set(k, resolveSecret(v))
			}
		}
		return httpReq, nil
	})
	if err != nil {
		return ChatResponse{}, err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if streaming && strings.Contains(ct, "text/event-stream") {
		return p.parseOpenAIStream(io.LimitReader(resp.Body, 32<<20), model, req.OnDelta)
	}

	raw, err := readBodyLimited(resp.Body, 16<<20)
	if err != nil {
		return ChatResponse{}, err
	}
	out, err := p.decodeOpenAIJSON(raw, model)
	if err == nil && req.OnDelta != nil && out.Content != "" {
		req.OnDelta(out.Content)
	}
	return out, err
}

func (p *openAIProvider) parseOpenAIStream(r io.Reader, fallbackModel string, onDelta func(string)) (ChatResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var contentBuf strings.Builder
	type partialCall struct {
		id   string
		name string
		args strings.Builder
	}
	callsByIdx := map[int]*partialCall{}
	out := ChatResponse{Model: fallbackModel}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Model string `json:"model"`
			Error *struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Error != nil && strings.TrimSpace(chunk.Error.Message) != "" {
			return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %s", p.cfg.ID, chunk.Error.Message)
		}
		if chunk.Model != "" {
			out.Model = chunk.Model
		}
		if chunk.Usage != nil {
			out.Usage = Usage{
				InputTokens:  chunk.Usage.PromptTokens,
				OutputTokens: chunk.Usage.CompletionTokens,
				TotalTokens:  chunk.Usage.TotalTokens,
			}
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				out.StopReason = ch.FinishReason
			}
			if ch.Delta.Content != "" {
				contentBuf.WriteString(ch.Delta.Content)
				if onDelta != nil {
					onDelta(ch.Delta.Content)
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				pc := callsByIdx[tc.Index]
				if pc == nil {
					pc = &partialCall{}
					callsByIdx[tc.Index] = pc
				}
				if tc.ID != "" {
					pc.id = tc.ID
				}
				if tc.Function.Name != "" {
					pc.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					pc.args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %w", p.cfg.ID, err)
	}
	out.Content = contentBuf.String()
	if len(callsByIdx) > 0 {
		indices := make([]int, 0, len(callsByIdx))
		for k := range callsByIdx {
			indices = append(indices, k)
		}
		sort.Ints(indices)
		for i, idx := range indices {
			pc := callsByIdx[idx]
			id := strings.TrimSpace(pc.id)
			if id == "" {
				id = fmt.Sprintf("call_%d", i+1)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        id,
				Name:      strings.TrimSpace(pc.name),
				Arguments: strings.TrimSpace(pc.args.String()),
			})
		}
	}
	if out.Content == "" && len(out.ToolCalls) == 0 && out.StopReason == "" {
		return out, fmt.Errorf("PROVIDER_EMPTY_RESPONSE (%s): empty SSE stream", p.cfg.ID)
	}
	return out, nil
}

func (p *openAIProvider) decodeOpenAIJSON(raw []byte, fallbackModel string) (ChatResponse, error) {
	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   any `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("PROVIDER_DECODE_ERROR (%s): %w", p.cfg.ID, err)
	}
	if len(parsed.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("PROVIDER_EMPTY_RESPONSE (%s): no choices returned", p.cfg.ID)
	}

	ch := parsed.Choices[0]
	out := ChatResponse{
		Content:    extractOpenAIContent(ch.Message.Content),
		StopReason: ch.FinishReason,
		Model:      parsed.Model,
		Usage: Usage{
			InputTokens:  parsed.Usage.PromptTokens,
			OutputTokens: parsed.Usage.CompletionTokens,
			TotalTokens:  parsed.Usage.TotalTokens,
		},
	}
	if out.Model == "" {
		out.Model = fallbackModel
	}
	for i, tc := range ch.Message.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        id,
			Name:      strings.TrimSpace(tc.Function.Name),
			Arguments: strings.TrimSpace(tc.Function.Arguments),
		})
	}
	return out, nil
}

func extractOpenAIContent(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok && txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}
