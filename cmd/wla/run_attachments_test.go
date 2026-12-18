package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func TestRunAttachmentHandoff(t *testing.T) {
	for _, outcome := range []string{"async", "unknown", "rejected", "legacy"} {
		t.Run(outcome, func(t *testing.T) {
			state, root, temp := runTestState(t), t.TempDir(), t.TempDir()
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, temp)
			}
			file := runFixtureFile(t, root, "wla-song-123.wav", "source audio")
			runFixtureFile(t, root, "example.txt", "bundle content")
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					fmt.Fprint(w, `{"ok":true,"data":{"product":"webllm-local-agent","status":"ok","cliContract":"v1","agentRulesOption":true}}`)
				case "/api/ext/status":
					fmt.Fprint(w, `{"ok":true,"data":{}}`)
				case "/api/bridge/run":
					posts.Add(1)
					var body struct {
						RequestID, TranscodeAudio string
						Attachments               shellbridge.AttachmentInputs
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					a := body.Attachments
					if body.RequestID != "one" || body.TranscodeAudio != "mp3" || a.Version != 1 || len(a.Paths) != 1 || a.Paths[0] != file || !strings.Contains(string(a.Pack), "bundle content") || len(a.SHA256) != 2 || a.SHA256[0] != runDigest([]byte("source audio")) || a.SHA256[1] != runDigest(a.Pack) {
						t.Errorf("unexpected wire format: %+v", body)
					}
					switch outcome {
					case "async":
						fmt.Fprint(w, `{"ok":true,"data":{"id":"test","status":"running","requestId":"one"}}`)
					case "unknown":
						fmt.Fprint(w, `{"ok":`)
					case "rejected":
						w.WriteHeader(409)
						fmt.Fprint(w, `{"ok":false,"error":{"code":"REQUEST_ID_CONFLICT","message":"conflict"}}`)
					case "legacy":
						w.WriteHeader(400)
						fmt.Fprint(w, `{"ok":false,"error":{"code":"INVALID_JSON","message":"json: cannot unmarshal object into Go struct field bridgeRunRequest.attachments of type []string"}}`)
					}
				default:
					t.Error(r.URL.Path)
				}
			}))
			defer srv.Close()
			if err := ipc.WriteRuntime(protocol.RuntimeInfo{Addr: srv.Listener.Addr().String()}); err != nil {
				t.Fatal(err)
			}
			code, out := captureCLIStdout(t, []string{"--contract", "v1", "--non-interactive", "run", "--async", "--root", root, "--request-id", "one", "--file", file, "--transcode-audio", "mp3", "--pack", "example.txt", "review"})
			if posts.Load() != 1 || (code == 0) != (outcome == "async") || outcome == "unknown" && !strings.Contains(out, "SUBMIT_UNKNOWN") {
				t.Fatal(code, out)
			}
			if outcome == "legacy" && !strings.Contains(out, "CONTRACT_UNSUPPORTED") {
				t.Fatal(code, out)
			}
			if raw, err := os.ReadFile(file); err != nil || string(raw) != "source audio" {
				t.Fatal("original lost", err)
			}
			if paths, err := filepath.Glob(filepath.Join(temp, "wla-*")); err != nil || len(paths) != 0 {
				t.Fatal(paths, err)
			}
			receipts, err := filepath.Glob(filepath.Join(state, "receipts", "*.json"))
			if err != nil || len(receipts) != 1 {
				t.Fatal(receipts, err)
			}
			if raw, err := os.ReadFile(receipts[0]); err != nil || !strings.Contains(string(raw), runDigest([]byte("source audio"))) || strings.Contains(string(raw), "bundle content") {
				t.Fatal(string(raw), err)
			}
		})
	}
}
