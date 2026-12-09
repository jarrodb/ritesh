package hop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jarrodb/ritesh/server/sensor"
)

// SSHOptions configure the ssh program a sensor runs.
type SSHOptions struct {
	// Auth returns how the sensor logs in for owner of tenant to the host
	// in. It is where a host plugs in its sensor's key, an agent, or a
	// certificate made for owner. Required.
	Auth func(ctx context.Context, owner, tenant string, in SSHInput) ([]ssh.AuthMethod, error)
	// HostKey checks the server's host key, as knownhosts.New does.
	// Required: there is no trust on first use here.
	HostKey ssh.HostKeyCallback
	// Allow, when set, says whether owner of tenant may reach in.Host on
	// in.Port from this sensor; addr is the address it resolved to, so a
	// name cannot be pointed somewhere the list does not allow. Nil allows
	// every host.
	Allow func(owner, tenant string, in SSHInput, addr net.Addr) error
	// User is the login for an input that names none. Empty: the input must.
	User string
	// Term is the TERM the session asks for; empty is xterm-256color.
	Term string
	// DialTimeout bounds connecting and logging in; zero is 15 seconds.
	DialTimeout time.Duration
	// Prompt lets the server ask the person for a password or answers
	// (keyboard-interactive) on the session's own terminal, after the
	// methods Auth returns. Typed answers go to the server only; they are
	// not echoed, kept, or logged. The session starts at once and logs in
	// inside it, so a host key or login failure ends it with a message
	// instead of failing the open; a dial the Allow refuses still fails the
	// open. LoginTimeout bounds the whole login. A password or
	// keyboard-interactive method Auth returns is the one ssh tries for
	// that kind: ssh does not try a kind again once it fails.
	Prompt       bool
	LoginTimeout time.Duration
}

// SSH returns the sensor program that ssh opens: an ssh client on a
// terminal, its input SSHInput.
func SSH(o SSHOptions) sensor.Starter {
	return func(ctx context.Context, owner, tenant string, input json.RawMessage, cols, rows int) (sensor.Program, error) {
		if o.Auth == nil || o.HostKey == nil {
			return nil, errors.New("ssh is not set up on this sensor")
		}
		var in SSHInput
		if err := json.Unmarshal(input, &in); err != nil || in.Host == "" || in.Port < 0 || in.Port > 65535 {
			return nil, errors.New("bad ssh input")
		}
		if in.Port == 0 {
			in.Port = 22
		}
		if in.User == "" {
			in.User = o.User
		}
		if in.User == "" {
			return nil, errors.New("no user to log in as: name one (user@host)")
		}
		timeout := o.DialTimeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		dctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		auth, err := o.Auth(dctx, owner, tenant, in)
		if err != nil {
			return nil, err
		}
		target := net.JoinHostPort(in.Host, strconv.Itoa(in.Port))
		d := net.Dialer{
			// Checked on the address dialled, after resolution.
			ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
				if o.Allow == nil {
					return nil
				}
				addr, err := net.ResolveTCPAddr("tcp", address)
				if err != nil {
					return err
				}
				return o.Allow(owner, tenant, in, addr)
			},
		}
		nc, err := d.DialContext(dctx, "tcp", target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target, err)
		}
		if o.Prompt {
			return startLogin(nc, target, in, auth, o, cols, rows), nil
		}
		// Logging in and starting the shell have the dial's deadline too.
		if dl, ok := dctx.Deadline(); ok {
			_ = nc.SetDeadline(dl)
		}
		cc, chans, reqs, err := ssh.NewClientConn(nc, target, &ssh.ClientConfig{User: in.User, Auth: auth, HostKeyCallback: o.HostKey, Timeout: timeout})
		if err != nil {
			_ = nc.Close()
			return nil, fmt.Errorf("%s: %w", target, err)
		}
		client := ssh.NewClient(cc, chans, reqs)
		p, err := startShell(client, o.term(), cols, rows)
		if err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("%s: %w", target, err)
		}
		_ = nc.SetDeadline(time.Time{})
		return p, nil
	}
}

func (o SSHOptions) term() string {
	if o.Term == "" {
		return "xterm-256color"
	}
	return o.Term
}

// sshProgram is a shell on an ssh session.
type sshProgram struct {
	client *ssh.Client
	sess   *ssh.Session
	stdin  io.WriteCloser
	out    *io.PipeReader
	done   chan struct{}
	exit   int
	err    error
	close  sync.Once
}

func startShell(client *ssh.Client, term string, cols, rows int) (*sshProgram, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 38400, ssh.TTY_OP_OSPEED: 38400}
	if err := sess.RequestPty(term, rows, cols, modes); err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	// One stream, as a terminal shows them: a PTY's stderr is its stdout
	// anyway.
	sess.Stdout, sess.Stderr = pw, pw
	if err := sess.Shell(); err != nil {
		return nil, err
	}
	p := &sshProgram{client: client, sess: sess, stdin: stdin, out: pr, done: make(chan struct{})}
	go func() {
		err := sess.Wait()
		var ee *ssh.ExitError
		var missing *ssh.ExitMissingError
		switch {
		case err == nil:
		case errors.As(err, &ee):
			p.exit = ee.ExitStatus()
		case errors.As(err, &missing):
			p.exit, p.err = 255, errors.New("connection closed")
		default:
			p.exit, p.err = 255, err
		}
		close(p.done)
		_ = pw.Close()
	}()
	return p, nil
}

func (p *sshProgram) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *sshProgram) Write(b []byte) (int, error) { return p.stdin.Write(b) }

func (p *sshProgram) Resize(cols, rows int) error { return p.sess.WindowChange(rows, cols) }

func (p *sshProgram) Wait() (int, error) {
	<-p.done
	return p.exit, p.err
}

func (p *sshProgram) Close() error {
	p.close.Do(func() {
		_ = p.sess.Close()
		_ = p.client.Close()
	})
	return nil
}
