package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/version"
)

type httpClient struct {
	cfg    ServerConfig
	client *http.Client

	mu          sync.Mutex
	nextID      int64
	sessionID   string
	initialized bool
}

func newHTTPClient(cfg ServerConfig) *httpClient {
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 || timeout > 5*time.Minute {
		timeout = 45 * time.Second
	}
	return &httpClient{
		cfg:    cfg,
		client: &http.Client{Timeout: timeout},
	}
}

func (c *httpClient) postRPC(ctx context.Context, method string, params any, isNotification bool) (json.RawMessage, error) {
	urlStr := strings.TrimSpace(c.cfg.URL)
	if urlStr == "" {
		return nil, fmt.Errorf("MCP_INVALID_CONFIG: server %q has empty URL", c.cfg.Name)
	}
	reqObj := jsonRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if !isNotification {
		c.nextID++
		reqObj.ID = c.nextID
	}
	body, err := json.Marshal(reqObj)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if c.sessionID != "" {
		httpReq.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	for k, v := range c.cfg.Headers {
		if strings.TrimSpace(k) != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("MCP_HTTP_ERROR (%s): %w", c.cfg.Name, err)
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		c.sessionID = sid
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		return nil, fmt.Errorf("MCP_HTTP_STATUS (%s HTTP %d): %s", c.cfg.Name, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if isNotification {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSEStream(io.LimitReader(resp.Body, 16<<20), reqObj.ID)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("MCP_DECODE_ERROR (%s): %w", c.cfg.Name, err)
	}
	if rpcResp.Error != nil {
		return nil, &rpcError{Code: rpcResp.Error.Code, Message: rpcResp.Error.Message}
	}
	return rpcResp.Result, nil
}

func parseSSEStream(r io.Reader, wantID int64) (json.RawMessage, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	var lastResult json.RawMessage
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var rpcResp jsonRPCResponse
		if json.Unmarshal([]byte(data), &rpcResp) != nil {
			continue
		}
		if wantID > 0 && len(rpcResp.ID) > 0 {
			var gotID int64
			if json.Unmarshal(rpcResp.ID, &gotID) == nil && gotID != wantID {
				continue
			}
		}
		if rpcResp.Error != nil {
			return nil, &rpcError{Code: rpcResp.Error.Code, Message: rpcResp.Error.Message}
		}
		if len(rpcResp.Result) > 0 {
			if wantID > 0 && len(rpcResp.ID) > 0 {
				return rpcResp.Result, nil
			}
			lastResult = rpcResp.Result
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("MCP_SSE_ERROR: %w", err)
	}
	if len(lastResult) == 0 {
		return nil, fmt.Errorf("MCP_SSE_EMPTY: no JSON-RPC result in SSE stream")
	}
	return lastResult, nil
}

func (c *httpClient) ensureInitLocked(ctx context.Context) error {
	if c.initialized {
		return nil
	}
	if _, err := c.postRPC(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    version.Name,
			"version": version.NormalizedVersion(),
		},
	}, false); err != nil {
		return err
	}
	_, _ = c.postRPC(ctx, "notifications/initialized", map[string]any{}, true)
	c.initialized = true
	return nil
}

func (c *httpClient) ListTools(ctx context.Context) ([]Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureInitLocked(ctx); err != nil {
		return nil, err
	}
	raw, err := c.postRPC(ctx, "tools/list", map[string]any{}, false)
	if err != nil {
		if !isRPCError(err) {
			c.initialized = false
			c.sessionID = ""
		}
		return nil, err
	}
	return parseToolsListResult(c.cfg.Name, raw)
}

func (c *httpClient) CallTool(ctx context.Context, toolName string, args map[string]any) (CallResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureInitLocked(ctx); err != nil {
		return CallResult{}, err
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.postRPC(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, false)
	if err != nil {
		if !isRPCError(err) {
			c.initialized = false
			c.sessionID = ""
		}
		return CallResult{}, err
	}
	return parseCallToolResult(c.cfg.Name, toolName, raw)
}

func (c *httpClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialized = false
	c.sessionID = ""
	return nil
}
