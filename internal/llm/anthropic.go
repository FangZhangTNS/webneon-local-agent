package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// --- Anthropic Messages API driver ---

type anthropicProvider struct {
	cfg    ProviderConfig
	client *http.Client
}

func newAnthropicProvider(cfg ProviderConfig) *anthropicProvider {
	return &anthropicProvider{
		cfg:    cfg,
		client: httpClientFor(cfg.TimeoutSec),
	}
}

func (p *anthropicProvider) ID() string           { return p.cfg.ID }
func (p *anthropicProvider) Kind() ProviderKind   { return KindAnthropic }
func (p *anthropicProvider) DefaultModel() string { return strings.TrimSpace(p.cfg.DefaultModel) }
func (p *anthropicProvider) ContextWindow(model string) int {
	if strings.TrimSpace(model) == "" {
		model = p.DefaultModel()
	}
	return InferContextWindow(KindAnthropic, model, p.cfg.ContextWindow)
}

func (p *anthropicProvider) endpointURL() string {
	base := strings.TrimRight(strings.TrimSpace(p.cfg.BaseURL), "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1/messages") {
		return base
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") {
		return base + "/messages"
	}
	return base + "/v1/messages"
}

func (p *anthropicProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.DefaultModel()
	}
	if model == "" {
		return ChatResponse{}, fmt.Errorf("PROVIDER_MISSING_MODEL: provider %q has no model configured", p.cfg.ID)
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}

	var sysParts []string
	if s := strings.TrimSpace(req.System); s != "" {
		sysParts = append(sysParts, s)
	}

	var wireMsgs []map[string]any
	appendUserBlocks := func(blocks []map[string]any) {
		if len(wireMsgs) > 0 && wireMsgs[len(wireMsgs)-1]["role"] == "user" {
			switch existing := wireMsgs[len(wireMsgs)-1]["content"].(type) {
			case []map[string]any:
				wireMsgs[len(wireMsgs)-1]["content"] = append(existing, blocks...)
				return
			case string:
				merged := make([]map[string]any, 0, len(blocks)+1)
				if existing != "" {
					merged = append(merged, map[string]any{"type": "text", "text": existing})
				}
				merged = append(merged, blocks...)
				wireMsgs[len(wireMsgs)-1]["content"] = merged
				return
			}
		}
		wireMsgs = append(wireMsgs, map[string]any{
			"role":    "user",
			"content": blocks,
		})
	}

	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				sysParts = append(sysParts, strings.TrimSpace(m.Content))
			}
		case "user":
			if len(m.Images) > 0 {
				blocks := make([]map[string]any, 0, len(m.Images)+1)
				for _, img := range m.Images {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": img.MimeType,
							"data":       img.Base64,
						},
					})
				}
				if strings.TrimSpace(m.Content) != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
				}
				appendUserBlocks(blocks)
			} else if len(wireMsgs) > 0 && wireMsgs[len(wireMsgs)-1]["role"] == "user" {
				appendUserBlocks([]map[string]any{{"type": "text", "text": m.Content}})
			} else {
				wireMsgs = append(wireMsgs, map[string]any{
					"role":    "user",
					"content": m.Content,
				})
			}
		case "assistant":
			var blocks []map[string]any
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				var inputObj map[string]any
				if strings.TrimSpace(tc.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Arguments), &inputObj)
				}
				if inputObj == nil {
					inputObj = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": inputObj,
				})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			}
			wireMsgs = append(wireMsgs, map[string]any{
				"role":    "assistant",
				"content": blocks,
			})
		case "tool":
			block := map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Content,
			}
			appendUserBlocks([]map[string]any{block})
		}
	}

	streaming := req.OnDelta != nil
	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages":   wireMsgs,
	}
	if streaming {
		payload["stream"] = true
	}
	if len(sysParts) > 0 {
		payload["system"] = strings.Join(sysParts, "\n\n")
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": json.RawMessage(defaultJSONSchema(t.Parameters)),
			})
		}
		payload["tools"] = tools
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
		httpReq.Header.Set("anthropic-version", "2023-06-01")
		if streaming {
			httpReq.Header.Set("Accept", "text/event-stream, application/json")
		}
		if key := resolveSecret(p.cfg.APIKey); key != "" {
			httpReq.Header.Set("x-api-key", key)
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
		return p.parseAnthropicStream(io.LimitReader(resp.Body, 32<<20), model, req.OnDelta)
	}

	raw, err := readBodyLimited(resp.Body, 16<<20)
	if err != nil {
		return ChatResponse{}, err
	}
	out, err := p.decodeAnthropicJSON(raw, model)
	if err == nil && req.OnDelta != nil && out.Content != "" {
		req.OnDelta(out.Content)
	}
	return out, err
}

func (p *anthropicProvider) parseAnthropicStream(r io.Reader, fallbackModel string, onDelta func(string)) (ChatResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var textBuf strings.Builder
	type partialTool struct {
		id           string
		name         string
		initialInput string
		args         strings.Builder
	}
	toolsByIdx := map[int]*partialTool{}
	out := ChatResponse{Model: fallbackModel}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		var ev struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
			Message *struct {
				Model string `json:"model"`
				Usage struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "error":
			msg := "stream error"
			if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
				msg = ev.Error.Type + ": " + ev.Error.Message
			}
			return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %s", p.cfg.ID, msg)
		case "message_start":
			if ev.Message != nil {
				if ev.Message.Model != "" {
					out.Model = ev.Message.Model
				}
				out.Usage.InputTokens += ev.Message.Usage.InputTokens
				out.Usage.OutputTokens += ev.Message.Usage.OutputTokens
			}
		case "content_block_start":
			if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
				initIn := strings.TrimSpace(string(ev.ContentBlock.Input))
				if initIn == "{}" || initIn == "null" {
					initIn = ""
				}
				toolsByIdx[ev.Index] = &partialTool{
					id:           ev.ContentBlock.ID,
					name:         ev.ContentBlock.Name,
					initialInput: initIn,
				}
			}
		case "content_block_delta":
			if ev.Delta != nil {
				switch ev.Delta.Type {
				case "text_delta":
					if ev.Delta.Text != "" {
						textBuf.WriteString(ev.Delta.Text)
						if onDelta != nil {
							onDelta(ev.Delta.Text)
						}
					}
				case "input_json_delta":
					if pt := toolsByIdx[ev.Index]; pt != nil {
						pt.args.WriteString(ev.Delta.PartialJSON)
					}
				}
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				out.StopReason = ev.Delta.StopReason
			}
			if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
				out.Usage.OutputTokens = ev.Usage.OutputTokens
			}
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %w", p.cfg.ID, err)
	}
	out.Content = textBuf.String()
	out.Usage.TotalTokens = out.Usage.InputTokens + out.Usage.OutputTokens
	if len(toolsByIdx) > 0 {
		indices := make([]int, 0, len(toolsByIdx))
		for idx := range toolsByIdx {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for i, idx := range indices {
			pt := toolsByIdx[idx]
			id := strings.TrimSpace(pt.id)
			if id == "" {
				id = fmt.Sprintf("toolu_%d", i+1)
			}
			args := strings.TrimSpace(pt.args.String())
			if args == "" {
				args = pt.initialInput
			}
			if args == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        id,
				Name:      strings.TrimSpace(pt.name),
				Arguments: args,
			})
		}
	}
	if out.Content == "" && len(out.ToolCalls) == 0 && out.StopReason == "" {
		return out, fmt.Errorf("PROVIDER_EMPTY_RESPONSE (%s): empty SSE stream", p.cfg.ID)
	}
	return out, nil
}

func (p *anthropicProvider) decodeAnthropicJSON(raw []byte, fallbackModel string) (ChatResponse, error) {
	var parsed struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("PROVIDER_DECODE_ERROR (%s): %w", p.cfg.ID, err)
	}

	var textParts []string
	var calls []ToolCall
	for i, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			if blk.Text != "" {
				textParts = append(textParts, blk.Text)
			}
		case "tool_use":
			id := strings.TrimSpace(blk.ID)
			if id == "" {
				id = fmt.Sprintf("toolu_%d", i+1)
			}
			args := strings.TrimSpace(string(blk.Input))
			if args == "" {
				args = "{}"
			}
			calls = append(calls, ToolCall{
				ID:        id,
				Name:      strings.TrimSpace(blk.Name),
				Arguments: args,
			})
		}
	}
	out := ChatResponse{
		Content:    strings.Join(textParts, "\n"),
		ToolCalls:  calls,
		StopReason: parsed.StopReason,
		Model:      parsed.Model,
		Usage: Usage{
			InputTokens:  parsed.Usage.InputTokens,
			OutputTokens: parsed.Usage.OutputTokens,
			TotalTokens:  parsed.Usage.InputTokens + parsed.Usage.OutputTokens,
		},
	}
	if out.Model == "" {
		out.Model = fallbackModel
	}
	return out, nil
}
