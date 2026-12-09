package server

import (
	"errors"
	"runtime"
	"time"
	"testing"
)

func TestBroadcast(t *testing.T) {
	h := newHarness(t, nil, nil)
	if n, err := h.srv.Broadcast("info", "nobody"); n != 0 || err != nil {
		t.Fatalf("with no sessions: %d, %v", n, err)
	}
	a, _ := h.connect()
	b, _ := h.connect()
	// A connection counts once its hello reply is queued, which the client
	// can see first: wait for both.
	deadline := time.Now().Add(5 * time.Second)
	for len(h.srv.sessions.connected()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("two connections never ready")
		}
		runtime.Gosched()
	}
	n, err := h.srv.Broadcast("warn", "sensor dal5 is online")
	if n != 2 || err != nil {
		t.Fatalf("Broadcast = %d, %v", n, err)
	}
	for _, c := range []*client{a, b} {
		if p := c.notification("term.notify"); p["text"] != "sensor dal5 is online" || p["level"] != "warn" {
			t.Fatalf("term.notify params %v", p)
		}
	}
	if _, err := h.srv.Broadcast("debug", "x"); !errors.Is(err, ErrLevel) {
		t.Fatalf("bad level: %v", err)
	}
	if _, err := h.srv.Broadcast("info", string(make([]byte, h.srv.limits.MaxMessageBytes))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
}
