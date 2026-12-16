package link

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Errors from a Sender.
var (
	// ErrStalled is a Send that found the queue full: the peer is not
	// reading. The Sender stops, and the connection should close.
	ErrStalled = errors.New("link: writer queue full")
	// ErrClosed is a Send to a Sender that has stopped.
	ErrClosed = errors.New("link: sender closed")
)

// Sender is the sending side of one connection. One goroutine owns the
// Session's Seal and the transport's write: frames are sealed and written in
// the order they were queued, so their sequence numbers follow the queue, and
// no caller holds a lock across a write.
//
// Send never blocks, for goroutines that must not wait on the network: a full
// queue stops the Sender. SendWait is for goroutines that may wait, such as a
// program's output or a command's events: it holds back while a bulk frame is
// queued or being written, so a frame queued with Send waits behind at most
// the one frame in flight.
type Sender struct {
	sess    *Session
	write   func(ctx context.Context, frame []byte) error
	timeout time.Duration
	onFail  func(error)

	queue  chan outbound
	bulk   chan struct{} // the one token for a queued or writing bulk frame
	done   chan struct{} // closed when the writer returned
	cancel context.CancelCauseFunc
	err    error // why it stopped; set before done is closed
}

type outbound struct {
	typ  string
	body json.RawMessage
	bulk bool
	sent chan error      // SendSync's: the write's outcome
	ctx  context.Context // SendFor's: skipped, unsealed, once it ends
}

// SenderOptions tune a Sender; the zero value is fine.
type SenderOptions struct {
	// Queue is how many frames Send may queue before the link counts as
	// stalled; zero is 512.
	Queue int
	// WriteTimeout bounds one write; zero is 10 seconds.
	WriteTimeout time.Duration
	// OnFail, when set, is called once, from the writer's goroutine, when the
	// Sender stops on a failed write or a stall, but not when ctx ends or
	// Close is called.
	OnFail func(error)
}

// NewSender starts the writer of sess's sending side: write puts one sealed
// frame on the transport. It stops when ctx ends, Close is called, a write
// fails, or Send finds the queue full.
func NewSender(ctx context.Context, sess *Session, write func(ctx context.Context, frame []byte) error, o SenderOptions) *Sender {
	if o.Queue <= 0 {
		o.Queue = 512
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithCancelCause(ctx)
	s := &Sender{sess: sess, write: write, timeout: o.WriteTimeout, onFail: o.OnFail,
		queue: make(chan outbound, o.Queue), bulk: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel}
	s.bulk <- struct{}{}
	go s.run(ctx)
	return s
}

func (s *Sender) run(ctx context.Context) {
	defer close(s.done)
	var failed error
	for failed == nil {
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); errors.Is(cause, ErrStalled) {
				failed = cause
			} else {
				s.err = ErrClosed
				return
			}
		case o := <-s.queue:
			if o.ctx != nil && o.ctx.Err() != nil {
				// Its caller gave up before it went: never sealed, and its
				// slot is free for the next.
				if o.bulk {
					s.bulk <- struct{}{}
				}
				if o.sent != nil {
					o.sent <- o.ctx.Err()
				}
				continue
			}
			b, err := s.sess.sealRaw(o.typ, o.body)
			if err == nil {
				wctx, cancel := context.WithTimeout(ctx, s.timeout)
				err = s.write(wctx, b)
				cancel()
			}
			if o.sent != nil {
				o.sent <- err
			}
			if err != nil {
				failed = err
				if ctx.Err() != nil { // a write cut short by the context
					if cause := context.Cause(ctx); errors.Is(cause, ErrStalled) {
						failed = cause
					} else {
						s.err = ErrClosed
						return
					}
				}
			} else if o.bulk {
				s.bulk <- struct{}{}
			}
		}
	}
	s.err = failed
	if s.onFail != nil {
		s.onFail(failed)
	}
}

// Done is closed when the writer has stopped; Err says why.
func (s *Sender) Done() <-chan struct{} { return s.done }

// Err is why the Sender stopped (ErrClosed after Close or its context),
// valid once Done is closed.
func (s *Sender) Err() error { return s.err }

// Close stops the Sender; frames still queued are dropped.
func (s *Sender) Close() { s.cancel(context.Canceled) }

// Send queues a frame and returns at once. A full queue is ErrStalled, and
// stops the Sender.
func (s *Sender) Send(typ string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	select {
	case <-s.done:
		return ErrClosed
	default:
	}
	select {
	case s.queue <- outbound{typ: typ, body: b}:
		return nil
	default:
		s.cancel(ErrStalled)
		return ErrStalled
	}
}

// SendFor is Send for a frame that matters only while ctx lasts: if ctx
// ends before the frame is written, it is dropped without being sealed.
func (s *Sender) SendFor(ctx context.Context, typ string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if s.stopped() {
		return ErrClosed
	}
	select {
	case s.queue <- outbound{typ: typ, body: b, ctx: ctx}:
		return nil
	default:
		s.cancel(ErrStalled)
		return ErrStalled
	}
}

// SendWait queues a bulk frame, waiting while another bulk frame is queued
// or being written, until ctx ends or the Sender stops. Once queued, the
// frame goes, whatever ctx does.
func (s *Sender) SendWait(ctx context.Context, typ string, body any) error {
	return s.sendBulk(ctx, nil, typ, body)
}

// sendBulk queues a bulk frame, waiting for its turn until ctx ends; keep,
// when set, also drops the frame unsent if it ends while queued.
func (s *Sender) sendBulk(ctx, keep context.Context, typ string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	// A stopped writer is checked first each time: select picks among ready
	// cases at random, and after a stop the token and the queue can both be.
	if s.stopped() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.bulk:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.stopped() {
		return ErrClosed
	}
	// Cancelled while waiting for the token: give it back, send nothing.
	if err := ctx.Err(); err != nil {
		s.bulk <- struct{}{}
		return err
	}
	select {
	case s.queue <- outbound{typ: typ, body: b, bulk: true, ctx: keep}:
		return nil
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		s.bulk <- struct{}{}
		return ctx.Err()
	}
}

// SendWaitFor is SendWait for a frame that matters only while ctx lasts,
// such as a terminal's output for one attachment: if ctx ends while the
// frame is queued, the writer drops it unsealed and frees its slot.
func (s *Sender) SendWaitFor(ctx context.Context, typ string, body any) error {
	return s.sendBulk(ctx, ctx, typ, body)
}

// SendWaitWritten is SendWaitFor that waits for the frame's write. It
// returns the write's error; or ctx.Err() if ctx ended first, and then the
// frame is dropped unsent if the writer had not taken it yet, and may still
// be written if it had.
func (s *Sender) SendWaitWritten(ctx context.Context, typ string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if s.stopped() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.bulk:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.stopped() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		s.bulk <- struct{}{}
		return err
	}
	sent := make(chan error, 1)
	select {
	case s.queue <- outbound{typ: typ, body: b, bulk: true, ctx: ctx, sent: sent}:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		s.bulk <- struct{}{}
		return ctx.Err()
	}
	select {
	case err := <-sent:
		return err
	case <-s.done:
		select {
		case err := <-sent:
			return err
		default:
			return ErrClosed
		}
	case <-ctx.Done():
		// Left for the writer, which drops it unsent and frees its slot.
		return ctx.Err()
	}
}

// SendSync queues a frame and waits until it is written: for a frame whose
// delivery decides what happens next.
func (s *Sender) SendSync(ctx context.Context, typ string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if s.stopped() {
		return ErrClosed
	}
	sent := make(chan error, 1)
	select {
	case s.queue <- outbound{typ: typ, body: b, sent: sent}:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-sent:
		return err
	case <-s.done:
		select {
		case err := <-sent:
			return err
		default:
			return ErrClosed
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Sender) stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}
