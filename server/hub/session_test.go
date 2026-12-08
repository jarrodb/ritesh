package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	sensorpkg "github.com/jarrodb/ritesh/server/sensor"
)

// echoProgram is a session program that echoes its input, and says what
// the test tells it to.
type echoProgram struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	mu     sync.Mutex
	sizes  [][2]int
	exit   int
	closed bool
}

func (p *echoProgram) Read(b []byte) (int, error) { return p.r.Read(b) }

func (p *echoProgram) Write(b []byte) (int, error) {
	if bytes.Equal(b, []byte("exit 3")) {
		p.mu.Lock()
		p.exit = 3
		p.mu.Unlock()
		_ = p.w.Close()
		return len(b), nil
	}
	return p.w.Write(b)
}

func (p *echoProgram) Resize(cols, rows int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sizes = append(p.sizes, [2]int{cols, rows})
	return nil
}

func (p *echoProgram) Wait() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exit, nil
}

func (p *echoProgram) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return p.w.Close()
}

func (p *echoProgram) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// say writes s as the program's output, from outside its input.
func (p *echoProgram) say(s string) { go func() { _, _ = io.WriteString(p.w, s) }() }

// programs starts echo programs and keeps them for the test to drive.
type programs struct {
	mu     sync.Mutex
	inputs []string
	all    []*echoProgram
	// gate, when set, holds each start until it is closed: a slow ssh.
	// entered hears of each start that waits.
	gate    chan struct{}
	entered chan struct{}
}

func (ps *programs) starter() map[string]sensorpkg.Starter {
	return map[string]sensorpkg.Starter{"echo": func(_ context.Context, _, _ string, input json.RawMessage, _, _ int) (sensorpkg.Program, error) {
		ps.mu.Lock()
		gate, entered := ps.gate, ps.entered
		ps.mu.Unlock()
		if gate != nil {
			entered <- struct{}{}
			<-gate
		}
		r, w := io.Pipe()
		p := &echoProgram{r: r, w: w}
		ps.mu.Lock()
		ps.inputs = append(ps.inputs, string(input))
		ps.all = append(ps.all, p)
		ps.mu.Unlock()
		// Bracketed paste on, then a banner: an attach must restore both.
		p.say("\x1b[?2004hhello from echo\r\n")
		return p, nil
	}}
}

func (ps *programs) last(t *testing.T) *echoProgram {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.all) == 0 {
		t.Fatal("no program started")
	}
	return ps.all[len(ps.all)-1]
}

// readUntil reads a's output until it holds want.
func readUntil(t *testing.T, a *Attachment, want string) string {
	t.Helper()
	var got strings.Builder
	deadline := time.After(10 * time.Second)
	for !strings.Contains(got.String(), want) {
		select {
		case b, ok := <-a.Output():
			if !ok {
				t.Fatalf("output ended (%v) before %q; got %q", a.Err(), want, got.String())
			}
			got.Write(b)
		case <-deadline:
			t.Fatalf("no %q in %q", want, got.String())
		}
	}
	return got.String()
}

func waitEnded(t *testing.T, a *Attachment) error {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-a.Output():
			if !ok {
				return a.Err()
			}
		case <-deadline:
			t.Fatal("attachment did not end")
		}
	}
}

// sessionWorld is a hub with one sensor, "box" in tenant "tj", that runs
// echo programs.
func sessionWorld(t *testing.T) (*world, *programs) {
	t.Helper()
	return sessionWorldWith(t, "tj", 0)
}

// sessionWorldWith is sessionWorld with the sensor in tenant, and sessions
// that end idle after idle (zero: the default).
func sessionWorldWith(t *testing.T, tenant string, idle time.Duration) (*world, *programs) {
	t.Helper()
	w := newWorldWith(t, &memStore{})
	ps := &programs{}
	out := w.startSensorWith(t, nil, func(o *sensorOptions) { o.Programs, o.Idle = ps.starter(), idle })
	code := codeOf(t, out.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(t.Context(), tenant, code, "box", "", "", "op"); err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "enrolled as box")
	eventually(t, func() bool {
		s, ok := w.hub.Sensor(t.Context(), tenant, "box")
		return ok && s.Online && len(s.Programs) == 1
	})
	return w, ps
}

func TestSessionOpenDetachAttach(t *testing.T) {
	w, ps := sessionWorld(t)
	ctx := t.Context()

	a, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", json.RawMessage(`{"host":"db1"}`), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello from echo")
	if ps.inputs[0] != `{"host":"db1"}` {
		t.Errorf("program input %q", ps.inputs[0])
	}
	if err := a.Write(ctx, []byte("typed")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "typed")

	// Another tenant, and another owner, see no session.
	if l := w.hub.Sessions(ctx, "other", "alice"); len(l) != 0 {
		t.Fatalf("another tenant sees %+v", l)
	}
	if l := w.hub.Sessions(ctx, "tj", "bob"); len(l) != 0 {
		t.Fatalf("another owner sees %+v", l)
	}
	if _, err := w.hub.Attach(ctx, "tj", "box", "bob", a.ID, 80, 24); !errors.Is(err, ErrNoSession) {
		t.Fatalf("bob attached: %v", err)
	}

	// Detached, the program runs on and its screen is kept.
	a.Detach(ctx)
	if err := waitEnded(t, a); !errors.Is(err, ErrDetached) {
		t.Fatalf("after detach: %v", err)
	}
	ps.last(t).say("while you were away")
	eventually(t, func() bool {
		l := w.hub.Sessions(ctx, "tj", "alice")
		return len(l) == 1 && !l[0].Attached && l[0].Program == "echo"
	})

	// Attached again from a bigger terminal: a redraw with all of it, the
	// mode the program set, and the new size passed on.
	b, err := w.hub.Attach(ctx, "tj", "box", "alice", a.ID, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	got := readUntil(t, b, "while you were away")
	for _, want := range []string{"\x1b[2J", "hello from echo", "typed", "\x1b[?2004h"} {
		if !strings.Contains(got, want) {
			t.Errorf("redraw %q lacks %q", got, want)
		}
	}
	eventually(t, func() bool {
		p := ps.last(t)
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.sizes) == 1 && p.sizes[0] == [2]int{100, 30}
	})

	// A second terminal takes it over.
	c, err := w.hub.Attach(ctx, "tj", "box", "alice", a.ID, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitEnded(t, b); !errors.Is(err, ErrReplaced) {
		t.Fatalf("replaced terminal: %v", err)
	}
	if err := b.Write(ctx, []byte("stale")); err == nil {
		t.Error("a replaced terminal could still type")
	}
	readUntil(t, c, "while you were away")

	// The program's end ends the attachment with its exit status.
	if err := c.Write(ctx, []byte("exit 3")); err != nil {
		t.Fatal(err)
	}
	var ended *SessionEnded
	if err := waitEnded(t, c); !errors.As(err, &ended) || ended.Exit != 3 {
		t.Fatalf("end: %v", err)
	}
	eventually(t, func() bool { return len(w.hub.Sessions(ctx, "tj", "alice")) == 0 })
}

func TestSessionKill(t *testing.T) {
	w, _ := sessionWorld(t)
	a, err := w.hub.Open(t.Context(), "tj", "box", "alice", "echo", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello")
	if err := a.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	var ended *SessionEnded
	if err := waitEnded(t, a); !errors.As(err, &ended) {
		t.Fatalf("after kill: %v", err)
	}
}

// A session outlives the sensor's hub connection, and is attached again
// over the next one.
func TestSessionSurvivesReconnect(t *testing.T) {
	w, ps := sessionWorld(t)
	ctx := t.Context()
	a, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello")
	w.hub.do(ctx, func(st *state) { st.live["box"].close("test drops it") })
	if err := waitEnded(t, a); !errors.Is(err, ErrSensorGone) {
		t.Fatalf("after the drop: %v", err)
	}
	ps.last(t).say("still here")
	eventually(t, func() bool { return len(w.hub.Sessions(ctx, "tj", "alice")) == 1 })
	b, err := w.hub.Attach(ctx, "tj", "box", "alice", a.ID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, b, "still here")
}

func TestSessionRefusals(t *testing.T) {
	w, _ := sessionWorld(t)
	ctx := t.Context()
	if _, err := w.hub.Open(ctx, "tj", "box", "alice", "nope", nil, 80, 24); !errors.Is(err, ErrNoProgram) {
		t.Errorf("unknown program: %v", err)
	}
	if _, err := w.hub.Open(ctx, "other", "box", "alice", "echo", nil, 80, 24); !errors.Is(err, ErrNoSensor) {
		t.Errorf("another tenant's sensor: %v", err)
	}
	if _, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 0, 24); err == nil {
		t.Error("a zero-width terminal opened")
	}
	if l := w.hub.Sessions(ctx, "tj", "alice"); len(l) != 0 {
		t.Errorf("refused opens listed: %+v", l)
	}
	if _, err := w.hub.Attach(ctx, "tj", "box", "alice", "no-such-id", 80, 24); !errors.Is(err, ErrNoSession) {
		t.Errorf("unknown session: %v", err)
	}
}

// A sensor with no programs, as every sensor before sessions, is never sent
// a session frame.
func TestSessionOlderSensor(t *testing.T) {
	w := newWorldWith(t, &memStore{})
	out := w.startSensor(t, nil)
	code := codeOf(t, out.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(t.Context(), "tj", code, "old", "", "", "op"); err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "enrolled as old")
	if _, err := w.hub.Open(t.Context(), "tj", "old", "alice", "echo", nil, 80, 24); !errors.Is(err, ErrNoProgram) {
		t.Fatalf("open on an older sensor: %v", err)
	}
	// Still connected and running commands.
	if res, err := w.run(t, "tj", "old"); err != nil || res.Status != "ok" {
		t.Fatalf("run after: %+v %v", res, err)
	}
}

// A detached session ends after the idle time; one attached again in time
// does not, though the first detach's timer fires.
func TestSessionIdle(t *testing.T) {
	const idle = 300 * time.Millisecond
	w, _ := sessionWorldWith(t, "tj", idle)
	ctx := t.Context()
	open := func() *Attachment {
		a, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		readUntil(t, a, "hello")
		return a
	}

	// kept is detached first, so its timer fires before gone's.
	kept, gone := open(), open()
	kept.Detach(ctx)
	gone.Detach(ctx)
	b, err := w.hub.Attach(ctx, "tj", "box", "alice", kept.ID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, b, "hello")
	eventually(t, func() bool {
		l := w.hub.Sessions(ctx, "tj", "alice")
		return len(l) == 1 && l[0].ID == kept.ID
	})
	if l := w.hub.Sessions(ctx, "tj", "alice"); len(l) != 1 || !l[0].Attached {
		t.Fatalf("the reattached session: %+v", l)
	}
}

// On a public sensor, the same owner name in two tenants is two people.
func TestSessionTenants(t *testing.T) {
	w, _ := sessionWorldWith(t, Public, 0)
	ctx := t.Context()
	a, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello")
	if l := w.hub.Sessions(ctx, "acme", "alice"); len(l) != 0 {
		t.Fatalf("another tenant's alice sees %+v", l)
	}
	if _, err := w.hub.Attach(ctx, "acme", "box", "alice", a.ID, 80, 24); !errors.Is(err, ErrNoSession) {
		t.Fatalf("another tenant's alice attached: %v", err)
	}
	if l := w.hub.Sessions(ctx, "tj", "alice"); len(l) != 1 {
		t.Fatalf("own tenant: %+v", l)
	}
}

// An open given up while its program starts ends that program once it has,
// and is never listed.
func TestSessionOpenCancelled(t *testing.T) {
	w, ps := sessionWorld(t)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	ps.mu.Lock()
	ps.gate, ps.entered = gate, entered
	ps.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("open: %v", err)
	}
	close(gate)
	eventually(t, func() bool {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		return len(ps.all) == 1 && ps.all[0].isClosed()
	})
	eventually(t, func() bool { return len(w.hub.Sessions(t.Context(), "tj", "alice")) == 0 })
}

// A program on the alternate screen, as vim is, is redrawn there.
func TestSessionRedrawAltScreen(t *testing.T) {
	w, ps := sessionWorld(t)
	ctx := t.Context()
	a, err := w.hub.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello")
	ps.last(t).say("\x1b[?1049hin vim")
	readUntil(t, a, "in vim")
	a.Detach(ctx)
	_ = waitEnded(t, a)
	b, err := w.hub.Attach(ctx, "tj", "box", "alice", a.ID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	got := readUntil(t, b, "in vim")
	if !strings.HasPrefix(got[strings.Index(got, "\x1b[0m\x1b[H\x1b[2J")-len("\x1b[?1049h"):], "\x1b[?1049h") {
		t.Fatalf("redraw not on the alternate screen: %q", got)
	}
	if strings.Contains(got, "hello from echo") {
		t.Errorf("the main screen's text drawn on the alternate one: %q", got)
	}
}
