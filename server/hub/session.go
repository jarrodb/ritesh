package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jarrodb/ritesh/server/link"
)

// Session errors. An Attachment's Err is one of these, a *SessionEnded, or
// a refusal from the sensor.
var (
	// ErrNoSession means no running session has that id on that sensor for
	// that owner.
	ErrNoSession = errors.New("hub: no such session")
	// ErrNoProgram means the sensor runs no program of that name, or runs no
	// sessions at all (an older sensor).
	ErrNoProgram = errors.New("hub: the sensor has no such program")
	// ErrDetached means the attachment was detached: by Detach, by the
	// sensor, or because its reader fell behind. The session runs on.
	ErrDetached = errors.New("hub: detached")
	// ErrReplaced means another terminal attached to the session.
	ErrReplaced = errors.New("hub: attached elsewhere")
	// ErrSensorGone means the sensor's connection ended. The session may run
	// on, to be attached again once the sensor is back.
	ErrSensorGone = errors.New("hub: the sensor went away")
)

// SessionEnded is an Attachment's Err when the program ended.
type SessionEnded struct {
	Exit    int
	Message string
}

func (e *SessionEnded) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("session ended: exit %d: %s", e.Exit, e.Message)
	}
	return fmt.Sprintf("session ended: exit %d", e.Exit)
}

// Session describes a running session.
type Session struct {
	ID       string
	Sensor   string
	Program  string
	Owner    string
	Started  time.Time
	Cols     int
	Rows     int
	Attached bool
	// Detached is when it was last detached; zero if it is attached, or has
	// not been detached since the sensor reconnected.
	Detached time.Time
}

// attachQueue bounds the output chunks waiting for an attachment's reader;
// a reader further behind is detached.
const attachQueue = 64

// Attachment is one terminal attached to a session. Read Output until it is
// closed, then Err says why it ended.
type Attachment struct {
	// ID is the session's.
	ID string

	s   *sensor
	att uint64
	out chan []byte
	// ready gets the sensor's answer to the attach: nil or why it refused.
	ready chan error
	// ended is the owner's; err is set before out is closed.
	ended bool
	err   atomic.Pointer[error]
}

// Output carries the terminal's bytes, the first a redraw of the screen. It
// is closed when the attachment ends.
func (a *Attachment) Output() <-chan []byte { return a.out }

// Err says why the attachment ended, once Output is closed.
func (a *Attachment) Err() error {
	if e := a.err.Load(); e != nil {
		return *e
	}
	return nil
}

// Write sends bytes typed into the terminal. It waits for room in the
// link's queue rather than failing the link, so a long paste slows down
// instead of dropping the sensor; the wait is outside the owner, and the
// sensor drops input for an attachment that has since ended.
func (a *Attachment) Write(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if !a.s.do(func() {
		if a.ended {
			err = a.Err()
		}
	}) {
		return a.gone()
	}
	if err != nil {
		return err
	}
	return a.s.tx.SendWait(ctx, link.TypeInput, link.Input{SID: a.ID, Att: a.att, Data: p})
}

// Resize sends the terminal's new size.
func (a *Attachment) Resize(ctx context.Context, cols, rows int) error {
	if !link.ValidSize(cols, rows) {
		return errBadSize
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if !a.s.do(func() {
		if a.ended {
			err = a.Err()
			return
		}
		if err = a.s.tx.Send(link.TypeResize, link.Resize{SID: a.ID, Att: a.att, Cols: cols, Rows: rows}); err != nil {
			return
		}
		if rec, ok := a.s.terms[a.ID]; ok {
			rec.info.Cols, rec.info.Rows = cols, rows
		}
	}) {
		return a.gone()
	}
	return err
}

// Detach detaches the terminal; the session runs on.
func (a *Attachment) Detach(context.Context) {
	a.s.do(func() {
		if !a.ended {
			_ = a.s.tx.Send(link.TypeDetach, link.Detach{SID: a.ID, Att: a.att})
		}
		a.s.endAttach(a, ErrDetached)
	})
}

// Kill ends the session, while the attachment lasts.
func (a *Attachment) Kill(ctx context.Context) error {
	return a.send(ctx, link.TypeKill, link.Kill{SID: a.ID})
}

var errBadSize = errors.New("hub: terminal size out of range")

// send queues a frame for the sensor, while the attachment lasts.
func (a *Attachment) send(ctx context.Context, typ string, body any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if !a.s.do(func() {
		if a.ended {
			err = a.Err()
			return
		}
		err = a.s.tx.Send(typ, body)
	}) {
		return a.gone()
	}
	return err
}

// gone is the error of an attachment whose link ended.
func (a *Attachment) gone() error {
	if err := a.Err(); err != nil {
		return err
	}
	return ErrSensorGone
}

// hubSession is what the hub knows of a session on a live sensor.
type hubSession struct {
	info link.SessionInfo
	att  *Attachment // nil: detached
	// opening is true until the sensor accepts the open.
	opening bool
}

// Open starts program on the sensor named, as tenant sees it, for owner,
// and attaches a terminal of cols by rows to it. input is the program's
// arguments, as JSON. The host has checked owner may.
func (h *Hub) Open(ctx context.Context, tenant, sensorName, owner, program string, input json.RawMessage, cols, rows int) (*Attachment, error) {
	if !link.ValidSize(cols, rows) {
		return nil, errBadSize
	}
	s, err := h.sessionSensor(ctx, tenant, sensorName)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(s.programs, program) {
		return nil, fmt.Errorf("%s: %s: %w", sensorName, program, ErrNoProgram)
	}
	sid := h.nonce(16)
	var a *Attachment
	var sendErr error
	if !s.do(func() {
		a = s.newAttach(sid)
		s.terms[sid] = &hubSession{opening: true, att: a,
			info: link.SessionInfo{SID: sid, Program: program, Owner: owner, Tenant: tenant, Started: h.now().Unix(), Cols: cols, Rows: rows}}
		sendErr = s.tx.Send(link.TypeOpen, link.Open{SID: sid, Att: a.att, Program: program, Input: input, Owner: owner, Tenant: tenant,
			Cols: cols, Rows: rows, Expires: h.now().Add(runExpiry).Unix()})
	}) {
		return nil, fmt.Errorf("%s: %w", sensorName, ErrSensorGone)
	}
	if sendErr != nil {
		s.dropSession(sid)
		return nil, fmt.Errorf("%s: %w", sensorName, ErrSensorGone)
	}
	if err := s.waitAttached(ctx, a); err != nil {
		s.do(func() {
			rec, ok := s.terms[sid]
			if ok && rec.opening {
				// The sensor may start it yet, and nobody has its id: it ends.
				// One that opened in the meantime is listed, to attach to.
				_ = s.tx.Send(link.TypeKill, link.Kill{SID: sid})
				delete(s.terms, sid)
			}
		})
		return nil, err
	}
	return a, nil
}

// Attach attaches a terminal of cols by rows to session id on the sensor
// named, when owner owns it. A terminal already attached is detached with
// ErrReplaced.
func (h *Hub) Attach(ctx context.Context, tenant, sensorName, owner, id string, cols, rows int) (*Attachment, error) {
	if !link.ValidSize(cols, rows) {
		return nil, errBadSize
	}
	s, err := h.sessionSensor(ctx, tenant, sensorName)
	if err != nil {
		return nil, err
	}
	var a *Attachment
	var err2 error
	if !s.do(func() {
		rec, ok := s.terms[id]
		if !ok || rec.opening || rec.info.Owner != owner || rec.info.Tenant != tenant {
			err2 = ErrNoSession
			return
		}
		if rec.att != nil {
			s.endAttach(rec.att, ErrReplaced)
		}
		a = s.newAttach(id)
		rec.att = a
		if err := s.tx.Send(link.TypeAttach, link.Attach{SID: id, Att: a.att, Owner: owner, Tenant: tenant, Cols: cols, Rows: rows}); err != nil {
			s.endAttach(a, ErrSensorGone)
			err2 = fmt.Errorf("%s: %w", sensorName, ErrSensorGone)
			return
		}
		rec.info.Cols, rec.info.Rows = cols, rows
	}) {
		return nil, fmt.Errorf("%s: %w", sensorName, ErrSensorGone)
	}
	if err2 != nil {
		return nil, err2
	}
	if err := s.waitAttached(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// Sessions lists owner's sessions on the live sensors tenant sees.
func (h *Hub) Sessions(ctx context.Context, tenant, owner string) []Session {
	var live []*sensor
	h.do(ctx, func(st *state) {
		for _, s := range st.live {
			if sees(tenant, s.tenant) && s.sessionsOn {
				live = append(live, s)
			}
		}
	})
	var out []Session
	for _, s := range live {
		s.do(func() {
			for _, rec := range s.terms {
				if rec.opening || rec.info.Owner != owner || rec.info.Tenant != tenant {
					continue
				}
				x := Session{ID: rec.info.SID, Sensor: s.name, Program: rec.info.Program, Owner: owner,
					Started: time.Unix(rec.info.Started, 0), Cols: rec.info.Cols, Rows: rec.info.Rows, Attached: rec.att != nil}
				if rec.att == nil && rec.info.Detached != 0 {
					x.Detached = time.Unix(rec.info.Detached, 0)
				}
				out = append(out, x)
			}
		})
	}
	slices.SortFunc(out, func(a, b Session) int {
		if c := a.Started.Compare(b.Started); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (h *Hub) sessionSensor(ctx context.Context, tenant, name string) (*sensor, error) {
	s := h.liveSensor(ctx, tenant, name)
	if s == nil {
		return nil, fmt.Errorf("%s: %w (or offline)", name, ErrNoSensor)
	}
	if !s.sessionsOn {
		return nil, fmt.Errorf("%s: runs no sessions: %w", name, ErrNoProgram)
	}
	return s, nil
}

// newAttach makes the next attachment, on the owner.
func (s *sensor) newAttach(sid string) *Attachment {
	s.nextAtt++
	return &Attachment{ID: sid, s: s, att: s.nextAtt, out: make(chan []byte, attachQueue), ready: make(chan error, 1)}
}

// waitAttached waits for the sensor to answer a's open or attach.
func (s *sensor) waitAttached(ctx context.Context, a *Attachment) error {
	select {
	case err := <-a.ready:
		return err
	case <-s.gone:
		return ErrSensorGone
	case <-ctx.Done():
		a.Detach(context.Background())
		return ctx.Err()
	}
}

func (s *sensor) dropSession(sid string) {
	s.do(func() {
		if rec, ok := s.terms[sid]; ok {
			if rec.att != nil {
				s.endAttach(rec.att, ErrDetached)
			}
			delete(s.terms, sid)
		}
	})
}

// endAttach ends a with err, once, on the owner.
func (s *sensor) endAttach(a *Attachment, err error) {
	if a.ended {
		return
	}
	a.ended = true
	a.err.Store(&err)
	close(a.out)
	select {
	case a.ready <- err:
	default:
	}
	if rec, ok := s.terms[a.ID]; ok && rec.att == a {
		rec.att = nil
		rec.info.Detached = s.h.now().Unix()
	}
}

// sessionFrame takes a session frame from the sensor, on the owner.
func (s *sensor) sessionFrame(f link.Frame) error {
	switch f.Type {
	case link.TypeOutput:
		o, err := link.Decode[link.Output](f)
		if err != nil {
			return err
		}
		rec, ok := s.terms[o.SID]
		if !ok || rec.att == nil || rec.att.att != o.Att {
			return nil // for an attachment that ended
		}
		select {
		case rec.att.out <- o.Data:
		default:
			// The reader is behind: detach it rather than hold up the sensor.
			a := rec.att
			s.endAttach(a, fmt.Errorf("%w: the terminal fell behind", ErrDetached))
			_ = s.tx.Send(link.TypeDetach, link.Detach{SID: o.SID, Att: a.att})
		}
	case link.TypeState:
		st, err := link.Decode[link.State](f)
		if err != nil {
			return err
		}
		rec, ok := s.terms[st.SID]
		if !ok {
			return nil
		}
		current := rec.att != nil && rec.att.att == st.Att
		switch st.State {
		case link.StateAttached:
			if current {
				rec.opening = false
				select {
				case rec.att.ready <- nil:
				default:
				}
			}
		case link.StateRefused:
			if current {
				s.endAttach(rec.att, fmt.Errorf("%s: %s", s.name, st.Message))
			}
			if rec.opening {
				delete(s.terms, st.SID)
			}
		case link.StateDetached:
			if current {
				s.endAttach(rec.att, fmt.Errorf("%w: %s", ErrDetached, st.Message))
			}
		case link.StateEnded:
			if rec.att != nil {
				s.endAttach(rec.att, &SessionEnded{Exit: st.Exit, Message: st.Message})
			}
			delete(s.terms, st.SID)
		}
	case link.TypeSessions:
		l, err := link.Decode[link.Sessions](f)
		if err != nil {
			return err
		}
		// The sensor sends it once, as it handles ready: every record here
		// already is an open made on this connection since, which it lists
		// not yet, so the two are merged.
		for _, info := range l.Sessions {
			if _, ok := s.terms[info.SID]; ok {
				continue
			}
			// A session of a tenant the sensor no longer serves (moved to
			// another tenant since) is ended, not listed.
			if s.tenant != Public && info.Tenant != s.tenant {
				_ = s.tx.Send(link.TypeKill, link.Kill{SID: info.SID})
				continue
			}
			s.terms[info.SID] = &hubSession{info: info}
		}
	default:
		return fmt.Errorf("unexpected %s", f.Type)
	}
	return nil
}

// endSessions ends every attachment when the sensor goes away.
func (s *sensor) endSessions() {
	for sid, rec := range s.terms {
		if rec.att != nil {
			s.endAttach(rec.att, ErrSensorGone)
		}
		delete(s.terms, sid)
	}
}
