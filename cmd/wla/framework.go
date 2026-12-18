package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/state"
)

func parseIdleMinutesFlag(raw string, def int) int {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return def
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n < 0 {
			return def
		}
		return n
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return 0
		}
		mins := int(d.Minutes())
		if mins < 1 {
			mins = 1
		}
		return mins
	}
	return def
}

func cmdProject(opts globalOpts, args []string) error {
	sub := "list"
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
	case "list", "ls":
		var res protocol.ProjectsListResponse
		if err := cli.DoJSON(http.MethodGet, "/api/projects", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Projects) == 0 {
				fmt.Println("No projects registered. Add one with `wla project add <dir>`.")
				return
			}
			for _, p := range res.Projects {
				mark := " "
				if p.Active {
					mark = "*"
				}
				fmt.Printf(" %s %-16s  mode=%-7s  sessions=%-2d  plugins=%-2d  %s\n",
					mark, p.ID, p.DefaultMode, p.SessionCount, p.PluginCount, p.Path)
			}
		})
		return nil

	case "add", "set":
		fs := newFlagSet("project add")
		name := fs.String("name", "", "display name")
		mode := fs.String("mode", "", "default bridge mode: ssh | sandbox (new projects: ssh)")
		desc := fs.String("desc", "", "project description")
		pin := fs.Bool("pin", false, "pin project to top")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		pathArg := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if pathArg == "" {
			pathArg, _ = os.Getwd()
		}
		if abs, aErr := filepath.Abs(pathArg); aErr == nil {
			pathArg = abs
		}
		req := protocol.ProjectUpsertRequest{
			Name:        *name,
			Path:        pathArg,
			DefaultMode: *mode,
			Description: *desc,
		}
		if *pin {
			v := true
			req.Pinned = &v
		}
		var proj protocol.Project
		if err := cli.DoJSON(http.MethodPost, "/api/projects", req, &proj); err != nil {
			return err
		}
		printResult(opts, proj, func() {
			fmt.Printf("Saved project %s (%s) -> %s\n", proj.ID, proj.Name, proj.Path)
		})
		return nil

	case "use", "switch":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla project use <id-or-name|default>")
		}
		var proj protocol.Project
		if err := cli.DoJSON(http.MethodPost, "/api/projects/use", map[string]string{"id": rest[0]}, &proj); err != nil {
			return err
		}
		printResult(opts, proj, func() {
			fmt.Printf("Active project: %s (%s)\n", proj.ID, proj.Path)
		})
		return nil

	case "show", "active":
		if len(rest) == 0 {
			var proj protocol.Project
			if err := cli.DoJSON(http.MethodGet, "/api/projects/active", nil, &proj); err != nil {
				return err
			}
			printResult(opts, proj, func() {
				fmt.Printf("Active project: %s (%s) path=%s git=%v agentsMd=%v plugins=%d prompts=%d\n",
					proj.ID, proj.Name, proj.Path, proj.IsGitRepo, proj.HasAgentsMD, proj.PluginCount, proj.PromptCount)
			})
			return nil
		}
		var res protocol.ProjectsListResponse
		if err := cli.DoJSON(http.MethodGet, "/api/projects", nil, &res); err != nil {
			return err
		}
		p, ok, err := state.MatchProject(res.Projects, rest[0])
		if err != nil {
			return err
		}
		if ok {
			printResult(opts, p, func() {
				fmt.Printf("Project: %s (%s)\n  Path       : %s\n  Mode       : %s\n  Git Repo   : %v\n  AGENTS.md  : %v\n  Plugins    : %d\n  Prompts    : %d\n  Sessions   : %d\n",
					p.ID, p.Name, p.Path, p.DefaultMode, p.IsGitRepo, p.HasAgentsMD, p.PluginCount, p.PromptCount, p.SessionCount)
			})
			return nil
		}
		return fmt.Errorf("project %q not found", rest[0])

	case "remove", "rm", "delete":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla project remove <id-or-name>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/projects/delete", map[string]string{"id": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Removed project %v\n", res["deletedId"])
		})
		return nil

	default:
		return fmt.Errorf("unknown project subcommand %q (expected list|add|use|show|remove)", sub)
	}
}

func cmdSessions(opts globalOpts, args []string) error {
	sub := "list"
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
	case "list", "ls":
		fs := newFlagSet("sessions list")
		proj := fs.String("project", "", "filter by project ID")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var res protocol.DirectSessionsResponse
		if err := cli.DoJSON(http.MethodGet, "/api/direct/sessions", nil, &res); err != nil {
			return err
		}
		filtered := make([]protocol.DirectSession, 0, len(res.Sessions))
		for _, s := range res.Sessions {
			if *proj != "" && !strings.EqualFold(s.Room, *proj) {
				continue
			}
			filtered = append(filtered, s)
		}
		res.Sessions = filtered
		printResult(opts, res, func() {
			if len(filtered) == 0 {
				fmt.Println("No sessions found.")
				return
			}
			for _, s := range filtered {
				pin := " "
				if s.Pinned {
					pin = "*"
				}
				fmt.Printf(" %s [%s] %-16s  mode=%-7s  msgs=%-3d  tokens=%dK  %s\n",
					pin, s.Room, s.Actor, s.Mode, s.MessageCount, s.EstimatedTokens/1000, s.CWD)
			}
		})
		return nil

	case "fork":
		fs := newFlagSet("sessions fork")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		upTo := fs.Int("up-to", 0, "optional message seq cutoff (0 = all)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: wla sessions fork [--project ID] [--up-to SEQ] <from-actor> <new-actor>")
		}
		var res struct {
			Session protocol.DirectSession `json:"session"`
		}
		if err := cli.DoJSON(http.MethodPost, "/api/direct/fork", protocol.DirectForkRequest{
			Room:       *proj,
			FromActor:  fs.Arg(0),
			NewActor:   fs.Arg(1),
			TargetRoom: *proj,
			UpToSeq:    *upTo,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Forked %s -> %s (%d messages copied; ready for independent turns)\n",
				fs.Arg(0), res.Session.Actor, res.Session.MessageCount)
		})
		return nil

	case "rename":
		fs := newFlagSet("sessions rename")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: wla sessions rename [--project ID] <old> <new>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/rename", protocol.DirectRenameRequest{
			Room:     *proj,
			OldActor: fs.Arg(0),
			NewActor: fs.Arg(1),
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Renamed %s -> %s\n", fs.Arg(0), fs.Arg(1)) })
		return nil

	case "pin", "unpin":
		fs := newFlagSet("sessions pin")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla sessions %s [--project ID] <actor>", sub)
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/pin", protocol.DirectPinRequest{
			Room:   *proj,
			Actor:  fs.Arg(0),
			Pinned: sub == "pin",
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Session %s pinned=%v\n", fs.Arg(0), sub == "pin") })
		return nil

	case "delete", "rm":
		fs := newFlagSet("sessions delete")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla sessions delete [--project ID] <actor>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/delete", protocol.DirectDeleteRequest{
			Room:  *proj,
			Actor: fs.Arg(0),
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Safely backed up and removed active session %s\n", fs.Arg(0)) })
		return nil

	case "archive":
		fs := newFlagSet("sessions archive")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		reason := fs.String("reason", "completed", "optional archive note/reason")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla sessions archive [--project ID] [--reason TEXT] <actor>")
		}
		actorName := strings.TrimSpace(fs.Arg(0))
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/archive", map[string]any{
			"room":   *proj,
			"actor":  actorName,
			"reason": *reason,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Archived session %s:%s and closed its Chrome worker tab.\n", *proj, actorName)
		})
		return nil

	case "close":
		fs := newFlagSet("sessions close")
		proj := fs.String("project", protocol.DefaultTaskID, "project/room ID")
		all := fs.Bool("all", false, "close Chrome worker tabs for all non-running sessions across connected profiles")
		idleRaw := fs.String("idle", "", "close Chrome worker tabs idle for >= duration or minutes (e.g. 15, 15m, 1h; default 15m)")
		force := fs.Bool("force", false, "also close tabs for active workers (only with --all/--idle)")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		req := map[string]any{
			"room":        *proj,
			"all":         *all,
			"idleMinutes": parseIdleMinutesFlag(*idleRaw, 0),
			"force":       *force,
		}
		if fs.NArg() >= 1 && !*all {
			req["actor"] = strings.TrimSpace(fs.Arg(0))
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/close", req, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if actor, ok := req["actor"].(string); ok && actor != "" {
				fmt.Printf("Closed Chrome worker tab for %s:%s (closed=%v; history preserved in SQLite).\n", *proj, actor, res["closed"])
				return
			}
			fmt.Printf("Closed %v idle Chrome worker tab(s) (%v window(s)) across %v profile(s).\n",
				res["closedCount"], res["closedWindows"], res["profilesTouched"])
		})
		return nil

	case "prune", "gc", "cleanup":
		fs := newFlagSet("sessions prune")
		proj := fs.String("project", "", "optional project/room ID filter (default: all rooms)")
		idleRaw := fs.String("idle", "30m", "archive sessions idle for >= duration or minutes (e.g. 30, 30m, 2h)")
		all := fs.Bool("all", false, "archive all non-running, unpinned sessions and close all idle Chrome tabs")
		includePinned := fs.Bool("include-pinned", false, "also archive pinned idle sessions")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/direct/prune", map[string]any{
			"room":          *proj,
			"idleMinutes":   parseIdleMinutesFlag(*idleRaw, 30),
			"all":           *all,
			"includePinned": *includePinned,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Pruned %v cold session(s) into archives, closed %v idle Chrome tab(s) (%v window(s)), remaining active=%v.\n",
				res["archivedCount"], res["closedTabsCount"], res["closedWindows"], res["remainingSessions"])
		})
		return nil

	case "archives":
		return cmdChat(opts, []string{"archives"})
	case "restore":
		return cmdChat(opts, append([]string{"restore"}, rest...))
	default:
		return fmt.Errorf("unknown sessions subcommand %q (expected list|archive|close|prune|fork|rename|pin|unpin|delete|archives|restore)", sub)
	}
}

func cmdPlugin(opts globalOpts, args []string) error {
	sub := "list"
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
	case "list", "ls":
		fs := newFlagSet("plugin list")
		cwd := fs.String("cwd", "", "workspace directory")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		q := url.Values{}
		if *cwd != "" {
			q.Set("cwd", *cwd)
		}
		var res struct {
			PluginsDir string                `json:"pluginsDir"`
			Plugins    []protocol.PluginInfo `json:"plugins"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/plugins?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Plugins dir: %s (%d loaded)\n", res.PluginsDir, len(res.Plugins))
			for _, p := range res.Plugins {
				st := "on "
				if !p.Enabled {
					st = "off"
				}
				kind := p.Kind
				if kind == "" {
					kind = "native"
				}
				fmt.Printf("  [%s] %-18s (%-7s %-12s) tools=%d cmds=%d themes=%d — %s\n",
					st, p.Name, p.Scope, kind, len(p.Tools), len(p.Commands), len(p.Themes), p.Description)
				if p.RuntimeWarning != "" {
					fmt.Printf("        warn: %s\n", p.RuntimeWarning)
				}
			}
		})
		return nil

	case "enable", "disable":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla plugin %s <plugin-name>", sub)
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/plugins/toggle", map[string]any{
			"name":    rest[0],
			"enabled": sub == "enable",
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Plugin %s enabled=%v\n", rest[0], sub == "enable") })
		return nil

	case "create", "init":
		fs := newFlagSet("plugin create")
		proj := fs.Bool("project", false, "create inside current/active project .webllm/plugins/")
		cwd := fs.String("cwd", "", "explicit project directory")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla plugin create [--project] [--cwd DIR] <name>")
		}
		scope := "global"
		ws := strings.TrimSpace(*cwd)
		if *proj {
			scope = "project"
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/plugins/create", map[string]any{
			"name":  fs.Arg(0),
			"scope": scope,
			"cwd":   ws,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Created plugin scaffold: %v\n", res["path"]) })
		return nil

	case "run-tool":
		fs := newFlagSet("plugin run-tool")
		cwd := fs.String("cwd", "", "working directory")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla plugin run-tool [--cwd DIR] <tool-name> [json-args]")
		}
		toolArgs := ""
		if fs.NArg() >= 2 {
			toolArgs = strings.Join(fs.Args()[1:], " ")
		}
		ws := strings.TrimSpace(*cwd)
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/plugins/run-tool", map[string]any{
			"tool": fs.Arg(0),
			"args": toolArgs,
			"cwd":  ws,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Println(res["output"]) })
		return nil

	default:
		return fmt.Errorf("unknown plugin subcommand %q (expected list|enable|disable|create|run-tool)", sub)
	}
}

func cmdPrompt(opts globalOpts, args []string) error {
	sub := "list"
	var rest []string
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}
	fs := newFlagSet("prompt")
	cwd := fs.String("cwd", "", "optional workspace directory (defaults to active project)")
	proj := fs.String("project", "", "optional project ID or name")
	if err := parseArgs(fs, rest); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(*cwd) != "" {
		q.Set("cwd", strings.TrimSpace(*cwd))
	}
	if strings.TrimSpace(*proj) != "" {
		q.Set("project", strings.TrimSpace(*proj))
	}
	endpoint := "/api/prompts"
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	var res struct {
		PromptsDir string                    `json:"promptsDir"`
		Workspace  string                    `json:"workspace"`
		Prompts    []protocol.PromptTemplate `json:"prompts"`
	}
	if err := cli.DoJSON(http.MethodGet, endpoint, nil, &res); err != nil {
		return err
	}
	switch sub {
	case "list", "ls":
		printResult(opts, res, func() {
			fmt.Printf("Prompts dir: %s (%d templates)\n", res.PromptsDir, len(res.Prompts))
			for _, pt := range res.Prompts {
				fmt.Printf("  /%-18s (%-7s) %s\n", pt.Name, pt.Scope, pt.Description)
			}
		})
		return nil
	case "show":
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla prompt show [--project ID] [--cwd DIR] <name>")
		}
		target := strings.TrimPrefix(fs.Arg(0), "/")
		for _, pt := range res.Prompts {
			if strings.EqualFold(pt.Name, target) {
				printResult(opts, pt, func() { fmt.Println(pt.Body) })
				return nil
			}
		}
		return fmt.Errorf("prompt template %q not found", target)
	default:
		return fmt.Errorf("unknown prompt subcommand %q (expected list|show)", sub)
	}
}

func cmdTheme(opts globalOpts, args []string) error {
	sub := "list"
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
	case "list", "ls":
		var res struct {
			ThemesDir   string               `json:"themesDir"`
			PiThemesDir string               `json:"piThemesDir"`
			ActiveTheme string               `json:"activeTheme"`
			Themes      []protocol.ThemeInfo `json:"themes"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/themes", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Themes dir: %s (active=%s)\n", res.ThemesDir, res.ActiveTheme)
			for _, th := range res.Themes {
				mark := " "
				if strings.EqualFold(th.ID, res.ActiveTheme) {
					mark = "*"
				}
				fmt.Printf(" %s %-24s  %-10s  %-7s  %s\n", mark, th.ID, th.Source, th.Appearance, th.Name)
			}
		})
		return nil
	case "use", "set":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla theme use <theme-id>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/prefs", map[string]any{"theme": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Active theme set to %v\n", res["theme"]) })
		return nil
	default:
		return fmt.Errorf("unknown theme subcommand %q (expected list|use)", sub)
	}
}
