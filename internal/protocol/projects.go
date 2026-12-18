package protocol

// Project represents a first-class managed workspace/repository inside WebNeon.
type Project struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Path         string   `json:"path"`
	DefaultMode  string   `json:"defaultMode"` // "ssh" | "sandbox"
	Description  string   `json:"description,omitempty"`
	Pinned       bool     `json:"pinned,omitempty"`
	Active       bool     `json:"active,omitempty"`
	IsGitRepo    bool     `json:"isGitRepo,omitempty"`
	HasAgentsMD  bool     `json:"hasAgentsMd,omitempty"`
	AgentsFiles  []string `json:"agentsFiles,omitempty"`
	PluginCount  int      `json:"pluginCount,omitempty"`
	PromptCount  int      `json:"promptCount,omitempty"`
	SkillCount   int      `json:"skillCount,omitempty"`
	SessionCount int      `json:"sessionCount,omitempty"`
	LastOpenedAt string   `json:"lastOpenedAt,omitempty"`
	CreatedAt    string   `json:"createdAt,omitempty"`
	UpdatedAt    string   `json:"updatedAt,omitempty"`
}

type ProjectUpsertRequest struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	Path        string `json:"path"`
	DefaultMode string `json:"defaultMode,omitempty"`
	Description string `json:"description,omitempty"`
	Pinned      *bool  `json:"pinned,omitempty"`
}

type ProjectsListResponse struct {
	ActiveProjectID string    `json:"activeProjectId,omitempty"`
	Projects        []Project `json:"projects"`
}

// DirectForkRequest clones an existing session into a brand-new independent branch
// (preserving local SQLite history & WebLLMDB hydration baseline without touching the parent).
type DirectForkRequest struct {
	Room       string `json:"room,omitempty"`
	FromActor  string `json:"fromActor"`
	NewActor   string `json:"newActor"`
	TargetRoom string `json:"targetRoom,omitempty"`
	UpToSeq    int    `json:"upToSeq,omitempty"` // optional: fork from a specific message seq (0 = all)
}

// DirectDeleteRequest safely deletes an active session after saving an automatic archive backup.
type DirectDeleteRequest struct {
	Room  string `json:"room,omitempty"`
	Actor string `json:"actor"`
}

// PluginTool declares a callable local tool exposed by a native or pi-compatible plugin (`@@TOOL <name> <json>`).
type PluginTool struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	TimeoutSec  int      `json:"timeoutSec,omitempty"`
	ReadOnly    bool     `json:"readOnly,omitempty"`
	Runtime     string   `json:"runtime,omitempty"` // "" / "native" | "pi"
	Entry       string   `json:"entry,omitempty"`   // pi extension module path when Runtime == "pi"
}

// PluginCommand declares a custom slash command (`/<name> [args]`) provided by a plugin.
type PluginCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Template    string `json:"template,omitempty"`
	Mode        string `json:"mode,omitempty"`    // optional override: "ssh" | "sandbox"
	Runtime     string `json:"runtime,omitempty"` // "" / "native" | "pi"
	Entry       string `json:"entry,omitempty"`   // pi extension module path when Runtime == "pi"
}

// PluginHooks declares optional lifecycle hook executables invoked with JSON on stdin.
type PluginHooks struct {
	BeforeTurn  string `json:"beforeTurn,omitempty"`
	AfterTurn   string `json:"afterTurn,omitempty"`
	BeforeShell string `json:"beforeShell,omitempty"`
	AfterShell  string `json:"afterShell,omitempty"`
}

// PluginInfo is the API view of one discovered WLA or pi-compatible plugin (global, project, or pi-home scoped).
type PluginInfo struct {
	Name           string          `json:"name"`
	Version        string          `json:"version,omitempty"`
	Description    string          `json:"description,omitempty"`
	Kind           string          `json:"kind,omitempty"` // "native" | "pi-package" | "pi-extension"
	Scope          string          `json:"scope"`          // "global" | "project" | "pi"
	Enabled        bool            `json:"enabled"`
	Command        string          `json:"command,omitempty"`
	Usage          string          `json:"usage,omitempty"`
	Tools          []PluginTool    `json:"tools,omitempty"`
	Commands       []PluginCommand `json:"commands,omitempty"`
	Hooks          PluginHooks     `json:"hooks,omitempty"`
	PiHookEvents   []string        `json:"piHookEvents,omitempty"`
	Themes         []string        `json:"themes,omitempty"`
	Extensions     []string        `json:"extensions,omitempty"`
	RuntimeWarning string          `json:"runtimeWarning,omitempty"`
	Path           string          `json:"path"`
}

// ThemeInfo represents a built-in, pi-compatible JSON theme, or custom desktop CSS theme.
type ThemeInfo struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Source     string            `json:"source"`     // "builtin" | "pi-theme" | "pi-package" | "custom"
	Scope      string            `json:"scope"`      // "builtin" | "global" | "project" | "pi"
	Appearance string            `json:"appearance"` // "dark" | "light" | "system"
	CSSVars    map[string]string `json:"cssVars,omitempty"`
	CustomCSS  string            `json:"customCss,omitempty"`
	Preview    []string          `json:"preview,omitempty"` // [bg, surface, accent, text]
	Path       string            `json:"path,omitempty"`
}

// PromptTemplate represents a pi-style Markdown prompt template (`~/.webllm/prompts/*.md`
// or `<project>/.webllm/prompts/*.md` or pi package `prompts`) invocable as `/<name> [args]`.
type PromptTemplate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope"` // "global" | "project" | "pi"
	Body        string `json:"body"`
	Path        string `json:"path"`
}
