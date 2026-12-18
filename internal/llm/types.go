package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	MaxImageAttachmentBytes = 10 << 20 // 10 MiB per image attachment
	DefaultMaxRetries       = 3
)

// ProviderKind enumerates supported outbound LLM API dialects.
// Note: wla only implements outbound clients; it never exposes an inbound proxy.
type ProviderKind string

const (
	KindOpenAI    ProviderKind = "openai"    // OpenAI Chat Completions & compatible (DeepSeek, OpenRouter, vLLM, llama.cpp)
	KindAnthropic ProviderKind = "anthropic" // Anthropic Messages API
	KindGemini    ProviderKind = "gemini"    // Google Gemini generateContent REST API
	KindOllama    ProviderKind = "ollama"    // Ollama OpenAI-compatible or native endpoint
)

// ProviderConfig persists one configured outbound LLM provider.
// APIKey may be a raw secret or "env:ENV_VAR_NAME" to resolve at runtime without storing plaintext secrets.
type ProviderConfig struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Kind          ProviderKind      `json:"kind"`
	BaseURL       string            `json:"baseUrl,omitempty"`
	APIKey        string            `json:"apiKey,omitempty"`
	DefaultModel  string            `json:"defaultModel,omitempty"`
	ContextWindow int               `json:"contextWindow,omitempty"` // Optional override; inferred from model when 0
	Headers       map[string]string `json:"headers,omitempty"`
	TimeoutSec    int               `json:"timeoutSec,omitempty"`
	Enabled       bool              `json:"enabled"`
}

// ProviderSummary is a secret-free projection safe for HTTP APIs, CLI listings, and diagnostics.
type ProviderSummary struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Kind          ProviderKind `json:"kind"`
	BaseURL       string       `json:"baseUrl,omitempty"`
	DefaultModel  string       `json:"defaultModel,omitempty"`
	ContextWindow int          `json:"contextWindow,omitempty"`
	HasAPIKey     bool         `json:"hasApiKey"`
	APIKeyHint    string       `json:"apiKeyHint,omitempty"`
	HeaderKeys    []string     `json:"headerKeys,omitempty"`
	TimeoutSec    int          `json:"timeoutSec,omitempty"`
	Enabled       bool         `json:"enabled"`
}

// ImageAttachment carries a base64-encoded image for multimodal vision prompts.
type ImageAttachment struct {
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mimeType"`
	Base64   string `json:"base64"`
}

// ToolDef declares a callable tool using JSON Schema parameters.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall represents one structured tool invocation emitted by an LLM.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON object string
}

// Message is a provider-agnostic conversation message.
type Message struct {
	Role       string            `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content    string            `json:"content,omitempty"`
	Images     []ImageAttachment `json:"images,omitempty"`
	ToolCalls  []ToolCall        `json:"toolCalls,omitempty"`
	ToolCallID string            `json:"toolCallId,omitempty"`
	Name       string            `json:"name,omitempty"`
}

// Usage captures real provider-reported token counts when available.
type Usage struct {
	InputTokens  int `json:"inputTokens,omitempty"`
	OutputTokens int `json:"outputTokens,omitempty"`
	TotalTokens  int `json:"totalTokens,omitempty"`
}

// Add merges delta usage into u.
func (u *Usage) Add(delta Usage) {
	u.InputTokens += delta.InputTokens
	u.OutputTokens += delta.OutputTokens
	if delta.TotalTokens > 0 {
		u.TotalTokens += delta.TotalTokens
	} else {
		u.TotalTokens += delta.InputTokens + delta.OutputTokens
	}
}

// ChatRequest is the unified input to any outbound Provider.
type ChatRequest struct {
	Model       string
	System      string
	Messages    []Message
	Tools       []ToolDef
	MaxTokens   int
	Temperature *float64
	OnDelta     func(chunk string) // Optional streaming callback for incremental text deltas
}

// ChatResponse is the unified output from any outbound Provider.
type ChatResponse struct {
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"toolCalls,omitempty"`
	StopReason string     `json:"stopReason,omitempty"`
	Model      string     `json:"model,omitempty"`
	Usage      Usage      `json:"usage,omitempty"`
}

// Provider abstracts outbound LLM execution with native structured tool calling.
type Provider interface {
	ID() string
	Kind() ProviderKind
	DefaultModel() string
	ContextWindow(model string) int
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// NormalizeKind validates and normalizes a provider kind string.
func NormalizeKind(raw string) (ProviderKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "openai", "openai-compatible", "openai_compatible":
		return KindOpenAI, nil
	case "anthropic", "claude":
		return KindAnthropic, nil
	case "gemini", "google":
		return KindGemini, nil
	case "ollama", "local":
		return KindOllama, nil
	default:
		return "", fmt.Errorf("INVALID_PROVIDER_KIND: %q (expected openai, anthropic, gemini, or ollama)", raw)
	}
}

// InferContextWindow estimates a safe model context window in tokens when not explicitly configured.
func InferContextWindow(kind ProviderKind, model string, explicit int) int {
	if explicit >= 4096 {
		return explicit
	}
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "gemini-2") || strings.Contains(m, "gemini-1.5") || strings.Contains(m, "gemini-3"):
		return 1000000
	case strings.Contains(m, "claude-3") || strings.Contains(m, "claude-4") || strings.Contains(m, "claude-sonnet") || strings.Contains(m, "claude-opus") || strings.Contains(m, "claude-haiku"):
		return 200000
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-4.1"):
		return 400000
	case strings.Contains(m, "gpt-4o") || strings.Contains(m, "gpt-4-turbo") || strings.Contains(m, "o1") || strings.Contains(m, "o3") || strings.Contains(m, "o4"):
		return 128000
	case strings.Contains(m, "deepseek"):
		return 128000
	case strings.Contains(m, "qwen") || strings.Contains(m, "llama") || strings.Contains(m, "mistral") || strings.Contains(m, "gemma"):
		if kind == KindOllama {
			return 32768
		}
		return 128000
	}
	switch kind {
	case KindAnthropic:
		return 200000
	case KindGemini:
		return 1000000
	case KindOllama:
		return 32768
	default:
		return 128000
	}
}

// IsContextOverflowError reports whether an error indicates the provider rejected the prompt for exceeding context length.
func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, needle := range []string{
		"context_length_exceeded",
		"maximum context length",
		"context window",
		"too many tokens",
		"prompt is too long",
		"input is too long",
		"token count exceeds",
		"exceeds the maximum number of tokens",
		"reduce the length of the messages",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// LoadImageAttachments reads local image files (PNG/JPEG/GIF/WebP) into base64 ImageAttachments.
// Non-image files are ignored safely.
func LoadImageAttachments(paths []string) []ImageAttachment {
	var out []ImageAttachment
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		ext := strings.ToLower(filepath.Ext(p))
		switch ext {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		default:
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || info.Size() == 0 || info.Size() > MaxImageAttachmentBytes {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			continue
		}
		mt := mime.TypeByExtension(ext)
		if mt == "" {
			mt = http.DetectContentType(data)
		}
		if idx := strings.IndexByte(mt, ';'); idx > 0 {
			mt = strings.TrimSpace(mt[:idx])
		}
		if !strings.HasPrefix(strings.ToLower(mt), "image/") {
			continue
		}
		out = append(out, ImageAttachment{
			Filename: filepath.Base(p),
			MimeType: mt,
			Base64:   base64.StdEncoding.EncodeToString(data),
		})
	}
	return out
}

// NewProvider instantiates a concrete outbound Provider from config.
func NewProvider(cfg ProviderConfig) (Provider, error) {
	kind, err := NormalizeKind(string(cfg.Kind))
	if err != nil {
		return nil, err
	}
	cfg.Kind = kind
	switch kind {
	case KindOpenAI, KindOllama:
		return newOpenAIProvider(cfg), nil
	case KindAnthropic:
		return newAnthropicProvider(cfg), nil
	case KindGemini:
		return newGeminiProvider(cfg), nil
	default:
		return nil, fmt.Errorf("UNSUPPORTED_PROVIDER_KIND: %s", kind)
	}
}

// --- Shared HTTP Retry & Backoff Helper ---

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusRequestTimeout ||
		code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout ||
		code == 529 // Anthropic overloaded
}

func isRetryableNetErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "connection reset") ||
		strings.Contains(low, "eof") ||
		strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "tls handshake timeout")
}

func parseRetryAfter(hdr string) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		if secs > 30 {
			secs = 30
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(hdr); err == nil {
		d := time.Until(t)
		if d > 0 {
			if d > 30*time.Second {
				d = 30 * time.Second
			}
			return d
		}
	}
	return 0
}

func retryBackoffDelay(attempt int, retryAfterHdr string) time.Duration {
	if ra := parseRetryAfter(retryAfterHdr); ra > 0 {
		return ra
	}
	base := 500 * time.Millisecond
	for i := 0; i < attempt; i++ {
		base *= 2
	}
	if base > 8*time.Second {
		base = 8 * time.Second
	}
	jitter := time.Duration(rand.Int63n(int64(base/4) + 1))
	return base + jitter
}

// doWithRetry executes an HTTP request builder with exponential backoff on 429/5xx and transient network errors.
func doWithRetry(ctx context.Context, client *http.Client, providerID string, buildReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= DefaultMaxRetries; attempt++ {
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("PROVIDER_HTTP_ERROR (%s): %w", providerID, err)
			if attempt < DefaultMaxRetries && isRetryableNetErr(err) {
				if sleepErr := sleepCtx(ctx, retryBackoffDelay(attempt, "")); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, lastErr
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		retryAfter := resp.Header.Get("Retry-After")
		_ = resp.Body.Close()
		lastErr = fmt.Errorf("PROVIDER_API_ERROR (%s HTTP %d): %s", providerID, resp.StatusCode, strings.TrimSpace(string(raw)))
		if attempt < DefaultMaxRetries && isRetryableStatus(resp.StatusCode) {
			if sleepErr := sleepCtx(ctx, retryBackoffDelay(attempt, retryAfter)); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}
		return nil, lastErr
	}
	return nil, lastErr
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultJSONSchema(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}
