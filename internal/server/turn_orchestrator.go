package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

// TurnOrchestrator coordinates sticky WebLLM account affinity, cloud drift
// detection/rebuilding, interrupted turn
// reconciliation, and unified Local DB commits across Direct Chat and Summon.
type TurnOrchestrator struct {
	s *Server
}

// orchestrator returns a TurnOrchestrator bound to s.
func (s *Server) orchestrator() *TurnOrchestrator {
	return &TurnOrchestrator{s: s}
}

// normalizeWebLLMError lifts raw extension/bridge errors into structured
// *protocol.DomainError values while preserving already-typed DomainErrors.
func normalizeWebLLMError(err error) (normalized error) {
	if err == nil {
		return nil
	}
	if _, ok := protocol.AsDomainError(err); ok {
		return err
	}
	defer func() {
		if de, ok := protocol.AsDomainError(normalized); ok && de.Cause == nil {
			de.Cause = err
		}
	}()
	raw := strings.TrimSpace(err.Error())
	low := strings.ToLower(raw)
	switch {
	case strings.Contains(low, "gemini_landing_page"):
		return protocol.NewDomainError("GEMINI_LANDING_PAGE", 409, false, protocol.AccountActionMarkNeedsLogin, raw, nil)
	case strings.Contains(low, "mode_switcher_missing") ||
		strings.Contains(low, "(mode=)") ||
		strings.Contains(low, "mode=)") ||
		strings.Contains(low, "mode=,") ||
		strings.Contains(low, "mode= )") ||
		strings.HasSuffix(low, "mode="):
		// Transient DOM hydration blip where bard-mode-switcher hasn't rendered yet:
		// still refuse to send (never bypass Neon gate), but do NOT poison the account with isNeon=false + 30m cooldown.
		return protocol.NewDomainError("MODE_SWITCHER_MISSING", 503, true, protocol.AccountActionNone, raw, nil)
	case strings.Contains(low, "task_not_ready"):
		return protocol.NewDomainError("TASK_NOT_READY", 503, true, protocol.AccountActionShortCooldown, raw, nil)
	case strings.Contains(low, "not_neon_task_mode") || strings.Contains(low, "not_neon"):
		return protocol.ErrNotNeon(raw)
	case strings.Contains(low, "gemini_login_required") || strings.Contains(low, "need_login") ||
		strings.Contains(low, "not signed in") || strings.Contains(low, "signed_out"):
		return protocol.ErrGeminiNeedsLogin(raw)
	case strings.Contains(low, "quota_exhausted") || strings.Contains(low, "out of quota") ||
		strings.Contains(low, "limit reached"):
		return protocol.ErrQuotaExhausted(raw)
	case strings.Contains(low, "gemini_captcha") || strings.Contains(low, "google.com/sorry"):
		return protocol.ErrGeminiCaptcha(raw)
	case strings.Contains(low, "ext_profile_not_connected"):
		return protocol.ErrExtProfileNotConnected(raw)
	case strings.Contains(low, "ext_not_connected") || strings.Contains(low, "extension bridge not connected"):
		return protocol.ErrExtNotConnected(raw)
	case strings.Contains(low, "no_paid_account"):
		return protocol.ErrNoPaidAccount(raw)
	default:
		return err
	}
}

// webLLMAccountSelection captures the resolved account, Chrome profile, and Gemini URL for one WebLLM turn.
type webLLMAccountSelection struct {
	AccountID   string
	ProfileID   string
	AuthUser    int
	HasAuthUser bool
	GeminiURL   string
	EnvOverride bool
}

// webLLMDriftCheckResult describes whether a cloud WebLLM tab matches local DB truth
// or must be closed and rebuilt from local history.
type webLLMDriftCheckResult struct {
	Steer         bool
	Rebuilding    bool
	RebuildReason string
	RebuildDetail string
}

// webLLMTurnCommitParams bundles inputs for unified post-turn Local DB commit.
type webLLMTurnCommitParams struct {
	SessionKey               string
	Room                     string
	Actor                    string
	CWD                      string
	ProjectName              string
	Slot                     string
	Selection                webLLMAccountSelection
	ConvID                   string
	UserDirectMessageID      string
	AssistantDirectMessageID string
	UserContent              string
	AssistantContent         string
	CloudLastReply           string
	Recovered                bool
	RecoveryReason           string
	RecoveryDetail           string
	LoadedMessages           int
	DroppedMessages          int
}

// SelectStickyAccount resolves the target WebLLM account & URL for slot.
// When stickyEnabled is true and preRec carries a prior AccountID, it preserves sticky
// account affinity across turns (preventing round_robin/least_busy from rotating accounts
// after ReleaseWorker and destroying server-side KV/prefix cache), while still honoring
// explicit manual active-account switches in PoolStrategyManual.
func (o *TurnOrchestrator) SelectStickyAccount(
	slot string,
	preRec *state.WebLLMSessionRecord,
	stickyEnabled bool,
) (webLLMAccountSelection, error) {
	return o.SelectStickyAccountWithPreference(slot, preRec, stickyEnabled, "")
}

// SelectStickyAccountWithPreference resolves the target WebLLM account & URL for slot.
// An explicitAccountID overrides sticky/active selection directly (still honoring SkipFree & capacity guards).
func (o *TurnOrchestrator) SelectStickyAccountWithPreference(
	slot string,
	preRec *state.WebLLMSessionRecord,
	stickyEnabled bool,
	explicitAccountID string,
) (webLLMAccountSelection, error) {
	return o.SelectStickyAccountWithPreferenceContext(context.Background(), slot, preRec, stickyEnabled, explicitAccountID)
}

func (o *TurnOrchestrator) SelectStickyAccountWithPreferenceContext(
	ctx context.Context,
	slot string,
	preRec *state.WebLLMSessionRecord,
	stickyEnabled bool,
	explicitAccountID string,
) (webLLMAccountSelection, error) {
	s := o.s
	if envURL := strings.TrimSpace(os.Getenv("WLA_TARGET_URL")); envURL != "" && strings.TrimSpace(explicitAccountID) == "" {
		return s.reserveURL(slot, envURL)
	}

	explicitAccountID = strings.TrimSpace(explicitAccountID)
	if explicitAccountID != "" {
		acct, acctURL, selErr := s.reserveAccountWithWake(ctx, slot, explicitAccountID, 0)
		if selErr != nil {
			if de, ok := protocol.AsDomainError(selErr); ok {
				return webLLMAccountSelection{}, de
			}
			if strings.Contains(selErr.Error(), "NO_PAID_ACCOUNT") {
				return webLLMAccountSelection{}, protocol.ErrNoPaidAccount(selErr.Error())
			}
			return webLLMAccountSelection{}, selErr
		}
		profID := strings.TrimSpace(acct.ProfileID)
		if profID == "" {
			profID = "default"
		}
		return webLLMAccountSelection{
			AccountID:   acct.ID,
			ProfileID:   profID,
			AuthUser:    acct.AuthUser,
			HasAuthUser: true,
			GeminiURL:   acctURL,
		}, nil
	}

	preferredAcctID := ""
	if stickyEnabled && preRec != nil && strings.TrimSpace(preRec.AccountID) != "" {
		pol := s.resolveAccountPool().Policy()
		if !(pol.Strategy == protocol.PoolStrategyManual && pol.ActiveAccountID != "" && pol.ActiveAccountID != preRec.AccountID) {
			preferredAcctID = strings.TrimSpace(preRec.AccountID)
		}
	}

	acct, acctURL, selErr := s.reserveAccountWithWake(ctx, slot, preferredAcctID, 0)
	if selErr == nil {
		profID := strings.TrimSpace(acct.ProfileID)
		if profID == "" {
			profID = "default"
		}
		return webLLMAccountSelection{
			AccountID:   acct.ID,
			ProfileID:   profID,
			AuthUser:    acct.AuthUser,
			HasAuthUser: true,
			GeminiURL:   acctURL,
		}, nil
	}
	if de, ok := protocol.AsDomainError(selErr); ok {
		return webLLMAccountSelection{}, de
	}
	if strings.Contains(selErr.Error(), "NO_PAID_ACCOUNT") {
		return webLLMAccountSelection{}, protocol.ErrNoPaidAccount(selErr.Error())
	}
	// Preserve manual slot selection & concurrency-cap-4 invariants: never silently fall back
	// to /u/0 when the account pool actually has configured accounts.
	if len(s.resolveAccountPool().List()) > 0 {
		return webLLMAccountSelection{}, selErr
	}

	sel := webLLMAccountSelection{
		GeminiURL: defaultWebLLMURL,
	}
	if u, ok := state.ExtractGeminiAuthUser(defaultWebLLMURL); ok {
		sel.AuthUser = u
		sel.HasAuthUser = true
	}
	return sel, nil
}

// VerifyCloudDrift checks live Chrome tab parity against local DB truth before sending.
// When account switching, tab loss, empty cloud chat, or content drift is detected, it marks drift,
// closes the stale worker tab, and returns a notice step for the UI timeline.
func (o *TurnOrchestrator) VerifyCloudDrift(
	ctx context.Context,
	br accountExtBridge,
	wgDB *state.WebLLMDB,
	sessionKey, slot, wsRoot string,
	preRec *state.WebLLMSessionRecord,
	sel webLLMAccountSelection,
	bootstrapped bool,
	pendingCompaction string,
) (webLLMDriftCheckResult, *protocol.DirectStep) {
	s := o.s
	res := webLLMDriftCheckResult{
		Steer: bootstrapped,
	}
	if preRec == nil || !preRec.HasPriorHistory() || ctx.Err() != nil {
		return res, nil
	}

	if res.Steer {
		// Check account switch first without trusting the old tab handle.
		fastDrift := state.EvaluateCloudDrift(preRec, sel.AccountID, sel.AuthUser, sel.HasAuthUser, nil, nil)
		if fastDrift.NeedRebuild && fastDrift.Reason == state.DriftAccountSwitched {
			res.Rebuilding = true
			res.RebuildReason = fastDrift.Reason
			res.RebuildDetail = fastDrift.Detail
		} else {
			inspectSnap, inspectErr := s.inspectWebLLMCloudSlot(ctx, br, slot)
			// Never misclassify user-initiated Abort / request cancellation as cloud drift.
			if ctx.Err() != nil {
				return res, nil
			}
			drift := state.EvaluateCloudDrift(preRec, sel.AccountID, sel.AuthUser, sel.HasAuthUser, inspectSnap, inspectErr)
			if drift.NeedRebuild {
				res.Rebuilding = true
				res.RebuildReason = drift.Reason
				res.RebuildDetail = drift.Detail
			} else if wgDB != nil {
				wgDB.MarkVerified(sessionKey, inspectSnap)
			}
		}
		if res.Rebuilding {
			if wgDB != nil {
				wgDB.MarkDriftDetected(sessionKey, res.RebuildReason)
			}
			s.closeWebLLMSlot(br, slot)
			res.Steer = false
			step := &protocol.DirectStep{
				Kind:      "notice",
				Op:        "local_db.recover",
				Command:   res.RebuildReason,
				CWD:       wsRoot,
				OK:        true,
				Output:    fmt.Sprintf("Detected browser session drift/loss/slot switch (%s: %s). Closed stale tab and rebuilt conversation from local SQLite history.", res.RebuildReason, res.RebuildDetail),
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			}
			return res, step
		}
		return res, nil
	}

	if pendingCompaction == "" {
		// Unbootstrapped thread with persisted Local DB history (e.g. after archive restore): hydrate fresh cloud chat.
		res.Rebuilding = true
		res.RebuildReason = state.DriftCloudSessionLost
		res.RebuildDetail = "cloud session uninitialized while local DB holds persisted history"
		if wgDB != nil {
			wgDB.MarkDriftDetected(sessionKey, res.RebuildReason)
		}
		s.closeWebLLMSlot(br, slot)
		step := &protocol.DirectStep{
			Kind:      "notice",
			Op:        "local_db.recover",
			Command:   res.RebuildReason,
			CWD:       wsRoot,
			OK:        true,
			Output:    "Local conversation history exists with no active browser tab; opened a new browser conversation and hydrated local context.",
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
		return res, step
	}
	return res, nil
}

// RunWithNotNeonFailover executes a single WebLLM turn without automatic account failover.
// Users switch account slots manually when a slot becomes unavailable.
func (o *TurnOrchestrator) RunWithNotNeonFailover(
	br accountExtBridge,
	slot string,
	sel *webLLMAccountSelection,
	preRec *state.WebLLMSessionRecord,
	runOnce func(attempt int, cur webLLMAccountSelection) error,
	onFailover func(prevAcctID string, nextAcct protocol.WebLLMAccount, needRebuild bool, rebuildDetail string),
) error {
	_, _, _, _ = br, slot, preRec, onFailover
	return normalizeWebLLMError(runOnce(0, *sel))
}

// ReconcileInterruptedTurn gently refreshes Local DB cloud binding & tail anchors
// when an interrupted/failed turn already landed on cloud or produced a partial reply,
// preventing false-positive cloud_content_mismatch rebuilds on the next turn.
func (o *TurnOrchestrator) ReconcileInterruptedTurn(
	br accountExtBridge,
	wgDB *state.WebLLMDB,
	sessionKey, room, actor, cwd, projectName, slot string,
	sel webLLMAccountSelection,
	convID, lastReply string,
) {
	o.reconcileInterruptedTurn(context.Background(), br, wgDB, sessionKey, room, actor, cwd, projectName, slot, sel, convID, lastReply)
}

func (o *TurnOrchestrator) reconcileInterruptedTurn(
	ctx context.Context, br accountExtBridge, wgDB *state.WebLLMDB,
	sessionKey, room, actor, cwd, projectName, slot string,
	sel webLLMAccountSelection, convID, lastReply string,
) {
	s := o.s
	if wgDB == nil || bridgeContextErr(ctx) != nil {
		return
	}
	recCtx, recCancel := context.WithTimeout(ctx, 8*time.Second)
	postInspect, _ := s.inspectWebLLMCloudSlot(recCtx, br, slot)
	recCancel()

	inspectAlive := postInspect != nil && postInspect.Exists && postInspect.Alive &&
		!postInspect.SignedOut && !postInspect.ErrorPage && !postInspect.Captcha
	trimReply := strings.TrimSpace(lastReply)
	if !((inspectAlive && (strings.TrimSpace(postInspect.LastModelTail) != "" || trimReply != "")) || trimReply != "") {
		return
	}
	cloudURL := sel.GeminiURL
	if inspectAlive && postInspect.URL != "" {
		cloudURL = postInspect.URL
	} else if convID != "" && sel.HasAuthUser {
		cloudURL = protocol.GeminiConvURL(sel.AuthUser, convID)
	}
	var snapForReconcile *state.CloudInspectSnapshot
	if inspectAlive {
		snapForReconcile = postInspect
	}
	wgDB.ReconcileInterruptedTurn(state.WebLLMInterruptedTurnInput{
		SessionID:          sessionKey,
		Room:               room,
		Actor:              actor,
		CWD:                cwd,
		Project:            projectName,
		AccountID:          sel.AccountID,
		AuthUser:           sel.AuthUser,
		HasAuthUser:        sel.HasAuthUser,
		CloudURL:           cloudURL,
		CloudChatID:        convID,
		CloudLastReplyText: trimReply,
		Inspect:            snapForReconcile,
	})
}

// CommitTurn performs the unified post-turn live DOM inspection and Local DB commit.
func (o *TurnOrchestrator) CommitTurn(
	ctx context.Context,
	br accountExtBridge,
	wgDB *state.WebLLMDB,
	in webLLMTurnCommitParams,
) {
	s := o.s
	if wgDB == nil {
		return
	}
	postInspect, _ := s.inspectWebLLMCloudSlot(ctx, br, in.Slot)
	if bridgeContextErr(ctx) != nil {
		return
	}
	cloudURL := in.Selection.GeminiURL
	if postInspect != nil && postInspect.URL != "" {
		cloudURL = postInspect.URL
	} else if in.ConvID != "" && in.Selection.HasAuthUser {
		cloudURL = protocol.GeminiConvURL(in.Selection.AuthUser, in.ConvID)
	}
	wgDB.CommitTurn(state.WebLLMTurnCommitInput{
		SessionID:                in.SessionKey,
		Room:                     in.Room,
		Actor:                    in.Actor,
		CWD:                      in.CWD,
		Project:                  in.ProjectName,
		AccountID:                in.Selection.AccountID,
		AuthUser:                 in.Selection.AuthUser,
		HasAuthUser:              in.Selection.HasAuthUser,
		CloudURL:                 cloudURL,
		CloudChatID:              in.ConvID,
		UserDirectMessageID:      in.UserDirectMessageID,
		AssistantDirectMessageID: in.AssistantDirectMessageID,
		UserContent:              in.UserContent,
		AssistantContent:         in.AssistantContent,
		CloudLastReplyText:       in.CloudLastReply,
		Inspect:                  postInspect,
		Recovered:                in.Recovered,
		RecoveryReason:           in.RecoveryReason,
		RecoveryDetail:           in.RecoveryDetail,
		LoadedMessages:           in.LoadedMessages,
		DroppedMessages:          in.DroppedMessages,
	})
}

// ManagedBridgeTurnOptions configures a unified WebLLM Bridge turn executed via
// TurnOrchestrator (shared by /api/bridge/run and Supervisor RunBridge so all 4
// WebLLM entrypoints share concurrency guards, sticky accounts, drift rebuild,
// ShellSession, bootstrap injection, and Local DB commits).
type ManagedBridgeTurnOptions struct {
	Preset            string
	NonInteractive    bool
	OnOperation       func(turn, index int, op, digest, status string) error
	WaitUntil         time.Time
	ProbeLanes        int
	Room              string
	Actor             string
	Title             string
	Slot              string
	JobID             string
	Ephemeral         bool
	WorkerKind        string
	Workspace         *shellbridge.Workspace
	Prompt            string
	Attachments       []string
	Bindings          []shellbridge.AttachmentBinding
	ExplicitGeminiURL string
	ResumeProfileID   string
	AccountID         string
	Mode              string
	ReadOnly          bool
	RestrictRoot      bool
	TranscodeAudio    string
	Clean             bool
	WithAgents        *bool
	Steer             bool
	AllowConcurrent   bool
	AllowDispatch     bool
	AllowNatural      bool
	MaxTurns          int
	StepTimeoutSec    int
	IdleTimeoutSec    int
	LogLine           func(stream, line string)
	OnPhase           func(turn int, phase, detail string)
	OnStep            func(step protocol.DirectStep)
	OnAccount         func(accountID, profileID string, authUser int, hasAuthUser bool)
	OnConvID          func(convID, convURL string)
}

// RunManagedBridgeTurn runs one WebLLM bridge turn with full TurnOrchestrator
// orchestration (activeRunInfo/wgCancel guard, sticky account, drift check,
// persistent ShellSession, bootstrap context,
// and Local DB commit/reconcile).
func (o *TurnOrchestrator) RunManagedBridgeTurn(
	ctx context.Context,
	opts ManagedBridgeTurnOptions,
) (shellbridge.RunResult, error) {
	s := o.s
	if err := bridgeContextErr(ctx); err != nil {
		return shellbridge.RunResult{}, err
	}
	room := strings.TrimSpace(opts.Room)
	actor := strings.TrimSpace(opts.Actor)
	if s.isActorBusy(room, actor) {
		return shellbridge.RunResult{}, protocol.ErrTurnInProgress("")
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		return shellbridge.RunResult{}, protocol.ErrExtNotConnected("")
	}
	if !br.Status().Connected && len(s.wakeableOfflineProAccounts()) == 0 {
		return shellbridge.RunResult{}, protocol.ErrExtNotConnected("")
	}
	ws := opts.Workspace
	if ws == nil {
		return shellbridge.RunResult{}, fmt.Errorf("INVALID_ROOT: workspace is required")
	}

	slot := strings.TrimSpace(opts.Slot)
	if slot == "" && s.direct != nil {
		slot = strings.TrimSpace(s.direct.ResolveWorkerSlot(room, actor))
	}
	if slot == "" {
		slot = room + ":" + actor
	}

	sessionKey := state.DirectKey(room, actor)
	projectName := room

	var wgDB *state.WebLLMDB
	var preRec *state.WebLLMSessionRecord
	// Ephemeral jobs use their job receipt for recovery. Never persist a second
	// transcript that would survive a crash or a missing direct-chat thread.
	if s.direct != nil && !opts.Ephemeral {
		wgDB = s.direct.WebLLMDB()
		if wgDB != nil {
			preRec, _ = wgDB.Get(sessionKey)
		}
	}

	selectAccount := func() (webLLMAccountSelection, error) {
		// A configured default URL may point to an existing conversation. Fresh
		// presets always start from the selected account's base URL.
		if opts.ProbeLanes > 0 || (opts.Preset != "" && !opts.Steer) || (opts.ExplicitGeminiURL != "" && opts.AccountID != "") {
			lanes := opts.ProbeLanes
			a, target, err := s.reserveAccountWithWake(ctx, slot, opts.AccountID, lanes)
			if err != nil {
				return webLLMAccountSelection{}, err
			}
			if opts.ExplicitGeminiURL != "" {
				if opts.ResumeProfileID != "" && nonEmptyStr(a.ProfileID, "default") != opts.ResumeProfileID {
					s.resolveAccountPool().ReleaseWorker(slot)
					return webLLMAccountSelection{}, fmt.Errorf("ACCOUNT_MISMATCH: original profile changed before reservation")
				}
				u, _ := state.ExtractGeminiAuthUser(opts.ExplicitGeminiURL)
				if u != a.AuthUser {
					s.resolveAccountPool().ReleaseWorker(slot)
					return webLLMAccountSelection{}, fmt.Errorf("AUTH_USER_MISMATCH: conversation belongs to another slot")
				}
				target = opts.ExplicitGeminiURL
			}
			return webLLMAccountSelection{AccountID: a.ID, ProfileID: nonEmptyStr(a.ProfileID, "default"), HasAuthUser: true, AuthUser: a.AuthUser, GeminiURL: target}, nil
		} else if explicitURL := strings.TrimSpace(opts.ExplicitGeminiURL); explicitURL != "" {
			return s.reserveURL(slot, explicitURL)
		}
		return o.SelectStickyAccountWithPreferenceContext(ctx, slot, preRec, opts.Steer, opts.AccountID)
	}
	sel, selErr := selectAccount()
	queued := false
	for !opts.WaitUntil.IsZero() && bridgeErrorCode(selErr) == "ACCOUNT_AT_CAPACITY" {
		if time.Until(opts.WaitUntil) <= 0 {
			return shellbridge.RunResult{}, fmt.Errorf("WAIT_SLOT_TIMEOUT: verified capacity occupied")
		}
		if !queued && opts.OnPhase != nil {
			opts.OnPhase(0, "queued", "waiting for verified capacity")
			queued = true
		}
		select {
		case <-ctx.Done():
			return shellbridge.RunResult{}, ctx.Err()
		case <-time.After(min(time.Until(opts.WaitUntil), 500*time.Millisecond)):
		}
		if err := bridgeContextErr(ctx); err != nil {
			return shellbridge.RunResult{}, err
		}
		sel, selErr = selectAccount()
	}
	if selErr != nil {
		return shellbridge.RunResult{}, selErr
	}
	defer s.resolveAccountPool().HoldWorker(slot, sel.AccountID)()
	if queued {
		opts.OnPhase(0, "prepare", "capacity reserved")
	}
	if err := bridgeContextErr(ctx); err != nil {
		return shellbridge.RunResult{}, err
	}
	if opts.OnAccount != nil {
		opts.OnAccount(sel.AccountID, sel.ProfileID, sel.AuthUser, sel.HasAuthUser)
	}

	workerKind := strings.TrimSpace(opts.WorkerKind)
	if workerKind == "" {
		workerKind = "bridge"
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv("WLA_MODE")))
	}
	if mode == "" {
		mode = "ssh"
	}
	workerID := s.workers.Register(ActiveWorkerInfo{
		Kind:        workerKind,
		JobID:       strings.TrimSpace(opts.JobID),
		SessionKey:  sessionKey,
		Room:        room,
		Actor:       actor,
		Slot:        slot,
		AccountID:   sel.AccountID,
		ProfileID:   sel.ProfileID,
		AuthUser:    authUserPtr(sel.AuthUser, sel.HasAuthUser),
		HasAuthUser: sel.HasAuthUser,
		Mode:        mode,
		Phase:       "starting",
	})
	defer s.workers.Unregister(workerID)

	runCtx, cancelRun := context.WithCancel(ctx)
	if opts.JobID != "" {
		runCtx = extbridge.WithJobID(runCtx, opts.JobID)
	}
	wgID, registered := s.tryRegisterWGCancel(room, actor, cancelRun)
	if !registered {
		cancelRun()
		return shellbridge.RunResult{}, protocol.ErrTurnInProgress("")
	}
	defer func() {
		s.clearWGCancel(room, actor, wgID)
		cancelRun()
	}()

	var shellSess *shellbridge.ShellSession
	if err := bridgeContextErr(runCtx); err != nil {
		return shellbridge.RunResult{}, err
	}
	if mode == "ssh" && s.direct != nil {
		if sh, shErr := s.direct.EnsureShell(room, actor, ws.Root); shErr == nil {
			shellSess = sh
		}
	}

	if wgDB != nil {
		wgDB.AppendPendingUserMessageWithAccount(sessionKey, room, actor, ws.Root, projectName, strings.TrimSpace(opts.Prompt), sel.AccountID, sel.AuthUser, sel.HasAuthUser, "")
	}

	scopedBR := s.wrapExtForProfile(br, sel.ProfileID)
	driftRes, _ := o.VerifyCloudDrift(runCtx, scopedBR, wgDB, sessionKey, slot, ws.Root, preRec, sel, opts.Steer, "")
	if err := bridgeContextErr(runCtx); err != nil {
		return shellbridge.RunResult{}, err
	}
	steer := driftRes.Steer
	rebuilding := driftRes.Rebuilding
	rebuildReason := driftRes.RebuildReason
	rebuildDetail := driftRes.RebuildDetail
	var hydrationRes state.HydrationHistoryResult

	buildBootstrap := func() string {
		options := state.ContextInjectOptions{
			Preset: opts.Preset, WithAgents: opts.WithAgents, DataDir: s.paths.ConfigDir, WorkspaceDir: ws.Root, Room: room,
			Actor: actor, Title: opts.Title, Backend: protocol.BackendWebLLM, CWD: ws.Root, BridgeMode: mode, ReadOnly: opts.ReadOnly,
		}
		if opts.Clean || mode == "sandbox" {
			boot := state.BuildIsolatedPrompt(options, opts.Prompt).Text
			if rebuilding && wgDB != nil {
				baseToks := state.EstimateTokens(boot)
				hydrationRes = wgDB.BuildHydrationHistory(sessionKey, rebuildReason, rebuildDetail, strings.TrimSpace(opts.Prompt), baseToks, state.EffectiveWebLLMAutoCompactThreshold())
				if hydrationRes.Text != "" {
					boot = hydrationRes.Text + "\n\n" + boot
				}
			}
			return boot
		}
		if opts.Preset == "" {
			options.MCPTools = s.discoverWebLLMMCPToolSummaries(runCtx, ws.Root)
		}
		injected := state.BuildWebLLMBootstrapContext(options, opts.Prompt)
		boot := injected.Text
		if rebuilding && wgDB != nil {
			baseToks := state.EstimateTokens(boot)
			hydrationRes = wgDB.BuildHydrationHistory(sessionKey, rebuildReason, rebuildDetail, strings.TrimSpace(opts.Prompt), baseToks, state.EffectiveWebLLMAutoCompactThreshold())
			if hydrationRes.Text != "" {
				boot = state.SpliceHydrationIntoBootstrap(boot, hydrationRes.Text)
			}
		}
		return boot
	}

	var bootstrapPrompt string
	if !steer {
		bootstrapPrompt = buildBootstrap()
	}

	logLine := opts.LogLine
	if logLine == nil {
		logLine = func(_, _ string) {}
	}
	if err := bridgeContextErr(runCtx); err != nil {
		return shellbridge.RunResult{}, err
	}
	maxConc := s.resolveAccountPool().Policy().MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	targetProfile := nonEmptyStr(sel.ProfileID, "default")
	worker := &bridgeWorker{
		accountExtBridge: scopedBR,
		jobs:             s.jobs,
		jobID:            opts.JobID,
		maxConcurrent:    maxConc,
		ephemeral:        opts.Ephemeral,
		activeSlots: func() []string {
			if s.workers == nil {
				return nil
			}
			var live []string
			for _, w := range s.workers.List() {
				if w.Slot == "" {
					continue
				}
				wp := nonEmptyStr(w.ProfileID, "default")
				if strings.EqualFold(wp, targetProfile) {
					live = append(live, w.Slot)
				}
			}
			return live
		},
	}
	var runErr error
	if opts.Ephemeral {
		defer func() {
			// Close while the account and actor are still reserved. Keep ambiguous pages for inspection.
			if retainWorker(runErr) {
				return
			}
			worker.close(runCtx, slot, runErr == nil && bridgeContextErr(runCtx) == nil)
		}()
	}
	runner := shellbridge.NewRunner(worker, ws, s.buildWGRunHooks(ws.Root, logLine, opts.WithAgents))
	res, runErr := runner.Run(runCtx, shellbridge.RunConfig{
		Preset: opts.Preset, NonInteractive: opts.NonInteractive, OnOperation: s.workers.trackOperations(workerID, opts.OnOperation),
		Slot:               slot,
		Room:               room,
		Actor:              actor,
		Root:               ws.Root,
		Prompt:             opts.Prompt,
		BootstrapPrompt:    bootstrapPrompt,
		Attachments:        opts.Attachments,
		Bindings:           opts.Bindings,
		GeminiURL:          sel.GeminiURL,
		ProfileID:          sel.ProfileID,
		Mode:               mode,
		ReadOnly:           opts.ReadOnly,
		RestrictRoot:       opts.RestrictRoot,
		TranscodeAudio:     opts.TranscodeAudio,
		Steer:              steer,
		Ephemeral:          opts.Ephemeral,
		AllowDispatch:      opts.AllowDispatch,
		AllowNaturalFinish: opts.AllowNatural,
		MaxTurns:           opts.MaxTurns,
		StepTimeout:        time.Duration(opts.StepTimeoutSec) * time.Second,
		IdleTimeout:        time.Duration(opts.IdleTimeoutSec) * time.Second,
		PollInterval:       getWebLLMPollInterval(),
		Shell:              shellSess,
		OnConvID: func(convID string) {
			if opts.OnConvID != nil && strings.TrimSpace(convID) != "" {
				u := sel.AuthUser
				convURL := protocol.GeminiConvURL(u, convID)
				opts.OnConvID(strings.TrimSpace(convID), convURL)
			}
		},
		OnPhase: func(turn int, phase, detail string) {
			s.workers.UpdatePhase(workerID, turn, phase, detail)
			if opts.OnPhase != nil {
				opts.OnPhase(turn, phase, detail)
			}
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
			s.workers.RecordStep(workerID, formatStepLogSummary(ds))
			if opts.OnStep != nil {
				opts.OnStep(ds)
			}
		},
	})
	runErr = normalizeWebLLMError(runErr)
	if runErr == nil {
		runErr = bridgeContextErr(runCtx)
	}
	s.reportWebLLMAccountOutcome(slot, sel.AccountID, runErr)
	if runErr != nil {
		delivered := strings.TrimSpace(res.LastReply) != "" || strings.TrimSpace(res.ConvID) != ""
		if delivered && wgDB != nil && !retainWorker(runErr) {
			o.reconcileInterruptedTurn(runCtx, worker, wgDB, sessionKey, room, actor, nonEmptyStr(res.CWD, ws.Root), projectName, slot, sel, res.ConvID, res.LastReply)
		}
		return res, runErr
	}

	reply := strings.TrimSpace(res.Summary)
	if reply == "" {
		reply = strings.TrimSpace(res.LastReply)
	}
	if reply == "" {
		return res, fmt.Errorf("EMPTY_REPLY: WebLLM returned an empty 0-byte response")
	}
	cloudLastReply := strings.TrimSpace(res.LastReply)
	if cloudLastReply == "" {
		cloudLastReply = reply
	}
	o.CommitTurn(runCtx, worker, wgDB, webLLMTurnCommitParams{
		SessionKey:       sessionKey,
		Room:             room,
		Actor:            actor,
		CWD:              nonEmptyStr(res.CWD, ws.Root),
		ProjectName:      projectName,
		Slot:             slot,
		Selection:        sel,
		ConvID:           res.ConvID,
		UserContent:      strings.TrimSpace(opts.Prompt),
		AssistantContent: reply,
		CloudLastReply:   cloudLastReply,
		Recovered:        rebuilding,
		RecoveryReason:   rebuildReason,
		RecoveryDetail:   rebuildDetail,
		LoadedMessages:   hydrationRes.LoadedMessages,
		DroppedMessages:  hydrationRes.DroppedMessages,
	})
	return res, bridgeContextErr(runCtx)
}
