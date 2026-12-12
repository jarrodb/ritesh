package oidc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
)

// Config lists the issuers an Authenticator trusts.
type Config struct {
	Issuers []Issuer `json:"issuers"`
}

// Issuer is one trusted OIDC issuer.
type Issuer struct {
	// Issuer is the issuer identifier. A token's iss claim must equal it
	// exactly, trailing slash included. It must be an https URL; http is
	// allowed only for a loopback host.
	Issuer string `json:"issuer"`
	// Audiences lists the accepted aud values. A token must name at least
	// one. It must not be empty.
	Audiences []string `json:"audiences"`
	// JWKSURI, when set, is where the signing keys are fetched, and discovery
	// is skipped.
	JWKSURI string `json:"jwks_uri,omitempty"`
	// Algorithms lists the accepted signing algorithms. Empty means RS256 and
	// ES256. Symmetric algorithms and none are refused.
	Algorithms []string `json:"algorithms,omitempty"`
	// Tenant names the claim that carries the tenant, such as Auth0's org_id.
	// When set, a token without a string in that claim is refused. When empty,
	// the issuer is one tenant and the tenant attribute is empty.
	Tenant string `json:"tenant,omitempty"`
	// Claims maps principal attribute names to claim paths. A path names a
	// claim, or walks into objects with dots; a claim whose name contains
	// dots, such as https://example.com/roles, is matched whole first.
	// Strings are copied, lists of strings are joined with spaces, and other
	// values are encoded as JSON. A claim that is absent sets no attribute.
	Claims map[string]string `json:"claims,omitempty"`
	// UntypedAccessTokens accepts tokens without the at+jwt type (RFC 9068),
	// for a provider that does not set it. Every audience must then name an
	// API, never a client: an ID token's audience is its client, and it
	// would pass as an access token.
	UntypedAccessTokens bool `json:"untyped_access_tokens,omitempty"`
	// Signin offers the issuer for sign-in in the browser (riteshjs/signin).
	// Nil: its tokens are trusted, and no sign-in is offered.
	Signin *Signin `json:"signin,omitempty"`
}

// Signin is how a browser signs in at an issuer: a public client with PKCE.
type Signin struct {
	// Client is the public client's ID. It must not be one of Audiences.
	Client string `json:"client"`
	// Audience is the API the browser asks a token for. It must be one of
	// Audiences.
	Audience string `json:"audience"`
	// Scopes asked for. Empty: openid, profile, and offline_access.
	Scopes []string `json:"scopes,omitempty"`
	// Organization names the authorization parameter that picks an
	// organization, such as Auth0's "organization". Empty: none is offered.
	Organization string `json:"organization,omitempty"`
}

var defaultSigninScopes = []string{"openid", "profile", "offline_access"}

var defaultAlgorithms = []string{"RS256", "ES256"}

var asymmetric = map[string]bool{
	"RS256": true, "RS384": true, "RS512": true,
	"PS256": true, "PS384": true, "PS512": true,
	"ES256": true, "ES384": true, "ES512": true,
	"EdDSA": true,
}

// Attribute names every principal carries. Claims cannot map onto them.
const (
	AttrIssuer  = "iss"
	AttrSubject = "sub"
	AttrTenant  = "tenant"
	// AttrScope holds the token's scopes, space separated; absent when it
	// has none.
	AttrScope = "scope"
)

// Load reads a Config from a JSON file. Unknown fields are an error, so a
// misspelled setting is not silently ignored.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return Config{}, err
	}
	return Parse(data)
}

// Parse decodes and validates a Config from JSON.
func Parse(data []byte) (Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("oidc: config: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("oidc: config: trailing data")
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Validate reports the first problem with the config.
func (c Config) Validate() error {
	seen := map[string]bool{}
	for i, is := range c.Issuers {
		if err := is.validate(); err != nil {
			return fmt.Errorf("oidc: issuer %d (%q): %w", i, is.Issuer, err)
		}
		if seen[is.Issuer] {
			return fmt.Errorf("oidc: issuer %q is listed twice", is.Issuer)
		}
		seen[is.Issuer] = true
	}
	return nil
}

func (is Issuer) validate() error {
	if err := checkURL(is.Issuer); err != nil {
		return fmt.Errorf("issuer: %w", err)
	}
	if is.JWKSURI != "" {
		if err := checkURL(is.JWKSURI); err != nil {
			return fmt.Errorf("jwks_uri: %w", err)
		}
	}
	if len(is.Audiences) == 0 {
		return errors.New("audiences is empty")
	}
	if slices.Contains(is.Audiences, "") {
		return errors.New("audiences has an empty value")
	}
	for _, a := range is.Algorithms {
		if !asymmetric[a] {
			return fmt.Errorf("algorithm %q is not an accepted asymmetric algorithm", a)
		}
	}
	if s := is.Signin; s != nil {
		switch {
		case s.Client == "":
			return errors.New("signin: client is empty")
		case slices.Contains(is.Audiences, s.Client):
			return errors.New("signin: client is one of audiences, so its ID tokens would pass as access tokens")
		case !slices.Contains(is.Audiences, s.Audience):
			return errors.New("signin: audience is not one of audiences")
		case len(s.Scopes) > 0 && !slices.Contains(s.Scopes, "openid"):
			return errors.New("signin: scopes must include openid")
		}
	}
	for name, path := range is.Claims {
		switch {
		case name == "" || path == "":
			return errors.New("claims has an empty name or path")
		case name == AttrIssuer || name == AttrSubject || name == AttrTenant || name == AttrScope:
			return fmt.Errorf("claims cannot set the %q attribute", name)
		}
	}
	return nil
}

func (is Issuer) algorithms() []string {
	if len(is.Algorithms) == 0 {
		return defaultAlgorithms
	}
	return is.Algorithms
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch {
	case u.Host == "":
		return errors.New("not an absolute URL")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return errors.New("must not carry user info, a query, or a fragment")
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && loopback(u.Hostname()):
		return nil
	}
	return errors.New("must be https, or http to a loopback host")
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
