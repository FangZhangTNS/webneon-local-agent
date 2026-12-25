package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
)

type turnPoll struct {
	workerBinding
	State             string   `json:"state"`
	Alerts            []string `json:"alerts"`
	RespCount         int      `json:"respCount"`
	UQCount           int      `json:"uqCount"`
	RespReady         *bool    `json:"respReady"`
	ResponseBound     *bool    `json:"responseBound"`
	HasStop           bool     `json:"hasStop"`
	Thinking          bool     `json:"thinking"`
	Waiting           bool     `json:"waiting"`
	Generating        bool     `json:"generating"`
	ProgressNarration bool     `json:"progressNarration,omitempty"`
	ActiveFetches     int      `json:"activeFetches"`
	MsgLen            int      `json:"msgLen"`
	MsgText           string   `json:"msgText"`
	AllText           string   `json:"allText"`
}

func (r *Runner) pollWorker(ctx context.Context, slot string) (turnPoll, error) {
	var st turnPoll
	raw, err := r.callWorkerWithTimeout(ctx, rpcTimeoutOrDefault(r.pollRPCTimeout, DefaultPollRPCTimeout), "worker.poll", map[string]any{"slot": slot, "includeText": true, "activate": false, "readOnly": true})
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("INVALID_POLL: %w", err)
	}
	switch st.State {
	case "upload_unknown":
		return st, unknownReceipt("UPLOAD_UNKNOWN", errors.New("UPLOAD_UNKNOWN: previous upload requires review"))
	case "submit_unknown":
		return st, unknownReceipt("SUBMIT_UNKNOWN", errors.New("SUBMIT_UNKNOWN: previous submission requires review"))
	case "captcha":
		return st, protocol.ErrGeminiCaptcha("manual verification required")
	case "waiting_input":
		st.Waiting = true
	case "idle", "running", "streaming", "generating", "thinking", "needs_flush", "done":
	default:
		return st, errors.New("INVALID_POLL: missing or unsupported state")
	}
	if err := r.binding.observe(st.workerBinding); err != nil {
		return st, err
	}
	if slices.Contains(st.Alerts, "QUOTA_EXHAUSTED") {
		return st, protocol.ErrQuotaExhausted("")
	}
	if st.Waiting {
		return st, errors.New("GEMINI_NEED_INPUT: task is waiting for human input")
	}
	return st, nil
}

func canResumePoll(err error, binding workerBinding) bool {
	switch rpcCode(err) {
	case "EXT_RECONNECTED", "EXT_DISCONNECTED", "EXT_NOT_CONNECTED", "EXT_PROFILE_NOT_CONNECTED", "EXT_WRITE_FAILED", "EXT_TIMEOUT":
		return binding.Generation != 0
	case "SLOT_BUSY", "EXEC_EMPTY", "INVALID_POLL":
		return true
	}
	return false
}

// Only an explicit pre-action refusal may repeat worker.send. The extension
// already observed the page after a click; losing that receipt is terminal.
func (r *Runner) submit(ctx context.Context, slot, prompt string, submitBefore time.Time) (turnPoll, bool, error) {
	r.report("prepare", "checking previous turn")
	var base turnPoll
	var preErr, invalidPoll error
	for attempt := 0; attempt < 2; attempt++ {
		base, preErr = r.pollWorker(ctx, slot)
		if preErr == nil {
			break
		}
		if ctx.Err() != nil {
			return base, false, ctx.Err()
		}
		switch rpcCode(preErr) {
		case "INVALID_POLL":
			invalidPoll = preErr
		case "EXEC_EMPTY":
		default:
			return base, false, fmt.Errorf("worker.poll: %w", preErr)
		}
		if attempt == 0 {
			if err := waitHumanPacing(ctx, 250*time.Millisecond, 250*time.Millisecond); err != nil {
				return base, false, err
			}
		}
	}
	if preErr != nil && invalidPoll != nil {
		return base, false, fmt.Errorf("worker.poll: %w", invalidPoll)
	}
	if prev := r.lastBoundReply; prev.text != "" {
		if preErr != nil {
			return base, false, fmt.Errorf("worker.poll: %w", preErr)
		}
		for i := 0; ; i++ {
			text := strings.TrimSpace(base.MsgText)
			if text == "" && prev.state == "needs_flush" {
				text = strings.TrimSpace(base.AllText)
			}
			if base.ResponseBound == nil || !*base.ResponseBound || base.RespCount != prev.respCount || base.UQCount != prev.uqCount || text != prev.text {
				return base, false, &extbridge.RPCError{Code: "CONVERSATION_CHANGED", Message: "previous reply changed after extraction"}
			}
			if !base.busy() {
				break
			}
			// A completed reply can start a background fetch between extraction and the next turn.
			if i >= 12 || base.ActiveFetches <= 0 || base.HasStop || base.Thinking || base.Generating || (base.State != "running" && base.State != "done" && base.State != "needs_flush") {
				break
			}
			if err := waitHumanPacing(ctx, 500*time.Millisecond, 500*time.Millisecond); err != nil {
				return base, false, err
			}
			base, preErr = r.pollWorker(ctx, slot)
			if preErr != nil {
				return base, false, fmt.Errorf("worker.poll: %w", preErr)
			}
		}
	}
	if preErr == nil && base.busy() {
		// A fresh composer may still be loading. Let requests settle, but never send
		// across a generation signal, a changed conversation or an arriving message.
		for i := 0; i < 12 && base.busy() && base.loadingEmptyPage(); i++ {
			if err := waitHumanPacing(ctx, 500*time.Millisecond, 500*time.Millisecond); err != nil {
				return base, false, err
			}
			st, err := r.pollWorker(ctx, slot)
			if err != nil {
				return base, false, fmt.Errorf("worker.poll: %w", err)
			}
			if !st.emptyPage() {
				return st, false, &extbridge.RPCError{Code: "WORKER_BUSY", Message: "conversation changed during page load"}
			}
			base = st
		}
		if base.busy() && !base.loadingEmptyPage() {
			return base, false, &extbridge.RPCError{Code: "WORKER_BUSY", Message: "previous turn still generating"}
		}
	}
	var sent struct {
		workerBinding
		OK            *bool `json:"ok"`
		Acknowledged  *bool `json:"acknowledged"`
		Triggered     bool  `json:"triggered"`
		BaseRespCount *int  `json:"baseRespCount"`
		BaseUQCount   *int  `json:"baseUQCount"`
	}
	start := time.Now()
	retrySelfDraft := false
	for attempt := 1; ; attempt++ {
		if err := budgetErr(ctx); err != nil {
			return base, false, err
		}
		if !submitBefore.IsZero() && !time.Now().Before(submitBefore) {
			r.report("prepare", "insufficient time for two reply polls; no submission")
			// Preserve the caller's cutoff and allow cancellation without touching the page.
			<-ctx.Done()
			return base, false, ctx.Err()
		}
		r.report("submit", fmt.Sprintf("attempt=%d baseRespCount=%d baseUQCount=%d", attempt, base.RespCount, base.UQCount))
		if err := budgetErr(ctx); err != nil {
			return base, false, err
		}
		sendParams := map[string]any{"slot": slot, "prompt": prompt}
		if retrySelfDraft {
			sendParams["selfDraft"] = true
		}
		raw, err := r.callWorkerWithTimeout(ctx, rpcTimeoutOrDefault(r.sendRPCTimeout, DefaultSendRPCTimeout), "worker.send", sendParams)
		if err != nil {
			code := rpcCode(err)
			if attempt == 1 && (code == "NO_TEXTBOX" || code == "MODE_SWITCHER_MISSING") {
				if err := waitHumanPacing(ctx, 2*time.Second, 2*time.Second); err != nil {
					return base, false, err
				}
				continue
			}
			if attempt == 1 && code == "SEND_BTN_UNAVAILABLE" && edgeSupported &&
				r.binding.Generation > 0 && r.binding.TabID > 0 && r.binding.WindowID > 0 {
				r.report("submit", "send button unavailable on hidden tab; painting edge frame and retrying once")
				show := r.edgeShow
				if show == nil {
					show = showWorkerEdge
				}
				if edgeErr := r.renderAtEdgeRecovery(ctx, slot, r.pendingAttachments, show); edgeErr != nil {
					r.log("stderr", fmt.Sprintf("worker.edgeRender recovery failed: %v", edgeErr))
					return base, false, fmt.Errorf("worker.send: %w", err)
				}
				retrySelfDraft = true
				continue
			}
			if code == "SUBMIT_UNKNOWN" || code == "SEND_NOT_SUBMITTED" || code == "EXT_TIMEOUT" || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				r.report("submit_unknown", "code="+code)
				return base, false, unknownReceipt("SUBMIT_UNKNOWN", err)
			}
			if code == "UPLOAD_UNKNOWN" {
				return base, false, unknownReceipt(code, err)
			}
			return base, false, fmt.Errorf("worker.send: %w", err)
		}
		if json.Unmarshal(raw, &sent) != nil || (sent.OK != nil && !*sent.OK) ||
			(sent.Acknowledged != nil && !*sent.Acknowledged) ||
			(sent.Acknowledged == nil && (sent.Triggered || sent.Generation != 0 || r.binding.Generation != 0 ||
				(sent.OK == nil && sent.ConvID == "" && sent.BaseRespCount == nil))) {
			return base, false, unknownReceipt("SUBMIT_UNKNOWN", errors.New("INVALID_SEND_RECEIPT"))
		}
		break
	}
	r.pendingAttachments = 0
	if err := r.binding.observe(sent.workerBinding); err != nil {
		return base, false, unknownReceipt("SUBMIT_UNKNOWN", err)
	}
	if preErr != nil && sent.BaseRespCount == nil && sent.Acknowledged == nil {
		return base, false, unknownReceipt("SUBMIT_UNKNOWN", fmt.Errorf("PRE_POLL_FAILED: %w", preErr))
	}
	if sent.BaseRespCount != nil {
		base.RespCount = max(base.RespCount, *sent.BaseRespCount)
	}
	if sent.BaseUQCount != nil {
		base.UQCount = max(base.UQCount, *sent.BaseUQCount)
	}
	r.report("ack", fmt.Sprintf("submitAckMs=%d acknowledged=%v", time.Since(start).Milliseconds(), sent.Acknowledged != nil))
	return base, sent.Acknowledged != nil || base.ResponseBound != nil, nil
}

func (st turnPoll) emptyPage() bool {
	return st.Generation != 0 && st.ConvID == "" && st.ChatID == "" && st.UQCount == 0 && st.RespCount == 0 &&
		st.MsgLen == 0 && st.MsgText == "" && st.AllText == "" && (st.RespReady == nil || !*st.RespReady) && (st.ResponseBound == nil || !*st.ResponseBound)
}

func (st turnPoll) loadingEmptyPage() bool {
	return st.emptyPage() && (st.State == "idle" || st.State == "running") && !st.HasStop && !st.Thinking && !st.Waiting && !st.Generating && st.ActiveFetches > 0
}

func (st turnPoll) busy() bool {
	return st.HasStop || st.Thinking || st.Waiting || st.Generating || st.ActiveFetches != 0 ||
		st.State == "streaming" || st.State == "generating" || st.State == "thinking"
}

func (st turnPoll) current(base turnPoll, requireBound bool) bool {
	if st.RespReady != nil && !*st.RespReady {
		return false
	}
	if st.ResponseBound != nil {
		return *st.ResponseBound
	}
	// Legacy adapters have no node identity. A change in text alone can be a
	// rerender of a previous response, even when the new user message exists.
	return !requireBound && st.RespCount > base.RespCount && st.RespCount >= st.UQCount &&
		(st.UQCount > base.UQCount || (st.UQCount == 0 && base.UQCount == 0))
}

type replySample struct {
	text, state        string
	respCount, uqCount int
}

func (st turnPoll) sample(interval, silentAfter time.Duration) (replySample, time.Duration, bool) {
	if st.busy() || (st.State != "done" && st.State != "needs_flush") {
		return replySample{}, 0, false
	}
	sample := replySample{strings.TrimSpace(st.MsgText), st.State, st.RespCount, st.UQCount}
	grace := time.Duration(0) // The caller requires two matching, consecutive observations.
	if st.State == "needs_flush" {
		grace = silentAfter
		if sample.text == "" {
			sample.text = strings.TrimSpace(st.AllText)
		}
		if sample.text == "" || (st.ResponseBound == nil && strings.Contains(sample.text, "@@")) {
			return replySample{}, 0, false
		}
	} else if sample.text == "" {
		grace = min(4*interval, 6*time.Second)
	}
	if st.ProgressNarration {
		// Task Mode sub-step pauses can exceed a few poll intervals before the final
		// answer streams. Extend quiet stability while keeping fast unit-test windows.
		grace = max(grace, silentAfter)
		if silentAfter >= time.Second {
			grace = max(grace, 30*time.Second)
		}
	}
	if strings.Contains(sample.text, "@@") {
		if _, err := extractCommands(sample.text, true); errors.Is(err, errIncomplete) {
			// A visibly incomplete batch may still be streaming. A permanent syntax
			// error must eventually reach the validator rather than time out.
			grace = max(grace, 6*interval)
		}
	}
	return sample, grace, true
}
