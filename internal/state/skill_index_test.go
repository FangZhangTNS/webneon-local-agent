package state

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSkillIndexBudgetParsing(t *testing.T) {
	for raw, want := range map[string]int{
		"": 2048, "-1": 2048, "NaN": 2048, "1.5": 2048, "9223372036854775808": 2048, " 7 ": 7, "0": 0,
	} {
		t.Setenv("WLA_SKILL_INDEX_BUDGET", raw)
		if got := skillIndexBudget(); got != want {
			t.Errorf("budget %q: got %d, want %d", raw, got, want)
		}
	}
}

func TestSkillIndexCombinedBudget(t *testing.T) {
	skills := []RegisteredSkill{{Name: "a", Description: "\u6d4b"}, {Name: "b", Description: "\u8bd5"}, {Name: "c", Description: "\u6d4b"}}
	budget := 2 * EstimateTokens(skillIndexRow(skills[0]))
	t.Setenv("WLA_SKILL_INDEX_BUDGET", strconv.Itoa(budget))
	var b strings.Builder
	var preview ContextEstimate
	opts := ContextInjectOptions{preview: &preview}
	opts.writeSkillIndex(&b, skills, webSkillIndex)
	if !strings.Contains(b.String(), skillIndexRow(skills[0])+skillIndexRow(skills[1])) || strings.Contains(b.String(), skillIndexRow(skills[2])) || preview.SkillIndex.EstimatedTokens != budget || preview.SkillIndex.Omitted != 1 {
		t.Fatalf("expected only the first two rows: %+v", preview.SkillIndex)
	}
}

func skillIndexFixture(t *testing.T) ContextInjectOptions {
	t.Helper()
	data, ws := t.TempDir(), t.TempDir()
	for _, key := range []string{"USERPROFILE", "HOME", "LOCALAPPDATA", "WLA_HOME"} {
		t.Setenv(key, data)
	}
	t.Setenv("WLA_DISABLE_PI_HOME", "1")
	t.Setenv("WLA_SKILLS_DIR", filepath.Join(ws, "skills"))
	t.Setenv("WLA_SKILLS_DIRS", "")
	return ContextInjectOptions{DataDir: data, WorkspaceDir: ws, CWD: ws, ReadOnly: true}
}

func writeIndexSkill(t *testing.T, opts ContextInjectOptions, dir, name, desc string) {
	t.Helper()
	path := filepath.Join(opts.WorkspaceDir, "skills", dir)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: " + desc + "\n---\nmanual-for-" + name
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSkillIndexAcrossBootstraps(t *testing.T) {
	opts := skillIndexFixture(t)
	long := strings.Repeat("\u6d4b\u8bd5", 3000)
	writeIndexSkill(t, opts, "alias", "a-big", long)
	writeIndexSkill(t, opts, "b", "b", "\u6d4b\u8bd5")
	writeIndexSkill(t, opts, "webllm-bridge", "webllm-bridge", "bridge description")
	writeIndexSkill(t, opts, "webllm-local-agent", "webllm-local-agent", "worker description")
	if err := os.WriteFile(filepath.Join(opts.WorkspaceDir, "AGENTS.md"), []byte("TEST-PROJECT-RULE"), 0o600); err != nil {
		t.Fatal(err)
	}
	row := "- `b`: \u6d4b\u8bd5\n"
	budget := EstimateTokens(row)
	t.Setenv("WLA_SKILL_INDEX_BUDGET", strconv.Itoa(budget))
	web := BuildWebLLMBootstrapContext(opts, "task").Text
	provider := BuildProviderSystemPrompt(opts, nil).Text
	cli := BuildCLIBootstrapContext(opts, "task").Text
	for _, got := range []string{web, provider, cli} {
		if !utf8.ValidString(got) || !strings.Contains(got, row) || strings.Contains(got, "a-big") || !strings.Contains(got, "3 skill(s) omitted") || strings.Contains(got, "wla skill ") {
			t.Fatal("expected one complete row plus a discovery hint")
		}
	}
	if !strings.Contains(cli, "Ask the host for omitted entries") {
		t.Fatal("missing host lookup instructions")
	}
	for _, got := range []string{web, provider} {
		if !strings.Contains(got, "TEST-PROJECT-RULE") || !strings.Contains(got, "READ-ONLY") || !strings.Contains(got, ":list") {
			t.Fatal("lost rules, permission guard or no-shell discovery")
		}
	}
	if !strings.Contains(web, "manual-for-webllm-bridge") || !strings.Contains(web, "manual-for-webllm-local-agent") || !strings.Contains(cli, "manual-for-webllm-local-agent") {
		t.Fatal("budget affected required manuals")
	}
	for _, native := range []bool{false, true} {
		est := PreviewRunContext(opts, "task", native, true)
		want := SkillIndexEstimate{Enabled: true, BudgetTokens: budget, EstimatedTokens: budget, Total: 4, Included: 1, Omitted: 3}
		if est.SkillIndex != want || est.AgentsMdTokens == 0 || est.InjectedTokens <= est.AgentsMdTokens || est.EstimatedTokens != est.InjectedTokens+EstimateTokens("task") {
			t.Fatalf("preview: %+v", est)
		}
	}
	page, _, err := ReadRegisteredSkill(":list", opts.DataDir, opts.WorkspaceDir)
	if err != nil || !strings.Contains(page, "a-big") || strings.Contains(page, long) || strings.Contains(page, opts.WorkspaceDir) {
		t.Fatalf("index lookup: %v", err)
	}
	body, _, err := ReadRegisteredSkill("a-big", opts.DataDir, opts.WorkspaceDir)
	if err != nil || !strings.Contains(body, "manual-for-a-big") || !strings.Contains(body, long) {
		t.Fatalf("omitted skill lookup: %v", err)
	}
	t.Setenv("WLA_SKILL_INDEX_BUDGET", "0")
	full := BuildWebLLMBootstrapContext(opts, "task").Text
	if !strings.Contains(full, long) || strings.Contains(full, "omitted from this index") || !strings.Contains(full, "bridge description") {
		t.Fatal("explicit zero must keep the full index")
	}
	t.Setenv("WLA_SKILL_INDEX_BUDGET", "1")
	if got := PreviewRunContext(opts, "task", false, true).SkillIndex; got.Included != 0 || got.Omitted != 4 || got.EstimatedTokens != 0 {
		t.Fatalf("tiny budget: %+v", got)
	}
}

func TestRegisteredSkillKeepsReferencesInSelectedRoot(t *testing.T) {
	opts := skillIndexFixture(t)
	low := opts
	low.WorkspaceDir = t.TempDir()
	t.Setenv("WLA_SKILLS_DIRS", filepath.Join(low.WorkspaceDir, "skills"))
	writeIndexSkill(t, opts, "alias", "tool", "high")
	writeIndexSkill(t, low, "tool", "tool", "low")
	read := func(ref string) (string, error) {
		body, _, err := ReadRegisteredSkill(ref, opts.DataDir, opts.WorkspaceDir)
		return body, err
	}
	if body, err := read("tool"); err != nil || !strings.Contains(body, "description: high") {
		t.Fatal(body, err)
	}
	if err := os.WriteFile(filepath.Join(low.WorkspaceDir, "skills", "tool", "ref.md"), []byte("low"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := read("tool/ref.md"); err == nil {
		t.Fatal("mixed skill roots")
	}
	if err := os.WriteFile(filepath.Join(opts.WorkspaceDir, "skills", "alias", "ref.md"), []byte("high"), 0600); err != nil {
		t.Fatal(err)
	}
	if body, err := read("tool/ref.md"); err != nil || body != "high" {
		t.Fatal(body, err)
	}
}

func TestShellPresetOnlyAdvertisesEnabledTools(t *testing.T) {
	opts := skillIndexFixture(t)
	opts.Preset = "shell"
	opts.MCPTools = []MCPToolSummary{{Server: "fixture", Name: "lookup"}}
	writeIndexSkill(t, opts, "tool", "tool", "test")
	for _, readOnly := range []bool{false, true} {
		opts.ReadOnly = readOnly
		for _, text := range []string{BuildWebLLMBootstrapContext(opts, "task").Text, BuildProviderSystemPrompt(opts, []string{"fixture"}).Text} {
			for _, op := range []string{"@@SKILL", "@@TOOL", "@@MCP", "@@SUBAGENT", "read_skill", "run_tool", "mcp_call"} {
				if strings.Contains(text, op) {
					t.Fatalf("unexpected %s in %s", op, text)
				}
			}
			if !strings.Contains(text, "`tool`: test") || !strings.Contains(text, "request it from the host") || strings.Contains(text, "wla skill ") {
				t.Fatal(text)
			}
		}
	}
}

func TestSkillIndexDiscoveryPagination(t *testing.T) {
	opts := skillIndexFixture(t)
	t.Setenv("WLA_SKILL_INDEX_BUDGET", "1")
	for i := range 30 {
		name := fmt.Sprintf("skill-%02d", i)
		writeIndexSkill(t, opts, name, name, strings.Repeat("\u6d4b", 160))
	}
	first, _, err := ReadRegisteredSkill(":list", opts.DataDir, opts.WorkspaceDir)
	_, next, more := strings.Cut(first, "Next: ")
	if err != nil || !more || !utf8.ValidString(first) {
		t.Fatalf("first page: %v, more=%v", err, more)
	}
	last, _, err := ReadRegisteredSkill(strings.TrimSpace(next), opts.DataDir, opts.WorkspaceDir)
	if err != nil || !utf8.ValidString(last) || strings.Contains(last, "Next:") {
		t.Fatalf("last page: %v", err)
	}
	for i := range 30 {
		if strings.Count(first+last, fmt.Sprintf("`skill-%02d`", i)) != 1 {
			t.Fatalf("missing or duplicate entry %d", i)
		}
	}
	for _, ref := range []string{":list:-1", ":list:bad", ":list:../secret"} {
		if _, _, err := ReadRegisteredSkill(ref, opts.DataDir, opts.WorkspaceDir); err == nil {
			t.Fatalf("invalid reference accepted: %s", ref)
		}
	}
}
