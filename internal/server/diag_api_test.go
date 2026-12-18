package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"webllm-local-agent/internal/extbridge"
)

func TestDiagRetainsJobActionsAcrossPollFlood(t *testing.T) {
	s := newTestServer(t, "")
	b, err := extbridge.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	s.extBridge = b
	defer func() { s.extBridge = nil }()
	ctx := extbridge.WithTurn(extbridge.WithJobID(t.Context(), "job-a"), 1)
	for _, method := range []string{"worker.open", "worker.uploadFile", "worker.send"} {
		_, _ = b.Call(ctx, method, map[string]string{"slot": "slot-a", "prompt": "private-prompt", "filename": "private-file"})
	}
	for i := 0; i < 250; i++ {
		_, _ = b.Call(ctx, "worker.poll", map[string]string{"slot": "slot-a"})
	}
	_, _ = b.Call(t.Context(), "worker.send", map[string]string{"slot": "manual"})
	_, _ = b.Call(ctx, "worker.close", map[string]string{"slot": "slot-a"})
	raw, err := json.Marshal(s.buildDiagBundle())
	if err != nil || strings.Contains(string(raw), "private-") {
		t.Fatal("invalid diagnostic bundle", err)
	}
	var diag struct {
		RecentRPCTraces []extbridge.RPCTraceEntry `json:"recentRpcTraces"`
		RecentJobTraces []extbridge.RPCTraceEntry `json:"recentJobTraces"`
	}
	if err := json.Unmarshal(raw, &diag); err != nil {
		t.Fatal(err)
	}
	if len(diag.RecentRPCTraces) != 100 || diag.RecentRPCTraces[0].Method != "worker.poll" || len(diag.RecentJobTraces) != 4 {
		t.Fatalf("recent=%d retained actions=%d, want 100 and 4", len(diag.RecentRPCTraces), len(diag.RecentJobTraces))
	}
	for i, method := range []string{"worker.open", "worker.uploadFile", "worker.send", "worker.close"} {
		v := diag.RecentJobTraces[i]
		if v.Method != method || v.JobID != "job-a" || v.Slot != "slot-a" || v.Turn != 1 || v.OK || v.ErrorCode != "EXT_NOT_CONNECTED" {
			t.Fatalf("changed trace: %+v", v)
		}
	}
}
