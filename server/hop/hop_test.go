package hop

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jarrodb/ritesh/server"
	"github.com/jarrodb/ritesh/server/hub"
	"github.com/jarrodb/ritesh/server/sensor"
	"github.com/jarrodb/ritesh/server/tool"
)

// sshServer is an ssh server with one user and a shell that echoes lines,
// says its terminal size on "size", and exits 7 on "exit".
type sshServer struct {
	addr    string
	hostKey ssh.PublicKey
	mu      sync.Mutex
	sizes   [][2]uint32
}

func newSSHServer(t *testing.T, clientKey ssh.PublicKey) *sshServer {
	t.Helper()
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(hk)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() == "me" && bytes.Equal(k.Marshal(), clientKey.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("no")
	}}
	// pw logs in with a password, ki answers a code; neither has a key.
	cfg.PasswordCallback = func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
		if (c.User() == "pw" && string(pass) == "s3cret") || (c.User() == "u8" && string(pass) == "pässwörd") {
			return nil, nil
		}
		return nil, errors.New("no")
	}
	cfg.KeyboardInteractiveCallback = func(c ssh.ConnMetadata, ask ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		if c.User() != "ki" {
			return nil, errors.New("no")
		}
		got, err := ask("", "one more step", []string{"Code: "}, []bool{false})
		if err == nil && len(got) == 1 && got[0] == "42" {
			return nil, nil
		}
		return nil, errors.New("no")
	}
	cfg.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &sshServer{addr: l.Addr().String(), hostKey: signer.PublicKey()}
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(nc, cfg)
		}
	}()
	return s
}

func (s *sshServer) serve(nc net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "no")
			continue
		}
		ch, creqs, err := nch.Accept()
		if err != nil {
			return
		}
		go s.session(ch, creqs)
	}
}

func (s *sshServer) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			// string term, uint32 cols, uint32 rows, ...
			n := binary.BigEndian.Uint32(req.Payload)
			p := req.Payload[4+n:]
			s.size(binary.BigEndian.Uint32(p), binary.BigEndian.Uint32(p[4:]))
			_ = req.Reply(true, nil)
		case "window-change":
			s.size(binary.BigEndian.Uint32(req.Payload), binary.BigEndian.Uint32(req.Payload[4:]))
		case "shell":
			_ = req.Reply(true, nil)
			go s.shell(ch)
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func (s *sshServer) size(cols, rows uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sizes = append(s.sizes, [2]uint32{cols, rows})
}

func (s *sshServer) shell(ch ssh.Channel) {
	_, _ = io.WriteString(ch, "welcome\r\n$ ")
	var line []byte
	buf := make([]byte, 256)
	for {
		n, err := ch.Read(buf)
		for _, b := range buf[:n] {
			if b != '\r' {
				line = append(line, b)
				_, _ = ch.Write([]byte{b})
				continue
			}
			cmd := string(line)
			line = nil
			switch cmd {
			case "exit":
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{7}))
				_ = ch.Close()
				return
			case "size":
				s.mu.Lock()
				last := s.sizes[len(s.sizes)-1]
				s.mu.Unlock()
				_, _ = fmt.Fprintf(ch, "\r\n%dx%d\r\n$ ", last[0], last[1])
			default:
				_, _ = fmt.Fprintf(ch, "\r\nyou said %s\r\n$ ", cmd)
			}
		}
		if err != nil {
			return
		}
	}
}

// buffer is a goroutine-safe bytes.Buffer.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func waitFor(t *testing.T, cond func() bool, what func() string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out: %s", what())
		case <-tick.C:
		}
	}
}

// proc is one run of a command, as a browser's terminal runs it.
type proc struct {
	p      *server.Proc
	stdin  *io.PipeWriter
	out    *buffer
	errOut *buffer
	code   chan int
}

func run(ctx context.Context, cmd server.Command, args ...string) *proc {
	return runSized(ctx, cmd, 80, 24, args...)
}

func runSized(ctx context.Context, cmd server.Command, cols, rows int, args ...string) *proc {
	return runAs(ctx, cmd, server.Principal{ID: "alice", Attrs: map[string]string{"tenant": "tj"}}, cols, rows, args...)
}

func runAs(ctx context.Context, cmd server.Command, who server.Principal, cols, rows int, args ...string) *proc {
	r, w := io.Pipe()
	context.AfterFunc(ctx, func() { _ = w.Close() })
	x := &proc{stdin: w, out: &buffer{}, errOut: &buffer{}, code: make(chan int, 1)}
	x.p = &server.Proc{Args: append([]string{cmd.Name}, args...), Stdin: r, Stdout: x.out, Stderr: x.errOut,
		TTY:       server.TTY{Cols: cols, Rows: rows, Stdin: server.StdioTTY, Stdout: server.StdioTTY, Stderr: server.StdioTTY, Screen: true},
		Principal: who}
	go func() { x.code <- cmd.Run(ctx, x.p) }()
	return x
}

func (x *proc) see(t *testing.T, s string) {
	t.Helper()
	waitFor(t, func() bool { return strings.Contains(x.out.String(), s) },
		func() string { return fmt.Sprintf("want %q in %q (stderr %q)", s, x.out.String(), x.errOut.String()) })
}

func (x *proc) exit(t *testing.T) int {
	t.Helper()
	select {
	case c := <-x.code:
		return c
	case <-time.After(10 * time.Second):
		t.Fatalf("still running; stdout %q stderr %q", x.out.String(), x.errOut.String())
		return -1
	}
}

func TestSSHEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.DiscardHandler)

	// The sensor's own key logs in; the host key is pinned.
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	clientSigner, err := ssh.NewSignerFromKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := newSSHServer(t, clientSigner.PublicKey())
	host, port, _ := net.SplitHostPort(srv.addr)

	_, hubKey, _ := ed25519.GenerateKey(rand.Reader)
	hs := httptest.NewServer(nil)
	t.Cleanup(hs.Close)
	h := hub.New(hub.Options{Key: hubKey, Origin: hs.URL, Store: hub.NewFileStore(filepath.Join(t.TempDir(), "hub.json")), Log: log})
	hs.Config.Handler = h
	go h.Start(ctx)
	tok, err := h.NewToken(ctx, "tj", 1, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}

	var allowed []string
	var amu sync.Mutex
	_, sensorKey, _ := ed25519.GenerateKey(rand.Reader)
	go func() {
		_ = sensor.Run(ctx, sensor.Options{Hub: hs.URL, HubKeys: []ed25519.PublicKey{hubKey.Public().(ed25519.PublicKey)}, Key: sensorKey,
			Registry: tool.NewRegistry(), Join: tok.Token, Name: "box", Out: io.Discard, Log: log, Version: "test",
			Programs: map[string]sensor.Starter{SSHProgram: SSH(SSHOptions{
				Auth: func(context.Context, string, string, SSHInput) ([]ssh.AuthMethod, error) {
					return []ssh.AuthMethod{ssh.PublicKeys(clientSigner)}, nil
				},
				HostKey: ssh.FixedHostKey(srv.hostKey),
				Allow: func(owner, tenant string, _ SSHInput, addr net.Addr) error {
					amu.Lock()
					defer amu.Unlock()
					allowed = append(allowed, owner+" "+tenant+" "+addr.String())
					if addr.(*net.TCPAddr).Port == 1 {
						return errors.New("not on the list")
					}
					return nil
				},
			})}})
	}()
	waitFor(t, func() bool {
		s, ok := h.Sensor(ctx, "tj", "box")
		return ok && s.Online && len(s.Programs) == 1
	}, func() string { return "sensor box online with ssh" })

	cmds := map[string]server.Command{}
	for _, c := range Commands(Options{Hub: h, Sensor: func(server.Principal) string { return "box" }}) {
		cmds[c.Name] = c
	}
	if !cmds["ssh"].AllKeys || !cmds["attach"].AllKeys {
		t.Fatal("ssh and attach must take all keys")
	}

	// ssh, type, ask the size.
	s := run(ctx, cmds["ssh"], "-p", port, "me@"+host)
	s.see(t, "welcome")
	_, _ = io.WriteString(s.stdin, "hi\r")
	s.see(t, "you said hi")
	_, _ = io.WriteString(s.stdin, "size\r")
	s.see(t, "80x24")
	amu.Lock()
	if len(allowed) != 1 || allowed[0] != "alice tj 127.0.0.1:"+port {
		t.Errorf("allow saw %v", allowed)
	}
	amu.Unlock()

	// Enter ~ . detaches; the session runs on.
	_, _ = io.WriteString(s.stdin, "\r~.")
	if code := s.exit(t); code != 0 {
		t.Fatalf("detach exit %d; stderr %q", code, s.errOut.String())
	}
	if !strings.Contains(s.errOut.String(), "attach ") {
		t.Errorf("detach said %q", s.errOut.String())
	}
	l := run(ctx, cmds["sessions"])
	if code := l.exit(t); code != 0 || !strings.Contains(l.out.String(), "box") || !strings.Contains(l.out.String(), "detached") {
		t.Fatalf("sessions: %d %q", code, l.out.String())
	}

	// attach from a bigger terminal: the screen comes back, the size goes
	// through, and exit ends it with the shell's status.
	a := runSized(ctx, cmds["attach"], 120, 40)
	a.see(t, "you said hi")
	_, _ = io.WriteString(a.stdin, "size\r")
	a.see(t, "120x40")
	_, _ = io.WriteString(a.stdin, "exit\r")
	if code := a.exit(t); code != 7 {
		t.Fatalf("exit status %d; stderr %q", code, a.errOut.String())
	}
	waitFor(t, func() bool { return len(h.Sessions(ctx, "tj", "alice")) == 0 }, func() string { return "session gone" })

	// The sensor's list refuses a host, and the reason reaches the person.
	f := run(ctx, cmds["ssh"], "-p", "1", "me@127.0.0.1")
	if code := f.exit(t); code != 1 || !strings.Contains(f.errOut.String(), "not on the list") {
		t.Fatalf("forbidden: %d %q", code, f.errOut.String())
	}
	if l := h.Sessions(ctx, "tj", "alice"); len(l) != 0 {
		t.Fatalf("a refused ssh is listed: %+v", l)
	}
}

// A host key other than the one pinned is refused before logging in.
func TestSSHHostKeyRefused(t *testing.T) {
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(clientKey)
	srv := newSSHServer(t, signer.PublicKey())
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(other)
	host, port, _ := net.SplitHostPort(srv.addr)
	p, _ := strconv.Atoi(port)
	start := SSH(SSHOptions{
		Auth: func(context.Context, string, string, SSHInput) ([]ssh.AuthMethod, error) {
			return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
		},
		HostKey: ssh.FixedHostKey(otherSigner.PublicKey()),
	})
	input := []byte(fmt.Sprintf(`{"host":%q,"port":%d,"user":"me"}`, host, p))
	if _, err := start(t.Context(), "alice", "tj", input, 80, 24); err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("wrong host key: %v", err)
	}
	unset := SSH(SSHOptions{})
	if _, err := unset(t.Context(), "alice", "tj", input, 80, 24); err == nil {
		t.Fatal("ssh with no auth or host key set up ran")
	}
}

func TestEscape(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		out  string
		quit bool
	}{
		{"plain", []string{"ls\r"}, "ls\r", false},
		{"detach at the start", []string{"~."}, "", true},
		{"detach after enter", []string{"ls\r~."}, "ls\r", true},
		{"detach split across reads", []string{"ls\r", "~", "."}, "ls\r", true},
		{"tilde mid-line", []string{"a~.b"}, "a~.b", false},
		{"double tilde sends one", []string{"~~."}, "~.", false},
		{"tilde then a key", []string{"~x"}, "~x", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := escape{state: lineStart}
			var out []byte
			quit := false
			for _, chunk := range tt.in {
				o, q := e.feed([]byte(chunk))
				out = append(out, o...)
				if q {
					quit = true
					break
				}
			}
			if string(out) != tt.out || quit != tt.quit {
				t.Fatalf("got %q %v, want %q %v", out, quit, tt.out, tt.quit)
			}
		})
	}
}

func TestDrainTakesWhatWaits(t *testing.T) {
	out := make(chan []byte, 8)
	out <- []byte("b")
	out <- []byte("c")
	if got := string(drain(out, []byte("a"))); got != "abc" {
		t.Fatalf("got %q", got)
	}
	// Nothing waiting: back at once.
	if got := string(drain(out, []byte("x"))); got != "x" {
		t.Fatalf("got %q", got)
	}
	close(out)
	if got := string(drain(out, []byte("y"))); got != "y" {
		t.Fatalf("closed: %q", got)
	}
	big := make(chan []byte, 8)
	for range 4 {
		big <- make([]byte, maxBatch/2)
	}
	if got := len(drain(big, nil)); got != maxBatch {
		t.Fatalf("batch %d, want %d", got, maxBatch)
	}
}

// With Prompt, the server asks on the session's own terminal: a password
// (one wrong try, then the right one) and a keyboard-interactive code. What
// is typed is not echoed.
func TestSSHPrompts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.DiscardHandler)
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	clientSigner, err := ssh.NewSignerFromKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := newSSHServer(t, clientSigner.PublicKey())
	host, port, _ := net.SplitHostPort(srv.addr)
	_, hubKey, _ := ed25519.GenerateKey(rand.Reader)
	hs := httptest.NewServer(nil)
	t.Cleanup(hs.Close)
	h := hub.New(hub.Options{Key: hubKey, Origin: hs.URL, Store: hub.NewFileStore(filepath.Join(t.TempDir(), "hub.json")), Log: log})
	hs.Config.Handler = h
	go h.Start(ctx)
	tok, err := h.NewToken(ctx, "tj", 1, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, sensorKey, _ := ed25519.GenerateKey(rand.Reader)
	go func() {
		_ = sensor.Run(ctx, sensor.Options{Hub: hs.URL, HubKeys: []ed25519.PublicKey{hubKey.Public().(ed25519.PublicKey)}, Key: sensorKey,
			Registry: tool.NewRegistry(), Join: tok.Token, Name: "box", Out: io.Discard, Log: log, Version: "test",
			Programs: map[string]sensor.Starter{SSHProgram: SSH(SSHOptions{
				Auth: func(context.Context, string, string, SSHInput) ([]ssh.AuthMethod, error) {
					return []ssh.AuthMethod{ssh.PublicKeys(clientSigner)}, nil
				},
				HostKey: ssh.FixedHostKey(srv.hostKey),
				Prompt:  true,
			})}})
	}()
	waitFor(t, func() bool {
		s, ok := h.Sensor(ctx, "tj", "box")
		return ok && s.Online && len(s.Programs) == 1
	}, func() string { return "sensor box online with ssh" })
	cmds := map[string]server.Command{}
	for _, c := range Commands(Options{Hub: h, Sensor: func(server.Principal) string { return "box" }}) {
		cmds[c.Name] = c
	}

	// The key still logs in first, with no prompt.
	k := run(ctx, cmds["ssh"], "-p", port, "me@"+host)
	k.see(t, "welcome")
	_, _ = io.WriteString(k.stdin, "\r~.")
	k.exit(t)

	p := run(ctx, cmds["ssh"], "-p", port, "pw@"+host)
	p.see(t, "pw@"+host+"'s password: ")
	_, _ = io.WriteString(p.stdin, "wrong\r")
	waitFor(t, func() bool { return strings.Count(p.out.String(), "password: ") == 2 }, func() string { return "a second prompt: " + p.out.String() })
	_, _ = io.WriteString(p.stdin, "s3cret\r")
	p.see(t, "welcome")
	if strings.Contains(p.out.String(), "s3cret") || strings.Contains(p.out.String(), "wrong") {
		t.Fatalf("a password was echoed: %q", p.out.String())
	}
	_, _ = io.WriteString(p.stdin, "hi\r")
	p.see(t, "you said hi")
	_, _ = io.WriteString(p.stdin, "\r~.")
	p.exit(t)

	q := run(ctx, cmds["ssh"], "-p", port, "ki@"+host)
	q.see(t, "one more step")
	q.see(t, "Code: ")
	_, _ = io.WriteString(q.stdin, "42\r")
	q.see(t, "welcome")
	_, _ = io.WriteString(q.stdin, "\r~.")
	q.exit(t)

	// Answers pasted at once are each used: the wrong one, then the right.
	paste := run(ctx, cmds["ssh"], "-p", port, "pw@"+host)
	paste.see(t, "password: ")
	_, _ = io.WriteString(paste.stdin, "wrong\rs3cret\r")
	paste.see(t, "welcome")
	_, _ = io.WriteString(paste.stdin, "\r~.")
	paste.exit(t)

	// A UTF-8 password whose bytes come in two writes.
	u := run(ctx, cmds["ssh"], "-p", port, "u8@"+host)
	u.see(t, "password: ")
	pass := []byte("pässwörd\r")
	_, _ = u.stdin.Write(pass[:2]) // "p" and half of "ä"
	_, _ = u.stdin.Write(pass[2:])
	u.see(t, "welcome")
	_, _ = io.WriteString(u.stdin, "\r~.")
	u.exit(t)

	// ^C at a prompt ends the session with a message.
	c := run(ctx, cmds["ssh"], "-p", port, "pw@"+host)
	c.see(t, "password: ")
	_, _ = io.WriteString(c.stdin, "\x03")
	if code := c.exit(t); code == 0 {
		t.Fatalf("aborted login exited 0: %q", c.out.String())
	}
}

// A prompt nobody answers ends at LoginTimeout.
func TestSSHPromptTimesOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	clientSigner, _ := ssh.NewSignerFromKey(clientKey)
	srv := newSSHServer(t, clientSigner.PublicKey())
	host, port, _ := net.SplitHostPort(srv.addr)
	start := SSH(SSHOptions{
		Auth:         func(context.Context, string, string, SSHInput) ([]ssh.AuthMethod, error) { return nil, nil },
		HostKey:      ssh.FixedHostKey(srv.hostKey),
		Prompt:       true,
		LoginTimeout: 200 * time.Millisecond,
	})
	portN, _ := strconv.Atoi(port)
	input, _ := json.Marshal(SSHInput{Host: host, Port: portN, User: "pw"})
	prog, err := start(ctx, "alice", "tj", input, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prog.Close() })
	out := &buffer{}
	go func() { _, _ = io.Copy(out, prog) }()
	code, err := prog.Wait()
	if code != 255 || !errors.Is(err, errAborted) || !strings.Contains(out.String(), "password: ") {
		t.Fatalf("code %d err %v out %q", code, err, out.String())
	}
}

// Sessions belong to the person Owner names, not to where they connect from:
// two people behind one address see and attach only their own, and access
// taken away by Allow takes the sessions too.
func TestSessionsAreThePersons(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.DiscardHandler)
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	clientSigner, _ := ssh.NewSignerFromKey(clientKey)
	srv := newSSHServer(t, clientSigner.PublicKey())
	host, port, _ := net.SplitHostPort(srv.addr)
	_, hubKey, _ := ed25519.GenerateKey(rand.Reader)
	hs := httptest.NewServer(nil)
	t.Cleanup(hs.Close)
	h := hub.New(hub.Options{Key: hubKey, Origin: hs.URL, Store: hub.NewFileStore(filepath.Join(t.TempDir(), "hub.json")), Log: log})
	hs.Config.Handler = h
	go h.Start(ctx)
	tok, _ := h.NewToken(ctx, "tj", 1, time.Hour, "test")
	_, sensorKey, _ := ed25519.GenerateKey(rand.Reader)
	go func() {
		_ = sensor.Run(ctx, sensor.Options{Hub: hs.URL, HubKeys: []ed25519.PublicKey{hubKey.Public().(ed25519.PublicKey)}, Key: sensorKey,
			Registry: tool.NewRegistry(), Join: tok.Token, Name: "box", Out: io.Discard, Log: log, Version: "test",
			Programs: map[string]sensor.Starter{SSHProgram: SSH(SSHOptions{
				Auth: func(context.Context, string, string, SSHInput) ([]ssh.AuthMethod, error) {
					return []ssh.AuthMethod{ssh.PublicKeys(clientSigner)}, nil
				},
				HostKey: ssh.FixedHostKey(srv.hostKey),
			})}})
	}()
	waitFor(t, func() bool { s, ok := h.Sensor(ctx, "tj", "box"); return ok && s.Online && len(s.Programs) == 1 },
		func() string { return "sensor box online with ssh" })

	var revoked sync.Map
	cmds := map[string]server.Command{}
	for _, c := range Commands(Options{Hub: h, Sensor: func(server.Principal) string { return "box" },
		Owner: func(p server.Principal) string { return p.Attrs["sub"] },
		Allow: func(_ context.Context, p server.Principal, _, _ string, _ json.RawMessage) error {
			if _, gone := revoked.Load(p.Attrs["sub"]); gone {
				return errors.New("no longer an admin")
			}
			return nil
		}}) {
		cmds[c.Name] = c
	}
	// Two people, one address.
	as := func(sub string) server.Principal {
		return server.Principal{ID: "visitor:192.0.2.7", Attrs: map[string]string{"tenant": "tj", "sub": sub}}
	}
	bob, carol := as("bob"), as("carol")

	b := runAs(ctx, cmds["ssh"], bob, 80, 24, "-p", port, "me@"+host)
	b.see(t, "welcome")
	_, _ = io.WriteString(b.stdin, "\r~.")
	b.exit(t)

	if x := runAs(ctx, cmds["sessions"], carol, 80, 24); x.exit(t) != 0 || !strings.Contains(x.out.String(), "no sessions") {
		t.Fatalf("carol sees bob's sessions: %q", x.out.String())
	}
	if x := runAs(ctx, cmds["attach"], carol, 80, 24); x.exit(t) == 0 {
		t.Fatalf("carol attached bob's session: %q", x.out.String())
	}
	if x := runAs(ctx, cmds["sessions"], bob, 80, 24); x.exit(t) != 0 || !strings.Contains(x.out.String(), "box") {
		t.Fatalf("bob's sessions: %q", x.out.String())
	}

	// Access taken away: bob's session is not listed or attached.
	revoked.Store("bob", true)
	if x := runAs(ctx, cmds["sessions"], bob, 80, 24); x.exit(t) != 0 || !strings.Contains(x.out.String(), "no sessions") {
		t.Fatalf("revoked bob still lists: %q", x.out.String())
	}
	if x := runAs(ctx, cmds["attach"], bob, 80, 24); x.exit(t) == 0 {
		t.Fatal("revoked bob attached")
	}

	// No person, no ssh.
	if x := runAs(ctx, cmds["ssh"], as(""), 80, 24, "-p", port, "me@"+host); x.exit(t) == 0 || !strings.Contains(x.errOut.String(), "sign in") {
		t.Fatalf("an empty owner opened: %q", x.errOut.String())
	}
}
