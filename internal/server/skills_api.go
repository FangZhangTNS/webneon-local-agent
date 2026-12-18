package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

const maxSkillContentBytes = 512 << 10

var validSkillNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type skillsListResponse struct {
	WebLLMHome      string                  `json:"webLLMHome"`
	WebLLMSkillsDir string                  `json:"webLLMSkillsDir"`
	Roots           []string                `json:"roots"`
	ExternalRoots   []string                `json:"externalRoots"`
	SuggestedRoots  []string                `json:"suggestedRoots"`
	Skills          []state.RegisteredSkill `json:"skills"`
}

type skillsReadResponse struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Editable  bool   `json:"editable"`
	ManagedIn string `json:"managedIn,omitempty"`
}

type skillsRootsRequest struct {
	ExternalRoots []string `json:"externalRoots"`
}

type skillsRootsResponse struct {
	WebLLMHome      string                  `json:"webLLMHome"`
	WebLLMSkillsDir string                  `json:"webLLMSkillsDir"`
	ExternalRoots   []string                `json:"externalRoots"`
	Roots           []string                `json:"roots"`
	SuggestedRoots  []string                `json:"suggestedRoots"`
	Skills          []state.RegisteredSkill `json:"skills"`
}

type skillSaveRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Content     string `json:"content"`
}

type skillDeleteRequest struct {
	Name string `json:"name"`
}

func (s *Server) resolveSkillsWorkspaceDir(r *http.Request) string {
	if r != nil {
		if cwd := strings.TrimSpace(r.URL.Query().Get("cwd")); cwd != "" {
			return cwd
		}
	}
	return ""
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilSkills(in []state.RegisteredSkill) []state.RegisteredSkill {
	if in == nil {
		return []state.RegisteredSkill{}
	}
	return in
}

// discoverSuggestedSkillRoots probes common local agent skill directories that exist on disk
// and are not already active in roots or externalRoots, enabling one-click mounting in the GUI.
func discoverSuggestedSkillRoots(activeRoots, externalRoots []string) []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return []string{}
	}
	seen := map[string]bool{}
	for _, r := range append(append([]string(nil), activeRoots...), externalRoots...) {
		if clean := strings.TrimSpace(r); clean != "" {
			seen[strings.ToLower(filepath.Clean(clean))] = true
		}
	}
	candidates := []string{
		filepath.Join(home, ".gemini", "config", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".config", "opencode", "skills"),
		filepath.Join(home, ".agents", "skills"),
	}
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		clean := filepath.Clean(c)
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		if info, statErr := os.Stat(clean); statErr == nil && info.IsDir() {
			out = append(out, clean)
			seen[key] = true
		}
	}
	return out
}

func isPathWithinDir(targetPath, baseDir string) bool {
	if strings.TrimSpace(targetPath) == "" || strings.TrimSpace(baseDir) == "" {
		return false
	}
	absTarget, err1 := filepath.Abs(targetPath)
	absBase, err2 := filepath.Abs(baseDir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (s *Server) handleSkillsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	dataDir := s.resolveActiveDataDir()
	wsDir := s.resolveSkillsWorkspaceDir(r)
	cfg := state.LoadSkillRootsConfig(dataDir)
	roots := nonNilStrings(state.ResolveSkillsRoots(dataDir, wsDir))
	skills := nonNilSkills(state.ListRegisteredSkills(dataDir, wsDir))
	suggested := discoverSuggestedSkillRoots(roots, cfg.ExternalRoots)

	writeOK(w, skillsListResponse{
		WebLLMHome:      state.ResolveWebLLMHome(dataDir),
		WebLLMSkillsDir: state.WebLLMSkillsDir(dataDir),
		Roots:           roots,
		ExternalRoots:   nonNilStrings(cfg.ExternalRoots),
		SuggestedRoots:  suggested,
		Skills:          skills,
	})
}

func (s *Server) handleSkillsRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "name query parameter is required")
		return
	}
	dataDir := s.resolveActiveDataDir()
	wsDir := s.resolveSkillsWorkspaceDir(r)
	body, resolvedPath, err := state.ReadRegisteredSkill(name, dataDir, wsDir)
	if err != nil {
		msg := err.Error()
		if strings.HasPrefix(msg, "SKILL_NOT_FOUND") {
			writeErr(w, http.StatusNotFound, "SKILL_NOT_FOUND", msg)
			return
		}
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", msg)
		return
	}
	managedDir := state.WebLLMSkillsDir(dataDir)
	editable := isPathWithinDir(resolvedPath, managedDir)
	managedIn := ""
	if editable {
		managedIn = managedDir
	}
	writeOK(w, skillsReadResponse{
		Name:      name,
		Path:      resolvedPath,
		Content:   body,
		Editable:  editable,
		ManagedIn: managedIn,
	})
}

func (s *Server) handleSkillsRoots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST or PUT")
		return
	}
	var req skillsRootsRequest
	if !decodeJSONBody(w, r, &req, 256<<10) {
		return
	}
	dataDir := s.resolveActiveDataDir()
	if err := state.SaveSkillRootsConfig(dataDir, state.SkillRootsConfig{
		ExternalRoots: req.ExternalRoots,
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, "WRITE_FAILED", err.Error())
		return
	}
	cfg := state.LoadSkillRootsConfig(dataDir)
	wsDir := s.resolveSkillsWorkspaceDir(r)
	roots := nonNilStrings(state.ResolveSkillsRoots(dataDir, wsDir))
	skills := nonNilSkills(state.ListRegisteredSkills(dataDir, wsDir))
	suggested := discoverSuggestedSkillRoots(roots, cfg.ExternalRoots)

	writeOK(w, skillsRootsResponse{
		WebLLMHome:      state.ResolveWebLLMHome(dataDir),
		WebLLMSkillsDir: state.WebLLMSkillsDir(dataDir),
		ExternalRoots:   nonNilStrings(cfg.ExternalRoots),
		Roots:           roots,
		SuggestedRoots:  suggested,
		Skills:          skills,
	})
}

func (s *Server) handleSkillsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST or PUT")
		return
	}
	var req skillSaveRequest
	if !decodeJSONBody(w, r, &req, maxSkillContentBytes+(64<<10)) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validSkillNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "INVALID_SKILL_NAME", "skill name must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,63}")
		return
	}
	content := strings.ReplaceAll(req.Content, "\r\n", "\n")
	if len(content) > maxSkillContentBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "skill content exceeds 512 KiB limit")
		return
	}
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "---\n") && trimmed != "---" {
		desc := strings.TrimSpace(req.Description)
		if desc == "" {
			desc = "Custom skill for WebGemini agent"
		}
		desc = strings.ReplaceAll(desc, "\n", " ")
		desc = strings.ReplaceAll(desc, `"`, `\"`)
		if trimmed == "" {
			trimmed = fmt.Sprintf("# %s\n\nDescribe step-by-step instructions for WebGemini here.\n", name)
		}
		content = fmt.Sprintf("---\nname: %s\ndescription: \"%s\"\n---\n\n%s\n", name, desc, trimmed)
	} else if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	dataDir := s.resolveActiveDataDir()
	skillsDir := state.WebLLMSkillsDir(dataDir)
	skillPath := filepath.Join(skillsDir, name, "SKILL.md")
	if !isPathWithinDir(skillPath, skillsDir) {
		writeErr(w, http.StatusBadRequest, "INVALID_SKILL_NAME", "skill path escapes managed skills directory")
		return
	}
	updatedAt, status, errCode, errMsg := writeRuleFileWithBackup(skillPath, content)
	if status != 0 {
		writeErr(w, status, errCode, errMsg)
		return
	}
	writeOK(w, map[string]any{
		"ok":        true,
		"name":      name,
		"path":      skillPath,
		"updatedAt": updatedAt,
		"skills":    nonNilSkills(state.ListRegisteredSkills(dataDir, "")),
	})
}

func (s *Server) handleSkillsDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use POST")
		return
	}
	var req skillDeleteRequest
	if !decodeJSONBody(w, r, &req, 32<<10) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validSkillNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "INVALID_SKILL_NAME", "invalid skill name")
		return
	}
	dataDir := s.resolveActiveDataDir()
	skillsDir := state.WebLLMSkillsDir(dataDir)
	targetDir := filepath.Join(skillsDir, name)
	if !isPathWithinDir(targetDir, skillsDir) {
		writeErr(w, http.StatusBadRequest, "INVALID_SKILL_NAME", "skill path escapes managed skills directory")
		return
	}
	if _, err := os.Stat(targetDir); err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "SKILL_NOT_FOUND", fmt.Sprintf("managed skill %q not found in %s", name, skillsDir))
			return
		}
		writeErr(w, http.StatusInternalServerError, "STAT_FAILED", err.Error())
		return
	}
	// Recycle-Only policy: move managed skill directory to OS Recycle Bin, never hard-delete.
	if err := shellbridge.RecyclePath(targetDir); err != nil {
		writeErr(w, http.StatusInternalServerError, "RECYCLE_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]any{
		"ok":       true,
		"recycled": targetDir,
		"skills":   nonNilSkills(state.ListRegisteredSkills(dataDir, "")),
	})
}

func (s *Server) resolveActiveDataDir() string {
	if s != nil && strings.TrimSpace(s.paths.ConfigDir) != "" {
		return s.paths.ConfigDir
	}
	return state.ResolveConfigDir()
}
