package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server/link"
	sensorpkg "github.com/jarrodb/ritesh/server/sensor"
	"github.com/jarrodb/ritesh/server/tool"
)

// The test host: one command, echo, that a sensor runs at most limit times.
type echoIn struct {
	Text string `json:"text" arg:"1"`
	From string `json:"from,omitempty"`
}

type echoOut struct {
	Text string `json:"text"`
}

func echoRegistry(t *testing.T, limit int) *tool.Registry {
	t.Helper()
	r := tool.NewRegistry()
	var mu sync.Mutex
	runs := 0
	if limit > 0 {
		r.Hooks.Admit = func(context.Context, tool.Call) error {
			mu.Lock()
			defer mu.Unlock()
			if runs >= limit {
				return errors.New("limit reached")
			}
			runs++
			return nil
		}
	}
	tool.MustRegister(r, tool.Tool[echoIn, echoOut, tool.None]{
		Name: "echo", Summary: "says it back", Timeout: 5 * time.Second,
		Run: func(_ context.Context, _ tool.Call, in echoIn, _ func(tool.None)) (echoOut, error) {
			return echoOut{Text: in.Text}, nil
		},
	})
	return r
}

// lines is an io.Writer tests can wait on for a line.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
	ch  chan string
}

func newLines() *lines { return &lines{ch: make(chan string, 64)} }

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			l.buf.WriteString(line)
			return len(p), nil
		}
		l.ch <- strings.TrimSpace(line)
	}
}

// waitFor returns the first line containing s.
func (l *lines) waitFor(t *testing.T, s string) string {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case line := <-l.ch:
			if strings.Contains(line, s) {
				return line
			}
		case <-timeout:
			t.Fatalf("no line with %q", s)
		}
	}
}

type world struct {
	hub    *Hub
	url    string
	hubKey ed25519.PrivateKey
	list   string
	said   chan string
	hubReg *tool.Registry
	cancel context.CancelFunc
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, nil)
}

func newWorldWith(t *testing.T, st Store) *world {
	t.Helper()
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	log := slog.New(slog.DiscardHandler)
	w := &world{hubKey: hk, list: filepath.Join(t.TempDir(), "sensors.json"), said: make(chan string, 16)}
	w.hubReg = echoRegistry(t, 0)
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	self := func() Sensor {
		return Sensor{Name: "edge1", Tenant: Public, Public: true, Online: true, Capabilities: []string{}}
	}
	w.hub = New(Options{Key: hk, Origin: srv.URL, ListFile: w.list, Store: st, Reload: 20 * time.Millisecond, Quiet: time.Nanosecond, Self: self, Commands: hashes(w.hubReg), Log: log,
		Announce: func(s Sensor, online bool) {
			state := "offline"
			if online {
				state = "online"
			}
			w.said <- s.Name + " " + state
		}})
	srv.Config.Handler = w.hub
	w.url = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	t.Cleanup(cancel)
	go w.hub.Start(ctx)
	return w
}

// startSensor runs a sensor with a fresh key until the test ends.
func (w *world) startSensor(t *testing.T, key ed25519.PrivateKey) *lines {
	t.Helper()
	return w.startSensorWith(t, key, nil)
}

// startSensorWith is startSensor with its options changed by opt.
func (w *world) startSensorWith(t *testing.T, key ed25519.PrivateKey, opt func(*sensorOptions)) *lines {
	t.Helper()
	if key == nil {
		_, key, _ = ed25519.GenerateKey(rand.Reader)
	}
	// The sensor's own limit: one run, so a second is refused there.
	out := newLines()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	o := sensorOptions{Hub: w.url, HubKey: w.hubKey.Public().(ed25519.PublicKey), Key: key, Registry: echoRegistry(t, 1), Out: out}
	if opt != nil {
		opt(&o)
	}
	go runSensor(ctx, o)
	return out
}

// enroll starts a sensor, built with opt, and approves it as name in tenant.
func (w *world) enroll(t *testing.T, tenant, name string, opt func(*sensorOptions)) {
	t.Helper()
	out := w.startSensorWith(t, nil, opt)
	code := codeOf(t, out.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(t.Context(), tenant, code, name, "", "", "op"); err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "enrolled as "+name)
}

func (w *world) wantSaid(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-w.said:
		if got != want {
			t.Fatalf("announced %q, want %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("nothing announced, want %q", want)
	}
}

func codeOf(t *testing.T, line string) string {
	t.Helper()
	f := strings.Fields(line)
	for i, s := range f {
		if s == "code" && i+1 < len(f) {
			return strings.TrimSuffix(f[i+1], ",")
		}
	}
	t.Fatalf("no code in %q", line)
	return ""
}

func TestEnrollAndRun(t *testing.T) {
	w := newWorld(t)
	out := w.startSensor(t, nil)
	code := codeOf(t, out.waitFor(t, "not enrolled yet"))

	if _, err := w.hub.Approve(t.Context(), "public", code, "Bad Name", "", "", "operator"); err == nil {
		t.Fatal("approved a bad name")
	}
	if _, err := w.hub.Approve(t.Context(), "public", code, "edge1", "", "", "operator"); err == nil {
		t.Fatal("approved the hub's own name")
	}
	e, err := w.hub.Approve(t.Context(), "public", code, "edge2", "Austin, US", "AS64500 Test", "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.hub.Approve(t.Context(), "public", code, "edge2", "", "", "operator"); err == nil {
		t.Fatal("a code worked twice")
	}
	out.waitFor(t, "enrolled as edge2")
	w.wantSaid(t, "edge2 online")
	if s, ok := w.hub.Sensor(t.Context(), Public, "edge2"); !ok || s.Location != "Austin, US" || !s.Online {
		t.Fatalf("listing: %+v %v", s, ok)
	}
	if names := w.hub.Sensors(t.Context(), Public); len(names) != 2 || names[0].Name != "edge1" || names[1].Name != "edge2" {
		t.Fatalf("sensors: %+v", names)
	}

	// A run goes to edge2 and comes back; edge2's own limit refuses a second.
	if res, err := w.run(t, Public, "edge2"); err != nil || res.Status != tool.StatusOK || !strings.Contains(string(res.Out), `"hi"`) {
		t.Fatalf("first run: %+v %v", res, err)
	}
	if res, err := w.run(t, Public, "edge2"); err != nil || res.Status != tool.StatusRefused {
		t.Fatalf("second run: %+v", res)
	}

	// The entry goes into the list, as an operator commits it; then out of
	// it, which revokes the sensor even though it was approved here.
	writeList(t, w.list, e)
	w.hub.do(t.Context(), func(st *state) { delete(st.approved, e.Fingerprint) })
	writeList(t, w.list)
	w.wantSaid(t, "edge2 offline")
	if _, ok := w.hub.Sensor(t.Context(), Public, "edge2"); ok {
		t.Fatal("revoked sensor still listed")
	}
}

func writeList(t *testing.T, path string, es ...Enrolled) {
	t.Helper()
	b, _ := json.Marshal(List{Sensors: es})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// rawSensor speaks the protocol by hand, to send what a real one never would.
func rawSensor(t *testing.T, w *world) (*websocket.Conn, link.Challenge) {
	t.Helper()
	ws, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(w.url, "http")+"/sensor", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	_, data, err := ws.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ch link.Challenge
	if err := json.Unmarshal(data, &ch); err != nil {
		t.Fatal(err)
	}
	return ws, ch
}

func hello(t *testing.T, key ed25519.PrivateKey, conn, nonce, origin string) []byte {
	t.Helper()
	body, _ := json.Marshal(link.Hello{Nonce: nonce, Origin: origin, Key: link.EncodeKey(key.Public().(ed25519.PublicKey))})
	b, err := link.Sign(key, link.Frame{Conn: conn, Seq: 1, Type: link.TypeHello, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// closed waits for the hub to close ws.
func closed(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the hub kept the connection")
			}
			return
		}
	}
}

func TestHelloRefused(t *testing.T) {
	w := newWorld(t)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	tests := []struct {
		name string
		make func(ch link.Challenge) []byte
	}{
		{"another nonce", func(ch link.Challenge) []byte { return hello(t, key, ch.Conn, "x", w.url) }},
		{"another connection", func(ch link.Challenge) []byte { return hello(t, key, "x", ch.Nonce, w.url) }},
		{"another hub", func(ch link.Challenge) []byte { return hello(t, key, ch.Conn, ch.Nonce, "https://evil.example") }},
		{"signed by another key", func(ch link.Challenge) []byte {
			body, _ := json.Marshal(link.Hello{Nonce: ch.Nonce, Origin: w.url, Key: link.EncodeKey(key.Public().(ed25519.PublicKey))})
			b, _ := link.Sign(other, link.Frame{Conn: ch.Conn, Seq: 1, Type: link.TypeHello, Body: body})
			return b
		}},
		{"not signed", func(link.Challenge) []byte { return []byte(`{"t":"hello"}`) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, ch := rawSensor(t, w)
			if err := ws.Write(t.Context(), websocket.MessageText, tt.make(ch)); err != nil {
				t.Fatal(err)
			}
			closed(t, ws)
			if p := w.hub.Pending(t.Context()); len(p) != 0 {
				t.Fatalf("a code for a bad hello: %v", p)
			}
		})
	}
	t.Run("a browser", func(t *testing.T) {
		_, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(w.url, "http")+"/sensor",
			&websocket.DialOptions{HTTPHeader: map[string][]string{"Origin": {"https://evil.example"}}})
		if err == nil {
			t.Fatal("a browser connected")
		}
	})
	t.Run("an oversized hello", func(t *testing.T) {
		ws, _ := rawSensor(t, w)
		_ = ws.Write(t.Context(), websocket.MessageText, bytes.Repeat([]byte("x"), preAuthBytes+1))
		closed(t, ws)
	})
}

func TestFramesAfterHello(t *testing.T) {
	w := newWorld(t)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	fp := link.Fingerprint(key.Public().(ed25519.PublicKey))
	writeList(t, w.list, Enrolled{Name: "edge2", Fingerprint: fp})
	w.hub.do(t.Context(), func(st *state) { st.file[fp] = Enrolled{Name: "edge2", Fingerprint: fp} })

	admitted := func(t *testing.T) (*websocket.Conn, *link.Session) {
		t.Helper()
		ws, ch := rawSensor(t, w)
		if err := ws.Write(t.Context(), websocket.MessageText, hello(t, key, ch.Conn, ch.Nonce, w.url)); err != nil {
			t.Fatal(err)
		}
		sess := link.NewSession(ch.Conn, key, []ed25519.PublicKey{w.hubKey.Public().(ed25519.PublicKey)}, 0)
		_, data, err := ws.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if f, err := sess.Open(data); err != nil || f.Type != link.TypeReady {
			t.Fatalf("ready: %+v %v", f, err)
		}
		// The hub's session counts the hello as the sensor's first frame.
		_, _ = sess.Seal(link.TypeHello, nil)
		w.wantSaid(t, "edge2 online")
		return ws, sess
	}

	t.Run("a frame out of order", func(t *testing.T) {
		ws, sess := admitted(t)
		_, _ = sess.Seal(link.TypeCaps, link.Caps{})
		skipped, _ := sess.Seal(link.TypeCaps, link.Caps{})
		_ = ws.Write(t.Context(), websocket.MessageText, skipped)
		closed(t, ws)
		w.wantSaid(t, "edge2 offline")
	})
	t.Run("a frame replayed from another connection", func(t *testing.T) {
		ws1, sess1 := admitted(t)
		old, _ := sess1.Seal(link.TypeCaps, link.Caps{Caps: []string{"ipv6"}})
		_ = ws1.CloseNow()
		w.wantSaid(t, "edge2 offline")
		ws2, _ := admitted(t)
		_ = ws2.Write(t.Context(), websocket.MessageText, old)
		closed(t, ws2)
		w.wantSaid(t, "edge2 offline")
	})
	t.Run("a result for a run it was not sent is ignored", func(t *testing.T) {
		ws, sess := admitted(t)
		b, _ := sess.Seal(link.TypeResult, link.Result{ID: 99, Status: "ok"})
		_ = ws.Write(t.Context(), websocket.MessageText, b)
		caps, _ := sess.Seal(link.TypeCaps, link.Caps{Caps: []string{"ipv4"}})
		_ = ws.Write(t.Context(), websocket.MessageText, caps)
		eventually(t, func() bool {
			s, ok := w.hub.Sensor(t.Context(), Public, "edge2")
			return ok && len(s.Capabilities) == 1
		})
		_ = ws.CloseNow()
		w.wantSaid(t, "edge2 offline")
	})
}

// eventually polls cond until it holds, or fails after 10 s.
func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(10 * time.Second)
	for !cond() {
		select {
		case <-tick.C:
		case <-timeout:
			t.Fatal("condition never held")
		}
	}
}

func TestOfflineListedAndRefused(t *testing.T) {
	w := newWorld(t)
	writeList(t, w.list, Enrolled{Name: "edge3", Fingerprint: "SHA256:x", Location: "Chicago, US"})
	eventually(t, func() bool { _, ok := w.hub.Sensor(t.Context(), Public, "edge3"); return ok })
	s, _ := w.hub.Sensor(t.Context(), Public, "edge3")
	if s.Online || s.Location != "Chicago, US" {
		t.Fatalf("%+v", s)
	}
	if res, err := w.run(t, Public, "edge3"); !errors.Is(err, ErrNoSensor) {
		t.Fatalf("an offline sensor ran: %+v %v", res, err)
	}
}

func TestOneConnectionPerKey(t *testing.T) {
	w := newWorld(t)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	a := w.startSensor(t, key)
	b := w.startSensor(t, key)
	ca := codeOf(t, a.waitFor(t, "not enrolled yet"))
	cb := codeOf(t, b.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(t.Context(), "public", ca, "edge2", "", "", "operator"); err != nil {
		t.Fatal(err)
	}
	w.wantSaid(t, "edge2 online")
	if _, err := w.hub.Approve(t.Context(), "public", cb, "edge4", "", "", "operator"); err != nil {
		t.Fatal(err)
	}
	w.wantSaid(t, "edge4 online")
	eventually(t, func() bool {
		live := 0
		for _, s := range w.hub.Sensors(t.Context(), Public) {
			if s.Online && s.Name != "edge1" {
				live++
			}
		}
		return live == 1
	})
}

// memStore is the database, in memory.
type memStore struct {
	mu     sync.Mutex
	list   []Record
	tokens []JoinToken
}

func (m *memStore) PutJoinToken(_ context.Context, x JoinToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, x)
	return nil
}

func (m *memStore) JoinTokens(_ context.Context, tenant string) ([]JoinToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// In force only, as the Store rules: unexpired, with uses left.
	var out []JoinToken
	for _, x := range m.tokens {
		if x.Tenant == tenant && time.Now().Before(x.Expires) && x.Uses >= 0 { // -1 is spent
			out = append(out, x)
		}
	}
	return out, nil
}

func (m *memStore) DeleteJoinToken(_ context.Context, tenant, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, x := range m.tokens {
		if x.Tenant == tenant && x.ID == id {
			m.tokens = slices.Delete(m.tokens, i, i+1)
			return nil
		}
	}
	return ErrNotFound
}

func (m *memStore) SensorByKey(_ context.Context, fp string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.list {
		if o.Fingerprint == fp {
			return o, nil
		}
	}
	return Record{}, ErrNotFound
}

// Join is the Store rules, in memory.
func (m *memStore) Join(_ context.Context, id string, hash []byte, x Record) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.list {
		if o.Fingerprint == x.Fingerprint {
			return o, nil
		}
	}
	for i, t := range m.tokens {
		if t.ID != id {
			continue
		}
		if !bytes.Equal(t.SecretHash, hash) || !time.Now().Before(t.Expires) || t.Uses < 0 {
			return Record{}, ErrJoinRefused
		}
		for _, o := range m.list {
			if o.Name == x.Name || o.Fingerprint == x.Fingerprint {
				return Record{}, ErrTaken
			}
		}
		x.Tenant, x.By = t.Tenant, t.By+" (join "+id+")"
		m.list = append(m.list, x)
		m.tokens[i].Used++
		switch t.Uses {
		case 0:
		case 1:
			m.tokens[i].Uses = -1 // spent
		default:
			m.tokens[i].Uses--
		}
		return x, nil
	}
	return Record{}, ErrJoinRefused
}

func (m *memStore) Sensors(context.Context) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Record(nil), m.list...), nil
}

func (m *memStore) PutSensor(_ context.Context, x Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.list {
		if o.Name == x.Name || o.Fingerprint == x.Fingerprint {
			return ErrTaken
		}
	}
	m.list = append(m.list, x)
	return nil
}

func (m *memStore) DeleteSensor(_ context.Context, tenant, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, o := range m.list {
		if o.Tenant == tenant && o.Name == name {
			m.list = slices.Delete(m.list, i, i+1)
			return nil
		}
	}
	return ErrNotFound
}

// A tenant's sensor is its own: listed, run from, and removed only by it,
// and kept off the wall every terminal reads.
func TestTenantSensors(t *testing.T) {
	for _, st := range testStores(t) {
		t.Run(st.name, func(t *testing.T) { testTenantSensors(t, st.db) })
	}
}

func testTenantSensors(t *testing.T, db Store) {
	w := newWorldWith(t, db)
	ctx := t.Context()

	out := w.startSensor(t, nil)
	code := codeOf(t, out.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(ctx, "tj", code, "tims-box", "Austin, US", "", "tim"); err != nil {
		t.Fatal(err)
	}
	out.waitFor(t, "enrolled as tims-box")
	if l, _ := db.Sensors(ctx); len(l) != 1 || l[0].Tenant != "tj" || l[0].By != "tim" {
		t.Fatalf("database: %+v", l)
	}
	eventually(t, func() bool { s, ok := w.hub.Sensor(ctx, "tj", "tims-box"); return ok && s.Online && !s.Public })
	for _, tenant := range []string{"q", Public} {
		if _, ok := w.hub.Sensor(ctx, tenant, "tims-box"); ok {
			t.Errorf("%s sees tj's sensor", tenant)
		}
		for _, s := range w.hub.Sensors(ctx, tenant) {
			if s.Name == "tims-box" {
				t.Errorf("%s lists tj's sensor", tenant)
			}
		}
	}
	if res, err := w.run(t, "q", "tims-box"); !errors.Is(err, ErrNoSensor) {
		t.Fatalf("q ran from tj's sensor: %+v %v", res, err)
	}
	if res, err := w.run(t, "tj", "tims-box"); err != nil || res.Status != tool.StatusOK {
		t.Fatalf("tj's run: %+v %v", res, err)
	}

	// A public sensor is announced; tj's was not, so the wall's first line
	// is the public one's.
	pub := w.startSensor(t, nil)
	pcode := codeOf(t, pub.waitFor(t, "not enrolled yet"))
	if _, err := w.hub.Approve(ctx, "public", pcode, "tims-box", "", "", "operator"); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a taken name: %v", err)
	}
	if _, err := w.hub.Approve(ctx, "public", pcode, "office", "", "", "operator"); err != nil {
		t.Fatal(err)
	}
	w.wantSaid(t, "office online")

	if err := w.hub.Remove(ctx, "q", "tims-box"); !errors.Is(err, ErrNoSensor) {
		t.Fatalf("q removed tj's sensor: %v", err)
	}
	if err := w.hub.Remove(ctx, "tj", "tims-box"); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.hub.Sensor(ctx, "tj", "tims-box"); ok {
		t.Fatal("removed sensor still listed")
	}
	if l, _ := db.Sensors(ctx); len(l) != 1 || l[0].Name != "office" {
		t.Fatalf("database after removing: %+v", l)
	}
}

// Without a database, only public approvals are possible.
func TestTenantSensorsNeedTheDatabase(t *testing.T) {
	w := newWorld(t)
	if _, err := w.hub.Approve(t.Context(), "tj", "ABCD-EFGH", "x", "", "", "tim"); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("got %v", err)
	}
}

// With a key, a code whose sensor has another key enrolls nothing and stays
// waiting for the right approval.
func TestApproveKey(t *testing.T) {
	w := newWorldWith(t, &memStore{})
	out := w.startSensor(t, nil)
	line := out.waitFor(t, "not enrolled yet")
	code := codeOf(t, line)
	keyLine := out.waitFor(t, "key SHA256:")
	fp := keyLine[strings.Index(keyLine, "SHA256:"):]
	if _, err := w.hub.ApproveKey(t.Context(), "tj", code, "SHA256:someone-else", "tims-box", "", "", "tim"); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("another key: %v", err)
	}
	e, err := w.hub.ApproveKey(t.Context(), "tj", code, strings.TrimPrefix(fp, "SHA256:"), "tims-box", "", "", "tim")
	if err != nil || e.Fingerprint != fp {
		t.Fatalf("the right key: %+v %v", e, err)
	}
	out.waitFor(t, "enrolled as tims-box")
}

// A sensor with a tenant's join token joins it without an approval; a
// token used up, revoked, or wrong lets nothing in, and says so.
func TestJoin(t *testing.T) {
	for _, st := range testStores(t) {
		t.Run(st.name, func(t *testing.T) { testJoin(t, st.db) })
	}
}

func testJoin(t *testing.T, db Store) {
	w := newWorldWith(t, db)
	ctx := t.Context()
	joinAs := func(key ed25519.PrivateKey, token, name string) *lines {
		return w.startSensorWith(t, key, func(o *sensorOptions) {
			o.Join, o.Name, o.Location, o.Network = token, name, "Austin, US", "AS64500 Test"
		})
	}

	if _, err := w.hub.NewToken(t.Context(), "public", 1, time.Hour, "operator"); err == nil {
		t.Fatal("a token for public")
	}
	if _, err := w.hub.NewToken(t.Context(), "tj", 1, 400*24*time.Hour, "tim"); err == nil {
		t.Fatal("a token past 366 days")
	}
	once, err := w.hub.NewToken(t.Context(), "tj", 1, time.Hour, "tim")
	if err != nil || !strings.HasPrefix(once.Token, DefaultTokenPrefix+once.ID+"_") {
		t.Fatalf("token: %+v %v", once, err)
	}
	if m, ok := db.(*memStore); ok && (bytes.Contains(m.tokens[0].SecretHash, []byte(once.Token)) || len(m.tokens[0].SecretHash) != 32) {
		t.Fatal("the secret is kept, not its hash")
	}

	_, key, _ := ed25519.GenerateKey(rand.Reader)
	out := joinAs(key, once.Token, "tims-box")
	out.waitFor(t, "enrolled as tims-box")
	eventually(t, func() bool {
		s, ok := w.hub.Sensor(ctx, "tj", "tims-box")
		return ok && s.Online && !s.Public && s.Location == "Austin, US"
	})
	if l, _ := db.Sensors(t.Context()); len(l) != 1 || l[0].Tenant != "tj" || l[0].By != "tim (join "+once.ID+")" {
		t.Fatalf("database: %+v", l)
	}

	// Used up: another sensor is refused, and told why.
	out2 := joinAs(nil, once.Token, "other")
	out2.waitFor(t, "refused to let it join. the token is unknown")
	// A wrong secret, a name taken, and no token at all.
	joinAs(nil, DefaultTokenPrefix+once.ID+"_wrong", "other").waitFor(t, "the token is unknown")
	joinAs(nil, "nonsense", "other").waitFor(t, "not a join token")
	joinAs(nil, once.Token, strings.Repeat("x", 200)).waitFor(t, "want 1 to 32")

	many, err := w.hub.NewToken(t.Context(), "tj", 0, time.Hour, "tim")
	if err != nil {
		t.Fatal(err)
	}
	joinAs(nil, many.Token, "tims-box").waitFor(t, "name tims-box is taken")
	// A wrong token learns nothing of tj's names.
	joinAs(nil, DefaultTokenPrefix+many.ID+"_wrong", "tims-box").waitFor(t, "the token is unknown")
	joinAs(nil, many.Token, "edge1").waitFor(t, "name edge1 is taken")
	joinAs(nil, many.Token, "").waitFor(t, "enrolled as sensor-")
	joinAs(nil, many.Token, "box-2").waitFor(t, "enrolled as box-2")

	// The spent one is no longer listed; the reusable one is, with its joins.
	l, err := w.hub.Tokens(ctx, "tj")
	if err != nil || len(l) != 1 || l[0].ID != many.ID || l[0].Used != 2 {
		t.Fatalf("tokens: %+v %v", l, err)
	}
	for _, x := range l {
		if x.Token != "" {
			t.Fatal("a listing shows a secret")
		}
	}
	if err := w.hub.RevokeToken(ctx, "q", many.ID); !errors.Is(err, ErrNoToken) {
		t.Fatalf("q revoked tj's token: %v", err)
	}
	if err := w.hub.RevokeToken(ctx, "tj", strings.ToUpper(many.ID)); err != nil {
		t.Fatal(err)
	}
	joinAs(nil, many.Token, "box-3").waitFor(t, "the token is unknown")
	// The sensors that joined stay, and the first comes back on its key
	// alone: its spent token is not looked at, nor its token's shape, even
	// when the hub's list missed it.
	w.hub.do(t.Context(), func(st *state) { delete(st.db, link.Fingerprint(key.Public().(ed25519.PublicKey))) })
	joinAs(key, "nonsense", "Bad Name").waitFor(t, "enrolled as tims-box")
	if _, ok := w.hub.Sensor(ctx, "tj", "box-2"); !ok {
		t.Fatal("revoking removed a sensor")
	}
	joinAs(key, once.Token, "tims-box").waitFor(t, "enrolled as tims-box")
}

// sensorOptions run a test sensor.
type sensorOptions struct {
	Hub      string
	HubKey   ed25519.PublicKey
	Key      ed25519.PrivateKey
	Registry *tool.Registry
	Out      io.Writer
	Join     string
	Name     string
	Location string
	Network  string
	Programs map[string]sensorpkg.Starter
	Idle     time.Duration
}

func runSensor(ctx context.Context, o sensorOptions) {
	_ = sensorpkg.Run(ctx, sensorpkg.Options{Hub: o.Hub, HubKeys: []ed25519.PublicKey{o.HubKey}, Key: o.Key, Registry: o.Registry,
		Version: "test", Join: o.Join, Name: o.Name, Location: o.Location, Network: o.Network, Out: o.Out, Programs: o.Programs, SessionIdle: o.Idle,
		Log: slog.New(slog.DiscardHandler)})
}

func hashes(r *tool.Registry) map[string]string { return sensorpkg.Hashes(r) }

// run runs echo on sensor as tenant.
func (w *world) run(t *testing.T, tenant, sensor string) (Reply, error) {
	t.Helper()
	return w.hub.Run(t.Context(), tenant, sensor, tool.Call{Principal: "p", Adapter: "mcp", Tool: "echo"}, json.RawMessage(`{"text":"hi"}`), func(json.RawMessage) {})
}

type namedStore struct {
	name string
	db   Store
}

// testStores are the stores the tenant and join tests run against: the
// rules in memory, and the file store.
func testStores(t *testing.T) []namedStore {
	return []namedStore{{"memory", &memStore{}}, {"file", NewFileStore(filepath.Join(t.TempDir(), "hub.json"))}}
}

// A stopped hub answers at once, whatever the caller's context.
func TestStoppedHub(t *testing.T) {
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	h := New(Options{Key: hk, Origin: "http://hub.test", Log: slog.New(slog.DiscardHandler)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Start(ctx); close(done) }()
	cancel()
	<-done
	if l := h.Sensors(context.Background(), Public); len(l) != 0 {
		t.Fatalf("sensors: %+v", l)
	}
}
