package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server/link"
	"github.com/jarrodb/ritesh/server/tool"
)

var update = flag.Bool("update", false, "rewrite the wire goldens")

func seeded(b byte) ed25519.PrivateKey { return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, 32)) }

// tape records every byte a scripted peer saw or sent, in order, and is
// checked against a golden recorded from the v0.7.15 hub.
type tape struct{ lines []string }

func (tp *tape) add(dir string, data []byte) {
	label := "unsigned"
	if f, err := link.Unverified(data); err == nil {
		label = f.Type
	}
	tp.lines = append(tp.lines, fmt.Sprintf("%s %s %s", dir, label, data))
}

func (tp *tape) check(t *testing.T, name string) {
	t.Helper()
	got := strings.Join(tp.lines, "\n") + "\n"
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) // #nosec G304 -- a fixed testdata name
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		gl, wl := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(gl), len(wl)) {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("wire differs from %s at frame %d:\n got %s\nwant %s", name, i+1, g, w)
			}
		}
	}
}

// wireSensor is a sensor played by hand over a real WebSocket, with fixed
// keys: what the hub sends it, and what it sends back, are byte-exact.
type wireSensor struct {
	t    *testing.T
	ws   *websocket.Conn
	tape *tape
	tx   *link.Session
	rx   *link.Session
}

func (s *wireSensor) send(typ string, body any) {
	s.t.Helper()
	b, err := s.tx.Seal(typ, body)
	if err != nil {
		s.t.Fatal(err)
	}
	s.tape.add("sensor>hub", b)
	if err := s.ws.Write(s.t.Context(), websocket.MessageText, b); err != nil {
		s.t.Fatal(err)
	}
}

func (s *wireSensor) next(want string) link.Frame {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 10*time.Second)
	defer cancel()
	_, data, err := s.ws.Read(ctx)
	if err != nil {
		s.t.Fatalf("waiting for %s: %v", want, err)
	}
	s.tape.add("hub>sensor", data)
	f, err := s.rx.Open(data)
	if err != nil {
		s.t.Fatal(err)
	}
	if f.Type != want {
		s.t.Fatalf("got %s, want %s", f.Type, want)
	}
	return f
}

func decode[T any](t *testing.T, f link.Frame) T {
	t.Helper()
	v, err := link.Decode[T](f)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// newWireHub is a hub with fixed keys, clock, and ids, that already knows
// the sensor seeded 2 as "box".
func newWireHub(t *testing.T) (*Hub, string, ed25519.PrivateKey) {
	t.Helper()
	hubKey, senKey := seeded(1), seeded(2)
	list := filepath.Join(t.TempDir(), "sensors.json")
	writeList(t, list, Enrolled{Name: "box", Fingerprint: link.Fingerprint(senKey.Public().(ed25519.PublicKey))})
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	h := New(Options{Key: hubKey, Origin: "https://hub.example", ListFile: list, Commands: map[string]string{"echo": "h1"}, Log: slog.New(slog.DiscardHandler)})
	h.now = func() time.Time { return time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC) }
	var n atomic.Int64
	h.nonce = func(size int) string { return fmt.Sprintf("n%d-%d", size, n.Add(1)) }
	srv.Config.Handler = h
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Start(ctx)
	return h, srv.URL, senKey
}

// connectWire dials the hub as the sensor and plays hello and ready.
func connectWire(t *testing.T, h *Hub, url string, key ed25519.PrivateKey, tp *tape) *wireSensor {
	t.Helper()
	ws, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(url, "http")+"/sensor", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	_, data, err := ws.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tp.add("hub>sensor", data)
	var ch link.Challenge
	if err := json.Unmarshal(data, &ch); err != nil {
		t.Fatal(err)
	}
	hubPub := h.o.Key.Public().(ed25519.PublicKey)
	s := &wireSensor{t: t, ws: ws, tape: tp, tx: link.NewSession(ch.Conn, key, []ed25519.PublicKey{hubPub}, 0),
		rx: link.NewSession(ch.Conn, key, []ed25519.PublicKey{hubPub}, 0)}
	s.send(link.TypeHello, link.Hello{Nonce: ch.Nonce, Origin: "https://hub.example", Key: link.EncodeKey(key.Public().(ed25519.PublicKey)),
		Version: "wire", Tools: map[string]string{"echo": "h1"}, Caps: []string{"ping"}, Features: []string{link.FeatureSession}, Programs: []string{"echo"}})
	s.next(link.TypeReady)
	eventually(t, func() bool { sn, ok := h.Sensor(t.Context(), Public, "box"); return ok && sn.Online })
	return s
}

// A hub and a sensor played by hand exchange the bytes the v0.7.15 hub
// produced for the same script, including every frame the hub sends.
func TestWireHub(t *testing.T) {
	h, url, key := newWireHub(t)
	tp := &tape{}
	s := connectWire(t, h, url, key, tp)
	ctx := t.Context()

	// A run: its event and result come back.
	type ran struct {
		res Reply
		err error
	}
	call := tool.Call{Principal: "p", Adapter: "mcp", Tool: "echo"}
	done := make(chan ran, 1)
	go func() {
		res, err := h.Run(ctx, "tj", "box", call, json.RawMessage(`{"text":"hi"}`), func(json.RawMessage) {})
		done <- ran{res, err}
	}()
	run := decode[link.Run](t, s.next(link.TypeRun))
	s.send(link.TypeEvent, link.Event{ID: run.ID, Event: json.RawMessage(`{"n":1}`)})
	s.send(link.TypeResult, link.Result{ID: run.ID, Status: "ok", Out: json.RawMessage(`{"text":"hi"}`)})
	if r := <-done; r.err != nil || r.res.Status != tool.StatusOK {
		t.Fatalf("run: %+v", r)
	}

	// A run whose caller goes away: the hub cancels it.
	rctx, cancel := context.WithCancel(ctx)
	go func() {
		_, err := h.Run(rctx, "tj", "box", call, json.RawMessage(`{"text":"gone"}`), func(json.RawMessage) {})
		done <- ran{err: err}
	}()
	run = decode[link.Run](t, s.next(link.TypeRun))
	cancel()
	if c := decode[link.Cancel](t, s.next(link.TypeCancel)); c.ID != run.ID {
		t.Fatalf("cancelled %d, ran %d", c.ID, run.ID)
	}
	<-done

	// New capabilities are listed.
	s.send(link.TypeCaps, link.Caps{Caps: []string{"ping", "tcp"}, Why: map[string]string{"udp": "no"}})
	eventually(t, func() bool { sn, _ := h.Sensor(ctx, "tj", "box"); return len(sn.Capabilities) == 2 })

	// A session: open, type, resize, detach, attach, kill, and its end.
	s.send(link.TypeSessions, link.Sessions{})
	type opened struct {
		a   *Attachment
		err error
	}
	op := make(chan opened, 1)
	go func() {
		a, err := h.Open(ctx, "tj", "box", "alice", "echo", json.RawMessage(`{"host":"db1"}`), 80, 24)
		op <- opened{a, err}
	}()
	open := decode[link.Open](t, s.next(link.TypeOpen))
	s.send(link.TypeState, link.State{SID: open.SID, Att: open.Att, State: link.StateAttached})
	s.send(link.TypeOutput, link.Output{SID: open.SID, Att: open.Att, Data: []byte("hello\r\n")})
	o := <-op
	if o.err != nil {
		t.Fatal(o.err)
	}
	a := o.a
	readUntil(t, a, "hello")
	if err := a.Write(ctx, []byte("k")); err != nil {
		t.Fatal(err)
	}
	if in := decode[link.Input](t, s.next(link.TypeInput)); string(in.Data) != "k" || in.Att != open.Att {
		t.Fatalf("input %+v", in)
	}
	s.send(link.TypeOutput, link.Output{SID: open.SID, Att: open.Att, Data: []byte("k")})
	readUntil(t, a, "k")
	if err := a.Resize(ctx, 100, 30); err != nil {
		t.Fatal(err)
	}
	s.next(link.TypeResize)
	a.Detach(ctx)
	s.next(link.TypeDetach)
	if err := waitEnded(t, a); err == nil {
		t.Fatal("detached with no error")
	}

	type attached struct {
		a   *Attachment
		err error
	}
	at := make(chan attached, 1)
	go func() {
		b, err := h.Attach(ctx, "tj", "box", "alice", open.SID, 90, 20)
		at <- attached{b, err}
	}()
	att := decode[link.Attach](t, s.next(link.TypeAttach))
	s.send(link.TypeState, link.State{SID: open.SID, Att: att.Att, State: link.StateAttached})
	s.send(link.TypeOutput, link.Output{SID: open.SID, Att: att.Att, Data: []byte("redraw")})
	b := <-at
	if b.err != nil {
		t.Fatal(b.err)
	}
	readUntil(t, b.a, "redraw")
	if err := b.a.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	s.next(link.TypeKill)
	s.send(link.TypeState, link.State{SID: open.SID, State: link.StateEnded, Exit: 3})
	if err := waitEnded(t, b.a); err == nil {
		t.Fatal("ended with no error")
	}
	tp.check(t, "wire_hub.golden")
}
