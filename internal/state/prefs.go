package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// UIPrefs is the persisted desktop preference set. It lives next to the stage
// runtime so the WebView2 origin (whose port changes every launch) never loses
// the user's theme or language choice.
type UIPrefs struct {
	Theme              string   `json:"theme"`
	Language           string   `json:"language"`
	AlwaysOnTop        bool     `json:"alwaysOnTop"`
	ExternalSkillRoots []string `json:"externalSkillRoots,omitempty"`
	UpdateManifestURL  string   `json:"updateManifestUrl,omitempty"`
}

// Let each WebView resolve its own locale until a language is selected.
func DefaultUIPrefs() UIPrefs {
	return UIPrefs{Theme: "dark", Language: "auto", AlwaysOnTop: false}
}

// UIPrefsPatch carries only the fields a caller wants to change.
type UIPrefsPatch struct {
	Theme              *string   `json:"theme,omitempty"`
	Language           *string   `json:"language,omitempty"`
	AlwaysOnTop        *bool     `json:"alwaysOnTop,omitempty"`
	ExternalSkillRoots *[]string `json:"externalSkillRoots,omitempty"`
	UpdateManifestURL  *string   `json:"updateManifestUrl,omitempty"`
}

// Prefs is a small, concurrency-safe JSON preference store.
type Prefs struct {
	mu     sync.RWMutex
	saveMu sync.Mutex
	path   string
	value  UIPrefs
}

// OpenPrefs loads ui-prefs.json, falling back to defaults when absent or bad.
func OpenPrefs(path string) (*Prefs, error) {
	prefs := &Prefs{path: path, value: DefaultUIPrefs()}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return prefs, nil
		}
		return nil, err
	}
	var stored UIPrefs
	if err := json.Unmarshal(raw, &stored); err != nil {
		return prefs, nil
	}
	prefs.value = normalizeUIPrefs(stored)
	return prefs, nil
}

func normalizeThemeID(raw string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(raw))
	switch t {
	case "dark", "light", "system":
		return t, true
	}
	var prefix, rest string
	switch {
	case strings.HasPrefix(t, "pi:"):
		prefix, rest = "pi:", t[3:]
	case strings.HasPrefix(t, "custom:"):
		prefix, rest = "custom:", t[7:]
	default:
		return "", false
	}
	if len(rest) == 0 || len(rest) > 72 {
		return "", false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok || (i == 0 && (c == '-' || c == '.' || c == '_')) {
			return "", false
		}
	}
	return prefix + rest, true
}

func normalizeUIPrefs(in UIPrefs) UIPrefs {
	out := DefaultUIPrefs()
	if theme, ok := normalizeThemeID(in.Theme); ok {
		out.Theme = theme
	}
	switch strings.ToLower(strings.TrimSpace(in.Language)) {
	case "auto", "zh", "en":
		out.Language = strings.ToLower(strings.TrimSpace(in.Language))
	}
	out.AlwaysOnTop = in.AlwaysOnTop
	out.ExternalSkillRoots = normalizeSkillRootList(in.ExternalSkillRoots)
	if cleanedURL, ok := normalizeUpdateManifestURL(in.UpdateManifestURL); ok {
		out.UpdateManifestURL = cleanedURL
	}
	return out
}

func normalizeUpdateManifestURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", true
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		return "", false
	}
	return trimmed, true
}

func normalizeSkillRootList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(trimmed))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Get returns a copy of the current preferences.
func (p *Prefs) Get() UIPrefs {
	if p == nil {
		return DefaultUIPrefs()
	}
	p.mu.RLock()
	cp := p.value
	if len(cp.ExternalSkillRoots) > 0 {
		cp.ExternalSkillRoots = append([]string(nil), cp.ExternalSkillRoots...)
	}
	p.mu.RUnlock()
	return cp
}

// Apply validates a patch, persists it atomically and returns the new value.
// saveMu serializes the full read-validate-persist-commit cycle so concurrent
// patches never suffer lost updates, out-of-order disk overwrites, or Windows
// temp-file collisions, while Get() remains lock-free of disk I/O via mu.RLock.
func (p *Prefs) Apply(patch UIPrefsPatch) (UIPrefs, error) {
	if p == nil {
		return DefaultUIPrefs(), errors.New("PREFERENCES_UNAVAILABLE: prefs store is not attached")
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()

	p.mu.RLock()
	previous := p.value
	p.mu.RUnlock()

	next := previous
	if patch.Theme != nil {
		theme, ok := normalizeThemeID(*patch.Theme)
		if !ok {
			return previous, fmt.Errorf("INVALID_THEME: %q (expected dark, light, system, pi:<id>, or custom:<id>)", *patch.Theme)
		}
		next.Theme = theme
	}
	if patch.Language != nil {
		lang := strings.ToLower(strings.TrimSpace(*patch.Language))
		switch lang {
		case "auto", "zh", "en":
			next.Language = lang
		default:
			return previous, fmt.Errorf("INVALID_LANGUAGE: %q (expected auto, zh or en)", *patch.Language)
		}
	}
	if patch.AlwaysOnTop != nil {
		next.AlwaysOnTop = *patch.AlwaysOnTop
	}
	if patch.ExternalSkillRoots != nil {
		next.ExternalSkillRoots = normalizeSkillRootList(*patch.ExternalSkillRoots)
	}
	if patch.UpdateManifestURL != nil {
		cleanedURL, ok := normalizeUpdateManifestURL(*patch.UpdateManifestURL)
		if !ok {
			return previous, fmt.Errorf("INVALID_UPDATE_MANIFEST_URL: %q (expected http:// or https:// URL, or empty string)", *patch.UpdateManifestURL)
		}
		next.UpdateManifestURL = cleanedURL
	}
	if err := p.save(next); err != nil {
		return previous, err
	}
	p.mu.Lock()
	p.value = next
	p.mu.Unlock()
	cp := next
	if len(cp.ExternalSkillRoots) > 0 {
		cp.ExternalSkillRoots = append([]string(nil), cp.ExternalSkillRoots...)
	}
	return cp, nil
}

func (p *Prefs) save(value UIPrefs) error {
	if strings.TrimSpace(p.path) == "" {
		return nil
	}
	dir := filepath.Dir(p.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ui-prefs-*.tmp")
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
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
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
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		renameErr = os.Rename(tmpName, p.path)
		if renameErr == nil {
			ok = true
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return renameErr
}
