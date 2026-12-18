package extbridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestEnterEvidenceIsNotAnAcknowledgement(t *testing.T) {
	var e RPCEvidence
	if err := json.Unmarshal([]byte(`{"submitAction":"enter","enterCanceled":false,"raw":"private"}`), &e); err != nil {
		t.Fatal(err)
	}
	e.sanitize()
	b, err := json.Marshal(e)
	if err != nil || string(b) != `{"submitAction":"enter","enterCanceled":false}` || e.ClickObserved != nil || e.Accepted {
		t.Fatalf("unexpected evidence %s: %v", b, err)
	}
}

func TestScopedReceiptAndTrace(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	const origin = "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	a, ar, _ := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=a1", origin)
	defer a.Close()
	z, zr, _ := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=z2", origin)
	defer z.Close()
	build := strings.Repeat("01234567", 8)
	writeMaskedClientText(t, a, []byte(`{"type":"hello","profileId":"a1","instanceId":"first","buildId":"`+build+`","capabilities":["single-submit"]}`))
	_ = readServerText(t, ar)
	writeMaskedClientText(t, z, []byte(`{"type":"hello","profileId":"z2"}`))
	_ = readServerText(t, zr)
	for _, p := range b.Status().Profiles {
		if p.ProfileID == "a1" && (p.BuildID != build || len(p.Capabilities) != 1) {
			t.Fatal(p)
		}
		if p.ProfileID == "z2" && p.BuildID != "" {
			t.Fatal("legacy profile inherited a build fingerprint")
		}
	}
	ctx, cancel := context.WithTimeout(WithTurn(WithJobID(context.Background(), "j45"), 3), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := b.CallProfile(ctx, "a1", "worker.send", map[string]any{"slot": "s1", "prompt": "private text"})
		done <- err
	}()
	var req WireMessage
	if err := json.Unmarshal(readServerText(t, ar), &req); err != nil {
		t.Fatal(err)
	}
	deadline, _ := ctx.Deadline()
	if req.DeadlineUnixMs != deadline.UnixMilli() || req.ProfileID != "a1" {
		t.Fatal(req)
	}
	writeMaskedClientText(t, z, []byte(`{"type":"res","id":"`+req.ID+`","ok":true}`))
	writeMaskedClientText(t, z, []byte(`{"type":"ping"}`))
	_ = readServerText(t, zr)
	writeMaskedClientText(t, a, []byte(`{"type":"res","id":"`+req.ID+`","errorCode":"SUBMIT_UNKNOWN","error":"private text","evidence":{"stage":"SUBMIT","promptChars":3704,"boxLeft":3704,"editMethod":"private text","uploadMethod":"private text","submitAction":"private text","editFlags":31,"quill":true,"clickObserved":false,"generationRequest":false,"hadDraft":true,"raw":"private text"}}`))
	if err := <-done; err == nil || !strings.Contains(err.Error(), "SUBMIT_UNKNOWN") {
		t.Fatalf("wrong receipt: %v", err)
	}
	trace := b.RecentTraces(1)[0]
	if trace.ID != req.ID || trace.ProfileID != "a1" || trace.JobID != "j45" || trace.Turn != 3 || trace.Evidence == nil || trace.Evidence.BoxLeft != 3704 || trace.BuildID != build {
		t.Fatal(trace)
	}
	data, _ := json.Marshal(trace)
	if !trace.Evidence.Quill || !trace.Evidence.HadDraft || !strings.Contains(string(data), `"clickObserved":false`) || !strings.Contains(string(data), `"generationRequest":false`) {
		t.Fatal("missing click observation")
	}
	if strings.Contains(string(data), "private text") || trace.Evidence.EditFlags != 31 {
		t.Fatal("trace leaked page content")
	}
}

func TestPreSubmitTraceRequiresBrowserErrorAndMatchingCloseReceipt(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	conn, br, _ := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=a1", "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	writeMaskedClientText(t, conn, []byte(`{"type":"hello","profileId":"a1","instanceId":"first"}`))
	_ = readServerText(t, br)
	for _, tc := range []struct {
		method, message, result, code string
		closed                        bool
	}{
		{"worker.prepareNeon", "Frame with ID 0 is showing error page", "", "BROWSER_ERROR_PAGE", false},
		{"worker.prepareNeon", "other error", "", "EXT_RPC_ERROR", false},
		{"worker.close", "", `{"closed":true,"tabId":7,"windowId":8}`, "", true},
		{"worker.close", "", `{"closed":true,"tabId":9,"windowId":8}`, "", false},
		{"worker.close", "", `{"closed":false,"tabId":7,"windowId":8}`, "", false},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		done := make(chan error, 1)
		go func() { _, err := b.CallProfile(ctx, "a1", tc.method, map[string]any{"slot": "test"}); done <- err }()
		var req WireMessage
		if err := json.Unmarshal(readServerText(t, br), &req); err != nil {
			t.Fatal(err)
		}
		res := WireMessage{Type: "res", ID: req.ID, OK: tc.message == "", Error: tc.message, Evidence: &RPCEvidence{TabID: 7, WindowID: 8, Closed: true}}
		if res.OK {
			res.Result = json.RawMessage(tc.result)
		}
		wire, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		writeMaskedClientText(t, conn, wire)
		err = <-done
		cancel()
		trace := b.RecentTraces(1)[0]
		if (err != nil) != (tc.message != "") || trace.ErrorCode != tc.code || trace.ErrSummary != "" || trace.Evidence == nil || tc.method == "worker.close" && trace.Evidence.Closed != tc.closed {
			t.Fatal(err, trace)
		}
	}
}

func TestReplayOnlyExplicitObservation(t *testing.T) {
	for _, tc := range []struct {
		method, flags string
		safe          bool
	}{
		{"worker.poll", `{"readOnly":true,"activate":false}`, true},
		{"worker.poll", `{"activate":true}`, false},
		{"worker.poll", `{}`, false},
		{"worker.contractProbe", `{"emitAlert":true}`, false},
		{"worker.send", `{"readOnly":true}`, false},
		{"extension.reloadIdle", `{}`, false},
	} {
		if isReentrantRPCMethod(tc.method, json.RawMessage(tc.flags)) != tc.safe {
			t.Errorf("incorrect replay policy: %s %s", tc.method, tc.flags)
		}
	}
}

func TestChangedInstanceDoesNotReceiveReplayedPoll(t *testing.T) {
	conn := new(wsConn)
	entry := &pendingCall{conn: conn, instanceID: "old", profileID: "p1", needsReplay: true, ch: make(chan WireMessage, 1)}
	b := Bridge{clients: map[*wsConn]*extClient{conn: {profileID: "p1", instanceID: "new"}}, pending: map[string]*pendingCall{"late": entry}}
	b.replayPendingForConn(conn)
	select {
	case res := <-entry.ch:
		if res.ErrorCode != "EXT_PROFILE_CHANGED" {
			t.Fatal(res)
		}
	default:
		t.Fatal("missing changed-instance rejection")
	}
}
