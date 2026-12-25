package shellbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"

	"webllm-local-agent/internal/extbridge"
)

type edgeRect struct{ left, top, right, bottom int32 }
type edgeScreen struct {
	bounds, work edgeRect
	border       int32
}

// Leave the lower corner of the page on screen, keeping browser tabs above it.
func edgeCorner(screens []edgeScreen, width, height int32) (edgeRect, edgeScreen, bool) {
	var best edgeScreen
	var target edgeRect
	found := false
	for i, s := range screens {
		if s.border < 0 || s.border > 48 || s.work.top-s.bounds.top > 160 || s.work.left >= s.work.right || s.work.top >= s.work.bottom {
			continue
		}
		if found && (s.bounds.top > best.bounds.top || s.bounds.top == best.bounds.top && s.bounds.left >= best.bounds.left) {
			continue
		}
		n := s.border + 8
		for _, left := range []int32{s.bounds.left + n - width, s.bounds.right - n} {
			if left < s.bounds.left && s.work.left != s.bounds.left || left >= s.bounds.left && s.work.right != s.bounds.right {
				continue
			}
			bottom := s.work.top + n
			candidate := edgeRect{left, bottom - height, left + width, bottom}
			clear := true
			for j, other := range screens {
				b := other.bounds
				if i != j && left < b.right && candidate.right > b.left && candidate.top < b.bottom && bottom > b.top {
					clear = false
					break
				}
			}
			if clear {
				target, best, found = candidate, s, true
				break
			}
		}
	}
	return target, best, found
}

func edgeFailure() error {
	return &extbridge.RPCError{Code: "WORKER_RENDER_UNAVAILABLE", Message: "could not verify background rendering before input"}
}

func (r *Runner) renderAtEdge(ctx context.Context, slot string, attachmentCount int, show func(context.Context, string) error) error {
	return r.renderAtEdgeWithOptions(ctx, slot, attachmentCount, false, show)
}

func (r *Runner) renderAtEdgeRecovery(ctx context.Context, slot string, attachmentCount int, show func(context.Context, string) error) error {
	return r.renderAtEdgeWithOptions(ctx, slot, attachmentCount, true, show)
}

func (r *Runner) renderAtEdgeWithOptions(ctx context.Context, slot string, attachmentCount int, recovery bool, show func(context.Context, string) error) error {
	if r.binding.Generation <= 0 || r.binding.TabID <= 0 || r.binding.WindowID <= 0 || (!recovery && r.binding.ConvID != "") {
		return edgeFailure()
	}
	if show == nil {
		show = showWorkerEdge
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	marker := hex.EncodeToString(nonce[:])
	type receipt struct {
		workerBinding
		Armed, Ready, Frame bool
	}
	call := func(ctx context.Context, phase string) (receipt, error) {
		var v receipt
		params := map[string]any{"slot": slot, "marker": marker, "phase": phase, "attachmentCount": attachmentCount}
		if recovery {
			params["recovery"] = true
		}
		raw, err := r.callWorkerWithTimeout(ctx, rpcTimeoutOrDefault(r.edgeRPCTimeout, DefaultEdgeRPCTimeout), "worker.edgeRender", params)
		if err != nil {
			return v, err
		}
		if json.Unmarshal(raw, &v) != nil || v.Generation != r.binding.Generation || v.WindowID != r.binding.WindowID || v.TabID != r.binding.TabID {
			return v, &extbridge.RPCError{Code: "SLOT_CHANGED", Message: "render binding changed"}
		}
		return v, nil
	}
	start, err := call(ctx, "arm")
	if err != nil {
		return err
	}
	if !start.Armed {
		if start.Ready && attachmentCount == 0 && !recovery {
			return nil
		}
		return edgeFailure()
	}
	showErr := show(ctx, "WLA-"+marker)
	if showErr == nil {
		select {
		case <-ctx.Done():
			showErr = ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	end, err := call(cleanup, "finish")
	if err != nil {
		return err
	}
	if showErr != nil {
		return showErr
	}
	if !end.Ready || !end.Frame {
		return edgeFailure()
	}
	return budgetErr(ctx)
}
