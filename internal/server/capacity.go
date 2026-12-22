package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

// A release requires evidence for every workload on the same browser, layout and build.
type capacityReport struct {
	Cumulative []struct {
		Config struct {
			AccountID, ProfileID, BuildID, ExtensionBuildID, BrowserVersion, Layout, ProbeSHA256, Environment, Plan string
			AuthUser                                                                                                int
		}
		Suite, Load, Topology, Cohort                        string
		Admitted, FirstSuccess, CompletedWaves, PeakInFlight int
		HardStop, ReleaseEligible                            bool
	}
	HardStop bool
}

type profileLimits struct {
	profiles    map[string]extbridge.ConnectedProfile
	serverBuild string
	report      capacityReport
	verifiedAt  string
}

func (s *Server) profileLimits() profileLimits {
	l := profileLimits{profiles: make(map[string]extbridge.ConnectedProfile)}
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		if !st.Connected {
			return l
		}
		l.serverBuild = st.ServerBuildID
		for _, p := range st.Profiles {
			l.profiles[p.ProfileID] = p
		}
	}
	if s.paths.ConfigDir == "" || l.serverBuild == "" {
		return l
	}
	path := filepath.Join(s.paths.ConfigDir, "verified-capacity.json")
	if st, err := os.Stat(path); err == nil && st.Size() <= 4<<20 {
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &l.report) == nil && !l.report.HardStop {
			l.verifiedAt = st.ModTime().UTC().Format(time.RFC3339)
		}
	}
	return l
}

func (l profileLimits) verifiedBuild(a protocol.WebLLMAccount) bool {
	return l.profiles[nonEmptyStr(a.ProfileID, "default")].BuildVerified
}

func (l profileLimits) limit(a protocol.WebLLMAccount) int {
	pid := nonEmptyStr(a.ProfileID, "default")
	p := l.profiles[pid]
	if !p.BuildVerified || a.BindingError != "" {
		return 0
	}
	if l.verifiedAt == "" || !a.IsNeon || a.Layout == "" || a.VerificationRequired || a.IntroPage {
		return 1
	}
	type group struct {
		layout, probe, environment, topology, cohort string
		lanes                                        int
	}
	loads := make(map[group]map[string]bool)
	for _, r := range l.report.Cumulative {
		c := r.Config
		if c.AccountID != a.ID || c.ProfileID != pid || c.AuthUser != a.AuthUser || c.Plan != a.Plan ||
			c.BuildID != l.serverBuild || c.ExtensionBuildID != p.BuildID || c.BrowserVersion != p.BrowserVersion ||
			c.Layout != a.Layout || len(c.ProbeSHA256) != 64 || len(r.Cohort) != 64 || r.Suite != "gradient" || r.HardStop ||
			!r.ReleaseEligible || r.Admitted < 20 || r.FirstSuccess > r.Admitted || r.FirstSuccess*20 < 19*r.Admitted || r.CompletedWaves < 3 {
			continue
		}
		var profiles, lanes int
		if _, err := fmt.Sscanf(r.Topology, "%dx%d", &profiles, &lanes); err != nil || profiles < 1 || (lanes != 2 && lanes != 4) || profiles*lanes > 8 || r.PeakInFlight != profiles*lanes {
			continue
		}
		g := group{c.Layout, c.ProbeSHA256, c.Environment, r.Topology, r.Cohort, lanes}
		if loads[g] == nil {
			loads[g] = map[string]bool{}
		}
		loads[g][r.Load] = true
	}
	limit := 1
	for g, tests := range loads {
		if tests["echo44"] && tests["echo3704"] && tests["echo4000"] && tests["mp3"] && tests["midi-mp3"] && tests["read3"] {
			limit = max(limit, g.lanes)
		}
	}
	return limit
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
