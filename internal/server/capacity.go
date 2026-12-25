package server

import (
	"context"
	"fmt"
	"strings"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

type profileLimits struct {
	profiles map[string]extbridge.ConnectedProfile
	maxConc  int
}

func (s *Server) profileLimits() profileLimits {
	maxConc := protocol.DefaultPoolMaxConcurrentPerAccount
	if pool := s.resolveAccountPool(); pool != nil {
		if v := pool.Policy().MaxConcurrentPerAccount; v > 0 {
			maxConc = v
		}
	}
	if maxConc > protocol.MaxPoolConcurrentPerAccount {
		maxConc = protocol.MaxPoolConcurrentPerAccount
	}
	l := profileLimits{
		profiles: make(map[string]extbridge.ConnectedProfile),
		maxConc:  maxConc,
	}
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		if !st.Connected {
			return l
		}
		for _, p := range st.Profiles {
			l.profiles[p.ProfileID] = p
		}
	}
	return l
}

func (l profileLimits) verifiedBuild(a protocol.WebLLMAccount) bool {
	return l.profiles[nonEmptyStr(a.ProfileID, "default")].BuildVerified
}

func (l profileLimits) effectiveMaxConc() int {
	if l.maxConc <= 0 {
		return protocol.DefaultPoolMaxConcurrentPerAccount
	}
	if l.maxConc > protocol.MaxPoolConcurrentPerAccount {
		return protocol.MaxPoolConcurrentPerAccount
	}
	return l.maxConc
}

func (l profileLimits) limit(a protocol.WebLLMAccount) int {
	pid := nonEmptyStr(a.ProfileID, "default")
	p := l.profiles[pid]
	if !p.BuildVerified || a.BindingError != "" || !a.Enabled || a.VerificationRequired || a.IntroPage {
		return 0
	}
	switch a.Status {
	case protocol.AccountStatusCooldown, protocol.AccountStatusExhausted, protocol.AccountStatusNeedsLogin, protocol.AccountStatusDisabled:
		return 0
	}
	return l.effectiveMaxConc()
}

func (s *Server) reserveURL(slot, target string) (webLLMAccountSelection, error) {
	u, _ := state.ExtractGeminiAuthUser(target)
	for _, a := range s.resolveAccountPool().List() {
		if a.ProfileID == "" && a.AuthUser == u {
			bound, _, err := s.reserveAccount(slot, a.ID, 0)
			if err != nil {
				return webLLMAccountSelection{}, err
			}
			if bound.AuthUser != u || bound.ProfileID != "" {
				s.resolveAccountPool().ReleaseWorker(slot)
				return webLLMAccountSelection{}, fmt.Errorf("ACCOUNT_MISMATCH: binding changed")
			}
			return webLLMAccountSelection{AccountID: a.ID, ProfileID: "default", AuthUser: u, HasAuthUser: true, GeminiURL: target, EnvOverride: true}, nil
		}
	}
	return webLLMAccountSelection{}, fmt.Errorf("ACCOUNT_NOT_FOUND: URL requires a matching default profile binding or explicit account")
}

func (s *Server) reserveAccount(slot, preferred string, probeLanes int) (protocol.WebLLMAccount, string, error) {
	l := s.profileLimits()
	if len(l.profiles) == 0 {
		return protocol.WebLLMAccount{}, "", protocol.ErrExtNotConnected("")
	}
	capacity := func(a protocol.WebLLMAccount) int {
		if probeLanes > 0 {
			if (preferred != "" && a.ID != preferred) || !a.IsNeon || !protocol.IsPaidAccountPlan(a.Plan) {
				return 0
			}
			return probeLanes
		}
		return l.limit(a)
	}
	a, err := s.resolveAccountPool().ReserveWorker(strings.TrimSpace(slot), preferred, l.verifiedBuild, capacity)
	if err != nil {
		// The legacy empty-pool fallback must not dispatch without a verified profile.
		if code := bridgeErrorCode(err); code == "NO_HEALTHY_ACCOUNT" || code == "ACCOUNT_NOT_FOUND" {
			status := 409
			if code == "ACCOUNT_NOT_FOUND" {
				status = 404
			}
			return protocol.WebLLMAccount{}, "", protocol.NewDomainError(code, status, false, "", err.Error(), err)
		}
		return protocol.WebLLMAccount{}, "", err
	}
	return a, protocol.GeminiURLForAuthUser(a.AuthUser), nil
}

// reserveAccountWithWake reserves a worker slot and silently wakes offline healthy Pro profiles
// on demand when an explicit target is offline or online capacity is exhausted.
func (s *Server) reserveAccountWithWake(ctx context.Context, slot, preferred string, probeLanes int) (protocol.WebLLMAccount, string, error) {
	preferred = strings.TrimSpace(preferred)
	pool := s.resolveAccountPool()
	br := s.resolveAccountExtBridge()

	// 1. If the caller explicitly targeted an offline healthy eligible account, wake its profile first.
	if preferred != "" && pool != nil && br != nil {
		if acct, ok := pool.Get(preferred); ok && acct.Enabled && acct.BindingError == "" && !acct.IntroPage && !acct.VerificationRequired {
			if !(pool.Policy().SkipFree && protocol.NormalizeAccountPlan(acct.Plan) == protocol.AccountPlanFree) {
				pid := strings.TrimSpace(acct.ProfileID)
				if pid != "" && !strings.EqualFold(pid, "default") && !isProfileConnected(br, pid) {
					wakeCtx, cancel := context.WithTimeout(ctx, profileWakeTimeout)
					_ = s.ensureProfileConnected(wakeCtx, pid)
					cancel()
				}
			}
		}
	}

	a, target, err := s.reserveAccount(slot, preferred, probeLanes)
	if err == nil || preferred != "" || probeLanes > 0 || pool == nil || br == nil {
		return a, target, err
	}

	code := bridgeErrorCode(err)
	if code != "EXT_NOT_CONNECTED" && code != "EXT_PROFILE_NOT_CONNECTED" && code != "ACCOUNT_AT_CAPACITY" {
		return a, target, err
	}

	// 2. Manual strategy: wake the active account's offline profile if applicable.
	pol := pool.Policy()
	if pol.Strategy == protocol.PoolStrategyManual {
		if acct, ok := pool.Get(pol.ActiveAccountID); ok && isHealthyWakeableProAccount(acct) {
			pid := strings.TrimSpace(acct.ProfileID)
			if pid != "" && !strings.EqualFold(pid, "default") && !isProfileConnected(br, pid) {
				wakeCtx, cancel := context.WithTimeout(ctx, profileWakeTimeout)
				woken := s.ensureProfileConnected(wakeCtx, pid)
				cancel()
				if woken {
					return s.reserveAccount(slot, preferred, probeLanes)
				}
			}
		}
		return a, target, err
	}

	// 3. least_busy strategy: wake offline healthy Pro profiles on demand and retry reservation.
	candidates := s.wakeableOfflineProAccounts()
	tried := make(map[string]bool, len(candidates))
	for _, cand := range candidates {
		pid := strings.TrimSpace(cand.ProfileID)
		key := strings.ToLower(pid)
		if pid == "" || tried[key] {
			continue
		}
		tried[key] = true
		wakeCtx, cancel := context.WithTimeout(ctx, profileWakeTimeout)
		woken := s.ensureProfileConnected(wakeCtx, pid)
		cancel()
		if !woken {
			continue
		}
		if a2, target2, err2 := s.reserveAccount(slot, preferred, probeLanes); err2 == nil {
			return a2, target2, nil
		} else {
			err = err2
		}
	}
	return a, target, err
}
