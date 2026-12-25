package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

var (
	validChromeProfileIDRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,47}$`)
	localChromeUserDataDirFunc = defaultLocalChromeUserDataDir
	launchChromeProcessFunc    = startDetachedChromeProcess
	profileWakeTimeout         = 20 * time.Second
	profileWakeFallbackDelay   = 5 * time.Second
	profileWakePollInterval    = 250 * time.Millisecond
	profileWakeMu              sync.Mutex
	profileWakeLastAt          = map[string]time.Time{}
	allowAutoWakeOnMockForTest bool
)

type profileScopedExtCaller struct {
	base      accountExtBridge
	profileID string
}

func (p *profileScopedExtCaller) Status() extbridge.Status {
	if p == nil || p.base == nil {
		return extbridge.Status{}
	}
	return p.base.Status()
}

func (p *profileScopedExtCaller) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if p == nil || p.base == nil {
		return nil, &extbridge.RPCError{Code: "EXT_BRIDGE_UNAVAILABLE", Message: "extension bridge not started"}
	}
	return callExtWithProfile(ctx, p.base, p.profileID, method, params)
}

func (s *Server) wrapExtForProfile(br accountExtBridge, profileID string) accountExtBridge {
	pid := strings.TrimSpace(profileID)
	if br == nil || pid == "" {
		return br
	}
	if strings.EqualFold(pid, "default") {
		pid = "default"
	}
	if existing, ok := br.(*profileScopedExtCaller); ok {
		if existing.profileID == pid {
			return existing
		}
		return &profileScopedExtCaller{base: existing.base, profileID: pid}
	}
	return &profileScopedExtCaller{base: br, profileID: pid}
}

func (s *Server) resolveProfileIDForSlot(slot string) string {
	slot = strings.TrimSpace(slot)
	if s == nil || slot == "" {
		return ""
	}
	pool := s.resolveAccountPool()
	if pool != nil {
		if bound, ok := pool.AccountForSlot(slot); ok {
			return nonEmptyStr(bound.ProfileID, "default")
		}
	}
	if s.direct != nil {
		if wgDB := s.direct.WebLLMDB(); wgDB != nil {
			if rec, ok := wgDB.Get(slot); ok && rec != nil && strings.TrimSpace(rec.AccountID) != "" && pool != nil {
				if acct, ok := pool.Get(rec.AccountID); ok {
					return nonEmptyStr(acct.ProfileID, "default")
				}
			}
		}
		if room, actor, ok := strings.Cut(slot, ":"); ok && room != "" && actor != "" {
			if pid := s.resolveProfileIDForSession(room, actor, ""); pid != "" {
				return pid
			}
		}
	}
	return ""
}

func (s *Server) resolveProfileIDForSession(room, actor, slot string) string {
	if s == nil {
		return ""
	}
	pool := s.resolveAccountPool()
	if slot = strings.TrimSpace(slot); slot != "" && pool != nil {
		if bound, ok := pool.AccountForSlot(slot); ok {
			return nonEmptyStr(bound.ProfileID, "default")
		}
	}
	if s.direct != nil && pool != nil {
		if wgDB := s.direct.WebLLMDB(); wgDB != nil {
			if rec, ok := wgDB.Get(state.DirectKey(room, actor)); ok && rec != nil && strings.TrimSpace(rec.AccountID) != "" {
				if acct, ok := pool.Get(rec.AccountID); ok {
					return nonEmptyStr(acct.ProfileID, "default")
				}
			}
		}
	}
	return ""
}

func callExtWithProfile(ctx context.Context, br accountExtBridge, profileID, method string, params any) (json.RawMessage, error) {
	if br == nil {
		return nil, &extbridge.RPCError{Code: "EXT_BRIDGE_UNAVAILABLE", Message: "extension bridge not started"}
	}
	pid := strings.TrimSpace(profileID)
	if pid == "" {
		return br.Call(ctx, method, params)
	}
	if strings.EqualFold(pid, "default") {
		pid = "default"
	}
	if realBridge, ok := br.(*extbridge.Bridge); ok {
		return realBridge.CallProfile(ctx, pid, method, params)
	}
	// Fake/mock bridges in unit tests: keep bare Call for "default" so legacy mocks stay compatible,
	// and inject profileId for non-default profiles.
	if pid == "default" {
		return br.Call(ctx, method, params)
	}
	if m, ok := params.(map[string]any); ok {
		cloned := make(map[string]any, len(m)+1)
		for k, v := range m {
			cloned[k] = v
		}
		cloned["profileId"] = pid
		return br.Call(ctx, method, cloned)
	}
	return br.Call(ctx, method, params)
}

func (s *Server) chromeProfilesRootDir() string {
	return filepath.Join(s.resolveActiveDataDir(), "chrome-profiles")
}

func validateChromeProfileID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("INVALID_PROFILE_ID: profileId is required")
	}
	if strings.EqualFold(id, "default") {
		return "", fmt.Errorf("INVALID_PROFILE_ID: %q is reserved for the default browser profile; choose a name like pro-1 or pro-2", id)
	}
	if !validChromeProfileIDRe.MatchString(id) {
		return "", fmt.Errorf("INVALID_PROFILE_ID: %q must be 2-48 ASCII letters, digits, '-' or '_'", id)
	}
	return id, nil
}

func findLocalChromeExe() (string, error) {
	if envPath := strings.TrimSpace(os.Getenv("WLA_CHROME_EXE")); envPath != "" {
		if info, err := os.Stat(envPath); err == nil && !info.IsDir() {
			return envPath, nil
		}
	}
	if runtime.GOOS == "windows" {
		var candidates []string
		for _, base := range []string{
			os.Getenv("ProgramFiles"),
			os.Getenv("ProgramFiles(x86)"),
			os.Getenv("LOCALAPPDATA"),
		} {
			base = strings.TrimSpace(base)
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(base, `Chromium\Application\chrome.exe`),
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			)
		}
		for _, c := range candidates {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				return c, nil
			}
		}
	}
	for _, bin := range []string{"chrome.exe", "google-chrome", "chromium", "msedge.exe"} {
		if lp, err := exec.LookPath(bin); err == nil {
			return lp, nil
		}
	}
	return "", fmt.Errorf("CHROME_NOT_FOUND: Chrome/Chromium executable not found; set WLA_CHROME_EXE to override")
}

func defaultLocalChromeUserDataDir() string {
	if envDir := strings.TrimSpace(os.Getenv("WLA_CHROME_USER_DATA_DIR")); envDir != "" {
		return envDir
	}
	if runtime.GOOS == "windows" {
		if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
			return filepath.Join(localApp, "Google", "Chrome", "User Data")
		}
	}
	return ""
}

func chromeProfileIDFromDir(dirName string) string {
	raw := strings.ToLower(strings.TrimSpace(dirName))
	var b strings.Builder
	b.WriteString("chrome-")
	prevDash := true
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = strings.TrimRight(out[:48], "-")
	}
	if !validChromeProfileIDRe.MatchString(out) {
		return "chrome-profile"
	}
	return out
}

func validateChromeProfileDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", fmt.Errorf("INVALID_CHROME_PROFILE_DIR: chromeProfileDir is required")
	}
	if strings.ContainsAny(dir, `/\:*?"<>|`+"\x00") || dir == "." || dir == ".." || strings.Contains(dir, "..") {
		return "", fmt.Errorf("INVALID_CHROME_PROFILE_DIR: %q contains disallowed path characters", dir)
	}
	if strings.EqualFold(dir, "Guest Profile") || strings.EqualFold(dir, "System Profile") {
		return "", fmt.Errorf("INVALID_CHROME_PROFILE_DIR: %q is a reserved Chrome system profile", dir)
	}
	userDataDir := strings.TrimSpace(localChromeUserDataDirFunc())
	if userDataDir == "" {
		return "", fmt.Errorf("CHROME_USER_DATA_NOT_FOUND: local Chrome User Data directory not found")
	}
	full := filepath.Join(userDataDir, dir)
	info, err := os.Stat(full)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("CHROME_PROFILE_NOT_FOUND: Chrome profile %q does not exist", dir)
	}
	return dir, nil
}

func pathsEqualForOS(a, b string) bool {
	ca := filepath.Clean(strings.TrimSpace(a))
	cb := filepath.Clean(strings.TrimSpace(b))
	if ca == "" || cb == "" || ca == "." || cb == "." {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// detectInstalledWLAExtension performs a strictly read-only check of Chrome's
// Secure Preferences / Preferences extension registry (extensions.settings)
// to see whether this profile already has the local WebNeon unpacked
// extension enabled. Never reads cookies, tokens, or SQLite databases.
func detectInstalledWLAExtension(profileFullPath string, preferredIDs map[string]bool, extDirs []string) (string, bool) {
	if len(preferredIDs) == 0 && len(extDirs) == 0 {
		return "", false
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
	for _, filename := range []string{"Secure Preferences", "Preferences"} {
		raw, err := os.ReadFile(filepath.Join(profileFullPath, filename))
		if err != nil || len(raw) == 0 {
			continue
		}
		var doc prefDoc
		if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Extensions.Settings) == 0 {
			continue
		}
		for eid, entry := range doc.Extensions.Settings {
			normID := strings.ToLower(strings.TrimSpace(eid))
			if normID == "" {
				continue
			}
			// Skip disabled extensions (state == 0 or non-empty disable_reasons).
			if entry.State != nil && *entry.State == 0 {
				continue
			}
			if len(entry.DisableReasons) > 0 {
				continue
			}
			matched := preferredIDs[normID]
			if !matched && strings.TrimSpace(entry.Path) != "" {
				for _, dir := range extDirs {
					if pathsEqualForOS(entry.Path, dir) {
						matched = true
						break
					}
				}
			}
			if matched {
				return normID, true
			}
		}
	}
	return "", false
}

// discoverLocalChromeProfiles performs a strictly read-only inspection of Chrome's
// Local State JSON (profile.info_cache) and profile extension metadata to list existing
// Chrome profiles. It NEVER reads cookies, credentials, SQLite databases, or writes to
// Chrome's User Data dir.
func discoverLocalChromeProfiles(maskEmails bool) []protocol.ChromeProfileInfo {
	userDataDir := strings.TrimSpace(localChromeUserDataDirFunc())
	if userDataDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(userDataDir, "Local State"))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var doc struct {
		Profile struct {
			InfoCache map[string]struct {
				Name        string `json:"name"`
				GaiaName    string `json:"gaia_name"`
				UserName    string `json:"user_name"`
				IsEphemeral bool   `json:"is_ephemeral"`
			} `json:"info_cache"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Profile.InfoCache) == 0 {
		return nil
	}
	prefIDList, extDirs := preferredLocalExtensionIDsAndDirs()
	preferredIDs := make(map[string]bool, len(prefIDList))
	for _, id := range prefIDList {
		preferredIDs[strings.ToLower(strings.TrimSpace(id))] = true
	}

	out := make([]protocol.ChromeProfileInfo, 0, len(doc.Profile.InfoCache))
	for dirName, meta := range doc.Profile.InfoCache {
		if meta.IsEphemeral {
			continue
		}
		cleanDir := strings.TrimSpace(dirName)
		if cleanDir == "" || strings.ContainsAny(cleanDir, `/\`+"\x00") || cleanDir == "." || cleanDir == ".." {
			continue
		}
		if strings.EqualFold(cleanDir, "Guest Profile") || strings.EqualFold(cleanDir, "System Profile") {
			continue
		}
		fullDir := filepath.Join(userDataDir, cleanDir)
		st, statErr := os.Stat(fullDir)
		if statErr != nil || !st.IsDir() {
			continue
		}
		label := strings.TrimSpace(meta.Name)
		if label == "" {
			label = strings.TrimSpace(meta.GaiaName)
		}
		if label == "" {
			label = cleanDir
		}
		emailHint := strings.TrimSpace(meta.UserName)
		if maskEmails && emailHint != "" {
			emailHint = protocol.MaskEmail(emailHint)
		}
		installedExtID, extInstalled := detectInstalledWLAExtension(fullDir, preferredIDs, extDirs)
		out = append(out, protocol.ChromeProfileInfo{
			ProfileID:            chromeProfileIDFromDir(cleanDir),
			Source:               "chrome",
			Label:                label,
			EmailHint:            emailHint,
			ChromeProfileDir:     cleanDir,
			Isolated:             false,
			Connected:            false,
			ExtensionInstalled:   extInstalled,
			InstalledExtensionID: installedExtID,
		})
	}
	return out
}

func chromeProfileDirSortKey(dirName string) (group int, num int, text string) {
	if strings.EqualFold(dirName, "Default") {
		return 0, 0, "default"
	}
	if strings.HasPrefix(dirName, "Profile ") {
		if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(dirName, "Profile "))); err == nil {
			return 1, n, strings.ToLower(dirName)
		}
	}
	return 2, 0, strings.ToLower(dirName)
}

func profileSourceRank(src string) int {
	switch src {
	case "chrome":
		return 0
	case "isolated":
		return 1
	default:
		return 2
	}
}

func (s *Server) collectChromeProfiles() []protocol.ChromeProfileInfo {
	byID := make(map[string]*protocol.ChromeProfileInfo)
	maskEmails := false
	if pool := s.resolveAccountPool(); pool != nil {
		maskEmails = pool.Policy().MaskEmails
	}

	// 1. Read-only discovery of user's existing Chrome profiles (from Chrome Local State).
	for _, cp := range discoverLocalChromeProfiles(maskEmails) {
		item := cp
		byID[item.ProfileID] = &item
	}

	// 2. Scan isolated profile directories created by WLA under <DataDir>/chrome-profiles/.
	rootDir := s.chromeProfilesRootDir()
	if entries, err := os.ReadDir(rootDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			id := strings.TrimSpace(e.Name())
			if !validChromeProfileIDRe.MatchString(id) {
				continue
			}
			// Never shadow a real local Chrome profile (e.g. "Profile 16" -> "chrome-profile-16")
			// that already exists in Chrome's Local State with an empty/stale isolated directory.
			if existing, ok := byID[id]; ok && existing.Source == "chrome" {
				continue
			}
			byID[id] = &protocol.ChromeProfileInfo{
				ProfileID:  id,
				Source:     "isolated",
				ProfileDir: filepath.Join(rootDir, id),
				Isolated:   true,
				Connected:  false,
			}
		}
	}

	// 3. Merge live connected Chrome extension profiles from extbridge.
	if br := s.resolveAccountExtBridge(); br != nil {
		st := br.Status()
		for _, cp := range st.Profiles {
			pid := strings.TrimSpace(cp.ProfileID)
			if pid == "" {
				pid = "default"
			}
			item, ok := byID[pid]
			if !ok {
				item = &protocol.ChromeProfileInfo{
					ProfileID: pid,
					Source:    "connected",
					Isolated:  false,
				}
				byID[pid] = item
			}
			item.Connected = true
			item.ExtensionInstalled = true
			item.Primary = cp.Primary
			item.Label = nonEmptyStr(cp.ProfileLabel, item.Label)
			item.ExtensionID = cp.ExtensionID
			item.Version = cp.Version
			item.BuildID = cp.BuildID
			item.BuildVerified = cp.BuildVerified
			item.AdapterVersion = cp.AdapterVersion
			item.BrowserVersion = cp.BrowserVersion
			item.ConnectedAt = cp.ConnectedAt
			item.LastSeenAt = cp.LastSeenAt
		}
	}

	// 4. Count registered accounts per profile.
	if pool := s.resolveAccountPool(); pool != nil {
		for _, acct := range pool.List() {
			pid := strings.TrimSpace(acct.ProfileID)
			if pid == "" {
				pid = "default"
			}
			if item, ok := byID[pid]; ok {
				item.AccountCount++
			}
		}
	}

	out := make([]protocol.ChromeProfileInfo, 0, len(byID))
	for _, item := range byID {
		out = append(out, *item)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := profileSourceRank(out[i].Source), profileSourceRank(out[j].Source)
		if ri != rj {
			return ri < rj
		}
		if out[i].Connected != out[j].Connected {
			return out[i].Connected
		}
		if out[i].Source == "chrome" && out[j].Source == "chrome" {
			readyI := out[i].ExtensionInstalled || out[i].AccountCount > 0
			readyJ := out[j].ExtensionInstalled || out[j].AccountCount > 0
			if readyI != readyJ {
				return readyI
			}
			gi, ni, ti := chromeProfileDirSortKey(out[i].ChromeProfileDir)
			gj, nj, tj := chromeProfileDirSortKey(out[j].ChromeProfileDir)
			if gi != gj {
				return gi < gj
			}
			if ni != nj {
				return ni < nj
			}
			return ti < tj
		}
		return out[i].ProfileID < out[j].ProfileID
	})
	return out
}

func (s *Server) handleAccountPoolProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "GET required")
		return
	}
	writeOK(w, map[string]any{
		"profilesRoot": s.chromeProfilesRootDir(),
		"extensionDir": strings.TrimSpace(resolveExtensionDirFunc()),
		"profiles":     s.collectChromeProfiles(),
	})
}

func buildProfileLaunchURL(rawURL, profileID string) string {
	targetURL := strings.TrimSpace(rawURL)
	if targetURL == "" {
		return "https://gemini.google.com/app?wla_profile=" + url.QueryEscape(profileID)
	}
	if u, uErr := url.Parse(targetURL); uErr == nil && strings.EqualFold(u.Hostname(), "gemini.google.com") {
		q := u.Query()
		q.Set("wla_profile", profileID)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return targetURL
}

func isProfileConnected(br accountExtBridge, profileID string) bool {
	if br == nil {
		return false
	}
	st := br.Status()
	pid := strings.TrimSpace(profileID)
	if pid == "" || strings.EqualFold(pid, "default") {
		if len(st.Profiles) == 0 {
			return st.Connected
		}
		pid = "default"
	}
	for _, cp := range st.Profiles {
		if strings.EqualFold(strings.TrimSpace(cp.ProfileID), pid) {
			return true
		}
	}
	return false
}

func (s *Server) findWakeableChromeProfile(profileID string) *protocol.ChromeProfileInfo {
	pid := strings.TrimSpace(profileID)
	if pid == "" || strings.EqualFold(pid, "default") {
		return nil
	}
	for _, cp := range s.collectChromeProfiles() {
		if strings.EqualFold(cp.ProfileID, pid) && (cp.ExtensionInstalled || cp.Isolated || cp.AccountCount > 0) {
			copied := cp
			return &copied
		}
	}
	return nil
}

func isHealthyWakeableProAccount(a protocol.WebLLMAccount) bool {
	if !a.Enabled || a.BindingError != "" || a.IntroPage || a.VerificationRequired || a.AuthUser < 0 || a.AuthUser > protocol.MaxAuthUserSlot {
		return false
	}
	switch a.Status {
	case protocol.AccountStatusCooldown, protocol.AccountStatusExhausted, protocol.AccountStatusNeedsLogin, protocol.AccountStatusDisabled:
		return false
	}
	return a.IsNeon && protocol.IsPaidAccountPlan(a.Plan)
}

func (s *Server) wakeableOfflineProAccounts() []protocol.WebLLMAccount {
	pool := s.resolveAccountPool()
	if pool == nil {
		return nil
	}
	br := s.resolveAccountExtBridge()
	profiles := s.collectChromeProfiles()
	wakeable := make(map[string]bool, len(profiles))
	for _, cp := range profiles {
		if cp.ExtensionInstalled || cp.Isolated || cp.AccountCount > 0 {
			wakeable[strings.ToLower(strings.TrimSpace(cp.ProfileID))] = true
		}
	}
	var out []protocol.WebLLMAccount
	for _, a := range pool.List() {
		if !isHealthyWakeableProAccount(a) {
			continue
		}
		pid := strings.TrimSpace(a.ProfileID)
		if pid == "" || strings.EqualFold(pid, "default") {
			continue
		}
		if isProfileConnected(br, pid) {
			continue
		}
		if !wakeable[strings.ToLower(pid)] {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := protocol.AccountPlanRank(out[i].Plan), protocol.AccountPlanRank(out[j].Plan)
		if ri != rj {
			return ri > rj
		}
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func buildSilentWakeChromeArgs(target *protocol.ChromeProfileInfo, minimizedFallback bool) []string {
	if target == nil {
		return nil
	}
	extDir := strings.TrimSpace(resolveExtensionDirFunc())
	if target.Source == "chrome" && target.ChromeProfileDir != "" {
		if minimizedFallback {
			return []string{"--profile-directory=" + target.ChromeProfileDir, "about:blank"}
		}
		return []string{"--profile-directory=" + target.ChromeProfileDir, "--no-startup-window"}
	}
	if target.Isolated && target.ProfileDir != "" {
		args := []string{"--user-data-dir=" + target.ProfileDir, "--no-first-run", "--no-default-browser-check"}
		if extDir != "" {
			if st, sErr := os.Stat(filepath.Join(extDir, "manifest.json")); sErr == nil && !st.IsDir() {
				args = append(args, "--load-extension="+extDir)
			}
		}
		if minimizedFallback {
			return append(args, "about:blank")
		}
		return append(args, "--no-startup-window")
	}
	return nil
}

// ensureProfileConnected silently wakes an offline Chrome profile without stealing focus
// and waits for its MV3 extension to connect back to the local bridge.
func (s *Server) ensureProfileConnected(ctx context.Context, profileID string) bool {
	br := s.resolveAccountExtBridge()
	if br == nil {
		return false
	}
	pid := strings.TrimSpace(profileID)
	if isProfileConnected(br, pid) {
		return true
	}
	_, isReal := br.(*extbridge.Bridge)
	if !isReal && !allowAutoWakeOnMockForTest {
		return false
	}
	if pid == "" {
		if pool := s.resolveAccountPool(); pool != nil {
			if activeID := strings.TrimSpace(pool.Policy().ActiveAccountID); activeID != "" {
				if acct, ok := pool.Get(activeID); ok && strings.TrimSpace(acct.ProfileID) != "" {
					pid = strings.TrimSpace(acct.ProfileID)
				}
			}
		}
	}
	if pid == "" || strings.EqualFold(pid, "default") {
		return isProfileConnected(br, pid)
	}
	if isProfileConnected(br, pid) {
		return true
	}

	target := s.findWakeableChromeProfile(pid)
	if target == nil {
		return false
	}

	chromeExe, err := findLocalChromeExe()
	if err != nil {
		return false
	}

	needLaunch := false
	now := time.Now()
	profileWakeMu.Lock()
	if last, ok := profileWakeLastAt[pid]; !ok || now.Sub(last) > 10*time.Second {
		profileWakeLastAt[pid] = now
		needLaunch = true
	}
	profileWakeMu.Unlock()

	if needLaunch {
		args := buildSilentWakeChromeArgs(target, false)
		if len(args) > 0 {
			if _, launchErr := launchChromeProcessFunc(chromeExe, args); launchErr != nil {
				return false
			}
		}
	}

	deadline := time.Now().Add(profileWakeTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		deadline = ctxDeadline
	}
	fallbackAttempted := !needLaunch || !isReal
	fallbackAt := time.Now().Add(profileWakeFallbackDelay)
	for time.Now().Before(deadline) {
		if isProfileConnected(br, pid) {
			return true
		}
		if !fallbackAttempted && time.Now().After(fallbackAt) {
			fallbackAttempted = true
			if fallbackArgs := buildSilentWakeChromeArgs(target, true); len(fallbackArgs) > 0 {
				_, _ = launchChromeProcessFunc(chromeExe, fallbackArgs)
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(profileWakePollInterval):
		}
	}
	return isProfileConnected(br, pid)
}

func (s *Server) handleAccountPoolWake(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountWakeRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	br := s.resolveAccountExtBridge()
	if br == nil {
		writeErr(w, http.StatusServiceUnavailable, "EXT_BRIDGE_UNAVAILABLE", "extension bridge is unavailable")
		return
	}
	timeout := profileWakeTimeout
	if req.TimeoutSec > 0 {
		timeout = time.Duration(min(req.TimeoutSec, 120)) * time.Second
	}
	pool := s.resolveAccountPool()
	type wakeTarget struct {
		accountID string
		profileID string
	}
	var targets []wakeTarget
	seenProfile := make(map[string]bool)
	addTarget := func(acctID, profID string) {
		pid := strings.TrimSpace(profID)
		if pid == "" {
			pid = "default"
		}
		key := strings.ToLower(pid)
		if seenProfile[key] {
			return
		}
		seenProfile[key] = true
		targets = append(targets, wakeTarget{accountID: acctID, profileID: pid})
	}

	switch {
	case req.AllPro:
		for _, a := range pool.List() {
			if !isHealthyWakeableProAccount(a) {
				continue
			}
			addTarget(a.ID, a.ProfileID)
		}
	case strings.TrimSpace(req.AccountID) != "":
		acct, ok := pool.Get(strings.TrimSpace(req.AccountID))
		if !ok {
			// Also allow callers passing a profile ID as positional arg in CLI.
			if cp := s.findWakeableChromeProfile(req.AccountID); cp != nil {
				addTarget("", cp.ProfileID)
			} else {
				writeErr(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", fmt.Sprintf("account or profile %q not found", req.AccountID))
				return
			}
		} else {
			if pool.Policy().SkipFree && protocol.NormalizeAccountPlan(acct.Plan) == protocol.AccountPlanFree {
				writeErr(w, http.StatusConflict, "NO_PAID_ACCOUNT", fmt.Sprintf("account %q is on the Free plan and skipped by policy", acct.ID))
				return
			}
			addTarget(acct.ID, acct.ProfileID)
		}
	case strings.TrimSpace(req.ProfileID) != "":
		addTarget("", strings.TrimSpace(req.ProfileID))
	default:
		writeErr(w, http.StatusBadRequest, "INVALID_ARGS", "accountId, profileId, or allPro=true is required")
		return
	}

	results := make([]protocol.AccountWakeResult, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		if isProfileConnected(br, tgt.profileID) {
			results[i] = protocol.AccountWakeResult{
				AccountID:     tgt.accountID,
				ProfileID:     tgt.profileID,
				AlreadyOnline: true,
				Connected:     true,
			}
			continue
		}
		if strings.EqualFold(tgt.profileID, "default") {
			results[i] = protocol.AccountWakeResult{
				AccountID: tgt.accountID,
				ProfileID: tgt.profileID,
				Connected: false,
				Error:     "EXT_PROFILE_NOT_CONNECTED: default profile cannot be auto-woken without a Chrome profile directory",
			}
			continue
		}
		if s.findWakeableChromeProfile(tgt.profileID) == nil {
			results[i] = protocol.AccountWakeResult{
				AccountID: tgt.accountID,
				ProfileID: tgt.profileID,
				Connected: false,
				Error:     "CHROME_PROFILE_NOT_FOUND: profile directory or extension metadata not found",
			}
			continue
		}
		wg.Add(1)
		go func(idx int, t wakeTarget) {
			defer wg.Done()
			wakeCtx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			ok := s.ensureProfileConnected(wakeCtx, t.profileID)
			res := protocol.AccountWakeResult{
				AccountID: t.accountID,
				ProfileID: t.profileID,
				Woken:     true,
				Connected: ok,
			}
			if !ok {
				res.Error = fmt.Sprintf("EXT_PROFILE_NOT_CONNECTED: profile %q did not connect within %s", t.profileID, timeout)
			}
			results[idx] = res
		}(i, tgt)
	}
	wg.Wait()

	snap := s.accountPoolSnapshot()
	writeOK(w, protocol.AccountWakeResponse{
		Results:            results,
		OnlineCapacity:     snap.Stats.OnlineCapacity,
		TotalProCapacity:   snap.Stats.TotalProCapacity,
		OfflineWakeablePro: snap.Stats.OfflineWakeablePro,
		Snapshot:           snap,
	})
}

func (s *Server) handleAccountPoolLaunchProfile(w http.ResponseWriter, r *http.Request) {
	var req protocol.AccountLaunchProfileRequest
	if !readPost(w, r, &req, 32<<10) {
		return
	}
	chromeExe, err := findLocalChromeExe()
	if err != nil {
		writeErr(w, http.StatusNotFound, "CHROME_NOT_FOUND", err.Error())
		return
	}
	extDir := strings.TrimSpace(resolveExtensionDirFunc())

	// Mode A: Open user's existing Chrome profile (--profile-directory=<dir>) with ?wla_profile=<id>.
	if rawChromeDir := strings.TrimSpace(req.ChromeProfileDir); rawChromeDir != "" {
		chromeDir, dirErr := validateChromeProfileDir(rawChromeDir)
		if dirErr != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_CHROME_PROFILE_DIR", dirErr.Error())
			return
		}
		profileID := strings.TrimSpace(req.ProfileID)
		if profileID == "" {
			profileID = chromeProfileIDFromDir(chromeDir)
		} else {
			var idErr error
			profileID, idErr = validateChromeProfileID(profileID)
			if idErr != nil {
				writeErr(w, http.StatusBadRequest, "INVALID_PROFILE_ID", idErr.Error())
				return
			}
		}
		targetURL := buildProfileLaunchURL(req.URL, profileID)
		var args []string
		if req.Background {
			args = []string{
				"--profile-directory=" + chromeDir,
				"--no-startup-window",
			}
			targetURL = ""
		} else {
			args = []string{
				"--profile-directory=" + chromeDir,
				targetURL,
			}
		}
		pid, launchErr := launchChromeProcessFunc(chromeExe, args)
		if launchErr != nil {
			writeErr(w, http.StatusInternalServerError, "CHROME_LAUNCH_FAILED", launchErr.Error())
			return
		}
		writeOK(w, protocol.AccountLaunchProfileResponse{
			ProfileID:        profileID,
			Mode:             "chrome-existing",
			ChromeProfileDir: chromeDir,
			ExtensionDir:     extDir,
			ChromeExe:        chromeExe,
			URL:              targetURL,
			PID:              pid,
			Launched:         true,
		})
		return
	}

	// Mode B: Launch a WLA-managed clean isolated Chrome profile (--user-data-dir=<DataDir>/chrome-profiles/<id>).
	profileID, err := validateChromeProfileID(req.ProfileID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_PROFILE_ID", err.Error())
		return
	}

	rootDir := s.chromeProfilesRootDir()
	profileDir := filepath.Join(rootDir, profileID)
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "PROFILE_DIR_FAILED", err.Error())
		return
	}

	targetURL := buildProfileLaunchURL(req.URL, profileID)
	args := []string{
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
	}
	if extDir != "" {
		if st, sErr := os.Stat(filepath.Join(extDir, "manifest.json")); sErr == nil && !st.IsDir() {
			args = append(args, "--load-extension="+extDir)
		}
	}
	if req.Background {
		args = append(args, "--no-startup-window")
		targetURL = ""
	} else {
		args = append(args, targetURL)
	}

	pid, launchErr := launchChromeProcessFunc(chromeExe, args)
	if launchErr != nil {
		writeErr(w, http.StatusInternalServerError, "CHROME_LAUNCH_FAILED", launchErr.Error())
		return
	}

	writeOK(w, protocol.AccountLaunchProfileResponse{
		ProfileID:    profileID,
		Mode:         "isolated",
		ProfileDir:   profileDir,
		ExtensionDir: extDir,
		ChromeExe:    chromeExe,
		URL:          targetURL,
		PID:          pid,
		Launched:     true,
	})
}
