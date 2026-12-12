package signin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jarrodb/ritesh/server/oidc"
)

func TestConfig(t *testing.T) {
	a, err := oidc.New(oidc.Config{Issuers: []oidc.Issuer{
		{Issuer: "https://id.example/", Audiences: []string{"https://hub.example"}, Signin: &oidc.Signin{Client: "spa", Audience: "https://hub.example", Organization: "organization"}},
		{Issuer: "https://agents.example/", Audiences: []string{"https://hub.example"}},
	}}, oidc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := Config(a)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, ConfigPath, nil))
	if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("status %d, headers %v", w.Code, w.Header())
	}
	want := `{"issuers":[{"issuer":"https://id.example/","client_id":"spa","audience":"https://hub.example","scopes":["openid","profile","offline_access"],"organization":"organization"}]}`
	if mustCompact(t, w.Body.String()) != mustCompact(t, want) {
		t.Errorf("document %s\nwant %s", w.Body, want)
	}

	// It follows Update.
	if err := a.Update(oidc.Config{}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, ConfigPath, nil))
	if w.Body.String() != "{\"issuers\":[]}\n" {
		t.Errorf("after Update: %s", w.Body)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, ConfigPath, nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
}

func mustCompact(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}
