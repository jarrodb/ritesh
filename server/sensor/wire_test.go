package sensor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// tape records every frame a scripted peer saw or sent, in order, to check
// against a golden recorded from the v0.7.15 sensor.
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

// wireProg is a program whose output the test controls: each Write is
// echoed as one chunk, and say adds one.
type wireProg struct {
	out    chan []byte
	closed chan struct{}
}

func newWireProg() *wireProg {
	return &wireProg{out: make(chan []byte, 64), closed: make(chan struct{})}
}

func (p *wireProg) Read(b []byte) (int, error) {
	select {
	case d := <-p.out:
		return copy(b, d), nil
	case <-p.closed:
		return 0, io.EOF
	}
}

func (p *wireProg) Write(b []byte) (int, error) {
	p.out <- bytes.Clone(b)
	return len(b), nil
}
func (p *wireProg) Resize(int, int) error { return nil }
func (p *wireProg) Wait() (int, error)    { return 0, nil }
func (p *wireProg) Close() error {
	select {
	case <-p.closed:
	default:
		close(p.closed)
	}
	return nil
}

// wireHub is a hub played by hand, one connection at a time.
type wireHub struct {
	t    *testing.T
	ws   *websocket.Conn
	tape *tape
	tx   *link.Session
	rx   *link.Session
	end  chan struct{}
	chal []byte
}

func (h *wireHub) send(typ string, body any) {
	h.t.Helper()
	b, err := h.tx.Seal(typ, body)
	if err != nil {
		h.t.Fatal(err)
	}
	h.tape.add("hub>sensor", b)
	if err := h.ws.Write(h.t.Context(), websocket.MessageText, b); err != nil {
		h.t.Fatal(err)
	}
}

func (h *wireHub) next(want string) link.Frame {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 10*time.Second)
	defer cancel()
	_, data, err := h.ws.Read(ctx)
	if err != nil {
		h.t.Fatalf("waiting for %s: %v", want, err)
	}
	h.tape.add("sensor>hub", data)
	f, err := h.rx.Open(data)
	if err != nil {
		h.t.Fatal(err)
	}
	if f.Type != want {
		h.t.Fatalf("got %s %s, want %s", f.Type, f.Body, want)
	}
	return f
}

// output reads output frames until one carries want.
func (h *wireHub) output(want string) {
	h.t.Helper()
	for {
		o, err := link.Decode[link.Output](h.next(link.TypeOutput))
		if err != nil {
			h.t.Fatal(err)
		}
		if strings.Contains(string(o.Data), want) {
			return
		}
	}
}

func mustDecode[T any](t *testing.T, f link.Frame) T {
	t.Helper()
	v, err := link.Decode[T](f)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// rig is a sensor with fixed keys, clock, and challenges, and the hub it dials,
// played by hand one connection at a time.
type rig struct {
	t       *testing.T
	tape    *tape
	conns   chan *wireHub
	n       atomic.Int64
	started atomic.Int64
	soon    int64
	cancel  context.CancelFunc
	done    chan struct{}
	srv     *httptest.Server
}

func newRig(t *testing.T, tp *tape, prog *wireProg) *rig {
	t.Helper()
	hubKey, senKey := seeded(1), seeded(2)
	hubPub := hubKey.Public().(ed25519.PublicKey)
	clock := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	g := &rig{t: t, tape: tp, conns: make(chan *wireHub), soon: clock.Add(30 * time.Second).Unix(), done: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		cn := g.n.Add(1)
		h := &wireHub{t: t, ws: ws, tape: tp, end: make(chan struct{})}
		ch := link.Challenge{Type: "challenge", Conn: fmt.Sprintf("conn-%d", cn), Nonce: fmt.Sprintf("nonce-%d", cn), Origin: "x"}
		b, _ := json.Marshal(ch)
		h.chal = b
		if err := ws.Write(r.Context(), websocket.MessageText, b); err != nil {
			return
		}
		h.tx = link.NewSession(ch.Conn, hubKey, []ed25519.PublicKey{senKey.Public().(ed25519.PublicKey)}, 0)
		h.rx = link.NewSession(ch.Conn, hubKey, []ed25519.PublicKey{senKey.Public().(ed25519.PublicKey)}, 0)
		select {
		case g.conns <- h:
		case <-r.Context().Done():
			return
		}
		select {
		case <-h.end:
		case <-r.Context().Done():
		}
		_ = ws.CloseNow()
	}))
	g.srv = srv
	t.Cleanup(srv.Close)

	reg := tool.NewRegistry()
	tool.MustRegister(reg, tool.Tool[echoIn, echoOut, echoEv]{
		Name: "echo", Summary: "says it back", Timeout: 5 * time.Second,
		Run: func(_ context.Context, _ tool.Call, in echoIn, emit func(echoEv)) (echoOut, error) {
			emit(echoEv{N: 1})
			return echoOut(in), nil
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	g.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		defer close(g.done)
		_ = Run(ctx, Options{Hub: "https://hub.example", endpoint: "ws" + strings.TrimPrefix(srv.URL, "http") + "/sensor", HubKeys: []ed25519.PublicKey{hubPub}, Key: senKey, Registry: reg, Version: "wire", Out: io.Discard,
			Log: slog.New(slog.DiscardHandler), now: func() time.Time { return clock },
			Programs: map[string]Starter{"p": func(context.Context, string, string, json.RawMessage, int, int) (Program, error) {
				g.started.Add(1)
				return prog, nil
			}}})
	}()
	return g
}

// connect takes the sensor's next connection through hello and ready.
func (g *rig) connect() *wireHub {
	g.t.Helper()
	var h *wireHub
	select {
	case h = <-g.conns:
	case <-time.After(15 * time.Second):
		g.t.Fatal("the sensor did not connect")
	}
	g.tape.add("hub>sensor", h.chal)
	hello := mustDecode[link.Hello](g.t, h.next(link.TypeHello))
	if hello.Nonce != fmt.Sprintf("nonce-%d", g.n.Load()) {
		g.t.Fatalf("hello for %q", hello.Nonce)
	}
	h.send(link.TypeReady, link.Ready{Name: "box", Features: []string{link.FeatureSession}})
	return h
}

// A sensor with fixed keys, clock, and challenges, against a hub played by
// hand, sends the bytes the v0.7.15 sensor sent for the same script.
func TestWireSensor(t *testing.T) {
	tp := &tape{}
	prog := newWireProg()
	prog.out <- []byte("hello\r\n")
	g := newRig(t, tp, prog)
	soon := g.soon
	connect := g.connect
	started := &g.started
	cancel, done := g.cancel, g.done

	h := connect()
	h.next(link.TypeSessions)

	// A run with an event, one that expired, and one with no such tool.
	h.send(link.TypeRun, link.Run{ID: 1, Tool: "echo", Input: json.RawMessage(`{"text":"hi"}`), Caller: "p", Expires: soon})
	h.next(link.TypeEvent)
	h.next(link.TypeResult)
	h.send(link.TypeRun, link.Run{ID: 2, Tool: "echo", Input: json.RawMessage(`{"text":"late"}`), Caller: "p", Expires: 1})
	h.next(link.TypeResult)
	h.send(link.TypeRun, link.Run{ID: 3, Tool: "nope", Input: json.RawMessage(`{}`), Caller: "p", Expires: soon})
	h.next(link.TypeResult)

	// A session: open, type, resize, detach, attach, and a refusal.
	h.send(link.TypeOpen, link.Open{SID: "s1", Att: 1, Program: "p", Owner: "alice", Tenant: "tj", Cols: 80, Rows: 24, Expires: soon})
	h.next(link.TypeState)
	h.output("hello")
	h.send(link.TypeInput, link.Input{SID: "s1", Att: 1, Data: []byte("abc")})
	h.output("abc")
	h.send(link.TypeResize, link.Resize{SID: "s1", Att: 1, Cols: 100, Rows: 30})
	h.send(link.TypeInput, link.Input{SID: "s1", Att: 1, Data: []byte("def")})
	h.output("def")
	h.send(link.TypeDetach, link.Detach{SID: "s1", Att: 1})
	h.send(link.TypeAttach, link.Attach{SID: "s1", Att: 2, Owner: "alice", Tenant: "tj", Cols: 90, Rows: 20})
	h.next(link.TypeState)
	h.output("abcdef")
	h.send(link.TypeAttach, link.Attach{SID: "nope", Att: 3, Owner: "alice", Tenant: "tj", Cols: 90, Rows: 20})
	h.next(link.TypeState)
	h.send(link.TypeOpen, link.Open{SID: "s2", Att: 4, Program: "none", Owner: "alice", Tenant: "tj", Cols: 80, Rows: 24, Expires: soon})
	h.next(link.TypeState)
	prog.out <- []byte("more")
	h.output("more")

	// The connection drops; the session runs on and is listed on the next.
	close(h.end)
	h = connect()
	sessions := mustDecode[link.Sessions](t, h.next(link.TypeSessions))
	if len(sessions.Sessions) != 1 || sessions.Sessions[0].SID != "s1" || sessions.Sessions[0].Detached == 0 {
		t.Fatalf("sessions %+v", sessions)
	}
	h.send(link.TypeAttach, link.Attach{SID: "s1", Att: 5, Owner: "alice", Tenant: "tj", Cols: 80, Rows: 24})
	h.next(link.TypeState)
	h.output("more")
	h.send(link.TypeKill, link.Kill{SID: "s1"})
	st := mustDecode[link.State](t, h.next(link.TypeState))
	if st.State != link.StateEnded {
		t.Fatalf("after kill: %+v", st)
	}
	if started.Load() != 1 {
		t.Fatalf("program started %d times", started.Load())
	}
	close(h.end)
	cancel()
	<-done
	tp.check(t, "wire_sensor.golden")
}

type echoIn struct {
	Text string `json:"text" arg:"1"`
}
type echoOut struct {
	Text string `json:"text"`
}
type echoEv struct {
	N int `json:"n"`
}
