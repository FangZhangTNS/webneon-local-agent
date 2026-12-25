package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

type accountExtBridge interface {
	Status() extbridge.Status
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// resolveAccountPool returns the AccountPool owned by s, lazily falling back to
// the process-wide DefaultAccountPool when s is nil or detached.
func (s *Server) resolveAccountPool() *state.AccountPool {
	if s != nil {
		s.accountMu.RLock()
		pool := s.accountPool
		s.accountMu.RUnlock()
		if pool != nil {
			return pool
		}
	}
	return state.DefaultAccountPool()
}

// setAccountPool binds a specific AccountPool instance to s (used by server wiring and tests).
func (s *Server) setAccountPool(pool *state.AccountPool) {
	if s == nil {
		return
	}
	s.accountMu.Lock()
	s.accountPool = pool
	s.accountMu.Unlock()
}

func (s *Server) resolveAccountExtBridge() accountExtBridge {
	if s != nil {
		s.accountMu.RLock()
		override := s.accountExtOverride
		s.accountMu.RUnlock()
		if override != nil {
			return override
		}
		if s.extBridge != nil {
			return s.extBridge
		}
	}
	return nil
}

func (s *Server) setAccountExtBridgeForTest(b accountExtBridge) {
	if s == nil {
		return
	}
	s.accountMu.Lock()
	s.accountExtOverride = b
	s.accountMu.Unlock()
}

func (s *Server) accountPoolSnapshot() protocol.AccountPoolSnapshot {
	pool := s.resolveAccountPool()
	extConnected := false
	extVersion := ""
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		extConnected = st.Connected
		extVersion = st.Version
	}
	snap := pool.Snapshot(extConnected, extVersion)
	snap.Profiles = s.collectChromeProfiles()
	limits := s.profileLimits()
	progress := make(map[string][]protocol.AccountProgress)
	for _, j := range s.jobs.List("") {
		if j.AccountID == "" || (j.Status != "running" && len(progress[j.AccountID]) != 0) {
			continue
		}
		progress[j.AccountID] = append(progress[j.AccountID], protocol.AccountProgress{JobID: j.ID, Phase: nonEmptyStr(j.LastPhase, j.Phase), Turn: j.Turn, UpdatedAt: j.UpdatedAt, QueueMs: j.QueueMs, CauseCode: j.CauseCode})
	}
	wakeableProfiles := make(map[string]bool, len(snap.Profiles))
	for _, cp := range snap.Profiles {
		if cp.ExtensionInstalled || cp.Isolated || cp.AccountCount > 0 {
			wakeableProfiles[strings.ToLower(strings.TrimSpace(cp.ProfileID))] = true
		}
	}
	maxConc := snap.Policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if maxConc > protocol.MaxPoolConcurrentPerAccount {
		maxConc = protocol.MaxPoolConcurrentPerAccount
	}
	br := s.resolveAccountExtBridge()
	for i := range snap.Accounts {
		a := &snap.Accounts[i]
		a.Progress = progress[a.ID]
		if a.Status == protocol.AccountStatusUnverified || a.BindingError != "" {
			continue
		}
		a.VerifiedConcurrency = min(maxConc, limits.limit(*a))
		a.LastVerifiedAt = ""
		eligible := a.Enabled && a.BindingError == "" && !a.IntroPage && !a.VerificationRequired &&
			a.Status != protocol.AccountStatusCooldown && a.Status != protocol.AccountStatusExhausted &&
			a.Status != protocol.AccountStatusNeedsLogin && a.Status != protocol.AccountStatusDisabled &&
			(!snap.Policy.SkipFree || protocol.NormalizeAccountPlan(a.Plan) != protocol.AccountPlanFree)
		if eligible && a.VerifiedConcurrency > 0 {
			snap.Stats.OnlineCapacity += a.VerifiedConcurrency
		}
		if isHealthyWakeableProAccount(*a) {
			if a.VerifiedConcurrency > 0 {
				snap.Stats.TotalProCapacity += a.VerifiedConcurrency
			} else if !isProfileConnected(br, a.ProfileID) {
				pid := strings.ToLower(strings.TrimSpace(a.ProfileID))
				if pid != "" && pid != "default" && wakeableProfiles[pid] {
					snap.Stats.TotalProCapacity += maxConc
					snap.Stats.OfflineWakeablePro++
				}
			}
		}
	}
	return snap
}

// selectWebLLMAccountForSlot resolves the next account for a worker slot and returns
// both the chosen account metadata and its canonical /u/<authUser> Gemini URL.
func (s *Server) selectWebLLMAccountForSlot(slot, preferredAccountID string) (protocol.WebLLMAccount, string, error) {
	return s.reserveAccount(slot, preferredAccountID, 0)
}

// reportWebLLMAccountOutcome updates account health telemetry after a worker turn finishes.
func (s *Server) reportWebLLMAccountOutcome(slot, accountID string, runErr error) {
	pool := s.resolveAccountPool()
	if accountID == "" {
		if bound, ok := pool.AccountForSlot(slot); ok {
			accountID = bound.ID
		}
	}
	if accountID == "" {
		return
	}
	if runErr == nil {
		pool.RecordSuccess(accountID)
		return
	}
	for cause := runErr; cause != nil; cause = errors.Unwrap(cause) {
		failure := protocol.AccountProbeResult{AccountID: accountID, Error: bridgeErrorCode(cause)}
		if failure.BindingMismatch() != "" {
			_, _, _ = pool.ApplyProbeResult(failure, false)
			return
		}
	}
	runErr = normalizeWebLLMError(runErr)
	if de, ok := protocol.AsDomainError(runErr); ok && de.AccountAction != "" {
		switch de.AccountAction {
		case protocol.AccountActionMarkNotNeon:
			pool.MarkNotNeon(accountID, runErr.Error())
			return
		case protocol.AccountActionMarkNeedsLogin:
			pool.MarkNeedsLogin(accountID, runErr.Error())
			return
		case protocol.AccountActionMarkQuotaExhausted:
			pool.MarkQuotaExhausted(accountID, runErr.Error())
			return
		case protocol.AccountActionCooldown:
			pool.MarkCooldown(accountID, de.Code+": "+runErr.Error(), 0)
			return
		case protocol.AccountActionShortCooldown:
			pool.MarkCooldown(accountID, de.Code+": "+runErr.Error(), 2)
			return
		}
	}
}

// handleExtBridgeEvent consumes live push events emitted by the Chrome MV3 extension
// (such as account.discovered when the user signs into a new Gemini /u/<n> account,
// or worker.contractAlert when DOM selectors drift).
func (s *Server) handleExtBridgeEvent(ev extbridge.EventRecord) {
	if s == nil {
		return
	}
	switch ev.Event {
	case "worker.contractAlert":
		s.recordDOMContractAlert(ev)
		return
	case "worker.contractResolved":
		s.resolveDOMContractAlert(ev)
		return
	case "account.discovered":
		if len(ev.Payload) == 0 {
			return
		}
		var res protocol.AccountProbeResult
		if err := json.Unmarshal(ev.Payload, &res); err != nil {
			return
		}
		if res.AuthUser < 0 || res.AuthUser > protocol.MaxAuthUserSlot {
			return
		}
		if strings.TrimSpace(ev.ProfileID) != "" {
			res.ProfileID = strings.TrimSpace(ev.ProfileID)
		}
		if res.CheckedAt == "" {
			res.CheckedAt = time.Now().UTC().Format(time.RFC3339)
		}
		_, _, _ = s.resolveAccountPool().ApplyDiscovery(res)
	}
}

// registerAccountPoolRoutes mounts all WebLLM multi-account pool REST endpoints onto mux.
func (s *Server) registerAccountPoolRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/accounts/webllm", s.withAuth(s.handleAccountPoolRoot))
	mux.HandleFunc("/api/accounts/webllm/", s.withAuth(s.handleAccountPoolItem))
	mux.HandleFunc("/api/accounts/webllm/delete", s.withAuth(s.handleAccountPoolDelete))
	mux.HandleFunc("/api/accounts/webllm/switch", s.withAuth(s.handleAccountPoolSwitch))
	mux.HandleFunc("/api/accounts/webllm/policy", s.withAuth(s.handleAccountPoolPolicy))
	mux.HandleFunc("/api/accounts/webllm/probe", s.withAuth(s.handleAccountPoolProbe))
	mux.HandleFunc("/api/accounts/webllm/scan", s.withAuth(s.handleAccountPoolScan))
	mux.HandleFunc("/api/accounts/webllm/open", s.withAuth(s.handleAccountPoolOpen))
	mux.HandleFunc("/api/accounts/webllm/batch", s.withAuth(s.handleAccountPoolBatch))
	mux.HandleFunc("/api/accounts/webllm/export", s.withAuth(s.handleAccountPoolExport))
	mux.HandleFunc("/api/accounts/webllm/import", s.withAuth(s.handleAccountPoolImport))
	mux.HandleFunc("/api/accounts/webllm/profiles", s.withAuth(s.handleAccountPoolProfiles))
	mux.HandleFunc("/api/accounts/webllm/profiles/launch", s.withAuth(s.handleAccountPoolLaunchProfile))
	mux.HandleFunc("/api/accounts/webllm/wake", s.withAuth(s.handleAccountPoolWake))
	mux.HandleFunc("/api/accounts/webllm/bind", s.withAuth(s.handleAccountPoolBind))
	mux.HandleFunc("/api/accounts/webllm/release", s.withAuth(s.handleAccountPoolRelease))
	mux.HandleFunc("/api/accounts/webllm/clear-cooldown", s.withAuth(s.handleAccountPoolClearCooldown))
	mux.HandleFunc("/api/accounts/webllm/clear-draft", s.withAuth(s.handleAccountPoolClearDraft))
}

func writeAccountPoolErr(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if de, ok := protocol.AsDomainError(err); ok {
		status := de.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		code := strings.TrimSpace(de.Code)
		if code == "" {
			code = "ACCOUNT_POOL_ERROR"
		}
		writeErr(w, status, code, de.Error())
		return
	}
	msg := err.Error()
	code, _, hasCode := strings.Cut(msg, ":")
	code = strings.TrimSpace(code)
	if !hasCode || strings.Contains(code, " ") {
		code = "ACCOUNT_POOL_ERROR"
	}
	status := http.StatusBadRequest
	switch code {
	case "ACCOUNT_NOT_FOUND":
		status = http.StatusNotFound
	case "ACCOUNT_AT_CAPACITY", "NO_HEALTHY_ACCOUNT", "NO_PAID_ACCOUNT", "ACCOUNT_UNAVAILABLE", "ACCOUNT_DISABLED", "AUTO_FAILOVER_DISABLED":
		status = http.StatusConflict
	case "EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "EXT_BRIDGE_UNAVAILABLE":
		status = http.StatusServiceUnavailable
	case "EXT_TIMEOUT":
		status = http.StatusGatewayTimeout
	}
	writeErr(w, status, code, msg)
}

func (s *Server) handleAccountPoolRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeOK(w, s.accountPoolSnapshot())

	case http.MethodPost:
		var rawMap map[string]json.RawMessage
		if !readPost(w, r, &rawMap, 256<<10) {
			return
		}
		rawBytes, err := json.Marshal(rawMap)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}
		var req protocol.AccountUpsertRequest
		if err := json.Unmarshal(rawBytes, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}
		if _, ok := rawMap["tags"]; ok {
			req.HasTags = true
		}
		acct, err := s.resolveAccountPool().Upsert(req)
		if err != nil {
			writeAccountPoolErr(w, err)
			return
		}
		writeOK(w, protocol.AccountUpsertResponse{
			Account:  acct,
			Snapshot: s.accountPoolSnapshot(),
		})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or POST required")
	}
}

func (s *Server) handleAccountPoolItem(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimPrefix(r.URL.Path, "/api/accounts/webllm/")
	rawID = strings.Trim(rawID, "/")
	if rawID == "" || strings.Contains(rawID, "/") {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "invalid account path")
		return
	}
	id, err := url.PathUnescape(rawID)
	if err != nil {
		id = rawID
	}

	switch r.Method {
	case http.MethodGet:
		acct, ok := s.resolveAccountPool().Get(id)
		if !ok {
			writeErr(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", fmt.Sprintf("account %q not found", id))
			return
		}
		writeOK(w, acct.DisplayView())

	case http.MethodDelete:
		if err := s.resolveAccountPool().Delete(id); err != nil {
			writeAccountPoolErr(w, err)
			return
		}
		writeOK(w, protocol.AccountDeleteResponse{
			DeletedID: id,
			Snapshot:  s.accountPoolSnapshot(),
		})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET or DELETE required")
	}
}

func (s *Server) handleAccountPoolDelete(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountDeleteRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "id is required")
		return
	}
	if err := s.resolveAccountPool().Delete(req.ID); err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountDeleteResponse{
		DeletedID: req.ID,
		Snapshot:  s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolSwitch(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountSwitchRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if strings.TrimSpace(req.AccountID) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "accountId is required")
		return
	}
	acct, err := s.resolveAccountPool().SwitchActive(req.AccountID)
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountSwitchResponse{
		Account:  acct,
		Snapshot: s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolPolicy(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountPolicyUpdateRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	pol, err := s.resolveAccountPool().UpdatePolicy(req)
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountPolicyUpdateResponse{
		Policy:   pol,
		Snapshot: s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolProbe(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountProbeRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}

	pool := s.resolveAccountPool()
	needAutoSwitch := pool.ActiveNeedsPaidPromotion()
	type probeTarget struct {
		accountID string
		profileID string
		authUser  int
	}
	var targets []probeTarget

	switch {
	case req.AccountID != "":
		acct, ok := pool.Get(req.AccountID)
		if !ok {
			writeErr(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", fmt.Sprintf("account %q not found", req.AccountID))
			return
		}
		targets = append(targets, probeTarget{accountID: acct.ID, profileID: acct.ProfileID, authUser: acct.AuthUser})
	case len(req.IDs) > 0:
		for _, id := range req.IDs {
			if acct, ok := pool.Get(id); ok {
				targets = append(targets, probeTarget{accountID: acct.ID, profileID: acct.ProfileID, authUser: acct.AuthUser})
			}
		}
	case req.AuthUser != nil && !req.All:
		if *req.AuthUser < 0 || *req.AuthUser > protocol.MaxAuthUserSlot {
			writeErr(w, http.StatusBadRequest, "INVALID_AUTH_USER", "authUser out of range")
			return
		}
		acctID := ""
		profID := ""
		if existing, ok := pool.GetByAuthUser(*req.AuthUser); ok {
			acctID = existing.ID
			profID = existing.ProfileID
		}
		targets = append(targets, probeTarget{accountID: acctID, profileID: profID, authUser: *req.AuthUser})
	default:
		for _, acct := range pool.List() {
			targets = append(targets, probeTarget{accountID: acct.ID, profileID: acct.ProfileID, authUser: acct.AuthUser})
		}
	}

	if !br.Status().Connected {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}

	results := make([]protocol.AccountProbeResult, 0, len(targets))
	for _, tgt := range targets {
		if !isProfileConnected(br, tgt.profileID) {
			results = append(results, protocol.AccountProbeResult{
				AccountID: tgt.accountID, ProfileID: tgt.profileID, AuthUser: tgt.authUser,
				CheckedAt: time.Now().UTC().Format(time.RFC3339), Error: "EXT_NOT_CONNECTED",
			})
			continue
		}
		ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
		raw, err := callExtWithProfile(ctx, br, nonEmptyStr(tgt.profileID, "default"), "accounts.probe", map[string]any{
			"authUser": tgt.authUser,
		})
		cancel()

		res := protocol.AccountProbeResult{
			AccountID: tgt.accountID,
			ProfileID: tgt.profileID,
			AuthUser:  tgt.authUser,
			CheckedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err != nil {
			res.Error = err.Error()
		} else {
			if uErr := json.Unmarshal(raw, &res); uErr != nil {
				res.Error = "invalid probe response: " + uErr.Error()
			}
			res.AccountID = tgt.accountID
			if strings.TrimSpace(res.ProfileID) == "" {
				res.ProfileID = tgt.profileID
			}
			if res.CheckedAt == "" {
				res.CheckedAt = time.Now().UTC().Format(time.RFC3339)
			}
		}
		if nonEmptyStr(res.ProfileID, "default") != nonEmptyStr(tgt.profileID, "default") {
			res.Error = "ACCOUNT_PROFILE_MISMATCH"
		} else if res.AuthUser != tgt.authUser {
			res.Error = "AUTH_USER_MISMATCH"
		}
		// Attribute a conflicting response to the requested slot, even for a probe by authUser alone.
		probe := res
		probe.ProfileID, probe.AuthUser = tgt.profileID, tgt.authUser
		if updatedAcct, _, applyErr := pool.ApplyProbeResult(probe, tgt.accountID == ""); applyErr != nil {
			res.Error, _, _ = strings.Cut(applyErr.Error(), ":")
		} else if updatedAcct.ID != "" {
			res.AccountID = updatedAcct.ID
		}
		results = append(results, res)
	}
	pool.PromoteBestPaidActive(needAutoSwitch)

	writeOK(w, protocol.AccountProbeResponse{
		Results:  results,
		Snapshot: s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolScan(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountScanRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	br := s.resolveAccountExtBridge()
	if br == nil || !br.Status().Connected {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}
	maxSlot := req.MaxSlot
	if maxSlot <= 0 {
		maxSlot = 4
	}
	if maxSlot > 9 {
		maxSlot = 9
	}
	shouldImport := true
	if req.Import != nil {
		shouldImport = *req.Import
	}

	targetProfiles := []string{}
	if pid := strings.TrimSpace(req.ProfileID); pid != "" {
		targetProfiles = append(targetProfiles, pid)
	} else {
		st := br.Status()
		if len(st.Profiles) > 0 {
			for _, cp := range st.Profiles {
				targetProfiles = append(targetProfiles, cp.ProfileID)
			}
		} else {
			targetProfiles = append(targetProfiles, "")
		}
	}

	pool := s.resolveAccountPool()
	type scanSlot struct {
		profile string
		user    int
	}
	registered := make(map[scanSlot]string)
	for _, a := range pool.List() {
		registered[scanSlot{nonEmptyStr(a.ProfileID, "default"), a.AuthUser}] = a.ID
	}
	var discoveredAll []protocol.AccountProbeResult
	totalScanned := 0
	stoppedReasons := []string{}
	for _, pid := range targetProfiles {
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(maxSlot+2)*25*time.Second)
		raw, err := callExtWithProfile(ctx, br, pid, "accounts.scan", map[string]any{
			"maxSlot": maxSlot,
		})
		cancel()
		if err != nil {
			if len(targetProfiles) == 1 {
				writeErr(w, http.StatusBadGateway, "EXT_SCAN_FAILED", err.Error())
				return
			}
			continue
		}
		var extResp struct {
			Accounts      []protocol.AccountProbeResult `json:"accounts"`
			ScannedCount  int                           `json:"scannedCount"`
			StoppedReason string                        `json:"stoppedReason"`
		}
		if err := json.Unmarshal(raw, &extResp); err != nil {
			if len(targetProfiles) == 1 {
				writeErr(w, http.StatusBadGateway, "INVALID_EXT_RESPONSE", err.Error())
				return
			}
			continue
		}
		totalScanned += extResp.ScannedCount
		if extResp.StoppedReason != "" {
			stoppedReasons = append(stoppedReasons, extResp.StoppedReason)
		}
		for _, item := range extResp.Accounts {
			if reported := strings.TrimSpace(item.ProfileID); reported != "" && reported != nonEmptyStr(pid, "default") {
				item.Error = "ACCOUNT_PROFILE_MISMATCH"
			}
			item.AccountID, item.ProfileID = "", pid
			// Empty tail slots are normal. Only invalidate the original registration for this profile.
			if item.BindingMismatch() != "" || item.Error == "GEMINI_LOGIN_REQUIRED" {
				item.AccountID = registered[scanSlot{nonEmptyStr(pid, "default"), item.AuthUser}]
				if item.AccountID == "" {
					continue
				}
			}
			discoveredAll = append(discoveredAll, item)
		}
	}

	needAutoSwitch := pool.ActiveNeedsPaidPromotion()
	added := 0
	updated := 0
	if shouldImport {
		for i := range discoveredAll {
			item := discoveredAll[i]
			if !item.SignedIn && !item.Captcha && item.Error != "GEMINI_LANDING_PAGE" && item.Error != "GEMINI_LOGIN_REQUIRED" && item.BindingMismatch() == "" {
				continue
			}
			acct, created, applyErr := pool.ApplyProbeResult(item, true)
			if applyErr != nil {
				discoveredAll[i].Error, _, _ = strings.Cut(applyErr.Error(), ":")
				continue
			}
			if acct.ID == "" {
				continue
			}
			discoveredAll[i].AccountID = acct.ID
			if item.Error == "GEMINI_LOGIN_REQUIRED" {
				continue
			}
			if created {
				added++
			} else {
				updated++
			}
		}
		pool.PromoteBestPaidActive(needAutoSwitch)
	}

	writeOK(w, protocol.AccountScanResponse{
		Discovered:    discoveredAll,
		ScannedCount:  totalScanned,
		StoppedReason: strings.Join(stoppedReasons, "; "),
		Added:         added,
		Updated:       updated,
		Snapshot:      s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolOpen(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountOpenRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}

	pool := s.resolveAccountPool()
	authUser := 0
	profileID := ""
	accountID := strings.TrimSpace(req.AccountID)
	if accountID != "" {
		acct, ok := pool.Get(accountID)
		if !ok {
			writeErr(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", fmt.Sprintf("account %q not found", accountID))
			return
		}
		authUser = acct.AuthUser
		profileID = acct.ProfileID
	} else if req.AuthUser != nil {
		if *req.AuthUser < 0 || *req.AuthUser > protocol.MaxAuthUserSlot {
			writeErr(w, http.StatusBadRequest, "INVALID_AUTH_USER", "authUser out of range")
			return
		}
		authUser = *req.AuthUser
	} else if activeID := pool.Policy().ActiveAccountID; activeID != "" {
		if acct, ok := pool.Get(activeID); ok {
			accountID = acct.ID
			authUser = acct.AuthUser
			profileID = acct.ProfileID
		}
	}

	focused := req.Focused == nil || *req.Focused
	if focused && profileID != "" && !isProfileConnected(br, profileID) {
		s.ensureProfileConnected(r.Context(), profileID)
	}
	if !br.Status().Connected || !isProfileConnected(br, profileID) {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	raw, err := callExtWithProfile(ctx, br, profileID, "accounts.open", map[string]any{
		"authUser": authUser,
		"focused":  focused,
	})
	cancel()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "EXT_OPEN_FAILED", err.Error())
		return
	}

	resp := protocol.AccountOpenResponse{
		AccountID: accountID,
		ProfileID: profileID,
		AuthUser:  authUser,
		URL:       protocol.GeminiURLForAuthUser(authUser),
	}
	_ = json.Unmarshal(raw, &resp)
	resp.AccountID = accountID
	resp.ProfileID = profileID
	resp.AuthUser = authUser
	if resp.URL == "" {
		resp.URL = protocol.GeminiURLForAuthUser(authUser)
	}
	writeOK(w, resp)
}

func (s *Server) handleAccountPoolBatch(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountBatchRequest
	if !readPost(w, r, &req, 64<<10) {
		return
	}
	affected, err := s.resolveAccountPool().BatchAction(req.IDs, req.Action, req.Tag)
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountBatchResponse{
		Action:   req.Action,
		Affected: affected,
		Snapshot: s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	raw, err := s.resolveAccountPool().ExportJSON()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "EXPORT_FAILED", err.Error())
		return
	}
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="webllm-accounts.json"`)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	var payload protocol.AccountPoolExport
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeErr(w, http.StatusInternalServerError, "EXPORT_FAILED", err.Error())
		return
	}
	writeOK(w, payload)
}

func (s *Server) handleAccountPoolImport(w http.ResponseWriter, r *http.Request) {
	var envelope struct {
		Raw           string                   `json:"raw,omitempty"`
		Policy        *protocol.PoolPolicy     `json:"policy,omitempty"`
		Accounts      []protocol.WebLLMAccount `json:"accounts,omitempty"`
		ReplacePolicy bool                     `json:"replacePolicy,omitempty"`
	}
	if !readPost(w, r, &envelope, 1<<20) {
		return
	}
	pool := s.resolveAccountPool()
	var added, updated, skipped int
	var err error
	if strings.TrimSpace(envelope.Raw) != "" {
		added, updated, skipped, err = pool.ImportJSON([]byte(envelope.Raw))
	} else {
		added, updated, skipped, err = pool.Import(protocol.AccountPoolImportRequest{
			Policy:        envelope.Policy,
			Accounts:      envelope.Accounts,
			ReplacePolicy: envelope.ReplacePolicy,
		})
	}
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountPoolImportResponse{
		Added:    added,
		Updated:  updated,
		Skipped:  skipped,
		Snapshot: s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolBind(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountBindWorkerRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if strings.TrimSpace(req.Slot) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "slot is required")
		return
	}
	acct, _, err := s.selectWebLLMAccountForSlot(req.Slot, req.PreferredAccountID)
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, protocol.AccountBindWorkerResponse{
		Slot:      req.Slot,
		Account:   acct.DisplayView(),
		GeminiURL: protocol.GeminiURLForAuthUser(acct.AuthUser),
		Snapshot:  s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolRelease(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountReleaseWorkerRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	if strings.TrimSpace(req.Slot) == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "slot is required")
		return
	}
	s.resolveAccountPool().ReleaseWorker(req.Slot)
	writeOK(w, map[string]any{
		"released": req.Slot,
		"snapshot": s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolClearCooldown(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID   string `json:"accountId"`
		All         bool   `json:"all"`
		RestoreNeon *bool  `json:"restoreNeon,omitempty"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	target := strings.TrimSpace(req.AccountID)
	if !req.All && target == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "accountId or all=true is required")
		return
	}
	if req.All {
		target = ""
	}
	restoreNeon := true
	if req.RestoreNeon != nil {
		restoreNeon = *req.RestoreNeon
	}
	cleared, err := s.resolveAccountPool().ClearCooldown(target, restoreNeon)
	if err != nil {
		writeAccountPoolErr(w, err)
		return
	}
	writeOK(w, map[string]any{
		"cleared":  cleared,
		"snapshot": s.accountPoolSnapshot(),
	})
}

func (s *Server) handleAccountPoolClearDraft(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"accountId"`
	}
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "accountId is required")
		return
	}
	acct, ok := s.resolveAccountPool().Get(accountID)
	if !ok {
		writeErr(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", fmt.Sprintf("account %q not found", accountID))
		return
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_NOT_CONNECTED", "WebNeon Chrome extension is not connected")
		return
	}
	profID := nonEmptyStr(acct.ProfileID, "default")
	if !isProfileConnected(br, profID) && profID != "default" {
		s.ensureProfileConnected(r.Context(), profID)
	}
	if !isProfileConnected(br, profID) {
		writeErr(w, http.StatusServiceUnavailable, "EXT_PROFILE_NOT_CONNECTED", fmt.Sprintf("profile %q is offline", profID))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	clearedSlots := 0
	closedSlots := 0
	if pingRaw, err := callExtWithProfile(ctx, br, profID, "ping", map[string]any{}); err == nil {
		var pingResp struct {
			Slots map[string]struct {
				AuthUser    int    `json:"authUser"`
				Generation  int64  `json:"generation"`
				DraftReview string `json:"draftReview"`
			} `json:"slots"`
		}
		if json.Unmarshal(pingRaw, &pingResp) == nil {
			for slotName, info := range pingResp.Slots {
				if info.AuthUser != acct.AuthUser {
					continue
				}
				if info.DraftReview == "EDITOR_DRAFT_RETAINED" || info.DraftReview == "EDITOR_CHANGED" {
					if _, err := callExtWithProfile(ctx, br, profID, "worker.clearDraft", map[string]any{"slot": slotName}); err == nil {
						clearedSlots++
					}
					if _, err := callExtWithProfile(ctx, br, profID, "worker.close", map[string]any{
						"slot":       slotName,
						"generation": info.Generation,
						"reviewed":   true,
						"recycle":    false,
					}); err == nil {
						closedSlots++
					}
				}
			}
		}
	}
	// If no retained draft slot existed, open a temporary /app tab, clear the persisted draft, and close it.
	if clearedSlots == 0 {
		tempSlot := fmt.Sprintf("clear-draft-%s-%d", acct.ID, time.Now().UnixNano())
		if openRaw, err := callExtWithProfile(ctx, br, profID, "worker.open", map[string]any{
			"slot":        tempSlot,
			"url":         protocol.GeminiURLForAuthUser(acct.AuthUser),
			"authUser":    acct.AuthUser,
			"windowState": "minimized",
			"freshWorker": true,
		}); err == nil {
			var opened struct {
				Generation int64 `json:"generation"`
			}
			_ = json.Unmarshal(openRaw, &opened)
			if _, err := callExtWithProfile(ctx, br, profID, "worker.clearDraft", map[string]any{"slot": tempSlot}); err == nil {
				clearedSlots++
			}
			_, _ = callExtWithProfile(ctx, br, profID, "worker.close", map[string]any{
				"slot":       tempSlot,
				"generation": opened.Generation,
				"reviewed":   true,
				"recycle":    false,
			})
		}
	}
	writeOK(w, map[string]any{
		"accountId":    acct.ID,
		"profileId":    profID,
		"clearedSlots": clearedSlots,
		"closedSlots":  closedSlots,
		"snapshot":     s.accountPoolSnapshot(),
	})
}
