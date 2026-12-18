package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/version"
)

type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("MCP_RPC_ERROR (%d): %s", e.Code, e.Message)
}

func isRPCError(err error) bool {
	var re *rpcError
	return errors.As(err, &re)
}

type rpcSession interface {
	ListTools(ctx context.Context) ([]Tool, error)
	CallTool(ctx context.Context, toolName string, args map[string]any) (CallResult, error)
	Close() error
}

type stdioClient struct {
	cfg ServerConfig

	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      *bufio.Reader
	nextID      int64
	initialized bool
}

func newStdioClient(cfg ServerConfig) *stdioClient {
	return &stdioClient{cfg: cfg}
}

func (c *stdioClient) ensureConnectedLocked(ctx context.Context) error {
	if c.cmd != nil && c.cmd.Process != nil && c.initialized {
		return nil
	}
	c.closeLocked()

	cmdPath := strings.TrimSpace(c.cfg.Command)
	if cmdPath == "" {
		return fmt.Errorf("MCP_INVALID_CONFIG: server %q has empty command", c.cfg.Name)
	}
	cmd := exec.Command(cmdPath, c.cfg.Args...)
	if strings.TrimSpace(c.cfg.CWD) != "" {
		cmd.Dir = c.cfg.CWD
	}
	if len(c.cfg.Env) > 0 {
		env := append([]string(nil), os.Environ()...)
		for k, v := range c.cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	// Discard stderr to avoid deadlocking child pipes on verbose servers.
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("MCP_SPAWN_FAILED (%s): %w", c.cfg.Name, err)
	}
	c.cmd = cmd
	c.stdin = stdin
	c.stdout = bufio.NewReaderSize(stdout, 256*1024)
	c.nextID = 0

	initRes, err := c.callLocked(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    version.Name,
			"version": version.NormalizedVersion(),
		},
	})
	if err != nil {
		c.closeLocked()
		return fmt.Errorf("MCP_INIT_FAILED (%s): %w", c.cfg.Name, err)
	}
	_ = initRes
	_ = c.notifyLocked("notifications/initialized", map[string]any{})
	c.initialized = true
	return nil
}

func (c *stdioClient) notifyLocked(method string, params any) error {
	payload, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(payload, '\n'))
	return err
}

func (c *stdioClient) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.nextID++
	reqID := c.nextID
	payload, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      reqID,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		return nil, err
	}

	type readResult struct {
		raw json.RawMessage
		err error
	}
	stdout := c.stdout
	if stdout == nil {
		return nil, errSessionClosed
	}
	ch := make(chan readResult, 1)
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		for {
			msgBytes, rErr := readStdioJSONMessage(stdout)
			if rErr != nil {
				ch <- readResult{err: rErr}
				return
			}
			var resp jsonRPCResponse
			if err := json.Unmarshal(msgBytes, &resp); err != nil {
				continue
			}
			// Ignore notifications without matching request ID.
			if len(resp.ID) == 0 {
				continue
			}
			var gotID int64
			if json.Unmarshal(resp.ID, &gotID) != nil || gotID != reqID {
				continue
			}
			if resp.Error != nil {
				ch <- readResult{err: &rpcError{Code: resp.Error.Code, Message: resp.Error.Message}}
				return
			}
			ch <- readResult{raw: resp.Result}
			return
		}
	}()

	timeout := time.Duration(c.cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res.raw, res.err
	case <-ctx.Done():
		c.closeLocked()
		select {
		case <-doneRead:
		case <-time.After(1 * time.Second):
		}
		return nil, ctx.Err()
	case <-timer.C:
		c.closeLocked()
		select {
		case <-doneRead:
		case <-time.After(1 * time.Second):
		}
		return nil, fmt.Errorf("MCP_TIMEOUT: server %q timed out on %s", c.cfg.Name, method)
	}
}

const maxStdioMessageBytes = 16 << 20

func readLineCapped(r *bufio.Reader, limit int) (string, error) {
	var buf bytes.Buffer
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if buf.Len()+len(frag) > limit {
				return "", fmt.Errorf("MCP_MESSAGE_TOO_LARGE: line exceeds %d bytes", limit)
			}
			buf.Write(frag)
		}
		if err != nil {
			return buf.String(), err
		}
		if !isPrefix {
			return buf.String(), nil
		}
	}
}

// readStdioJSONMessage supports both standard NDJSON lines and LSP-style Content-Length framing.
func readStdioJSONMessage(r *bufio.Reader) ([]byte, error) {
	for {
		line, err := readLineCapped(r, maxStdioMessageBytes)
		if err != nil && len(line) == 0 {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, err
			}
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			lenStr := strings.TrimSpace(trimmed[len("content-length:"):])
			n, convErr := strconv.Atoi(lenStr)
			if convErr != nil || n <= 0 || n > maxStdioMessageBytes {
				return nil, fmt.Errorf("invalid Content-Length header: %q", trimmed)
			}
			// Consume remaining header lines until blank line.
			for {
				h, hErr := readLineCapped(r, 64<<10)
				if hErr != nil {
					return nil, hErr
				}
				if strings.TrimSpace(h) == "" {
					break
				}
			}
			buf := make([]byte, n)
			if _, rErr := io.ReadFull(r, buf); rErr != nil {
				return nil, rErr
			}
			return buf, nil
		}
		if strings.HasPrefix(trimmed, "{") {
			return []byte(trimmed), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (c *stdioClient) ListTools(ctx context.Context) ([]Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureConnectedLocked(ctx); err != nil {
		return nil, err
	}
	raw, err := c.callLocked(ctx, "tools/list", map[string]any{})
	if err != nil {
		if !isRPCError(err) {
			c.closeLocked()
		}
		return nil, err
	}
	return parseToolsListResult(c.cfg.Name, raw)
}

func (c *stdioClient) CallTool(ctx context.Context, toolName string, args map[string]any) (CallResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureConnectedLocked(ctx); err != nil {
		return CallResult{}, err
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.callLocked(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if err != nil {
		if !isRPCError(err) {
			c.closeLocked()
		}
		return CallResult{}, err
	}
	return parseCallToolResult(c.cfg.Name, toolName, raw)
}

func (c *stdioClient) closeLocked() {
	c.initialized = false
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	cmd := c.cmd
	c.cmd = nil
	c.stdout = nil
	if cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		if runtime.GOOS == "windows" && pid > 0 {
			killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(killCtx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
			cancel()
		}
		_ = cmd.Process.Kill()
		waitDone := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
		}
	}
}

func (c *stdioClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
	return nil
}

var errSessionClosed = errors.New("mcp session closed")
