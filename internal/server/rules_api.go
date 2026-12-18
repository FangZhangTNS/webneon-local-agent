package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/state"
)

const (
	// maxGlobalRuleBytes caps global AGENTS.md content at 512 KiB.
	maxGlobalRuleBytes = 512 << 10
	// maxGlobalRuleBodyBytes allows small JSON framing overhead above maxGlobalRuleBytes.
	maxGlobalRuleBodyBytes = maxGlobalRuleBytes + (64 << 10)
)

type globalRuleReadResponse struct {
	OK         bool     `json:"ok"`
	Kind       string   `json:"kind"`
	Filename   string   `json:"filename"`
	Path       string   `json:"path"`
	Content    string   `json:"content"`
	Exists     bool     `json:"exists"`
	UpdatedAt  string   `json:"updatedAt"`
	Discovered []string `json:"discovered,omitempty"`
}

type globalRuleWriteRequest struct {
	Kind    string `json:"kind"`
	CWD     string `json:"cwd,omitempty"`
	Content string `json:"content"`
}

type globalRuleWriteResponse struct {
	OK        bool   `json:"ok"`
	Kind      string `json:"kind"`
	Filename  string `json:"filename"`
	Path      string `json:"path"`
	Bytes     int    `json:"bytes"`
	UpdatedAt string `json:"updatedAt"`
}

// resolveGlobalRuleTarget maps whitelisted kind values ("conference" | "webllm" | "project")
// to their canonical rule file path. Any other kind or invalid project cwd is rejected.
func resolveGlobalRuleTarget(kind, cwd string) (canonicalKind, filename, absPath, errCode, errMsg string, ok bool) {
	dir := state.ResolveConfigDir()
	switch strings.TrimSpace(kind) {
	case "conference":
		return "conference", state.ConferenceAgentsFilename, filepath.Join(dir, state.ConferenceAgentsFilename), "", "", true
	case "webllm":
		return "webllm", state.WebLLMHomeAgentsFilename, state.WebLLMAgentsPath(dir), "", "", true
	case "project":
		rawCWD := strings.TrimSpace(cwd)
		if rawCWD == "" {
			return "", "", "", "INVALID_CWD", "cwd is required for kind=project", false
		}
		absCWD, err := filepath.Abs(rawCWD)
		if err != nil {
			return "", "", "", "INVALID_CWD", "invalid project cwd: " + err.Error(), false
		}
		info, err := os.Stat(absCWD)
		if err != nil || !info.IsDir() {
			return "", "", "", "INVALID_CWD", "project cwd must be an existing directory", false
		}
		return "project", "AGENTS.md", filepath.Join(absCWD, "AGENTS.md"), "", "", true
	default:
		return "", "", "", "INVALID_RULE_KIND", `kind must be "conference", "webllm", or "project"`, false
	}
}

// writeRuleFileWithBackup enforces the 512 KiB rule size cap, creates parent
// directories, preserves a .bak snapshot before overwriting an existing file,
// and atomically commits the new content.
func writeRuleFileWithBackup(absPath, content string) (updatedAt string, httpStatus int, errCode string, errMsg string) {
	if len(content) > maxGlobalRuleBytes {
		return "", http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "rule content exceeds 512 KiB limit"
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return "", http.StatusInternalServerError, "WRITE_FAILED", err.Error()
	}
	if info, statErr := os.Stat(absPath); statErr == nil && !info.IsDir() {
		if prev, readErr := os.ReadFile(absPath); readErr == nil {
			if bakErr := atomicWriteFile(absPath+".bak", prev); bakErr != nil {
				return "", http.StatusInternalServerError, "BACKUP_FAILED", bakErr.Error()
			}
		}
	}
	if err := atomicWriteFile(absPath, []byte(content)); err != nil {
		return "", http.StatusInternalServerError, "WRITE_FAILED", err.Error()
	}
	updatedAt = time.Now().UTC().Format(time.RFC3339)
	if info, err := os.Stat(absPath); err == nil {
		updatedAt = info.ModTime().UTC().Format(time.RFC3339)
	}
	return updatedAt, 0, "", ""
}

func (s *Server) handleGlobalRule(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGlobalRuleGet(w, r)
	case http.MethodPost, http.MethodPut:
		s.handleGlobalRuleWrite(w, r)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET, POST, or PUT required")
	}
}

func (s *Server) handleGlobalRuleGet(w http.ResponseWriter, r *http.Request) {
	rawKind := r.URL.Query().Get("kind")
	rawCWD := r.URL.Query().Get("cwd")
	kind, filename, absPath, errCode, errMsg, ok := resolveGlobalRuleTarget(rawKind, rawCWD)
	if !ok {
		writeErr(w, http.StatusBadRequest, errCode, errMsg)
		return
	}

	var discovered []string
	if kind == "project" {
		discovered = state.DiscoverProjectAgentsFiles(filepath.Dir(absPath))
		if discovered == nil {
			discovered = []string{}
		}
	}

	readPath := absPath
	info, err := os.Stat(readPath)
	if kind == "webllm" {
		// Backward-compatible migration read: if canonical <wgHome>/AGENTS.md is
		// missing or empty, fall back to legacy <dataDir>/webllm-AGENTS.md.
		needLegacy := err != nil && os.IsNotExist(err)
		if err == nil && !info.IsDir() && info.Size() == 0 {
			needLegacy = true
		}
		if needLegacy {
			legacyPath := filepath.Join(state.ResolveConfigDir(), state.WebLLMAgentsFilename)
			if lInfo, lErr := os.Stat(legacyPath); lErr == nil && !lInfo.IsDir() && lInfo.Size() > 0 {
				readPath = legacyPath
				info = lInfo
				err = nil
			}
		}
	}

	if err != nil {
		if os.IsNotExist(err) {
			writeOK(w, globalRuleReadResponse{
				OK:         true,
				Kind:       kind,
				Filename:   filename,
				Path:       absPath,
				Content:    "",
				Exists:     false,
				UpdatedAt:  "",
				Discovered: discovered,
			})
			return
		}
		writeErr(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
		return
	}
	if info.IsDir() {
		writeErr(w, http.StatusInternalServerError, "READ_FAILED", "rule target is a directory")
		return
	}

	raw, err := os.ReadFile(readPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
		return
	}
	writeOK(w, globalRuleReadResponse{
		OK:         true,
		Kind:       kind,
		Filename:   filename,
		Path:       absPath,
		Content:    string(raw),
		Exists:     true,
		UpdatedAt:  info.ModTime().UTC().Format(time.RFC3339),
		Discovered: discovered,
	})
}

func (s *Server) handleGlobalRuleWrite(w http.ResponseWriter, r *http.Request) {
	var req globalRuleWriteRequest
	if !decodeJSONBody(w, r, &req, maxGlobalRuleBodyBytes) {
		return
	}
	kind, filename, absPath, errCode, errMsg, ok := resolveGlobalRuleTarget(req.Kind, req.CWD)
	if !ok {
		writeErr(w, http.StatusBadRequest, errCode, errMsg)
		return
	}
	updatedAt, status, wCode, wMsg := writeRuleFileWithBackup(absPath, req.Content)
	if status != 0 {
		writeErr(w, status, wCode, wMsg)
		return
	}

	writeOK(w, globalRuleWriteResponse{
		OK:        true,
		Kind:      kind,
		Filename:  filename,
		Path:      absPath,
		Bytes:     len(req.Content),
		UpdatedAt: updatedAt,
	})
}
