package sensor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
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
	maxTermSize        = 1000
)

// sessions are the sensor's interactive sessions. They belong to the sensor,
// not to a hub connection: a session outlives the connection that opened it
// and is attached again over the next one.
type sessions struct {
	ctx      context.Context
	programs map[string]Starter
	max      int
	idle     time.Duration
	now      func() time.Time

	mu   sync.Mutex
	conn *conn // the hub connection that speaks session/1; nil when none
	all  map[string]*termSession
}

func newSessions(ctx context.Context, o Options) *sessions {
	m := &sessions{ctx: ctx, programs: o.Programs, max: o.MaxSessions, idle: o.SessionIdle, now: time.Now, all: map[string]*termSession{}}
	if m.max <= 0 {
		m.max = defaultMaxSessions
	}
	if m.idle <= 0 {
		m.idle = defaultSessionIdle
	}
	go func() {
		<-ctx.Done()
		// A program still starting sees ctx ended once it has, and is
		// closed then (open).
		m.mu.Lock()
		list := make([]*termSession, 0, len(m.all))
		for _, s := range m.all {
			list = append(list, s)
		}
		m.mu.Unlock()
		for _, s := range list {
			s.kill()
		}
	}()
	return m
}

func (m *sessions) names() []string {
	names := make([]string, 0, len(m.programs))
	for name := range m.programs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// connected makes c the connection sessions report to, and tells the hub
// which sessions run.
// The list is sent under m.mu, as report sends an end, so an end never
// overtakes a list that still has the session.
func (m *sessions) connected(ctx context.Context, c *conn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.conn = c
	list := make([]link.SessionInfo, 0, len(m.all))
	for _, s := range m.all {
		if s.prog != nil {
			list = append(list, s.info())
		}
	}
	slices.SortFunc(list, func(a, b link.SessionInfo) int { return strings.Compare(a.SID, b.SID) })
	_ = c.send(ctx, link.TypeSessions, link.Sessions{Sessions: list})
}

// disconnected detaches every session c had attached.
func (m *sessions) disconnected(c *conn) {
	m.mu.Lock()
	if m.conn == c {
		m.conn = nil
	}
	list := make([]*termSession, 0, len(m.all))
	for _, s := range m.all {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		s.detachConn(c)
	}
}

func (m *sessions) get(sid string) *termSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.all[sid]
}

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
		if s == nil || s.running() == nil || s.owner != a.Owner || s.tenant != a.Tenant {
			_ = c.send(ctx, link.TypeState, link.State{SID: a.SID, Att: a.Att, State: link.StateRefused, Message: "no such session"})
			return nil
		}
		s.attach(ctx, c, a.Att, a.Cols, a.Rows)
	case link.TypeDetach:
		d, err := link.Decode[link.Detach](f)
		if err != nil {
			return err
		}
		if s := m.get(d.SID); s != nil {
			s.detach(d.Att)
		}
	case link.TypeInput:
		in, err := link.Decode[link.Input](f)
		if err != nil {
			return err
		}
		if s := m.get(in.SID); s != nil {
			s.input(ctx, c, in.Att, in.Data)
		}
	case link.TypeResize:
		r, err := link.Decode[link.Resize](f)
		if err != nil {
			return err
		}
		if s := m.get(r.SID); s != nil {
			s.resize(r.Att, r.Cols, r.Rows)
		}
	case link.TypeKill:
		k, err := link.Decode[link.Kill](f)
		if err != nil {
			return err
		}
		if s := m.get(k.SID); s != nil {
			s.kill()
		}
	default:
		return fmt.Errorf("unexpected %s", f.Type)
	}
	return nil
}

func (m *sessions) open(ctx context.Context, c *conn, o link.Open) {
	refuse := func(msg string) {
		_ = c.send(ctx, link.TypeState, link.State{SID: o.SID, Att: o.Att, State: link.StateRefused, Message: msg})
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
	case !validSize(o.Cols, o.Rows):
		refuse("bad terminal size")
		return
	}
	m.mu.Lock()
	_, dup := m.all[o.SID]
	full := len(m.all) >= m.max
	var s *termSession
	if !dup && !full {
		s = newTermSession(m, o)
		m.all[o.SID] = s // held while starting, so the limit counts it
	}
	m.mu.Unlock()
	switch {
	case dup:
		refuse("session exists")
		return
	case full:
		refuse(fmt.Sprintf("busy: %d sessions already", m.max))
		return
	}
	// Started off the reader: a program such as ssh takes a while to
	// connect, and the connection's other frames must not wait for it.
	go func() {
		prog, err := start(m.ctx, o.Owner, o.Tenant, o.Input, o.Cols, o.Rows)
		if err != nil {
			m.remove(s)
			_ = s.vt.Close()
			refuse(err.Error())
			return
		}
		m.mu.Lock()
		s.mu.Lock()
		s.prog = prog
		// Killed while it started, the sensor stopping, or the connection
		// that asked gone (no hub knows its id): it ends at once.
		doomed := s.killed || m.conn != c || m.ctx.Err() != nil
		if doomed {
			s.ended = true
		}
		s.mu.Unlock()
		m.mu.Unlock()
		go s.writeInput()
		if doomed {
			s.closeProg()
		} else {
			s.attach(ctx, c, o.Att, o.Cols, o.Rows)
		}
		go s.readOutput()
	}()
}

func (m *sessions) remove(s *termSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.all[s.sid] == s {
		delete(m.all, s.sid)
	}
}

// report sends a state to the connection sessions report to.
func (m *sessions) report(st link.State) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != nil {
		_ = m.conn.send(m.ctx, link.TypeState, st)
	}
}

func validSize(cols, rows int) bool {
	return cols > 0 && rows > 0 && cols <= maxTermSize && rows <= maxTermSize
}

// termSession is one program on one terminal, with an emulator that keeps
// its screen, so an attach can redraw it.
type termSession struct {
	m       *sessions
	sid     string
	program string
	owner   string
	tenant  string
	started time.Time
	// prog is set once the program started, under m.mu and mu; nil before.
	prog Program
	in   chan queued
	stop chan struct{} // closed when the program ended

	// mu guards the emulator and the attachment. Output for an attachment is
	// sent while it is held, so a redraw is never overtaken by output it
	// already shows.
	mu       sync.Mutex
	vt       *vt.Emulator
	modes    map[string]bool // DEC modes the program set, as their set sequences
	title    string
	cols     int
	rows     int
	att      uint64 // 0: detached
	attConn  *conn
	detached time.Time
	idle     *time.Timer
	idleGen  uint64 // which detach the idle timer is for
	ended    bool   // the program ended or is being closed: no attach
	killed   bool   // killed before its program started

	closeOnce sync.Once
}

func newTermSession(m *sessions, o link.Open) *termSession {
	s := &termSession{m: m, sid: o.SID, program: o.Program, owner: o.Owner, tenant: o.Tenant, started: m.now(),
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
	return s
}

// kill ends the session, or marks it to end once its program starts.
func (s *termSession) kill() {
	s.mu.Lock()
	if s.prog == nil {
		s.killed = true
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.mu.Unlock()
	s.closeProg()
}

// closeProg closes the program once, whoever asks first.
func (s *termSession) closeProg() {
	s.closeOnce.Do(func() { _ = s.prog.Close() })
}

func (s *termSession) running() Program {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prog
}

func (s *termSession) info() link.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := link.SessionInfo{SID: s.sid, Program: s.program, Owner: s.owner, Tenant: s.tenant, Started: s.started.Unix(), Cols: s.cols, Rows: s.rows}
	if s.att == 0 && !s.detached.IsZero() {
		info.Detached = s.detached.Unix()
	}
	return info
}

// attach makes att the attachment, at this size, and redraws its screen.
// A refused attach leaves the session detached: the hub has ended the
// attachment it replaced.
func (s *termSession) attach(ctx context.Context, c *conn, att uint64, cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(msg string) {
		if s.att != 0 && !s.ended {
			s.detachLocked()
		}
		_ = c.send(ctx, link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateRefused, Message: msg})
	}
	switch {
	case s.ended:
		refuse("session ended")
		return
	case ctx.Err() != nil:
		// c is going: its disconnect detaches what it attached, and runs
		// after its context ends, so this session must not attach to it.
		if s.att == 0 {
			s.detachLocked()
		}
		return
	case !validSize(cols, rows):
		refuse("bad terminal size")
		return
	}
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	s.att, s.attConn = att, c
	s.resizeLocked(cols, rows)
	_ = c.send(ctx, link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateAttached})
	// In chunks, as live output goes: a large screen in one frame would
	// pass the link's frame limit.
	redraw := s.redrawLocked()
	for len(redraw) > 0 {
		n := min(len(redraw), outputChunk)
		_ = c.send(ctx, link.TypeOutput, link.Output{SID: s.sid, Att: att, Data: redraw[:n]})
		redraw = redraw[n:]
	}
}

func (s *termSession) detach(att uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.att == att {
		s.detachLocked()
	}
}

func (s *termSession) detachConn(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.att != 0 && s.attConn == c {
		s.detachLocked()
	}
}

// detachLocked detaches, and ends the session if it stays detached for the
// idle time.
func (s *termSession) detachLocked() {
	s.att, s.attConn = 0, nil
	s.detached = s.m.now()
	if s.idle != nil {
		s.idle.Stop()
	}
	s.idleGen++
	gen := s.idleGen
	s.idle = time.AfterFunc(s.m.idle, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		// Closed under the lock, and only for this detach: an attach since
		// keeps the session.
		if s.att == 0 && s.idleGen == gen && !s.ended {
			s.ended = true
			s.closeProg()
		}
	})
}

// input queues data for the program. A program that stops reading its
// input detaches the attachment rather than holding up the hub connection.
func (s *termSession) input(ctx context.Context, c *conn, att uint64, data []byte) {
	s.mu.Lock()
	ok := s.att == att && att != 0
	s.mu.Unlock()
	if !ok || len(data) == 0 {
		return
	}
	select {
	case s.in <- queued{conn: c, att: att, data: data}:
	default:
		s.mu.Lock()
		if s.att == att {
			s.detachLocked()
		}
		s.mu.Unlock()
		_ = c.send(ctx, link.TypeState, link.State{SID: s.sid, Att: att, State: link.StateDetached, Message: "the program is not reading its input"})
	}
}

func (s *termSession) resize(att uint64, cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.att == att && att != 0 && validSize(cols, rows) {
		s.resizeLocked(cols, rows)
	}
}

func (s *termSession) resizeLocked(cols, rows int) {
	if cols == s.cols && rows == s.rows {
		return
	}
	s.cols, s.rows = cols, rows
	s.vt.Resize(cols, rows)
	_ = s.prog.Resize(cols, rows)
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
			s.mu.Lock()
			current := s.att == q.att && s.attConn == q.conn
			s.mu.Unlock()
			if !current {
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
			// or neither. The send is outside the lock: keys still reach the
			// program while the uplink is slow. Only this goroutine sends
			// output, so it stays in order.
			s.mu.Lock()
			_, _ = s.vt.Write(data)
			att, conn := s.att, s.attConn
			s.mu.Unlock()
			if att != 0 {
				_ = conn.send(s.m.ctx, link.TypeOutput, link.Output{SID: s.sid, Att: att, Data: data})
			}
		}
		if err != nil {
			break
		}
	}
	exit, err := s.prog.Wait()
	s.closeProg()
	close(s.stop)
	s.mu.Lock()
	s.ended = true
	if s.idle != nil {
		s.idle.Stop()
	}
	s.att, s.attConn = 0, nil
	s.mu.Unlock()
	_ = s.vt.Close()
	s.m.remove(s)
	st := link.State{SID: s.sid, State: link.StateEnded, Exit: exit}
	if err != nil {
		st.Message = err.Error()
	}
	s.m.report(st)
}

// redrawLocked paints the screen as the emulator has it, on a terminal that
// may show anything: clear, each line, the cursor, the modes the program
// set, and the title.
func (s *termSession) redrawLocked() []byte {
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
	for _, seq := range slices.Sorted(func(yield func(string) bool) {
		for seq := range s.modes {
			if !yield(seq) {
				return
			}
		}
	}) {
		if !screenMode(seq) {
			b.WriteString(seq)
		}
	}
	if s.title != "" {
		b.WriteString(ansi.SetWindowTitle(s.title))
	}
	pos := s.vt.CursorPosition()
	fmt.Fprintf(&b, "\x1b[%d;%dH", pos.Y+1, pos.X+1)
	if s.vt.CursorHidden() {
		b.WriteString("\x1b[?25l")
	} else {
		b.WriteString("\x1b[?25h")
	}
	return []byte(b.String())
}

// screenMode reports the modes a redraw must not set again: the alternate
// screens, which would clear what was just drawn, and the cursor, which the
// redraw sets itself.
func screenMode(seq string) bool {
	switch seq {
	case "\x1b[?47h", "\x1b[?1047h", "\x1b[?1049h", "\x1b[?25h":
		return true
	}
	return false
}
