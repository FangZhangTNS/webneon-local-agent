package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/shellbridge"
	"webllm-local-agent/internal/state"
)

// DoJSON retains only a short HTTP error preview. Read once so a long failure
// keeps its structured diagnostics without repeating a side-effecting POST.
func postTurn(opts globalOpts, cli *ipc.Client, path string, body, out any) error {
	raw, status, err := cli.DoRaw(http.MethodPost, path, body)
	if err != nil {
		return err
	}
	var env struct {
		OK    bool               `json:"ok"`
		Data  json.RawMessage    `json:"data"`
		Error *protocol.APIError `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("HTTP %d invalid response: %w", status, err)
	}
	if !env.OK || status < 200 || status >= 300 {
		failure := &ipc.HTTPError{StatusCode: status}
		if env.Error != nil {
			failure.Code, failure.Message = env.Error.Code, env.Error.Message
		}
		if opts.contract == "v1" {
			return contractFailure(failure, env.Data)
		}
		if len(env.Data) != 0 && opts.jsonOut {
			return emitJSONErrorWithData(opts, failure.Error(), env.Data, nil)
		}
		return failure
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("decode response data: %w", err)
	}
	if direct, ok := out.(*protocol.DirectSendResponse); ok && direct.Error != "" && opts.jsonOut {
		return emitJSONErrorWithData(opts, direct.Error, env.Data, nil)
	}
	return nil
}

func parseTimeoutSecondsFlag(raw string) int {
	if strings.TrimSpace(raw) == "0" {
		return 0
	}
	d, err := runDuration("timeout", raw)
	if err != nil || d == 0 {
		return 0
	}
	return max(1, int(d/time.Second))
}

func reportOutputPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	path, err := filepath.Abs(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("INVALID_INPUT: --out-report: %w", err)
	}
	if info, statErr := os.Stat(path); statErr == nil && !info.Mode().IsRegular() {
		return "", fmt.Errorf("INVALID_INPUT: --out-report must name a file")
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return "", fmt.Errorf("INVALID_INPUT: --out-report: %w", statErr)
	}
	return path, nil
}

const withAgentsHelp = "use --with-agents to load AGENTS.md at startup (default: off; skills and permissions unchanged)"

func checkAgentSupport(cli *ipc.Client, tracked bool) error {
	health, err := cli.Health()
	if err != nil {
		return err
	}
	if tracked && health["cliContract"] != "v1" {
		return fmt.Errorf("CONTRACT_UNSUPPORTED: this run requires a service advertising cliContract v1")
	}
	if health["agentRulesOption"] != true {
		return fmt.Errorf("CONTRACT_UNSUPPORTED: the service cannot select AGENTS.md injection; start the service from the same WebNeon package")
	}
	return nil
}

func cmdChat(opts globalOpts, args []string) error {
	// Sub-actions: `wla chat archives` / `wla chat restore <id>`
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "archives":
			cli, err := opts.client()
			if err != nil {
				return err
			}
			var res protocol.DirectArchivesResponse
			if err := cli.DoJSON(http.MethodGet, "/api/direct/archives", nil, &res); err != nil {
				return err
			}
			printResult(opts, res, func() {
				fmt.Printf("Archived conversations: %d\n", res.Total)
				for _, g := range res.Groups {
					fmt.Printf("\n[%s] (%d)\n", g.ProjectLabel, g.Count)
					for _, it := range g.Items {
						fmt.Printf("  %-26s  actor=%-14s  msgs=%-3d  %s\n", it.ID, it.Actor, it.MessageCount, it.ArchivedAt)
					}
				}
			})
			return nil
		case "restore":
			if len(args) < 2 {
				return fmt.Errorf("usage: wla chat restore <archive-id>")
			}
			cli, err := opts.client()
			if err != nil {
				return err
			}
			var res protocol.DirectHistoryResponse
			if err := cli.DoJSON(http.MethodPost, "/api/direct/archives/restore", map[string]string{"id": args[1]}, &res); err != nil {
				return err
			}
			printResult(opts, res, func() {
				fmt.Printf("Restored conversation actor=%s (%d messages)\n", res.Session.Actor, len(res.Messages))
			})
			return nil
		}
	}

	fs := newFlagSet("chat")
	withAgents := fs.Bool("with-agents", false, withAgentsHelp)
	actor := fs.String("actor", "", "conversation name / agent alias (default: web-gemini, or most recent with -c)")
	room := fs.String("room", "", "exact logical workspace or room ID (use --project to resolve display names)")
	projectFlag := fs.String("project", "", "project ID or name")
	cont := fs.Bool("continue", false, "continue the most recently updated session")
	contShort := fs.Bool("c", false, "shorthand for --continue")
	cwd := fs.String("cwd", "", "working directory for local shell execution")
	mode := fs.String("mode", "", "bridge mode: ssh | sandbox (sandbox defaults to clean prompt without local bridge injection)")
	accountFlag := fs.String("account", "", "explicit WebNeon account slot ID (e.g. acct-u2)")
	clean := fs.Bool("clean", false, "disable local AGENTS.md / bridge / skill-list bootstrap injection for isolated blind-review sessions")
	noBootstrap := fs.Bool("no-bootstrap", false, "alias for --clean")
	transcodeAudio := fs.String("transcode-audio", "", "auto-transcode audio uploads (.wav/.flac/.ogg/.m4a) via ffmpeg on turn-1 & @@UPLOAD: mp3 | wav | none")
	restrictRoot := fs.Bool("restrict-root", false, "enforce strict workspace root containment (blocks external paths, .. escapes, and home-dir leaks in @@SH/@@UPLOAD)")
	jail := fs.Bool("jail", false, "alias for --restrict-root")
	outReport := fs.String("out-report", "", "optional file path to write final assistant reply")
	providerFlag := fs.String("provider", "", "optional outbound LLM provider ID (uses native tool calling instead of webllm)")
	modelFlag := fs.String("model", "", "optional model override when using --provider")
	newSess := fs.Bool("new", false, "start a fresh session")
	ephemeral := fs.Bool("ephemeral", false, "isolate a one-shot session and auto-close its Chrome tab + archive on finish")
	list := fs.Bool("list", false, "list all active conversations")
	history := fs.Bool("history", false, "show message history for --actor")
	limit := fs.Int("limit", 0, "return only the last N messages when using --history")
	tail := fs.Int("tail", 0, "alias for --limit when using --history")
	abort := fs.Bool("abort", false, "abort active turn for --actor")
	stdin := fs.Bool("stdin", false, "read UTF-8 prompt from stdin")
	promptFile := fs.String("prompt-file", "", "read a UTF-8 prompt file relative to the current directory, instead of arguments or --stdin")
	maxTurns := fs.Int("max-turns", 0, "maximum SSH-Bridge tool turns")
	stepTimeout := fs.String("step-timeout", "", "per-tool time limit in whole seconds (e.g. 45s, 2m; shell default 120s)")
	idleTimeout := fs.String("idle-timeout", "", "kill silent @@SH command after duration with no output (e.g. 30s; default disabled)")
	timeoutSec := fs.Int("timeout", 900, "request timeout in seconds")
	var files stringSliceFlag
	fs.Var(&files, "file", "attach local file path (repeatable)")

	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := checkRunInputs(fs, *timeoutSec); err != nil {
		return err
	}
	if *withAgents && (*clean || *noBootstrap) {
		return fmt.Errorf("INVALID_ARGS: --with-agents conflicts with --clean and --no-bootstrap")
	}
	var prompt string
	if !*list && !*history && !*abort {
		var err error
		prompt, _, err = readRunPrompt(fs, *stdin, *promptFile, opts.nonInteractive, opts.contract == "v1")
		if err != nil {
			return err
		}
	} else if *promptFile != "" || (opts.contract == "v1" && (*stdin || fs.NArg() > 0)) {
		return fmt.Errorf("INVALID_INPUT: --list, --history and --abort do not accept a prompt")
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *timeoutSec > 0 {
		cli.SetTimeout(time.Duration(*timeoutSec) * time.Second)
	}

	resolvedRoom := strings.TrimSpace(*projectFlag)
	explicitRoom := resolvedRoom != "" || strings.TrimSpace(*room) != ""
	if resolvedRoom == "" {
		resolvedRoom = strings.TrimSpace(*room)
	}
	if !*list && resolvedRoom == "" {
		var activeProj protocol.Project
		if err := cli.DoJSON(http.MethodGet, "/api/projects/active", nil, &activeProj); err != nil {
			return err
		}
		resolvedRoom = protocol.NormalizeTaskID(activeProj.ID)
	} else if !*list && strings.TrimSpace(*projectFlag) != "" {
		var projects protocol.ProjectsListResponse
		if err := cli.DoJSON(http.MethodGet, "/api/projects", nil, &projects); err != nil {
			return err
		}
		p, ok, err := state.MatchProject(projects.Projects, resolvedRoom)
		if err != nil {
			return err
		}
		if ok {
			resolvedRoom = p.ID
		}
	}
	resolvedActor := strings.TrimSpace(*actor)
	if !*list && resolvedActor == "" && (*cont || *contShort) {
		var listRes protocol.DirectSessionsResponse
		if err := cli.DoJSON(http.MethodGet, "/api/direct/sessions", nil, &listRes); err != nil {
			return err
		}
		global := !explicitRoom && resolvedRoom == protocol.DefaultTaskID
		var best protocol.DirectSession
		for _, s := range listRes.Sessions {
			if s.Actor == "" || (!global && s.Room != resolvedRoom) {
				continue
			}
			if best.Actor == "" || s.UpdatedAt > best.UpdatedAt || s.UpdatedAt == best.UpdatedAt && s.Key < best.Key {
				best = s
			}
		}
		if best.Actor == "" {
			return fmt.Errorf("SESSION_NOT_FOUND: no conversation to continue in %q", resolvedRoom)
		}
		resolvedActor, resolvedRoom = best.Actor, best.Room
	}
	if resolvedActor == "" {
		resolvedActor = "web-gemini"
	}
	*room = resolvedRoom
	*actor = resolvedActor

	if *list {
		var res protocol.DirectSessionsResponse
		if err := cli.DoJSON(http.MethodGet, "/api/direct/sessions", nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			if len(res.Sessions) == 0 {
				fmt.Println("No conversations yet. Run `wla ask \"hello\"` to start.")
				return
			}
			for _, s := range res.Sessions {
				fmt.Printf("%-18s  mode=%-7s  msgs=%-3d  status=%-12s  cwd=%s\n",
					s.Actor, s.Mode, s.MessageCount, s.OnlineStatus, s.CWD)
			}
		})
		return nil
	}

	if *history {
		q := url.Values{}
		q.Set("room", *room)
		q.Set("actor", *actor)
		histLimit := *limit
		if histLimit <= 0 && *tail > 0 {
			histLimit = *tail
		}
		if histLimit > 0 {
			q.Set("limit", strconv.Itoa(histLimit))
		}
		var res protocol.DirectHistoryResponse
		if err := cli.DoJSON(http.MethodGet, "/api/direct/history?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Session %s:%s (mode=%s, running=%v, cwd=%s, msgs=%d)\n",
				res.Session.Room, res.Session.Actor, res.Session.Mode, res.Session.Running, res.Session.CWD, len(res.Messages))
			for _, m := range res.Messages {
				if m.Retracted {
					continue
				}
				fmt.Printf("\n[%s] %s\n", strings.ToUpper(m.Role), m.Timestamp)
				for _, st := range m.Steps {
					printDirectStepLine(st)
				}
				if strings.TrimSpace(m.Content) != "" {
					fmt.Println(m.Content)
				}
				if strings.TrimSpace(m.Error) != "" {
					fmt.Printf("(error: %s)\n", m.Error)
				}
			}
			if res.Session.Running || len(res.LiveSteps) > 0 || strings.TrimSpace(res.LiveDelta) != "" {
				fmt.Printf("\n[IN-FLIGHT] running=%v  liveSteps=%d\n", res.Session.Running, len(res.LiveSteps))
				for _, st := range res.LiveSteps {
					printDirectStepLine(st)
				}
				if strings.TrimSpace(res.LiveDelta) != "" {
					fmt.Printf("  delta: %s\n", strings.TrimSpace(res.LiveDelta))
				}
			}
		})
		return nil
	}

	if *abort {
		var res protocol.DirectAbortResponse
		if err := cli.DoJSON(http.MethodPost, "/api/direct/abort", protocol.DirectAbortRequest{
			Room:  *room,
			Actor: *actor,
		}, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			fmt.Printf("Abort delivered for %s (aborted=%v)\n", res.Actor, res.Aborted)
		})
		return nil
	}

	if err := checkAgentSupport(cli, false); err != nil {
		return err
	}
	// Slash command routing (/clear, /compact, /fork, /undo, /rename, /archive, /cwd, /mode, /export, /help, or custom /<plugin-or-prompt>)
	if strings.HasPrefix(prompt, "/") {
		var res protocol.DirectCommandResponse
		if err := cli.DoJSON(http.MethodPost, "/api/direct/command", protocol.DirectCommandRequest{
			Room:    *room,
			Actor:   *actor,
			Command: prompt,
		}, &res); err != nil {
			return err
		}
		builtinCmds := map[string]bool{
			"/clear": true, "/new": true, "/reset": true, "/compact": true, "/fork": true,
			"/cwd": true, "/cd": true, "/mode": true, "/provider": true, "/backend": true,
			"/policy": true, "/security": true, "/rollback": true, "/abort": true, "/stop": true,
			"/undo": true, "/retract": true, "/rename": true, "/archive": true, "/export": true, "/help": true,
		}
		cmdTok := strings.ToLower(strings.Fields(prompt)[0])
		if builtinCmds[cmdTok] || res.LocalOnly {
			printResult(opts, res, func() {
				fmt.Println(res.Output)
				if res.Markdown != "" {
					fmt.Println("\n" + res.Markdown)
				}
			})
			return nil
		}
		// Custom Plugin Command or Prompt Template expanded -> fall through and send as prompt!
		prompt = res.Output
		if res.Markdown != "" && *mode == "" {
			*mode = res.Markdown
		}
	}

	callerCWD, _ := os.Getwd()
	if dir := strings.TrimSpace(*cwd); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("INVALID_INPUT: --cwd: %w", err)
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return fmt.Errorf("INVALID_INPUT: --cwd requires an existing directory: %s", abs)
		}
		*cwd = abs
	}
	attachments := make([]string, 0, len(files))
	for _, f := range files {
		if abs, aErr := filepath.Abs(f); aErr == nil {
			attachments = append(attachments, abs)
		} else {
			attachments = append(attachments, f)
		}
	}
	attachments, err = prepareAudioAttachments(attachments, *transcodeAudio)
	if err != nil {
		return err
	}

	backendVal := ""
	if p := strings.TrimSpace(*providerFlag); p != "" {
		if strings.EqualFold(p, protocol.BackendWebLLM) {
			backendVal = protocol.BackendWebLLM
		} else {
			backendVal = "provider:" + strings.TrimPrefix(strings.TrimPrefix(p, "provider:"), "PROVIDER:")
		}
	}
	var res protocol.DirectSendResponse
	if err := postTurn(opts, cli, "/api/direct/send", protocol.DirectSendRequest{
		Room:           *room,
		Actor:          *actor,
		Message:        prompt,
		Attachments:    attachments,
		Backend:        backendVal,
		Model:          strings.TrimSpace(*modelFlag),
		AccountID:      strings.TrimSpace(*accountFlag),
		Clean:          *clean || *noBootstrap,
		WithAgents:     withAgents,
		CWD:            *cwd,
		CallerCWD:      callerCWD,
		Mode:           *mode,
		NewSession:     *newSess,
		Ephemeral:      *ephemeral,
		Wait:           true,
		MaxTurns:       *maxTurns,
		StepTimeoutSec: parseTimeoutSecondsFlag(*stepTimeout),
		IdleTimeoutSec: parseTimeoutSecondsFlag(*idleTimeout),
		RestrictRoot:   *restrictRoot || *jail,
		TranscodeAudio: strings.TrimSpace(*transcodeAudio),
	}, &res); err != nil {
		return err
	}
	if res.Error != "" {
		return emitJSONErrorWithData(opts, res.Error, res, func() {
			fmt.Fprintln(os.Stderr, "turn error:", res.Error)
		})
	}
	if res.Assistant == nil || (!res.Aborted && strings.TrimSpace(res.Assistant.Content) == "") {
		errMsg := "EMPTY_REPLY: assistant returned an empty 0-byte response"
		return emitJSONErrorWithData(opts, errMsg, res, func() {
			fmt.Fprintln(os.Stderr, "turn error:", errMsg)
		})
	}
	if strings.TrimSpace(*outReport) != "" && res.Assistant != nil && strings.TrimSpace(res.Assistant.Content) != "" {
		if abs, aErr := filepath.Abs(*outReport); aErr == nil {
			_ = os.MkdirAll(filepath.Dir(abs), 0o755)
			_ = os.WriteFile(abs, []byte(strings.TrimSpace(res.Assistant.Content)+"\n"), 0o644)
		}
	}
	printResult(opts, res, func() {
		if res.Assistant != nil {
			if len(res.Assistant.Steps) > 0 {
				fmt.Fprintf(os.Stderr, "[wla] executed %d shell/tool step(s) in %dms\n", len(res.Assistant.Steps), res.Assistant.ElapsedMs)
			}
			fmt.Println(res.Assistant.Content)
		}
	})
	return nil
}

func printDirectStepLine(st protocol.DirectStep) {
	label := strings.TrimSpace(st.Op)
	if label == "" {
		label = st.Kind
	}
	status := "ok"
	if !st.OK {
		status = fmt.Sprintf("fail(exit=%d)", st.ExitCode)
	}
	cmd := strings.TrimSpace(st.Command)
	if len(cmd) > 120 {
		cmd = cmd[:117] + "..."
	}
	if cmd != "" {
		fmt.Printf("  step [%s] %s (%s, %dms)\n", label, cmd, status, st.ElapsedMs)
	} else {
		fmt.Printf("  step [%s] (%s, %dms)\n", label, status, st.ElapsedMs)
	}
}

func cmdRun(opts globalOpts, args []string) error {
	fs := newFlagSet("run")
	withAgents := fs.Bool("with-agents", false, withAgentsHelp)
	preset := fs.String("preset", "", "review | edit | ask (isolated sandbox; review/ask read-only) | shell (SSH bridge)")
	dryRun := fs.Bool("dry-run", false, "preview resolved inputs and tools offline without submitting, packing to disk or transcoding")
	budget := fs.String("budget", "", "server time budget including queueing (e.g. 20m), exclusive with --deadline-unix-ms")
	waitTimeout := fs.String("wait-timeout", "", "limit client observation only (e.g. 30s); cannot be used with --async")
	promptFile := fs.String("prompt-file", "", "read a UTF-8 prompt file relative to the current directory, instead of arguments or --stdin")
	resultSchema := fs.String("result-schema", "", "validate final JSON locally: json, schema file or inline JSON Schema subset (type, properties, required, additionalProperties, items, enum, const); synchronous only")
	root := fs.String("root", "", "workspace root directory (defaults to current dir)")
	actor := fs.String("actor", "web-gemini", "agent name (use distinct --actor or --ephemeral for concurrent runs)")
	room := fs.String("room", protocol.DefaultTaskID, "room/session key (isolates session together with --actor)")
	slot := fs.String("slot", "", "optional explicit Chrome worker slot (incompatible with --preset)")
	accountFlag := fs.String("account", "", "explicit WebNeon account slot ID (e.g. acct-u2)")
	mode := fs.String("mode", "ssh", "bridge mode: ssh | sandbox (sandbox defaults to clean prompt without local bridge injection)")
	providerFlag := fs.String("provider", "", "optional outbound LLM provider ID (uses native tool calling instead of webllm)")
	modelFlag := fs.String("model", "", "optional model override when using --provider")
	readOnly := fs.Bool("read-only", false, "session-scoped read-only guardrail (blocks writes/mutating commands without changing global security mode)")
	restrictRoot := fs.Bool("restrict-root", false, "enforce strict workspace root containment (blocks external paths, .. escapes, and home-dir leaks in @@SH/@@UPLOAD)")
	jail := fs.Bool("jail", false, "alias for --restrict-root")
	clean := fs.Bool("clean", false, "disable local AGENTS.md / bridge / skill-list bootstrap injection for isolated blind-review sessions")
	noBootstrap := fs.Bool("no-bootstrap", false, "alias for --clean")
	transcodeAudio := fs.String("transcode-audio", "", "auto-transcode audio uploads (.wav/.flac/.ogg/.m4a) via ffmpeg on turn-1 & @@UPLOAD: mp3 | wav | none")
	steer := fs.Bool("steer", false, "continue existing Chrome worker tab")
	async := fs.Bool("async", false, "start asynchronously and return jobId immediately (track with wla jobs status/logs/wait)")
	requestID := fs.String("request-id", "", "unique idempotency key for --async or tracked runs (automatic in v1); reuse only with the identical request")
	probeLanes := fs.Int("probe-lanes", 0, "isolated read-only capacity experiment (2 or 4)")
	deadline := fs.String("deadline-unix-ms", "", "absolute UTC server cutoff in Unix milliseconds, including slot wait")
	ephemeral := fs.Bool("ephemeral", false, "auto-isolate a temporary actor/slot to avoid 409 collisions on concurrent runs and close tab on finish")
	allowConcurrent := fs.Bool("allow-concurrent", false, "legacy compatibility flag (concurrency up to maxConcurrentPerAccount is now enabled by default)")
	serialAccount := fs.Bool("serial-account", false, "serialize runs on the same account (reject with 409 ACCOUNT_BUSY if target account already has an active worker)")
	waitSlot := fs.String("wait-slot", "", "if target account is at capacity, queue and wait up to duration before returning ACCOUNT_BUSY (e.g. 15m or 300)")
	attachTree := fs.Bool("attach-tree", false, "prepend a compact workspace file tree to the first prompt to avoid opening find/ls turns")
	stdin := fs.Bool("stdin", false, "read UTF-8 prompt from stdin instead of arguments or --prompt-file")
	maxTurns := fs.Int("max-turns", 0, "maximum SSH-Bridge turns")
	stepTimeout := fs.String("step-timeout", "", "per-@@SH command timeout (e.g. 45s, 2m, or seconds; default 120s)")
	idleTimeout := fs.String("idle-timeout", "", "kill silent @@SH command after duration with no output (e.g. 30s; default disabled)")
	outReport := fs.String("out-report", "", "optional summary file (relative to caller; also writes status: partial on failure)")
	timeoutSec := fs.Int("timeout", 900, "HTTP request timeout in seconds")
	var files stringSliceFlag
	fs.Var(&files, "file", "attach file relative to current directory in turn 1 (repeatable)")
	var packs stringSliceFlag
	fs.Var(&packs, "pack", "pack file/dir/glob relative to workspace root into a turn-1 bundle (repeatable or comma-separated)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if err := checkRunInputs(fs, *timeoutSec); err != nil {
		return err
	}
	if *withAgents && (*clean || *noBootstrap || *probeLanes != 0) {
		return fmt.Errorf("INVALID_ARGS: --with-agents conflicts with --clean, --no-bootstrap and --probe-lanes")
	}
	if *maxTurns < 0 || *maxTurns > shellbridge.HardMaxTurns && (opts.contract != "" || *preset != "") {
		return fmt.Errorf("INVALID_ARGS: --max-turns must be between 0 and %d", shellbridge.HardMaxTurns)
	}
	if *probeLanes != 0 && *probeLanes != 2 && *probeLanes != 4 {
		return fmt.Errorf("INVALID_PROBE: --probe-lanes requires 2 or 4")
	}
	if *async && (*waitTimeout != "" || *resultSchema != "") {
		return fmt.Errorf("INVALID_ARGS: --wait-timeout and --result-schema require synchronous run")
	}
	if *budget != "" && *deadline != "" {
		return fmt.Errorf("INVALID_DURATION: --budget and --deadline-unix-ms are mutually exclusive")
	}
	budgetDuration, err := runDuration("budget", *budget)
	if err != nil {
		return err
	}
	wait, err := runDuration("wait-timeout", *waitTimeout)
	if err != nil {
		return err
	}
	var deadlineMs int64
	if *deadline != "" {
		ms, parseErr := strconv.ParseInt(*deadline, 10, 64)
		if parseErr != nil || ms <= 0 || ms > time.Now().Add(time.Duration(1<<63-1)).UnixMilli() {
			return fmt.Errorf("INVALID_DURATION: --deadline-unix-ms requires a positive in-range UTC Unix timestamp in milliseconds")
		}
		deadlineMs = ms
	}
	requiresV1 := opts.nonInteractive || *preset != "" || *budget != ""
	tracked := opts.contract == "v1" || requiresV1 || *waitTimeout != "" || *resultSchema != "" || *promptFile != ""
	if *requestID != "" && ((!*async && !tracked) || len(*requestID) > 256 || strings.ContainsAny(*requestID, "\r\n\x00")) {
		return fmt.Errorf("INVALID_INPUT: --request-id requires --async or a tracked run and a single line of at most 256 bytes")
	}
	*requestID = strings.TrimSpace(*requestID)
	*mode = strings.ToLower(strings.TrimSpace(*mode))
	*preset = strings.ToLower(strings.TrimSpace(*preset))
	if *preset != "" {
		var slotSet bool
		fs.Visit(func(f *flag.Flag) { slotSet = slotSet || f.Name == "slot" })
		if slotSet {
			return fmt.Errorf("INVALID_PRESET: --slot conflicts with --preset %s", *preset)
		}
	}
	if err := applyRunPreset(fs, *preset, mode, ephemeral, clean, restrictRoot, readOnly, *steer); err != nil {
		return err
	}
	*transcodeAudio, err = shellbridge.NormalizeTranscodeAudioMode(*transcodeAudio)
	if err != nil {
		return err
	}
	validate, schemaSource, err := loadRunSchema(*resultSchema)
	if err != nil {
		return err
	}
	wsRoot := strings.TrimSpace(*root)
	if wsRoot == "" {
		wsRoot = "."
	}
	ws, err := shellbridge.NewWorkspace(wsRoot)
	if err != nil {
		return fmt.Errorf("INVALID_ROOT: %w", err)
	}
	// The service may run from a different directory, including for legacy runs.
	wsRoot = ws.Root
	if *outReport != "" {
		*outReport, err = reportOutputPath(*outReport)
		if err != nil {
			return err
		}
	}
	prompt, source, err := readRunPrompt(fs, *stdin, *promptFile, opts.nonInteractive, tracked || *dryRun)
	if err != nil {
		return err
	}
	if *attachTree {
		if tree := buildWorkspaceTree(wsRoot, defaultTreeMaxLines); tree != "" {
			prompt = tree + "\n" + prompt
		}
	}

	provider := strings.TrimSpace(*providerFlag)
	native := provider != "" && !strings.EqualFold(provider, protocol.BackendWebLLM)
	inputs, err := resolveRunFiles(ws.Root, files, packs, *transcodeAudio, tracked || *dryRun || *requestID != "", (*restrictRoot || *jail) && (tracked || *dryRun), native)
	if err != nil {
		return fmt.Errorf("INVALID_INPUT: %w", err)
	}
	// Legacy capacity probes keep the original path array. The service binds
	// their contents when claiming the request, as it does for old clients.
	bindFiles := tracked || (*requestID != "" && *probeLanes == 0)
	body := map[string]any{
		"room":            *room,
		"actor":           *actor,
		"slot":            *slot,
		"accountId":       strings.TrimSpace(*accountFlag),
		"root":            wsRoot,
		"prompt":          prompt,
		"attachments":     inputs.submissionAttachments(bindFiles),
		"mode":            *mode,
		"provider":        provider,
		"model":           strings.TrimSpace(*modelFlag),
		"readOnly":        *readOnly,
		"restrictRoot":    *restrictRoot || *jail,
		"transcodeAudio":  strings.TrimSpace(*transcodeAudio),
		"clean":           *clean || *noBootstrap,
		"withAgents":      *withAgents,
		"steer":           *steer,
		"async":           *async || tracked,
		"requestId":       strings.TrimSpace(*requestID),
		"probeLanes":      *probeLanes,
		"deadlineUnixMs":  deadlineMs,
		"ephemeral":       *ephemeral,
		"allowConcurrent": *allowConcurrent,
		"waitSlotSec":     parseTimeoutSecondsFlag(*waitSlot),
		"maxTurns":        *maxTurns,
		"stepTimeoutSec":  parseTimeoutSecondsFlag(*stepTimeout),
		"idleTimeoutSec":  parseTimeoutSecondsFlag(*idleTimeout),
		"outReport":       *outReport,
	}
	if *serialAccount {
		body["serialAccount"] = true
	}
	if *preset != "" {
		body["preset"] = *preset
	}
	if budgetDuration > 0 {
		body["budgetMs"] = budgetDuration.Milliseconds()
	}
	if opts.nonInteractive {
		body["nonInteractive"] = true
	}
	if err := checkRunSize(body); err != nil {
		return err
	}
	if *dryRun {
		printRunPreview(opts, body, inputs, source, schemaSource, *attachTree, *async, wait, *timeoutSec)
		return nil
	}
	if tracked {
		if *requestID == "" {
			*requestID = "run-" + ipc.NewToken()
			body["requestId"] = *requestID
		}
		if err := saveRunReceipt(body, inputs.manifest); err != nil {
			return fmt.Errorf("RECEIPT_WRITE_FAILED: %w", err)
		}
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *timeoutSec > 0 {
		cli.SetTimeout(time.Duration(*timeoutSec) * time.Second)
	}
	if err := checkAgentSupport(cli, tracked); err != nil {
		return err
	}
	if _, err := prepareAudioAttachments(inputs.paths, *transcodeAudio); err != nil {
		return err
	}
	if err := checkRunSize(body); err != nil {
		return err
	}
	var res map[string]any
	if err := postTurn(opts, cli, "/api/bridge/run", body, &res); err != nil {
		if _, versioned := body["attachments"].(shellbridge.AttachmentInputs); versioned && legacyAttachmentError(err) {
			return fmt.Errorf("CONTRACT_UNSUPPORTED: start the service from the same WebNeon package to submit verified attachments")
		}
		return runSubmitError(opts, tracked, *requestID, err)
	}
	if tracked {
		id, _ := res["id"].(string)
		if strings.TrimSpace(id) == "" || res["requestId"] != *requestID {
			return runSubmitError(opts, true, *requestID, fmt.Errorf("missing job ID or mismatched request ID"))
		}
		if !*async {
			observeTimeout := wait
			if observeTimeout == 0 && *timeoutSec > 0 {
				observeTimeout = time.Duration(*timeoutSec) * time.Second
			}
			return observeJob(opts, cli, url.Values{"id": {id}}, *requestID, observeTimeout, time.Second, false, false, validate)
		}
	}
	if *async {
		printResult(opts, res, func() {
			id, _ := res["id"].(string)
			rName, _ := res["room"].(string)
			aName, _ := res["actor"].(string)
			slotName, _ := res["slot"].(string)
			status, _ := res["status"].(string)
			fmt.Printf("Job started: %s  status=%s  session=%s:%s  slot=%s\n", id, status, rName, aName, slotName)
			fmt.Printf("Inspect: wla jobs status %s | wla jobs logs %s --follow | wla jobs wait %s\n", id, id, id)
		})
		return nil
	}
	summary, _ := res["summary"].(string)
	lastReply, _ := res["lastReply"].(string)
	if strings.TrimSpace(summary) == "" && strings.TrimSpace(lastReply) == "" {
		return fmt.Errorf("EMPTY_REPLY: WebNeon returned an empty 0-byte response")
	}
	printResult(opts, res, func() {
		if strings.TrimSpace(summary) != "" {
			fmt.Println(summary)
		} else {
			fmt.Println(lastReply)
		}
	})
	return nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("a non-empty path is required")
	}
	*s = append(*s, v)
	return nil
}
