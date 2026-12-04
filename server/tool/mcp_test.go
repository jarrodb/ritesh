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

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpClient connects a client to an MCP server over in-memory transports.
func mcpClient(t *testing.T, r *Registry, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	s := MCPServer(r, &mcp.Implementation{Name: "test", Version: "0"}, MCPOptions{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, copts).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func textOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPListsTools(t *testing.T) {
	r := registry(t, nil)
	r.tools["probe"].(*typed[probeIn, probeOut, probeEvent]).inf.Annotations = Annotations{ReadOnly: true, OpenWorld: true}
	cs := mcpClient(t, r, nil)
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 {
		t.Fatalf("tools: %+v", list.Tools)
	}
	tl := list.Tools[0]
	if tl.Name != "probe" || tl.Title != "probe a host" || tl.Annotations == nil || !tl.Annotations.ReadOnlyHint || !*tl.Annotations.OpenWorldHint {
		t.Fatalf("tool: %+v", tl)
	}
	in, _ := json.Marshal(tl.InputSchema)
	for _, want := range []string{`"count"`, `"default":3`, `"maximum":20`, `"required":["target"]`} {
		if !strings.Contains(string(in), want) {
			t.Fatalf("input schema lacks %s: %s", want, in)
		}
	}
	if tl.OutputSchema == nil {
		t.Fatal("no output schema")
	}
}

func TestMCPCall(t *testing.T) {
	r := registry(t, nil)
	var mu sync.Mutex
	var progress []string
	cs := mcpClient(t, r, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			defer mu.Unlock()
			progress = append(progress, req.Params.Message)
		},
	})
	params := &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"target": "h", "count": 2}}
	params.SetProgressToken("p1")
	res, err := cs.CallTool(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("error result: %s", textOf(res))
	}
	if textOf(res) != "h: 2\n" {
		t.Fatalf("text = %q", textOf(res))
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out probeOut
	if err := json.Unmarshal(b, &out); err != nil || out.Target != "h" || out.Count != 2 {
		t.Fatalf("structured = %s", b)
	}
	// Progress notifications arrive before the response on the same session.
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(progress, ",") != "seq 1,seq 2" {
		t.Fatalf("progress = %v", progress)
	}
}

func TestMCPErrors(t *testing.T) {
	tests := []struct {
		name   string
		run    func(ctx context.Context, in probeIn) error
		args   map[string]any
		text   string
		status Status // "" when no hook should be called
	}{
		{"input failing the schema", nil, map[string]any{"target": "h", "count": 99}, "validating", ""},
		{"missing required", nil, map[string]any{}, "target", ""},
		{"Fail", func(context.Context, probeIn) error { return Fail("no route") }, map[string]any{"target": "h"}, "no route", StatusFailed},
		{"internal error hides its details", func(context.Context, probeIn) error { return errors.New("secret detail") }, map[string]any{"target": "h"}, "internal error", StatusInternal},
		{"panic", func(context.Context, probeIn) error { panic("kaboom") }, map[string]any{"target": "h"}, "internal error", StatusInternal},
		{"the tool's timeout", func(ctx context.Context, _ probeIn) error { <-ctx.Done(); return ctx.Err() }, map[string]any{"target": "h"}, "stopped after 1s", StatusTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := registry(t, tt.run)
			var got []Status
			r.Hooks.Record = func(_ context.Context, c Call, o Outcome) {
				if c.Adapter != "mcp" || c.Principal != "local" {
					t.Errorf("call = %+v", c)
				}
				got = append(got, o.Status)
			}
			cs := mcpClient(t, r, nil)
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: tt.args})
			if err != nil {
				t.Fatalf("protocol error: %v", err)
			}
			if !res.IsError || !strings.Contains(textOf(res), tt.text) || strings.Contains(textOf(res), "secret detail") {
				t.Fatalf("result: error %v, %q; want %q", res.IsError, textOf(res), tt.text)
			}
			switch {
			case tt.status == "" && len(got) != 0:
				t.Fatalf("hooks saw rejected input: %v", got)
			case tt.status != "" && (len(got) != 1 || got[0] != tt.status):
				t.Fatalf("recorded %v, want %s", got, tt.status)
			}
		})
	}
}

func TestMCPAdmitRefuses(t *testing.T) {
	r := registry(t, nil)
	r.Hooks.Admit = func(context.Context, Call) error { return errors.New("over the quota") }
	cs := mcpClient(t, r, nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"target": "h"}})
	if err != nil || !res.IsError || !strings.Contains(textOf(res), "over the quota") {
		t.Fatalf("res %+v, err %v", res, err)
	}
}

func TestMCPResultFailingItsSchemaIsAProtocolError(t *testing.T) {
	type out struct {
		X float64 `json:"x"`
	}
	r := NewRegistry()
	MustRegister(r, Tool[struct{}, out, None]{Name: "nan", Run: func(context.Context, Call, struct{}, func(None)) (out, error) {
		return out{X: nan()}, nil
	}})
	cs := mcpClient(t, r, nil)
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "nan", Arguments: map[string]any{}}); err == nil {
		t.Fatal("want a protocol error")
	}
}

func nan() float64 {
	var zero float64
	return zero / zero
}

func TestMCPRenderFaults(t *testing.T) {
	t.Run("a result render failure is a protocol error", func(t *testing.T) {
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Text.Result = func(io.Writer, probeOut, Render) error { panic("render") }
		MustRegister(r, tl)
		cs := mcpClient(t, r, nil)
		if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"target": "h"}}); err == nil {
			t.Fatal("want a protocol error")
		}
	})
	t.Run("an event render failure fails the call", func(t *testing.T) {
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Text.Event = func(io.Writer, probeEvent, Render) error { return errors.New("bad event") }
		MustRegister(r, tl)
		cs := mcpClient(t, r, &mcp.ClientOptions{ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {}})
		params := &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"target": "h"}}
		params.SetProgressToken("p")
		if _, err := cs.CallTool(t.Context(), params); err == nil {
			t.Fatal("want a protocol error")
		}
	})
}

func TestMCPProgressRisesUnderConcurrentEmits(t *testing.T) {
	r := NewRegistry()
	tl := probeTool(nil)
	tl.Run = func(_ context.Context, _ Call, in probeIn, emit func(probeEvent)) (probeOut, error) {
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() { emit(probeEvent{Seq: i}) })
		}
		wg.Wait()
		return probeOut{Target: in.Target}, nil
	}
	MustRegister(r, tl)
	// Notifications are delivered apart from the call's result, so the last
	// may arrive after CallTool returns.
	got := make(chan float64, 20)
	cs := mcpClient(t, r, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
		got <- req.Params.Progress
	}})
	params := &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"target": "h"}}
	params.SetProgressToken("p")
	if _, err := cs.CallTool(t.Context(), params); err != nil {
		t.Fatal(err)
	}
	var seen []float64
	for len(seen) < 20 {
		select {
		case p := <-got:
			seen = append(seen, p)
		case <-time.After(5 * time.Second):
			t.Fatalf("saw %d of 20 notifications", len(seen))
		}
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("progress went %v then %v", seen[i-1], seen[i])
		}
	}
}

func TestMCPUnsuccessfulKeepsTheResult(t *testing.T) {
	r := NewRegistry()
	MustRegister(r, unsuccessfulTool("100% packet loss"))
	cs := mcpClient(t, r, nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "loss", Arguments: map[string]any{"target": "h"}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.StructuredContent)
	if !res.IsError || textOf(res) != "--- h statistics ---\n100% packet loss\n" || !strings.Contains(string(b), `"target":"h"`) {
		t.Fatalf("error %v text %q structured %s", res.IsError, textOf(res), b)
	}
}

func TestMCPUnsuccessfulSeparatesTheMessage(t *testing.T) {
	r := NewRegistry()
	tl := unsuccessfulTool("lost")
	tl.Text.Result = func(w io.Writer, _ probeOut, _ Render) error { _, err := io.WriteString(w, "stats"); return err }
	MustRegister(r, tl)
	res, err := mcpClient(t, r, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "loss", Arguments: map[string]any{"target": "h"}})
	if err != nil || textOf(res) != "stats\nlost\n" {
		t.Fatalf("%q %v", textOf(res), err)
	}
}

func TestMCPIncludePicksTools(t *testing.T) {
	r := registry(t, nil)
	for _, tt := range []struct {
		name string
		keep bool
	}{{"included", true}, {"left out", false}} {
		t.Run(tt.name, func(t *testing.T) {
			s := MCPServer(r, &mcp.Implementation{Name: "test", Version: "0"}, MCPOptions{
				Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
				Include: func(inf *Info) bool { return tt.keep && inf.Name == "probe" },
			})
			st, ct := mcp.NewInMemoryTransports()
			if _, err := s.Connect(t.Context(), st, nil); err != nil {
				t.Fatal(err)
			}
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil).Connect(t.Context(), ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cs.Close() })
			list, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if (len(list.Tools) == 1) != tt.keep {
				t.Fatalf("tools %+v", list.Tools)
			}
		})
	}
}

type ctxKey struct{}

// A stateless streamable HTTP server runs a tool on the HTTP request's
// context, so a host's middleware can hand the tool per-request values.
func TestMCPStatelessRunsOnTheRequestContext(t *testing.T) {
	r := NewRegistry()
	type in struct {
		X string `json:"x"`
	}
	type out struct {
		Got string `json:"got"`
	}
	if err := Register(r, Tool[in, out, None]{
		Name: "who",
		Run: func(ctx context.Context, _ Call, _ in, _ func(None)) (out, error) {
			v, _ := ctx.Value(ctxKey{}).(string)
			return out{Got: v}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	s := MCPServer(r, &mcp.Implementation{Name: "test", Version: "0"}, MCPOptions{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, req.Header.Get("X-Caller"))))
	}))
	t.Cleanup(hs.Close)
	hc := &http.Client{Transport: headerTransport{"X-Caller", "alice"}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "who", Arguments: map[string]any{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(res.StructuredContent); string(b) != `{"got":"alice"}` {
		t.Fatalf("result %s", b)
	}
}

type headerTransport struct{ k, v string }

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(h.k, h.v)
	return http.DefaultTransport.RoundTrip(req)
}
