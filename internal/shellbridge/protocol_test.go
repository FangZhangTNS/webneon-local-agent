package shellbridge

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractCommandsHardening(t *testing.T) {
	t.Run("strips zero-width BOM NBSP and inline @@END", func(t *testing.T) {
		reply := "\ufeff\u200b@@SH\u00a0git status -s @@END\u200b\n\u200b@@SKILL\u00a0webllm-local-agent\u200b\n\ufeff@@DONE\u00a0all good\u200b"
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands error: %v", err)
		}
		if len(cmds) != 3 {
			t.Fatalf("expected 3 commands, got %d: %+v", len(cmds), cmds)
		}
		if cmds[0].Op != "sh" || cmds[0].Script != "git status -s" {
			t.Fatalf("unexpected sh command: %+v", cmds[0])
		}
		if cmds[1].Op != "skill.read" || cmds[1].Name != "webllm-local-agent" {
			t.Fatalf("unexpected skill command: %+v", cmds[1])
		}
		if cmds[2].Op != "done" || cmds[2].Summary != "all good" {
			t.Fatalf("unexpected done command: %+v", cmds[2])
		}
	})

	t.Run("multiline @@SH preserves embedded markdown fences when @@END present", func(t *testing.T) {
		reply := strings.Join([]string{
			"\u200b@@SH",
			"cat <<'EOF' > doc.md",
			"```go",
			"fmt.Println(\"hi\")",
			"```",
			"after fence",
			"EOF",
			"\u200b@@END\ufeff",
		}, "\n")
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands error: %v", err)
		}
		if len(cmds) != 1 || cmds[0].Op != "sh" {
			t.Fatalf("expected 1 sh command, got %+v", cmds)
		}
		if !strings.Contains(cmds[0].Script, "after fence") || !strings.Contains(cmds[0].Script, "```go") {
			t.Fatalf("script truncated prematurely at embedded fence:\n%s", cmds[0].Script)
		}
	})

	t.Run("multiline @@SH without @@END falls back to closing fence", func(t *testing.T) {
		reply := "```\n@@SH\npwd\nls\n```\nfinal prose"
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands error: %v", err)
		}
		if len(cmds) != 1 || cmds[0].Script != "pwd\nls" {
			t.Fatalf("unexpected fallback parse: %+v", cmds)
		}
	})

	t.Run("@@DOWNLOAD handles paths with spaces, quotes, Chinese filenames, and inline @@END", func(t *testing.T) {
		cases := []struct {
			line     string
			wantDest string
			wantName string
		}{
			{
				line:     "@@DOWNLOAD \"C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx\" \"\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx\"",
				wantDest: "C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantName: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
			},
			{
				line:     "@@DOWNLOAD \"C:\\Users\\demo\\project\\demo 1.2\" \"\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx\"",
				wantDest: `C:\Users\demo\project\demo 1.2`,
				wantName: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
			},
			{
				line:     `@@DOWNLOAD 'C:\Users\demo\project\demo 1.2\my story.docx' 'my story.docx'`,
				wantDest: `C:\Users\demo\project\demo 1.2\my story.docx`,
				wantName: `my story.docx`,
			},
			{
				line:     "@@DOWNLOAD C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantDest: "C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantName: "",
			},
			{
				line:     "@@DOWNLOAD C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantDest: "C:\\Users\\demo\\project\\demo 1.2\\\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantName: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
			},
			{
				line:     "@@DOWNLOAD C:\\Users\\demo\\project\\demo 1.2 \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantDest: `C:\Users\demo\project\demo 1.2`,
				wantName: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
			},
			{
				line:     `@@DOWNLOAD C:\Users\demo\project\demo 1.2`,
				wantDest: `C:\Users\demo\project\demo 1.2`,
				wantName: "",
			},
			{
				line:     "\u200b@@DOWNLOAD\u00a0\"C:\\Users\\demo\\project\\demo 1.2\\out.docx\"\u00a0@@END\ufeff",
				wantDest: `C:\Users\demo\project\demo 1.2\out.docx`,
				wantName: "",
			},
			{
				line:     "@@DOWNLOAD \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantDest: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
				wantName: "",
			},
			{
				line:     `@@DOWNLOAD out/result.txt report.txt`,
				wantDest: `out/result.txt`,
				wantName: `report.txt`,
			},
		}
		for _, tc := range cases {
			cmds, err := ExtractCommands(tc.line)
			if err != nil {
				t.Fatalf("ExtractCommands(%q) error: %v", tc.line, err)
			}
			if len(cmds) != 1 || cmds[0].Op != "save_from_sandbox" {
				t.Fatalf("ExtractCommands(%q) got %+v", tc.line, cmds)
			}
			if cmds[0].DestPath != tc.wantDest || cmds[0].Name != tc.wantName {
				t.Fatalf("ExtractCommands(%q) = (dest=%q, name=%q), want (dest=%q, name=%q)",
					tc.line, cmds[0].DestPath, cmds[0].Name, tc.wantDest, tc.wantName)
			}
		}
	})

	t.Run("@@UPLOAD preserves spaces and strips inline @@END", func(t *testing.T) {
		cmds, err := ExtractCommands(`@@UPLOAD "C:\Users\demo\project\demo 1.2\input.docx" @@END`)
		if err != nil || len(cmds) != 1 || cmds[0].Op != "upload_to_sandbox" {
			t.Fatalf("unexpected upload parse: %+v err=%v", cmds, err)
		}
		if cmds[0].Path != `C:\Users\demo\project\demo 1.2\input.docx` {
			t.Fatalf("unexpected upload path: %q", cmds[0].Path)
		}
	})

	t.Run("P1-1: strips inline @@END on all shorthands, skips Chinese prose, preserves Chinese filenames, caps MaxBatchOpsPerTurn", func(t *testing.T) {
		reply := strings.Join([]string{
			`@@SKILL webllm-local-agent @@END`,
			"@@SKILL \u5df2\u6210\u529f\u8bfb\u53d6\u6280\u80fd",
			"@@UPLOAD \u5df2\u6210\u529f\u4e0a\u4f20\u6587\u4ef6",
			"@@UPLOAD \u5931\u8d25\u4e86\uff0c\u8bf7\u68c0\u67e5\u8def\u5f84",
			"@@UPLOAD \u62a5\u544a.pdf @@END",
			"@@UPLOAD \u6587\u6863/\u62a5\u544a",
			"@@DOWNLOAD \u5df2\u5b8c\u6210",
			"@@DOWNLOAD \u5931\u8d25\u4e86",
			"@@DOWNLOAD \"\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx\" @@END",
			"@@DOWNLOAD \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx",
			"@@DONE \u6307\u4ee4\u7528\u4e8e\u7ed3\u675f\u4f1a\u8bdd",
			"@@DONE \u5168\u90e8\u6587\u4ef6\u5904\u7406\u5b8c\u6210 @@END",
		}, "\n")
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands error: %v", err)
		}
		if len(cmds) != 6 {
			t.Fatalf("expected 6 valid commands (skipping prose), got %d: %+v", len(cmds), cmds)
		}
		if cmds[0].Op != "skill.read" || cmds[0].Name != "webllm-local-agent" {
			t.Fatalf("cmd[0] = %+v", cmds[0])
		}
		if cmds[1].Op != "upload_to_sandbox" || cmds[1].Path != "\u62a5\u544a.pdf" {
			t.Fatalf("cmd[1] = %+v", cmds[1])
		}
		if cmds[2].Op != "upload_to_sandbox" || cmds[2].Path != "\u6587\u6863/\u62a5\u544a" {
			t.Fatalf("cmd[2] = %+v", cmds[2])
		}
		if cmds[3].Op != "save_from_sandbox" || cmds[3].DestPath != "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" {
			t.Fatalf("cmd[3] = %+v", cmds[3])
		}
		if cmds[4].Op != "save_from_sandbox" || cmds[4].DestPath != "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" {
			t.Fatalf("cmd[4] = %+v", cmds[4])
		}
		if cmds[5].Op != "done" || cmds[5].Summary != "\u5168\u90e8\u6587\u4ef6\u5904\u7406\u5b8c\u6210" {
			t.Fatalf("cmd[5] = %+v", cmds[5])
		}

		// Verify MaxBatchOpsPerTurn cap applies uniformly to shorthand directives.
		var lines []string
		for i := 0; i < MaxBatchOpsPerTurn+5; i++ {
			lines = append(lines, "@@UPLOAD file.txt")
		}
		capped, err := ExtractCommands(strings.Join(lines, "\n"))
		if err == nil || len(capped) != 0 {
			t.Fatalf("oversize batch returned %d commands, err=%v", len(capped), err)
		}
	})

	t.Run("ignores commands inside non-executable markdown fences while allowing bare wrappers", func(t *testing.T) {
		reply := strings.Join([]string{
			"Here is how the protocol looks in docs:",
			"```markdown",
			"@@SH ls -la",
			"@@UPLOAD secret.txt",
			"@@DONE fake",
			"```",
			"~~~bash",
			"@@SH echo should-not-run",
			"~~~",
			"````markdown",
			"```",
			"@@SH echo nested-in-4-backticks",
			"```",
			"````",
			"```",
			"# prose example inside bare fence",
			"@@SH echo prose-bare-fence",
			"```",
			"Now run the real command:",
			"```",
			"@@SH",
			"echo real-bare-wrapper",
			"@@END",
			"```",
		}, "\n")
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands error: %v", err)
		}
		if len(cmds) != 1 || cmds[0].Op != "sh" || cmds[0].Script != "echo real-bare-wrapper" {
			t.Fatalf("expected only real-bare-wrapper command, got %+v", cmds)
		}
	})

	t.Run("hasUpcomingEndMarker never crosses into subsequent @@SH block", func(t *testing.T) {
		// Case 1: first @@SH closed by bare fence without @@END, second @@SH has @@END.
		reply1 := strings.Join([]string{
			"```",
			"@@SH",
			"echo first",
			"```",
			"some explanation",
			"@@SH",
			"echo second",
			"@@END",
		}, "\n")
		cmds1, err := ExtractCommands(reply1)
		if err != nil {
			t.Fatalf("ExtractCommands(reply1) error: %v", err)
		}
		if len(cmds1) != 2 || cmds1[0].Script != "echo first" || cmds1[1].Script != "echo second" {
			t.Fatalf("reply1 swallowed second block: %+v", cmds1)
		}

		// Case 2: back-to-back @@SH blocks where first omitted @@END.
		reply2 := strings.Join([]string{
			"@@SH",
			"echo one",
			"@@SH",
			"echo two",
			"@@END",
		}, "\n")
		cmds2, err := ExtractCommands(reply2)
		if err != nil {
			t.Fatalf("ExtractCommands(reply2) error: %v", err)
		}
		if len(cmds2) != 2 || cmds2[0].Script != "echo one" || cmds2[1].Script != "echo two" {
			t.Fatalf("reply2 swallowed second block: %+v", cmds2)
		}
	})

	t.Run("supports multiline @@BRIDGE JSON objects and arrays", func(t *testing.T) {
		reply := strings.Join([]string{
			"```json",
			"@@BRIDGE {",
			`  "op": "write",`,
			`  "path": "notes.md",`,
			`  "content": "hello"`,
			"}",
			"```",
			"@@BRIDGE",
			"[",
			`  {"op": "list", "path": "."},`,
			`  {"op": "done", "summary": "multiline ok"}`,
			"]",
		}, "\n")
		cmds, err := ExtractCommands(reply)
		if err != nil {
			t.Fatalf("ExtractCommands multiline @@BRIDGE error: %v", err)
		}
		if len(cmds) != 3 {
			t.Fatalf("expected 3 commands, got %d: %+v", len(cmds), cmds)
		}
		if cmds[0].Op != "write" || cmds[0].Path != "notes.md" || cmds[0].Content != "hello" {
			t.Fatalf("cmds[0] = %+v", cmds[0])
		}
		if cmds[1].Op != "list" || cmds[1].Path != "." {
			t.Fatalf("cmds[1] = %+v", cmds[1])
		}
		if cmds[2].Op != "done" || cmds[2].Summary != "multiline ok" {
			t.Fatalf("cmds[2] = %+v", cmds[2])
		}
	})
}

func TestSSHSkippedOperationFeedback(t *testing.T) {
	batch := []OpResult{
		{Op: "sh", Status: "failed", ErrorCode: "EXIT_NONZERO", Data: map[string]any{"exitCode": 1, "stderr": "error"}},
		{Op: "sh", Status: "not_started", ErrorCode: "NOT_STARTED", Error: "earlier operation failed"},
	}
	got := FormatShellResults(batch, 0)
	if !strings.Contains(got, "exit=1") || !strings.Contains(got, "not_started") || strings.Contains(got, "exit=0") || !strings.Contains(got, "earlier operation failed") {
		t.Fatal(got)
	}
	for _, result := range []OpResult{
		{Op: "sh", Status: "failed", ErrorCode: "PLUGIN_HOOK_BLOCKED", Error: "blocked"},
		{Op: "sh", Status: "unknown", ErrorCode: "OP_INTERRUPTED", Error: "interrupted"},
	} {
		text := FormatShellResults([]OpResult{result}, 0)
		if !strings.Contains(text, "status="+result.Status) || !strings.Contains(text, result.Error) || strings.Contains(text, "exit=0") {
			t.Fatal(text)
		}
	}
}

func TestSSHIndentationFeedback(t *testing.T) {
	const script = "python - <<'PY'\nif True:\nprint(42)\nPY"
	const failure = "  File \"<stdin>\", line 2\nIndentationError: expected an indented block after 'if' statement on line 1"
	const hint = "unlabelled code fence"
	bad := OpResult{Op: "sh", ErrorCode: "EXIT_NONZERO", Data: map[string]any{"shell": "bash", "command": script, "exitCode": 1, "stderr": failure}}
	got := FormatShellResults([]OpResult{bad}, 0)
	if !strings.Contains(got, hint) || !strings.Contains(got, script) || !strings.Contains(got, failure) {
		t.Fatalf("expected guidance alongside the original command and traceback: %q", got)
	}
	long := bad
	long.Data = map[string]any{"command": script + strings.Repeat("\u6587", 1000), "exitCode": 1, "stderr": failure}
	short := FormatShellResults([]OpResult{long}, 320)
	if len(short) > 320 || !utf8.ValidString(short) || !strings.Contains(short, hint) || !strings.HasSuffix(short, "[truncated]") {
		t.Fatalf("lost bounded guidance: %q", short)
	}
	for _, result := range []OpResult{
		{Op: "sh", OK: true, Data: bad.Data},
		{Op: "sh", ErrorCode: "EXIT_NONZERO", Data: map[string]any{"command": script, "exitCode": 1, "stderr": "SyntaxError: bad syntax"}},
		{Op: "sh", ErrorCode: "EXIT_NONZERO", Data: map[string]any{"command": "python file.py", "exitCode": 1, "stderr": failure}},
		{Op: "sh", ErrorCode: "EXIT_NONZERO", Data: map[string]any{"command": script, "exitCode": 1, "stdout": failure}},
	} {
		if strings.Contains(FormatShellResults([]OpResult{result}, 0), hint) {
			t.Fatal("unexpected suggestion for unrelated output")
		}
	}
	mixed := []OpResult{bad, {Op: "upload_to_sandbox", Status: "not_started", ErrorCode: "NOT_STARTED"}}
	var feedback []OpResult
	raw := strings.TrimPrefix(FormatShellResults(mixed, 0), "@@RESULT ")
	if err := json.Unmarshal([]byte(raw), &feedback); err != nil || len(feedback) != 2 || !strings.Contains(feedback[0].Error, hint) || mixed[0].Error != "" || feedback[1].Status != "not_started" || feedback[0].Data["command"] != script {
		t.Fatal("incorrect mixed JSON feedback", raw)
	}
	mixed[0].OK = true
	if FormatShellResults(mixed, 0) != FormatResults(mixed, 0) {
		t.Fatal("changed unrelated mixed JSON batch")
	}
	corrected := strings.Replace(script, "\nprint", "\n    print", 1)
	cmds, err := extractCommands("```\n@@SH\n"+corrected+"\n@@END\n```", true)
	if err != nil || len(cmds) != 1 || cmds[0].Script != corrected {
		t.Fatalf("indentation lost: %v, %+v", err, cmds)
	}
}

func TestFormatUTF8SafeAndValidJSON(t *testing.T) {
	bigChinese := strings.Repeat("\u4e2d\u6587\u65e5\u5fd7\u5185\u5bb9\u6d4b\u8bd5", 500) // 12000 bytes of 3-byte runes

	t.Run("FormatShellResults truncates on valid UTF-8 rune boundaries", func(t *testing.T) {
		res := []OpResult{{
			OK: true,
			Op: "sh",
			Data: map[string]any{
				"shell":     "git-bash",
				"exitCode":  0,
				"cwd":       "C:\\work",
				"elapsedMs": int64(12),
				"stdout":    bigChinese,
			},
		}}
		for _, limit := range []int{100, 101, 102, 250, 251, 252} {
			out := FormatShellResults(res, limit)
			if !utf8.ValidString(out) {
				t.Fatalf("FormatShellResults(limit=%d) produced invalid UTF-8", limit)
			}
			if !strings.Contains(out, "[truncated]") {
				t.Fatalf("FormatShellResults(limit=%d) missing truncation marker", limit)
			}
		}
	})

	t.Run("FormatResults always produces valid JSON and valid UTF-8 under tight caps", func(t *testing.T) {
		results := []OpResult{
			{
				OK: true,
				Op: "read",
				Data: map[string]any{
					"path":    "\u4e2d\u6587\u6587\u6863.md",
					"content": bigChinese,
				},
			},
			{
				OK: true,
				Op: "search",
				Data: map[string]any{
					"hits": []map[string]any{
						{"path": "a.go", "line": 1, "text": bigChinese},
						{"path": "b.go", "line": 2, "text": bigChinese},
					},
				},
			},
		}
		for _, limit := range []int{2000, 600, 250, 120} {
			out := FormatResults(results, limit)
			if !utf8.ValidString(out) {
				t.Fatalf("FormatResults(limit=%d) produced invalid UTF-8", limit)
			}
			if !strings.HasPrefix(out, "@@RESULT ") {
				t.Fatalf("FormatResults(limit=%d) missing @@RESULT prefix: %q", limit, out)
			}
			jsonBody := strings.TrimPrefix(out, "@@RESULT ")
			if !json.Valid([]byte(jsonBody)) {
				t.Fatalf("FormatResults(limit=%d) produced invalid JSON: %s", limit, jsonBody)
			}
		}
	})
}

func TestBuildPromptModesAndSteer(t *testing.T) {
	sshPrompt := BuildPrompt("inspect repo", false)
	for _, want := range []string{"# WebNeon SSH-Bridge", "@@SH", "@@END", "@@SKILL", "@@UPLOAD", "@@DOWNLOAD", "@@DONE", "inspect repo"} {
		if !strings.Contains(sshPrompt, want) {
			t.Fatalf("BuildPrompt missing %q:\n%s", want, sshPrompt)
		}
	}
	if strings.Contains(sshPrompt, "do NOT have local shell access") || strings.Contains(sshPrompt, "@@BRIDGE") {
		t.Fatalf("BuildPrompt should not inject conflicting legacy sandbox @@BRIDGE directives:\n%s", sshPrompt)
	}
	if got := BuildPrompt(sshPrompt, false); got != sshPrompt {
		t.Fatalf("BuildPrompt should be idempotent when SSH header already present")
	}

	sshDispatch := BuildPrompt("coordinate", true)
	if !strings.Contains(sshDispatch, "task.dispatch") {
		t.Fatalf("BuildPrompt(allowDispatch=true) missing task.dispatch:\n%s", sshDispatch)
	}

	sandboxPrompt := BuildSandboxPrompt("edit file", true)
	for _, want := range []string{"## WebNeon Bridge Protocol", "do NOT have local shell access", "@@BRIDGE", "task.dispatch", "edit file"} {
		if !strings.Contains(sandboxPrompt, want) {
			t.Fatalf("BuildSandboxPrompt missing %q:\n%s", want, sandboxPrompt)
		}
	}

	if got := BuildSteerPrompt("  next step  "); got != "next step\n" {
		t.Fatalf("BuildSteerPrompt = %q, want %q", got, "next step\n")
	}
}
