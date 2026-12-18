package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
)

const (
	webLLMAccountsFilename   = "webllm-accounts.json"
	accountPoolSchemaVersion = 2
	defaultSlotLeaseTTL      = 20 * time.Minute
	noPaidAccountErrMsg      = "Only Free account slots remain, and Free slots are skipped by policy. Import or switch to a Plus / Pro / Ultra slot."
)

type slotLease struct {
	Limit     int
	AccountID string
	BoundAt   time.Time
	LastTouch time.Time
}

type persistedAccountPool struct {
	Version  int                      `json:"version"`
	Policy   protocol.PoolPolicy      `json:"policy"`
	Accounts []protocol.WebLLMAccount `json:"accounts"`
}

// AccountPool manages persistent WebLLM account slots, runtime worker bindings,
// cooldown states, and manual slot switching.
type AccountPool struct {
	mu           sync.RWMutex
	path         string
	now          func() time.Time
	leaseTTL     time.Duration
	policy       protocol.PoolPolicy
	accounts     []protocol.WebLLMAccount
	slotBindings map[string]slotLease // worker slot -> account lease
}

var (
	defaultAccountPoolOnce sync.Once
	defaultAccountPool     *AccountPool
)

// DefaultAccountPool returns the process-wide WebLLM account pool rooted at ~/.webllm-local-agent.
func DefaultAccountPool() *AccountPool {
	defaultAccountPoolOnce.Do(func() {
		defaultAccountPool = NewAccountPool("")
	})
	return defaultAccountPool
}

// NewAccountPool initializes an AccountPool persisted in dataDir (defaults to ~/.webllm-local-agent).
func NewAccountPool(dataDir string) *AccountPool {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	_ = os.MkdirAll(dataDir, 0o755)
	p := &AccountPool{
		path:         filepath.Join(dataDir, webLLMAccountsFilename),
		now:          time.Now,
		leaseTTL:     defaultSlotLeaseTTL,
		slotBindings: make(map[string]slotLease),
		policy:       defaultPoolPolicy(),
	}
	p.load()
	p.ensureSeedLocked()
	return p
}

func defaultPoolPolicy() protocol.PoolPolicy {
	return protocol.PoolPolicy{
		Strategy:                protocol.PoolStrategyManual,
		ActiveAccountID:         "acct-u0",
		AutoFailover:            false,
		SkipFree:                true,
		CooldownMinutes:         protocol.DefaultPoolCooldownMinutes,
		MaxConcurrentPerAccount: protocol.DefaultPoolMaxConcurrentPerAccount,
		MaskEmails:              false,
	}
}

func (p *AccountPool) load() {
	raw, err := os.ReadFile(p.path)
	var disk persistedAccountPool
	if err != nil || json.Unmarshal(raw, &disk) != nil {
		// Primary file missing or corrupt/truncated -> attempt recovery from .bak copy.
		bakRaw, bakErr := os.ReadFile(p.path + ".bak")
		if bakErr != nil || json.Unmarshal(bakRaw, &disk) != nil {
			return
		}
		raw = bakRaw
	}
	p.policy = sanitizePolicy(disk.Policy)

	// Migrate legacy v1 configs (where skipFree defaulted to false) or configs missing
	// an explicit skipFree key to SkipFree=true. Explicit v2+ skipFree=false is preserved.
	migrated := false
	hasExplicitSkipFree := false
	var rawDoc struct {
		Policy map[string]json.RawMessage `json:"policy"`
	}
	if err := json.Unmarshal(raw, &rawDoc); err == nil && rawDoc.Policy != nil {
		_, hasExplicitSkipFree = rawDoc.Policy["skipFree"]
	}
	if disk.Version < accountPoolSchemaVersion || !hasExplicitSkipFree {
		if !p.policy.SkipFree {
			p.policy.SkipFree = true
		}
		migrated = true
	}

	if len(disk.Accounts) > 0 {
		cleaned := make([]protocol.WebLLMAccount, 0, len(disk.Accounts))
		seen := make(map[string]bool, len(disk.Accounts))
		for _, acct := range disk.Accounts {
			acct = sanitizeStoredAccount(acct)
			if acct.ID == "" || seen[acct.ID] {
				continue
			}
			seen[acct.ID] = true
			cleaned = append(cleaned, acct)
		}
		p.accounts = cleaned
	}
	if p.promoteBestPaidActiveLocked(false) {
		migrated = true
	}
	if migrated {
		_ = p.saveLocked()
	}
}

func (p *AccountPool) ensureSeedLocked() {
	changed := false
	if len(p.accounts) == 0 {
		p.accounts = []protocol.WebLLMAccount{
			{
				ID:       "acct-u0",
				Label:    "Default Slot (u/0)",
				AuthUser: 0,
				Status:   protocol.AccountStatusReady,
				Priority: 10,
				Enabled:  true,
				Plan:     protocol.AccountPlanUnknown,
			},
		}
		changed = true
	}
	p.policy = sanitizePolicy(p.policy)
	if p.indexByIDLocked(p.policy.ActiveAccountID) < 0 {
		p.policy.ActiveAccountID = p.pickDefaultActiveIDLocked()
		changed = true
	}
	if changed {
		if _, err := os.Stat(p.path); err != nil {
			_ = p.saveLocked()
		}
	}
}

func sanitizePolicy(in protocol.PoolPolicy) protocol.PoolPolicy {
	out := in
	if strat, err := protocol.NormalizePoolStrategy(in.Strategy); err == nil {
		out.Strategy = strat
	} else {
		out.Strategy = protocol.PoolStrategyManual
	}
	out.AutoFailover = false
	if out.CooldownMinutes <= 0 {
		out.CooldownMinutes = protocol.DefaultPoolCooldownMinutes
	}
	if out.CooldownMinutes > 24*60 {
		out.CooldownMinutes = 24 * 60
	}
	if out.MaxConcurrentPerAccount <= 0 {
		out.MaxConcurrentPerAccount = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if out.MaxConcurrentPerAccount > protocol.MaxPoolConcurrentPerAccount {
		out.MaxConcurrentPerAccount = protocol.MaxPoolConcurrentPerAccount
	}
	out.ActiveAccountID = strings.TrimSpace(out.ActiveAccountID)
	return out
}

func normalizeProfileID(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.EqualFold(t, "default") {
		return ""
	}
	return t
}

func sanitizeStoredAccount(in protocol.WebLLMAccount) protocol.WebLLMAccount {
	out := in
	out.ID = strings.TrimSpace(out.ID)
	out.Label = strings.TrimSpace(out.Label)
	out.Email = strings.TrimSpace(out.Email)
	out.ProfileID = normalizeProfileID(out.ProfileID)
	if out.AuthUser < -1 {
		out.AuthUser = -1
	}
	if out.AuthUser > protocol.MaxAuthUserSlot {
		out.AuthUser = protocol.MaxAuthUserSlot
	}
	if out.AuthUser < 0 {
		// Unassigned slot (e.g. displaced when all /u/0..MaxAuthUserSlot slots were full):
		// never clamp to 0 (which would collide with slot 0 on restart); keep disabled until rebound.
		out.Enabled = false
		out.Status = protocol.AccountStatusDisabled
	} else {
		out.Status = normalizePersistedStatus(out.Status, out.Enabled)
	}
	if out.Priority <= 0 {
		out.Priority = protocol.DefaultAccountPriority
	}
	out.Tags = normalizeTags(out.Tags)
	out.Notes = strings.TrimSpace(out.Notes)
	out.LastError = strings.TrimSpace(out.LastError)
	out.Plan = protocol.NormalizeAccountPlan(out.Plan)
	out.PlanEvidence = strings.TrimSpace(out.PlanEvidence)
	out.ActiveWorkers = nil
	if out.Label == "" {
		out.Label = defaultAccountLabelForProfile(out.Email, out.ProfileID, out.AuthUser)
	}
	return out
}

func normalizePersistedStatus(raw string, enabled bool) string {
	if !enabled {
		return protocol.AccountStatusDisabled
	}
	st := protocol.NormalizeAccountStatus(raw)
	switch st {
	case protocol.AccountStatusCooldown, protocol.AccountStatusExhausted, protocol.AccountStatusNeedsLogin:
		return st
	default:
		return protocol.AccountStatusReady
	}
}

func defaultAccountLabel(email string, authUser int) string {
	return defaultAccountLabelForProfile(email, "", authUser)
}

func defaultAccountLabelForProfile(email, profileID string, authUser int) string {
	email = strings.TrimSpace(email)
	prof := normalizeProfileID(profileID)
	profPrefix := ""
	if prof != "" {
		profPrefix = "[" + prof + "] "
	}
	if authUser < 0 {
		if email != "" {
			if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
				return fmt.Sprintf("%s%s (unassigned)", profPrefix, local)
			}
			return fmt.Sprintf("%s%s (unassigned)", profPrefix, email)
		}
		return profPrefix + "Unassigned Slot"
	}
	if email != "" {
		if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
			return fmt.Sprintf("%s%s (u/%d)", profPrefix, local, authUser)
		}
		return fmt.Sprintf("%s%s (u/%d)", profPrefix, email, authUser)
	}
	if authUser == 0 {
		if prof != "" {
			return fmt.Sprintf("%s (u/0)", prof)
		}
		return "Default Slot (u/0)"
	}
	return fmt.Sprintf("%sAccount Slot (u/%d)", profPrefix, authUser)
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, t := range tags {
		v := strings.TrimSpace(t)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (p *AccountPool) saveLocked() error {
	toSave := make([]protocol.WebLLMAccount, len(p.accounts))
	for i, acct := range p.accounts {
		acct.ActiveWorkers = nil
		toSave[i] = acct
	}
	disk := persistedAccountPool{
		Version:  accountPoolSchemaVersion,
		Policy:   p.policy,
		Accounts: toSave,
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return err
	}
	if prev, pErr := os.ReadFile(p.path); pErr == nil && len(prev) > 0 {
		var verify persistedAccountPool
		if json.Unmarshal(prev, &verify) == nil {
			_ = atomicWriteBytes(p.path+".bak", prev)
		}
	}
	return atomicWriteBytes(p.path, raw)
}

func (p *AccountPool) indexByIDLocked(id string) int {
	id = strings.TrimSpace(id)
	if id == "" {
		return -1
	}
	for i := range p.accounts {
		if p.accounts[i].ID == id {
			return i
		}
	}
	return -1
}

func (p *AccountPool) indexByAuthUserLocked(authUser int) int {
	return p.indexByProfileAuthUserLocked("", authUser)
}

func (p *AccountPool) indexByProfileAuthUserLocked(profileID string, authUser int) int {
	if authUser < 0 {
		return -1
	}
	wantProf := normalizeProfileID(profileID)
	for i := range p.accounts {
		if normalizeProfileID(p.accounts[i].ProfileID) == wantProf && p.accounts[i].AuthUser == authUser {
			return i
		}
	}
	return -1
}

func (p *AccountPool) indexByEmailLocked(email string) int {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return -1
	}
	for i := range p.accounts {
		if strings.ToLower(strings.TrimSpace(p.accounts[i].Email)) == email {
			return i
		}
	}
	return -1
}

func (p *AccountPool) nextIDForAuthUserLocked(authUser int) string {
	return p.nextIDForProfileAuthUserLocked("", authUser)
}

func (p *AccountPool) nextIDForProfileAuthUserLocked(profileID string, authUser int) string {
	prof := normalizeProfileID(profileID)
	var base string
	if prof != "" {
		if authUser == 0 {
			base = fmt.Sprintf("acct-%s", prof)
		} else {
			base = fmt.Sprintf("acct-%s-u%d", prof, authUser)
		}
	} else {
		base = fmt.Sprintf("acct-u%d", authUser)
	}
	if p.indexByIDLocked(base) < 0 {
		return base
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if p.indexByIDLocked(cand) < 0 {
			return cand
		}
	}
	return fmt.Sprintf("acct-%d", p.now().UnixNano())
}

func (p *AccountPool) effectiveLeaseTTL() time.Duration {
	if p.leaseTTL > 0 {
		return p.leaseTTL
	}
	return defaultSlotLeaseTTL
}

func (p *AccountPool) cloneAccountsLocked() []protocol.WebLLMAccount {
	cp := make([]protocol.WebLLMAccount, len(p.accounts))
	for i, a := range p.accounts {
		if len(a.Tags) > 0 {
			a.Tags = append([]string(nil), a.Tags...)
		}
		cp[i] = a
	}
	return cp
}

func (p *AccountPool) cloneBindingsLocked() map[string]slotLease {
	cp := make(map[string]slotLease, len(p.slotBindings))
	for k, v := range p.slotBindings {
		cp[k] = v
	}
	return cp
}

func (p *AccountPool) activeWorkersByAccountLocked() map[string][]string {
	byAcct := make(map[string][]string)
	for slot, lease := range p.slotBindings {
		byAcct[lease.AccountID] = append(byAcct[lease.AccountID], slot)
	}
	for id := range byAcct {
		sort.Strings(byAcct[id])
	}
	return byAcct
}

func (p *AccountPool) workersForAccountLocked(accountID string) []string {
	var out []string
	for slot, lease := range p.slotBindings {
		if lease.AccountID == accountID {
			out = append(out, slot)
		}
	}
	sort.Strings(out)
	return out
}

func (p *AccountPool) computeViewLocked(a protocol.WebLLMAccount, workers []string) protocol.WebLLMAccount {
	v := a
	if len(a.Tags) > 0 {
		v.Tags = append([]string(nil), a.Tags...)
	}
	if len(workers) > 0 {
		v.ActiveWorkers = append([]string(nil), workers...)
	} else {
		v.ActiveWorkers = nil
	}
	if !v.Enabled {
		v.Status = protocol.AccountStatusDisabled
		return v
	}
	if v.BindingError != "" {
		return v.DisplayView()
	}
	switch v.Status {
	case protocol.AccountStatusCooldown, protocol.AccountStatusExhausted, protocol.AccountStatusNeedsLogin, protocol.AccountStatusDisabled:
		return v
	}
	maxConc := p.policy.MaxConcurrentPerAccount
	if maxConc <= 0 {
		maxConc = protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if len(workers) >= maxConc {
		v.Status = protocol.AccountStatusBusy
	} else if v.ID == p.policy.ActiveAccountID {
		v.Status = protocol.AccountStatusActive
	} else {
		v.Status = protocol.AccountStatusReady
	}
	return v
}

func (p *AccountPool) buildSnapshotLocked(now time.Time, extConnected bool, extVersion string) protocol.AccountPoolSnapshot {
	byAcct := p.activeWorkersByAccountLocked()
	views := make([]protocol.WebLLMAccount, 0, len(p.accounts))
	var stats protocol.AccountPoolStats
	stats.Total = len(p.accounts)
	stats.ActiveWorkers = len(p.slotBindings)

	for _, a := range p.accounts {
		v := p.computeViewLocked(a, byAcct[a.ID]).DisplayView()
		views = append(views, v)
		switch v.Status {
		case protocol.AccountStatusUnverified:
			stats.Unverified++
		case protocol.AccountStatusActive:
			stats.Active++
			stats.Healthy++
		case protocol.AccountStatusReady:
			stats.Healthy++
		case protocol.AccountStatusBusy:
			stats.Busy++
			stats.Healthy++
		case protocol.AccountStatusCooldown:
			stats.Cooldown++
		case protocol.AccountStatusExhausted:
			stats.Exhausted++
		case protocol.AccountStatusNeedsLogin:
			stats.NeedsLogin++
		case protocol.AccountStatusDisabled:
			stats.Disabled++
		}
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].Priority != views[j].Priority {
			return views[i].Priority < views[j].Priority
		}
		if views[i].AuthUser != views[j].AuthUser {
			return views[i].AuthUser < views[j].AuthUser
		}
		return views[i].ID < views[j].ID
	})
	return protocol.AccountPoolSnapshot{
		Accounts:     views,
		Policy:       p.policy,
		Stats:        stats,
		ExtConnected: extConnected,
		ExtVersion:   extVersion,
		UpdatedAt:    now.Format(time.RFC3339),
	}
}

// Snapshot returns the complete pool view including computed active workers and KPI stats.
// Fast path strictly holds RLock with zero disk I/O unless an expired cooldown must be recovered.
func (p *AccountPool) Snapshot(extConnected bool, extVersion string) protocol.AccountPoolSnapshot {
	now := p.now().UTC()
	p.mu.RLock()
	if !p.hasExpiredLocked(now) {
		snap := p.buildSnapshotLocked(now, extConnected, extVersion)
		p.mu.RUnlock()
		return snap
	}
	p.mu.RUnlock()

	p.mu.Lock()
	if p.recoverExpiredLocked(now) {
		_ = p.saveLocked()
	}
	snap := p.buildSnapshotLocked(now, extConnected, extVersion)
	p.mu.Unlock()
	return snap
}

// List returns all account views with computed status and active workers.
func (p *AccountPool) List() []protocol.WebLLMAccount {
	return p.Snapshot(false, "").Accounts
}

// Get returns the scheduler's account state. Use DisplayView for public responses.
func (p *AccountPool) Get(id string) (protocol.WebLLMAccount, bool) {
	now := p.now().UTC()
	p.mu.RLock()
	if !p.hasExpiredLocked(now) {
		idx := p.indexByIDLocked(id)
		if idx < 0 {
			p.mu.RUnlock()
			return protocol.WebLLMAccount{}, false
		}
		view := p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID))
		p.mu.RUnlock()
		return view, true
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recoverExpiredLocked(now) {
		_ = p.saveLocked()
	}
	idx := p.indexByIDLocked(id)
	if idx < 0 {
		return protocol.WebLLMAccount{}, false
	}
	return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)), true
}

// GetByAuthUser fetches the first account bound to a given Chrome /u/<authUser> slot
// using RLock fast path when no cooldown expired.
func (p *AccountPool) GetByAuthUser(authUser int) (protocol.WebLLMAccount, bool) {
	now := p.now().UTC()
	p.mu.RLock()
	if !p.hasExpiredLocked(now) {
		idx := p.indexByAuthUserLocked(authUser)
		if idx < 0 {
			p.mu.RUnlock()
			return protocol.WebLLMAccount{}, false
		}
		view := p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID))
		p.mu.RUnlock()
		return view, true
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recoverExpiredLocked(now) {
		_ = p.saveLocked()
	}
	idx := p.indexByAuthUserLocked(authUser)
	if idx < 0 {
		return protocol.WebLLMAccount{}, false
	}
	return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)), true
}

// Policy returns a copy of the active pool policy.
func (p *AccountPool) Policy() protocol.PoolPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.policy
}

// Upsert creates a new account or updates an existing account by ID.
func (p *AccountPool) Upsert(req protocol.AccountUpsertRequest) (protocol.WebLLMAccount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if req.AuthUser != nil && (*req.AuthUser < 0 || *req.AuthUser > protocol.MaxAuthUserSlot) {
		return protocol.WebLLMAccount{}, fmt.Errorf("INVALID_AUTH_USER: authUser must be between 0 and %d", protocol.MaxAuthUserSlot)
	}

	prevAccounts := p.cloneAccountsLocked()
	prevPolicy := p.policy
	prevBindings := p.cloneBindingsLocked()

	id := strings.TrimSpace(req.ID)
	idx := p.indexByIDLocked(id)

	var acct protocol.WebLLMAccount
	if idx >= 0 {
		acct = p.accounts[idx]
		if strings.TrimSpace(req.Label) != "" {
			acct.Label = strings.TrimSpace(req.Label)
		}
		if strings.TrimSpace(req.Email) != "" {
			acct.Email = strings.TrimSpace(req.Email)
		}
		if req.ProfileID != nil {
			acct.ProfileID = normalizeProfileID(*req.ProfileID)
		}
		if req.AuthUser != nil {
			acct.AuthUser = *req.AuthUser
		}
		if acct.AuthUser != p.accounts[idx].AuthUser || acct.ProfileID != p.accounts[idx].ProfileID || !strings.EqualFold(acct.Email, p.accounts[idx].Email) {
			if len(p.workersForAccountLocked(acct.ID)) != 0 {
				return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_BUSY: binding in use")
			}
			acct.Layout = ""
		}
		if req.Enabled != nil {
			wasEnabled := acct.Enabled
			acct.Enabled = *req.Enabled
			if !acct.Enabled {
				acct.Status = protocol.AccountStatusDisabled
				for slot, lease := range p.slotBindings {
					if lease.AccountID == acct.ID && !lease.LastTouch.IsZero() {
						delete(p.slotBindings, slot)
					}
				}
			} else if !wasEnabled && acct.Status == protocol.AccountStatusDisabled {
				acct.Status = protocol.AccountStatusReady
			}
		}
		if strings.TrimSpace(req.Status) != "" {
			nextSt := normalizePersistedStatus(req.Status, acct.Enabled)
			acct.Status = nextSt
			if nextSt == protocol.AccountStatusReady {
				acct.CooldownUntil = ""
				acct.LastError = ""
			}
		}
		if req.CooldownUntil != nil {
			acct.CooldownUntil = strings.TrimSpace(*req.CooldownUntil)
		}
		if req.Priority != nil && *req.Priority > 0 {
			acct.Priority = *req.Priority
		}
		if req.HasTags || req.Tags != nil {
			acct.Tags = normalizeTags(req.Tags)
		}
		if req.Notes != nil {
			acct.Notes = strings.TrimSpace(*req.Notes)
		}
		if req.Plan != nil {
			nextPlan := protocol.NormalizeAccountPlan(*req.Plan)
			if nextPlan != acct.Plan {
				acct.Plan = nextPlan
				if req.PlanEvidence == nil {
					if nextPlan == protocol.AccountPlanUnknown {
						acct.PlanEvidence = ""
					} else {
						acct.PlanEvidence = "manual:" + nextPlan
					}
				}
			}
		}
		if req.PlanEvidence != nil {
			acct.PlanEvidence = strings.TrimSpace(*req.PlanEvidence)
		}
		if req.IsNeon != nil && acct.BindingError == "" {
			acct.IsNeon = *req.IsNeon
		}
		p.accounts[idx] = acct
	} else {
		authUser := 0
		if req.AuthUser != nil {
			authUser = *req.AuthUser
		}
		profileID := ""
		if req.ProfileID != nil {
			profileID = normalizeProfileID(*req.ProfileID)
		}
		if id == "" {
			id = p.nextIDForProfileAuthUserLocked(profileID, authUser)
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		priority := protocol.DefaultAccountPriority
		if req.Priority != nil && *req.Priority > 0 {
			priority = *req.Priority
		}
		var cooldownUntil, notes, plan, planEvidence string
		var isNeon bool
		if req.CooldownUntil != nil {
			cooldownUntil = strings.TrimSpace(*req.CooldownUntil)
		}
		if req.Notes != nil {
			notes = strings.TrimSpace(*req.Notes)
		}
		if req.Plan != nil {
			plan = protocol.NormalizeAccountPlan(*req.Plan)
			if plan != protocol.AccountPlanUnknown {
				planEvidence = "manual:" + plan
			}
		}
		if req.PlanEvidence != nil {
			planEvidence = strings.TrimSpace(*req.PlanEvidence)
		}
		if req.IsNeon != nil {
			isNeon = *req.IsNeon
		}
		acct = sanitizeStoredAccount(protocol.WebLLMAccount{
			ID:            id,
			Label:         strings.TrimSpace(req.Label),
			Email:         strings.TrimSpace(req.Email),
			ProfileID:     profileID,
			AuthUser:      authUser,
			Status:        req.Status,
			CooldownUntil: cooldownUntil,
			Priority:      priority,
			Tags:          req.Tags,
			Notes:         notes,
			Enabled:       enabled,
			Plan:          plan,
			PlanEvidence:  planEvidence,
			IsNeon:        isNeon,
		})
		p.accounts = append(p.accounts, acct)
		if p.policy.ActiveAccountID == "" && acct.Enabled {
			p.policy.ActiveAccountID = acct.ID
		}
	}

	if err := p.saveLocked(); err != nil {
		p.accounts = prevAccounts
		p.policy = prevPolicy
		p.slotBindings = prevBindings
		return protocol.WebLLMAccount{}, err
	}
	return p.computeViewLocked(acct, p.workersForAccountLocked(acct.ID)).DisplayView(), nil
}

// Delete removes an account from the pool and cleans up any slot bindings referencing it.
func (p *AccountPool) Delete(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	idx := p.indexByIDLocked(id)
	if idx < 0 {
		return fmt.Errorf("ACCOUNT_NOT_FOUND: account %q does not exist", id)
	}
	prevAccounts := p.cloneAccountsLocked()
	prevPolicy := p.policy
	prevBindings := p.cloneBindingsLocked()

	removedID := p.accounts[idx].ID
	for _, lease := range p.slotBindings {
		if lease.AccountID == removedID && lease.LastTouch.IsZero() {
			return fmt.Errorf("ACCOUNT_BUSY: running turn")
		}
	}
	p.accounts = append(p.accounts[:idx], p.accounts[idx+1:]...)

	for slot, lease := range p.slotBindings {
		if lease.AccountID == removedID {
			delete(p.slotBindings, slot)
		}
	}
	if p.policy.ActiveAccountID == removedID {
		p.policy.ActiveAccountID = p.pickDefaultActiveIDLocked()
	}
	if err := p.saveLocked(); err != nil {
		p.accounts = prevAccounts
		p.policy = prevPolicy
		p.slotBindings = prevBindings
		return err
	}
	return nil
}

// SwitchActive sets accountID as the primary active account (Cockpit one-click switch).
func (p *AccountPool) SwitchActive(accountID string) (protocol.WebLLMAccount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.recoverExpiredLocked(p.now().UTC())
	idx := p.indexByIDLocked(accountID)
	if idx < 0 {
		return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_NOT_FOUND: account %q does not exist", accountID)
	}
	if !p.accounts[idx].Enabled {
		return protocol.WebLLMAccount{}, fmt.Errorf("ACCOUNT_DISABLED: account %q is disabled; enable it before switching", accountID)
	}
	prevActive := p.policy.ActiveAccountID
	p.policy.ActiveAccountID = p.accounts[idx].ID
	if err := p.saveLocked(); err != nil {
		p.policy.ActiveAccountID = prevActive
		return protocol.WebLLMAccount{}, err
	}
	return p.computeViewLocked(p.accounts[idx], p.workersForAccountLocked(p.accounts[idx].ID)).DisplayView(), nil
}

// UpdatePolicy updates scheduling strategy, failover settings, concurrency caps, or privacy masking.
func (p *AccountPool) UpdatePolicy(req protocol.AccountPolicyUpdateRequest) (protocol.PoolPolicy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	next := p.policy
	if req.Strategy != nil {
		strat, err := protocol.NormalizePoolStrategy(*req.Strategy)
		if err != nil {
			return protocol.PoolPolicy{}, err
		}
		next.Strategy = strat
	}
	if req.ActiveAccountID != nil {
		target := strings.TrimSpace(*req.ActiveAccountID)
		if target != "" {
			if idx := p.indexByIDLocked(target); idx < 0 {
				return protocol.PoolPolicy{}, fmt.Errorf("ACCOUNT_NOT_FOUND: account %q does not exist", target)
			}
		}
		next.ActiveAccountID = target
	}
	if req.AutoFailover != nil && *req.AutoFailover {
		return protocol.PoolPolicy{}, fmt.Errorf("AUTO_FAILOVER_DISABLED: automatic failover is not supported; switch account slots manually")
	}
	next.AutoFailover = false
	if req.SkipFree != nil {
		next.SkipFree = *req.SkipFree
	}
	if req.CooldownMinutes != nil {
		if *req.CooldownMinutes < 1 || *req.CooldownMinutes > 24*60 {
			return protocol.PoolPolicy{}, fmt.Errorf("INVALID_COOLDOWN: cooldownMinutes must be between 1 and 1440")
		}
		next.CooldownMinutes = *req.CooldownMinutes
	}
	if req.MaxConcurrentPerAccount != nil {
		if *req.MaxConcurrentPerAccount < 1 || *req.MaxConcurrentPerAccount > protocol.MaxPoolConcurrentPerAccount {
			return protocol.PoolPolicy{}, fmt.Errorf("INVALID_CONCURRENCY: maxConcurrentPerAccount must be between 1 and %d", protocol.MaxPoolConcurrentPerAccount)
		}
		next.MaxConcurrentPerAccount = *req.MaxConcurrentPerAccount
	}
	if req.MaskEmails != nil {
		next.MaskEmails = *req.MaskEmails
	}

	prevPolicy := p.policy
	p.policy = sanitizePolicy(next)
	if err := p.saveLocked(); err != nil {
		p.policy = prevPolicy
		return protocol.PoolPolicy{}, err
	}
	return p.policy, nil
}

func replaceAuthUserSlotSuffix(label string, oldAuth, newAuth int) string {
	oldSuffix := fmt.Sprintf("(u/%d)", oldAuth)
	if strings.HasSuffix(label, oldSuffix) {
		return strings.TrimSuffix(label, oldSuffix) + fmt.Sprintf("(u/%d)", newAuth)
	}
	return label
}

func nonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
