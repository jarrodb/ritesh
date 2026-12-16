package hub

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jarrodb/ritesh/server/link"
	"github.com/jarrodb/ritesh/server/tool"
	"go.uber.org/goleak"
)

// readFor reads a's output until it holds want; it is for goroutines that
// cannot call t.Fatal.
func readFor(a *Attachment, want string) error {
	var got strings.Builder
	deadline := time.After(20 * time.Second)
	for !strings.Contains(got.String(), want) {
		select {
		case b, ok := <-a.Output():
			if !ok {
				return fmt.Errorf("output ended (%w) before %q; got %q", a.Err(), want, got.String())
			}
			got.Write(b)
		case <-deadline:
			return fmt.Errorf("no %q in %q", want, got.String())
		}
	}
	return nil
}

// Many terminals attach, type, resize, detach, and attach again at once, with
// the directory and commands in use beside them. Run with -race: the link's
// state is the owner's, and nothing else touches it.
func TestConcurrentAttachDetachInputOutput(t *testing.T) {
	w := newWorldWith(t, &memStore{})
	ps := &programs{}
	w.enroll(t, "tj", "box", func(o *sensorOptions) { o.Programs, o.Registry = ps.starter(), echoRegistry(t, 0) })
	eventually(t, func() bool {
		s, ok := w.hub.Sensor(t.Context(), "tj", "box")
		return ok && s.Online && len(s.Programs) == 1
	})

	const terminals, rounds, keys = 6, 6, 12
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, terminals+2)

	for i := range terminals {
		wg.Go(func() {
			owner := fmt.Sprintf("user%d", i)
			a, err := w.hub.Open(ctx, "tj", "box", owner, "echo", nil, 80, 24)
			if err != nil {
				errs <- err
				return
			}
			id := a.ID
			for r := range rounds {
				if r > 0 {
					if a, err = w.hub.Attach(ctx, "tj", "box", owner, id, 80+r, 24); err != nil {
						errs <- fmt.Errorf("%s attach %d: %w", owner, r, err)
						return
					}
				}
				// Input from one goroutine while this one reads the output.
				typed := make(chan error, 1)
				go func() {
					for k := range keys {
						if err := a.Write(ctx, fmt.Appendf(nil, "<%d.%d.%d>", i, r, k)); err != nil {
							typed <- err
							return
						}
						if k%4 == 0 {
							_ = a.Resize(ctx, 80+k, 24)
						}
					}
					typed <- nil
				}()
				if err := readFor(a, fmt.Sprintf("<%d.%d.%d>", i, r, keys-1)); err != nil {
					errs <- fmt.Errorf("%s round %d: %w", owner, r, err)
					return
				}
				if err := <-typed; err != nil {
					errs <- err
					return
				}
				a.Detach(ctx)
				if err := a.Write(ctx, []byte("late")); err == nil {
					errs <- fmt.Errorf("%s: a detached terminal could type", owner)
					return
				}
				for range a.Output() { // drained and closed
				}
				if !errors.Is(a.Err(), ErrDetached) {
					errs <- fmt.Errorf("%s: detach ended with %w", owner, a.Err())
					return
				}
			}
			// The last attachment ends with the session.
			if a, err = w.hub.Attach(ctx, "tj", "box", owner, id, 80, 24); err != nil {
				errs <- err
				return
			}
			if err := a.Kill(ctx); err != nil {
				errs <- err
			}
			for range a.Output() {
			}
		})
	}
	// Beside them: the directory, the sessions, commands, and the listing.
	stop := make(chan struct{})
	var obs sync.WaitGroup
	obs.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			w.hub.Sessions(ctx, "tj", "user0")
			w.hub.Sensors(ctx, "tj")
		}
	})
	obs.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if res, err := w.run(t, "tj", "box"); err != nil || res.Status != tool.StatusOK {
				errs <- fmt.Errorf("run: %+v %w", res, err)
				return
			}
		}
	})
	wg.Wait()
	close(stop)
	obs.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	eventually(t, func() bool { return len(w.hub.Sessions(ctx, "tj", "user0")) == 0 })
}

// Closing a link, by the hub or by the sensor ending, leaves none of its
// goroutines behind: the reader, owner, writer, ping, and the sensor's own.
func TestLinkCloseLeavesNoGoroutines(t *testing.T) {
	before := goleak.IgnoreCurrent()

	hubKey, senKey := seeded(7), seeded(8)
	list := filepath.Join(t.TempDir(), "sensors.json")
	writeList(t, list, Enrolled{Name: "box", Fingerprint: link.Fingerprint(senKey.Public().(ed25519.PublicKey)), Tenant: "tj"})
	srv := httptest.NewServer(nil)
	reg := echoRegistry(t, 0)
	h := New(Options{Key: hubKey, Origin: srv.URL, ListFile: list, Commands: hashes(reg), Log: slog.New(slog.DiscardHandler), Reload: 20 * time.Millisecond})
	srv.Config.Handler = h
	hctx, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() { h.Start(hctx); close(hubDone) }()

	ps := &programs{}
	sctx, stopSensor := context.WithCancel(context.Background())
	sensorDone := make(chan struct{})
	go func() {
		runSensor(sctx, sensorOptions{Hub: srv.URL, HubKey: hubKey.Public().(ed25519.PublicKey), Key: senKey, Registry: reg, Out: newLines(), Programs: ps.starter()})
		close(sensorDone)
	}()

	online := func() bool {
		s, ok := h.Sensor(t.Context(), "tj", "box")
		return ok && s.Online && len(s.Programs) == 1
	}
	eventually(t, online)
	ctx := t.Context()
	a, err := h.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "hello")
	if err := a.Write(ctx, []byte("typed")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, a, "typed")
	if res, err := h.Run(ctx, "tj", "box", tool.Call{Principal: "p", Adapter: "mcp", Tool: "echo"}, json.RawMessage(`{"text":"hi"}`), func(json.RawMessage) {}); err != nil || res.Status != tool.StatusOK {
		t.Fatalf("run: %+v %v", res, err)
	}

	// The hub drops the link under a session and a run; the sensor comes back.
	h.do(ctx, func(st *state) { st.live["box"].close("test drops it") })
	if err := waitEnded(t, a); !errors.Is(err, ErrSensorGone) {
		t.Fatalf("after the drop: %v", err)
	}
	eventually(t, func() bool { return len(h.Sessions(ctx, "tj", "alice")) == 1 })
	b, err := h.Attach(ctx, "tj", "box", "alice", a.ID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	_ = waitEnded(t, b)

	// The sensor ends; the hub sees it go.
	stopSensor()
	<-sensorDone
	eventually(t, func() bool { s, ok := h.Sensor(ctx, "tj", "box"); return ok && !s.Online })
	stopHub()
	<-hubDone
	srv.Close()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	goleak.VerifyNone(t, before)
}

// A write that does not finish holds back the frames behind it, and nothing
// else: the owner still takes the sensor's frames, lists, and answers.
func TestStuckWriteHoldsNothingButTheQueue(t *testing.T) {
	h, url, key := newWireHub(t)
	// The hook is set before any link has a writer, and holds only when told.
	var hold atomic.Bool
	held, release := make(chan struct{}, 8), make(chan struct{})
	h.beforeWrite = func(ctx context.Context, _ []byte) {
		if !hold.Load() {
			return
		}
		held <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	tp := &tape{}
	s := connectWire(t, h, url, key, tp)
	ctx := t.Context()

	op := make(chan *Attachment, 1)
	go func() {
		a, err := h.Open(ctx, "tj", "box", "alice", "echo", nil, 80, 24)
		if err != nil {
			t.Error(err)
		}
		op <- a
	}()
	open := decode[link.Open](t, s.next(link.TypeOpen))
	s.send(link.TypeState, link.State{SID: open.SID, Att: open.Att, State: link.StateAttached})
	a := <-op

	// From here the writer holds every frame, as a socket with no room does.
	hold.Store(true)
	if err := a.Write(ctx, []byte("one")); err != nil {
		t.Fatal(err)
	}
	<-held
	// Keys behind a stuck write wait their turn (a paste slows down, the
	// link stays up), and nothing else waits on them.
	written := make(chan error, 1)
	go func() {
		for range 3 {
			if err := a.Write(ctx, []byte("more")); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	// The sensor's output still reaches the terminal, and the hub answers.
	s.send(link.TypeOutput, link.Output{SID: open.SID, Att: open.Att, Data: []byte("echo")})
	if err := readFor(a, "echo"); err != nil {
		t.Fatal(err)
	}
	if got := h.Sessions(ctx, "tj", "alice"); len(got) != 1 {
		t.Fatalf("sessions while a write is stuck: %+v", got)
	}
	if _, ok := h.Sensor(ctx, "tj", "box"); !ok {
		t.Fatal("sensor not listed while a write is stuck")
	}
	s.send(link.TypeCaps, link.Caps{Caps: []string{"seen"}})
	eventually(t, func() bool {
		sn, _ := h.Sensor(ctx, "tj", "box")
		return len(sn.Capabilities) == 1 && sn.Capabilities[0] == "seen"
	})

	// Released, the frames arrive, in the order they were written.
	close(release)
	for i, want := range []string{"one", "more", "more", "more"} {
		if in := decode[link.Input](t, s.next(link.TypeInput)); string(in.Data) != want {
			t.Fatalf("input %d: %q, want %q", i, in.Data, want)
		}
	}
	if err := <-written; err != nil {
		t.Fatalf("a key behind a stuck write: %v", err)
	}
}
