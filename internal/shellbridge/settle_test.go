package shellbridge

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func TestBoundFollowupSettlesOnlyUnchangedBackgroundFetch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(map[string]any)
		want  string
	}{
		{"settles", func(p map[string]any) { p["activeFetches"] = 0; p["state"] = "needs_flush" }, ""},
		{"never settles", func(p map[string]any) {}, "WORKER_BUSY"},
		{"generating", func(p map[string]any) { p["generating"] = true }, "WORKER_BUSY"},
		{"new turn", func(p map[string]any) { p["uqCount"] = 2 }, "CONVERSATION_CHANGED"},
		{"text changed", func(p map[string]any) { p["msgText"] = "wrong" }, "CONVERSATION_CHANGED"},
		{"binding lost", func(p map[string]any) { p["responseBound"] = false }, "CONVERSATION_CHANGED"},
		{"new generation", func(p map[string]any) { p["generation"] = 123 }, "SLOT_CHANGED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				polls, sends := 0, 0
				r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
					if method == "worker.send" {
						sends++
						return json.RawMessage(`{"generation":7,"acknowledged":true}`), nil
					}
					if method != "worker.poll" || p["readOnly"] != true || p["activate"] != false {
						t.Fatalf("unexpected %s: %v", method, p)
					}
					polls++
					st := map[string]any{"generation": 7, "state": "running", "msgText": "same", "activeFetches": 1, "responseBound": true, "uqCount": 1, "respCount": 1}
					if polls > 1 {
						tc.alter(st)
					}
					return json.Marshal(st)
				}), nil, RoomHooks{})
				r.binding.Generation = 7
				r.lastBoundReply = replySample{"same", "needs_flush", 1, 1}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, _, err := r.submit(ctx, "s", "next", time.Time{})
				if rpcCode(err) != tc.want || (tc.want == "" && (sends != 1 || polls != 2)) || (tc.want != "" && sends != 0) {
					t.Fatalf("err=%v sends=%d polls=%d", err, sends, polls)
				}
			})
		})
	}
}

func TestProgressNarrationExtendsQuietStabilityGrace(t *testing.T) {
	st := turnPoll{
		State:             "needs_flush",
		ProgressNarration: true,
		RespCount:         1,
		UQCount:           1,
		MsgText:           "Listening to your reference recording",
	}
	sample, grace, ok := st.sample(2500*time.Millisecond, DefaultSilentStableAfter)
	if !ok || sample.text != st.MsgText || grace != 30*time.Second {
		t.Fatalf("unexpected progress sample=%+v grace=%v ok=%v", sample, grace, ok)
	}
	st.State = "done"
	st.ProgressNarration = false
	st.MsgText = `{"ok":true}`
	sample, grace, ok = st.sample(2500*time.Millisecond, DefaultSilentStableAfter)
	if !ok || sample.text != st.MsgText || grace != 0 {
		t.Fatalf("unexpected final sample=%+v grace=%v ok=%v", sample, grace, ok)
	}
}
