package protocol

import (
	"fmt"
	"strings"
)

const (
	AccountStatusUnverified = "unverified"
	AccountStatusReady      = "ready"
	AccountStatusActive     = "active"
	AccountStatusBusy       = "busy"
	AccountStatusCooldown   = "cooldown"
	AccountStatusExhausted  = "exhausted"
	AccountStatusNeedsLogin = "needs_login"
	AccountStatusDisabled   = "disabled"
)

const (
	AccountPlanUltra   = "ultra"
	AccountPlanPro     = "pro"
	AccountPlanPlus    = "plus"
	AccountPlanFree    = "free"
	AccountPlanUnknown = "unknown"
)

const (
	PoolStrategyManual    = "manual"
	PoolStrategyLeastBusy = "least_busy"
)

const (
	DefaultPoolCooldownMinutes         = 30
	DefaultPoolMaxConcurrentPerAccount = 4
	MaxPoolConcurrentPerAccount        = 8
	DefaultAccountPriority             = 100
	MaxAuthUserSlot                    = 20
)

// WebLLMAccount represents one Google login slot (/u/<authUser>) inside either the default
// Chrome profile (ProfileID == "") or an isolated Chrome profile (ProfileID != "").
// Strictly metadata-only: never stores cookies, tokens, or browser profile secrets.
type WebLLMAccount struct {
	Progress             []AccountProgress `json:"progress,omitempty"`
	Layout               string            `json:"layout,omitempty"`
	VerifiedConcurrency  int               `json:"verifiedConcurrency,omitempty"`
	LastVerifiedAt       string            `json:"lastVerifiedAt,omitempty"`
	IntroPage            bool              `json:"introPage,omitempty"`
	VerificationRequired bool              `json:"verificationRequired,omitempty"`
	BindingError         string            `json:"bindingError,omitempty"`
	ID                   string            `json:"id"`
	Label                string            `json:"label"`
	Email                string            `json:"email,omitempty"`
	ProfileID            string            `json:"profileId,omitempty"`
	AuthUser             int               `json:"authUser"`
	Status               string            `json:"status"`
	CooldownUntil        string            `json:"cooldownUntil,omitempty"`
	Priority             int               `json:"priority"`
	Tags                 []string          `json:"tags,omitempty"`
	Notes                string            `json:"notes,omitempty"`
	TotalTurns           int               `json:"totalTurns"`
	FailCount            int               `json:"failCount"`
	LastUsedAt           string            `json:"lastUsedAt,omitempty"`
	LastCheckedAt        string            `json:"lastCheckedAt,omitempty"`
	LastError            string            `json:"lastError,omitempty"`
	Enabled              bool              `json:"enabled"`
	Plan                 string            `json:"plan,omitempty"`
	PlanEvidence         string            `json:"planEvidence,omitempty"`
	IsNeon               bool              `json:"isNeon,omitempty"`
	ActiveWorkers        []string          `json:"activeWorkers,omitempty"`
}

// DisplayView keeps scheduling eligibility separate from browser verification.
func (a WebLLMAccount) DisplayView() WebLLMAccount {
	if a.BindingError != "" {
		if a.Enabled {
			a.Status = AccountStatusNeedsLogin
		}
		a.LastError = a.BindingError
		a.VerifiedConcurrency, a.LastVerifiedAt = 0, ""
		return a
	}
	switch a.Status {
	case AccountStatusReady, AccountStatusActive, AccountStatusBusy:
		if a.IntroPage || a.VerificationRequired {
			a.Status = AccountStatusNeedsLogin
		} else if !a.IsNeon || strings.TrimSpace(a.LastCheckedAt) == "" || strings.TrimSpace(a.Layout) == "" {
			a.Status = AccountStatusUnverified
		}
	}
	if a.Status == AccountStatusUnverified {
		a.VerifiedConcurrency = 0
		a.LastVerifiedAt = ""
	}
	return a
}

// PoolPolicy controls WebLLM multi-account scheduling, failover, and privacy masking.
type PoolPolicy struct {
	Strategy                string `json:"strategy"`
	ActiveAccountID         string `json:"activeAccountId"`
	AutoFailover            bool   `json:"autoFailover"`
	SkipFree                bool   `json:"skipFree"`
	CooldownMinutes         int    `json:"cooldownMinutes"`
	MaxConcurrentPerAccount int    `json:"maxConcurrentPerAccount"`
	MaskEmails              bool   `json:"maskEmails"`
}

// AccountPoolStats aggregates live KPI metrics for the Cockpit-style pool dashboard.
type AccountPoolStats struct {
	Total              int `json:"total"`
	Unverified         int `json:"unverified"`
	Healthy            int `json:"healthy"`
	Active             int `json:"active"`
	Busy               int `json:"busy"`
	Cooldown           int `json:"cooldown"`
	Exhausted          int `json:"exhausted"`
	NeedsLogin         int `json:"needsLogin"`
	Disabled           int `json:"disabled"`
	ActiveWorkers      int `json:"activeWorkers"`
	OnlineCapacity     int `json:"onlineCapacity"`
	TotalProCapacity   int `json:"totalProCapacity"`
	OfflineWakeablePro int `json:"offlineWakeablePro"`
}

// ChromeProfileInfo describes an existing Chrome profile, WLA isolated profile, or live connected extension profile.
type ChromeProfileInfo struct {
	BuildID              string `json:"buildId,omitempty"`
	BuildVerified        bool   `json:"buildVerified"`
	AdapterVersion       string `json:"adapterVersion,omitempty"`
	BrowserVersion       string `json:"browserVersion,omitempty"`
	ProfileID            string `json:"profileId"`
	Source               string `json:"source,omitempty"` // "chrome" | "isolated" | "connected"
	Label                string `json:"label,omitempty"`
	EmailHint            string `json:"emailHint,omitempty"`
	ChromeProfileDir     string `json:"chromeProfileDir,omitempty"`
	ProfileDir           string `json:"profileDir,omitempty"`
	Isolated             bool   `json:"isolated"`
	Connected            bool   `json:"connected"`
	ExtensionInstalled   bool   `json:"extensionInstalled,omitempty"`
	InstalledExtensionID string `json:"installedExtensionId,omitempty"`
	Primary              bool   `json:"primary,omitempty"`
	ExtensionID          string `json:"extensionId,omitempty"`
	Version              string `json:"version,omitempty"`
	ConnectedAt          string `json:"connectedAt,omitempty"`
	LastSeenAt           string `json:"lastSeenAt,omitempty"`
	AccountCount         int    `json:"accountCount"`
}

// AccountPoolSnapshot is the full GET /api/accounts/webllm payload.
type AccountPoolSnapshot struct {
	Accounts     []WebLLMAccount     `json:"accounts"`
	Policy       PoolPolicy          `json:"policy"`
	Stats        AccountPoolStats    `json:"stats"`
	ExtConnected bool                `json:"extConnected"`
	ExtVersion   string              `json:"extVersion,omitempty"`
	Profiles     []ChromeProfileInfo `json:"profiles,omitempty"`
	UpdatedAt    string              `json:"updatedAt"`
}

// AccountUpsertRequest creates or updates a WebLLM account entry.
type AccountUpsertRequest struct {
	ID            string   `json:"id,omitempty"`
	Label         string   `json:"label,omitempty"`
	Email         string   `json:"email,omitempty"`
	ProfileID     *string  `json:"profileId,omitempty"`
	AuthUser      *int     `json:"authUser,omitempty"`
	Status        string   `json:"status,omitempty"`
	CooldownUntil *string  `json:"cooldownUntil,omitempty"`
	Priority      *int     `json:"priority,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	HasTags       bool     `json:"-"`
	Notes         *string  `json:"notes,omitempty"`
	Enabled       *bool    `json:"enabled,omitempty"`
	Plan          *string  `json:"plan,omitempty"`
	PlanEvidence  *string  `json:"planEvidence,omitempty"`
	IsNeon        *bool    `json:"isNeon,omitempty"`
}

// AccountUpsertResponse returns the updated account and refreshed snapshot.
type AccountUpsertResponse struct {
	Account  WebLLMAccount       `json:"account"`
	Snapshot AccountPoolSnapshot `json:"snapshot"`
}

// AccountDeleteRequest removes an account by ID.
type AccountDeleteRequest struct {
	ID string `json:"id"`
}

// AccountDeleteResponse confirms deletion and returns the refreshed snapshot.
type AccountDeleteResponse struct {
	DeletedID string              `json:"deletedId"`
	Snapshot  AccountPoolSnapshot `json:"snapshot"`
}

// AccountSwitchRequest switches the active primary account (Cockpit one-click switch).
type AccountSwitchRequest struct {
	AccountID string `json:"accountId"`
}

// AccountSwitchResponse confirms the newly active account.
type AccountSwitchResponse struct {
	Account  WebLLMAccount       `json:"account"`
	Snapshot AccountPoolSnapshot `json:"snapshot"`
}

// AccountPolicyUpdateRequest partially updates PoolPolicy fields.
type AccountPolicyUpdateRequest struct {
	Strategy                *string `json:"strategy,omitempty"`
	ActiveAccountID         *string `json:"activeAccountId,omitempty"`
	AutoFailover            *bool   `json:"autoFailover,omitempty"`
	SkipFree                *bool   `json:"skipFree,omitempty"`
	CooldownMinutes         *int    `json:"cooldownMinutes,omitempty"`
	MaxConcurrentPerAccount *int    `json:"maxConcurrentPerAccount,omitempty"`
	MaskEmails              *bool   `json:"maskEmails,omitempty"`
}

// AccountPolicyUpdateResponse returns the updated policy and refreshed snapshot.
type AccountPolicyUpdateResponse struct {
	Policy   PoolPolicy          `json:"policy"`
	Snapshot AccountPoolSnapshot `json:"snapshot"`
}

// AccountProbeRequest triggers a live browser health probe via the Chrome MV3 extension.
type AccountProbeRequest struct {
	AccountID string   `json:"accountId,omitempty"`
	IDs       []string `json:"ids,omitempty"`
	AuthUser  *int     `json:"authUser,omitempty"`
	All       bool     `json:"all,omitempty"`
}

// AccountProbeResult captures structured probe findings from a single /u/<authUser> slot.
type AccountProbeResult struct {
	TaskReady      bool   `json:"taskReady"`
	Layout         string `json:"layout,omitempty"`
	AccountID      string `json:"accountId,omitempty"`
	ProfileID      string `json:"profileId,omitempty"`
	AuthUser       int    `json:"authUser"`
	ActualAuthUser *int   `json:"actualAuthUser,omitempty"`
	SignedIn       bool   `json:"signedIn"`
	Email          string `json:"email,omitempty"`
	DisplayName    string `json:"displayName,omitempty"`
	Mode           string `json:"mode,omitempty"`
	IsNeon         bool   `json:"isNeon"`
	Plan           string `json:"plan,omitempty"`
	PlanEvidence   string `json:"planEvidence,omitempty"`
	QuotaExhausted bool   `json:"quotaExhausted"`
	QuotaBanner    string `json:"quotaBanner,omitempty"`
	Captcha        bool   `json:"captcha,omitempty"`
	Error          string `json:"error,omitempty"`
	URL            string `json:"url,omitempty"`
	CheckedAt      string `json:"checkedAt,omitempty"`
}

// BindingMismatch returns only stable error codes, never browser-provided account details.
func (r AccountProbeResult) BindingMismatch() string {
	code, _, _ := strings.Cut(strings.TrimSpace(r.Error), ":")
	switch code {
	case "ACCOUNT_EMAIL_MISMATCH", "ACCOUNT_PROFILE_MISMATCH", "AUTH_USER_MISMATCH":
		return code
	}
	if r.ActualAuthUser != nil && *r.ActualAuthUser != r.AuthUser {
		return "AUTH_USER_MISMATCH"
	}
	return ""
}

type AccountProgress struct {
	JobID     string `json:"jobId"`
	Phase     string `json:"phase"`
	UpdatedAt string `json:"updatedAt"`
	QueueMs   int64  `json:"queueMs"`
	Turn      int    `json:"turn"`
	CauseCode string `json:"causeCode,omitempty"`
}

// AccountProbeResponse returns all probe results along with the updated pool snapshot.
type AccountProbeResponse struct {
	Results  []AccountProbeResult `json:"results"`
	Snapshot AccountPoolSnapshot  `json:"snapshot"`
}

// AccountScanRequest asks the extension to scan /u/0../u/<maxSlot> for signed-in Gemini accounts.
type AccountScanRequest struct {
	ProfileID string `json:"profileId,omitempty"`
	MaxSlot   int    `json:"maxSlot,omitempty"`
	Import    *bool  `json:"import,omitempty"`
}

// AccountScanResponse summarizes discovered browser slots and import counts.
type AccountScanResponse struct {
	Discovered    []AccountProbeResult `json:"discovered"`
	ScannedCount  int                  `json:"scannedCount"`
	StoppedReason string               `json:"stoppedReason,omitempty"`
	Added         int                  `json:"added"`
	Updated       int                  `json:"updated"`
	Snapshot      AccountPoolSnapshot  `json:"snapshot"`
}

// AccountOpenRequest opens https://gemini.google.com/u/<authUser>/app in the user's Chrome.
type AccountOpenRequest struct {
	AccountID string `json:"accountId,omitempty"`
	AuthUser  *int   `json:"authUser,omitempty"`
	Focused   *bool  `json:"focused,omitempty"`
}

// AccountOpenResponse reports the opened tab details.
type AccountOpenResponse struct {
	AccountID string `json:"accountId,omitempty"`
	ProfileID string `json:"profileId,omitempty"`
	AuthUser  int    `json:"authUser"`
	URL       string `json:"url"`
	TabID     int    `json:"tabId,omitempty"`
	WindowID  int    `json:"windowId,omitempty"`
}

// AccountLaunchProfileRequest launches either an existing local Chrome profile (--profile-directory)
// or an isolated WLA Chrome profile (--user-data-dir) for clean /u/0 login.
type AccountLaunchProfileRequest struct {
	ProfileID        string `json:"profileId,omitempty"`
	ChromeProfileDir string `json:"chromeProfileDir,omitempty"`
	Label            string `json:"label,omitempty"`
	URL              string `json:"url,omitempty"`
	Background       bool   `json:"background,omitempty"`
}

// AccountLaunchProfileResponse reports the launched Chrome profile details.
type AccountLaunchProfileResponse struct {
	ProfileID        string `json:"profileId"`
	Mode             string `json:"mode,omitempty"` // "chrome-existing" | "isolated"
	ChromeProfileDir string `json:"chromeProfileDir,omitempty"`
	ProfileDir       string `json:"profileDir,omitempty"`
	ExtensionDir     string `json:"extensionDir,omitempty"`
	ChromeExe        string `json:"chromeExe"`
	URL              string `json:"url"`
	PID              int    `json:"pid,omitempty"`
	Launched         bool   `json:"launched"`
}

// AccountWakeRequest wakes one offline account/profile or all healthy offline Pro profiles silently.
type AccountWakeRequest struct {
	AccountID  string `json:"accountId,omitempty"`
	ProfileID  string `json:"profileId,omitempty"`
	AllPro     bool   `json:"allPro,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

// AccountWakeResult summarizes the wake attempt for a single profile/account.
type AccountWakeResult struct {
	AccountID     string `json:"accountId,omitempty"`
	ProfileID     string `json:"profileId"`
	AlreadyOnline bool   `json:"alreadyOnline,omitempty"`
	Woken         bool   `json:"woken,omitempty"`
	Connected     bool   `json:"connected"`
	Error         string `json:"error,omitempty"`
}

// AccountWakeResponse reports per-profile wake results and updated pool capacity.
type AccountWakeResponse struct {
	Results            []AccountWakeResult `json:"results"`
	OnlineCapacity     int                 `json:"onlineCapacity"`
	TotalProCapacity   int                 `json:"totalProCapacity"`
	OfflineWakeablePro int                 `json:"offlineWakeablePro"`
	Snapshot           AccountPoolSnapshot `json:"snapshot"`
}

// AccountBatchRequest executes a bulk action over selected account IDs.
// Supported actions: enable, disable, reset_status, clear_cooldown, add_tag, remove_tag, delete.
type AccountBatchRequest struct {
	IDs    []string `json:"ids"`
	Action string   `json:"action"`
	Tag    string   `json:"tag,omitempty"`
}

// AccountBatchResponse reports affected count and refreshed snapshot.
type AccountBatchResponse struct {
	Action   string              `json:"action"`
	Affected int                 `json:"affected"`
	Snapshot AccountPoolSnapshot `json:"snapshot"`
}

// AccountBindWorkerRequest assigns a worker slot to an account under current pool policy.
type AccountBindWorkerRequest struct {
	Slot               string `json:"slot"`
	PreferredAccountID string `json:"preferredAccountId,omitempty"`
}

// AccountBindWorkerResponse returns the chosen account and its target Gemini URL.
type AccountBindWorkerResponse struct {
	Slot      string              `json:"slot"`
	Account   WebLLMAccount       `json:"account"`
	GeminiURL string              `json:"geminiUrl"`
	Snapshot  AccountPoolSnapshot `json:"snapshot"`
}

// AccountReleaseWorkerRequest releases an active worker slot binding.
type AccountReleaseWorkerRequest struct {
	Slot string `json:"slot"`
}

// AccountFailoverRequest marks a failing account and selects a healthy replacement for the slot.
type AccountFailoverRequest struct {
	Slot            string `json:"slot"`
	FailedAccountID string `json:"failedAccountId,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// AccountFailoverResponse returns the failover target account and Gemini URL.
type AccountFailoverResponse struct {
	Slot            string              `json:"slot"`
	FailedAccountID string              `json:"failedAccountId"`
	Account         WebLLMAccount       `json:"account"`
	GeminiURL       string              `json:"geminiUrl"`
	Snapshot        AccountPoolSnapshot `json:"snapshot"`
}

// AccountPoolExport is the sanitized JSON interchange format (zero cookies or tokens).
type AccountPoolExport struct {
	Version    int             `json:"version"`
	ExportedAt string          `json:"exportedAt"`
	Policy     PoolPolicy      `json:"policy"`
	Accounts   []WebLLMAccount `json:"accounts"`
}

// AccountPoolImportRequest imports accounts (and optionally policy) from JSON.
type AccountPoolImportRequest struct {
	Policy        *PoolPolicy     `json:"policy,omitempty"`
	Accounts      []WebLLMAccount `json:"accounts"`
	ReplacePolicy bool            `json:"replacePolicy,omitempty"`
}

// AccountPoolImportResponse summarizes merge counts and refreshed pool state.
type AccountPoolImportResponse struct {
	Added    int                 `json:"added"`
	Updated  int                 `json:"updated"`
	Skipped  int                 `json:"skipped"`
	Snapshot AccountPoolSnapshot `json:"snapshot"`
}

// NormalizeAccountStatus maps arbitrary status strings to canonical values.
func NormalizeAccountStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AccountStatusUnverified:
		return AccountStatusUnverified
	case AccountStatusReady, "healthy", "ok":
		return AccountStatusReady
	case AccountStatusActive:
		return AccountStatusActive
	case AccountStatusBusy:
		return AccountStatusBusy
	case AccountStatusCooldown:
		return AccountStatusCooldown
	case AccountStatusExhausted, "out_of_quota", "limited":
		return AccountStatusExhausted
	case AccountStatusNeedsLogin, "signed_out", "login_required":
		return AccountStatusNeedsLogin
	case AccountStatusDisabled:
		return AccountStatusDisabled
	default:
		return AccountStatusReady
	}
}

// NormalizeAccountPlan maps arbitrary plan tier strings to canonical values
// (ultra | pro | plus | free | unknown).
func NormalizeAccountPlan(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AccountPlanUltra, "ai ultra", "google ai ultra", "gemini ultra":
		return AccountPlanUltra
	case AccountPlanPro, "ai pro", "google ai pro", "gemini pro", "advanced", "gemini advanced":
		return AccountPlanPro
	case AccountPlanPlus, "ai plus", "google ai plus", "gemini plus":
		return AccountPlanPlus
	case AccountPlanFree, "basic", "standard":
		return AccountPlanFree
	case "", AccountPlanUnknown, "auto":
		return AccountPlanUnknown
	default:
		return AccountPlanUnknown
	}
}

// IsPaidAccountPlan reports whether plan is an explicitly recognized paid tier (ultra/pro/plus).
func IsPaidAccountPlan(plan string) bool {
	switch NormalizeAccountPlan(plan) {
	case AccountPlanUltra, AccountPlanPro, AccountPlanPlus:
		return true
	default:
		return false
	}
}

// AccountPlanRank returns the preference ordering for priority tie-breaking:
// ultra > pro > plus > unknown > free.
func AccountPlanRank(plan string) int {
	switch NormalizeAccountPlan(plan) {
	case AccountPlanUltra:
		return 4
	case AccountPlanPro:
		return 3
	case AccountPlanPlus:
		return 2
	case AccountPlanUnknown:
		return 1
	case AccountPlanFree:
		return 0
	default:
		return 1
	}
}

// NormalizePoolStrategy validates and normalizes scheduling strategies.
// Supported strategies: manual (default) and least_busy (distributes concurrent jobs across idle paid slots without auto-failover).
func NormalizePoolStrategy(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", PoolStrategyManual:
		return PoolStrategyManual, nil
	case PoolStrategyLeastBusy, "least-busy":
		return PoolStrategyLeastBusy, nil
	default:
		return "", fmt.Errorf("INVALID_STRATEGY: unsupported pool strategy %q (supported: manual, least_busy)", raw)
	}
}

// GeminiURLForAuthUser constructs a clean, natural Gemini URL for slot authUser
// without synthetic query parameters (such as ?pageId=none&pli=1) that trigger Google CAPTCHA.
func GeminiURLForAuthUser(authUser int) string {
	if authUser <= 0 {
		return "https://gemini.google.com/app"
	}
	return fmt.Sprintf("https://gemini.google.com/u/%d/app", authUser)
}

// GeminiConvURL constructs a clean Gemini conversation URL for slot authUser and convID.
func GeminiConvURL(authUser int, convID string) string {
	base := GeminiURLForAuthUser(authUser)
	cid := strings.TrimSpace(convID)
	if cid == "" {
		return base
	}
	return base + "/" + cid
}

// MaskEmail obscures the local part of an email address for privacy display (e.g. u***@example.com).
func MaskEmail(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		if len(email) <= 2 {
			return "***"
		}
		return email[:1] + "***"
	}
	runes := []rune(local)
	if len(runes) <= 1 {
		return string(runes) + "***@" + domain
	}
	if len(runes) <= 3 {
		return string(runes[:1]) + "***@" + domain
	}
	return string(runes[:2]) + "***" + string(runes[len(runes)-1:]) + "@" + domain
}
