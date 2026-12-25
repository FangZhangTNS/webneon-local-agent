package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"webllm-local-agent/internal/ipc"
	"webllm-local-agent/internal/protocol"
	"webllm-local-agent/internal/server"
)

type cliActiveWorker = server.ActiveWorkerInfo
type cliBridgeJob = server.BridgeJobSnapshot
type cliBridgeJobLog = server.BridgeJobLogEntry

func flattenCLIInline(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 {
		return flat
	}
	r := []rune(flat)
	if len(r) <= maxRunes {
		return flat
	}
	return string(r[:maxRunes-1]) + "…"
}

func isNoisyJobLog(l cliBridgeJobLog) bool {
	if l.Stream != "stdout" {
		return false
	}
	msg := strings.TrimSpace(l.Message)
	return strings.HasPrefix(msg, "poll diag ") || strings.HasPrefix(msg, "step: ")
}

func cmdPS(opts globalOpts, args []string) error {
	fs := newFlagSet("ps")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var res struct {
		Workers []cliActiveWorker `json:"workers"`
		Count   int               `json:"count"`
	}
	if err := cli.DoJSON(http.MethodGet, "/api/workers", nil, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		if len(res.Workers) == 0 {
			fmt.Println("No active WebNeon workers.")
			return
		}
		fmt.Printf("%-6s  %-14s  %-26s  %-14s  %-4s  %-16s  %-4s  %-8s  %s\n",
			"ID", "KIND", "SESSION", "ACCOUNT", "TURN", "PHASE", "OPS", "ELAPSED", "DETAIL/LAST_STEP")
		for _, w := range res.Workers {
			acct := w.AccountID
			if acct == "" {
				acct = "-"
			}
			if w.HasAuthUser && w.AuthUser != nil {
				acct = fmt.Sprintf("%s(u/%d)", acct, *w.AuthUser)
			}
			note := w.LastStep
			if note == "" {
				note = w.Detail
			}
			if w.JobID != "" {
				if note != "" {
					note = fmt.Sprintf("job=%s %s", w.JobID, note)
				} else {
					note = "job=" + w.JobID
				}
			}
			fmt.Printf("%-6s  %-14s  %-26s  %-14s  %-4d  %-16s  %-4d  %-8s  %s\n",
				w.ID, w.Kind, w.SessionKey, acct, w.Turn, w.Phase, w.OpsExecuted, formatDurationShort(w.ElapsedMs), flattenCLIInline(note, 88))
		}
	})
	return nil
}

func cmdJobs(opts globalOpts, args []string) error {
	if len(args) == 0 {
		printJobsHelp(opts)
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		printJobsHelp(opts)
		return nil
	case "list", "ls":
		return cmdJobsList(opts, rest)
	case "status", "get", "show":
		return cmdJobsStatus(opts, rest)
	case "step":
		return cmdJobsStep(opts, rest)
	case "artifacts":
		return cmdJobArtifacts(opts, rest)
	case "logs", "log":
		return cmdJobsLogs(opts, rest)
	case "wait":
		return cmdJobsWait(opts, rest)
	case "cancel", "stop", "abort":
		return cmdJobsCancel(opts, rest)
	case "resume", "continue":
		return cmdJobsResume(opts, rest)
	default:
		return fmt.Errorf("unknown jobs subcommand %q (use: list | status | step | logs | wait | resume | cancel)", sub)
	}
}

func printJobsHelp(opts globalOpts) {
	const text = `Usage:
  wla jobs <subcommand> [args...]

Subcommands:
  list [--status S]                                      List recent async bridge jobs (lightweight)
  get [--full] <job-id> | --request-id ID                Resolve a receipt without sending another turn
  artifacts [--export NAME --out PATH] <job-id>          List or export a recorded output without overwriting files
  status [--full] [--steps START-END] <job-id>           Show status, phase, account, and step previews (or full slice via --steps)
  step <job-id> <index | start-end>                      Inspect full untruncated output of one step or a step range (e.g. 19-27)
  logs [--since N] [--follow] [--verbose] <job-id>       Show (or follow) clean phase/step logs (--verbose includes poll diag)
  wait [--timeout SEC] [--logs] [--verbose] <job-id>     Wait until a job completes and print its final summary
  resume [flags] <job-id>                                Resume an interrupted/partial job in its exact prior Gemini conversation URL
  cancel <job-id>                                        Cancel a running async bridge job
Use --request-id ID instead of <job-id> for get, wait, logs and artifacts.
Use logs --jsonl [--follow] [--since N] for durable events. wait --wait-timeout 30s stops observation only.
`
	printResult(opts, map[string]string{"help": text}, func() { fmt.Print(text) })
}

func cmdJobsList(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs list")
	status := fs.String("status", "", "filter by status: running | completed | failed | canceled")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	path := "/api/bridge/jobs"
	if strings.TrimSpace(*status) != "" {
		path += "?status=" + url.QueryEscape(strings.TrimSpace(*status))
	}
	var res struct {
		Jobs  []cliBridgeJob `json:"jobs"`
		Count int            `json:"count"`
	}
	if err := cli.DoJSON(http.MethodGet, path, nil, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		if len(res.Jobs) == 0 {
			fmt.Println("No bridge jobs recorded.")
			return
		}
		fmt.Printf("%-22s  %-10s  %-26s  %-12s  %-4s  %-15s  %-4s  %s\n",
			"JOB_ID", "STATUS", "SESSION", "ACCOUNT", "TURN", "PHASE", "OPS", "ELAPSED")
		for _, j := range res.Jobs {
			acct := j.AccountID
			if acct == "" {
				if j.Provider != "" {
					acct = "prov:" + j.Provider
				} else {
					acct = "-"
				}
			}
			fmt.Printf("%-22s  %-10s  %-26s  %-12s  %-4d  %-15s  %-4d  %s\n",
				j.ID, j.Status, j.Room+":"+j.Actor, acct, j.Turn, j.Phase, j.OpsExecuted, formatDurationShort(j.ElapsedMs))
		}
	})
	return nil
}

func cmdJobsStatus(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs status")
	request := fs.String("request-id", "", "look up a previously submitted request instead of a job ID")
	full := fs.Bool("full", false, "include full untruncated step outputs (default returns 200-char previews + outputBytes)")
	stepsSlice := fs.String("steps", "", "optional 0-based step index or start-end range to fetch full untruncated output (e.g. 19-27)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	q, err := jobSelector(*request, fs.Args())
	if err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *full {
		q.Set("full", "1")
	}
	if strings.TrimSpace(*stepsSlice) != "" {
		q.Set("steps", strings.TrimSpace(*stepsSlice))
	}
	job, err := readJob(cli, q)
	if err != nil {
		return err
	}
	printResult(opts, job, func() {
		fmt.Printf("Job:      %s\n", job.ID)
		if job.RequestID != "" {
			fmt.Printf("Request:  %s\n", job.RequestID)
		}
		if job.DeadlineUnixMs > 0 {
			fmt.Printf("Deadline: %s\n", time.UnixMilli(job.DeadlineUnixMs).UTC().Format(time.RFC3339Nano))
		}
		fmt.Printf("Status:   %s (phase=%s, turn=%d, ops=%d, elapsed=%s)\n", job.Status, job.Phase, job.Turn, job.OpsExecuted, formatDurationShort(job.ElapsedMs))
		fmt.Printf("Progress: last=%s queued=%dms updated=%s\n", job.LastPhase, job.QueueMs, job.UpdatedAt)
		fmt.Printf("Session:  %s:%s (slot=%s, ephemeral=%v, readOnly=%v)\n", job.Room, job.Actor, job.Slot, job.Ephemeral, job.ReadOnly)
		if job.ConvID != "" {
			fmt.Printf("ConvID:   %s\n", job.ConvID)
		}
		if job.ResumedFrom != "" {
			fmt.Printf("Resumed:  from %s\n", job.ResumedFrom)
		}
		if job.Provider != "" {
			fmt.Printf("Provider: %s (model=%s)\n", job.Provider, job.Model)
		} else if job.AccountID != "" || (job.HasAuthUser && job.AuthUser != nil) {
			if job.HasAuthUser && job.AuthUser != nil {
				fmt.Printf("Account:  %s (u/%d)\n", job.AccountID, *job.AuthUser)
			} else {
				fmt.Printf("Account:  %s\n", job.AccountID)
			}
		}
		if len(job.Steps) > 0 {
			fmt.Printf("Steps (%d shown / %d total):\n", len(job.Steps), job.StepCount)
			anyTrunc := false
			showFullOutputs := *full || q.Has("steps")
			first := max(0, job.StepCount-len(job.Steps))
			if q.Has("steps") {
				// The server validates the range and may clamp its end, never its start.
				start, _, _ := strings.Cut(q.Get("steps"), "-")
				first, _ = strconv.Atoi(strings.TrimSpace(start))
			}
			for i, st := range job.Steps {
				label := strings.TrimSpace(st.Op)
				if label == "" {
					label = st.Kind
				}
				status := "ok"
				if !st.OK {
					status = fmt.Sprintf("fail(exit=%d)", st.ExitCode)
				}
				cmd := flattenCLIInline(st.Command, 100)
				extra := fmt.Sprintf("%s, %dms", status, st.ElapsedMs)
				if st.OutputBytes > 0 {
					extra += fmt.Sprintf(", %dB", st.OutputBytes)
				}
				if st.OutputTruncated {
					anyTrunc = true
				}
				if cmd != "" {
					fmt.Printf("  #%d [%s] %s (%s)\n", first+i, label, cmd, extra)
				} else {
					fmt.Printf("  #%d [%s] (%s)\n", first+i, label, extra)
				}
				if showFullOutputs && strings.TrimSpace(st.Output) != "" {
					fmt.Printf("    --- output (%dB) ---\n%s\n", st.OutputBytes, st.Output)
				}
			}
			if anyTrunc && !showFullOutputs {
				fmt.Printf("  (step outputs truncated; inspect full output with `wla jobs step %s <index|start-end>` or `--steps START-END` / `--full`)\n", job.ID)
			}
		}
		if job.Error != "" {
			fmt.Printf("Error:    [%s] %s\n", job.ErrorCode, job.Error)
			fmt.Printf("Failure:  stage=%s cause=%s retryable=%v mayHaveSubmitted=%v\n", job.Stage, job.CauseCode, job.Retryable, job.MayHaveSubmitted)
			if job.Retryable && (job.ConvID != "" || job.ConvURL != "") {
				fmt.Printf("Resume:   wla jobs resume %s\n", job.ID)
			}
		}
		if job.Result != nil {
			out := strings.TrimSpace(job.Result.Summary)
			if out == "" {
				out = strings.TrimSpace(job.Result.LastReply)
			}
			if out != "" {
				fmt.Printf("\n%s\n", out)
			}
		}
	})
	return nil
}

func cmdJobsStep(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs step")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) < 2 {
		return fmt.Errorf("usage: wla jobs step <job-id> <step-index | start-end>")
	}
	jobID := strings.TrimSpace(fs.Args()[0])
	spec := strings.TrimSpace(fs.Args()[1])
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if strings.Contains(spec, "-") {
		q := url.Values{}
		q.Set("id", jobID)
		q.Set("range", spec)
		var res struct {
			ID    string                `json:"id"`
			Start int                   `json:"start"`
			End   int                   `json:"end"`
			Total int                   `json:"total"`
			Steps []protocol.DirectStep `json:"steps"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/bridge/jobs/step?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		printResult(opts, res, func() {
			for i, st := range res.Steps {
				idx := res.Start + i
				fmt.Printf("=== Job %s — Step #%d/%d [%s] ok=%v exit=%d elapsed=%dms bytes=%d ===\n",
					res.ID, idx, res.Total, nonEmptyStrCLI(st.Op, st.Kind), st.OK, st.ExitCode, st.ElapsedMs, st.OutputBytes)
				if strings.TrimSpace(st.CWD) != "" {
					fmt.Printf("CWD: %s\n", st.CWD)
				}
				if strings.TrimSpace(st.Command) != "" {
					fmt.Printf("Command:\n%s\n", st.Command)
				}
				if strings.TrimSpace(st.Error) != "" {
					fmt.Printf("Error:\n%s\n", st.Error)
				}
				if st.Output != "" {
					fmt.Printf("Output:\n%s\n", st.Output)
				}
				fmt.Println()
			}
		})
		return nil
	}
	idx, err := strconv.Atoi(spec)
	if err != nil || idx < 0 {
		return fmt.Errorf("step-index must be a non-negative integer or start-end range (e.g. 20 or 19-27)")
	}
	q := url.Values{}
	q.Set("id", jobID)
	q.Set("index", strconv.Itoa(idx))
	var res struct {
		ID    string              `json:"id"`
		Index int                 `json:"index"`
		Total int                 `json:"total"`
		Step  protocol.DirectStep `json:"step"`
	}
	if err := cli.DoJSON(http.MethodGet, "/api/bridge/jobs/step?"+q.Encode(), nil, &res); err != nil {
		return err
	}
	printResult(opts, res, func() {
		st := res.Step
		fmt.Printf("Job %s — Step #%d/%d [%s] ok=%v exit=%d elapsed=%dms bytes=%d\n",
			res.ID, res.Index, res.Total, nonEmptyStrCLI(st.Op, st.Kind), st.OK, st.ExitCode, st.ElapsedMs, st.OutputBytes)
		if strings.TrimSpace(st.CWD) != "" {
			fmt.Printf("CWD: %s\n", st.CWD)
		}
		if strings.TrimSpace(st.Command) != "" {
			fmt.Printf("Command:\n%s\n", st.Command)
		}
		if strings.TrimSpace(st.Error) != "" {
			fmt.Printf("Error:\n%s\n", st.Error)
		}
		if st.Output != "" {
			fmt.Printf("Output:\n%s\n", st.Output)
		}
	})
	return nil
}

func nonEmptyStrCLI(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func cmdJobsLogs(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs logs")
	request := fs.String("request-id", "", "resolve a request ID instead of a job ID")
	since := fs.Int("since", 0, "return log entries with seq > since")
	follow := fs.Bool("follow", false, "poll until job finishes and stream new log entries")
	pollMS := fs.Int("poll", 1000, "poll interval in milliseconds when --follow is set")
	verbose := fs.Bool("verbose", false, "include raw poll diag and partial streaming fragments")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	q, err := jobSelector(*request, fs.Args())
	if err != nil {
		return err
	}
	if *since < 0 || *pollMS < 0 || *pollMS > 3600000 {
		return fmt.Errorf("invalid cursor or poll interval")
	}
	if opts.contract != "" && *follow && !opts.jsonLines {
		return fmt.Errorf("use --jsonl with --follow for contract v1")
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *pollMS < 200 {
		*pollMS = 200
	}
	jobID := q.Get("id")
	if jobID == "" {
		job, err := readJob(cli, q)
		// A verified unknown snapshot still identifies the journal after a restart.
		if err != nil && (job.Status != "unknown" || strings.TrimSpace(job.ID) == "") {
			return err
		}
		jobID = job.ID
	}
	if opts.jsonLines {
		return streamJobEvents(cli, jobID, *since, *follow, time.Duration(*pollMS)*time.Millisecond, os.Stdout)
	}

	curSince := *since
	for {
		q := url.Values{}
		q.Set("id", jobID)
		q.Set("since", strconv.Itoa(curSince))
		var res struct {
			ID      string            `json:"id"`
			Status  string            `json:"status"`
			Since   int               `json:"since"`
			NextSeq int               `json:"nextSeq"`
			Logs    []cliBridgeJobLog `json:"logs"`
		}
		if err := cli.DoJSON(http.MethodGet, "/api/bridge/jobs/logs?"+q.Encode(), nil, &res); err != nil {
			return err
		}
		filtered := res.Logs
		if !*verbose {
			clean := make([]cliBridgeJobLog, 0, len(res.Logs))
			for _, l := range res.Logs {
				if !isNoisyJobLog(l) {
					clean = append(clean, l)
				}
			}
			filtered = clean
		}
		if !*follow {
			res.Logs = filtered
			printResult(opts, res, func() {
				if len(filtered) == 0 {
					fmt.Printf("(no new logs; status=%s, nextSeq=%d)\n", res.Status, res.NextSeq)
					return
				}
				for _, l := range filtered {
					fmt.Printf("#%-4d [%s] %s  %s\n", l.Seq, l.Stream, l.Timestamp, flattenCLIInline(l.Message, 240))
				}
			})
			return nil
		}
		for _, l := range filtered {
			fmt.Printf("#%-4d [%s] %s  %s\n", l.Seq, l.Stream, l.Timestamp, flattenCLIInline(l.Message, 240))
		}
		curSince = res.NextSeq
		if res.Status != "running" {
			return nil
		}
		time.Sleep(time.Duration(*pollMS) * time.Millisecond)
	}
}

const defaultJobsWaitTimeoutSec = 600

func defaultWaitTimeoutSeconds() int {
	raw := strings.TrimSpace(os.Getenv("WLA_WAIT_TIMEOUT_SEC"))
	if raw == "" {
		return defaultJobsWaitTimeoutSec
	}
	sec, err := strconv.Atoi(raw)
	if err != nil || sec < 0 {
		return defaultJobsWaitTimeoutSec
	}
	return sec
}

func cmdJobsWait(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs wait")
	request := fs.String("request-id", "", "resolve a request ID instead of a job ID")
	wait := fs.Duration("wait-timeout", 0, "observation time limit (e.g. 30s); does not cancel the job")
	pollMS := fs.Int("poll", 1000, "poll interval in milliseconds")
	timeoutSec := fs.Int("timeout", defaultWaitTimeoutSeconds(), "wait timeout in seconds (default 600; 0 = no client timeout)")
	showLogs := fs.Bool("logs", false, "stream incremental phase/step logs to stderr while waiting")
	verbose := fs.Bool("verbose", false, "with --logs, include raw poll diag and partial streaming fragments")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	q, err := jobSelector(*request, fs.Args())
	if err != nil {
		return err
	}
	timeoutExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "timeout" {
			timeoutExplicit = true
		}
	})
	if *pollMS < 0 || *pollMS > 3600000 || *wait < 0 || *timeoutSec < 0 || int64(*timeoutSec) > int64((1<<63-1)/time.Second) || (timeoutExplicit && *wait != 0) {
		return fmt.Errorf("invalid poll interval or conflicting wait timeouts")
	}
	if *wait == 0 && *timeoutSec > 0 {
		*wait = time.Duration(*timeoutSec) * time.Second
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if *pollMS < 200 {
		*pollMS = 200
	}
	return observeJob(opts, cli, q, q.Get("requestId"), *wait, time.Duration(*pollMS)*time.Millisecond, *showLogs, *verbose, nil)
}

func observeJob(opts globalOpts, cli *ipc.Client, q url.Values, requestID string, timeout, poll time.Duration, showLogs, verbose bool, validate func(string) error) error {
	return observeJobOutput(opts, cli, q, requestID, timeout, poll, showLogs, verbose, validate, false)
}

func observeJobOutput(opts globalOpts, cli *ipc.Client, q url.Values, requestID string, timeout, poll time.Duration, showLogs, verbose bool, validate func(string) error, resultOnly bool) error {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	if poll <= 0 {
		poll = time.Second
	}
	jobID := q.Get("id")
	job := cliBridgeJob{ID: jobID, RequestID: requestID}
	expired := func() bool { return !deadline.IsZero() && time.Until(deadline) <= 0 }
	waitError := func() error {
		return emitJSONErrorWithData(opts, "WAIT_TIMEOUT: observation ended; use jobs wait to continue", job, nil)
	}
	bound := func() {
		if !deadline.IsZero() {
			cli.SetTimeout(max(time.Nanosecond, min(ipc.DefaultTimeout, time.Until(deadline))))
		}
	}

	logSeq := 0
	const heartbeatInterval = 30 * time.Second
	lastHeartbeatAt := time.Now()
	lastPhaseKey := ""
	for {
		if expired() {
			return waitError()
		}
		bound()
		if showLogs && jobID != "" {
			q := url.Values{}
			q.Set("id", jobID)
			q.Set("since", strconv.Itoa(logSeq))
			var logRes struct {
				NextSeq int               `json:"nextSeq"`
				Logs    []cliBridgeJobLog `json:"logs"`
			}
			if cli.DoJSON(http.MethodGet, "/api/bridge/jobs/logs?"+q.Encode(), nil, &logRes) == nil {
				for _, l := range logRes.Logs {
					if !verbose && isNoisyJobLog(l) {
						continue
					}
					fmt.Fprintf(os.Stderr, "[%s] #%d %s\n", l.Stream, l.Seq, flattenCLIInline(l.Message, 240))
				}
				logSeq = logRes.NextSeq
			}
		}

		if expired() {
			return waitError()
		}
		bound()
		next, err := readJob(cli, q)
		if expired() {
			return waitError()
		}
		if err != nil {
			if resultOnly {
				return contractFailure(fmt.Errorf("JOB_STATE_UNKNOWN: observe resumed job %s with jobs wait: %w", jobID, err), job)
			}
			return err
		}
		if jobID != "" && jobID != next.ID || requestID != "" && next.RequestID != requestID {
			return contractFailure(fmt.Errorf("JOB_STATE_UNKNOWN: request binding changed"), job)
		}
		job = next
		jobID = job.ID
		if job.Status != "running" {
			if job.Status != "completed" {
				errMsg := job.Error
				if errMsg == "" {
					errMsg = fmt.Sprintf("job %s ended with status %s", job.ID, job.Status)
				}
				return emitJSONErrorWithData(opts, errMsg, job, func() {
					fmt.Fprintf(os.Stderr, "job %s %s: [%s] %s\n", job.ID, job.Status, job.ErrorCode, job.Error)
				})
			}
			out := ""
			if job.Result != nil {
				out = strings.TrimSpace(job.Result.Summary)
				if out == "" {
					out = strings.TrimSpace(job.Result.LastReply)
				}
			}
			if out == "" {
				if job.ResultOmitted {
					return emitJSONErrorWithData(opts, "RESULT_NOT_RETAINED: job completed; ephemeral result body was not retained", job, nil)
				}
				return emitJSONErrorWithData(opts, fmt.Sprintf("EMPTY_REPLY: job %s completed with an empty 0-byte response", job.ID), job, nil)
			}
			if validate != nil {
				if err := validate(out); err != nil {
					return emitJSONErrorWithData(opts, "RESULT_SCHEMA_MISMATCH: "+err.Error(), job, nil)
				}
			}
			var payload any = job
			if resultOnly {
				payload = job.Result
			}
			printResult(opts, payload, func() {
				fmt.Println(out)
			})
			return nil
		}
		delay := poll
		if !opts.jsonOut {
			phaseKey := fmt.Sprintf("%d:%s:%d", job.Turn, job.Phase, job.OpsExecuted)
			if phaseKey != lastPhaseKey {
				lastPhaseKey = phaseKey
				lastHeartbeatAt = time.Now()
			} else if time.Since(lastHeartbeatAt) >= heartbeatInterval {
				lastHeartbeatAt = time.Now()
				fmt.Fprintf(os.Stderr, "[wla] job=%s status=running turn=%d phase=%s ops=%d elapsed=%s\n",
					job.ID, job.Turn, job.Phase, job.OpsExecuted, formatDurationShort(job.ElapsedMs))
			}
		}
		if !deadline.IsZero() {
			delay = min(delay, time.Until(deadline))
		}
		time.Sleep(delay)
	}
}

func cmdJobsCancel(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs cancel")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) == 0 {
		return fmt.Errorf("usage: wla jobs cancel <job-id>")
	}
	jobID := strings.TrimSpace(fs.Args()[0])
	cli, err := opts.client()
	if err != nil {
		return err
	}
	var job cliBridgeJob
	if err := cli.DoJSON(http.MethodPost, "/api/bridge/jobs/cancel", map[string]string{"id": jobID}, &job); err != nil {
		return err
	}
	printResult(opts, job, func() {
		fmt.Printf("Cancel delivered for job %s (status=%s, phase=%s)\n", job.ID, job.Status, job.Phase)
	})
	return nil
}

func cmdJobsResume(opts globalOpts, args []string) error {
	fs := newFlagSet("jobs resume")
	promptFlag := fs.String("prompt", "", "optional follow-up prompt (defaults to requesting the final report based on prior turns)")
	asyncFlag := fs.Bool("async", true, "run asynchronously and return new jobId (set --async=false to wait synchronously)")
	maxTurns := fs.Int("max-turns", 0, "optional max turns override")
	outReport := fs.String("out-report", "", "optional report output path override (defaults to original job's --out-report)")
	accountFlag := fs.String("account", "", "optional account slot override")
	allowConcurrent := fs.Bool("allow-concurrent", false, "legacy compatibility flag (concurrency up to maxConcurrentPerAccount is now enabled by default)")
	serialAccount := fs.Bool("serial-account", false, "serialize runs on the same account (limit target account to 1 active worker)")
	stepTimeout := fs.String("step-timeout", "", "optional per-@@SH command timeout override (e.g. 45s)")
	idleTimeout := fs.String("idle-timeout", "", "optional silent @@SH idle timeout override (e.g. 30s)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) == 0 {
		return fmt.Errorf("usage: wla jobs resume [flags] <job-id> [prompt]")
	}
	jobID := strings.TrimSpace(fs.Args()[0])
	prompt := strings.TrimSpace(*promptFlag)
	for name, raw := range map[string]string{"step-timeout": *stepTimeout, "idle-timeout": *idleTimeout} {
		if raw != "" && raw != "0" {
			if _, err := runDuration(name, raw); err != nil {
				return err
			}
		}
	}
	if prompt == "" && len(fs.Args()) > 1 {
		prompt = strings.TrimSpace(strings.Join(fs.Args()[1:], " "))
	}
	if opts.contract != "" && prompt == "" {
		return fmt.Errorf("resume starts a new turn; supply --prompt or use jobs wait to observe")
	}
	report, err := reportOutputPath(*outReport)
	if err != nil {
		return err
	}
	cli, err := opts.client()
	if err != nil {
		return err
	}
	if err := checkAgentSupport(cli, true); err != nil {
		return err
	}
	var res map[string]any
	payload := map[string]any{
		"id":              jobID,
		"prompt":          prompt,
		"async":           true,
		"maxTurns":        *maxTurns,
		"outReport":       report,
		"accountId":       strings.TrimSpace(*accountFlag),
		"allowConcurrent": *allowConcurrent,
		"stepTimeoutSec":  parseTimeoutSecondsFlag(*stepTimeout),
		"idleTimeoutSec":  parseTimeoutSecondsFlag(*idleTimeout),
	}
	if *serialAccount {
		payload["serialAccount"] = true
	}
	if err := postTurn(opts, cli, "/api/bridge/jobs/resume", payload, &res); err != nil {
		var apiErr *ipc.HTTPError
		if !errors.As(err, &apiErr) {
			return contractFailure(fmt.Errorf("SUBMIT_UNKNOWN: resume acknowledgement lost; inspect jobs list, do not resume again: %v", err), map[string]string{"resumedFrom": jobID})
		}
		return err
	}
	newID, _ := res["id"].(string)
	if strings.TrimSpace(newID) == "" || newID == jobID {
		return contractFailure(fmt.Errorf("SUBMIT_UNKNOWN: missing new job ID; inspect jobs list before taking further action"), res)
	}
	if *asyncFlag {
		printResult(opts, res, func() {
			fmt.Printf("Resumed job %s -> %s\n", jobID, newID)
			fmt.Printf("Track: wla jobs wait --logs %s\n", newID)
		})
		return nil
	}
	// Keep the synchronous output shape without tying the new turn to an HTTP timeout.
	return observeJobOutput(opts, cli, url.Values{"id": {newID}, "full": {"1"}}, "", 0, time.Second, false, false, nil, true)
}

func formatDurationShort(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	sec := ms / 1000
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	min := sec / 60
	rem := sec % 60
	return fmt.Sprintf("%dm%02ds", min, rem)
}
