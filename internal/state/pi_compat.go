package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
)

//go:embed pi_bridge_host.mjs
var embeddedPiBridgeHost []byte

const piBridgeResultPrefix = "__WLA_PI_JSON__:"

// NodeRuntimeInfo describes the detected local Node.js runtime used by the optional pi sidecar.
type NodeRuntimeInfo struct {
	Available       bool   `json:"available"`
	Path            string `json:"path,omitempty"`
	Version         string `json:"version,omitempty"`
	Major           int    `json:"major,omitempty"`
	SupportsStripTS bool   `json:"supportsStripTs"`
}

var (
	nodeDetectOnce   sync.Once
	nodeDetectCached NodeRuntimeInfo

	piBridgeScriptMu   sync.Mutex
	piBridgeScriptPath string

	piInspectCacheMu sync.Mutex
	piInspectCache   = make(map[string]piInspectCacheEntry)
)

type piInspectCacheEntry struct {
	modTime int64
	size    int64
	result  piInspectResult
}

type piInspectResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Tools []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ReadOnly    bool   `json:"readOnly"`
	} `json:"tools"`
	Commands []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Template    string `json:"template"`
		HasHandler  bool   `json:"hasHandler"`
	} `json:"commands"`
	Hooks []string `json:"hooks"`
}

// DetectNodeRuntime probes the host PATH for node and determines TypeScript strip-types support.
func DetectNodeRuntime() NodeRuntimeInfo {
	nodeDetectOnce.Do(func() {
		bin, err := exec.LookPath("node")
		if err != nil {
			nodeDetectCached = NodeRuntimeInfo{Available: false}
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, "--version").Output()
		if err != nil {
			nodeDetectCached = NodeRuntimeInfo{Available: false}
			return
		}
		ver := strings.TrimSpace(string(out))
		major := 0
		minor := 0
		parts := strings.Split(strings.TrimPrefix(ver, "v"), ".")
		if len(parts) >= 1 {
			major, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			minor, _ = strconv.Atoi(parts[1])
		}
		supportsTS := major > 22 || (major == 22 && minor >= 6)
		nodeDetectCached = NodeRuntimeInfo{
			Available:       true,
			Path:            bin,
			Version:         ver,
			Major:           major,
			SupportsStripTS: supportsTS,
		}
	})
	return nodeDetectCached
}

func ensurePiBridgeHostFile() (string, error) {
	piBridgeScriptMu.Lock()
	defer piBridgeScriptMu.Unlock()
	if piBridgeScriptPath != "" {
		if _, err := os.Stat(piBridgeScriptPath); err == nil {
			return piBridgeScriptPath, nil
		}
	}
	sum := sha256.Sum256(embeddedPiBridgeHost)
	name := "wla-pi-bridge-" + hex.EncodeToString(sum[:6]) + ".mjs"
	p := filepath.Join(os.TempDir(), name)
	if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, embeddedPiBridgeHost) {
		piBridgeScriptPath = p
		return p, nil
	}
	if _, err := writeFileAtomically(p, embeddedPiBridgeHost, 0o644); err != nil {
		return "", err
	}
	piBridgeScriptPath = p
	return p, nil
}

func invokePiBridge(ctx context.Context, req map[string]any, timeout time.Duration) ([]byte, error) {
	rt := DetectNodeRuntime()
	if !rt.Available {
		return nil, fmt.Errorf("NODE_UNAVAILABLE: Node.js is required to run pi TypeScript/JavaScript extensions")
	}
	hostScript, err := ensurePiBridgeHostFile()
	if err != nil {
		return nil, fmt.Errorf("PI_BRIDGE_INIT: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := make([]string, 0, 4)
	if rt.Major == 22 && rt.SupportsStripTS {
		args = append(args, "--experimental-strip-types", "--no-warnings")
	} else {
		args = append(args, "--no-warnings")
	}
	args = append(args, hostScript)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(runCtx, rt.Path, args...)
	if cwd, ok := req["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
	}
	cmd.Stdin = bytes.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	lines := strings.Split(strings.ReplaceAll(stdout.String(), "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, piBridgeResultPrefix) {
			return []byte(strings.TrimPrefix(line, piBridgeResultPrefix)), nil
		}
	}
	errTail := strings.TrimSpace(stderr.String())
	if runErr != nil {
		if errTail != "" {
			return nil, fmt.Errorf("pi sidecar failed: %v (%s)", runErr, truncatePiErr(errTail, 240))
		}
		return nil, fmt.Errorf("pi sidecar failed: %w", runErr)
	}
	return nil, fmt.Errorf("pi sidecar returned no structured response")
}

func truncatePiErr(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func inspectPiExtensionCached(entryPath, workspaceDir string) (piInspectResult, error) {
	st, err := os.Stat(entryPath)
	if err != nil {
		return piInspectResult{}, err
	}
	key := strings.ToLower(filepath.Clean(entryPath))
	piInspectCacheMu.Lock()
	if cached, ok := piInspectCache[key]; ok && cached.modTime == st.ModTime().UnixNano() && cached.size == st.Size() {
		piInspectCacheMu.Unlock()
		return cached.result, nil
	}
	piInspectCacheMu.Unlock()

	raw, err := invokePiBridge(context.Background(), map[string]any{
		"action": "inspect",
		"entry":  entryPath,
		"cwd":    workspaceDir,
	}, 6*time.Second)
	if err != nil {
		return piInspectResult{}, err
	}
	var parsed piInspectResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return piInspectResult{}, err
	}
	if !parsed.OK {
		return parsed, fmt.Errorf("%s", parsed.Error)
	}

	piInspectCacheMu.Lock()
	piInspectCache[key] = piInspectCacheEntry{
		modTime: st.ModTime().UnixNano(),
		size:    st.Size(),
		result:  parsed,
	}
	piInspectCacheMu.Unlock()
	return parsed, nil
}

// --- pi Package Manifest Discovery (package.json with "pi": { ... }) ---

type piPackageRecord struct {
	Name           string
	Version        string
	Description    string
	Kind           string // "pi-package" | "pi-extension"
	Scope          string // "global" | "project" | "pi"
	Enabled        bool
	ManifestPath   string
	ExtensionPaths []string
	ThemePaths     []string
	PromptPaths    []string
	SkillPaths     []string
}

type piPackageJSON struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Keywords    []string `json:"keywords"`
	Pi          *struct {
		Extensions any `json:"extensions"`
		Themes     any `json:"themes"`
		Prompts    any `json:"prompts"`
		Skills     any `json:"skills"`
	} `json:"pi"`
}

func parseStringOrSlice(raw any) []string {
	switch v := raw.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

func resolveSafePackagePaths(pkgDir string, relEntries []string) []string {
	absRoot, err := filepath.Abs(pkgDir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(relEntries))
	seen := make(map[string]bool)
	for _, rel := range relEntries {
		cleaned := strings.TrimSpace(rel)
		if cleaned == "" || strings.HasPrefix(cleaned, "!") {
			continue
		}
		// Normalize glob suffixes like "./themes/*.json" to their parent directory.
		if idx := strings.IndexAny(cleaned, "*?["); idx >= 0 {
			cleaned = filepath.Dir(cleaned[:idx])
		}
		target := filepath.Clean(filepath.Join(absRoot, cleaned))
		if r, err := filepath.Rel(absRoot, target); err != nil || strings.HasPrefix(r, "..") {
			continue
		}
		key := strings.ToLower(target)
		if seen[key] {
			continue
		}
		if _, err := os.Stat(target); err == nil {
			seen[key] = true
			out = append(out, target)
		}
	}
	return out
}

func isPiExtensionFile(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if strings.HasSuffix(low, ".d.ts") || strings.HasSuffix(low, ".test.ts") || strings.HasSuffix(low, ".test.js") || strings.HasSuffix(low, ".test.mjs") {
		return false
	}
	return strings.HasSuffix(low, ".ts") || strings.HasSuffix(low, ".js") || strings.HasSuffix(low, ".mjs")
}

func expandExtensionFiles(paths []string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		k := strings.ToLower(filepath.Clean(p))
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			if isPiExtensionFile(st.Name()) {
				add(p)
			}
			continue
		}
		// Convention: index.ts / index.js / index.mjs inside extension subdir, else top-level *.ts/*.js/*.mjs.
		for _, idxName := range []string{"index.ts", "index.mjs", "index.js"} {
			cand := filepath.Join(p, idxName)
			if _, err := os.Stat(cand); err == nil {
				add(cand)
				goto nextPath
			}
		}
		if entries, err := os.ReadDir(p); err == nil {
			for _, e := range entries {
				if !e.IsDir() && isPiExtensionFile(e.Name()) {
					add(filepath.Join(p, e.Name()))
				}
			}
		}
	nextPath:
	}
	sort.Strings(out)
	return out
}

func loadPiPackageFromDir(dir, fallbackName, scope string) (piPackageRecord, bool) {
	pkgPath := filepath.Join(dir, "package.json")
	raw, err := os.ReadFile(pkgPath)
	if err != nil || len(raw) == 0 || len(raw) > 512<<10 {
		return piPackageRecord{}, false
	}
	var spec piPackageJSON
	if json.Unmarshal(raw, &spec) != nil {
		return piPackageRecord{}, false
	}
	hasPiKeyword := false
	for _, kw := range spec.Keywords {
		if strings.EqualFold(strings.TrimSpace(kw), "pi-package") ||
			strings.EqualFold(strings.TrimSpace(kw), "pi-theme") ||
			strings.EqualFold(strings.TrimSpace(kw), "pi-extension") {
			hasPiKeyword = true
			break
		}
	}
	if spec.Pi == nil && !hasPiKeyword {
		return piPackageRecord{}, false
	}

	var extPaths, themePaths, promptPaths, skillPaths []string
	if spec.Pi != nil {
		extPaths = expandExtensionFiles(resolveSafePackagePaths(dir, parseStringOrSlice(spec.Pi.Extensions)))
		themePaths = resolveSafePackagePaths(dir, parseStringOrSlice(spec.Pi.Themes))
		promptPaths = resolveSafePackagePaths(dir, parseStringOrSlice(spec.Pi.Prompts))
		skillPaths = resolveSafePackagePaths(dir, parseStringOrSlice(spec.Pi.Skills))
	} else {
		// Conventional pi-package layout when "pi" block is omitted.
		extPaths = expandExtensionFiles(resolveSafePackagePaths(dir, []string{"extensions"}))
		themePaths = resolveSafePackagePaths(dir, []string{"themes"})
		promptPaths = resolveSafePackagePaths(dir, []string{"prompts"})
		skillPaths = resolveSafePackagePaths(dir, []string{"skills"})
	}
	if len(extPaths) == 0 && len(themePaths) == 0 && len(promptPaths) == 0 && len(skillPaths) == 0 {
		return piPackageRecord{}, false
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if name == "" {
		return piPackageRecord{}, false
	}
	return piPackageRecord{
		Name:           name,
		Version:        strings.TrimSpace(spec.Version),
		Description:    strings.TrimSpace(spec.Description),
		Kind:           "pi-package",
		Scope:          scope,
		Enabled:        true,
		ManifestPath:   pkgPath,
		ExtensionPaths: extPaths,
		ThemePaths:     themePaths,
		PromptPaths:    promptPaths,
		SkillPaths:     skillPaths,
	}, true
}

func discoverPiPackages(dataDir, workspaceDir string) []piPackageRecord {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	overrides := loadPluginStates(dataDir)

	type scanRoot struct {
		dir            string
		scope          string
		allowLooseExts bool
	}
	roots := make([]scanRoot, 0, 6)
	if piHome := PiAgentHomeDir(); piHome != "" {
		roots = append(roots,
			scanRoot{dir: filepath.Join(piHome, "packages"), scope: "pi", allowLooseExts: false},
			scanRoot{dir: filepath.Join(piHome, "extensions"), scope: "pi", allowLooseExts: true},
		)
	}
	roots = append(roots,
		scanRoot{dir: WebLLMPluginsDir(dataDir), scope: "global", allowLooseExts: true},
		scanRoot{dir: filepath.Join(dataDir, "plugins"), scope: "global", allowLooseExts: true},
	)
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		roots = append(roots,
			scanRoot{dir: filepath.Join(ws, ".webllm", "plugins"), scope: "project", allowLooseExts: true},
			scanRoot{dir: filepath.Join(ws, ".pi", "extensions"), scope: "project", allowLooseExts: true},
		)
	}

	byKey := make(map[string]piPackageRecord)
	put := func(rec piPackageRecord) {
		key := strings.ToLower(strings.TrimSpace(rec.Name))
		if key == "" {
			return
		}
		if ov, hasOv := overrides[key]; hasOv {
			rec.Enabled = ov
		}
		// Precedence: project > global > pi
		rank := func(s string) int {
			switch s {
			case "project":
				return 3
			case "global":
				return 2
			default:
				return 1
			}
		}
		if existing, exists := byKey[key]; !exists || rank(rec.Scope) >= rank(existing.Scope) {
			byKey[key] = rec
		}
	}

	for _, r := range roots {
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			entryPath := filepath.Join(r.dir, entry.Name())
			if entry.IsDir() {
				// Skip directories handled by native plugin.json unless they also declare pi package.json.
				if rec, ok := loadPiPackageFromDir(entryPath, entry.Name(), r.scope); ok {
					put(rec)
					continue
				}
				if r.allowLooseExts {
					if _, err := os.Stat(filepath.Join(entryPath, "plugin.json")); err == nil {
						continue
					}
					if exts := expandExtensionFiles([]string{entryPath}); len(exts) > 0 {
						put(piPackageRecord{
							Name:           entry.Name(),
							Description:    "Pi-compatible extension (" + filepath.Base(exts[0]) + ")",
							Kind:           "pi-extension",
							Scope:          r.scope,
							Enabled:        true,
							ManifestPath:   exts[0],
							ExtensionPaths: exts,
						})
					}
				}
			} else if r.allowLooseExts && isPiExtensionFile(entry.Name()) {
				base := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
				put(piPackageRecord{
					Name:           base,
					Description:    "Pi-compatible extension (" + entry.Name() + ")",
					Kind:           "pi-extension",
					Scope:          r.scope,
					Enabled:        true,
					ManifestPath:   entryPath,
					ExtensionPaths: []string{entryPath},
				})
			}
		}
	}

	out := make([]piPackageRecord, 0, len(byKey))
	for _, rec := range byKey {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func buildPluginInfoFromPiPackage(rec piPackageRecord, workspaceDir string) protocol.PluginInfo {
	info := protocol.PluginInfo{
		Name:        rec.Name,
		Version:     rec.Version,
		Description: rec.Description,
		Kind:        rec.Kind,
		Scope:       rec.Scope,
		Enabled:     rec.Enabled,
		Extensions:  rec.ExtensionPaths,
		Path:        rec.ManifestPath,
	}

	// Collect theme IDs bundled in this package.
	for _, thPath := range rec.ThemePaths {
		for _, f := range collectThemeJSONFiles(thPath) {
			if th, ok := ParsePiThemeFile(f, "pi-package", rec.Scope); ok {
				info.Themes = append(info.Themes, th.ID)
			}
		}
	}

	if len(rec.ExtensionPaths) == 0 {
		return info
	}

	rt := DetectNodeRuntime()
	if !rt.Available {
		info.RuntimeWarning = "Node.js not found on PATH; TypeScript/JS pi extensions require Node.js 22+."
		return info
	}

	hookSet := make(map[string]bool)
	var warnings []string
	for _, extPath := range rec.ExtensionPaths {
		if strings.HasSuffix(strings.ToLower(extPath), ".ts") && !rt.SupportsStripTS {
			warnings = append(warnings, fmt.Sprintf("%s: Node %s does not support native strip-types (upgrade to Node 22.6+ or install jiti)", filepath.Base(extPath), rt.Version))
		}
		insp, err := inspectPiExtensionCached(extPath, workspaceDir)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", filepath.Base(extPath), truncatePiErr(err.Error(), 120)))
			continue
		}
		for _, t := range insp.Tools {
			info.Tools = append(info.Tools, protocol.PluginTool{
				Name:        t.Name,
				Description: t.Description,
				ReadOnly:    t.ReadOnly,
				Runtime:     "pi",
				Entry:       extPath,
			})
		}
		for _, c := range insp.Commands {
			info.Commands = append(info.Commands, protocol.PluginCommand{
				Name:        c.Name,
				Description: c.Description,
				Template:    c.Template,
				Runtime:     "pi",
				Entry:       extPath,
			})
		}
		for _, h := range insp.Hooks {
			if strings.TrimSpace(h) != "" {
				hookSet[strings.TrimSpace(h)] = true
			}
		}
	}
	for h := range hookSet {
		info.PiHookEvents = append(info.PiHookEvents, h)
	}
	sort.Strings(info.PiHookEvents)
	if len(warnings) > 0 {
		info.RuntimeWarning = strings.Join(warnings, "; ")
	}
	return info
}

// RunPiExtensionTool executes a tool registered by a pi extension via the embedded Node sidecar.
func RunPiExtensionTool(ctx context.Context, entryPath, workspaceDir, toolName, argsJSON string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	raw, err := invokePiBridge(ctx, map[string]any{
		"action":   "run_tool",
		"entry":    entryPath,
		"cwd":      workspaceDir,
		"toolName": toolName,
		"argsJSON": argsJSON,
	}, timeout)
	if err != nil {
		return "", err
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Output string `json:"output"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	if !resp.OK {
		return resp.Output, fmt.Errorf("pi tool %q failed: %s", toolName, resp.Error)
	}
	return strings.TrimSpace(resp.Output), nil
}

// RunPiExtensionCommand executes a slash command handler registered by a pi extension.
func RunPiExtensionCommand(ctx context.Context, entryPath, workspaceDir, commandName, commandArgs string) (output string, sendAsPrompt bool, err error) {
	raw, err := invokePiBridge(ctx, map[string]any{
		"action":      "run_command",
		"entry":       entryPath,
		"cwd":         workspaceDir,
		"commandName": commandName,
		"commandArgs": commandArgs,
	}, 20*time.Second)
	if err != nil {
		return "", false, err
	}
	var resp struct {
		OK           bool   `json:"ok"`
		Output       string `json:"output"`
		SendAsPrompt bool   `json:"sendAsPrompt"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", false, err
	}
	if !resp.OK {
		return "", false, fmt.Errorf("pi command /%s failed: %s", commandName, resp.Error)
	}
	return strings.TrimSpace(resp.Output), resp.SendAsPrompt, nil
}

func mapWLAHookToPiEvents(event string, payload map[string]any) ([]string, map[string]any) {
	piPayload := make(map[string]any, len(payload)+4)
	for k, v := range payload {
		piPayload[k] = v
	}
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "beforeturn", "before_turn":
		return []string{"before_agent_start", "beforeTurn"}, piPayload
	case "afterturn", "after_turn":
		return []string{"agent_end", "turn_end", "afterTurn"}, piPayload
	case "beforeshell", "before_shell":
		script, _ := payload["script"].(string)
		cwd, _ := payload["cwd"].(string)
		piPayload["toolName"] = "bash"
		piPayload["input"] = map[string]any{"command": script, "cwd": cwd}
		return []string{"tool_call", "beforeShell"}, piPayload
	case "aftershell", "after_shell":
		script, _ := payload["script"].(string)
		stdout, _ := payload["stdout"].(string)
		exitCode, _ := payload["exitCode"].(int)
		piPayload["toolName"] = "bash"
		piPayload["input"] = map[string]any{"command": script}
		piPayload["content"] = []map[string]any{{"type": "text", "text": stdout}}
		piPayload["isError"] = exitCode != 0
		return []string{"tool_result", "afterShell"}, piPayload
	default:
		return []string{event}, piPayload
	}
}

func runPiHooksForPlugin(ctx context.Context, p protocol.PluginInfo, workspaceDir, event string, payload map[string]any) PluginHookResult {
	var res PluginHookResult
	if len(p.Extensions) == 0 || len(p.PiHookEvents) == 0 {
		return res
	}
	piEvents, piPayload := mapWLAHookToPiEvents(event, payload)
	hasMatching := false
	for _, registered := range p.PiHookEvents {
		for _, want := range piEvents {
			if strings.EqualFold(registered, want) {
				hasMatching = true
				break
			}
		}
		if hasMatching {
			break
		}
	}
	if !hasMatching {
		return res
	}
	for _, entry := range p.Extensions {
		raw, err := invokePiBridge(ctx, map[string]any{
			"action":     "run_hook",
			"entry":      entry,
			"cwd":        workspaceDir,
			"hookEvents": piEvents,
			"payload":    piPayload,
		}, 10*time.Second)
		if err != nil {
			continue
		}
		var hr struct {
			OK            bool   `json:"ok"`
			Block         bool   `json:"block"`
			Reason        string `json:"reason"`
			AppendContext string `json:"appendContext"`
		}
		if json.Unmarshal(raw, &hr) != nil || !hr.OK {
			continue
		}
		if strings.TrimSpace(hr.AppendContext) != "" {
			if res.AppendContext != "" {
				res.AppendContext += "\n"
			}
			res.AppendContext += strings.TrimSpace(hr.AppendContext)
		}
		if hr.Block {
			res.Blocked = true
			res.Reason = strings.TrimSpace(hr.Reason)
			if res.Reason == "" {
				res.Reason = fmt.Sprintf("blocked by pi plugin %q (%s hook)", p.Name, event)
			}
			return res
		}
	}
	return res
}

// DiscoverPiSkillRoots returns skill directories declared by enabled pi packages and ~/.pi/agent/skills.
func DiscoverPiSkillRoots(dataDir, workspaceDir string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		clean := filepath.Clean(strings.TrimSpace(p))
		if clean == "" {
			return
		}
		if st, err := os.Stat(clean); err != nil || !st.IsDir() {
			return
		}
		k := strings.ToLower(clean)
		if !seen[k] {
			seen[k] = true
			out = append(out, clean)
		}
	}
	if piHome := PiAgentHomeDir(); piHome != "" {
		add(filepath.Join(piHome, "skills"))
	}
	for _, pkg := range discoverPiPackages(dataDir, workspaceDir) {
		if !pkg.Enabled {
			continue
		}
		for _, sp := range pkg.SkillPaths {
			add(sp)
		}
	}
	return out
}

// --- pi-compatible Prompt Template Positional Argument Expansion ($1, $2, $@, ${@:N}) ---

var (
	piPositionalArgRe = regexp.MustCompile(`\$([1-9])`)
	piSliceArgRe      = regexp.MustCompile(`\$\{@:(\d+)(?::(\d+))?\}`)
)

func splitShellLikeArgs(raw string) []string {
	var out []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

func expandPromptTemplateVars(tpl, args, workspaceDir, projectName string) string {
	argv := splitShellLikeArgs(args)
	out := piSliceArgRe.ReplaceAllStringFunc(tpl, func(match string) string {
		sub := piSliceArgRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		start, err := strconv.Atoi(sub[1])
		if err != nil || start < 1 {
			start = 1
		}
		idx := start - 1
		if idx >= len(argv) {
			return ""
		}
		slice := argv[idx:]
		if len(sub) >= 3 && sub[2] != "" {
			if length, err := strconv.Atoi(sub[2]); err == nil && length >= 0 && length < len(slice) {
				slice = slice[:length]
			}
		}
		return strings.Join(slice, " ")
	})
	out = piPositionalArgRe.ReplaceAllStringFunc(out, func(match string) string {
		idx, err := strconv.Atoi(match[1:])
		if err != nil || idx < 1 || idx > len(argv) {
			return ""
		}
		return argv[idx-1]
	})
	r := strings.NewReplacer(
		"{{args}}", args,
		"$ARGUMENTS", args,
		"$@", args,
		"{{cwd}}", workspaceDir,
		"{{project}}", projectName,
	)
	return strings.TrimSpace(r.Replace(out))
}
