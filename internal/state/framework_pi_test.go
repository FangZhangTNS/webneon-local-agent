package state

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"webllm-local-agent/internal/protocol"
)

func TestProjectManagerCRUDAndActiveSelection(t *testing.T) {
	dataDir := t.TempDir()
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws1, "AGENTS.md"), []byte("# Proj1"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewDirectChatManager(dataDir)
	defer mgr.Close()
	pm := NewProjectManager(dataDir, mgr.SQLite())

	p1, err := pm.Upsert(protocol.ProjectUpsertRequest{Name: "alpha", Path: ws1, DefaultMode: "ssh", Description: "first"})
	if err != nil {
		t.Fatalf("Upsert p1: %v", err)
	}
	if !p1.HasAgentsMD || !p1.Active {
		t.Fatalf("expected p1 active with AGENTS.md, got %+v", p1)
	}

	p2, err := pm.Upsert(protocol.ProjectUpsertRequest{Name: "beta", Path: ws2, DefaultMode: "sandbox"})
	if err != nil {
		t.Fatalf("Upsert p2: %v", err)
	}

	if _, err := pm.SetActive(p2.Name); err != nil {
		t.Fatalf("SetActive beta: %v", err)
	}
	if sess, _ := mgr.History(p2.ID, "test"); sess.Mode != "sandbox" {
		t.Fatalf("wrong mode before first send: %s", sess.Mode)
	}
	if sess := mgr.Configure(p2.ID, "test", "", "", ws2, "", ""); sess.Mode != "sandbox" {
		t.Fatalf("setting cwd discarded project mode: %s", sess.Mode)
	}
	list := pm.List(nil)
	if list.ActiveProjectID != p2.ID || len(list.Projects) != 2 {
		t.Fatalf("unexpected project list: %+v", list)
	}

	if _, err := pm.Delete(p1.ID); err != nil {
		t.Fatalf("Delete p1: %v", err)
	}
	if len(pm.List(nil).Projects) != 1 {
		t.Fatalf("expected 1 project after delete")
	}
}

func TestProjectIDsTakePriorityOverAliasesAndClearCommands(t *testing.T) {
	data := t.TempDir()
	mgr := NewDirectChatManager(data)
	defer mgr.Close()
	pm := NewProjectManager(data, mgr.SQLite())
	for _, name := range []string{"Default", "NONE"} {
		p, err := pm.Upsert(protocol.ProjectUpsertRequest{Path: t.TempDir(), Name: name})
		if err != nil || reservedProjectID(p.ID) {
			t.Fatalf("%+v %v", p, err)
		}
		if _, err := pm.SetActive(p.ID); err != nil || pm.ActiveProjectID() != p.ID {
			t.Fatal(err)
		}
		if _, err := pm.SetActive(name); err != nil || pm.ActiveProjectID() != "" {
			t.Fatal(err)
		}
		if _, ok := pm.Find(name); ok {
			t.Fatal("clear command resolved a project")
		}
		if _, err := pm.Upsert(protocol.ProjectUpsertRequest{Path: t.TempDir(), ID: name}); err == nil {
			t.Fatal("reserved ID accepted")
		}
	}
	for _, p := range []protocol.Project{{ID: "one", Name: "target"}, {ID: "target", Name: "Duplicate Name"}, {ID: "two", Name: "Duplicate Name"}} {
		if _, err := pm.Upsert(protocol.ProjectUpsertRequest{ID: p.ID, Name: p.Name, Path: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pm.Delete("duplicate name"); err == nil {
		t.Fatal("ambiguous delete")
	}
	if p, err := pm.SetActive("TARGET"); err != nil || p.ID != "target" {
		t.Fatal(p, err)
	}
	if id, err := pm.Delete("target"); err != nil || id != "target" {
		t.Fatal(id, err)
	}
}

func TestDirectChatForkAndMostRecent(t *testing.T) {
	dataDir := t.TempDir()
	mgr := NewDirectChatManager(dataDir)
	defer mgr.Close()

	_, _, gen, _, err := mgr.PrepareAndBeginTurn("proj-a", "main", DirectTurnPrepareOptions{
		Backend:  protocol.BackendWebLLM,
		CWD:      dataDir,
		Mode:     "ssh",
		UserText: "hello base turn",
	})
	if err != nil {
		t.Fatalf("PrepareAndBeginTurn: %v", err)
	}
	mgr.FinishTurn("proj-a", "main", gen, "base reply", nil, "conv-1", true, nil, false, dataDir, 100, false, "")

	forked, err := mgr.Fork("proj-a", "main", "proj-a", "branch-1", 0)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forked.Bootstrapped {
		t.Fatalf("forked branch must start with Bootstrapped=false so it hydrates into a fresh cloud tab")
	}
	_, msgs := mgr.History("proj-a", "branch-1")
	if len(msgs) != 2 || msgs[0].Content != "hello base turn" || msgs[1].Content != "base reply" {
		t.Fatalf("unexpected forked messages: %+v", msgs)
	}

	recent, ok := mgr.MostRecentSession("proj-a")
	if !ok || recent.Actor == "" {
		t.Fatalf("MostRecentSession failed: ok=%v sess=%+v", ok, recent)
	}
}

func TestPluginsManifestToolsPromptsAndToggle(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	t.Setenv("WLA_DATA_DIR", dataDir)

	// Create a project-scoped plugin via scaffold
	projPluginsDir := filepath.Join(wsDir, ".webllm", "plugins")
	if _, err := CreatePluginScaffold(projPluginsDir, "demo"); err != nil {
		t.Fatalf("CreatePluginScaffold: %v", err)
	}

	// Create a prompt template
	promptsDir := filepath.Join(wsDir, ".webllm", "prompts")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(promptsDir, "review.md"), []byte("---\ndescription: Code review template\n---\nReview {{project}} in {{cwd}}: {{args}}"), 0o644); err != nil {
		t.Fatal(err)
	}

	plugins := DiscoverPluginsDetailed(dataDir, wsDir)
	if len(plugins) != 1 || plugins[0].Name != "demo" || !plugins[0].Enabled || len(plugins[0].Tools) != 1 {
		t.Fatalf("unexpected discovered plugins: %+v", plugins)
	}

	// Expand plugin command & prompt template
	expCmd, _, okCmd := ExpandSlashTemplate(dataDir, wsDir, "myproj", "/demo", "arg1")
	if !okCmd || !strings.Contains(expCmd, "arg1") || !strings.Contains(expCmd, "myproj") {
		t.Fatalf("ExpandSlashTemplate plugin command failed: ok=%v out=%q", okCmd, expCmd)
	}
	expPrompt, _, okPrompt := ExpandSlashTemplate(dataDir, wsDir, "myproj", "/review", "check auth")
	if !okPrompt || !strings.Contains(expPrompt, "check auth") {
		t.Fatalf("ExpandSlashTemplate prompt failed: ok=%v out=%q", okPrompt, expPrompt)
	}

	// Execute custom plugin tool
	out, err := RunPluginTool(context.Background(), dataDir, wsDir, "demo_echo", `{"k":"v"}`)
	if err != nil || !strings.Contains(out, `"k":"v"`) {
		t.Fatalf("RunPluginTool failed: out=%q err=%v", out, err)
	}

	// Disable plugin and verify tool is no longer callable
	if err := SetPluginEnabled(dataDir, "demo", false); err != nil {
		t.Fatal(err)
	}
	if _, err := RunPluginTool(context.Background(), dataDir, wsDir, "demo_echo", `{}`); err == nil {
		t.Fatalf("expected disabled plugin tool to fail")
	}
}
