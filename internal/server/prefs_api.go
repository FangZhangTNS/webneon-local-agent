package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/version"
)

// StageVersion is the canonical runtime version exposed by /api/prefs and diagnostics.
var StageVersion = version.NormalizedVersion()

// FallbackExpectedExtensionVersion is returned when manifest.json cannot be read.
var FallbackExpectedExtensionVersion = version.ExpectedExtensionVersion

type prefsResponse struct {
	state.UIPrefs
	Version                  string `json:"version"`
	StateDir                 string `json:"stateDir"`
	ExtensionDir             string `json:"extensionDir"`
	CLIPath                  string `json:"cliPath,omitempty"`
	HostSkillDir             string `json:"hostSkillDir,omitempty"`
	ExpectedExtensionVersion string `json:"expectedExtensionVersion"`
}

func readExpectedExtensionVersion(extDir string) string {
	dir := strings.TrimSpace(extDir)
	if dir == "" {
		return FallbackExpectedExtensionVersion
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return FallbackExpectedExtensionVersion
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return FallbackExpectedExtensionVersion
	}
	if v := strings.TrimSpace(manifest.Version); v != "" {
		return v
	}
	return FallbackExpectedExtensionVersion
}

func resolvePrefsStateDir() string {
	d := state.ResolveConfigDir()
	if d == "" {
		return ""
	}
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

func hostPackagePaths() (cli, skill string) {
	exe, err := os.Executable()
	if err != nil {
		return "", ""
	}
	bin := filepath.Dir(exe)
	cli = filepath.Join(bin, "wla.exe")
	if fi, err := os.Stat(cli); err != nil || !fi.Mode().IsRegular() {
		cli = ""
	}
	skill = filepath.Join(bin, "..", "host-skills", "webneon")
	for _, f := range []string{"SKILL.md", "references/setup.md", "references/recovery.md", "references/advanced.md"} {
		if fi, err := os.Stat(filepath.Join(skill, f)); err != nil || !fi.Mode().IsRegular() {
			return cli, ""
		}
	}
	return cli, skill
}

func buildPrefsResponse(p state.UIPrefs) prefsResponse {
	extDir := resolveExtensionDirFunc()
	cli, skill := hostPackagePaths()
	return prefsResponse{
		CLIPath: cli, HostSkillDir: skill,
		UIPrefs:                  p,
		Version:                  version.NormalizedVersion(),
		StateDir:                 resolvePrefsStateDir(),
		ExtensionDir:             extDir,
		ExpectedExtensionVersion: readExpectedExtensionVersion(extDir),
	}
}

// handlePrefs serves the persisted desktop preferences. GET returns the
// current set plus runtime version; POST accepts a partial patch and persists it atomically.
func (s *Server) handlePrefs(w http.ResponseWriter, r *http.Request) {
	prefs := s.prefs
	if prefs == nil {
		writeErr(w, http.StatusServiceUnavailable, "PREFERENCES_UNAVAILABLE", "preference store is not attached")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeOK(w, buildPrefsResponse(prefs.Get()))
	case http.MethodPost:
		var patch state.UIPrefsPatch
		if !decodeJSONBody(w, r, &patch, maxControlRequestBytes) {
			return
		}
		before := prefs.Get()
		after, err := prefs.Apply(patch)
		if err != nil {
			writeStateError(w, err)
			return
		}
		if before.AlwaysOnTop != after.AlwaysOnTop && s.hooks.OnSetTopmost != nil {
			if err := s.hooks.OnSetTopmost(after.AlwaysOnTop); err != nil {
				writeErr(w, http.StatusInternalServerError, "TOPMOST_FAILED", err.Error())
				return
			}
		}
		if before.Theme != after.Theme && s.hooks.OnSetTheme != nil {
			s.hooks.OnSetTheme(after.Theme)
		}
		if s.events != nil {
			s.events.Publish("prefs.changed", map[string]any{
				"theme":       after.Theme,
				"language":    after.Language,
				"alwaysOnTop": after.AlwaysOnTop,
			})
		}
		writeOK(w, buildPrefsResponse(after))
	default:
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET or POST")
	}
}
