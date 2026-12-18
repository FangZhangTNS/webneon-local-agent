package state

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

// RecordCompactionBaseline stores an OpenCode proactive compaction summary as the new baseline
// in Local DB while preserving all prior messages for lossless audit, and clears the retired cloud binding.
func (db *WebLLMDB) RecordCompactionBaseline(sessionID, room, actor, cwd, project, summary, reason string) *protocol.DirectLocalDBSummary {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec := db.getOrCreateLocked(sessionID, room, actor, cwd, project)
	now := time.Now().UTC().Format(time.RFC3339)

	rec.CompactionSummary = strings.TrimSpace(summary)
	rec.CompactionSummaryAt = now
	rec.CompactionCount++
	rec.CompactionBaselineIndex = len(rec.Messages)

	// Retiring cloud conversation has been closed; next turn will open a fresh cloud chat.
	rec.CloudURL = ""
	rec.CloudChatID = ""
	rec.CloudSyncedTurns = 0
	rec.CloudSyncedUserCount = 0
	rec.CloudSyncedModelCount = 0
	rec.CloudSyncedChars = 0
	rec.LastAssistantHash = ""
	rec.LastAssistantTail = ""
	rec.LastAssistantLen = 0
	rec.LastUserTail = ""
	rec.SyncStatus = WebLLMSyncLocalOnly

	db.persistLocked(rec, "RecordCompactionBaseline")
	return buildSummaryFromRecord(rec)
}

// Reset clears the local DB record for a session (invoked on explicit /clear, /new, /reset, or archive).
func (db *WebLLMDB) Reset(sessionID string) {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	id := strings.TrimSpace(sessionID)
	delete(db.records, id)
	if db.sqlStore != nil {
		if err := db.sqlStore.DeleteWebLLMSession(id); err != nil {
			db.recordWriteErrLocked(id, "Reset", err)
		}
		return
	}
	dst := db.filePathFor(id)
	_ = os.Remove(dst)
	_ = os.Remove(dst + ".bak")
}

// Rename rekeys a persisted WebLLM session record when an agent is renamed.
func (db *WebLLMDB) Rename(oldSessionID, newSessionID, newActor string) {
	if db == nil {
		return
	}
	oldID := strings.TrimSpace(oldSessionID)
	newID := strings.TrimSpace(newSessionID)
	if oldID == "" || newID == "" || oldID == newID {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[oldID]
	if !ok || rec == nil {
		return
	}
	delete(db.records, oldID)
	rec.SessionID = newID
	if a := strings.TrimSpace(newActor); a != "" {
		rec.Actor = a
	}
	db.records[newID] = rec
	if db.sqlStore != nil {
		raw, err := marshalRecordWithChecksumLocked(rec)
		if err != nil {
			db.recordWriteErrLocked(newID, "Rename", err)
			return
		}
		if err := db.sqlStore.RenameWebLLMSession(oldID, newID, rec.Room, rec.Actor, raw, rec.UpdatedAt); err != nil {
			db.recordWriteErrLocked(newID, "Rename", err)
		}
		return
	}
	oldPath := db.filePathFor(oldID)
	db.persistLocked(rec, "Rename")
	if oldPath != db.filePathFor(newID) {
		_ = os.Remove(oldPath)
		_ = os.Remove(oldPath + ".bak")
	}
}

// RetractLastTurn removes the trailing assistant + user turn from Local DB and marks drift
// so the next turn reconciles cleanly with cloud state.
func (db *WebLLMDB) RetractLastTurn(sessionID string) *protocol.DirectLocalDBSummary {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return nil
	}
	removedAny := false
	if n := len(rec.Messages); n > 0 && rec.Messages[n-1].Role == "assistant" {
		rec.Messages = rec.Messages[:n-1]
		removedAny = true
	}
	if n := len(rec.Messages); n > 0 && rec.Messages[n-1].Role == "user" {
		rec.Messages = rec.Messages[:n-1]
		removedAny = true
	}
	if !removedAny {
		return buildSummaryFromRecord(rec)
	}
	if rec.CompactionBaselineIndex > len(rec.Messages) {
		rec.CompactionBaselineIndex = len(rec.Messages)
	}
	recomputeRecordAnchorsLocked(rec)
	if len(rec.Messages) == 0 {
		rec.SyncStatus = WebLLMSyncLocalOnly
		rec.CloudSyncedTurns = 0
		rec.CloudSyncedUserCount = 0
		rec.CloudSyncedModelCount = 0
		rec.CloudSyncedChars = 0
	} else {
		// Cloud still holds the retracted turn, so mark drift to ensure next turn stays consistent.
		rec.SyncStatus = WebLLMSyncDriftDetected
	}
	db.persistLocked(rec, "RetractLastTurn")
	return buildSummaryFromRecord(rec)
}

// RetractByDirectMessageID removes the exact message matching directMessageID (DirectMessageID or ID)
// from Local DB. Only when no exact ID matches does it fall back to matching legacy messages whose
// DirectMessageID is empty by fallbackContent, preventing duplicate-text accidental deletions (e.g. two "continue").
func (db *WebLLMDB) RetractByDirectMessageID(sessionID, directMessageID, fallbackContent string) (*protocol.DirectLocalDBSummary, bool) {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	dmID := strings.TrimSpace(directMessageID)
	contentTarget := strings.TrimSpace(fallbackContent)
	if dmID == "" && contentTarget == "" {
		return nil, false
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return nil, false
	}

	matchIdx := -1
	if dmID != "" {
		for i := len(rec.Messages) - 1; i >= 0; i-- {
			m := rec.Messages[i]
			if m.DirectMessageID == dmID || m.ID == dmID {
				matchIdx = i
				break
			}
		}
	}
	if matchIdx < 0 && contentTarget != "" {
		contentNorm := NormalizeCloudText(contentTarget)
		for i := len(rec.Messages) - 1; i >= 0; i-- {
			m := rec.Messages[i]
			// Never touch a row bound to a different DirectMessageID via fuzzy text matching.
			if dmID != "" && m.DirectMessageID != "" {
				continue
			}
			if strings.TrimSpace(m.Content) == contentTarget ||
				(contentNorm != "" && NormalizeCloudText(m.Content) == contentNorm) {
				matchIdx = i
				break
			}
		}
	}
	if matchIdx < 0 {
		return buildSummaryFromRecord(rec), false
	}
	return db.removeMessageAtLocked(rec, matchIdx, "RetractByDirectMessageID"), true
}

// RetractMessage removes a single message matching contentOrMsgID (exact DirectMessageID/ID first,
// then content newest-to-oldest) from Local DB, recomputes tail anchors, and marks drift so a
// retracted message never resurrects on rebuild.
func (db *WebLLMDB) RetractMessage(sessionID, contentOrMsgID string) (*protocol.DirectLocalDBSummary, bool) {
	if db == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	target := strings.TrimSpace(contentOrMsgID)
	if target == "" {
		return nil, false
	}
	targetNorm := NormalizeCloudText(target)

	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return nil, false
	}

	matchIdx := -1
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		m := rec.Messages[i]
		if m.DirectMessageID == target || m.ID == target {
			matchIdx = i
			break
		}
	}
	if matchIdx < 0 {
		for i := len(rec.Messages) - 1; i >= 0; i-- {
			m := rec.Messages[i]
			if strings.TrimSpace(m.Content) == target ||
				(targetNorm != "" && NormalizeCloudText(m.Content) == targetNorm) {
				matchIdx = i
				break
			}
		}
	}
	if matchIdx < 0 {
		return buildSummaryFromRecord(rec), false
	}
	return db.removeMessageAtLocked(rec, matchIdx, "RetractMessage"), true
}

func (db *WebLLMDB) removeMessageAtLocked(rec *WebLLMSessionRecord, matchIdx int, op string) *protocol.DirectLocalDBSummary {
	rec.Messages = append(rec.Messages[:matchIdx], rec.Messages[matchIdx+1:]...)
	if matchIdx < rec.CompactionBaselineIndex {
		rec.CompactionBaselineIndex--
	}
	if rec.CompactionBaselineIndex > len(rec.Messages) {
		rec.CompactionBaselineIndex = len(rec.Messages)
	}
	recomputeRecordAnchorsLocked(rec)
	if len(rec.Messages) == 0 {
		rec.SyncStatus = WebLLMSyncLocalOnly
		rec.CloudSyncedTurns = 0
		rec.CloudSyncedUserCount = 0
		rec.CloudSyncedModelCount = 0
		rec.CloudSyncedChars = 0
	} else {
		rec.SyncStatus = WebLLMSyncDriftDetected
	}
	db.persistLocked(rec, op)
	return buildSummaryFromRecord(rec)
}

func recomputeRecordAnchorsLocked(rec *WebLLMSessionRecord) {
	rec.LastAssistantTail = ""
	rec.LastAssistantHash = ""
	rec.LastAssistantLen = 0
	rec.LastUserTail = ""
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		m := rec.Messages[i]
		if m.Role == "assistant" && rec.LastAssistantTail == "" {
			norm := NormalizeCloudText(m.Content)
			rec.LastAssistantTail = NormalizeTail(norm, WebLLMTailAnchorRunes)
			rec.LastAssistantHash = ContentSHA256(norm)
			rec.LastAssistantLen = NormalizedRuneLen(norm)
		}
		if m.Role == "user" && rec.LastUserTail == "" {
			rec.LastUserTail = NormalizeTail(m.Content, WebLLMTailAnchorRunes)
		}
		if rec.LastAssistantTail != "" && rec.LastUserTail != "" {
			break
		}
	}
}

// ImportFromDirectMessages populates Local DB from restored direct archive messages (syncStatus=local_only)
// so restoring an archive seamlessly hydrates a fresh WebLLM cloud conversation on next turn.
func (db *WebLLMDB) ImportFromDirectMessages(sess protocol.DirectSession, msgs []protocol.DirectMessage) *protocol.DirectLocalDBSummary {
	if db == nil || strings.TrimSpace(sess.Key) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec := db.getOrCreateLocked(sess.Key, sess.Room, sess.Actor, sess.CWD, nonEmpty(sess.RoomTitle, sess.Room))
	rec.Messages = nil
	for i, m := range msgs {
		if m.Retracted || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		ts := m.Timestamp
		if ts == "" {
			ts = time.Now().UTC().Format(time.RFC3339)
		}
		dbMsg := newDBMessage(i+1, m.Role, content, "", false, ts)
		dbMsg.DirectMessageID = strings.TrimSpace(m.ID)
		rec.Messages = append(rec.Messages, dbMsg)
	}
	if strings.TrimSpace(sess.PendingCompactionSummary) != "" {
		rec.CompactionSummary = strings.TrimSpace(sess.PendingCompactionSummary)
		rec.CompactionBaselineIndex = len(rec.Messages)
	}
	rec.CloudURL = ""
	rec.CloudChatID = ""
	rec.CloudSyncedTurns = 0
	rec.CloudSyncedUserCount = 0
	rec.CloudSyncedModelCount = 0
	rec.CloudSyncedChars = 0
	rec.SyncStatus = WebLLMSyncLocalOnly
	db.persistLocked(rec, "ImportFromDirectMessages")
	return buildSummaryFromRecord(rec)
}

// NormalizeCloudText collapses all whitespace runs to single ASCII spaces and trims ends,
// matching the exact normalization algorithm used by extension/background.js `worker.inspect`.
func NormalizeCloudText(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

// NormalizeTail returns the last maxRunes Unicode code points of NormalizeCloudText(raw).
func NormalizeTail(raw string, maxRunes int) string {
	norm := NormalizeCloudText(raw)
	if norm == "" || maxRunes <= 0 {
		return norm
	}
	runes := []rune(norm)
	if len(runes) <= maxRunes {
		return norm
	}
	return string(runes[len(runes)-maxRunes:])
}

// NormalizedRuneLen returns the rune count of NormalizeCloudText(raw).
func NormalizedRuneLen(raw string) int {
	return len([]rune(NormalizeCloudText(raw)))
}

// ContentSHA256 returns the lowercase hex SHA-256 digest of text.
func ContentSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// ExtractGeminiAuthUser extracts the Google multi-login slot index from `/u/<n>` in a Gemini URL.
func ExtractGeminiAuthUser(rawURL string) (int, bool) {
	m := reGeminiAuthUser.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 || n > protocol.MaxAuthUserSlot {
		return 0, false
	}
	return n, true
}

// ExtractGeminiChatID extracts `<chatId>` from `/app/<chatId>` in a Gemini URL or path.
func ExtractGeminiChatID(rawURL string) string {
	m := reGeminiChatID.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// EvaluateCloudDrift compares local DB truth against the target account and live Chrome DOM inspection.
// Returns NeedRebuild=true with a concrete reason code whenever account switch, cloud session loss,
// empty cloud session, or content/character mismatch is detected.
func EvaluateCloudDrift(
	rec *WebLLMSessionRecord,
	targetAccountID string,
	targetAuthUser int,
	hasTargetAuthUser bool,
	inspect *CloudInspectSnapshot,
	inspectErr error,
) CloudDriftDecision {
	if rec == nil || !rec.HasPriorHistory() {
		return CloudDriftDecision{NeedRebuild: false}
	}

	// 1. Account switch check (pool target or live Chrome tab slot diverged from recorded account).
	if rec.AccountID != "" && targetAccountID != "" && rec.AccountID != targetAccountID {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftAccountSwitched,
			Detail:      fmt.Sprintf("account changed from %s to %s", rec.AccountID, targetAccountID),
		}
	}
	if rec.HasAuthUser && hasTargetAuthUser && rec.AuthUser != targetAuthUser {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftAccountSwitched,
			Detail:      fmt.Sprintf("authUser changed from /u/%d to /u/%d", rec.AuthUser, targetAuthUser),
		}
	}
	if inspect != nil && inspect.ActualAuthUser != nil {
		if hasTargetAuthUser && *inspect.ActualAuthUser != targetAuthUser {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftAccountSwitched,
				Detail:      fmt.Sprintf("cloud tab authUser /u/%d differs from target /u/%d", *inspect.ActualAuthUser, targetAuthUser),
			}
		}
		if rec.HasAuthUser && *inspect.ActualAuthUser != rec.AuthUser {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftAccountSwitched,
				Detail:      fmt.Sprintf("cloud tab authUser /u/%d differs from recorded /u/%d", *inspect.ActualAuthUser, rec.AuthUser),
			}
		}
	}

	// 2. Cloud session lost check (tab closed, error page, signed out, redirected to /app or another chatId).
	if inspectErr != nil {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudSessionLost,
			Detail:      fmt.Sprintf("worker.inspect failed: %v", inspectErr),
		}
	}
	if inspect == nil || !inspect.Exists || !inspect.Alive {
		reason := "cloud worker tab missing or closed"
		if inspect != nil && inspect.Reason != "" {
			reason = inspect.Reason
		}
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudSessionLost,
			Detail:      reason,
		}
	}
	if inspect.SignedOut || inspect.ErrorPage || inspect.Captcha {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudSessionLost,
			Detail:      fmt.Sprintf("cloud tab unhealthy (signedOut=%v errorPage=%v captcha=%v)", inspect.SignedOut, inspect.ErrorPage, inspect.Captcha),
		}
	}

	actualChatID := strings.TrimSpace(inspect.ChatID)
	if actualChatID == "" && inspect.URL != "" {
		actualChatID = ExtractGeminiChatID(inspect.URL)
	}
	if rec.CloudChatID != "" {
		if actualChatID == "" {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudSessionLost,
				Detail:      fmt.Sprintf("cloud tab redirected away from chat %s (url=%s)", rec.CloudChatID, inspect.URL),
			}
		}
		if actualChatID != rec.CloudChatID {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudSessionLost,
				Detail:      fmt.Sprintf("cloud chatId drifted from %s to %s", rec.CloudChatID, actualChatID),
			}
		}
	} else if rec.CloudURL != "" && inspect.URL != "" && !sameGeminiHost(rec.CloudURL, inspect.URL) {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudSessionLost,
			Detail:      fmt.Sprintf("cloud tab navigated off Gemini (%s)", inspect.URL),
		}
	}

	// 3. Cloud session empty while Local DB has history.
	if inspect.ModelCount == 0 && inspect.UserCount == 0 {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudSessionEmpty,
			Detail:      fmt.Sprintf("cloud conversation is empty (0 messages) while local DB has %d messages", len(rec.Messages)),
		}
	}

	// 4. Cloud content / character parity check.
	if rec.LastAssistantTail != "" {
		if inspect.ModelCount == 0 || strings.TrimSpace(inspect.LastModelTail) == "" {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      "cloud has no model response text matching recorded lastAssistantTail",
			}
		}
		if !tailsMatch(rec.LastAssistantTail, inspect.LastModelTail) {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      "cloud last model response tail does not match local DB anchor",
			}
		}
		if rec.LastAssistantLen >= 40 && inspect.LastModelLen > 0 && inspect.LastModelLen < rec.LastAssistantLen/2 {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      fmt.Sprintf("cloud last model reply truncated (%d chars vs local %d chars)", inspect.LastModelLen, rec.LastAssistantLen),
			}
		}
	} else if rec.LastUserTail != "" && strings.TrimSpace(inspect.LastUserTail) != "" {
		if !tailsMatch(rec.LastUserTail, inspect.LastUserTail) {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      "cloud last user message tail does not match local DB anchor",
			}
		}
	}

	// Abnormal message count drop or severe total character truncation check.
	// Gemini Web virtualizes older turns out of the DOM on multi-turn chats (around 10
	// responses, or earlier when turns contain long code blocks) while cloud history and
	// KV/prefix cache stay completely intact. Once a conversation exceeds 5 turns and
	// account + chatId + last-reply tail + last-reply length all match, DOM node count
	// and visible total chars reflect only the mounted viewport window and MUST NOT
	// trigger a false-positive rebuild that destroys prefix cache.
	const shortChatStrictThreshold = 5
	if rec.CloudSyncedModelCount > 0 && rec.CloudSyncedModelCount <= shortChatStrictThreshold {
		if inspect.ModelCount < rec.CloudSyncedModelCount {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      fmt.Sprintf("cloud model response count dropped (%d < expected %d)", inspect.ModelCount, rec.CloudSyncedModelCount),
			}
		}
		if rec.CloudSyncedChars >= 120 && inspect.TotalChars > 0 && inspect.TotalChars < rec.CloudSyncedChars/3 {
			return CloudDriftDecision{
				NeedRebuild: true,
				Reason:      DriftCloudContentMismatch,
				Detail:      fmt.Sprintf("cloud total visible chars severely truncated (%d vs expected >= %d)", inspect.TotalChars, rec.CloudSyncedChars),
			}
		}
	}

	// If local DB had already been flagged drift_detected (e.g. after /undo), rebuild to restore parity.
	if rec.SyncStatus == WebLLMSyncDriftDetected {
		return CloudDriftDecision{
			NeedRebuild: true,
			Reason:      DriftCloudContentMismatch,
			Detail:      "local DB previously marked drift_detected; rebuilding clean cloud conversation",
		}
	}

	return CloudDriftDecision{NeedRebuild: false}
}

func sameGeminiHost(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return true
	}
	return strings.EqualFold(ua.Hostname(), ub.Hostname())
}

// tailsMatch compares normalized local & cloud text tails while tolerating minor
// Gemini DOM chrome suffixes (e.g. trailing copy button text) without masking real mismatches.
func tailsMatch(expectedRaw, actualRaw string) bool {
	exp := NormalizeTail(expectedRaw, WebLLMTailAnchorRunes)
	act := NormalizeTail(actualRaw, WebLLMTailAnchorRunes)
	if exp == "" || act == "" {
		return exp == act
	}
	if exp == act {
		return true
	}
	expRunes := []rune(exp)
	actRunes := []rune(act)
	// Exact suffix overlap when one side is slightly longer (e.g. wrapper text or leading truncation).
	if len(expRunes) >= 12 && strings.HasSuffix(act, exp) {
		return true
	}
	if len(actRunes) >= 12 && strings.HasSuffix(exp, act) {
		return true
	}
	// Tolerate a small trailing UI chrome artifact (<= 24 runes) if the last 24 runes of expected
	// appear near the end of actual.
	if len(expRunes) >= 24 && len(actRunes) >= 24 {
		probe := string(expRunes[len(expRunes)-24:])
		if idx := strings.LastIndex(act, probe); idx >= 0 {
			after := []rune(act[idx+len(probe):])
			if len(after) <= 24 {
				return true
			}
		}
	}
	return false
}
