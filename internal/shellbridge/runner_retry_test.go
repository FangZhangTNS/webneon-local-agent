package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type flakyPrepareExt struct {
	prepCalls  int
	closeCalls int
	sentTurns  int
}

func (f *flakyPrepareExt) Call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	switch method {
	case "worker.open":
		if f.closeCalls == 0 {
			return json.RawMessage(`{"tabId":7,"windowId":8,"generation":1}`), nil
		}
		return json.RawMessage(`{"tabId":9,"windowId":8,"generation":2}`), nil
	case "worker.close":
		f.closeCalls++
		return json.RawMessage(`{"closed":true,"tabId":7,"windowId":8}`), nil
	case "worker.prepareNeon":
		f.prepCalls++
		if f.prepCalls == 1 {
			return nil, errors.New("EXT_RPC_ERROR: Frame with ID 0 is showing error page")
		}
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon","generation":2}`), nil
	case "worker.poll":
		if f.sentTurns == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0,"generation":2}`), nil
		}
		return json.RawMessage(`{"state":"done","respCount":1,"uqCount":1,"generation":2,"responseBound":true,"msgText":"@@BRIDGE {\"op\":\"done\",\"summary\":\"recovered\"}"}`), nil
	case "worker.send":
		f.sentTurns++
		return json.RawMessage(`{"convId":"c-1","respCount":0,"generation":2,"acknowledged":true}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestRunnerSelfHealsPrepareErrorPage(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	ext := &flakyPrepareExt{}
	r := NewRunner(ext, ws, RoomHooks{})
	res, err := r.Run(context.Background(), RunConfig{
		Slot:         "room:actor",
		Prompt:       "hi",
		PollInterval: 5 * time.Millisecond,
		TurnTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run failed after self-heal: %v", err)
	}
	if ext.prepCalls != 2 || ext.closeCalls != 1 || ext.sentTurns != 1 {
		t.Fatalf("expected 2 prepare calls & 1 close call, got prep=%d close=%d", ext.prepCalls, ext.closeCalls)
	}
	if res.Summary != "recovered" {
		t.Fatalf("summary = %q, want recovered", res.Summary)
	}
}

type uploadAndFailFastExt struct {
	uploadedMime string
	lastPrompt   string
	pollErr      error
	pollCount    int
}

func (u *uploadAndFailFastExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "worker.open":
		return json.RawMessage(`{"slot":"s","windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.uploadFile":
		if m, ok := params.(map[string]any); ok {
			if mt, ok := m["mimeType"].(string); ok {
				u.uploadedMime = mt
			}
		}
		return json.RawMessage(`{"attached":true}`), nil
	case "worker.send":
		if m, ok := params.(map[string]any); ok {
			if p, ok := m["prompt"].(string); ok {
				u.lastPrompt = p
			}
		}
		return json.RawMessage(`{"convId":"c-2","respCount":0}`), nil
	case "worker.poll":
		if u.pollErr != nil {
			u.pollCount++
			return nil, u.pollErr
		}
		return json.RawMessage(`{"state":"done","respCount":1,"msgText":"@@BRIDGE {\"op\":\"done\",\"summary\":\"ok\"}"}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestOpUploadToSandboxTextFallbackForGoSource(t *testing.T) {
	dir := t.TempDir()
	goPath := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(goPath, []byte("package sample\n\nfunc Hi() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	ext := &uploadAndFailFastExt{}
	r := NewRunner(ext, ws, RoomHooks{})
	if _, err := r.opUploadToSandbox(context.Background(), "room:actor", "sandbox", nil, "sample.go", ""); err != nil {
		t.Fatalf("opUploadToSandbox: %v", err)
	}
	if !strings.HasPrefix(ext.uploadedMime, "text/plain") {
		t.Fatalf("uploaded mimeType = %q, want text/plain*", ext.uploadedMime)
	}
}

func TestSendAndWaitFailsFastOnSlotNotFound(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ext := &uploadAndFailFastExt{pollErr: errors.New("SLOT_NOT_FOUND: window closed")}
	r := NewRunner(ext, ws, RoomHooks{})
	_, err = r.Run(context.Background(), RunConfig{
		Slot:         "room:actor",
		Prompt:       "follow-up",
		Steer:        true,
		PollInterval: 5 * time.Millisecond,
		TurnTimeout:  5 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "SLOT_NOT_FOUND") {
		t.Fatalf("expected SLOT_NOT_FOUND fail-fast, got err=%v", err)
	}
	if ext.pollCount > 2 {
		t.Fatalf("expected fail-fast on first poll error, got %d polls", ext.pollCount)
	}
	if strings.Contains(ext.lastPrompt, "### Workspace Tools") {
		t.Fatalf("steer turn should use concise BuildSteerPrompt, got full manual:\n%s", ext.lastPrompt)
	}
}

type twoTurnBudgetExt struct {
	turns   int
	prompts []string
}

func (e *twoTurnBudgetExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "worker.open":
		return json.RawMessage(`{"slot":"s","windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.send":
		e.turns++
		if m, ok := params.(map[string]any); ok {
			if p, ok := m["prompt"].(string); ok {
				e.prompts = append(e.prompts, p)
			}
		}
		return json.RawMessage(`{"convId":"c-3","respCount":0}`), nil
	case "worker.poll":
		if e.turns == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0}`), nil
		}
		if e.turns == 1 {
			return json.RawMessage(`{"state":"done","respCount":1,"msgText":"@@BRIDGE {\"op\":\"list\",\"path\":\".\"}"}`), nil
		}
		return json.RawMessage(`{"state":"done","respCount":2,"msgText":"@@BRIDGE {\"op\":\"done\",\"summary\":\"budget ok\"}"}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestNaturalSandboxFinalTurnDoesNotRequestExtraOperation(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ext := &twoTurnBudgetExt{}
	_, err = NewRunner(ext, ws, RoomHooks{}).Run(t.Context(), RunConfig{Mode: "sandbox", Prompt: "read once", MaxTurns: 2, AllowNaturalFinish: true, PollInterval: time.Millisecond, TurnTimeout: 5 * time.Second})
	if err != nil || len(ext.prompts) != 2 || !strings.Contains(ext.prompts[1], "FINAL turn") || strings.Contains(ext.prompts[1], `"op":"done"`) {
		t.Fatalf("unwanted tool directive on the final turn: %v %v", ext.prompts, err)
	}
	result, notice, found := strings.Cut(ext.prompts[1], "\n[Bridge Notice:")
	if !found || strings.HasSuffix(result, "\n") || !strings.HasPrefix(notice, " Turn 2/2") || !json.Valid([]byte(strings.TrimPrefix(result, "@@RESULT "))) {
		t.Fatalf("expected one line break after the complete tool result: %q", ext.prompts[1])
	}
}

func TestRunnerEmitsFinalTurnBudgetNotice(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ext := &twoTurnBudgetExt{}
	r := NewRunner(ext, ws, RoomHooks{})
	res, err := r.Run(context.Background(), RunConfig{
		Slot:         "room:actor",
		Prompt:       "audit",
		MaxTurns:     2,
		PollInterval: 5 * time.Millisecond,
		TurnTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Summary != "budget ok" {
		t.Fatalf("summary = %q, want budget ok", res.Summary)
	}
	if len(ext.prompts) != 2 || !strings.Contains(ext.prompts[1], "FINAL turn") {
		t.Fatalf("expected FINAL turn budget notice on turn 2 prompt, got: %q", ext.prompts)
	}
}

type prePollFallbackExt struct {
	prePollFails    int
	prePollCalls    int
	sendReturnsBase bool
	uploadedMime    string
	sent            bool
	postPollIdx     int
	postPolls       []map[string]any
}

func (e *prePollFallbackExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "worker.open":
		return json.RawMessage(`{"slot":"s","windowState":"minimized"}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"GeminiNeon"}`), nil
	case "worker.uploadFile":
		if m, ok := params.(map[string]any); ok {
			e.uploadedMime, _ = m["mimeType"].(string)
		}
		return json.RawMessage(`{"uploaded":true}`), nil
	case "worker.send":
		e.sent = true
		if e.sendReturnsBase {
			return json.RawMessage(`{"convId":"c-base","baseRespCount":2,"baseUQCount":2,"baseMsgText":"stale turn 2"}`), nil
		}
		return json.RawMessage(`{"convId":"c-nobase"}`), nil
	case "worker.poll":
		if !e.sent {
			e.prePollCalls++
			if e.prePollCalls <= e.prePollFails {
				return nil, errors.New("EXEC_EMPTY: transient tab hiccup")
			}
			return json.RawMessage(`{"state":"done","respCount":2,"uqCount":2,"msgText":"stale turn 2"}`), nil
		}
		idx := e.postPollIdx
		e.postPollIdx++
		if idx >= len(e.postPolls) {
			idx = len(e.postPolls) - 1
		}
		out, _ := json.Marshal(e.postPolls[idx])
		return out, nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestRunnerAttachmentSniffsRealMimeType(t *testing.T) {
	dir := t.TempDir()
	// Extensionless PNG file: must be detected via http.DetectContentType as image/png (NOT hardcoded image/jpeg).
	pngPath := filepath.Join(dir, "screenshot_no_ext")
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	ext := &prePollFallbackExt{
		postPolls: []map[string]any{
			{"state": "done", "respCount": 3, "uqCount": 3, "msgText": "saw png"},
		},
	}
	r := NewRunner(ext, ws, RoomHooks{})
	_, err = r.Run(context.Background(), RunConfig{
		Slot:               "slot-mime",
		Prompt:             "check image",
		Attachments:        []string{pngPath},
		Mode:               "sandbox",
		AllowNaturalFinish: true,
		PollInterval:       5 * time.Millisecond,
		TurnTimeout:        2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if ext.uploadedMime != "image/png" {
		t.Fatalf("uploadedMime = %q, want image/png", ext.uploadedMime)
	}
}

func TestSendAndWaitPrePollRetryAndBaselineFallback(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("transient pre-poll failure succeeds on 1 retry", func(t *testing.T) {
		ext := &prePollFallbackExt{
			prePollFails: 1,
			postPolls: []map[string]any{
				{"state": "done", "respCount": 2, "uqCount": 2, "msgText": "stale turn 2"},
				{"state": "done", "respCount": 3, "uqCount": 3, "msgText": "fresh turn 3"},
			},
		}
		r := NewRunner(ext, ws, RoomHooks{})
		reply, _, err := r.sendAndWait(context.Background(), "slot-retry", "next", 2*time.Second, 5*time.Millisecond)
		if err != nil {
			t.Fatalf("sendAndWait: %v", err)
		}
		if ext.prePollCalls != 2 {
			t.Fatalf("expected 2 pre-poll attempts, got %d", ext.prePollCalls)
		}
		if reply != "fresh turn 3" {
			t.Fatalf("reply = %q, want fresh turn 3", reply)
		}
	})

	t.Run("double pre-poll failure recovers baseline from worker.send without stale return", func(t *testing.T) {
		ext := &prePollFallbackExt{
			prePollFails:    2,
			sendReturnsBase: true,
			postPolls: []map[string]any{
				{"state": "done", "respCount": 2, "uqCount": 2, "msgText": "stale turn 2"},
				{"state": "done", "respCount": 3, "uqCount": 3, "msgText": "fresh turn 3 via fallback"},
			},
		}
		r := NewRunner(ext, ws, RoomHooks{})
		reply, _, err := r.sendAndWait(context.Background(), "slot-fb", "next", 2*time.Second, 5*time.Millisecond)
		if err != nil {
			t.Fatalf("sendAndWait: %v", err)
		}
		if ext.prePollCalls != 2 {
			t.Fatalf("expected 2 pre-poll attempts, got %d", ext.prePollCalls)
		}
		if reply != "fresh turn 3 via fallback" {
			t.Fatalf("reply = %q, want fresh turn 3 via fallback", reply)
		}
	})

	t.Run("double pre-poll failure without worker.send baseline fails explicitly instead of 0 baseline", func(t *testing.T) {
		ext := &prePollFallbackExt{
			prePollFails:    2,
			sendReturnsBase: false,
			postPolls: []map[string]any{
				{"state": "done", "respCount": 2, "uqCount": 2, "msgText": "stale turn 2"},
			},
		}
		r := NewRunner(ext, ws, RoomHooks{})
		_, _, err := r.sendAndWait(context.Background(), "slot-nobase", "next", 2*time.Second, 5*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "PRE_POLL_FAILED") {
			t.Fatalf("expected PRE_POLL_FAILED when no baseline available, got %v", err)
		}
	})
}
