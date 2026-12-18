package state

import (
	"fmt"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

// AppendPendingUserMessage persists an outgoing user message to local DB immediately (synced=false)
// before calling the cloud worker, avoiding duplicate consecutive unsynced retries.
func (db *WebLLMDB) AppendPendingUserMessage(sessionID, room, actor, cwd, project, content, accountID string) WebLLMDBMessage {
	return db.AppendPendingUserMessageWithID(sessionID, room, actor, cwd, project, content, accountID, "")
}

// AppendPendingUserMessageWithID persists an outgoing user message linked to its canonical
// DirectMessage.ID so single-message retraction can match by exact ID instead of text.
func (db *WebLLMDB) AppendPendingUserMessageWithID(sessionID, room, actor, cwd, project, content, accountID, directMessageID string) WebLLMDBMessage {
	return db.AppendPendingUserMessageWithAccount(sessionID, room, actor, cwd, project, content, accountID, 0, false, directMessageID)
}

// AppendPendingUserMessageWithAccount persists an outgoing user message and immediately binds
// the selected accountId and /u/<authUser> slot onto the session record so newly created
// non-default room:actor sessions never persist with empty accountId or fallback authUser:0.
func (db *WebLLMDB) AppendPendingUserMessageWithAccount(sessionID, room, actor, cwd, project, content, accountID string, authUser int, hasAuthUser bool, directMessageID string) WebLLMDBMessage {
	if db == nil {
		return WebLLMDBMessage{}
	}
	clean := strings.TrimSpace(content)
	dmID := strings.TrimSpace(directMessageID)
	acctID := strings.TrimSpace(accountID)
	db.mu.Lock()
	defer db.mu.Unlock()
	rec := db.getOrCreateLocked(sessionID, room, actor, cwd, project)
	if acctID != "" {
		rec.AccountID = acctID
	}
	if hasAuthUser {
		rec.AuthUser = authUser
		rec.HasAuthUser = true
	}
	if clean == "" {
		if acctID != "" || hasAuthUser {
			db.persistLocked(rec, "AppendPendingUserMessage.bindAccount")
		}
		return WebLLMDBMessage{}
	}
	// Avoid duplicating the exact same unsynced user message if the previous send failed and is retried.
	if n := len(rec.Messages); n > 0 {
		last := &rec.Messages[n-1]
		sameDirectID := dmID == "" || last.DirectMessageID == "" || last.DirectMessageID == dmID
		if last.Role == "user" && !last.Synced && strings.TrimSpace(last.Content) == clean && sameDirectID {
			if acctID != "" {
				last.AccountID = acctID
			}
			if dmID != "" {
				last.DirectMessageID = dmID
			}
			db.persistLocked(rec, "AppendPendingUserMessage.retry")
			return *last
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	msg := newDBMessage(len(rec.Messages)+1, "user", clean, acctID, false, now)
	msg.DirectMessageID = dmID
	rec.Messages = append(rec.Messages, msg)
	db.persistLocked(rec, "AppendPendingUserMessage")
	return msg
}

// BindDirectMessageID attaches a canonical DirectMessage.ID onto the newest matching message
// of the given role in sessionID when its DirectMessageID is not yet set.
func (db *WebLLMDB) BindDirectMessageID(sessionID, role, directMessageID string) bool {
	if db == nil {
		return false
	}
	sid := strings.TrimSpace(sessionID)
	dmID := strings.TrimSpace(directMessageID)
	role = strings.TrimSpace(role)
	if sid == "" || dmID == "" || role == "" {
		return false
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[sid]
	if !ok || rec == nil {
		return false
	}
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		if rec.Messages[i].Role != role {
			continue
		}
		if rec.Messages[i].DirectMessageID == dmID {
			return true
		}
		if rec.Messages[i].DirectMessageID == "" {
			rec.Messages[i].DirectMessageID = dmID
			db.persistLocked(rec, "BindDirectMessageID")
			return true
		}
		break
	}
	return false
}

// MarkDriftDetected records that pre-send cloud verification detected drift/loss/account switch.
func (db *WebLLMDB) MarkDriftDetected(sessionID, reason string) {
	if db == nil {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return
	}
	rec.SyncStatus = WebLLMSyncDriftDetected
	rec.LastVerifiedAt = time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(reason) != "" {
		rec.LastRecoveryReason = strings.TrimSpace(reason)
	}
	db.persistLocked(rec, "MarkDriftDetected")
}

// MarkVerified records a clean pre-send cloud consistency check without rebuilding.
func (db *WebLLMDB) MarkVerified(sessionID string, snap *CloudInspectSnapshot) {
	if db == nil {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	rec, ok := db.records[strings.TrimSpace(sessionID)]
	if !ok || rec == nil {
		return
	}
	rec.LastVerifiedAt = time.Now().UTC().Format(time.RFC3339)
	if rec.SyncStatus != WebLLMSyncRecovered {
		rec.SyncStatus = WebLLMSyncSynced
	}
	if snap != nil {
		if snap.URL != "" {
			rec.CloudURL = snap.URL
		}
		if snap.ChatID != "" {
			rec.CloudChatID = snap.ChatID
		}
	}
	db.persistLocked(rec, "MarkVerified")
}

// CommitTurn marks the pending user message synced, appends the assistant reply, refreshes
// the cloud binding snapshot & tail anchors, and updates recovery audit counters.
func (db *WebLLMDB) CommitTurn(in WebLLMTurnCommitInput) *protocol.DirectLocalDBSummary {
	if db == nil || strings.TrimSpace(in.SessionID) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	rec := db.getOrCreateLocked(in.SessionID, in.Room, in.Actor, in.CWD, in.Project)
	now := time.Now().UTC().Format(time.RFC3339)

	prevAccountID := rec.AccountID
	prevCloudURL := rec.CloudURL

	userClean := strings.TrimSpace(in.UserContent)
	userDMID := strings.TrimSpace(in.UserDirectMessageID)
	if userClean != "" {
		matchedPending := false
		if n := len(rec.Messages); n > 0 {
			last := &rec.Messages[n-1]
			idMatched := userDMID != "" && last.DirectMessageID == userDMID
			contentMatched := strings.TrimSpace(last.Content) == userClean && (userDMID == "" || last.DirectMessageID == "" || last.DirectMessageID == userDMID)
			if last.Role == "user" && (idMatched || contentMatched) {
				last.Synced = true
				if in.AccountID != "" {
					last.AccountID = in.AccountID
				}
				if userDMID != "" {
					last.DirectMessageID = userDMID
				}
				matchedPending = true
			}
		}
		if !matchedPending {
			uMsg := newDBMessage(len(rec.Messages)+1, "user", userClean, in.AccountID, true, now)
			uMsg.DirectMessageID = userDMID
			rec.Messages = append(rec.Messages, uMsg)
		}
		rec.LastUserTail = NormalizeTail(userClean, WebLLMTailAnchorRunes)
	}

	// Mark any older unsynced user messages synced when a recovery successfully hydrated the full history.
	if in.Recovered {
		for i := range rec.Messages {
			if !rec.Messages[i].Synced {
				rec.Messages[i].Synced = true
			}
		}
	}

	replyClean := strings.TrimSpace(in.AssistantContent)
	if replyClean != "" {
		aMsg := newDBMessage(len(rec.Messages)+1, "assistant", replyClean, in.AccountID, true, now)
		aMsg.DirectMessageID = strings.TrimSpace(in.AssistantDirectMessageID)
		rec.Messages = append(rec.Messages, aMsg)
	}

	// Update account & cloud URL / chatId binding
	if in.AccountID != "" {
		rec.AccountID = in.AccountID
	}
	if in.HasAuthUser {
		rec.AuthUser = in.AuthUser
		rec.HasAuthUser = true
	}
	cloudURL := strings.TrimSpace(in.CloudURL)
	chatID := strings.TrimSpace(in.CloudChatID)
	if in.Inspect != nil {
		if in.Inspect.URL != "" {
			cloudURL = in.Inspect.URL
		}
		if in.Inspect.ChatID != "" {
			chatID = in.Inspect.ChatID
		}
		if in.Inspect.ActualAuthUser != nil {
			rec.AuthUser = *in.Inspect.ActualAuthUser
			rec.HasAuthUser = true
		}
	}
	if chatID == "" && cloudURL != "" {
		chatID = ExtractGeminiChatID(cloudURL)
	}
	if cloudURL != "" {
		rec.CloudURL = cloudURL
	}
	if chatID != "" {
		rec.CloudChatID = chatID
	}

	// Update cloud verification anchors from live DOM inspection when available, else from observed reply text.
	anchorSource := strings.TrimSpace(in.CloudLastReplyText)
	if anchorSource == "" {
		anchorSource = replyClean
	}
	if in.Inspect != nil && in.Inspect.LastModelTail != "" {
		rec.LastAssistantTail = NormalizeTail(in.Inspect.LastModelTail, WebLLMTailAnchorRunes)
		if in.Inspect.LastModelLen > 0 {
			rec.LastAssistantLen = in.Inspect.LastModelLen
		} else {
			rec.LastAssistantLen = NormalizedRuneLen(anchorSource)
		}
		rec.LastAssistantHash = ContentSHA256(NormalizeCloudText(anchorSource))
		if in.Inspect.ModelCount > 0 {
			rec.CloudSyncedModelCount = in.Inspect.ModelCount
		}
		if in.Inspect.UserCount > 0 {
			rec.CloudSyncedUserCount = in.Inspect.UserCount
		}
		if in.Inspect.TotalChars > 0 {
			rec.CloudSyncedChars = in.Inspect.TotalChars
		}
	} else if anchorSource != "" {
		norm := NormalizeCloudText(anchorSource)
		rec.LastAssistantHash = ContentSHA256(norm)
		rec.LastAssistantTail = NormalizeTail(norm, WebLLMTailAnchorRunes)
		rec.LastAssistantLen = NormalizedRuneLen(norm)
		if in.Recovered {
			rec.CloudSyncedUserCount = 1
			rec.CloudSyncedModelCount = 1
			rec.CloudSyncedChars = NormalizedRuneLen(userClean) + rec.LastAssistantLen
		} else {
			rec.CloudSyncedUserCount++
			rec.CloudSyncedModelCount++
			rec.CloudSyncedChars += NormalizedRuneLen(userClean) + rec.LastAssistantLen
		}
	}

	if in.Inspect != nil && in.Inspect.LastUserTail != "" {
		rec.LastUserTail = NormalizeTail(in.Inspect.LastUserTail, WebLLMTailAnchorRunes)
	}

	if in.Recovered {
		rec.CloudSyncedTurns = 1
		rec.RecoveryCount++
		rec.LastRecoveryAt = now
		rec.LastRecoveryReason = strings.TrimSpace(in.RecoveryReason)
		rec.SyncStatus = WebLLMSyncRecovered
		rec.RecoveryHistory = append(rec.RecoveryHistory, WebLLMRecoveryEvent{
			At:              now,
			Reason:          strings.TrimSpace(in.RecoveryReason),
			Detail:          strings.TrimSpace(in.RecoveryDetail),
			PrevAccountID:   prevAccountID,
			NextAccountID:   rec.AccountID,
			PrevCloudURL:    prevCloudURL,
			NextCloudURL:    rec.CloudURL,
			LoadedMessages:  in.LoadedMessages,
			DroppedMessages: in.DroppedMessages,
		})
		if len(rec.RecoveryHistory) > maxRecoveryAuditEvents {
			rec.RecoveryHistory = rec.RecoveryHistory[len(rec.RecoveryHistory)-maxRecoveryAuditEvents:]
		}
	} else {
		rec.CloudSyncedTurns++
		rec.SyncStatus = WebLLMSyncSynced
	}
	rec.LastVerifiedAt = now

	db.persistLocked(rec, "CommitTurn")
	return buildSummaryFromRecord(rec)
}

// ReconcileInterruptedTurn gently refreshes cloud binding & tail anchors after a turn
// ends with runErr != nil (e.g. abort, timeout, or transient bridge error) while the cloud
// tab is still alive with an updated reply, avoiding a blind cache-destroying rebuild next turn.
func (db *WebLLMDB) ReconcileInterruptedTurn(in WebLLMInterruptedTurnInput) *protocol.DirectLocalDBSummary {
	if db == nil || strings.TrimSpace(in.SessionID) == "" {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	rec, ok := db.records[strings.TrimSpace(in.SessionID)]
	if !ok || rec == nil {
		if in.Inspect == nil && strings.TrimSpace(in.CloudLastReplyText) == "" {
			return nil
		}
		rec = db.getOrCreateLocked(in.SessionID, in.Room, in.Actor, in.CWD, in.Project)
	}
	now := time.Now().UTC().Format(time.RFC3339)

	inspectHealthy := in.Inspect != nil && in.Inspect.Exists && in.Inspect.Alive &&
		!in.Inspect.SignedOut && !in.Inspect.ErrorPage && !in.Inspect.Captcha

	if in.AccountID != "" {
		rec.AccountID = in.AccountID
	}
	if in.HasAuthUser {
		rec.AuthUser = in.AuthUser
		rec.HasAuthUser = true
	}
	cloudURL := strings.TrimSpace(in.CloudURL)
	chatID := strings.TrimSpace(in.CloudChatID)
	if inspectHealthy {
		if in.Inspect.URL != "" {
			cloudURL = in.Inspect.URL
		}
		if in.Inspect.ChatID != "" {
			chatID = in.Inspect.ChatID
		}
		if in.Inspect.ActualAuthUser != nil {
			rec.AuthUser = *in.Inspect.ActualAuthUser
			rec.HasAuthUser = true
		}
	}
	if chatID == "" && cloudURL != "" {
		chatID = ExtractGeminiChatID(cloudURL)
	}
	if cloudURL != "" {
		rec.CloudURL = cloudURL
	}
	if chatID != "" {
		rec.CloudChatID = chatID
	}

	updatedAnchor := false
	replyText := strings.TrimSpace(in.CloudLastReplyText)
	if inspectHealthy && strings.TrimSpace(in.Inspect.LastModelTail) != "" {
		rec.LastAssistantTail = NormalizeTail(in.Inspect.LastModelTail, WebLLMTailAnchorRunes)
		if in.Inspect.LastModelLen > 0 {
			rec.LastAssistantLen = in.Inspect.LastModelLen
		} else if replyText != "" {
			rec.LastAssistantLen = NormalizedRuneLen(replyText)
		} else {
			rec.LastAssistantLen = NormalizedRuneLen(in.Inspect.LastModelTail)
		}
		if replyText != "" {
			rec.LastAssistantHash = ContentSHA256(NormalizeCloudText(replyText))
		} else {
			rec.LastAssistantHash = ContentSHA256(rec.LastAssistantTail)
		}
		if in.Inspect.ModelCount > 0 {
			rec.CloudSyncedModelCount = in.Inspect.ModelCount
		}
		if in.Inspect.UserCount > 0 {
			rec.CloudSyncedUserCount = in.Inspect.UserCount
		}
		if in.Inspect.TotalChars > 0 {
			rec.CloudSyncedChars = in.Inspect.TotalChars
		}
		updatedAnchor = true
	} else if replyText != "" {
		norm := NormalizeCloudText(replyText)
		rec.LastAssistantTail = NormalizeTail(norm, WebLLMTailAnchorRunes)
		rec.LastAssistantHash = ContentSHA256(norm)
		rec.LastAssistantLen = NormalizedRuneLen(norm)
		updatedAnchor = true
	}

	if inspectHealthy && strings.TrimSpace(in.Inspect.LastUserTail) != "" {
		rec.LastUserTail = NormalizeTail(in.Inspect.LastUserTail, WebLLMTailAnchorRunes)
	}
	if !updatedAnchor {
		return buildSummaryFromRecord(rec)
	}
	rec.LastVerifiedAt = now
	if rec.SyncStatus != WebLLMSyncRecovered {
		rec.SyncStatus = WebLLMSyncSynced
	}
	db.persistLocked(rec, "ReconcileInterruptedTurn")
	return buildSummaryFromRecord(rec)
}

func newDBMessage(seq int, role, content, accountID string, synced bool, createdAt string) WebLLMDBMessage {
	return WebLLMDBMessage{
		ID:        fmt.Sprintf("wg-%d-%d", time.Now().UnixNano(), seq),
		Role:      role,
		Content:   content,
		CharCount: len([]rune(content)),
		EstTokens: EstimateTokens(content),
		SHA256:    ContentSHA256(content),
		CreatedAt: createdAt,
		AccountID: strings.TrimSpace(accountID),
		Synced:    synced,
	}
}

// BuildHydrationHistory constructs the Local DB recovery context section for a rebuilt cloud session,
// strictly enforcing maxTotalTokens (default WebLLMAutoCompactThreshold = 400K) by preserving any
// existing compaction summary and as many of the most recent complete turns as fit within budget.
func (db *WebLLMDB) BuildHydrationHistory(
	sessionID string,
	reason string,
	detail string,
	excludeCurrentUserMsg string,
	bootstrapTokens int,
	maxTotalTokens int,
) HydrationHistoryResult {
	rec, ok := db.Get(sessionID)
	if !ok || rec == nil {
		return HydrationHistoryResult{}
	}
	return BuildHydrationHistoryFromRecord(rec, reason, detail, excludeCurrentUserMsg, bootstrapTokens, maxTotalTokens)
}

// BuildHydrationHistoryFromRecord renders a budget-controlled recovery context directly from a record snapshot.
func BuildHydrationHistoryFromRecord(
	rec *WebLLMSessionRecord,
	reason string,
	detail string,
	excludeCurrentUserMsg string,
	bootstrapTokens int,
	maxTotalTokens int,
) HydrationHistoryResult {
	if rec == nil || !rec.HasPriorHistory() {
		return HydrationHistoryResult{}
	}
	if maxTotalTokens <= 0 {
		maxTotalTokens = WebLLMAutoCompactThreshold
	}
	historyBudget := maxTotalTokens - bootstrapTokens - webLLMHydrationMarginTokens
	if historyBudget < 1024 {
		historyBudget = 1024
	}

	// Collect post-compaction candidate messages (excluding system notices and the current in-flight user message).
	startIdx := 0
	if strings.TrimSpace(rec.CompactionSummary) != "" && rec.CompactionBaselineIndex > 0 && rec.CompactionBaselineIndex <= len(rec.Messages) {
		startIdx = rec.CompactionBaselineIndex
	}
	candidates := make([]WebLLMDBMessage, 0, len(rec.Messages)-startIdx)
	for _, m := range rec.Messages[startIdx:] {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		candidates = append(candidates, m)
	}
	curUserTrim := strings.TrimSpace(excludeCurrentUserMsg)
	if curUserTrim != "" && len(candidates) > 0 {
		last := candidates[len(candidates)-1]
		if last.Role == "user" && strings.TrimSpace(last.Content) == curUserTrim {
			candidates = candidates[:len(candidates)-1]
		}
	}

	// Skip old unpaired unsynced failed orphan user messages while preserving paired
	// (user + assistant) turns (including archive restores where both start synced=false).
	if len(candidates) > 0 {
		filtered := make([]WebLLMDBMessage, 0, len(candidates))
		for i := 0; i < len(candidates); i++ {
			m := candidates[i]
			if m.Role == "user" && !m.Synced {
				if i+1 >= len(candidates) || candidates[i+1].Role != "assistant" {
					continue
				}
			}
			filtered = append(filtered, m)
		}
		candidates = filtered
	}

	summary := strings.TrimSpace(rec.CompactionSummary)
	if summary == "" && len(candidates) == 0 {
		return HydrationHistoryResult{}
	}

	remaining := historyBudget
	includesSummary := false
	renderedSummary := ""
	if summary != "" {
		sumToks := EstimateTokens(summary) + 64
		if sumToks > remaining {
			// Cap summary to half the remaining budget (or remaining - 256) so recent turns still have room if possible.
			summaryCap := remaining
			if len(candidates) > 0 && remaining > 2048 {
				summaryCap = remaining / 2
			}
			renderedSummary = truncateToTokenBudget(summary, summaryCap)
			remaining -= EstimateTokens(renderedSummary) + 64
		} else {
			renderedSummary = summary
			remaining -= sumToks
		}
		if remaining < 0 {
			remaining = 0
		}
		includesSummary = true
	}

	// Group candidates into turns so we preserve complete (user + assistant) pairs whenever possible.
	type msgTurn struct {
		msgs   []WebLLMDBMessage
		tokens int
	}
	var turns []msgTurn
	for i := 0; i < len(candidates); {
		if candidates[i].Role == "user" && i+1 < len(candidates) && candidates[i+1].Role == "assistant" {
			tMsgs := []WebLLMDBMessage{candidates[i], candidates[i+1]}
			toks := formatTurnTokenCost(tMsgs)
			turns = append(turns, msgTurn{msgs: tMsgs, tokens: toks})
			i += 2
			continue
		}
		tMsgs := []WebLLMDBMessage{candidates[i]}
		turns = append(turns, msgTurn{msgs: tMsgs, tokens: formatTurnTokenCost(tMsgs)})
		i++
	}

	// Walk newest-to-oldest, selecting complete turns that fit inside remaining budget.
	var selectedRev []msgTurn
	truncated := false
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if t.tokens <= remaining {
			selectedRev = append(selectedRev, t)
			remaining -= t.tokens
		} else {
			truncated = true
			break
		}
	}

	// Edge case: even the single newest turn exceeded remaining budget -> keep a trimmed tail of it.
	if len(selectedRev) == 0 && len(candidates) > 0 && remaining >= 256 {
		newest := candidates[len(candidates)-1]
		newest.Content = truncateToTokenBudget(newest.Content, remaining-64)
		newest.EstTokens = EstimateTokens(newest.Content)
		selectedRev = append(selectedRev, msgTurn{
			msgs:   []WebLLMDBMessage{newest},
			tokens: newest.EstTokens + 32,
		})
		truncated = true
	}

	// Reverse back into strict chronological order.
	selectedMsgs := make([]WebLLMDBMessage, 0, len(candidates))
	for i := len(selectedRev) - 1; i >= 0; i-- {
		selectedMsgs = append(selectedMsgs, selectedRev[i].msgs...)
	}

	dropped := len(candidates) - len(selectedMsgs)
	if dropped < 0 {
		dropped = 0
	}
	if dropped > 0 {
		truncated = true
	}

	var b strings.Builder
	b.WriteString("## WebLLM Local DB Recovery Context\n\n")
	b.WriteString("The browser session was automatically rebuilt due to a slot switch or cloud tab drift/reset. The history below is hydrated from the authoritative local SQLite database; continue seamlessly from this context:\n\n")
	if strings.TrimSpace(reason) != "" {
		fmt.Fprintf(&b, "- Recovery reason: `%s`", strings.TrimSpace(reason))
		if strings.TrimSpace(detail) != "" {
			fmt.Fprintf(&b, " (%s)", strings.TrimSpace(detail))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "- Local history stats: %d total messages, %d loaded", len(candidates), len(selectedMsgs))
	if truncated {
		fmt.Fprintf(&b, " (trimmed to %d-token safety cap, keeping the latest complete turns and omitting %d earlier messages)", maxTotalTokens, dropped)
	}
	b.WriteString("\n\n")

	if includesSummary && renderedSummary != "" {
		b.WriteString("### Compaction Baseline Summary\n\n")
		b.WriteString(renderedSummary)
		b.WriteString("\n\n")
	}

	if len(selectedMsgs) > 0 {
		b.WriteString("### Recovered Local Conversation History (chronological)\n\n")
		for i, m := range selectedMsgs {
			roleLabel := strings.ToUpper(m.Role)
			if m.CreatedAt != "" {
				fmt.Fprintf(&b, "#### [%d] %s (%s)\n\n", i+1, roleLabel, m.CreatedAt)
			} else {
				fmt.Fprintf(&b, "#### [%d] %s\n\n", i+1, roleLabel)
			}
			b.WriteString(strings.TrimSpace(m.Content))
			b.WriteString("\n\n")
		}
	}

	b.WriteString("---\nContinue the task seamlessly using the recovered local context above and answer the latest user message below.\n")

	out := b.String()
	return HydrationHistoryResult{
		Text:            out,
		LoadedMessages:  len(selectedMsgs),
		TotalMessages:   len(candidates),
		DroppedMessages: dropped,
		Truncated:       truncated,
		IncludesSummary: includesSummary,
		EstimatedTokens: EstimateTokens(out),
		BudgetTokens:    historyBudget,
	}
}

func formatTurnTokenCost(msgs []WebLLMDBMessage) int {
	total := 0
	for _, m := range msgs {
		toks := m.EstTokens
		if toks <= 0 {
			toks = EstimateTokens(m.Content)
		}
		total += toks + 24 // markdown heading & timestamp overhead
	}
	return total
}

func truncateToTokenBudget(text string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if EstimateTokens(text) <= maxTokens {
		return text
	}
	runes := []rune(text)
	// Conservative rune estimate: 1.5 runes/token for CJK; binary search exact rune cutoff.
	lo, hi := 0, len(runes)
	suffix := "\n...[truncated to fit 400K recovery budget]"
	suffixToks := EstimateTokens(suffix)
	target := maxTokens - suffixToks
	if target < 16 {
		target = 16
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])) <= target {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo <= 0 {
		return suffix
	}
	return string(runes[:lo]) + suffix
}

// SpliceHydrationIntoBootstrap inserts the Local DB recovery history section into a rendered
// WebLLM bootstrap prompt right BEFORE the final `## Task / User Message` section so the
// rebuilt session sees: [Full Bootstrap SKILL/AGENTS/skill-list] -> [Local DB Recovery Context] -> [Current User Message].
func SpliceHydrationIntoBootstrap(bootstrapPrompt, hydrationSection string) string {
	hydrationSection = strings.TrimSpace(hydrationSection)
	if hydrationSection == "" {
		return bootstrapPrompt
	}
	marker := "\n## Task / User Message\n"
	idx := strings.LastIndex(bootstrapPrompt, marker)
	if idx >= 0 {
		prefix := strings.TrimRight(bootstrapPrompt[:idx], "\n")
		tail := bootstrapPrompt[idx:]
		return prefix + "\n\n---\n\n" + hydrationSection + "\n" + tail
	}
	return strings.TrimRight(bootstrapPrompt, "\n") + "\n\n---\n\n" + hydrationSection + "\n"
}
