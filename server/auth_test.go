package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// clockStart is when a fakeClock starts.
var clockStart = time.Unix(1_800_000_000, 0)

func expiringAuth(_ context.Context, token string) (Principal, error) {
	admin := map[string]string{"role": "admin"}
	switch token {
	case "a1":
		return Principal{ID: "alice", Attrs: admin, Expires: clockStart.Add(time.Minute)}, nil
	case "a2":
		return Principal{ID: "alice", Attrs: admin, Expires: clockStart.Add(5 * time.Minute)}, nil
	case "a-member":
		return Principal{ID: "alice", Attrs: map[string]string{"role": "member"}, Expires: clockStart.Add(5 * time.Minute)}, nil
	case "b":
		return Principal{ID: "bob"}, nil
	case "down":
		return Principal{}, fmt.Errorf("identity provider: %w", ErrUnavailable)
	}
	return Principal{}, errors.New("unknown token")
}

func authHarness(t *testing.T, revoked func(context.Context, string) (bool, error)) *harness {
	return newHarness(t, func(o *Options) {
		o.Authenticate = expiringAuth
		o.Revoked = revoked
	}, func(s *Server) {
		s.Command(Command{Name: "expires", Summary: "e", Usage: "expires", Run: func(_ context.Context, p *Proc) int {
			_, _ = fmt.Fprint(p.Stdout, p.Principal.Expires.Unix())
			return 0
		}})
	})
}

func TestAuthCapability(t *testing.T) {
	h := authHarness(t, nil)
	_, res := h.connectAs("b", "")
	caps, _ := res["capabilities"].([]any)
	if !slices.Contains(caps, any(CapAuth)) {
		t.Fatalf("capabilities %v, want %q", caps, CapAuth)
	}
}

func TestAuthExpiry(t *testing.T) {
	h := authHarness(t, nil)
	c, _ := h.connectAs("a1", "")
	h.clock.awaitTimer(t, time.Minute)
	h.clock.advance(time.Minute)
	c.wantCloseReason(closeReauthenticate, "token expired")
}

func TestAuthReplacesToken(t *testing.T) {
	h := authHarness(t, nil)
	c, _ := h.connectAs("a1", "")
	h.clock.awaitTimer(t, time.Minute)
	res := c.call("rite.auth", msg{"token": "a2"})
	if got := int64(res["expires"].(float64)); got != clockStart.Add(5*time.Minute).Unix() {
		t.Fatalf("expires %d", got)
	}
	c.start(1, "expires")
	if out := c.notification("proc.stdout"); out["data"] != fmt.Sprint(clockStart.Add(5*time.Minute).Unix()) {
		t.Fatalf("a command saw expiry %v, want the new token's", out["data"])
	}
	c.notification("proc.exit")
	// The first token's expiry no longer ends the connection.
	h.clock.awaitTimer(t, 5*time.Minute)
	h.clock.advance(time.Minute)
	c.sync()
	h.clock.advance(4 * time.Minute)
	c.wantCloseReason(closeReauthenticate, "token expired")
}

func TestAuthChangedAttributes(t *testing.T) {
	h := authHarness(t, nil)
	c, _ := h.connectAs("a1", "")
	c.call("rite.auth", msg{"token": "a-member"})
	c.wantCloseReason(closeReauthenticate, "principal changed")
}

func TestAuthOtherPrincipal(t *testing.T) {
	h := authHarness(t, nil)
	c, _ := h.connectAs("a1", "")
	c.request("rite.auth", msg{"token": "b"})
	c.wantClose(closeUnauthorized)
}

func TestAuthErrors(t *testing.T) {
	for _, tc := range []struct {
		token string
		code  int
	}{
		{"nope", codeUnauthorized},
		{"down", codeUnavailable},
	} {
		t.Run(tc.token, func(t *testing.T) {
			h := authHarness(t, nil)
			c, _ := h.connectAs("a1", "")
			e := c.callErr("rite.auth", msg{"token": tc.token})
			if int(e["code"].(float64)) != tc.code {
				t.Fatalf("error %v, want code %d", e, tc.code)
			}
			// The connection goes on with its token.
			c.sync()
		})
	}
}

func TestAuthRateLimited(t *testing.T) {
	h := authHarness(t, nil)
	c, _ := h.connectAs("a1", "")
	c.call("rite.auth", msg{"token": "a2"})
	if e := c.callErr("rite.auth", msg{"token": "a2"}); int(e["code"].(float64)) != codeRateLimited {
		t.Fatalf("error %v, want rate limited", e)
	}
	h.clock.advance(authEvery)
	c.call("rite.auth", msg{"token": "a2"})
}

func TestAuthRevoked(t *testing.T) {
	var revoked atomic.Bool
	check := func(_ context.Context, id string) (bool, error) {
		if id == "bob" && revoked.Load() {
			return true, nil
		}
		return false, nil
	}

	t.Run("at hello", func(t *testing.T) {
		h := authHarness(t, check)
		revoked.Store(true)
		defer revoked.Store(false)
		c := h.dial(nil)
		c.request("rite.hello", helloParamsFor("b", ""))
		c.wantClose(closeUnauthorized)
	})
	t.Run("on the minute", func(t *testing.T) {
		h := authHarness(t, check)
		c, _ := h.connectAs("b", "")
		h.clock.awaitTimer(t, revokeEvery)
		h.clock.advance(revokeEvery)
		h.clock.awaitTimer(t, revokeEvery)
		c.sync()
		revoked.Store(true)
		defer revoked.Store(false)
		h.clock.advance(revokeEvery)
		c.wantClose(closeUnauthorized)
	})
}

func TestAuthResumeTakesNewAttributes(t *testing.T) {
	var sess atomic.Value
	h := newHarness(t, func(o *Options) { o.Authenticate = expiringAuth }, func(s *Server) {
		s.OnSession(func(s Session) { sess.Store(s) })
	})
	c, res := h.connectAs("a2", "")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	h.awaitHandled(1)
	h.connectAs("a-member", res["session"].(string))
	if got := sess.Load().(Session).Principal().Attrs["role"]; got != "member" {
		t.Fatalf("role after resume %q, want member", got)
	}
}
