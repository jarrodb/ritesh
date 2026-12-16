// Package hub is where sensors connect: it authenticates them by their keys,
// enrolls new ones through codes an operator approves or a tenant's join
// tokens, lists them, and carries runs to them.
//
// One goroutine (Start) owns the enrolled list, the codes, and which sensors
// are live; everything else asks it through ops.
package hub

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jarrodb/ritesh/server/link"
)

// Bounds on what a sensor may cost the hub.
const (
	maxPending      = 64 // connections not yet admitted, waiting codes included
	helloTimeout    = 10 * time.Second
	preAuthBytes    = 8 << 10
	frameBytes      = 1 << 20
	maxEventsPerRun = 1024
	codeTTL         = 10 * time.Minute
	pingEvery       = 30 * time.Second
	reloadEvery     = 30 * time.Second
	announceEvery   = time.Minute // at most one announcement per sensor
	runExpiry       = 30 * time.Second
)

// Enrolled is one approved sensor, as the chart's list holds it.
type Enrolled struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Location    string `json:"location,omitempty"`
	Network     string `json:"network,omitempty"`
	// Tenant is who sees it; the chart's list and the operator's are public.
	Tenant string `json:"tenant,omitempty"`
}

func (e Enrolled) tenant() string {
	if e.Tenant == "" {
		return Public
	}
	return e.Tenant
}

// Errors from Approve and Remove.
var (
	ErrNoCode     = errors.New("no such code, or it expired")
	ErrNameTaken  = errors.New("that name belongs to another sensor")
	ErrNoSensor   = errors.New("no such sensor in your tenant")
	ErrNoDatabase = errors.New("a tenant's sensors need the hub's database")
	// The code is left waiting: it may be the right sensor's after all.
	ErrKeyMismatch = errors.New("that code belongs to a sensor with another key: compare the key in the sensor's log")
)

// List is the enrolled sensors file.
type List struct {
	Sensors []Enrolled `json:"sensors"`
}

// names a hub assigns.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Options configure a hub.
type Options struct {
	// Key signs what the hub sends; sensors pin its public key.
	Key ed25519.PrivateKey
	// Origin is the hub's, as sensors dial it: https://hub.example.
	Origin string
	// ListFile holds the enrolled sensors (JSON, List); reread when it
	// changes. Empty: only approvals since start.
	ListFile string
	// Reload is how often ListFile is checked; zero is 30 s.
	Reload time.Duration
	// Store keeps tenants' sensors; nil keeps approvals since start, all
	// public.
	Store Store
	// Self, when set, is the hub's own sensor (the hub process runs
	// commands too), listed first; its name is no one else's.
	Self func() Sensor
	// Commands are the hub's commands and their schema hashes; a sensor
	// runs only the ones whose hash matches.
	Commands map[string]string
	// Announce, when set, is told when a sensor comes online or goes away,
	// each at most once per Quiet for a sensor.
	Announce func(s Sensor, online bool)
	// TokenPrefix starts the join tokens the hub makes and takes, as
	// "<prefix><id>_<secret>"; empty is DefaultTokenPrefix.
	TokenPrefix string
	// Quiet is zero for one minute.
	Quiet time.Duration
	Log   *slog.Logger
}

// Hub is the sensors' meeting point.
type Hub struct {
	o       Options
	ops     chan func(*state)
	stopped chan struct{} // closed when Start returns
	now     func() time.Time
	// nonce makes connection ids, challenges, and session ids: n random
	// bytes, base64url. Tests replace it to record byte-exact frames.
	nonce func(n int) string
	// beforeWrite, when set, runs in the link's writer before each frame is
	// written. Tests use it to hold a write.
	beforeWrite func(ctx context.Context, frame []byte)
}

// state is owned by Start's goroutine.
type state struct {
	file     map[string]Enrolled // by fingerprint, from ListFile
	db       map[string]Enrolled // by fingerprint, from Store
	approved map[string]Enrolled // by fingerprint, since start, without a Store
	codes    map[string]*waiting // by code
	live     map[string]*sensor  // by name
	pending  int
	lastSaid map[string]time.Time // by name and state: the last announcement
	// gen counts changes to db made here; a database read started before
	// one is stale and dropped.
	gen uint64
}

// waiting is a connection with an unknown key, holding a code.
type waiting struct {
	fp      string
	conn    *sensor
	expires time.Time
}

// New returns a hub; Start runs it.
func New(o Options) *Hub {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Hub{o: o, ops: make(chan func(*state)), stopped: make(chan struct{}), now: time.Now, nonce: link.Nonce}
}

// Start owns the hub's state until ctx ends.
func (h *Hub) Start(ctx context.Context) {
	defer close(h.stopped)
	st := &state{file: map[string]Enrolled{}, db: map[string]Enrolled{}, approved: map[string]Enrolled{}, codes: map[string]*waiting{},
		live: map[string]*sensor{}, lastSaid: map[string]time.Time{}}
	var lastList []byte
	reload := func() {
		if h.o.ListFile == "" {
			return
		}
		b, err := os.ReadFile(h.o.ListFile)
		if err != nil {
			h.o.Log.Error("sensors list", "err", err)
			return
		}
		if slices.Equal(b, lastList) {
			return
		}
		var l List
		if err := json.Unmarshal(b, &l); err != nil {
			h.o.Log.Error("sensors list", "err", err)
			return
		}
		lastList = b
		st.file = map[string]Enrolled{}
		for _, e := range l.Sensors {
			if validName.MatchString(e.Name) && e.Fingerprint != "" {
				e.Tenant = Public
				st.file[e.Fingerprint] = e
				// Persisted now: from here on the list alone decides, so
				// removing the entry revokes it.
				delete(st.approved, e.Fingerprint)
			}
		}
		h.revoke(st)
	}
	reload()
	// The database is read outside the loop, which only takes the result.
	loading := false
	loadDB := func() {
		if h.o.Store == nil || loading {
			return
		}
		loading = true
		gen := st.gen // loadDB runs on this goroutine, which owns st
		go func() {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			list, err := h.o.Store.Sensors(lctx)
			select {
			case h.ops <- func(st *state) {
				loading = false
				if err != nil {
					h.o.Log.Error("sensors from the database", "err", err)
					return
				}
				if st.gen != gen {
					return // an approval or removal since: the next read has it
				}
				st.setDB(list)
				h.revoke(st)
				// A known sensor that connected while the database was out
				// of reach holds a code: admit it now.
				for code, w := range st.codes {
					if e, ok := st.db[w.fp]; ok {
						delete(st.codes, code)
						w.conn.admit <- e
					}
				}
			}:
			case <-ctx.Done():
			}
		}()
	}
	if h.o.Store != nil {
		// Known sensors may connect from the start.
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		list, err := h.o.Store.Sensors(lctx)
		cancel()
		if err != nil {
			h.o.Log.Error("sensors from the database", "err", err)
		}
		st.setDB(list)
	}
	every := h.o.Reload
	if every <= 0 {
		every = reloadEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			for _, s := range st.live {
				s.close("hub stopping")
			}
			return
		case op := <-h.ops:
			op(st)
		case <-tick.C:
			reload()
			loadDB()
			now := h.now()
			for code, w := range st.codes {
				if now.After(w.expires) {
					delete(st.codes, code)
					w.conn.close("code expired")
				}
			}
		}
	}
}

// do runs op on the state and waits for it; false when the hub stopped or
// ctx ended before Start took op. Start runs an op as it takes it, so once
// taken, do waits for it whatever ctx does.
func (h *Hub) do(ctx context.Context, op func(*state)) bool {
	done := make(chan struct{})
	select {
	case h.ops <- func(st *state) { op(st); close(done) }:
	case <-ctx.Done():
		return false
	case <-h.stopped:
		return false
	}
	<-done
	return true
}

// setDB replaces the database's entries with list.
func (st *state) setDB(list []Record) {
	st.db = make(map[string]Enrolled, len(list))
	for _, x := range list {
		st.db[x.Fingerprint] = x.enrolled()
	}
}

// lists are the enrolled entries by fingerprint, in the order they win: the
// file over the database, and both over an approval since start.
func (st *state) lists() []map[string]Enrolled {
	return []map[string]Enrolled{st.file, st.db, st.approved}
}

// enrolled finds a fingerprint's entry.
func (st *state) enrolled(fp string) (Enrolled, bool) {
	for _, m := range st.lists() {
		if e, ok := m[fp]; ok {
			return e, true
		}
	}
	return Enrolled{}, false
}

// named finds the entry enrolled under name.
func (st *state) named(name string) (Enrolled, bool) {
	for _, m := range st.lists() {
		for _, e := range m {
			if e.Name == name {
				return e, true
			}
		}
	}
	return Enrolled{}, false
}

// revoke closes live sensors whose key left both lists.
func (h *Hub) revoke(st *state) {
	for name, s := range st.live {
		if e, ok := st.enrolled(s.fp); !ok || e.Name != name || e.tenant() != s.tenant {
			delete(st.live, name)
			s.close("revoked")
			h.announce(st, s.listing(), false)
		}
	}
}

func (h *Hub) announce(st *state, s Sensor, online bool) {
	// The wall reaches every terminal: a tenant's sensors stay off it.
	if h.o.Announce == nil || !s.Public {
		return
	}
	quiet := h.o.Quiet
	if quiet <= 0 {
		quiet = announceEvery
	}
	key := fmt.Sprintf("%s %t", s.Name, online)
	now := h.now()
	if last, ok := st.lastSaid[key]; ok && now.Sub(last) < quiet {
		return
	}
	st.lastSaid[key] = now
	h.o.Announce(s, online)
}

// Approve binds the key behind code to name in tenant and admits its
// connection. by is who approved it, for the record. It returns the entry.
func (h *Hub) Approve(ctx context.Context, tenant, code, name, location, network, by string) (Enrolled, error) {
	return h.ApproveKey(ctx, tenant, code, "", name, location, network, by)
}

// ApproveKey is Approve that refuses unless the key behind code has
// fingerprint key (as the sensor's log prints it); an empty key checks
// nothing. A code read to the wrong person then enrolls nothing.
func (h *Hub) ApproveKey(ctx context.Context, tenant, code, key, name, location, network, by string) (Enrolled, error) {
	key = strings.TrimSpace(key)
	if key != "" && !strings.HasPrefix(key, "SHA256:") {
		key = "SHA256:" + key
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	if tenant == "" {
		tenant = Public
	}
	if !validName.MatchString(name) {
		return Enrolled{}, fmt.Errorf("name %q: want 1 to 32 of a-z 0-9 -, starting with a letter or digit", name)
	}
	if h.o.Store == nil && tenant != Public {
		return Enrolled{}, ErrNoDatabase
	}
	// Claim the code, so no other approval takes it while the database is
	// written; put it back if that fails.
	var w *waiting
	var err error
	if !h.do(ctx, func(st *state) {
		found, ok := st.codes[code]
		switch {
		case !ok || h.now().After(found.expires):
			err = ErrNoCode
		case key != "" && found.fp != key:
			err = ErrKeyMismatch
		case name == h.self():
			err = fmt.Errorf("%s is the hub's own sensor", name)
		default:
			if e, ok := st.named(name); ok && e.Fingerprint != found.fp {
				err = fmt.Errorf("%s: %w", name, ErrNameTaken)
				return
			}
			delete(st.codes, code)
			w = found
		}
	}) {
		return Enrolled{}, errors.New("hub stopped")
	}
	if err != nil {
		return Enrolled{}, err
	}
	e := Enrolled{Name: name, Fingerprint: w.fp, Location: location, Network: network, Tenant: tenant}
	if h.o.Store != nil {
		err = h.o.Store.PutSensor(ctx, Record{Name: name, Fingerprint: w.fp, Tenant: tenant, Location: location, Network: network, By: by})
		if errors.Is(err, ErrTaken) {
			err = fmt.Errorf("%s: %w", name, ErrNameTaken)
		}
	}
	if !h.do(context.Background(), func(st *state) {
		// Without a database nothing reserved the name meanwhile: check again.
		if err == nil && h.o.Store == nil {
			if o, ok := st.named(name); ok && o.Fingerprint != w.fp {
				err = fmt.Errorf("%s: %w", name, ErrNameTaken)
			}
		}
		if err != nil {
			select {
			case <-w.conn.gone:
			default:
				if !h.now().After(w.expires) {
					st.codes[code] = w
				}
			}
			return
		}
		if h.o.Store != nil {
			st.db[e.Fingerprint] = e
			st.gen++
		} else {
			st.approved[e.Fingerprint] = e
		}
		w.conn.admit <- e
	}) {
		return Enrolled{}, errors.New("hub stopped")
	}
	if err != nil {
		return Enrolled{}, err
	}
	return e, nil
}

// Remove unenrolls tenant's sensor called name and closes its connection.
// The chart's list is the operator's: only editing it removes its sensors.
func (h *Hub) Remove(ctx context.Context, tenant, name string) error {
	if tenant == "" {
		tenant = Public
	}
	var e Enrolled
	var ok bool
	if !h.do(ctx, func(st *state) {
		e, ok = st.named(name)
		if _, inFile := st.file[e.Fingerprint]; inFile {
			ok = false
		}
	}) {
		return errors.New("hub stopped")
	}
	if !ok || e.tenant() != tenant {
		return fmt.Errorf("%s: %w", name, ErrNoSensor)
	}
	if h.o.Store != nil {
		if err := h.o.Store.DeleteSensor(ctx, tenant, name); err != nil {
			if errors.Is(err, ErrNotFound) {
				return fmt.Errorf("%s: %w", name, ErrNoSensor)
			}
			return err
		}
	}
	h.do(context.Background(), func(st *state) {
		delete(st.db, e.Fingerprint)
		delete(st.approved, e.Fingerprint)
		st.gen++
		h.revoke(st)
	})
	return nil
}

func (h *Hub) self() string {
	if h.o.Self == nil {
		return ""
	}
	return h.o.Self().Name
}

// Pending lists the codes waiting for approval, with each key's fingerprint.
func (h *Hub) Pending(ctx context.Context) map[string]string {
	out := map[string]string{}
	h.do(ctx, func(st *state) {
		for code, w := range st.codes {
			out[code] = w.fp
		}
	})
	return out
}

// Sensors lists the hub's own sensor, then every enrolled one tenant sees,
// by name, online or not: public's and its own.
func (h *Hub) Sensors(_ context.Context, tenant string) []Sensor {
	var out []Sensor
	if h.o.Self != nil {
		out = append(out, h.o.Self())
	}
	var rest []Sensor
	h.do(context.Background(), func(st *state) { rest = st.listing(tenant) })
	slices.SortFunc(rest, func(a, b Sensor) int { return strings.Compare(a.Name, b.Name) })
	return append(out, rest...)
}

// listing is every enrolled sensor tenant sees: the live as they report,
// the rest offline.
func (st *state) listing(tenant string) []Sensor {
	var out []Sensor
	seen := map[string]bool{}
	for _, s := range st.live {
		seen[s.name] = true
		if sees(tenant, s.tenant) {
			out = append(out, s.listing())
		}
	}
	for _, m := range st.lists() {
		for _, e := range m {
			if !seen[e.Name] {
				seen[e.Name] = true
				if sees(tenant, e.tenant()) {
					t := e.tenant()
					out = append(out, Sensor{Name: e.Name, Tenant: t, Location: e.Location, Network: e.Network, Public: t == Public, Capabilities: []string{}})
				}
			}
		}
	}
	return out
}

// sees says whether a caller in tenant sees a sensor of owner's.
func sees(tenant, owner string) bool { return owner == Public || owner == tenant }

// Sensor returns the sensor named, when tenant sees it: the hub's own, or
// an enrolled one.
func (h *Hub) Sensor(_ context.Context, tenant, name string) (Sensor, bool) {
	if h.o.Self != nil {
		if s := h.o.Self(); s.Name == name {
			return s, true
		}
	}
	var found Sensor
	var ok bool
	h.do(context.Background(), func(st *state) {
		for _, s := range st.listing(tenant) {
			if s.Name == name {
				found, ok = s, true
				return
			}
		}
	})
	return found, ok
}

// liveSensor is the connection named, when tenant sees it.
func (h *Hub) liveSensor(ctx context.Context, tenant, name string) *sensor {
	var s *sensor
	h.do(ctx, func(st *state) {
		if l := st.live[name]; l != nil && sees(tenant, l.tenant) {
			s = l
		}
	})
	return s
}
