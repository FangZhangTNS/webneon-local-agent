package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"webllm-local-agent/internal/approval"
	"webllm-local-agent/internal/llm"
	"webllm-local-agent/internal/mcpclient"
	"webllm-local-agent/internal/shellbridge"
)

func cmdProvider(opts globalOpts, args []string) error {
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
			DefaultProviderID string                `json:"defaultProviderId"`
			Providers         []llm.ProviderSummary `json:"providers"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/providers", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Providers) == 0 {
				fmt.Println("No outbound LLM providers configured. Add one with `wla provider add <id> --kind openai|anthropic|gemini|ollama ...`.")
				return
			}
			for _, p := range res.Providers {
				mark := " "
				if p.ID == res.DefaultProviderID {
					mark = "*"
				}
				st := "on "
				if !p.Enabled {
					st = "off"
				}
				fmt.Printf(" %s [%s] %-14s  kind=%-9s  model=%-20s  key=%-14s  %s\n",
					mark, st, p.ID, p.Kind, p.DefaultModel, p.APIKeyHint, p.BaseURL)
			}
		})
		return nil

	case "add", "set":
		fs := newFlagSet("provider add")
		name := fs.String("name", "", "display name")
		kind := fs.String("kind", "openai", "provider kind: openai | anthropic | gemini | ollama")
		baseURL := fs.String("base-url", "", "optional custom base URL")
		model := fs.String("model", "", "default model name")
		ctxWin := fs.Int("context-window", 0, "optional context window tokens override (0 = auto-detect from model)")
		apiKey := fs.String("api-key", "", "API key or env:VAR_NAME")
		timeoutSec := fs.Int("timeout", 120, "request timeout in seconds")
		disabled := fs.Bool("disabled", false, "save provider as disabled")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla provider add <id> --kind openai|anthropic|gemini|ollama [--base-url URL] [--model M] [--api-key KEY|env:VAR]")
		}
		id := strings.TrimSpace(fs.Arg(0))
		cfg := llm.ProviderConfig{
			ID:            id,
			Name:          *name,
			Kind:          llm.ProviderKind(*kind),
			BaseURL:       *baseURL,
			APIKey:        *apiKey,
			DefaultModel:  *model,
			ContextWindow: *ctxWin,
			TimeoutSec:    *timeoutSec,
			Enabled:       !*disabled,
		}
		var out llm.ProviderSummary
		if err := cli.DoJSON(http.MethodPost, "/api/providers", cfg, &out); err != nil {
			return err
		}
		printResult(opts, out, func() {
			fmt.Printf("Saved provider %s (kind=%s model=%s enabled=%v)\n", out.ID, out.Kind, out.DefaultModel, out.Enabled)
		})
		return nil

	case "remove", "rm", "delete":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla provider remove <id>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/providers/delete", map[string]string{"id": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Removed provider %s\n", rest[0]) })
		return nil

	case "default", "use":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla provider default <id|none>")
		}
		id := strings.TrimSpace(rest[0])
		if strings.EqualFold(id, "none") || strings.EqualFold(id, "webllm") {
			id = ""
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/providers/default", map[string]string{"id": id}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if id == "" {
				fmt.Println("Cleared default outbound provider (fallback to WebNeon).")
			} else {
				fmt.Printf("Default outbound provider set to %s\n", id)
			}
		})
		return nil

	default:
		return fmt.Errorf("unknown provider subcommand %q (expected list|add|remove|default)", sub)
	}
}

func cmdSecurity(opts globalOpts, args []string) error {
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
	case "status", "get":
		var pol approval.SecurityPolicy
		if err := cli.DoJSON(http.MethodGet, "/api/security/policy", nil, &pol); err != nil {
			return err
		}
		printResult(opts, pol, func() {
			fmt.Printf("Security policy: mode=%s  approvalTimeout=%ds  allowPrefixes=%d  denyPatterns=%d\n",
				pol.Mode, pol.ApprovalTimeoutSec, len(pol.AllowShellPrefixes), len(pol.DenyPatterns))
		})
		return nil

	case "set":
		fs := newFlagSet("security set")
		mode := fs.String("mode", "", "security mode: auto | ask | read-only")
		timeout := fs.Int("timeout", 0, "approval timeout in seconds")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		var pol approval.SecurityPolicy
		if err := cli.DoJSON(http.MethodGet, "/api/security/policy", nil, &pol); err != nil {
			return err
		}
		if *mode != "" {
			pol.Mode = approval.PolicyMode(*mode)
		} else if fs.NArg() > 0 {
			pol.Mode = approval.PolicyMode(fs.Arg(0))
		}
		if *timeout > 0 {
			pol.ApprovalTimeoutSec = *timeout
		}
		var updated approval.SecurityPolicy
		if err := cli.DoJSON(http.MethodPost, "/api/security/policy", pol, &updated); err != nil {
			return err
		}
		printResult(opts, updated, func() {
			fmt.Printf("Updated security policy: mode=%s timeout=%ds\n", updated.Mode, updated.ApprovalTimeoutSec)
		})
		return nil

	case "approvals", "pending":
		var res struct {
			Policy  approval.SecurityPolicy `json:"policy"`
			Pending []approval.Request      `json:"pending"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/approvals", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Pending) == 0 {
				fmt.Printf("No pending approvals (mode=%s).\n", res.Policy.Mode)
				return
			}
			for _, req := range res.Pending {
				fmt.Printf("  %-14s  risk=%-6s  op=%-12s  session=%s  %s\n",
					req.ID, req.Risk, req.Op, req.SessionKey, req.Summary)
			}
		})
		return nil

	case "decide", "approve", "deny":
		var id, decision string
		if sub == "approve" {
			if len(rest) < 1 {
				return fmt.Errorf("usage: wla security approve <id> [session]")
			}
			id = rest[0]
			decision = string(approval.DecisionAllowOnce)
			if len(rest) >= 2 && strings.EqualFold(rest[1], "session") {
				decision = string(approval.DecisionAllowSession)
			}
		} else if sub == "deny" {
			if len(rest) < 1 {
				return fmt.Errorf("usage: wla security deny <id>")
			}
			id = rest[0]
			decision = string(approval.DecisionDeny)
		} else {
			if len(rest) < 2 {
				return fmt.Errorf("usage: wla security decide <id> allow_once|allow_session|deny")
			}
			id = rest[0]
			decision = rest[1]
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/approvals/decide", map[string]string{
			"id":       id,
			"decision": decision,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Approval %s -> %s\n", id, decision) })
		return nil

	default:
		return fmt.Errorf("unknown security subcommand %q (expected status|set|approvals|decide|approve|deny)", sub)
	}
}

func cmdMCP(opts globalOpts, args []string) error {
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
		fs := newFlagSet("mcp list")
		cwd := fs.String("cwd", "", "workspace directory")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		q := url.Values{}
		if *cwd != "" {
			q.Set("cwd", *cwd)
		}
		var res struct {
			Servers []mcpclient.ServerSummary `json:"servers"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/mcp/servers?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Servers) == 0 {
				fmt.Println("No MCP servers discovered or configured.")
				return
			}
			for _, s := range res.Servers {
				st := "on "
				if !s.Enabled {
					st = "off"
				}
				target := s.Command
				if s.Transport == "http" {
					target = s.URLSafe
				}
				fmt.Printf("  [%s] %-18s  %-5s  source=%-16s  %s\n", st, s.Name, s.Transport, s.Source, target)
			}
		})
		return nil

	case "add", "set":
		fs := newFlagSet("mcp add")
		transport := fs.String("transport", "", "stdio | http (auto-detected)")
		command := fs.String("command", "", "executable command for stdio MCP server")
		cmdArgs := fs.String("args", "", "space-separated arguments for stdio server")
		serverURL := fs.String("url", "", "HTTP endpoint URL for Streamable HTTP MCP server")
		cwd := fs.String("cwd", "", "optional working directory")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: wla mcp add <name> (--command CMD [--args \"...\"] | --url URL)")
		}
		cfg := mcpclient.ServerConfig{
			Name:      fs.Arg(0),
			Transport: *transport,
			Command:   *command,
			Args:      strings.Fields(*cmdArgs),
			URL:       *serverURL,
			CWD:       *cwd,
			Enabled:   true,
		}
		var out mcpclient.ServerSummary
		if err := cli.DoJSON(http.MethodPost, "/api/mcp/servers", cfg, &out); err != nil {
			return err
		}
		printResult(opts, out, func() {
			fmt.Printf("Saved MCP server %s (%s)\n", out.Name, out.Transport)
		})
		return nil

	case "remove", "rm", "delete":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla mcp remove <name>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/mcp/servers/delete", map[string]string{"name": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Removed MCP server %s\n", rest[0]) })
		return nil

	case "tools":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla mcp tools <server>")
		}
		var res struct {
			Server string           `json:"server"`
			Tools  []mcpclient.Tool `json:"tools"`
		}
		if err := cli.DoJSON(http.MethodPost, "/api/mcp/tools", map[string]string{"server": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("MCP server %s: %d tool(s)\n", res.Server, len(res.Tools))
			for _, t := range res.Tools {
				fmt.Printf("  %-28s  %s\n", t.QualifiedName, t.Description)
			}
		})
		return nil

	case "call":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla mcp call <server>.<tool> [json-args]")
		}
		argsJSON := "{}"
		if len(rest) >= 2 {
			argsJSON = strings.Join(rest[1:], " ")
		}
		var res mcpclient.CallResult
		if err := cli.DoJSON(http.MethodPost, "/api/mcp/call", map[string]string{
			"server": rest[0],
			"args":   argsJSON,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Println(res.Text)
		})
		return nil

	default:
		return fmt.Errorf("unknown mcp subcommand %q (expected list|add|remove|tools|call)", sub)
	}
}

func cmdSubagent(opts globalOpts, args []string) error {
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
			MaxConcurrent int                          `json:"maxConcurrent"`
			Subagents     []shellbridge.SubagentRecord `json:"subagents"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/subagents", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Subagents) == 0 {
				fmt.Printf("No subagents recorded (concurrency cap=%d).\n", res.MaxConcurrent)
				return
			}
			for _, s := range res.Subagents {
				fmt.Printf("  %-12s  %-10s  role=%-14s  backend=%-14s  turns=%-2d  %dms\n",
					s.ID, s.Status, s.Role, s.Backend, s.Turns, s.ElapsedMs)
			}
		})
		return nil

	case "spawn", "run":
		fs := newFlagSet("subagent spawn")
		withAgents := fs.Bool("with-agents", false, withAgentsHelp)
		role := fs.String("role", "worker", "subagent role title")
		cwd := fs.String("cwd", "", "workspace directory")
		readOnly := fs.Bool("read-only", false, "enforce read-only policy")
		isolate := fs.String("isolate", "none", "isolation mode: none | worktree")
		provider := fs.String("provider", "", "optional outbound provider ID (or webllm)")
		model := fs.String("model", "", "optional model override")
		maxTurns := fs.Int("max-turns", 10, "maximum subagent turns")
		timeoutSec := fs.Int("timeout", 600, "request timeout in seconds")
		if err := parseArgs(fs, rest); err != nil {
			return err
		}
		prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if prompt == "" {
			return fmt.Errorf("usage: wla subagent spawn [--role R] [--read-only] [--isolate none|worktree] [--provider ID] <prompt>")
		}
		if *timeoutSec > 0 {
			cli.SetTimeout(time.Duration(*timeoutSec) * time.Second)
		}
		var res shellbridge.SubagentResult
		if err := checkAgentSupport(cli, false); err != nil {
			return err
		}
		if err := cli.DoJSON(http.MethodPost, "/api/subagents/spawn", shellbridge.SubagentRequest{
			WithAgents: withAgents,
			Role:       *role,
			Prompt:     prompt,
			CWD:        *cwd,
			ReadOnly:   *readOnly,
			Isolate:    *isolate,
			Provider:   *provider,
			Model:      *model,
			MaxTurns:   *maxTurns,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("[%s] status=%s backend=%s turns=%d ops=%d (%dms)\n",
				res.ID, res.Status, res.Backend, res.Turns, res.OpsExecuted, res.ElapsedMs)
			if res.WorktreePath != "" {
				fmt.Printf("worktree: %s\n", res.WorktreePath)
			}
			if res.DiffStat != "" {
				fmt.Printf("diff:\n%s\n", res.DiffStat)
			}
			fmt.Println(res.Summary)
		})
		return nil

	case "cancel", "stop":
		if len(rest) < 1 {
			return fmt.Errorf("usage: wla subagent cancel <id>")
		}
		var res map[string]any
		if err := cli.DoJSON(http.MethodPost, "/api/subagents/cancel", map[string]string{"id": rest[0]}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() { fmt.Printf("Cancel signal sent to subagent %s\n", rest[0]) })
		return nil

	default:
		return fmt.Errorf("unknown subagent subcommand %q (expected list|spawn|cancel)", sub)
	}
}

func cmdRollback(opts globalOpts, args []string) error {
	fs := newFlagSet("rollback")
	listOnly := fs.Bool("list", false, "list available turn code checkpoints")
	room := fs.String("project", "", "optional project/room filter")
	actor := fs.String("actor", "", "optional session actor filter")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *listOnly || (fs.NArg() > 0 && strings.EqualFold(fs.Arg(0), "list")) {
		q := url.Values{}
		if *room != "" {
			q.Set("room", *room)
		}
		if *actor != "" {
			q.Set("actor", *actor)
		}
		var res struct {
			Checkpoints []shellbridge.CheckpointSummary `json:"checkpoints"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/checkpoints?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Checkpoints) == 0 {
				fmt.Println("No code checkpoints recorded yet.")
				return
			}
			for _, cp := range res.Checkpoints {
				st := "active    "
				if cp.RolledBack {
					st = "rolledback"
				}
				fmt.Printf("  %-12s  [%s]  files=%-2d  %s  (%s)\n", cp.ID, st, cp.FileCount, cp.CreatedAt, strings.Join(cp.Files, ", "))
			}
		})
		return nil
	}

	cpID := ""
	if fs.NArg() > 0 {
		cpID = strings.TrimSpace(fs.Arg(0))
	}
	var res shellbridge.RollbackResult
	if err := cli.DoJSON(http.MethodPost, "/api/checkpoints/rollback", map[string]string{
		"room":         *room,
		"actor":        *actor,
		"checkpointId": cpID,
	}, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		fmt.Printf("Rolled back checkpoint %s: restored %d file(s), recycled %d new file(s)\n",
			res.CheckpointID, len(res.Restored), len(res.Recycled))
		for _, f := range res.Restored {
			fmt.Println("  restored:", f)
		}
		for _, f := range res.Recycled {
			fmt.Println("  recycled:", f)
		}
	})
	return nil
}
