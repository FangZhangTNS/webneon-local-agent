package shellbridge

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
)

type workerBinding struct {
	Generation int64  `json:"generation"`
	TabID      int    `json:"tabId"`
	WindowID   int    `json:"windowId"`
	ConvID     string `json:"convId"`
	ChatID     string `json:"chatId"`
	AuthUser   *int   `json:"actualAuthUser"`
}

// The deadline timer may not have run yet when its monotonic cutoff is reached.
func budgetErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
		return context.DeadlineExceeded
	}
	return nil
}

// A new chat acquires its conversation ID asynchronously. Once observed, it
// and the worker generation are immutable for the rest of this run.
func (b *workerBinding) observe(next workerBinding) error {
	if next.ConvID == "" {
		next.ConvID = next.ChatID
	}
	if (b.Generation != 0 && b.Generation != next.Generation) ||
		(b.TabID != 0 && next.TabID != 0 && b.TabID != next.TabID) ||
		(b.WindowID != 0 && next.WindowID != 0 && b.WindowID != next.WindowID) ||
		(b.AuthUser != nil && next.AuthUser != nil && *b.AuthUser != *next.AuthUser) ||
		(b.ConvID != "" && next.ConvID != "" && b.ConvID != next.ConvID) ||
		(next.ChatID != "" && next.ChatID != next.ConvID) {
		return &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "worker binding changed"}
	}
	b.Generation = next.Generation
	if next.TabID != 0 {
		b.TabID = next.TabID
	}
	if next.WindowID != 0 {
		b.WindowID = next.WindowID
	}
	if next.AuthUser != nil {
		b.AuthUser = next.AuthUser
	}
	if next.ConvID != "" {
		b.ConvID = next.ConvID
	}
	return nil
}

func (r *Runner) callWorker(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if err := budgetErr(ctx); err != nil {
		return nil, err
	}
	if r.binding.Generation != 0 {
		params["generation"] = r.binding.Generation
	}
	if r.binding.ConvID != "" {
		params["convId"] = r.binding.ConvID
	}
	return r.ext.Call(ctx, method, params)
}

func (r *Runner) report(phase, detail string) {
	if r.phase != nil {
		r.phase(phase, detail)
	}
}

func rpcCode(err error) string {
	if err == nil {
		return ""
	}
	code, _, _ := strings.Cut(err.Error(), ":")
	var rpc *extbridge.RPCError
	if de, ok := protocol.AsDomainError(err); ok {
		code = de.Code
	} else if errors.As(err, &rpc) {
		code = rpc.Code
	}
	if len(code) == 0 || len(code) > 64 || strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_0123456789") != "" {
		return "RPC_ERROR"
	}
	return code
}

func unknownReceipt(code string, cause error) error {
	if rpcCode(cause) == code {
		return protocol.NewDomainError(code, http.StatusConflict, false, "", cause.Error(), cause)
	}
	return protocol.NewDomainError(code, http.StatusConflict, false, "", "no confirmed receipt: "+rpcCode(cause), cause)
}

func readUpload(ctx context.Context, f io.Reader) ([]byte, error) {
	var out []byte
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := f.Read(buf)
		if len(out)+n > MaxSandboxUpload {
			return nil, &OpError{Code: "TOO_LARGE", Message: "file exceeds upload cap"}
		}
		out = append(out, buf[:n]...)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Both attachment paths share the same one-shot RPC budget. Leave room for
// window queueing and injection before up to 100 x 1.2s active-upload preview checks.
func (r *Runner) upload(ctx context.Context, slot, filename string, raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, &OpError{Code: "ATTACHMENT_INVALID_SIZE", Message: "empty upload"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start := time.Now()
	upCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	r.report("upload", fmt.Sprintf("stage=dispatch bytes=%d", len(raw)))
	result, err := r.callWorker(upCtx, "worker.uploadFile", map[string]any{
		"slot": slot, "filename": filename, "mimeType": DetectUploadMimeType(filename, raw),
		"base64": base64.StdEncoding.EncodeToString(raw),
	})
	if err != nil {
		r.report("upload", fmt.Sprintf("stage=failed code=%s uploadMs=%d", rpcCode(err), time.Since(start).Milliseconds()))
		if rpcCode(err) == "UPLOAD_UNKNOWN" {
			return nil, unknownReceipt("UPLOAD_UNKNOWN", err)
		}
		return nil, err
	}
	var up map[string]any
	if err := json.Unmarshal(result, &up); err != nil || (up["uploaded"] != true && up["attached"] != true) || up["ok"] == false {
		return nil, unknownReceipt("UPLOAD_UNKNOWN", errors.New("INVALID_UPLOAD_RECEIPT"))
	}
	if err := budgetErr(upCtx); err != nil {
		return nil, err
	}
	polls, _ := up["polls"].(float64)
	r.pendingAttachments++
	r.report("upload", fmt.Sprintf("stage=ready polls=%d uploadMs=%d", int(polls), time.Since(start).Milliseconds()))
	return up, nil
}

type readStepParentCtxKey struct{}

func (r *Runner) runOp(ctx context.Context, slot string, cfg RunConfig, mode string, shell *ShellSession, cmd Command, turn, index int) (result OpResult) {
	if err := budgetErr(ctx); err != nil {
		if parentCtx, ok := ctx.Value(readStepParentCtxKey{}).(context.Context); ok && parentCtx != nil && budgetErr(parentCtx) == nil {
			return OpResult{Op: cmd.Op, ErrorCode: "TOOL_TIMEOUT", Error: "read-only tool timed out; narrow path or pattern and retry"}
		}
		return OpResult{Op: cmd.Op, ErrorCode: "CANCELED", Error: err.Error(), fatal: err}
	}
	start := time.Now()
	id := fmt.Sprintf("opId=%d.%d", turn, index)
	op := cmd.Op
	if len(op) > 32 || strings.Trim(op, "abcdefghijklmnopqrstuvwxyz._") != "" {
		op = "unknown"
	}
	var digest string
	if cfg.OnOperation != nil {
		args, err := json.Marshal(cmd)
		if err == nil {
			digest = fmt.Sprintf("%x", sha256.Sum256(args))
			err = cfg.OnOperation(turn, index, op, digest, "started")
		}
		if err != nil {
			failure := protocol.NewDomainError("OP_RECEIPT_UNKNOWN", http.StatusConflict, false, "", "tool intent could not be reserved; execution stopped", err)
			return OpResult{Op: cmd.Op, ErrorCode: failure.Code, Error: failure.Message, fatal: failure}
		}
	}
	r.report("tool_start", id+" op="+op)
	defer func() {
		phase := "tool_complete"
		if err := budgetErr(ctx); err != nil && result.fatal == nil {
			if parentCtx, ok := ctx.Value(readStepParentCtxKey{}).(context.Context); ok && parentCtx != nil && budgetErr(parentCtx) == nil {
				result.OK = false
				result.ErrorCode = "TOOL_TIMEOUT"
				result.Error = "read-only tool timed out; narrow path or pattern and retry"
			} else {
				result.OK, result.fatal = false, err
				result.ErrorCode, result.Error = "OP_INTERRUPTED", err.Error()
			}
		}
		if result.ErrorCode != "TOOL_TIMEOUT" && (ctx.Err() != nil || result.Op == "" || result.ErrorCode == "UPLOAD_UNKNOWN" || result.ErrorCode == "OP_INTERRUPTED") {
			phase = "tool_unknown"
		}
		if cfg.OnOperation != nil {
			status := "completed"
			if !result.OK {
				status = "failed"
			}
			if phase == "tool_unknown" {
				status = "unknown"
			}
			if err := cfg.OnOperation(turn, index, op, digest, status); err != nil {
				phase = "tool_unknown"
				result.OK = false
				result.ErrorCode, result.Error = "OP_RECEIPT_UNKNOWN", "could not save tool outcome; do not replay"
				result.fatal = protocol.NewDomainError(result.ErrorCode, http.StatusConflict, false, "", result.Error, err)
			}
		}
		r.report(phase, fmt.Sprintf("%s %s elapsedMs=%d", id, formatOpLogLine(op, result), time.Since(start).Milliseconds()))
	}()
	return r.executeOp(ctx, slot, cfg, mode, shell, cmd)
}
