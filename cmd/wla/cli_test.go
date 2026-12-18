package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureCLIStdout(t *testing.T, args []string) (int, string) {
	t.Helper()
	origOut := os.Stdout
	origErr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	os.Stderr = w
	// Windows pipes can fill before a long help message finishes writing.
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(&buf, r)
		done <- err
	}()
	defer func() {
		os.Stdout = origOut
		os.Stderr = origErr
		_ = w.Close()
		_ = r.Close()
	}()

	code := runCLI(args)
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return code, buf.String()
}

func TestSubcommandHelpPrintsFlagsAndExitsZero(t *testing.T) {
	runTestState(t)
	cases := []struct {
		args     []string
		contains []string
	}{
		{
			args:     []string{"--contract", "v1", "accounts", "--help"},
			contains: []string{"wla accounts list", "-show-emails"},
		},
		{
			args:     []string{"--contract", "v1", "accounts", "scan", "--help"},
			contains: []string{"wla accounts scan", "-profile", "-timeout"},
		},
		{
			args:     []string{"run", "--help"},
			contains: []string{"wla run", "-room", "-actor", "-ephemeral", "-async", "-read-only", "-pack", "-attach-tree", "-provider", "-model", "-account", "-clean", "-transcode-audio", "-with-agents"},
		},
		{
			args:     []string{"chat", "--help"},
			contains: []string{"wla chat", "-room", "-actor", "-history", "-account", "-clean", "-transcode-audio", "-out-report", "-with-agents"},
		},
		{
			args:     []string{"ps", "--help"},
			contains: []string{"wla ps"},
		},
		{
			args:     []string{"jobs", "--help"},
			contains: []string{"wla jobs", "status", "step", "logs", "wait", "cancel"},
		},
		{
			args:     []string{"jobs", "status", "--help"},
			contains: []string{"wla jobs status", "-full"},
		},
		{
			args:     []string{"jobs", "wait", "--help"},
			contains: []string{"wla jobs wait", "-timeout", "-logs", "-verbose"},
		},
		{
			args:     []string{"api", "--list"},
			contains: []string{"/health", "/api/workers", "/api/bridge/run", "/api/bridge/jobs/step"},
		},
	}

	for _, tc := range cases {
		code, out := captureCLIStdout(t, tc.args)
		if code != 0 {
			t.Fatalf("runCLI(%v) exited %d, want 0; output:\n%s", tc.args, code, out)
		}
		if strings.Contains(out, "flag: help requested") {
			t.Fatalf("runCLI(%v) leaked raw flag.ErrHelp:\n%s", tc.args, out)
		}
		for _, want := range tc.contains {
			if !strings.Contains(out, want) {
				t.Fatalf("runCLI(%v) help missing %q; output:\n%s", tc.args, want, out)
			}
		}
	}
}

func TestMaskEmailCLIAndLogNoiseFiltersAndFlattening(t *testing.T) {
	if got := maskEmailCLI("dragon.breath@example.com"); got != "dr***@example.com" {
		t.Fatalf("unexpected masked email: %q", got)
	}
	if got := maskEmailCLI("a@example.org"); got != "a***@example.org" {
		t.Fatalf("unexpected short masked email: %q", got)
	}
	if got := maskEmailCLI("dr***@example.com"); got != "dr***@example.com" {
		t.Fatalf("already-masked email should stay unchanged: %q", got)
	}

	if !isNoisyJobLog(cliBridgeJobLog{Stream: "stdout", Message: "poll diag state=running hasStop=true"}) {
		t.Fatalf("expected poll diag stdout to be filtered as noisy")
	}
	if !isNoisyJobLog(cliBridgeJobLog{Stream: "stdout", Message: "step: echo \"=== partial"}) {
		t.Fatalf("expected partial streaming step fragment to be filtered as noisy")
	}
	if isNoisyJobLog(cliBridgeJobLog{Stream: "step", Message: "[sh] go test ./... (ok, 120ms)"}) {
		t.Fatalf("real step logs must NOT be filtered")
	}
	if isNoisyJobLog(cliBridgeJobLog{Stream: "phase", Message: "turn 2: executing_ops"}) {
		t.Fatalf("phase logs must NOT be filtered")
	}

	flat := flattenCLIInline("echo line1\r\n\techo line2\nline3", 64)
	if strings.ContainsAny(flat, "\r\n\t") || flat != "echo line1 echo line2 line3" {
		t.Fatalf("unexpected flattened inline text: %q", flat)
	}
}

func TestBuildWorkspaceTreeAndContextPackFile(t *testing.T) {
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "src"), 0o755)
	_ = os.MkdirAll(filepath.Join(ws, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "src", "main.py"), []byte("print('hello')\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "src", "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644)
	_ = os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)

	tree := buildWorkspaceTree(ws, 100)
	if !strings.Contains(tree, "src/main.py") || strings.Contains(tree, ".git") {
		t.Fatalf("unexpected workspace tree:\n%s", tree)
	}

	pack, err := buildContextPack(ws, []string{"src"}, false)
	if err != nil {
		t.Fatalf("buildContextPack: %v", err)
	}
	count, bytesLen := len(pack.paths), len(pack.data)
	if count != 1 || bytesLen <= 0 {
		t.Fatalf("expected 1 UTF-8 text file packed (skipping binary bin.dat), got count=%d bytes=%d", count, bytesLen)
	}
	raw := pack.data
	if !strings.Contains(string(raw), "## FILE: src/main.py") || !strings.Contains(string(raw), "print('hello')") {
		t.Fatalf("unexpected pack bundle:\n%s", string(raw))
	}
}

func TestEmitJSONErrorWithDataProducesSingleTopLevelJSONObject(t *testing.T) {
	origOut := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	errRet := emitJSONErrorWithData(globalOpts{jsonOut: true}, "EXT_NOT_CONNECTED", map[string]any{"session": "s1"}, nil)
	_ = w.Close()
	os.Stdout = origOut

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()

	if errRet == nil {
		t.Fatalf("expected non-nil reported error")
	}
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatalf("stdout must be valid JSON: %v\nraw=%s", err, buf.String())
	}
	if obj["ok"] != false || obj["error"] != "EXT_NOT_CONNECTED" {
		t.Fatalf("unexpected error JSON object: %+v", obj)
	}
	// Ensure NO second top-level JSON object trails in stdout.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout must contain ONLY ONE top-level JSON object, found extra=%+v err=%v", extra, err)
	}
}
