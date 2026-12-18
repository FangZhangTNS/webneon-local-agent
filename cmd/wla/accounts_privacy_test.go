package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
)

func TestAccountCLIResponsePrivacy(t *testing.T) {
	dir := runTestState(t)
	const address = "private.user+work@example.com"
	const account = `{"id":"acct-u0","status":"unverified","email":"private.user+work@example.com","label":"Work <label.name@example.org> (u/0)","notes":"contact notes.name@example.org","tags":["tag.name@example.org"]}`
	const profiles = `[{"profileId":"default","chromeProfileDir":"Default","label":"Contact profile.name@example.org","emailHint":"hint.name@example.org"}]`
	const snapshot = `{"accounts":[` + account + `],"policy":{"activeAccountId":"acct-u0"},"stats":{"total":1,"unverified":1},"profiles":` + profiles + `}`
	const probe = `[{"displayName":"User <display.name@example.org>","email":"probe.name@example.org","error":"masked a***@example.org, raw other.name@example.org"}]`
	const mutation = `{"snapshot":` + snapshot + `,"account":` + account + `,"discovered":` + probe + `,"results":` + probe + `,"released":"test","cleared":1}`
	const diagnostic = `{"accountPool":` + snapshot + `,"extBridge":{"profiles":` + profiles + `},"stageLogTail":["test log.name\u0040example.org"],"extra":[{"snapshot":` + snapshot + `}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data string
		switch r.URL.Path {
		case "/health":
			data = `{"product":"webllm-local-agent","status":"ok"}`
		case "/api/ext/status", "/api/workers", "/api/bridge/jobs":
			data = `{}`
		case "/api/accounts/webllm":
			data = snapshot
			if r.Method == http.MethodPost {
				var req protocol.AccountUpsertRequest
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Email != address {
					t.Errorf("request email changed: %+v", req)
				}
				data = mutation
			}
		case "/api/accounts/webllm/profiles":
			data = `{"profiles":` + profiles + `}`
		case "/api/accounts/webllm/open", "/api/accounts/webllm/profiles/launch":
			data = `{"url":"https://example.org/?email=url.name@example.org"}`
		case "/api/accounts/webllm/export":
			data = snapshot
		case "/api/accounts/webllm/switch":
			var req protocol.AccountSwitchRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.AccountID != "acct-u0" {
				t.Errorf("wrong switch request: %+v", req)
			}
			data = mutation
		case "/api/accounts/webllm/import":
			var req protocol.AccountPoolImportRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Accounts) != 1 || req.Accounts[0].Email != address {
				t.Error("import must preserve the original account email")
			}
			data = mutation
		case "/api/accounts/webllm/scan", "/api/accounts/webllm/probe", "/api/accounts/webllm/policy", "/api/accounts/webllm/delete", "/api/accounts/webllm/bind", "/api/accounts/webllm/release", "/api/accounts/webllm/clear-cooldown":
			data = mutation
		case "/api/diag/bundle":
			data = diagnostic
		case "/api/bridge/ready":
			if r.URL.Query().Get("accountId") == "missing" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"ok":false,"error":{"code":"ACCOUNT_UNAVAILABLE","message":"unknown error.name@example.org"}}`)
				return
			}
			data = `{"ready":true,"accountId":"ready.name@example.org"}`
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"data":%s}`, data)
	}))
	defer srv.Close()
	if err := ipc.WriteRuntime(protocol.RuntimeInfo{Addr: srv.Listener.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	file := runFixtureFile(t, dir, "import.json", snapshot)
	export := filepath.Join(dir, "diag.json")
	check := func(t *testing.T, output string, show bool) {
		t.Helper()
		if !show && (strings.Contains(output, "private.user") || strings.Contains(output, ".name@example.org")) {
			t.Fatalf("unmasked response: %s", output)
		}
		if !show && !strings.Contains(output, "***@") {
			t.Fatalf("expected masked address: %s", output)
		}
		if show && !strings.Contains(output, address) && !strings.Contains(output, ".name@example.org") {
			t.Fatalf("expected unmasked address: %s", output)
		}
	}
	for _, args := range [][]string{
		{"accounts", "list"}, {"accounts", "scan"}, {"accounts", "probe", "acct-u0"}, {"accounts", "profiles"}, {"accounts", "active"},
		{"accounts", "add", "--email", address}, {"accounts", "switch", "acct-u0"}, {"accounts", "policy"}, {"accounts", "delete", "acct-u0"},
		{"accounts", "bind", "test", "acct-u0"}, {"accounts", "release", "test"}, {"accounts", "clear-cooldown", "--all"},
		{"accounts", "export"}, {"accounts", "import", file}, {"accounts", "open", "acct-u0"}, {"accounts", "launch", "profile"},
		{"status"}, {"doctor", "--export", export}, {"doctor", "--ready"},
	} {
		t.Run(strings.Join(args[:min(2, len(args))], "-"), func(t *testing.T) {
			for _, show := range []bool{false, true} {
				cmd := append([]string{"--contract", "v1"}, args...)
				if show {
					cmd = append(cmd, "--show-emails")
				}
				code, output := captureCLIStdout(t, cmd)
				if code != 0 || !json.Valid([]byte(output)) {
					t.Fatalf("%v: %d %s", cmd, code, output)
				}
				check(t, output, show)
				if !show && args[0] == "accounts" && (args[1] == "probe" || args[1] == "scan") {
					for _, want := range []string{"pr***@example.com", "hi***@example.org", "la***@example.org", "di***@example.org", "ot***@example.org"} {
						if !strings.Contains(output, want) {
							t.Fatalf("missing %s: %s", want, output)
						}
					}
				}
				if args[0] == "doctor" && args[1] == "--export" {
					raw, err := os.ReadFile(export)
					if err != nil || !json.Valid(raw) || !strings.Contains(string(raw), "stageLogTail") {
						t.Fatalf("invalid diagnostic export: %v", err)
					}
					check(t, string(raw), show)
				}
			}
		})
	}
	for _, args := range [][]string{{"accounts", "list"}, {"accounts", "active"}, {"accounts", "profiles"}, {"status"}, {"--json", "status"}, {"--json", "doctor"}} {
		code, output := captureCLIStdout(t, append([]string{"--non-interactive"}, args...))
		if code != 0 || strings.Contains(output, "active=acct-u0") || strings.Contains(output, "Active: acct-u0") || strings.Contains(output, "* acct-u0") {
			t.Fatalf("%v: %d %s", args, code, output)
		}
		check(t, output, false)
	}
	masked := runFixtureFile(t, dir, "masked.json", strings.ReplaceAll(snapshot, address, "pr***@example.com"))
	if code, out := captureCLIStdout(t, []string{"--contract", "v1", "accounts", "import", masked}); code != 2 || !strings.Contains(out, "accounts export --show-emails") {
		t.Fatalf("masked import: %d %s", code, out)
	}
	if code, out := captureCLIStdout(t, []string{"--contract", "v1", "doctor", "--ready", "--account", "missing"}); code != 3 || !strings.Contains(out, "ACCOUNT_UNAVAILABLE") || !strings.Contains(out, "er***@example.org") || strings.Contains(out, "error.name") {
		t.Fatalf("diagnostic error: %d %s", code, out)
	}
}

func TestOfflineDoctorMasksAccountPaths(t *testing.T) {
	dir := runTestState(t)
	t.Setenv("WLA_HOME", filepath.Join(dir, "private.name@example.org"))
	if code, out := captureCLIStdout(t, []string{"--json", "doctor"}); code != 0 || !json.Valid([]byte(out)) || !strings.Contains(out, "pr***@example.org") || strings.Contains(out, "private.name") {
		t.Fatalf("offline diagnostic: %d %s", code, out)
	}
}

func TestAccountEmbeddedEmailMasking(t *testing.T) {
	const input = "One <private.name+tag@example.org>, a***@example.org, next.name@example.net (u/0)"
	const want = "One <pr***@example.org>, a***@example.org, ne***@example.net (u/0)"
	if got := maskAccountText(input); got != want || maskAccountText(got) != want {
		t.Fatalf("masked text: %s", got)
	}
	item := map[string]any{"email": "private.name@example.com", "label": "[default] private.name (u/0)"}
	maskAccountFields(item)
	if item["label"] != "[default] pr*** (u/0)" || item["email"] != "pr***@example.com" {
		t.Fatalf("default label: %v", item)
	}
}
