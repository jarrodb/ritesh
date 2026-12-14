# Sign-in

People sign in at the operator's OIDC provider from the browser with `riteshjs/signin`. Agents get their own tokens from the same provider for MCP. The server checks both with `server/oidc`. ritesh keeps no users, sessions, or secrets: identity comes from the access token and the issuers the server trusts.

```mermaid
flowchart LR
  B[Browser<br>riteshjs/signin] -- PKCE --> P[OIDC provider]
  A[MCP agent] -- PKCE --> P
  B -- rite.1 token --> S[ritesh server<br>server/oidc]
  A -- bearer token --> S
  S -- keys --> P
```

Sections: [Auth0 with OpenTofu](#auth0-with-opentofu), [the server](#the-server), [the browser](#the-browser), [another provider](#another-provider), and [moving an app off its own sign-in](#moving-an-app-off-its-own-sign-in). Design: [specs/2026-12-09-ritesh-signin-design.md](specs/2026-12-09-ritesh-signin-design.md).

## Auth0 with OpenTofu

[`examples/auth0/main.tf`](../examples/auth0/main.tf) sets up an Auth0 tenant and prints the server's oidc config. It makes:

| Resource | What it is for |
|---|---|
| API `var.api` | the terminal's audience. RFC 9068 tokens (`typ: at+jwt`), 10 minute lifetime, refresh tokens allowed |
| API `var.mcp` | the MCP endpoint's audience, named by its URL, the `resource` agents send |
| SPA client | the browser: public (no secret), authorization code and refresh token grants, rotating refresh tokens (30 day absolute, 7 day idle, no reuse leeway), organization required, callback and sign-out URL `var.page` |
| client grant | lets the SPA client get user tokens for the terminal API, for tenants whose API access policy requires one |
| organization | the first tenant. Its ID is the token's `org_id` |
| post-login Action | copies the person's roles into the access token, under `<var.api>/roles`. Check that a role is still in the token after a refresh (`whoami` does not show it; decode the access token) before gating commands on it |
| tenant settings | `resource` accepted when `audience` is absent, organization names in sign-in URLs, the end-session endpoint in discovery |
| agent client | made only when `agent_callbacks` is set: a native public client for MCP agents |

The tenant settings apply to the whole tenant. Remove `auth0_tenant` from the file to set them by hand instead.

Create a machine-to-machine application in Auth0 with access to the Management API, then:

```sh
export AUTH0_DOMAIN=example.us.auth0.com AUTH0_CLIENT_ID=... AUTH0_CLIENT_SECRET=...
cd examples/auth0
tofu init
tofu apply \
  -var page=https://hub.example/ \
  -var api=https://hub.example \
  -var mcp=https://hub.example/mcp \
  -var organization=acme
tofu output -raw oidc_config > oidc.json
```

`oidc.json` is the server's config:

```json
{"issuers": [{
  "issuer": "https://example.us.auth0.com/",
  "audiences": ["https://hub.example", "https://hub.example/mcp"],
  "tenant": "org_id",
  "claims": {"roles": "https://hub.example/roles"},
  "signin": {"client": "<SPA client id>", "audience": "https://hub.example", "organization": "organization"}
}]}
```

Then, in Auth0:

- Add members to the organization and give them roles there. The Action runs at sign-in and on each refresh; see the note on the Action above before relying on roles after a refresh.
- To cut off a removed member sooner than their refresh token lifetime, revoke their refresh tokens in Auth0. For sooner than the 10 minute access token, set `server.Options.Revoked` for rite.1 and apply the same check in `signin.MCPOptions.Authorize` for MCP.
- With a custom domain, the issuer becomes `https://<custom domain>/`. Change `issuer` in `oidc.json` to match.
- How long a person stays signed in is the SPA client's refresh token lifetime. Change `token_lifetime` and `idle_token_lifetime` in `main.tf`.

## The server

```go
cfg, err := oidc.Load("oidc.json")
// handle err
a, err := oidc.New(cfg, oidc.Options{})
// handle err

rite := server.New(server.Options{
  Authenticate: a.For("https://hub.example"),
  Origins:      []string{"https://hub.example"}, // the page's origin
})
mux.Handle("/rite", rite)
mux.Handle(signin.ConfigPath, signin.Config(a))

mcpOpts := signin.MCPOptions{
  Authenticate:         a.For("https://hub.example/mcp"),
  Resource:             "https://hub.example/mcp",
  AuthorizationServers: a.Issuers(),
}
tools := tool.MCPServer(registry, &mcp.Implementation{Name: "hub", Version: "1"}, tool.MCPOptions{Caller: signin.Caller})
mux.Handle("/mcp", signin.MCP(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return tools }, nil), mcpOpts))
mux.Handle("/.well-known/oauth-protected-resource/mcp", signin.Metadata(mcpOpts)) // the path of signin.MetadataURL(mcpOpts.Resource)
```

- `a.For(audience)` accepts only access tokens for that audience, so a terminal token is refused on MCP and the other way round.
- The principal's ID is `oidc.ID(issuer, org_id, sub)`. Its attributes are `iss`, `sub`, `tenant` (the `org_id`), `scope`, and the mapped claims: `roles` here, space separated.
- Policy stays in the app: `server.Command.Visible` for who sees a command, `signin.MCPOptions.Authorize` for who may use MCP at all, and the tool registry's `Admit` for each tool call.
- `a.Update(cfg)` changes the issuers without a restart. `signin.Config` follows it.
- When a token expires on an open connection, the client sends a new one with `rite.auth`. A changed role reconnects (close code 4002) so the commands are listed again.

## The browser

```ts
import { remote } from "riteshjs/remote"
import { commands, signin } from "riteshjs/signin"

const auth = await signin({ server: "https://hub.example" })
createRite({
  element,
  commands: commands(auth),   // login [organization], logout, whoami
  remote: remote({ url: "wss://hub.example/rite", at: "/srv", auth }),
})
```

- `login acme` goes to Auth0's sign-in for the `acme` organization. `login` alone asks for the organization on Auth0's page.
- `storage` picks where the refresh token is kept: `"local"` (default, across tabs and restarts), `"session"` (until the tab closes), or `"memory"` (until reload).
- The page's content security policy needs the provider's origin in `connect-src`.
- The page must be served from `var.page`, the URL the provider sends people back to.

## Another provider

A provider works when it:

- publishes OIDC discovery and signs tokens with RS256, ES256, or another asymmetric algorithm in `algorithms`;
- issues JWT access tokens with the API in `aud`. Tokens without `typ: at+jwt` need `"untyped_access_tokens": true`, and then no audience may be a client ID;
- lets a public client use the authorization code grant with PKCE (S256);
- answers the token endpoint with CORS for the page's origin;
- rotates refresh tokens and detects reuse, and issues them for `offline_access`;
- for organizations, carries the organization in a claim (`tenant`) and takes it as an authorization parameter (`signin.organization`). Leave both out for one tenant per issuer;
- for sign-out, publishes `end_session_endpoint` and, to revoke refresh tokens, `revocation_endpoint`.

The browser sends both `resource` (RFC 8707) and `audience` with the authorization request. Providers ignore the one they do not read. Opaque access tokens are not supported.

## Moving an app off its own sign-in

An app that runs its own sign-in has a callback route, a session cookie and table, and for agents an OAuth server of its own. To move it onto ritesh sign-in:

1. Set up the provider (the Auth0 example above) and give the server its `oidc.json`.
2. Pass `a.For(api)` as `server.Options.Authenticate` and serve `signin.Config`. Tokens from the app's old sign-in stop working here, so do steps 2 and 3 in one release.
3. In the page, replace the `token` callback given to `remote` with `auth` from `signin`, and add `commands(auth)`.
4. Move records keyed by the app's user ID or email to the principal ID, `oidc.ID(issuer, org_id, sub)`. Auth0 shows `sub` on each user, and `org_id` on each organization.
5. Move roles and memberships into the provider's organizations and roles. Keep the checks: `Visible`, `Authorize`, and `Admit` read them from the principal's attributes.
6. Put MCP behind `signin.MCP` and serve `signin.Metadata`, then retire the app's OAuth server. Agents register with the provider: the preregistered agent client, or the provider's dynamic client registration.
7. Delete the callback route, the session table, the cookie, and the app's signing keys.

An app that keeps its own sign-in can still pass any token to `remote` through `token`, checked by its own `Authenticate`.
