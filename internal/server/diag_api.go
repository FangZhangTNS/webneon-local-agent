package server

import (
	"net/http"
	"os"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

const (
	diagMaxRPCTraces    = 100
	diagMaxStageLogLine = 80
)

type DiagServerSummary struct {
	BuildID                  string              `json:"buildId,omitempty"`
	ExpectedExtensionBuildID string              `json:"expectedExtensionBuildId,omitempty"`
	Version                  string              `json:"version"`
	BuildCommit              string              `json:"buildCommit"`
	PID                      int                 `json:"pid"`
	Addr                     string              `json:"addr"`
	ExtPort                  int                 `json:"extPort"`
	WindowMode               protocol.WindowMode `json:"windowMode"`
}

type DiagAccountSummary struct {
	ID            string   `json:"id"`
	AuthUser      int      `json:"authUser"`
	EmailMasked   string   `json:"emailMasked,omitempty"`
	Status        string   `json:"status"`
	Plan          string   `json:"plan"`
	IsNeon        bool     `json:"isNeon"`
	Enabled       bool     `json:"enabled"`
	Priority      int      `json:"priority"`
	TotalTurns    int      `json:"totalTurns"`
	FailCount     int      `json:"failCount"`
	CooldownUntil string   `json:"cooldownUntil,omitempty"`
	ActiveWorkers []string `json:"activeWorkers,omitempty"`
}

type DiagAccountPoolSummary struct {
	Policy   protocol.PoolPolicy       `json:"policy"`
	Stats    protocol.AccountPoolStats `json:"stats"`
	Accounts []DiagAccountSummary      `json:"accounts"`
}

type DiagBundle struct {
	GeneratedAt     string                    `json:"generatedAt"`
	Server          DiagServerSummary         `json:"server"`
	Paths           state.AppPaths            `json:"paths"`
	ExtBridge       extbridge.Status          `json:"extBridge"`
	DOMContracts    DOMContractsHealth        `json:"domContracts"`
	RecentRPCTraces []extbridge.RPCTraceEntry `json:"recentRpcTraces"`
	RecentJobTraces []extbridge.RPCTraceEntry `json:"recentJobTraces"`
	AccountPool     DiagAccountPoolSummary    `json:"accountPool"`
	WebLLMDB        state.WebLLMDBHealth      `json:"webLLMDb"`
	StageLogTail    []string                  `json:"stageLogTail"`
}

func maskDiagEmail(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || domain == "" {
		return "***"
	}
	r := []rune(local)
	if len(r) <= 1 {
		return "*@" + domain
	}
	return string(r[0]) + "***@" + domain
}

func sanitizeExtStatusForDiag(st extbridge.Status) extbridge.Status {
	if len(st.RecentEvents) == 0 {
		return st
	}
	clean := make([]extbridge.EventRecord, len(st.RecentEvents))
	for i, ev := range st.RecentEvents {
		clean[i] = extbridge.EventRecord{
			Seq:   ev.Seq,
			At:    ev.At,
			Event: ev.Event,
		}
	}
	st.RecentEvents = clean
	return st
}

func (s *Server) buildDiagBundle() DiagBundle {
	var extStatus extbridge.Status
	var traces, jobs []extbridge.RPCTraceEntry
	if s.extBridge != nil {
		extStatus = sanitizeExtStatusForDiag(s.extBridge.Status())
		traces, jobs = s.extBridge.DiagnosticTraces(diagMaxRPCTraces)
	} else if br := s.resolveAccountExtBridge(); br != nil {
		extStatus = sanitizeExtStatusForDiag(br.Status())
	}
	if traces == nil {
		traces = []extbridge.RPCTraceEntry{}
	}
	if jobs == nil {
		jobs = []extbridge.RPCTraceEntry{}
	}

	poolSnap := s.accountPoolSnapshot()
	acctSummaries := make([]DiagAccountSummary, 0, len(poolSnap.Accounts))
	for _, a := range poolSnap.Accounts {
		acctSummaries = append(acctSummaries, DiagAccountSummary{
			ID:            a.ID,
			AuthUser:      a.AuthUser,
			EmailMasked:   maskDiagEmail(a.Email),
			Status:        a.Status,
			Plan:          a.Plan,
			IsNeon:        a.IsNeon,
			Enabled:       a.Enabled,
			Priority:      a.Priority,
			TotalTurns:    a.TotalTurns,
			FailCount:     a.FailCount,
			CooldownUntil: a.CooldownUntil,
			ActiveWorkers: a.ActiveWorkers,
		})
	}

	var wgHealth state.WebLLMDBHealth
	if s.direct != nil && s.direct.WebLLMDB() != nil {
		wgHealth = s.direct.WebLLMDB().Health()
	}

	paths := s.paths
	if strings.TrimSpace(paths.ConfigDir) == "" {
		paths = state.ResolveAppPaths()
	}
	logPath := s.stageLogPath
	if strings.TrimSpace(logPath) == "" {
		logPath = paths.StageLogFile
	}
	logTail := TailFileLines(logPath, diagMaxStageLogLine)

	s.windowMu.RLock()
	wm := s.windowMode
	s.windowMu.RUnlock()

	return DiagBundle{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Server: DiagServerSummary{
			BuildID:                  version.SourceBuild,
			ExpectedExtensionBuildID: version.ExtensionBuild,
			Version:                  s.buildVersion,
			BuildCommit:              s.buildCommit,
			PID:                      os.Getpid(),
			Addr:                     s.Addr(),
			ExtPort:                  s.ExtPort(),
			WindowMode:               wm,
		},
		Paths:           paths,
		ExtBridge:       extStatus,
		DOMContracts:    s.domContractsHealth(),
		RecentRPCTraces: traces,
		RecentJobTraces: jobs,
		AccountPool: DiagAccountPoolSummary{
			Policy:   poolSnap.Policy,
			Stats:    poolSnap.Stats,
			Accounts: acctSummaries,
		},
		WebLLMDB:     wgHealth,
		StageLogTail: logTail,
	}
}

func (s *Server) handleDiagBundle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	writeOK(w, s.buildDiagBundle())
}
