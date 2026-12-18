package extbridge

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func dialMultiProfileWS(t *testing.T, addr, path, origin string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Origin: " + origin + "\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read handshake response: %v", err)
	}
	return conn, br, resp.StatusCode
}

func TestBridgeMultiProfileConcurrentRoutingAndIsolation(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	const origin = "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// Connect two isolated Chrome profiles simultaneously with the exact same unpacked extension origin.
	c1, br1, code1 := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=pro-1", origin)
	if code1 != http.StatusSwitchingProtocols {
		t.Fatalf("pro-1 expected 101, got %d", code1)
	}
	defer c1.Close()

	c2, br2, code2 := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=pro-2", origin)
	if code2 != http.StatusSwitchingProtocols {
		t.Fatalf("pro-2 expected 101, got %d", code2)
	}
	defer c2.Close()

	writeMaskedClientText(t, c1, []byte(`{"type":"hello","extensionId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"0.2.11","profileId":"pro-1"}`))
	_ = readServerText(t, br1) // hello_ack
	writeMaskedClientText(t, c2, []byte(`{"type":"hello","extensionId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"0.2.11","profileId":"pro-2"}`))
	_ = readServerText(t, br2) // hello_ack

	st := b.Status()
	if !st.Connected || len(st.Profiles) != 2 {
		t.Fatalf("expected 2 connected profiles, got connected=%v profiles=%+v", st.Connected, st.Profiles)
	}

	// Start responder goroutines for pro-1 and pro-2.
	serveProfile := func(name string, conn net.Conn, br *bufio.Reader, delay time.Duration) {
		for {
			raw := make([]byte, 0)
			var hdr [2]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				return
			}
			length := uint64(hdr[1] & 0x7F)
			if length == 126 {
				var ext [2]byte
				if _, err := io.ReadFull(br, ext[:]); err != nil {
					return
				}
				length = uint64(ext[0])<<8 | uint64(ext[1])
			}
			buf := make([]byte, int(length))
			if _, err := io.ReadFull(br, buf); err != nil {
				return
			}
			raw = buf
			var req WireMessage
			if err := json.Unmarshal(raw, &req); err != nil || req.Type != "req" {
				continue
			}
			if delay > 0 {
				time.Sleep(delay)
			}
			resp, _ := json.Marshal(WireMessage{
				Type:   "res",
				ID:     req.ID,
				OK:     true,
				Result: json.RawMessage(`{"handledBy":"` + name + `"}`),
			})
			writeMaskedClientText(t, conn, resp)
		}
	}

	// Verify CallProfile routes strictly to pro-1 and pro-2 respectively.
	go serveProfile("pro-2", c2, br2, 80*time.Millisecond)

	// Start a slower in-flight RPC on pro-2, and verify pro-1 disconnect does NOT disrupt pro-2.
	p2Ch := make(chan string, 1)
	p2ErrCh := make(chan error, 1)
	go func() {
		raw, callErr := b.CallProfile(context.Background(), "pro-2", "ping", map[string]any{"slot": "s2"})
		if callErr != nil {
			p2ErrCh <- callErr
			return
		}
		p2Ch <- string(raw)
	}()

	// Verify offline profile returns EXT_PROFILE_NOT_CONNECTED instead of silently routing to pro-1/pro-2.
	_, offErr := b.CallProfile(context.Background(), "pro-offline", "ping", nil)
	var rpcErr *RPCError
	if !errors.As(offErr, &rpcErr) || rpcErr.Code != "EXT_PROFILE_NOT_CONNECTED" {
		t.Fatalf("expected EXT_PROFILE_NOT_CONNECTED for offline profile, got %v", offErr)
	}

	// Start an RPC on pro-1 and immediately close pro-1's socket before it responds.
	p1ErrCh := make(chan error, 1)
	go func() {
		_, callErr := b.CallProfile(context.Background(), "pro-1", "ping", map[string]any{"slot": "s1"})
		p1ErrCh <- callErr
	}()
	// Wait for request to land on c1, then drop c1.
	_ = readServerText(t, br1)
	_ = c1.Close()

	select {
	case err1 := <-p1ErrCh:
		if err1 == nil {
			t.Fatalf("expected pro-1 RPC to fail after pro-1 disconnect")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for pro-1 RPC failure")
	}

	// pro-2's concurrent in-flight RPC must still succeed cleanly!
	select {
	case err2 := <-p2ErrCh:
		t.Fatalf("pro-2 RPC failed due to pro-1 disconnect: %v", err2)
	case raw2 := <-p2Ch:
		if !strings.Contains(raw2, `"handledBy":"pro-2"`) {
			t.Fatalf("unexpected pro-2 response: %s", raw2)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for pro-2 RPC result")
	}

	// Dynamic hello re-keying: connect on /ws without query param, then send hello with profileId="pro-3".
	c3, br3, code3 := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
	if code3 != http.StatusSwitchingProtocols {
		t.Fatalf("pro-3 expected 101, got %d", code3)
	}
	defer c3.Close()
	writeMaskedClientText(t, c3, []byte(`{"type":"hello","extensionId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"0.2.11","profileId":"pro-3"}`))
	_ = readServerText(t, br3) // hello_ack
	go serveProfile("pro-3", c3, br3, 0)

	raw3, err3 := b.Call(context.Background(), "ping", map[string]any{"profileId": "pro-3"})
	if err3 != nil {
		t.Fatalf("Call with params.profileId=pro-3 failed: %v", err3)
	}
	if !strings.Contains(string(raw3), `"handledBy":"pro-3"`) {
		t.Fatalf("unexpected pro-3 response: %s", string(raw3))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := b.Call(ctx, "worker.close", map[string]any{"slot": "orphan"}); !errors.As(err, &rpcErr) || rpcErr.Code != "EXT_PROFILE_NOT_CONNECTED" {
		t.Fatalf("unbound worker call used an unrelated profile: %v", err)
	}
	if _, err := b.CallProfile(ctx, "pro-2", "worker.send", map[string]any{"profileId": "pro-3"}); !errors.As(err, &rpcErr) || rpcErr.Code != "EXT_PROFILE_CHANGED" {
		t.Fatalf("conflicting profile accepted: %v", err)
	}
}

func TestBridgeDetectsDefaultProfileConflict(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	const origin = "chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	c1, br1, code1 := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
	if code1 != http.StatusSwitchingProtocols {
		t.Fatalf("c1 expected 101, got %d", code1)
	}
	defer c1.Close()
	writeMaskedClientText(t, c1, []byte(`{"type":"hello","extensionId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","version":"0.2.11"}`))
	_ = readServerText(t, br1)

	// Single replacement should not immediately trigger conflict warning.
	c2, br2, code2 := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
	if code2 != http.StatusSwitchingProtocols {
		t.Fatalf("c2 expected 101, got %d", code2)
	}
	defer c2.Close()
	writeMaskedClientText(t, c2, []byte(`{"type":"hello","extensionId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","version":"0.2.11"}`))
	_ = readServerText(t, br2)
	if b.Status().DefaultProfileConflict {
		t.Fatalf("single reconnect should not flag DefaultProfileConflict")
	}

	// Rapid second eviction within 20s (ping-pong between 2 unnamed Chrome profiles) must flag conflict.
	c3, br3, code3 := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
	if code3 != http.StatusSwitchingProtocols {
		t.Fatalf("c3 expected 101, got %d", code3)
	}
	defer c3.Close()
	writeMaskedClientText(t, c3, []byte(`{"type":"hello","extensionId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","version":"0.2.11"}`))
	_ = readServerText(t, br3)

	st := b.Status()
	if !st.DefaultProfileConflict || st.DefaultProfileConflictHint == "" {
		t.Fatalf("expected DefaultProfileConflict=true after rapid default evictions, got %+v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var rpcErr *RPCError
	if _, err := b.CallProfile(ctx, "default", "worker.send", nil); !errors.As(err, &rpcErr) || rpcErr.Code != "EXT_PROFILE_CHANGED" {
		t.Fatalf("contested default must not accept a send: %v", err)
	}
}

func TestBridgePreferredExtensionDisplacesForeignAndRecords403Telemetry(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	const foreignID = "cccccccccccccccccccccccccccccccc"
	const officialID = "dddddddddddddddddddddddddddddddd"
	b.SetPreferredExtensionIDs([]string{officialID})

	// 1. Foreign extension connects first and pins the bridge.
	cForeign, brForeign, code1 := dialMultiProfileWS(t, b.Addr(), "/ws", "chrome-extension://"+foreignID)
	if code1 != http.StatusSwitchingProtocols {
		t.Fatalf("foreign initial connect expected 101, got %d", code1)
	}
	defer cForeign.Close()
	writeMaskedClientText(t, cForeign, []byte(`{"type":"hello","extensionId":"`+foreignID+`","version":"0.2.11"}`))
	_ = readServerText(t, brForeign)

	// 2. Official preferred WLA extension connects -> must cleanly displace foreign extension (101, NOT 403).
	cOfficial, brOfficial, code2 := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=chrome-profile-1", "chrome-extension://"+officialID)
	if code2 != http.StatusSwitchingProtocols {
		t.Fatalf("preferred official extension expected 101 takeover, got %d", code2)
	}
	defer cOfficial.Close()
	writeMaskedClientText(t, cOfficial, []byte(`{"type":"hello","extensionId":"`+officialID+`","version":"0.2.11","profileId":"chrome-profile-1"}`))
	_ = readServerText(t, brOfficial)

	st := b.Status()
	if !st.Connected || st.ExtensionID != officialID {
		t.Fatalf("expected official extension %s pinned, got %+v", officialID, st)
	}

	// 3. Foreign extension tries to reconnect -> must be rejected with 403 and record telemetry hint.
	cRetry, _, code3 := dialMultiProfileWS(t, b.Addr(), "/ws", "chrome-extension://"+foreignID)
	_ = cRetry.Close()
	if code3 != http.StatusForbidden {
		t.Fatalf("foreign reconnect after official takeover expected 403, got %d", code3)
	}
	stAfter := b.Status()
	if stAfter.LastOriginRejectID != foreignID || !strings.Contains(stAfter.LastOriginRejectHint, "HTTP 403") {
		t.Fatalf("expected 403 reject telemetry for %s, got %+v", foreignID, stAfter)
	}
}

func TestCallProfileDefaultNeverHijacksIsolatedProfileWhenDefaultOffline(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	const extID = "dddddddddddddddddddddddddddddddd"
	cIso, brIso, code := dialMultiProfileWS(t, b.Addr(), "/ws?profileId=chrome-profile-1", "chrome-extension://"+extID)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", code)
	}
	defer cIso.Close()
	writeMaskedClientText(t, cIso, []byte(`{"type":"hello","extensionId":"`+extID+`","version":"0.2.11","profileId":"chrome-profile-1"}`))
	_ = readServerText(t, brIso)

	// Explicitly targeting "default" while only chrome-profile-1 is connected must fail with EXT_PROFILE_NOT_CONNECTED.
	_, callErr := b.CallProfile(context.Background(), "default", "ping", map[string]any{})
	if callErr == nil || !strings.Contains(callErr.Error(), "EXT_PROFILE_NOT_CONNECTED") {
		t.Fatalf("expected EXT_PROFILE_NOT_CONNECTED when targeting offline default profile, got %v", callErr)
	}
}

func TestConcurrentUnnamedConnectionsWaitForIdentity(t *testing.T) {
	const origin = "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, scenario := range []string{"concurrent", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			b, err := Listen("127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close(context.Background())
			legacy := scenario == "legacy"
			c1, r1, _ := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
			defer c1.Close()
			if legacy {
				writeMaskedClientText(t, c1, []byte(`{"type":"hello"}`))
				_ = readServerText(t, r1)
			}
			c2, r2, _ := dialMultiProfileWS(t, b.Addr(), "/ws", origin)
			defer c2.Close()
			if !legacy {
				writeMaskedClientText(t, c1, []byte(`{"type":"hello","instanceId":"one"}`))
				_ = readServerText(t, r1)
			}
			writeMaskedClientText(t, c2, []byte(`{"type":"hello","instanceId":"two"}`))
			var ack WireMessage
			if err := json.Unmarshal(readServerText(t, r2), &ack); err != nil || ack.AssignedProfileID != "auto-two" {
				t.Fatalf("missing separate identity for new profile: %+v err=%v", ack, err)
			}
			if got := b.Status().Profiles; len(got) != 2 || got[0].ProfileID != "default" {
				t.Fatalf("unexpected connected profiles: %+v", got)
			}
		})
	}
}

func TestTwoUnlabeledProfilesCoexistWithoutDefaultPingPong(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	const extA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const extB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	b.SetPreferredExtensionIDs([]string{extA, extB})

	// 1. First unlabeled Chrome profile connects -> claims "default".
	c1, br1, code1 := dialMultiProfileWS(t, b.Addr(), "/ws", "chrome-extension://"+extA)
	if code1 != http.StatusSwitchingProtocols {
		t.Fatalf("client 1 expected 101, got %d", code1)
	}
	defer c1.Close()
	writeMaskedClientText(t, c1, []byte(`{"type":"hello","extensionId":"`+extA+`","version":"0.2.11","instanceId":"inst1111"}`))
	ack1Raw := readServerText(t, br1)
	var ack1 WireMessage
	_ = json.Unmarshal(ack1Raw, &ack1)
	if ack1.ProfileID != "default" || ack1.AssignedProfileID != "" {
		t.Fatalf("client 1 expected profileId=default without reassignment, got %+v", ack1)
	}

	// 2. Second unlabeled Chrome profile (even from another preferred extension dir) connects ->
	// must NOT evict client 1; receives assignedProfileId="auto-inst2222".
	c2, br2, code2 := dialMultiProfileWS(t, b.Addr(), "/ws", "chrome-extension://"+extB)
	if code2 != http.StatusSwitchingProtocols {
		t.Fatalf("client 2 expected 101 coexist, got %d", code2)
	}
	defer c2.Close()
	writeMaskedClientText(t, c2, []byte(`{"type":"hello","extensionId":"`+extB+`","version":"0.2.11","instanceId":"inst2222"}`))
	ack2Raw := readServerText(t, br2)
	var ack2 WireMessage
	_ = json.Unmarshal(ack2Raw, &ack2)
	if ack2.ProfileID != "auto-inst2222" || ack2.AssignedProfileID != "auto-inst2222" {
		t.Fatalf("client 2 expected assignedProfileId=auto-inst2222, got %+v", ack2)
	}

	st := b.Status()
	if len(st.Profiles) != 2 {
		t.Fatalf("expected both profiles connected simultaneously, got %+v", st.Profiles)
	}
}
