package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

const (
	maxExtUploadBytes    = 25 << 20 // 25 MiB (Gemini attachment upload safety cap)
	maxExtDownloadBytes  = 50 << 20 // 50 MiB per sandbox artifact written back to workspace
	maxDOMContractAlerts = 64
	domContractAlertTTL  = 30 * time.Minute
	maxExtRPCTimeout     = 5 * time.Minute
	extTokenFilename     = "ext-token"
)

var allowedExtRPCMethods = map[string]bool{
	"ping":                 true,
	"profile.setId":        true,
	"extension.reloadIdle": true,
	"windows.summary":      true,
	"worker.open":          true,
	"worker.close":         true,
	"worker.clearDraft":    true,
	"worker.closeIdle":     true,
	"worker.send":          true,
	"worker.poll":          true,
	"worker.stop":          true,
	"worker.inspect":       true,
	"worker.retract":       true,
	"worker.prepare":       true,
	"worker.prepareNeon":   true,
	"worker.upload":        true,
	"worker.uploadFile":    true,
	"worker.fetchArtifact": true,
	"worker.listArtifacts": true,
	"worker.windowState":   true,
	"worker.contractProbe": true,
	"accounts.probe":       true,
	"accounts.scan":        true,
	"accounts.switch":      true,
	"accounts.open":        true,
	"accounts.add":         true,
	"accounts.close":       true,
}

// DOMContractAlert represents one DOM selector/contract drift alert pushed by the
// Chrome MV3 extension via the `worker.contractAlert` bridge event.
type DOMContractAlert struct {
	profileID       string
	tabID           int
	Contract        string    `json:"contract"`
	Slot            string    `json:"slot,omitempty"`
	URL             string    `json:"url,omitempty"`
	Status          string    `json:"status,omitempty"` // "degraded" | "broken" | "ok"
	AdapterVersion  string    `json:"adapterVersion,omitempty"`
	Trigger         string    `json:"trigger,omitempty"`
	Selector        string    `json:"selector,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	Severity        string    `json:"severity,omitempty"`
	Detail          string    `json:"detail,omitempty"`
	FailedCritical  []string  `json:"failedCritical,omitempty"`
	FailedWarn      []string  `json:"failedWarn,omitempty"`
	FallbackMatches []string  `json:"fallbackMatches,omitempty"`
	Count           int       `json:"count"`
	FirstSeen       string    `json:"firstSeen"`
	LastSeen        string    `json:"lastSeen"`
	receivedAt      time.Time // unexported monotonic/server timestamp for 30m TTL expiry
}

// DOMContractsHealth summarizes live Gemini Web DOM contract health observed by the extension.
type DOMContractsHealth struct {
	Healthy        bool               `json:"healthy"`
	Status         string             `json:"status"` // "ok" | "degraded" | "broken"
	AdapterVersion string             `json:"adapterVersion,omitempty"`
	AlertCount     int                `json:"alertCount"`
	LastAlertAt    string             `json:"lastAlertAt,omitempty"`
	Alerts         []DOMContractAlert `json:"alerts"`
}

// ExtStatusResponse extends extbridge.Status with DOM contract health telemetry while
// keeping all existing top-level JSON fields 100% backward compatible.
type ExtStatusResponse struct {
	extbridge.Status
	DOMContracts DOMContractsHealth `json:"domContracts"`
}

// startExtBridge launches the loopback WebSocket listener for the bundled Chrome MV3 extension.
// Default port is 17325, overridable via WLA_EXT_PORT ("off"/"0" disables fixed port).
// If the configured fixed port is already occupied (e.g. concurrent tests alongside a live Stage),
// it falls back to an ephemeral loopback port so server startup never fails.
func startExtBridge() *extbridge.Bridge {
	raw := strings.TrimSpace(os.Getenv("WLA_EXT_PORT"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("WLA_EXT_PORT"))
	}
	if strings.EqualFold(raw, "off") || strings.EqualFold(raw, "disabled") {
		return nil
	}
	port := extbridge.DefaultPort
	if raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 && parsed <= 65535 {
			port = parsed
		}
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	b, err := extbridge.Listen(addr)
	if err != nil && port != 0 {
		// Fallback to ephemeral loopback port (keeps unit tests isolated from a running Stage),
		// but explicitly record and log the preferred port conflict so operators are alerted.
		fallback, fbErr := extbridge.Listen("127.0.0.1:0")
		if fbErr != nil {
			slog.Warn("extbridge failed to bind preferred and fallback ports",
				"preferredPort", port,
				"listenErr", err,
				"fallbackErr", fbErr,
			)
			return nil
		}
		hint := fmt.Sprintf("preferred extension port %d is already occupied; fell back to %s (Chrome extension connects to %d — close conflicting process or restart Stage)", port, fallback.Addr(), port)
		fallback.SetPortConflict(port, hint)
		slog.Warn("extbridge port conflict; fell back to ephemeral port",
			"portConflict", true,
			"preferredPort", port,
			"actualAddr", fallback.Addr(),
			"listenErr", err,
		)
		applyPreferredLocalExtensionIDs(fallback)
		return fallback
	}
	applyPreferredLocalExtensionIDs(b)
	return b
}

// computeChromeUnpackedExtID matches Chromium's deterministic unpacked extension ID
// derivation: SHA-256 of UTF-16LE path on Windows (UTF-8 elsewhere), first 16 bytes
// mapped from hex nibbles 0..15 to letters a..p.
func computeChromeUnpackedExtID(path string) string {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" {
		return ""
	}
	var raw []byte
	if runtime.GOOS == "windows" {
		u16 := utf16.Encode([]rune(cleaned))
		raw = make([]byte, len(u16)*2)
		for i, v := range u16 {
			binary.LittleEndian.PutUint16(raw[i*2:], v)
		}
	} else {
		raw = []byte(cleaned)
	}
	sum := sha256.Sum256(raw)
	var out [32]byte
	for i := 0; i < 16; i++ {
		out[i*2] = 'a' + (sum[i] >> 4)
		out[i*2+1] = 'a' + (sum[i] & 0x0f)
	}
	return string(out[:])
}

func isWLAManifestDir(dir string) bool {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if cleaned == "" || cleaned == "." {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(cleaned, "manifest.json"))
	if err != nil || len(raw) == 0 {
		return false
	}
	var m struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(m.Name), "WebNeon Bridge")
}

// discoverLocalChromeWLAExtensionDirs inspects local Chrome profiles' extension settings
// (strictly read-only) to find any additional unpacked copies of the genuine
// "WebNeon Bridge" extension (e.g., workspace dev copy alongside installed copy)
// so all user profiles coexist cleanly without HTTP 403 origin pinning conflicts.
func discoverLocalChromeWLAExtensionDirs() []string {
	var out []string
	if wd, err := os.Getwd(); err == nil && wd != "" {
		cand := filepath.Join(wd, "extension")
		if isWLAManifestDir(cand) {
			out = append(out, cand)
		}
	}
	userDataDir := strings.TrimSpace(localChromeUserDataDirFunc())
	if userDataDir == "" {
		return out
	}
	entries, err := os.ReadDir(userDataDir)
	if err != nil {
		return out
	}
	type extEntry struct {
		Path           string `json:"path"`
		State          *int   `json:"state"`
		DisableReasons []any  `json:"disable_reasons"`
	}
	type prefDoc struct {
		Extensions struct {
			Settings map[string]extEntry `json:"settings"`
		} `json:"extensions"`
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name != "Default" && !strings.HasPrefix(name, "Profile") {
			continue
		}
		profDir := filepath.Join(userDataDir, name)
		for _, fn := range []string{"Secure Preferences", "Preferences"} {
			raw, err := os.ReadFile(filepath.Join(profDir, fn))
			if err != nil || len(raw) == 0 {
				continue
			}
			var doc prefDoc
			if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Extensions.Settings) == 0 {
				continue
			}
			for _, item := range doc.Extensions.Settings {
				if item.State != nil && *item.State == 0 {
					continue
				}
				if len(item.DisableReasons) > 0 {
					continue
				}
				p := strings.TrimSpace(item.Path)
				if p != "" && isWLAManifestDir(p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func preferredLocalExtensionIDsAndDirs() ([]string, []string) {
	extDir := strings.TrimSpace(resolveExtensionDirFunc())
	var candidates []string
	if extDir != "" {
		candidates = append(candidates, extDir)
		if abs, err := filepath.Abs(extDir); err == nil && abs != "" {
			candidates = append(candidates, abs)
		}
		if realDir, err := filepath.EvalSymlinks(extDir); err == nil && realDir != "" {
			candidates = append(candidates, realDir)
		}
	}
	for _, extra := range discoverLocalChromeWLAExtensionDirs() {
		candidates = append(candidates, extra)
		if abs, err := filepath.Abs(extra); err == nil && abs != "" {
			candidates = append(candidates, abs)
		}
		if realDir, err := filepath.EvalSymlinks(extra); err == nil && realDir != "" {
			candidates = append(candidates, realDir)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	seenID := make(map[string]bool)
	seenDir := make(map[string]bool)
	var ids []string
	var dirs []string
	addPath := func(p string) {
		id := computeChromeUnpackedExtID(p)
		if id != "" && !seenID[id] {
			seenID[id] = true
			ids = append(ids, id)
		}
	}
	for _, p := range candidates {
		cleaned := filepath.Clean(p)
		normDir := cleaned
		if runtime.GOOS == "windows" {
			normDir = strings.ToLower(normDir)
		}
		if normDir != "" && !seenDir[normDir] {
			seenDir[normDir] = true
			dirs = append(dirs, cleaned)
		}
		addPath(cleaned)
		if runtime.GOOS == "windows" && len(cleaned) >= 2 && cleaned[1] == ':' {
			addPath(strings.ToUpper(cleaned[:1]) + cleaned[1:])
			addPath(strings.ToLower(cleaned[:1]) + cleaned[1:])
		}
	}
	return ids, dirs
}

func applyPreferredLocalExtensionIDs(br *extbridge.Bridge) {
	if br == nil {
		return
	}
	ids, _ := preferredLocalExtensionIDsAndDirs()
	if len(ids) > 0 {
		br.SetPreferredExtensionIDs(ids)
	}
}

// ExtBridge returns the Stage's Chrome extension WebSocket bridge (may be nil if disabled).
func (s *Server) ExtBridge() *extbridge.Bridge {
	return s.extBridge
}

// recordDOMContractAlert caches a `worker.contractAlert` push event emitted by the
// Chrome MV3 extension so /api/ext/status and /api/diag/bundle expose DOM contract drift.
func (s *Server) recordDOMContractAlert(ev extbridge.EventRecord) {
	if s == nil {
		return
	}
	var raw struct {
		TabID           int      `json:"tabId"`
		Contract        string   `json:"contract"`
		Name            string   `json:"name"`
		Kind            string   `json:"kind"`
		Slot            string   `json:"slot"`
		URL             string   `json:"url"`
		Status          string   `json:"status"`
		AdapterVersion  string   `json:"adapterVersion"`
		Trigger         string   `json:"trigger"`
		Selector        string   `json:"selector"`
		Reason          string   `json:"reason"`
		Message         string   `json:"message"`
		Severity        string   `json:"severity"`
		Detail          string   `json:"detail"`
		FailedCritical  []string `json:"failedCritical"`
		FailedWarn      []string `json:"failedWarn"`
		FallbackMatches []string `json:"fallbackMatches"`
		ProbedAt        string   `json:"probedAt"`
	}
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &raw)
	}
	contract := strings.TrimSpace(raw.Contract)
	if contract == "" {
		contract = strings.TrimSpace(raw.Name)
	}
	if contract == "" {
		contract = strings.TrimSpace(raw.Kind)
	}
	if contract == "" {
		if len(raw.FailedCritical) > 0 {
			contract = strings.Join(raw.FailedCritical, ",")
		} else if len(raw.FailedWarn) > 0 {
			contract = strings.Join(raw.FailedWarn, ",")
		} else if len(raw.FallbackMatches) > 0 {
			contract = strings.Join(raw.FallbackMatches, ",")
		} else {
			contract = "dom.contract"
		}
	}
	status := strings.ToLower(strings.TrimSpace(raw.Status))
	if status == "" {
		if len(raw.FailedCritical) > 0 {
			status = "broken"
		} else {
			status = "degraded"
		}
	}
	reason := strings.TrimSpace(raw.Reason)
	if reason == "" {
		reason = strings.TrimSpace(raw.Message)
	}
	if reason == "" && (len(raw.FailedCritical) > 0 || len(raw.FailedWarn) > 0 || len(raw.FallbackMatches) > 0) {
		var parts []string
		if len(raw.FailedCritical) > 0 {
			parts = append(parts, "critical="+strings.Join(raw.FailedCritical, ","))
		}
		if len(raw.FailedWarn) > 0 {
			parts = append(parts, "warn="+strings.Join(raw.FailedWarn, ","))
		}
		if len(raw.FallbackMatches) > 0 {
			parts = append(parts, "fallback="+strings.Join(raw.FallbackMatches, ","))
		}
		reason = strings.Join(parts, "; ")
	}
	severity := strings.TrimSpace(raw.Severity)
	if severity == "" {
		if status == "broken" || len(raw.FailedCritical) > 0 {
			severity = "critical"
		} else {
			severity = "warn"
		}
	}
	slot := strings.TrimSpace(raw.Slot)
	receivedAt := ev.At.UTC()
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	nowStr := strings.TrimSpace(raw.ProbedAt)
	if nowStr == "" {
		nowStr = receivedAt.Format(time.RFC3339)
	}
	key := fmt.Sprintf("%q:%d:%q:%q", ev.ProfileID, raw.TabID, slot, contract)

	s.domContractsMu.Lock()
	if s.domContractAlerts == nil {
		s.domContractAlerts = make(map[string]*DOMContractAlert)
	}
	s.pruneExpiredDOMContractAlertsLocked(time.Now().UTC())
	if cur, ok := s.domContractAlerts[key]; ok && cur != nil {
		cur.Count++
		cur.LastSeen = nowStr
		cur.receivedAt = receivedAt
		if status != "" {
			cur.Status = status
		}
		if raw.AdapterVersion != "" {
			cur.AdapterVersion = strings.TrimSpace(raw.AdapterVersion)
		}
		if raw.Trigger != "" {
			cur.Trigger = strings.TrimSpace(raw.Trigger)
		}
		if raw.URL != "" {
			cur.URL = strings.TrimSpace(raw.URL)
		}
		if raw.Selector != "" {
			cur.Selector = strings.TrimSpace(raw.Selector)
		}
		if reason != "" {
			cur.Reason = reason
		}
		if severity != "" {
			cur.Severity = severity
		}
		if raw.Detail != "" {
			cur.Detail = strings.TrimSpace(raw.Detail)
		}
		if len(raw.FailedCritical) > 0 {
			cur.FailedCritical = append([]string(nil), raw.FailedCritical...)
		}
		if len(raw.FailedWarn) > 0 {
			cur.FailedWarn = append([]string(nil), raw.FailedWarn...)
		}
		if len(raw.FallbackMatches) > 0 {
			cur.FallbackMatches = append([]string(nil), raw.FallbackMatches...)
		}
	} else {
		if len(s.domContractAlerts) >= maxDOMContractAlerts {
			oldestKey := ""
			oldestSeen := ""
			for k, a := range s.domContractAlerts {
				if oldestKey == "" || (a != nil && a.LastSeen < oldestSeen) {
					oldestKey = k
					if a != nil {
						oldestSeen = a.LastSeen
					}
				}
			}
			if oldestKey != "" {
				delete(s.domContractAlerts, oldestKey)
			}
		}
		s.domContractAlerts[key] = &DOMContractAlert{
			profileID:       ev.ProfileID,
			tabID:           raw.TabID,
			Contract:        contract,
			Slot:            slot,
			URL:             strings.TrimSpace(raw.URL),
			Status:          status,
			AdapterVersion:  strings.TrimSpace(raw.AdapterVersion),
			Trigger:         strings.TrimSpace(raw.Trigger),
			Selector:        strings.TrimSpace(raw.Selector),
			Reason:          reason,
			Severity:        severity,
			Detail:          strings.TrimSpace(raw.Detail),
			FailedCritical:  append([]string(nil), raw.FailedCritical...),
			FailedWarn:      append([]string(nil), raw.FailedWarn...),
			FallbackMatches: append([]string(nil), raw.FallbackMatches...),
			Count:           1,
			FirstSeen:       nowStr,
			LastSeen:        nowStr,
			receivedAt:      receivedAt,
		}
	}
	s.domContractLastAlertAt = nowStr
	s.domContractsMu.Unlock()

	slog.Warn("extension DOM contract alert",
		"contract", contract,
		"status", status,
		"slot", slot,
		"adapterVersion", strings.TrimSpace(raw.AdapterVersion),
		"reason", reason,
	)
}

func (s *Server) resolveDOMContractAlert(ev extbridge.EventRecord) {
	var resolved struct {
		Slot, Status, Contract, Trigger string
		TabID                           int `json:"tabId"`
	}
	if json.Unmarshal(ev.Payload, &resolved) != nil || resolved.Status != "ok" ||
		strings.TrimSpace(resolved.Slot) == "" || resolved.TabID <= 0 || ev.ProfileID == "" {
		return
	}
	partial := resolved.Trigger == "worker.send.ack"
	if (partial && resolved.Contract != "composer.sendBtn") || (!partial && resolved.Contract != "") {
		return
	}
	s.domContractsMu.Lock()
	defer s.domContractsMu.Unlock()
	for key, a := range s.domContractAlerts {
		if a == nil || a.profileID != ev.ProfileID || a.Slot != resolved.Slot || a.tabID != resolved.TabID {
			continue
		}
		if partial && (a.Contract != resolved.Contract || (a.Trigger != "worker.open" && a.Trigger != "worker.prepareNeon") ||
			len(a.FailedCritical) != 1 || a.FailedCritical[0] != resolved.Contract || len(a.FailedWarn) != 0 || len(a.FallbackMatches) != 0) {
			continue
		}
		delete(s.domContractAlerts, key)
	}
	if len(s.domContractAlerts) == 0 {
		s.domContractLastAlertAt = ""
	}
}

func (s *Server) pruneExpiredDOMContractAlertsLocked(now time.Time) {
	if s == nil || len(s.domContractAlerts) == 0 {
		return
	}
	cutoff := now.Add(-domContractAlertTTL)
	for k, a := range s.domContractAlerts {
		if a == nil {
			delete(s.domContractAlerts, k)
			continue
		}
		ts := a.receivedAt
		if ts.IsZero() {
			var err error
			ts, err = time.Parse(time.RFC3339, strings.TrimSpace(a.LastSeen))
			if err != nil {
				if tsNano, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(a.LastSeen)); err2 == nil {
					ts = tsNano
					err = nil
				}
			}
			if err != nil {
				continue
			}
		}
		if ts.Before(cutoff) {
			delete(s.domContractAlerts, k)
		}
	}
	if len(s.domContractAlerts) == 0 {
		s.domContractLastAlertAt = ""
	}
}

// clearDOMContractAlerts removes alerts for the specified slot (or all alerts
// when slot is empty) and returns the number of cleared entries.
func (s *Server) clearDOMContractAlerts(slot string) int {
	if s == nil {
		return 0
	}
	targetSlot := strings.TrimSpace(slot)
	s.domContractsMu.Lock()
	defer s.domContractsMu.Unlock()
	if len(s.domContractAlerts) == 0 {
		return 0
	}
	cleared := 0
	if targetSlot == "" {
		cleared = len(s.domContractAlerts)
		s.domContractAlerts = make(map[string]*DOMContractAlert)
		s.domContractLastAlertAt = ""
		return cleared
	}
	for k, a := range s.domContractAlerts {
		if a == nil || strings.EqualFold(strings.TrimSpace(a.Slot), targetSlot) {
			delete(s.domContractAlerts, k)
			cleared++
		}
	}
	if len(s.domContractAlerts) == 0 {
		s.domContractLastAlertAt = ""
	}
	return cleared
}

func (s *Server) domContractsHealth() DOMContractsHealth {
	if s == nil {
		return DOMContractsHealth{Healthy: true, Status: "ok", Alerts: []DOMContractAlert{}}
	}
	s.domContractsMu.Lock()
	s.pruneExpiredDOMContractAlertsLocked(time.Now().UTC())
	alerts := make([]DOMContractAlert, 0, len(s.domContractAlerts))
	overallStatus := "ok"
	adapterVersion := ""
	for _, a := range s.domContractAlerts {
		if a == nil {
			continue
		}
		cp := *a
		if len(a.FailedCritical) > 0 {
			cp.FailedCritical = append([]string(nil), a.FailedCritical...)
		}
		if len(a.FailedWarn) > 0 {
			cp.FailedWarn = append([]string(nil), a.FailedWarn...)
		}
		if len(a.FallbackMatches) > 0 {
			cp.FallbackMatches = append([]string(nil), a.FallbackMatches...)
		}
		if cp.AdapterVersion != "" && adapterVersion == "" {
			adapterVersion = cp.AdapterVersion
		}
		if cp.Status == "broken" || len(cp.FailedCritical) > 0 {
			overallStatus = "broken"
		} else if overallStatus == "ok" {
			overallStatus = "degraded"
		}
		alerts = append(alerts, cp)
	}
	lastAlertAt := s.domContractLastAlertAt
	s.domContractsMu.Unlock()

	sort.Slice(alerts, func(i, j int) bool {
		if alerts[i].LastSeen != alerts[j].LastSeen {
			return alerts[i].LastSeen > alerts[j].LastSeen
		}
		if alerts[i].Contract != alerts[j].Contract {
			return alerts[i].Contract < alerts[j].Contract
		}
		return alerts[i].Slot < alerts[j].Slot
	})
	return DOMContractsHealth{
		Healthy:        len(alerts) == 0,
		Status:         overallStatus,
		AdapterVersion: adapterVersion,
		AlertCount:     len(alerts),
		LastAlertAt:    lastAlertAt,
		Alerts:         alerts,
	}
}

func (s *Server) handleExtStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	var st extbridge.Status
	if s.extBridge != nil {
		st = s.extBridge.Status()
	}
	writeOK(w, ExtStatusResponse{
		Status:       st,
		DOMContracts: s.domContractsHealth(),
	})
}

func (s *Server) handleExtRPC(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileID string          `json:"profileId"`
		Method    string          `json:"method"`
		Params    json.RawMessage `json:"params"`
		TimeoutMs int             `json:"timeoutMs"`
	}
	if !readPost(w, r, &req, 4<<20) {
		return
	}
	if s.extBridge == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_BRIDGE_UNAVAILABLE", "Chrome extension bridge is not running")
		return
	}
	method := strings.TrimSpace(req.Method)
	if !allowedExtRPCMethods[method] {
		writeErr(w, http.StatusBadRequest, "INVALID_METHOD", fmt.Sprintf("RPC method %q is not allowed", method))
		return
	}
	if method == "extension.reloadIdle" {
		var target struct {
			ProfileID string `json:"profileId"`
			BuildID   string `json:"buildId"`
		}
		if json.Unmarshal(req.Params, &target) != nil || target.ProfileID == "" || len(target.BuildID) != 64 {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "profileId and loaded buildId are required")
			return
		}
		if len(s.workers.List()) != 0 || len(s.jobs.List("running")) != 0 || s.resolveAccountPool().Snapshot(true, "").Stats.ActiveWorkers != 0 {
			writeErr(w, http.StatusConflict, "SLOT_BUSY", "wait for active workers and reservations before reload")
			return
		}
	}
	timeout := 60 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > maxExtRPCTimeout {
			timeout = maxExtRPCTimeout
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	var params any
	if len(req.Params) > 0 {
		params = req.Params
	}
	var res json.RawMessage
	var err error
	if pid := strings.TrimSpace(req.ProfileID); pid != "" {
		res, err = s.extBridge.CallProfile(ctx, pid, method, params)
	} else {
		res, err = s.extBridge.Call(ctx, method, params)
	}
	if err != nil {
		writeExtBridgeError(w, err)
		return
	}
	writeOK(w, res)
}

// handleExtUpload pushes a workspace-jailed local file into a WebLLM Neon tab's sandbox
// as a native attachment (no CDP, no Chrome profile access, strict root jail).
func (s *Server) handleExtUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slot      string `json:"slot"`
		Root      string `json:"root"`
		Path      string `json:"path"`
		TimeoutMs int    `json:"timeoutMs"`
	}
	if !readPost(w, r, &req, 1<<20) {
		return
	}
	if s.extBridge == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_BRIDGE_UNAVAILABLE", "Chrome extension bridge is not running")
		return
	}
	slot := strings.TrimSpace(req.Slot)
	if slot == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "slot is required")
		return
	}
	absPath, relPath, err := resolveWorkspaceJailedPath(req.Root, req.Path, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "PATH_OUTSIDE_ROOT", err.Error())
		return
	}
	info, err := os.Stat(absPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if info.IsDir() {
		writeErr(w, http.StatusBadRequest, "IS_DIR", "cannot upload a directory; pass a file path")
		return
	}
	if info.Size() > maxExtUploadBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "TOO_LARGE", fmt.Sprintf("file exceeds %d MiB upload limit", maxExtUploadBytes>>20))
		return
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
		return
	}

	filename := filepath.Base(absPath)
	mimeType := shellbridge.DetectUploadMimeType(filename, raw)

	timeout := 150 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > maxExtRPCTimeout {
			timeout = maxExtRPCTimeout
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	res, err := callExtWithProfile(ctx, s.extBridge, s.resolveProfileIDForSlot(slot), "worker.uploadFile", map[string]any{
		"slot":     slot,
		"filename": filename,
		"mimeType": mimeType,
		"base64":   base64.StdEncoding.EncodeToString(raw),
	})
	if err != nil {
		writeExtBridgeError(w, err)
		return
	}
	writeOK(w, map[string]any{
		"slot":     slot,
		"path":     relPath,
		"filename": filename,
		"bytes":    len(raw),
		"upload":   res,
	})
}

// handleExtDownload fetches an artifact generated inside WebLLM's sandbox (or a
// code/artifact block extracted by the extension) and atomically writes it into the
// jailed local workspace path.
func (s *Server) handleExtDownload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Slot      string `json:"slot"`
		Root      string `json:"root"`
		DestPath  string `json:"destPath"`
		URL       string `json:"url,omitempty"`
		Name      string `json:"name,omitempty"`
		Overwrite bool   `json:"overwrite,omitempty"`
		TimeoutMs int    `json:"timeoutMs,omitempty"`
	}
	if !readPost(w, r, &req, 1<<20) {
		return
	}
	if s.extBridge == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_BRIDGE_UNAVAILABLE", "Chrome extension bridge is not running")
		return
	}
	slot := strings.TrimSpace(req.Slot)
	if slot == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "slot is required")
		return
	}
	absDest, relDest, err := resolveWorkspaceJailedPath(req.Root, req.DestPath, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "PATH_OUTSIDE_ROOT", err.Error())
		return
	}
	if !req.Overwrite {
		if _, statErr := os.Stat(absDest); statErr == nil {
			writeErr(w, http.StatusConflict, "TARGET_EXISTS", fmt.Sprintf("destination %q already exists (pass overwrite=true to replace)", relDest))
			return
		}
	}

	timeout := 60 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > maxExtRPCTimeout {
			timeout = maxExtRPCTimeout
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	fetchParams := map[string]any{
		"slot": slot,
		"url":  strings.TrimSpace(req.URL),
		"name": strings.TrimSpace(req.Name),
	}
	if strings.TrimSpace(req.Name) == "" {
		fetchParams["preferredName"] = filepath.Base(absDest)
	}
	rawRes, err := callExtWithProfile(ctx, s.extBridge, s.resolveProfileIDForSlot(slot), "worker.fetchArtifact", fetchParams)
	if err != nil {
		writeExtBridgeError(w, err)
		return
	}
	var fetched struct {
		Filename string `json:"filename"`
		Base64   string `json:"base64"`
		Source   string `json:"source"`
	}
	if err := json.Unmarshal(rawRes, &fetched); err != nil || fetched.Base64 == "" {
		writeErr(w, http.StatusBadGateway, "ARTIFACT_EMPTY", "extension returned empty artifact payload")
		return
	}
	data, err := base64.StdEncoding.DecodeString(fetched.Base64)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "ARTIFACT_DECODE_FAILED", err.Error())
		return
	}
	if len(data) > maxExtDownloadBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "TOO_LARGE", fmt.Sprintf("artifact exceeds %d MiB limit", maxExtDownloadBytes>>20))
		return
	}
	parent := filepath.Dir(absDest)
	if _, statErr := os.Stat(parent); statErr != nil {
		writeErr(w, http.StatusBadRequest, "PARENT_NOT_FOUND", fmt.Sprintf("parent directory does not exist: %v", statErr))
		return
	}
	if err := atomicWriteFile(absDest, data); err != nil {
		writeErr(w, http.StatusInternalServerError, "WRITE_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"slot":     slot,
		"destPath": relDest,
		"bytes":    len(data),
		"source":   fetched.Source,
		"filename": fetched.Filename,
	})
}

func writeExtBridgeError(w http.ResponseWriter, err error) {
	var re *extbridge.RPCError
	if errors.As(err, &re) {
		status := http.StatusBadGateway
		switch re.Code {
		case "EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "EXT_BRIDGE_UNAVAILABLE":
			status = http.StatusServiceUnavailable
		case "INVALID_METHOD", "INVALID_ARGS", "EMPTY_PROMPT":
			status = http.StatusBadRequest
		case "EXT_TIMEOUT":
			status = http.StatusGatewayTimeout
		}
		writeErr(w, status, re.Code, re.Message)
		return
	}
	writeErr(w, http.StatusBadGateway, "EXT_RPC_ERROR", err.Error())
}

// resolveWorkspaceJailedPath enforces strict workspace root jail + secret path denylist.
func resolveWorkspaceJailedPath(rootRaw, relRaw string, mustExist bool) (string, string, error) {
	rootRaw = strings.TrimSpace(rootRaw)
	relRaw = strings.TrimSpace(relRaw)
	if rootRaw == "" || relRaw == "" {
		return "", "", errors.New("root and path are required")
	}
	if filepath.IsAbs(relRaw) || strings.HasPrefix(relRaw, "/") || strings.HasPrefix(relRaw, "\\") {
		return "", "", errors.New("absolute paths are forbidden; use a workspace-relative path")
	}
	absRoot, err := filepath.Abs(rootRaw)
	if err != nil {
		return "", "", fmt.Errorf("resolve root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", fmt.Errorf("invalid workspace root: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return "", "", errors.New("workspace root must be an existing directory")
	}

	cleaned := filepath.Clean(relRaw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", errors.New("path escapes workspace root")
	}
	if isBlockedWorkspacePath(cleaned) {
		return "", "", fmt.Errorf("access to protected path %q is forbidden", cleaned)
	}

	candidate := filepath.Join(realRoot, cleaned)
	if mustExist {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			return "", "", fmt.Errorf("resolve target: %w", err)
		}
		if !isPathWithinRoot(realRoot, resolved) {
			return "", "", errors.New("symlink escapes workspace root")
		}
		candidate = resolved
	} else {
		parent := filepath.Dir(candidate)
		resolvedParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			return "", "", fmt.Errorf("resolve parent directory: %w", err)
		}
		if !isPathWithinRoot(realRoot, resolvedParent) {
			return "", "", errors.New("destination parent escapes workspace root")
		}
		candidate = filepath.Join(resolvedParent, filepath.Base(candidate))
		if linfo, lerr := os.Lstat(candidate); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", "", errors.New("refused to write through symlink")
		}
	}
	relOut, err := filepath.Rel(realRoot, candidate)
	if err != nil || relOut == "." || relOut == ".." || strings.HasPrefix(relOut, ".."+string(filepath.Separator)) || filepath.IsAbs(relOut) {
		return "", "", errors.New("resolved path escapes workspace root")
	}
	if isBlockedWorkspacePath(relOut) {
		return "", "", fmt.Errorf("access to protected path %q is forbidden", filepath.ToSlash(relOut))
	}
	return candidate, filepath.ToSlash(relOut), nil
}

func isPathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func isBlockedWorkspacePath(cleaned string) bool {
	parts := strings.Split(filepath.ToSlash(cleaned), "/")
	for _, seg := range parts {
		lower := strings.ToLower(seg)
		if lower == ".git" || lower == "credentials" || lower == ".env" || strings.HasPrefix(lower, ".env.") {
			return true
		}
		if lower == "id_ed25519" || lower == "id_dsa" || lower == "id_ecdsa" || strings.HasPrefix(lower, "id_rsa") {
			return true
		}
		if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") ||
			strings.HasSuffix(lower, ".pfx") || strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".kdbx") {
			return true
		}
	}
	return false
}

func atomicWriteFile(dest string, data []byte) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".ac-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	ok = true
	return nil
}

func atomicWriteFileMode(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ac-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	_ = tmp.Chmod(perm)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	_ = os.Chmod(dest, perm)
	ok = true
	return nil
}

func extTokenFilePath() string {
	return filepath.Join(state.ResolveConfigDir(), extTokenFilename)
}

func loadPersistedExtToken() string {
	raw, err := os.ReadFile(extTokenFilePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func applyStartupExtToken(br *extbridge.Bridge) {
	if br == nil {
		return
	}
	if tok := strings.TrimSpace(os.Getenv("WLA_EXT_TOKEN")); tok != "" {
		br.SetAuthToken(tok)
		return
	}
	if strings.TrimSpace(os.Getenv("WLA_EXT_TOKEN")) != "" {
		return
	}
	if tok := loadPersistedExtToken(); tok != "" {
		br.SetAuthToken(tok)
	}
}

func maskTokenPreview(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	if len(tok) <= 8 {
		return strings.Repeat("*", len(tok))
	}
	return tok[:4] + "..." + tok[len(tok)-4:]
}

func generateExtToken() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "ac_" + hex.EncodeToString(b[:]), nil
}

type extAuthResponse struct {
	Enabled          bool   `json:"enabled"`
	TokenPreview     string `json:"tokenPreview"`
	Token            string `json:"token,omitempty"`
	Source           string `json:"source"` // "env" | "file" | "none"
	EnvOverride      bool   `json:"envOverride,omitempty"`
	LastAuthFailAt   string `json:"lastAuthFailAt,omitempty"`
	LastAuthFailHint string `json:"lastAuthFailHint,omitempty"`
}

func (s *Server) buildExtAuthResponse(includeToken bool) extAuthResponse {
	envTok := strings.TrimSpace(os.Getenv("WLA_EXT_TOKEN"))
	fileTok := loadPersistedExtToken()

	var liveTok string
	var lastFailAt, lastFailHint string
	if s.extBridge != nil {
		liveTok = s.extBridge.AuthToken()
		st := s.extBridge.Status()
		lastFailAt = st.LastAuthFailAt
		lastFailHint = st.LastAuthFailHint
	}

	source := "none"
	switch {
	case liveTok != "" && envTok != "" && liveTok == envTok:
		source = "env"
	case liveTok != "" && fileTok != "" && liveTok == fileTok:
		source = "file"
	case liveTok != "":
		if fileTok != "" {
			source = "file"
		} else if envTok != "" {
			source = "env"
		} else {
			source = "file"
		}
	case envTok != "":
		source = "env"
	case fileTok != "":
		source = "file"
	}

	resp := extAuthResponse{
		Enabled:          liveTok != "",
		TokenPreview:     maskTokenPreview(liveTok),
		Source:           source,
		EnvOverride:      envTok != "",
		LastAuthFailAt:   lastFailAt,
		LastAuthFailHint: lastFailHint,
	}
	if includeToken && liveTok != "" {
		resp.Token = liveTok
	}
	return resp
}

func (s *Server) handleExtAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		writeOK(w, s.buildExtAuthResponse(false))

	case http.MethodPost:
		var req struct {
			Action string `json:"action"` // "generate" | "set" | "clear"
			Token  string `json:"token,omitempty"`
		}
		if !decodeJSONBody(w, r, &req, 32<<10) {
			return
		}
		action := strings.ToLower(strings.TrimSpace(req.Action))
		var nextToken string
		switch action {
		case "generate":
			tok, err := generateExtToken()
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "TOKEN_GENERATE_FAILED", err.Error())
				return
			}
			nextToken = tok
		case "set":
			nextToken = strings.TrimSpace(req.Token)
			if nextToken == "" {
				writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "token is required for action=set")
				return
			}
			if len(nextToken) > 256 || strings.ContainsAny(nextToken, "\r\n\t ") {
				writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "token must be <= 256 chars without whitespace or control characters")
				return
			}
		case "clear":
			nextToken = ""
		default:
			writeErr(w, http.StatusBadRequest, "INVALID_ARGS", `action must be "generate", "set", or "clear"`)
			return
		}

		tokenPath := extTokenFilePath()
		var data []byte
		if nextToken != "" {
			data = []byte(nextToken + "\n")
		}
		if err := atomicWriteFileMode(tokenPath, data, 0o600); err != nil {
			writeErr(w, http.StatusInternalServerError, "WRITE_FAILED", err.Error())
			return
		}
		if s.extBridge != nil {
			s.extBridge.SetAuthToken(nextToken)
		}
		resp := s.buildExtAuthResponse(action == "generate")
		if nextToken != "" && !resp.Enabled {
			// When extBridge is disabled in tests, still surface the persisted token accurately.
			resp.Enabled = true
			if action == "generate" {
				resp.Token = nextToken
			}
			resp.TokenPreview = maskTokenPreview(nextToken)
			resp.Source = "file"
		}
		writeOK(w, resp)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET or POST")
	}
}

func (s *Server) handleExtContractsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	var req struct {
		Slot string `json:"slot,omitempty"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if !decodeJSONBody(w, r, &req, 32<<10) {
			return
		}
	}
	cleared := s.clearDOMContractAlerts(req.Slot)
	writeOK(w, map[string]any{
		"cleared": cleared,
	})
}

func (s *Server) handleExtResetOrigin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	if s.extBridge == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_BRIDGE_UNAVAILABLE", "Chrome extension bridge is not running")
		return
	}
	s.extBridge.ResetPinnedOrigin()
	writeOK(w, map[string]any{
		"reset": true,
	})
}
