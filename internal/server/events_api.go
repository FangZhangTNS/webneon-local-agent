package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
)

type eventBroker struct {
	mu   sync.Mutex
	seq  uint64
	subs map[chan protocol.BridgeEvent]struct{}
}

func newEventBroker() *eventBroker {
	return &eventBroker{
		subs: make(map[chan protocol.BridgeEvent]struct{}),
	}
}

func (b *eventBroker) Publish(eventType string, payload map[string]any) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.seq++
	ev := protocol.BridgeEvent{
		Seq:       b.seq,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Type:      eventType,
		Payload:   payload,
	}
	subs := make([]chan protocol.BridgeEvent, 0, len(b.subs))
	for ch := range b.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (b *eventBroker) Subscribe() (chan protocol.BridgeEvent, func()) {
	ch := make(chan protocol.BridgeEvent, 32)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "SSE_UNSUPPORTED", "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	ch, unsub := s.events.Subscribe()
	defer unsub()

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	rc := http.NewResponseController(w)
	writeFrame := func(frame string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := fmt.Fprint(w, frame)
		if err == nil {
			flusher.Flush()
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return err == nil
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if !writeFrame(fmt.Sprintf("event: %s\ndata: %s\n\n", ev.Type, b)) {
				return
			}
		case <-ticker.C:
			if !writeFrame(": ping\n\n") {
				return
			}
		}
	}
}
