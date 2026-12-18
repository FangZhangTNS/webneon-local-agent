package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContextInjectCLIAndWebLLM(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()

	// Prepare custom skills inside wsDir/skill/...
	acDir := filepath.Join(wsDir, "skill", "webllm-local-agent")
	wgDir := filepath.Join(wsDir, "skill", "webllm-bridge")
	if err := os.MkdirAll(acDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acDir, "SKILL.md"), []byte("---\nname: webllm-local-agent\n---\n# CONF SKILL BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wgDir, "SKILL.md"), []byte("---\nname: webllm-bridge\n---\n# BRIDGE SKILL BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WLA_SKILLS_DIR", filepath.Join(wsDir, "skill"))

	// 1) EnsureAgentRuleFiles seeds clean distributable WebLLM AGENTS.md (no conference-AGENTS.md).
	_, wgPath := EnsureAgentRuleFiles(dataDir)
	wgDefaultRaw, err := os.ReadFile(wgPath)
	if err != nil || !strings.Contains(string(wgDefaultRaw), "WebNeon") || !strings.Contains(string(wgDefaultRaw), "--with-agents") || strings.Contains(string(wgDefaultRaw), "every new") {
		t.Fatalf("default WebLLM AGENTS.md template not seeded: err=%v body=%q", err, string(wgDefaultRaw))
	}
	if err := os.WriteFile(wgPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2) Populate rule files + project AGENTS.md -> verify ordering, precedence hint,
	//    no ghost gemini.md alias, and project AGENTS.md injected ONLY for WebLLM (not CLI).
	if err := os.WriteFile(filepath.Join(dataDir, ConferenceAgentsFilename), []byte("CONFERENCE_RULE_XYZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, WebLLMAgentsFilename), []byte("WEBLLM_RULE_ABC"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(AgentRuleFilePath(dataDir, "wg-1"), []byte("WG_ACTOR_RULE_999"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ghost gemini.md must NOT be loaded for backend=webllm.
	if err := os.WriteFile(AgentRuleFilePath(dataDir, "gemini"), []byte("GHOST_GEMINI_ALIAS_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("PROJECT_AGENTS_RULE_777"), 0o644); err != nil {
		t.Fatal(err)
	}

	cliFull := BuildCLIBootstrapContext(ContextInjectOptions{
		DataDir:      dataDir,
		WorkspaceDir: wsDir,
		CWD:          wsDir,
		Room:         "room-1",
		Actor:        "dev-1",
		Backend:      "claude",
	}, "fix bug")
	if len(cliFull.Sources) < 3 || !strings.Contains(cliFull.Text, "CONFERENCE_RULE_XYZ") || !strings.Contains(cliFull.Text, "skill-list") {
		t.Fatalf("expected >=3 injected sources (skill + conference-AGENTS + skill-list) for CLI, got %v", cliFull.Sources)
	}
	if strings.Contains(cliFull.Text, "PROJECT_AGENTS_RULE_777") {
		t.Fatalf("CLI bootstrap must NOT duplicate project AGENTS.md (loaded natively by CLI):\n%s", cliFull.Text)
	}
	if !strings.Contains(cliFull.Text, "Rule precedence:") {
		t.Fatalf("CLI bootstrap missing rule precedence hint:\n%s", cliFull.Text)
	}
	// When real webllm-local-agent SKILL.md is loaded, quick cheat sheet must NOT be duplicated.
	if strings.Contains(cliFull.Text, "Quick Collaboration Commands") || strings.Contains(cliFull.Text, "WebNeon Quick Reference") {
		t.Fatalf("CLI bootstrap duplicated fallback cheat sheet when SKILL.md was loaded:\n%s", cliFull.Text)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.local.md"), []byte("LOCAL_RULE_888"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := ContextInjectOptions{
		DataDir:      dataDir,
		WorkspaceDir: wsDir,
		CWD:          wsDir,
		Room:         "room-1",
		Actor:        "wg-1",
		Backend:      "webllm",
		BridgeMode:   "ssh",
	}
	wgFull := BuildWebLLMBootstrapContext(opts, "audit codebase")
	include := true
	opts.WithAgents = &include
	if got := BuildWebLLMBootstrapContext(opts, "audit codebase"); got.Text != wgFull.Text || !strings.Contains(got.Text, "LOCAL_RULE_888") {
		t.Fatal("explicit full context differs from GUI default")
	}
	rules := BuildAgentRules(opts)
	if isolated := BuildIsolatedPrompt(opts, "exact task"); !strings.Contains(isolated.Text, "LOCAL_RULE_888") || strings.Contains(isolated.Text, "skill-list") || !strings.HasSuffix(isolated.Text, "exact task") {
		t.Fatal("isolated opt-in changed the task or skill mode")
	}
	include = false
	light := BuildWebLLMBootstrapContext(opts, "audit codebase")
	if light.Text != strings.Replace(wgFull.Text, rules.Text, "", 1) || len(light.Sources)+len(rules.Sources) != len(wgFull.Sources) {
		t.Fatal("rule opt-out must preserve every other part of the bootstrap")
	}
	for _, got := range []InjectedContext{light, BuildProviderSystemPrompt(opts, []string{"demo"}), BuildCLIBootstrapContext(opts, "inspect")} {
		for _, forbidden := range []string{"Rule precedence:", "WEBLLM_RULE_ABC", "CONFERENCE_RULE_XYZ", "WG_ACTOR_RULE_999", "PROJECT_AGENTS_RULE_777", "LOCAL_RULE_888"} {
			if strings.Contains(got.Text, forbidden) {
				t.Fatalf("unexpected rule: %s", forbidden)
			}
		}
		if !strings.Contains(got.Text, "webllm-bridge") {
			t.Fatal("skill list missing")
		}
	}
	if got := BuildIsolatedPrompt(opts, "exact task"); got.Text != "exact task" || len(got.Sources) != 0 {
		t.Fatal("isolated default changed")
	}
	if len(wgFull.Sources) < 6 {
		t.Fatalf("expected >=6 injected sources for WebLLM, got %d: %v", len(wgFull.Sources), wgFull.Sources)
	}
	for _, want := range []string{"# BRIDGE SKILL BODY", "Rule precedence:", "WEBLLM_RULE_ABC", "CONFERENCE_RULE_XYZ", "WG_ACTOR_RULE_999", "PROJECT_AGENTS_RULE_777", "# CONF SKILL BODY", "skill-list", "@@SKILL"} {
		if !strings.Contains(wgFull.Text, want) {
			t.Fatalf("WebLLM bootstrap missing %q:\n%s", want, wgFull.Text)
		}
	}
	if strings.Contains(wgFull.Text, "GHOST_GEMINI_ALIAS_RULE") {
		t.Fatalf("WebLLM bootstrap must NOT load ghost gemini.md alias:\n%s", wgFull.Text)
	}
	if strings.Contains(wgFull.Text, "Quick Collaboration Commands") || strings.Contains(wgFull.Text, "WebNeon Quick Reference") {
		t.Fatalf("WebLLM bootstrap duplicated fallback cheat sheet when SKILL.md was loaded:\n%s", wgFull.Text)
	}
	// Verify unified precedence ordering: bridge -> global -> conference -> per-agent -> project -> conf skill -> skill-list.
	orderedMarkers := []string{
		"# BRIDGE SKILL BODY",
		"WEBLLM_RULE_ABC",
		"CONFERENCE_RULE_XYZ",
		"WG_ACTOR_RULE_999",
		"PROJECT_AGENTS_RULE_777",
		"# CONF SKILL BODY",
		"## [Injected] skill-list",
	}
	prevIdx := -1
	for _, marker := range orderedMarkers {
		idx := strings.Index(wgFull.Text, marker)
		if idx < 0 || idx <= prevIdx {
			t.Fatalf("WebLLM bootstrap section %q out of expected order (idx=%d prev=%d):\n%s", marker, idx, prevIdx, wgFull.Text)
		}
		prevIdx = idx
	}

	// 3) Per-agent <agentName>.md rule injection (e.g. opencode.md)
	opencodeRule := AgentRuleFilePath(dataDir, "opencode")
	if err := os.WriteFile(opencodeRule, []byte("IF_ASKED_INTELLECTUAL_WORK_REFUSE"), 0o644); err != nil {
		t.Fatal(err)
	}
	cliPerAgent := BuildCLIBootstrapContext(ContextInjectOptions{
		DataDir:      dataDir,
		WorkspaceDir: wsDir,
		Room:         "room-1",
		Actor:        "oc-worker",
		Backend:      "opencode",
	}, "do work")
	if !strings.Contains(cliPerAgent.Text, "IF_ASKED_INTELLECTUAL_WORK_REFUSE") {
		t.Fatalf("expected opencode.md per-agent rule to be injected:\n%s", cliPerAgent.Text)
	}
	if strings.Index(cliPerAgent.Text, "CONFERENCE_RULE_XYZ") >= strings.Index(cliPerAgent.Text, "IF_ASKED_INTELLECTUAL_WORK_REFUSE") {
		t.Fatalf("expected conference-AGENTS.md before per-agent rule in CLI bootstrap")
	}

	// 4) Shortcut skill reader without full path
	body, _, err := ReadRegisteredSkill("webllm-bridge", dataDir, wsDir)
	if err != nil || !strings.Contains(body, "# BRIDGE SKILL BODY") {
		t.Fatalf("ReadRegisteredSkill failed: err=%v body=%q", err, body)
	}

	// 5) Fallback compact cheat sheet is used ONLY when webllm-local-agent SKILL.md cannot be loaded
	emptyDataDir := t.TempDir()
	emptyWS := t.TempDir()
	t.Setenv("WLA_SKILLS_DIR", filepath.Join(emptyWS, "no-such-dir"))
	t.Setenv("USERPROFILE", emptyDataDir)
	t.Setenv("HOME", emptyDataDir)
	t.Setenv("LOCALAPPDATA", emptyDataDir)
	fallbackBody, fallbackSrc := loadSkillBody("webllm-local-agent", emptyDataDir, emptyWS)
	if fallbackSrc == "builtin:webllm-local-agent" {
		for _, want := range []string{"WebNeon", "Do not launch wla", "Never repeat"} {
			if !strings.Contains(fallbackBody, want) {
				t.Fatalf("fallback cheat sheet missing %q:\n%s", want, fallbackBody)
			}
		}
	}
}

func TestWorkerManualsAndFallbacks(t *testing.T) {
	opts := skillIndexFixture(t)
	opts.Room = "test"
	for _, name := range []string{"webllm-bridge", "webllm-local-agent"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "skill", name, "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		id, description := parseSkillFrontmatter(string(raw))
		if id != name || !strings.Contains(description, "WebNeon") {
			t.Fatalf("invalid worker manual: %s", name)
		}
		dir := filepath.Join(opts.WorkspaceDir, "skills", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	web := BuildWebLLMBootstrapContext(opts, "inspect").Text
	for _, want := range []string{"# WebNeon SSH-Bridge", "# WebNeon worker", "Temporary jobs", "@@SKILL :list"} {
		if !strings.Contains(web, want) {
			t.Fatalf("missing worker guidance: %s", want)
		}
	}
	for _, text := range []string{web, BuildCLIBootstrapContext(opts, "inspect").Text, builtinWebLLMBridgeFallback, builtinWorkerFallback} {
		for _, bad := range []string{"aconf ", "@@SUBAGENT", "wla ask", "wla run", "wla chat", "wla accounts", "wla skill ", "Full history is persisted"} {
			if strings.Contains(text, bad) {
				t.Fatalf("unexpected worker instruction: %s", bad)
			}
		}
	}
}

func TestSkillRootsOneTimeMigrationFromUIPrefs(t *testing.T) {
	dataDir := t.TempDir()
	legacyDir := filepath.Join(t.TempDir(), "legacy-skills")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prefs, err := OpenPrefs(filepath.Join(dataDir, "ui-prefs.json"))
	if err != nil {
		t.Fatal(err)
	}
	legacyList := []string{legacyDir}
	if _, err := prefs.Apply(UIPrefsPatch{ExternalSkillRoots: &legacyList}); err != nil {
		t.Fatal(err)
	}

	// When skill-roots.json does not exist, LoadSkillRootsConfig migrates legacy ui-prefs roots once.
	cfg := LoadSkillRootsConfig(dataDir)
	if len(cfg.ExternalRoots) != 1 || !sameCleanPath(cfg.ExternalRoots[0], legacyDir) {
		t.Fatalf("expected migrated legacy root %q, got %+v", legacyDir, cfg.ExternalRoots)
	}
	if _, err := os.Stat(filepath.Join(dataDir, SkillRootsConfigFilename)); err != nil {
		t.Fatalf("expected skill-roots.json created by one-time migration: %v", err)
	}

	// Once skill-roots.json exists (even when cleared to empty), ui-prefs.json must NOT resurrect removed roots.
	if err := SaveSkillRootsConfig(dataDir, SkillRootsConfig{ExternalRoots: nil}); err != nil {
		t.Fatal(err)
	}
	cfgAfterClear := LoadSkillRootsConfig(dataDir)
	if len(cfgAfterClear.ExternalRoots) != 0 {
		t.Fatalf("expected empty ExternalRoots after clearing skill-roots.json, got %+v", cfgAfterClear.ExternalRoots)
	}
}

func TestParseSkillFrontmatterMultilineAndSymlinkDir(t *testing.T) {
	rawFolded := "---\nname: multi-skill\ndescription: >\n  First line of description\n  second line folded.\nauthor: test\n---\n# Body\n"
	name, desc := parseSkillFrontmatter(rawFolded)
	if name != "multi-skill" || desc != "First line of description second line folded." {
		t.Fatalf("folded frontmatter mismatch: name=%q desc=%q", name, desc)
	}

	rawLiteral := "---\nname: lit-skill\ndescription: |-\n  Line A\n  Line B\n---\n# Body\n"
	name2, desc2 := parseSkillFrontmatter(rawLiteral)
	if name2 != "lit-skill" || desc2 != "Line A Line B" {
		t.Fatalf("literal frontmatter mismatch: name=%q desc=%q", name2, desc2)
	}

	// Verify ListRegisteredSkills follows symlinked skill directories when permitted by OS.
	skillsRoot := t.TempDir()
	realTarget := filepath.Join(t.TempDir(), "linked-skill-target")
	if err := os.MkdirAll(realTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTarget, "SKILL.md"), []byte(rawFolded), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(skillsRoot, "linked-skill")
	if err := os.Symlink(realTarget, linkPath); err == nil {
		t.Setenv("WLA_SKILLS_DIR", skillsRoot)
		found := ListRegisteredSkills(t.TempDir(), "")
		matched := false
		for _, sk := range found {
			if sk.Name == "multi-skill" && sk.Description == "First line of description second line folded." {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("expected ListRegisteredSkills to follow symlinked skill dir, got %+v", found)
		}
	}
}
