package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func TestAccountPublicViewsExcludePlaceholder(t *testing.T) {
	dir := t.TempDir()
	old := localChromeUserDataDirFunc
	localChromeUserDataDirFunc = func() string { return dir }
	t.Cleanup(func() { localChromeUserDataDirFunc = old })
	s := &Server{accountPool: state.NewAccountPool(dir), paths: state.AppPaths{ConfigDir: dir}, jobs: newBridgeJobManager()}
	s.setAccountExtBridgeForTest(&countingFakeExt{})
	for _, tc := range []struct {
		path, body string
		handler    http.HandlerFunc
	}{
		{"/acct-u0", "", s.handleAccountPoolItem},
		{"", `{"id":"acct-u0","isNeon":true}`, s.handleAccountPoolRoot},
		{"/switch", `{"accountId":"acct-u0"}`, s.handleAccountPoolSwitch},
		{"/bind", `{"slot":"test"}`, s.handleAccountPoolBind},
	} {
		method := http.MethodPost
		if tc.body == "" {
			method = http.MethodGet
		}
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest(method, "/api/accounts/webllm"+tc.path, strings.NewReader(tc.body)))
		var response struct {
			OK   bool
			Data struct {
				protocol.WebLLMAccount
				Account  protocol.WebLLMAccount
				Snapshot protocol.AccountPoolSnapshot
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || !response.OK {
			t.Fatalf("%s: %s, %v", tc.path, w.Body, err)
		}
		a := response.Data.WebLLMAccount
		if method == http.MethodPost {
			a = response.Data.Account
			snap := response.Data.Snapshot
			if len(snap.Accounts) != 1 || snap.Accounts[0].Status != "unverified" || snap.Accounts[0].VerifiedConcurrency != 0 || snap.Stats.Active != 0 || snap.Stats.Healthy != 0 || snap.Stats.Unverified != 1 {
				t.Fatalf("%s: %+v", tc.path, snap)
			}
		}
		if a.ID != "acct-u0" || a.Status != "unverified" || a.VerifiedConcurrency != 0 {
			t.Fatalf("%s: %+v", tc.path, a)
		}
	}
}
