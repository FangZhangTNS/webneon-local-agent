package state

import (
	"fmt"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
)

func (p *AccountPool) bestHealthyPaidIDLocked() string {
	bestIdx := -1
	for i, a := range p.accounts {
		if !p.isHealthyLocked(a) || !protocol.IsPaidAccountPlan(a.Plan) {
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		b := p.accounts[bestIdx]
		if a.IsNeon != b.IsNeon {
			if a.IsNeon {
				bestIdx = i
			}
			continue
		}
		aRank := protocol.AccountPlanRank(a.Plan)
		bRank := protocol.AccountPlanRank(b.Plan)
		if aRank != bRank {
			if aRank > bRank {
				bestIdx = i
			}
			continue
		}
		if a.Priority != b.Priority {
			if a.Priority < b.Priority {
				bestIdx = i
			}
			continue
		}
		if a.AuthUser != b.AuthUser {
			if a.AuthUser < b.AuthUser {
				bestIdx = i
			}
			continue
		}
		if a.ID < b.ID {
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return p.accounts[bestIdx].ID
	}
	return ""
}

func (p *AccountPool) activeNeedsPaidPromotionLocked() bool {
	curIdx := p.indexByIDLocked(p.policy.ActiveAccountID)
	if curIdx < 0 {
		return true
	}
	cur := p.accounts[curIdx]
	curPlan := protocol.NormalizeAccountPlan(cur.Plan)
	return !p.isHealthyLocked(cur) || curPlan == protocol.AccountPlanFree || curPlan == protocol.AccountPlanUnknown
}

// ActiveNeedsPaidPromotion reports whether ActiveAccountID is missing, unhealthy, Free, or Unknown.
func (p *AccountPool) ActiveNeedsPaidPromotion() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.activeNeedsPaidPromotionLocked()
}

// promoteBestPaidActiveLocked only assigns a default active account when ActiveAccountID
// is empty or references a deleted account. Manual account selection is never overridden.
func (p *AccountPool) promoteBestPaidActiveLocked(forceHighest bool) bool {
	_ = forceHighest
	if p.indexByIDLocked(p.policy.ActiveAccountID) >= 0 {
		return false
	}
	nextID := p.pickDefaultActiveIDLocked()
	if nextID == "" || p.policy.ActiveAccountID == nextID {
		return false
	}
	p.policy.ActiveAccountID = nextID
	return true
}

// PromoteBestPaidActive promotes the highest-tier healthy paid account to ActiveAccountID
// if the current active account is Free, Unknown, unhealthy, or missing (or forceHighest is true).
func (p *AccountPool) PromoteBestPaidActive(forceHighest bool) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recoverExpiredLocked(p.now().UTC())
	if !p.promoteBestPaidActiveLocked(forceHighest) {
		return p.policy.ActiveAccountID, false
	}
	_ = p.saveLocked()
	return p.policy.ActiveAccountID, true
}

func (p *AccountPool) pickDefaultActiveIDLocked() string {
	if paidID := p.bestHealthyPaidIDLocked(); paidID != "" {
		return paidID
	}
	for _, a := range p.accounts {
		if p.isHealthyLocked(a) && protocol.NormalizeAccountPlan(a.Plan) != protocol.AccountPlanFree {
			return a.ID
		}
	}
	for _, a := range p.accounts {
		if a.Enabled && protocol.NormalizeAccountPlan(a.Plan) != protocol.AccountPlanFree {
			return a.ID
		}
	}
	for _, a := range p.accounts {
		if a.Enabled {
			return a.ID
		}
	}
	if len(p.accounts) > 0 {
		return p.accounts[0].ID
	}
	return ""
}

func (p *AccountPool) hasExpiredLocked(now time.Time) bool {
	ttl := p.effectiveLeaseTTL()
	for _, lease := range p.slotBindings {
		if !lease.LastTouch.IsZero() && now.Sub(lease.LastTouch) >= ttl {
			return true
		}
	}
	for i := range p.accounts {
		a := &p.accounts[i]
		if !a.Enabled {
			continue
		}
		if (a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted) && a.CooldownUntil != "" {
			if t, err := time.Parse(time.RFC3339, a.CooldownUntil); err == nil && !now.Before(t) {
				return true
			}
		}
	}
	return false
}

func (p *AccountPool) recoverExpiredLocked(now time.Time) bool {
	ttl := p.effectiveLeaseTTL()
	for slot, lease := range p.slotBindings {
		if !lease.LastTouch.IsZero() && now.Sub(lease.LastTouch) >= ttl {
			delete(p.slotBindings, slot)
		}
	}
	changed := false
	for i := range p.accounts {
		a := &p.accounts[i]
		if !a.Enabled {
			continue
		}
		if (a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted) && a.CooldownUntil != "" {
			if t, err := time.Parse(time.RFC3339, a.CooldownUntil); err == nil && !now.Before(t) {
				a.Status = protocol.AccountStatusReady
				if a.VerificationRequired {
					a.Status = protocol.AccountStatusNeedsLogin
				}
				a.CooldownUntil = ""
				changed = true
			}
		}
	}
	return changed
}

func (p *AccountPool) isHealthyLocked(a protocol.WebLLMAccount) bool {
	if !a.Enabled || a.BindingError != "" || a.IntroPage || a.VerificationRequired || a.AuthUser < 0 || a.AuthUser > protocol.MaxAuthUserSlot {
		return false
	}
	switch a.Status {
	case protocol.AccountStatusCooldown, protocol.AccountStatusExhausted, protocol.AccountStatusNeedsLogin, protocol.AccountStatusDisabled:
		return false
	default:
		return true
	}
}

// SelectForWorker chooses an account for worker slot according to PoolPolicy,
// automatically recovering expired cooldowns and remembering slot -> account affinity.
func (p *AccountPool) SelectForWorker(slot string, preferredAccountID string) (protocol.WebLLMAccount, error) {
	return p.SelectForWorkerFiltered(slot, preferredAccountID, nil)
}

// SelectForWorkerFiltered behaves like SelectForWorker, additionally honoring an optional
// isOnline predicate in least_busy strategy so disconnected Chrome profiles are skipped in
// favor of connected Pro slots.
func (p *AccountPool) SelectForWorkerFiltered(slot string, preferredAccountID string, isOnline func(protocol.WebLLMAccount) bool) (protocol.WebLLMAccount, error) {
	return p.ReserveWorker(slot, preferredAccountID, isOnline, nil)
}

// ReserveWorker checks both account and profile occupancy under the lease mutex.
func (p *AccountPool) ReserveWorker(slot, preferredAccountID string, isOnline func(protocol.WebLLMAccount) bool, capacity func(protocol.WebLLMAccount) int) (protocol.WebLLMAccount, error) {
	return p.selectWorker(slot, preferredAccountID, isOnline, capacity, false)
}

func (p *AccountPool) PreviewWorker(preferredAccountID string, isOnline func(protocol.WebLLMAccount) bool, capacity func(protocol.WebLLMAccount) int) (protocol.WebLLMAccount, error) {
	return p.selectWorker("", preferredAccountID, isOnline, capacity, true)
}

func (p *AccountPool) selectWorker(slot, preferredAccountID string, isOnline func(protocol.WebLLMAccount) bool, capacity func(protocol.WebLLMAccount) int, preview bool) (protocol.WebLLMAccount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now().UTC()
	p.recoverExpiredLocked(now)

	slot = strings.TrimSpace(slot)
	preferredAccountID = strings.TrimSpace(preferredAccountID)
	if lease, ok := p.slotBindings[slot]; ok && (capacity != nil || lease.LastTouch.IsZero()) {
		return protocol.WebLLMAccount{}, fmt.Errorf("SLOT_BUSY: slot is already reserved")
	}
	maxConc := p.policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}

	profileCounts := make(map[string]int)
	profileCaps := make(map[string]int)
	for s, lease := range p.slotBindings {
		if idx := p.indexByIDLocked(lease.AccountID); idx >= 0 && s != slot {
			pid := normalizeProfileID(p.accounts[idx].ProfileID)
			profileCounts[pid]++
			if lease.Limit > 0 && (profileCaps[pid] == 0 || profileCaps[pid] > lease.Limit) {
				profileCaps[pid] = lease.Limit
			}
		}
	}
	limitFor := func(a protocol.WebLLMAccount) int {
		limit := protocol.MaxPoolConcurrentPerAccount
		if capacity != nil {
			limit = min(limit, capacity(a))
		}
		if cap := profileCaps[normalizeProfileID(a.ProfileID)]; cap > 0 {
			limit = min(cap, limit)
		}
		return limit
	}
	hasRoom := func(a protocol.WebLLMAccount) bool {
		return profileCounts[normalizeProfileID(a.ProfileID)] < limitFor(a)
	}
	canUse := func(a protocol.WebLLMAccount, ignoreSlot string) bool {
		if !p.isHealthyLocked(a) {
			return false
		}
		count := 0
		for s, lease := range p.slotBindings {
			if lease.AccountID == a.ID && (ignoreSlot == "" || s != ignoreSlot) {
				count++
			}
		}
		return count < maxConc && hasRoom(a)
	}

	bindAndReturn := func(idx int) (protocol.WebLLMAccount, error) {
		if preview {
			return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)), nil
		}
		p.accounts[idx].LastUsedAt = now.Format(time.RFC3339)
		if slot != "" {
			boundAt := now
			if prev, ok := p.slotBindings[slot]; ok && prev.AccountID == p.accounts[idx].ID && !prev.BoundAt.IsZero() {
				boundAt = prev.BoundAt
			}
			p.slotBindings[slot] = slotLease{
				AccountID: p.accounts[idx].ID,
				Limit:     limitFor(p.accounts[idx]),
				BoundAt:   boundAt,
				LastTouch: now,
			}
		}
		_ = p.saveLocked()
		return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)), nil
	}

	// 1. Explicit caller preference takes top precedence (still blocked if Free while SkipFree=true).
	if preferredAccountID != "" {
		idx := p.indexByIDLocked(preferredAccountID)
		if idx < 0 {
			return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_NOT_FOUND: preferred account %q does not exist", preferredAccountID)
		}
		if p.policy.SkipFree && protocol.NormalizeAccountPlan(p.accounts[idx].Plan) == protocol.AccountPlanFree {
			return protocol.WebLLMAccount{}, fmt.Errorf("NO_PAID_ACCOUNT: slot %q is on the Free plan; %s", preferredAccountID, noPaidAccountErrMsg)
		}
		if !p.isHealthyLocked(p.accounts[idx]) {
			return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_UNAVAILABLE: preferred account %q is %s", preferredAccountID, p.accounts[idx].Status)
		}
		if isOnline != nil && !isOnline(p.accounts[idx]) {
			return protocol.WebLLMAccount{}, fmt.Errorf("EXT_PROFILE_NOT_CONNECTED: preferred profile is offline")
		}
		if !canUse(p.accounts[idx], slot) {
			return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_AT_CAPACITY: preferred account %q reached account/profile limit (%d)", preferredAccountID, min(maxConc, limitFor(p.accounts[idx])))
		}
		return bindAndReturn(idx)
	}

	// 2. Reuse existing slot -> account binding so multi-turn conversations stay on the same Chrome account
	// (unless manual strategy explicitly switched ActiveAccountID away from the previous binding, or
	// least_busy sees the bound profile is currently disconnected).
	if slot != "" {
		if lease, ok := p.slotBindings[slot]; ok {
			existingID := lease.AccountID
			manualSwitched := p.policy.Strategy == protocol.PoolStrategyManual &&
				p.policy.ActiveAccountID != "" && p.policy.ActiveAccountID != existingID
			if !manualSwitched {
				if idx := p.indexByIDLocked(existingID); idx >= 0 && canUse(p.accounts[idx], slot) {
					onlineOK := isOnline == nil || p.policy.Strategy != protocol.PoolStrategyLeastBusy || isOnline(p.accounts[idx])
					if onlineOK && (!p.policy.SkipFree || protocol.NormalizeAccountPlan(p.accounts[idx].Plan) != protocol.AccountPlanFree) {
						return bindAndReturn(idx)
					}
				}
			}
			delete(p.slotBindings, slot)
		}
	}

	// 3. Select candidate according to strategy.
	idx, err := p.pickCandidateLocked(slot, "", isOnline, hasRoom)
	if err != nil {
		return protocol.WebLLMAccount{}, err
	}
	return bindAndReturn(idx)
}

// SelectForWorkerSticky prefers stickyAccountID so a bootstrapped multi-turn conversation keeps
// hitting the same Chrome account (preserving server-side prefix cache across ReleaseWorker cycles
// even under round_robin / least_busy strategies), while honoring explicit manual ActiveAccountID
// switches and gracefully falling back to strategy-based selection if stickyAccountID is unavailable
// (disabled, cooldown, exhausted, needs_login, at capacity, deleted, or Free when SkipFree=true).
func (p *AccountPool) SelectForWorkerSticky(slot string, stickyAccountID string) (protocol.WebLLMAccount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.slotBindings[strings.TrimSpace(slot)]; ok && l.LastTouch.IsZero() {
		return protocol.WebLLMAccount{}, fmt.Errorf("SLOT_BUSY: running turn")
	}

	now := p.now().UTC()
	p.recoverExpiredLocked(now)

	slot = strings.TrimSpace(slot)
	stickyAccountID = strings.TrimSpace(stickyAccountID)
	maxConc := p.policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}

	canUse := func(a protocol.WebLLMAccount, ignoreSlot string) bool {
		if !p.isHealthyLocked(a) {
			return false
		}
		count := 0
		for s, lease := range p.slotBindings {
			if lease.AccountID == a.ID && (ignoreSlot == "" || s != ignoreSlot) {
				count++
			}
		}
		return count < maxConc
	}

	bindAndReturn := func(idx int) (protocol.WebLLMAccount, error) {
		p.accounts[idx].LastUsedAt = now.Format(time.RFC3339)
		if slot != "" {
			boundAt := now
			if prev, ok := p.slotBindings[slot]; ok && prev.AccountID == p.accounts[idx].ID && !prev.BoundAt.IsZero() {
				boundAt = prev.BoundAt
			}
			p.slotBindings[slot] = slotLease{
				AccountID: p.accounts[idx].ID,
				BoundAt:   boundAt,
				LastTouch: now,
			}
		}
		_ = p.saveLocked()
		return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)), nil
	}

	// Honor sticky affinity unless manual mode explicitly switched ActiveAccountID away.
	if stickyAccountID != "" {
		manualSwitched := p.policy.Strategy == protocol.PoolStrategyManual &&
			p.policy.ActiveAccountID != "" && p.policy.ActiveAccountID != stickyAccountID
		if !manualSwitched {
			if idx := p.indexByIDLocked(stickyAccountID); idx >= 0 && canUse(p.accounts[idx], slot) {
				if !p.policy.SkipFree || protocol.NormalizeAccountPlan(p.accounts[idx].Plan) != protocol.AccountPlanFree {
					return bindAndReturn(idx)
				}
			}
		}
	}

	// Reuse active slot binding if still valid (and not overridden by manual active switch).
	if slot != "" {
		if lease, ok := p.slotBindings[slot]; ok {
			existingID := lease.AccountID
			manualSwitched := p.policy.Strategy == protocol.PoolStrategyManual &&
				p.policy.ActiveAccountID != "" && p.policy.ActiveAccountID != existingID
			if !manualSwitched {
				if idx := p.indexByIDLocked(existingID); idx >= 0 && canUse(p.accounts[idx], slot) {
					if !p.policy.SkipFree || protocol.NormalizeAccountPlan(p.accounts[idx].Plan) != protocol.AccountPlanFree {
						return bindAndReturn(idx)
					}
				}
			}
			delete(p.slotBindings, slot)
		}
	}

	idx, err := p.pickCandidateLocked(slot, "", nil, nil)
	if err != nil {
		return protocol.WebLLMAccount{}, err
	}
	return bindAndReturn(idx)
}

func (p *AccountPool) pickCandidateLocked(slot string, excludeID string, isOnline, hasRoom func(protocol.WebLLMAccount) bool) (int, error) {
	maxConc := p.policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if maxConc > protocol.MaxPoolConcurrentPerAccount {
		maxConc = protocol.MaxPoolConcurrentPerAccount
	}
	workerCounts := make(map[string]int, len(p.accounts))
	for s, lease := range p.slotBindings {
		if slot != "" && s == slot {
			continue
		}
		workerCounts[lease.AccountID]++
	}

	if p.policy.Strategy == protocol.PoolStrategyLeastBusy {
		bestIdx := -1
		bestLoad := 1 << 30
		sawFreeOnly := false
		sawAtCapacity := false
		sawOfflineOnly := false
		for i, a := range p.accounts {
			if excludeID != "" && a.ID == excludeID {
				continue
			}
			if !p.isHealthyLocked(a) {
				continue
			}
			if p.policy.SkipFree && protocol.NormalizeAccountPlan(a.Plan) == protocol.AccountPlanFree {
				sawFreeOnly = true
				continue
			}
			if isOnline != nil && !isOnline(a) {
				sawOfflineOnly = true
				continue
			}
			load := workerCounts[a.ID]
			if load >= maxConc || (hasRoom != nil && !hasRoom(a)) {
				sawAtCapacity = true
				continue
			}
			if bestIdx < 0 || load < bestLoad {
				bestIdx = i
				bestLoad = load
				continue
			}
			if load == bestLoad {
				b := p.accounts[bestIdx]
				if a.IsNeon != b.IsNeon {
					if a.IsNeon {
						bestIdx = i
					}
					continue
				}
				aRank := protocol.AccountPlanRank(a.Plan)
				bRank := protocol.AccountPlanRank(b.Plan)
				if aRank != bRank {
					if aRank > bRank {
						bestIdx = i
					}
					continue
				}
				if a.Priority != b.Priority {
					if a.Priority < b.Priority {
						bestIdx = i
					}
					continue
				}
				if a.ID == p.policy.ActiveAccountID && b.ID != p.policy.ActiveAccountID {
					bestIdx = i
					continue
				}
				if a.ID < b.ID {
					bestIdx = i
				}
			}
		}
		if bestIdx >= 0 {
			return bestIdx, nil
		}
		if sawAtCapacity {
			return -1, fmt.Errorf("ACCOUNT_AT_CAPACITY: all connected healthy accounts reached max concurrency (%d)", maxConc)
		}
		if sawOfflineOnly {
			return -1, fmt.Errorf("EXT_PROFILE_NOT_CONNECTED: no connected Chrome profile available for healthy accounts")
		}
		if sawFreeOnly {
			return -1, fmt.Errorf("NO_PAID_ACCOUNT: %s", noPaidAccountErrMsg)
		}
		return -1, fmt.Errorf("NO_HEALTHY_ACCOUNT: no healthy eligible account available")
	}

	// Strictly manual slot switching: always use the explicitly selected ActiveAccountID.
	activeIdx := p.indexByIDLocked(p.policy.ActiveAccountID)
	if activeIdx < 0 || (excludeID != "" && p.accounts[activeIdx].ID == excludeID) {
		return -1, fmt.Errorf("NO_HEALTHY_ACCOUNT: no active account slot selected; switch slots manually")
	}
	a := p.accounts[activeIdx]
	if p.policy.SkipFree && protocol.NormalizeAccountPlan(a.Plan) == protocol.AccountPlanFree {
		return -1, fmt.Errorf("NO_PAID_ACCOUNT: %s", noPaidAccountErrMsg)
	}
	if !p.isHealthyLocked(a) {
		return -1, fmt.Errorf("ACCOUNT_UNAVAILABLE: active account %q is %s; switch account slots manually", a.ID, a.Status)
	}
	if isOnline != nil && !isOnline(a) {
		return -1, fmt.Errorf("EXT_PROFILE_NOT_CONNECTED: active profile is offline")
	}
	if workerCounts[a.ID] >= maxConc || (hasRoom != nil && !hasRoom(a)) {
		return -1, fmt.Errorf("ACCOUNT_AT_CAPACITY: active account %q reached max concurrency (%d)", a.ID, maxConc)
	}
	return activeIdx, nil
}

// HoldWorker pins an in-process lease until its owner returns. External bindings still expire.
func (p *AccountPool) HoldWorker(slot, accountID string) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	lease, ok := p.slotBindings[slot]
	if !ok || accountID == "" || lease.AccountID != accountID || lease.LastTouch.IsZero() {
		return func() {}
	}
	lease.LastTouch = time.Time{}
	p.slotBindings[slot] = lease
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.slotBindings[slot] == lease {
			delete(p.slotBindings, slot)
		}
	}
}

// ReleaseWorker frees an external binding, never a live server-owned turn.
func (p *AccountPool) ReleaseWorker(slot string) {
	slot = strings.TrimSpace(slot)
	if slot == "" {
		return
	}
	p.mu.Lock()
	if !p.slotBindings[slot].LastTouch.IsZero() {
		delete(p.slotBindings, slot)
	}
	p.mu.Unlock()
}

// AccountForSlot returns the account currently bound to worker slot, if any.
func (p *AccountPool) AccountForSlot(slot string) (protocol.WebLLMAccount, bool) {
	now := p.now().UTC()
	p.mu.RLock()
	defer p.mu.RUnlock()
	lease, ok := p.slotBindings[strings.TrimSpace(slot)]
	if !ok {
		return protocol.WebLLMAccount{}, false
	}
	if !lease.LastTouch.IsZero() && now.Sub(lease.LastTouch) >= p.effectiveLeaseTTL() {
		return protocol.WebLLMAccount{}, false
	}
	idx := p.indexByIDLocked(lease.AccountID)
	if idx < 0 {
		return protocol.WebLLMAccount{}, false
	}
	return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(lease.AccountID)), true
}

// RecordSuccess updates turn telemetry and clears transient errors after a successful turn.
func (p *AccountPool) RecordSuccess(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return
	}
	a := &p.accounts[idx]
	a.TotalTurns++
	if !p.isHealthyLocked(*a) {
		_ = p.saveLocked()
		return
	}
	a.FailCount = 0
	a.LastError = ""
	a.IsNeon = true
	a.LastUsedAt = p.now().UTC().Format(time.RFC3339)
	if a.Enabled && a.Status != protocol.AccountStatusDisabled {
		a.Status = protocol.AccountStatusReady
		a.CooldownUntil = ""
	}
	_ = p.saveLocked()
}

// MarkQuotaExhausted marks an account exhausted and places it in cooldown for the configured CooldownMinutes.
func (p *AccountPool) MarkQuotaExhausted(accountID, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.markQuotaExhaustedLocked(accountID, reason)
	_ = p.saveLocked()
}

func (p *AccountPool) markQuotaExhaustedLocked(accountID, reason string) {
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return
	}
	now := p.now().UTC()
	a := &p.accounts[idx]
	a.Status = protocol.AccountStatusExhausted
	a.FailCount++
	if strings.TrimSpace(reason) != "" {
		a.LastError = strings.TrimSpace(reason)
	}
	cooldownUntil := now.Add(time.Duration(p.policy.CooldownMinutes) * time.Minute)
	a.CooldownUntil = cooldownUntil.Format(time.RFC3339)
}

// MarkCooldown places an account in temporary cooldown for the given minutes (or policy default).
func (p *AccountPool) MarkCooldown(accountID, reason string, minutes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.markCooldownLocked(accountID, reason, minutes)
	_ = p.saveLocked()
}

func (p *AccountPool) markCooldownLocked(accountID, reason string, minutes int) {
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return
	}
	if minutes <= 0 {
		minutes = p.policy.CooldownMinutes
	}
	now := p.now().UTC()
	a := &p.accounts[idx]
	a.Status = protocol.AccountStatusCooldown
	if strings.Contains(strings.ToUpper(reason), "CAPTCHA") || strings.Contains(strings.ToLower(reason), "manual verification") {
		a.VerificationRequired = true
	}
	a.FailCount++
	if strings.TrimSpace(reason) != "" {
		a.LastError = strings.TrimSpace(reason)
	}
	a.CooldownUntil = now.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339)
}

// MarkNeedsLogin flags an account as signed out or needing browser re-authentication.
func (p *AccountPool) MarkNeedsLogin(accountID, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.markNeedsLoginLocked(accountID, reason)
	_ = p.saveLocked()
}

func (p *AccountPool) markNeedsLoginLocked(accountID, reason string) {
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return
	}
	a := &p.accounts[idx]
	a.Status = protocol.AccountStatusNeedsLogin
	a.IntroPage = strings.Contains(reason, "GEMINI_LANDING_PAGE")
	a.FailCount++
	if strings.TrimSpace(reason) != "" {
		a.LastError = strings.TrimSpace(reason)
	}
}

// ClearCooldown clears cooldown/exhausted state and lastError for one account (or all accounts when accountID == "").
// When restoreNeon is true, it also restores isNeon=true for cleared enabled paid accounts.
func (p *AccountPool) ClearCooldown(accountID string, restoreNeon bool) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	target := strings.TrimSpace(accountID)
	cleared := 0
	if target != "" {
		idx := p.indexByIDLocked(target)
		if idx < 0 {
			return 0, fmt.Errorf("ACCOUNT_NOT_FOUND: account %q does not exist", target)
		}
		a := &p.accounts[idx]
		if a.Enabled && a.Status != protocol.AccountStatusDisabled && a.BindingError == "" {
			a.Status = protocol.AccountStatusReady
			a.CooldownUntil = ""
			a.FailCount = 0
			a.LastError = ""
			if restoreNeon {
				a.IsNeon = true
			}
			cleared = 1
		}
		_ = p.saveLocked()
		return cleared, nil
	}
	for i := range p.accounts {
		a := &p.accounts[i]
		if !a.Enabled || a.Status == protocol.AccountStatusDisabled || a.BindingError != "" {
			continue
		}
		if a.Status == protocol.AccountStatusCooldown || a.Status == protocol.AccountStatusExhausted || a.CooldownUntil != "" || a.LastError != "" {
			a.Status = protocol.AccountStatusReady
			a.CooldownUntil = ""
			a.FailCount = 0
			a.LastError = ""
			if restoreNeon && protocol.IsPaidAccountPlan(a.Plan) {
				a.IsNeon = true
			}
			cleared++
		}
	}
	if cleared > 0 {
		_ = p.saveLocked()
	}
	return cleared, nil
}

// MarkNotNeon records that an account failed Neon task mode preparation, sets isNeon=false,
// and places it in cooldown so scheduling prefers confirmed Neon paid accounts.
func (p *AccountPool) MarkNotNeon(accountID, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.markNotNeonLocked(accountID, reason)
	_ = p.saveLocked()
}

func (p *AccountPool) markNotNeonLocked(accountID, reason string) {
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return
	}
	p.accounts[idx].IsNeon = false
	p.markCooldownLocked(accountID, reason, p.policy.CooldownMinutes)
}

// FailoverWorker marks failedAccountID unhealthy based on reason and releases slot.
// Automatic switching to another account is intentionally disabled; users switch slots manually.
func (p *AccountPool) FailoverWorker(slot, failedAccountID, reason string) (protocol.WebLLMAccount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now().UTC()
	p.recoverExpiredLocked(now)

	slot = strings.TrimSpace(slot)
	failedID := strings.TrimSpace(failedAccountID)
	if failedID == "" && slot != "" {
		failedID = p.slotBindings[slot].AccountID
	}

	if failedID != "" {
		low := strings.ToLower(strings.TrimSpace(reason))
		switch {
		case strings.Contains(low, "not_neon"):
			p.markNotNeonLocked(failedID, reason)
		case strings.Contains(low, "login") || strings.Contains(low, "signed_out") || strings.Contains(low, "signed out") || strings.Contains(low, "unauthorized") || strings.Contains(low, "auth"):
			p.markNeedsLoginLocked(failedID, reason)
		case strings.Contains(low, "quota") || strings.Contains(low, "exhausted") || strings.Contains(low, "limit") || strings.Contains(low, "429") || strings.Contains(low, "rate"):
			p.markQuotaExhaustedLocked(failedID, reason)
		default:
			p.markCooldownLocked(failedID, reason, p.policy.CooldownMinutes)
		}
	}
	if slot != "" && !p.slotBindings[slot].LastTouch.IsZero() {
		delete(p.slotBindings, slot)
	}

	_ = p.saveLocked()
	return protocol.WebLLMAccount{}, fmt.Errorf("AUTO_FAILOVER_DISABLED: automatic failover is disabled for %q; switch account slots manually", failedID)
}
