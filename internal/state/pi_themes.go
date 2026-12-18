package state

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"webllm-local-agent/internal/protocol"
)

const maxCustomThemeCSSBytes = 128 << 10

var (
	hexColorRe     = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	rgbFuncColorRe = regexp.MustCompile(`^rgba?\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}(?:\s*,\s*(?:0|1|0?\.\d+))?\s*\)$`)
	cssImportRe    = regexp.MustCompile(`(?i)@import\b`)
	cssExternalURL = regexp.MustCompile(`(?i)url\(\s*['"]?\s*(?:https?:|//|file:)`)
)

// WebLLMThemesDir returns ~/.webllm/themes (or overridden WLA_HOME/themes).
func WebLLMThemesDir(dataDir string) string {
	return filepath.Join(ResolveWebLLMHome(dataDir), "themes")
}

// PiAgentHomeDir returns ~/.pi/agent unless disabled via WLA_DISABLE_PI_HOME=1.
func PiAgentHomeDir() string {
	if raw := strings.TrimSpace(os.Getenv("WLA_DISABLE_PI_HOME")); raw == "1" || strings.EqualFold(raw, "true") {
		return ""
	}
	if custom := strings.TrimSpace(os.Getenv("WLA_PI_HOME")); custom != "" {
		return expandHomePrefix(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// BuiltinThemes returns the three baseline desktop themes (dark, light, system).
func BuiltinThemes() []protocol.ThemeInfo {
	return []protocol.ThemeInfo{
		{
			ID:         "dark",
			Name:       "Dark (Default)",
			Source:     "builtin",
			Scope:      "builtin",
			Appearance: "dark",
			Preview:    []string{"#0b0c10", "#101218", "#6c8cff", "#e6e8ef"},
		},
		{
			ID:         "light",
			Name:       "Light",
			Source:     "builtin",
			Scope:      "builtin",
			Appearance: "light",
			Preview:    []string{"#f5f6f9", "#ffffff", "#3b5bdb", "#181a20"},
		},
		{
			ID:         "system",
			Name:       "System",
			Source:     "builtin",
			Scope:      "builtin",
			Appearance: "system",
			Preview:    []string{"#0b0c10", "#ffffff", "#6c8cff", "#e6e8ef"},
		},
	}
}

type piThemeFileSpec struct {
	Schema     string         `json:"$schema,omitempty"`
	Name       string         `json:"name"`
	Appearance string         `json:"appearance,omitempty"` // optional override: "dark" | "light"
	Vars       map[string]any `json:"vars,omitempty"`
	Colors     map[string]any `json:"colors,omitempty"`
	CSSVars    map[string]any `json:"cssVars,omitempty"` // optional direct WLA CSS var overrides
	CSS        string         `json:"css,omitempty"`     // optional inline CSS or relative .css path
}

// xterm256ToHex converts standard 0..255 xterm color indices used in pi themes to #rrggbb.
func xterm256ToHex(idx int) string {
	if idx < 0 || idx > 255 {
		return ""
	}
	ansi16 := [16]string{
		"#000000", "#800000", "#008000", "#808000",
		"#000080", "#800080", "#008080", "#c0c0c0",
		"#808080", "#ff0000", "#00ff00", "#ffff00",
		"#0000ff", "#ff00ff", "#00ffff", "#ffffff",
	}
	if idx < 16 {
		return ansi16[idx]
	}
	if idx < 232 {
		n := idx - 16
		levels := [6]int{0x00, 0x5f, 0x87, 0xaf, 0xd7, 0xff}
		r := levels[n/36]
		g := levels[(n%36)/6]
		b := levels[n%6]
		return fmt.Sprintf("#%02x%02x%02x", r, g, b)
	}
	gray := 8 + (idx-232)*10
	return fmt.Sprintf("#%02x%02x%02x", gray, gray, gray)
}

func resolvePiColorValue(val any, vars map[string]any, depth int) string {
	if val == nil || depth > 8 {
		return ""
	}
	switch v := val.(type) {
	case float64:
		if v == math.Trunc(v) && v >= 0 && v <= 255 {
			return xterm256ToHex(int(v))
		}
		return ""
	case int:
		return xterm256ToHex(v)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return ""
		}
		if hexColorRe.MatchString(s) {
			if len(s) == 4 {
				return fmt.Sprintf("#%c%c%c%c%c%c", s[1], s[1], s[2], s[2], s[3], s[3])
			}
			return strings.ToLower(s)
		}
		if rgbFuncColorRe.MatchString(s) {
			return s
		}
		if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx <= 255 {
			return xterm256ToHex(idx)
		}
		if ref, ok := vars[s]; ok {
			return resolvePiColorValue(ref, vars, depth+1)
		}
	}
	return ""
}

func parseHexRGB(hex string) (r, g, b int, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(s) == 3 {
		s = fmt.Sprintf("%c%c%c%c%c%c", s[0], s[0], s[1], s[1], s[2], s[2])
	}
	if len(s) < 6 {
		return 0, 0, 0, false
	}
	rv, err1 := strconv.ParseInt(s[0:2], 16, 32)
	gv, err2 := strconv.ParseInt(s[2:4], 16, 32)
	bv, err3 := strconv.ParseInt(s[4:6], 16, 32)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return int(rv), int(gv), int(bv), true
}

func colorLuminance(hex string) (float64, bool) {
	r, g, b, ok := parseHexRGB(hex)
	if !ok {
		return 0, false
	}
	return (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)) / 255.0, true
}

func shiftHexBrightness(hex string, delta int) string {
	r, g, b, ok := parseHexRGB(hex)
	if !ok {
		return hex
	}
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return v
	}
	return fmt.Sprintf("#%02x%02x%02x", clamp(r+delta), clamp(g+delta), clamp(b+delta))
}

func hexWithAlpha(hex string, alpha float64) string {
	r, g, b, ok := parseHexRGB(hex)
	if !ok {
		return ""
	}
	return fmt.Sprintf("rgba(%d, %d, %d, %.2f)", r, g, b, alpha)
}

func sanitizeCustomThemeCSS(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxCustomThemeCSSBytes {
		return ""
	}
	if cssImportRe.MatchString(trimmed) || cssExternalURL.MatchString(trimmed) {
		// Strip external @import / network url() lines to keep local themes offline & safe.
		lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
		kept := make([]string, 0, len(lines))
		for _, ln := range lines {
			if cssImportRe.MatchString(ln) || cssExternalURL.MatchString(ln) {
				continue
			}
			kept = append(kept, ln)
		}
		trimmed = strings.TrimSpace(strings.Join(kept, "\n"))
	}
	return trimmed
}

func readSafeSidecarCSS(themePath, explicitCSS string) string {
	baseDir := filepath.Dir(themePath)
	spec := strings.TrimSpace(explicitCSS)
	if spec != "" {
		if strings.HasSuffix(strings.ToLower(spec), ".css") && !strings.ContainsAny(spec, "{};") {
			candidate := filepath.Clean(filepath.Join(baseDir, spec))
			if rel, err := filepath.Rel(baseDir, candidate); err == nil && !strings.HasPrefix(rel, "..") {
				if raw, err := os.ReadFile(candidate); err == nil {
					return sanitizeCustomThemeCSS(string(raw))
				}
			}
		}
		return sanitizeCustomThemeCSS(spec)
	}
	// Automatically pick up sibling <theme-name>.css if present alongside <theme-name>.json.
	sibling := strings.TrimSuffix(themePath, filepath.Ext(themePath)) + ".css"
	if raw, err := os.ReadFile(sibling); err == nil {
		return sanitizeCustomThemeCSS(string(raw))
	}
	return ""
}

// ParsePiThemeFile parses a pi-coding-agent theme JSON file (plus optional sibling .css)
// and projects its color tokens onto the desktop CSS variable palette.
func ParsePiThemeFile(path, source, scope string) (protocol.ThemeInfo, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > 512<<10 {
		return protocol.ThemeInfo{}, false
	}
	var spec piThemeFileSpec
	if json.Unmarshal(raw, &spec) != nil {
		return protocol.ThemeInfo{}, false
	}
	if len(spec.Colors) == 0 && len(spec.CSSVars) == 0 && strings.TrimSpace(spec.CSS) == "" {
		return protocol.ThemeInfo{}, false
	}
	baseName := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	displayName := strings.TrimSpace(spec.Name)
	if displayName == "" {
		displayName = baseName
	}
	slug := slugProjectID(displayName)
	if slug == "" {
		slug = slugProjectID(baseName)
	}
	if slug == "" {
		return protocol.ThemeInfo{}, false
	}
	prefix := "pi:"
	if source == "custom" {
		prefix = "custom:"
	}
	themeID := prefix + slug

	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := spec.Colors[k]; ok {
				if c := resolvePiColorValue(v, spec.Vars, 0); c != "" {
					return c
				}
			}
		}
		return ""
	}

	userBg := pick("userMessageBg", "customMessageBg", "selectedBg")
	toolBg := pick("toolPendingBg", "toolSuccessBg", "customMessageBg")
	accent := pick("accent", "mdHeading", "mdLink", "borderAccent")
	border := pick("border", "borderMuted", "mdCodeBlockBorder")
	borderStrong := pick("borderAccent", "border", "accent")
	text := pick("text", "userMessageText")
	muted := pick("muted", "dim")
	success := pick("success", "toolDiffAdded")
	warn := pick("warning", "thinkingMedium", "bashMode")
	danger := pick("error", "toolDiffRemoved")
	codeBg := pick("mdCodeBlock", "toolPendingBg", "customMessageBg")

	appearance := strings.ToLower(strings.TrimSpace(spec.Appearance))
	if appearance != "dark" && appearance != "light" {
		appearance = "dark"
		for _, sample := range []string{userBg, toolBg, codeBg} {
			if lum, ok := colorLuminance(sample); ok {
				if lum > 0.58 {
					appearance = "light"
				}
				break
			}
		}
		if userBg == "" && toolBg == "" {
			if lum, ok := colorLuminance(text); ok && lum < 0.35 {
				appearance = "light"
			}
		}
	}

	cssVars := make(map[string]string)
	isLight := appearance == "light"

	baseBg := ""
	if userBg != "" {
		if isLight {
			baseBg = shiftHexBrightness(userBg, 8)
		} else {
			baseBg = shiftHexBrightness(userBg, -12)
		}
	} else if toolBg != "" {
		if isLight {
			baseBg = shiftHexBrightness(toolBg, 6)
		} else {
			baseBg = shiftHexBrightness(toolBg, -10)
		}
	}

	if baseBg != "" {
		cssVars["--bg"] = baseBg
		if isLight {
			cssVars["--surface"] = shiftHexBrightness(baseBg, 6)
			cssVars["--surface-2"] = shiftHexBrightness(baseBg, -8)
			cssVars["--panel"] = shiftHexBrightness(baseBg, 4)
			cssVars["--panel-2"] = shiftHexBrightness(baseBg, -12)
			cssVars["--bubble-assistant"] = shiftHexBrightness(baseBg, 8)
		} else {
			cssVars["--surface"] = shiftHexBrightness(baseBg, 8)
			cssVars["--surface-2"] = shiftHexBrightness(baseBg, 16)
			cssVars["--panel"] = shiftHexBrightness(baseBg, 10)
			cssVars["--panel-2"] = shiftHexBrightness(baseBg, 20)
			cssVars["--bubble-assistant"] = shiftHexBrightness(baseBg, 12)
		}
	}
	if userBg != "" {
		cssVars["--bubble-user"] = userBg
	}
	if codeBg != "" {
		cssVars["--terminal-bg"] = codeBg
	} else if baseBg != "" {
		cssVars["--terminal-bg"] = shiftHexBrightness(baseBg, -6)
	}

	if accent != "" {
		cssVars["--accent"] = accent
		if isLight {
			cssVars["--accent-hover"] = shiftHexBrightness(accent, -14)
			cssVars["--accent-text"] = shiftHexBrightness(accent, -18)
		} else {
			cssVars["--accent-hover"] = shiftHexBrightness(accent, 14)
			cssVars["--accent-text"] = shiftHexBrightness(accent, 42)
		}
		if weak := hexWithAlpha(accent, 0.16); weak != "" {
			cssVars["--accent-weak"] = weak
		}
	}
	if border != "" {
		if alpha := hexWithAlpha(border, 0.32); alpha != "" {
			cssVars["--border"] = alpha
		} else {
			cssVars["--border"] = border
		}
	}
	if borderStrong != "" {
		if alpha := hexWithAlpha(borderStrong, 0.55); alpha != "" {
			cssVars["--border-strong"] = alpha
		} else {
			cssVars["--border-strong"] = borderStrong
		}
	}
	if text != "" {
		cssVars["--text"] = text
		if isLight {
			cssVars["--text-strong"] = shiftHexBrightness(text, -20)
			cssVars["--text-2"] = shiftHexBrightness(text, 35)
		} else {
			cssVars["--text-strong"] = shiftHexBrightness(text, 22)
			cssVars["--text-2"] = shiftHexBrightness(text, -32)
		}
	}
	if muted != "" {
		cssVars["--muted"] = muted
	}
	if success != "" {
		cssVars["--success"] = success
		if weak := hexWithAlpha(success, 0.14); weak != "" {
			cssVars["--success-weak"] = weak
		}
	}
	if warn != "" {
		cssVars["--warn"] = warn
		if weak := hexWithAlpha(warn, 0.15); weak != "" {
			cssVars["--warn-weak"] = weak
		}
	}
	if danger != "" {
		cssVars["--danger"] = danger
		if weak := hexWithAlpha(danger, 0.15); weak != "" {
			cssVars["--danger-weak"] = weak
		}
	}

	// Explicit cssVars overrides in theme JSON (for hybrid WLA/pi theme authors).
	for k, v := range spec.CSSVars {
		key := strings.TrimSpace(k)
		if !strings.HasPrefix(key, "--") || len(key) > 48 {
			continue
		}
		if s, ok := v.(string); ok {
			val := strings.TrimSpace(s)
			if val != "" && len(val) <= 120 && !strings.ContainsAny(val, ";{}") {
				cssVars[key] = val
			}
		} else if c := resolvePiColorValue(v, spec.Vars, 0); c != "" {
			cssVars[key] = c
		}
	}

	customCSS := readSafeSidecarCSS(path, spec.CSS)

	previewBg := cssVars["--bg"]
	if previewBg == "" {
		if isLight {
			previewBg = "#f5f6f9"
		} else {
			previewBg = "#0b0c10"
		}
	}
	previewSurface := cssVars["--surface"]
	if previewSurface == "" {
		previewSurface = previewBg
	}
	previewAccent := cssVars["--accent"]
	if previewAccent == "" {
		previewAccent = "#6c8cff"
	}
	previewText := cssVars["--text"]
	if previewText == "" {
		if isLight {
			previewText = "#181a20"
		} else {
			previewText = "#e6e8ef"
		}
	}

	return protocol.ThemeInfo{
		ID:         themeID,
		Name:       displayName,
		Source:     source,
		Scope:      scope,
		Appearance: appearance,
		CSSVars:    cssVars,
		CustomCSS:  customCSS,
		Preview:    []string{previewBg, previewSurface, previewAccent, previewText},
		Path:       path,
	}, true
}

func collectThemeJSONFiles(target string) []string {
	info, err := os.Stat(target)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		if strings.HasSuffix(strings.ToLower(target), ".json") {
			return []string{target}
		}
		return nil
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			out = append(out, filepath.Join(target, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// DiscoverThemes aggregates built-in themes, pi-home themes (~/.pi/agent/themes),
// global (~/.webllm/themes), enabled pi-package themes, and project themes (<ws>/.webllm/themes).
func DiscoverThemes(dataDir, workspaceDir string) []protocol.ThemeInfo {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	out := BuiltinThemes()
	byID := make(map[string]protocol.ThemeInfo)

	addFromPath := func(target, source, scope string) {
		for _, f := range collectThemeJSONFiles(target) {
			if th, ok := ParsePiThemeFile(f, source, scope); ok {
				byID[th.ID] = th
			}
		}
	}

	// 1. Optional ~/.pi/agent/themes (read-only interop with local pi installation)
	if piHome := PiAgentHomeDir(); piHome != "" {
		addFromPath(filepath.Join(piHome, "themes"), "pi-theme", "pi")
	}

	// 2. Global ~/.webllm/themes and <dataDir>/themes
	addFromPath(WebLLMThemesDir(dataDir), "pi-theme", "global")
	addFromPath(filepath.Join(dataDir, "themes"), "pi-theme", "global")

	// 3. Enabled pi packages' declared pi.themes entries
	for _, pkg := range discoverPiPackages(dataDir, workspaceDir) {
		if !pkg.Enabled {
			continue
		}
		for _, thPath := range pkg.ThemePaths {
			addFromPath(thPath, "pi-package", pkg.Scope)
		}
	}

	// 4. Project-scoped <ws>/.webllm/themes
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		addFromPath(filepath.Join(ws, ".webllm", "themes"), "pi-theme", "project")
	}

	customList := make([]protocol.ThemeInfo, 0, len(byID))
	for _, th := range byID {
		customList = append(customList, th)
	}
	sort.Slice(customList, func(i, j int) bool { return customList[i].ID < customList[j].ID })
	return append(out, customList...)
}
