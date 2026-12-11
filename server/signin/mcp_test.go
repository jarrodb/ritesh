package signin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jarrodb/ritesh/server"
	"github.com/jarrodb/ritesh/server/oidc"
	"github.com/jarrodb/ritesh/server/tool"
)

const resource = "https://hub.example/mcp"

var expires = time.Now().Add(time.Hour).Truncate(time.Second)

// tokens maps a bearer token to the principal it names; "down" is a
// provider that did not answer.
func tokens(_ context.Context, tok string) (server.Principal, error) {
	switch tok {
	case "down":
		return server.Principal{}, server.ErrUnavailable
	case "member", "admin", "noscope":
		scope := "mcp"
		if tok == "noscope" {
			scope = ""
		}
		return server.Principal{
			ID:      "alice",
			Attrs:   map[string]string{"role": tok, oidc.AttrScope: scope},
			Expires: expires,
		}, nil
	case "anon":
		return server.Principal{Attrs: map[string]string{oidc.AttrScope: "mcp"}}, nil
	case "bob":
		return server.Principal{ID: "bob", Attrs: map[string]string{oidc.AttrScope: "mcp"}, Expires: expires}, nil
	}
	return server.Principal{}, errors.New("bad token")
}

func options() MCPOptions {
	return MCPOptions{
		Authenticate:         tokens,
		Resource:             resource,
		AuthorizationServers: []string{"https://id.example/"},
		Scopes:               []string{"mcp"},
	}
}

func get(t *testing.T, h http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestMCPStatus(t *testing.T) {
	refuse := options()
	refuse.Authorize = func(_ context.Context, p server.Principal, _ *http.Request) error {
		if p.Attrs["role"] != "admin" {
			return errors.New("admins only")
		}
		return nil
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	tests := []struct {
		name  string
		o     MCPOptions
		token string
		code  int
		www   string
	}{
		{"no token", options(), "", http.StatusUnauthorized, `resource_metadata="https://hub.example/.well-known/oauth-protected-resource/mcp"`},
		{"refused token", options(), "forged", http.StatusUnauthorized, "resource_metadata="},
		{"no principal ID", options(), "anon", http.StatusUnauthorized, "resource_metadata="},
		{"provider down", options(), "down", http.StatusServiceUnavailable, ""},
		{"missing scope", options(), "noscope", http.StatusForbidden, `Bearer error="insufficient_scope", resource_metadata=`},
		{"Authorize refuses", refuse, "member", http.StatusForbidden, `error="insufficient_scope"`},
		{"Authorize allows", refuse, "admin", http.StatusNoContent, ""},
		{"accepted", options(), "member", http.StatusNoContent, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := get(t, MCP(ok, tt.o), tt.token)
			if w.Code != tt.code {
				t.Fatalf("status %d, want %d: %s", w.Code, tt.code, w.Body)
			}
			if got := w.Header().Get("WWW-Authenticate"); !strings.Contains(got, tt.www) {
				t.Errorf("WWW-Authenticate %q, want %q in it", got, tt.www)
			}
			if strings.Contains(w.Body.String(), "bad token") {
				t.Errorf("body tells the client why: %s", w.Body)
			}
			if tt.code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
				t.Error("503 without Retry-After")
			}
		})
	}
}

// An Authenticate that does not answer in time is the provider being down.
func TestMCPAuthenticateTimeout(t *testing.T) {
	o := options()
	o.Authenticate = func(ctx context.Context, _ string) (server.Principal, error) {
		<-ctx.Done()
		return server.Principal{}, ctx.Err()
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer slow")
	w := httptest.NewRecorder()
	MCP(http.NotFoundHandler(), o).ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
}

func TestMCPRequestContext(t *testing.T) {
	var got server.Principal
	var deadline time.Time
	h := MCP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = Principal(r.Context())
		deadline, _ = r.Context().Deadline()
	}), options())
	if w := get(t, h, "admin"); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if got.ID != "alice" || got.Attrs["role"] != "admin" {
		t.Errorf("principal %+v", got)
	}
	if !deadline.Equal(expires) {
		t.Errorf("deadline %v, want the token's expiry %v", deadline, expires)
	}
}

func TestMetadata(t *testing.T) {
	for in, want := range map[string]string{
		"https://hub.example/mcp":     "https://hub.example/.well-known/oauth-protected-resource/mcp",
		"https://hub.example/mcp/":    "https://hub.example/.well-known/oauth-protected-resource/mcp",
		"https://hub.example":         "https://hub.example/.well-known/oauth-protected-resource",
		"https://hub.example/a?b=c#d": "https://hub.example/.well-known/oauth-protected-resource/a",
		"https://hub.example/a%2Fb":   "https://hub.example/.well-known/oauth-protected-resource/a%2Fb",
	} {
		if got := MetadataURL(in); got != want {
			t.Errorf("MetadataURL(%q) = %q, want %q", in, got, want)
		}
	}
	w := httptest.NewRecorder()
	Metadata(options()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	var md struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
		Bearer               []string `json:"bearer_methods_supported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &md); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if md.Resource != resource || len(md.AuthorizationServers) != 1 || md.Scopes[0] != "mcp" || md.Bearer[0] != "header" {
		t.Errorf("metadata %+v", md)
	}
}

// A tool call sees the principal of its own request: a role granted mid
// session reaches Admit on the next call, and another principal's token on
// the session is refused.
func TestMCPCallerPerRequest(t *testing.T) {
	r := tool.NewRegistry()
	var mu sync.Mutex
	var roles []string
	var deadline time.Time
	r.Hooks.Admit = func(_ context.Context, c tool.Call) error {
		mu.Lock()
		defer mu.Unlock()
		roles = append(roles, c.Principal+":"+c.Caller.Attrs["role"])
		return nil
	}
	tool.MustRegister(r, tool.Tool[struct{}, struct{}, tool.None]{
		Name: "noop",
		Run: func(ctx context.Context, _ tool.Call, _ struct{}, _ func(tool.None)) (struct{}, error) {
			mu.Lock()
			defer mu.Unlock()
			deadline, _ = ctx.Deadline()
			return struct{}{}, nil
		},
	})
	s := tool.MCPServer(r, &mcp.Implementation{Name: "test", Version: "0"}, tool.MCPOptions{Caller: Caller})
	hs := httptest.NewServer(MCP(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil), options()))
	t.Cleanup(hs.Close)

	var token atomic.Value
	token.Store("member")
	hc := &http.Client{Transport: bearer{&token}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	call := func() error {
		_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "noop", Arguments: map[string]any{}})
		return err
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	token.Store("admin")
	if err := call(); err != nil {
		t.Fatal(err)
	}
	token.Store("bob")
	if err := call(); err == nil {
		t.Error("another principal's token was accepted on alice's session")
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(roles, ",") != "alice:member,alice:admin" {
		t.Errorf("Admit saw %v", roles)
	}
	if !deadline.Equal(expires) {
		t.Errorf("tool deadline %v, want the token's expiry %v", deadline, expires)
	}
}

type bearer struct{ token *atomic.Value }

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token.Load().(string))
	return http.DefaultTransport.RoundTrip(req)
}
