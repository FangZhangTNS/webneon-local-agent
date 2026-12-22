package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/approval"
)

func (r *Runner) checkBatch(cmds []Command, cfg RunConfig, mode string, shell *ShellSession, native bool) error {
	if err := validateCommands(cmds); err != nil {
		return err
	}
	for i, c := range cmds {
		if c.Op == "done" && !native {
			continue
		}
		if c.Op == "plugin.tool" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.Name)), "mcp:") {
			c.Op = "mcp.call"
			c.Name = strings.TrimSpace(strings.TrimSpace(c.Name)[4:])
			cmds[i] = c
			if err := validateValues(c); err != nil {
				return err
			}
		}
		d, ok := DescribeTool(c.Op)
		if !ok || !r.available(d, cfg, mode, native, c.readOnlyMCP) {
			return fmt.Errorf("TOOL_DENIED: command %d (%s) is unavailable", i+1, c.Op)
		}
		if err := r.ws.checkPaths(c); err != nil {
			return fmt.Errorf("command %d: %w", i+1, err)
		}
		switch c.Op {
		case "sh":
			if shell == nil {
				return errors.New("SHELL_DISABLED: no shell session")
			}
			shell.mu.Lock()
			root, cwd := shell.restrictRoot, shell.cwd
			shell.mu.Unlock()
			if root != "" {
				if reason := checkRestrictedRootEscape(c.Script, cwd, root); reason != "" {
					return errors.New(reason)
				}
			}
		case "upload_to_sandbox", "save_from_sandbox":
			transferMode := mode
			if cfg.RestrictRoot {
				transferMode = "sandbox"
			}
			p := c.Path
			if c.Op == "save_from_sandbox" {
				p = c.DestPath
			}
			if _, _, err := r.resolveTransferPath(transferMode, shell, p, c.Op == "upload_to_sandbox"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) authorization(c Command, cfg RunConfig, cwd string) *AuthRequest {
	req := &AuthRequest{SessionKey: cfg.Room + ":" + cfg.Actor, Room: cfg.Room, Actor: cfg.Actor, CWD: cwd, Op: c.Op, Summary: c.Path, Detail: c.Path, ForceReadOnly: cfg.ReadOnly}
	switch c.Op {
	case "sh":
		req.Summary, req.Detail = c.Script, c.Script
	case "write":
		req.Detail = PreviewWriteDiff(r.ws, c.Path, c.Content)
	case "append":
		req.Detail = PreviewAppendDiff(r.ws, c.Path, c.Content)
	case "edit":
		req.Detail = PreviewEditDiff(r.ws, c.Path, c.Old, c.New)
	case "move":
		req.Summary = c.From + " -> " + c.To
		req.Detail = "rename " + req.Summary
	case "recycle":
		req.Detail = PreviewRecycleDiff(r.ws, c.Path)
	case "plugin.tool", "mcp.call":
		req.Summary = c.Name
		if c.Server != "" {
			req.Summary = c.Server + "." + c.Tool
		}
		req.Detail = req.Summary + " " + c.Content
		req.ReadOnlyHint = c.readOnlyMCP
	case "subagent.spawn":
		req.Summary, req.Detail = c.Role, c.Task
		if req.Summary == "" {
			req.Summary = "worker"
		}
		if c.Prompt != "" {
			req.Detail = c.Prompt
		}
		req.ReadOnlyHint = c.ReadOnly || cfg.ReadOnly
	case "upload_to_sandbox":
	case "save_from_sandbox":
		req.Summary, req.Detail = c.DestPath, c.DestPath
	case "task.dispatch":
		req.Summary, req.Detail = c.Target, c.Prompt
	case "room.post":
		req.Summary, req.Detail = cfg.Room, c.Message
	default:
		return nil
	}
	return req
}

// Reserve every policy decision before the first operation. If an earlier
// operation changes the preview or CWD, require a fresh decision at dispatch.
func (r *Runner) authorizeBatch(ctx context.Context, cmds []Command, cfg RunConfig, shell *ShellSession) ([]*AuthRequest, error) {
	decisions := make([]*AuthRequest, len(cmds))
	if r.hooks.Authorize == nil {
		return decisions, nil
	}
	cwd := r.ws.Root
	if shell != nil {
		cwd = shell.CWD()
	}
	for i, c := range cmds {
		if err := budgetErr(ctx); err != nil {
			return nil, err
		}
		req := r.authorization(c, cfg, cwd)
		if req == nil {
			continue
		}
		ok, reason := r.hooks.Authorize(ctx, *req)
		if err := budgetErr(ctx); err != nil {
			r.report("tool_unknown", fmt.Sprintf("approval interrupted index=%d", i+1))
			return nil, err
		}
		if !ok {
			if strings.HasPrefix(reason, "APPROVAL_REQUIRED") {
				return nil, errors.New(reason)
			}
			return nil, fmt.Errorf("APPROVAL_DENIED: command %d: %s", i+1, reason)
		}
		decisions[i] = req
	}
	return decisions, nil
}

func stepFor(c Command, result OpResult, cwd string) BridgeStepEvent {
	step := BridgeStepEvent{Kind: "tool", Op: c.Op, Command: c.Path, OK: result.OK, Status: result.Status, Error: result.Error, CWD: cwd}
	switch c.Op {
	case "sh":
		step.Kind, step.Command = "shell", c.Script
		step.ExitCode, _ = result.Data["exitCode"].(int)
		step.ElapsedMs, _ = result.Data["elapsedMs"].(int64)
		step.Output, _ = result.Data["stdout"].(string)
		if stderr, _ := result.Data["stderr"].(string); stderr != "" {
			if step.Output != "" {
				step.Output += "\n"
			}
			step.Output += stderr
		}
		return step
	case "subagent.spawn":
		step.Command = c.Role
	case "move":
		step.Command = c.From + " -> " + c.To
	case "search", "glob":
		step.Command = c.Pattern
	case "save_from_sandbox":
		step.Command = strings.TrimSpace(c.DestPath + " " + c.Name)
	case "mcp.call", "skill.read", "plugin.tool":
		step.Command = c.Name
		if c.Server != "" {
			step.Command = c.Server + "." + c.Tool
		}
	}
	payload, _ := json.Marshal(result.Data)
	step.Output = string(payload)
	return step
}

func (r *Runner) runBatch(ctx context.Context, slot string, cfg RunConfig, mode string, shell *ShellSession, cmds []Command, turn int, res *RunResult, emit func(BridgeStepEvent)) ([]OpResult, error) {
	if cfg.NonInteractive {
		ctx = approval.WithNonInteractive(ctx)
	}
	decisions, err := r.authorizeBatch(ctx, cmds, cfg, shell)
	if err != nil {
		return nil, err
	}
	results := make([]OpResult, len(cmds))
	for i, c := range cmds {
		results[i] = OpResult{Op: c.Op, Status: "not_started", ErrorCode: "NOT_STARTED", Error: "earlier operation failed"}
	}
	var fatal error
	var callbackMu sync.Mutex
	if record := cfg.OnOperation; record != nil {
		cfg.OnOperation = func(t, i int, op, digest, status string) error {
			callbackMu.Lock()
			defer callbackMu.Unlock()
			return record(t, i, op, digest, status)
		}
	}
	started := make([]bool, len(cmds))
	run := func(i int) {
		c := cmds[i]
		local := *r
		if decisions[i] != nil {
			local.hooks.Authorize = func(ctx context.Context, req AuthRequest) (bool, string) {
				if req == *decisions[i] {
					return true, ""
				}
				return r.hooks.Authorize(ctx, req)
			}
		}
		opCtx := ctx
		limit := cfg.StepTimeout
		isReadOnly := false
		if d, _ := DescribeTool(c.Op); d.TimeoutSeconds > 0 && d.Permission == "read" {
			isReadOnly = true
			readLimit := time.Duration(d.TimeoutSeconds) * time.Second
			if limit <= 0 || limit > readLimit {
				limit = readLimit
			}
		}
		if limit > 0 {
			var cancel context.CancelFunc
			opCtx, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
			if isReadOnly {
				opCtx = context.WithValue(opCtx, readStepParentCtxKey{}, ctx)
			}
		}
		localCfg := cfg
		if record := cfg.OnOperation; record != nil {
			localCfg.OnOperation = func(t, index int, op, digest, status string) error {
				err := record(t, index, op, digest, status)
				if status == "started" && err == nil {
					started[i] = true
				}
				return err
			}
		} else {
			started[i] = budgetErr(opCtx) == nil
		}
		if c.Op == "subagent.spawn" {
			defer func() {
				if recover() != nil {
					e := errors.New("OP_INTERRUPTED: subagent outcome unknown")
					results[i] = OpResult{Op: c.Op, ErrorCode: "OP_INTERRUPTED", Error: e.Error(), fatal: e}
				}
			}()
		}
		results[i] = local.runOp(opCtx, slot, localCfg, mode, shell, c, turn, i+1)
	}
	for i := 0; i < len(cmds); {
		if fatal = budgetErr(ctx); fatal != nil {
			break
		}
		if cmds[i].Op == "done" {
			results[i] = OpResult{OK: true, Op: "done", Status: "completed", Data: map[string]any{"summary": cmds[i].Summary}}
			break
		}
		end := i + 1
		if cmds[i].Op == "subagent.spawn" {
			for end < len(cmds) && cmds[end].Op == "subagent.spawn" {
				end++
			}
		}
		if end == i+1 {
			run(i)
		} else {
			var wg sync.WaitGroup
			for j := i; j < end; j++ {
				wg.Go(func() { run(j) })
			}
			wg.Wait()
		}
		failed := false
		for j := i; j < end; j++ {
			out := &results[j]
			if started[j] {
				res.OpsExecuted++
			}
			switch {
			case !started[j]:
				out.Status = "not_started"
			case out.ErrorCode == "OP_INTERRUPTED" || out.ErrorCode == "OP_RECEIPT_UNKNOWN" || out.ErrorCode == "UPLOAD_UNKNOWN":
				out.Status = "unknown"
			case !out.OK:
				out.Status = "failed"
			default:
				out.Status = "completed"
			}
			if out.Op == "room.post" && out.OK {
				res.PostedToRoom = true
			}
			if shell != nil {
				res.CWD = shell.CWD()
			}
			emit(stepFor(cmds[j], *out, res.CWD))
			if !out.OK {
				failed = true
			}
			if fatal == nil {
				fatal = out.fatal
			}
		}
		if failed || fatal != nil {
			for k := end; k < len(cmds); k++ {
				if cmds[k].Op != "done" {
					emit(stepFor(cmds[k], results[k], res.CWD))
				}
			}
			break
		}
		i = end
	}
	return results, fatal
}
