package link

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// pair is a hub's sending session and the sensor's receiving one.
func pair(t *testing.T) (send, recv *Session) {
	t.Helper()
	_, hub, _ := ed25519.GenerateKey(rand.Reader)
	_, sensor, _ := ed25519.GenerateKey(rand.Reader)
	hubPub := hub.Public().(ed25519.PublicKey)
	return NewSession("c1", hub, nil, 0), NewSession("c1", sensor, []ed25519.PublicKey{hubPub}, 0)
}

// wire collects what a Sender wrote.
type wire struct {
	mu     sync.Mutex
	frames [][]byte
}

func (w *wire) write(_ context.Context, b []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frames = append(w.frames, b)
	return nil
}

func (w *wire) all() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([][]byte(nil), w.frames...)
}

// Frames from many goroutines are sealed in the order they are written: the
// peer accepts every one in sequence.
func TestSenderSealsInWriteOrder(t *testing.T) {
	send, recv := pair(t)
	w := &wire{}
	s := NewSender(t.Context(), send, w.write, SenderOptions{Queue: 1024})
	defer s.Close()

	const senders, each = 8, 50
	var wg sync.WaitGroup
	for g := range uint64(senders) {
		wg.Go(func() {
			for i := range each {
				var err error
				if g%2 == 0 {
					err = s.Send(TypeInput, Input{SID: "s", Att: g, Data: []byte{byte(i)}})
				} else {
					err = s.SendWait(t.Context(), TypeOutput, Output{SID: "s", Att: g, Data: []byte{byte(i)}})
				}
				if err != nil {
					t.Errorf("sender %d: %v", g, err)
					return
				}
			}
		})
	}
	wg.Wait()
	// A barrier written after every frame queued so far; bounded, so a
	// stranded writer fails the test promptly.
	bctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := s.SendSync(bctx, "barrier", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if n := len(w.all()); n != senders*each+1 {
		t.Fatalf("wrote %d of %d", n, senders*each+1)
	}
	// Each sender's own frames are in the order it sent them, and the
	// receiver's Open checks every sequence number.
	last := map[uint64]int{}
	for i, b := range w.all() {
		f, err := recv.Open(b)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if f.Type == "barrier" {
			continue // opened, so its sequence number is checked too
		}
		var att uint64
		var n byte
		if f.Type == TypeInput {
			in, _ := Decode[Input](f)
			att, n = in.Att, in.Data[0]
		} else {
			o, _ := Decode[Output](f)
			att, n = o.Att, o.Data[0]
		}
		if prev, ok := last[att]; ok && int(n) != prev+1 {
			t.Fatalf("sender %d: %d after %d", att, n, prev)
		}
		last[att] = int(n)
	}
}

// A writer that is not draining makes Send fail rather than wait: the link
// is stalled, and the Sender stops and says so.
func TestSenderStall(t *testing.T) {
	send, _ := pair(t)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	failed := make(chan error, 1)
	s := NewSender(t.Context(), send, func(ctx context.Context, _ []byte) error {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}, SenderOptions{Queue: 2, OnFail: func(err error) { failed <- err }})
	defer close(gate)

	if err := s.Send(TypeRun, Run{ID: 1}); err != nil {
		t.Fatal(err)
	}
	<-entered // the first is being written; two more fit
	for i := range 2 {
		if err := s.Send(TypeRun, Run{ID: uint64(i + 2)}); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if err := s.Send(TypeRun, Run{ID: 9}); !errors.Is(err, ErrStalled) {
		t.Fatalf("a full queue: %v", err)
	}
	select {
	case err := <-failed:
		if !errors.Is(err, ErrStalled) {
			t.Fatalf("OnFail: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnFail not called")
	}
	<-s.Done()
	if err := s.Send(TypeRun, Run{ID: 10}); !errors.Is(err, ErrClosed) {
		t.Fatalf("after the stall: %v", err)
	}
}

func TestSenderWriteError(t *testing.T) {
	send, _ := pair(t)
	boom := errors.New("boom")
	failed := make(chan error, 2)
	s := NewSender(t.Context(), send, func(context.Context, []byte) error { return boom }, SenderOptions{OnFail: func(err error) { failed <- err }})
	if err := s.Send(TypeRun, Run{}); err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	if err := <-failed; !errors.Is(err, boom) || !errors.Is(s.Err(), boom) {
		t.Fatalf("OnFail %v, Err %v", err, s.Err())
	}
	if len(failed) != 0 {
		t.Fatal("OnFail called twice")
	}
}

// Close and the parent context's end stop the writer without calling OnFail,
// and release a SendWait that waits.
func TestSenderClose(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(cancel context.CancelFunc, s *Sender)
	}{
		{"close", func(_ context.CancelFunc, s *Sender) { s.Close() }},
		{"context", func(cancel context.CancelFunc, _ *Sender) { cancel() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			send, _ := pair(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate, entered := make(chan struct{}), make(chan struct{}, 1)
			defer close(gate)
			s := NewSender(ctx, send, func(ctx context.Context, _ []byte) error {
				entered <- struct{}{}
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			}, SenderOptions{OnFail: func(err error) { t.Errorf("OnFail(%v) on a close", err) }})
			if err := s.SendWait(ctx, TypeOutput, Output{}); err != nil {
				t.Fatal(err)
			}
			<-entered
			waiting := make(chan error, 1)
			go func() { waiting <- s.SendWait(context.Background(), TypeOutput, Output{}) }()
			tt.stop(cancel, s)
			if err := <-waiting; !errors.Is(err, ErrClosed) {
				t.Fatalf("a waiting SendWait: %v", err)
			}
			<-s.Done()
			if !errors.Is(s.Err(), ErrClosed) {
				t.Fatalf("Err: %v", s.Err())
			}
		})
	}
}

// A frame queued with Send waits behind the one frame being written, not
// behind the bulk frames a producer has ready: with a slow bulk write in
// flight, the key goes next.
func TestSenderKeyBehindOneBulkFrame(t *testing.T) {
	send, recv := pair(t)
	slow, entered := make(chan struct{}), make(chan string, 64)
	var mu sync.Mutex
	var order []string
	s := NewSender(t.Context(), send, func(_ context.Context, b []byte) error {
		f, err := recv.Open(b)
		if err != nil {
			return err
		}
		mu.Lock()
		order = append(order, fmt.Sprintf("%s:%s", f.Type, f.Body))
		mu.Unlock()
		entered <- f.Type
		if f.Type == TypeOutput {
			<-slow // the uplink is slow for bulk
		}
		return nil
	}, SenderOptions{})
	defer s.Close()

	// A producer with bulk always ready, as a program printing a lot.
	ctx, stopProducer := context.WithCancel(t.Context())
	produced := make(chan struct{})
	go func() {
		defer close(produced)
		for i := 0; ctx.Err() == nil; i++ {
			if s.SendWait(ctx, TypeOutput, Output{SID: "bulk", Data: []byte{byte(i)}}) != nil {
				return
			}
		}
	}()
	if got := <-entered; got != TypeOutput {
		t.Fatalf("first write: %s", got)
	}
	// One bulk frame is on the wire, held. The key is queued now, with the
	// producer's next frame still waiting for the one in flight.
	if err := s.Send(TypeInput, Input{SID: "key", Data: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	slow <- struct{}{}
	if got := <-entered; got != TypeInput {
		t.Fatalf("after the held bulk frame the writer wrote %s, not the key", got)
	}
	stopProducer()
	close(slow)
	<-produced
}

// Send does not wait on a write in progress.
func TestSenderSendDoesNotWaitOnAWrite(t *testing.T) {
	send, _ := pair(t)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	s := NewSender(t.Context(), send, func(ctx context.Context, _ []byte) error {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}, SenderOptions{})
	defer s.Close()
	defer close(gate)
	_ = s.Send(TypeRun, Run{ID: 1})
	<-entered
	done := make(chan error, 1)
	go func() { done <- s.Send(TypeRun, Run{ID: 2}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send waited on a write")
	}
}

// After the writer stops, SendWait and SendSync refuse, every time.
func TestStoppedSenderRefuses(t *testing.T) {
	for range 200 {
		s := NewSender(t.Context(), NewSession("c", testKey(t), nil, 0), func(context.Context, []byte) error { return nil }, SenderOptions{})
		s.Close()
		<-s.Done()
		if err := s.SendWait(t.Context(), "event", struct{}{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("SendWait after stop: %v", err)
		}
		if err := s.SendSync(t.Context(), "ready", struct{}{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("SendSync after stop: %v", err)
		}
	}
}

// SendSync returns once the frame is written, with the write's error.
func TestSendSyncWaitsForTheWrite(t *testing.T) {
	boom := errors.New("boom")
	written := make(chan struct{})
	s := NewSender(t.Context(), NewSession("c", testKey(t), nil, 0), func(context.Context, []byte) error { close(written); return boom }, SenderOptions{})
	err := s.SendSync(t.Context(), "ready", struct{}{})
	select {
	case <-written:
	default:
		t.Fatal("SendSync returned before the write")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("SendSync: %v, want the write's error", err)
	}
}

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A SendWait cancelled while it waits for its turn sends nothing, even when
// the turn and the cancel arrive together.
func TestCancelledSendWaitSendsNothing(t *testing.T) {
	for range 500 {
		var wrote atomic.Int32
		started, hold := make(chan struct{}, 1), make(chan struct{})
		s := NewSender(t.Context(), NewSession("c", testKey(t), nil, 0), func(context.Context, []byte) error {
			if wrote.Add(1) == 1 {
				started <- struct{}{}
				<-hold
			}
			return nil
		}, SenderOptions{})
		if err := s.SendWait(t.Context(), "output", struct{}{}); err != nil {
			t.Fatal(err)
		}
		<-started // the first bulk frame is being written and holds the turn
		ctx, cancel := context.WithCancel(t.Context())
		got := make(chan error, 1)
		go func() { got <- s.SendWait(ctx, "output", struct{}{}) }()
		cancel()
		close(hold) // the turn comes back as the cancel lands
		err := <-got
		// A marker written after it: a cancelled frame, had it been queued,
		// would be written before the marker.
		if serr := s.SendSync(t.Context(), "ready", struct{}{}); serr != nil {
			t.Fatal(serr)
		}
		want := int32(2) // the first frame and the marker
		if err == nil {
			want = 3 // it was queued before the cancel, fairly: written too
		}
		if n := wrote.Load(); n != want {
			t.Fatalf("SendWait returned %v but %d frames were written, want %d", err, n, want)
		}
		s.Close()
		<-s.Done()
	}
}

// A SendFor frame whose context ends while it waits behind a stuck write is
// dropped unsealed: only the frames still wanted are written.
func TestSendForDropsAFrameNobodyWants(t *testing.T) {
	var types []string
	var mu sync.Mutex
	started, hold := make(chan struct{}, 1), make(chan struct{})
	key := testKey(t)
	rx := NewSession("c", nil, []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, 0)
	s := NewSender(t.Context(), NewSession("c", key, nil, 0), func(_ context.Context, b []byte) error {
		f, err := rx.Open(b)
		if err != nil {
			return err
		}
		mu.Lock()
		types = append(types, f.Type)
		n := len(types)
		mu.Unlock()
		if n == 1 {
			started <- struct{}{}
			<-hold
		}
		return nil
	}, SenderOptions{})
	if err := s.Send("first", struct{}{}); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	if err := s.SendFor(ctx, "run", struct{}{}); err != nil {
		t.Fatal(err)
	}
	cancel() // the caller gives up while the run waits
	close(hold)
	if err := s.SendSync(t.Context(), "last", struct{}{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// Sequence numbers stay whole: the receiver opened every frame in order.
	if strings.Join(types, ",") != "first,last" {
		t.Fatalf("written: %v", types)
	}
}

// A bulk frame queued for an attachment that ended before it went is
// skipped, unsealed, and its slot goes to the next one.
func TestStaleBulkFrameIsSkipped(t *testing.T) {
	var types []string
	var mu sync.Mutex
	started, hold := make(chan struct{}, 1), make(chan struct{})
	key := testKey(t)
	rx := NewSession("c", nil, []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, 0)
	s := NewSender(t.Context(), NewSession("c", key, nil, 0), func(_ context.Context, b []byte) error {
		f, err := rx.Open(b)
		if err != nil {
			return err
		}
		mu.Lock()
		types = append(types, f.Type)
		n := len(types)
		mu.Unlock()
		if n == 1 {
			started <- struct{}{}
			<-hold
		}
		return nil
	}, SenderOptions{})
	if err := s.Send("first", struct{}{}); err != nil {
		t.Fatal(err)
	}
	<-started
	att, cancel := context.WithCancel(t.Context())
	if err := s.SendWaitFor(att, "stale", struct{}{}); err != nil {
		t.Fatal(err)
	}
	cancel() // the attachment ends while its chunk waits in the queue
	close(hold)
	ctx, done := context.WithTimeout(t.Context(), 10*time.Second)
	defer done()
	if err := s.SendWaitWritten(ctx, "next", struct{}{}); err != nil {
		t.Fatalf("the next bulk frame: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(types, ",") != "first,next" {
		t.Fatalf("written: %v", types)
	}
}

// A frame SendWait queued goes even if its caller cancels afterwards: input
// the hub accepted is not lost.
func TestQueuedSendWaitSurvivesCancel(t *testing.T) {
	var n atomic.Int32
	started, hold := make(chan struct{}, 1), make(chan struct{})
	s := NewSender(t.Context(), NewSession("c", testKey(t), nil, 0), func(context.Context, []byte) error {
		if n.Add(1) == 1 {
			started <- struct{}{}
			<-hold
		}
		return nil
	}, SenderOptions{})
	if err := s.Send("first", struct{}{}); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	if err := s.SendWait(ctx, "input", struct{}{}); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(hold)
	bctx, done := context.WithTimeout(t.Context(), 10*time.Second)
	defer done()
	if err := s.SendSync(bctx, "barrier", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("%d frames written, want 3: queued input was dropped", got)
	}
}
