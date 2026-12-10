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
	"sync"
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

// proved is what the sensor last proved.
type proved struct {
	mu   sync.Mutex
	caps []string
	why  map[string]string
}

func (p *proved) prove(ctx context.Context, o Options) {
	if o.Prove == nil {
		return
	}
	caps, why := o.Prove(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.caps, p.why = caps, why
}

func (p *proved) get() ([]string, map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.caps, p.why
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

// conn is one connection to the hub.
type conn struct {
	o        Options
	pr       *proved
	ws       *websocket.Conn
	mu       sync.Mutex // guards sess's sending side and runs
	sess     *link.Session
	runs     map[uint64]context.CancelFunc
	sent     []string          // the capabilities the hub last heard
	sentWhy  map[string]string // and why the others failed
	watching bool              // watchCaps runs, from the first ready
	terms    *sessions         // nil without programs
	termsOn  bool              // the hub speaks session/1: set by the reader
}

func (c *conn) send(ctx context.Context, typ string, body any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := c.sess.Seal(typ, body)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, b)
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
	c := &conn{o: o, pr: pr, ws: ws, sess: link.NewSession(ch.Conn, o.Key, o.HubKeys, 0), runs: map[uint64]context.CancelFunc{}, terms: terms}
	caps, why := pr.get()
	c.sent, c.sentWhy = caps, why
	hello := link.Hello{Nonce: ch.Nonce, Origin: strings.TrimSuffix(o.Hub, "/"), Key: link.EncodeKey(o.Key.Public().(ed25519.PublicKey)),
		Version: o.Version, Tools: Hashes(o.Registry), Caps: caps, Why: why,
		Join: o.Join, Name: o.Name, Location: o.Location, Network: o.Network}
	if terms != nil {
		hello.Features, hello.Programs = []string{link.FeatureSession}, terms.names()
		defer terms.disconnected(c)
	}
	if err := c.send(ctx, link.TypeHello, hello); err != nil {
		return err
	}

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	defer c.cancelAll()
	for {
		_, data, err := ws.Read(sctx)
		if err != nil {
			return err
		}
		// Open reads only the receiving side of sess, and only this
		// goroutine receives: a send under way does not hold the keys back.
		f, err := c.sess.Open(data)
		if err != nil {
			return err // not the hub, or not in order: drop the connection
		}
		if err := c.frame(sctx, f); err != nil {
			return err
		}
	}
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
			c.terms.connected(ctx, c)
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
		c.mu.Lock()
		if cancel, ok := c.runs[x.ID]; ok {
			cancel()
		}
		c.mu.Unlock()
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
		_ = c.send(ctx, link.TypeResult, link.Result{ID: r.ID, Status: string(tool.StatusRefused), Message: msg})
	}
	if time.Now().Unix() > r.Expires {
		refuse("the request expired before it arrived")
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	_, dup := c.runs[r.ID]
	busy := len(c.runs) >= maxRuns
	if !dup && !busy {
		c.runs[r.ID] = cancel
	}
	c.mu.Unlock()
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
		defer func() {
			c.mu.Lock()
			delete(c.runs, r.ID)
			c.mu.Unlock()
			cancel()
		}()
		n := 0
		reply, err := Execute(rctx, c.o.Registry, tool.Call{Principal: r.Caller, Adapter: "sensor", Tool: r.Tool}, r.Input, func(ev json.RawMessage) {
			if n++; n <= maxEventsPerRun {
				_ = c.send(ctx, link.TypeEvent, link.Event{ID: r.ID, Event: ev})
			}
		})
		res := link.Result{ID: r.ID, Status: string(reply.Status), Out: reply.Out, Message: reply.Message}
		if err != nil {
			res = link.Result{ID: r.ID, Status: string(tool.StatusFailed), Message: err.Error()}
			if !tool.IsFail(err) {
				res = link.Result{ID: r.ID, Status: string(tool.StatusInternal)}
			}
		}
		_ = c.send(ctx, link.TypeResult, res)
	}()
}

func (c *conn) cancelAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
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
		if c.send(ctx, link.TypeCaps, link.Caps{Caps: caps, Why: why}) == nil {
			c.sent, c.sentWhy = caps, why
		}
	}
}
