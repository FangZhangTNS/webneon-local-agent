package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

const defaultWebLLMURL = "https://gemini.google.com/app"

func isNotNeonError(err error) bool {
	if err == nil {
		return false
	}
	if de, ok := protocol.AsDomainError(err); ok {
		return de.Code == "NOT_NEON_TASK_MODE" || de.AccountAction == protocol.AccountActionMarkNotNeon
	}
	return strings.Contains(strings.ToUpper(err.Error()), "NOT_NEON_TASK_MODE")
}

func (s *Server) isActorBusy(room, actor string) bool {
	busy, _ := s.activeRunInfo(room, actor)
	return busy
}

func readPost(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "POST required")
		return false
	}
	return decodeJSONBody(w, r, dst, limit)
}

func writeStateError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	status, code := classifyErr(err)
	writeErr(w, status, code, err.Error())
}

func wgCancelKey(room, actor string) string {
	return state.DirectKey(room, actor)
}

func (s *Server) tryRegisterWGCancel(room, actor string, cancel context.CancelFunc) (uint64, bool) {
	key := wgCancelKey(room, actor)
	s.wgCancelMu.Lock()
	defer s.wgCancelMu.Unlock()
	if _, exists := s.wgCancels[key]; exists {
		return 0, false
	}
	s.wgCancelSeq++
	id := s.wgCancelSeq
	s.wgCancels[key] = wgCancelEntry{id: id, cancel: cancel}
	return id, true
}

func (s *Server) clearWGCancel(room, actor string, id uint64) {
	s.unregisterWGCancel(wgCancelKey(room, actor), id)
}

func (s *Server) cancelWGRunKey(room, actor string) bool {
	return s.cancelWGRun(wgCancelKey(room, actor))
}

func (s *Server) activeRunInfo(room, actor string) (bool, string) {
	key := wgCancelKey(room, actor)
	s.wgCancelMu.Lock()
	_, hasWG := s.wgCancels[key]
	s.wgCancelMu.Unlock()
	if hasWG {
		return true, "wg"
	}
	if s.direct != nil && s.direct.IsRunning(room, actor) {
		return true, "direct"
	}
	return false, ""
}

func truncatePreviewText(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

var webLLMPollIntervalNS atomic.Int64

func init() {
	webLLMPollIntervalNS.Store(int64(1500 * time.Millisecond))
}

func getWebLLMPollInterval() time.Duration {
	if ns := webLLMPollIntervalNS.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return 1500 * time.Millisecond
}

func resolveRealExtensionDir() string {
	if env := strings.TrimSpace(os.Getenv("WLA_EXTENSION_DIR")); env != "" {
		if fi, err := os.Stat(filepath.Join(env, "manifest.json")); err == nil && !fi.IsDir() {
			if abs, err := filepath.Abs(env); err == nil {
				return abs
			}
		}
	}
	candidates := []string{}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "extension"),
			filepath.Join(exeDir, "extension"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "extension"))
	}
	if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
		candidates = append(candidates, filepath.Join(localApp, "WebNeon", "extension"))
	}
	for _, dir := range candidates {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		if fi, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil && !fi.IsDir() {
			return dir
		}
	}
	if len(candidates) > 0 {
		if abs, err := filepath.Abs(candidates[0]); err == nil {
			return abs
		}
		return candidates[0]
	}
	return ""
}
