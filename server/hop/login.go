package hop

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// errAborted is a prompt the person ended with ^C or ^D.
var errAborted = errors.New("login aborted")

// loginProgram is an ssh session that logs in on its own terminal: until the
// shell starts, its output is the prompts and its input the answers; then it
// is the shell.
type loginProgram struct {
	out  *io.PipeReader
	pw   *io.PipeWriter
	keys chan []byte // input until the shell is up
	gone chan struct{}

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
	_ = p.nc.SetDeadline(time.Now().Add(timeout))
	methods := append([]ssh.AuthMethod{}, auth...)
	methods = append(methods,
		ssh.RetryableAuthMethod(ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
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
			p.say(fmt.Sprintf("%s@%s's password: ", in.User, in.Host))
			return p.readLine(false)
		}), 3),
	)
	cc, chans, reqs, err := ssh.NewClientConn(p.nc, target, &ssh.ClientConfig{User: in.User, Auth: methods, HostKeyCallback: o.HostKey})
	if err != nil {
		_ = p.nc.Close()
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
	// A resize while logging in, and keys typed after the last prompt.
	if now := *p.size.Load(); now != size {
		_ = sh.Resize(now[0], now[1])
	}
	for drained := false; !drained; {
		select {
		case b := <-p.keys:
			_, _ = sh.Write(b)
		default:
			drained = true
		}
	}
	_, _ = io.Copy(p.pw, sh.out)
	p.exit, p.err = sh.Wait()
	_ = p.pw.Close()
}

func (p *loginProgram) fail(err error) {
	p.say("ssh: " + err.Error() + "\r\n")
	p.exit, p.err = 255, err
	_ = p.pw.Close()
}

func (p *loginProgram) say(s string) { _, _ = io.WriteString(p.pw, s) }

// readLine reads an answer from the keys: Enter ends it, backspace edits,
// ^U clears, ^C or ^D aborts. Unechoed answers show nothing.
func (p *loginProgram) readLine(echo bool) (string, error) {
	var line []rune
	for {
		var b []byte
		select {
		case b = <-p.keys:
		case <-p.gone:
			return "", errAborted
		}
		for _, r := range string(b) {
			switch r {
			case '\r', '\n':
				p.say("\r\n")
				return string(line), nil
			case 0x03, 0x04:
				p.say("\r\n")
				return "", errAborted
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
				if r >= 0x20 {
					line = append(line, r)
					if echo {
						p.say(string(r))
					}
				}
			}
		}
	}
}

func (p *loginProgram) Read(b []byte) (int, error) { return p.out.Read(b) }

func (p *loginProgram) Write(b []byte) (int, error) {
	if sh := p.shell.Load(); sh != nil {
		return sh.Write(b)
	}
	select {
	case p.keys <- append([]byte(nil), b...):
		return len(b), nil
	case <-p.done:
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
		}
		_ = p.nc.Close()
		_ = p.out.Close()
	})
	return nil
}
