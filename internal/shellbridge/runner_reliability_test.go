package shellbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"webllm-local-agent/internal/extbridge"
	"webllm-local-agent/internal/protocol"
)

type runnerRPC func(context.Context, string, map[string]any) (json.RawMessage, error)

func (f runnerRPC) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return f(ctx, method, params.(map[string]any))
}

func TestVisibleWindowStopsBeforePreparation(t *testing.T) {
	for _, reply := range []string{`{"windowState":"normal","focused":false}`, `{"windowState":"minimized","focused":true}`} {
		r := NewRunner(runnerRPC(func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			if method != "worker.open" || params["windowState"] != "minimized" {
				t.Fatal(method, params)
			}
			return json.RawMessage(reply), nil
		}), nil, RoomHooks{})
		if err := r.openAndPrepareWorker(t.Context(), "slot", DefaultGeminiURL, false); rpcCode(err) != "WORKER_WINDOW_VISIBLE" {
			t.Fatal(err)
		}
	}
}

func TestErrorPageReplacementRejectsAmbiguousReleaseOrReusedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, close, second string
		opens               int
	}{
		{"retained", `{"closed":false,"tabId":7,"windowId":8}`, "", 1},
		{"different tab", `{"closed":true,"tabId":9,"windowId":8}`, "", 1},
		{"different window", `{"closed":true,"tabId":7,"windowId":9}`, "", 1},
		{"missing new generation", "", `{"tabId":9,"windowId":8}`, 2},
		{"old generation", "", `{"tabId":9,"windowId":8,"generation":1}`, 2},
		{"same tab", "", `{"tabId":7,"windowId":8,"generation":2}`, 2},
		{"changed auth user", "", `{"tabId":9,"windowId":8,"generation":2,"actualAuthUser":1}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var opens, prepares, closes int
				r := NewRunner(runnerRPC(func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
					switch method {
					case "worker.open":
						opens++
						if opens == 1 {
							return json.RawMessage(`{"tabId":7,"windowId":8,"generation":1,"actualAuthUser":0}`), nil
						}
						if params["freshWorker"] != true {
							t.Fatal("replacement did not ask for a new page")
						}
						return json.RawMessage(tc.second), nil
					case "worker.prepareNeon":
						prepares++
						return nil, errors.New("EXT_RPC_ERROR: Frame with ID 0 is showing error page")
					case "worker.close":
						closes++
						if params["generation"] != int64(1) || params["slot"] != "slot" {
							t.Fatal(params)
						}
						if tc.close != "" {
							return json.RawMessage(tc.close), nil
						}
						return json.RawMessage(`{"closed":true,"tabId":7,"windowId":8}`), nil
					default:
						t.Fatal(method)
						return nil, nil
					}
				}), nil, RoomHooks{})
				err := r.openAndPrepareWorker(t.Context(), "slot", DefaultGeminiURL, false)
				if rpcCode(err) != "SLOT_CHANGED" || opens != tc.opens || prepares != 1 || closes != 1 {
					t.Fatal(err, opens, prepares, closes)
				}
			})
		})
	}
}

func TestStartupRequestsAreNotAGeneratingTurn(t *testing.T) {
	for _, tc := range []struct {
		name, next   string
		sends, polls int
	}{
		{"settles", `{"state":"idle","generation":8}`, 1, 2},
		{"background requests", `{"state":"running","generation":8,"activeFetches":4}`, 1, 13},
		{"real stop", `{"state":"running","generation":8,"hasStop":true,"activeFetches":5}`, 0, 2},
		{"arriving message", `{"state":"done","generation":8,"uqCount":1,"respCount":1}`, 0, 2},
		{"verification", `{"state":"captcha","generation":8}`, 0, 2},
		{"changed slot", `{"state":"idle","generation":9}`, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends, polls int
				r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
					if method == "worker.send" {
						sends++
						return json.RawMessage(`{"ok":true,"acknowledged":true,"generation":8}`), nil
					}
					polls++
					if polls == 1 {
						return json.RawMessage(`{"state":"idle","generation":8,"activeFetches":5}`), nil
					}
					return json.RawMessage(tc.next), nil
				}), nil, RoomHooks{})
				_, _, err := r.submit(t.Context(), "slot", "test", time.Time{})
				if sends != tc.sends || polls != tc.polls || (err == nil) != (sends == 1) {
					t.Fatalf("sends=%d polls=%d err=%v", sends, polls, err)
				}
			})
		})
	}
}

func TestReviewPollNeverStartsAnotherSubmission(t *testing.T) {
	for _, state := range []string{"upload_unknown", "submit_unknown"} {
		var calls []string
		r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
			calls = append(calls, method)
			return json.RawMessage(`{"state":"` + state + `","observedState":"done","reviewRequired":true,"uqCount":1,"respCount":1}`), nil
		}), nil, RoomHooks{})
		_, _, err := r.sendAndWait(t.Context(), "s", "new", time.Second, time.Millisecond)
		if rpcCode(err) != strings.ToUpper(state) || strings.Join(calls, ",") != "worker.poll" {
			t.Fatalf("state=%s error=%v calls=%v", state, err, calls)
		}
	}
}

func TestMalformedBaselineCannotFallBackToSending(t *testing.T) {
	for _, next := range []string{`{}`, `{"state":"future_state"}`, ""} {
		synctest.Test(t, func(t *testing.T) {
			var calls []string
			r := NewRunner(runnerRPC(func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
				calls = append(calls, method)
				if len(calls) == 1 {
					return json.RawMessage(`{"state":"unknown"}`), nil
				}
				if next == "" {
					return nil, errors.New("EXEC_EMPTY: missing observation")
				}
				return json.RawMessage(next), nil
			}), nil, RoomHooks{})
			_, _, err := r.submit(t.Context(), "s", "new", time.Time{})
			if err == nil || strings.Join(calls, ",") != "worker.poll,worker.poll" {
				t.Fatalf("error=%v calls=%v", err, calls)
			}
		})
	}
}

func TestAmbiguousSendIsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		err       error
	}{
		{"lost receipt", "", &extbridge.RPCError{Code: "SUBMIT_UNKNOWN", Message: "EXT_RECONNECTED: NO_TEXTBOX"}},
		{"legacy click", "", errors.New("SEND_NOT_SUBMITTED: mode_switcher_missing")},
		{"empty receipt", `{}`, nil},
		{"invalid receipt", `{`, nil},
		{"missing confirmation", `{"ok":true,"triggered":true}`, nil},
		{"negative confirmation", `{"ok":true,"acknowledged":false}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
				calls = append(calls, method)
				if method == "worker.poll" {
					return json.RawMessage(`{"state":"idle"}`), nil
				}
				return json.RawMessage(tc.raw), tc.err
			}), nil, RoomHooks{})
			_, _, err := r.sendAndWait(t.Context(), "s", "go", time.Second, time.Millisecond)
			de, ok := protocol.AsDomainError(err)
			if !ok || de.Code != "SUBMIT_UNKNOWN" || de.Retryable || strings.Join(calls, ",") != "worker.poll,worker.send" {
				t.Fatalf("error=%v calls=%v", err, calls)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("lost cause: %v", err)
			}
		})
	}
}

func TestQuotaAlertStopsTurn(t *testing.T) {
	for _, afterSend := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			sends, alerts := 0, 0
			r := NewRunner(runnerRPC(func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
				switch method {
				case "worker.poll":
					if afterSend && sends == 0 {
						return json.RawMessage(`{"state":"idle","alerts":["PAGE_ALERT"]}`), nil
					}
					alerts++
					return json.RawMessage(`{"state":"idle","alerts":["PAGE_ALERT","QUOTA_EXHAUSTED"]}`), nil
				case "worker.send":
					sends++
					return json.RawMessage(`{"ok":true,"acknowledged":true}`), nil
				}
				t.Fatal(method)
				return nil, nil
			}), nil, RoomHooks{})
			_, _, err := r.sendAndWait(t.Context(), "s", "hello", time.Minute, time.Second)
			de, ok := protocol.AsDomainError(err)
			if !ok || de.Code != "QUOTA_EXHAUSTED" || de.AccountAction != protocol.AccountActionMarkQuotaExhausted || alerts != 1 || sends > 1 || (sends == 1) != afterSend {
				t.Fatal(err, alerts, sends)
			}
		})
	}
}

func TestTurnBudgetIncludesBaselineSendAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var sends int
		r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
			deadline, ok := ctx.Deadline()
			if !ok || deadline != start.Add(3*time.Second) {
				t.Fatalf("%s deadline=%v", method, deadline)
			}
			switch method {
			case "worker.poll":
				time.Sleep(time.Second)
				return json.RawMessage(`{"state":"idle"}`), nil
			case "worker.send":
				sends++
				return nil, &extbridge.RPCError{Code: "NO_TEXTBOX"}
			}
			t.Fatalf("unexpected %s", method)
			return nil, nil
		}), nil, RoomHooks{})
		_, _, err := r.sendAndWait(t.Context(), "s", "hello", 3*time.Second, time.Second)
		if err == nil || sends != 1 || time.Since(start) != 3*time.Second {
			t.Fatalf("err=%v sends=%d elapsed=%v", err, sends, time.Since(start))
		}
	})
}

func TestJobDeadlineReservesTwoReplyPollsBeforeSending(t *testing.T) {
	for _, tc := range []struct {
		name             string
		budget, baseline time.Duration
		retry, cancel    bool
		wantSends        int
	}{
		{"cutoff during submission", 1493 * time.Millisecond, 0, false, false, 0},
		{"baseline consumed budget", 4 * time.Second, time.Second, false, false, 0},
		{"retry no longer fits", 5 * time.Second, 0, true, false, 1},
		{"cancel during hold", 3 * time.Second, 0, false, true, 0},
		{"two observations fit", 4 * time.Second, 0, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				if tc.cancel {
					time.AfterFunc(100*time.Millisecond, cancel)
				}
				sends, stops, submitEvents := 0, 0, 0
				r := NewRunner(runnerRPC(func(_ context.Context, method string, p map[string]any) (json.RawMessage, error) {
					switch method {
					case "worker.poll":
						if sends == 0 {
							time.Sleep(tc.baseline)
							return json.RawMessage(`{"state":"idle"}`), nil
						}
						return json.RawMessage(`{"state":"done","msgText":"ok","respCount":1,"uqCount":1,"responseBound":true,"respReady":true}`), nil
					case "worker.send":
						sends++
						if tc.retry {
							return nil, &extbridge.RPCError{Code: "NO_TEXTBOX"}
						}
						return json.RawMessage(`{"ok":true,"acknowledged":true}`), nil
					case "worker.stop":
						stops++
					}
					return nil, nil
				}), nil, RoomHooks{})
				r.phase = func(phase, detail string) {
					if phase == "submit" {
						submitEvents++
					}
				}
				text, _, err := r.sendAndWait(ctx, "slot", "test", time.Minute, 1500*time.Millisecond)
				if sends != tc.wantSends || submitEvents != sends || stops != 0 {
					t.Fatal(sends, submitEvents, stops, err)
				}
				if tc.cancel {
					if !errors.Is(err, context.Canceled) || time.Since(start) != 100*time.Millisecond {
						t.Fatal(err, time.Since(start))
					}
				} else if tc.retry || tc.wantSends == 0 {
					if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != tc.budget {
						t.Fatal(err, time.Since(start))
					}
				} else if err != nil || text != "ok" {
					t.Fatal(text, err)
				}
			})
		})
	}
}

func TestBoundReplyAfterReconnect(t *testing.T) {
	for _, changed := range []bool{true, false} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends, polls int
				var deltas []string
				r := NewRunner(runnerRPC(func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
					if polls > 0 && (p["generation"] != int64(42) || p["convId"] != "chat") {
						t.Fatalf("lost binding: %v", p)
					}
					switch method {
					case "worker.send":
						sends++
						return json.RawMessage(`{"generation":42,"acknowledged":true,"triggered":true,"convId":"chat"}`), nil
					case "worker.poll":
						if p["activate"] != false || p["readOnly"] != true {
							t.Fatalf("mutating poll: %v", p)
						}
						polls++
						switch polls {
						case 1:
							return json.RawMessage(`{"generation":42,"state":"done","chatId":"chat","respCount":3,"uqCount":3,"msgText":"ACK"}`), nil
						case 2:
							return json.RawMessage(`{"generation":42,"state":"done","respCount":4,"uqCount":4,"responseBound":false,"msgText":"stale"}`), nil
						case 3:
							return nil, &extbridge.RPCError{Code: "EXT_DISCONNECTED"}
						}
						if changed {
							return json.RawMessage(`{"generation":43,"state":"done","responseBound":true,"msgText":"wrong"}`), nil
						}
						return json.RawMessage(`{"generation":42,"state":"done","responseBound":true,"respReady":true,"respCount":3,"uqCount":3,"msgText":"ACK"}`), nil
					}
					t.Fatalf("unexpected method: %s", method)
					return nil, nil
				}), nil, RoomHooks{})
				text, _, err := r.sendAndWaitWithDelta(t.Context(), "s", "again", time.Minute, time.Second, func(s string) { deltas = append(deltas, s) })
				if sends != 1 {
					t.Fatalf("sends=%d", sends)
				}
				if changed {
					if rpcCode(err) != "SLOT_CHANGED" || len(deltas) != 0 || text != "" {
						t.Fatalf("err=%v text=%s deltas=%v", err, text, deltas)
					}
				} else if err != nil || text != "ACK" || strings.Join(deltas, ",") != "ACK" || polls != 5 {
					t.Fatalf("err=%v text=%s deltas=%v polls=%d", err, text, deltas, polls)
				}
			})
		})
	}
}

func TestNoPartialToolExecutionOrStaleDelta(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var calls int
		var phases, deltas []string
		ext := &scriptedPollExt{prePoll: map[string]any{"state": "done", "respCount": 1, "uqCount": 1}}
		add := func(state, text string, signals map[string]any, count int) {
			p := map[string]any{"state": state, "msgText": text, "respCount": 2, "uqCount": 2}
			for k, v := range signals {
				p[k] = v
			}
			for range count {
				ext.polls = append(ext.polls, p)
			}
		}
		add("done", "old", map[string]any{"respCount": 1, "uqCount": 1}, 4)
		for _, signals := range []map[string]any{{"thinking": true}, {"activeFetches": 1}, {"hasStop": true}, {"generating": true}, {"respReady": false}} {
			add("done", "@@TOOL incomplete {}", signals, 4)
		}
		add("running", "@@TOOL incomplete {}", nil, 5)
		add("done", "@@TOOL incomplete {}\n@@SH\necho half", nil, 5)
		add("done", "@@TOOL incomplete {}\n@@BRIDGE {", nil, 5)
		add("done", "@@TOOL incomplete {}", nil, 1)
		add("done", "@@TOOL complete {}\n@@DONE success", nil, 2)
		r := NewRunner(ext, ws, RoomHooks{RunTool: func(ctx context.Context, name, args string) (string, error) {
			calls++
			if name != "complete" {
				t.Fatalf("partial tool call: %s", name)
			}
			return "ok", nil
		}})
		r.silentStableAfter = time.Second
		res, err := r.Run(t.Context(), RunConfig{Mode: "sandbox", Prompt: "private task", PollInterval: time.Second, TurnTimeout: time.Minute, DisablePacing: true,
			OnPhase: func(_ int, phase, detail string) { phases = append(phases, phase+" "+detail) },
			OnDelta: func(s string) { deltas = append(deltas, s) },
		})
		joined := strings.Join(phases, ";")
		if err != nil || res.Summary != "success" || ext.sendCount != 1 || calls != 1 || strings.Contains(strings.Join(deltas, ";"), "old") ||
			!strings.Contains(joined, "tool_start opId=1.1") || !strings.Contains(joined, "tool_complete opId=1.1") || strings.Contains(joined, "private task") || strings.Contains(joined, "@@") {
			t.Fatalf("err=%v calls=%d phases=%v deltas=%v", err, calls, phases, deltas)
		}
	})
}

func TestUploadUnknownCannotFallThroughToNextOp(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(ws.Root, "preview.txt")
	if err := os.WriteFile(file, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, initial := range []bool{true, false} {
		t.Run(fmt.Sprintf("initial=%v", initial), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				deadline, _ := ctx.Deadline()
				var calls int
				ext := &mockExt{replies: []string{"@@UPLOAD preview.txt\n@@BRIDGE {\"op\":\"write\",\"path\":\"forbidden\",\"content\":\"x\"}"}}
				r := NewRunner(runnerRPC(func(c context.Context, method string, p map[string]any) (json.RawMessage, error) {
					if method == "worker.uploadFile" {
						calls++
						if d, ok := c.Deadline(); !ok || !d.Equal(deadline) {
							t.Fatalf("upload deadline=%v, want %v", d, deadline)
						}
						return nil, &extbridge.RPCError{Code: "UPLOAD_UNKNOWN", Message: "EXT_RECONNECTED: lost receipt"}
					}
					return ext.Call(c, method, p)
				}), ws, RoomHooks{})
				cfg := RunConfig{Mode: "sandbox", Prompt: "go", PollInterval: time.Second, DisablePacing: true}
				if initial {
					cfg.Attachments = []string{file, file}
				}
				_, err := r.Run(ctx, cfg)
				if rpcCode(err) != "UPLOAD_UNKNOWN" || !strings.Contains(err.Error(), "EXT_RECONNECTED") || calls != 1 || (initial && ext.sendCount != 0) || (!initial && ext.sendCount != 1) {
					t.Fatalf("err=%v uploads=%d sends=%d", err, calls, ext.sendCount)
				}
				if _, err := os.Stat(filepath.Join(ws.Root, "forbidden")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected write: %v", err)
				}
			})
		})
	}
}

func TestBudgetStopsWriteAfterAuthorization(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		ext := &mockExt{replies: []string{`@@BRIDGE [{"op":"write","path":"late","content":"x"},{"op":"done","summary":"late"}]`}}
		r := NewRunner(ext, ws, RoomHooks{Authorize: func(c context.Context, req AuthRequest) (bool, string) {
			<-c.Done()
			return true, ""
		}})
		var phases []string
		res, err := r.Run(ctx, RunConfig{Mode: "sandbox", Prompt: "go", DisablePacing: true, PollInterval: time.Second, OnPhase: func(_ int, phase, _ string) { phases = append(phases, phase) }})
		if !errors.Is(err, context.DeadlineExceeded) || res.Summary != "" || ext.sendCount != 1 || phases[len(phases)-1] != "tool_unknown" {
			t.Fatalf("err=%v res=%+v phases=%v", err, res, phases)
		}
		if _, err := os.Stat(filepath.Join(ws.Root, "late")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("write after deadline: %v", err)
		}
	})
}

func TestSSHDeadlineFeedback(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode string
		budget     int
		want       []int
	}{
		{"two thresholds", "ssh", 310, []int{3, 5}},
		{"skip first threshold", "ssh", 140, []int{2}},
		{"no deadline", "ssh", 0, nil},
		{"long deadline", "ssh", 1200, nil},
		{"sandbox", "sandbox", 310, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.budget > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Duration(tc.budget)*time.Second)
					defer cancel()
				}
				ext := &mockExt{}
				delays := []int{40, 50, 50, 60, 50}
				if tc.budget == 140 {
					delays = []int{40, 10, 10}
				}
				for i := range delays {
					ext.replies = append(ext.replies, fmt.Sprintf("@@TOOL step%d {}", i))
				}
				ext.replies = append(ext.replies, "@@DONE finished")
				calls := 0
				r := NewRunner(ext, ws, RoomHooks{RunTool: func(_ context.Context, name, args string) (string, error) {
					if calls >= len(delays) || name != fmt.Sprintf("step%d", calls) {
						t.Fatal("unexpected tool call", name)
					}
					time.Sleep(time.Duration(delays[calls]) * time.Second)
					calls++
					return "ok", nil
				}})
				cfg := RunConfig{Mode: tc.mode, Shell: &ShellSession{cwd: ws.Root}, BootstrapPrompt: "frozen prompt", Prompt: "test", TurnTimeout: 15 * time.Second, PollInterval: time.Second, DisablePacing: true, MaxTurns: 10}
				res, err := r.Run(ctx, cfg)
				if err != nil || res.Summary != "finished" || calls != len(delays) || res.OpsExecuted != calls || ext.sendCount != calls+1 || ext.sentPrompts[0] != "frozen prompt" {
					t.Fatalf("err=%v calls=%d sends=%d ops=%d", err, calls, ext.sendCount, res.OpsExecuted)
				}
				var turns []int
				for i, p := range ext.sentPrompts {
					if strings.Contains(p, "[Bridge deadline:") {
						if strings.Contains(p, "\n\n[Bridge deadline:") {
							t.Fatal("deadline reminder introduced a blank paragraph")
						}
						turns = append(turns, i+1)
					}
				}
				if !slices.Equal(turns, tc.want) {
					t.Fatalf("reminders %v, want %v; prompts %q", turns, tc.want, ext.sentPrompts)
				}
			})
		})
	}
}

func TestSSHDeadlineRejectedBatch(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancel()
		ext := &mockExt{replies: []string{
			`@@BRIDGE [{"op":"write","path":"never.txt","content":"invalid"},{"op":"read","path":"../outside"}]`,
			`@@TOOL corrected {}`,
			`@@DONE fixed`,
		}}
		calls := 0
		r := NewRunner(ext, ws, RoomHooks{RunTool: func(_ context.Context, name, args string) (string, error) {
			if name != "corrected" {
				t.Fatal(name)
			}
			calls++
			return "ok", nil
		}})
		res, err := r.Run(ctx, RunConfig{Mode: "ssh", Shell: &ShellSession{cwd: ws.Root}, BootstrapPrompt: "test", DisablePacing: true, MaxTurns: 3, PollInterval: time.Second})
		if err != nil || calls != 1 || res.OpsExecuted != 1 || ext.sendCount != 3 ||
			!strings.Contains(ext.sentPrompts[1], "INVALID_CMD") || !strings.Contains(ext.sentPrompts[1], `"status":"not_started"`) ||
			!strings.Contains(ext.sentPrompts[1], "[Bridge deadline:") || !strings.Contains(ext.sentPrompts[2], "FINAL turn") || strings.Contains(ext.sentPrompts[2], "[Bridge deadline:") {
			t.Fatalf("err=%v ops=%d calls=%d prompts=%q", err, res.OpsExecuted, calls, ext.sentPrompts)
		}
	})
	if _, err := os.Stat(filepath.Join(ws.Root, "never.txt")); !os.IsNotExist(err) {
		t.Fatal("rejected batch wrote a file")
	}
}

func TestFinalTurnAfterRejectedBatch(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ext := &mockExt{replies: []string{`@@BRIDGE {"op":"read","path":"../outside"}`, `@@DONE stopped`}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	res, err := NewRunner(ext, ws, RoomHooks{}).Run(ctx, RunConfig{
		Mode: "ssh", Shell: &ShellSession{cwd: ws.Root}, Prompt: "test", DisablePacing: true, MaxTurns: 2, PollInterval: time.Millisecond,
	})
	if err != nil || res.OpsExecuted != 0 || ext.sendCount != 2 || !strings.Contains(ext.sentPrompts[1], "INVALID_CMD") ||
		strings.Count(ext.sentPrompts[1], "FINAL turn") != 1 || strings.Contains(ext.sentPrompts[1], "[Bridge deadline:") {
		t.Fatalf("err=%v ops=%d prompts=%q", err, res.OpsExecuted, ext.sentPrompts)
	}
}
