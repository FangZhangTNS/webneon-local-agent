package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/shellbridge"
)

type attachmentWorker struct {
	mockWebGeminiExtBridge
	ready   chan struct{}
	resume  chan struct{}
	uploads []string
}

func (f *attachmentWorker) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "worker.prepareNeon":
		close(f.ready)
		select {
		case <-f.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case "worker.uploadFile":
		upload := params.(map[string]any)
		data, err := base64.StdEncoding.DecodeString(upload["base64"].(string))
		if err != nil {
			return nil, err
		}
		f.uploads = append(f.uploads, upload["filename"].(string)+":"+string(data))
		return json.RawMessage(`{"uploaded":true}`), nil
	}
	return f.mockWebGeminiExtBridge.Call(ctx, method, params)
}

func TestQueuedAttachmentBindsUploadedBytes(t *testing.T) {
	t.Setenv("WLA_STAGGER_MS", "0")
	old := webLLMPollIntervalNS.Swap(int64(5 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	for _, tc := range []string{"legacy-changed", "changed", "unchanged", "pack-only", "wrong-cli-hash"} {
		t.Run(tc, func(t *testing.T) {
			s := openJobTestServer(t, t.TempDir())
			worker := &attachmentWorker{ready: make(chan struct{}), resume: make(chan struct{})}
			s.setAccountExtBridgeForTest(worker)
			root := t.TempDir()
			file := filepath.Join(root, "wla-pack-124.md")
			if err := os.WriteFile(file, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			inputs := shellbridge.AttachmentInputs{Version: 1, Paths: []string{file}, Pack: []byte("bundle"), SHA256: []string{fmt.Sprintf("%x", sha256.Sum256([]byte("old"))), fmt.Sprintf("%x", sha256.Sum256([]byte("bundle")))}}
			body := map[string]any{"root": root, "prompt": "review", "preset": "review", "async": true, "requestId": tc, "attachments": inputs}
			switch tc {
			case "legacy-changed":
				body["attachments"] = []string{" ", file}
			case "wrong-cli-hash":
				inputs.SHA256[0] = strings.Repeat("0", 64)
			case "pack-only":
				delete(body, "requestId")
				body["attachments"] = shellbridge.AttachmentInputs{Version: 1, Pack: inputs.Pack}
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			s.handleWGRun(rr, httptest.NewRequest(http.MethodPost, "/api/bridge/run", bytes.NewReader(raw)))
			if tc == "wrong-cli-hash" {
				if rr.Code != 400 || !strings.Contains(rr.Body.String(), "ATTACHMENT_CHANGED") || len(s.jobs.List("")) != 0 {
					t.Fatal(rr.Body.String())
				}
				return
			}
			var env struct{ Data BridgeJobSnapshot }
			if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &env) != nil || env.Data.ID == "" {
				t.Fatal(rr.Body.String())
			}
			select {
			case <-worker.ready:
			case <-time.After(5 * time.Second):
				job, _ := s.jobs.Get(env.Data.ID, false)
				t.Fatal("worker did not start", job.Error)
			}
			changed := tc == "changed" || tc == "legacy-changed"
			if changed {
				if err := os.WriteFile(file, []byte("new"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			close(worker.resume)
			s.turnWG.Wait()
			job, ok := s.jobs.Get(env.Data.ID, false)
			if !ok || job.Status == "running" {
				t.Fatal(job)
			}
			if changed {
				if job.ErrorCode != "ATTACHMENT_CHANGED" || job.AttachmentConfirmed || job.MayHaveSubmitted || len(worker.uploads)+len(worker.sentPrompts) != 0 {
					t.Fatal(job, worker.uploads, worker.sentPrompts)
				}
			} else {
				want := "wla-pack.md:bundle"
				if tc == "unchanged" {
					want = filepath.Base(file) + ":old," + want
				}
				if !job.AttachmentConfirmed || strings.Join(worker.uploads, ",") != want || job.Status != "completed" {
					t.Fatal(job, worker.uploads)
				}
			}
			if _, err := os.Stat(file); err != nil {
				t.Fatal("original removed", err)
			}
		})
	}
}

func TestReviewAttachmentAndReadAcrossClientExit(t *testing.T) {
	t.Setenv("WLA_STAGGER_MS", "0")
	t.Setenv("WLA_JOB_RETAIN_EPHEMERAL", "false")
	old := webLLMPollIntervalNS.Swap(int64(5 * time.Millisecond))
	t.Cleanup(func() { webLLMPollIntervalNS.Store(old) })
	data, root := t.TempDir(), t.TempDir()
	s := openJobTestServer(t, data)
	worker := &attachmentWorker{ready: make(chan struct{}), resume: make(chan struct{})}
	worker.replies = []string{`@@BRIDGE {"op":"read","path":"sample.txt"}`, "Verified fixture"}
	s.setAccountExtBridgeForTest(worker)
	file := filepath.Join(root, "attached.txt")
	for path, value := range map[string]string{file: "attachment-value", filepath.Join(root, "sample.txt"): "file-value-417"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := bridgeRunRequest{Root: root, Prompt: "Review the sample", Attachments: []string{file}, Preset: "review", Async: true, NonInteractive: true, RequestID: "review-once", BudgetMs: 20000}
	rr := httptest.NewRecorder()
	s.executeBridgeRunRequest(rr, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/bridge/run", nil), request)
	cancel()
	var accepted struct{ Data BridgeJobSnapshot }
	if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &accepted) != nil || accepted.Data.ID == "" {
		t.Fatal(rr.Body.String())
	}
	select {
	case <-worker.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("detached task never reached the worker")
	}
	close(worker.resume)
	s.turnWG.Wait()
	var job BridgeJobSnapshot
	jobRequest(t, s, "status?full=1&requestId=review-once", 200, &job)
	if job.ID != accepted.Data.ID || job.Status != "completed" || !job.AttachmentConfirmed || !job.ReadOnly || !job.RestrictRoot || job.OpsExecuted != 1 || job.Result == nil || job.Result.Summary != "Verified fixture" {
		t.Fatalf("unexpected outcome: %+v", job)
	}
	if strings.Join(worker.uploads, ",") != "attached.txt:attachment-value" || len(worker.sentPrompts) != 2 || strings.Contains(worker.sentPrompts[0], "file-value-417") || !strings.Contains(worker.sentPrompts[1], "file-value-417") {
		t.Fatalf("uploads=%v prompts=%v", worker.uploads, worker.sentPrompts)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s = openJobTestServer(t, data)
	var restored BridgeJobSnapshot
	body := jobRequest(t, s, "status?full=1&requestId=review-once", 200, &restored)
	if restored.ID != job.ID || restored.Status != "completed" || restored.OpsExecuted != 1 || !restored.ResultOmitted || strings.Contains(body, "file-value-417") || strings.Contains(body, "Verified fixture") {
		t.Fatalf("unexpected receipt after restart: %s", body)
	}
}

func TestProviderAttachmentBinding(t *testing.T) {
	root := t.TempDir()
	files := []string{filepath.Join(root, "sample.txt"), filepath.Join(root, "sample.png")}
	for _, file := range files {
		if err := os.WriteFile(file, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := bridgeRunRequest{Root: root, RequestID: "one", Attachments: files, bindings: make([]shellbridge.AttachmentBinding, len(files))}
	if _, err := bridgeRequestDigest(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	text, images, err := providerAttachments(t.Context(), "prompt", files, req.bindings)
	if err != nil || !strings.Contains(text, "same") || len(images) != 1 || images[0].Base64 != "c2FtZQ==" {
		t.Fatal(text, images, err)
	}
	for _, file := range files {
		if err := os.WriteFile(file, []byte("diff"), 0600); err != nil {
			t.Fatal(err)
		}
		if text, images, err := providerAttachments(t.Context(), "prompt", files, req.bindings); bridgeErrorCode(err) != "ATTACHMENT_CHANGED" || len(images) > 0 || text != "" {
			t.Fatal(text, images, err)
		}
		if err := os.WriteFile(file, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProviderRejectsPartialInputsBeforeDispatch(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(400)
	}))
	defer provider.Close()
	s := openJobTestServer(t, t.TempDir())
	_, err := s.llmStore.Upsert(llm.ProviderConfig{ID: "mock", Name: "Mock", Kind: llm.KindOpenAI, BaseURL: provider.URL + "/v1", APIKey: "fixture", DefaultModel: "mock", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	first := filepath.Join(root, "first.txt")
	if err := os.WriteFile(first, bytes.Repeat([]byte("x"), (256<<10)-2), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, code string
		data       []byte
	}{
		{"report.pdf", "ATTACHMENT_UNSUPPORTED", []byte("pdf")},
		{"report.docx", "ATTACHMENT_UNSUPPORTED", []byte("docx")},
		{"report.xlsx", "ATTACHMENT_UNSUPPORTED", []byte("xlsx")},
		{"bad.txt", "ATTACHMENT_UNSUPPORTED", []byte{0xff}},
		{"missing.txt", "ATTACHMENT_READ_FAILED", nil},
		{"large.jpg", "ATTACHMENT_INVALID_SIZE", make([]byte, llm.MaxImageAttachmentBytes+1)},
		{"last.txt", "ATTACHMENT_INVALID_SIZE", []byte("\u4e2d")},
	} {
		file := filepath.Join(root, tc.name)
		if tc.data != nil {
			if err := os.WriteFile(file, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		rr := httptest.NewRecorder()
		s.executeBridgeRunRequest(rr, httptest.NewRequest("POST", "/api/bridge/run", nil), bridgeRunRequest{Root: root, Prompt: "test", Preset: "ask", Provider: "mock", Attachments: []string{first, file}})
		var env struct{ Data BridgeJobSnapshot }
		if json.Unmarshal(rr.Body.Bytes(), &env) != nil || env.Data.ErrorCode != tc.code || env.Data.MayHaveSubmitted || calls.Load() != 0 {
			t.Fatal(tc.name, rr.Body.String(), calls.Load())
		}
	}
	text, _, err := providerAttachments(t.Context(), "test", []string{first, "wla-pack.md"}, []shellbridge.AttachmentBinding{{}, {Inline: []byte("ok")}})
	if err != nil || !strings.HasSuffix(text, "ok\n") {
		t.Fatal(err, len(text))
	}
}

func TestInlinePackUsesLegacyReceipt(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, root)
	}
	s := openJobTestServer(t, root)
	file := filepath.Join(root, "wla-pack-123.md")
	if err := os.WriteFile(file, []byte("bundle"), 0600); err != nil {
		t.Fatal(err)
	}
	req := bridgeRunRequest{Root: root, RequestID: "one", Async: true, Prompt: "review", Attachments: []string{file}}
	orig, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || !created {
		t.Fatal(err)
	}
	if err := req.decodeAttachments(json.RawMessage(`{"version":1,"pack":"YnVuZGxl","cleanup":["ignored"]}`)); err != nil {
		t.Fatal(err)
	}
	got, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || created || orig.ID != got.ID {
		t.Fatal(got, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
}

func TestSourceAudioMatchesLegacyReceipt(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	root := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, root)
	}
	s := openJobTestServer(t, root)
	file := filepath.Join(root, "song.wav")
	wav := append([]byte("RIFF\x64\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x44\xac\x00\x00\x88\x58\x01\x00\x02\x00\x10\x00data\x40\x00\x00\x00"), make([]byte, 64)...)
	if err := os.WriteFile(file, wav, 0600); err != nil {
		t.Fatal(err)
	}
	legacy, cleanup, _, err := shellbridge.PrepareAudioFile(file, "mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	req := bridgeRunRequest{Root: root, RequestID: "audio", Async: true, Prompt: "listen", Attachments: []string{legacy}, TranscodeAudio: "mp3"}
	orig, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || !created {
		t.Fatal(err)
	}
	req.Attachments = []string{file}
	req.bindings = make([]shellbridge.AttachmentBinding, 1)
	got, created, err := s.claimBridgeJob(t.Context(), req, BridgeJobSnapshot{}, nil)
	if err != nil || created || orig.ID != got.ID {
		t.Fatal(got, err)
	}
	if paths, err := filepath.Glob(filepath.Join(root, "wla-*")); err != nil || len(paths) != 1 || paths[0] != legacy {
		t.Fatal(paths, err)
	}
}
