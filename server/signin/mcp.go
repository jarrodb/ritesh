// Package signin puts ritesh's token checks in front of HTTP endpoints. MCP
// wraps a streamable MCP handler: the bearer token on every request is
// checked with the same Authenticate a rite.1 server uses, and agents find
// where to sign in from the protected resource metadata (RFC 9728).
package signin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/jarrodb/ritesh/server"
	"github.com/jarrodb/ritesh/server/oidc"
)

// MCPOptions configure MCP.
type MCPOptions struct {
	// Authenticate checks a bearer token, as oidc's For(audience) does with
	// the MCP endpoint's own audience. Required.
	Authenticate func(ctx context.Context, token string) (server.Principal, error)
	// Resource is the endpoint's canonical URI, such as
	// https://hub.example/mcp, from configuration and never from a request's
	// headers. Required.
	Resource string
	// AuthorizationServers are the issuers agents sign in at.
	AuthorizationServers []string
	// Scopes a token must carry, and that the metadata offers.
	Scopes []string
	// Authorize, when set, says whether the principal may use the endpoint
	// at all; an error is 403. Per tool decisions belong in the tool
	// registry's Admit.
	Authorize func(ctx context.Context, p server.Principal, r *http.Request) error
	// Logger receives why tokens were refused; clients are told only that
	// they were. Nil discards it.
	Logger *slog.Logger
}

// MCP returns h behind bearer tokens. A missing or refused token is 401 with
// the metadata's URL, a missing scope or an Authorize error is 403, and an
// identity provider that did not answer is 503. A request's context ends
// when its token expires, so a stream does not outlive it.
func MCP(h http.Handler, o MCPOptions) http.Handler {
	if o.Authenticate == nil || o.Resource == "" {
		panic("signin: MCP needs Authenticate and Resource")
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	// The SDK writes a verifier's error into the response body.
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		ctx, cancel := context.WithTimeout(ctx, authTimeout)
		defer cancel()
		p, err := o.Authenticate(ctx, token)
		if err == nil && p.ID == "" {
			err = errors.New("principal has no ID")
		}
		switch {
		case errors.Is(err, server.ErrUnavailable) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			log.Warn("signin: provider unavailable", "err", err)
			unavailable(ctx)
			return nil, errUnavailable
		case err != nil:
			log.Info("signin: token refused", "err", err)
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			Scopes:     strings.Fields(p.Attrs[oidc.AttrScope]),
			Expiration: p.Expires,
			UserID:     p.ID,
			Extra:      map[string]any{principalKeyName: p},
		}, nil
	}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		p, _ := Principal(ctx)
		if !p.Expires.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, p.Expires)
			defer cancel()
		}
		r = r.WithContext(ctx)
		if o.Authorize != nil {
			if err := o.Authorize(ctx, p, r); err != nil {
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
	protected := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: MetadataURL(o.Resource),
		Scopes:              o.Scopes,
		// Authenticate already refused expired tokens; a provider may issue
		// none that expire.
		AllowMissingExpiration: true,
	})(inner)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := &state{}
		r = r.WithContext(context.WithValue(r.Context(), stateKey{}, st))
		protected.ServeHTTP(&statusWriter{ResponseWriter: w, st: st}, r)
	})
}

const principalKeyName = "ritesh.principal"

var errUnavailable = errors.New("identity provider unavailable")

// authTimeout bounds Authenticate, as rite.1's hello does.
const authTimeout = 10 * time.Second

// Principal returns the principal of an MCP request MCP let through.
func Principal(ctx context.Context) (server.Principal, bool) {
	return fromInfo(auth.TokenInfoFromContext(ctx))
}

// Caller returns the principal of a tool call, read from the call's own
// request, not from the session's first. It fits tool.MCPOptions.Caller.
func Caller(req *mcp.CallToolRequest) server.Principal {
	if req == nil || req.Extra == nil {
		return server.Principal{}
	}
	p, _ := fromInfo(req.Extra.TokenInfo)
	return p
}

func fromInfo(ti *auth.TokenInfo) (server.Principal, bool) {
	if ti == nil {
		return server.Principal{}, false
	}
	p, ok := ti.Extra[principalKeyName].(server.Principal)
	return p, ok
}

// MetadataURL is where Metadata is served for resource: the well-known path
// with the resource's path after it (RFC 9728, section 3.1).
func MetadataURL(resource string) string {
	u, err := url.Parse(resource)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + strings.TrimSuffix(u.EscapedPath(), "/")
}

// Metadata returns the protected resource metadata handler, to route at
// the path of MetadataURL(o.Resource).
func Metadata(o MCPOptions) http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               o.Resource,
		AuthorizationServers:   o.AuthorizationServers,
		ScopesSupported:        o.Scopes,
		BearerMethodsSupported: []string{"header"},
	})
}

// state carries, from the verifier to the response, that the provider did
// not answer: the SDK answers 500 for any error but a refused token.
type state struct{ unavailable bool }

type stateKey struct{}

func unavailable(ctx context.Context) {
	if st, ok := ctx.Value(stateKey{}).(*state); ok {
		st.unavailable = true
	}
}

type statusWriter struct {
	http.ResponseWriter
	st *state
}

func (w *statusWriter) WriteHeader(code int) {
	switch {
	case code == http.StatusInternalServerError && w.st.unavailable:
		w.Header().Set("Retry-After", "5")
		code = http.StatusServiceUnavailable
	case code == http.StatusForbidden:
		// The SDK's scope challenge carries no error code (RFC 6750, 3.1).
		if c := w.Header().Get("WWW-Authenticate"); strings.HasPrefix(c, "Bearer ") && !strings.Contains(c, "error=") {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", `+strings.TrimPrefix(c, "Bearer "))
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
