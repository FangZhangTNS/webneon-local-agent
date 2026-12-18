package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebLLMDBPersistAndReload(t *testing.T) {
	tmp := t.TempDir()
	db := NewWebLLMDB(tmp)

	sessionID := DirectKey("room-alpha", "wg-arch")
	db.AppendPendingUserMessage(sessionID, "room-alpha", "wg-arch", tmp, "Alpha Project", "\u8bf7\u68c0\u67e5\u6570\u636e\u5e93\u7ed3\u6784\u5e76\u7ed9\u51fa\u5efa\u8bae", "acct-u0")

	actualSlot := 0
	reply := "\u5df2\u5b8c\u6210\u6570\u636e\u5e93\u7ed3\u6784\u5206\u6790\uff0c\u6838\u5fc3\u8868\u7ed3\u6784\u6e05\u6670\uff0c\u5efa\u8bae\u8865\u5145\u7d22\u5f15\u5e76\u5f00\u542f\u539f\u5b50\u843d\u76d8\u6821\u9a8c\u3002"
	sum := db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:          sessionID,
		Room:               "room-alpha",
		Actor:              "wg-arch",
		CWD:                tmp,
		Project:            "Alpha Project",
		AccountID:          "acct-u0",
		AuthUser:           0,
		HasAuthUser:        true,
		CloudURL:           "https://gemini.google.com/u/0/app/chat12345678",
		CloudChatID:        "chat12345678",
		UserContent:        "\u8bf7\u68c0\u67e5\u6570\u636e\u5e93\u7ed3\u6784\u5e76\u7ed9\u51fa\u5efa\u8bae",
		AssistantContent:   reply,
		CloudLastReplyText: reply,
		Inspect: &CloudInspectSnapshot{
			Exists:         true,
			Alive:          true,
			ActualAuthUser: &actualSlot,
			URL:            "https://gemini.google.com/u/0/app/chat12345678",
			ChatID:         "chat12345678",
			UserCount:      1,
			ModelCount:     1,
			UserChars:      13,
			ModelChars:     NormalizedRuneLen(reply),
			TotalChars:     13 + NormalizedRuneLen(reply),
			LastUserTail:   NormalizeTail("\u8bf7\u68c0\u67e5\u6570\u636e\u5e93\u7ed3\u6784\u5e76\u7ed9\u51fa\u5efa\u8bae", WebLLMTailAnchorRunes),
			LastModelTail:  NormalizeTail(reply, WebLLMTailAnchorRunes),
			LastModelLen:   NormalizedRuneLen(reply),
		},
	})
	if sum == nil {
		t.Fatal("expected non-nil summary after CommitTurn")
	}
	if sum.MessageCount != 2 || sum.SyncStatus != WebLLMSyncSynced || sum.RecoveryCount != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// Verify file exists on disk under <dataDir>/webllm-db/.
	entries, err := os.ReadDir(filepath.Join(tmp, "webllm-db"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persisted json under webllm-db, err=%v count=%d", err, len(entries))
	}

	// Simulate process restart by instantiating a brand-new WebLLMDB from disk.
	reloaded := NewWebLLMDB(tmp)
	rec, ok := reloaded.Get(sessionID)
	if !ok || rec == nil {
		t.Fatalf("expected session %q reloaded from disk", sessionID)
	}
	if rec.Actor != "wg-arch" || rec.CWD != tmp || rec.Project != "Alpha Project" {
		t.Fatalf("metadata mismatch after reload: %+v", rec)
	}
	if rec.AccountID != "acct-u0" || !rec.HasAuthUser || rec.AuthUser != 0 {
		t.Fatalf("account binding mismatch after reload: %+v", rec)
	}
	if rec.CloudChatID != "chat12345678" || !strings.Contains(rec.CloudURL, "chat12345678") {
		t.Fatalf("cloud url/chatId mismatch after reload: %+v", rec)
	}
	if len(rec.Messages) != 2 || !rec.Messages[0].Synced || !rec.Messages[1].Synced {
		t.Fatalf("messages mismatch after reload: %+v", rec.Messages)
	}
	if rec.Messages[0].SHA256 == "" || rec.Messages[1].SHA256 == "" || rec.RecordSHA256 == "" {
		t.Fatalf("expected SHA256 hashes populated on messages and record")
	}
	if rec.LastAssistantTail != NormalizeTail(reply, WebLLMTailAnchorRunes) {
		t.Fatalf("lastAssistantTail mismatch: got %q", rec.LastAssistantTail)
	}
}

func TestWebLLMDBCorruptPrimaryFallsBackToBackup(t *testing.T) {
	tmp := t.TempDir()
	db := NewWebLLMDB(tmp)
	sid := DirectKey("room-bak", "wg-1")

	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        sid,
		Room:             "room-bak",
		Actor:            "wg-1",
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatAAAA1111",
		UserContent:      "turn 1 question",
		AssistantContent: "turn 1 answer",
	})
	// Second save rotates turn 1 snapshot into .bak before writing turn 2.
	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        sid,
		Room:             "room-bak",
		Actor:            "wg-1",
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatAAAA1111",
		UserContent:      "turn 2 question",
		AssistantContent: "turn 2 answer",
	})

	primaryPath := db.filePathFor(sid)
	if err := os.WriteFile(primaryPath, []byte(`{"sessionId":"corrupted`), 0o600); err != nil {
		t.Fatalf("corrupt primary: %v", err)
	}

	reloaded := NewWebLLMDB(tmp)
	rec, ok := reloaded.Get(sid)
	if !ok || rec == nil {
		t.Fatal("expected lossless fallback load from .bak when primary JSON is corrupted")
	}
	if len(rec.Messages) != 2 || rec.Messages[1].Content != "turn 1 answer" {
		t.Fatalf("expected .bak record with turn 1, got %+v", rec.Messages)
	}
}

func TestEvaluateCloudDriftScenarios(t *testing.T) {
	slot0 := 0
	slot1 := 1
	slot2 := 2
	lastReply := "The refactoring is complete and all 42 unit tests pass without any race conditions detected across modules."
	baseRec := &WebLLMSessionRecord{
		SessionID:             "default:wg-1",
		Actor:                 "wg-1",
		AccountID:             "acct-u0",
		AuthUser:              0,
		HasAuthUser:           true,
		CloudURL:              "https://gemini.google.com/u/0/app/chatXYZ987654",
		CloudChatID:           "chatXYZ987654",
		CloudSyncedTurns:      2,
		CloudSyncedUserCount:  2,
		CloudSyncedModelCount: 2,
		CloudSyncedChars:      360,
		LastAssistantTail:     NormalizeTail(lastReply, WebLLMTailAnchorRunes),
		LastAssistantLen:      NormalizedRuneLen(lastReply),
		LastUserTail:          "please run the test suite",
		SyncStatus:            WebLLMSyncSynced,
		Messages: []WebLLMDBMessage{
			{Role: "user", Content: "refactor module"},
			{Role: "assistant", Content: "done refactoring"},
			{Role: "user", Content: "please run the test suite"},
			{Role: "assistant", Content: lastReply},
		},
	}

	healthyInspect := func() *CloudInspectSnapshot {
		return &CloudInspectSnapshot{
			Exists:         true,
			Alive:          true,
			ActualAuthUser: &slot0,
			URL:            "https://gemini.google.com/u/0/app/chatXYZ987654",
			ChatID:         "chatXYZ987654",
			UserCount:      2,
			ModelCount:     2,
			TotalChars:     360,
			LastUserTail:   "please run the test suite",
			LastModelTail:  NormalizeTail(lastReply, WebLLMTailAnchorRunes),
			LastModelLen:   NormalizedRuneLen(lastReply),
		}
	}

	// 1. Consistent state -> NO rebuild.
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, healthyInspect(), nil); d.NeedRebuild {
		t.Fatalf("expected no rebuild for consistent cloud state, got %+v", d)
	}

	// 2. Minor trailing UI chrome label ("Copy") on long tail -> tolerated, NO rebuild.
	withChrome := healthyInspect()
	withChrome.LastModelTail = NormalizeTail(lastReply+" Copy", WebLLMTailAnchorRunes)
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, withChrome, nil); d.NeedRebuild {
		t.Fatalf("expected minor trailing UI suffix tolerated, got %+v", d)
	}

	// 3. Account ID switched -> account_switched.
	if d := EvaluateCloudDrift(baseRec, "acct-u1", 1, true, healthyInspect(), nil); !d.NeedRebuild || d.Reason != DriftAccountSwitched {
		t.Fatalf("expected account_switched, got %+v", d)
	}

	// 4. AuthUser switched even when accountID empty -> account_switched.
	if d := EvaluateCloudDrift(baseRec, "", 1, true, healthyInspect(), nil); !d.NeedRebuild || d.Reason != DriftAccountSwitched {
		t.Fatalf("expected account_switched on authUser change, got %+v", d)
	}

	// 5. Live tab actualAuthUser drifted -> account_switched.
	driftedSlot := healthyInspect()
	driftedSlot.ActualAuthUser = &slot2
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, driftedSlot, nil); !d.NeedRebuild || d.Reason != DriftAccountSwitched {
		t.Fatalf("expected account_switched when live tab slot drifted, got %+v", d)
	}

	// 6. Inspect RPC error -> cloud_session_lost.
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, nil, errors.New("SLOT_NOT_FOUND")); !d.NeedRebuild || d.Reason != DriftCloudSessionLost {
		t.Fatalf("expected cloud_session_lost on inspect err, got %+v", d)
	}

	// 7. Tab closed / not alive -> cloud_session_lost.
	closedSnap := &CloudInspectSnapshot{Exists: false, Alive: false, Reason: "SLOT_NOT_FOUND"}
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, closedSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudSessionLost {
		t.Fatalf("expected cloud_session_lost when tab closed, got %+v", d)
	}

	// 8. Redirected to /app landing page (no chatId) -> cloud_session_lost.
	landingSnap := healthyInspect()
	landingSnap.URL = "https://gemini.google.com/u/0/app"
	landingSnap.ChatID = ""
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, landingSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudSessionLost {
		t.Fatalf("expected cloud_session_lost when redirected to /app, got %+v", d)
	}

	// 9. Wrong chatId -> cloud_session_lost.
	otherChat := healthyInspect()
	otherChat.URL = "https://gemini.google.com/u/0/app/chatOTHER9999"
	otherChat.ChatID = "chatOTHER9999"
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, otherChat, nil); !d.NeedRebuild || d.Reason != DriftCloudSessionLost {
		t.Fatalf("expected cloud_session_lost on different chatId, got %+v", d)
	}

	// 10. Cloud session empty (0 user & 0 model messages) -> cloud_session_empty.
	emptySnap := healthyInspect()
	emptySnap.UserCount = 0
	emptySnap.ModelCount = 0
	emptySnap.TotalChars = 0
	emptySnap.LastModelTail = ""
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, emptySnap, nil); !d.NeedRebuild || d.Reason != DriftCloudSessionEmpty {
		t.Fatalf("expected cloud_session_empty, got %+v", d)
	}

	// 11. Last assistant tail mismatch -> cloud_content_mismatch.
	mismatchSnap := healthyInspect()
	mismatchSnap.LastModelTail = "Completely different model output that does not match local DB at all."
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, mismatchSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudContentMismatch {
		t.Fatalf("expected cloud_content_mismatch on tail divergence, got %+v", d)
	}

	// 12. Severe reply truncation -> cloud_content_mismatch.
	truncSnap := healthyInspect()
	truncSnap.LastModelLen = 20
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, truncSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudContentMismatch {
		t.Fatalf("expected cloud_content_mismatch on reply truncation, got %+v", d)
	}

	// 13. Model response count dropped -> cloud_content_mismatch.
	droppedSnap := healthyInspect()
	droppedSnap.ModelCount = 1
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, droppedSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudContentMismatch {
		t.Fatalf("expected cloud_content_mismatch on response count drop, got %+v", d)
	}

	// 14. Total chars severely truncated -> cloud_content_mismatch.
	truncCharsSnap := healthyInspect()
	truncCharsSnap.TotalChars = 80
	if d := EvaluateCloudDrift(baseRec, "acct-u0", 0, true, truncCharsSnap, nil); !d.NeedRebuild || d.Reason != DriftCloudContentMismatch {
		t.Fatalf("expected cloud_content_mismatch on total char truncation, got %+v", d)
	}

	// 15. Gemini Web DOM virtualization on multi-turn chats (both turn 7 tall-message
	// virtualization and turn 11+ 10-node cap) must NOT false-positive when account,
	// chatId, and last-reply tail/length all match (preserves cloud prefix cache).
	for _, tc := range []struct {
		name         string
		syncedModels int
		syncedChars  int
		mounted      int
		mountedChars int
	}{
		{name: "turn7_tall_virtualization", syncedModels: 7, syncedChars: 45000, mounted: 5, mountedChars: 8000},
		{name: "turn11_cap10_virtualization", syncedModels: 11, syncedChars: 60000, mounted: 10, mountedChars: 9000},
		{name: "turn15_cap10_virtualization", syncedModels: 15, syncedChars: 120000, mounted: 10, mountedChars: 11000},
	} {
		virtRec := *baseRec
		virtRec.CloudSyncedModelCount = tc.syncedModels
		virtRec.CloudSyncedChars = tc.syncedChars
		virtSnap := healthyInspect()
		virtSnap.ModelCount = tc.mounted
		virtSnap.UserCount = tc.mounted
		virtSnap.TotalChars = tc.mountedChars
		if d := EvaluateCloudDrift(&virtRec, "acct-u0", 0, true, virtSnap, nil); d.NeedRebuild {
			t.Fatalf("%s: DOM virtualization must NOT trigger rebuild, got %+v", tc.name, d)
		}
	}

	// 16. Even on multi-turn chats (> 5 turns), a real last-reply tail mismatch or empty cloud still triggers rebuild.
	virtRec := *baseRec
	virtRec.CloudSyncedModelCount = 11
	virtMismatch := healthyInspect()
	virtMismatch.ModelCount = 10
	virtMismatch.LastModelTail = "Totally unrelated reply after silent reset."
	if d := EvaluateCloudDrift(&virtRec, "acct-u0", 0, true, virtMismatch, nil); !d.NeedRebuild || d.Reason != DriftCloudContentMismatch {
		t.Fatalf("expected cloud_content_mismatch on multi-turn tail divergence, got %+v", d)
	}

	_ = slot1
}

func TestWebLLMDBHydrationBudgetControl(t *testing.T) {
	tmp := t.TempDir()
	db := NewWebLLMDB(tmp)
	sid := DirectKey("room-big", "wg-big")

	// Seed a compaction summary baseline first.
	db.RecordCompactionBaseline(sid, "room-big", "wg-big", tmp, "BigProj", "## Goal\nMaintain WebLLM Local DB parity.\n## Accomplished\nFinished phase 1.", "auto compact")

	// Append 12 large turns totaling ~480K tokens (~40K tokens per turn: ~60K CJK runes each).
	chunk := strings.Repeat("\u6570", 30000) // ~20K tokens each
	for i := 1; i <= 12; i++ {
		u := "TURN_USER_" + string(rune('A'+i-1)) + " " + chunk
		a := "TURN_ASSISTANT_" + string(rune('A'+i-1)) + " " + chunk
		db.CommitTurn(WebLLMTurnCommitInput{
			SessionID:        sid,
			Room:             "room-big",
			Actor:            "wg-big",
			AccountID:        "acct-u0",
			AuthUser:         0,
			HasAuthUser:      true,
			UserContent:      u,
			AssistantContent: a,
		})
	}

	bootstrapTokens := 8000
	hyd := db.BuildHydrationHistory(sid, DriftAccountSwitched, "switched to acct-u1", "new current question", bootstrapTokens, WebLLMAutoCompactThreshold)
	if !hyd.Truncated {
		t.Fatalf("expected Truncated=true for >450K local history, got %+v", hyd)
	}
	if hyd.DroppedMessages == 0 || hyd.LoadedMessages == 0 {
		t.Fatalf("expected partial trim keeping recent turns, got loaded=%d dropped=%d", hyd.LoadedMessages, hyd.DroppedMessages)
	}
	if !hyd.IncludesSummary || !strings.Contains(hyd.Text, "Maintain WebLLM Local DB parity.") {
		t.Fatalf("expected compaction summary preserved in hydration payload")
	}
	if !strings.Contains(hyd.Text, "TURN_ASSISTANT_L") || !strings.Contains(hyd.Text, "TURN_USER_L") {
		t.Fatalf("expected newest turn L retained in hydration payload")
	}
	if strings.Contains(hyd.Text, "TURN_USER_A") {
		t.Fatalf("expected oldest turn A dropped under 400K budget")
	}
	totalToks := bootstrapTokens + EstimateTokens(hyd.Text)
	if totalToks > WebLLMAutoCompactThreshold {
		t.Fatalf("hydration exceeded 400K budget: bootstrap(%d) + hydration(%d) = %d > %d",
			bootstrapTokens, EstimateTokens(hyd.Text), totalToks, WebLLMAutoCompactThreshold)
	}

	// Verify splicing order: bootstrap -> hydration -> Task / User Message.
	boot := "# Bootstrap\n\n## [Injected] WebLLM Bridge Skill\nbody\n\n## Task / User Message\n\nnew current question\n"
	spliced := SpliceHydrationIntoBootstrap(boot, hyd.Text)
	idxBoot := strings.Index(spliced, "WebLLM Bridge Skill")
	idxHyd := strings.Index(spliced, "WebLLM Local DB Recovery Context")
	idxUser := strings.Index(spliced, "## Task / User Message")
	if !(idxBoot >= 0 && idxHyd > idxBoot && idxUser > idxHyd) {
		t.Fatalf("unexpected section order in spliced prompt: boot=%d hyd=%d user=%d", idxBoot, idxHyd, idxUser)
	}
}

func TestWebLLMDBRenameRetractReset(t *testing.T) {
	tmp := t.TempDir()
	db := NewWebLLMDB(tmp)
	oldSID := DirectKey("room-ops", "wg-old")
	newSID := DirectKey("room-ops", "wg-new")

	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        oldSID,
		Room:             "room-ops",
		Actor:            "wg-old",
		AccountID:        "acct-u0",
		UserContent:      "q1",
		AssistantContent: "a1",
	})
	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        oldSID,
		Room:             "room-ops",
		Actor:            "wg-old",
		AccountID:        "acct-u0",
		UserContent:      "q2",
		AssistantContent: "a2",
	})

	db.Rename(oldSID, newSID, "wg-new")
	if _, ok := db.Get(oldSID); ok {
		t.Fatal("old sessionId should not remain after Rename")
	}
	rec, ok := db.Get(newSID)
	if !ok || rec.Actor != "wg-new" || len(rec.Messages) != 4 {
		t.Fatalf("renamed record invalid: %+v", rec)
	}

	sum := db.RetractLastTurn(newSID)
	if sum == nil || sum.MessageCount != 2 || sum.SyncStatus != WebLLMSyncDriftDetected {
		t.Fatalf("unexpected summary after RetractLastTurn: %+v", sum)
	}
	rec, _ = db.Get(newSID)
	if rec.LastAssistantTail != "a1" {
		t.Fatalf("expected tail anchor rolled back to a1, got %q", rec.LastAssistantTail)
	}

	db.Reset(newSID)
	if _, ok := db.Get(newSID); ok {
		t.Fatal("expected record deleted after Reset")
	}
}

func TestWebLLMDBWithSQLiteCRUDAndNoLooseJSONFiles(t *testing.T) {
	tmp := t.TempDir()
	db := NewWebLLMDBWithSQLite(tmp, nil)
	defer db.Close()

	if h := db.Health(); h.Storage != "sqlite" || h.Dir != filepath.Join(tmp, sqliteDBFilename) {
		t.Fatalf("expected sqlite storage health, got %+v", h)
	}

	sid := DirectKey("room-sql", "wg-sql")
	renamedSID := DirectKey("room-sql", "wg-sql-renamed")

	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        sid,
		Room:             "room-sql",
		Actor:            "wg-sql",
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatSQL123456",
		UserContent:      "first sqlite prompt",
		AssistantContent: "first sqlite reply",
	})
	db.CommitTurn(WebLLMTurnCommitInput{
		SessionID:        sid,
		Room:             "room-sql",
		Actor:            "wg-sql",
		AccountID:        "acct-u0",
		AuthUser:         0,
		HasAuthUser:      true,
		CloudChatID:      "chatSQL123456",
		UserContent:      "second sqlite prompt",
		AssistantContent: "second sqlite reply",
	})

	// No loose JSON files should be created under <tmp>/webllm-db/.
	if entries, err := os.ReadDir(filepath.Join(tmp, "webllm-db")); err == nil && len(entries) > 0 {
		t.Fatalf("expected zero loose files in webllm-db when backed by SQLite, got %d", len(entries))
	}

	db.Rename(sid, renamedSID, "wg-sql-renamed")
	db.RetractLastTurn(renamedSID)

	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	reloaded := NewWebLLMDBWithSQLite(tmp, nil)
	defer reloaded.Close()
	if _, ok := reloaded.Get(sid); ok {
		t.Fatal("old session ID should not exist in SQLite after Rename")
	}
	rec, ok := reloaded.Get(renamedSID)
	if !ok || rec == nil || len(rec.Messages) != 2 || rec.Actor != "wg-sql-renamed" {
		t.Fatalf("unexpected reloaded SQLite WebLLM record: ok=%v rec=%+v", ok, rec)
	}
	if rec.LastAssistantTail != "first sqlite reply" {
		t.Fatalf("unexpected tail after RetractLastTurn + reload: %q", rec.LastAssistantTail)
	}

	reloaded.Reset(renamedSID)
	if err := reloaded.Close(); err != nil {
		t.Fatalf("reloaded.Close: %v", err)
	}
	reloaded2 := NewWebLLMDBWithSQLite(tmp, nil)
	defer reloaded2.Close()
	if _, ok := reloaded2.Get(renamedSID); ok {
		t.Fatal("expected session deleted from SQLite after Reset")
	}
}
