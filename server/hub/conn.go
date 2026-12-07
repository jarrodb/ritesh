package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server/link"
	"github.com/jarrodb/ritesh/server/tool"
)

// sensor is one connection, from its challenge to its close.
type sensor struct {
	h    *Hub
	ws   *websocket.Conn
	conn string
	fp   string
	key  ed25519.PublicKey

	// admit receives the entry when an operator approves this key's code.
	admit chan Enrolled

	// Set once admitted, then read only.
	name     string
	location string
	network  string
	tenant   string
	tools    map[string]string
	version  string
	// sessionsOn: the sensor listed session/1, and runs programs.
	sessionsOn bool
	programs   []string

	mu     sync.Mutex // guards sess's sending side, caps, why, runs, nextID
	sess   *link.Session
	caps   []string
	why    map[string]string
	runs   map[uint64]*pending
	nextID uint64
	// terms are the sensor's sessions, by id; nextAtt numbers attachments.
	terms   map[string]*hubSession
	nextAtt uint64

	closeOnce sync.Once
	gone      chan struct{}

	// frames carries what the one reader read; closed when reading ends.
	frames chan []byte
}

// reader is the connection's only reader: Read is not safe to call from
// two goroutines.
func (s *sensor) reader(ctx context.Context) {
	defer close(s.frames)
	for {
		_, data, err := s.ws.Read(ctx)
		if err != nil {
			return
		}
		select {
		case s.frames <- data:
		case <-s.gone:
			return
		}
	}
}

// pending is a run waiting on its sensor.
type pending struct {
	events chan json.RawMessage
	result chan link.Result
	count  int
}

// close ends the connection without waiting for the peer: it runs on the
// hub's state goroutine, which a slow peer must never hold up.
func (s *sensor) close(why string) {
	s.closeOnce.Do(func() {
		close(s.gone)
		go func() { _ = s.ws.Close(websocket.StatusPolicyViolation, why) }()
	})
}

// closeWait is close that sends the close frame before returning: off the
// hub's state goroutine only.
func (s *sensor) closeWait(why string) {
	s.closeOnce.Do(func() {
		close(s.gone)
		_ = s.ws.Close(websocket.StatusPolicyViolation, why)
	})
}

func (s *sensor) listing() Sensor {
	s.mu.Lock()
	defer s.mu.Unlock()
	caps := s.caps
	if caps == nil {
		caps = []string{}
	}
	return Sensor{Name: s.name, Tenant: s.tenant, Location: s.location, Network: s.network, Public: s.tenant == Public,
		Capabilities: caps, Why: s.why, Commands: s.tools, Programs: s.programs, Version: s.version, Online: true, Proved: true}
}

// send signs and writes one frame.
func (s *sensor) send(ctx context.Context, typ string, body any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendLocked(ctx, typ, body)
}

func (s *sensor) sendLocked(ctx context.Context, typ string, body any) error {
	b, err := s.sess.Seal(typ, body)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.ws.Write(wctx, websocket.MessageText, b)
}

// ServeHTTP takes a sensor's WebSocket at /sensor.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	full := false
	h.do(r.Context(), func(st *state) {
		if st.pending >= maxPending {
			full = true
			return
		}
		st.pending++
	})
	if full {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	held := true
	release := func() {
		if held {
			held = false
			h.do(context.Background(), func(st *state) { st.pending-- })
		}
	}
	defer release()

	// Sensors are not browsers: no Origin to check, and none accepted.
	if r.Header.Get("Origin") != "" {
		http.Error(w, "not for browsers", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(preAuthBytes)
	s := &sensor{h: h, ws: ws, conn: link.Nonce(16), admit: make(chan Enrolled, 1), runs: map[uint64]*pending{}, terms: map[string]*hubSession{},
		gone: make(chan struct{}), frames: make(chan []byte)}
	defer s.close("done")
	ctx := r.Context()
	// Pings from the start: Cloudflare closes a WebSocket idle for 100 s,
	// and a sensor waiting for approval sends nothing.
	go h.ping(ctx, s)

	e, err := h.handshake(ctx, s)
	if err != nil {
		h.o.Log.Info("sensor refused", "fingerprint", s.fp, "err", err)
		// A refused join says why, and waits for the close to go out: the
		// sensor prints it.
		if je := (joinError{}); errors.As(err, &je) {
			s.closeWait(je.reason())
		}
		return
	}
	release()
	ws.SetReadLimit(frameBytes)
	if !h.goLive(ctx, s, e) {
		return
	}
	defer h.goAway(s)
	h.read(ctx, s)
}

// handshake: challenge, a hello signed by the key it names, then that key's
// entry: at once, by its join token, or after an operator approves its code.
func (h *Hub) handshake(ctx context.Context, s *sensor) (Enrolled, error) {
	nonce := link.Nonce(32)
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	ch, _ := json.Marshal(link.Challenge{Type: "challenge", Conn: s.conn, Nonce: nonce, Origin: h.o.Origin})
	if err := s.ws.Write(hctx, websocket.MessageText, ch); err != nil {
		return Enrolled{}, err
	}
	go s.reader(ctx)
	var data []byte
	select {
	case d, ok := <-s.frames:
		if !ok {
			return Enrolled{}, errors.New("closed before its hello")
		}
		data = d
	case <-hctx.Done():
		return Enrolled{}, errors.New("no hello in time")
	}
	hello, key, err := verifyHello(data, s.conn, nonce, h.o.Origin)
	if err != nil {
		return Enrolled{}, err
	}
	s.key, s.fp = key, link.Fingerprint(key)
	s.sess = link.NewSession(s.conn, h.o.Key, []ed25519.PublicKey{key}, 1)
	s.tools, s.caps, s.why, s.version = hello.Tools, hello.Caps, hello.Why, hello.Version
	s.sessionsOn = slices.Contains(hello.Features, link.FeatureSession) && len(hello.Programs) > 0
	if s.sessionsOn {
		s.programs = hello.Programs
	}

	var known Enrolled
	var ok bool
	var code string
	var expires time.Time
	joining := hello.Join != ""
	if !h.do(ctx, func(st *state) {
		if known, ok = st.enrolled(s.fp); ok || joining {
			return
		}
		code = newCode(st.codes)
		expires = h.now().Add(codeTTL)
		st.codes[code] = &waiting{fp: s.fp, conn: s, expires: expires}
	}) {
		return Enrolled{}, errors.New("hub stopped")
	}
	if ok {
		return known, nil
	}
	if joining {
		return h.join(ctx, s.fp, hello)
	}
	admitted := false
	defer func() {
		if !admitted {
			h.do(context.Background(), func(st *state) {
				if w := st.codes[code]; w != nil && w.conn == s {
					delete(st.codes, code)
				}
			})
		}
	}()
	h.o.Log.Info("sensor waiting for approval", "code", code, "fingerprint", s.fp)
	if err := s.send(ctx, link.TypeEnroll, link.Enroll{Code: code, Expires: expires.Unix()}); err != nil {
		return Enrolled{}, err
	}
	// Waiting, the sensor sends nothing; the reader notices it going away.
	select {
	case e := <-s.admit:
		admitted = true
		return e, nil
	case _, ok := <-s.frames:
		if ok {
			return Enrolled{}, errors.New("spoke before it was admitted")
		}
		return Enrolled{}, errors.New("closed while waiting")
	case <-s.gone:
		return Enrolled{}, errors.New("closed")
	case <-ctx.Done():
		return Enrolled{}, ctx.Err()
	}
}

// verifyHello checks a hello is signed by the key it carries, for this
// connection, nonce, and origin, and is the first frame.
func verifyHello(data []byte, conn, nonce, origin string) (link.Hello, ed25519.PublicKey, error) {
	// The key is read before the signature is checked, then must have made it.
	f, err := link.Unverified(data)
	if err != nil {
		return link.Hello{}, nil, err
	}
	hello, err := link.Decode[link.Hello](f)
	if err != nil {
		return link.Hello{}, nil, err
	}
	key, err := link.DecodeKey(hello.Key)
	if err != nil {
		return link.Hello{}, nil, err
	}
	f, err = link.Verify(data, []ed25519.PublicKey{key})
	if err != nil {
		return link.Hello{}, nil, err
	}
	hello, err = link.Decode[link.Hello](f)
	switch {
	case err != nil:
		return link.Hello{}, nil, err
	case f.Type != link.TypeHello || f.Seq != 1 || f.Conn != conn:
		return link.Hello{}, nil, errors.New("not a hello for this connection")
	case hello.Nonce != nonce:
		return link.Hello{}, nil, errors.New("hello for another challenge")
	case hello.Origin != origin:
		return link.Hello{}, nil, fmt.Errorf("hello for another hub: %q", hello.Origin)
	}
	return hello, key, nil
}

// goLive admits s under its entry's name, replacing an older connection of
// the same key.
func (h *Hub) goLive(ctx context.Context, s *sensor, e Enrolled) bool {
	s.name, s.location, s.network, s.tenant = e.Name, e.Location, e.Network, e.tenant()
	ready := link.Ready{Name: e.Name}
	if s.sessionsOn {
		ready.Features = []string{link.FeatureSession}
	}
	if err := s.send(ctx, link.TypeReady, ready); err != nil {
		return false
	}
	return h.do(ctx, func(st *state) {
		// One live connection per key, and per name.
		for name, old := range st.live {
			if name == e.Name || old.fp == s.fp {
				delete(st.live, name)
				old.close("replaced by a new connection")
			}
		}
		st.live[e.Name] = s
		h.announce(st, s.listing(), true)
		h.o.Log.Info("sensor online", "name", e.Name, "fingerprint", s.fp)
	})
}

func (h *Hub) goAway(s *sensor) {
	h.do(context.Background(), func(st *state) {
		if st.live[s.name] == s {
			delete(st.live, s.name)
			h.announce(st, s.listing(), false)
			h.o.Log.Info("sensor offline", "name", s.name)
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.runs {
		delete(s.runs, id)
		close(p.events)
	}
	s.endSessionsLocked()
}

func (h *Hub) ping(ctx context.Context, s *sensor) {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.gone:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, pingEvery)
			err := s.ws.Ping(pctx)
			cancel()
			if err != nil {
				s.close("no pong")
				return
			}
		}
	}
}

// read takes a live sensor's frames until it goes.
func (h *Hub) read(_ context.Context, s *sensor) {
	for data := range s.frames {
		if err := h.frame(s, data); err != nil {
			h.o.Log.Info("sensor dropped", "name", s.name, "err", err)
			s.close(err.Error())
			return
		}
	}
}

func (h *Hub) frame(s *sensor, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.sess.Open(data)
	if err != nil {
		return err
	}
	switch f.Type {
	case link.TypeEvent:
		ev, err := link.Decode[link.Event](f)
		if err != nil {
			return err
		}
		p, ok := s.runs[ev.ID]
		if !ok {
			return nil // a run the caller left
		}
		if p.count++; p.count > maxEventsPerRun {
			return errors.New("too many events")
		}
		select {
		case p.events <- ev.Event:
		default: // the caller is behind: drop progress, never block the reader
		}
	case link.TypeResult:
		res, err := link.Decode[link.Result](f)
		if err != nil {
			return err
		}
		p, ok := s.runs[res.ID]
		if !ok {
			return nil
		}
		delete(s.runs, res.ID)
		p.result <- res
	case link.TypeCaps:
		c, err := link.Decode[link.Caps](f)
		if err != nil {
			return err
		}
		s.caps, s.why = c.Caps, c.Why
	default:
		if s.sessionsOn {
			return s.sessionFrame(f)
		}
		return fmt.Errorf("unexpected %s", f.Type)
	}
	return nil
}

// Run carries one command to the sensor named, as tenant sees it, and waits
// for its result, streaming its events to emit. The host has admitted the
// caller (its limits).
func (h *Hub) Run(ctx context.Context, tenant, name string, c tool.Call, input json.RawMessage, emit func(json.RawMessage)) (Reply, error) {
	s := h.liveSensor(ctx, tenant, name)
	if s == nil {
		return Reply{}, fmt.Errorf("%s: %w (or offline)", name, ErrNoSensor)
	}
	if want, have := h.o.Commands[c.Tool], s.tools[c.Tool]; want == "" || want != have {
		return Reply{}, tool.Fail("%s: its %s differs from this server's; it needs an update", name, c.Tool)
	}
	p := &pending{events: make(chan json.RawMessage, 64), result: make(chan link.Result, 1)}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.runs[id] = p
	err := s.sendLocked(ctx, link.TypeRun, link.Run{ID: id, Tool: c.Tool, Input: input, Caller: c.Principal,
		Expires: h.now().Add(runExpiry).Unix()})
	s.mu.Unlock()
	if err != nil {
		h.forget(s, id)
		return Reply{}, tool.Fail("%s: went away", name)
	}
	for {
		select {
		case ev, ok := <-p.events:
			if !ok {
				return Reply{}, tool.Fail("%s: went away during the run", name)
			}
			emit(ev)
		case res := <-p.result:
			// Events sent before the result are queued ahead of it.
			for drained := false; !drained; {
				select {
				case ev := <-p.events:
					emit(ev)
				default:
					drained = true
				}
			}
			return Reply{Status: tool.Status(res.Status), Out: res.Out, Message: res.Message}, nil
		case <-ctx.Done():
			h.forget(s, id)
			_ = s.send(context.Background(), link.TypeCancel, link.Cancel{ID: id})
			return Reply{}, ctx.Err()
		}
	}
}

func (h *Hub) forget(s *sensor, id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, id)
}

// codeAlphabet has no 0, O, 1, I, or L.
const codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// newCode returns a code not in use: XXXX-XXXX, 31^8 of them.
func newCode(used map[string]*waiting) string {
	n := big.NewInt(int64(len(codeAlphabet)))
	for {
		var b strings.Builder
		for b.Len() < 9 {
			if b.Len() == 4 {
				b.WriteByte('-')
			}
			i, _ := rand.Int(rand.Reader, n)
			b.WriteByte(codeAlphabet[i.Int64()])
		}
		if _, taken := used[b.String()]; !taken {
			return b.String()
		}
	}
}
