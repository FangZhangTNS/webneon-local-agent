package shellbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"webllm-local-agent/internal/extbridge"
)

func TestEdgeCorner(t *testing.T) {
	single := edgeScreen{bounds: edgeRect{0, 0, 1920, 1080}, work: edgeRect{0, 0, 1920, 1040}, border: 8}
	upper := edgeScreen{bounds: edgeRect{1903, -1080, 3823, 0}, work: edgeRect{1903, -1080, 3823, -60}, border: 11}
	left := edgeScreen{bounds: edgeRect{-1280, 0, 0, 720}, work: edgeRect{-1280, 0, 0, 680}, border: 8}
	topBar := single
	topBar.work.top = 40
	leftBar := single
	leftBar.work.left = 40
	for _, tc := range []struct {
		screens []edgeScreen
		x, y    int32
	}{
		{[]edgeScreen{single}, 16, 16},
		{[]edgeScreen{upper, single}, 1922, -1061},
		{[]edgeScreen{single, upper}, 1922, -1061},
		{[]edgeScreen{single, left}, -1264, 16},
		{[]edgeScreen{topBar}, 16, 56},
		{[]edgeScreen{leftBar}, 1920 - 16 + 1280, 16},
	} {
		target, _, ok := edgeCorner(tc.screens, 1280, 800)
		if !ok || target.right != tc.x || target.bottom != tc.y || target.right-target.left != 1280 || target.bottom-target.top != 800 {
			t.Fatalf("%+v: %+v %v", tc, target, ok)
		}
	}
	if _, _, ok := edgeCorner(nil, 1280, 800); ok {
		t.Fatal("no verified screen")
	}
}

func TestEdgeRenderReceipt(t *testing.T) {
	for _, mode := range []string{"ok", "already", "stale", "noFrame", "cancel", "lost", "wrongWindow"} {
		ctx, cancel := context.WithCancel(t.Context())
		var phases []string
		var marker string
		shows := 0
		r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
			if method != "worker.edgeRender" || p["generation"] != int64(9) || p["slot"] != "s" || ctx.Err() != nil {
				t.Fatal(method, p, ctx.Err())
			}
			phase := p["phase"].(string)
			phases = append(phases, phase)
			if phase == "arm" {
				marker = p["marker"].(string)
				if mode == "already" {
					return json.RawMessage(`{"ready":true,"generation":9,"tabId":1,"windowId":2}`), nil
				}
				if mode == "stale" {
					return json.RawMessage(`{"armed":true,"generation":8,"tabId":1,"windowId":2}`), nil
				}
				return json.RawMessage(`{"armed":true,"generation":9,"tabId":1,"windowId":2}`), nil
			}
			if phase != "finish" || p["marker"] != marker {
				t.Fatal(p)
			}
			if mode == "lost" {
				return nil, context.DeadlineExceeded
			}
			if mode == "wrongWindow" {
				return json.RawMessage(`{"ready":true,"frame":true,"generation":9,"tabId":1,"windowId":3}`), nil
			}
			if mode == "noFrame" {
				return json.RawMessage(`{"ready":false,"generation":9,"tabId":1,"windowId":2}`), nil
			}
			return json.RawMessage(`{"ready":true,"frame":true,"generation":9,"tabId":1,"windowId":2}`), nil
		}), nil, RoomHooks{})
		r.binding = workerBinding{Generation: 9, TabID: 1, WindowID: 2}
		err := r.renderAtEdge(ctx, "s", 0, func(ctx context.Context, tag string) error {
			shows++
			if len(marker) != 32 || tag != "WLA-"+marker {
				t.Fatal(tag)
			}
			if mode == "cancel" {
				cancel()
				return ctx.Err()
			}
			return nil
		})
		cancel()
		if (err == nil) != (mode == "ok" || mode == "already") || (shows == 1) != (mode != "already" && mode != "stale") || len(phases) != 1+shows {
			t.Fatal(mode, err, phases, shows)
		}
	}
}

func TestEdgeUploadStopsBeforeInputOnMissingFreshFrame(t *testing.T) {
	if !edgeSupported {
		t.Skip("Windows rendering")
	}
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, name := range []string{"first.txt", "second.txt"} {
		path := filepath.Join(ws.Root, name)
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		files = append(files, path)
	}
	var uploads, checks int
	r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
		switch method {
		case "worker.open":
			return json.RawMessage(`{"windowState":"minimized","generation":9,"tabId":1,"windowId":2}`), nil
		case "worker.prepareNeon":
			return json.RawMessage(`{"ready":true,"quillStart":true,"generation":9,"tabId":1,"windowId":2}`), nil
		case "worker.uploadFile":
			uploads++
			return json.RawMessage(`{"uploaded":true}`), nil
		case "worker.edgeRender":
			checks++
			if checks == 1 && uploads == 0 {
				return json.RawMessage(`{"ready":true,"generation":9,"tabId":1,"windowId":2}`), nil
			}
			if p["attachmentCount"] != 2 || uploads != 2 {
				t.Fatal(p, uploads)
			}
			return json.RawMessage(`{"ready":false,"generation":9,"tabId":1,"windowId":2}`), nil
		}
		t.Fatalf("unexpected action: %s", method)
		return nil, nil
	}), ws, RoomHooks{})
	_, err = r.Run(t.Context(), RunConfig{Mode: "sandbox", Prompt: "review", Attachments: files, DisablePacing: true})
	if rpcCode(err) != "WORKER_RENDER_UNAVAILABLE" || checks != 2 || uploads != 2 {
		t.Fatal(err, checks, uploads)
	}
}

func TestSubmitRecoversFromSendBtnUnavailableViaEdgeRenderAndSelfDraft(t *testing.T) {
	if !edgeSupported {
		t.Skip("Windows rendering")
	}
	var sendCalls, edgePhases, shows int
	var secondSelfDraft bool
	var recoveryFlag bool
	r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
		switch method {
		case "worker.poll":
			return json.RawMessage(`{"state":"done","respCount":2,"uqCount":2,"generation":9,"tabId":1,"windowId":2,"convId":"conv12345678","responseBound":true,"msgText":"prev"}`), nil
		case "worker.send":
			sendCalls++
			if sendCalls == 1 {
				if p["selfDraft"] != nil {
					t.Fatalf("first send attempt must not pass selfDraft: %v", p)
				}
				return nil, &extbridge.RPCError{Code: "SEND_BTN_UNAVAILABLE", Message: "stage=INJECT, expected=6084, boxLeft=6084"}
			}
			secondSelfDraft, _ = p["selfDraft"].(bool)
			return json.RawMessage(`{"ok":true,"acknowledged":true,"generation":9,"tabId":1,"windowId":2,"convId":"conv12345678","baseRespCount":2,"baseUQCount":2}`), nil
		case "worker.edgeRender":
			edgePhases++
			recoveryFlag, _ = p["recovery"].(bool)
			if p["phase"] == "arm" {
				return json.RawMessage(`{"armed":true,"generation":9,"tabId":1,"windowId":2}`), nil
			}
			return json.RawMessage(`{"ready":true,"frame":true,"generation":9,"tabId":1,"windowId":2}`), nil
		default:
			t.Fatalf("unexpected rpc: %s", method)
			return nil, nil
		}
	}), nil, RoomHooks{})
	r.binding = workerBinding{Generation: 9, TabID: 1, WindowID: 2, ConvID: "conv12345678"}
	r.edgeShow = func(ctx context.Context, tag string) error {
		shows++
		return nil
	}

	_, ack, err := r.submit(t.Context(), "s", "long prompt payload", time.Time{})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	if !ack || sendCalls != 2 || edgePhases != 2 || shows != 1 || !secondSelfDraft || !recoveryFlag {
		t.Fatalf("unexpected recovery state: ack=%v sendCalls=%d edgePhases=%d shows=%d selfDraft=%v recovery=%v",
			ack, sendCalls, edgePhases, shows, secondSelfDraft, recoveryFlag)
	}
}

func TestOpenAndPrepareAndDeadSilentWatchdogTimeouts(t *testing.T) {
	t.Run("hung worker.open fails fast via openRPCTimeout", func(t *testing.T) {
		r := NewRunner(runnerRPC(func(ctx context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			if method != "worker.open" {
				t.Fatalf("unexpected rpc: %s", method)
			}
			<-ctx.Done()
			return nil, &extbridge.RPCError{Code: "EXT_TIMEOUT", Message: ctx.Err().Error()}
		}), nil, RoomHooks{})
		r.openRPCTimeout = 60 * time.Millisecond
		start := time.Now()
		err := r.openAndPrepareWorker(t.Context(), "s", DefaultGeminiURL, true)
		if err == nil || rpcCode(err) != "EXT_TIMEOUT" {
			t.Fatalf("expected EXT_TIMEOUT, got %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("openAndPrepareWorker hung too long: %s", time.Since(start))
		}
	})

	t.Run("dead-silent turn with no generation signals trips noResponseTimeout", func(t *testing.T) {
		sent := false
		r := NewRunner(runnerRPC(func(ctx context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			switch method {
			case "worker.poll":
				if !sent {
					return json.RawMessage(`{"state":"idle","respCount":0,"uqCount":0,"generation":5}`), nil
				}
				return json.RawMessage(`{"state":"running","respCount":0,"uqCount":1,"respReady":false,"hasStop":false,"thinking":false,"activeFetches":0,"generation":5}`), nil
			case "worker.send":
				sent = true
				return json.RawMessage(`{"ok":true,"acknowledged":true,"generation":5,"tabId":1,"windowId":2,"baseRespCount":0,"baseUQCount":0}`), nil
			case "worker.stop":
				return json.RawMessage(`{"stopped":false}`), nil
			default:
				return json.RawMessage(`{}`), nil
			}
		}), nil, RoomHooks{})
		r.noResponseTimeout = 80 * time.Millisecond
		start := time.Now()
		_, _, err := r.sendAndWait(t.Context(), "s", "hello", 5*time.Second, 15*time.Millisecond)
		if err == nil || rpcCode(err) != "WEBLLM_TIMEOUT" {
			t.Fatalf("expected WEBLLM_TIMEOUT, got %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("dead-silent watchdog took too long: %s", time.Since(start))
		}
	})
}
