package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func TestRolloverStopsOnSnapshotFailure(t *testing.T) {
	s := openJobTestServer(t, t.TempDir())
	_, _, gen, err := s.direct.BeginTurn("r", "actor", "task", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.direct.FinishTurn("r", "actor", gen, "reply", nil, "prior", true, nil, false, "", 0, false, "")
	db, err := sql.Open("sqlite", s.direct.SQLiteStore().Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TRIGGER reject_snapshot BEFORE INSERT ON direct_archives BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	fake := &mockWebGeminiExtBridge{}
	s.setAccountExtBridgeForTest(fake)
	_, _, _, err = s.rolloverCompactWebLLM(t.Context(), "r", "actor", "test")
	after, msgs := s.direct.History("r", "actor")
	if err == nil || len(fake.sentPrompts) != 0 || !after.Bootstrapped || after.SessionID != "prior" || len(msgs) != 2 {
		t.Fatal(err, after)
	}
}

func TestDirectArchiveAPIErrorCodes(t *testing.T) {
	t.Setenv("WLA_HOME", "")
	m := state.NewDirectChatManager(t.TempDir())
	defer m.Close()
	s := &Server{direct: m}
	check := func(handler http.HandlerFunc, method, path, body string, status int, code string) {
		t.Helper()
		rr := httptest.NewRecorder()
		handler(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
		var resp protocol.APIEnvelope
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rr.Code != status || resp.OK || resp.Error == nil || resp.Error.Code != code {
			t.Fatalf("want %d %s, got %d %s", status, code, rr.Code, rr.Body.String())
		}
	}
	restore := func(id string, status int, code string) {
		t.Helper()
		check(s.handleDirectArchiveRestore, "POST", "/", fmt.Sprintf(`{"id":%q}`, id), status, code)
	}
	restore("../bad", 400, "INVALID_ARCHIVE_ID")
	restore("project/missing", 404, "ARCHIVE_NOT_FOUND")
	check(s.handleDirectArchiveMessages, "GET", "/?id=../bad", "", 400, "INVALID_ARCHIVE_ID")
	check(s.handleDirectArchiveMessages, "GET", "/?id=project/missing", "", 404, "ARCHIVE_NOT_FOUND")
	_, _, gen, err := m.BeginTurn("r", "a", "question", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.FinishTurn("r", "a", gen, "answer", nil, "", false, nil, false, "", 0, false, "")
	entry, err := m.ArchiveSnapshot("r", "a", "project", "")
	if err != nil || entry == nil {
		t.Fatalf("snapshot: %v, %v", entry, err)
	}
	restore(entry.ID, 409, "ARCHIVE_RESTORE_CONFLICT")
	if !m.TryBeginCompaction("r", "a") {
		t.Fatal("expected idle thread")
	}
	restore(entry.ID, 409, "TURN_IN_PROGRESS")
	check(s.handleDirectArchiveCreate, "POST", "/", `{"room":"r","actor":"a"}`, 409, "TURN_IN_PROGRESS")
	m.EndCompaction("r", "a")
	if _, _, _, err = m.BeginTurn("r", "a", "next", nil, nil); err != nil {
		t.Fatal(err)
	}
	restore(entry.ID, 409, "TURN_IN_PROGRESS")
	m.Reset("r", "a")
	db, err := sql.Open("sqlite", m.SQLiteStore().Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER reject_restore BEFORE INSERT ON direct_messages BEGIN SELECT RAISE(ABORT, 'write blocked'); END`); err != nil {
		t.Fatal(err)
	}
	restore(entry.ID, 500, "ARCHIVE_RESTORE_FAILED")
	if _, err := db.Exec(`DROP TRIGGER reject_restore`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.BeginTurn("r", "a", "retry", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.SQLiteStore().Close(); err != nil {
		t.Fatal(err)
	}
	restore(entry.ID, 500, "ARCHIVE_READ_FAILED")
	check(s.handleDirectArchiveMessages, "GET", "/?id=project/missing", "", 500, "ARCHIVE_READ_FAILED")
	check(s.handleDirectArchiveCreate, "POST", "/", `{"room":"r","actor":"a"}`, 500, "ARCHIVE_WRITE_FAILED")
	check(s.handleDirectCommand, "POST", "/", `{"room":"r","actor":"a","command":"/archive"}`, 500, "ARCHIVE_WRITE_FAILED")
}
