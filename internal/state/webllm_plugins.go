package state

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

const pluginStateFilename = "plugin-state.json"

// WebLLMPlugin describes a lightweight summary of a plugin for prompt injection.
type WebLLMPlugin struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Command     string `json:"command,omitempty"`
	Usage       string `json:"usage,omitempty"`
	Path        string `json:"path"`
}

// MCPServerSummary is a secret-free summary of a locally configured MCP server.
type MCPServerSummary struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// PluginHookResult captures structured output returned by a lifecycle hook.
type PluginHookResult struct {
	Blocked       bool   `json:"blocked,omitempty"`
	Reason        string `json:"reason,omitempty"`
	AppendContext string `json:"appendContext,omitempty"`
}

type pluginStateMap map[string]bool // lower(pluginName) -> enabled

func WebLLMPluginsDir(dataDir string) string {
	return filepath.Join(ResolveWebLLMHome(dataDir), "plugins")
}

func WebLLMPromptsDir(dataDir string) string {
	return filepath.Join(ResolveWebLLMHome(dataDir), "prompts")
}

func loadPluginStates(dataDir string) pluginStateMap {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, pluginStateFilename))
	if err != nil {
		return pluginStateMap{}
	}
	var m pluginStateMap
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return pluginStateMap{}
	}
	return m
}

func savePluginStates(dataDir string, m pluginStateMap) error {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	_, err = writeFileAtomically(filepath.Join(dataDir, pluginStateFilename), append(raw, '\n'), 0o644)
	return err
}

// SetPluginEnabled persists an enable/disable override for a plugin by name.
func SetPluginEnabled(dataDir, name string, enabled bool) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return fmt.Errorf("INVALID_PLUGIN: name is required")
	}
	m := loadPluginStates(dataDir)
	m[key] = enabled
	return savePluginStates(dataDir, m)
}

// CreatePluginScaffold generates a ready-to-use pi-style WLA plugin directory with
// example tool, slash command, and lifecycle hook placeholders.
func CreatePluginScaffold(basePluginsDir, name string) (string, error) {
	clean := slugProjectID(name)
	if clean == "" {
		return "", fmt.Errorf("INVALID_PLUGIN: valid name is required")
	}
	dir := filepath.Join(basePluginsDir, clean)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	manifest := map[string]any{
		"name":        clean,
		"version":     "0.1.0",
		"description": "Custom WebNeon plugin (" + clean + ")",
		"enabled":     true,
		"tools": []map[string]any{
			{
				"name":        clean + "_echo",
				"description": "Example local tool that echoes JSON input and current working directory",
				"command":     "pwsh",
				"args":        []string{"-NoProfile", "-Command", "Write-Output \"[$env:WLA_CWD] $env:WLA_TOOL_ARGS\""},
				"timeoutSec":  30,
				"readOnly":    true,
			},
		},
		"commands": []map[string]any{
			{
				"name":        clean,
				"description": "Example slash command /" + clean + " [args]",
				"template":    "Run plugin workflow for project {{project}} in {{cwd}} with args: {{args}}",
			},
		},
		"hooks": map[string]string{
			"beforeTurn":  "",
			"afterTurn":   "",
			"beforeShell": "",
			"afterShell":  "",
		},
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	manifestPath := filepath.Join(dir, "plugin.json")
	if _, err := writeFileAtomically(manifestPath, append(raw, '\n'), 0o644); err != nil {
		return "", err
	}
	return manifestPath, nil
}

// DiscoverPluginsDetailed scans global (~/.webllm/plugins, <dataDir>/plugins)
// and project (<ws>/.webllm/plugins) roots, returning full Plugin Manifest v1 entries.
func DiscoverPluginsDetailed(dataDir, workspaceDir string) []protocol.PluginInfo {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	overrides := loadPluginStates(dataDir)

	type rootEntry struct {
		dir   string
		scope string
	}
	roots := []rootEntry{
		{dir: WebLLMPluginsDir(dataDir), scope: "global"},
		{dir: filepath.Join(dataDir, "plugins"), scope: "global"},
	}
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		roots = append(roots, rootEntry{dir: filepath.Join(ws, ".webllm", "plugins"), scope: "project"})
	}

	byName := make(map[string]protocol.PluginInfo)
	for _, r := range roots {
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			entryPath := filepath.Join(r.dir, entry.Name())
			var info protocol.PluginInfo
			var ok bool
			if entry.IsDir() {
				if info, ok = loadPluginInfoJSON(filepath.Join(entryPath, "plugin.json"), entry.Name(), r.scope); !ok {
					info, ok = loadPluginInfoMarkdown(filepath.Join(entryPath, "PLUGIN.md"), entry.Name(), r.scope)
				}
			} else if strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				base := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
				info, ok = loadPluginInfoJSON(entryPath, base, r.scope)
			}
			if !ok {
				continue
			}
			key := strings.ToLower(info.Name)
			if ov, hasOv := overrides[key]; hasOv {
				info.Enabled = ov
			}
			// Project-scoped plugins override global ones of the same name.
			if existing, exists := byName[key]; !exists || (r.scope == "project" && existing.Scope != "project") {
				byName[key] = info
			}
		}
	}

	// Merge pi-compatible packages (package.json "pi": {...}) and standalone pi extensions.
	for _, rec := range discoverPiPackages(dataDir, workspaceDir) {
		key := strings.ToLower(strings.TrimSpace(rec.Name))
		if key == "" {
			continue
		}
		if existing, exists := byName[key]; exists {
			if existing.Scope == "project" || (existing.Scope == "global" && rec.Scope != "project") {
				continue
			}
		}
		byName[key] = buildPluginInfoFromPiPackage(rec, workspaceDir)
	}

	out := make([]protocol.PluginInfo, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func DiscoverProjectPluginsOnly(dataDir, workspaceDir string) []protocol.PluginInfo {
	all := DiscoverPluginsDetailed(dataDir, workspaceDir)
	out := make([]protocol.PluginInfo, 0)
	for _, p := range all {
		if p.Scope == "project" {
			out = append(out, p)
		}
	}
	return out
}

// DiscoverWebLLMPlugins returns enabled plugin summaries (backward-compatible helper).
func DiscoverWebLLMPlugins(dataDir, workspaceDir string) []WebLLMPlugin {
	detailed := DiscoverPluginsDetailed(dataDir, workspaceDir)
	out := make([]WebLLMPlugin, 0, len(detailed))
	for _, p := range detailed {
		if !p.Enabled {
			continue
		}
		out = append(out, WebLLMPlugin{
			Name:        p.Name,
			Description: p.Description,
			Command:     p.Command,
			Usage:       p.Usage,
			Path:        p.Path,
		})
	}
	return out
}

func loadPluginInfoJSON(path, fallbackName, scope string) (protocol.PluginInfo, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return protocol.PluginInfo{}, false
	}
	var spec struct {
		Name        string                   `json:"name"`
		Version     string                   `json:"version"`
		Description string                   `json:"description"`
		Command     string                   `json:"command"`
		Usage       string                   `json:"usage"`
		Enabled     *bool                    `json:"enabled"`
		Tools       []protocol.PluginTool    `json:"tools"`
		Commands    []protocol.PluginCommand `json:"commands"`
		Hooks       protocol.PluginHooks     `json:"hooks"`
	}
	if json.Unmarshal(raw, &spec) != nil {
		return protocol.PluginInfo{}, false
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if name == "" {
		return protocol.PluginInfo{}, false
	}
	enabled := true
	if spec.Enabled != nil {
		enabled = *spec.Enabled
	}
	return protocol.PluginInfo{
		Name:        name,
		Version:     strings.TrimSpace(spec.Version),
		Description: strings.TrimSpace(spec.Description),
		Kind:        "native",
		Scope:       scope,
		Enabled:     enabled,
		Command:     strings.TrimSpace(spec.Command),
		Usage:       strings.TrimSpace(spec.Usage),
		Tools:       spec.Tools,
		Commands:    spec.Commands,
		Hooks:       spec.Hooks,
		Path:        path,
	}, true
}

func loadPluginInfoMarkdown(path, fallbackName, scope string) (protocol.PluginInfo, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return protocol.PluginInfo{}, false
	}
	name, desc := parseSkillFrontmatter(string(raw))
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if name == "" {
		return protocol.PluginInfo{}, false
	}
	return protocol.PluginInfo{
		Name:        name,
		Description: strings.TrimSpace(desc),
		Kind:        "native",
		Scope:       scope,
		Enabled:     true,
		Path:        path,
	}, true
}

// --- Prompt Templates (~/.webllm/prompts/*.md & <project>/.webllm/prompts/*.md) ---

func DiscoverPrompts(dataDir, workspaceDir string) []protocol.PromptTemplate {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	type rootEntry struct {
		dir   string
		scope string
	}
	roots := make([]rootEntry, 0, 8)
	if piHome := PiAgentHomeDir(); piHome != "" {
		roots = append(roots, rootEntry{dir: filepath.Join(piHome, "prompts"), scope: "pi"})
	}
	roots = append(roots, rootEntry{dir: WebLLMPromptsDir(dataDir), scope: "global"})
	for _, pkg := range discoverPiPackages(dataDir, workspaceDir) {
		if !pkg.Enabled {
			continue
		}
		for _, pPath := range pkg.PromptPaths {
			roots = append(roots, rootEntry{dir: pPath, scope: pkg.Scope})
		}
	}
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		roots = append(roots,
			rootEntry{dir: filepath.Join(ws, ".pi", "prompts"), scope: "project"},
			rootEntry{dir: filepath.Join(ws, ".webllm", "prompts"), scope: "project"},
		)
	}

	byName := make(map[string]protocol.PromptTemplate)
	loadPromptFile := func(fullPath, scope string) {
		if !strings.HasSuffix(strings.ToLower(filepath.Base(fullPath)), ".md") {
			return
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return
		}
		base := strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))
		fmName, fmDesc := parseSkillFrontmatter(string(raw))
		name := strings.TrimSpace(fmName)
		if name == "" {
			name = base
		}
		body := stripMarkdownFrontmatter(string(raw))
		if fmDesc == "" {
			for _, line := range strings.Split(body, "\n") {
				trimmed := strings.TrimSpace(strings.TrimLeft(line, "#"))
				if trimmed != "" {
					fmDesc = trimmed
					break
				}
			}
		}
		key := strings.ToLower(name)
		byName[key] = protocol.PromptTemplate{
			Name:        name,
			Description: fmDesc,
			Scope:       scope,
			Body:        strings.TrimSpace(body),
			Path:        fullPath,
		}
	}
	for _, r := range roots {
		st, err := os.Stat(r.dir)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			loadPromptFile(r.dir, r.scope)
			continue
		}
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			loadPromptFile(filepath.Join(r.dir, entry.Name()), r.scope)
		}
	}

	out := make([]protocol.PromptTemplate, 0, len(byName))
	for _, pt := range byName {
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func DiscoverProjectPromptsOnly(workspaceDir string) []protocol.PromptTemplate {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil
	}
	all := DiscoverPrompts("", workspaceDir)
	var out []protocol.PromptTemplate
	for _, pt := range all {
		if pt.Scope == "project" {
			out = append(out, pt)
		}
	}
	return out
}

func stripMarkdownFrontmatter(raw string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return norm
	}
	rest := norm[4:]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		return norm
	}
	return rest[idx+5:]
}

// ExpandSlashTemplate resolves a custom slash command (`/<name> [args]`) against
// enabled Plugin commands first, then Prompt Templates (*.md).
// Supports both WLA variables ({{args}}, {{cwd}}, {{project}}) and pi variables ($ARGUMENTS, $1..$9, $@, ${@:N}).
func ExpandSlashTemplate(dataDir, workspaceDir, projectName, rawCmd, args string) (expanded string, modeOverride string, matched bool) {
	name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rawCmd)), "/")
	if name == "" {
		return "", "", false
	}
	for _, p := range DiscoverPluginsDetailed(dataDir, workspaceDir) {
		if !p.Enabled {
			continue
		}
		for _, c := range p.Commands {
			if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(c.Name), "/"), name) && strings.TrimSpace(c.Template) != "" {
				return expandPromptTemplateVars(c.Template, args, workspaceDir, projectName), strings.TrimSpace(c.Mode), true
			}
		}
	}
	for _, pt := range DiscoverPrompts(dataDir, workspaceDir) {
		if strings.EqualFold(pt.Name, name) {
			return expandPromptTemplateVars(pt.Body, args, workspaceDir, projectName), "", true
		}
	}
	return "", "", false
}

// ExecuteSlashCommand resolves custom slash commands across native plugin templates,
// pi extension command handlers (via embedded Node sidecar), and Markdown prompt templates.
func ExecuteSlashCommand(ctx context.Context, dataDir, workspaceDir, projectName, rawCmd, args string) (output string, modeOverride string, sendAsPrompt bool, matched bool, err error) {
	name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rawCmd)), "/")
	if name == "" {
		return "", "", false, false, nil
	}
	for _, p := range DiscoverPluginsDetailed(dataDir, workspaceDir) {
		if !p.Enabled {
			continue
		}
		for _, c := range p.Commands {
			if !strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(c.Name), "/"), name) {
				continue
			}
			if c.Runtime == "pi" && strings.TrimSpace(c.Entry) != "" && strings.TrimSpace(c.Template) == "" {
				out, asPrompt, runErr := RunPiExtensionCommand(ctx, c.Entry, workspaceDir, c.Name, args)
				return out, strings.TrimSpace(c.Mode), asPrompt, true, runErr
			}
			return expandPromptTemplateVars(c.Template, args, workspaceDir, projectName), strings.TrimSpace(c.Mode), true, true, nil
		}
	}
	for _, pt := range DiscoverPrompts(dataDir, workspaceDir) {
		if strings.EqualFold(pt.Name, name) {
			return expandPromptTemplateVars(pt.Body, args, workspaceDir, projectName), "", true, true, nil
		}
	}
	return "", "", false, false, nil
}

// --- Plugin Tool & Lifecycle Hook Execution ---

func RunPluginTool(ctx context.Context, dataDir, workspaceDir, toolName, argsJSON string) (string, error) {
	needle := strings.TrimSpace(toolName)
	if needle == "" {
		return "", fmt.Errorf("INVALID_TOOL: tool name is required")
	}
	var foundTool *protocol.PluginTool
	var pluginDir string
	for _, p := range DiscoverPluginsDetailed(dataDir, workspaceDir) {
		if !p.Enabled {
			continue
		}
		for i := range p.Tools {
			if strings.EqualFold(strings.TrimSpace(p.Tools[i].Name), needle) {
				tCopy := p.Tools[i]
				foundTool = &tCopy
				pluginDir = filepath.Dir(p.Path)
				break
			}
		}
		if foundTool != nil {
			break
		}
	}
	if foundTool == nil {
		return "", fmt.Errorf("TOOL_NOT_FOUND: plugin tool %q is not registered or disabled", needle)
	}
	timeout := time.Duration(foundTool.TimeoutSec) * time.Second
	if timeout <= 0 || timeout > 5*time.Minute {
		timeout = 60 * time.Second
	}
	if foundTool.Runtime == "pi" && strings.TrimSpace(foundTool.Entry) != "" {
		return RunPiExtensionTool(ctx, foundTool.Entry, workspaceDir, foundTool.Name, argsJSON, timeout)
	}
	if strings.TrimSpace(foundTool.Command) == "" {
		return "", fmt.Errorf("INVALID_TOOL: plugin tool %q has empty command", needle)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, foundTool.Command, foundTool.Args...)
	if strings.TrimSpace(workspaceDir) != "" {
		cmd.Dir = workspaceDir
	}
	cmd.Env = append(os.Environ(),
		"WLA_CWD="+workspaceDir,
		"WLA_PLUGIN_DIR="+pluginDir,
		"WLA_TOOL_NAME="+foundTool.Name,
		"WLA_TOOL_ARGS="+argsJSON,
	)
	if strings.TrimSpace(argsJSON) != "" {
		cmd.Stdin = strings.NewReader(argsJSON)
	}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("tool %q failed: %v\n%s", foundTool.Name, err, text)
		}
		return "", fmt.Errorf("tool %q failed: %w", foundTool.Name, err)
	}
	return text, nil
}

// RunPluginHooks executes all enabled plugin hooks for event ("beforeTurn" | "afterTurn" |
// "beforeShell" | "afterShell"). Hooks are fail-open unless they explicitly return {"block": true}.
func RunPluginHooks(ctx context.Context, dataDir, workspaceDir, event string, payload map[string]any) PluginHookResult {
	var res PluginHookResult
	if ctx == nil {
		ctx = context.Background()
	}
	bodyBytes, _ := json.Marshal(payload)

	for _, p := range DiscoverPluginsDetailed(dataDir, workspaceDir) {
		if !p.Enabled {
			continue
		}
		if len(p.PiHookEvents) > 0 && len(p.Extensions) > 0 {
			piRes := runPiHooksForPlugin(ctx, p, workspaceDir, event, payload)
			if strings.TrimSpace(piRes.AppendContext) != "" {
				if res.AppendContext != "" {
					res.AppendContext += "\n"
				}
				res.AppendContext += strings.TrimSpace(piRes.AppendContext)
			}
			if piRes.Blocked {
				res.Blocked = true
				res.Reason = piRes.Reason
				return res
			}
		}
		hookCmd := ""
		switch strings.ToLower(strings.TrimSpace(event)) {
		case "beforeturn", "before_turn":
			hookCmd = strings.TrimSpace(p.Hooks.BeforeTurn)
		case "afterturn", "after_turn":
			hookCmd = strings.TrimSpace(p.Hooks.AfterTurn)
		case "beforeshell", "before_shell":
			hookCmd = strings.TrimSpace(p.Hooks.BeforeShell)
		case "aftershell", "after_shell":
			hookCmd = strings.TrimSpace(p.Hooks.AfterShell)
		}
		if hookCmd == "" {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(hCtx, "pwsh", "-NoProfile", "-Command", hookCmd)
		if workspaceDir != "" {
			cmd.Dir = workspaceDir
		}
		cmd.Env = append(os.Environ(),
			"WLA_HOOK_EVENT="+event,
			"WLA_PLUGIN_NAME="+p.Name,
			"WLA_PLUGIN_DIR="+filepath.Dir(p.Path),
			"WLA_CWD="+workspaceDir,
		)
		cmd.Stdin = bytes.NewReader(bodyBytes)
		out, err := cmd.Output()
		cancel()
		if err != nil || len(bytes.TrimSpace(out)) == 0 {
			continue
		}
		var hr struct {
			Block         bool   `json:"block"`
			Reason        string `json:"reason"`
			AppendContext string `json:"appendContext"`
		}
		if json.Unmarshal(bytes.TrimSpace(out), &hr) != nil {
			continue
		}
		if strings.TrimSpace(hr.AppendContext) != "" {
			if res.AppendContext != "" {
				res.AppendContext += "\n"
			}
			res.AppendContext += strings.TrimSpace(hr.AppendContext)
		}
		if hr.Block {
			res.Blocked = true
			res.Reason = strings.TrimSpace(hr.Reason)
			if res.Reason == "" {
				res.Reason = fmt.Sprintf("blocked by plugin %q (%s hook)", p.Name, event)
			}
			return res
		}
	}
	return res
}

// DiscoverLocalMCPServers inspects well-known local MCP JSON configs and returns
// server names ONLY (never extracting env vars, headers, URLs with secrets, or tokens).
func DiscoverLocalMCPServers(workspaceDir string) []MCPServerSummary {
	var candidates []struct {
		label string
		path  string
	}
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		candidates = append(candidates, struct{ label, path string }{"project/.mcp.json", filepath.Join(ws, ".mcp.json")})
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidates = append(candidates,
			struct{ label, path string }{"mcporter", filepath.Join(home, ".mcporter", "mcporter.json")},
			struct{ label, path string }{"mcporter", filepath.Join(home, ".config", "mcporter", "mcporter.json")},
			struct{ label, path string }{"claude", filepath.Join(home, ".claude.json")},
			struct{ label, path string }{"cursor", filepath.Join(home, ".cursor", "mcp.json")},
		)
	}

	seen := make(map[string]MCPServerSummary)
	for _, cand := range candidates {
		raw, err := os.ReadFile(cand.path)
		if err != nil || len(raw) == 0 || len(raw) > 2<<20 {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		for _, field := range []string{"mcpServers", "servers"} {
			m, ok := doc[field].(map[string]any)
			if !ok {
				continue
			}
			for name := range m {
				clean := strings.TrimSpace(name)
				if clean == "" {
					continue
				}
				key := strings.ToLower(clean)
				if _, exists := seen[key]; !exists {
					seen[key] = MCPServerSummary{Name: clean, Source: cand.label}
				}
			}
		}
	}

	out := make([]MCPServerSummary, 0, len(seen))
	for _, s := range seen {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
