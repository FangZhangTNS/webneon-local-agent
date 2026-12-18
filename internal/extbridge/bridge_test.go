package extbridge

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// dialTestWS speaks minimal client-side RFC 6455 for unit tests (zero external deps).
func dialTestWS(t *testing.T, addr, origin string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := "GET /ws HTTP/1.1\r\n" +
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
	if resp.StatusCode == http.StatusSwitchingProtocols {
		want := computeAcceptKey(key)
		if got := resp.Header.Get("Sec-WebSocket-Accept"); got != want {
			t.Fatalf("accept mismatch: got %q want %q", got, want)
		}
	}
	return conn, br, resp.StatusCode
}

func writeMaskedClientText(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	n := len(payload)
	var hdr [14]byte
	hdr[0] = 0x80 | opText
	idx := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 0xFFFF:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := conn.Write(hdr[:idx]); err != nil {
		t.Fatalf("write frame header: %v", err)
	}
	if _, err := conn.Write(masked); err != nil {
		t.Fatalf("write frame payload: %v", err)
	}
}

func readServerText(t *testing.T, br *bufio.Reader) []byte {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read server frame hdr: %v", err)
	}
	length := uint64(hdr[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read len16: %v", err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if length == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read len64: %v", err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	buf := make([]byte, int(length))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read server payload: %v", err)
	}
	return buf
}

func TestBridgeRejectsWebOrigin(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	conn, _, status := dialTestWS(t, b.Addr(), "https://evil.example")
	_ = conn.Close()
	if status != http.StatusForbidden {
		t.Fatalf("expected 403 for web origin, got %d", status)
	}
}

func TestBridgeHelloRPCLargePayloadAndDisconnect(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://abcdefghijklmnop")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", status)
	}

	hello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "abcdefghijklmnop",
		Version:     "0.1.0",
	})
	writeMaskedClientText(t, conn, hello)
	ackRaw := readServerText(t, br)
	var ack WireMessage
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Type != "hello_ack" || !ack.OK {
		t.Fatalf("unexpected hello_ack: %s", string(ackRaw))
	}

	st := b.Status()
	if !st.Connected || st.ExtensionID != "abcdefghijklmnop" || st.Version != "0.1.0" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Simulate extension answering an RPC with a >70KB payload (exercises 64-bit length framing).
	bigText := strings.Repeat("NEON_OK_", 10000)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reqRaw := readServerText(t, br)
		var req WireMessage
		if err := json.Unmarshal(reqRaw, &req); err != nil {
			t.Errorf("unmarshal req: %v", err)
			return
		}
		resPayload, _ := json.Marshal(map[string]any{"echo": bigText, "method": req.Method})
		resWire, _ := json.Marshal(WireMessage{
			Type:   "res",
			ID:     req.ID,
			OK:     true,
			Result: resPayload,
		})
		writeMaskedClientText(t, conn, resWire)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rawRes, err := b.Call(ctx, "worker.poll", map[string]any{"slot": "poc1"})
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	<-done

	var parsed map[string]string
	if err := json.Unmarshal(rawRes, &parsed); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if parsed["echo"] != bigText || parsed["method"] != "worker.poll" {
		t.Fatalf("echo payload mismatch: len=%d method=%q", len(parsed["echo"]), parsed["method"])
	}

	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !b.Status().Connected {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected bridge to mark disconnected after close")
}

func dialTestWSPath(t *testing.T, addr, path, host, origin string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	if host == "" {
		host = addr
	}
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n"
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	req += "Sec-WebSocket-Key: " + key + "\r\n" +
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

func TestBridgePinsOriginPreventsHijackAndAllowsSameExtReconnect(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	realOrigin := "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rogueOrigin := "chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// 1. Real extension connects and pins the bridge.
	realConn, realBR, status := dialTestWS(t, b.Addr(), realOrigin)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("real ext expected 101, got %d", status)
	}
	defer realConn.Close()

	hello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Version:     "0.2.9",
	})
	writeMaskedClientText(t, realConn, hello)
	_ = readServerText(t, realBR)

	// 2. Rogue extension / empty origin / bad host MUST be rejected and MUST NOT displace realConn.
	for _, tc := range []struct {
		name   string
		host   string
		origin string
	}{
		{"different_ext_id", b.Addr(), rogueOrigin},
		{"empty_origin", b.Addr(), ""},
		{"short_invalid_ext_id", b.Addr(), "chrome-extension://bad"},
		{"path_in_origin", b.Addr(), realOrigin + "/evil"},
		{"evil_host", "evil.example:17325", realOrigin},
	} {
		c, _, code := dialTestWSPath(t, b.Addr(), "/ws", tc.host, tc.origin)
		_ = c.Close()
		if code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d", tc.name, code)
		}
	}

	// Verify real extension connection is STILL alive and can answer RPCs.
	go func() {
		reqRaw := readServerText(t, realBR)
		var req WireMessage
		if err := json.Unmarshal(reqRaw, &req); err != nil {
			return
		}
		resWire, _ := json.Marshal(WireMessage{
			Type:   "res",
			ID:     req.ID,
			OK:     true,
			Result: json.RawMessage(`{"alive":true}`),
		})
		writeMaskedClientText(t, realConn, resWire)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := b.Call(ctx, "worker.ping", nil); err != nil {
		t.Fatalf("active real extension was disrupted by rogue attempts: %v", err)
	}

	// 3. Same real extension ID reconnects legitimately (MV3 service worker restart).
	reconConn, reconBR, status := dialTestWS(t, b.Addr(), realOrigin)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("same-ext reconnect expected 101, got %d", status)
	}
	defer reconConn.Close()
	writeMaskedClientText(t, reconConn, hello)
	ackRaw := readServerText(t, reconBR)
	var ack WireMessage
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Type != "hello_ack" || !ack.OK {
		t.Fatalf("reconnect hello_ack mismatch: %s", string(ackRaw))
	}
}

func TestBridgeExtIDWhitelistAndTokenAuth(t *testing.T) {
	allowedID := "cccccccccccccccccccccccccccccccc"
	t.Setenv("WLA_EXT_ID", allowedID)
	t.Setenv("WLA_EXT_TOKEN", "top-secret-ws-tok")

	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	// Wrong extension ID blocked even with valid token
	c1, _, code := dialTestWSPath(t, b.Addr(), "/ws?token=top-secret-ws-tok", b.Addr(), "chrome-extension://dddddddddddddddddddddddddddddddd")
	_ = c1.Close()
	if code != http.StatusForbidden {
		t.Fatalf("non-whitelisted ext expected 403, got %d", code)
	}

	// Allowed extension ID with wrong query token blocked with 401
	c2, _, code := dialTestWSPath(t, b.Addr(), "/ws?token=wrong", b.Addr(), "chrome-extension://"+allowedID)
	_ = c2.Close()
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong token expected 401, got %d", code)
	}

	// Allowed extension ID authenticating via hello.token succeeds
	c3, br3, code := dialTestWSPath(t, b.Addr(), "/ws", b.Addr(), "chrome-extension://"+allowedID)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("hello.token upgrade expected 101, got %d", code)
	}
	defer c3.Close()
	hello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: allowedID,
		Version:     "0.2.9",
		Token:       "top-secret-ws-tok",
	})
	writeMaskedClientText(t, c3, hello)
	ackRaw := readServerText(t, br3)
	var ack WireMessage
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Type != "hello_ack" || !ack.OK {
		t.Fatalf("expected hello_ack, got %s", string(ackRaw))
	}
	if !b.Status().Connected {
		t.Fatal("expected connected status after hello.token auth")
	}
}

func TestBridgeHealthChecksHostAndSanitizesEvents(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	b.recordEvent("secret.event", map[string]any{
		"path":    `C:\Users\secret\.env`,
		"message": "SUPER_SENSITIVE_BODY",
	})

	// Non-loopback Host header rejected with 403
	reqBad, _ := http.NewRequest(http.MethodGet, "http://"+b.Addr()+"/health", nil)
	reqBad.Host = "evil.rebind.test:17325"
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("health bad host: %v", err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host, got %d", respBad.StatusCode)
	}

	// Valid loopback Host returns 200 with sanitized RecentEvents (no payload leak)
	reqOK, _ := http.NewRequest(http.MethodGet, "http://"+b.Addr()+"/health", nil)
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatalf("health ok: %v", err)
	}
	defer respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", respOK.StatusCode)
	}
	if got := respOK.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("expected nosniff on /health, got %q", got)
	}
	rawBody, _ := io.ReadAll(respOK.Body)
	bodyStr := string(rawBody)
	if strings.Contains(bodyStr, "SUPER_SENSITIVE_BODY") || strings.Contains(bodyStr, `.env`) {
		t.Fatalf("/health leaked sensitive event payload: %s", bodyStr)
	}
	var st Status
	if err := json.Unmarshal(rawBody, &st); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if len(st.RecentEvents) == 0 || st.RecentEvents[0].Event != "secret.event" || len(st.RecentEvents[0].Payload) != 0 {
		t.Fatalf("expected sanitized event metadata without payload, got %+v", st.RecentEvents)
	}
}

func TestBridgeOnEventDispatchesAccountDiscovered(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	gotCh := make(chan EventRecord, 1)
	b.OnEvent(func(ev EventRecord) {
		if ev.Event == "account.discovered" {
			gotCh <- ev
		}
	})

	conn, _, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", status)
	}
	defer conn.Close()

	wire, _ := json.Marshal(WireMessage{
		Type:    "event",
		Event:   "account.discovered",
		Payload: json.RawMessage(`{"authUser":2,"email":"pro2@example.com","plan":"pro","isNeon":true,"signedIn":true}`),
	})
	writeMaskedClientText(t, conn, wire)

	select {
	case ev := <-gotCh:
		if ev.Event != "account.discovered" || !strings.Contains(string(ev.Payload), "pro2@example.com") {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnEvent account.discovered callback")
	}
}

func writeMaskedClientFrame(t *testing.T, conn net.Conn, firstByte byte, payload []byte) {
	t.Helper()
	n := len(payload)
	var hdr [14]byte
	hdr[0] = firstByte
	idx := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 0xFFFF:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := conn.Write(hdr[:idx]); err != nil {
		t.Fatalf("write frame header: %v", err)
	}
	if n > 0 {
		if _, err := conn.Write(masked); err != nil {
			t.Fatalf("write frame payload: %v", err)
		}
	}
}

func readServerFrame(t *testing.T, br *bufio.Reader) (opcode byte, fin bool, payload []byte) {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read server frame hdr: %v", err)
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	length := uint64(hdr[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read len16: %v", err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if length == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read len64: %v", err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	buf := make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(br, buf); err != nil {
			t.Fatalf("read server payload: %v", err)
		}
	}
	return opcode, fin, buf
}

func TestBridgeSupportsOver16MiBFramePayload(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", status)
	}
	defer conn.Close()

	hello, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Version: "0.2.11"})
	writeMaskedClientText(t, conn, hello)
	_ = readServerText(t, br)

	// 20 MiB payload exceeds old 16 MiB cap and exercises 80 MiB limit.
	bigPayload := strings.Repeat("A", 20<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reqRaw := readServerText(t, br)
		var req WireMessage
		if err := json.Unmarshal(reqRaw, &req); err != nil {
			t.Errorf("unmarshal req: %v", err)
			return
		}
		resPayload, _ := json.Marshal(map[string]string{"base64": bigPayload})
		resWire, _ := json.Marshal(WireMessage{
			Type:   "res",
			ID:     req.ID,
			OK:     true,
			Result: resPayload,
		})
		writeMaskedClientText(t, conn, resWire)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rawRes, err := b.Call(ctx, "worker.fetchArtifact", map[string]any{"slot": "big"})
	if err != nil {
		t.Fatalf("Call with 20 MiB response failed: %v", err)
	}
	<-done

	var parsed map[string]string
	if err := json.Unmarshal(rawRes, &parsed); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(parsed["base64"]) != len(bigPayload) {
		t.Fatalf("payload len = %d, want %d", len(parsed["base64"]), len(bigPayload))
	}
}

func TestWSWriteDeadlineAndReadDeadline(t *testing.T) {
	t.Run("writeFrame respects WriteDeadline when peer stops reading", func(t *testing.T) {
		serverSide, clientSide := net.Pipe()
		defer serverSide.Close()
		defer clientSide.Close()

		ws := &wsConn{
			conn:         serverSide,
			br:           bufio.NewReader(serverSide),
			bw:           bufio.NewWriter(serverSide),
			writeTimeout: 60 * time.Millisecond,
			readTimeout:  defaultReadTimeout,
		}
		start := time.Now()
		err := ws.WriteText([]byte("blocked-write"))
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected write timeout error on unconsumed net.Pipe")
		}
		var ne net.Error
		if !isNetTimeout(err, &ne) {
			t.Fatalf("expected timeout net.Error, got %T: %v", err, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("write timeout took too long: %s", elapsed)
		}
	})

	t.Run("ReadDeadline disconnects half-open client and refreshes on ping/pong", func(t *testing.T) {
		b, err := Listen("127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer b.Close(context.Background())
		b.readTimeout = 140 * time.Millisecond

		conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("expected 101, got %d", status)
		}
		defer conn.Close()

		hello, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Version: "0.2.11"})
		writeMaskedClientText(t, conn, hello)
		_ = readServerText(t, br)

		// Send WS pong frames every 60ms for 240ms (> 140ms readTimeout) -> must stay connected.
		for i := 0; i < 4; i++ {
			time.Sleep(60 * time.Millisecond)
			writeMaskedClientFrame(t, conn, 0x80|opPong, []byte("hb"))
		}
		if !b.Status().Connected {
			t.Fatal("expected connection to remain alive while pongs refresh ReadDeadline")
		}

		// Go silent past readTimeout -> server must auto-disconnect.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !b.Status().Connected {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("expected bridge to auto-disconnect silent half-open client after ReadDeadline")
	})
}

func isNetTimeout(err error, target *net.Error) bool {
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		*target = ne
		return true
	}
	return false
}

func TestWSControlFrameValidationAndCloseEcho(t *testing.T) {
	t.Run("rejects control frame payload > 125 bytes", func(t *testing.T) {
		b, err := Listen("127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer b.Close(context.Background())

		conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("expected 101, got %d", status)
		}
		defer conn.Close()

		hello, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
		writeMaskedClientText(t, conn, hello)
		_ = readServerText(t, br)

		// Illegal 126-byte ping control frame.
		writeMaskedClientFrame(t, conn, 0x80|opPing, make([]byte, 126))

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !b.Status().Connected {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("expected server to reject control frame > 125 bytes and disconnect")
	})

	t.Run("rejects fragmented control frame and non-zero RSV bits", func(t *testing.T) {
		cases := []struct {
			name      string
			firstByte byte
			payload   []byte
		}{
			{"fragmented_ping", opPing, []byte("hi")},         // FIN=0 on control frame
			{"rsv1_text", 0x80 | 0x40 | opText, []byte(`{}`)}, // RSV1=1
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := Listen("127.0.0.1:0")
				if err != nil {
					t.Fatalf("Listen: %v", err)
				}
				defer b.Close(context.Background())

				conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
				if status != http.StatusSwitchingProtocols {
					t.Fatalf("expected 101, got %d", status)
				}
				defer conn.Close()

				hello, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
				writeMaskedClientText(t, conn, hello)
				_ = readServerText(t, br)

				writeMaskedClientFrame(t, conn, tc.firstByte, tc.payload)
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if !b.Status().Connected {
						return
					}
					time.Sleep(15 * time.Millisecond)
				}
				t.Fatalf("%s: expected server to reject illegal frame and disconnect", tc.name)
			})
		}
	})

	t.Run("echoes valid close status code", func(t *testing.T) {
		b, err := Listen("127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer b.Close(context.Background())

		conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("expected 101, got %d", status)
		}
		defer conn.Close()

		var closePayload [2]byte
		binary.BigEndian.PutUint16(closePayload[:], 1000)
		writeMaskedClientFrame(t, conn, 0x80|opClose, closePayload[:])

		op, fin, echoed := readServerFrame(t, br)
		if op != opClose || !fin {
			t.Fatalf("expected FIN close frame, got op=%d fin=%v", op, fin)
		}
		if len(echoed) != 2 || binary.BigEndian.Uint16(echoed) != 1000 {
			t.Fatalf("expected echoed close code 1000, got %x", echoed)
		}
	})
}

func TestBridgeAsyncOnEventDoesNotBlockRPCAndPreservesOrder(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	releaseFirst := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var mu sync.Mutex
	var received []string
	allDone := make(chan struct{})

	b.OnEvent(func(ev EventRecord) {
		if !strings.HasPrefix(ev.Event, "seq.") {
			return
		}
		if ev.Event == "seq.1" {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-releaseFirst
		}
		mu.Lock()
		received = append(received, ev.Event)
		count := len(received)
		mu.Unlock()
		if count == 3 {
			close(allDone)
		}
	})

	conn, br, status := dialTestWS(t, b.Addr(), "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", status)
	}
	defer conn.Close()

	hello, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	writeMaskedClientText(t, conn, hello)
	_ = readServerText(t, br)

	for _, name := range []string{"seq.1", "seq.2", "seq.3"} {
		evWire, _ := json.Marshal(WireMessage{Type: "event", Event: name, Payload: json.RawMessage(`{}`)})
		writeMaskedClientText(t, conn, evWire)
	}

	// Wait until slow onEvent callback is blocked inside seq.1.
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for seq.1 callback entry")
	}

	// RPC MUST still succeed immediately even though onEvent is blocked!
	go func() {
		reqRaw := readServerText(t, br)
		var req WireMessage
		if err := json.Unmarshal(reqRaw, &req); err != nil {
			return
		}
		resWire, _ := json.Marshal(WireMessage{Type: "res", ID: req.ID, OK: true, Result: json.RawMessage(`{"fast":true}`)})
		writeMaskedClientText(t, conn, resWire)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := b.Call(ctx, "worker.ping", nil); err != nil {
		t.Fatalf("RPC blocked by slow OnEvent callback: %v", err)
	}

	close(releaseFirst)
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for remaining ordered events")
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(received, ",") != "seq.1,seq.2,seq.3" {
		t.Fatalf("event order mismatch: got %v", received)
	}
}

func TestBridgePinnedOriginClearsOnDisconnect(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	extA := "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	extB := "chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	c1, br1, status := dialTestWS(t, b.Addr(), extA)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("extA expected 101, got %d", status)
	}
	helloA, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	writeMaskedClientText(t, c1, helloA)
	_ = readServerText(t, br1)

	// While extA is connected, extB must be rejected.
	cBlocked, _, codeBlocked := dialTestWS(t, b.Addr(), extB)
	_ = cBlocked.Close()
	if codeBlocked != http.StatusForbidden {
		t.Fatalf("extB while extA active: expected 403, got %d", codeBlocked)
	}

	// Disconnect extA -> pinnedOrigin clears, allowing reinstalled extB to connect.
	_ = c1.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !b.Status().Connected {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	c2, br2, codeAfter := dialTestWS(t, b.Addr(), extB)
	if codeAfter != http.StatusSwitchingProtocols {
		t.Fatalf("extB after extA disconnect: expected 101, got %d", codeAfter)
	}
	defer c2.Close()
	helloB, _ := json.Marshal(WireMessage{Type: "hello", ExtensionID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	writeMaskedClientText(t, c2, helloB)
	_ = readServerText(t, br2)

	if st := b.Status(); !st.Connected || st.ExtensionID != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("unexpected status after new ext connect: %+v", st)
	}
}

func TestBridgeDynamicAuthToken4001CloseFrameAndResetPinnedOrigin(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	if b.AuthTokenEnabled() || b.AuthToken() != "" || b.Status().AuthEnabled {
		t.Fatalf("expected auth disabled by default, got enabled=%v tok=%q st=%+v", b.AuthTokenEnabled(), b.AuthToken(), b.Status())
	}

	b.SetAuthToken("  runtime-secret-4001  ")
	if !b.AuthTokenEnabled() || b.AuthToken() != "runtime-secret-4001" || !b.Status().AuthEnabled {
		t.Fatalf("expected dynamic auth enabled, got enabled=%v tok=%q st=%+v", b.AuthTokenEnabled(), b.AuthToken(), b.Status())
	}

	extA := "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	extB := "chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// 1. Wrong hello.token MUST receive RFC 6455 close frame 4001 "AUTH_FAILED" before closing.
	cBad, brBad, status := dialTestWS(t, b.Addr(), extA)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 before hello auth, got %d", status)
	}
	defer cBad.Close()
	badHello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Version:     "0.2.11",
		Token:       "wrong-token",
	})
	writeMaskedClientText(t, cBad, badHello)
	op, fin, payload := readServerFrame(t, brBad)
	if op != opClose || !fin {
		t.Fatalf("expected FIN close frame on auth failure, got op=%d fin=%v", op, fin)
	}
	if len(payload) < 2 {
		t.Fatalf("close frame payload too short: %x", payload)
	}
	closeCode := binary.BigEndian.Uint16(payload[:2])
	closeReason := string(payload[2:])
	if closeCode != CloseCodeAuthFailed || closeReason != "AUTH_FAILED" {
		t.Fatalf("close frame = (%d, %q), want (%d, %q)", closeCode, closeReason, CloseCodeAuthFailed, "AUTH_FAILED")
	}

	stFail := b.Status()
	if !stFail.AuthEnabled || stFail.LastAuthFailAt == "" || !strings.Contains(stFail.LastAuthFailHint, "AUTH_FAILED") {
		t.Fatalf("expected Status to expose authEnabled + lastAuthFail metadata, got %+v", stFail)
	}

	// 2. Valid hello.token succeeds and clears lastAuthFail metadata.
	cOK, brOK, status := dialTestWS(t, b.Addr(), extA)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", status)
	}
	defer cOK.Close()
	okHello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Version:     "0.2.11",
		Token:       "runtime-secret-4001",
	})
	writeMaskedClientText(t, cOK, okHello)
	ackRaw := readServerText(t, brOK)
	var ack WireMessage
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Type != "hello_ack" || !ack.OK {
		t.Fatalf("expected hello_ack, got %s", string(ackRaw))
	}
	stOK := b.Status()
	if !stOK.Connected || !stOK.AuthEnabled || stOK.LastAuthFailAt != "" || stOK.LastAuthFailHint != "" {
		t.Fatalf("expected healthy connected status with cleared auth fail hint, got %+v", stOK)
	}

	// 3. ResetPinnedOrigin allows a new extension ID to connect while old session exists.
	b.ResetPinnedOrigin()
	cNew, brNew, codeNew := dialTestWS(t, b.Addr(), extB)
	if codeNew != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 after ResetPinnedOrigin, got %d", codeNew)
	}
	defer cNew.Close()
	okHelloB, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Version:     "0.2.11",
		Token:       "runtime-secret-4001",
	})
	writeMaskedClientText(t, cNew, okHelloB)
	_ = readServerText(t, brNew)
	if b.Status().ExtensionID != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("expected extB connected after ResetPinnedOrigin, got %+v", b.Status())
	}

	// 4. Clearing auth token disables auth dynamically.
	b.SetAuthToken("")
	if b.AuthTokenEnabled() || b.Status().AuthEnabled {
		t.Fatalf("expected auth disabled after SetAuthToken(\"\"), got %+v", b.Status())
	}
}

func TestBridgeReconnectReplaysProbeButMarksSendUnknown(t *testing.T) {
	b, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer b.Close(context.Background())

	origin := "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hello, _ := json.Marshal(WireMessage{
		Type:        "hello",
		ExtensionID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Version:     "0.2.11",
	})

	// Case 1: Reentrant probe (worker.poll) in flight during same-extension reconnect is replayed transparently.
	c1, br1, status := dialTestWS(t, b.Addr(), origin)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("c1 expected 101, got %d", status)
	}
	defer c1.Close()
	writeMaskedClientText(t, c1, hello)
	_ = readServerText(t, br1)

	pollDone := make(chan struct {
		res json.RawMessage
		err error
	}, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		res, callErr := b.Call(ctx, "worker.poll", map[string]any{"slot": "s1", "readOnly": true})
		pollDone <- struct {
			res json.RawMessage
			err error
		}{res: res, err: callErr}
	}()

	// Wait until c1 receives the original worker.poll request (do NOT reply on c1).
	reqRaw1 := readServerText(t, br1)
	var req1 WireMessage
	if err := json.Unmarshal(reqRaw1, &req1); err != nil || req1.Method != "worker.poll" {
		t.Fatalf("c1 expected worker.poll req, got %s", string(reqRaw1))
	}

	// Same extension reconnects on c2 -> hello_ack arrives first, followed by replayed worker.poll!
	c2, br2, status := dialTestWS(t, b.Addr(), origin)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("c2 expected 101, got %d", status)
	}
	defer c2.Close()
	writeMaskedClientText(t, c2, hello)
	ackRaw2 := readServerText(t, br2)
	var ack2 WireMessage
	if err := json.Unmarshal(ackRaw2, &ack2); err != nil || ack2.Type != "hello_ack" {
		t.Fatalf("c2 expected hello_ack first, got %s", string(ackRaw2))
	}
	replayedRaw := readServerText(t, br2)
	var replayed WireMessage
	if err := json.Unmarshal(replayedRaw, &replayed); err != nil || replayed.ID != req1.ID || replayed.Method != "worker.poll" {
		t.Fatalf("c2 expected replayed worker.poll id=%s, got %s", req1.ID, string(replayedRaw))
	}
	resWire, _ := json.Marshal(WireMessage{
		Type:   "res",
		ID:     replayed.ID,
		OK:     true,
		Result: json.RawMessage(`{"state":"done","replayed":true}`),
	})
	writeMaskedClientText(t, c2, resWire)

	select {
	case out := <-pollDone:
		if out.err != nil {
			t.Fatalf("expected reentrant worker.poll to succeed across reconnect, got err=%v", out.err)
		}
		if !strings.Contains(string(out.res), `"replayed":true`) {
			t.Fatalf("unexpected replayed poll result: %s", string(out.res))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replayed worker.poll")
	}

	// Lost receipts cannot justify a second submission.
	sendDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, callErr := b.Call(ctx, "worker.send", map[string]any{"slot": "s1", "prompt": "hi"})
		sendDone <- callErr
	}()
	reqSendRaw := readServerText(t, br2)
	var reqSend WireMessage
	if err := json.Unmarshal(reqSendRaw, &reqSend); err != nil || reqSend.Method != "worker.send" {
		t.Fatalf("c2 expected worker.send req, got %s", string(reqSendRaw))
	}

	c3, br3, status := dialTestWS(t, b.Addr(), origin)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("c3 expected 101, got %d", status)
	}
	defer c3.Close()
	writeMaskedClientText(t, c3, hello)
	_ = readServerText(t, br3)

	select {
	case sendErr := <-sendDone:
		if sendErr == nil || !strings.Contains(sendErr.Error(), "SUBMIT_UNKNOWN: EXT_RECONNECTED") || IsRetryableRPCError(sendErr) {
			t.Fatalf("expected non-retryable unknown submission, got %v", sendErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker.send EXT_RECONNECTED")
	}
}
