package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
)

func TestRunJSONNumericEquality(t *testing.T) {
	for _, tc := range []struct {
		schema, result string
		ok             bool
	}{
		{`{"const":1}`, `1.0`, true}, {`{"enum":[1]}`, `1e0`, true},
		{`{"const":{"a":[1.23,0,-1]}}`, `{"a":[123e-2,-0.000,-10e-1]}`, true},
		{`{"enum":[{"x":[1.0]}]}`, `{"x":[0.1e1]}`, true},
		{`{"type":"integer","const":1e1000000000}`, `10E+999999999`, true},
		{`{"type":"integer"}`, `1.234`, false}, {`{"const":1}`, `"1"`, false},
		{`{"const":9007199254740992}`, `9007199254740993`, false},
		{`{"const":[true,null]}`, `[true,{}]`, false},
	} {
		validate, _, err := loadRunSchema(tc.schema)
		if err != nil || (validate(tc.result) == nil) != tc.ok {
			t.Fatalf("%s vs %s: %v", tc.schema, tc.result, err)
		}
	}
}

func TestAccountExportEnvelopeRoundTrip(t *testing.T) {
	const raw = `{"accounts":[{"id":"example","email":"sample@example.org"}]}`
	for _, input := range []string{raw, "\ufeff" + `{"schemaVersion":"v1","ok":true,"data":` + raw + `}`} {
		req, err := decodeAccountBackup([]byte(input))
		if err != nil || len(req.Accounts) != 1 || req.Accounts[0].Email != "sample@example.org" {
			t.Fatal(req, err)
		}
	}
	for _, input := range []string{`{}`, `{"accounts":null}`, `{"schemaVersion":"v1","ok":false,"data":` + raw + `}`,
		`{"schemaVersion":"v2","ok":true,"data":` + raw + `}`, `{"schemaVersion":"v1","ok":true,"data":{"accounts":[{"email":"sa***@example.org"}]}}`} {
		if _, err := decodeAccountBackup([]byte(input)); err == nil {
			t.Fatal("unexpected import", input)
		}
	}
}

func TestResumeUsesDetachedAdmissionAndCallerReport(t *testing.T) {
	dir := runTestState(t)
	t.Chdir(dir)
	var posts, reads atomic.Int32
	var capabilities atomic.Value
	capabilities.Store(`"cliContract":"v1","agentRulesOption":true`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprintf(w, `{"ok":true,"data":{"product":"webllm-local-agent","status":"ok",%s}}`, capabilities.Load())
		case "/api/ext/status":
			fmt.Fprint(w, `{"ok":true,"data":{}}`)
		case "/api/bridge/jobs/resume":
			posts.Add(1)
			var req struct {
				ID, OutReport string
				Async         bool
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.ID != "old" || !req.Async || req.OutReport != filepath.Join(dir, "report.md") {
				t.Errorf("unexpected resume input: %+v", req)
			}
			fmt.Fprint(w, `{"ok":true,"data":{"id":"new","status":"running"}}`)
		case "/api/bridge/jobs/status":
			reads.Add(1)
			if r.Method != "GET" || r.URL.Query().Get("id") != "new" {
				t.Error("wrong job observation")
			}
			fmt.Fprint(w, `{"ok":true,"data":{"id":"new","status":"completed","result":{"summary":"finished"}}}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	if err := ipc.WriteRuntime(protocol.RuntimeInfo{Addr: srv.Listener.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	args := []string{"--contract", "v1", "jobs", "resume", "--prompt", "continue", "--async=false", "--out-report", ".", "old"}
	if code, out := captureCLIStdout(t, args); code != 2 || posts.Load() != 0 {
		t.Fatal(code, out)
	}
	args[8] = "report.md"
	if code, out := captureCLIStdout(t, args); code != 0 || !strings.Contains(out, `"summary":"finished"`) || strings.Contains(out, `"result":`) || posts.Load() != 1 || reads.Load() != 1 {
		t.Fatal(code, out)
	}
	args[6] = "--async=true"
	if code, out := captureCLIStdout(t, args); code != 0 || !strings.Contains(out, `"id":"new"`) || posts.Load() != 2 || reads.Load() != 1 {
		t.Fatal(code, out)
	}
	for _, old := range []string{`"cliContract":"v1"`, `"agentRulesOption":true`} {
		capabilities.Store(old)
		code, out := captureCLIStdout(t, args)
		if posts.Load() != 2 || reads.Load() != 1 || code != 3 || !strings.Contains(out, "CONTRACT_UNSUPPORTED") {
			t.Fatal(code, out, posts.Load(), reads.Load())
		}
	}
}

func TestWaitReportsTruncatedProviderReply(t *testing.T) {
	runTestState(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"ok":true,"data":{"product":"webllm-local-agent","status":"ok"}}`)
		case "/api/ext/status":
			fmt.Fprint(w, `{"ok":true,"data":{}}`)
		case "/api/bridge/jobs/status":
			fmt.Fprint(w, `{"ok":true,"data":{"id":"partial","status":"failed","errorCode":"PROVIDER_OUTPUT_TRUNCATED","result":{"lastReply":"partial reply"}}}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	if err := ipc.WriteRuntime(protocol.RuntimeInfo{Addr: srv.Listener.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	code, out := captureCLIStdout(t, []string{"--contract", "v1", "jobs", "wait", "partial"})
	if code != 5 || !strings.Contains(out, `"code":"PROVIDER_OUTPUT_TRUNCATED"`) || !strings.Contains(out, `"lastReply":"partial reply"`) {
		t.Fatal(code, out)
	}
}
