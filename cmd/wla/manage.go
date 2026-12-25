package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
	"webllm-local-agent/internal/update"
)

func cmdExt(opts globalOpts, args []string) error {
	sub := "status"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	switch sub {
	case "status":
		var res map[string]any
		if err := cli.DoJSON(http.MethodGet, "/api/ext/status", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Extension WS : %v\nConnected    : %v\nVersion      : %v\nExtension ID : %v\n",
				res["addr"], res["connected"], res["version"], res["extensionId"])
		})
		return nil
	case "auth":
		action := "show"
		if len(rest) > 0 {
			action = strings.ToLower(strings.TrimSpace(rest[0]))
		}
		switch action {
		case "show", "status":
			var res map[string]any
			if err := cli.DoJSON(http.MethodGet, "/api/ext/auth", nil, &res); err != nil {
				return err
			}
			printResult(opts, res, nil)
			return nil
		case "generate", "rotate":
			var res map[string]any
			if err := cli.DoJSON(http.MethodPost, "/api/ext/auth", map[string]any{"action": "generate"}, &res); err != nil {
				return err
			}
			printResult(opts, res, nil)
			return nil
		case "set":
			if len(rest) < 2 {
				return fmt.Errorf("usage: wla ext auth set <token>")
			}
			var res map[string]any
			if err := cli.DoJSON(http.MethodPost, "/api/ext/auth", map[string]any{"action": "set", "token": rest[1]}, &res); err != nil {
				return err
			}
			printResult(opts, res, nil)
			return nil
		case "clear", "disable":
			var res map[string]any
			if err := cli.DoJSON(http.MethodPost, "/api/ext/auth", map[string]any{"action": "clear"}, &res); err != nil {
				return err
			}
			printResult(opts, res, nil)
			return nil
		default:
			return fmt.Errorf("unknown ext auth action %q", action)
		}
	case "reset-origin":
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/ext/reset-origin", map[string]any{}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Println("Pinned extension origin reset.") })
		return nil
	case "clear-alerts":
		body := map[string]any{}
		if len(rest) >= 2 && rest[0] == "--slot" {
			body["slot"] = rest[1]
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/ext/contracts/clear", body, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Println("DOM contract alerts cleared.") })
		return nil
	case "close":
		fs := newFlagSet("ext close")
		slot := fs.String("slot", "", "close a specific worker slot tab (e.g. default:web-gemini)")
		all := fs.Bool("all", false, "close all non-running worker tabs/windows across connected Chrome profiles")
		idleRaw := fs.String("idle", "15m", "close worker tabs idle for >= duration or minutes (e.g. 15, 15m, 1h)")
		force := fs.Bool("force", false, "also close tabs for currently running workers")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		req := map[string]any{
			"slot":        strings.TrimSpace(*slot),
			"all":         *all,
			"idleMinutes": parseIdleMinutesFlag(*idleRaw, 15),
			"force":       *force,
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/ext/close", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if strings.TrimSpace(*slot) != "" {
				fmt.Printf("Closed worker slot %s (closed=%v).\n", *slot, res["closed"])
				return
			}
			fmt.Printf("Closed %v Chrome worker tab(s) (%v window(s)) across %v profile(s).\n",
				res["closedCount"], res["closedWindows"], res["profilesTouched"])
		})
		return nil
	default:
		return fmt.Errorf("unknown ext subcommand %q (expected status|close|auth|reset-origin|clear-alerts)", sub)
	}
}

func cmdRules(opts globalOpts, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: wla rules get|set [--kind webllm|project] [--cwd DIR] [--actor NAME] [content]")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	fs := newFlagSet("rules")
	kind := fs.String("kind", "webllm", "webllm | project")
	cwd := fs.String("cwd", "", "project directory for --kind project")
	actor := fs.String("actor", "", "per-agent rule name")
	file := fs.String("file", "", "read rule content from file")
	if err := parseArgs(fs, args[1:]); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *actor != "" {
		if sub == "get" {
			var res map[string]any
			if err := cli.DoJSON(http.MethodGet, "/api/direct/agent-rule?agent="+url.QueryEscape(*actor), nil, &res); err != nil {
				return err
			}
			printResult(opts, res, func() {
				fmt.Printf("# %v\n%v\n", res["path"], res["content"])
			})
			return nil
		}
		content := strings.Join(fs.Args(), " ")
		if *file != "" {
			b, rErr := os.ReadFile(*file)
			if rErr != nil {
				return rErr
			}
			content = string(b)
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/agent-rule", map[string]any{
			"agent":   *actor,
			"content": content,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Updated agent rule for %s\n", *actor) })
		return nil
	}

	q := url.Values{}
	q.Set("kind", *kind)
	if *cwd != "" {
		q.Set("cwd", *cwd)
	}
	if sub == "get" {
		var res map[string]any
		if err := cli.DoJSON(http.MethodGet, "/api/rules/global?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("# %v\n%v\n", res["path"], res["content"])
		})
		return nil
	}
	if sub == "set" {
		content := strings.Join(fs.Args(), " ")
		if *file != "" {
			b, rErr := os.ReadFile(*file)
			if rErr != nil {
				return rErr
			}
			content = string(b)
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/rules/global?"+q.Encode(), map[string]any{
			"kind":    *kind,
			"cwd":     *cwd,
			"content": content,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Saved rule (%s)\n", *kind) })
		return nil
	}
	return fmt.Errorf("unknown rules action %q (expected get or set)", sub)
}

func cmdSkill(opts globalOpts, args []string) error {
	sub := "list"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	cwd, _ := os.Getwd()
	switch sub {
	case "list", "ls":
		skills := state.ListRegisteredSkills("", cwd)
		printResult(opts, skills, func() {
			for _, sk := range skills {
				fmt.Printf("%-24s  %s\n", sk.Name, sk.Description)
			}
		})
		return nil
	case "read":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla skill read <name>")
		}
		body, path, err := state.ReadRegisteredSkill(rest[0], "", cwd)
		if err != nil {
			return err
		}
		printResult(opts, map[string]any{"name": rest[0], "path": path, "content": body}, func() {
			fmt.Println(body)
		})
		return nil
	case "roots":
		action := "list"
		if len(rest) > 0 {
			action = strings.ToLower(strings.TrimSpace(rest[0]))
		}
		cfg := state.LoadSkillRootsConfig("")
		switch action {
		case "list", "ls":
			all := state.ResolveSkillsRoots("", cwd)
			if all == nil {
				all = []string{}
			}
			if cfg.ExternalRoots == nil {
				cfg.ExternalRoots = []string{}
			}
			printResult(opts, map[string]any{"externalRoots": cfg.ExternalRoots, "resolvedRoots": all}, func() {
				fmt.Println("Resolved skill roots:")
				for _, r := range all {
					fmt.Println("  -", r)
				}
			})
			return nil
		case "add", "rm", "remove":
			if len(rest) < 2 {
				return fmt.Errorf("usage: wla skill roots %s <dir>", action)
			}
			dir, err := state.AbsoluteSkillRoot(rest[1])
			if err != nil {
				return err
			}
			verb := "Added"
			if action == "add" {
				cfg.ExternalRoots = append(cfg.ExternalRoots, dir)
			} else {
				verb = "Removed"
				next := cfg.ExternalRoots[:0]
				for _, r := range cfg.ExternalRoots {
					path, err := state.AbsoluteSkillRoot(r)
					if err != nil {
						return err
					}
					if !strings.EqualFold(path, dir) {
						next = append(next, r)
					}
				}
				cfg.ExternalRoots = next
			}
			if err := state.SaveSkillRootsConfig("", cfg); err != nil {
				return err
			}
			printResult(opts, map[string]string{"action": action, "path": dir}, func() { fmt.Println(verb+" skill root:", rest[1]) })
			return nil
		default:
			return fmt.Errorf("unknown skill roots action %q", action)
		}
	default:
		return fmt.Errorf("unknown skill subcommand %q", sub)
	}
}

func cmdSearch(opts globalOpts, args []string) error {
	fs := newFlagSet("search")
	actor := fs.String("actor", "", "filter by actor")
	limit := fs.Int("limit", 30, "max hits")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	qStr := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if qStr == "" {
		return fmt.Errorf("usage: wla search <query>")
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("q", qStr)
	q.Set("limit", fmt.Sprintf("%d", *limit))
	if *actor != "" {
		q.Set("actor", *actor)
	}
	var res protocol.ChatSearchResponse
	if err := cli.DoJSON(http.MethodGet, "/api/chat/search?"+q.Encode(), nil, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		fmt.Printf("Found %d match(es) for %q:\n", res.Total, res.Query)
		for _, h := range res.Results {
			fmt.Printf("  [%s] %s (%s): %s\n", h.Scope, h.Actor, h.Timestamp, h.Excerpt)
		}
	})
	return nil
}

func cmdInit(opts globalOpts, args []string) error {
	fs := newFlagSet("init")
	self := fs.Bool("self-test", false, "send one isolated test message after a successful readiness check")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: wla init [--self-test]")
	}
	return checkReady(opts, "ask", "", "", *self, false)
}

func readinessHint(code, hint string) string {
	if !chineseGuidance() {
		return hint
	}
	switch code {
	case "SERVICE_OFFLINE":
		return "\u672c\u5730\u670d\u52a1\u672a\u542f\u52a8\u3002\u7528 wla open \u6253\u5f00\u5411\u5bfc\uff0c\u6216\u7528 wla ensure \u540e\u53f0\u542f\u52a8\u3002"
	case "EXT_NOT_CONNECTED":
		return "\u8bf7\u5728 chrome://extensions \u5f00\u542f\u5f00\u53d1\u8005\u6a21\u5f0f (Developer mode)\uff0c\u70b9\u51fb\u52a0\u8f7d\u5df2\u89e3\u538b\u7684\u6269\u5c55\u7a0b\u5e8f (Load unpacked)\uff0c\u9009\u62e9\u4ee5\u4e0b\u76ee\u5f55\u540e\u91cd\u65b0\u8fd0\u884c wla init\u3002"
	case "EXT_PROFILE_NOT_CONNECTED":
		return "\u8bf7\u7528 wla accounts profiles \u6838\u5bf9 Chrome \u914d\u7f6e\u548c\u6269\u5c55\u7248\u672c\u3002"
	case "ACCOUNT_AT_CAPACITY":
		return "\u8d26\u53f7\u5fd9\u3002\u7528 wla ps \u67e5\u770b\u4efb\u52a1\uff0c\u6216\u7528 --wait-slot 2m \u6392\u961f\u3002"
	case "ACCOUNT_NOT_VERIFIED", "ACCOUNT_UNAVAILABLE", "ACCOUNT_NOT_FOUND", "NO_HEALTHY_ACCOUNT", "NO_PAID_ACCOUNT":
		return "\u8bf7\u68c0\u67e5\u8d26\u53f7\u767b\u5f55\u3001\u5957\u9910\u53ca Neon \u6743\u9650\u3002" + hint
	case "STORE_UNAVAILABLE":
		return "\u8bf7\u68c0\u67e5\u6570\u636e\u76ee\u5f55\uff0c\u7136\u540e\u8fd0\u884c wla doctor\u3002"
	case "READ_ONLY_POLICY":
		return "\u5f53\u524d\u4e3a\u53ea\u8bfb\u7b56\u7565\u3002\u8bf7\u4f7f\u7528 --preset review \u6216\u67e5\u770b wla security status\u3002"
	case "PROVIDER_STORE_UNAVAILABLE", "PROVIDER_UNAVAILABLE":
		return "\u8bf7\u7528 wla provider list \u6838\u5bf9\u6a21\u578b\u670d\u52a1\u548c\u51ed\u636e\u3002"
	}
	return hint
}

func checkReady(opts globalOpts, preset, account, provider string, self, showEmails bool) error {
	report := protocol.BridgeReadiness{Preset: preset, Code: "SERVICE_OFFLINE", Hint: "Open the setup guide with wla open. For a minimized launch use wla ensure."}
	if cli, ok := ipc.TryConnectRunning(); ok {
		q := url.Values{"preset": {preset}, "accountId": {account}, "provider": {provider}}
		report = protocol.BridgeReadiness{}
		// Self-tests pass the original account ID to cmdRun.
		if err := doAccountJSON(cli, showEmails || self, http.MethodGet, "/api/bridge/ready?"+q.Encode(), nil, &report); err != nil {
			return err
		}
	}
	if !report.Ready {
		if report.Code == "EXT_NOT_CONNECTED" && report.ExtensionDir == "" {
			exe, _ := os.Executable()
			report.ExtensionDir = filepath.Clean(filepath.Join(filepath.Dir(exe), "..", "extension"))
		}
		if opts.contract != "" {
			return contractFailure(fmt.Errorf("SERVICE_NOT_READY: %s: %s", report.Code, report.Hint), report)
		}
		return emitJSONErrorWithData(opts, report.Code+": "+report.Hint, report, func() {
			fmt.Fprintln(os.Stderr, report.Code, readinessHint(report.Code, report.Hint), report.ExtensionDir)
		})
	}
	if self {
		return cmdRun(opts, []string{"--preset", "ask", "--budget", "2m", "--max-turns", "1", "--account", report.AccountID, "Reply with only: WLA_READY"})
	}
	printResult(opts, report, func() {
		if chineseGuidance() {
			fmt.Printf("\u5df2\u5c31\u7eea\uff1a%s %s %s\uff08\u672a\u5360\u7528\u69fd\u4f4d\uff09\u3002\u4e3b Agent \u53ef\u901a\u8fc7 wla run --preset %s \u59d4\u6d3e\u4efb\u52a1\u3002\n", report.Provider, report.AccountID, report.ProfileID, preset)
			return
		}
		fmt.Printf("Ready: %s %s %s (no slot reserved). Your local agent can delegate via wla run --preset %s.\n", report.Provider, report.AccountID, report.ProfileID, preset)
	})
	return nil
}

func cmdDoctor(opts globalOpts, args []string) error {
	fs := newFlagSet("doctor")
	showEmails := fs.Bool("show-emails", false, "show email addresses present in the diagnostic response")
	ready := fs.Bool("ready", false, "check readiness without sending a message or reserving a worker")
	preset := fs.String("preset", "ask", "preset for --ready: ask, review, edit or shell")
	account := fs.String("account", "", "specific account for --ready")
	provider := fs.String("provider", "", "check a configured provider instead of Chrome")
	exportPath := fs.String("export", "", "export sanitized diagnostic bundle JSON to path")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*ready && (*exportPath != "" || (*account != "" && *provider != ""))) {
		return fmt.Errorf("usage: wla doctor [--export PATH | --ready [--preset NAME] [--account ID | --provider ID]]")
	}
	if *ready {
		return checkReady(opts, *preset, *account, *provider, false, *showEmails)
	}
	if *account != "" || *provider != "" || *preset != "ask" {
		return fmt.Errorf("--account, --provider and --preset require --ready")
	}
	cli, running := ipc.TryConnectRunning()
	var staleRuntime *protocol.RuntimeInfo
	if !running {
		// If runtime.json exists, retry once briefly in case the daemon is finishing startup.
		if rtInfo, rErr := ipc.ReadRuntime(); rErr == nil && rtInfo.Addr != "" {
			time.Sleep(300 * time.Millisecond)
			cli, running = ipc.TryConnectRunning()
			if !running {
				staleRuntime = &rtInfo
			}
		}
	}
	if !running {
		report := map[string]any{
			"running": false,
			"paths":   state.ResolveAppPaths(),
			"hint":    "WebNeon is not running. Start with `wla ensure` (background), `wla open` (desktop), or `wla serve` (headless).",
		}
		if staleRuntime != nil {
			report["staleRuntime"] = map[string]any{"pid": staleRuntime.PID, "addr": staleRuntime.Addr, "startedAt": staleRuntime.StartedAt}
		}
		if !*showEmails {
			raw, err := json.Marshal(report)
			if err != nil {
				return err
			}
			if err := decodeMaskedAccountJSON(raw, &report); err != nil {
				return err
			}
		}
		printResult(opts, report, func() {
			if staleRuntime != nil {
				fmt.Printf("WebNeon: NOT RUNNING (stale runtime.json PID %d @ http://%s)\n", staleRuntime.PID, staleRuntime.Addr)
			} else {
				fmt.Println("WebNeon: NOT RUNNING")
			}
			fmt.Println("  Run `wla ensure` (background), `wla open` (Windows Desktop), or `wla serve` (headless daemon).")
		})
		return nil
	}
	var bundle map[string]any
	if err := doAccountJSON(cli, *showEmails, http.MethodGet, "/api/diag/bundle", nil, &bundle); err != nil {
		return err
	}
	if *exportPath != "" {
		b, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*exportPath, b, 0o644); err != nil {
			return err
		}
	}
	printResult(opts, bundle, func() {
		srvMap, _ := bundle["server"].(map[string]any)
		extMap, _ := bundle["extBridge"].(map[string]any)
		poolMap, _ := bundle["accountPool"].(map[string]any)
		statsMap, _ := poolMap["stats"].(map[string]any)
		dbMap, _ := bundle["webLLMDb"].(map[string]any)
		fmt.Printf("WebNeon: RUNNING (PID %v @ http://%v)\n", srvMap["pid"], srvMap["addr"])
		fmt.Printf("  Chrome Extension : connected=%v addr=%v version=%v\n", extMap["connected"], extMap["addr"], extMap["version"])
		fmt.Printf("  Account Pool     : total=%v healthy=%v activeWorkers=%v\n", statsMap["total"], statsMap["healthy"], statsMap["activeWorkers"])
		fmt.Printf("  SQLite WAL DB    : storage=%v sessions=%v\n", dbMap["storage"], dbMap["sessionCount"])
		if sc, ok := dbMap["sessionCount"].(float64); ok && sc >= 8 {
			fmt.Printf("  Hygiene Tip      : %.0f sessions accumulated; run `wla sessions prune --idle 30m` to archive cold sessions & close idle Chrome tabs.\n", sc)
		}
		if *exportPath != "" {
			path := *exportPath
			if !*showEmails {
				path = maskAccountText(path)
			}
			fmt.Printf("  Exported bundle  : %s\n", path)
		}
	})
	return nil
}

func cmdStatus(opts globalOpts, args []string) error {
	fs := newFlagSet("status")
	showEmails := fs.Bool("show-emails", false, "show full unmasked email addresses (default masks emails)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	cli, running := ipc.TryConnectRunning()
	if !running {
		report := map[string]any{
			"running": false,
			"hint":    "Run `wla ensure` to start the background daemon.",
		}
		printResult(opts, report, func() {
			fmt.Println("WebNeon: NOT RUNNING (run `wla ensure`)")
		})
		return nil
	}
	var bundle map[string]any
	_ = doAccountJSON(cli, *showEmails, http.MethodGet, "/api/diag/bundle", nil, &bundle)
	var snap protocol.AccountPoolSnapshot
	_ = doAccountJSON(cli, *showEmails, http.MethodGet, "/api/accounts/webllm", nil, &snap)
	var workersRes struct {
		Workers []cliActiveWorker `json:"workers"`
		Count   int               `json:"count"`
	}
	_ = doAccountJSON(cli, *showEmails, http.MethodGet, "/api/workers", nil, &workersRes)
	var jobsRes struct {
		Jobs  []cliBridgeJob `json:"jobs"`
		Count int            `json:"count"`
	}
	_ = doAccountJSON(cli, *showEmails, http.MethodGet, "/api/bridge/jobs", nil, &jobsRes)
	recentJobs := jobsRes.Jobs
	if len(recentJobs) > 5 {
		recentJobs = recentJobs[:5]
	}

	srvMap, _ := bundle["server"].(map[string]any)
	extMap, _ := bundle["extBridge"].(map[string]any)
	connectedProfiles := map[string]bool{}
	if profs, ok := extMap["profiles"].([]any); ok {
		for _, item := range profs {
			if m, ok := item.(map[string]any); ok {
				if pid, _ := m["profileId"].(string); pid != "" {
					connectedProfiles[strings.ToLower(pid)] = true
				}
			}
		}
	}
	overview := map[string]any{
		"running":     true,
		"server":      srvMap,
		"extBridge":   extMap,
		"accounts":    snap,
		"workers":     workersRes.Workers,
		"workerCount": workersRes.Count,
		"recentJobs":  recentJobs,
		"totalJobs":   jobsRes.Count,
	}
	printResult(opts, overview, func() {
		fmt.Printf("Daemon    : RUNNING (PID %v @ http://%v)\n", srvMap["pid"], srvMap["addr"])
		fmt.Printf("Extension : connected=%v version=%v addr=%v\n", extMap["connected"], extMap["version"], extMap["addr"])
		if len(connectedProfiles) > 0 {
			pNames := make([]string, 0, len(connectedProfiles))
			for k := range connectedProfiles {
				pNames = append(pNames, k)
			}
			fmt.Printf("Profiles  : connected=[%s]\n", strings.Join(pNames, ", "))
		}
		fmt.Printf("Capacity  : online=%d totalPro=%d (offlineWakeablePro=%d, maxPerAccount=%d)\n",
			snap.Stats.OnlineCapacity, snap.Stats.TotalProCapacity, snap.Stats.OfflineWakeablePro, snap.Policy.MaxConcurrentPerAccount)
		fmt.Printf("\nAccounts (%d total, %d healthy, strategy=%s, selected=%s):\n",
			len(snap.Accounts), snap.Stats.Healthy, snap.Policy.Strategy, snap.Policy.ActiveAccountID)
		for _, a := range snap.Accounts {
			mark := " "
			if a.Status == protocol.AccountStatusActive {
				mark = "*"
			}
			prof := strings.TrimSpace(a.ProfileID)
			if prof == "" {
				prof = "default"
			}
			connStr := "offline"
			if connectedProfiles[strings.ToLower(prof)] {
				connStr = "online"
			}
			fmt.Printf(" %s %-14s prof=%-16s(%-7s) u/%d  plan=%-7s neon=%-5v status=%-10s %s\n",
				mark, a.ID, prof, connStr, a.AuthUser, a.Plan, a.IsNeon, a.Status, a.Email)
		}
		fmt.Printf("\nActive Workers (%d):\n", workersRes.Count)
		if len(workersRes.Workers) == 0 {
			fmt.Println("  (none)")
		} else {
			for _, w := range workersRes.Workers {
				fmt.Printf("  %-5s %-12s %-26s acct=%-8s turn=%-2d phase=%-14s elapsed=%s\n",
					w.ID, w.Kind, w.SessionKey, w.AccountID, w.Turn, w.Phase, formatDurationShort(w.ElapsedMs))
			}
		}
		if len(recentJobs) > 0 {
			fmt.Printf("\nRecent Jobs (%d/%d):\n", len(recentJobs), jobsRes.Count)
			for _, j := range recentJobs {
				fmt.Printf("  %-22s %-10s %-24s acct=%-8s turn=%-2d ops=%-2d %s\n",
					j.ID, j.Status, j.Room+":"+j.Actor, j.AccountID, j.Turn, j.OpsExecuted, formatDurationShort(j.ElapsedMs))
			}
		}
	})
	return nil
}

func cmdEnsure(opts globalOpts) error {
	cli, launched, err := ipc.EnsureRunning(opts.desktopExe, opts.launchState, opts.initialMode)
	if err != nil {
		return err
	}
	statusLabel := "reused"
	if launched {
		statusLabel = "started"
	}
	info := cli.Info
	info.Token = ""
	printResult(opts, map[string]any{"status": statusLabel, "launched": launched, "runtime": info}, func() {
		if launched {
			fmt.Printf("Started new WebNeon instance (PID %d @ http://%s)\n", cli.Info.PID, cli.Info.Addr)
		} else {
			fmt.Printf("Already running (reused PID %d @ http://%s)\n", cli.Info.PID, cli.Info.Addr)
		}
	})
	return nil
}

func cmdOpen(opts globalOpts) error {
	opts.launchState = protocol.LaunchNormal
	cli, launched, err := ipc.EnsureRunning(opts.desktopExe, protocol.LaunchNormal, opts.initialMode)
	if err != nil {
		return err
	}
	if !launched {
		var result struct {
			Applied bool `json:"applied"`
		}
		if err := cli.DoJSON(http.MethodPost, "/api/window/mode", protocol.ModeRequest{
			Mode:     opts.initialMode,
			Activate: true,
		}, &result); err != nil {
			return err
		}
		if !result.Applied {
			return fmt.Errorf("DESKTOP_UNAVAILABLE: the current service has no window. Check wla ps and quit it only when idle, then run wla open from the full Windows package")
		}
	}
	printResult(opts, map[string]any{"opened": true, "launched": launched, "addr": cli.Info.Addr}, func() {
		fmt.Printf("WebNeon window requested. Check Bridge for account readiness.\n")
	})
	return nil
}

func cmdMode(opts globalOpts, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: wla mode windowed|borderless|bordered")
	}
	m, err := protocol.ParseWindowMode(args[0])
	if err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var res map[string]any
	if err := cli.DoJSON(http.MethodPost, "/api/window/mode", protocol.ModeRequest{Mode: m, Activate: true}, &res); err != nil {
		return err
	}
	printResult(opts, res, func() { fmt.Printf("Window mode set to %s\n", m) })
	return nil
}

func cmdTopmost(opts globalOpts, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: wla topmost on|off")
	}
	enabled := strings.EqualFold(args[0], "on") || strings.EqualFold(args[0], "true") || args[0] == "1"
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var res map[string]any
	if err := cli.DoJSON(http.MethodPost, "/api/window/topmost", protocol.WindowTopmostRequest{Enabled: enabled}, &res); err != nil {
		return err
	}
	printResult(opts, res, func() { fmt.Printf("Always-on-top: %v\n", enabled) })
	return nil
}

func cmdPrefs(opts globalOpts, args []string) error {
	fs := newFlagSet("prefs")
	theme := fs.String("theme", "", "dark | light | system")
	lang := fs.String("lang", "", "desktop UI language: auto | zh | en")
	topmost := fs.String("topmost", "", "true | false")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *theme == "" && *lang == "" && *topmost == "" {
		var res map[string]any
		if err := cli.DoJSON(http.MethodGet, "/api/prefs", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, nil)
		return nil
	}
	patch := state.UIPrefsPatch{}
	if *theme != "" {
		patch.Theme = theme
	}
	if *lang != "" {
		patch.Language = lang
	}
	if *topmost != "" {
		v := strings.EqualFold(*topmost, "true") || *topmost == "1" || strings.EqualFold(*topmost, "on")
		patch.AlwaysOnTop = &v
	}
	var res map[string]any
	if err := cli.DoJSON(http.MethodPost, "/api/prefs", patch, &res); err != nil {
		return err
	}
	printResult(opts, res, nil)
	return nil
}

func cmdUpdate(opts globalOpts, args []string) error {
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var res update.CheckResult
	if err := cli.DoJSON(http.MethodGet, "/api/update/check", nil, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		fmt.Printf("Version: %s (status=%s, ext=%s/%s, mismatch=%v)\n",
			res.CurrentVersion, res.Status, res.ConnectedExtensionVersion, res.ExpectedExtensionVersion, res.ExtensionMismatch)
	})
	return nil
}

type apiEndpointDoc struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

var knownAPIEndpoints = []apiEndpointDoc{
	{Method: "GET", Path: "/health", Description: "Server & extension bridge health summary"},
	{Method: "GET", Path: "/api/diag/bundle", Description: "Sanitized diagnostic bundle (server, extBridge, accounts, SQLite WAL)"},
	{Method: "GET", Path: "/api/workers", Description: "Active WebNeon/provider workers (`wla ps`)"},
	{Method: "POST", Path: "/api/bridge/run", Description: "Run sync or async headless bridge turn (`wla run`)"},
	{Method: "GET", Path: "/api/bridge/jobs", Description: "List async bridge jobs (`wla jobs list`)"},
	{Method: "GET", Path: "/api/bridge/jobs/status?id=<id>&full=0|1&steps=A-B", Description: "Get async job status & step previews or full slice (`wla jobs status`)"},
	{Method: "GET", Path: "/api/bridge/jobs/step?id=<id>&index=<n>|range=A-B", Description: "Get full step output or range (`wla jobs step`)"},
	{Method: "GET", Path: "/api/bridge/jobs/logs?id=<id>&since=<n>", Description: "Get incremental async job logs (`wla jobs logs`)"},
	{Method: "GET", Path: "/api/bridge/ready", Description: "Check admission without reserving a slot"},
	{Method: "GET", Path: "/api/bridge/jobs/status?requestId=<key>", Description: "Resolve a job by request receipt"},
	{Method: "GET", Path: "/api/bridge/jobs/events?id=<id>&since=<n>", Description: "Read durable events after a cursor"},
	{Method: "POST", Path: "/api/bridge/jobs/resume", Description: "Resume an interrupted job in its prior Gemini convUrl (`wla jobs resume`)"},
	{Method: "POST", Path: "/api/bridge/jobs/cancel", Description: "Cancel running async job (`wla jobs cancel`)"},
	{Method: "GET", Path: "/api/ext/status", Description: "Chrome MV3 extension WebSocket status & alerts"},
	{Method: "POST", Path: "/api/ext/close", Description: "Close idle or specific Chrome worker tabs/windows (`wla ext close`)"},
	{Method: "GET", Path: "/api/accounts/webllm", Description: "Account pool snapshot & policy"},
	{Method: "POST", Path: "/api/accounts/webllm/clear-cooldown", Description: "Clear account cooldown & restore Neon flag (`wla accounts clear-cooldown`)"},
	{Method: "GET", Path: "/api/accounts/webllm/profiles", Description: "Discovered Chrome profiles & connection state"},
	{Method: "GET", Path: "/api/direct/sessions", Description: "List 1v1 persistent sessions"},
	{Method: "GET", Path: "/api/direct/history?room=<r>&actor=<a>", Description: "Get session messages + live in-flight steps"},
	{Method: "POST", Path: "/api/direct/send", Description: "Send message to 1v1 session (`wla chat`/`wla ask`, supports ephemeral)"},
	{Method: "POST", Path: "/api/direct/close", Description: "Close Chrome worker tab(s) while preserving SQLite history (`wla sessions close`)"},
	{Method: "POST", Path: "/api/direct/prune", Description: "Archive cold sessions & close idle Chrome worker tabs (`wla sessions prune`)"},
	{Method: "GET", Path: "/api/providers", Description: "List configured outbound LLM providers"},
	{Method: "GET", Path: "/api/security/policy", Description: "Inspect security approval mode & policy"},
	{Method: "GET", Path: "/api/mcp/servers", Description: "List configured MCP servers"},
	{Method: "GET", Path: "/api/subagents", Description: "List active & recent subagents"},
	{Method: "GET", Path: "/api/checkpoints", Description: "List workspace turn checkpoints"},
}

func cmdAPI(opts globalOpts, args []string) error {
	fs := newFlagSet("api")
	listFlag := fs.Bool("list", false, "list common local HTTP API endpoints")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if *listFlag || fs.NArg() == 0 {
		printResult(opts, map[string]any{"endpoints": knownAPIEndpoints}, func() {
			fmt.Println("Common WebNeon HTTP API endpoints:")
			for _, ep := range knownAPIEndpoints {
				fmt.Printf("  %-4s  %-44s  %s\n", ep.Method, ep.Path, ep.Description)
			}
			fmt.Println("\nUsage: wla api <METHOD> <PATH> [JSON_BODY]")
		})
		return nil
	}
	pos := fs.Args()
	if len(pos) < 2 {
		return fmt.Errorf("usage: wla api <METHOD> <PATH> [JSON_BODY]  (or `wla api --list`)")
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var body any
	if len(pos) >= 3 {
		body = pos[2]
	}
	if opts.contract != "" {
		var result json.RawMessage
		if err := cli.DoJSON(strings.ToUpper(pos[0]), pos[1], body, &result); err != nil {
			return err
		}
		printResult(opts, result, nil)
		return nil
	}
	raw, status, err := cli.DoRaw(strings.ToUpper(pos[0]), pos[1], body)
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	if status < 200 || status >= 300 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func cmdQuit(opts globalOpts) error {
	cli, ok := ipc.TryConnectRunning()
	if !ok {
		printResult(opts, map[string]any{"quitting": false, "running": false}, func() {
			fmt.Println("Not running.")
		})
		return nil
	}
	var res map[string]any
	if err := cli.DoJSON(http.MethodPost, "/api/quit", map[string]any{}, &res); err != nil {
		return err
	}
	printResult(opts, res, func() { fmt.Println("Quit signal sent.") })
	return nil
}
