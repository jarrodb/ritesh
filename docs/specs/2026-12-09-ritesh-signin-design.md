# ritesh sign-in

## Goal

One way to sign in and check tokens across ritesh apps. The browser terminal signs in at the operator's OIDC provider with `riteshjs/signin`; MCP agents get their own tokens from the same provider; every ritesh server checks both with `server/oidc`. An app can then drop its own sign-in flow, login sessions, and OAuth server and keep only its policy: what a tenant and a role may do. Apps that keep their own sign-in still work: they pass any token to `remote` as today.

## Constraints

- No database in ritesh. Identity comes from the token and the issuers the operator trusts.
- Providers that issue JWT access tokens for an API audience, allow public clients with PKCE, and answer the token endpoint with CORS. Auth0 with organizations is the first one tested. Opaque access tokens are not supported.
- The core riteshjs bundle does not grow: sign-in is its own entry, `riteshjs/signin`, with its own size budget.
- A static site can use it: sign-in runs in the browser against the provider, with no server callback and no client secret.
- The same validation everywhere; not the same token. A browser token and an agent token are each bound to the resource and scopes their client asked for.
- The OAuth flow comes from a maintained library (`oauth4webapi`), not code of our own.

## Where things are today

- `server.Options.Authenticate` turns the token of `rite.hello` into a `Principal`, once per connection. Nothing checks expiry on an open connection.
- `server/oidc` implements `Authenticate`: trusted issuers from a file, audiences, claim mapping to tenant and attributes, runtime updates. It verifies signed JWTs with go-oidc's verifier and does not tell an ID token from an access token beyond the audience.
- riteshjs `remote` takes `token: () => string | Promise<string>` and calls it on each connection attempt only.
- `server/tool` builds an MCP server; the host owns the transport. Its `Admit` hook sees the principal ID, not the principal.
- Apps that sign people in do it themselves: a server callback, a session cookie, a session table, and, for agents, an OAuth authorization server of their own.

## Design

```mermaid
sequenceDiagram
  participant B as Browser (riteshjs/signin)
  participant P as OIDC provider
  participant S as ritesh server
  B->>S: GET /.well-known/rite-signin
  S-->>B: issuers: client id, audience, scopes
  B->>P: authorize (code, PKCE S256, state, nonce, resource)
  P-->>B: redirect with code, state, iss
  B->>P: token (code, verifier)
  P-->>B: access token, refresh token
  B->>S: rite.hello {token}
  Note over B,S: 60 s before expiry
  B->>P: refresh
  B->>S: rite.auth {token}
  S-->>B: {expires}
```

The work splits into three changes that are reviewed and released apart: the token lifecycle on rite.1, tokens on MCP, and browser sign-in.

### 1. The token lifecycle on rite.1

**Access tokens only, per resource.** `server/oidc` refuses a token whose `typ` header is not `at+jwt` (RFC 9068). An issuer whose provider does not set it opts out with `UntypedAccessTokens: true`, and then every audience it lists must be an API identifier, never a client id; `Validate` refuses one that equals its `Client`. `Authenticator.For(audience, scopes...)` returns an `Authenticate` that accepts only tokens for that audience carrying those scopes. rite.1 and MCP each use their own, so a token for one is refused by the other unless the operator gives both the same audience.

**Expiry.** `Principal` gains `Expires` (zero: none, as for every existing authenticator). The server enforces it on the whole connection: when it passes with no replacement, the connection stops dispatching (a request after that answers `-32001`, checked before each dispatch, not only when the socket closes), then closes with a new code, **4002 reauthenticate** (client retries at once, calling its token callback). Processes end as on any disconnect. hop's bridge detaches, and sessions keep running on their sensors under hop's own rules; ending a revoked person's sessions is hop's lease work, not this change.

**`rite.auth`**, a request, client to server, `{token}`, result `{expires}`:

- The server sends capability `auth` in the `rite.hello` result. A client sends `rite.auth` only to a server that sent it; against an older server it relies on 4002-style reconnects on its own schedule.
- The server checks the token with `Authenticate`, under the same timeout and panic protection as the hello.
- Same principal ID (`[issuer, tenant, subject]` for `server/oidc`) and same attributes: the connection takes the new token and expiry, in both the connection's and the session's principal, under the session's lock. The result carries the new expiry.
- Same ID, different attributes (a role granted or removed): the server stops dispatching, writes the result, then closes with 4002 once the queued replies are written, so the client reconnects and gets the commands the new principal may see. Running processes end with the connection.
- A resume with a new token replaces the session's principal (same ID, under the session's lock), so `Session.Principal()` never returns attributes from an earlier token.
- A different ID closes with 4001. A refused token answers error `-32001` and the connection keeps its current token until it expires. Provider unavailable answers `-32003`; the client retries before expiry.
- At most one `rite.auth` in flight and one per 10 seconds per connection; more answer `-32029`.

**Revocation.** Short access tokens bound how long a removed member keeps access: 10 minutes is the documented default. Whether a refresh is refused after removal depends on the provider. An app that needs sooner sets the hook from the hop spec, `Revoked(ctx, key) (bool, error)`, with the principal ID as key; the server calls it on `rite.hello`, on `rite.auth`, and once a minute per connection; a revoked hello or auth closes with 4001. An error from the hook is logged and counts as not revoked.

**Client.** `remote` takes, besides `token`, an `auth` object: `{ token(): Promise<string>, subscribe(fn: (state: { token: string, expires: number } | undefined) => void): () => void }`. The `auth` owns refreshing; `remote` follows it. On a new token it sends `rite.auth` to a server with capability `auth`, or reconnects to one without. On `undefined` (signed out) it disconnects and does not retry. On 4002 it reconnects with `auth.token()`.

### 2. Tokens on MCP

Built on the MCP Go SDK's `auth` package, which `server/tool` already depends on:

- `server/signin.MCP(handler, opts)` wraps the streamable HTTP handler in the SDK's `RequireBearerToken`, with a verifier from `Authenticator.For(mcpAudience)` that returns `TokenInfo` (scopes, expiry, `UserID` as the principal ID, the principal in `Extra`). The SDK answers 401 with `resource_metadata` and 403 `insufficient_scope` at the transport boundary, before a request reaches a tool.
- `Authorize(ctx, Principal, *http.Request) error`, an optional hook, runs in the same wrapper on every request; an error is 403. That is where an app checks tenant and role for MCP as a whole. `server/tool`'s `Admit` keeps deciding per tool call and gets the principal from the request's `TokenInfo`, read per request, not from the session's start.
- A stateful MCP session is bound to the `UserID` that opened it (the SDK's session binding); another principal's token on it is refused.
- Every request carries a context that ends at the token's expiry, so a stream or a tool call outlives its token by no more than the request takes to notice: the stream closes and the client reconnects with a fresh token.
- Provider unavailable is 503.
- `ProtectedResourceMetadataHandler` from the SDK serves `/.well-known/oauth-protected-resource/<path>` (RFC 9728, path-aware): `resource` from the server's configured public origin, never from request headers; `authorization_servers`, the issuers marked for agents; `scopes_supported`; `bearer_methods_supported: ["header"]`.
- Agents register with the provider: preregistered clients, or dynamic client registration where the provider offers it. They send the resource indicator (RFC 8707) so their tokens are bound to this server. ritesh runs no authorization server.

### 3. Browser sign-in: `riteshjs/signin`

**Configuration.** `server/oidc.Issuer` gains a `signin` block: `client` (the public browser client id, never one of `audiences`), `audience` (the one the browser requests, one of `audiences`), `scopes` (default `openid profile offline_access`), and `organization` (the parameter name, `organization` for Auth0). `server/signin.Config` serves `GET /.well-known/rite-signin` with those fields for issuers that have the block, read from the current configuration on each request, readable from any origin. An issuer without it is trusted for tokens but not offered for sign-in.

**Flow**, built on `oauth4webapi`:

- `signin({ server })` reads `/.well-known/rite-signin` (https only) and the issuer's discovery document, checked against the issuer URL.
- `auth.login({ issuer, organization })` stores one transaction in `sessionStorage` (issuer, random `state`, `nonce`, PKCE verifier, redirect URI, expiry 10 minutes) and redirects with `resource` set to the audience.
- On return it accepts only a pending, unexpired transaction whose `state` matches, checks `iss` in the response (RFC 9207) against the transaction's issuer, exchanges the code once, deletes the transaction, and removes `code` and `state` from the URL with `history.replaceState`.
- `auth.token()` returns the access token, refreshing 60 seconds before expiry, with the refresh token kept where `storage` says (see Decisions). Refreshes are serialized: one in flight, shared by callers. A refused refresh clears the tokens and calls `onChange` signed out.
- `auth.logout()` disposes the remotes that use it (closing their sockets), revokes the refresh token at the provider's revocation endpoint when it has one, clears the tokens, then goes to the end-session endpoint. A failed revocation does not stop the sign-out.
- `auth.principal` gives the claims the app shows; `auth.subscribe` gives each new token and its expiry, and `undefined` on sign-out, as `remote` expects.

```ts
const auth = await signin({ server: "https://hub.example" })
remote({ at: "/hub", url: "wss://hub.example/rite", auth })
```

**Commands**, optional, `commands(auth)` from `riteshjs/signin`: `login [organization]`, `logout`, `whoami`.

**Claims.** `server/oidc.Issuer.Claims` maps claims to attributes, as now. The docs carry the Auth0 setup: an API (the audience, RFC 9068 tokens), a single page application with refresh token rotation and reuse detection, organizations (`org_id` as tenant), a post-login Action adding roles under a namespaced claim, and agent clients.

## Not in scope

- Running an authorization server or issuing tokens in ritesh.
- Managing members, roles, or organizations: the provider's API, called by an app's own commands.
- Server-side sessions and cookies.
- Elevation (`sudo`) and continuing a command after a sign-in redirect.
- Ending hop sessions on revocation: hop leases.

## Phases

1. Token lifecycle: access-token checks in `server/oidc`, `Principal.Expires`, 4002, `rite.auth`, the revocation hook, riteshjs `remote` `auth`; schema, conformance traces, tests for expiry, a changed role, a different subject, and an unavailable provider.
2. MCP: `server/signin.MCP` on the SDK's bearer middleware, `Authorize`, the principal per request in `Admit`, session binding, expiry on streams, protected resource metadata.
3. Browser sign-in: `riteshjs/signin` entry and size budget, `/.well-known/rite-signin`, the commands; tests against a test provider, including a wrong state, a wrong issuer, a replayed code, and a refused refresh.
4. Docs: Auth0 setup, a generic provider, and moving an app from its own sign-in.

## Decisions

<<<<<<< claude (2026-12-09)
The refresh token lives in `sessionStorage`, with rotation and reuse detection at the provider: a reload keeps the sign-in and closing the tab ends it.
||| user (2026-12-10)
Refresh tokens for long sign-ins, or configurable.
=======
`signin({ storage })` picks where the refresh token lives: `"local"` (default: signed in across tabs and restarts), `"session"` (until the tab closes), or `"memory"` (until reload). How long a sign-in lasts is the provider's refresh token lifetime (for Auth0, its absolute and inactivity lifetimes, set per application), not ritesh's. Rotation and reuse detection at the provider are required: a stolen refresh token is refused once the real one is used. Access tokens stay short (10 minutes), so revocation still takes effect within one refresh. Script injected into the page can read any of the three; the page's content security policy is the defense.
>>>>>>> resolved
- Tokens from the provider, checked by `server/oidc`, over sessions run by each app: one check for the terminal and MCP, and no session state to keep.
- Sign-in in the browser with PKCE over a server callback: it works for a static site and needs no client secret.
- A changed role reconnects (4002) over updating a live connection: commands are listed at hello, and a reconnect lists them again with no new protocol.
- The server serves the sign-in configuration over the app passing it to `signin`: a client follows the server's issuers as they change.
- The sign-in configuration is readable from any origin, not only the server's allowed origins: it holds public client ids only.
- The browser sends both `resource` (RFC 8707) and `audience`: Auth0 reads `audience`, and providers ignore parameters they do not know.
- Tabs sharing `"local"` storage refresh under a Web Lock and reread the stored refresh token first: with rotation, two tabs spending the same refresh token would trip reuse detection and sign the person out.
- The test provider for `riteshjs/signin` runs in the vitest suite, over an injected `fetch`, not as a Go server: the browser job has no Go, and `oauth4webapi` does the protocol either way.
- The Auth0 setup ships as an OpenTofu file that prints the server's oidc config, over console steps: it is applied the same way each time, and `tofu validate` checks it against the provider's schema.
