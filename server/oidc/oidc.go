// Package oidc authenticates rite.1 connections with OIDC access tokens from
// issuers the operator trusts. An Authenticator's Authenticate method is a
// server.Options.Authenticate.
//
// The token's iss claim picks the issuer; an issuer not listed is refused
// before any network call. Discovery and the issuer's signing keys are
// fetched on first use and cached, and keys are fetched again when a token
// names a key ID not yet seen. The issuer list can be replaced while serving
// with Update.
//
// Only access tokens pass: the token's type must be at+jwt (RFC 9068) unless
// the issuer sets UntypedAccessTokens. The principal's Expires is the
// token's exp, so the server closes the connection when it passes.
package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/sync/singleflight"

	"github.com/jarrodb/ritesh/server"
)

// ErrUntrusted means the token's issuer is not in the config.
var ErrUntrusted = errors.New("oidc: issuer is not trusted")

// discoveryRetry is how long a failed discovery is remembered before the
// next token for that issuer tries again.
const discoveryRetry = 30 * time.Second

// Options configures an Authenticator.
type Options struct {
	// Client fetches discovery documents and keys. Nil uses the default
	// transport. A client without a timeout is given one of 10 seconds, so a
	// provider that stops answering cannot stall discovery for good.
	Client *http.Client
	// Now is the clock for token expiry. Nil uses time.Now.
	Now func() time.Time
}

// Authenticator verifies tokens against a set of trusted issuers.
type Authenticator struct {
	client *http.Client
	now    func() time.Time
	// issuers is replaced whole by Update; a snapshot is never changed.
	issuers atomic.Pointer[map[string]*issuer]
	update  sync.Mutex
}

// New returns an Authenticator for cfg. It makes no network calls.
func New(cfg Config, opts Options) (*Authenticator, error) {
	a := &Authenticator{client: opts.Client, now: opts.Now}
	if a.client == nil {
		a.client = &http.Client{}
	}
	if a.now == nil {
		a.now = time.Now
	}
	if err := a.Update(cfg); err != nil {
		return nil, err
	}
	return a, nil
}

// Update replaces the trusted issuers. An issuer whose entry is unchanged
// keeps its cached discovery and keys. Principals already admitted are not
// affected; the next Authenticate call uses the new list.
func (a *Authenticator) Update(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	a.update.Lock()
	defer a.update.Unlock()
	old := map[string]*issuer{}
	if p := a.issuers.Load(); p != nil {
		old = *p
	}
	next := make(map[string]*issuer, len(cfg.Issuers))
	for _, c := range cfg.Issuers {
		if prev, ok := old[c.Issuer]; ok && reflect.DeepEqual(prev.cfg, c) {
			next[c.Issuer] = prev
			continue
		}
		c.Audiences = slices.Clone(c.Audiences)
		c.Algorithms = slices.Clone(c.Algorithms)
		c.Claims = maps.Clone(c.Claims)
		if c.Signin != nil {
			si := *c.Signin
			si.Scopes = slices.Clone(si.Scopes)
			c.Signin = &si
		}
		is := &issuer{cfg: c, now: a.now}
		is.client = is.failures.client(a.client)
		next[c.Issuer] = is
	}
	a.issuers.Store(&next)
	return nil
}

// Issuers returns the identifiers of the trusted issuers, sorted.
func (a *Authenticator) Issuers() []string {
	m := *a.issuers.Load()
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// SigninIssuer is an issuer offered for sign-in.
type SigninIssuer struct {
	Issuer string
	Signin
}

// SigninIssuers returns the issuers offered for sign-in, sorted, with the
// default scopes filled in. The result is a copy.
func (a *Authenticator) SigninIssuers() []SigninIssuer {
	var out []SigninIssuer
	for _, is := range *a.issuers.Load() {
		if is.cfg.Signin == nil {
			continue
		}
		s := *is.cfg.Signin
		s.Scopes = slices.Clone(s.Scopes)
		if len(s.Scopes) == 0 {
			s.Scopes = slices.Clone(defaultSigninScopes)
		}
		out = append(out, SigninIssuer{Issuer: is.cfg.Issuer, Signin: s})
	}
	slices.SortFunc(out, func(a, b SigninIssuer) int { return strings.Compare(a.Issuer, b.Issuer) })
	return out
}

// Authenticate verifies token and returns its principal. The principal's ID
// encodes the issuer, tenant, and subject, so principals of two issuers never
// share an ID. An error wrapping server.ErrUnavailable means the issuer could
// not be reached and the token was not judged.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (server.Principal, error) {
	return a.authenticate(ctx, token, "", nil)
}

// For returns an Authenticate that also requires the token to be for
// audience and to carry scopes, so a token for one resource is refused by
// another. Scopes are read from scope (space separated) or scp (a list).
func (a *Authenticator) For(audience string, scopes ...string) func(context.Context, string) (server.Principal, error) {
	scopes = slices.Clone(scopes)
	return func(ctx context.Context, token string) (server.Principal, error) {
		return a.authenticate(ctx, token, audience, scopes)
	}
}

func (a *Authenticator) authenticate(ctx context.Context, token, audience string, scopes []string) (server.Principal, error) {
	iss, err := unverifiedIssuer(token)
	if err != nil {
		return server.Principal{}, err
	}
	is, ok := (*a.issuers.Load())[iss]
	if !ok {
		return server.Principal{}, fmt.Errorf("%w: %q", ErrUntrusted, iss)
	}
	p, claims, err := is.authenticate(ctx, token)
	if err != nil {
		return server.Principal{}, err
	}
	if audience != "" && !slices.Contains(audiences(claims), audience) {
		return server.Principal{}, fmt.Errorf("oidc: %s: token is not for %q", iss, audience)
	}
	granted := grantedScopes(claims)
	for _, s := range scopes {
		if !slices.Contains(granted, s) {
			return server.Principal{}, fmt.Errorf("oidc: %s: token lacks scope %q", iss, s)
		}
	}
	return p, nil
}

func audiences(claims map[string]any) []string {
	switch v := claims["aud"].(type) {
	case string:
		return []string{v}
	case []any:
		return strs(v)
	}
	return nil
}

func grantedScopes(claims map[string]any) []string {
	if s, ok := claims["scope"].(string); ok {
		return strings.Fields(s)
	}
	if l, ok := claims["scp"].([]any); ok {
		// A scope has no spaces (RFC 6749, 3.3); one that does would read
		// as two once joined into AttrScope.
		return slices.DeleteFunc(strs(l), func(s string) bool { return s == "" || strings.ContainsFunc(s, unicode.IsSpace) })
	}
	return nil
}

func strs(l []any) []string {
	out := make([]string, 0, len(l))
	for _, v := range l {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// accessTokenType reports whether the token's type is at+jwt (RFC 9068).
// It is read after Verify, so the header is the signed one.
func accessTokenType(token string) bool {
	tok, err := josejwt.ParseSigned(token, allAlgorithms)
	if err != nil || len(tok.Headers) == 0 {
		return false
	}
	typ, _ := tok.Headers[0].ExtraHeaders[jose.HeaderType].(string)
	return strings.EqualFold(typ, "at+jwt") || strings.EqualFold(typ, "application/at+jwt")
}

// ID returns the principal ID Authenticate gives the person with this
// issuer, tenant, and subject.
func ID(iss, tenant, sub string) string {
	b, _ := json.Marshal([3]string{iss, tenant, sub})
	return string(b)
}

func unverifiedIssuer(token string) (string, error) {
	tok, err := josejwt.ParseSigned(token, allAlgorithms)
	if err != nil {
		return "", fmt.Errorf("oidc: malformed token: %w", err)
	}
	var c struct {
		Issuer string `json:"iss"`
	}
	if err := tok.UnsafeClaimsWithoutVerification(&c); err != nil {
		return "", fmt.Errorf("oidc: malformed token: %w", err)
	}
	if c.Issuer == "" {
		return "", errors.New("oidc: token has no issuer")
	}
	return c.Issuer, nil
}

var allAlgorithms = func() []jose.SignatureAlgorithm {
	var algs []jose.SignatureAlgorithm
	for a := range asymmetric {
		algs = append(algs, jose.SignatureAlgorithm(a))
	}
	return algs
}()

type issuer struct {
	cfg      Issuer
	client   *http.Client
	failures failureCount
	now      func() time.Time

	group singleflight.Group
	mu    sync.Mutex
	// verifier is set once discovery succeeds.
	verifier *gooidc.IDTokenVerifier
	// failed and failure remember the last failed discovery.
	failed  time.Time
	failure error
}

func (is *issuer) authenticate(ctx context.Context, token string) (server.Principal, map[string]any, error) {
	v, err := is.load(ctx)
	if err != nil {
		return server.Principal{}, nil, err
	}
	before := is.failures.n.Load()
	idt, err := v.Verify(ctx, token)
	if err == nil && !is.cfg.UntypedAccessTokens && !accessTokenType(token) {
		return server.Principal{}, nil, fmt.Errorf("oidc: %s: not an access token (typ is not at+jwt)", is.cfg.Issuer)
	}
	if err != nil {
		// A key fetch that failed during this call means the token was not
		// judged. A concurrent call's failure can be counted here too; that
		// only turns a refusal into a retry.
		if is.failures.n.Load() != before {
			return server.Principal{}, nil, fmt.Errorf("%w: %s: keys: %w", server.ErrUnavailable, is.cfg.Issuer, err)
		}
		return server.Principal{}, nil, fmt.Errorf("oidc: %s: %w", is.cfg.Issuer, err)
	}
	if !slices.ContainsFunc(idt.Audience, func(aud string) bool { return slices.Contains(is.cfg.Audiences, aud) }) {
		return server.Principal{}, nil, fmt.Errorf("oidc: %s: audience %q not accepted", is.cfg.Issuer, idt.Audience)
	}
	if idt.Subject == "" {
		return server.Principal{}, nil, fmt.Errorf("oidc: %s: token has no subject", is.cfg.Issuer)
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		return server.Principal{}, nil, fmt.Errorf("oidc: %s: claims: %w", is.cfg.Issuer, err)
	}
	tenant := ""
	if is.cfg.Tenant != "" {
		t, _ := lookup(claims, is.cfg.Tenant).(string)
		if t == "" {
			return server.Principal{}, nil, fmt.Errorf("oidc: %s: token has no %s", is.cfg.Issuer, is.cfg.Tenant)
		}
		tenant = t
	}
	attrs := map[string]string{AttrIssuer: idt.Issuer, AttrSubject: idt.Subject, AttrTenant: tenant}
	// Sorted, so a refresh listing the same scopes keeps the same attributes.
	if s := grantedScopes(claims); len(s) > 0 {
		slices.Sort(s)
		attrs[AttrScope] = strings.Join(slices.Compact(s), " ")
	}
	for name, path := range is.cfg.Claims {
		if v, ok := attr(lookup(claims, path)); ok {
			attrs[name] = v
		}
	}
	return server.Principal{ID: ID(idt.Issuer, tenant, idt.Subject), Attrs: attrs, Expires: idt.Expiry}, claims, nil
}

// load returns the issuer's verifier, running discovery once. Concurrent
// callers share one discovery, which is not cancelled by any caller's
// context; each caller stops waiting when its own context ends.
func (is *issuer) load(ctx context.Context) (*gooidc.IDTokenVerifier, error) {
	is.mu.Lock()
	v, failed, failure := is.verifier, is.failed, is.failure
	is.mu.Unlock()
	switch {
	case v != nil:
		return v, nil
	case !failed.IsZero() && is.now().Sub(failed) < discoveryRetry:
		return nil, failure
	}
	ch := is.group.DoChan("", func() (any, error) {
		is.mu.Lock()
		v, failed, failure := is.verifier, is.failed, is.failure
		is.mu.Unlock()
		switch {
		case v != nil:
			return v, nil
		case !failed.IsZero() && is.now().Sub(failed) < discoveryRetry:
			return nil, failure
		}
		v, err := is.discover(context.WithoutCancel(ctx))
		is.mu.Lock()
		defer is.mu.Unlock()
		if err != nil {
			is.failed, is.failure = is.now(), err
			return nil, err
		}
		is.verifier = v
		return v, nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*gooidc.IDTokenVerifier), nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %s: discovery: %w", server.ErrUnavailable, is.cfg.Issuer, ctx.Err())
	}
}

func (is *issuer) discover(ctx context.Context) (*gooidc.IDTokenVerifier, error) {
	ctx = gooidc.ClientContext(ctx, is.client)
	jwks := is.cfg.JWKSURI
	if jwks == "" {
		p, err := gooidc.NewProvider(ctx, is.cfg.Issuer)
		var mismatch *gooidc.IssuerMismatchError
		switch {
		case errors.As(err, &mismatch):
			return nil, fmt.Errorf("oidc: %s: discovery: %w", is.cfg.Issuer, err)
		case err != nil:
			return nil, fmt.Errorf("%w: %s: discovery: %w", server.ErrUnavailable, is.cfg.Issuer, err)
		}
		var doc struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := p.Claims(&doc); err != nil {
			return nil, fmt.Errorf("oidc: %s: discovery: %w", is.cfg.Issuer, err)
		}
		if err := checkURL(doc.JWKSURI); err != nil {
			return nil, fmt.Errorf("oidc: %s: discovery: jwks_uri: %w", is.cfg.Issuer, err)
		}
		jwks = doc.JWKSURI
	}
	return gooidc.NewVerifier(is.cfg.Issuer, gooidc.NewRemoteKeySet(ctx, jwks), &gooidc.Config{
		// The audience is checked against the whole list after Verify.
		SkipClientIDCheck:    true,
		SupportedSigningAlgs: is.cfg.algorithms(),
		Now:                  is.now,
	}), nil
}

// fetchTimeout bounds each request of a client given without a timeout.
const fetchTimeout = 10 * time.Second

// maxDocument bounds a discovery document or key set.
const maxDocument = 1 << 20

// failureCount counts the requests of one issuer's client that failed: a
// transport error, a status of 400 or more, a body that broke off, ran past
// maxDocument, or is not JSON (a maintenance page). go-oidc formats key
// fetch errors with %v, so the count, not the error, tells a provider outage
// from a bad token. Redirects are left to the client.
type failureCount struct{ n atomic.Uint64 }

func (f *failureCount) client(c *http.Client) *http.Client {
	cp := *c
	if cp.Timeout == 0 {
		cp.Timeout = fetchTimeout
	}
	base := cp.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	cp.Transport = countingTransport{base: base, failures: f}
	return &cp
}

type countingTransport struct {
	base     http.RoundTripper
	failures *failureCount
}

func (t countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		t.failures.n.Add(1)
		return nil, err
	}
	if resp.StatusCode >= 300 {
		if resp.StatusCode >= 400 {
			t.failures.n.Add(1)
		}
		return resp, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	_ = resp.Body.Close()
	if err != nil || len(body) > maxDocument || !json.Valid(body) {
		t.failures.n.Add(1)
	}
	if err != nil {
		return nil, err
	}
	if len(body) > maxDocument {
		return nil, fmt.Errorf("%s: document over %d bytes", r.URL.Redacted(), maxDocument)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

// lookup finds path in claims. A key equal to the whole remaining path wins;
// otherwise the path is split at a dot, trying the longest prefix first.
func lookup(claims map[string]any, path string) any {
	if v, ok := claims[path]; ok {
		return v
	}
	for i := strings.LastIndexByte(path, '.'); i > 0; i = strings.LastIndexByte(path[:i], '.') {
		if m, ok := claims[path[:i]].(map[string]any); ok {
			if v := lookup(m, path[i+1:]); v != nil {
				return v
			}
		}
	}
	return nil
}

func attr(v any) (string, bool) {
	switch v := v.(type) {
	case nil:
		return "", false
	case string:
		return v, true
	case []any:
		parts := make([]string, 0, len(v))
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				b, err := json.Marshal(v)
				return string(b), err == nil
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " "), true
	}
	b, err := json.Marshal(v)
	return string(b), err == nil
}
