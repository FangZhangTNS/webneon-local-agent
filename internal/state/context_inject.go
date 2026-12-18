package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	ConferenceAgentsFilename = "conference-AGENTS.md"
	WebLLMAgentsFilename     = "webllm-AGENTS.md"
	WebLLMHomeAgentsFilename = "AGENTS.md"
	SkillRootsConfigFilename = "skill-roots.json"
)

// SkillRootsConfig persists user-mounted external skill directories (e.g.
// ~/.gemini/config/skills, ~/.config/opencode/skills) in <dataDir>/skill-roots.json.
type SkillRootsConfig struct {
	ExternalRoots []string `json:"externalRoots"`
}

// LoadSkillRootsConfig reads <dataDir>/skill-roots.json. When skill-roots.json
// does not exist yet and legacy <dataDir>/ui-prefs.json contains non-empty
// externalSkillRoots, it performs a one-time migration into skill-roots.json so
// skill-roots.json stays the single persisted source of truth.
func LoadSkillRootsConfig(dataDir string) SkillRootsConfig {
	return loadSkillRootsConfig(dataDir, true)
}

func loadSkillRootsConfig(dataDir string, migrate bool) SkillRootsConfig {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, SkillRootsConfigFilename))
	if err != nil {
		if os.IsNotExist(err) {
			if prefs, err := OpenPrefs(filepath.Join(dataDir, "ui-prefs.json")); err == nil {
				cfg := SkillRootsConfig{ExternalRoots: normalizeSkillRootList(prefs.Get().ExternalSkillRoots)}
				if migrate && len(cfg.ExternalRoots) > 0 {
					_ = SaveSkillRootsConfig(dataDir, cfg)
				}
				return cfg
			}
		}
		return SkillRootsConfig{}
	}
	var cfg SkillRootsConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return SkillRootsConfig{}
	}
	cfg.ExternalRoots = normalizeSkillRootList(cfg.ExternalRoots)
	return cfg
}

// SaveSkillRootsConfig atomically persists <dataDir>/skill-roots.json.
func SaveSkillRootsConfig(dataDir string, cfg SkillRootsConfig) error {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	var absolute []string
	for _, raw := range cfg.ExternalRoots {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		dir, err := AbsoluteSkillRoot(raw)
		if err != nil {
			return err
		}
		absolute = append(absolute, dir)
	}
	cfg.ExternalRoots = normalizeSkillRootList(absolute)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	_, err = writeFileAtomically(filepath.Join(dataDir, SkillRootsConfigFilename), append(raw, '\n'), 0o644)
	return err
}

// RegisteredSkill holds compact metadata for one installed skill in the software's
// skills/ registry directory.
type RegisteredSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
}

// MCPToolSummary is a compact, secret-free tool schema entry injected into WebLLM
// bootstrap prompts so WebGemini knows exact @@MCP tool names and argument shapes.
type MCPToolSummary struct {
	Server        string
	Name          string
	Description   string
	ParamsSummary string // e.g. `{"query": string, "limit"?: number}`
	ReadOnly      bool
}

// ContextInjectOptions configures one-time initial bootstrap context injection
// when a new CLI agent or WebLLM session is launched from WebNeon.
type ContextInjectOptions struct {
	Preset          string
	WithAgents      *bool  // nil keeps the GUI and existing API defaults; CLI sends an explicit choice.
	DataDir         string // Defaults to ~/.webllm-local-agent
	WorkspaceDir    string // Optional workspace/repo root
	Room            string
	Actor           string
	Title           string
	Backend         string
	CLIExe          string
	CWD             string
	Leader          bool
	BridgeMode      string           // "ssh" (default) | "sandbox"
	ReadOnly        bool             // Session-scoped read-only guardrail
	AvailableAgents string           // Optional pre-rendered summary of currently enabled summonable agents
	MCPTools        []MCPToolSummary // Optional cached MCP tool schemas for first-class @@MCP invocation
	preview         *ContextEstimate // Offline previews skip migrations and executable plugin discovery.
}

// InjectedContext is the rendered first-turn bootstrap preamble plus provenance.
type InjectedContext struct {
	Text    string
	Sources []string
}

// DefaultConfigDir returns the resolved configuration/data directory via ResolveConfigDir
// (WLA_DATA_DIR -> WLA_STATE_DIR -> ~/.webllm-local-agent).
func DefaultConfigDir() string {
	return ResolveConfigDir()
}

func AbsoluteSkillRoot(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("INVALID_INPUT: skill root is empty")
	}
	return filepath.Abs(expandHomePrefix(raw))
}

func expandHomePrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			if raw == "~" {
				return home
			}
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}

func splitEnvSkillDirs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		if r == ';' || r == ',' {
			return true
		}
		if runtime.GOOS != "windows" && r == ':' {
			return true
		}
		return false
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func resolveExternalSkillRoots(dataDir string, migrate bool) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		p := expandHomePrefix(raw)
		if p == "" {
			return
		}
		key := strings.ToLower(filepath.Clean(p))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	for _, p := range splitEnvSkillDirs(os.Getenv("WLA_SKILLS_DIRS")) {
		add(p)
	}
	cfg := loadSkillRootsConfig(dataDir, migrate)
	for _, p := range cfg.ExternalRoots {
		add(p)
	}
	return out
}

// findGitRoot walks upward from startDir looking for a .git directory or file.
// Returns "" if startDir is not inside a git repository.
func findGitRoot(startDir string) string {
	cur := strings.TrimSpace(startDir)
	if cur == "" {
		return ""
	}
	abs, err := filepath.Abs(cur)
	if err != nil {
		return ""
	}
	info, err := os.Stat(abs)
	if err != nil {
		return ""
	}
	if !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	for {
		if _, err := os.Stat(filepath.Join(abs, ".git")); err == nil {
			return abs
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return ""
		}
		abs = parent
	}
}

// DiscoverProjectAgentsFiles walks upward from startDir to the nearest .git root
// (or inspects only startDir when no .git ancestor exists) and returns existing
// AGENTS.md and AGENTS.local.md files ordered from repository root down to startDir.
func DiscoverProjectAgentsFiles(startDir string) []string {
	startDir = strings.TrimSpace(startDir)
	if startDir == "" {
		return nil
	}
	absStart, err := filepath.Abs(startDir)
	if err != nil {
		return nil
	}
	info, err := os.Stat(absStart)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		absStart = filepath.Dir(absStart)
	}

	var dirs []string
	gitRoot := findGitRoot(absStart)
	if gitRoot == "" {
		dirs = []string{absStart}
	} else {
		cur := absStart
		for {
			dirs = append(dirs, cur)
			if sameCleanPath(cur, gitRoot) {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		// Reverse so order is root -> child.
		for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
			dirs[i], dirs[j] = dirs[j], dirs[i]
		}
	}

	var found []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		for _, fname := range []string{"AGENTS.md", "AGENTS.local.md"} {
			cand := filepath.Join(dir, fname)
			fi, statErr := os.Stat(cand)
			if statErr != nil || fi.IsDir() {
				continue
			}
			key := strings.ToLower(filepath.Clean(cand))
			if !seen[key] {
				seen[key] = true
				found = append(found, cand)
			}
		}
	}
	return found
}

// ResolveSkillsRoots returns ordered skill registry directories across 4 clear tiers:
//  1. Explicit WLA_SKILLS_DIR env override
//  2. Standard WebLLM Home (<wgHome>/skills) + external mounted directories
//     (WLA_SKILLS_DIRS and <dataDir>/skill-roots.json, with one-time migration from ui-prefs.json)
//  3. Software built-in skills directories (<exeDir>/../skills, <exeDir>/skills, %LOCALAPPDATA%/WebNeon/skills)
//  4. Project-level (<projectRoot>/.agents/skills, <projectRoot>/skills, <ws>/.agents/skills, <ws>/skills)
//     plus legacy <dataDir>/skills compatibility fallback.
func ResolveSkillsRoots(dataDir, workspaceDir string) []string {
	return resolveSkillsRoots(dataDir, workspaceDir, true)
}

func resolveSkillsRoots(dataDir, workspaceDir string, migrate bool) []string {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	var roots []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = expandHomePrefix(dir)
		if dir == "" {
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = dir
		}
		if info, statErr := os.Stat(abs); statErr != nil || !info.IsDir() {
			return
		}
		key := strings.ToLower(filepath.Clean(abs))
		if !seen[key] {
			seen[key] = true
			roots = append(roots, abs)
		}
	}

	// Tier 1: Explicit WLA_SKILLS_DIR override
	if envRoot := strings.TrimSpace(os.Getenv("WLA_SKILLS_DIR")); envRoot != "" {
		add(envRoot)
	}

	// Tier 2: WebLLM standard <wgHome>/skills + user-mounted external skill dirs + pi package skill roots
	add(WebLLMSkillsDir(dataDir))
	for _, ext := range resolveExternalSkillRoots(dataDir, migrate) {
		add(ext)
	}
	for _, piSkillRoot := range DiscoverPiSkillRoots(dataDir, workspaceDir) {
		add(piSkillRoot)
	}

	// Tier 3: Software installation built-in skills directories
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		add(filepath.Join(exeDir, "..", "skills"))
		add(filepath.Join(exeDir, "skills"))
		add(filepath.Join(exeDir, "..", "skill"))
	}
	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		add(filepath.Join(localApp, "WebNeon", "skills"))
	}

	// Tier 4: Project-level skills + legacy <dataDir>/skills fallback
	ws := strings.TrimSpace(workspaceDir)
	if ws != "" {
		if gitRoot := findGitRoot(ws); gitRoot != "" && !sameCleanPath(gitRoot, ws) {
			add(filepath.Join(gitRoot, ".agents", "skills"))
			add(filepath.Join(gitRoot, "skills"))
		}
		add(filepath.Join(ws, ".agents", "skills"))
		add(filepath.Join(ws, "skills"))
	}
	add(filepath.Join(dataDir, "skills"))
	return roots
}

// ListRegisteredSkills discovers all SKILL.md entries in the software skill registry
// and parses their YAML name + description for lightweight index injection.
func ListRegisteredSkills(dataDir, workspaceDir string) []RegisteredSkill {
	return listRegisteredSkills(ResolveSkillsRoots(dataDir, workspaceDir))
}

func listRegisteredSkills(roots []string) []RegisteredSkill {
	byName := make(map[string]RegisteredSkill)
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			entryPath := filepath.Join(root, entry.Name())
			if !entry.IsDir() {
				// Follow Windows directory junctions and symlinks (os.ReadDir reports IsDir()==false for reparse points).
				info, statErr := os.Stat(entryPath)
				if statErr != nil || !info.IsDir() {
					continue
				}
			}
			skillPath := filepath.Join(entryPath, "SKILL.md")
			raw, readErr := os.ReadFile(skillPath)
			if readErr != nil {
				continue
			}
			name, desc := parseSkillFrontmatter(string(raw))
			if name == "" {
				name = entry.Name()
			}
			key := strings.ToLower(name)
			if _, exists := byName[key]; !exists {
				byName[key] = RegisteredSkill{
					Name:        name,
					Description: desc,
					Path:        skillPath,
				}
			}
		}
	}
	out := make([]RegisteredSkill, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ReadRegisteredSkill reads a registered skill by short name (or "<name>/<subpath>")
// without requiring the caller to know or type the full filesystem path.
func ReadRegisteredSkill(nameOrSub, dataDir, workspaceDir string) (body string, resolvedPath string, err error) {
	raw := strings.TrimSpace(strings.ReplaceAll(nameOrSub, `\`, "/"))
	if raw == "" {
		return "", "", fmt.Errorf("skill name is required")
	}
	if strings.Contains(raw, "..") || strings.HasPrefix(raw, "/") {
		return "", "", fmt.Errorf("invalid skill reference %q", nameOrSub)
	}
	if raw == ":list" || strings.HasPrefix(raw, ":list:") {
		return readSkillIndexPage(raw, dataDir, workspaceDir)
	}
	parts := strings.SplitN(raw, "/", 2)
	skillName := strings.TrimSpace(parts[0])
	subRel := "SKILL.md"
	if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
		subRel = filepath.FromSlash(strings.TrimSpace(parts[1]))
	}
	roots := ResolveSkillsRoots(dataDir, workspaceDir)
	var selected string
	for _, sk := range listRegisteredSkills(roots) {
		if strings.EqualFold(sk.Name, skillName) {
			selected = filepath.Dir(sk.Path)
			break
		}
	}
	// Legacy folder aliases are only used when no registered name matches.
	if selected == "" && skillName != "" {
		for _, root := range roots {
			dir := filepath.Join(root, skillName)
			if st, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil && st.Mode().IsRegular() {
				selected = dir
				break
			}
		}
	}
	if selected != "" {
		target := filepath.Join(selected, subRel)
		if b, rErr := os.ReadFile(target); rErr == nil {
			return strings.TrimSpace(string(b)), target, nil
		}
	}
	return "", "", fmt.Errorf("SKILL_NOT_FOUND: %q (run `wla skill list` to inspect registered skills)", nameOrSub)
}

// DefaultConferenceAgentsTemplate returns the default contents written to
// <dataDir>/conference-AGENTS.md on first setup, giving every launched agent
// absolute paths / CLI shortcuts to the conference skill, self-maintenance guide,
// free WebLLM recommendation, and authorization rules.
func DefaultConferenceAgentsTemplate(dataDir string) string {
	skillPath := ""
	if paths := candidateSkillPaths("webllm-local-agent", dataDir, ""); len(paths) > 0 {
		for _, p := range paths {
			if _, err := os.Stat(p); err == nil {
				skillPath = p
				break
			}
		}
		if skillPath == "" {
			skillPath = paths[0]
		}
	}
	customDocPath := ""
	if skillPath != "" {
		customDocPath = filepath.Join(filepath.Dir(skillPath), "references", "customization-and-management.md")
	}
	skillRef := "`wla skill read webllm-local-agent`"
	if skillPath != "" {
		skillRef = fmt.Sprintf("`%s` (or run `wla skill read webllm-local-agent`)", skillPath)
	}
	customDocRef := "`wla skill read webllm-local-agent/references/customization-and-management.md`"
	if customDocPath != "" {
		customDocRef = fmt.Sprintf("`%s` (or run `wla skill read webllm-local-agent/references/customization-and-management.md`)", customDocPath)
	}

	return fmt.Sprintf(`# WebNeon Default Workspace Rules (AGENTS.md)

1. **Workspace Context**: Read the companion skill before starting complex tasks: %s.
   - Keep replies concise, concrete, and backed by verified shell/tool outputs.
   - Avoid redundant narration or duplicate postings when no action is needed.

2. **Local Bridge Runtime**: Prefer the local `+"`webllm`"+` loopback bridge when the Chrome MV3 extension is online and healthy.

3. **Configuration & Customization Reference**: Before modifying AGENTS.md hierarchy, skill roots, plugin hooks, or runtime settings, review: %s.

4. **Safety & Cost Guardrails**:
   - Destructive deletions are intercepted by the Recycle-Only guardrail; always use recoverable deletion.
   - Do not invoke paid external CLIs without explicit user approval.

5. **Custom Workflow Notes (optional)**:
   - Preferred planning/review agents:
   - Preferred implementation/test agents:
`, skillRef, customDocRef)
}

// DefaultWebLLMAgentsTemplate returns the clean, privacy-free distributable
// default template written to ~/.webllm/AGENTS.md on first run if absent.
func DefaultWebLLMAgentsTemplate() string {
	return `# WebNeon — Global Rules (AGENTS.md)

This file defines your personal global instructions injected into every new WebNeon (` + "`wla`" + `) session.
Rule precedence: global (~/.webllm/AGENTS.md) -> per-agent -> project (AGENTS.md).

## Core Guidelines
- Prefer concise, direct answers backed by real shell/tool verification rather than guesswork.
- Batch related read-only inspection commands into a single ` + "`@@SH`" + ` block when possible.
- Never permanently delete files (` + "`rm`" + `, ` + "`del`" + `, ` + "`Remove-Item`" + `); always use ` + "`trash <path>`" + ` (Recycle-Only).
- Never print secrets, API keys, cookies, or ` + "`.env`" + ` contents into replies.
`
}

// EnsureAgentRuleFiles guarantees <dataDir>, <dataDir>/agents/,
// <wgHome>, <wgHome>/skills/, <wgHome>/plugins/, <wgHome>/prompts/, and
// <wgHome>/AGENTS.md exist (non-destructive).
func EnsureAgentRuleFiles(dataDir string) (confPath string, wgPath string) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	wgHome := ResolveWebLLMHome(dataDir)
	_ = os.MkdirAll(dataDir, 0o755)
	_ = os.MkdirAll(filepath.Join(dataDir, "agents"), 0o755)
	_ = os.MkdirAll(wgHome, 0o755)
	_ = os.MkdirAll(filepath.Join(wgHome, "skills"), 0o755)
	_ = os.MkdirAll(filepath.Join(wgHome, "plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(wgHome, "prompts"), 0o755)

	confPath = filepath.Join(dataDir, ConferenceAgentsFilename)
	wgPath = WebLLMAgentsPath(dataDir)

	wgBody, _ := loadRuleMarkdown(wgPath)
	if wgBody == "" {
		legacyWG := filepath.Join(dataDir, WebLLMAgentsFilename)
		if legacyRaw, err := os.ReadFile(legacyWG); err == nil && strings.TrimSpace(string(legacyRaw)) != "" {
			_, _ = writeFileAtomically(wgPath, legacyRaw, 0o644)
		} else if _, err := os.Stat(wgPath); os.IsNotExist(err) {
			_, _ = writeFileAtomically(wgPath, []byte(DefaultWebLLMAgentsTemplate()), 0o644)
		}
	}
	return confPath, wgPath
}

// LoadWebLLMGlobalRules loads WebLLM's global AGENTS.md, preferring the
// standard <wgHome>/AGENTS.md and seamlessly falling back to legacy
// <dataDir>/webllm-AGENTS.md when <wgHome>/AGENTS.md is empty.
func LoadWebLLMGlobalRules(dataDir string) (body string, src string) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	wgPath := WebLLMAgentsPath(dataDir)
	if body, src = loadRuleMarkdown(wgPath); body != "" {
		return body, src
	}
	legacyPath := filepath.Join(dataDir, WebLLMAgentsFilename)
	if body, src = loadRuleMarkdown(legacyPath); body != "" {
		return body, src
	}
	return "", ""
}

// AgentRuleFilePath returns the canonical per-agent instruction file path
// (`~/.webllm-local-agent/agents/<agentName>.md`), strictly sanitizing Windows
// illegal filename characters, control characters, and traversal sequences.
func AgentRuleFilePath(dataDir, agentName string) string {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	raw := strings.TrimSpace(agentName)
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			b.WriteByte('_')
		case ' ', '\t':
			b.WriteByte('-')
		default:
			b.WriteRune(r)
		}
	}
	safe := b.String()
	for strings.Contains(safe, "..") {
		safe = strings.ReplaceAll(safe, "..", "_")
	}
	safe = strings.Trim(safe, ". -_")
	if safe == "" || windowsDeviceID.MatchString(strings.ToLower(safe)) {
		safe = "agent"
	}
	return filepath.Join(dataDir, "agents", safe+".md")
}

// loadPerAgentRules loads optional `<actor>.md` and `<backend>.md` rules from
// `<dataDir>/agents/` (with read-only fallback to legacy `<dataDir>/<name>.md`),
// deduplicated by file path and omitted silently when empty.
func loadPerAgentRules(dataDir, actor, backend string) []struct{ Label, Body, Path string } {
	var names []string
	seenName := map[string]bool{}
	addName := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" {
			return
		}
		k := strings.ToLower(n)
		if !seenName[k] {
			seenName[k] = true
			names = append(names, n)
		}
	}
	addName(actor)
	addName(backend)

	var out []struct{ Label, Body, Path string }
	seenPath := map[string]bool{}
	for _, n := range names {
		safeBase := filepath.Base(AgentRuleFilePath(dataDir, n))
		candidates := []string{
			AgentRuleFilePath(dataDir, n),
			filepath.Join(dataDir, safeBase), // read-only legacy fallback
		}
		for _, c := range candidates {
			norm := strings.ToLower(filepath.Clean(c))
			if seenPath[norm] {
				continue
			}
			if body, src := loadRuleMarkdown(c); body != "" {
				seenPath[norm] = true
				out = append(out, struct{ Label, Body, Path string }{
					Label: filepath.Base(src),
					Body:  body,
					Path:  src,
				})
				break
			}
		}
	}
	return out
}

// BuildCLIBootstrapContext builds the one-time initial context for a newly spawned
// external CLI agent (ordered general -> specific; later rules override earlier ones):
//  1. webllm-local-agent SKILL.md body (or compact fallback cheat sheet if skill file is unavailable)
//  2. conference-AGENTS.md (omitted silently when empty)
//  3. <actor>.md / <backend>.md per-agent rules (omitted silently when empty)
//  4. Lightweight skill-list index
//
// Project-level AGENTS.md / AGENTS.local.md are intentionally NOT injected here:
// external CLIs (Claude Code, Codex, OpenCode, Gemini CLI, etc.) discover and load
// project AGENTS.md natively at startup; injecting them again wastes tokens and
// interferes with each CLI's native rule precedence.
func BuildCLIBootstrapContext(opts ContextInjectOptions, userPrompt string) InjectedContext {
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	wsDir := nonEmpty(opts.WorkspaceDir, opts.CWD)
	var b strings.Builder
	var sources []string

	if opts.Actor != "" || opts.Room != "" {
		fmt.Fprintf(&b, "# WebNeon Session — %s", nonEmpty(opts.Actor, "agent"))
		if opts.Title != "" {
			fmt.Fprintf(&b, " [%s]", opts.Title)
		}
		b.WriteString("\n\n")
		if opts.Room != "" {
			fmt.Fprintf(&b, "- Room: `%s` (`aconf context --room %s --since-cursor`)\n", opts.Room, opts.Room)
		}
		if opts.Backend != "" {
			fmt.Fprintf(&b, "- Backend: `%s`\n", opts.Backend)
		}
		if opts.CWD != "" {
			fmt.Fprintf(&b, "- Working Directory: `%s`\n", opts.CWD)
		}
		if opts.CLIExe != "" {
			fmt.Fprintf(&b, "- CLI: `%s`\n", opts.CLIExe)
		}
		if opts.Leader {
			b.WriteString("- Role: **Leader seat** for this room.\n")
		}
		b.WriteString("\n")
	}

	if body, src := loadSkillBody("webllm-local-agent", dataDir, wsDir); body != "" {
		b.WriteString("## [Injected] WebNeon Skill Manual\n\n")
		b.WriteString(body)
		b.WriteString("\n\n")
		sources = append(sources, src)
	}

	if opts.WithAgents == nil || *opts.WithAgents {
		confBody, confSrc := loadRuleMarkdown(filepath.Join(dataDir, ConferenceAgentsFilename))
		perAgentRules := loadPerAgentRules(dataDir, opts.Actor, opts.Backend)
		if confBody != "" || len(perAgentRules) > 0 {
			b.WriteString("> Rule precedence: conference-AGENTS.md -> per-agent rules (later sections override earlier ones; project AGENTS.md is loaded natively by the CLI).\n\n")
		}
		if confBody != "" {
			b.WriteString("## [Injected] conference-AGENTS.md\n\n")
			b.WriteString(confBody)
			b.WriteString("\n\n")
			sources = append(sources, confSrc)
		}

		for _, rule := range perAgentRules {
			fmt.Fprintf(&b, "## [Injected] %s\n\n%s\n\n", rule.Label, rule.Body)
			sources = append(sources, rule.Path)
		}
	}

	if opts.writeSkillIndex(&b, ListRegisteredSkills(dataDir, wsDir), cliSkillIndex) {
		sources = append(sources, "skill-list")
	}

	// Lightweight pi-inspired plugins discovered in ~/.webllm/plugins/ and workspace .webllm/plugins/
	if plugins := DiscoverWebLLMPlugins(dataDir, wsDir); len(plugins) > 0 {
		b.WriteString("## [Injected] WebLLM Plugins\n\n")
		b.WriteString("Invoke installed plugins via `@@SH` using their declared command or read their manifest for full options:\n\n")
		for _, pl := range plugins {
			line := fmt.Sprintf("- `%s`", pl.Name)
			if pl.Description != "" {
				line += ": " + pl.Description
			}
			if pl.Command != "" {
				line += fmt.Sprintf(" (`%s`)", pl.Command)
			}
			if pl.Usage != "" {
				line += " — " + pl.Usage
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
		sources = append(sources, "webllm-plugins")
	}

	// Secret-free local MCP server directory + cached tool schemas for native @@MCP / @@TOOL mcp: invocation
	mcps := DiscoverLocalMCPServers(wsDir)
	if len(opts.MCPTools) > 0 || len(mcps) > 0 {
		b.WriteString("## [Injected] Native Local MCP Servers & Tools\n\n")
		b.WriteString("Invoke local MCP tools directly via `@@MCP <server>.<tool> {<json args>}` (or `@@TOOL mcp:<server>.<tool> {<json args>}`):\n\n")
		expandedServers := map[string]bool{}
		if len(opts.MCPTools) > 0 {
			for _, t := range opts.MCPTools {
				srv := strings.TrimSpace(t.Server)
				name := strings.TrimSpace(t.Name)
				if srv == "" || name == "" {
					continue
				}
				expandedServers[strings.ToLower(srv)] = true
				params := strings.TrimSpace(t.ParamsSummary)
				if params == "" {
					params = "{}"
				}
				line := fmt.Sprintf("- `@@MCP %s.%s %s`", srv, name, params)
				if t.ReadOnly {
					line += " `[read-only]`"
				}
				if desc := strings.TrimSpace(t.Description); desc != "" {
					if len(desc) > 180 {
						desc = desc[:180] + "..."
					}
					line += " — " + desc
				}
				b.WriteString(line + "\n")
			}
			b.WriteString("\n")
		}
		var unexpanded []string
		for _, srv := range mcps {
			if expandedServers[strings.ToLower(srv.Name)] {
				continue
			}
			unexpanded = append(unexpanded, fmt.Sprintf("- `%s` (source: %s)", srv.Name, srv.Source))
		}
		if len(unexpanded) > 0 {
			b.WriteString("Additional discovered MCP servers:\n")
			b.WriteString(strings.Join(unexpanded, "\n") + "\n\n")
		}
		sources = append(sources, "mcp-servers")
	}

	b.WriteString("## [Injected] Subagent Delegation\n\n")
	b.WriteString("For isolated research, review, or parallel sub-tasks, emit:\n")
	b.WriteString("`@@SUBAGENT {\"role\":\"researcher\",\"task\":\"...\",\"readOnly\":true,\"isolate\":\"none\"}`\n")
	b.WriteString("Set `\"isolate\":\"worktree\"` with `\"readOnly\":false` to run write tasks in an isolated git worktree.\n\n")

	if avail := strings.TrimSpace(opts.AvailableAgents); avail != "" {
		b.WriteString(avail)
		b.WriteString("\n\n")
		sources = append(sources, "available-agents")
	}

	b.WriteString("## Task / User Message\n\n")
	b.WriteString(strings.TrimSpace(userPrompt))
	b.WriteString("\n")

	return InjectedContext{
		Text:    b.String(),
		Sources: sources,
	}
}

// BuildAgentRules keeps the rule hierarchy separate from skills and tool access.
func BuildAgentRules(opts ContextInjectOptions) InjectedContext {
	if opts.WithAgents != nil && !*opts.WithAgents {
		return InjectedContext{}
	}
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	var b strings.Builder
	var sources []string
	add := func(label, path, text string) {
		if text == "" {
			return
		}
		if len(sources) == 0 {
			b.WriteString("> Rule precedence: global -> conference -> per-agent -> project (later sections override earlier ones).\n\n")
		}
		fmt.Fprintf(&b, "## [Injected] %s\n\n%s\n\n", label, text)
		sources = append(sources, path)
	}
	body, path := LoadWebLLMGlobalRules(dataDir)
	add(fmt.Sprintf("WebLLM %s (%s)", filepath.Base(path), path), path, body)
	body, path = loadRuleMarkdown(filepath.Join(dataDir, ConferenceAgentsFilename))
	add(ConferenceAgentsFilename, path, body)
	for _, rule := range loadPerAgentRules(dataDir, opts.Actor, opts.Backend) {
		add(rule.Label, rule.Path, rule.Body)
	}
	for _, project := range DiscoverProjectAgentsFiles(nonEmpty(opts.CWD, opts.WorkspaceDir)) {
		body, path = loadRuleMarkdown(project)
		add(fmt.Sprintf("Project %s (%s)", filepath.Base(path), path), path, body)
	}
	if opts.preview != nil {
		opts.preview.AgentsMdTokens = EstimateTokens(b.String())
	}
	return InjectedContext{Text: b.String(), Sources: sources}
}

// BuildIsolatedPrompt never imports the shell bootstrap or grants additional tools.
func BuildIsolatedPrompt(opts ContextInjectOptions, task string) InjectedContext {
	result := InjectedContext{Text: strings.TrimSpace(task)}
	if opts.WithAgents != nil && *opts.WithAgents {
		rules := BuildAgentRules(opts)
		if rules.Text != "" {
			result.Text = rules.Text + "## Task / User Message\n\n" + result.Text
			result.Sources = rules.Sources
		}
	}
	return result
}

// BuildWebLLMBootstrapContext builds the one-time initial context for WebLLM
// (ordered general -> specific -> project; later rules override earlier ones):
//  1. webllm-bridge SKILL.md body (Linux-style SSH bridge manual)
//  2. Global rule: <wgHome>/AGENTS.md (falling back to legacy webllm-AGENTS.md only when empty)
//  3. Conference supplement: conference-AGENTS.md (omitted when empty)
//  4. Per-agent rules: <actor>.md / <backend>.md (omitted when empty)
//  5. Project-level rules: AGENTS.md / AGENTS.local.md (.git root -> CWD, omitted when absent/empty)
//  6. webllm-local-agent SKILL.md body (or compact fallback cheat sheet) + skill-list index
func BuildWebLLMBootstrapContext(opts ContextInjectOptions, userPrompt string) InjectedContext {
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	wsDir := nonEmpty(opts.WorkspaceDir, opts.CWD)
	mode := strings.ToLower(strings.TrimSpace(opts.BridgeMode))
	if mode == "" {
		mode = "ssh"
	}

	var b strings.Builder
	var sources []string

	fmt.Fprintf(&b, "# WebNeon WebLLM Session — %s", nonEmpty(opts.Actor, "web-gemini"))
	if opts.Title != "" {
		fmt.Fprintf(&b, " [%s]", opts.Title)
	}
	b.WriteString("\n\n")
	if opts.Room != "" {
		fmt.Fprintf(&b, "- Room: `%s`\n", opts.Room)
	}
	if opts.CWD != "" {
		fmt.Fprintf(&b, "- Initial Host CWD: `%s`\n", opts.CWD)
	}
	fmt.Fprintf(&b, "- Bridge Mode: `%s`\n", mode)
	if opts.ReadOnly {
		b.WriteString("- Safety Mode: **READ-ONLY** (session-scoped guardrail: file edits, writes, and mutating shell commands are blocked; inspect, analyze, and report only)\n")
	}
	b.WriteString("\n")
	if opts.Preset == "shell" {
		b.WriteString("## Shell preset\n\nUse only the operations listed for this task.\n\n")
		rules := BuildAgentRules(opts)
		b.WriteString(rules.Text)
		sources = append(sources, rules.Sources...)
		if opts.writeSkillIndex(&b, listRegisteredSkills(resolveSkillsRoots(dataDir, wsDir, opts.preview == nil)), cliSkillIndex) {
			sources = append(sources, "skill-list")
		}
		b.WriteString("## Task / User Message\n\n" + strings.TrimSpace(userPrompt) + "\n")
		return InjectedContext{Text: b.String(), Sources: sources}
	}
	b.WriteString("## [Injected] Execution Efficiency & Output Budget\n\n")
	b.WriteString("- Each `@@SH` command safely returns up to **14,000 characters** (~350-500 lines), executes via a temp script file (supports large heredocs/scripts up to 512 KB in a single turn — no need to split into PART1EOF/PART2EOF), and you may emit up to **10 batched ops** per turn.\n")
	b.WriteString("- First-class file ops `@@BRIDGE {\"op\":\"write_file\",\"path\":\"...\",\"content\":\"...\"}` and `append_file` are also supported.\n")
	b.WriteString("- **Do NOT waste turns paginating 150-250 lines at a time with repeated `sed -n` calls.** Read entire medium files or batch multiple small files in ONE shell command (e.g. `cat a.py; echo '=== b.py ==='; cat b.py`), and inspect any attached context bundle / workspace tree first.\n\n")

	roots := resolveSkillsRoots(dataDir, wsDir, opts.preview == nil)
	if body, src := loadSkillFromRoots("webllm-bridge", wsDir, roots); body != "" {
		b.WriteString("## [Injected] WebLLM Bridge Skill\n\n")
		b.WriteString(body)
		b.WriteString("\n\n")
		sources = append(sources, src)
	}

	rules := BuildAgentRules(opts)
	b.WriteString(rules.Text)
	sources = append(sources, rules.Sources...)

	if body, src := loadSkillFromRoots("webllm-local-agent", wsDir, roots); body != "" {
		b.WriteString("## [Injected] WebNeon Skill\n\n")
		b.WriteString(body)
		b.WriteString("\n\n")
		sources = append(sources, src)
	}

	if opts.writeSkillIndex(&b, listRegisteredSkills(roots), webSkillIndex) {
		sources = append(sources, "skill-list")
	}

	// pi-style Plugins (tools callable via @@TOOL <name> <json>, custom commands, lifecycle hooks)
	if plugins := opts.bootstrapPlugins(dataDir, wsDir); len(plugins) > 0 {
		var enabledPlugins []string
		var toolLines []string
		for _, pl := range plugins {
			if !pl.Enabled {
				continue
			}
			line := fmt.Sprintf("- `%s` [%s]", pl.Name, pl.Scope)
			if pl.Description != "" {
				line += ": " + pl.Description
			}
			if pl.Command != "" {
				line += fmt.Sprintf(" (`%s`)", pl.Command)
			}
			if pl.Usage != "" {
				line += " — " + pl.Usage
			}
			enabledPlugins = append(enabledPlugins, line)
			for _, t := range pl.Tools {
				tLine := fmt.Sprintf("- `@@TOOL %s {\"...\": \"...\"}`", t.Name)
				if t.Description != "" {
					tLine += " — " + t.Description
				}
				toolLines = append(toolLines, tLine)
			}
		}
		if len(enabledPlugins) > 0 {
			b.WriteString("## [Injected] WebLLM Plugins & Custom Tools\n\n")
			b.WriteString(strings.Join(enabledPlugins, "\n") + "\n\n")
			if len(toolLines) > 0 {
				b.WriteString("Callable plugin tools (emit on its own line; result returns via `@@RESULT`):\n")
				b.WriteString(strings.Join(toolLines, "\n") + "\n\n")
			}
			sources = append(sources, "webllm-plugins")
		}
	}

	// Secret-free local MCP server directory + cached tool schemas for native @@MCP / @@TOOL mcp: invocation
	var mcps []MCPServerSummary
	if opts.preview == nil {
		mcps = DiscoverLocalMCPServers(wsDir)
	}
	if len(opts.MCPTools) > 0 || len(mcps) > 0 {
		b.WriteString("## [Injected] Native Local MCP Servers & Tools\n\n")
		b.WriteString("Invoke local MCP tools directly via `@@MCP <server>.<tool> {<json args>}` (or `@@TOOL mcp:<server>.<tool> {<json args>}`):\n\n")
		expandedServers := map[string]bool{}
		if len(opts.MCPTools) > 0 {
			for _, t := range opts.MCPTools {
				srv := strings.TrimSpace(t.Server)
				name := strings.TrimSpace(t.Name)
				if srv == "" || name == "" {
					continue
				}
				expandedServers[strings.ToLower(srv)] = true
				params := strings.TrimSpace(t.ParamsSummary)
				if params == "" {
					params = "{}"
				}
				line := fmt.Sprintf("- `@@MCP %s.%s %s`", srv, name, params)
				if t.ReadOnly {
					line += " `[read-only]`"
				}
				if desc := strings.TrimSpace(t.Description); desc != "" {
					if len(desc) > 180 {
						desc = desc[:180] + "..."
					}
					line += " — " + desc
				}
				b.WriteString(line + "\n")
			}
			b.WriteString("\n")
		}
		var unexpanded []string
		for _, srv := range mcps {
			if expandedServers[strings.ToLower(srv.Name)] {
				continue
			}
			unexpanded = append(unexpanded, fmt.Sprintf("- `%s` (source: %s)", srv.Name, srv.Source))
		}
		if len(unexpanded) > 0 {
			b.WriteString("Additional discovered MCP servers:\n")
			b.WriteString(strings.Join(unexpanded, "\n") + "\n\n")
		}
		sources = append(sources, "mcp-servers")
	}

	b.WriteString("## [Injected] Subagent Delegation\n\n")
	b.WriteString("For isolated research, review, or parallel sub-tasks, emit:\n")
	b.WriteString("`@@SUBAGENT {\"role\":\"researcher\",\"task\":\"...\",\"readOnly\":true,\"isolate\":\"none\"}`\n")
	b.WriteString("Set `\"isolate\":\"worktree\"` with `\"readOnly\":false` to run write tasks in an isolated git worktree.\n\n")

	if avail := strings.TrimSpace(opts.AvailableAgents); avail != "" {
		b.WriteString(avail)
		b.WriteString("\n\n")
		sources = append(sources, "available-agents")
	}

	b.WriteString("## Task / User Message\n\n")
	b.WriteString(strings.TrimSpace(userPrompt))
	b.WriteString("\n")

	return InjectedContext{
		Text:    b.String(),
		Sources: sources,
	}
}

// BuildProviderSystemPrompt builds a clean system prompt for native structured tool-calling
// LLM providers (reusing AGENTS.md hierarchy, skills, plugins, and MCP catalog without text-marker boilerplate).
func BuildProviderSystemPrompt(opts ContextInjectOptions, mcpServers []string) InjectedContext {
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	wsDir := nonEmpty(opts.WorkspaceDir, opts.CWD)
	projectStart := nonEmpty(opts.CWD, opts.WorkspaceDir)
	mode := strings.ToLower(strings.TrimSpace(opts.BridgeMode))
	if mode == "" {
		mode = "ssh"
	}

	var b strings.Builder
	var sources []string

	fmt.Fprintf(&b, "You are %s running inside WebNeon (native tool-calling runtime).\n", nonEmpty(opts.Actor, "agent"))
	if opts.CWD != "" {
		fmt.Fprintf(&b, "Workspace root: %s (mode: %s).\n", opts.CWD, mode)
	}
	if opts.ReadOnly {
		b.WriteString("Safety Mode: READ-ONLY (session-scoped guardrail: file edits, writes, and mutating shell commands are blocked; inspect, analyze, and report only).\n")
	}
	b.WriteString("Use the provided structured tools directly instead of printing raw shell fences. Batch read-only inspections instead of paginating small line slices. Never permanently delete files; use recycle_file or OS trash.\n\n")

	rulesStart := b.Len()
	if opts.WithAgents == nil || *opts.WithAgents {
		if wgGlobalBody, wgGlobalSrc := LoadWebLLMGlobalRules(dataDir); wgGlobalBody != "" {
			fmt.Fprintf(&b, "## Global Rules (%s)\n\n%s\n\n", filepath.Base(wgGlobalSrc), wgGlobalBody)
			sources = append(sources, wgGlobalSrc)
		}
		for _, rule := range loadPerAgentRules(dataDir, opts.Actor, opts.Backend) {
			fmt.Fprintf(&b, "## Agent Rules (%s)\n\n%s\n\n", rule.Label, rule.Body)
			sources = append(sources, rule.Path)
		}
		for _, projPath := range DiscoverProjectAgentsFiles(projectStart) {
			if body, src := loadRuleMarkdown(projPath); body != "" {
				fmt.Fprintf(&b, "## Project %s\n\n%s\n\n", filepath.Base(src), body)
				sources = append(sources, src)
			}
		}
	}
	if opts.preview != nil {
		opts.preview.AgentsMdTokens = EstimateTokens(b.String()[rulesStart:])
	}
	roots := resolveSkillsRoots(dataDir, wsDir, opts.preview == nil)
	target := providerSkillIndex
	if opts.Preset == "shell" {
		target = cliSkillIndex
	}
	if opts.writeSkillIndex(&b, listRegisteredSkills(roots), target) {
		sources = append(sources, "skill-list")
	}
	if opts.Preset == "shell" {
		return InjectedContext{Text: b.String(), Sources: sources}
	}
	if plugins := opts.bootstrapPlugins(dataDir, wsDir); len(plugins) > 0 {
		var toolLines []string
		for _, pl := range plugins {
			if !pl.Enabled {
				continue
			}
			for _, t := range pl.Tools {
				line := fmt.Sprintf("- `%s`", t.Name)
				if t.Description != "" {
					line += ": " + t.Description
				}
				toolLines = append(toolLines, line)
			}
		}
		if len(toolLines) > 0 {
			b.WriteString("## Plugin Tools (invoke via `run_tool`)\n\n")
			b.WriteString(strings.Join(toolLines, "\n") + "\n\n")
			sources = append(sources, "webllm-plugins")
		}
	}
	if len(mcpServers) > 0 {
		b.WriteString("## Configured MCP Servers (invoke via `mcp_call`)\n\n")
		for _, srv := range mcpServers {
			fmt.Fprintf(&b, "- `%s`\n", srv)
		}
		b.WriteString("\n")
		sources = append(sources, "mcp-servers")
	}
	return InjectedContext{Text: b.String(), Sources: sources}
}

func loadRuleMarkdown(path string) (string, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	body := strings.TrimSpace(string(raw))
	if body == "" {
		return "", ""
	}
	return body, path
}

func loadSkillBody(skillName, dataDir, workspaceDir string) (string, string) {
	return loadSkillFromRoots(skillName, workspaceDir, ResolveSkillsRoots(dataDir, workspaceDir))
}

func loadSkillFromRoots(skillName, workspaceDir string, roots []string) (string, string) {
	for _, p := range skillPathsFromRoots(skillName, workspaceDir, roots) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		body := stripYAMLFrontmatter(string(raw))
		if body != "" {
			return body, p
		}
	}
	if skillName == "webllm-bridge" {
		return builtinWebLLMBridgeFallback, "builtin:webllm-bridge"
	}
	return builtinAgentsConferenceFallback, "builtin:webllm-local-agent"
}

func candidateSkillPaths(skillName, dataDir, workspaceDir string) []string {
	return skillPathsFromRoots(skillName, workspaceDir, ResolveSkillsRoots(dataDir, workspaceDir))
}

func skillPathsFromRoots(skillName, workspaceDir string, roots []string) []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := strings.ToLower(filepath.Clean(p))
		if !seen[key] {
			seen[key] = true
			paths = append(paths, p)
		}
	}
	for _, root := range roots {
		add(filepath.Join(root, skillName, "SKILL.md"))
	}
	if skillName == "webllm-local-agent" || skillName == "webllm-bridge" {
		if ws := strings.TrimSpace(workspaceDir); ws != "" {
			add(filepath.Join(ws, "skill", skillName, "SKILL.md"))
			if gitRoot := findGitRoot(ws); gitRoot != "" {
				add(filepath.Join(gitRoot, "skill", skillName, "SKILL.md"))
			}
		}
	}
	if skillName == "webllm-local-agent" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			add(filepath.Join(home, ".gemini", "config", "skills", skillName, "SKILL.md"))
			add(filepath.Join(home, ".codex", "skills", skillName, "SKILL.md"))
			add(filepath.Join(home, ".config", "opencode", "skills", skillName, "SKILL.md"))
		}
	}
	return paths
}

func parseSkillFrontmatter(raw string) (name string, description string) {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmed := strings.TrimLeft(s, "\ufeff \t\n")
	if !strings.HasPrefix(trimmed, "---\n") {
		return "", ""
	}
	rest := trimmed[4:]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return "", ""
	}
	fm := rest[:endIdx]
	lines := strings.Split(fm, "\n")
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "name:") && name == "" {
			name = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "name:")), `"'`)
		} else if strings.HasPrefix(l, "description:") && description == "" {
			val := strings.TrimSpace(strings.TrimPrefix(l, "description:"))
			if val == ">" || val == ">-" || val == ">+" || val == "|" || val == "|-" || val == "|+" {
				var parts []string
				for j := i + 1; j < len(lines); j++ {
					next := lines[j]
					if strings.TrimSpace(next) == "" {
						continue
					}
					if next[0] != ' ' && next[0] != '\t' {
						break
					}
					parts = append(parts, strings.TrimSpace(next))
					i = j
				}
				description = strings.Join(parts, " ")
			} else {
				description = strings.Trim(val, `"'`)
			}
		}
	}
	return name, description
}

func stripYAMLFrontmatter(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmed := strings.TrimLeft(s, "\ufeff \t\n")
	if strings.HasPrefix(trimmed, "---\n") {
		rest := trimmed[4:]
		if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
			return strings.TrimSpace(rest[idx+5:])
		}
		if idx := strings.Index(rest, "\n---"); idx >= 0 && idx+4 == len(rest) {
			return ""
		}
	}
	return strings.TrimSpace(trimmed)
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

const builtinWebLLMBridgeFallback = `# WebLLM SSH-Bridge
Execute host Linux commands via:
@@SH
<command>
@@END
Single line: @@SH <command>
Read a registered skill by name: @@SKILL <name>
Upload host file to sandbox: @@UPLOAD <path>
Save sandbox artifact to host: @@DOWNLOAD "<dest>" [name]
Use 'trash <path>' instead of rm/del. Reply naturally without @@SH when finished.`

const builtinAgentsConferenceFallback = `# WebNeon Quick Reference (fallback when webllm-local-agent SKILL.md is unavailable)
- Room roster & authorized backends: aconf who [--summonable]
- Post update: aconf say [--to @a,@b] "message"
- 1v1 peer ask: aconf ask <actor> "question" [--backend ID] [--async] [--mirror]
- Task handoff: aconf handoff <actor> "summary" [--files a.go] [--next "..."] [--artifact PATH]
- Shared board: aconf board set|get|list|del <key> [value]
- Unified inbox & wait: aconf inbox [--wait --timeout 10m --mention] (re-enter after handling until room concludes)
- Incremental room context: aconf context --room <room> --since-cursor
- Read skill shortcut: aconf skill list | aconf skill read <name>
- Cost boundary: never autonomously choose a paid CLI; only webllm is free when connected.`
