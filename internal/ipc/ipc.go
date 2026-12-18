package ipc

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"webllm-local-agent/internal/protocol"
)

const (
	swShowNormal      = 1
	swShowNoActivate  = 4
	swShowMinNoActive = 7

	// DefaultTimeout is the standard IPC HTTP client timeout.
	DefaultTimeout = 60 * time.Second
	// SlowRouteTimeout is applied automatically to long-running endpoints
	// (account scan/probe, direct send/command, WebLLM run).
	SlowRouteTimeout = 15 * time.Minute
	// MaxResponseBytes caps HTTP response reads in DoRaw to prevent unbounded memory growth.
	MaxResponseBytes = 64 << 20
	// healthProbeTimeout keeps TryConnectRunning fast when a stale runtime.json exists.
	healthProbeTimeout   = 5 * time.Second
	launchMutexTimeoutMs = 20000
)

var maxResponseBytes int64 = MaxResponseBytes

func configuredStateDir() string {
	if custom := strings.TrimSpace(os.Getenv("WLA_DATA_DIR")); custom != "" {
		return filepath.Clean(custom)
	}
	if custom := strings.TrimSpace(os.Getenv("WLA_STATE_DIR")); custom != "" {
		return filepath.Clean(custom)
	}
	return ""
}

func StateDir() (string, error) {
	if custom := configuredStateDir(); custom != "" {
		dir, err := filepath.Abs(custom)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".webllm-local-agent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func RuntimeFilePath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runtime.json"), nil
}

func WebViewDataDir() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	wv := filepath.Join(dir, "webview2-data")
	if err := os.MkdirAll(wv, 0o755); err != nil {
		return "", err
	}
	return wv, nil
}

func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func WriteRuntime(info protocol.RuntimeInfo) error {
	p, err := RuntimeFilePath()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), "runtime-*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o600)

	var renameErr error
	for attempt := 0; attempt < 8; attempt++ {
		renameErr = os.Rename(tmpName, p)
		if renameErr == nil {
			cleanupTmp = false
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return renameErr
}

func ReadRuntime() (protocol.RuntimeInfo, error) {
	p, err := RuntimeFilePath()
	if err != nil {
		return protocol.RuntimeInfo{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return protocol.RuntimeInfo{}, err
	}
	var info protocol.RuntimeInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return protocol.RuntimeInfo{}, err
	}
	return info, nil
}

func ClearRuntimeIfPID(pid int) {
	info, err := ReadRuntime()
	if err != nil || info.PID != pid {
		return
	}
	if p, err := RuntimeFilePath(); err == nil {
		_ = os.Remove(p)
	}
}

func FindDesktopExe(explicit string) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err == nil {
			if _, statErr := os.Stat(abs); statErr == nil {
				return abs, nil
			}
		}
		return "", fmt.Errorf("desktop executable not found at %q", explicit)
	}
	if envPath := strings.TrimSpace(os.Getenv("WLA_DESKTOP_EXE")); envPath != "" {
		if _, err := os.Stat(envPath); err == nil {
			return envPath, nil
		}
	}
	exeNames := []string{"wla-desktop.exe"}
	selfExe, err := os.Executable()
	if err == nil {
		selfDir := filepath.Dir(selfExe)
		for _, name := range exeNames {
			for _, c := range []string{
				filepath.Join(selfDir, name),
				filepath.Join(selfDir, "bin", name),
				filepath.Join(filepath.Dir(selfDir), "bin", name),
			} {
				if _, statErr := os.Stat(c); statErr == nil {
					return c, nil
				}
			}
		}
	}
	if wd, err := os.Getwd(); err == nil {
		for _, name := range exeNames {
			c := filepath.Join(wd, "bin", name)
			if _, statErr := os.Stat(c); statErr == nil {
				return c, nil
			}
		}
	}
	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		for _, name := range exeNames {
			c := filepath.Join(localApp, "WebNeon", "bin", name)
			if _, statErr := os.Stat(c); statErr == nil {
				return c, nil
			}
		}
	}
	for _, name := range exeNames {
		if lp, err := exec.LookPath(name); err == nil {
			return lp, nil
		}
	}
	return "", errors.New("wla-desktop.exe not found beside the CLI, in ./bin, %LOCALAPPDATA%\\WebNeon\\bin, or on PATH")
}

type Client struct {
	Info          protocol.RuntimeInfo
	HTTP          *http.Client
	customTimeout bool
}

func DefaultTimeoutForPath(path string) time.Duration {
	clean, _, _ := strings.Cut(strings.TrimSpace(path), "?")
	clean = strings.ToLower(strings.TrimRight(clean, "/"))
	switch {
	case strings.HasSuffix(clean, "/scan"),
		strings.HasSuffix(clean, "/probe"),
		strings.Contains(clean, "/direct/send"),
		strings.Contains(clean, "/direct/command"),
		strings.Contains(clean, "/bridge/run"),
		strings.HasSuffix(clean, "/bridge/jobs/resume"),
		strings.Contains(clean, "/subagents/spawn"),
		strings.Contains(clean, "/wg/run"):
		return SlowRouteTimeout
	default:
		return DefaultTimeout
	}
}

func NewClient(info protocol.RuntimeInfo) *Client {
	return &Client{
		Info: info,
		HTTP: &http.Client{Timeout: DefaultTimeout},
	}
}

func NewClientWithTimeout(info protocol.RuntimeInfo, timeout time.Duration) *Client {
	if timeout <= 0 {
		return NewClient(info)
	}
	return &Client{
		Info:          info,
		HTTP:          &http.Client{Timeout: timeout},
		customTimeout: true,
	}
}

func (c *Client) SetTimeout(timeout time.Duration) {
	if c == nil || timeout <= 0 {
		return
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{}
	}
	c.HTTP.Timeout = timeout
	c.customTimeout = true
}

func (c *Client) httpClientForPath(path string) *http.Client {
	base := c.HTTP
	if base == nil {
		base = &http.Client{Timeout: DefaultTimeout}
	}
	if !c.customTimeout && base.Timeout == DefaultTimeout {
		if want := DefaultTimeoutForPath(path); want > base.Timeout {
			cloned := *base
			cloned.Timeout = want
			return &cloned
		}
	}
	return base
}

func (c *Client) Health() (map[string]any, error) {
	var out map[string]any
	if err := c.DoJSON(http.MethodGet, "/health", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type HTTPError struct {
	Data       json.RawMessage `json:"-"`
	StatusCode int
	Code       string
	Message    string
	Body       string
}

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d %s", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("request failed with HTTP %d", e.StatusCode)
}

func truncateErrorBody(raw []byte) string {
	const maxLen = 512
	s := strings.TrimSpace(string(raw))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func (c *Client) DoJSON(method, path string, body any, out any) error {
	raw, status, err := c.DoRaw(method, path, body)
	if err != nil {
		return err
	}
	var env struct {
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   json.RawMessage `json:"error"`
		Code    string          `json:"code"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if status < 200 || status >= 300 {
			return &HTTPError{
				StatusCode: status,
				Message:    fmt.Sprintf("invalid JSON response: %v", err),
				Body:       truncateErrorBody(raw),
			}
		}
		return fmt.Errorf("HTTP %d invalid JSON response: %w", status, err)
	}
	if status < 200 || status >= 300 || !env.OK {
		code := strings.TrimSpace(env.Code)
		msg := strings.TrimSpace(env.Message)
		if len(env.Error) > 0 && string(env.Error) != "null" {
			var apiErr protocol.APIError
			if uErr := json.Unmarshal(env.Error, &apiErr); uErr == nil && (apiErr.Code != "" || apiErr.Message != "") {
				if apiErr.Code != "" {
					code = apiErr.Code
				}
				if apiErr.Message != "" {
					msg = apiErr.Message
				}
			} else {
				var strErr string
				if uErr := json.Unmarshal(env.Error, &strErr); uErr == nil && strings.TrimSpace(strErr) != "" {
					msg = strings.TrimSpace(strErr)
				}
			}
		}
		return &HTTPError{
			Data:       env.Data,
			StatusCode: status,
			Code:       code,
			Message:    msg,
			Body:       truncateErrorBody(raw),
		}
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode response data: %w", err)
		}
	}
	return nil
}

func (c *Client) DoRaw(method, path string, body any) ([]byte, int, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	var reader io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			reader = bytes.NewReader(v)
		case string:
			reader = strings.NewReader(v)
		default:
			b, err := json.Marshal(body)
			if err != nil {
				return nil, 0, err
			}
			reader = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, "http://"+c.Info.Addr+path, reader)
	if err != nil {
		return nil, 0, err
	}
	if strings.TrimSpace(c.Info.Token) != "" {
		req.Header.Set("X-WLA-Token", c.Info.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClientForPath(path).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	limit := maxResponseBytes
	if limit <= 0 {
		limit = MaxResponseBytes
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(raw)) > limit {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d response body exceeds %d byte limit", resp.StatusCode, limit)
	}
	return raw, resp.StatusCode, nil
}

func probeAuthenticatedEndpoint(probe *Client, path string) (ok bool, notFound bool) {
	raw, status, err := probe.DoRaw(http.MethodGet, path, nil)
	if err != nil {
		return false, false
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return false, false
	}
	if status == http.StatusNotFound {
		return false, true
	}
	if status < 200 || status >= 300 {
		return false, false
	}
	var env struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		return false, false
	}
	return true, false
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func TryConnectRunning() (*Client, bool) {
	info, err := ReadRuntime()
	if err != nil || !isLoopbackAddr(info.Addr) {
		return nil, false
	}
	probe := NewClientWithTimeout(info, healthProbeTimeout)
	health, err := probe.Health()
	if err != nil {
		return nil, false
	}
	if st, ok := health["status"].(string); ok && st != "" && st != "ok" {
		return nil, false
	}
	if prod, _ := health["product"].(string); prod != "webllm-local-agent" {
		return nil, false
	}
	authed, _ := probeAuthenticatedEndpoint(probe, "/api/ext/status")
	if !authed {
		return nil, false
	}
	return NewClient(info), true
}

func launchMutexName(stateDir string) string {
	cleaned := strings.ToLower(filepath.Clean(strings.TrimSpace(stateDir)))
	if cleaned == "" || cleaned == "." {
		cleaned = "default"
	}
	sum := sha256.Sum256([]byte(cleaned))
	return "Local\\WebLLMLocalAgentLaunchMutex_" + hex.EncodeToString(sum[:8])
}

func acquireNamedMutex(mutexName string, timeoutMs uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(mutexName)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil && h == 0 {
		return 0, err
	}
	res, waitErr := windows.WaitForSingleObject(h, timeoutMs)
	if waitErr != nil {
		_ = windows.CloseHandle(h)
		return 0, waitErr
	}
	switch res {
	case windows.WAIT_OBJECT_0, windows.WAIT_ABANDONED:
		return h, nil
	case uint32(windows.WAIT_TIMEOUT):
		_ = windows.CloseHandle(h)
		return 0, fmt.Errorf("launch mutex %q timed out after %dms", mutexName, timeoutMs)
	default:
		_ = windows.CloseHandle(h)
		return 0, fmt.Errorf("launch mutex %q wait failed: status=0x%x", mutexName, res)
	}
}

func releaseLaunchMutex(h windows.Handle) {
	if h == 0 {
		return
	}
	_ = windows.ReleaseMutex(h)
	_ = windows.CloseHandle(h)
}

func EnsureRunning(desktopExe string, launchState protocol.LaunchState, initialMode protocol.WindowMode) (*Client, bool, error) {
	if cli, ok := TryConnectRunning(); ok {
		return cli, false, nil
	}

	stateDir, err := StateDir()
	if err != nil {
		return nil, false, err
	}
	mu, err := acquireNamedMutex(launchMutexName(stateDir), launchMutexTimeoutMs)
	if err != nil {
		if cli, ok := TryConnectRunning(); ok {
			return cli, false, nil
		}
		return nil, false, fmt.Errorf("acquire launch mutex: %w", err)
	}
	defer releaseLaunchMutex(mu)
	if cli, ok := TryConnectRunning(); ok {
		return cli, false, nil
	}

	exePath, err := FindDesktopExe(desktopExe)
	args := []string{}
	if err == nil {
		if launchState == "" {
			launchState = protocol.LaunchMinimized
		}
		if initialMode == "" {
			initialMode = protocol.ModeWindowed
		}
		args = append(args,
			"--launch-state", string(launchState),
			"--mode", string(initialMode),
		)
	} else {
		// Fallback to headless daemon via `wla serve` if desktop EXE is not present.
		selfExe, selfErr := os.Executable()
		if selfErr != nil {
			return nil, false, err
		}
		exePath = selfExe
		args = append(args, "serve")
	}
	// The child starts in the executable directory. Keep default home discovery implicit.
	if configuredStateDir() != "" {
		args = append(args, "--state-dir", stateDir)
	}

	showFlag := swShowMinNoActive
	if launchState == protocol.LaunchBackground {
		showFlag = swShowNoActivate
	} else if launchState == protocol.LaunchNormal {
		showFlag = swShowNormal
	}

	workDir := filepath.Dir(exePath)
	launchedPID := 0
	started := false

	if isCurrentProcessInJob() {
		cmdBreak := exec.Command(exePath, args...)
		cmdBreak.Dir = workDir
		cmdBreak.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags:    createBreakawayFromJob | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
			NoInheritHandles: true,
		}
		if err := cmdBreak.Start(); err == nil {
			started = true
			if cmdBreak.Process != nil {
				launchedPID = cmdBreak.Process.Pid
				_ = cmdBreak.Process.Release()
			}
		} else if expErr := launchViaExplorerDesktop(exePath, args, workDir, showFlag); expErr == nil {
			started = true
		}
	}

	if !started {
		cmd := exec.Command(exePath, args...)
		cmd.Dir = workDir
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags:    windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
			HideWindow:       false,
			NoInheritHandles: true,
		}
		if err := cmd.Start(); err != nil {
			return nil, false, fmt.Errorf("failed to launch %q: %w", exePath, err)
		}
		if cmd.Process != nil {
			launchedPID = cmd.Process.Pid
			_ = cmd.Process.Release()
		}
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cli, ok := TryConnectRunning(); ok {
			return cli, true, nil
		}
		time.Sleep(120 * time.Millisecond)
	}
	return nil, false, fmt.Errorf("launched %q (pid %d) but WebNeon HTTP API did not become ready within 15s", exePath, launchedPID)
}
