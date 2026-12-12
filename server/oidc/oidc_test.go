package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"

	"github.com/jarrodb/ritesh/server"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// testIssuer serves discovery and a JWKS over TLS, and signs tokens.
type testIssuer struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// keys are published; signer signs with the key named kid.
	keys      []jose.JSONWebKey
	private   map[string]any
	discovery atomic.Int32
	jwks      atomic.Int32
	// down makes every request answer 503.
	down atomic.Bool
	// truncate makes the JWKS body break off after its first bytes.
	truncate atomic.Bool
	// issuerOverride, when set, is the issuer the discovery document claims.
	issuerOverride string
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	ti := &testIssuer{t: t, private: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		ti.discovery.Add(1)
		if ti.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		iss := ti.issuer()
		if ti.issuerOverride != "" {
			iss = ti.issuerOverride
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss, "jwks_uri": ti.srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		ti.jwks.Add(1)
		if ti.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if ti.truncate.Load() {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"keys":[`))
			return
		}
		ti.mu.Lock()
		defer ti.mu.Unlock()
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: ti.keys})
	})
	mux.HandleFunc("/maintenance", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>back soon</html>"))
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, _ *http.Request) {
		// Valid JSON up to the cut, so only the size says it is broken.
		_, _ = w.Write([]byte(`{"keys":[],"pad":"` + strings.Repeat("x", maxDocument) + `"}`))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/jwks", http.StatusFound)
	})
	ti.srv = httptest.NewTLSServer(mux)
	t.Cleanup(ti.srv.Close)
	ti.addRSA("k1")
	return ti
}

func (ti *testIssuer) issuer() string { return ti.srv.URL + "/" }

func (ti *testIssuer) addRSA(kid string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		ti.t.Fatal(err)
	}
	ti.publish(kid, key, &key.PublicKey, "RS256")
}

func (ti *testIssuer) addEC(kid string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		ti.t.Fatal(err)
	}
	ti.publish(kid, key, &key.PublicKey, "ES256")
}

func (ti *testIssuer) publish(kid string, private, public any, alg string) {
	ti.mu.Lock()
	defer ti.mu.Unlock()
	ti.private[kid] = private
	ti.keys = append(ti.keys, jose.JSONWebKey{Key: public, KeyID: kid, Algorithm: alg, Use: "sig"})
}

func (ti *testIssuer) sign(kid string, alg jose.SignatureAlgorithm, claims map[string]any) string {
	ti.t.Helper()
	ti.mu.Lock()
	key := ti.private[kid]
	ti.mu.Unlock()
	return signWith(ti.t, alg, key, kid, claims)
}

func signWith(t *testing.T, alg jose.SignatureAlgorithm, key any, kid string, claims map[string]any) string {
	t.Helper()
	return signTyped(t, "at+jwt", alg, key, kid, claims)
}

func signTyped(t *testing.T, typ jose.ContentType, alg jose.SignatureAlgorithm, key any, kid string, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key},
		(&jose.SignerOptions{}).WithType(typ).WithHeader("kid", kid))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := josejwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// claims returns valid claims for ti, with overrides applied; a nil override
// deletes the claim.
func (ti *testIssuer) claims(over map[string]any) map[string]any {
	c := map[string]any{
		"iss": ti.issuer(),
		"sub": "auth0|alice",
		"aud": []string{"https://hop.example.com", "https://example.us.auth0.com/userinfo"},
		"exp": now.Add(10 * time.Minute).Unix(),
		"iat": now.Add(-time.Minute).Unix(),
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
			continue
		}
		c[k] = v
	}
	return c
}

func (ti *testIssuer) config(mod func(*Issuer)) Issuer {
	is := Issuer{Issuer: ti.issuer(), Audiences: []string{"https://hop.example.com"}}
	if mod != nil {
		mod(&is)
	}
	return is
}

func newAuth(t *testing.T, ti *testIssuer, issuers ...Issuer) *Authenticator {
	t.Helper()
	a, err := New(Config{Issuers: issuers}, Options{Client: ti.srv.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAuthenticate(t *testing.T) {
	ti := newTestIssuer(t)
	ti.addEC("e1")
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	auth0 := ti.config(func(is *Issuer) {
		is.Tenant = "org_id"
		is.Claims = map[string]string{
			"permissions": "permissions",
			"settings":    "https://hop.example.com/settings",
			"roles":       "realm_access.roles",
			"email":       "email",
		}
	})
	tests := []struct {
		name    string
		token   func() string
		wantErr string
		check   func(t *testing.T, p server.Principal)
	}{
		{"valid", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{
				"org_id":                           "org_123",
				"permissions":                      []string{"ssh:prod:deploy", "hop:hosts"},
				"https://hop.example.com/settings": map[string]any{"tenant": map[string]any{"idle": "24h"}},
				"realm_access":                     map[string]any{"roles": []string{"ops"}},
			}))
		}, "", func(t *testing.T, p server.Principal) {
			if want := ID(ti.issuer(), "org_123", "auth0|alice"); p.ID != want {
				t.Errorf("ID %q, want %q", p.ID, want)
			}
			want := map[string]string{
				"iss": ti.issuer(), "sub": "auth0|alice", "tenant": "org_123",
				"permissions": "ssh:prod:deploy hop:hosts",
				"settings":    `{"tenant":{"idle":"24h"}}`,
				"roles":       "ops",
			}
			if len(p.Attrs) != len(want) {
				t.Errorf("attrs %v, want %v", p.Attrs, want)
			}
			for k, v := range want {
				if p.Attrs[k] != v {
					t.Errorf("attr %s = %q, want %q", k, p.Attrs[k], v)
				}
			}
		}},
		{"ES256", func() string {
			return ti.sign("e1", jose.ES256, ti.claims(map[string]any{"org_id": "org_123"}))
		}, "", nil},
		{"wrong audience", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"org_id": "o", "aud": "https://other"}))
		}, "audience", nil},
		{"expired", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"org_id": "o", "exp": now.Add(-time.Second).Unix()}))
		}, "expired", nil},
		{"no tenant", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(nil))
		}, "no org_id", nil},
		{"tenant not a string", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"org_id": 7}))
		}, "no org_id", nil},
		{"no subject", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"org_id": "o", "sub": nil}))
		}, "subject", nil},
		{"untrusted issuer", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"iss": "https://evil.example.com/"}))
		}, "not trusted", nil},
		{"no issuer", func() string {
			return ti.sign("k1", jose.RS256, ti.claims(map[string]any{"iss": nil}))
		}, "no issuer", nil},
		{"signed by an unpublished key", func() string {
			return signWith(t, jose.RS256, other, "k1", ti.claims(map[string]any{"org_id": "o"}))
		}, "signature", nil},
		{"HS256 with the issuer as secret", func() string {
			return signWith(t, jose.HS256, []byte("0123456789abcdef0123456789abcdef"), "k1", ti.claims(map[string]any{"org_id": "o"}))
		}, "malformed", nil},
		{"not a JWT", func() string { return "hello" }, "malformed", nil},
	}
	a := newAuth(t, ti, auth0)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := a.Authenticate(context.Background(), tt.token())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err %v, want %q", err, tt.wantErr)
				}
				if errors.Is(err, server.ErrUnavailable) {
					t.Errorf("a refused token reported as unavailable: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, p)
			}
		})
	}
	if n := ti.discovery.Load(); n != 1 {
		t.Errorf("discovery fetched %d times, want 1", n)
	}
}

func TestIssuersDoNotCollide(t *testing.T) {
	a1, a2 := newTestIssuer(t), newTestIssuer(t)
	client := a1.srv.Client()
	pool := client.Transport.(*http.Transport).TLSClientConfig.RootCAs
	pool.AddCert(a2.srv.Certificate())
	a, err := New(Config{Issuers: []Issuer{a1.config(nil), a2.config(nil)}}, Options{Client: client, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := a.Authenticate(context.Background(), a1.sign("k1", jose.RS256, a1.claims(nil)))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := a.Authenticate(context.Background(), a2.sign("k1", jose.RS256, a2.claims(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if p1.ID == p2.ID {
		t.Errorf("same sub at two issuers shares ID %q", p1.ID)
	}
	// A token from issuer 1 signed with issuer 2's key is refused.
	if _, err := a.Authenticate(context.Background(), a2.sign("k1", jose.RS256, a1.claims(nil))); err == nil {
		t.Error("cross-issuer key accepted")
	}
}

func TestKeyRotation(t *testing.T) {
	ti := newTestIssuer(t)
	a := newAuth(t, ti, ti.config(nil))
	if _, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil))); err != nil {
		t.Fatal(err)
	}
	ti.addRSA("k2")
	if _, err := a.Authenticate(context.Background(), ti.sign("k2", jose.RS256, ti.claims(nil))); err != nil {
		t.Fatalf("rotated key refused: %v", err)
	}
	if n := ti.jwks.Load(); n != 2 {
		t.Errorf("jwks fetched %d times, want 2", n)
	}
}

func TestUnavailable(t *testing.T) {
	t.Run("discovery down, then retried after a pause", func(t *testing.T) {
		ti := newTestIssuer(t)
		clock := now
		a, err := New(Config{Issuers: []Issuer{ti.config(nil)}}, Options{Client: ti.srv.Client(), Now: func() time.Time { return clock }})
		if err != nil {
			t.Fatal(err)
		}
		ti.down.Store(true)
		tok := ti.sign("k1", jose.RS256, ti.claims(map[string]any{"exp": now.Add(time.Hour).Unix()}))
		for range 3 {
			if _, err := a.Authenticate(context.Background(), tok); !errors.Is(err, server.ErrUnavailable) {
				t.Fatalf("err %v, want ErrUnavailable", err)
			}
		}
		if n := ti.discovery.Load(); n != 1 {
			t.Errorf("discovery fetched %d times during the pause, want 1", n)
		}
		ti.down.Store(false)
		clock = now.Add(discoveryRetry)
		if _, err := a.Authenticate(context.Background(), tok); err != nil {
			t.Fatalf("after recovery: %v", err)
		}
	})
	t.Run("keys down", func(t *testing.T) {
		ti := newTestIssuer(t)
		a := newAuth(t, ti, ti.config(func(is *Issuer) { is.JWKSURI = ti.srv.URL + "/jwks" }))
		ti.down.Store(true)
		_, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil)))
		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("err %v, want ErrUnavailable", err)
		}
		if n := ti.discovery.Load(); n != 0 {
			t.Errorf("discovery fetched %d times with jwks_uri set", n)
		}
	})
	t.Run("keys body breaks off", func(t *testing.T) {
		ti := newTestIssuer(t)
		a := newAuth(t, ti, ti.config(func(is *Issuer) { is.JWKSURI = ti.srv.URL + "/jwks" }))
		ti.truncate.Store(true)
		_, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil)))
		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("err %v, want ErrUnavailable", err)
		}
	})
	t.Run("keys over the size limit", func(t *testing.T) {
		ti := newTestIssuer(t)
		a := newAuth(t, ti, ti.config(func(is *Issuer) { is.JWKSURI = ti.srv.URL + "/huge" }))
		_, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil)))
		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("err %v, want ErrUnavailable", err)
		}
	})
	t.Run("the transport refuses a document over the size limit", func(t *testing.T) {
		ti := newTestIssuer(t)
		var failures failureCount
		tr := countingTransport{base: ti.srv.Client().Transport, failures: &failures}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ti.srv.URL+"/huge", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatal("an oversized document came back as a response")
		}
		if failures.n.Load() != 1 {
			t.Errorf("failures %d, want 1", failures.n.Load())
		}
	})
	t.Run("keys are a maintenance page", func(t *testing.T) {
		ti := newTestIssuer(t)
		a := newAuth(t, ti, ti.config(func(is *Issuer) { is.JWKSURI = ti.srv.URL + "/maintenance" }))
		_, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil)))
		if !errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("err %v, want ErrUnavailable", err)
		}
	})
	t.Run("caller gives up", func(t *testing.T) {
		ti := newTestIssuer(t)
		a := newAuth(t, ti, ti.config(nil))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := a.Authenticate(ctx, ti.sign("k1", jose.RS256, ti.claims(nil)))
		if !errors.Is(err, server.ErrUnavailable) && err != nil {
			t.Fatalf("err %v, want ErrUnavailable or success", err)
		}
	})
	t.Run("discovery names another issuer", func(t *testing.T) {
		ti := newTestIssuer(t)
		ti.issuerOverride = "https://elsewhere.example.com/"
		a := newAuth(t, ti, ti.config(nil))
		_, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil)))
		if err == nil || errors.Is(err, server.ErrUnavailable) {
			t.Fatalf("err %v, want a refusal", err)
		}
	})
}

func TestRedirectedKeys(t *testing.T) {
	ti := newTestIssuer(t)
	a := newAuth(t, ti, ti.config(func(is *Issuer) { is.JWKSURI = ti.srv.URL + "/moved" }))
	if _, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(nil))); err != nil {
		t.Fatalf("redirected jwks_uri: %v", err)
	}
}

func TestConfigIsCopied(t *testing.T) {
	ti := newTestIssuer(t)
	cfg := ti.config(func(is *Issuer) { is.Claims = map[string]string{"email": "email"} })
	a := newAuth(t, ti, cfg)
	cfg.Audiences[0] = "changed"
	cfg.Claims["email"] = "sub"
	p, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(map[string]any{"email": "a@example.com"})))
	if err != nil {
		t.Fatalf("caller's later edit reached the authenticator: %v", err)
	}
	if p.Attrs["email"] != "a@example.com" {
		t.Errorf("email attr %q", p.Attrs["email"])
	}
}

func TestUpdate(t *testing.T) {
	ti := newTestIssuer(t)
	a := newAuth(t, ti, ti.config(nil))
	tok := ti.sign("k1", jose.RS256, ti.claims(nil))
	if _, err := a.Authenticate(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	// An unchanged entry keeps its cache.
	if err := a.Update(Config{Issuers: []Issuer{ti.config(nil)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if n := ti.discovery.Load(); n != 1 {
		t.Errorf("discovery fetched %d times across an unchanged update, want 1", n)
	}
	// A changed entry applies at once.
	if err := a.Update(Config{Issuers: []Issuer{ti.config(func(is *Issuer) { is.Audiences = []string{"other"} })}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(context.Background(), tok); err == nil {
		t.Error("token accepted after its audience was removed")
	}
	// A removed issuer admits no one.
	if err := a.Update(Config{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(context.Background(), tok); !errors.Is(err, ErrUntrusted) {
		t.Errorf("err %v, want ErrUntrusted", err)
	}
	// An invalid config changes nothing.
	if err := a.Update(Config{Issuers: []Issuer{{Issuer: "http://example.com/"}}}); err == nil {
		t.Error("invalid config accepted")
	}
	if got := a.Issuers(); len(got) != 0 {
		t.Errorf("issuers %v after a refused update", got)
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		name, json, wantErr string
	}{
		{"valid", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"],"tenant":"org_id","claims":{"permissions":"permissions"}}]}`, ""},
		{"loopback http", `{"issuers":[{"issuer":"http://127.0.0.1:5556/dex","audiences":["x"]}]}`, ""},
		{"empty", `{"issuers":[]}`, ""},
		{"unknown field", `{"issuers":[{"issuer":"https://a.example.com/","audience":["x"]}]}`, "unknown field"},
		{"no audiences", `{"issuers":[{"issuer":"https://a.example.com/"}]}`, "audiences is empty"},
		{"plain http", `{"issuers":[{"issuer":"http://a.example.com/","audiences":["x"]}]}`, "https"},
		{"relative", `{"issuers":[{"issuer":"a.example.com","audiences":["x"]}]}`, "absolute"},
		{"symmetric", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"],"algorithms":["HS256"]}]}`, "HS256"},
		{"none", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"],"algorithms":["none"]}]}`, "none"},
		{"claim over sub", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"],"claims":{"sub":"email"}}]}`, "sub"},
		{"signin", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["https://api"],"signin":{"client":"spa","audience":"https://api","organization":"organization"}}]}`, ""},
		{"signin without client", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["https://api"],"signin":{"audience":"https://api"}}]}`, "client is empty"},
		{"signin client as audience", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["https://api","spa"],"signin":{"client":"spa","audience":"https://api"}}]}`, "client is one of audiences"},
		{"signin audience not trusted", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["https://api"],"signin":{"client":"spa","audience":"https://other"}}]}`, "audience is not one of audiences"},
		{"signin without openid", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["https://api"],"signin":{"client":"spa","audience":"https://api","scopes":["offline_access"]}}]}`, "openid"},
		{"twice", `{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"]},{"issuer":"https://a.example.com/","audiences":["y"]}]}`, "twice"},
		{"trailing", `{"issuers":[]} {}`, "trailing"},
		{"stray brace", `{"issuers":[]}}`, "trailing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.json))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "issuers.json")
	if err := os.WriteFile(path, []byte(`{"issuers":[{"issuer":"https://a.example.com/","audiences":["x"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Issuers) != 1 || c.Issuers[0].Audiences[0] != "x" {
		t.Errorf("loaded %+v", c)
	}
}

func TestLookup(t *testing.T) {
	claims := map[string]any{
		"https://example.com/roles": []any{"a"},
		"realm_access":              map[string]any{"roles": []any{"b"}},
		"a.b":                       map[string]any{"c": "dotted"},
	}
	tests := map[string]any{
		"https://example.com/roles": []any{"a"},
		"realm_access.roles":        []any{"b"},
		"a.b.c":                     "dotted",
		"realm_access.missing":      nil,
		"missing":                   nil,
	}
	for path, want := range tests {
		got, _ := json.Marshal(lookup(claims, path))
		w, _ := json.Marshal(want)
		if string(got) != string(w) {
			t.Errorf("lookup(%q) = %s, want %s", path, got, w)
		}
	}
}

func TestAccessTokens(t *testing.T) {
	ti := newTestIssuer(t)
	key := func() any { ti.mu.Lock(); defer ti.mu.Unlock(); return ti.private["k1"] }()
	idToken := signTyped(t, "JWT", jose.RS256, key, "k1", ti.claims(nil))
	strict := newAuth(t, ti, ti.config(nil))
	untyped := newAuth(t, ti, ti.config(func(is *Issuer) { is.UntypedAccessTokens = true }))
	scoped := func(over map[string]any) string { return ti.sign("k1", jose.RS256, ti.claims(over)) }
	tests := []struct {
		name string
		auth func(context.Context, string) (server.Principal, error)
		tok  string
		ok   bool
	}{
		{"untyped refused", strict.Authenticate, idToken, false},
		{"untyped allowed", untyped.Authenticate, idToken, true},
		{"for its audience", strict.For("https://hop.example.com"), scoped(nil), true},
		{"for another audience", strict.For("https://mcp.example.com"), scoped(nil), false},
		{"scope string", strict.For("https://hop.example.com", "ssh"), scoped(map[string]any{"scope": "openid ssh"}), true},
		{"scp list", strict.For("https://hop.example.com", "ssh"), scoped(map[string]any{"scp": []string{"ssh"}}), true},
		{"scope missing", strict.For("https://hop.example.com", "ssh"), scoped(map[string]any{"scope": "openid"}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := tt.auth(context.Background(), tt.tok)
			if (err == nil) != tt.ok {
				t.Fatalf("err %v, want ok %v", err, tt.ok)
			}
			if tt.ok && !p.Expires.Equal(now.Add(10*time.Minute)) {
				t.Errorf("expires %v, want %v", p.Expires, now.Add(10*time.Minute))
			}
		})
	}
}

func TestScopeAttr(t *testing.T) {
	ti := newTestIssuer(t)
	a := newAuth(t, ti, ti.config(nil))
	tests := []struct {
		name string
		over map[string]any
		want string
	}{
		{"scope string", map[string]any{"scope": "openid ssh"}, "openid ssh"},
		{"scp list, sorted", map[string]any{"scp": []string{"ssh", "mcp", "ssh"}}, "mcp ssh"},
		{"scp entry with a space dropped", map[string]any{"scp": []string{"ssh", "a b"}}, "ssh"},
		{"none", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := a.Authenticate(context.Background(), ti.sign("k1", jose.RS256, ti.claims(tt.over)))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := p.Attrs[AttrScope]; got != tt.want || ok != (tt.want != "") {
				t.Errorf("scope attr %q (%v), want %q", got, ok, tt.want)
			}
		})
	}
}

func TestSigninIssuers(t *testing.T) {
	a, err := New(Config{Issuers: []Issuer{
		{Issuer: "https://b.example.com/", Audiences: []string{"api"}, Signin: &Signin{Client: "spa", Audience: "api", Scopes: []string{"openid"}, Organization: "organization"}},
		{Issuer: "https://a.example.com/", Audiences: []string{"api"}, Signin: &Signin{Client: "spa2", Audience: "api"}},
		{Issuer: "https://c.example.com/", Audiences: []string{"api"}},
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := a.SigninIssuers()
	want := []SigninIssuer{
		{Issuer: "https://a.example.com/", Signin: Signin{Client: "spa2", Audience: "api", Scopes: []string{"openid", "profile", "offline_access"}}},
		{Issuer: "https://b.example.com/", Signin: Signin{Client: "spa", Audience: "api", Scopes: []string{"openid"}, Organization: "organization"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	got[0].Scopes[0] = "changed"
	if a.SigninIssuers()[0].Scopes[0] != "openid" {
		t.Error("SigninIssuers returned shared scopes")
	}
}
