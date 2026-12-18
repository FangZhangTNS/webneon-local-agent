package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/version"
)

var errHelpShown = errors.New("help shown")

type cliAlreadyReportedError struct {
	err error
}

func (e cliAlreadyReportedError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e cliAlreadyReportedError) Unwrap() error { return e.err }

// emitJSONErrorWithData ensures `--json` mode ALWAYS emits a single valid top-level
// JSON object on failure instead of printing a payload followed by a second error object.
func emitJSONErrorWithData(opts globalOpts, errMsg string, data any, human func()) error {
	if opts.contract != "" {
		return contractFailure(errors.New(errMsg), data)
	}
	if opts.jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"ok":    false,
			"error": errMsg,
			"data":  data,
		})
		return cliAlreadyReportedError{err: errors.New(errMsg)}
	}
	if human != nil {
		human()
		return cliAlreadyReportedError{err: errors.New(errMsg)}
	}
	return errors.New(errMsg)
}

type globalOpts struct {
	contract       string
	nonInteractive bool
	jsonLines      bool
	outputErr      *error
	desktopExe     string
	launchState    protocol.LaunchState
	initialMode    protocol.WindowMode
	jsonOut        bool
	stateDir       string
}

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) (exit int) {
	var outputErr error
	opts := globalOpts{
		outputErr:   &outputErr,
		launchState: protocol.LaunchMinimized,
		initialMode: protocol.ModeWindowed,
	}
	defer func() {
		if outputErr != nil {
			fmt.Fprintln(os.Stderr, "write output:", outputErr)
			exit = 1
		}
	}()
	var parseErr error
	args, parseErr = extractOutputFlags(&opts, args)
	if parseErr != nil {
		return printErr(opts, parseErr)
	}

	// Parse leading global flags before subcommand.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		tok := args[0]
		switch {
		case tok == "--desktop-exe" && len(args) >= 2:
			opts.desktopExe = args[1]
			args = args[2:]
		case strings.HasPrefix(tok, "--desktop-exe="):
			opts.desktopExe = strings.TrimPrefix(tok, "--desktop-exe=")
			args = args[1:]
		case (tok == "--state-dir" || tok == "--data-dir") && len(args) >= 2:
			opts.stateDir = args[1]
			args = args[2:]
		case strings.HasPrefix(tok, "--state-dir="):
			opts.stateDir = strings.TrimPrefix(tok, "--state-dir=")
			args = args[1:]
		case strings.HasPrefix(tok, "--data-dir="):
			opts.stateDir = strings.TrimPrefix(tok, "--data-dir=")
			args = args[1:]
		case tok == "--launch-state" && len(args) >= 2:
			ls, err := protocol.ParseLaunchState(args[1])
			if err != nil {
				return printErr(opts, err)
			}
			opts.launchState = ls
			args = args[2:]
		case tok == "--mode" && len(args) >= 2:
			wm, err := protocol.ParseWindowMode(args[1])
			if err != nil {
				return printErr(opts, err)
			}
			opts.initialMode = wm
			args = args[2:]
		case tok == "-h" || tok == "--help":
			return showHelp(opts)
		case tok == "-v" || tok == "--version":
			return cmdVersion(opts)
		default:
			return printErr(opts, fmt.Errorf("unknown or incomplete global flag %q", tok))
		}
	}

	if strings.TrimSpace(opts.stateDir) != "" {
		_ = os.Setenv("WLA_DATA_DIR", opts.stateDir)
		_ = os.Setenv("WLA_STATE_DIR", opts.stateDir)
	}

	if len(args) == 0 {
		return showHelp(opts)
	}

	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	sub := args[1:]

	if opts.jsonLines && !((cmd == "jobs" || cmd == "job") && len(sub) > 0 && (sub[0] == "logs" || sub[0] == "log")) {
		return printErr(opts, errors.New("--jsonl requires jobs logs"))
	}
	if opts.nonInteractive && !supportsNonInteractive(cmd, sub) {
		return printErr(opts, fmt.Errorf("--non-interactive is unavailable for %s", cmd))
	}
	if opts.contract != "" && (cmd == "serve" || cmd == "daemon") {
		return printErr(opts, errors.New("serve is not a single-result command"))
	}

	var err error
	switch cmd {
	case "help", "-h", "--help":
		return showHelp(opts)
	case "tools":
		err = cmdTools(opts, sub)
	case "init":
		err = cmdInit(opts, sub)
	case "version", "-v", "--version":
		return cmdVersion(opts)
	case "serve", "daemon":
		err = cmdServe(opts, sub)
	case "ask", "chat":
		err = cmdChat(opts, sub)
	case "run":
		err = cmdRun(opts, sub)
	case "ps", "workers":
		err = cmdPS(opts, sub)
	case "job", "jobs":
		err = cmdJobs(opts, sub)
	case "project", "projects":
		err = cmdProject(opts, sub)
	case "session", "sessions":
		err = cmdSessions(opts, sub)
	case "plugin", "plugins":
		err = cmdPlugin(opts, sub)
	case "prompt", "prompts":
		err = cmdPrompt(opts, sub)
	case "theme", "themes":
		err = cmdTheme(opts, sub)
	case "provider", "providers":
		err = cmdProvider(opts, sub)
	case "security", "policy", "approval", "approvals":
		err = cmdSecurity(opts, sub)
	case "mcp":
		err = cmdMCP(opts, sub)
	case "subagent", "subagents":
		err = cmdSubagent(opts, sub)
	case "rollback", "checkpoint", "checkpoints":
		err = cmdRollback(opts, sub)
	case "account", "accounts":
		err = cmdAccounts(opts, sub)
	case "ext", "extension", "bridge":
		err = cmdExt(opts, sub)
	case "rules":
		err = cmdRules(opts, sub)
	case "skill", "skills":
		err = cmdSkill(opts, sub)
	case "search":
		err = cmdSearch(opts, sub)
	case "doctor":
		err = cmdDoctor(opts, sub)
	case "status":
		err = cmdStatus(opts, sub)
	case "ensure":
		err = cmdEnsure(opts)
	case "open", "show":
		err = cmdOpen(opts)
	case "mode":
		err = cmdMode(opts, sub)
	case "topmost":
		err = cmdTopmost(opts, sub)
	case "prefs":
		err = cmdPrefs(opts, sub)
	case "update":
		err = cmdUpdate(opts, sub)
	case "api":
		err = cmdAPI(opts, sub)
	case "quit", "stop":
		err = cmdQuit(opts)
	default:
		err = fmt.Errorf("unknown command %q (run `wla help`)", cmd)
	}

	if err != nil {
		var help *flagHelp
		if errors.As(err, &help) {
			printResult(opts, map[string]string{"help": help.text}, func() { fmt.Print(help.text) })
			return 0
		}
		if errors.Is(err, errHelpShown) {
			return 0
		}
		var reported cliAlreadyReportedError
		if errors.As(err, &reported) {
			return 1
		}
		return printErr(opts, err)
	}
	return 0
}

func (o globalOpts) client() (*ipc.Client, error) {
	if o.nonInteractive || o.contract != "" {
		if cli, ok := ipc.TryConnectRunning(); ok {
			return cli, nil
		}
		return nil, errors.New("SERVICE_OFFLINE: run wla ensure or wla serve first")
	}
	cli, _, err := ipc.EnsureRunning(o.desktopExe, o.launchState, o.initialMode)
	return cli, err
}

func printErr(opts globalOpts, err error) int {
	if opts.contract != "" || opts.jsonLines {
		return writeFailure(opts, err)
	}
	if opts.jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
	} else {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return 1
}

func printResult(opts globalOpts, data any, human func()) {
	if opts.jsonOut {
		if opts.contract != "" {
			data = contractEnvelope{SchemaVersion: "v1", OK: true, Data: data}
		}
		enc := json.NewEncoder(os.Stdout)
		if opts.contract == "" {
			enc.SetIndent("", "  ")
		}
		if err := enc.Encode(data); err != nil && opts.outputErr != nil {
			*opts.outputErr = err
		}
		return
	}
	if human != nil {
		human()
		return
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
}

func cmdVersion(opts globalOpts) int {
	info := map[string]any{
		"product":                  "webllm-local-agent",
		"displayName":              version.Name,
		"release":                  version.Release(),
		"cli":                      "wla",
		"version":                  version.NormalizedVersion(),
		"commit":                   version.NormalizedCommit(),
		"buildId":                  version.SourceBuild,
		"expectedExtensionBuildId": version.ExtensionBuild,
		"expectedExtensionVersion": version.ExpectedExtensionVersion,
	}
	printResult(opts, info, func() {
		fmt.Printf("%s %s (wla)\n", version.Name, version.Release())
	})
	return 0
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

var subcmdUsage = map[string]string{
	"run":               "wla run [flags] <prompt>\n\nRun a headless WebNeon SSH-Bridge (or --provider) turn. Use --ephemeral for one-shot tasks (auto-closes tab & archives session);\nuse --async with `wla jobs wait/logs` for long tasks, --read-only for session-scoped read-only review, and --pack/--attach-tree to preload context.",
	"chat":              "wla chat [flags] [prompt]\n\nManage 1v1 persistent conversations (aliases: ask). Pass --ephemeral for one-shot tasks (auto-closes tab & archives);\nfor named multi-turn sessions, run `wla sessions archive <actor>` or `wla sessions close <actor>` when done.",
	"sessions archive":  "wla sessions archive [--project ID] [--reason TEXT] <actor>\n\nClose the session's Chrome worker tab and move the conversation into SQLite archives.",
	"sessions close":    "wla sessions close [--project ID] <actor> | --idle N | --all\n\nClose idle Chrome worker tab(s) while preserving SQLite conversation history for instant resume.",
	"sessions prune":    "wla sessions prune [--project ID] [--idle 30] [--all] [--include-pinned]\n\nArchive cold sessions and reclaim idle Chrome worker tabs across all connected profiles.",
	"ext close":         "wla ext close [--slot SLOT | --idle 15 | --all] [--force]\n\nClose Chrome worker tabs/windows across all connected profiles (protects active workers by default).",
	"ps":                "wla ps [flags]\n\nShow currently active WebNeon/provider workers (session, accountId, turn, phase, ops, elapsed).",
	"status":            "wla status [--show-emails]\n\nUnified overview of daemon health, Chrome extension & profile connectivity, accounts, active workers, and recent jobs.",
	"jobs list":         "wla jobs list [--status running|completed|failed|canceled]",
	"jobs status":       "wla jobs status [--full] [--steps START-END] <job-id>",
	"jobs step":         "wla jobs step <job-id> <index | start-end>",
	"jobs logs":         "wla jobs logs [--since N] [--follow] [--poll MS] [--verbose] <job-id>",
	"jobs wait":         "wla jobs wait [--poll MS] [--timeout SEC] [--logs] [--verbose] <job-id>",
	"jobs resume":       "wla jobs resume [--prompt TEXT] [--async=true] [--max-turns N] [--out-report PATH] [--allow-concurrent] <job-id>",
	"jobs cancel":       "wla jobs cancel <job-id>",
	"accounts list":     "wla accounts list [--show-emails]",
	"accounts profiles": "wla accounts profiles [--show-emails]",
	"api":               "wla api [--list] | wla api <METHOD> <PATH> [JSON_BODY]",
}

type flagHelp struct{ text string }

func (h *flagHelp) Error() string { return h.text }

func flagSetHelp(fs *flag.FlagSet) error {
	var buf strings.Builder
	if header, ok := subcmdUsage[fs.Name()]; ok {
		fmt.Fprintf(&buf, "Usage:\n  %s\n\nFlags:\n", header)
	} else {
		fmt.Fprintf(&buf, "Usage:\n  wla %s [flags]\n\nFlags:\n", fs.Name())
	}
	fs.SetOutput(&buf)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
	return &flagHelp{text: buf.String()}
}

type isBoolFlag interface {
	IsBoolFlag() bool
}

// parseArgs parses flags even when interleaved after positional arguments
// (e.g. `wla project add C:\repo --name demo --mode ssh`), while respecting `--`.
func parseArgs(fs *flag.FlagSet, args []string) error {
	flagArgs := make([]string, 0, len(args))
	posArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(tok) < 2 || tok[0] != '-' {
			posArgs = append(posArgs, tok)
			continue
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(tok, "-"), "-")
		if trimmed == "" {
			posArgs = append(posArgs, tok)
			continue
		}
		name := trimmed
		hasEq := false
		if eqIdx := strings.IndexByte(trimmed, '='); eqIdx >= 0 {
			name = trimmed[:eqIdx]
			hasEq = true
		}
		f := fs.Lookup(name)
		if f == nil {
			flagArgs = append(flagArgs, tok)
			continue
		}
		flagArgs = append(flagArgs, tok)
		if hasEq {
			continue
		}
		if bf, ok := f.Value.(isBoolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 >= len(args) {
			return fmt.Errorf("flag needs an argument: %s", tok)
		}
		i++
		flagArgs = append(flagArgs, args[i])
	}
	reordered := flagArgs
	if len(posArgs) > 0 {
		reordered = append(reordered, "--")
		reordered = append(reordered, posArgs...)
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flagSetHelp(fs)
		}
		return err
	}
	return nil
}

func chineseGuidance() bool {
	lang := strings.ToLower(strings.TrimSpace(os.Getenv("WLA_LANG")))
	return lang == "zh" || strings.HasPrefix(lang, "zh-") || strings.HasPrefix(lang, "zh_")
}

func showHelp(opts globalOpts) int {
	const text = `WebNeon (wla) - Delegate a subtask to Neon in Chrome from a local agent.

Keep planning, verification and final decisions in the host agent.
The only recommended workflow is CLI delegation. Direct GUI chat is discouraged.

Usage:
  wla [--json | --contract v1] [--non-interactive] [--state-dir DIR] <command> [args...]
  --contract v1 returns one JSON envelope; jobs logs --jsonl streams structured events.
  Use -- to pass literal prompt tokens. First use: wla open, load the extension, sign in,
  scan and verify the chosen account, then check wla doctor --ready --preset review.
  wla init diagnoses incomplete setup without sending and can exit nonzero before verification.
  CLI tasks skip AGENTS.md by default. Add --with-agents to load rules at startup.
  Skill and tool access still follow the selected mode and preset.

Host agent example (PowerShell, service ready, workspace contains README.md):
  wla --contract v1 --non-interactive doctor --ready --preset review
  $key = [guid]::NewGuid().ToString()
  $key  # Save before submitting. Check each exit code before continuing.
  wla --contract v1 --non-interactive run --preset review --async --root . --request-id $key --budget 20m "Read README.md and list setup requirements."
  wla --contract v1 --non-interactive jobs wait --request-id $key --wait-timeout 2m
  Exit 4: wait again with the saved key. Exit 6: stop for review. Never resend an uncertain action.

Core Agent Commands:
  ask <prompt>        Send a prompt to WebNeon with local shell (SSH-Bridge) execution (-c/--continue, --project, --cwd, --mode)
  chat [prompt]       Manage 1v1 persistent conversations (--room, --actor, --ephemeral, --cwd, --mode, --list, --history, --abort)
  init                Check dependencies and print the next setup step (--self-test to send once)
  run <prompt>        Run a task (--preset ask|review|edit|shell, --dry-run, --budget 20m, --async, --request-id ID)
  tools <subcmd>      list | describe | validate | call
  ps                  Show active WebNeon/provider workers (session, accountId, turn, phase, ops, elapsed)
  jobs <subcmd>       list | get | status | step | logs | wait | artifacts | resume | cancel (get/wait/logs/artifacts accept --request-id ID)
  search <query>      Full-text search across active & archived SQLite WAL conversations

Projects, Sessions & pi-Style Extensions:
  project <subcmd>    list | add <dir> [--name] [--mode] | use <id> | show [id] | remove <id>
  sessions <subcmd>   list | archive <actor> | close <actor|--idle|--all> | prune [--idle 30] | fork | rename | pin/unpin | delete | archives | restore
  plugin <subcmd>     list | create <name> [--project] | enable/disable <name> | run-tool <tool> [json]
  prompt <subcmd>     list | show <name>  (Markdown templates in ~/.webllm/prompts/ & <project>/.webllm/prompts/)
  provider <subcmd>   list | add <id> --kind openai|anthropic|gemini|ollama | remove <id> | default <id|none>
  security <subcmd>   status | set --mode auto|ask|read-only | approvals | approve/deny <id>
  mcp <subcmd>        list | add <name> | remove <name> | tools <server> | call <server>.<tool> [json]
  subagent <subcmd>   list | spawn [--role R] [--read-only] [--isolate worktree] <prompt> | cancel <id>
  rollback [cp-id]    Restore files modified in a turn checkpoint (--list to inspect; new files go to Recycle Bin)

Account Slots & Chrome Extension:
  accounts <subcmd>   list | profiles | launch-profile <id> | scan | probe | active | switch | clear-cooldown | policy | add | delete | open | export | import | bind | release
  ext <subcmd>        status | close [--slot|--idle|--all] | auth [show|generate|set <tok>|clear] | reset-origin | clear-alerts

Rules, Skills & Diagnostics:
  rules get|set       Inspect or edit ~/.webllm/AGENTS.md, project AGENTS.md, or per-agent rules
  skill <subcmd>      list | read <name> | roots [list|add <dir>|rm <dir>]
  status              Unified overview: daemon, extension/profiles, accounts, active workers & recent jobs
  doctor [--ready]    Check daemon, extension, accounts and SQLite; --ready checks admission for a preset

Desktop & Daemon Control:
  serve               Run headless HTTP (127.0.0.1:7543) + Extension WS (127.0.0.1:17325) daemon
  open                Bring up or launch the Windows Desktop app (wla-desktop.exe)
  ensure              Ensure background desktop or daemon is running
  mode <mode>         Switch window mode: windowed | borderless | bordered
  topmost on|off      Toggle always-on-top desktop window
  prefs               Get or update desktop UI preferences (--theme, --lang, --topmost)
  update check        Check for newer releases & extension version match
  api <M> <PATH>      Raw authenticated HTTP call to local wla server (use wla api --list to discover routes)
  quit                Gracefully stop the running wla-desktop / wla serve instance
  version             Print version and expected Chrome extension version
`
	printResult(opts, map[string]string{"help": text}, func() {
		if chineseGuidance() {
			fmt.Println("WebNeon \u5feb\u901f\u5165\u95e8")
			fmt.Println("  wla open     \u6253\u5f00\u6865\u63a5\u5411\u5bfc\uff0c\u52a0\u8f7d\u6269\u5c55\u3001\u767b\u5f55\u3001\u626b\u63cf\u5e76\u68c0\u67e5\u8d26\u53f7\u3002")
			fmt.Println("  wla init     \u67e5\u770b\u4e0b\u4e00\u6b65\uff0c\u4e0d\u53d1\u9001\u6d88\u606f\u3002--self-test \u4f1a\u771f\u5b9e\u53d1\u9001\u4e00\u6b21\u3002")
			fmt.Println("  wla prefs --lang auto|zh|en    \u5207\u6362\u684c\u9762\u754c\u9762\u8bed\u8a00\u3002")
			fmt.Println("  \u8bf7\u7531\u672c\u5730\u4e3b Agent \u59d4\u6d3e\u5e76\u590d\u6838\u4efb\u52a1\u3002\u9000\u51fa\u7801 4 \u4ec5\u7ee7\u7eed\u7b49\u5f85\uff0c6 \u4ec5\u6838\u5bf9\u539f\u56de\u6267\uff0c\u4e0d\u8981\u91cd\u53d1\u3002")
		}
		fmt.Print(text)
	})
	return 0
}
