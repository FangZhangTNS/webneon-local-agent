package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
)

func applyBridgeOptions(req *bridgeRunRequest) error {
	if req.WithAgents != nil && *req.WithAgents && req.ProbeLanes != 0 {
		return errors.New("capacity probes cannot inject local rules")
	}
	const maxDuration = time.Duration(1<<63 - 1)
	if req.BudgetMs < 0 || req.BudgetMs > maxDuration.Milliseconds() || (req.BudgetMs != 0 && req.DeadlineUnixMs != 0) {
		return errors.New("budgetMs must be positive and cannot accompany deadlineUnixMs")
	}
	if req.BudgetMs > 0 {
		req.DeadlineUnixMs = time.Now().Add(time.Duration(req.BudgetMs) * time.Millisecond).UnixMilli()
	}
	for _, s := range []int{req.WaitSlotSec, req.IdleTimeoutSec, req.StepTimeoutSec} {
		if s < 0 || int64(s) > int64(maxDuration/time.Second) {
			return errors.New("timeout is outside the supported range")
		}
	}
	switch req.Preset {
	case "":
		return nil
	case "ask", "review", "edit":
		if req.Mode != "" && req.Mode != "sandbox" {
			return errors.New("preset requires sandbox mode")
		}
		req.Mode, req.Clean, req.RestrictRoot = "sandbox", true, true
		req.ReadOnly = req.ReadOnly || req.Preset != "edit"
	case "shell":
		if req.Mode != "" && req.Mode != "ssh" {
			return errors.New("shell preset requires ssh mode")
		}
		req.Mode = "ssh"
	default:
		return errors.New("unknown preset: use ask, review, edit or shell")
	}
	// Resume uses a recorded URL and a fresh worker; only non-preset jobs may name a slot.
	if req.Slot != "" {
		return errors.New("slot conflicts with preset")
	}
	if strings.TrimSpace(req.ResumedFrom) == "" && (req.Steer || req.GeminiURL != "") {
		return errors.New("a new preset task requires a fresh conversation")
	}
	req.Ephemeral = true
	return nil
}

func checkPresetShell(req bridgeRunRequest) error {
	if req.Preset == "shell" && !req.ReadOnly {
		if _, _, err := shellbridge.DetectHostShell(); err != nil {
			return protocol.NewDomainError("SHELL_UNAVAILABLE", http.StatusServiceUnavailable, false, "", "Make Git Bash or PowerShell available to the service, then check doctor --ready --preset shell.", err)
		}
	}
	return nil
}

// Admission checks the same selection logic as dispatch without creating a lease or waking Chrome.
func (s *Server) handleBridgeReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	q := r.URL.Query()
	req := bridgeRunRequest{Preset: strings.TrimSpace(q.Get("preset"))}
	if err := applyBridgeOptions(&req); err != nil {
		writeErr(w, 400, "INVALID_ARGS", err.Error())
		return
	}
	report := protocol.BridgeReadiness{Preset: req.Preset, Tools: shellbridge.ToolNames(req.Preset), Running: true}
	fail := func(code, hint string) { report.Code, report.Hint = code, hint; writeOK(w, report) }
	if s.direct == nil || s.direct.SQLite() == nil || s.direct.SQLite().CheckReady(r.Context()) != nil {
		fail("STORE_UNAVAILABLE", "Check the data directory and run wla doctor.")
		return
	}
	if s.approvals != nil && s.approvals.Policy().Mode == approval.ModeReadOnly && (req.Preset == "edit" || req.Preset == "shell") {
		fail("READ_ONLY_POLICY", "Use --preset review or inspect wla security status.")
		return
	}
	if err := checkPresetShell(req); err != nil {
		report.Tools = []string{}
		fail("SHELL_UNAVAILABLE", err.Error())
		return
	}
	if provider := strings.TrimSpace(q.Get("provider")); provider != "" && provider != protocol.BackendWebLLM {
		if s.llmStore == nil {
			fail("PROVIDER_STORE_UNAVAILABLE", "Run wla provider list.")
			return
		}
		if _, _, err := s.llmStore.Resolve(provider); err != nil {
			fail("PROVIDER_UNAVAILABLE", "Check wla provider list and provider credentials.")
			return
		}
		report.Ready = true
		report.Provider = provider
		writeOK(w, report)
		return
	}
	limits := s.profileLimits()
	if len(limits.profiles) == 0 {
		report.ExtensionDir = resolveExtensionDirFunc()
		fail("EXT_NOT_CONNECTED", "Load the unpacked extension at chrome://extensions, then run wla init.")
		return
	}
	acct, err := s.resolveAccountPool().PreviewWorker(q.Get("accountId"), limits.verifiedBuild, limits.limit)
	if err != nil {
		code := bridgeErrorCode(err)
		hint := "Run wla accounts list, then check the selected account with wla accounts probe <id>."
		if code == "EXT_PROFILE_NOT_CONNECTED" {
			hint = "Check the profile and extension build with wla accounts profiles."
		}
		if code == "ACCOUNT_AT_CAPACITY" {
			hint = "Inspect wla ps or queue with --wait-slot 2m."
		}
		fail(code, hint)
		return
	}
	if !acct.IsNeon || acct.Layout == "" || acct.LastCheckedAt == "" {
		fail("ACCOUNT_NOT_VERIFIED", "Run wla accounts probe "+acct.ID+" to check the current layout and task mode.")
		return
	}
	report.AccountID, report.ProfileID = acct.ID, nonEmptyStr(acct.ProfileID, "default")
	report.LastCheckedAt = acct.LastCheckedAt
	report.Ready = true
	writeOK(w, report)
}
