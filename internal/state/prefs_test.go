package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrefsDefaultsAndPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ui-prefs.json")
	prefs, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("open prefs: %v", err)
	}
	got := prefs.Get()
	if got.Theme != "dark" || got.Language != "auto" || got.AlwaysOnTop {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	theme, lang, top := "light", "zh", true
	updated, err := prefs.Apply(UIPrefsPatch{Theme: &theme, Language: &lang, AlwaysOnTop: &top})
	if err != nil {
		t.Fatalf("apply prefs: %v", err)
	}
	if updated.Theme != "light" || updated.Language != "zh" || !updated.AlwaysOnTop {
		t.Fatalf("apply returned %+v", updated)
	}

	reopened, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("reopen prefs: %v", err)
	}
	persisted := reopened.Get()
	if persisted.Theme != "light" || persisted.Language != "zh" || !persisted.AlwaysOnTop {
		t.Fatalf("prefs did not persist: %+v", persisted)
	}
}

func TestPrefsPreserveExplicitLanguageAndRestoreAuto(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-prefs.json")
	if err := os.WriteFile(path, []byte(`{"language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := OpenPrefs(path)
	if err != nil || p.Get().Language != "en" {
		t.Fatal("lost saved English preference", err)
	}
	bad, auto := "en-GB", "auto"
	if _, err := p.Apply(UIPrefsPatch{Language: &bad}); err == nil || p.Get().Language != "en" {
		t.Fatal("invalid language changed preference")
	}
	if _, err := p.Apply(UIPrefsPatch{Language: &auto}); err != nil {
		t.Fatal(err)
	}
	p, err = OpenPrefs(path)
	if err != nil || p.Get().Language != "auto" {
		t.Fatal("auto language did not persist", err)
	}
}

func TestPrefsRejectInvalidThemeAndKeepValue(t *testing.T) {
	prefs, err := OpenPrefs(filepath.Join(t.TempDir(), "ui-prefs.json"))
	if err != nil {
		t.Fatalf("open prefs: %v", err)
	}
	bad := "neon"
	if _, err := prefs.Apply(UIPrefsPatch{Theme: &bad}); err == nil {
		t.Fatal("expected INVALID_THEME error")
	}
	if prefs.Get().Theme != "dark" {
		t.Fatalf("theme changed after rejection: %q", prefs.Get().Theme)
	}
}

func TestPrefsBadJSONFallsBackToDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-prefs.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write bad prefs: %v", err)
	}
	prefs, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("open prefs: %v", err)
	}
	if got := prefs.Get(); got.Theme != "dark" || got.Language != "auto" {
		t.Fatalf("bad JSON did not fall back: %+v", got)
	}
}

func TestPrefsUpdateManifestURLValidationAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-prefs.json")
	prefs, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("open prefs: %v", err)
	}

	valid := "  https://releases.example.com/release-manifest.json  "
	updated, err := prefs.Apply(UIPrefsPatch{UpdateManifestURL: &valid})
	if err != nil {
		t.Fatalf("apply valid updateManifestUrl: %v", err)
	}
	if updated.UpdateManifestURL != "https://releases.example.com/release-manifest.json" {
		t.Fatalf("unexpected trimmed URL: %q", updated.UpdateManifestURL)
	}

	reopened, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("reopen prefs: %v", err)
	}
	if reopened.Get().UpdateManifestURL != "https://releases.example.com/release-manifest.json" {
		t.Fatalf("updateManifestUrl did not persist: %q", reopened.Get().UpdateManifestURL)
	}

	// Reject disallowed schemes on Apply while preserving previous valid value.
	bad := "file:///C:/Windows/win.ini"
	if _, err := prefs.Apply(UIPrefsPatch{UpdateManifestURL: &bad}); err == nil {
		t.Fatal("expected error for file:// updateManifestUrl")
	}
	if prefs.Get().UpdateManifestURL != "https://releases.example.com/release-manifest.json" {
		t.Fatalf("updateManifestUrl mutated after rejection: %q", prefs.Get().UpdateManifestURL)
	}

	// Empty string clears the URL.
	empty := "   "
	cleared, err := prefs.Apply(UIPrefsPatch{UpdateManifestURL: &empty})
	if err != nil {
		t.Fatalf("clear updateManifestUrl: %v", err)
	}
	if cleared.UpdateManifestURL != "" {
		t.Fatalf("expected empty updateManifestUrl, got %q", cleared.UpdateManifestURL)
	}

	// On-disk malformed value is sanitized to empty by normalizeUIPrefs.
	if err := os.WriteFile(path, []byte(`{"theme":"dark","language":"zh","updateManifestUrl":"ftp://bad.example.com/m.json"}`), 0o600); err != nil {
		t.Fatalf("write invalid prefs: %v", err)
	}
	sanitized, err := OpenPrefs(path)
	if err != nil {
		t.Fatalf("reopen sanitized prefs: %v", err)
	}
	if sanitized.Get().UpdateManifestURL != "" {
		t.Fatalf("expected invalid on-disk updateManifestUrl cleared, got %q", sanitized.Get().UpdateManifestURL)
	}
}
