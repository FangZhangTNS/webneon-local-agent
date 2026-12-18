package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"webllm-local-agent/internal/protocol"
)

func TestSQLiteStoreWALAndLosslessBeyond400Messages(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)
	defer mgr.Close()

	if mgr.SQLiteStore() == nil {
		t.Fatal("expected SQLiteStore to be initialized")
	}
	dbPath := filepath.Join(tmp, sqliteDBFilename)
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected %s to exist: %v", dbPath, err)
	}

	// Verify WAL journal mode is active on webllm-local-agent.db.
	var journalMode string
	if err := mgr.SQLiteStore().db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	// Write 215 turns = 430 messages (> legacy maxDirectMessages=400).
	var msg5ID string
	for i := 1; i <= 215; i++ {
		_, uMsg, gen, err := mgr.BeginTurn("room-long", "bot", fmt.Sprintf("user-turn-%03d unique-kw-%03d", i, i), nil, nil)
		if err != nil {
			t.Fatalf("BeginTurn #%d: %v", i, err)
		}
		if i == 3 {
			msg5ID = uMsg.ID
		}
		mgr.FinishTurn("room-long", "bot", gen, fmt.Sprintf("assistant-reply-%03d", i), nil, "sid-long", true, nil, false, tmp, 5, false, "")
	}

	sess, msgs := mgr.History("room-long", "bot")
	if len(msgs) != 430 {
		t.Fatalf("History() returned %d messages, want full lossless 430", len(msgs))
	}
	if sess.MessageCount != 430 {
		t.Fatalf("sess.MessageCount = %d, want 430", sess.MessageCount)
	}
	if msgs[0].Seq != 1 || msgs[len(msgs)-1].Seq != 430 {
		t.Fatalf("seq range = %d..%d, want 1..430", msgs[0].Seq, msgs[len(msgs)-1].Seq)
	}

	// Retract an old message outside the 400-message RAM hot window by exact ID.
	retractedSess, retractedMsg, ok := mgr.RetractMessage("room-long", "bot", msg5ID, "user")
	if !ok || retractedMsg == nil || !retractedMsg.Retracted {
		t.Fatalf("expected retraction of old message %q outside RAM hot window, got ok=%v msg=%+v", msg5ID, ok, retractedMsg)
	}
	if retractedSess.Rev <= sess.Rev {
		t.Fatalf("expected Rev to increase on RetractMessage: %d -> %d", sess.Rev, retractedSess.Rev)
	}

	// Reload from SQLite in a fresh manager and verify all 430 messages + retraction persisted losslessly.
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	reloaded := NewDirectChatManager(tmp)
	defer reloaded.Close()

	reSess, reMsgs := reloaded.History("room-long", "bot")
	if len(reMsgs) != 430 || reSess.MessageCount != 430 {
		t.Fatalf("reloaded messages = %d (MessageCount=%d), want 430", len(reMsgs), reSess.MessageCount)
	}
	if reSess.Rev != retractedSess.Rev {
		t.Fatalf("reloaded Rev = %d, want %d", reSess.Rev, retractedSess.Rev)
	}
	foundRetracted := false
	for _, m := range reMsgs {
		if m.ID == msg5ID {
			foundRetracted = m.Retracted && m.Content == ""
			break
		}
	}
	if !foundRetracted {
		t.Fatalf("expected retracted old message %q to remain retracted after reload", msg5ID)
	}

	// SQLite search finds message #1 (outside 400 hot window) and excludes retracted message #3.
	hits1, ok := reloaded.SearchDirectMessages("unique-kw-001", 10)
	if !ok || len(hits1) != 1 {
		t.Fatalf("expected 1 SQLite search hit for unique-kw-001, got ok=%v len=%d", ok, len(hits1))
	}
	hits3, ok := reloaded.SearchDirectMessages("unique-kw-003", 10)
	if !ok || len(hits3) != 0 {
		t.Fatalf("expected 0 SQLite search hits for retracted unique-kw-003, got ok=%v len=%d", ok, len(hits3))
	}
}

func TestSQLiteStoreColdMigrationFromLegacyJSON(t *testing.T) {
	tmp := t.TempDir()
	directDir := filepath.Join(tmp, "direct")
	archDir := filepath.Join(tmp, "direct-archives", "legacy-proj")
	if err := os.MkdirAll(directDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Seed a normal legacy thread JSON.
	legacyThread := persistedDirectThread{
		Session: protocol.DirectSession{
			Key:       DirectKey("room-mig", "alice"),
			Room:      "room-mig",
			Actor:     "alice",
			Backend:   protocol.BackendWebLLM,
			Title:     "architect",
			UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		},
		Messages: []protocol.DirectMessage{
			{ID: "legacy-m1", Seq: 1, Role: "user", Content: "old prompt", Timestamp: "2026-01-01T00:00:01Z"},
			{ID: "legacy-m2", Seq: 2, Role: "assistant", Content: "old answer", Timestamp: "2026-01-01T00:00:02Z"},
		},
	}
	raw1, _ := json.MarshalIndent(legacyThread, "", "  ")
	legacyThreadPath := filepath.Join(directDir, "room-mig__alice.json")
	if err := os.WriteFile(legacyThreadPath, raw1, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed a corrupt primary JSON with a valid .bak copy.
	bakThread := persistedDirectThread{
		Session: protocol.DirectSession{
			Key:       DirectKey("room-mig", "bob"),
			Room:      "room-mig",
			Actor:     "bob",
			Backend:   "opencode",
			UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		},
		Messages: []protocol.DirectMessage{
			{ID: "bak-m1", Seq: 1, Role: "user", Content: "recovered from bak", Timestamp: "2026-01-01T00:00:03Z"},
		},
	}
	rawBak, _ := json.MarshalIndent(bakThread, "", "  ")
	corruptPath := filepath.Join(directDir, "room-mig__bob.json")
	if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath+".bak", rawBak, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Seed a legacy archive JSON.
	legacyArch := persistedDirectArchive{
		Entry: protocol.DirectArchiveEntry{
			ID:           "legacy-proj/room-mig_carol_20260101-000000.000",
			Project:      "legacy-proj",
			ProjectLabel: "Legacy Proj",
			Room:         "room-mig",
			Actor:        "carol",
			Backend:      "codex",
			MessageCount: 1,
			ArchivedAt:   "2026-01-01T00:00:10Z",
		},
		Session: protocol.DirectSession{
			Key:     DirectKey("room-mig", "carol"),
			Room:    "room-mig",
			Actor:   "carol",
			Backend: "codex",
		},
		Messages: []protocol.DirectMessage{
			{ID: "arch-m1", Seq: 1, Role: "user", Content: "archived legacy content", Timestamp: "2026-01-01T00:00:05Z"},
		},
	}
	rawArch, _ := json.MarshalIndent(legacyArch, "", "  ")
	legacyArchPath := filepath.Join(archDir, "room-mig_carol_20260101-000000.000.json")
	if err := os.WriteFile(legacyArchPath, rawArch, 0o600); err != nil {
		t.Fatal(err)
	}

	// Open DirectChatManager -> triggers one-time lossless cold migration into SQLite.
	mgr := NewDirectChatManager(tmp)
	defer mgr.Close()

	aliceSess, aliceMsgs := mgr.History("room-mig", "alice")
	if len(aliceMsgs) != 2 || aliceSess.Rev < 1 || aliceMsgs[0].Content != "old prompt" {
		t.Fatalf("alice migration mismatch: sess=%+v msgs=%+v", aliceSess, aliceMsgs)
	}
	_, bobMsgs := mgr.History("room-mig", "bob")
	if len(bobMsgs) != 1 || bobMsgs[0].Content != "recovered from bak" {
		t.Fatalf("bob .bak migration mismatch: %+v", bobMsgs)
	}
	archives := mgr.ListArchives()
	if archives.Total != 1 || len(archives.Groups) != 1 {
		t.Fatalf("archive migration mismatch: %+v", archives)
	}
	_, _, archMsgs, err := mgr.ReadArchive(legacyArch.Entry.ID)
	if err != nil || len(archMsgs) != 1 || archMsgs[0].Content != "archived legacy content" {
		t.Fatalf("ReadArchive after migration: err=%v msgs=%+v", err, archMsgs)
	}

	// Legacy JSON files MUST NOT be deleted (preserved as read-only backup).
	for _, p := range []string{legacyThreadPath, corruptPath + ".bak", legacyArchPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("legacy backup file %s was removed: %v", p, err)
		}
	}
}

func TestExactDirectMessageIDRetractNoDuplicateTextCollision(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)
	defer mgr.Close()

	mgr.Configure("room-dup", "wg", protocol.BackendWebLLM, "dev", tmp, "ssh", "")
	sessionKey := DirectKey("room-dup", "wg")

	// Send two distinct turns with identical user text the localized label.
	_, u1, g1, err := mgr.BeginTurn("room-dup", "wg", "\u7ee7\u7eed", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 1: %v", err)
	}
	mgr.WebLLMDB().AppendPendingUserMessageWithID(sessionKey, "room-dup", "wg", tmp, "proj", "\u7ee7\u7eed", "acct-u0", u1.ID)
	_, a1 := mgr.FinishTurn("room-dup", "wg", g1, "\u56de\u590d1", nil, "conv-dup", true, nil, false, tmp, 10, false, "")
	mgr.WebLLMDB().CommitTurn(WebLLMTurnCommitInput{
		SessionID:                sessionKey,
		Room:                     "room-dup",
		Actor:                    "wg",
		CWD:                      tmp,
		AccountID:                "acct-u0",
		CloudChatID:              "conv-dup",
		UserDirectMessageID:      u1.ID,
		AssistantDirectMessageID: a1.ID,
		UserContent:              "\u7ee7\u7eed",
		AssistantContent:         "\u56de\u590d1",
	})

	_, u2, g2, err := mgr.BeginTurn("room-dup", "wg", "\u7ee7\u7eed", nil, nil)
	if err != nil {
		t.Fatalf("BeginTurn 2: %v", err)
	}
	mgr.WebLLMDB().AppendPendingUserMessageWithID(sessionKey, "room-dup", "wg", tmp, "proj", "\u7ee7\u7eed", "acct-u0", u2.ID)
	_, a2 := mgr.FinishTurn("room-dup", "wg", g2, "\u56de\u590d2", nil, "conv-dup", true, nil, false, tmp, 10, false, "")
	mgr.WebLLMDB().CommitTurn(WebLLMTurnCommitInput{
		SessionID:                sessionKey,
		Room:                     "room-dup",
		Actor:                    "wg",
		CWD:                      tmp,
		AccountID:                "acct-u0",
		CloudChatID:              "conv-dup",
		UserDirectMessageID:      u2.ID,
		AssistantDirectMessageID: a2.ID,
		UserContent:              "\u7ee7\u7eed",
		AssistantContent:         "\u56de\u590d2",
	})

	// Retract the FIRST the localized label (u1.ID) — MUST remove u1 from WebLLMDB and preserve u2!
	_, _, ok := mgr.RetractMessage("room-dup", "wg", u1.ID, "user")
	if !ok {
		t.Fatal("expected RetractMessage(u1.ID) to succeed")
	}

	rec, exists := mgr.WebLLMDB().Get(sessionKey)
	if !exists || rec == nil {
		t.Fatal("expected WebLLMDB record to exist")
	}
	if len(rec.Messages) != 3 {
		t.Fatalf("expected 3 remaining WebLLMDB messages, got %d: %+v", len(rec.Messages), rec.Messages)
	}
	foundU1 := false
	foundU2 := false
	for _, m := range rec.Messages {
		if m.DirectMessageID == u1.ID {
			foundU1 = true
		}
		if m.DirectMessageID == u2.ID && m.Content == "\u7ee7\u7eed" {
			foundU2 = true
		}
	}
	if foundU1 {
		t.Fatalf("retracted u1 (%s) still present in WebLLMDB", u1.ID)
	}
	if !foundU2 {
		t.Fatalf("second '\u7ee7\u7eed' u2 (%s) was wrongly deleted by fuzzy match! remaining=%+v", u2.ID, rec.Messages)
	}

	// Re-invoking RetractByDirectMessageID with already-retracted u1.ID must NOT touch u2!
	_, secondOK := mgr.WebLLMDB().RetractByDirectMessageID(sessionKey, u1.ID, "\u7ee7\u7eed")
	if secondOK {
		t.Fatal("expected second retraction of already-deleted u1.ID to be a no-op and never delete u2")
	}
	recAfter, _ := mgr.WebLLMDB().Get(sessionKey)
	if len(recAfter.Messages) != 3 {
		t.Fatalf("u2 was wrongly deleted on repeated retract: %+v", recAfter.Messages)
	}
}

func TestDirectSessionRevMonotonicAcrossMutations(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewDirectChatManager(tmp)
	defer mgr.Close()

	var prevRev int64
	checkUp := func(step string, rev int64) {
		t.Helper()
		if rev <= prevRev {
			t.Fatalf("%s: expected Rev > %d, got %d", step, prevRev, rev)
		}
		prevRev = rev
	}

	s := mgr.Configure("room-rev", "dev", "opencode", "engineer", tmp, "ssh", "")
	checkUp("Configure", s.Rev)

	s, u1, g1, err := mgr.BeginTurn("room-rev", "dev", "hello", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkUp("BeginTurn", s.Rev)

	s, a1 := mgr.FinishTurn("room-rev", "dev", g1, "world", nil, "s1", true, nil, false, tmp, 5, false, "")
	checkUp("FinishTurn", s.Rev)

	s, _ = mgr.SetPinned("room-rev", "dev", true)
	checkUp("SetPinned", s.Rev)

	s, _ = mgr.MarkRead("room-rev", "dev", a1.Seq)
	checkUp("MarkRead", s.Rev)

	s, _, ok := mgr.RetractMessage("room-rev", "dev", u1.ID, "user")
	if !ok {
		t.Fatal("RetractMessage failed")
	}
	checkUp("RetractMessage", s.Rev)

	s, err = mgr.Rename("room-rev", "dev", "dev2")
	if err != nil {
		t.Fatal(err)
	}
	checkUp("Rename", s.Rev)

	s = mgr.Reset("room-rev", "dev2")
	checkUp("Reset", s.Rev)
}

func TestSQLiteStoreWebLLMLegacyMigrationAndSharedPool(t *testing.T) {
	tmp := t.TempDir()
	wgDir := filepath.Join(tmp, "webllm-db")
	if err := os.MkdirAll(wgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed two legacy WebLLM JSON records: one valid primary, one corrupt primary with valid .bak.
	seed1 := WebLLMSessionRecord{
		Version:     WebLLMDBSchemaVersion,
		SessionID:   DirectKey("room-mig", "wg-one"),
		Room:        "room-mig",
		Actor:       "wg-one",
		AccountID:   "acct-u0",
		AuthUser:    0,
		HasAuthUser: true,
		CloudChatID: "chatMIG111111",
		SyncStatus:  WebLLMSyncSynced,
		UpdatedAt:   "2026-01-02T00:00:00Z",
		Messages:    []WebLLMDBMessage{{ID: "wg-1", Role: "user", Content: "migrated prompt 1", Synced: true}},
	}
	seed1.RecordSHA256 = computeRecordSHA256(seed1)
	raw1, _ := json.MarshalIndent(seed1, "", "  ")
	p1 := filepath.Join(wgDir, sanitizeDirectFilename(seed1.SessionID)+".json")
	if err := os.WriteFile(p1, raw1, 0o600); err != nil {
		t.Fatal(err)
	}

	seed2 := WebLLMSessionRecord{
		Version:     WebLLMDBSchemaVersion,
		SessionID:   DirectKey("room-mig", "wg-bak"),
		Room:        "room-mig",
		Actor:       "wg-bak",
		AccountID:   "acct-u1",
		AuthUser:    1,
		HasAuthUser: true,
		CloudChatID: "chatMIG222222",
		SyncStatus:  WebLLMSyncSynced,
		UpdatedAt:   "2026-01-02T00:01:00Z",
		Messages:    []WebLLMDBMessage{{ID: "wg-2", Role: "assistant", Content: "recovered from wg bak", Synced: true}},
	}
	seed2.RecordSHA256 = computeRecordSHA256(seed2)
	raw2, _ := json.MarshalIndent(seed2, "", "  ")
	p2 := filepath.Join(wgDir, sanitizeDirectFilename(seed2.SessionID)+".json")
	if err := os.WriteFile(p2, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2+".bak", raw2, 0o600); err != nil {
		t.Fatal(err)
	}

	// Open DirectChatManager -> migrates webllm-db/*.json into SQLite webllm_sessions table
	// and shares the exact same SQLiteStore with WebLLMDB.
	mgr := NewDirectChatManager(tmp)
	defer mgr.Close()

	if mgr.SQLiteStore() == nil || mgr.WebLLMDB() == nil {
		t.Fatal("expected SQLiteStore and WebLLMDB initialized")
	}
	if mgr.WebLLMDB().sqlStore != mgr.SQLiteStore() {
		t.Fatal("expected DirectChatManager and WebLLMDB to share the exact same SQLiteStore instance")
	}
	if health := mgr.WebLLMDB().Health(); health.Storage != "sqlite" || health.SessionCount != 2 {
		t.Fatalf("unexpected WebLLMDB health after migration: %+v", health)
	}

	rec1, ok1 := mgr.WebLLMDB().Get(seed1.SessionID)
	if !ok1 || rec1 == nil || len(rec1.Messages) != 1 || rec1.Messages[0].Content != "migrated prompt 1" {
		t.Fatalf("seed1 migration mismatch: ok=%v rec=%+v", ok1, rec1)
	}
	rec2, ok2 := mgr.WebLLMDB().Get(seed2.SessionID)
	if !ok2 || rec2 == nil || len(rec2.Messages) != 1 || rec2.Messages[0].Content != "recovered from wg bak" {
		t.Fatalf("seed2 .bak migration mismatch: ok=%v rec=%+v", ok2, rec2)
	}

	// Legacy files MUST be preserved as cold backup.
	for _, p := range []string{p1, p2 + ".bak"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("legacy webllm-db backup file %s was deleted: %v", p, err)
		}
	}

	// Writing a brand-new session via shared WebLLMDB must write ONLY to SQLite,
	// producing ZERO new JSON files under webllm-db/.
	beforeEntries, _ := os.ReadDir(wgDir)
	newSID := DirectKey("room-new", "wg-sqlite-only")
	mgr.WebLLMDB().CommitTurn(WebLLMTurnCommitInput{
		SessionID:        newSID,
		Room:             "room-new",
		Actor:            "wg-sqlite-only",
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatNEW999999",
		UserContent:      "brand new sqlite turn",
		AssistantContent: "stored only in sqlite",
	})
	afterEntries, _ := os.ReadDir(wgDir)
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("expected no new files in webllm-db/ after SQLite write: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}

	// Verify row exists in SQLite webllm_sessions table and survives reload.
	var rowCount int
	if err := mgr.SQLiteStore().db.QueryRow(`SELECT COUNT(*) FROM webllm_sessions`).Scan(&rowCount); err != nil {
		t.Fatalf("query webllm_sessions count: %v", err)
	}
	if rowCount != 3 {
		t.Fatalf("webllm_sessions rowCount = %d, want 3", rowCount)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	reloaded := NewDirectChatManager(tmp)
	defer reloaded.Close()
	recNew, okNew := reloaded.WebLLMDB().Get(newSID)
	if !okNew || recNew == nil || len(recNew.Messages) != 2 || recNew.Messages[1].Content != "stored only in sqlite" {
		t.Fatalf("reloaded new SQLite session mismatch: ok=%v rec=%+v", okNew, recNew)
	}
}

func TestPrefsConcurrentApplyNoLostUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ui-prefs.json")
	prefs, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("OpenPrefs: %v", err)
	}

	// Run 3 concurrent goroutines each updating a distinct field (Theme, Language, AlwaysOnTop)
	// plus concurrent Get() readers — none of the fields may be lost!
	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			theme := "light"
			if i%2 == 0 {
				theme = "system"
			}
			if _, err := prefs.Apply(UIPrefsPatch{Theme: &theme}); err != nil {
				errCh <- err
			}
		}
		finalTheme := "light"
		if _, err := prefs.Apply(UIPrefsPatch{Theme: &finalTheme}); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			lang := "en"
			if i%2 == 0 {
				lang = "zh"
			}
			if _, err := prefs.Apply(UIPrefsPatch{Language: &lang}); err != nil {
				errCh <- err
			}
		}
		finalLang := "en"
		if _, err := prefs.Apply(UIPrefsPatch{Language: &finalLang}); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			top := i%2 == 1
			if _, err := prefs.Apply(UIPrefsPatch{AlwaysOnTop: &top}); err != nil {
				errCh <- err
			}
		}
		finalTop := true
		if _, err := prefs.Apply(UIPrefsPatch{AlwaysOnTop: &finalTop}); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = prefs.Get()
		}
	}()
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent Prefs.Apply failed: %v", err)
	}

	got := prefs.Get()
	if got.Theme != "light" || got.Language != "en" || !got.AlwaysOnTop {
		t.Fatalf("lost update detected in memory: got=%+v want={light en true}", got)
	}

	reopened, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("reopen prefs: %v", err)
	}
	disk := reopened.Get()
	if !reflect.DeepEqual(disk, got) {
		t.Fatalf("disk prefs %+v != memory prefs %+v", disk, got)
	}

	// Ensure no leftover temporary files remain in dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in prefs dir: %s", e.Name())
		}
	}
}
