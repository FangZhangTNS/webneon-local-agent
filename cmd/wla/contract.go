package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"webllm-local-agent/internal/ipc"
)

type contractEnvelope struct {
	SchemaVersion string        `json:"schemaVersion"`
	OK            bool          `json:"ok"`
	Data          any           `json:"data"`
	Error         *commandError `json:"error"`
}

type commandError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Stage      string `json:"stage"`
	RetryScope string `json:"retryScope"`
	NextAction string `json:"nextAction"`
}

type failureData struct {
	cause error
	data  any
}

func (f *failureData) Error() string            { return f.cause.Error() }
func (f *failureData) Unwrap() error            { return f.cause }
func contractFailure(err error, data any) error { return &failureData{err, data} }

func extractOutputFlags(opts *globalOpts, args []string) ([]string, error) {
	var out []string
	var explicitJSON bool
	var invalid error
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(out, args[i:]...), checkFormat(opts, explicitJSON, invalid)
		case a == "--json":
			explicitJSON = true
			opts.jsonOut = true
		case a == "--jsonl":
			opts.jsonLines = true
		case a == "--non-interactive":
			opts.nonInteractive = true
		case a == "--contract" || strings.HasPrefix(a, "--contract="):
			v := strings.TrimPrefix(a, "--contract=")
			if a == "--contract" && i+1 < len(args) {
				i++
				v = args[i]
			}
			if opts.contract != "" || v != "v1" {
				invalid = errors.New("--contract requires v1 exactly once")
			}
			opts.contract = "v1"
			opts.jsonOut = true
		default:
			out = append(out, a)
		}
	}
	return out, checkFormat(opts, explicitJSON, invalid)
}

func checkFormat(opts *globalOpts, explicitJSON bool, invalid error) error {
	if opts.jsonLines && explicitJSON {
		return errors.New("--json and --jsonl are mutually exclusive")
	}
	return invalid
}

func supportsNonInteractive(cmd string, sub []string) bool {
	switch cmd {
	case "run", "tools", "version", "help", "init", "doctor", "status", "ps", "workers":
		return true
	case "job", "jobs":
		return len(sub) == 0 || (sub[0] != "resume" && sub[0] != "continue")
	case "account", "accounts":
		return len(sub) == 0 || sub[0] == "list" || sub[0] == "profiles" || sub[0] == "active"
	case "api":
		return len(sub) == 0 || sub[0] == "--list"
	}
	return false
}

func writeFailure(opts globalOpts, err error) int {
	var f *failureData
	var data any
	var job struct {
		ErrorCode, CauseCode, Stage, Status string
		ReviewRequired                      bool
	}
	if errors.As(err, &f) {
		data = f.data
		if raw, e := json.Marshal(data); e == nil {
			_ = json.Unmarshal(raw, &job)
		}
	}
	code, _, _ := strings.Cut(err.Error(), ":")
	if code == "" || len(code) > 72 || strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
		code = "INVALID_ARGS"
	}
	var api *ipc.HTTPError
	var network net.Error
	switch {
	case errors.As(err, &api):
		code = api.Code
		if code == "" {
			code = "HTTP_ERROR"
		}
	case errors.As(err, &network) && code == "INVALID_ARGS":
		code = "IPC_UNAVAILABLE"
	}
	if job.ErrorCode != "" && code != "WAIT_TIMEOUT" && code != "RESULT_SCHEMA_MISMATCH" {
		code = job.ErrorCode
	}
	e := &commandError{Code: code, Message: err.Error(), Stage: job.Stage, RetryScope: "none", NextAction: "inspect"}
	exit := 1
	switch code {
	case "INVALID_ARGS", "INVALID_ROOT", "INVALID_PROBE", "INVALID_INPUT", "INVALID_DURATION", "REQUEST_ID_CONFLICT", "INVALID_PRESET", "INVALID_SCHEMA", "INVALID_TOOL", "INVALID_BATCH":
		exit, e.NextAction = 2, "fix_input"
	case "SERVICE_OFFLINE", "SERVICE_NOT_READY", "SHELL_UNAVAILABLE", "IPC_UNAVAILABLE", "EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "EXT_BRIDGE_UNAVAILABLE", "CONTRACT_UNSUPPORTED", "NO_HEALTHY_ACCOUNT", "NO_PAID_ACCOUNT", "ACCOUNT_AT_CAPACITY", "ACCOUNT_UNAVAILABLE", "ACCOUNT_BUSY", "GEMINI_LOGIN_REQUIRED", "QUOTA_EXHAUSTED", "APPROVAL_REQUIRED":
		exit, e.NextAction = 3, "doctor.ready"
	case "WAIT_TIMEOUT":
		exit, e.Stage, e.RetryScope, e.NextAction = 4, "OBSERVE", "observe", "jobs.wait"
	case "EVENT_GAP":
		e.RetryScope, e.NextAction = "observe", "jobs.get"
	case "DEADLINE_EXCEEDED", "JOB_FAILED", "JOB_CANCELED", "EMPTY_REPLY", "RESULT_SCHEMA_MISMATCH":
		exit, e.NextAction = 5, "jobs.get"
	}
	if job.Status == "failed" || job.Status == "canceled" {
		exit, e.NextAction = 5, "jobs.get"
	}
	for _, c := range []string{code, job.CauseCode} {
		switch c {
		case "JOB_STATE_UNKNOWN", "SUBMIT_UNKNOWN", "UPLOAD_UNKNOWN", "OP_INTERRUPTED", "OP_RECEIPT_UNKNOWN", "JOB_REVIEW_REQUIRED", "DISPATCH_UNKNOWN", "SUBMISSION_UNKNOWN":
			job.ReviewRequired = true
		}
	}
	if job.ReviewRequired {
		exit, e.RetryScope, e.NextAction = 6, "observe", "jobs.get"
	}
	if e.Stage == "" {
		e.Stage = "CLI"
	}
	output := os.Stdout
	if opts.jsonLines {
		output = os.Stderr
	}
	if json.NewEncoder(output).Encode(contractEnvelope{SchemaVersion: "v1", Data: data, Error: e}) != nil {
		fmt.Fprintln(os.Stderr, "cannot write error response")
		return 1
	}
	return exit
}
