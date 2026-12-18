package approval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type Decision string

const (
	DecisionAllowOnce    Decision = "allow_once"
	DecisionAllowSession Decision = "allow_session"
	DecisionDeny         Decision = "deny"
)

// Request represents one pending user approval prompt.
type Request struct {
	ID          string    `json:"id"`
	SessionKey  string    `json:"sessionKey"`
	Room        string    `json:"room,omitempty"`
	Actor       string    `json:"actor,omitempty"`
	Op          string    `json:"op"`
	Summary     string    `json:"summary"`
	Detail      string    `json:"detail,omitempty"`
	CWD         string    `json:"cwd,omitempty"`
	Risk        RiskLevel `json:"risk"`
	Reason      string    `json:"reason,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	CreatedAt   string    `json:"createdAt"`
	ExpiresAt   string    `json:"expiresAt"`
}

// EvalInput describes an operation requesting authorization before execution.
type EvalInput struct {
	SessionKey    string
	Room          string
	Actor         string
	Op            string
	Summary       string
	Detail        string
	CWD           string
	ReadOnlyHint  bool
	ForceReadOnly bool
}

type pendingItem struct {
	req Request
	ch  chan Decision
}

// Broker coordinates security policy enforcement and interactive approval prompts.
type Broker struct {
	store   *PolicyStore
	onEvent func(eventType string, payload any)

	mu            sync.Mutex
	pending       map[string]*pendingItem
	sessionAllows map[string]map[string]bool // sessionKey -> fingerprint -> allowed
}

func NewBroker(store *PolicyStore, onEvent func(eventType string, payload any)) *Broker {
	if store == nil {
		store = &PolicyStore{policy: DefaultPolicy()}
	}
	return &Broker{
		store:         store,
		onEvent:       onEvent,
		pending:       make(map[string]*pendingItem),
		sessionAllows: make(map[string]map[string]bool),
	}
}

func (b *Broker) Policy() SecurityPolicy {
	return b.store.Get()
}

func (b *Broker) UpdatePolicy(next SecurityPolicy) (SecurityPolicy, error) {
	return b.store.Update(next)
}

func newApprovalID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return "apr-" + hex.EncodeToString(buf[:])
}

func buildFingerprint(op, detail string) string {
	opLow := strings.ToLower(strings.TrimSpace(op))
	if opLow == "sh" || opLow == "shell" {
		fields := strings.Fields(strings.TrimSpace(detail))
		if len(fields) >= 2 {
			return opLow + ":" + strings.ToLower(fields[0]+" "+fields[1])
		}
		if len(fields) == 1 {
			return opLow + ":" + strings.ToLower(fields[0])
		}
	}
	if opLow == "plugin.tool" || opLow == "mcp.call" || opLow == "mcp_call" || opLow == "run_tool" {
		return opLow + ":" + strings.ToLower(strings.TrimSpace(detail))
	}
	return opLow
}

func matchesDenyPattern(detail string, patterns []string) (string, bool) {
	if strings.TrimSpace(detail) == "" || len(patterns) == 0 {
		return "", false
	}
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if re, err := regexp.Compile("(?i)" + pat); err == nil {
			if re.MatchString(detail) {
				return pat, true
			}
		} else if strings.Contains(strings.ToLower(detail), strings.ToLower(pat)) {
			return pat, true
		}
	}
	return "", false
}

func hasCompoundShellMeta(detail string) bool {
	return strings.ContainsAny(detail, "\r\n;&|`<>") || strings.Contains(detail, "$(")
}

func matchesAllowPrefix(op, detail string, prefixes []string) bool {
	opLow := strings.ToLower(strings.TrimSpace(op))
	if opLow != "sh" && opLow != "shell" {
		return false
	}
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" || hasCompoundShellMeta(trimmed) {
		return false
	}
	for _, pref := range prefixes {
		p := strings.TrimSpace(pref)
		if p != "" && strings.HasPrefix(strings.ToLower(trimmed), strings.ToLower(p)) {
			return true
		}
	}
	return false
}

type nonInteractiveKey struct{}

// WithNonInteractive keeps existing policy decisions but never creates a pending prompt.
func WithNonInteractive(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonInteractiveKey{}, true)
}

// Evaluate checks policy rules and, in ModeAsk, waits for interactive user approval.
func (b *Broker) Evaluate(ctx context.Context, in EvalInput) (bool, string) {
	if err := ctx.Err(); err != nil {
		return false, "approval canceled: " + err.Error()
	}
	pol := b.store.Get()
	risk, reason := ClassifyOp(in.Op, in.Detail, in.ReadOnlyHint)

	if pat, denied := matchesDenyPattern(in.Detail, pol.DenyPatterns); denied {
		return false, fmt.Sprintf("blocked by security deny rule (%s)", pat)
	}

	if in.ForceReadOnly || pol.Mode == ModeReadOnly {
		if risk == RiskLow {
			return true, ""
		}
		if in.ForceReadOnly {
			return false, fmt.Sprintf("blocked in read-only subagent mode (%s: %s)", risk, reason)
		}
		return false, fmt.Sprintf("blocked by read-only security policy (%s: %s)", risk, reason)
	}

	if pol.Mode == ModeAuto {
		return true, ""
	}

	// ModeAsk: auto-allow low-risk ops, explicit allow prefixes (non-high-risk, single command),
	// or session-remembered fingerprints (never auto-bypass RiskHigh or compound shell chains).
	if risk == RiskLow {
		return true, ""
	}
	if risk != RiskHigh && matchesAllowPrefix(in.Op, in.Detail, pol.AllowShellPrefixes) {
		return true, ""
	}
	isShellOp := strings.EqualFold(strings.TrimSpace(in.Op), "sh") || strings.EqualFold(strings.TrimSpace(in.Op), "shell")
	allowSessionLookup := risk != RiskHigh && (!isShellOp || !hasCompoundShellMeta(in.Detail))

	fp := buildFingerprint(in.Op, in.Summary)
	if isShellOp {
		fp = buildFingerprint(in.Op, in.Detail)
	}
	sessKey := strings.TrimSpace(in.SessionKey)
	if sessKey == "" {
		sessKey = strings.TrimSpace(in.Room) + ":" + strings.TrimSpace(in.Actor)
	}

	b.mu.Lock()
	if allowSessionLookup {
		if sessAllows := b.sessionAllows[sessKey]; sessAllows != nil && sessAllows[fp] {
			b.mu.Unlock()
			return true, ""
		}
	}
	if ctx.Value(nonInteractiveKey{}) == true {
		b.mu.Unlock()
		return false, "APPROVAL_REQUIRED: interactive approval is disabled for this job"
	}
	timeout := time.Duration(pol.ApprovalTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	now := time.Now().UTC()
	req := Request{
		ID:          newApprovalID(),
		SessionKey:  sessKey,
		Room:        in.Room,
		Actor:       in.Actor,
		Op:          in.Op,
		Summary:     in.Summary,
		Detail:      in.Detail,
		CWD:         in.CWD,
		Risk:        risk,
		Reason:      reason,
		Fingerprint: fp,
		CreatedAt:   now.Format(time.RFC3339),
		ExpiresAt:   now.Add(timeout).Format(time.RFC3339),
	}
	item := &pendingItem{
		req: req,
		ch:  make(chan Decision, 1),
	}
	b.pending[req.ID] = item
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.pending, req.ID)
		b.mu.Unlock()
	}()

	if b.onEvent != nil {
		b.onEvent("approval.requested", req)
	}

	resolveDecision := func(dec Decision) (bool, string) {
		if dec == DecisionAllowSession && allowSessionLookup {
			b.mu.Lock()
			if b.sessionAllows[sessKey] == nil {
				b.sessionAllows[sessKey] = make(map[string]bool)
			}
			b.sessionAllows[sessKey][fp] = true
			b.mu.Unlock()
		}
		if b.onEvent != nil {
			b.onEvent("approval.resolved", map[string]any{
				"id":         req.ID,
				"sessionKey": sessKey,
				"room":       req.Room,
				"actor":      req.Actor,
				"decision":   dec,
			})
		}
		if dec == DecisionAllowOnce || dec == DecisionAllowSession {
			return true, ""
		}
		return false, fmt.Sprintf("user denied approval for %s (%s)", in.Op, req.ID)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case dec := <-item.ch:
		return resolveDecision(dec)

	case <-timer.C:
		b.mu.Lock()
		_, stillPending := b.pending[req.ID]
		if stillPending {
			delete(b.pending, req.ID)
		}
		b.mu.Unlock()
		if !stillPending {
			// Decide() won the race just before timeout; honor user's decision.
			return resolveDecision(<-item.ch)
		}
		if b.onEvent != nil {
			b.onEvent("approval.resolved", map[string]any{
				"id":         req.ID,
				"sessionKey": sessKey,
				"room":       req.Room,
				"actor":      req.Actor,
				"decision":   "timeout",
			})
		}
		return false, fmt.Sprintf("approval timed out after %ds (%s)", pol.ApprovalTimeoutSec, req.ID)

	case <-ctx.Done():
		b.mu.Lock()
		_, stillPending := b.pending[req.ID]
		if stillPending {
			delete(b.pending, req.ID)
		}
		b.mu.Unlock()
		if !stillPending {
			select {
			case dec := <-item.ch:
				return resolveDecision(dec)
			default:
			}
		}
		if b.onEvent != nil {
			b.onEvent("approval.resolved", map[string]any{
				"id":         req.ID,
				"sessionKey": sessKey,
				"room":       req.Room,
				"actor":      req.Actor,
				"decision":   "canceled",
			})
		}
		return false, "approval canceled: " + ctx.Err().Error()
	}
}

// Pending returns all currently awaiting approval requests sorted by creation time.
func (b *Broker) Pending(sessionKey string) []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	filter := strings.TrimSpace(sessionKey)
	out := make([]Request, 0, len(b.pending))
	for _, it := range b.pending {
		if filter != "" && !strings.EqualFold(it.req.SessionKey, filter) {
			continue
		}
		out = append(out, it.req)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// Decide resolves a pending approval request by ID.
func (b *Broker) Decide(id string, dec Decision) error {
	switch dec {
	case DecisionAllowOnce, DecisionAllowSession, DecisionDeny:
	default:
		return fmt.Errorf("INVALID_DECISION: %q (expected allow_once, allow_session, or deny)", dec)
	}
	b.mu.Lock()
	item, ok := b.pending[strings.TrimSpace(id)]
	if ok {
		delete(b.pending, strings.TrimSpace(id))
	}
	b.mu.Unlock()
	if !ok {
		return fmt.Errorf("APPROVAL_NOT_FOUND: %q is not pending", id)
	}
	select {
	case item.ch <- dec:
	default:
	}
	return nil
}

// ClearSession drops remembered allow_session approvals for a session.
func (b *Broker) ClearSession(sessionKey string) {
	b.mu.Lock()
	delete(b.sessionAllows, strings.TrimSpace(sessionKey))
	b.mu.Unlock()
}
