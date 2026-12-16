// Package sensor is the sensor's side of the link: it connects out to a hub,
// proves who it is with its key, and runs what the hub signs, within its own
// limits.
package sensor

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	mrand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server/link"
	"github.com/jarrodb/ritesh/server/tool"
)

// Bounds on what a hub may ask of a sensor.
const (
	maxRuns         = 8 // runs at once, offline tools included
	maxEventsPerRun = 1024
	frameBytes      = 1 << 20
	backoffFloor    = time.Second
	backoffCeil     = 5 * time.Minute
)

// Options configure a sensor.
type Options struct {
	// Hub is the hub's origin: https://hub.example.
	Hub string
	// HubKeys are the hub's public keys; a frame signed by none is refused.
	HubKeys []ed25519.PublicKey
	// Key is this sensor's.
	Key ed25519.PrivateKey
	// Registry runs the commands the hub sends (tool.Registry.Invoke), its
	// hooks applying the host's limits; their schemas' hashes (Hashes) tell
	// the hub which it may send.
	Registry *tool.Registry
	// Prove, when set, finds what the sensor can do, as its host names
	// capabilities, and why it cannot do the rest: at start and about every
	// ProveEvery after, sooner while it finds nothing.
	Prove func(ctx context.Context) (caps []string, why map[string]string)
	// ProveEvery is about how often it proves again.
	ProveEvery time.Duration
	Version    string
	// Join is a tenant's join token: an unknown sensor joins its tenant as
	// Name (or a name from its key), at Location and Network, without an
	// approval. Ignored once the sensor is enrolled.
	Join              string
	Name              string
	Location, Network string
	// Out is for the person running it: enrollment codes, its name.
	Out io.Writer
	// HowToApprove, when set, says how to approve code for the sensor with
	// key (its fingerprint), after the code is printed: the host's words.
	HowToApprove func(code, key string) string
	Log          *slog.Logger
	// Programs are the interactive programs the hub may open sessions of,
	// by name. Sessions belong to the sensor: they run on across hub
	// connections, detached, and are attached again over the next one.
	Programs map[string]Starter
	// MaxSessions bounds the sessions at once; zero is 16.
	MaxSessions int
	// SessionIdle ends a session detached this long; zero is 24 hours.
	SessionIdle time.Duration

	// now is the clock, and endpoint the WebSocket URL to dial in place of
	// the one Hub names; tests replace them to record byte-exact frames.
	now      func() time.Time
	endpoint string
}

func (o Options) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// LoadKey reads the key at path, or makes one there (mode 0600) when there
// is none.
func LoadKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the operator names the key file
	if errors.Is(err, fs.ErrNotExist) {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		out := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(path, out, 0o600); err != nil {
			return nil, err
		}
		return k, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseKey(b)
}

// ParseKey parses a PEM PKCS #8 Ed25519 private key.
func ParseKey(b []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("not a PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("not an Ed25519 key")
	}
	return ek, nil
}

// Run connects to the hub and serves it until ctx ends, reconnecting with
// jittered backoff.
func Run(ctx context.Context, o Options) error {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if len(o.HubKeys) == 0 {
		return errors.New("sensor: no hub key to trust")
	}
	endpoint, err := sensorURL(o.Hub)
	if err != nil {
		return err
	}
	if o.endpoint != "" {
		endpoint = o.endpoint
	}
	pr := &proved{}
	pr.prove(ctx, o)
	go proveLoop(ctx, o, pr)
	_, _ = fmt.Fprintf(o.Out, "sensor %s, key %s\n", o.Version, link.Fingerprint(o.Key.Public().(ed25519.PublicKey)))

	var terms *sessions
	if len(o.Programs) > 0 {
		terms = newSessions(ctx, o)
	}
	wait := backoffFloor
	for ctx.Err() == nil {
		start := time.Now()
		err := session(ctx, o, endpoint, pr, terms)
		if ctx.Err() != nil {
			return nil
		}
		o.Log.Info("hub connection ended", "err", err)
		// The hub says why it refused a join: the person running it needs to know.
		if ce := (websocket.CloseError{}); errors.As(err, &ce) && strings.HasPrefix(ce.Reason, "join: ") {
			_, _ = fmt.Fprintf(o.Out, "the hub refused to let it join. %s\n", strings.TrimPrefix(ce.Reason, "join: "))
		}
		if time.Since(start) > backoffCeil {
			wait = backoffFloor // it had been up a while
		}
		if !sleep(ctx, wait) {
			return nil
		}
		wait = min(wait*2, backoffCeil)
	}
	return nil
}

// sleep waits about d, jittered, and says false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d/2 + mrand.N(d)) // #nosec G404 -- jitter
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// proved is what the sensor last proved: a snapshot, replaced whole, never
// changed after it is stored.
type proved struct {
	cur atomic.Pointer[proof]
}

type proof struct {
	caps []string
	why  map[string]string
}

func (p *proved) prove(ctx context.Context, o Options) {
	if o.Prove == nil {
		return
	}
	caps, why := o.Prove(ctx)
	p.cur.Store(&proof{caps: caps, why: why})
}

func (p *proved) get() ([]string, map[string]string) {
	if c := p.cur.Load(); c != nil {
		return c.caps, c.why
	}
	return nil, nil
}

func proveLoop(ctx context.Context, o Options, pr *proved) {
	every := o.ProveEvery
	if every <= 0 {
		every = time.Hour
	}
	retry := proveRetry
	for {
		var wait time.Duration
		caps, _ := pr.get()
		wait, retry = nextProof(every, retry, len(caps) > 0)
		if !sleep(ctx, wait) {
			return
		}
		pr.prove(ctx, o)
	}
}

// proveRetry is the first wait after a proof that found nothing, as when a
// fresh pod's network is not routed yet.
const proveRetry = 30 * time.Second

// nextProof is how long to wait for the next proof, and the retry after
// that: every once something is proved, otherwise retry, doubling up to
// every.
func nextProof(every, retry time.Duration, proved bool) (wait, next time.Duration) {
	if proved {
		return every, proveRetry
	}
	return min(retry, every), min(retry*2, every)
}

func sensorURL(hub string) (string, error) {
	u, err := url.Parse(hub)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("sensor: --hub %q is not a URL", hub)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("sensor: --hub %q: want https://", hub)
	}
	u.Path = "/sensor"
	return u.String(), nil
}

// conn is one connection to the hub. Its owner is the goroutine in session:
// it alone receives (sess.Open), reads the frames the reader hands it, and
// owns runs, so a run's goroutine reaches them through post. The writer (tx)
// owns sess's sending side and the WebSocket's writes.
type conn struct {
	o    Options
	pr   *proved
	ws   *websocket.Conn
	sess *link.Session
	tx   *link.Sender

	runs    map[uint64]context.CancelFunc // the owner's
	sent    []string                      // the capabilities the hub last heard
	sentWhy map[string]string             // and why the others failed
	// watching: watchCaps runs, from the first ready. Once it does, it owns
	// sent and sentWhy.
	watching bool
	terms    *sessions // nil without programs
	termsOn  bool      // the hub speaks session/1: set by the owner

	// reqs carries work for the owner; ended is closed when it has ended.
	reqs  chan func()
	ended chan struct{}
}

// send queues a frame without waiting: for goroutines that must not wait on
// the network.
func (c *conn) send(typ string, body any) error { return c.tx.Send(typ, body) }

// sendWait queues a bulk frame, waiting for the one before it to be written,
// until ctx ends: for a command's events and a program's output, which a slow
// uplink holds back.
func (c *conn) sendWait(ctx context.Context, typ string, body any) error {
	return c.tx.SendWait(ctx, typ, body)
}

// post has the owner run fn, without waiting for it.
func (c *conn) post(fn func()) {
	select {
	case c.reqs <- fn:
	case <-c.ended:
	}
}

// reader is the connection's only reader. The owner hears of the error it
// ends on from errs, once frames is closed.
func (c *conn) reader(ctx context.Context, frames chan<- []byte, errs chan<- error) {
	defer close(frames)
	for {
		_, data, err := c.ws.Read(ctx)
		if err != nil {
			errs <- err
			return
		}
		select {
		case frames <- data:
		case <-ctx.Done():
			errs <- ctx.Err()
			return
		}
	}
}

// session runs one connection: challenge, hello, then the hub's frames.
func session(ctx context.Context, o Options, endpoint string, pr *proved, terms *sessions) error {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dctx, endpoint, nil)
	cancel()
	if err != nil {
		return err
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(frameBytes)

	_, data, err := ws.Read(ctx)
	if err != nil {
		return err
	}
	var ch link.Challenge
	if err := json.Unmarshal(data, &ch); err != nil || ch.Type != "challenge" || ch.Conn == "" || ch.Nonce == "" {
		return errors.New("not a challenge")
	}
	sctx, stop := context.WithCancelCause(ctx)
	c := &conn{o: o, pr: pr, ws: ws, sess: link.NewSession(ch.Conn, o.Key, o.HubKeys, 0), runs: map[uint64]context.CancelFunc{}, terms: terms,
		reqs: make(chan func()), ended: make(chan struct{})}
	c.tx = link.NewSender(sctx, c.sess, func(wctx context.Context, b []byte) error { return ws.Write(wctx, websocket.MessageText, b) },
		link.SenderOptions{OnFail: func(err error) { stop(err) }})
	caps, why := pr.get()
	c.sent, c.sentWhy = caps, why
	hello := link.Hello{Nonce: ch.Nonce, Origin: strings.TrimSuffix(o.Hub, "/"), Key: link.EncodeKey(o.Key.Public().(ed25519.PublicKey)),
		Version: o.Version, Tools: Hashes(o.Registry), Caps: caps, Why: why,
		Join: o.Join, Name: o.Name, Location: o.Location, Network: o.Network}
	if terms != nil {
		hello.Features, hello.Programs = []string{link.FeatureSession}, terms.names()
		defer terms.disconnected(c)
	}
	frames, readErr := make(chan []byte), make(chan error, 1)
	go c.reader(sctx, frames, readErr)
	// The goroutines are gone when session returns: stopped first, then
	// waited for.
	defer func() {
		<-c.tx.Done()
		for range frames {
		}
	}()
	defer stop(nil)
	defer func() {
		close(c.ended)
		c.cancelAll()
	}()
	if err := c.send(link.TypeHello, hello); err != nil {
		return err
	}

	for {
		select {
		case data, ok := <-frames:
			if !ok {
				return c.endErr(sctx, <-readErr)
			}
			// Open reads only the receiving side of sess, and only this
			// goroutine receives: the writer sealing does not hold the keys back.
			f, err := c.sess.Open(data)
			if err != nil {
				return err // not the hub, or not in order: drop the connection
			}
			if err := c.frame(sctx, f); err != nil {
				return err
			}
		case fn := <-c.reqs:
			fn()
		case <-sctx.Done():
			return c.endErr(sctx, nil)
		}
	}
}

// endErr is why the connection ended: what the hub said, else what the
// writer failed on, else err.
func (c *conn) endErr(ctx context.Context, err error) error {
	if ce := (websocket.CloseError{}); errors.As(err, &ce) {
		return err
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

func (c *conn) frame(ctx context.Context, f link.Frame) error {
	switch f.Type {
	case link.TypeEnroll:
		e, err := link.Decode[link.Enroll](f)
		if err != nil {
			return err
		}
		fp := link.Fingerprint(c.o.Key.Public().(ed25519.PublicKey))
		_, _ = fmt.Fprintf(c.o.Out, "not enrolled yet. code %s, expires %s\n", e.Code, time.Unix(e.Expires, 0).UTC().Format("15:04Z"))
		if c.o.HowToApprove != nil {
			_, _ = io.WriteString(c.o.Out, c.o.HowToApprove(e.Code, fp))
		} else {
			_, _ = fmt.Fprintf(c.o.Out, "approve code %s at the hub. key %s\n", e.Code, fp)
		}
	case link.TypeReady:
		r, err := link.Decode[link.Ready](f)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(c.o.Out, "enrolled as %s at %s\n", r.Name, c.o.Hub)
		if !c.watching { // a pending sensor that speaks first is dropped
			c.watching = true
			go c.watchCaps(ctx)
		}
		if c.terms != nil && !c.termsOn && slices.Contains(r.Features, link.FeatureSession) {
			c.termsOn = true
			c.terms.connected(c)
		}
	case link.TypeRun:
		r, err := link.Decode[link.Run](f)
		if err != nil {
			return err
		}
		c.start(ctx, r)
	case link.TypeCancel:
		x, err := link.Decode[link.Cancel](f)
		if err != nil {
			return err
		}
		if cancel, ok := c.runs[x.ID]; ok {
			cancel()
		}
	default:
		if c.termsOn {
			return c.terms.frame(ctx, c, f)
		}
		return fmt.Errorf("unexpected %s", f.Type)
	}
	return nil
}

// start runs r unless it expired or the sensor is at its limit.
func (c *conn) start(ctx context.Context, r link.Run) {
	refuse := func(msg string) {
		_ = c.send(link.TypeResult, link.Result{ID: r.ID, Status: string(tool.StatusRefused), Message: msg})
	}
	if c.o.clock().Unix() > r.Expires {
		refuse("the request expired before it arrived")
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	_, dup := c.runs[r.ID]
	busy := len(c.runs) >= maxRuns
	if !dup && !busy {
		c.runs[r.ID] = cancel
	}
	switch {
	case dup:
		cancel()
		return
	case busy:
		cancel()
		refuse("busy: too many runs at once")
		return
	}
	go func() {
		defer cancel()
		n := 0
		reply, err := Execute(rctx, c.o.Registry, tool.Call{Principal: r.Caller, Adapter: "sensor", Tool: r.Tool}, r.Input, func(ev json.RawMessage) {
			if n++; n <= maxEventsPerRun {
				_ = c.sendWait(ctx, link.TypeEvent, link.Event{ID: r.ID, Event: ev})
			}
		})
		res := link.Result{ID: r.ID, Status: string(reply.Status), Out: reply.Out, Message: reply.Message}
		if err != nil {
			res = link.Result{ID: r.ID, Status: string(tool.StatusFailed), Message: err.Error()}
			if !tool.IsFail(err) {
				res = link.Result{ID: r.ID, Status: string(tool.StatusInternal)}
			}
		}
		// The run counts against the limit until its result is queued: the
		// hub cannot have it, and send the next, before that.
		_ = c.sendWait(ctx, link.TypeResult, res)
		c.post(func() { delete(c.runs, r.ID) })
	}()
}

func (c *conn) cancelAll() {
	for _, cancel := range c.runs {
		cancel()
	}
}

// watchCaps tells the hub when what the sensor proved changes.
func (c *conn) watchCaps(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		caps, why := c.pr.get()
		if slices.Equal(caps, c.sent) && maps.Equal(why, c.sentWhy) {
			continue
		}
		if c.send(link.TypeCaps, link.Caps{Caps: caps, Why: why}) == nil {
			c.sent, c.sentWhy = caps, why
		}
	}
}
