package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

// rolloverCompactWebLLM performs proactive rollover compaction on a WebLLM direct session:
//  1. Saves the full retiring thread before changing the browser conversation.
//  2. Requests a continuation summary without tool calls.
//  3. Persists the Markdown summary in the compactions directory.
//  4. Closes the retiring WebLLM Chrome worker slot so the old conversation is NEVER reused.
//  5. Resets the Direct session (Bootstrapped=false) with PendingCompactionSummary so the next turn
//     opens a brand-new WebLLM session with fresh SKILL + AGENTS.md + the compaction summary.
func (s *Server) rolloverCompactWebLLM(ctx context.Context, room, actor, reason string) (protocol.DirectSession, string, string, error) {
	return s.rolloverCompactWebLLMWithMode(ctx, room, actor, reason, false)
}

func (s *Server) rolloverCompactWebLLMWithMode(ctx context.Context, room, actor, reason string, preserveInFlight bool) (protocol.DirectSession, string, string, error) {
	sess, msgs := s.direct.History(room, actor)
	s.enrichDirectSessionFromSeat(&sess)
	if !strings.EqualFold(sess.Backend, protocol.BackendWebLLM) {
		return sess, "", "", fmt.Errorf("COMPACT_UNSUPPORTED_BACKEND: rollover compaction is only for webllm")
	}
	inFlight := preserveInFlight || sess.Running
	summaryMsgs := msgs
	if inFlight && len(summaryMsgs) > 1 && summaryMsgs[len(summaryMsgs)-1].Role == "user" {
		summaryMsgs = summaryMsgs[:len(summaryMsgs)-1]
	}

	slot := nonEmptyStr(sess.WorkerSlot, room+":"+actor)
	if reason == "" {
		reason = fmt.Sprintf("Reached %d / %d tokens (80%%) auto-compaction threshold", sess.EstimatedTokens, state.EffectiveWebLLMContextLimit())
	}

	var summary string
	var summaryErr error
	br := s.resolveAccountExtBridge()
	geminiURL, compactProfileID := s.resolveWebLLMCompactionTarget(room, actor, slot)

	if _, err := s.direct.ArchiveSnapshot(room, actor, sess.RoomTitle, "rollover-compact: "+reason); err != nil {
		return sess, "", "", err
	}
	// Step 2: Ask the retiring session for the continuation summary.
	if sess.Bootstrapped && br != nil && br.Status().Connected {
		// Stop any in-progress generation on the Chrome tab first so the compaction prompt lands cleanly.
		s.stopWebLLMWorker(slot)

		cwd := resolveValidDir(sess.CWD, s.resolveRoomCWD(room))
		if cwd == "" {
			cwd, _ = os.UserHomeDir()
		}
		if ws, err := shellbridge.NewWorkspace(cwd); err == nil {
			compactCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()

			compactPrompt := state.OpenCodeCompactionPrompt
			if prev := strings.TrimSpace(sess.CompactionSummary); prev != "" {
				compactPrompt = compactPrompt + "\n\n[Existing Compaction Summary to Merge & Update — do NOT drop unresolved goals or constraints]\n" + prev
			}
			runner := shellbridge.NewRunner(s.wrapExtForProfile(br, compactProfileID), ws, shellbridge.RoomHooks{})
			res, runErr := runner.Run(compactCtx, shellbridge.RunConfig{
				Slot:               slot,
				Room:               room,
				Actor:              actor,
				Root:               ws.Root,
				Prompt:             compactPrompt,
				GeminiURL:          geminiURL,
				Mode:               "sandbox", // No host shell execution during compaction summary
				Steer:              true,      // Send into the retiring conversation before closing it
				AllowDispatch:      false,
				AllowNaturalFinish: true,
				MaxTurns:           1,
				PollInterval:       getWebLLMPollInterval(),
			})
			if runErr != nil {
				summaryErr = runErr
			} else {
				summary = strings.TrimSpace(res.Summary)
				if summary == "" {
					summary = strings.TrimSpace(res.LastReply)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return sess, "", "", ctx.Err()
	}

	// Filter summaryMsgs to uncompacted messages (seq > CompactedBeforeSeq) so incremental fallback
	// compaction only inspects newly accrued turns since the previous compaction boundary.
	if sess.CompactedBeforeSeq > 0 {
		var deltaMsgs []protocol.DirectMessage
		for _, m := range summaryMsgs {
			if m.Seq > sess.CompactedBeforeSeq {
				deltaMsgs = append(deltaMsgs, m)
			}
		}
		if len(deltaMsgs) > 0 {
			summaryMsgs = deltaMsgs
		}
	}

	// Deterministic local fallback if the retiring WebLLM tab did not respond cleanly.
	if strings.TrimSpace(summary) == "" {
		summary = buildFallbackOpenCodeSummary(sess, summaryMsgs, summaryErr)
	}
	// Preserve a verbatim tail window of the latest 2 turns so fresh sessions never suffer amnesia.
	if tailHandoff := buildRecentTailHandoff(summaryMsgs, 4, 3200); tailHandoff != "" {
		summary = strings.TrimSpace(summary) + "\n\n" + tailHandoff
	}

	// Step 3: Persist the summary in the active data directory.
	summaryPath := saveCompactionSummaryDoc(s.paths.ConfigDir, sess, reason, summary)

	// Step 4: Discard the old WebLLM Chrome session — never reuse the old conversation!
	s.closeWebLLMSlot(s.wrapExtForProfile(br, compactProfileID), slot)
	s.resolveAccountPool().ReleaseWorker(slot)

	// Step 4b: Persist the compaction summary as the new baseline in WebLLM Local DB and clear retired cloud binding.
	if wgDB := s.direct.WebLLMDB(); wgDB != nil {
		wgDB.RecordCompactionBaseline(state.DirectKey(room, actor), room, actor, sess.CWD, nonEmptyStr(sess.RoomTitle, room), summary, reason)
	}

	// Step 5: Reset Direct session to fresh (Bootstrapped=false) with PendingCompactionSummary queued.
	// During pre-send rollover, preserve the newly submitted in-flight user message and keep SeatThinking.
	var nextSess protocol.DirectSession
	if inFlight {
		nextSess, _ = s.direct.ApplyRolloverCompactionPreserveInFlight(room, actor, summary, summaryPath, reason)
	} else {
		nextSess, _ = s.direct.ApplyRolloverCompaction(room, actor, summary, summaryPath, reason)
	}
	s.enrichDirectSessionFromSeat(&nextSess)

	return nextSess, summary, summaryPath, nil
}

func saveCompactionSummaryDoc(dataDir string, sess protocol.DirectSession, reason, summary string) string {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = state.DefaultConfigDir()
	}
	dir := filepath.Join(dataDir, "compactions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	ts := time.Now().UTC().Format("20060102-150405")
	safeRoom := sanitizeCompactFilePart(sess.Room)
	safeActor := sanitizeCompactFilePart(sess.Actor)
	dst := filepath.Join(dir, fmt.Sprintf("%s_%s_%s.md", safeRoom, safeActor, ts))

	var b strings.Builder
	fmt.Fprintf(&b, "# WebLLM Compaction Summary — %s (%s)\n\n", sess.Actor, sess.Room)
	fmt.Fprintf(&b, "- Generated: `%s`\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- Reason: %s\n", reason)
	fmt.Fprintf(&b, "- Retiring Session Tokens: `%d / %d` (`%d` turns)\n", sess.EstimatedTokens, state.EffectiveWebLLMContextLimit(), sess.Turns)
	if sess.CWD != "" {
		fmt.Fprintf(&b, "- Working Directory: `%s`\n", sess.CWD)
	}
	b.WriteString("\n---\n\n")
	b.WriteString(strings.TrimSpace(summary))
	b.WriteString("\n")

	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return ""
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	return dst
}

func sanitizeCompactFilePart(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "session"
	}
	if len(out) > 48 {
		return out[:48]
	}
	return out
}

func buildRecentTailHandoff(msgs []protocol.DirectMessage, maxMsgs, maxChars int) string {
	var recent []protocol.DirectMessage
	for i := len(msgs) - 1; i >= 0 && len(recent) < maxMsgs; i-- {
		m := msgs[i]
		if m.Retracted || (m.Role != "user" && m.Role != "assistant") || strings.TrimSpace(m.Content) == "" {
			continue
		}
		recent = append(recent, m)
	}
	if len(recent) == 0 {
		return ""
	}
	// Reverse to chronological order.
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	var b strings.Builder
	b.WriteString("## Recent Verbatim Turns (Preserved Window)\n")
	for _, m := range recent {
		body := strings.TrimSpace(m.Content)
		if len(body) > 900 {
			body = body[:900] + "\n...[truncated]"
		}
		line := fmt.Sprintf("- **%s**: %s\n", m.Role, body)
		if b.Len()+len(line) > maxChars {
			break
		}
		b.WriteString(line)
	}
	return strings.TrimSpace(b.String())
}

func buildFallbackOpenCodeSummary(sess protocol.DirectSession, msgs []protocol.DirectMessage, cause error) string {
	llmMsgs := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Retracted || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		content := strings.TrimSpace(m.Content)
		for _, st := range m.Steps {
			if st.Command != "" {
				content += "\n[step " + st.Op + "] " + st.Command
			}
			if st.Error != "" {
				content += "\n[error] " + st.Error
			}
		}
		if content != "" {
			llmMsgs = append(llmMsgs, llm.Message{Role: m.Role, Content: content})
		}
	}
	base := shellbridge.BuildDeterministicStructuredSummary(sess.CompactionSummary, llmMsgs, sess.CWD)
	if cause != nil {
		base = fmt.Sprintf("> Note: LLM summarization fell back to structured local extraction (%s).\n\n%s", cause.Error(), base)
	}
	return strings.TrimSpace(base)
}

// compactProviderSession performs compliant incremental structured compaction for an outbound
// LLM Provider session: archives lossless snapshot, keeps recent turns verbatim (within token budget),
// summarizes only older uncompacted turns via the active provider, and advances CompactedBeforeSeq
// without deleting historical messages from SQLite or UI.
func (s *Server) compactProviderSession(ctx context.Context, room, actor, reason string) (protocol.DirectSession, int, string, error) {
	sess, msgs := s.direct.History(room, actor)
	providerID, isProv := parseProviderBackend(sess.Backend)
	if !isProv {
		return sess, 0, "", fmt.Errorf("COMPACT_UNSUPPORTED_BACKEND: not a provider session")
	}
	provider, providerCfg, err := s.llmStore.Resolve(providerID)
	if err != nil {
		return sess, 0, "", err
	}
	model := nonEmptyStr(sess.Model, providerCfg.DefaultModel)
	budget := shellbridge.ComputeCompactionBudget(provider.ContextWindow(model))
	s.direct.SetContextWindow(room, actor, budget.ContextWindow)

	// Collect uncompacted conversation messages (seq > CompactedBeforeSeq).
	type seqMsg struct {
		seq int
		msg llm.Message
	}
	var uncompacted []seqMsg
	for _, m := range msgs {
		if m.Retracted || m.Seq <= sess.CompactedBeforeSeq {
			continue
		}
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Content)
		if txt == "" {
			continue
		}
		uncompacted = append(uncompacted, seqMsg{
			seq: m.Seq,
			msg: llm.Message{Role: m.Role, Content: txt},
		})
	}
	if len(uncompacted) <= 2 {
		return sess, 0, "", nil
	}

	llmSlice := make([]llm.Message, len(uncompacted))
	for i := range uncompacted {
		llmSlice[i] = uncompacted[i].msg
	}
	older, recent := shellbridge.SplitMessagesForCompaction(llmSlice, budget.KeepRecentTokens)
	if len(older) == 0 {
		// Manual /compact on shorter threads: compact all except the latest 2 messages (1 user+assistant pair).
		keep := 2
		if len(llmSlice) <= keep {
			return sess, 0, "", nil
		}
		older = llmSlice[:len(llmSlice)-keep]
		recent = llmSlice[len(llmSlice)-keep:]
	}
	_ = recent
	compactedBeforeSeq := uncompacted[len(older)-1].seq

	if reason == "" {
		reason = fmt.Sprintf("Model-aware compaction (%d / %d tokens, keep-recent budget %d)",
			sess.EstimatedTokens, budget.ContextWindow, budget.KeepRecentTokens)
	}
	if _, err := s.direct.ArchiveSnapshot(room, actor, sess.RoomTitle, "structured-compact: "+reason); err != nil {
		return sess, 0, "", err
	}
	compactCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	summary, _ := shellbridge.SummarizeForCompaction(compactCtx, provider, model, sess.CompactionSummary, older, sess.CWD)
	if ctx.Err() != nil {
		return sess, 0, "", ctx.Err()
	}
	summaryPath := saveCompactionSummaryDoc(s.paths.ConfigDir, sess, reason, summary)
	nextSess, _ := s.direct.ApplyStructuredCompaction(room, actor, summary, compactedBeforeSeq, summaryPath, reason)
	return nextSess, len(older), summaryPath, nil
}

// resolveWebLLMCompactionURL determines the exact /u/<authUser> Gemini URL for the retiring
// session during rollover compaction so it never falls back to a hardcoded /u/1/ URL after
// ReleaseWorker clears active slotBindings.
func (s *Server) resolveWebLLMCompactionURL(room, actor, slot string) string {
	u, _ := s.resolveWebLLMCompactionTarget(room, actor, slot)
	return u
}

func (s *Server) resolveWebLLMCompactionTarget(room, actor, slot string) (string, string) {
	if envURL := strings.TrimSpace(os.Getenv("WLA_TARGET_URL")); envURL != "" {
		return envURL, ""
	}
	pool := s.resolveAccountPool()
	if bound, ok := pool.AccountForSlot(slot); ok {
		return protocol.GeminiURLForAuthUser(bound.AuthUser), bound.ProfileID
	}
	if s.direct != nil {
		if wgDB := s.direct.WebLLMDB(); wgDB != nil {
			if rec, ok := wgDB.Get(state.DirectKey(room, actor)); ok && rec != nil {
				profID := ""
				if strings.TrimSpace(rec.AccountID) != "" {
					if acct, ok := pool.Get(rec.AccountID); ok {
						profID = acct.ProfileID
					}
				}
				if rec.HasAuthUser {
					return protocol.GeminiURLForAuthUser(rec.AuthUser), profID
				}
				if u, ok := state.ExtractGeminiAuthUser(rec.CloudURL); ok {
					return protocol.GeminiURLForAuthUser(u), profID
				}
				if strings.TrimSpace(rec.AccountID) != "" {
					if acct, ok := pool.Get(rec.AccountID); ok {
						return protocol.GeminiURLForAuthUser(acct.AuthUser), acct.ProfileID
					}
				}
				if strings.TrimSpace(rec.CloudURL) != "" {
					return strings.TrimSpace(rec.CloudURL), profID
				}
			}
		}
	}
	if activeID := strings.TrimSpace(pool.Policy().ActiveAccountID); activeID != "" {
		if acct, ok := pool.Get(activeID); ok {
			return protocol.GeminiURLForAuthUser(acct.AuthUser), acct.ProfileID
		}
	}
	return defaultWebLLMURL, ""
}

// appendCompactionSummaryToBootstrap splices the OpenCode continuation summary into the fresh session's
// bootstrap prompt AFTER all fresh SKILL / AGENTS.md / skill-list sections and BEFORE `## Task / User Message`
// so instructions remain intact and the current user message stays at the end.
func appendCompactionSummaryToBootstrap(bootstrapPrompt, summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return bootstrapPrompt
	}
	var section strings.Builder
	section.WriteString("## Previous Session Compaction Summary (Fresh Session Continuation)\n")
	section.WriteString("This is a brand-new WebLLM session started after proactive context compaction (to protect your SKILL and AGENTS.md instructions above from server-side truncation). Continue seamlessly from the structured handoff below:\n\n")
	section.WriteString(summary)
	return state.SpliceHydrationIntoBootstrap(bootstrapPrompt, section.String())
}
