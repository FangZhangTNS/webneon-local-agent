package mcpclient

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

const ManagedConfigFilename = "mcp-servers.json"

// ServerConfig defines one configured MCP server (stdio or Streamable HTTP).
type ServerConfig struct {
	Name       string            `json:"name"`
	Transport  string            `json:"transport,omitempty"` // "stdio" | "http"
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	CWD        string            `json:"cwd,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutSec int               `json:"timeoutSec,omitempty"`
	Enabled    bool              `json:"enabled"`
	Source     string            `json:"source,omitempty"`
	Managed    bool              `json:"managed,omitempty"`
}

// ServerSummary is a secret-free projection safe for API responses and diagnostics.
type ServerSummary struct {
	Name       string   `json:"name"`
	Transport  string   `json:"transport"`
	Command    string   `json:"command,omitempty"`
	ArgsCount  int      `json:"argsCount,omitempty"`
	URLSafe    string   `json:"urlSafe,omitempty"`
	EnvKeys    []string `json:"envKeys,omitempty"`
	HeaderKeys []string `json:"headerKeys,omitempty"`
	Enabled    bool     `json:"enabled"`
	Source     string   `json:"source"`
	Managed    bool     `json:"managed,omitempty"`
}

// Tool describes one callable tool advertised by an MCP server via tools/list.
type Tool struct {
	Server        string          `json:"server"`
	Name          string          `json:"name"`
	QualifiedName string          `json:"qualifiedName"` // "<server>.<name>"
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema,omitempty"`
	ReadOnlyHint  bool            `json:"readOnlyHint,omitempty"`
}

// CallResult is the normalized output of tools/call.
type CallResult struct {
	Server  string `json:"server"`
	Tool    string `json:"tool"`
	Text    string `json:"text"`
	IsError bool   `json:"isError,omitempty"`
}

// Summarize produces a secret-free ServerSummary (no env values, header values, or URL query tokens).
func Summarize(cfg ServerConfig) ServerSummary {
	transport := inferTransport(cfg)
	envKeys := sortedMapKeys(cfg.Env)
	headerKeys := sortedMapKeys(cfg.Headers)
	return ServerSummary{
		Name:       cfg.Name,
		Transport:  transport,
		Command:    cfg.Command,
		ArgsCount:  len(cfg.Args),
		URLSafe:    sanitizeURL(cfg.URL),
		EnvKeys:    envKeys,
		HeaderKeys: headerKeys,
		Enabled:    cfg.Enabled,
		Source:     cfg.Source,
		Managed:    cfg.Managed,
	}
}

func inferTransport(cfg ServerConfig) string {
	t := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if t == "http" || t == "sse" || t == "streamable-http" {
		return "http"
	}
	if t == "stdio" {
		return "stdio"
	}
	if strings.TrimSpace(cfg.URL) != "" {
		return "http"
	}
	return "stdio"
}

func sortedMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if strings.TrimSpace(k) != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sanitizeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

func parseToolsListResult(serverName string, raw json.RawMessage) ([]Tool, error) {
	var parsed struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations struct {
				ReadOnlyHint bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]Tool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		out = append(out, Tool{
			Server:        serverName,
			Name:          name,
			QualifiedName: serverName + "." + name,
			Description:   strings.TrimSpace(t.Description),
			InputSchema:   t.InputSchema,
			ReadOnlyHint:  t.Annotations.ReadOnlyHint,
		})
	}
	return out, nil
}

func parseCallToolResult(serverName, toolName string, raw json.RawMessage) (CallResult, error) {
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Data string `json:"data"`
			URI  string `json:"uri"`
		} `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return CallResult{
			Server: serverName,
			Tool:   toolName,
			Text:   strings.TrimSpace(string(raw)),
		}, nil
	}
	var parts []string
	for _, item := range parsed.Content {
		if strings.TrimSpace(item.Text) != "" {
			parts = append(parts, item.Text)
		} else if strings.TrimSpace(item.URI) != "" {
			parts = append(parts, item.URI)
		} else if strings.TrimSpace(item.Data) != "" {
			parts = append(parts, fmtBinaryNote(item.Type, len(item.Data)))
		}
	}
	if len(parts) == 0 && len(parsed.StructuredContent) > 0 {
		parts = append(parts, strings.TrimSpace(string(parsed.StructuredContent)))
	}
	return CallResult{
		Server:  serverName,
		Tool:    toolName,
		Text:    strings.Join(parts, "\n"),
		IsError: parsed.IsError,
	}, nil
}

func fmtBinaryNote(kind string, n int) string {
	if kind == "" {
		kind = "binary"
	}
	return "[" + kind + " payload]"
}
