package tool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server"
)

// riteConn is a rite.1 client over a real WebSocket, enough to say hello and
// run one process at a time.
type riteConn struct {
	t      *testing.T
	ws     *websocket.Conn
	nextID int
}

func dialRite(t *testing.T, r *Registry, log *slog.Logger) *riteConn {
	t.Helper()
	return dialRiteWith(t, r, RiteOptions{Log: log})
}

func dialRiteWith(t *testing.T, r *Registry, o RiteOptions) *riteConn {
	t.Helper()
	srv := server.New(server.Options{
		Authenticate: func(_ context.Context, token string) (server.Principal, error) {
			if token != "t" {
				return server.Principal{}, errors.New("no")
			}
			return server.Principal{ID: "alice"}, nil
		},
		Origins: []string{"http://test"},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	AddRite(srv, r, o)
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, hs.URL, &websocket.DialOptions{
		Subprotocols: []string{server.Protocol},
		HTTPHeader:   http.Header{"Origin": []string{"http://test"}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	t.Cleanup(func() { _ = ws.CloseNow() })
	return &riteConn{t: t, ws: ws, nextID: 1}
}

func (c *riteConn) write(v any) {
	c.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		c.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

func (c *riteConn) read() map[string]any {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancel()
	_, b, err := c.ws.Read(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		c.t.Fatal(err)
	}
	return m
}

func (c *riteConn) call(method string, params any) map[string]any {
	c.t.Helper()
	id := c.nextID
	c.nextID++
	c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	m := c.read()
	if m["error"] != nil {
		c.t.Fatalf("%s: %v", method, m["error"])
	}
	return m["result"].(map[string]any)
}

func (c *riteConn) hello(caps ...string) map[string]any {
	c.t.Helper()
	if caps == nil {
		caps = []string{}
	}
	return c.call("rite.hello", map[string]any{
		"protocol": "rite.1", "version": "0", "token": "t",
		"tty": map[string]any{"cols": 80, "rows": 24}, "capabilities": caps,
	})
}

type riteRun struct {
	code           int
	stdout, stderr []string // one entry per notification
}

func (c *riteConn) run(pid int, argv ...string) riteRun {
	c.t.Helper()
	c.call("proc.start", map[string]any{
		"pid": pid, "argv": argv, "cwd": "", "env": map[string]any{},
		"stdio": map[string]any{"stdin": "pipe", "stdout": "pipe", "stderr": "pipe"},
	})
	var out riteRun
	for {
		m := c.read()
		p, _ := m["params"].(map[string]any)
		switch m["method"] {
		case "proc.stdout":
			out.stdout = append(out.stdout, p["data"].(string))
		case "proc.stderr":
			out.stderr = append(out.stderr, p["data"].(string))
		case "proc.exit":
			out.code = int(p["code"].(float64))
			return out
		}
	}
}

func TestRiteHello(t *testing.T) {
	r := registry(t, nil)
	for _, tt := range []struct {
		name string
		caps []string
		want bool
	}{{"without tool.schema", nil, false}, {"with tool.schema", []string{server.CapToolSchema}, true}} {
		t.Run(tt.name, func(t *testing.T) {
			res := dialRite(t, r, nil).hello(tt.caps...)
			d := res["commands"].([]any)[0].(map[string]any)
			if d["name"] != "probe" || d["summary"] != "probe a host" || !strings.HasPrefix(d["usage"].(string), "probe [flags] <target>") {
				t.Fatalf("descriptor %v", d)
			}
			flags := d["flags"].(map[string]any)
			for name, typ := range map[string]string{"count": "number", "v4": "boolean", "resolver": "string", "wait": "number", "json": "boolean", "jsonl": "boolean"} {
				f, ok := flags[name].(map[string]any)
				if !ok || f["type"] != typ || f["long"] != name {
					t.Errorf("flag %s: %v", name, flags[name])
				}
			}
			if flags["count"].(map[string]any)["short"] != "c" || flags["resolver"].(map[string]any)["repeat"] != true {
				t.Errorf("flags %v", flags)
			}
			if _, ok := flags["target"]; ok {
				t.Error("a positional is listed as a flag")
			}
			_, in := d["inputSchema"]
			_, out := d["outputSchema"]
			_, ev := d["eventSchema"]
			if in != tt.want || out != tt.want || ev != tt.want {
				t.Fatalf("schemas present %v %v %v, want %v", in, out, ev, tt.want)
			}
			if tt.want && !strings.Contains(mustJSON(t, d["inputSchema"]), `"required":["target"]`) {
				t.Fatalf("input schema %v", d["inputSchema"])
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRiteRun(t *testing.T) {
	r := registry(t, func(_ context.Context, in probeIn) error {
		switch in.Target {
		case "fail":
			return Fail("no route")
		case "boom":
			return errors.New("secret detail")
		}
		return nil
	})
	var mu sync.Mutex
	var calls []Call
	r.Hooks.Record = func(_ context.Context, c Call, _ Outcome) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, c)
	}
	var logged strings.Builder
	c := dialRite(t, r, slog.New(slog.NewTextHandler(&logged, nil)))
	c.hello()
	tests := []struct {
		argv   []string
		code   int
		stdout []string
		stderr string
	}{
		{[]string{"probe", "-c", "2", "h"}, ExitOK, []string{"seq 1\n", "seq 2\n", "h: 2\n"}, ""},
		{[]string{"probe", "--json", "-c1", "h"}, ExitOK, nil, ""},
		{[]string{"probe", "--jsonl", "-c1", "h"}, ExitOK, []string{`{"event":{"seq":1}}` + "\n", "{\"result\":"}, ""},
		{[]string{"probe", "-c", "99", "h"}, ExitUsage, nil, "usage: probe"},
		{[]string{"probe", "fail"}, ExitFailed, nil, "probe: no route\n"},
		{[]string{"probe", "boom"}, ExitInternal, nil, "probe: internal error\n"},
	}
	for i, tt := range tests {
		got := c.run(i+1, tt.argv...)
		if got.code != tt.code {
			t.Errorf("%v: exit %d, want %d (stderr %q)", tt.argv, got.code, tt.code, got.stderr)
		}
		for j, want := range tt.stdout {
			if j >= len(got.stdout) || !strings.HasPrefix(got.stdout[j], want) {
				t.Errorf("%v: stdout %q, want %q", tt.argv, got.stdout, tt.stdout)
				break
			}
		}
		if tt.stderr != "" && !strings.Contains(strings.Join(got.stderr, ""), tt.stderr) {
			t.Errorf("%v: stderr %q, want %q", tt.argv, got.stderr, tt.stderr)
		}
		if strings.Contains(strings.Join(got.stderr, ""), "secret detail") {
			t.Errorf("%v: an internal error's details reached the client", tt.argv)
		}
	}
	if !strings.Contains(logged.String(), "secret detail") {
		t.Errorf("the internal error was not logged: %s", logged.String())
	}
	json := c.run(len(tests)+1, "probe", "--json", "-c", "2", "h")
	var out probeOut
	if len(json.stdout) != 1 || jsonUnmarshal(json.stdout[0], &out) != nil || out.Target != "h" || out.Count != 2 {
		t.Errorf("--json: %q", json.stdout)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, call := range calls {
		if call.Principal != "alice" || call.Adapter != "rite" || call.Tool != "probe" {
			t.Errorf("call %+v", call)
		}
	}
	if len(calls) != len(tests) { // every run but the usage error, plus the last
		t.Errorf("recorded %d runs, want %d", len(calls), len(tests))
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

func TestRiteInterrupt(t *testing.T) {
	started := make(chan struct{})
	r := registry(t, func(ctx context.Context, _ probeIn) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	c := dialRite(t, r, nil)
	c.hello()
	c.call("proc.start", map[string]any{
		"pid": 1, "argv": []string{"probe", "h"}, "cwd": "", "env": map[string]any{},
		"stdio": map[string]any{"stdin": "pipe", "stdout": "pipe", "stderr": "pipe"},
	})
	<-started
	c.write(map[string]any{"jsonrpc": "2.0", "method": "proc.signal", "params": map[string]any{"pid": 1, "signal": "INT"}})
	for {
		m := c.read()
		if m["method"] == "proc.exit" {
			if code := m["params"].(map[string]any)["code"]; code != float64(ExitInterrupted) {
				t.Fatalf("exit %v, want 130", code)
			}
			return
		}
	}
}

func TestRiteHidesToolsAPrincipalMayNotSee(t *testing.T) {
	r := registry(t, nil)
	for _, tt := range []struct {
		name    string
		visible bool
	}{{"visible", true}, {"hidden", false}} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			c := dialRiteWith(t, r, RiteOptions{Visible: func(p server.Principal, inf *Info) bool {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, p.ID+" "+inf.Name)
				return tt.visible
			}})
			cmds := c.hello()["commands"].([]any)
			if (len(cmds) == 1) != tt.visible {
				t.Fatalf("commands %v", cmds)
			}
			mu.Lock()
			first := ""
			if len(seen) > 0 {
				first = seen[0]
			}
			mu.Unlock()
			if first != "alice probe" {
				t.Fatalf("Visible saw %q", first)
			}
			comp := c.call("proc.complete", map[string]any{"argv": []string{"pr"}, "index": 0})
			if got := len(comp["candidates"].([]any)); (got == 1) != tt.visible {
				t.Fatalf("completion %v", comp)
			}
			if tt.visible {
				return
			}
			c.write(map[string]any{"jsonrpc": "2.0", "id": 99, "method": "proc.start", "params": map[string]any{
				"pid": 1, "argv": []string{"probe", "h"}, "cwd": "", "env": map[string]any{},
				"stdio": map[string]any{"stdin": "pipe", "stdout": "pipe", "stderr": "pipe"},
			}})
			if m := c.read(); m["error"] == nil {
				t.Fatalf("a hidden tool ran: %v", m)
			}
		})
	}
}
