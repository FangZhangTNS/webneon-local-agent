package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// --- Google Gemini REST API driver ---

type geminiProvider struct {
	cfg    ProviderConfig
	client *http.Client
}

func newGeminiProvider(cfg ProviderConfig) *geminiProvider {
	return &geminiProvider{
		cfg:    cfg,
		client: httpClientFor(cfg.TimeoutSec),
	}
}

func (p *geminiProvider) ID() string           { return p.cfg.ID }
func (p *geminiProvider) Kind() ProviderKind   { return KindGemini }
func (p *geminiProvider) DefaultModel() string { return strings.TrimSpace(p.cfg.DefaultModel) }
func (p *geminiProvider) ContextWindow(model string) int {
	if strings.TrimSpace(model) == "" {
		model = p.DefaultModel()
	}
	return InferContextWindow(KindGemini, model, p.cfg.ContextWindow)
}

func (p *geminiProvider) endpointURL(model string, streaming bool) string {
	base := strings.TrimRight(strings.TrimSpace(p.cfg.BaseURL), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	if strings.Contains(base, ":generateContent") || strings.Contains(base, ":streamGenerateContent") {
		return base
	}
	cleanModel := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	action := "generateContent"
	if streaming {
		action = "streamGenerateContent"
	}
	u := fmt.Sprintf("%s/models/%s:%s", base, url.PathEscape(cleanModel), action)
	if streaming {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "alt=sse"
	}
	return u
}

func (p *geminiProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.DefaultModel()
	}
	if model == "" {
		return ChatResponse{}, fmt.Errorf("PROVIDER_MISSING_MODEL: provider %q has no model configured", p.cfg.ID)
	}

	var sysParts []string
	if s := strings.TrimSpace(req.System); s != "" {
		sysParts = append(sysParts, s)
	}

	var contents []map[string]any
	appendContentParts := func(role string, parts []map[string]any) {
		if len(parts) == 0 {
			return
		}
		if len(contents) > 0 && contents[len(contents)-1]["role"] == role {
			if existing, ok := contents[len(contents)-1]["parts"].([]map[string]any); ok {
				contents[len(contents)-1]["parts"] = append(existing, parts...)
				return
			}
		}
		contents = append(contents, map[string]any{
			"role":  role,
			"parts": parts,
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				sysParts = append(sysParts, strings.TrimSpace(m.Content))
			}
		case "user":
			parts := make([]map[string]any, 0, len(m.Images)+1)
			for _, img := range m.Images {
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": img.MimeType,
						"data":     img.Base64,
					},
				})
			}
			if m.Content != "" || len(parts) == 0 {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			appendContentParts("user", parts)
		case "assistant":
			var parts []map[string]any
			if strings.TrimSpace(m.Content) != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var argsObj map[string]any
				_ = json.Unmarshal([]byte(tc.Arguments), &argsObj)
				if argsObj == nil {
					argsObj = map[string]any{}
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": tc.Name,
						"args": argsObj,
					},
				})
			}
			appendContentParts("model", parts)
		case "tool":
			fnName := strings.TrimSpace(m.Name)
			if fnName == "" {
				fnName = "tool"
			}
			var respObj map[string]any
			if err := json.Unmarshal([]byte(m.Content), &respObj); err != nil || respObj == nil {
				respObj = map[string]any{"result": m.Content}
			}
			part := map[string]any{
				"functionResponse": map[string]any{
					"name":     fnName,
					"response": respObj,
				},
			}
			appendContentParts("user", []map[string]any{part})
		}
	}

	payload := map[string]any{
		"contents": contents,
	}
	if len(sysParts) > 0 {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": strings.Join(sysParts, "\n\n")}},
		}
	}
	genCfg := map[string]any{}
	if req.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		genCfg["temperature"] = *req.Temperature
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  json.RawMessage(defaultJSONSchema(t.Parameters)),
			})
		}
		payload["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}

	streaming := req.OnDelta != nil
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ChatResponse{}, err
	}
	resp, err := doWithRetry(ctx, p.client, p.cfg.ID, func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpointURL(model, streaming), bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if streaming {
			httpReq.Header.Set("Accept", "text/event-stream, application/json")
		}
		if key := resolveSecret(p.cfg.APIKey); key != "" {
			httpReq.Header.Set("x-goog-api-key", key)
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
		return p.parseGeminiStream(io.LimitReader(resp.Body, 32<<20), model, req.OnDelta)
	}

	raw, err := readBodyLimited(resp.Body, 16<<20)
	if err != nil {
		return ChatResponse{}, err
	}
	out, err := p.decodeGeminiJSON(raw, model)
	if err == nil && req.OnDelta != nil && out.Content != "" {
		req.OnDelta(out.Content)
	}
	return out, err
}

func (p *geminiProvider) parseGeminiStream(r io.Reader, model string, onDelta func(string)) (ChatResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var textBuf strings.Builder
	var calls []ToolCall
	out := ChatResponse{Model: model}
	callSeq := 0

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var errProbe struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &errProbe) == nil && errProbe.Error != nil {
			return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %s (%d %s)", p.cfg.ID, errProbe.Error.Message, errProbe.Error.Code, errProbe.Error.Status)
		}
		chunkResp, err := p.decodeGeminiJSON([]byte(data), model)
		if err != nil {
			continue
		}
		if chunkResp.Content != "" {
			textBuf.WriteString(chunkResp.Content)
			if onDelta != nil {
				onDelta(chunkResp.Content)
			}
		}
		for _, tc := range chunkResp.ToolCalls {
			callSeq++
			tc.ID = fmt.Sprintf("gemini_call_%d", callSeq)
			calls = append(calls, tc)
		}
		if chunkResp.StopReason != "" {
			out.StopReason = chunkResp.StopReason
		}
		if chunkResp.Usage.TotalTokens > 0 {
			out.Usage = chunkResp.Usage
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("PROVIDER_STREAM_ERROR (%s): %w", p.cfg.ID, err)
	}
	out.Content = textBuf.String()
	out.ToolCalls = calls
	if out.Content == "" && len(out.ToolCalls) == 0 && out.StopReason == "" {
		return out, fmt.Errorf("PROVIDER_EMPTY_RESPONSE (%s): empty SSE stream", p.cfg.ID)
	}
	return out, nil
}

func (p *geminiProvider) decodeGeminiJSON(raw []byte, model string) (ChatResponse, error) {
	var parsed struct {
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string          `json:"name"`
						Args json.RawMessage `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
			TotalTokenCount      int `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("PROVIDER_DECODE_ERROR (%s): %w", p.cfg.ID, err)
	}
	if len(parsed.Candidates) == 0 {
		return ChatResponse{}, fmt.Errorf("PROVIDER_EMPTY_RESPONSE (%s): no candidates returned", p.cfg.ID)
	}

	cand := parsed.Candidates[0]
	var textParts []string
	var calls []ToolCall
	for i, part := range cand.Content.Parts {
		if part.Text != "" {
			textParts = append(textParts, part.Text)
		}
		if part.FunctionCall != nil {
			args := strings.TrimSpace(string(part.FunctionCall.Args))
			if args == "" {
				args = "{}"
			}
			calls = append(calls, ToolCall{
				ID:        fmt.Sprintf("gemini_call_%d", i+1),
				Name:      strings.TrimSpace(part.FunctionCall.Name),
				Arguments: args,
			})
		}
	}
	return ChatResponse{
		Content:    strings.Join(textParts, ""),
		ToolCalls:  calls,
		StopReason: cand.FinishReason,
		Model:      model,
		Usage: Usage{
			InputTokens:  parsed.UsageMetadata.PromptTokenCount,
			OutputTokens: parsed.UsageMetadata.CandidatesTokenCount,
			TotalTokens:  parsed.UsageMetadata.TotalTokenCount,
		},
	}, nil
}
