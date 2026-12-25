package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
)

var cliEmailPattern = regexp.MustCompile(`[\pL\pN._%+'*-]+@[\pL\pN_-]+(?:\.[\pL\pN_-]+)*`)

func maskEmailCLI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || strings.HasSuffix(s[:at], "***") || s[:at] == "*" {
		return s
	}
	local := []rune(s[:at])
	domain := s[at+1:]
	if len(local) <= 2 {
		return string(local[:1]) + "***@" + domain
	}
	return string(local[:2]) + "***@" + domain
}

func maskAccountText(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	return cliEmailPattern.ReplaceAllStringFunc(s, maskEmailCLI)
}

func maskAccountFields(value any) any {
	switch v := value.(type) {
	case string:
		return maskAccountText(v)
	case []any:
		for i, item := range v {
			v[i] = maskAccountFields(item)
		}
	case map[string]any:
		// Default labels can contain just the local part followed by the slot.
		email, _ := v["email"].(string)
		if email == "" {
			email, _ = v["emailHint"].(string)
		}
		label, _ := v["label"].(string)
		local, _, found := strings.Cut(email, "@")
		name, _, _ := strings.Cut(label, " (")
		if found && local != "" && (name == local || strings.HasSuffix(name, "] "+local)) {
			masked, _, _ := strings.Cut(maskEmailCLI(email), "@")
			v["label"] = strings.TrimSuffix(name, local) + masked + label[len(name):]
		}
		for key, item := range v {
			v[key] = maskAccountFields(item)
		}
	}
	return value
}

// Sanitize only responses, before either human formatting or JSON output.
func doAccountJSON(cli *ipc.Client, showEmails bool, method, path string, body, out any) error {
	if showEmails {
		return cli.DoJSON(method, path, body, out)
	}
	var raw json.RawMessage
	obj, isMap := out.(*map[string]any)
	target := out
	if !isMap {
		target = &raw
	}
	if err := cli.DoJSON(method, path, body, target); err != nil {
		if e, ok := err.(*ipc.HTTPError); ok {
			e.Code = maskAccountText(e.Code)
			e.Message = maskAccountText(e.Message)
		}
		return err
	}
	if isMap {
		maskAccountFields(*obj)
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	return decodeMaskedAccountJSON(raw, out)
}

func decodeMaskedAccountJSON(raw []byte, out any) error {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return err
	}
	clean, err := json.Marshal(maskAccountFields(value))
	if err != nil {
		return err
	}
	return json.Unmarshal(clean, out)
}

func decodeAccountBackup(raw []byte) (protocol.AccountPoolImportRequest, error) {
	var req protocol.AccountPoolImportRequest
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		OK            bool            `json:"ok"`
		Data          json.RawMessage `json:"data"`
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return req, fmt.Errorf("INVALID_INPUT: account backup: %w", err)
	}
	if envelope.SchemaVersion != "" || envelope.Data != nil {
		if envelope.SchemaVersion != "v1" || !envelope.OK {
			return req, fmt.Errorf("INVALID_INPUT: expected a successful v1 account export")
		}
		raw = envelope.Data
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.Accounts == nil {
		return req, fmt.Errorf("INVALID_INPUT: account backup requires an accounts array")
	}
	for _, a := range req.Accounts {
		if strings.Contains(a.Email, "***@") || strings.HasPrefix(a.Email, "*@") {
			return req, fmt.Errorf("INVALID_INPUT: masked accounts cannot be imported; use accounts export --show-emails for a restorable backup")
		}
	}
	return req, nil
}

func cmdAccounts(opts globalOpts, args []string) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	fs := newFlagSet("accounts " + sub)
	showEmails := fs.Bool("show-emails", false, "show full email addresses, including in exported accounts")
	var scanTimeout *int
	doJSON := func(method, path string, body, out any) error {
		// Parse help and validate inputs before opening a connection.
		cli, err := opts.client()
		if err != nil {
			return err
		}
		if scanTimeout != nil {
			cli.SetTimeout(time.Duration(*scanTimeout) * time.Second)
		}
		return doAccountJSON(cli, *showEmails, method, path, body, out)
	}
	switch sub {
	case "switch", "delete", "rm", "export", "import", "bind", "release":
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		rest = fs.Args()
	}

	switch sub {
	case "list", "ls":
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var snap protocol.AccountPoolSnapshot
		if err := doJSON(http.MethodGet, "/api/accounts/webllm", nil, &snap); err != nil {
			return err
		}
		printResult(opts, snap, func() {
			fmt.Printf("Accounts: %d (healthy=%d, selected=%s, strategy=%s, skipFree=%v, maxPerAccount=%d, onlineCapacity=%d, totalProCapacity=%d, offlinePro=%d, ext=%v, profiles=%d)\n",
				snap.Stats.Total, snap.Stats.Healthy, snap.Policy.ActiveAccountID, snap.Policy.Strategy, snap.Policy.SkipFree,
				snap.Policy.MaxConcurrentPerAccount, snap.Stats.OnlineCapacity, snap.Stats.TotalProCapacity, snap.Stats.OfflineWakeablePro,
				snap.ExtConnected, len(snap.Profiles))
			for _, a := range snap.Accounts {
				star := " "
				if a.Status == protocol.AccountStatusActive {
					star = "*"
				}
				prof := a.ProfileID
				if prof == "" {
					prof = "default"
				}
				fmt.Printf(" %s %-18s  prof=%-10s  u/%-2d  plan=%-7s  neon=%-5v  status=%-11s  slots=%d/%d  %s\n",
					star, a.ID, prof, a.AuthUser, a.Plan, a.IsNeon, a.Status, len(a.ActiveWorkers), a.VerifiedConcurrency, a.Email)
				for _, p := range a.Progress {
					fmt.Printf("    %s turn=%d phase=%s queued=%dms updated=%s %s\n", p.JobID, p.Turn, p.Phase, p.QueueMs, p.UpdatedAt, p.CauseCode)
				}
			}
		})
		return nil

	case "scan":
		profile := fs.String("profile", "", "target Chrome profile ID (empty = scan all connected profiles)")
		maxSlot := fs.Int("max-slot", 8, "maximum /u/N slot index to scan")
		noImport := fs.Bool("no-import", false, "discover without importing into pool")
		scanTimeout = fs.Int("timeout", 180, "timeout in seconds")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		doImport := !*noImport
		var res protocol.AccountScanResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/scan", protocol.AccountScanRequest{
			ProfileID: strings.TrimSpace(*profile),
			MaxSlot:   *maxSlot,
			Import:    &doImport,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Scanned %d slot(s): discovered=%d, added=%d, updated=%d\n",
				res.ScannedCount, len(res.Discovered), res.Added, res.Updated)
			for _, d := range res.Discovered {
				prof := d.ProfileID
				if prof == "" {
					prof = "default"
				}
				fmt.Printf("  prof=%-10s  u/%-2d  signedIn=%-5v  plan=%-7s  neon=%-5v  %s\n", prof, d.AuthUser, d.SignedIn, d.Plan, d.IsNeon, d.Email)
				if d.Error != "" {
					fmt.Printf("    error=%s\n", d.Error)
				}
			}
		})
		return nil

	case "probe":
		all := fs.Bool("all", false, "probe all accounts")
		authUser := fs.Int("auth-user", -1, "probe specific /u/N slot")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		req := protocol.AccountProbeRequest{All: *all}
		if *authUser >= 0 {
			u := *authUser
			req.AuthUser = &u
		} else if fs.NArg() > 0 {
			req.AccountID = fs.Arg(0)
		}
		var res protocol.AccountProbeResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/probe", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			for _, r := range res.Results {
				fmt.Printf("u/%-2d  signedIn=%-5v  plan=%-7s  neon=%-5v  quotaExhausted=%-5v  %s\n",
					r.AuthUser, r.SignedIn, r.Plan, r.IsNeon, r.QuotaExhausted, r.Email)
				if r.Error != "" {
					fmt.Printf("    error=%s\n", r.Error)
				}
			}
		})
		return nil

	case "active":
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var snap protocol.AccountPoolSnapshot
		if err := doJSON(http.MethodGet, "/api/accounts/webllm", nil, &snap); err != nil {
			return err
		}
		var active *protocol.WebLLMAccount
		for i := range snap.Accounts {
			if snap.Accounts[i].ID == snap.Policy.ActiveAccountID {
				active = &snap.Accounts[i]
				break
			}
		}
		printResult(opts, map[string]any{"activeAccountId": snap.Policy.ActiveAccountID, "account": active}, func() {
			if active == nil {
				fmt.Println("No active account selected.")
				return
			}
			fmt.Printf("Selected: %s (u/%d, plan=%s, status=%s, %s)\n", active.ID, active.AuthUser, active.Plan, active.Status, active.Email)
		})
		return nil

	case "switch":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla accounts switch <account-id>")
		}
		var res protocol.AccountSwitchResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/switch", protocol.AccountSwitchRequest{AccountID: rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Selected account %s (u/%d, status=%s)\n", res.Account.ID, res.Account.AuthUser, res.Account.Status)
		})
		return nil

	case "policy":
		strategy := fs.String("strategy", "", "manual | least_busy (distributes concurrent runs across idle paid slots without auto-failover)")
		skipFree := fs.String("skip-free", "", "true | false")
		cooldown := fs.Int("cooldown", 0, "cooldown minutes")
		maxConc := fs.Int("max-concurrent", 0, "max concurrent workers per account (1-8, default 4)")
		maskEmails := fs.String("mask-emails", "", "true | false")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		req := protocol.AccountPolicyUpdateRequest{}
		if s := strings.TrimSpace(*strategy); s != "" {
			req.Strategy = &s
		}
		if *skipFree != "" {
			v := strings.EqualFold(*skipFree, "true") || *skipFree == "1"
			req.SkipFree = &v
		}
		if *cooldown > 0 {
			req.CooldownMinutes = cooldown
		}
		if *maxConc > 0 {
			req.MaxConcurrentPerAccount = maxConc
		}
		if *maskEmails != "" {
			v := strings.EqualFold(*maskEmails, "true") || *maskEmails == "1"
			req.MaskEmails = &v
		}
		var res protocol.AccountPolicyUpdateResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/policy", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Policy updated: mode=%s skipFree=%v cooldown=%dm maxConc=%d\n",
				res.Policy.Strategy, res.Policy.SkipFree, res.Policy.CooldownMinutes, res.Policy.MaxConcurrentPerAccount)
		})
		return nil

	case "add", "set":
		id := fs.String("id", "", "account ID")
		label := fs.String("label", "", "display label")
		email := fs.String("email", "", "email address")
		profile := fs.String("profile", "", "isolated Chrome profile ID")
		authUser := fs.Int("auth-user", 0, "/u/N slot index")
		priority := fs.Int("priority", 100, "priority (lower is preferred)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var profPtr *string
		if p := strings.TrimSpace(*profile); p != "" {
			profPtr = &p
		}
		var res protocol.AccountUpsertResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm", protocol.AccountUpsertRequest{
			ID:        *id,
			Label:     *label,
			Email:     *email,
			ProfileID: profPtr,
			AuthUser:  authUser,
			Priority:  priority,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Saved account %s (profile=%s, u/%d)\n", res.Account.ID, res.Account.ProfileID, res.Account.AuthUser)
		})
		return nil

	case "profiles":
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var resp struct {
			ProfilesRoot string                       `json:"profilesRoot"`
			ExtensionDir string                       `json:"extensionDir"`
			Profiles     []protocol.ChromeProfileInfo `json:"profiles"`
		}
		if err := doJSON(http.MethodGet, "/api/accounts/webllm/profiles", nil, &resp); err != nil {
			return err
		}
		printResult(opts, resp, func() {
			fmt.Printf("Chrome Profiles: %d (isolatedRoot=%s)\n", len(resp.Profiles), resp.ProfilesRoot)
			if resp.ExtensionDir != "" {
				fmt.Printf("Extension dir:   %s\n", resp.ExtensionDir)
			}
			for _, p := range resp.Profiles {
				st := "offline"
				if p.Connected {
					st = "connected"
				} else if p.Source == "chrome" && !p.ExtensionInstalled {
					st = "no-ext"
				}
				src := p.Source
				if src == "" {
					if p.Isolated {
						src = "isolated"
					} else {
						src = "connected"
					}
				}
				detail := p.ProfileDir
				if p.ChromeProfileDir != "" {
					detail = fmt.Sprintf("dir=%q", p.ChromeProfileDir)
					if p.Label != "" {
						detail += fmt.Sprintf(" (%s)", p.Label)
					}
					if p.EmailHint != "" {
						detail += " " + p.EmailHint
					}
				}
				fmt.Printf("  %-18s  %-9s  %-9s  accounts=%-2d  %s\n", p.ProfileID, st, src, p.AccountCount, detail)
				if p.Connected {
					fmt.Printf("    buildVerified=%t buildId=%s\n", p.BuildVerified, p.BuildID)
				}
			}
		})
		return nil

	case "launch-profile", "launch":
		chromeDir := fs.String("chrome-dir", "", "existing local Chrome profile directory name (e.g. \"Profile 1\")")
		targetURL := fs.String("url", "", "initial URL to open (default: https://gemini.google.com/app?wla_profile=<id>)")
		background := fs.Bool("background", false, "wake the Chrome profile silently with --no-startup-window (no foreground window)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		profileID := ""
		if fs.NArg() >= 1 {
			profileID = strings.TrimSpace(fs.Arg(0))
		}
		if strings.TrimSpace(*chromeDir) == "" && profileID == "" {
			return fmt.Errorf("usage: wla accounts launch-profile <profile-id> [--background] [--url URL]  OR  wla accounts launch-profile --chrome-dir \"Profile 1\" [--background] [profile-id]")
		}
		var res protocol.AccountLaunchProfileResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/profiles/launch", protocol.AccountLaunchProfileRequest{
			ProfileID:        profileID,
			ChromeProfileDir: strings.TrimSpace(*chromeDir),
			URL:              strings.TrimSpace(*targetURL),
			Background:       *background,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if res.Mode == "chrome-existing" {
				fmt.Printf("Opened existing Chrome profile %q as %q (pid=%d)\n", res.ChromeProfileDir, res.ProfileID, res.PID)
			} else {
				fmt.Printf("Launched isolated Chrome profile %q (pid=%d)\n", res.ProfileID, res.PID)
				fmt.Printf("  Profile dir:   %s\n", res.ProfileDir)
			}
			fmt.Printf("  URL:           %s\n", res.URL)
			if res.ExtensionDir != "" {
				fmt.Printf("  Extension dir: %s\n", res.ExtensionDir)
				fmt.Println("  First-time note: If the extension is not loaded in that Chrome profile yet, open chrome://extensions in that window, enable Developer Mode, and click Load unpacked on the Extension dir above (one-time per profile).")
			}
		})
		return nil

	case "delete", "rm":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla accounts delete <account-id>")
		}
		var res protocol.AccountDeleteResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/delete", protocol.AccountDeleteRequest{ID: rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Deleted account %s\n", res.DeletedID)
		})
		return nil

	case "open":
		authUser := fs.Int("auth-user", -1, "/u/N slot index")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		req := protocol.AccountOpenRequest{}
		if *authUser >= 0 {
			req.AuthUser = authUser
		} else if fs.NArg() > 0 {
			req.AccountID = fs.Arg(0)
		}
		var res protocol.AccountOpenResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/open", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Opened %s (tab=%d)\n", res.URL, res.TabID)
		})
		return nil

	case "export":
		var exp protocol.AccountPoolExport
		if err := doJSON(http.MethodGet, "/api/accounts/webllm/export", nil, &exp); err != nil {
			return err
		}
		if opts.contract != "" {
			printResult(opts, exp, nil)
			return nil
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(exp)

	case "import":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla accounts import <file.json>")
		}
		raw, err := os.ReadFile(rest[0])
		if err != nil {
			return err
		}
		req, err := decodeAccountBackup(raw)
		if err != nil {
			return err
		}
		var res protocol.AccountPoolImportResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/import", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Imported accounts: added=%d updated=%d skipped=%d\n", res.Added, res.Updated, res.Skipped)
		})
		return nil

	case "bind":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla accounts bind <slot> [preferred-account-id]")
		}
		req := protocol.AccountBindWorkerRequest{Slot: rest[0]}
		if len(rest) >= 2 {
			req.PreferredAccountID = rest[1]
		}
		var res protocol.AccountBindWorkerResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/bind", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Bound slot %s -> %s (%s)\n", res.Slot, res.Account.ID, res.GeminiURL)
		})
		return nil

	case "release":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla accounts release <slot>")
		}
		var res map[string]any
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/release", protocol.AccountReleaseWorkerRequest{Slot: rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Released slot %v\n", res["released"])
		})
		return nil

	case "wake":
		allPro := fs.Bool("all-pro", false, "silently wake all offline healthy Pro/paid Chrome profiles")
		timeoutFlag := fs.String("timeout", "20s", "wait timeout for extension reconnection (e.g. 20s or seconds)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		timeoutSec := parseTimeoutSecondsFlag(*timeoutFlag)
		if timeoutSec <= 0 {
			timeoutSec = 20
		}
		req := protocol.AccountWakeRequest{
			AllPro:     *allPro,
			TimeoutSec: timeoutSec,
		}
		if !*allPro {
			if fs.NArg() < 1 {
				return fmt.Errorf("usage: wla accounts wake <account-id|profile-id> [--timeout 20s]  OR  wla accounts wake --all-pro [--timeout 20s]")
			}
			req.AccountID = strings.TrimSpace(fs.Arg(0))
		}
		httpTimeout := timeoutSec + 15
		scanTimeout = &httpTimeout
		var res protocol.AccountWakeResponse
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/wake", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Wake complete: onlineCapacity=%d, totalProCapacity=%d, offlinePro=%d\n",
				res.OnlineCapacity, res.TotalProCapacity, res.OfflineWakeablePro)
			for _, item := range res.Results {
				state := "offline"
				if item.AlreadyOnline {
					state = "already-online"
				} else if item.Connected {
					state = "connected"
				}
				label := item.ProfileID
				if item.AccountID != "" {
					label = fmt.Sprintf("%s (%s)", item.AccountID, item.ProfileID)
				}
				fmt.Printf("  %-36s  %s\n", label, state)
				if item.Error != "" {
					fmt.Printf("    error=%s\n", item.Error)
				}
			}
		})
		return nil

	case "clear-draft":
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla accounts clear-draft <account-id>")
		}
		target := strings.TrimSpace(fs.Arg(0))
		var res map[string]any
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/clear-draft", map[string]any{
			"accountId": target,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Cleared draft for %v (clearedSlots=%v, closedSlots=%v)\n",
				res["accountId"], res["clearedSlots"], res["closedSlots"])
		})
		return nil

	case "clear-cooldown", "uncooldown", "reset":
		all := fs.Bool("all", false, "clear cooldown for all accounts")
		restoreNeon := fs.Bool("restore-neon", true, "restore isNeon=true for cleared paid account(s)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		target := ""
		if !*all {
			if fs.NArg() < 1 {
				return fmt.Errorf("usage: wla accounts clear-cooldown <account-id>  OR  wla accounts clear-cooldown --all")
			}
			target = strings.TrimSpace(fs.Arg(0))
		}
		var res map[string]any
		if err := doJSON(http.MethodPost, "/api/accounts/webllm/clear-cooldown", map[string]any{
			"accountId":   target,
			"all":         *all,
			"restoreNeon": *restoreNeon,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Cleared cooldown for %v account(s)\n", res["cleared"])
		})
		return nil

	default:
		return fmt.Errorf("unknown accounts subcommand %q", sub)
	}
}
