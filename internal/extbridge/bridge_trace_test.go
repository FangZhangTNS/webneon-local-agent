package extbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBridgeRPCTraceRingBufferAndSanitization(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	// 1. Disconnected calls still record sanitized traces without leaking prompt text.
	secretPrompt := "TOP_SECRET_USER_PROMPT_DO_NOT_LEAK"
	for i := 0; i < 215; i++ {
		_, callErr := b.Call(context.Background(), fmt.Sprintf("worker.send.%d", i), map[string]any{
			"slot":   fmt.Sprintf("room:actor-%d", i),
			"prompt": secretPrompt,
		})
		if callErr == nil {
			t.Fatal("expected EXT_NOT_CONNECTED error")
		}
	}

	all := b.RecentTraces(0)
	if len(all) != maxRPCTraces {
		t.Fatalf("ring buffer length = %d, want %d", len(all), maxRPCTraces)
	}
	// Oldest retained entry should be index 15 (215 - 200).
	if all[0].Method != "worker.send.15" || all[0].Slot != "room:actor-15" {
		t.Fatalf("oldest retained trace = %+v, want worker.send.15 / room:actor-15", all[0])
	}
	last := all[len(all)-1]
	if last.Method != "worker.send.214" || last.OK || last.ErrorCode != "EXT_NOT_CONNECTED" {
		t.Fatalf("newest trace mismatch: %+v", last)
	}
	rawJSON, _ := json.Marshal(all)
	if strings.Contains(string(rawJSON), secretPrompt) {
		t.Fatal("RPC traces leaked sensitive prompt body")
	}

	// Limit parameter returns the newest N entries in chronological order.
	last10 := b.RecentTraces(10)
	if len(last10) != 10 {
		t.Fatalf("RecentTraces(10) len = %d, want 10", len(last10))
	}
	if last10[0].Method != "worker.send.205" || last10[9].Method != "worker.send.214" {
		t.Fatalf("RecentTraces(10) range mismatch: first=%s last=%s", last10[0].Method, last10[9].Method)
	}

	// Concurrent Call + RecentTraces stress test under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, _ = b.Call(ctx, "ping", map[string]any{"slot": fmt.Sprintf("s-%d", id)})
		}(i)
		go func() {
			defer wg.Done()
			_ = b.RecentTraces(50)
		}()
	}
	wg.Wait()
}

func TestDiagnosticJobTracesKeepBoundRepliesAcrossTurns(t *testing.T) {
	b := new(Bridge)
	seq := 0
	record := func(v RPCTraceEntry) {
		seq++
		v.ID = fmt.Sprintf("r-%d", seq)
		b.recordTrace(v)
	}
	base := RPCTraceEntry{JobID: "j", Slot: "s", ProfileID: "p", BuildID: "b", Turn: 1, OK: true}
	for n := 1; n <= 2; n++ {
		base.Turn = n
		poll := base
		poll.Method = "worker.poll"
		binding := RPCEvidence{Generation: 42, WindowID: 3, TabID: 4}
		reply := binding
		reply.ResponseBound, reply.UserCount, reply.ResponseCount, reply.ReplyChars = true, n, n, 23
		poll.Evidence = &reply
		record(poll)
		send := base
		binding.Accepted, binding.AfterQueries = true, n
		send.Method, send.Evidence = "worker.send", &binding
		record(send)
		for _, field := range []string{"slot", "profile", "build", "job", "window", "tab", "generation", "empty", "unbound", "count", "failed"} {
			bad, evidence := poll, reply
			bad.Evidence = &evidence
			switch field {
			case "slot":
				bad.Slot = "other"
			case "profile":
				bad.ProfileID = "other"
			case "build":
				bad.BuildID = "other"
			case "job":
				bad.JobID = "other"
			case "window":
				evidence.WindowID++
			case "tab":
				evidence.TabID++
			case "generation":
				evidence.Generation++
			case "empty":
				evidence.ReplyChars = 0
			case "unbound":
				evidence.ResponseBound = false
			case "count":
				evidence.ResponseCount++
			case "failed":
				bad.OK = false
			}
			record(bad)
		}
		start := seq
		for i := 0; i < 300; i++ {
			record(poll)
		}
		recent, jobs := b.DiagnosticTraces(100)
		if len(recent) != 100 || len(jobs) != n*3 || jobs[n*3-2].ID != fmt.Sprintf("r-%d", start+1) || jobs[n*3-1].ID != fmt.Sprintf("r-%d", start+2) {
			t.Fatalf("turn %d: recent=%d jobs=%+v", n, len(recent), jobs)
		}
	}
	unknown := base
	unknown.Method, unknown.ErrorCode, unknown.OK = "worker.send", "SUBMIT_UNKNOWN", false
	record(unknown)
	_, jobs := b.DiagnosticTraces(1)
	if len(jobs) != 7 || jobs[6].OK || jobs[6].ErrorCode != "SUBMIT_UNKNOWN" {
		t.Fatal("missing unknown receipt")
	}
	for i := 0; i < maxJobTraces+1; i++ {
		record(unknown)
	}
	_, last := b.DiagnosticTraces(1)
	if len(last) != maxJobTraces || last[0].ID != fmt.Sprintf("r-%d", seq-maxJobTraces+1) || last[len(last)-1].ID != fmt.Sprintf("r-%d", seq) || jobs[0].ID != "r-2" {
		t.Fatal("retention limit or previous snapshot changed")
	}
}

func TestBridgePortConflictStatus(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	b.SetPortConflict(DefaultPort, "port 17325 busy")
	st := b.Status()
	if !st.PortConflict || st.PreferredPort != DefaultPort || st.ConflictHint != "port 17325 busy" {
		t.Fatalf("unexpected port conflict status: %+v", st)
	}
}

func TestBridgeTraceUTF8SafeTruncation(t *testing.T) {
	longSlot := strings.Repeat("\u4e2d\u6587\u4f1a\u8bae\u5ba4\u69fd\u4f4d", 30) // 210 runes, 630 bytes
	rawParams, _ := json.Marshal(map[string]string{"slot": longSlot})
	slot := extractTraceSlot(rawParams)
	if !utf8.ValidString(slot) {
		t.Fatalf("extractTraceSlot produced invalid UTF-8: %q", slot)
	}
	if utf8.RuneCountInString(slot) != 96 {
		t.Fatalf("extractTraceSlot rune count = %d, want 96", utf8.RuneCountInString(slot))
	}

	longErr := &RPCError{
		Code:    "EXT_RPC_ERROR",
		Message: strings.Repeat("\u9519\u8bef\u8be6\u60c5\u63cf\u8ff0\u4fe1\u606f", 40), // 320 runes, 960 bytes
	}
	code, summary := sanitizeTraceErrSummary(longErr)
	if code != "EXT_RPC_ERROR" {
		t.Fatalf("code = %q, want EXT_RPC_ERROR", code)
	}
	if !utf8.ValidString(summary) {
		t.Fatalf("sanitizeTraceErrSummary produced invalid UTF-8: %q", summary)
	}
	if !strings.HasSuffix(summary, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", summary)
	}
	if utf8.RuneCountInString(summary) != 160 {
		t.Fatalf("sanitizeTraceErrSummary rune count = %d, want 160", utf8.RuneCountInString(summary))
	}
}
