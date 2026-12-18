package sensor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	vt "charm.land/cvt"
	"github.com/charmbracelet/x/ansi"

	"github.com/jarrodb/ritesh/server/link"
)

// Program is an interactive program a session runs on a terminal: ssh on a
// PTY, for one. Read gives the terminal's output and Write takes its input.
type Program interface {
	io.ReadWriter
	// Resize sets the terminal's size.
	Resize(cols, rows int) error
	// Wait waits for the program to end, after Read has returned an error,
	// and returns its exit status.
	Wait() (exit int, err error)
	// Close ends the program.
	Close() error
}

// Starter starts a session's program for owner of tenant (the caller as the
// hub names them), from the input the hub sent (JSON), on a terminal of this
// size. ctx ends when the sensor stops.
type Starter func(ctx context.Context, owner, tenant string, input json.RawMessage, cols, rows int) (Program, error)

// Session bounds.
const (
	defaultMaxSessions = 16
	defaultSessionIdle = 24 * time.Hour
	outputChunk        = 32 << 10
	inputQueue         = 256
)

// sessions are the sensor's interactive sessions. They belong to the sensor,
// not to a hub connection: a session outlives the connection that opened it
// and is attached again over the next one.
//
// One goroutine (run) owns the set: which sessions exist and which
// connection they report to. Each session is owned in turn by its own
// goroutine (termSession.run). An owner may call down, to a session, and
// waits for it; no session waits for the set or for a connection's owner.
type sessions struct {
	ctx      context.Context
	programs map[string]Starter
	max      int
	idle     time.Duration
	now      func() time.Time

	msgs chan func()
	done chan struct{} // closed when run returned

	// Owned by run.
	conn *conn // the hub connection that speaks session/1; nil when none
	all  map[string]*termSession
	// view is all as of the last change, for lookups from other goroutines.
	view atomic.Pointer[map[string]*termSession]
}

func newSessions(ctx context.Context, o Options) *sessions {
	m := &sessions{ctx: ctx, programs: o.Programs, max: o.MaxSessions, idle: o.SessionIdle, now: o.clock, all: map[string]*termSession{},
		msgs: make(chan func()), done: make(chan struct{})}
	if m.max <= 0 {
		m.max = defaultMaxSessions
	}
	if m.idle <= 0 {
		m.idle = defaultSessionIdle
	}
	m.publish()
	go m.run()
	return m
}

func (m *sessions) run() {
	defer close(m.done)
	for {
		select {
		case fn := <-m.msgs:
			fn()
		case <-m.ctx.Done():
			// A program still starting sees ctx ended once it has, and is
			// closed then (open).
			for _, s := range m.all {
				s.post(s.kill)
			}
			return
		}
	}
}

// publish makes the set as it is the one lookups see.
func (m *sessions) publish() {
	v := maps.Clone(m.all)
	m.view.Store(&v)
}

// do runs fn on the set's goroutine and waits for it; false when the sensor
// stopped first.
func (m *sessions) do(fn func()) bool {
	done := make(chan struct{})
	select {
	case m.msgs <- func() { fn(); close(done) }:
		<-done
		return true
	case <-m.done:
		return false
	}
}

// post is do without the wait.
func (m *sessions) post(fn func()) {
	select {
	case m.msgs <- fn:
	case <-m.done:
	}
}

func (m *sessions) names() []string {
	return slices.Sorted(maps.Keys(m.programs))
}

// connected makes c the connection sessions report to, and tells the hub
// which sessions run. The list goes out on the set's goroutine, as an end
// does, so an end never overtakes a list that still has the session.
func (m *sessions) connected(c *conn) {
	m.do(func() {
		m.conn = c
		list := make([]link.SessionInfo, 0, len(m.all))
		for _, s := range m.all {
			if info, ok := s.snapshot(); ok {
				list = append(list, info)
			}
		}
		slices.SortFunc(list, func(a, b link.SessionInfo) int { return strings.Compare(a.SID, b.SID) })
		_ = c.send(link.TypeSessions, link.Sessions{Sessions: list})
	})
}

// disconnected detaches every session c had attached.
func (m *sessions) disconnected(c *conn) {
	m.do(func() {
		if m.conn == c {
			m.conn = nil
		}
		for _, s := range m.all {
			s.do(func() { s.detachConn(c) })
		}
	})
}

func (m *sessions) get(sid string) *termSession {
	return (*m.view.Load())[sid]
}

// frame takes a session frame from the hub on c's owner. What it hands a
// session is posted, so the owner waits for none of them; posts from one
// owner arrive in order.
func (m *sessions) frame(ctx context.Context, c *conn, f link.Frame) error {
	switch f.Type {
	case link.TypeOpen:
		o, err := link.Decode[link.Open](f)
		if err != nil {
			return err
		}
		m.open(ctx, c, o)
	case link.TypeAttach:
		a, err := link.Decode[link.Attach](f)
		if err != nil {
			return err
		}
		s := m.get(a.SID)
		if s == nil || s.owner != a.Owner || s.tenant != a.Tenant {
			_ = c.send(link.TypeState, link.State{SID: a.SID, Att: a.Att, State: link.StateRefused, Message: "no such session"})
			return nil
		}
		s.post(func() {
			if s.prog == nil { // still starting
				_ = c.send(link.TypeState, link.State{SID: a.SID, Att: a.Att, State: link.StateRefused, Message: "no such session"})
				return
			}
			s.attach(ctx, c, a.Att, a.Cols, a.Rows)
		})
	case link.TypeDetach:
		d, err := link.Decode[link.Detach](f)
		if err != nil {
			return err
		}
		if s := m.get(d.SID); s != nil {
			s.post(func() { s.detach(d.Att) })
		}
	case link.TypeInput:
		in, err := link.Decode[link.Input](f)
		if err != nil {
			return err
		}
		if s := m.get(in.SID); s != nil {
			s.post(func() { s.input(c, in.Att, in.Data) })
		}
	case link.TypeResize:
		r, err := link.Decode[link.Resize](f)
		if err != nil {
			return err
		}
		if s := m.get(r.SID); s != nil {
			s.post(func() { s.resize(r.Att, r.Cols, r.Rows) })
		}
	case link.TypeKill:
		k, err := link.Decode[link.Kill](f)
		if err != nil {
			return err
		}
		if s := m.get(k.SID); s != nil {
			s.post(s.kill)
		}
	default:
		return fmt.Errorf("unexpected %s", f.Type)
	}
	return nil
}

func (m *sessions) open(ctx context.Context, c *conn, o link.Open) {
	refuse := func(msg string) {
		_ = c.send(link.TypeState, link.State{SID: o.SID, Att: o.Att, State: link.StateRefused, Message: msg})
	}
	start, ok := m.programs[o.Program]
	switch {
	case m.now().Unix() > o.Expires:
		refuse("the request expired before it arrived")
		return
	case !ok:
		refuse("no program " + o.Program)
		return
	case o.SID == "" || o.Owner == "" || o.Att == 0:
		refuse("bad open")
		return
	case !link.ValidSize(o.Cols, o.Rows):
		refuse("bad terminal size")
		return
	}
	var s *termSession
	var dup, full bool
	if !m.do(func() {
		_, dup = m.all[o.SID]
		full = len(m.all) >= m.max
		if !dup && !full {
			s = newTermSession(m, o)
			m.all[o.SID] = s // held while starting, so the limit counts it
			m.publish()
		}
	}) {
		return // the sensor is stopping
	}
	switch {
	case dup:
		refuse("session exists")
		return
	case full:
		refuse(fmt.Sprintf("busy: %d sessions already", m.max))
		return
	}
	// Started off the owner: a program such as ssh takes a while to
	// connect, and the connection's other frames must not wait for it.
	go func() {
		prog, err := start(m.ctx, o.Owner, o.Tenant, o.Input, o.Cols, o.Rows)
		if err != nil {
			m.remove(s)
			s.do(s.finish)
			refuse(err.Error())
			return
		}
		// Killed while it started, the sensor stopping, or the connection
		// that asked gone (no hub knows its id): it ends at once. Decided on
		// the set's goroutine, so a disconnect is either before, and dooms
		// it, or after, and detaches it.
		doomed := true
		if !m.do(func() {
			doomed = m.conn != c || m.ctx.Err() != nil
			s.do(func() { doomed = s.begin(prog, doomed) })
		}) {
			s.do(func() { doomed = s.begin(prog, true) }) // the sensor is stopping
		}
		go s.writeInput()
		if doomed {
			s.closeProg()
		} else {
			s.do(func() { s.attach(ctx, c, o.Att, o.Cols, o.Rows) })
		}
		go s.readOutput()
	}()
}

func (m *sessions) remove(s *termSession) {
	m.post(func() {
		if m.all[s.sid] == s {
			delete(m.all, s.sid)
			m.publish()
		}
	})
}

// report sends a state to the connection sessions report to.
func (m *sessions) report(st link.State) {
	m.post(func() {
		if m.conn != nil {
			_ = m.conn.send(link.TypeState, st)
		}
	})
}

// attKey names an attachment: the hub numbers them per connection, so the
// connection is part of the identity.
type attKey struct {
	att  uint64
	conn *conn
}

// termSession is one program on one terminal, with an emulator that keeps
// its screen, so an attach can redraw it.
//
// Its goroutine (run) owns the emulator and the attachment. The program is
// read, and written, by goroutines of their own, which reach the owner
// through do.
type termSession struct {
	m       *sessions
	sid     string
	program string
	owner   string
	tenant  string
	started time.Time

	msgs chan func()
	done chan struct{} // closed when run returned

	in   chan queued
	stop chan struct{} // closed when the program ended
	// cur is the attachment keys are for, published by the owner: input
	// queued for another is dropped.
	cur        atomic.Pointer[attKey]
	closedProg atomic.Bool

	// Owned by run.
	prog    Program // set once the program started; nil before
	vt      *vt.Emulator
	modes   map[string]bool // DEC modes the program set, as their set sequences
	title   string
	cols    int
	rows    int
	att     uint64 // 0: detached
	attConn *conn
	// drawn is closed once the last attach's redraw is queued: live output
	// waits on it, so the redraw goes first, and nobody waits in the owner.
	drawn chan struct{}
	// attCtx lasts as long as the attachment: its redraw and its live
	// output stop when it is replaced or detached.
	attCtx    context.Context
	attCancel context.CancelFunc
	detached  time.Time
	idle      *time.Timer // while detached
	ended     bool        // the program ended or is being closed: no attach
	killed    bool        // killed before its program started
	exit      bool        // run returns

	// track reads the program's output beside the emulator for what cvt
	// keeps to itself or keeps otherwise than xterm: the scroll region of
	// each screen, main and alternate, which screen the program is on, and
	// the cursor shape it last set (DECSCUSR, one for both screens, as
	// xterm keeps it; "" when none).
	track       *ansi.Parser
	regions     [2]region
	onAlt       bool
	cursorShape string
	softReset   bool // track just read a DECSTR, which cvt does not apply

}

func newTermSession(m *sessions, o link.Open) *termSession {
	s := &termSession{m: m, sid: o.SID, program: o.Program, owner: o.Owner, tenant: o.Tenant, started: m.now(),
		msgs: make(chan func()), done: make(chan struct{}),
		in: make(chan queued, inputQueue), stop: make(chan struct{}), cols: o.Cols, rows: o.Rows, modes: map[string]bool{}}
	s.vt = vt.NewEmulator(o.Cols, o.Rows)
	// The emulator answers queries into a pipe that blocks its writes until
	// read. The attached terminal answers them; these are dropped.
	go func() { _, _ = io.Copy(io.Discard, s.vt) }()
	s.vt.SetCallbacks(vt.Callbacks{
		EnableMode:  func(mode ansi.Mode) { s.modes[ansi.SetMode(mode)] = true },
		DisableMode: func(mode ansi.Mode) { delete(s.modes, ansi.SetMode(mode)) },
		Title:       func(t string) { s.title = t },
	})
	s.track = ansi.NewParser()
	s.track.SetDataSize(1) // OSC and DCS bodies are not needed: bounded, whatever the program sends
	s.track.SetHandler(ansi.Handler{
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			switch {
			case cmd.Final() == 'r' && cmd.Prefix() == 0 && cmd.Intermediate() == 0:
				top, _, _ := params.Param(0, 1)
				bottom, _, _ := params.Param(1, 0)
				s.setRegion(top, bottom)
			case cmd.Final() == 'q' && cmd.Intermediate() == ' ' && cmd.Prefix() == 0: // DECSCUSR
				shape, _, _ := params.Param(0, 0)
				s.cursorShape = fmt.Sprintf("\x1b[%d q", shape)
			case cmd.Final() == 'p' && cmd.Intermediate() == '!': // DECSTR: margins and cursor shape, as xterm resets them
				s.regions[screenOf(s.onAlt)] = region{}
				s.cursorShape = ""
				s.softReset = true
			case (cmd.Final() == 'h' || cmd.Final() == 'l') && cmd.Prefix() == '?':
				// The switches cvt makes (not 47); going to the alternate
				// screen from the main one starts it with no region, as
				// xterm does.
				params.ForEach(0, func(_, mode int, _ bool) {
					if mode == 1047 || mode == 1049 {
						alt := cmd.Final() == 'h'
						if alt && !s.onAlt {
							s.regions[1] = region{}
						}
						s.onAlt = alt
					}
				})
			}
		},
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd.Final() == 'c' && cmd.Intermediate() == 0 { // RIS
				s.regions, s.onAlt, s.cursorShape = [2]region{}, false, ""
			}
		},
	})
	go s.run()
	return s
}

// run is the session's owner: it does what is sent it, and ends the program
// when it has been detached for the idle time.
func (s *termSession) run() {
	defer close(s.done)
	for !s.exit {
		var idle <-chan time.Time
		if s.idle != nil {
			idle = s.idle.C
		}
		select {
		case fn := <-s.msgs:
			fn()
		case <-idle:
			s.idle = nil
			// Only for the detach it was started for: an attach since stops it.
			if s.att == 0 && !s.ended {
				s.ended = true
				go s.closeProg()
			}
		}
	}
}

// do runs fn on the session's goroutine and waits for it; false when the
// session has ended.
func (s *termSession) do(fn func()) bool {
	done := make(chan struct{})
	select {
	case s.msgs <- func() { fn(); close(done) }:
		<-done
		return true
	case <-s.done:
		return false
	}
}

// post is do without the wait.
func (s *termSession) post(fn func()) {
	select {
	case s.msgs <- fn:
	case <-s.done:
	}
}

// kill ends the session, or marks it to end once its program starts.
func (s *termSession) kill() {
	if s.prog == nil {
		s.killed = true
		return
	}
	s.ended = true
	go s.closeProg()
}

// closeProg closes the program once, whoever asks first.
func (s *termSession) closeProg() {
	if s.closedProg.CompareAndSwap(false, true) {
		_ = s.prog.Close()
	}
}

// begin records the program the starter returned, and says whether the
// session is doomed: asked to be, or killed while it started.
func (s *termSession) begin(prog Program, doomed bool) bool {
	s.prog = prog
	if doomed = doomed || s.killed; doomed {
		s.ended = true
	}
	return doomed
}

// snapshot describes the session, when its program has started.
func (s *termSession) snapshot() (link.SessionInfo, bool) {
	var info link.SessionInfo
	var ok bool
	s.do(func() {
		if s.prog == nil {
			return
		}
		ok = true
		info = link.SessionInfo{SID: s.sid, Program: s.program, Owner: s.owner, Tenant: s.tenant, Started: s.started.Unix(), Cols: s.cols, Rows: s.rows}
		if s.att == 0 && !s.detached.IsZero() {
			info.Detached = s.detached.Unix()
		}
	})
	return info, ok
}

// setAtt makes att, on c, the attachment, and publishes it for the input
// writer.
func (s *termSession) setAtt(att uint64, c *conn) {
	if s.attCancel != nil {
		s.attCancel()
		s.attCtx, s.attCancel = nil, nil
	}
	s.att, s.attConn = att, c
	if att == 0 {
		s.cur.Store(nil)
		return
	}
	s.cur.Store(&attKey{att: att, conn: c})
}

// attach makes att the attachment, at this size, and redraws its screen.
// A refused attach leaves the session detached: the hub has ended the
// attachment it replaced.
func (s *termSession) attach(ctx context.Context, c *conn, att uint64, cols, rows int) {
	refuse := func(msg string) {
		if s.att != 0 && !s.ended {
			s.detach0()
		}
		_ = c.send(link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateRefused, Message: msg})
	}
	switch {
	case s.ended:
		refuse("session ended")
		return
	case ctx.Err() != nil:
		// c is going: its disconnect detaches what it attached, and runs
		// after its context ends, so this session must not attach to it.
		if s.att == 0 {
			s.detach0()
		}
		return
	case !link.ValidSize(cols, rows):
		refuse("bad terminal size")
		return
	}
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	s.setAtt(att, c)
	s.resize0(cols, rows)
	_ = c.send(link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateAttached})
	// In chunks, as live output goes: a large screen in one frame would
	// pass the link's frame limit. Sent from its own goroutine, waiting for
	// room on the link, so a slow uplink slows the redraw and never the
	// owner; live output read after this waits for drawn, so it goes after.
	// Not a child of the connection's context, so a finished session leaves
	// nothing registered on it: a dead connection's sender refuses with
	// ErrClosed, which ends the redraw and the output just the same.
	actx, cancel := context.WithCancel(context.Background())
	s.attCtx, s.attCancel = actx, cancel
	redraw, drawn := s.redraw(), make(chan struct{})
	s.drawn = drawn
	go func() {
		defer close(drawn)
		for len(redraw) > 0 {
			n := min(len(redraw), outputChunk)
			if c.tx.SendWaitFor(actx, link.TypeOutput, link.Output{SID: s.sid, Att: att, Data: redraw[:n]}) != nil {
				return
			}
			redraw = redraw[n:]
		}
	}()
}

func (s *termSession) detach(att uint64) {
	if s.att == att {
		s.detach0()
	}
}

func (s *termSession) detachConn(c *conn) {
	if s.att != 0 && s.attConn == c {
		s.detach0()
	}
}

// detach0 detaches, and ends the session if it stays detached for the idle
// time.
func (s *termSession) detach0() {
	s.setAtt(0, nil)
	s.detached = s.m.now()
	if s.idle != nil {
		s.idle.Stop()
	}
	s.idle = time.NewTimer(s.m.idle)
}

// input queues data for the program. A program that stops reading its
// input detaches the attachment rather than holding up the hub connection.
func (s *termSession) input(c *conn, att uint64, data []byte) {
	if s.att != att || att == 0 || len(data) == 0 {
		return
	}
	select {
	case s.in <- queued{conn: c, att: att, data: data}:
	default:
		s.detach(att)
		_ = c.send(link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateDetached, Message: "the program is not reading its input"})
	}
}

func (s *termSession) resize(att uint64, cols, rows int) {
	if s.att == att && att != 0 && link.ValidSize(cols, rows) {
		s.resize0(cols, rows)
	}
}

func (s *termSession) resize0(cols, rows int) {
	if cols == s.cols && rows == s.rows {
		return
	}
	s.cols, s.rows = cols, rows
	s.vt.Resize(cols, rows)
	// A terminal's margins reset when it is resized.
	s.regions = [2]region{}
	_ = s.prog.Resize(cols, rows)
}

// finish ends the session, once its program has: no attach, no idle timer,
// and the owner returns.
func (s *termSession) finish() {
	s.ended = true
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	// Ending is not detaching: the attachment's queued output and redraw
	// still go, ahead of the end in the link's one queue, so its context is
	// not cancelled here; nothing holds it once the session is gone.
	s.attCtx, s.attCancel = nil, nil
	s.setAtt(0, nil)
	_ = s.vt.Close()
	s.exit = true
}

// queued is input waiting for the program, with the attachment that sent
// it. The hub numbers attachments per connection, so the connection is part
// of the attachment's identity.
type queued struct {
	conn *conn
	att  uint64
	data []byte
}

func (s *termSession) writeInput() {
	for {
		select {
		case q := <-s.in:
			// Keys queued by an attachment since replaced, or by one on an
			// earlier hub connection, are dropped.
			if cur := s.cur.Load(); cur == nil || cur.att != q.att || cur.conn != q.conn {
				continue
			}
			if _, err := s.prog.Write(q.data); err != nil {
				// A program that takes no more input is ended, not left to
				// fill the queue.
				s.closeProg()
				return
			}
		case <-s.stop:
			return
		}
	}
}

// readOutput feeds the program's output to the emulator and the attachment,
// until the program ends.
func (s *termSession) readOutput() {
	buf := make([]byte, outputChunk)
	for {
		n, err := s.prog.Read(buf)
		if n > 0 {
			data := slices.Clone(buf[:n])
			// The emulator and the attachment are read together, so a redraw
			// on attach has this output or this send carries it, never both
			// or neither. The send is outside the owner: keys still reach the
			// program while the uplink is slow. Only this goroutine sends
			// output, so it stays in order.
			var att uint64
			var c *conn
			var drawn chan struct{}
			var actx context.Context
			s.do(func() {
				s.emulate(data)
				att, c, drawn, actx = s.att, s.attConn, s.drawn, s.attCtx
			})
			if att != 0 && actx != nil {
				if drawn != nil {
					select {
					case <-drawn:
					case <-actx.Done():
					}
				}
				_ = c.tx.SendWaitFor(actx, link.TypeOutput, link.Output{SID: s.sid, Att: att, Data: data})
			}
		}
		if err != nil {
			break
		}
	}
	exit, err := s.prog.Wait()
	s.closeProg()
	close(s.stop)
	// The last redraw goes before the end: the hub closes the attachment on
	// it and would drop the rest of the screen. Ended first, so nothing
	// attaches meanwhile; the wait is outside the owner, and a detach or
	// disconnect still cancels the redraw.
	var drawn chan struct{}
	s.do(func() {
		s.ended = true
		drawn = s.drawn
	})
	if drawn != nil {
		select {
		case <-drawn:
		case <-s.m.ctx.Done():
		}
	}
	s.do(s.finish)
	s.m.remove(s)
	st := link.State{SID: s.sid, State: link.StateEnded, Exit: exit}
	if err != nil {
		st.Message = err.Error()
	}
	s.m.report(st)
}

// redraw paints the screen as the emulator has it, on a terminal that
// may show anything: clear, each line, the cursor, the modes the program
// set, and the title.
func (s *termSession) redraw() []byte {
	var b strings.Builder
	// What a program on this terminal before may have left set: a soft
	// reset (margins, origin, insert, keypad, cursor keys), then mouse
	// reporting and bracketed paste, which it does not reset. The modes this
	// program set follow.
	b.WriteString("\x1b[!p\x1b[?1l\x1b>\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l")
	// The program's screen, on the buffer it was on: the attached terminal
	// passes alternate screen switches through, so vim comes back on the
	// alternate screen, and leaving it later returns to the main one.
	if s.vt.IsAltScreen() {
		b.WriteString("\x1b[?1049h")
	}
	b.WriteString("\x1b[0m\x1b[H\x1b[2J")
	for i, line := range strings.Split(strings.TrimSuffix(s.vt.Render(), "\n"), "\n") {
		if i >= s.rows {
			break
		}
		fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[0m", i+1, line)
	}
	for _, seq := range slices.Sorted(maps.Keys(s.modes)) {
		if !screenMode(seq) {
			b.WriteString(seq)
		}
	}
	if s.title != "" {
		b.WriteString(ansi.SetWindowTitle(s.title))
	}
	b.WriteString(s.cursorShape)
	// The scroll region homes the cursor, so it comes before the cursor;
	// with origin mode on, the cursor's row counts from the region's top.
	pos := s.vt.CursorPosition()
	row := pos.Y + 1
	if r := s.regions[screenOf(s.vt.IsAltScreen())]; r.top != 0 {
		fmt.Fprintf(&b, "\x1b[%d;%dr", r.top, r.bottom)
		if s.modes[ansi.SetMode(ansi.ModeOrigin)] {
			// Within the region, as xterm keeps it: cvt may have left the
			// cursor above it when origin mode came on.
			row = min(max(row-(r.top-1), 1), r.bottom-r.top+1)
		}
	}
	fmt.Fprintf(&b, "\x1b[%d;%dH", row, pos.X+1)
	if s.vt.CursorHidden() {
		b.WriteString("\x1b[?25l")
	} else {
		b.WriteString("\x1b[?25h")
	}
	return []byte(b.String())
}

// emulate feeds output to the emulator and the tracker together. cvt does
// not apply a soft reset (DECSTR), so the output is split after each one and
// the emulator given what it resets in sequences it applies, the cursor put
// back where it was: its screen and modes then agree with xterm's.
func (s *termSession) emulate(data []byte) {
	from := 0
	for i, b := range data {
		s.track.Advance(b)
		if !s.softReset {
			continue
		}
		s.softReset = false
		_, _ = s.vt.Write(data[from : i+1])
		from = i + 1
		pos := s.vt.CursorPosition()
		_, _ = fmt.Fprintf(s.vt, "%s\x1b[%d;%dH", decstr, pos.Y+1, pos.X+1)
	}
	_, _ = s.vt.Write(data[from:])
}

// decstr is what a soft reset changes in xterm, as sequences cvt applies:
// origin, margins, insert, cursor keys, keypad, reverse wrap, wrap, cursor
// visibility, focus reports, bracketed paste, synchronized output, colors,
// and the G0 charset. Origin and margins home the cursor, which emulate
// puts back.
const decstr = "\x1b[?6l\x1b[r\x1b[4l\x1b[?1l\x1b>\x1b[?45l\x1b[?7h\x1b[?25h\x1b[?1004l\x1b[?2004l\x1b[?2026l\x1b[0m\x1b(B"

// region is a scroll region's top and bottom rows, 1-based; zero is the
// whole screen.
type region struct{ top, bottom int }

func screenOf(alt bool) int {
	if alt {
		return 1
	}
	return 0
}

// setRegion records DECSTBM on the screen the program is on, as a terminal
// applies it: bottom 0 or past the screen is its last row, and a region of
// fewer than two rows, or the whole screen, is no region.
func (s *termSession) setRegion(top, bottom int) {
	if bottom <= 0 || bottom > s.rows {
		bottom = s.rows
	}
	top = max(top, 1)
	if bottom-top < 1 {
		return
	}
	r := region{top, bottom}
	if top == 1 && bottom == s.rows {
		r = region{}
	}
	s.regions[screenOf(s.onAlt)] = r
}

// screenMode reports the modes a redraw must not set again: the alternate
// screens, which would clear what was just drawn, the cursor, which the
// redraw sets itself, and synchronized output, which with nothing to end it
// would stop the screen updating.
func screenMode(seq string) bool {
	switch seq {
	case "\x1b[?47h", "\x1b[?1047h", "\x1b[?1049h", "\x1b[?25h", "\x1b[?2026h":
		return true
	}
	return false
}
