package extbridge

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID              = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxFramePayload     = 80 << 20 // 80 MiB (covers 50 MiB download base64 + JSON envelope)
	maxControlPayload   = 125
	defaultWriteTimeout = 30 * time.Second
	defaultReadTimeout  = 90 * time.Second
)

const (
	opCont  = 0x0
	opText  = 0x1
	opBin   = 0x2
	opClose = 0x8
	opPing  = 0x9
	opPong  = 0xA
)

// wsConn is a minimal RFC 6455 server-side WebSocket connection using only stdlib.
type wsConn struct {
	conn         net.Conn
	br           *bufio.Reader
	bw           *bufio.Writer
	writeMu      sync.Mutex
	closed       atomic.Bool
	writeTimeout time.Duration
	readTimeout  time.Duration
}

func (c *wsConn) SetWriteTimeout(d time.Duration) {
	c.writeMu.Lock()
	c.writeTimeout = d
	c.writeMu.Unlock()
}

func (c *wsConn) SetReadTimeout(d time.Duration) {
	c.readTimeout = d
}

func isValidCloseCode(code uint16) bool {
	switch {
	case code >= 1000 && code <= 1003:
		return true
	case code >= 1007 && code <= 1011:
		return true
	case code >= 3000 && code <= 4999:
		return true
	default:
		return false
	}
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("not GET")
	}
	if !headerContainsToken(r.Header.Get("Connection"), "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "unsupported websocket version", http.StatusBadRequest)
		return nil, errors.New("unsupported websocket version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing websocket key", http.StatusBadRequest)
		return nil, errors.New("missing websocket key")
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack: %w", err)
	}

	accept := computeAcceptKey(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write handshake: %w", err)
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("flush handshake: %w", err)
	}

	return &wsConn{
		conn:         conn,
		br:           rw.Reader,
		bw:           rw.Writer,
		writeTimeout: defaultWriteTimeout,
		readTimeout:  defaultReadTimeout,
	}, nil
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key+wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// ReadText reads the next complete text message, answering pings automatically.
func (c *wsConn) ReadText() ([]byte, error) {
	var msgBuf []byte
	inFragment := false
	for {
		opcode, fin, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case opPing:
			_ = c.writeFrame(opPong, payload)
		case opPong:
			continue
		case opClose:
			var closePayload []byte
			if len(payload) >= 2 && isValidCloseCode(binary.BigEndian.Uint16(payload[:2])) {
				closePayload = payload[:2]
			}
			_ = c.writeFrame(opClose, closePayload)
			return nil, io.EOF
		case opText:
			if inFragment {
				return nil, errors.New("unexpected text frame during fragmentation")
			}
			if fin {
				return payload, nil
			}
			msgBuf = append(msgBuf[:0], payload...)
			inFragment = true
		case opCont:
			if !inFragment {
				return nil, errors.New("unexpected continuation frame")
			}
			if len(msgBuf)+len(payload) > maxFramePayload {
				return nil, errors.New("fragmented message exceeds max payload")
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				out := make([]byte, len(msgBuf))
				copy(out, msgBuf)
				return out, nil
			}
		case opBin:
			return nil, errors.New("binary frames unsupported")
		default:
			return nil, fmt.Errorf("unsupported opcode %d", opcode)
		}
	}
}

func (c *wsConn) readFrame() (opcode byte, fin bool, payload []byte, err error) {
	rt := c.readTimeout
	if rt <= 0 {
		rt = defaultReadTimeout
	}
	if err = c.conn.SetReadDeadline(time.Now().Add(rt)); err != nil {
		return 0, false, nil, err
	}

	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, false, nil, err
	}
	// RFC 6455 section 5.2: RSV1, RSV2, RSV3 MUST be 0 when no extensions are negotiated.
	if (hdr[0] & 0x70) != 0 {
		return 0, false, nil, errors.New("non-zero RSV bits in websocket frame")
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	// RFC 6455 section 5.5: control frames (opClose/opPing/opPong, MSB of opcode set)
	// MUST NOT be fragmented and MUST have a payload length of 125 bytes or less.
	if (opcode & 0x08) != 0 {
		if !fin {
			return 0, false, nil, errors.New("fragmented control frame")
		}
		if length > maxControlPayload {
			return 0, false, nil, fmt.Errorf("control frame payload exceeds %d bytes", maxControlPayload)
		}
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxFramePayload {
		return 0, false, nil, fmt.Errorf("frame payload too large: %d", length)
	}
	// RFC 6455 section 5.1: client-to-server frames MUST be masked.
	if !masked {
		return 0, false, nil, errors.New("unmasked client frame")
	}

	var maskKey [4]byte
	if _, err = io.ReadFull(c.br, maskKey[:]); err != nil {
		return 0, false, nil, err
	}
	payload = make([]byte, int(length))
	if length > 0 {
		if _, err = io.ReadFull(c.br, payload); err != nil {
			return 0, false, nil, err
		}
		for i := range payload {
			payload[i] ^= maskKey[i&3]
		}
	}
	return opcode, fin, payload, nil
}

func (c *wsConn) WriteText(data []byte) error {
	return c.writeFrame(opText, data)
}

// WriteClose sends an RFC 6455 close control frame with status code and optional reason.
func (c *wsConn) WriteClose(code uint16, reason string) error {
	if len(reason) > maxControlPayload-2 {
		reason = reason[:maxControlPayload-2]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	return c.writeFrame(opClose, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	if c.closed.Load() {
		c.writeMu.Unlock()
		return net.ErrClosed
	}
	wt := c.writeTimeout
	if wt <= 0 {
		wt = defaultWriteTimeout
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(wt)); err != nil {
		c.writeMu.Unlock()
		_ = c.Close()
		return err
	}

	n := len(payload)
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 0xFFFF:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	var writeErr error
	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		writeErr = err
	} else if n > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			writeErr = err
		}
	}
	if writeErr == nil {
		writeErr = c.bw.Flush()
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	c.writeMu.Unlock()
	if writeErr != nil {
		// Tear down poisoned bufio.Writer / half-open socket immediately so read loop exits.
		_ = c.Close()
		return writeErr
	}
	return nil
}

// Close closes the underlying net.Conn immediately without blocking on writeMu
// so stalled writes unblock promptly during reconnect or Bridge.Close.
func (c *wsConn) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.conn.Close()
}
