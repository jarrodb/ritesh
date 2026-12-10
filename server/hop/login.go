package hop

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// maxAnswer bounds one answer, in characters: what is typed past it is
// dropped.
const maxAnswer = 1024

// errAborted is a prompt the person ended with ^C or ^D, or let time out.
var errAborted = errors.New("login aborted")

// loginProgram is an ssh session that logs in on its own terminal: until the
// shell starts, its output is the prompts and its input the answers; then it
// is the shell. Every key goes through keys, in order: the login reads them
// while it asks, then forward hands the rest to the shell.
type loginProgram struct {
	out  *io.PipeReader
	pw   *io.PipeWriter
	keys chan []byte
	gone chan struct{}

	// Only the login goroutine touches these.
	pending  []byte // keys read and not yet used
	lastCR   bool
	deadline <-chan time.Time
	aborted  bool

	shell atomic.Pointer[sshProgram]
	size  atomic.Pointer[[2]int]

	done   chan struct{}
	exit   int
	err    error
	ending sync.Once
	nc     net.Conn
}

func startLogin(nc net.Conn, target string, in SSHInput, auth []ssh.AuthMethod, o SSHOptions, cols, rows int) *loginProgram {
	pr, pw := io.Pipe()
	p := &loginProgram{out: pr, pw: pw, keys: make(chan []byte, 256), gone: make(chan struct{}), done: make(chan struct{}), nc: nc}
	p.size.Store(&[2]int{cols, rows})
	go p.login(target, in, auth, o)
	return p
}

func (p *loginProgram) login(target string, in SSHInput, auth []ssh.AuthMethod, o SSHOptions) {
	defer close(p.done)
	timeout := o.LoginTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	p.deadline = timer.C
	_ = p.nc.SetDeadline(time.Now().Add(timeout))
	methods := append([]ssh.AuthMethod{}, auth...)
	methods = append(methods,
		ssh.RetryableAuthMethod(ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
			if p.aborted {
				return nil, errAborted
			}
			for _, line := range []string{name, instruction} {
				if line != "" {
					p.say(line + "\r\n")
				}
			}
			answers := make([]string, len(questions))
			for i, q := range questions {
				p.say(q)
				a, err := p.readLine(echos[i])
				if err != nil {
					return nil, err
				}
				answers[i] = a
			}
			return answers, nil
		}), 3),
		ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) {
			if p.aborted {
				return "", errAborted
			}
			p.say(fmt.Sprintf("%s@%s's password: ", in.User, in.Host))
			return p.readLine(false)
		}), 3),
	)
	cc, chans, reqs, err := ssh.NewClientConn(p.nc, target, &ssh.ClientConfig{User: in.User, Auth: methods, HostKeyCallback: o.HostKey})
	if err != nil {
		_ = p.nc.Close()
		if p.aborted {
			err = errAborted
		}
		p.fail(fmt.Errorf("%s: %w", target, err))
		return
	}
	client := ssh.NewClient(cc, chans, reqs)
	size := *p.size.Load()
	sh, err := startShell(client, o.term(), size[0], size[1])
	if err != nil {
		_ = client.Close()
		p.fail(fmt.Errorf("%s: %w", target, err))
		return
	}
	_ = p.nc.SetDeadline(time.Time{})
	p.shell.Store(sh)
	// The size now, read after the shell is published: a resize from here on
	// reaches the shell itself.
	if now := *p.size.Load(); now != size {
		_ = sh.Resize(now[0], now[1])
	}
	go p.forward(sh)
	_, _ = io.Copy(p.pw, sh.out)
	// Forwarding stopped: the shell's own output goroutines must not block
	// on a pipe nobody reads.
	_ = sh.out.Close()
	p.exit, p.err = sh.Wait()
	_ = p.pw.Close()
}

// forward hands the shell what the login read and did not use, then every
// key after it, in order.
func (p *loginProgram) forward(sh *sshProgram) {
	if len(p.pending) > 0 {
		if _, err := sh.Write(p.pending); err != nil {
			return
		}
	}
	for {
		select {
		case b := <-p.keys:
			if _, err := sh.Write(b); err != nil {
				return
			}
		case <-sh.done:
			return
		case <-p.gone:
			return
		}
	}
}

func (p *loginProgram) fail(err error) {
	p.say("ssh: " + err.Error() + "\r\n")
	p.exit, p.err = 255, err
	_ = p.pw.Close()
}

func (p *loginProgram) say(s string) { _, _ = io.WriteString(p.pw, s) }

// abort ends the login for good: the connection closes, so no other method
// is tried.
func (p *loginProgram) abort() error {
	p.aborted = true
	p.say("\r\n")
	_ = p.nc.Close()
	return errAborted
}

// next is the next key, decoded across the writes it came in; a byte that
// is not UTF-8 is skipped.
func (p *loginProgram) next() (rune, error) {
	for {
		if len(p.pending) > 0 && utf8.FullRune(p.pending) {
			r, n := utf8.DecodeRune(p.pending)
			p.pending = p.pending[n:]
			if r == utf8.RuneError && n == 1 {
				continue
			}
			return r, nil
		}
		select {
		case b := <-p.keys:
			p.pending = append(p.pending, b...)
		case <-p.gone:
			return 0, errAborted
		case <-p.deadline:
			return 0, errAborted
		}
	}
}

// readLine reads an answer: Enter ends it (CR LF counts once), backspace
// edits, ^U clears, ^C or ^D aborts the login. Unechoed answers show
// nothing. Keys after Enter wait for the next prompt or the shell.
func (p *loginProgram) readLine(echo bool) (string, error) {
	var line []rune
	for {
		r, err := p.next()
		if err != nil {
			return "", p.abort()
		}
		if r == '\n' && p.lastCR {
			p.lastCR = false
			continue
		}
		p.lastCR = r == '\r'
		switch r {
		case '\r', '\n':
			p.say("\r\n")
			return string(line), nil
		case 0x03, 0x04:
			return "", p.abort()
		case 0x7f, 0x08:
			if len(line) > 0 {
				line = line[:len(line)-1]
				if echo {
					p.say("\b \b")
				}
			}
		case 0x15:
			if echo {
				for range line {
					p.say("\b \b")
				}
			}
			line = line[:0]
		default:
			if r >= 0x20 && len(line) < maxAnswer {
				line = append(line, r)
				if echo {
					p.say(string(r))
				}
			}
		}
	}
}

func (p *loginProgram) Read(b []byte) (int, error) { return p.out.Read(b) }

// Write queues keys in order, for the login or, after it, the shell.
func (p *loginProgram) Write(b []byte) (int, error) {
	select {
	case p.keys <- append([]byte(nil), b...):
		return len(b), nil
	case <-p.done:
		return 0, io.ErrClosedPipe
	case <-p.gone:
		return 0, io.ErrClosedPipe
	}
}

func (p *loginProgram) Resize(cols, rows int) error {
	p.size.Store(&[2]int{cols, rows})
	if sh := p.shell.Load(); sh != nil {
		return sh.Resize(cols, rows)
	}
	return nil
}

func (p *loginProgram) Wait() (int, error) {
	<-p.done
	return p.exit, p.err
}

func (p *loginProgram) Close() error {
	p.ending.Do(func() {
		close(p.gone)
		if sh := p.shell.Load(); sh != nil {
			_ = sh.Close()
			_ = sh.out.Close()
		}
		_ = p.nc.Close()
		_ = p.out.Close()
	})
	return nil
}
