package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type cachedToolsEntry struct {
	tools   []Tool
	fetched time.Time
}

type managedFile struct {
	Servers []ServerConfig `json:"servers"`
}

// Manager discovers local MCP server configs, manages WLA-owned servers,
// and executes native tools/list and tools/call over stdio or Streamable HTTP.
type Manager struct {
	dataDir string

	mu         sync.Mutex
	sessions   map[string]rpcSession // lower(name) -> live session
	toolsCache map[string]cachedToolsEntry
}

func NewManager(dataDir string) *Manager {
	return &Manager{
		dataDir:    dataDir,
		sessions:   make(map[string]rpcSession),
		toolsCache: make(map[string]cachedToolsEntry),
	}
}

func (m *Manager) managedPath() string {
	return filepath.Join(m.dataDir, ManagedConfigFilename)
}

func (m *Manager) loadManaged() []ServerConfig {
	raw, err := os.ReadFile(m.managedPath())
	if err != nil {
		return nil
	}
	var doc managedFile
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	out := make([]ServerConfig, 0, len(doc.Servers))
	for _, s := range doc.Servers {
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" {
			continue
		}
		s.Transport = inferTransport(s)
		s.Source = "wla"
		s.Managed = true
		out = append(out, s)
	}
	return out
}

func (m *Manager) saveManaged(servers []ServerConfig) error {
	if strings.TrimSpace(m.dataDir) == "" {
		return nil
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return err
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
	raw, err := json.MarshalIndent(managedFile{Servers: servers}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.dataDir, ".mcp-servers-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, m.managedPath()); err != nil {
		return err
	}
	ok = true
	return nil
}

// UpsertServer saves a WLA-managed MCP server config and resets any cached session.
func (m *Manager) UpsertServer(cfg ServerConfig) (ServerSummary, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		return ServerSummary{}, fmt.Errorf("MCP_INVALID_CONFIG: server name is required")
	}
	cfg.Transport = inferTransport(cfg)
	if cfg.Transport == "stdio" && strings.TrimSpace(cfg.Command) == "" {
		return ServerSummary{}, fmt.Errorf("MCP_INVALID_CONFIG: command is required for stdio server %q", cfg.Name)
	}
	if cfg.Transport == "http" && strings.TrimSpace(cfg.URL) == "" {
		return ServerSummary{}, fmt.Errorf("MCP_INVALID_CONFIG: url is required for http server %q", cfg.Name)
	}
	cfg.Source = "wla"
	cfg.Managed = true

	var oldSess rpcSession
	m.mu.Lock()
	existing := m.loadManaged()
	replaced := false
	for i := range existing {
		if strings.EqualFold(existing[i].Name, cfg.Name) {
			if len(cfg.Env) == 0 && len(existing[i].Env) > 0 {
				cfg.Env = existing[i].Env
			}
			if len(cfg.Headers) == 0 && len(existing[i].Headers) > 0 {
				cfg.Headers = existing[i].Headers
			}
			existing[i] = cfg
			replaced = true
			break
		}
	}
	if !replaced {
		existing = append(existing, cfg)
	}
	if err := m.saveManaged(existing); err != nil {
		m.mu.Unlock()
		return ServerSummary{}, err
	}
	key := strings.ToLower(cfg.Name)
	if sess, ok := m.sessions[key]; ok {
		oldSess = sess
		delete(m.sessions, key)
	}
	delete(m.toolsCache, key)
	m.mu.Unlock()
	if oldSess != nil {
		_ = oldSess.Close()
	}
	return Summarize(cfg), nil
}

// DeleteServer removes a WLA-managed MCP server by name.
func (m *Manager) DeleteServer(name string) error {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return fmt.Errorf("MCP_INVALID_CONFIG: server name is required")
	}
	var oldSess rpcSession
	m.mu.Lock()
	existing := m.loadManaged()
	kept := make([]ServerConfig, 0, len(existing))
	found := false
	for _, s := range existing {
		if strings.EqualFold(s.Name, clean) {
			found = true
			continue
		}
		kept = append(kept, s)
	}
	if !found {
		m.mu.Unlock()
		return fmt.Errorf("MCP_SERVER_NOT_FOUND: managed server %q not found", clean)
	}
	if err := m.saveManaged(kept); err != nil {
		m.mu.Unlock()
		return err
	}
	key := strings.ToLower(clean)
	if sess, ok := m.sessions[key]; ok {
		oldSess = sess
		delete(m.sessions, key)
	}
	delete(m.toolsCache, key)
	m.mu.Unlock()
	if oldSess != nil {
		_ = oldSess.Close()
	}
	return nil
}

// discoverAll returns all runnable MCP server configs (WLA managed + workspace + local configs).
func (m *Manager) discoverAll(workspaceDir string) map[string]ServerConfig {
	byKey := make(map[string]ServerConfig)

	// Priority 1 (lowest): external local MCP config files.
	var candidates []struct{ label, path string }
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidates = append(candidates,
			struct{ label, path string }{"claude", filepath.Join(home, ".claude.json")},
			struct{ label, path string }{"cursor", filepath.Join(home, ".cursor", "mcp.json")},
			struct{ label, path string }{"mcporter", filepath.Join(home, ".config", "mcporter", "mcporter.json")},
			struct{ label, path string }{"mcporter", filepath.Join(home, ".mcporter", "mcporter.json")},
		)
	}
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		candidates = append(candidates, struct{ label, path string }{"project/.mcp.json", filepath.Join(ws, ".mcp.json")})
	}
	for _, cand := range candidates {
		for _, srv := range parseExternalMCPFile(cand.path, cand.label) {
			byKey[strings.ToLower(srv.Name)] = srv
		}
	}

	// Priority 2 (highest): WLA-managed servers in <dataDir>/mcp-servers.json.
	for _, srv := range m.loadManaged() {
		byKey[strings.ToLower(srv.Name)] = srv
	}
	return byKey
}

func parseExternalMCPFile(path, label string) []ServerConfig {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > 2<<20 {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []ServerConfig
	for _, field := range []string{"mcpServers", "servers"} {
		m, ok := doc[field].(map[string]any)
		if !ok {
			continue
		}
		for name, v := range m {
			clean := strings.TrimSpace(name)
			obj, ok := v.(map[string]any)
			if clean == "" || !ok {
				continue
			}
			cfg := ServerConfig{
				Name:    clean,
				Enabled: true,
				Source:  label,
			}
			if disabled, ok := obj["disabled"].(bool); ok && disabled {
				cfg.Enabled = false
			}
			if en, ok := obj["enabled"].(bool); ok {
				cfg.Enabled = en
			}
			if t, ok := obj["type"].(string); ok {
				cfg.Transport = t
			}
			if t, ok := obj["transport"].(string); ok && t != "" {
				cfg.Transport = t
			}
			if cmd, ok := obj["command"].(string); ok {
				cfg.Command = strings.TrimSpace(cmd)
			}
			if argsRaw, ok := obj["args"].([]any); ok {
				for _, a := range argsRaw {
					if s, ok := a.(string); ok {
						cfg.Args = append(cfg.Args, s)
					}
				}
			}
			if cwd, ok := obj["cwd"].(string); ok {
				cfg.CWD = strings.TrimSpace(cwd)
			}
			if envRaw, ok := obj["env"].(map[string]any); ok {
				cfg.Env = make(map[string]string, len(envRaw))
				for ek, ev := range envRaw {
					if s, ok := ev.(string); ok {
						cfg.Env[ek] = s
					}
				}
			}
			for _, urlField := range []string{"url", "baseUrl", "serverUrl"} {
				if u, ok := obj[urlField].(string); ok && strings.TrimSpace(u) != "" {
					cfg.URL = strings.TrimSpace(u)
					break
				}
			}
			if hdrRaw, ok := obj["headers"].(map[string]any); ok {
				cfg.Headers = make(map[string]string, len(hdrRaw))
				for hk, hv := range hdrRaw {
					if s, ok := hv.(string); ok {
						cfg.Headers[hk] = s
					}
				}
			}
			cfg.Transport = inferTransport(cfg)
			if cfg.Command == "" && cfg.URL == "" {
				continue
			}
			out = append(out, cfg)
		}
	}
	return out
}

// ListSummaries returns secret-free summaries of all discovered MCP servers.
func (m *Manager) ListSummaries(workspaceDir string) []ServerSummary {
	all := m.discoverAll(workspaceDir)
	out := make([]ServerSummary, 0, len(all))
	for _, cfg := range all {
		out = append(out, Summarize(cfg))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) getSession(workspaceDir, serverName string) (rpcSession, ServerConfig, error) {
	all := m.discoverAll(workspaceDir)
	key := strings.ToLower(strings.TrimSpace(serverName))
	cfg, ok := all[key]
	if !ok {
		return nil, ServerConfig{}, fmt.Errorf("MCP_SERVER_NOT_FOUND: server %q is not configured", serverName)
	}
	if !cfg.Enabled {
		return nil, ServerConfig{}, fmt.Errorf("MCP_SERVER_DISABLED: server %q is disabled", serverName)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if sess, ok := m.sessions[key]; ok {
		return sess, cfg, nil
	}
	var sess rpcSession
	if inferTransport(cfg) == "http" {
		sess = newHTTPClient(cfg)
	} else {
		sess = newStdioClient(cfg)
	}
	m.sessions[key] = sess
	return sess, cfg, nil
}

// ListTools queries tools/list from a configured MCP server and updates the short-lived cache.
func (m *Manager) ListTools(ctx context.Context, workspaceDir, serverName string) ([]Tool, error) {
	sess, _, err := m.getSession(workspaceDir, serverName)
	if err != nil {
		return nil, err
	}
	tools, err := sess.ListTools(ctx)
	if err == nil {
		key := strings.ToLower(strings.TrimSpace(serverName))
		m.mu.Lock()
		if m.sessions[key] == sess {
			m.toolsCache[key] = cachedToolsEntry{
				tools:   append([]Tool(nil), tools...),
				fetched: time.Now(),
			}
		}
		m.mu.Unlock()
	}
	return tools, err
}

// ListToolsCached returns cached tools/list within ttl, querying the server only on cache miss.
func (m *Manager) ListToolsCached(ctx context.Context, workspaceDir, serverName string, ttl time.Duration) ([]Tool, error) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	key := strings.ToLower(strings.TrimSpace(serverName))
	m.mu.Lock()
	if entry, ok := m.toolsCache[key]; ok && time.Since(entry.fetched) < ttl {
		cp := append([]Tool(nil), entry.tools...)
		m.mu.Unlock()
		return cp, nil
	}
	m.mu.Unlock()
	return m.ListTools(ctx, workspaceDir, serverName)
}

// CallTool executes tools/call against a configured MCP server.
// target may be "server.tool" (with toolName empty) or explicit (serverName, toolName).
func (m *Manager) CallTool(ctx context.Context, workspaceDir, serverName, toolName, argsJSON string) (CallResult, error) {
	srv := strings.TrimSpace(serverName)
	tool := strings.TrimSpace(toolName)
	if tool == "" && strings.Contains(srv, ".") {
		parts := strings.SplitN(srv, ".", 2)
		srv = strings.TrimSpace(parts[0])
		tool = strings.TrimSpace(parts[1])
	}
	if srv == "" || tool == "" {
		return CallResult{}, fmt.Errorf("MCP_INVALID_TARGET: expected <server>.<tool>")
	}
	var args map[string]any
	if trimmed := strings.TrimSpace(argsJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return CallResult{}, fmt.Errorf("MCP_INVALID_ARGS: %w", err)
		}
	}
	sess, _, err := m.getSession(workspaceDir, srv)
	if err != nil {
		return CallResult{}, err
	}
	return sess.CallTool(ctx, tool, args)
}

// Close shuts down all active MCP server subprocesses and sessions.
func (m *Manager) Close() {
	m.mu.Lock()
	toClose := make([]rpcSession, 0, len(m.sessions))
	for k, sess := range m.sessions {
		toClose = append(toClose, sess)
		delete(m.sessions, k)
	}
	m.toolsCache = make(map[string]cachedToolsEntry)
	m.mu.Unlock()
	for _, sess := range toClose {
		_ = sess.Close()
	}
}
