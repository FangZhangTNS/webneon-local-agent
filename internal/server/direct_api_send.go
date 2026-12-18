package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

func (s *Server) handleDirectSend(w http.ResponseWriter, r *http.Request) {
	var req protocol.DirectSendRequest
	if !readPost(w, r, &req, 2<<20) {
		return
	}
	room := protocol.NormalizeTaskID(req.Room)
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "web-gemini"
	}
	if req.Ephemeral {
		seq := ephemeralActorSeq.Add(1)
		actor = fmt.Sprintf("%s-eph-%d-%d", actor, time.Now().UnixMilli()%1000000, seq)
		req.NewSession = true
	}
	text := strings.TrimSpace(req.Message)
	if text == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "message is required")
		return
	}
	if busy, _ := s.activeRunInfo(room, actor); busy {
		writeStateError(w, protocol.ErrTurnInProgress(""))
		return
	}

	sess, exists := s.direct.PeekSession(room, actor)
	persistedCWD := strings.TrimSpace(sess.CWD)

	backendID := strings.TrimSpace(req.Backend)
	if backendID == "" {
		backendID = strings.TrimSpace(sess.Backend)
	}
	if backendID == "" {
		backendID = protocol.BackendWebLLM
	}
	if _, native := parseProviderBackend(backendID); !native {
		if err := shellbridge.ValidateUploadNames(req.Attachments, req.TranscodeAudio); err != nil {
			writeErr(w, http.StatusBadRequest, "UPLOAD_DUPLICATE", err.Error())
			return
		}
	}

	dir := strings.TrimSpace(req.CWD)
	if dir != "" && !filepath.IsAbs(dir) && filepath.IsAbs(req.CallerCWD) {
		dir = filepath.Join(req.CallerCWD, dir)
	}
	explicitCWD := resolveValidDir(dir)
	if dir != "" && explicitCWD == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_CWD", "working directory is unavailable")
		return
	}
	validPersistedCWD := resolveValidDir(persistedCWD)
	project, _, lookupErr := s.projects.Lookup(room)
	if lookupErr != nil {
		writeStateError(w, lookupErr)
		return
	}
	projCWD := resolveValidDir(project.Path)
	homeDir, _ := os.UserHomeDir()
	workDir, _ := os.Getwd()
	cwd := resolveValidDir(explicitCWD, validPersistedCWD, projCWD, req.CallerCWD, homeDir, workDir, os.TempDir())
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" && (!exists || req.NewSession) {
		mode = project.DefaultMode
	}
	if mode == "" {
		mode = sess.Mode
	}
	if mode == "" {
		mode = "ssh"
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = sess.Title
	}
	if title == "" {
		title = "WebNeon"
	}

	cfgCWD := explicitCWD
	if cfgCWD == "" && validPersistedCWD == "" {
		cfgCWD = cwd
	}

	baseCtx := s.httpCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, cancelRun := context.WithCancel(baseCtx)
	if req.NewSession && s.approvals != nil {
		s.approvals.ClearSession(state.DirectKey(room, actor))
	}
	// Atomically guard Reset/Configure + BeginTurn under DirectChatManager's mutex so concurrent
	// /api/direct/send calls can never clobber an active turn's config or wipe a running session.
	sess, userMsg, turnGen, slotToClose, err := s.direct.PrepareAndBeginTurn(room, actor, state.DirectTurnPrepareOptions{
		NewSession:  req.NewSession,
		Backend:     backendID,
		Title:       title,
		CWD:         cfgCWD,
		FallbackCWD: cwd,
		Mode:        mode,
		Model:       req.Model,
		UserText:    text,
		Attachments: req.Attachments,
		ReplyTo:     req.ReplyTo,
		Cancel:      cancelRun,
	})
	if err != nil {
		cancelRun()
		if de, ok := protocol.AsDomainError(err); ok {
			writeStateError(w, de)
			return
		}
		writeStateError(w, protocol.ErrTurnInProgress(strings.TrimSpace(strings.TrimPrefix(err.Error(), "TURN_IN_PROGRESS:"))))
		return
	}
	if slotToClose != "" {
		s.closeWebLLMSlot(s.resolveAccountExtBridge(), slotToClose)
	}
	if userMsg.ReplyTo != nil {
		refCopy := *userMsg.ReplyTo
		req.ReplyTo = &refCopy
	}

	fastFailWebLLM := false
	if _, isProvider := parseProviderBackend(backendID); !isProvider {
		br := s.resolveAccountExtBridge()
		fastFailWebLLM = br == nil || !br.Status().Connected
	}

	type directTurnOutcome struct {
		msg  protocol.DirectMessage
		sess protocol.DirectSession
	}
	doneCh := make(chan directTurnOutcome, 1)
	turnStart := time.Now()
	s.turnWG.Add(1)
	go func() {
		defer s.turnWG.Done()
		defer cancelRun()
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("direct turn goroutine panic recovered",
					"room", room,
					"actor", actor,
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				errMsg := s.finishDirectWebLLMError(room, actor, turnGen, req, turnStart, "", nil, "", sess.Bootstrapped, nil, false, sess.CWD, false, fmt.Errorf("INTERNAL_PANIC: %v", rec))
				latestSnap, _ := s.direct.History(room, actor)
				if req.Ephemeral {
					_, _ = s.archiveDirectSessionWithOpts(room, actor, "ephemeral auto-archive", false)
				}
				select {
				case doneCh <- directTurnOutcome{msg: errMsg, sess: latestSnap}:
				default:
				}
			}
		}()
		assistantMsg := s.executeDirectTurn(runCtx, sess, turnGen, userMsg.ID, text, req)
		latestSnap, _ := s.direct.History(room, actor)
		if req.Ephemeral {
			_, _ = s.archiveDirectSessionWithOpts(room, actor, "ephemeral auto-archive", false)
		}
		doneCh <- directTurnOutcome{msg: assistantMsg, sess: latestSnap}
	}()

	if req.Wait || fastFailWebLLM {
		select {
		case out := <-doneCh:
			msg := out.msg
			latestSess := out.sess
			latestSess.Running = false
			s.enrichDirectSessionFromSeat(&latestSess)
			if strings.TrimSpace(msg.Error) != "" {
				msg.Error = formatFriendlyDirectError(msg.Error)
			}
			writeOK(w, protocol.DirectSendResponse{
				Session:   latestSess,
				UserMsg:   userMsg,
				Assistant: &msg,
				Aborted:   msg.Aborted,
				Error:     msg.Error,
			})
			return
		case <-r.Context().Done():
			cancelRun()
			s.stopWebLLMWorker(nonEmptyStr(sess.WorkerSlot, room+":"+actor))
			s.cancelWGRunKey(room, actor)
			writeErr(w, http.StatusRequestTimeout, "REQUEST_CANCELED", "client closed request")
			return
		}
	}

	select {
	case out := <-doneCh:
		msg := out.msg
		latestSess := out.sess
		latestSess.Running = false
		s.enrichDirectSessionFromSeat(&latestSess)
		if strings.TrimSpace(msg.Error) != "" {
			msg.Error = formatFriendlyDirectError(msg.Error)
		}
		writeOK(w, protocol.DirectSendResponse{
			Session:   latestSess,
			UserMsg:   userMsg,
			Assistant: &msg,
			Aborted:   msg.Aborted,
			Error:     msg.Error,
		})
		return
	default:
	}

	latestSess, _ := s.direct.History(room, actor)
	s.enrichDirectSessionFromSeat(&latestSess)
	writeOK(w, protocol.DirectSendResponse{
		Session: latestSess,
		UserMsg: userMsg,
	})
}

func (s *Server) executeDirectTurn(ctx context.Context, sess protocol.DirectSession, turnGen uint64, userMsgID, userText string, req protocol.DirectSendRequest) protocol.DirectMessage {
	start := time.Now()
	outgoing := userText
	if ref := state.SanitizeMessageReplyRef(req.ReplyTo); ref != nil && (ref.Actor != "" || ref.Excerpt != "") {
		refActor := ref.Actor
		if refActor == "" {
			refActor = "message"
		}
		if ref.Excerpt != "" {
			outgoing = fmt.Sprintf("[Quoted %s: %s]\n\n%s", refActor, ref.Excerpt, outgoing)
		} else {
			outgoing = fmt.Sprintf("[Quoted %s]\n\n%s", refActor, outgoing)
		}
	}
	hasRenameNotice := false
	if notice := s.direct.PeekRenameNotice(sess.Room, sess.Actor); notice != "" {
		outgoing = notice + "\n\n" + outgoing
		hasRenameNotice = true
	}
	if _, isProvider := parseProviderBackend(sess.Backend); isProvider {
		return s.executeDirectProvider(ctx, sess, turnGen, userMsgID, outgoing, hasRenameNotice, req, start)
	}
	return s.executeDirectWebLLM(ctx, sess, turnGen, userMsgID, outgoing, hasRenameNotice, req, start)
}

// directWebLLMTurnCtx carries prepared execution state across the stages of a
// single Direct Chat WebLLM turn.
type directWebLLMTurnCtx struct {
	room              string
	actor             string
	slot              string
	ws                *shellbridge.Workspace
	mode              string
	shellSess         *shellbridge.ShellSession
	wgDB              *state.WebLLMDB
	sessionKey        string
	projectName       string
	rawUserContent    string
	preRec            *state.WebLLMSessionRecord
	sel               webLLMAccountSelection
	pendingCompaction string
	clean             bool
	withAgents        *bool
	steer             bool
	rebuilding        bool
	rebuildReason     string
	rebuildDetail     string
	bootstrapPrompt   string
	injectedSources   []string
	hydrationRes      state.HydrationHistoryResult
	collectedSteps    []protocol.DirectStep
	workerID          string
}

func (s *Server) finishDirectWebLLMError(
	room, actor string,
	turnGen uint64,
	req protocol.DirectSendRequest,
	start time.Time,
	content string,
	steps []protocol.DirectStep,
	convID string,
	bootstrapped bool,
	sources []string,
	clearRename bool,
	newCWD string,
	aborted bool,
	turnErr error,
) protocol.DirectMessage {
	cleanErr := formatFriendlyDirectErrorFromErr(turnErr)
	_, msg := s.direct.FinishTurn(room, actor, turnGen, content, steps, convID, bootstrapped, sources, clearRename, newCWD, time.Since(start).Milliseconds(), aborted, cleanErr)
	return msg
}

func (s *Server) prepareDirectWebLLMContext(
	ctx context.Context,
	orch *TurnOrchestrator,
	br accountExtBridge,
	sess protocol.DirectSession,
	userMsgID, userText string,
	req protocol.DirectSendRequest,
) (*directWebLLMTurnCtx, protocol.DirectSession, error) {
	room, actor := sess.Room, sess.Actor
	wsRoot := resolveValidDir(sess.CWD, s.resolveRoomCWD(room), req.CallerCWD)
	if wsRoot == "" {
		homeDir, _ := os.UserHomeDir()
		workDir, _ := os.Getwd()
		wsRoot = resolveValidDir(homeDir, workDir, os.TempDir())
	}
	ws, err := shellbridge.NewWorkspace(wsRoot)
	if err != nil {
		return nil, sess, fmt.Errorf("INVALID_CWD: %w", err)
	}
	ws.Checkpoint = shellbridge.NewTurnCheckpoint(state.DirectKey(room, actor), room, actor, ws.Root, userText)

	mode := sess.Mode
	if mode == "" {
		mode = "ssh"
	}
	var shellSess *shellbridge.ShellSession
	if mode == "ssh" {
		if sh, shErr := s.direct.EnsureShell(room, actor, ws.Root); shErr == nil {
			shellSess = sh
		} else {
			mode = "sandbox"
		}
	}

	// Proactive pre-turn compaction guard: if WebLLM already reached 80% of 500K (400K tokens),
	// stop the retiring session, generate OpenCode compaction summary, close old window, and roll over to a brand-new session
	// BEFORE delivering this turn so SKILL & AGENTS.md are freshly injected and never lost to dynamic compression.
	if sess.Bootstrapped && s.direct.ShouldAutoCompact(room, actor) {
		rolled, _, _, rollErr := s.rolloverCompactWebLLMWithMode(ctx, room, actor, "Pre-send auto-compaction at 400K (80% of 500K) threshold", true)
		if rollErr != nil {
			return nil, sess, rollErr
		}
		sess = rolled
	}

	// Load Local DB baseline BEFORE selecting an account so bootstrapped conversations keep
	// sticky account affinity across turns (preventing round_robin/least_busy from rotating
	// accounts after ReleaseWorker and destroying server-side prefix cache).
	wgDB := s.direct.WebLLMDB()
	sessionKey := state.DirectKey(room, actor)
	projectName := nonEmptyStr(sess.RoomTitle, room)
	rawUserContent := strings.TrimSpace(req.Message)
	if rawUserContent == "" {
		rawUserContent = strings.TrimSpace(userText)
	}
	var preRec *state.WebLLMSessionRecord
	if wgDB != nil {
		preRec, _ = wgDB.Get(sessionKey)
		// Upgrade path: if a legacy bootstrapped thread predates Local DB, seed prior messages once.
		if preRec == nil && sess.Bootstrapped {
			_, existingMsgs := s.direct.History(room, actor)
			if len(existingMsgs) > 1 {
				priorMsgs := existingMsgs[:len(existingMsgs)-1]
				wgDB.ImportFromDirectMessages(sess, priorMsgs)
				preRec, _ = wgDB.Get(sessionKey)
			}
		}
	}

	slot := nonEmptyStr(sess.WorkerSlot, room+":"+actor)
	sel, selErr := orch.SelectStickyAccountWithPreference(slot, preRec, sess.Bootstrapped, req.AccountID)
	if selErr != nil {
		return nil, sess, selErr
	}

	if wgDB != nil {
		wgDB.AppendPendingUserMessageWithAccount(sessionKey, room, actor, ws.Root, projectName, rawUserContent, sel.AccountID, sel.AuthUser, sel.HasAuthUser, userMsgID)
	}

	tc := &directWebLLMTurnCtx{
		room:              room,
		actor:             actor,
		slot:              slot,
		ws:                ws,
		mode:              mode,
		shellSess:         shellSess,
		wgDB:              wgDB,
		sessionKey:        sessionKey,
		projectName:       projectName,
		rawUserContent:    rawUserContent,
		preRec:            preRec,
		sel:               sel,
		pendingCompaction: s.direct.PeekCompactionSummary(room, actor),
		clean:             req.Clean || mode == "sandbox",
		withAgents:        req.WithAgents,
	}

	scopedBR := s.wrapExtForProfile(br, sel.ProfileID)
	driftRes, driftStep := orch.VerifyCloudDrift(ctx, scopedBR, wgDB, sessionKey, slot, ws.Root, preRec, sel, sess.Bootstrapped, tc.pendingCompaction)
	tc.steer = driftRes.Steer
	tc.rebuilding = driftRes.Rebuilding
	tc.rebuildReason = driftRes.RebuildReason
	tc.rebuildDetail = driftRes.RebuildDetail
	if driftStep != nil {
		tc.collectedSteps = append(tc.collectedSteps, *driftStep)
		s.direct.EmitStep(room, actor, *driftStep)
	}
	if !tc.steer {
		s.buildDirectWebLLMBootstrap(ctx, tc, br, sess, userText)
	}
	return tc, sess, nil
}

func (s *Server) buildDirectWebLLMBootstrap(
	ctx context.Context,
	tc *directWebLLMTurnCtx,
	br accountExtBridge,
	sess protocol.DirectSession,
	userText string,
) {
	options := state.ContextInjectOptions{
		WithAgents: tc.withAgents, DataDir: s.paths.ConfigDir, Room: tc.room, Actor: tc.actor,
		Title: sess.Title, Backend: protocol.BackendWebLLM, BridgeMode: tc.mode,
	}
	if tc.ws != nil {
		options.WorkspaceDir, options.CWD = tc.ws.Root, tc.ws.Root
	}
	if tc.clean {
		injected := state.BuildIsolatedPrompt(options, userText)
		tc.bootstrapPrompt, tc.injectedSources = injected.Text, injected.Sources
		if tc.rebuilding && tc.wgDB != nil {
			baseToks := state.EstimateTokens(tc.bootstrapPrompt)
			tc.hydrationRes = tc.wgDB.BuildHydrationHistory(tc.sessionKey, tc.rebuildReason, tc.rebuildDetail, tc.rawUserContent, baseToks, state.EffectiveWebLLMAutoCompactThreshold())
			if tc.hydrationRes.Text != "" {
				tc.bootstrapPrompt = tc.hydrationRes.Text + "\n\n" + tc.bootstrapPrompt
				tc.injectedSources = append(tc.injectedSources, fmt.Sprintf("webllm-local-db (%s, %d/%d msgs)", tc.rebuildReason, tc.hydrationRes.LoadedMessages, tc.hydrationRes.TotalMessages))
			}
		} else if tc.pendingCompaction != "" {
			tc.bootstrapPrompt = appendCompactionSummaryToBootstrap(tc.bootstrapPrompt, tc.pendingCompaction)
			tc.injectedSources = append(tc.injectedSources, "compaction-summary (OpenCode)")
		}
		s.direct.RecordBootstrapChars(tc.room, tc.actor, tc.bootstrapPrompt, userText)
		return
	}
	options.MCPTools = s.discoverWebLLMMCPToolSummaries(ctx, tc.ws.Root)
	injected := state.BuildWebLLMBootstrapContext(options, userText)
	tc.bootstrapPrompt = injected.Text
	tc.injectedSources = injected.Sources
	if tc.rebuilding && tc.wgDB != nil {
		baseToks := state.EstimateTokens(tc.bootstrapPrompt)
		tc.hydrationRes = tc.wgDB.BuildHydrationHistory(tc.sessionKey, tc.rebuildReason, tc.rebuildDetail, tc.rawUserContent, baseToks, state.EffectiveWebLLMAutoCompactThreshold())
		if tc.hydrationRes.Text != "" {
			tc.bootstrapPrompt = state.SpliceHydrationIntoBootstrap(tc.bootstrapPrompt, tc.hydrationRes.Text)
			tc.injectedSources = append(tc.injectedSources, fmt.Sprintf("webllm-local-db (%s, %d/%d msgs)", tc.rebuildReason, tc.hydrationRes.LoadedMessages, tc.hydrationRes.TotalMessages))
		}
	} else if tc.pendingCompaction != "" {
		tc.bootstrapPrompt = appendCompactionSummaryToBootstrap(tc.bootstrapPrompt, tc.pendingCompaction)
		tc.injectedSources = append(tc.injectedSources, "compaction-summary (OpenCode)")
	}
	s.direct.RecordBootstrapChars(tc.room, tc.actor, tc.bootstrapPrompt, userText)
}

func (s *Server) runDirectWebLLMTurn(
	ctx context.Context,
	orch *TurnOrchestrator,
	br *bridgeWorker,
	tc *directWebLLMTurnCtx,
	sess protocol.DirectSession,
	userText string,
	req protocol.DirectSendRequest,
) (shellbridge.RunResult, error) {
	logLine := func(_ string, line string) {
		if strings.HasPrefix(line, "step: ") {
			s.direct.EmitDelta(tc.room, tc.actor, strings.TrimPrefix(line, "step: "))
		}
	}

	// Run plugin beforeTurn lifecycle hooks (may append extra context or block unsafe turns).
	hookRes := state.RunPluginHooks(ctx, s.paths.ConfigDir, tc.ws.Root, "beforeTurn", map[string]any{
		"room":   tc.room,
		"actor":  tc.actor,
		"prompt": userText,
		"mode":   tc.mode,
		"cwd":    tc.ws.Root,
	})
	if hookRes.Blocked {
		return shellbridge.RunResult{}, protocol.NewDomainError("PLUGIN_HOOK_BLOCKED", http.StatusForbidden, false, protocol.AccountActionNone, hookRes.Reason, nil)
	}
	if hookRes.AppendContext != "" {
		userText = userText + "\n\n[Plugin Context]\n" + hookRes.AppendContext
	}

	// Compute remaining token budget before proactive auto-compaction so Runner dynamically tightens
	// @@RESULT sizes during long multi-step @@SH loops instead of overflowing the WebGemini window.
	compactThreshold := sess.AutoCompactThreshold
	if compactThreshold <= 0 {
		compactThreshold = state.EffectiveWebLLMAutoCompactThreshold()
	}
	remainingBudget := compactThreshold - sess.EstimatedTokens
	if remainingBudget < 16384 {
		remainingBudget = 16384
	}

	var res shellbridge.RunResult
	runErr := orch.RunWithNotNeonFailover(br, tc.slot, &tc.sel, tc.preRec,
		func(_ int, cur webLLMAccountSelection) error {
			runner := shellbridge.NewRunner(br, tc.ws, s.buildWGRunHooks(tc.ws.Root, logLine, tc.withAgents))
			var err error
			res, err = runner.Run(ctx, shellbridge.RunConfig{
				OnOperation:         s.workers.trackOperations(tc.workerID, nil),
				Slot:                tc.slot,
				Room:                tc.room,
				Actor:               tc.actor,
				Root:                tc.ws.Root,
				Prompt:              userText,
				BootstrapPrompt:     tc.bootstrapPrompt,
				Attachments:         req.Attachments,
				GeminiURL:           cur.GeminiURL,
				ProfileID:           cur.ProfileID,
				Mode:                tc.mode,
				Steer:               tc.steer,
				AllowDispatch:       true,
				AllowNaturalFinish:  true,
				MaxTurns:            req.MaxTurns,
				StepTimeout:         time.Duration(req.StepTimeoutSec) * time.Second,
				IdleTimeout:         time.Duration(req.IdleTimeoutSec) * time.Second,
				RestrictRoot:        req.RestrictRoot,
				TranscodeAudio:      strings.TrimSpace(req.TranscodeAudio),
				PollInterval:        getWebLLMPollInterval(),
				Shell:               tc.shellSess,
				ContextBudgetTokens: remainingBudget,
				OnDelta: func(text string) {
					s.direct.EmitDelta(tc.room, tc.actor, text)
				},
				OnPhase: func(turn int, phase, detail string) {
					s.workers.UpdatePhase(tc.workerID, turn, phase, detail)
				},
				OnStep: func(st shellbridge.BridgeStepEvent) {
					if st.Kind == "reply" {
						return
					}
					ds := protocol.DirectStep{
						Status:    st.Status,
						Kind:      st.Kind,
						Op:        st.Op,
						Command:   st.Command,
						CWD:       st.CWD,
						ExitCode:  st.ExitCode,
						ElapsedMs: st.ElapsedMs,
						OK:        st.OK,
						Output:    st.Output,
						Error:     st.Error,
						Timestamp: time.Now().UTC().Format(time.RFC3339),
					}
					tc.collectedSteps = append(tc.collectedSteps, ds)
					s.workers.RecordStep(tc.workerID, formatStepLogSummary(ds))
					s.direct.EmitStep(tc.room, tc.actor, ds)
				},
			})
			return err
		},
		func(prevAcctID string, nextAcct protocol.WebLLMAccount, needRebuild bool, detail string) {
			tc.steer = false
			if needRebuild {
				tc.rebuilding = true
				tc.rebuildReason = state.DriftAccountSwitched
				tc.rebuildDetail = detail
			}
			s.buildDirectWebLLMBootstrap(ctx, tc, br, sess, userText)
			noticeStep := protocol.DirectStep{
				Kind:      "notice",
				Op:        "account.failover",
				Command:   "NOT_NEON_TASK_MODE",
				CWD:       tc.ws.Root,
				OK:        true,
				Output:    fmt.Sprintf("Slot %s is not in Task mode (Neon); switched to %s (u/%d) for retry.", prevAcctID, nonEmptyStr(nextAcct.Label, nextAcct.ID), nextAcct.AuthUser),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			}
			tc.collectedSteps = append(tc.collectedSteps, noticeStep)
			s.direct.EmitStep(tc.room, tc.actor, noticeStep)
		},
	)
	s.reportWebLLMAccountOutcome(tc.slot, tc.sel.AccountID, runErr)
	_ = state.RunPluginHooks(ctx, s.paths.ConfigDir, tc.ws.Root, "afterTurn", map[string]any{
		"room":      tc.room,
		"actor":     tc.actor,
		"cwd":       tc.ws.Root,
		"turns":     res.Turns,
		"ops":       res.OpsExecuted,
		"hasError":  runErr != nil,
		"replyTail": truncatePreviewText(res.LastReply, 400),
	})
	return res, runErr
}

func (s *Server) finalizeDirectWebLLMTurn(
	ctx context.Context,
	orch *TurnOrchestrator,
	br accountExtBridge,
	tc *directWebLLMTurnCtx,
	sess protocol.DirectSession,
	turnGen uint64,
	userMsgID string,
	hasRenameNotice bool,
	req protocol.DirectSendRequest,
	start time.Time,
	res shellbridge.RunResult,
	runErr error,
	clearCancel func(),
) protocol.DirectMessage {
	if runErr != nil {
		aborted := ctx.Err() != nil
		delivered := sess.Bootstrapped && !tc.rebuilding
		if strings.TrimSpace(res.LastReply) != "" || strings.TrimSpace(res.ConvID) != "" {
			delivered = true
		}
		if delivered && tc.wgDB != nil && !retainWorker(runErr) {
			orch.ReconcileInterruptedTurn(br, tc.wgDB, tc.sessionKey, tc.room, tc.actor, nonEmptyStr(res.CWD, tc.ws.Root), tc.projectName, tc.slot, tc.sel, res.ConvID, res.LastReply)
		}
		if delivered && tc.pendingCompaction != "" {
			s.direct.ClearCompactionSummary(tc.room, tc.actor)
		}
		clearCancel()
		// Even on aborted/failed turns, save any partial @@SH / workspace edits so /rollback works cleanly.
		cpID := ""
		if tc.ws != nil && tc.ws.Checkpoint != nil && tc.ws.Checkpoint.HasChanges() && s.checkpoints != nil {
			if s.checkpoints.Save(tc.ws.Checkpoint) == nil {
				cpID = tc.ws.Checkpoint.ID
			}
		}
		errMsg := s.finishDirectWebLLMError(tc.room, tc.actor, turnGen, req, start, res.Summary, tc.collectedSteps, res.ConvID, delivered, tc.injectedSources, hasRenameNotice && delivered, res.CWD, aborted, runErr)
		if cpID != "" && errMsg.ID != "" {
			s.direct.AttachMessageMeta(tc.room, tc.actor, errMsg.ID, cpID, "", 0, 0)
			errMsg.CheckpointID = cpID
		}
		return errMsg
	}

	if tc.pendingCompaction != "" {
		s.direct.ClearCompactionSummary(tc.room, tc.actor)
	}
	reply := strings.TrimSpace(res.Summary)
	if reply == "" {
		reply = strings.TrimSpace(res.LastReply)
	}
	if reply == "" {
		clearCancel()
		return s.finishDirectWebLLMError(tc.room, tc.actor, turnGen, req, start, "", tc.collectedSteps, res.ConvID, sess.Bootstrapped, tc.injectedSources, false, nonEmptyStr(res.CWD, tc.ws.Root), false, fmt.Errorf("EMPTY_REPLY: WebLLM returned an empty 0-byte response"))
	}
	cloudLastReply := strings.TrimSpace(res.LastReply)
	if cloudLastReply == "" {
		cloudLastReply = reply
	}
	orch.CommitTurn(ctx, br, tc.wgDB, webLLMTurnCommitParams{
		SessionKey:          tc.sessionKey,
		Room:                tc.room,
		Actor:               tc.actor,
		CWD:                 nonEmptyStr(res.CWD, tc.ws.Root),
		ProjectName:         tc.projectName,
		Slot:                tc.slot,
		Selection:           tc.sel,
		ConvID:              res.ConvID,
		UserDirectMessageID: userMsgID,
		UserContent:         tc.rawUserContent,
		AssistantContent:    reply,
		CloudLastReply:      cloudLastReply,
		Recovered:           tc.rebuilding,
		RecoveryReason:      tc.rebuildReason,
		RecoveryDetail:      tc.rebuildDetail,
		LoadedMessages:      tc.hydrationRes.LoadedMessages,
		DroppedMessages:     tc.hydrationRes.DroppedMessages,
	})
	clearCancel()
	cpID := ""
	if tc.ws != nil && tc.ws.Checkpoint != nil && tc.ws.Checkpoint.HasChanges() && s.checkpoints != nil {
		if s.checkpoints.Save(tc.ws.Checkpoint) == nil {
			cpID = tc.ws.Checkpoint.ID
		}
	}
	// Atomically finish the turn and, if 400K threshold is reached, hold the exclusive
	// compacting lock BEFORE releasing Running so no concurrent BeginTurn can race and get killed.
	_, outMsg, lockedForCompact := s.direct.FinishTurnAndLockAutoCompact(tc.room, tc.actor, turnGen, reply, tc.collectedSteps, res.ConvID, true, tc.injectedSources, hasRenameNotice, res.CWD, time.Since(start).Milliseconds(), false, "")
	if cpID != "" && outMsg.ID != "" {
		s.direct.AttachMessageMeta(tc.room, tc.actor, outMsg.ID, cpID, "", 0, 0)
		outMsg.CheckpointID = cpID
	}
	if tc.wgDB != nil && outMsg.ID != "" {
		tc.wgDB.BindDirectMessageID(tc.sessionKey, "assistant", outMsg.ID)
	}
	if lockedForCompact {
		defer s.direct.EndCompaction(tc.room, tc.actor)
		compactBase := s.httpCtx
		if compactBase == nil {
			compactBase = context.Background()
		}
		compactCtx, compactCancel := context.WithCancel(compactBase)
		defer compactCancel()
		compID, compReg := s.tryRegisterWGCancel(tc.room, tc.actor, func() {
			compactCancel()
			s.stopWebLLMWorker(tc.slot)
		})
		if compReg {
			defer s.clearWGCancel(tc.room, tc.actor, compID)
		}
		if _, _, _, err := s.rolloverCompactWebLLM(compactCtx, tc.room, tc.actor, "Post-turn auto-compaction at 400K (80% of 500K) threshold"); err != nil {
			slog.Warn("post-turn compaction skipped", "err", err)
		}
	}
	return outMsg
}

func (s *Server) executeDirectWebLLM(ctx context.Context, sess protocol.DirectSession, turnGen uint64, userMsgID, userText string, hasRenameNotice bool, req protocol.DirectSendRequest, start time.Time) protocol.DirectMessage {
	ctx = extbridge.WithJobID(ctx, userMsgID)
	room, actor := sess.Room, sess.Actor
	br := s.resolveAccountExtBridge()
	if br == nil || !br.Status().Connected {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", sess.Bootstrapped, nil, false, "", false, protocol.ErrExtNotConnected(""))
	}

	orch := s.orchestrator()
	tc, updatedSess, prepErr := s.prepareDirectWebLLMContext(ctx, orch, br, sess, userMsgID, userText, req)
	if prepErr != nil {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", nil, "", updatedSess.Bootstrapped, nil, false, "", false, prepErr)
	}
	sess = updatedSess
	defer s.resolveAccountPool().HoldWorker(tc.slot, tc.sel.AccountID)()

	tc.workerID = s.workers.Register(ActiveWorkerInfo{
		Kind:        "direct",
		SessionKey:  tc.sessionKey,
		Room:        room,
		Actor:       actor,
		Slot:        tc.slot,
		AccountID:   tc.sel.AccountID,
		ProfileID:   tc.sel.ProfileID,
		AuthUser:    authUserPtr(tc.sel.AuthUser, tc.sel.HasAuthUser),
		HasAuthUser: tc.sel.HasAuthUser,
		Mode:        tc.mode,
		Phase:       "starting",
	})
	defer s.workers.Unregister(tc.workerID)

	wgID, registered := s.tryRegisterWGCancel(room, actor, func() {
		s.stopWebLLMWorker(tc.slot)
		s.direct.Abort(room, actor)
	})
	if !registered {
		return s.finishDirectWebLLMError(room, actor, turnGen, req, start, "", tc.collectedSteps, "", sess.Bootstrapped, tc.injectedSources, false, "", false, protocol.ErrTurnInProgress(""))
	}
	clearCancel := func() {
		if wgID != 0 {
			s.clearWGCancel(room, actor, wgID)
			wgID = 0
		}
	}
	defer clearCancel()

	worker := &bridgeWorker{accountExtBridge: s.wrapExtForProfile(br, tc.sel.ProfileID)}
	res, runErr := s.runDirectWebLLMTurn(ctx, orch, worker, tc, sess, userText, req)
	msg := s.finalizeDirectWebLLMTurn(ctx, orch, worker, tc, sess, turnGen, userMsgID, hasRenameNotice, req, start, res, runErr, clearCancel)
	if req.Ephemeral && !retainWorker(runErr) {
		worker.close(ctx, tc.slot, runErr == nil && msg.Error == "" && !msg.Aborted && ctx.Err() == nil)
	}
	return msg
}
