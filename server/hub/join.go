package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jarrodb/ritesh/server/link"
)

// Bounds on join tokens.
const (
	// DefaultTokenPrefix starts a join token when Options.TokenPrefix is empty.
	DefaultTokenPrefix = "join_"
	maxTokenTTL        = 366 * 24 * time.Hour
	minTokenTTL        = time.Minute
	maxJoinField       = 64 // location and network, as a joining sensor gives them
)

// A joinError is told to the sensor, as the reason its connection closed.
type joinError struct{ msg string }

func (e joinError) Error() string { return "join: " + e.msg }

// reason is the error as a close reason, which WebSocket caps at 123 bytes.
func (e joinError) reason() string {
	r := e.Error()
	for len(r) > 123 {
		_, n := utf8.DecodeLastRuneInString(r)
		r = r[:len(r)-n]
	}
	return r
}

func refuse(format string, a ...any) error { return joinError{fmt.Sprintf(format, a...)} }

// NewToken makes a join token for tenant: uses sensors may join with it (0
// is any number) until ttl passes. Only its hash is kept: the returned
// Token is the one time its secret is seen.
func (h *Hub) NewToken(ctx context.Context, tenant string, uses int, ttl time.Duration, by string) (Token, error) {
	if h.o.Store == nil {
		return Token{}, ErrNoDatabase
	}
	if tenant == "" || tenant == Public {
		return Token{}, errors.New("join tokens are a tenant's: public's sensors are the operator's")
	}
	if uses < 0 {
		return Token{}, errors.New("uses: want 1 or more, or reusable")
	}
	if ttl < minTokenTTL || ttl > maxTokenTTL {
		return Token{}, fmt.Errorf("ttl %s: want a minute to 366 days", ttl)
	}
	idb := make([]byte, 5)
	secret := make([]byte, 32)
	_, _ = rand.Read(idb)
	_, _ = rand.Read(secret)
	id := strings.ToLower(base32.StdEncoding.EncodeToString(idb))
	sec := base64.RawURLEncoding.EncodeToString(secret)
	x := JoinToken{ID: id, SecretHash: hashSecret(sec), Tenant: tenant, Uses: uses,
		Expires: h.now().Add(ttl).UTC().Truncate(time.Second), By: by}
	if err := h.o.Store.PutJoinToken(ctx, x); err != nil {
		return Token{}, err
	}
	return Token{ID: id, Token: h.tokenPrefix() + id + "_" + sec, Uses: uses, Expires: x.Expires, By: by}, nil
}

// Tokens lists tenant's join tokens in force, without their secrets.
func (h *Hub) Tokens(ctx context.Context, tenant string) ([]Token, error) {
	if h.o.Store == nil {
		return nil, ErrNoDatabase
	}
	l, err := h.o.Store.JoinTokens(ctx, tenant)
	if err != nil {
		return nil, err
	}
	out := make([]Token, 0, len(l))
	for _, x := range l {
		out = append(out, Token{ID: x.ID, Uses: x.Uses, Used: x.Used, Expires: x.Expires, By: x.By})
	}
	return out, nil
}

// ErrNoToken is a token id not among the tenant's.
var ErrNoToken = errors.New("no such join token in your tenant")

// RevokeToken ends tenant's join token id. Sensors that joined with it stay.
func (h *Hub) RevokeToken(ctx context.Context, tenant, id string) error {
	if h.o.Store == nil {
		return ErrNoDatabase
	}
	err := h.o.Store.DeleteJoinToken(ctx, tenant, strings.ToLower(strings.TrimSpace(id)))
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%s: %w", id, ErrNoToken)
	}
	return err
}

// parseToken splits <prefix><id>_<secret>.
func parseToken(s, prefix string) (id, secret string, ok bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
	if !ok {
		return "", "", false
	}
	id, secret, ok = strings.Cut(rest, "_")
	return id, secret, ok && id != "" && secret != ""
}

func hashSecret(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// defaultName names a joining sensor that gave no name, after its key.
func defaultName(fp string) string {
	sum := sha256.Sum256([]byte(fp))
	return "sensor-" + hex.EncodeToString(sum[:4])
}

// join enrolls the sensor with key fp in the tenant of its hello's token.
// A joinError says why not, to the sensor.
func (h *Hub) join(ctx context.Context, fp string, hello link.Hello) (Enrolled, error) {
	if h.o.Store == nil {
		return Enrolled{}, refuse("this hub takes no join tokens")
	}
	// An enrolled key is its sensor, whatever it sent: the hub's list may
	// have missed it while the database was out of reach.
	jctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if x, err := h.o.Store.SensorByKey(jctx, fp); err == nil {
		return h.joined(Enrolled{Name: x.Name, Fingerprint: fp, Location: x.Location, Network: x.Network, Tenant: x.Tenant})
	} else if !errors.Is(err, ErrNotFound) {
		return Enrolled{}, err
	}
	id, secret, ok := parseToken(hello.Join, h.tokenPrefix())
	if !ok {
		return Enrolled{}, refuse("not a join token: it starts %s", h.tokenPrefix())
	}
	name := strings.TrimSpace(hello.Name)
	if name == "" {
		name = defaultName(fp)
	}
	if !validName.MatchString(name) {
		return Enrolled{}, refuse("name %.40q: want 1 to 32 of a-z 0-9 -", name)
	}
	if name == h.self() {
		return Enrolled{}, refuse("name %s is taken: pick another with --name", name)
	}
	// Only a public sensor's name is checked before the token is: the
	// chart's list is not in the database. A tenant's names are told only
	// to a holder of a good token, by the database.
	taken := false
	if !h.do(ctx, func(st *state) {
		e, ok := st.named(name)
		taken = ok && e.Fingerprint != fp && e.tenant() == Public
	}) {
		return Enrolled{}, errors.New("hub stopped")
	}
	if taken {
		return Enrolled{}, refuse("name %s is taken: pick another with --name", name)
	}
	x, err := h.o.Store.Join(jctx, id, hashSecret(secret), Record{Name: name, Fingerprint: fp,
		Location: clip(hello.Location), Network: clip(hello.Network)})
	switch {
	case errors.Is(err, ErrJoinRefused):
		return Enrolled{}, refuse("the token is unknown, revoked, expired, or used up")
	case errors.Is(err, ErrTaken):
		return Enrolled{}, refuse("name %s is taken: pick another with --name", name)
	case err != nil:
		return Enrolled{}, err
	}
	h.o.Log.Info("sensor joined", "name", x.Name, "tenant", x.Tenant, "token", id, "fingerprint", fp)
	return h.joined(Enrolled{Name: x.Name, Fingerprint: fp, Location: x.Location, Network: x.Network, Tenant: x.Tenant})
}

// joined puts e, from the database, in the hub's list.
func (h *Hub) joined(e Enrolled) (Enrolled, error) {
	if !h.do(context.Background(), func(st *state) {
		st.db[e.Fingerprint] = e
		st.gen++
	}) {
		return Enrolled{}, errors.New("hub stopped")
	}
	return e, nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxJoinField {
		return string(r[:maxJoinField])
	}
	return s
}

func (h *Hub) tokenPrefix() string {
	if h.o.TokenPrefix != "" {
		return h.o.TokenPrefix
	}
	return DefaultTokenPrefix
}
