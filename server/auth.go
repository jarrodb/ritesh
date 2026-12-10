package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"
)

const (
	// authEvery is the least time between two rite.auth on a connection.
	authEvery = 10 * time.Second
	// revokeEvery is how often Revoked is asked about an open connection.
	revokeEvery = time.Minute
)

type authParams struct {
	Token *string `json:"token"`
}

type authResult struct {
	// Expires is the new token's expiry in Unix seconds; 0 for never.
	Expires int64 `json:"expires"`
}

// reauthenticate answers rite.auth: a new token for the connection's
// principal. It is checked off the reader, one at a time.
func (c *conn) reauthenticate(id int64, raw json.RawMessage) {
	p, ok := decode[authParams](raw)
	if !ok || p.Token == nil {
		c.reply(id, nil, errInvalidParams)
		return
	}
	now := c.srv.clock.Now()
	c.mu.Lock()
	tooSoon := !c.lastAuth.IsZero() && now.Sub(c.lastAuth) < authEvery
	if !tooSoon {
		c.lastAuth = now
	}
	c.mu.Unlock()
	if tooSoon || !c.authing.CompareAndSwap(false, true) {
		c.reply(id, nil, errRateLimited)
		return
	}
	c.inFlight.Go(func() {
		defer c.authing.Store(false)
		principal, unavailable, err := c.checkToken(*p.Token)
		switch {
		case unavailable:
			c.reply(id, nil, errUnavailable)
			return
		case err != nil:
			c.reply(id, nil, errUnauthorized)
			return
		}
		if principal.ID != c.principal.ID || c.revokedNow(principal.ID) {
			c.log.Warn("rite.auth for another principal, or revoked", slog.String("principal", principal.ID))
			c.close(closeUnauthorized, "unauthorized")
			return
		}
		res := authResult{}
		if !principal.Expires.IsZero() {
			res.Expires = principal.Expires.Unix()
		}
		if !maps.Equal(principal.Attrs, c.principal.Attrs) {
			// Commands were listed for the old attributes: the client
			// connects again and gets the new list.
			c.halted.Store(true)
			c.reply(id, res, nil)
			c.closeAfterQueued(closeReauthenticate, "principal changed")
			return
		}
		c.renewed.Store(&principal.Expires)
		c.srv.sessions.setExpires(c.sess, c, principal.Expires)
		c.armExpiry(principal.Expires)
		c.reply(id, res, nil)
	})
}

// currentPrincipal is the connection's principal with its token's current
// expiry.
func (c *conn) currentPrincipal() Principal {
	p := c.principal
	if t := c.renewed.Load(); t != nil {
		p.Expires = *t
	}
	return p
}

// checkToken authenticates token. unavailable means the provider did not
// answer; an error without it, that the token was refused.
func (c *conn) checkToken(token string) (p Principal, unavailable bool, err error) {
	ctx, cancel := context.WithTimeout(c.ctx, authTimeout)
	defer cancel()
	p, err = c.srv.auth(ctx, token)
	switch {
	case err == nil:
		return p, false, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, errAuthPanic) || errors.Is(err, ErrUnavailable):
		c.log.Error("rite authentication failed to answer", slog.Any("error", err))
		return Principal{}, true, err
	default:
		c.log.Info("rite authentication refused", slog.Any("error", err))
		return Principal{}, false, err
	}
}

// armExpiry closes the connection with 4002 when t passes; zero disarms it.
func (c *conn) armExpiry(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expiry != nil {
		c.expiry.Stop()
		c.expiry = nil
	}
	c.expiryGen++
	if c.down || t.IsZero() {
		return
	}
	gen := c.expiryGen
	c.expiry = c.srv.clock.AfterFunc(max(t.Sub(c.srv.clock.Now()), 0), func() {
		// Under mu, so a renewal cannot rearm between the check and the close.
		c.mu.Lock()
		defer c.mu.Unlock()
		if gen != c.expiryGen {
			return
		}
		c.halted.Store(true)
		c.close(closeReauthenticate, "token expired")
	})
}

// armRevoke asks Revoked about the connection's principal every revokeEvery.
func (c *conn) armRevoke() {
	if c.srv.revoked == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return
	}
	c.revoke = c.srv.clock.AfterFunc(revokeEvery, func() {
		if c.revokedNow(c.principal.ID) {
			c.halted.Store(true)
			c.close(closeUnauthorized, "unauthorized")
			return
		}
		c.armRevoke()
	})
}

func (c *conn) revokedNow(id string) bool {
	ctx, cancel := context.WithTimeout(c.ctx, authTimeout)
	defer cancel()
	return c.srv.isRevoked(ctx, id)
}
