// Package hop gives a rite.1 server the commands of interactive sessions on
// sensors: ssh opens one, attach takes one up again, and sessions lists
// them. A session runs on its sensor, so it survives a closed tab; the
// commands bridge the browser's terminal to it through a hub.
package hop

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jarrodb/ritesh/server"
	"github.com/jarrodb/ritesh/server/hub"
)

const sshUsage = "ssh [--via sensor] [-p port] [-l user] [user@]host"

// SSHProgram is the program name ssh opens on a sensor.
const SSHProgram = "ssh"

// SSHInput is what ssh sends the sensor's ssh program.
type SSHInput struct {
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
	User string `json:"user,omitempty"`
}

// Options configure the commands.
type Options struct {
	Hub *hub.Hub
	// Tenant names a principal's tenant as the hub knows tenants. Nil uses
	// its "tenant" attribute, as server/oidc sets it.
	Tenant func(server.Principal) string
	// Sensor is the sensor ssh uses without --via, for a principal: a
	// person's default, else their tenant's. Nil, or "", makes --via
	// required.
	Sensor func(server.Principal) string
	// Allow, when set, says whether a principal may open program on sensor
	// with input; its error is shown to them. It is asked again on attach
	// (input nil) and for each session sessions lists, so taking access
	// away takes the sessions too. Nil allows every open.
	Allow func(ctx context.Context, p server.Principal, sensor, program string, input json.RawMessage) error
	// Owner names who owns the sessions a principal opens: only they list
	// and attach them. It must name the person, not where they connect
	// from. Nil uses the principal's ID; "" refuses ssh.
	Owner func(server.Principal) string
}

func (o Options) tenant(p server.Principal) string {
	if o.Tenant != nil {
		return o.Tenant(p)
	}
	return p.Attrs["tenant"]
}

func (o Options) owner(p server.Principal) string {
	if o.Owner != nil {
		return o.Owner(p)
	}
	return p.ID
}

// allowed is the sessions o.Allow still lets p reach.
func (o Options) allowed(ctx context.Context, p server.Principal, list []hub.Session) []hub.Session {
	if o.Allow == nil {
		return list
	}
	out := list[:0:0]
	for _, s := range list {
		if o.Allow(ctx, p, s.Sensor, s.Program, nil) == nil {
			out = append(out, s)
		}
	}
	return out
}

// Commands returns ssh, attach, and sessions.
func Commands(o Options) []server.Command {
	return []server.Command{
		{
			Name:    "ssh",
			Summary: "open an ssh session through a sensor",
			Usage:   sshUsage,
			Flags: map[string]server.Flag{
				"via":   {Long: "via", Type: server.FlagString, Description: "the sensor to connect from"},
				"port":  {Short: "p", Type: server.FlagNumber, Description: "the port on host"},
				"login": {Short: "l", Type: server.FlagString, Description: "the user to log in as"},
			},
			AllKeys: true,
			Run:     o.runSSH,
		},
		{
			Name:    "attach",
			Summary: "attach to a running session",
			Usage:   "attach [session]",
			AllKeys: true,
			Run:     o.runAttach,
		},
		{
			Name:    "sessions",
			Summary: "list your running sessions",
			Usage:   "sessions",
			Run:     o.runSessions,
		},
	}
}

func (o Options) runSSH(ctx context.Context, p *server.Proc) int {
	fs := flag.NewFlagSet("ssh", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	via := fs.String("via", "", "")
	port := fs.Int("p", 0, "")
	login := fs.String("l", "", "")
	usage := func(msg string) int {
		_, _ = fmt.Fprintf(p.Stderr, "ssh: %s\nusage: "+sshUsage+"\n", msg)
		return 2
	}
	if err := fs.Parse(p.Args[1:]); err != nil {
		return usage(err.Error())
	}
	if fs.NArg() != 1 {
		return usage("one host, please")
	}
	in := SSHInput{Host: fs.Arg(0), Port: *port, User: *login}
	if in.Port == 0 {
		in.Port = 22 // as the sensor would: Allow sees what is dialled
	}
	if user, host, ok := strings.Cut(in.Host, "@"); ok {
		if in.User == "" {
			in.User = user
		}
		in.Host = host
	}
	if in.Host == "" || in.Port < 0 || in.Port > 65535 {
		return usage("bad host or port")
	}
	sensor := *via
	if sensor == "" && o.Sensor != nil {
		sensor = o.Sensor(p.Principal)
	}
	if sensor == "" {
		return usage("no default sensor: name one with --via")
	}
	if !needTerminal(p, "ssh") {
		return 1
	}
	input, err := json.Marshal(in)
	if err != nil {
		return 1
	}
	if o.Allow != nil {
		if err := o.Allow(ctx, p.Principal, sensor, SSHProgram, input); err != nil {
			_, _ = fmt.Fprintf(p.Stderr, "ssh: %v\n", err)
			return 1
		}
	}
	cols, rows := p.Size()
	owner := o.owner(p.Principal)
	if owner == "" {
		_, _ = fmt.Fprintln(p.Stderr, "ssh: sign in to use ssh")
		return 1
	}
	a, err := o.Hub.Open(ctx, o.tenant(p.Principal), sensor, owner, SSHProgram, input, cols, rows)
	if err != nil {
		_, _ = fmt.Fprintf(p.Stderr, "ssh: %v\n", err)
		return 1
	}
	return bridge(ctx, p, a, sensor, cols, rows)
}

func (o Options) runAttach(ctx context.Context, p *server.Proc) int {
	if len(p.Args) > 2 {
		_, _ = fmt.Fprintln(p.Stderr, "usage: attach [session]")
		return 2
	}
	owner := o.owner(p.Principal)
	if owner == "" {
		_, _ = fmt.Fprintln(p.Stderr, "attach: sign in to attach")
		return 1
	}
	list := o.allowed(ctx, p.Principal, o.Hub.Sessions(ctx, o.tenant(p.Principal), owner))
	var pick *hub.Session
	switch {
	case len(p.Args) == 2:
		for i := range list {
			if strings.HasPrefix(list[i].ID, p.Args[1]) {
				if pick != nil {
					_, _ = fmt.Fprintf(p.Stderr, "attach: %s names more than one session\n", p.Args[1])
					return 1
				}
				pick = &list[i]
			}
		}
	default:
		// The one detached last.
		for i := range list {
			if !list[i].Attached && (pick == nil || list[i].Detached.After(pick.Detached)) {
				pick = &list[i]
			}
		}
	}
	if pick == nil {
		_, _ = fmt.Fprintln(p.Stderr, "attach: no such session (see: sessions)")
		return 1
	}
	if !needTerminal(p, "attach") {
		return 1
	}
	cols, rows := p.Size()
	a, err := o.Hub.Attach(ctx, o.tenant(p.Principal), pick.Sensor, owner, pick.ID, cols, rows)
	if err != nil {
		_, _ = fmt.Fprintf(p.Stderr, "attach: %v\n", err)
		return 1
	}
	return bridge(ctx, p, a, pick.Sensor, cols, rows)
}

func (o Options) runSessions(ctx context.Context, p *server.Proc) int {
	owner := o.owner(p.Principal)
	var list []hub.Session
	if owner != "" {
		list = o.allowed(ctx, p.Principal, o.Hub.Sessions(ctx, o.tenant(p.Principal), owner))
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintln(p.Stdout, "no sessions")
		return 0
	}
	tw := tabwriter.NewWriter(p.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SESSION\tSENSOR\tPROGRAM\tSTARTED\tSTATE")
	for _, s := range list {
		state := "attached"
		if !s.Attached {
			state = "detached"
			if !s.Detached.IsZero() {
				state += " " + s.Detached.UTC().Format(time.DateTime)
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", short(s.ID), s.Sensor, s.Program, s.Started.UTC().Format(time.DateTime), state)
	}
	_ = tw.Flush()
	return 0
}

// short is enough of a session id to name it to attach.
func short(id string) string { return id[:min(len(id), 8)] }

// needTerminal says whether p's terminal can draw full screen and send keys,
// and tells the person when it cannot.
func needTerminal(p *server.Proc, cmd string) bool {
	if p.TTY.Screen && p.TTY.Stdin == server.StdioTTY {
		return true
	}
	_, _ = fmt.Fprintf(p.Stderr, "%s: needs a terminal that can draw full screen\n", cmd)
	return false
}

// bridge carries a terminal to the attachment and back until it ends: the
// program ends, the person detaches (Enter ~ .), another terminal attaches,
// or the process's context ends, which detaches and leaves the session
// running.
func bridge(ctx context.Context, p *server.Proc, a *hub.Attachment, sensor string, cols, rows int) int {
	// The detach goes out after ctx ends, so it has a context of its own.
	detachCtx := context.WithoutCancel(ctx)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		dctx, stop := context.WithTimeout(detachCtx, 10*time.Second)
		defer stop()
		a.Detach(dctx)
	}()
	go keys(ctx, p, a, cancel)
	go resizes(ctx, p, a, cols, rows)

	// The terminal's bytes as they are: a command that takes all keys
	// writes to the browser's terminal as a terminal, alternate screen
	// switches included, and rite resets the modes when it exits.
	// What is already waiting goes in the same write: a screen the sensor
	// sent in many frames reaches the browser as few messages. Nothing waits
	// for more to come.
	out := a.Output()
	for b := range out {
		b = drain(out, b)
		if _, err := p.Stdout.Write(b); err != nil {
			cancel()
		}
	}
	err := a.Err()
	var ended *hub.SessionEnded
	switch {
	case errors.As(err, &ended):
		if ended.Message != "" {
			_, _ = fmt.Fprintf(p.Stderr, "%s\n", ended.Message)
		}
		return ended.Exit
	case errors.Is(err, hub.ErrDetached), errors.Is(err, hub.ErrReplaced):
		_, _ = fmt.Fprintf(p.Stderr, "[%v; the session runs on %s: attach %s]\n", err, sensor, short(a.ID))
		return 0
	case errors.Is(err, hub.ErrSensorGone):
		_, _ = fmt.Fprintf(p.Stderr, "[%v; if the session survived, attach %s once %s is back]\n", err, short(a.ID), sensor)
		return 1
	default:
		_, _ = fmt.Fprintf(p.Stderr, "[%v]\n", err)
		return 1
	}
}

// keys sends the terminal's keys to the session. Enter ~ . detaches, as in
// ssh; Enter ~ ~ sends one ~. Keys that end, or cannot be sent, detach too.
func keys(ctx context.Context, p *server.Proc, a *hub.Attachment, detach context.CancelFunc) {
	defer detach()
	buf := make([]byte, 4096)
	esc := escape{state: lineStart}
	for {
		n, err := p.Stdin.Read(buf)
		if n > 0 {
			out, quit := esc.feed(buf[:n])
			if len(out) > 0 {
				if werr := a.Write(ctx, out); werr != nil {
					return
				}
			}
			if quit {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// resizes follows the terminal's size, from the size the session was
// opened or attached at: a resize while it started is sent first.
func resizes(ctx context.Context, p *server.Proc, a *hub.Attachment, cols, rows int) {
	for {
		next := p.Resized()
		if c, r := p.Size(); c != cols || r != rows {
			cols, rows = c, r
			_ = a.Resize(ctx, cols, rows)
		}
		select {
		case <-next:
		case <-ctx.Done():
			return
		}
	}
}

// escape finds Enter ~ . in the keys.
type escape struct{ state int }

const (
	midLine = iota
	lineStart
	tilde
)

// feed returns the bytes to send, and whether Enter ~ . was typed. A ~ at
// the start of a line is held until the next key says what it is.
func (e *escape) feed(in []byte) (out []byte, quit bool) {
	out = make([]byte, 0, len(in)+1)
	for _, b := range in {
		switch {
		case e.state == tilde && b == '.':
			return out, true
		case e.state == tilde && b == '~':
			out = append(out, '~')
			e.state = midLine
		case e.state == tilde:
			out = append(out, '~', b)
			e.state = next(b)
		case e.state == lineStart && b == '~':
			e.state = tilde
		default:
			out = append(out, b)
			e.state = next(b)
		}
	}
	return out, false
}

func next(b byte) int {
	if b == '\r' || b == '\n' {
		return lineStart
	}
	return midLine
}

// maxBatch bounds what one write to the terminal carries.
const maxBatch = 256 << 10

// drain appends to b what out already holds, without waiting, up to
// maxBatch.
func drain(out <-chan []byte, b []byte) []byte {
	for len(b) < maxBatch {
		select {
		case more, ok := <-out:
			if !ok {
				return b
			}
			b = append(b, more...)
		default:
			return b
		}
	}
	return b
}
