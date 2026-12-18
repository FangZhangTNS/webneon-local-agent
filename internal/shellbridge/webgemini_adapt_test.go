package shellbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type scriptedPollStep struct {
	State   string
	MsgText string
	HasStop bool
}

type scriptedWebGeminiExt struct {
	mu           sync.Mutex
	sentPrompts  []string
	turnIdx      int
	pollIdx      int
	turns        [][]scriptedPollStep
	baseRespCnt  int
	currentState string
}

func (m *scriptedWebGeminiExt) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch method {
	case "worker.open":
		return json.RawMessage(`{"ok":true}`), nil
	case "worker.prepareNeon":
		return json.RawMessage(`{"ready":true,"mode":"task"}`), nil
	case "worker.send":
		if mp, ok := params.(map[string]any); ok {
			if p, ok := mp["prompt"].(string); ok {
				m.sentPrompts = append(m.sentPrompts, p)
			}
		}
		m.turnIdx++
		m.pollIdx = 0
		return json.RawMessage(`{"convId":"conv-wg-test","baseRespCount":0,"baseUQCount":0}`), nil
	case "worker.poll":
		if m.turnIdx == 0 {
			return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"respReady":true,"msgText":""}`), nil
		}
		ti := m.turnIdx - 1
		if ti >= len(m.turns) {
			return json.RawMessage(`{"state":"done","respCount":99,"uqCount":1,"respReady":true,"msgText":"done"}`), nil
		}
		steps := m.turns[ti]
		idx := m.pollIdx
		if idx >= len(steps) {
			idx = len(steps) - 1
		}
		m.pollIdx++
		st := steps[idx]
		respCnt := m.turnIdx
		if st.State != "done" && idx == 0 && len(steps) > 1 {
			respCnt = m.turnIdx
		}
		payload, _ := json.Marshal(map[string]any{
			"state":         st.State,
			"respCount":     respCnt,
			"uqCount":       m.turnIdx,
			"respReady":     true,
			"hasStop":       st.HasStop,
			"msgText":       st.MsgText,
			"activeFetches": 0,
		})
		return payload, nil
	case "worker.stop", "worker.close":
		return json.RawMessage(`{"ok":true}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestWebGeminiShellCheckpointCapturesEditsCreatesAndRollbacks(t *testing.T) {
	root := t.TempDir()
	existingPath := filepath.Join(root, "app.txt")
	if err := os.WriteFile(existingPath, []byte("original-content\n"), 0o644); err != nil {
		t.Fatalf("seed app.txt: %v", err)
	}

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	cp := NewTurnCheckpoint("default:web-gemini", "default", "web-gemini", root, "modify and create via @@SH")
	ws.Checkpoint = cp

	// Turn 1: WebGemini emits @@SH that modifies app.txt and creates newfile.txt.
	// Turn 2: WebGemini finishes naturally after seeing @@RESULT.
	ext := &scriptedWebGeminiExt{
		turns: [][]scriptedPollStep{
			{
				{
					State: "done",
					MsgText: "@@SH\n" +
						"printf 'updated-by-webgemini\\n' > app.txt\n" +
						"printf 'brand-new-file\\n' > newfile.txt\n" +
						"@@END",
				},
			},
			{
				{
					State:   "done",
					MsgText: "Modified app.txt and created newfile.txt via @@SH.",
				},
			},
		},
	}

	runner := NewRunner(ext, ws, RoomHooks{})
	res, err := runner.Run(context.Background(), RunConfig{
		Slot:               "wg-cp-test",
		Room:               "default",
		Actor:              "web-gemini",
		Root:               root,
		Prompt:             "update files",
		Mode:               "ssh",
		AllowNaturalFinish: true,
		DisablePacing:      true,
		PollInterval:       5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if res.Turns != 2 || !strings.Contains(res.Summary, "Modified app.txt") {
		t.Fatalf("unexpected run result: %+v", res)
	}
	if !cp.HasChanges() {
		t.Fatal("expected TurnCheckpoint to capture @@SH file modifications and creations")
	}

	// Verify changes actually happened on disk before rollback.
	gotMod, _ := os.ReadFile(existingPath)
	if !strings.Contains(string(gotMod), "updated-by-webgemini") {
		t.Fatalf("expected app.txt updated by @@SH, got %q", string(gotMod))
	}
	newPath := filepath.Join(root, "newfile.txt")
	if _, statErr := os.Stat(newPath); statErr != nil {
		t.Fatalf("expected newfile.txt created by @@SH: %v", statErr)
	}

	// Persist and roll back via CheckpointStore.
	store := NewCheckpointStore(t.TempDir())
	if err := store.Save(cp); err != nil {
		t.Fatalf("CheckpointStore.Save: %v", err)
	}
	rb, err := store.Rollback("default:web-gemini", cp.ID)
	if err != nil {
		t.Fatalf("CheckpointStore.Rollback: %v", err)
	}
	if len(rb.Restored) == 0 || len(rb.Recycled) == 0 {
		t.Fatalf("expected both restored and recycled files on rollback, got %+v", rb)
	}
	afterMod, _ := os.ReadFile(existingPath)
	if string(afterMod) != "original-content\n" {
		t.Fatalf("expected app.txt restored to original-content, got %q", string(afterMod))
	}
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected newfile.txt recycled after rollback, stat err=%v", statErr)
	}
}

func TestWebGeminiRunnerEmitsLiveOnDeltaAndTightensLoopBudget(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	bigPayload := strings.Repeat("X", 20000)
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(bigPayload), 0o644); err != nil {
		t.Fatalf("write big.txt: %v", err)
	}

	ext := &scriptedWebGeminiExt{
		turns: [][]scriptedPollStep{
			{
				{State: "streaming", HasStop: true, MsgText: "Checking big.txt..."},
				{State: "streaming", HasStop: true, MsgText: "Checking big.txt...\n@@SH\ncat big.txt\n@@END"},
				{State: "done", HasStop: false, MsgText: "@@SH\ncat big.txt\n@@END"},
			},
			{
				{State: "streaming", HasStop: true, MsgText: "Almost"},
				{State: "streaming", HasStop: true, MsgText: "Almost done analyzing."},
				{State: "done", HasStop: false, MsgText: "Done analyzing big.txt."},
			},
		},
	}

	var deltas []string
	runner := NewRunner(ext, ws, RoomHooks{})
	res, err := runner.Run(context.Background(), RunConfig{
		Slot:                "wg-delta-budget",
		Room:                "default",
		Actor:               "web-gemini",
		Root:                root,
		Prompt:              strings.Repeat("context ", 300),
		Mode:                "ssh",
		AllowNaturalFinish:  true,
		DisablePacing:       true,
		PollInterval:        5 * time.Millisecond,
		ContextBudgetTokens: 500, // Tight budget to force 85%+ result cap tightening + notice
		OnDelta: func(text string) {
			deltas = append(deltas, text)
		},
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if res.Summary != "Done analyzing big.txt." {
		t.Fatalf("unexpected summary: %q", res.Summary)
	}
	if len(deltas) < 3 {
		t.Fatalf("expected live streaming OnDelta callbacks during WebGemini polling, got %d: %#v", len(deltas), deltas)
	}

	// Verify the second sent prompt (@@RESULT) was dynamically tightened below 5500 chars and includes budget warning.
	if len(ext.sentPrompts) < 2 {
		t.Fatalf("expected at least 2 prompts sent, got %d", len(ext.sentPrompts))
	}
	turn2Prompt := ext.sentPrompts[1]
	if !strings.Contains(turn2Prompt, "[Bridge Context Budget Notice:") {
		t.Fatalf("expected mid-loop Context Budget Notice in turn 2 prompt, got tail: %q", turn2Prompt[max(0, len(turn2Prompt)-300):])
	}
	if len(turn2Prompt) > 5500 {
		t.Fatalf("expected @@RESULT tightly capped under tight budget, got %d chars", len(turn2Prompt))
	}
}
