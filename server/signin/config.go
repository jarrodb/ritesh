package signin

import (
	"encoding/json"
	"net/http"

	"github.com/jarrodb/ritesh/server/oidc"
)

// ConfigPath is where Config is served.
const ConfigPath = "/.well-known/rite-signin"

// Issuer is one issuer in the sign-in configuration riteshjs/signin reads.
type Issuer struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Audience string   `json:"audience"`
	Scopes   []string `json:"scopes"`
	// Organization names the authorization parameter that picks an
	// organization; absent when none is offered.
	Organization string `json:"organization,omitempty"`
}

// Config serves the issuers a browser may sign in at, read from a on each
// request so it follows Update. The document holds public client IDs only,
// so any origin may read it.
func Config(a *oidc.Authenticator) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		doc := struct {
			Issuers []Issuer `json:"issuers"`
		}{Issuers: []Issuer{}}
		for _, is := range a.SigninIssuers() {
			doc.Issuers = append(doc.Issuers, Issuer{
				Issuer:       is.Issuer,
				ClientID:     is.Client,
				Audience:     is.Audience,
				Scopes:       is.Scopes,
				Organization: is.Organization,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-cache")
		_ = json.NewEncoder(w).Encode(doc)
	})
}
