package state

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiThemeJSONParsingXterm256AndSafeCSS(t *testing.T) {
	t.Setenv("WLA_DISABLE_PI_HOME", "1")
	tmp := t.TempDir()
	wlaHome := filepath.Join(tmp, "wla-home")
	t.Setenv("WLA_HOME", wlaHome)
	dataDir := filepath.Join(tmp, "data")
	themesDir := filepath.Join(wlaHome, "themes")
	if err := os.MkdirAll(themesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	themeJSON := `{
  "$schema": "https://raw.githubusercontent.com/badlogic/pi-mono/main/packages/coding-agent/theme-schema.json",
  "name": "Tokyo Night Pi",
  "vars": {
    "brandAccent": "#7aa2f7",
    "surface": "#24283b",
    "mutedIdx": 244
  },
  "colors": {
    "accent": "brandAccent",
    "border": 60,
    "text": "#c0caf5",
    "muted": "mutedIdx",
    "userMessageBg": "surface",
    "success": "#9ece6a",
    "error": "#f7768e"
  }
}`
	if err := os.WriteFile(filepath.Join(themesDir, "tokyo-night-pi.json"), []byte(themeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sibling CSS with both safe styling and disallowed external @import/url.
	siblingCSS := `@import url("https://evil.example/a.css");
.msg-bubble { border-radius: 14px; }
body { background-image: url(https://evil.example/bg.png); }
`
	if err := os.WriteFile(filepath.Join(themesDir, "tokyo-night-pi.css"), []byte(siblingCSS), 0o644); err != nil {
		t.Fatal(err)
	}

	themes := DiscoverThemes(dataDir, "")
	var found *struct {
		id, appearance, accent, muted, border, css string
	}
	for _, th := range themes {
		if th.ID == "pi:tokyo-night-pi" {
			found = &struct {
				id, appearance, accent, muted, border, css string
			}{
				id:         th.ID,
				appearance: th.Appearance,
				accent:     th.CSSVars["--accent"],
				muted:      th.CSSVars["--muted"],
				border:     th.CSSVars["--border"],
				css:        th.CustomCSS,
			}
			break
		}
	}
	if found == nil {
		t.Fatalf("expected pi:tokyo-night-pi in discovered themes, got %+v", themes)
	}
	if found.appearance != "dark" {
		t.Fatalf("appearance = %q, want dark", found.appearance)
	}
	if found.accent != "#7aa2f7" {
		t.Fatalf("--accent = %q, want #7aa2f7", found.accent)
	}
	if found.muted != "#808080" { // xterm 244 => 8 + (244-232)*10 = 128 => #808080
		t.Fatalf("--muted (xterm 244) = %q, want #808080", found.muted)
	}
	if !strings.Contains(found.css, ".msg-bubble") {
		t.Fatalf("expected safe sibling CSS preserved, got %q", found.css)
	}
	if strings.Contains(found.css, "@import") || strings.Contains(found.css, "evil.example") {
		t.Fatalf("expected external @import/url stripped from theme CSS, got %q", found.css)
	}

	// Verify Prefs accepts pi:<slug> themes and persists them cleanly.
	prefs, err := OpenPrefs(filepath.Join(dataDir, "ui-prefs.json"))
	if err != nil {
		t.Fatal(err)
	}
	wantTheme := "pi:tokyo-night-pi"
	updated, err := prefs.Apply(UIPrefsPatch{Theme: &wantTheme})
	if err != nil {
		t.Fatalf("Apply pi theme failed: %v", err)
	}
	if updated.Theme != wantTheme {
		t.Fatalf("updated.Theme = %q, want %q", updated.Theme, wantTheme)
	}
}

func TestPiPackagePromptsSkillsThemesAndPositionalArgs(t *testing.T) {
	t.Setenv("WLA_DISABLE_PI_HOME", "1")
	tmp := t.TempDir()
	wlaHome := filepath.Join(tmp, "wla-home")
	t.Setenv("WLA_HOME", wlaHome)
	dataDir := filepath.Join(tmp, "data")
	ws := filepath.Join(tmp, "workspace")

	pkgDir := filepath.Join(wlaHome, "plugins", "demo-pi-pack")
	for _, sub := range []string{"themes", "prompts", "skills/demo-skill"} {
		if err := os.MkdirAll(filepath.Join(pkgDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pkgJSON := `{
  "name": "demo-pi-pack",
  "version": "1.2.0",
  "description": "Demo pi package with theme, prompt, and skill",
  "keywords": ["pi-package"],
  "pi": {
    "themes": ["./themes/"],
    "prompts": ["./prompts/"],
    "skills": ["./skills/"]
  }
}`
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "themes", "solar-light.json"), []byte(`{
  "name": "Solar Light",
  "colors": { "userMessageBg": "#fdf6e3", "accent": "#268bd2", "text": "#586e75" }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prompts", "review-file.md"), []byte(`---
description: Review a file with focus
---
Review $1 focusing on ${@:2} in {{project}}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "skills", "demo-skill", "SKILL.md"), []byte(`---
name: demo-skill
description: Skill bundled inside a pi package
---
# Demo Skill
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Theme discovered with light appearance auto-detection.
	themes := DiscoverThemes(dataDir, ws)
	foundLight := false
	for _, th := range themes {
		if th.ID == "pi:solar-light" {
			foundLight = true
			if th.Appearance != "light" {
				t.Fatalf("expected light appearance for #fdf6e3, got %q", th.Appearance)
			}
			if th.Source != "pi-package" {
				t.Fatalf("expected source=pi-package, got %q", th.Source)
			}
		}
	}
	if !foundLight {
		t.Fatalf("expected pi:solar-light theme from pi package")
	}

	// 2. Prompt discovered and positional args ($1, ${@:2}) expanded.
	expanded, _, matched := ExpandSlashTemplate(dataDir, ws, "myproj", "/review-file", "main.go error handling and locks")
	if !matched {
		t.Fatalf("expected /review-file prompt template to match")
	}
	wantExpanded := "Review main.go focusing on error handling and locks in myproj"
	if expanded != wantExpanded {
		t.Fatalf("expanded = %q, want %q", expanded, wantExpanded)
	}

	// 3. Skill root discovered from pi.skills.
	roots := DiscoverPiSkillRoots(dataDir, ws)
	foundSkillRoot := false
	wantRoot := filepath.Clean(filepath.Join(pkgDir, "skills"))
	for _, r := range roots {
		if strings.EqualFold(filepath.Clean(r), wantRoot) {
			foundSkillRoot = true
			break
		}
	}
	if !foundSkillRoot {
		t.Fatalf("expected pi skill root %q in %v", wantRoot, roots)
	}
}

func TestPiExtensionNodeSidecarToolCommandAndHooks(t *testing.T) {
	rt := DetectNodeRuntime()
	if !rt.Available {
		t.Skip("Node.js not available on PATH; skipping pi extension sidecar test")
	}

	t.Setenv("WLA_DISABLE_PI_HOME", "1")
	tmp := t.TempDir()
	wlaHome := filepath.Join(tmp, "wla-home")
	t.Setenv("WLA_HOME", wlaHome)
	dataDir := filepath.Join(tmp, "data")
	ws := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	extFileName := "guard.mjs"
	extSource := `export default function(pi) {
  pi.registerTool({
    name: "pi_greet",
    description: "Greet a target",
    readOnly: true,
    async execute(_id, params) {
      return { content: [{ type: "text", text: "hello " + (params.who || "world") }] };
    },
  });
  pi.registerCommand("pingpi", {
    description: "Run local pi ping command",
    async handler(args, ctx) {
      ctx.ui.notify("pong:" + args.trim());
    },
  });
  pi.on("tool_call", async (event) => {
    if (event.toolName === "bash" && event.input && String(event.input.command || "").includes("forbidden-cmd")) {
      return { block: true, reason: "blocked by pi guard" };
    }
  });
  pi.on("before_agent_start", async () => {
    return { systemPrompt: "PI_INJECTED_NOTE" };
  });
}
`
	if rt.SupportsStripTS {
		extFileName = "guard.ts"
		extSource = `import type { ExtensionAPI } from "@mariozechner/pi-coding-agent";
` + extSource
	}

	pkgDir := filepath.Join(wlaHome, "plugins", "pi-guard")
	if err := os.MkdirAll(filepath.Join(pkgDir, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "extensions", extFileName), []byte(extSource), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgJSON := `{"name":"pi-guard","version":"0.1.0","pi":{"extensions":["./extensions/` + extFileName + `"]}}`
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. DiscoverPluginsDetailed inspects the pi extension and surfaces tools, commands, and hooks.
	plugins := DiscoverPluginsDetailed(dataDir, ws)
	var guard *struct {
		kind    string
		tools   int
		cmds    int
		hooks   int
		warning string
	}
	for _, p := range plugins {
		if p.Name == "pi-guard" {
			guard = &struct {
				kind    string
				tools   int
				cmds    int
				hooks   int
				warning string
			}{p.Kind, len(p.Tools), len(p.Commands), len(p.PiHookEvents), p.RuntimeWarning}
			break
		}
	}
	if guard == nil {
		t.Fatalf("expected pi-guard in DiscoverPluginsDetailed, got %+v", plugins)
	}
	if guard.kind != "pi-package" || guard.tools != 1 || guard.cmds != 1 || guard.hooks != 2 {
		t.Fatalf("unexpected pi-guard discovery: %+v", guard)
	}

	// 2. RunPluginTool routes transparently to the embedded Node sidecar.
	out, err := RunPluginTool(context.Background(), dataDir, ws, "pi_greet", `{"who":"pi-user"}`)
	if err != nil {
		t.Fatalf("RunPluginTool(pi_greet) failed: %v", err)
	}
	if out != "hello pi-user" {
		t.Fatalf("RunPluginTool output = %q, want %q", out, "hello pi-user")
	}

	// 3. ExecuteSlashCommand runs the pi command handler locally (sendAsPrompt=false).
	cmdOut, _, sendAsPrompt, matched, err := ExecuteSlashCommand(context.Background(), dataDir, ws, "demo", "/pingpi", "42")
	if err != nil || !matched {
		t.Fatalf("ExecuteSlashCommand(/pingpi) failed: matched=%v err=%v", matched, err)
	}
	if sendAsPrompt || cmdOut != "pong:42" {
		t.Fatalf("ExecuteSlashCommand got output=%q sendAsPrompt=%v, want pong:42 / false", cmdOut, sendAsPrompt)
	}

	// 4. RunPluginHooks maps beforeShell -> tool_call and blocks forbidden commands.
	hrBlock := RunPluginHooks(context.Background(), dataDir, ws, "beforeShell", map[string]any{
		"script": "echo forbidden-cmd",
		"cwd":    ws,
	})
	if !hrBlock.Blocked || !strings.Contains(hrBlock.Reason, "blocked by pi guard") {
		t.Fatalf("expected beforeShell blocked by pi tool_call hook, got %+v", hrBlock)
	}

	// 5. RunPluginHooks maps beforeTurn -> before_agent_start and appends context.
	hrTurn := RunPluginHooks(context.Background(), dataDir, ws, "beforeTurn", map[string]any{"room": "default"})
	if hrTurn.Blocked || !strings.Contains(hrTurn.AppendContext, "PI_INJECTED_NOTE") {
		t.Fatalf("expected beforeTurn AppendContext from pi hook, got %+v", hrTurn)
	}
}
