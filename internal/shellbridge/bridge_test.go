package shellbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceOpsAndRootJail(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ws.BackupDir = filepath.Join(t.TempDir(), "baks")

	// Write + Read + Edit + Append + Search + Move + Recycle
	if _, err := ws.Write("notes.md", "alpha\nbeta\n"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	readRes, err := ws.Read("notes.md", 1, 1)
	if err != nil || readRes["content"] != "alpha" {
		t.Fatalf("Read line 1 = %+v err=%v", readRes, err)
	}
	if _, err := ws.Edit("notes.md", "beta", "gamma"); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if _, err := ws.Append("notes.md", "delta\n"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	searchRes, err := ws.Search("gam", ".")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	hits := searchRes["hits"].([]map[string]any)
	if len(hits) != 1 || hits[0]["path"] != "notes.md" {
		t.Fatalf("Search hits = %+v", hits)
	}
	if _, err := ws.Move("notes.md", "moved.md"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if _, err := ws.Recycle("moved.md"); err != nil {
		t.Fatalf("Recycle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "moved.md")); !os.IsNotExist(err) {
		t.Fatalf("expected moved.md to be recycled, stat err=%v", err)
	}

	// Security jail checks
	for _, bad := range []string{"../escape.txt", "/abs.txt", ".env", ".git/HEAD", "secret.pem", "id_rsa"} {
		if _, err := ws.Write(bad, "x"); err == nil {
			t.Fatalf("expected jail rejection for %q", bad)
		}
	}
}

func TestExtractBatchCommands(t *testing.T) {
	reply := "Let me inspect two files at once:\n```json\n" +
		"@@BRIDGE {\"op\":\"list\",\"path\":\".\"}\n" +
		"@@BRIDGE {\"op\":\"read\",\"path\":\"a.py\"}\n" +
		"```\n"
	cmds, err := ExtractCommands(reply)
	if err != nil {
		t.Fatalf("ExtractCommands: %v", err)
	}
	if len(cmds) != 2 || cmds[0].Op != "list" || cmds[1].Op != "read" || cmds[1].Path != "a.py" {
		t.Fatalf("cmds = %+v", cmds)
	}

	arrReply := "@@BRIDGE [{\"op\":\"stat\",\"path\":\"a.py\"},{\"op\":\"done\",\"summary\":\"all good\"}]"
	cmds2, err := ExtractCommands(arrReply)
	if err != nil || len(cmds2) != 2 || cmds2[1].Op != "done" {
		t.Fatalf("array parse = %+v err=%v", cmds2, err)
	}
}

type mockExt struct {
	replies     []string
	sentPrompts []string
	uploads     []string
	sendCount   int
}

func (m *mockExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	raw, _ := json.Marshal(params)
	var p map[string]any
	_ = json.Unmarshal(raw, &p)

	switch method {
	case "worker.open":
		return json.RawMessage(`{"windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.uploadFile":
		fn, _ := p["filename"].(string)
		m.uploads = append(m.uploads, fn)
		return json.RawMessage(`{"uploaded":true}`), nil
	case "worker.fetchArtifact":
		b64 := base64.StdEncoding.EncodeToString([]byte("print('saved_from_sandbox')\n"))
		out, _ := json.Marshal(map[string]any{"filename": "gen.py", "source": "code_block", "base64": b64})
		return out, nil
	case "worker.send":
		pr, _ := p["prompt"].(string)
		m.sentPrompts = append(m.sentPrompts, pr)
		m.sendCount++
		return json.RawMessage(`{"ok":true,"convId":"conv-m2"}`), nil
	case "worker.poll":
		if m.sendCount == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0}`), nil
		}
		idx := m.sendCount - 1
		if idx >= len(m.replies) {
			idx = len(m.replies) - 1
		}
		out, _ := json.Marshal(map[string]any{
			"state":     "done",
			"respCount": m.sendCount,
			"msgText":   m.replies[idx],
		})
		return out, nil
	}
	return json.RawMessage(`{}`), nil
}

func TestRunnerBatchTransferAndDispatchEndToEnd(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "calc.py"), []byte("x = 21 * 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}

	ext := &mockExt{
		replies: []string{
			// Turn 1: batched list + read + upload_to_sandbox
			"@@BRIDGE {\"op\":\"list\",\"path\":\".\"}\n" +
				"@@BRIDGE {\"op\":\"read\",\"path\":\"calc.py\"}\n" +
				"@@BRIDGE {\"op\":\"upload_to_sandbox\",\"path\":\"calc.py\"}\n",
			// Turn 2: direct MD write + room.post + task.dispatch + save_from_sandbox
			"@@BRIDGE {\"op\":\"write\",\"path\":\"plan.md\",\"content\":\"# Plan\\nOK\\n\"}\n" +
				"@@BRIDGE {\"op\":\"room.post\",\"message\":\"review done\",\"mentions\":[\"leader\"]}\n" +
				"@@BRIDGE {\"op\":\"task.dispatch\",\"target\":\"leader\",\"backend\":\"leader\",\"prompt\":\"run tests\"}\n" +
				"@@BRIDGE {\"op\":\"save_from_sandbox\",\"destPath\":\"out.py\",\"overwrite\":true}\n",
			// Turn 3: done
			"@@BRIDGE {\"op\":\"done\",\"summary\":\"M2_BRIDGE_V2_DONE\"}",
		},
	}

	var posted []string
	var dispatched []DispatchRequest
	runner := NewRunner(ext, ws, RoomHooks{
		Post: func(room, actor, message string, mentions []string, status string) (any, error) {
			posted = append(posted, message)
			return map[string]any{"room": room, "actor": actor}, nil
		},
		Dispatch: func(_ context.Context, req DispatchRequest) (DispatchResult, error) {
			dispatched = append(dispatched, req)
			return DispatchResult{Mode: "queued", Target: req.Target, Backend: req.Backend, Note: "queued for leader"}, nil
		},
	})

	res, err := runner.Run(context.Background(), RunConfig{
		Slot:          "room-1:wg",
		Room:          "room-1",
		Actor:         "wg",
		Root:          root,
		Prompt:        "Inspect calc.py and coordinate",
		AllowDispatch: true,
		PollInterval:  10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if res.Summary != "M2_BRIDGE_V2_DONE" || res.Turns != 3 || res.OpsExecuted != 7 {
		t.Fatalf("unexpected run result: %+v", res)
	}
	if len(ext.uploads) != 1 || ext.uploads[0] != "calc.py" {
		t.Fatalf("uploads = %+v", ext.uploads)
	}
	if len(posted) != 1 || posted[0] != "review done" {
		t.Fatalf("posted = %+v", posted)
	}
	if len(dispatched) != 1 || dispatched[0].Target != "leader" {
		t.Fatalf("dispatched = %+v", dispatched)
	}
	planBytes, err := os.ReadFile(filepath.Join(root, "plan.md"))
	if err != nil || !strings.Contains(string(planBytes), "# Plan") {
		t.Fatalf("plan.md missing or invalid: %q err=%v", string(planBytes), err)
	}
	outBytes, err := os.ReadFile(filepath.Join(root, "out.py"))
	if err != nil || !strings.Contains(string(outBytes), "saved_from_sandbox") {
		t.Fatalf("out.py missing or invalid: %q err=%v", string(outBytes), err)
	}
}

type downloadCaptureExt struct {
	calls     []map[string]any
	failOnce  bool
	filename  string
	payload   []byte
	replies   []string
	sendCount int
}

func (m *downloadCaptureExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	raw, _ := json.Marshal(params)
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	switch method {
	case "worker.open":
		return json.RawMessage(`{"windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.fetchArtifact":
		m.calls = append(m.calls, p)
		if m.failOnce && len(m.calls) == 1 {
			return nil, &OpError{Code: "ARTIFACT_HTTP_ERROR", Message: "HTTP 503"}
		}
		out, _ := json.Marshal(map[string]any{
			"filename": m.filename,
			"source":   "generated_file:window.open",
			"base64":   base64.StdEncoding.EncodeToString(m.payload),
		})
		return out, nil
	case "worker.send":
		m.sendCount++
		return json.RawMessage(`{"ok":true,"convId":"conv-dl"}`), nil
	case "worker.poll":
		if m.sendCount == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0}`), nil
		}
		idx := m.sendCount - 1
		if idx >= len(m.replies) {
			idx = len(m.replies) - 1
		}
		out, _ := json.Marshal(map[string]any{
			"state":     "done",
			"respCount": m.sendCount,
			"msgText":   m.replies[idx],
		})
		return out, nil
	}
	return json.RawMessage(`{}`), nil
}

func TestSaveFromSandboxHandlesSpacePathsDirectoryDestAndRetry(t *testing.T) {
	base := t.TempDir()
	spacedDir := filepath.Join(base, "12.7 test")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(spacedDir)
	if err != nil {
		t.Fatal(err)
	}
	ws.BackupDir = filepath.Join(t.TempDir(), "baks")

	docxBytes := []byte("PK\x03\x04fake-john-wick-docx")
	ext := &downloadCaptureExt{
		failOnce: true,
		filename: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
		payload:  docxBytes,
		replies: []string{
			// Turn 1: directory path with spaces + Chinese filename, AND relative filename alone
			"@@DOWNLOAD \"" + spacedDir + "\" \"\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx\"\n" +
				"@@DOWNLOAD \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b_\u526f\u672c.docx\n",
			// Turn 2: natural finish
			"\u5168\u90e8\u4fdd\u5b58\u5b8c\u6210",
		},
	}

	runner := NewRunner(ext, ws, RoomHooks{})
	res, err := runner.Run(context.Background(), RunConfig{
		Slot:               "room-test:\u7ea6\u7ff0\u5a01\u514b",
		Room:               "room-test",
		Actor:              "\u7ea6\u7ff0\u5a01\u514b",
		Root:               spacedDir,
		Prompt:             "save docx",
		Mode:               "ssh",
		AllowNaturalFinish: true,
		PollInterval:       10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}

	// Verify directory destination resolved to <12.7 test>/<localized-name>.docx
	got1, err := os.ReadFile(filepath.Join(spacedDir, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx"))
	if err != nil || string(got1) != string(docxBytes) {
		t.Fatalf("expected docx in spaced dir, got %q err=%v", string(got1), err)
	}
	// Verify relative filename destination saved + passed preferredName hint
	got2, err := os.ReadFile(filepath.Join(spacedDir, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b_\u526f\u672c.docx"))
	if err != nil || string(got2) != string(docxBytes) {
		t.Fatalf("expected copy docx in spaced dir, got %q err=%v", string(got2), err)
	}
	// Verify transient retry happened (2 calls for first op + 1 call for second op = 3 calls)
	if len(ext.calls) != 3 {
		t.Fatalf("expected 3 fetchArtifact calls (1 retry + 2 successes), got %d: %+v", len(ext.calls), ext.calls)
	}
	if pref, _ := ext.calls[2]["preferredName"].(string); pref != "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b_\u526f\u672c.docx" {
		t.Fatalf("expected preferredName hint on single-arg @@DOWNLOAD, got %+v", ext.calls[2])
	}
	// Verify step telemetry logged non-empty Command for save_from_sandbox
	foundStepCmd := false
	for _, st := range res.Steps {
		if st.Op == "save_from_sandbox" && strings.Contains(st.Command, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx") {
			foundStepCmd = true
			break
		}
	}
	if !foundStepCmd {
		t.Fatalf("expected save_from_sandbox step to record Command, got steps: %+v", res.Steps)
	}
}
