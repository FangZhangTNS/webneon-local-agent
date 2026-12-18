package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
)

func runFixtureFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runTestState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WLA_DATA_DIR", dir)
	t.Setenv("WLA_STATE_DIR", dir)
	return dir
}

func TestRunDryRunPresets(t *testing.T) {
	state := runTestState(t)
	ws := t.TempDir()
	t.Setenv("TEMP", state)
	t.Setenv("TMP", state)
	t.Chdir(ws)
	if err := os.Mkdir("src", 0o700); err != nil {
		t.Fatal(err)
	}
	prompt := runFixtureFile(t, ws, "\u4efb\u52a1 file.md", "\uFEFFprivate task\r\n")
	runFixtureFile(t, ws, "audio.wav", "not actual audio")
	runFixtureFile(t, ws, "src/a.txt", "private source")
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Join(ws, "src"))
	if err != nil {
		t.Fatal(err)
	}
	for _, preset := range []string{"review", "edit", "ask", "shell"} {
		code, out := captureCLIStdout(t, []string{"--contract", "v1", "run", "--dry-run", "--preset", preset, "--root", "src", "--prompt-file", filepath.Base(prompt), "--file", "audio.wav", "--transcode-audio", "mp3", "--pack", "*.txt", "--budget", "1m30s", "--wait-timeout", "0.5s", "--out-report", "report.md", "--attach-tree"})
		var result struct {
			Data struct {
				DryRun, Ephemeral, Clean, RestrictRoot, ReadOnly bool
				Preset, Mode, Root, OutReport                    string
				BudgetMs, WaitTimeoutMs                          int
				Tools                                            []string
				Prompt                                           struct{ Source, SHA256 string }
				Attachments                                      []runAttachment
				Unverified                                       []string
			}
		}
		if code != 0 || json.Unmarshal([]byte(out), &result) != nil || strings.Contains(out, "private") {
			t.Fatalf("%s: %d %s", preset, code, out)
		}
		p := result.Data
		if !p.DryRun || !p.Ephemeral || p.Preset != preset || p.Clean != (preset != "shell") || p.RestrictRoot != p.Clean || p.ReadOnly != (preset == "review" || preset == "ask") {
			t.Fatal(out)
		}
		if (p.Mode == "ssh") != (preset == "shell") || slices.Contains(p.Tools, "sh") != (preset == "shell") || slices.Contains(p.Tools, "write") == p.ReadOnly || (len(p.Tools) == 0) != (preset == "ask") {
			t.Fatal(out)
		}
		if p.Prompt.Source != prompt || len(p.Prompt.SHA256) != 64 || p.Root != resolvedRoot || p.OutReport != filepath.Join(ws, "report.md") || p.BudgetMs != 90000 || p.WaitTimeoutMs != 500 || len(p.Unverified) == 0 {
			t.Fatal(out)
		}
		if len(p.Attachments) != 2 || p.Attachments[0].Transcode != "mp3" || p.Attachments[0].SHA256 != runDigest([]byte("not actual audio")) || len(p.Attachments[1].Sources) != 1 || len(p.Attachments[1].SHA256) != 64 {
			t.Fatal(out)
		}
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("dry-run wrote files: %v %v", entries, err)
	}
}

func TestNativeAttachmentPreview(t *testing.T) {
	runTestState(t)
	root := t.TempDir()
	t.Chdir(root)
	runFixtureFile(t, root, "report.pdf", "unsupported")
	runFixtureFile(t, root, "data.txt", strings.Repeat("x", 256<<10))
	runFixtureFile(t, root, "extra.md", "more")
	for _, tc := range [][]string{{"--file", "report.pdf"}, {"--file", "data.txt", "--pack", "extra.md"}} {
		args := append([]string{"--contract", "v1", "run", "--dry-run", "--preset", "ask"}, tc...)
		if code, out := captureCLIStdout(t, append(args, "--provider", "fixture", "check")); code != 2 || !strings.Contains(out, "ATTACHMENT_") {
			t.Fatal(code, out)
		}
		if code, out := captureCLIStdout(t, append(args, "check")); code != 0 {
			t.Fatal(code, out)
		}
	}
}

func TestRunLegacyProbeSentinel(t *testing.T) {
	runTestState(t)
	args := []string{"--json", "run", "--dry-run", "--async", "--ephemeral", "--clean", "--mode", "sandbox", "--read-only", "--restrict-root",
		"--account", "fixture", "--slot", "probe-check", "--request-id", "probe-check", "--deadline-unix-ms", "4102444800000",
		"--max-turns", "999", "--allow-concurrent", "--probe-lanes", "2", "--transcode-audio", "none", "inspect"}
	code, out := captureCLIStdout(t, args)
	var plan struct {
		MaxTurns, ProbeLanes int
		Async                bool
		RequestID            string
	}
	if code != 0 || json.Unmarshal([]byte(out), &plan) != nil || plan.MaxTurns != 999 || plan.ProbeLanes != 2 || !plan.Async || plan.RequestID != "probe-check" {
		t.Fatal(out)
	}
	if code, out = captureCLIStdout(t, append([]string{"--contract", "v1"}, args...)); code != 2 || !strings.Contains(out, "--max-turns") {
		t.Fatal(out)
	}
}

func TestRunInputFailuresPrecedeConnection(t *testing.T) {
	state := runTestState(t)
	ws := t.TempDir()
	bad := runFixtureFile(t, ws, "bad.txt", "\xff")
	for _, args := range [][]string{
		{"--clean", "--with-agents"}, {"--no-bootstrap", "--with-agents"}, {"--probe-lanes", "2", "--with-agents"},
		{"--preset", "bad"}, {"--preset", "review", "--mode", "ssh"}, {"--preset", "ask", "--read-only=false"}, {"--preset", "edit", "--jail=false"}, {"--preset", "shell", "--steer"},
		{"--budget", "1m", "--deadline-unix-ms", "1234"}, {"--budget=0"}, {"--budget=-1s"}, {"--budget=1us"}, {"--budget="}, {"--deadline-unix-ms", "9223372036854775807"},
		{"--wait-timeout=0s"}, {"--wait-timeout=soon"}, {"--wait-timeout=1m", "--async"}, {"--timeout=-1"}, {"--timeout=9223372037"}, {"--step-timeout=soon"}, {"--idle-timeout=-1"}, {"--wait-slot=9223372037"},
		{"--request-id="}, {"--request-id", "a\nb"}, {"--request-id", strings.Repeat("a", 257)}, {"--result-schema", `{"type":"bad"}`}, {"--result-schema", `{"$ref":"remote"}`}, {"--async", "--result-schema", "json"},
		{"--stdin"}, {"--prompt-file", bad}, {"--prompt-file=", "--stdin"}, {"--file", ws}, {"--file="}, {"--root", bad}, {"--pack", "["},
	} {
		cmd := append([]string{"--contract", "v1", "run", "test"}, args...)
		code, out := captureCLIStdout(t, cmd)
		if code != 2 || !json.Valid([]byte(out)) {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
	for _, args := range [][]string{{"--prompt-file", bad}, {"--prompt-file", bad, "--stdin"}, {"--prompt-file", ws}, {"--prompt-file", runFixtureFile(t, ws, "empty.txt", "\uFEFF \r\n")}, {"--prompt-file", runFixtureFile(t, ws, "nul.txt", "x\x00")}} {
		if code, out := captureCLIStdout(t, append([]string{"--contract", "v1", "run"}, args...)); code != 2 || !strings.Contains(out, "INVALID_INPUT") {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("invalid request left a receipt: %v %v", entries, err)
	}
}

func TestRunContractRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name        string
		exit, posts int
		code        string
	}{
		{"success", 0, 1, ""}, {"async", 0, 1, ""}, {"old-budget", 3, 0, "CONTRACT_UNSUPPORTED"}, {"old-preset", 3, 0, "CONTRACT_UNSUPPORTED"},
		{"no-rules-option", 3, 0, "CONTRACT_UNSUPPORTED"},
		{"lost-ack", 6, 1, "SUBMIT_UNKNOWN"}, {"reject", 3, 1, "ACCOUNT_BUSY"}, {"mismatch", 5, 1, "RESULT_SCHEMA_MISMATCH"}, {"timeout", 4, 1, "WAIT_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := runTestState(t)
			var posts, reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths, err := filepath.Glob(filepath.Join(state, "receipts", "*.json"))
				if err != nil || len(paths) != 1 {
					t.Errorf("receipt missing before %s: %v", r.URL.Path, err)
					http.Error(w, "missing receipt", 500)
					return
				}
				raw, err := os.ReadFile(paths[0])
				var receipt struct{ RequestID, RequestSHA256 string }
				if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.RequestID == "" || len(receipt.RequestSHA256) != 64 || strings.Contains(string(raw), "private") {
					t.Errorf("bad receipt: %s %v", raw, err)
				}
				switch r.URL.Path {
				case "/health":
					version := "v1"
					if strings.HasPrefix(tc.name, "old-") {
						version = ""
					}
					fmt.Fprintf(w, `{"ok":true,"data":{"product":"webllm-local-agent","status":"ok","cliContract":%q,"agentRulesOption":%t}}`, version, tc.name != "no-rules-option")
				case "/api/ext/status":
					fmt.Fprint(w, `{"ok":true,"data":{}}`)
				case "/api/bridge/run":
					posts.Add(1)
					var body map[string]any
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body["async"] != true || body["requestId"] != receipt.RequestID || body["prompt"] != "private --json" || body["budgetMs"] != float64(120000) || body["deadlineUnixMs"] != float64(0) || body["waitTimeoutMs"] != nil || body["nonInteractive"] != true || body["preset"] != "review" {
						t.Errorf("unexpected request: %v", body)
					}
					switch tc.name {
					case "lost-ack":
						fmt.Fprint(w, `{"ok":`)
					case "reject":
						w.WriteHeader(409)
						fmt.Fprint(w, `{"ok":false,"error":{"code":"ACCOUNT_BUSY","message":"busy"},"data":{"stage":"ADMIT","evidence":"retained"}}`)
					default:
						fmt.Fprintf(w, `{"ok":true,"data":{"id":"job-7","requestId":%q,"status":"running"}}`, receipt.RequestID)
					}
				case "/api/bridge/jobs/status":
					reads.Add(1)
					if r.Method != "GET" || r.URL.Query().Get("id") != "job-7" {
						t.Errorf("wrong observer: %v", r.URL)
					}
					if tc.name == "timeout" {
						fmt.Fprintf(w, `{"ok":true,"data":{"id":"job-7","requestId":%q,"status":"running"}}`, receipt.RequestID)
						return
					}
					text := `{"ok":true}`
					if tc.name == "mismatch" {
						text = `{"ok":42}`
					}
					fmt.Fprintf(w, `{"ok":true,"data":{"id":"job-7","requestId":%q,"status":"completed","result":{"summary":%q}}}`, receipt.RequestID, text)
				default:
					t.Errorf("unexpected endpoint: %s", r.URL)
				}
			}))
			defer srv.Close()
			if err := ipc.WriteRuntime(protocol.RuntimeInfo{Addr: srv.Listener.Addr().String()}); err != nil {
				t.Fatal(err)
			}
			args := []string{"--contract", "v1", "run"}
			if tc.name != "old-budget" {
				args = append(args, "--preset", "review")
			}
			if tc.name != "old-preset" {
				args = append(args, "--budget", "2m")
			}
			if !strings.HasPrefix(tc.name, "old-") {
				args = append(args, "--non-interactive")
			}
			if tc.name == "async" {
				args = append(args, "--async", "--request-id", "explicit-7")
			} else {
				args = append(args, "--result-schema", `{"type":"object","properties":{"ok":{"type":"boolean"}}}`, "--wait-timeout", "300ms")
			}
			code, out := captureCLIStdout(t, append(args, "--", "private", "--json"))
			var env struct {
				OK    bool
				Error *struct{ Code string }
				Data  map[string]any
			}
			if json.Unmarshal([]byte(out), &env) != nil || code != tc.exit || env.OK != (tc.exit == 0) || int(posts.Load()) != tc.posts || tc.code != "" && (env.Error == nil || env.Error.Code != tc.code) {
				t.Fatalf("exit=%d posts=%d %s", code, posts.Load(), out)
			}
			if tc.name == "reject" && env.Data["evidence"] != "retained" || tc.name == "lost-ack" && env.Data["requestId"] == nil || tc.name == "async" && (reads.Load() != 0 || env.Data["requestId"] != "explicit-7") || (tc.name == "success" || tc.name == "mismatch") && (reads.Load() != 1 || env.Data["status"] != "completed") {
				t.Fatal(out)
			}
		})
	}
}
