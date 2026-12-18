package shellbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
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
