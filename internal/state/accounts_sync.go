package state

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

// ApplyProbeResult ingests a browser probe result into an existing account or adds a discovered account.
func (p *AccountPool) ApplyProbeResult(res protocol.AccountProbeResult, upsertByAuthUser bool) (protocol.WebLLMAccount, bool, error) {
	return p.applyProbeResult(res, upsertByAuthUser, false)
}

func (p *AccountPool) ApplyDiscovery(res protocol.AccountProbeResult) (protocol.WebLLMAccount, bool, error) {
	if !res.SignedIn || res.Captcha || res.Error != "" || strings.TrimSpace(res.Email) == "" {
		return protocol.WebLLMAccount{}, false, nil
	}
	res.AccountID = ""
	return p.applyProbeResult(res, true, true)
}

// Keep the original identity and live turn leases. Only a matching browser probe can restore eligibility.
func (p *AccountPool) invalidateBindingLocked(idx int, code, checkedAt string) (protocol.WebLLMAccount, bool, error) {
	var view protocol.WebLLMAccount
	if idx >= 0 {
		a := &p.accounts[idx]
		a.BindingError, a.LastError, a.LastCheckedAt = code, code, checkedAt
		a.IsNeon, a.Layout, a.VerifiedConcurrency, a.LastVerifiedAt = false, "", 0, ""
		if a.Enabled {
			a.Status = protocol.AccountStatusNeedsLogin
		}
		for slot, lease := range p.slotBindings {
			if lease.AccountID == a.ID && !lease.LastTouch.IsZero() {
				delete(p.slotBindings, slot)
			}
		}
		view = p.computeViewLocked(*a, p.workersForAccountLocked(a.ID))
		if err := p.saveLocked(); err != nil {
			return view, false, fmt.Errorf("%s: cannot persist invalid binding: %w", code, err)
		}
	}
	return view, false, fmt.Errorf("%s: verify the original browser account and probe again", code)
}

func (p *AccountPool) applyProbeResult(res protocol.AccountProbeResult, upsertByAuthUser, passive bool) (protocol.WebLLMAccount, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	nowStr := strings.TrimSpace(res.CheckedAt)
	if nowStr == "" {
		nowStr = p.now().UTC().Format(time.RFC3339)
	}

	resProfile := normalizeProfileID(res.ProfileID)
	res.Email = strings.TrimSpace(res.Email)
	// A redirected probe may report another known email. Invalidate the requested slot only.
	idx := p.indexByProfileAuthUserLocked(resProfile, res.AuthUser)
	if res.AccountID != "" {
		idx = p.indexByIDLocked(res.AccountID)
		if idx < 0 {
			return protocol.WebLLMAccount{}, false, fmt.Errorf("ACCOUNT_NOT_FOUND: probe target no longer exists")
		}
	}
	// An earlier slot in a long scan can finish before a newer, targeted verification.
	if idx >= 0 && upsertByAuthUser && !passive && res.CheckedAt != "" {
		last, _ := time.Parse(time.RFC3339, p.accounts[idx].LastCheckedAt)
		if checked, err := time.Parse(time.RFC3339, nowStr); err == nil && checked.Before(last) {
			return protocol.WebLLMAccount{}, false, nil
		}
	}
	if code := res.BindingMismatch(); code != "" {
		return p.invalidateBindingLocked(idx, code, nowStr)
	}
	if idx < 0 && res.Email != "" {
		idx = p.indexByEmailLocked(res.Email)
		if idx >= 0 {
			a := &p.accounts[idx]
			if passive {
				return a.DisplayView(), false, nil
			}
			// A newly configured, unused default slot may first be located by an explicit scan.
			if upsertByAuthUser && res.SignedIn && res.Error == "" && !res.Captcha &&
				a.ProfileID == "" && a.LastCheckedAt == "" && !a.IsNeon && !a.VerificationRequired && a.BindingError == "" &&
				res.AuthUser >= 0 && res.AuthUser <= protocol.MaxAuthUserSlot && len(p.workersForAccountLocked(a.ID)) == 0 {
				a.Label = replaceAuthUserSlotSuffix(a.Label, a.AuthUser, res.AuthUser)
				a.ProfileID, a.AuthUser = resProfile, res.AuthUser
			}
		}
	}
	if idx >= 0 {
		a := &p.accounts[idx]
		switch {
		case a.ProfileID != resProfile:
			return p.invalidateBindingLocked(idx, "ACCOUNT_PROFILE_MISMATCH", nowStr)
		case a.AuthUser != res.AuthUser:
			return p.invalidateBindingLocked(idx, "AUTH_USER_MISMATCH", nowStr)
		case a.Email != "" && res.Email != "" && !strings.EqualFold(a.Email, res.Email):
			return p.invalidateBindingLocked(idx, "ACCOUNT_EMAIL_MISMATCH", nowStr)
		}
		if passive {
			if a.BindingError != "" || a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted || a.VerificationRequired {
				return a.DisplayView(), false, nil
			}
			res.IsNeon = res.IsNeon || a.IsNeon
		}
		if a.BindingError != "" {
			// A delayed result from before the conflict cannot establish the current binding.
			failedAt, _ := time.Parse(time.RFC3339, a.LastCheckedAt)
			probedAt, err := time.Parse(time.RFC3339, nowStr)
			if err != nil || probedAt.Before(failedAt) || res.ActualAuthUser == nil || res.Email == "" ||
				!res.SignedIn || res.Captcha || res.Error != "" || res.QuotaExhausted || !res.IsNeon || strings.TrimSpace(res.Layout) == "" {
				return a.DisplayView(), false, fmt.Errorf("%s: a successful identity probe is required", a.BindingError)
			}
			a.BindingError, a.LastError = "", ""
		}
	}

	created := false
	if idx < 0 {
		if !upsertByAuthUser || !res.SignedIn {
			return protocol.WebLLMAccount{}, false, nil
		}
		label := strings.TrimSpace(res.DisplayName)
		if label != "" {
			if resProfile != "" {
				label = fmt.Sprintf("[%s] %s (u/%d)", resProfile, label, res.AuthUser)
			} else {
				label = fmt.Sprintf("%s (u/%d)", label, res.AuthUser)
			}
		} else {
			label = defaultAccountLabelForProfile(res.Email, resProfile, res.AuthUser)
		}
		acct := sanitizeStoredAccount(protocol.WebLLMAccount{
			ID:           p.nextIDForProfileAuthUserLocked(resProfile, res.AuthUser),
			Label:        label,
			Email:        strings.TrimSpace(res.Email),
			ProfileID:    resProfile,
			AuthUser:     res.AuthUser,
			Status:       protocol.AccountStatusReady,
			Priority:     10 + res.AuthUser*10,
			Enabled:      true,
			Plan:         protocol.NormalizeAccountPlan(res.Plan),
			PlanEvidence: strings.TrimSpace(res.PlanEvidence),
			IsNeon:       res.IsNeon,
		})
		p.accounts = append(p.accounts, acct)
		idx = len(p.accounts) - 1
		created = true
		if p.policy.ActiveAccountID == "" {
			p.policy.ActiveAccountID = acct.ID
		}
	}

	a := &p.accounts[idx]
	a.LastCheckedAt = nowStr
	if res.Error == "GEMINI_LOGIN_REQUIRED" || (!res.SignedIn && !res.Captcha && res.Error == "") {
		a.IsNeon, a.Layout, a.VerifiedConcurrency, a.LastVerifiedAt = false, "", 0, ""
	}
	if strings.TrimSpace(res.Email) != "" {
		a.Email = strings.TrimSpace(res.Email)
		if a.Label == "" || strings.HasPrefix(a.Label, "Slot ") || a.Label == "Default Slot (u/0)" {
			if strings.TrimSpace(res.DisplayName) != "" {
				a.Label = fmt.Sprintf("%s (u/%d)", strings.TrimSpace(res.DisplayName), a.AuthUser)
			}
		}
	}
	if res.Error == "" && res.SignedIn && !res.Captcha {
		if !passive || res.Layout != "" {
			a.Layout = res.Layout
		}
		probedPlan := protocol.NormalizeAccountPlan(res.Plan)
		if probedPlan != protocol.AccountPlanUnknown {
			a.Plan = probedPlan
			a.PlanEvidence = strings.TrimSpace(res.PlanEvidence)
		} else if a.Plan == "" {
			a.Plan = protocol.AccountPlanUnknown
		}
		a.IsNeon = res.IsNeon
	}

	if a.Enabled {
		if !passive && (res.Error == "" || res.Error == "GEMINI_LANDING_PAGE" || res.Captcha) {
			a.IntroPage = res.Error == "GEMINI_LANDING_PAGE"
			a.VerificationRequired = res.Captcha
		}
		switch {
		case res.Captcha:
			a.Status = protocol.AccountStatusCooldown
			a.LastError = "Google CAPTCHA (/sorry) detected"
			a.CooldownUntil = p.now().UTC().Add(time.Duration(p.policy.CooldownMinutes) * time.Minute).Format(time.RFC3339)
		case res.Error == "GEMINI_LANDING_PAGE" || res.Error == "GEMINI_LOGIN_REQUIRED":
			a.Status, a.IsNeon, a.LastError = protocol.AccountStatusNeedsLogin, false, res.Error
		case res.Error != "":
			a.LastError = res.Error
		case !res.SignedIn:
			a.Status = protocol.AccountStatusNeedsLogin
			a.LastError = "Chrome slot is not signed in to Gemini"
		case res.QuotaExhausted:
			a.Status = protocol.AccountStatusExhausted
			a.LastError = nonEmptyStr(res.QuotaBanner, "Gemini quota limit banner detected")
			a.CooldownUntil = p.now().UTC().Add(time.Duration(p.policy.CooldownMinutes) * time.Minute).Format(time.RFC3339)
		default:
			a.Status = protocol.AccountStatusReady
			a.CooldownUntil = ""
			a.LastError = ""
		}
	}

	p.promoteBestPaidActiveLocked(false)

	if err := p.saveLocked(); err != nil {
		return protocol.WebLLMAccount{}, created, err
	}
	return p.computeViewLocked(*a, p.workersForAccountLocked(a.ID)).DisplayView(), created, nil
}

// BatchAction applies bulk mutations to selected accounts.
func (p *AccountPool) BatchAction(ids []string, action string, tag string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	action = strings.ToLower(strings.TrimSpace(action))
	tag = strings.TrimSpace(tag)
	if len(ids) == 0 {
		return 0, fmt.Errorf("INVALID_ARGS: ids must not be empty")
	}
	switch action {
	case "enable", "disable", "reset_status", "clear_cooldown", "add_tag", "remove_tag", "delete":
	default:
		return 0, fmt.Errorf("INVALID_ACTION: unsupported batch action %q", action)
	}
	if (action == "add_tag" || action == "remove_tag") && tag == "" {
		return 0, fmt.Errorf("INVALID_ARGS: tag is required for %s", action)
	}

	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			idSet[trimmed] = true
		}
	}

	affected := 0
	if action == "delete" {
		for _, lease := range p.slotBindings {
			if idSet[lease.AccountID] && lease.LastTouch.IsZero() {
				return 0, fmt.Errorf("ACCOUNT_BUSY: running turn")
			}
		}
		kept := make([]protocol.WebLLMAccount, 0, len(p.accounts))
		for _, a := range p.accounts {
			if idSet[a.ID] {
				affected++
				for slot, lease := range p.slotBindings {
					if lease.AccountID == a.ID {
						delete(p.slotBindings, slot)
					}
				}
				continue
			}
			kept = append(kept, a)
		}
		p.accounts = kept
		if p.indexByIDLocked(p.policy.ActiveAccountID) < 0 {
			p.policy.ActiveAccountID = p.pickDefaultActiveIDLocked()
		}
	} else {
		for i := range p.accounts {
			a := &p.accounts[i]
			if !idSet[a.ID] {
				continue
			}
			switch action {
			case "enable":
				a.Enabled = true
				if a.Status == protocol.AccountStatusDisabled {
					a.Status = protocol.AccountStatusReady
				}
				affected++
			case "disable":
				a.Enabled = false
				a.Status = protocol.AccountStatusDisabled
				affected++
			case "reset_status", "clear_cooldown":
				if a.Enabled {
					a.Status = protocol.AccountStatusReady
				}
				a.CooldownUntil = ""
				a.LastError = ""
				a.FailCount = 0
				affected++
			case "add_tag":
				a.Tags = normalizeTags(append(a.Tags, tag))
				affected++
			case "remove_tag":
				var nextTags []string
				for _, t := range a.Tags {
					if !strings.EqualFold(t, tag) {
						nextTags = append(nextTags, t)
					}
				}
				a.Tags = normalizeTags(nextTags)
				affected++
			}
		}
	}

	if affected > 0 {
		if err := p.saveLocked(); err != nil {
			return affected, err
		}
	}
	return affected, nil
}

// ExportJSON returns sanitized JSON bytes of the account pool (zero cookies/tokens).
func (p *AccountPool) ExportJSON() ([]byte, error) {
	p.mu.RLock()
	accounts := make([]protocol.WebLLMAccount, len(p.accounts))
	for i, a := range p.accounts {
		a.ActiveWorkers = nil
		accounts[i] = a.DisplayView()
	}
	payload := protocol.AccountPoolExport{
		Version:    accountPoolSchemaVersion,
		ExportedAt: p.now().UTC().Format(time.RFC3339),
		Policy:     p.policy,
		Accounts:   accounts,
	}
	p.mu.RUnlock()
	return json.MarshalIndent(payload, "", "  ")
}

// ImportJSON parses an exported JSON payload and merges deduplicated accounts into the pool.
func (p *AccountPool) ImportJSON(raw []byte) (added int, updated int, skipped int, err error) {
	var req protocol.AccountPoolImportRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return 0, 0, 0, fmt.Errorf("INVALID_JSON: %w", err)
	}
	return p.Import(req)
}

// Import merges accounts deduplicated by ID -> Email -> AuthUser, never storing secrets.
func (p *AccountPool) Import(req protocol.AccountPoolImportRequest) (added int, updated int, skipped int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, rawAcct := range req.Accounts {
		acct := sanitizeStoredAccount(rawAcct)
		if acct.AuthUser < 0 || acct.AuthUser > protocol.MaxAuthUserSlot {
			skipped++
			continue
		}

		idx := -1
		if acct.ID != "" {
			idx = p.indexByIDLocked(acct.ID)
		}
		if idx < 0 && acct.Email != "" {
			idx = p.indexByEmailLocked(acct.Email)
		}
		if idx < 0 {
			idx = p.indexByProfileAuthUserLocked(acct.ProfileID, acct.AuthUser)
		}

		if idx >= 0 {
			cur := &p.accounts[idx]
			if cur.BindingError != "" && (acct.ProfileID != cur.ProfileID || acct.AuthUser != cur.AuthUser || (acct.Email != "" && !strings.EqualFold(acct.Email, cur.Email))) {
				skipped++
				continue
			}
			if acct.BindingError != "" {
				cur.BindingError, cur.LastCheckedAt = acct.BindingError, acct.LastCheckedAt
				cur.Layout, cur.IsNeon = "", false
			}
			if cur.AuthUser != acct.AuthUser || (acct.Email != "" && !strings.EqualFold(cur.Email, acct.Email)) {
				cur.Layout = ""
			}
			if acct.Label != "" {
				cur.Label = acct.Label
			}
			if acct.Email != "" {
				cur.Email = acct.Email
			}
			cur.AuthUser = acct.AuthUser
			if acct.Priority > 0 {
				cur.Priority = acct.Priority
			}
			if len(acct.Tags) > 0 {
				cur.Tags = normalizeTags(append(cur.Tags, acct.Tags...))
			}
			if acct.Notes != "" {
				cur.Notes = acct.Notes
			}
			if acct.Plan != "" && acct.Plan != protocol.AccountPlanUnknown {
				cur.Plan = acct.Plan
				if acct.PlanEvidence != "" {
					cur.PlanEvidence = acct.PlanEvidence
				}
			}
			if acct.IsNeon && cur.BindingError == "" {
				cur.IsNeon = true
			}
			cur.Enabled = acct.Enabled
			cur.Status = normalizePersistedStatus(acct.Status, cur.Enabled)
			updated++
		} else {
			if acct.ID == "" {
				acct.ID = p.nextIDForProfileAuthUserLocked(acct.ProfileID, acct.AuthUser)
			}
			p.accounts = append(p.accounts, acct)
			added++
		}
	}

	if req.ReplacePolicy && req.Policy != nil {
		p.policy = sanitizePolicy(*req.Policy)
	}
	if p.indexByIDLocked(p.policy.ActiveAccountID) < 0 {
		p.policy.ActiveAccountID = p.pickDefaultActiveIDLocked()
	}
	if err := p.saveLocked(); err != nil {
		return added, updated, skipped, err
	}
	return added, updated, skipped, nil
}
