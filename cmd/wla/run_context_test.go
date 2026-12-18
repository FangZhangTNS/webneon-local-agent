package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"webllm-local-agent/internal/state"
)

func TestRunDryRunContext(t *testing.T) {
	data, ws, mounted := runTestState(t), t.TempDir(), t.TempDir()
	for _, key := range []string{"USERPROFILE", "HOME", "LOCALAPPDATA", "WLA_HOME"} {
		t.Setenv(key, data)
	}
	t.Setenv("WLA_DISABLE_PI_HOME", "1")
	t.Setenv("WLA_SKILLS_DIR", "")
	t.Setenv("WLA_SKILLS_DIRS", "")
	t.Setenv("WLA_SKILL_INDEX_BUDGET", "1")
	legacy, err := json.Marshal(state.UIPrefs{ExternalSkillRoots: []string{mounted}})
	if err != nil {
		t.Fatal(err)
	}
	runFixtureFile(t, data, "ui-prefs.json", string(legacy))
	runFixtureFile(t, ws, "AGENTS.md", "PRIVATE-RULE")
	skill := filepath.Join(mounted, "PRIVATE-SKILL")
	if err := os.Mkdir(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	runFixtureFile(t, skill, "SKILL.md", "---\nname: PRIVATE-SKILL\ndescription: PRIVATE-DESCRIPTION\n---\nPRIVATE-MANUAL")
	plugins := filepath.Join(ws, ".webllm", "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	runFixtureFile(t, plugins, "check.mjs", `import {writeFileSync} from 'node:fs'; writeFileSync('executed', '1');`)
	const prompt = "PRIVATE-PROMPT"
	preview := func(flags ...string) runContextPreview {
		t.Helper()
		args := append([]string{"--contract", "v1", "run", "--dry-run", "--root", ws}, flags...)
		code, out := captureCLIStdout(t, append(args, prompt))
		var env struct {
			Data struct {
				Context runContextPreview
				Tools   []string
			}
		}
		if code != 0 || json.Unmarshal([]byte(out), &env) != nil || strings.Contains(out, "PRIVATE-") || strings.Contains(out, "AGENTS.md") || strings.Contains(out, "SKILL.md") {
			t.Fatalf("unexpected or unredacted preview for %v, exit %d", flags, code)
		}
		c := env.Data.Context
		if c.EstimateSource != "local" || len(c.Excludes) == 0 || c.PromptTokens != state.EstimateTokens(prompt) || c.EstimatedTokens != c.InjectedTokens+c.PromptTokens {
			t.Fatalf("bad local estimate: %+v", c)
		}
		if slices.Contains(flags, "--preset") && slices.Contains(env.Data.Tools, "skill.read") {
			t.Fatal("preview granted a tool outside the preset")
		}
		return c
	}
	for _, provider := range []string{"webllm", "fixture"} {
		scope := "web-bootstrap"
		if provider == "fixture" {
			scope = "provider-system"
		}
		base := preview("--preset", "shell", "--provider", provider)
		with := preview("--preset", "shell", "--provider", provider, "--with-agents")
		want := state.SkillIndexEstimate{Enabled: true, BudgetTokens: 1, Total: 1, Omitted: 1}
		if base.SkillIndex != want || with.SkillIndex != want || !base.Bootstrap || base.Scope != scope || base.AgentsMd || base.AgentsMdTokens != 0 || base.InjectedTokens == 0 || !with.AgentsMd || with.AgentsMdTokens == 0 || with.EstimatedTokens <= base.EstimatedTokens {
			t.Fatalf("shell %s: %+v / %+v", provider, base, with)
		}
		for _, preset := range []string{"ask", "review", "edit"} {
			plain := preview("--preset", preset, "--provider", provider)
			rules := preview("--preset", preset, "--provider", provider, "--with-agents")
			disabled := state.SkillIndexEstimate{BudgetTokens: 1}
			if plain.SkillIndex != disabled || rules.SkillIndex != disabled || plain.Bootstrap || rules.Bootstrap || plain.Scope != "prompt-only" || plain.InjectedTokens != 0 || rules.Scope != "rules-only" || !rules.AgentsMd || rules.AgentsMdTokens == 0 {
				t.Fatalf("isolated %s %s: %+v / %+v", provider, preset, plain, rules)
			}
		}
	}
	for _, flags := range [][]string{{"--mode", "sandbox"}, {"--clean"}, {"--steer", "--with-agents"}, {"--provider", "fixture", "--clean"}} {
		if got := preview(flags...); got.Bootstrap || got.SkillIndex.Enabled || got.InjectedTokens != 0 {
			t.Fatalf("unexpected bootstrap for %v: %+v", flags, got)
		}
	}
	t.Setenv("WLA_SKILL_INDEX_BUDGET", "0")
	if got := preview("--provider", "fixture", "--mode", "sandbox"); !got.Bootstrap || got.SkillIndex.BudgetTokens != 0 || got.SkillIndex.Included != 1 || got.SkillIndex.Omitted != 0 || got.SkillIndex.EstimatedTokens == 0 {
		t.Fatalf("unlimited provider: %+v", got)
	}
	if entries, err := os.ReadDir(data); err != nil || len(entries) != 1 || entries[0].Name() != "ui-prefs.json" {
		t.Fatalf("preview changed state: %v %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "executed")); !os.IsNotExist(err) {
		t.Fatal("preview loaded executable plugin code")
	}
}
