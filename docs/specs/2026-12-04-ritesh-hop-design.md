# ritesh hop: sensors, OIDC identity, and ssh sessions you can reattach

## Goal

From a rite terminal, `ssh` to a server through a sensor, as the person your identity provider says you are, and come back later from any device to the same running session. Sensors are generic: a sensor registers with a hub and exposes commands and capabilities, a tenant or a user can own one, and a user can define their own targets on top.

## Constraints

- An OIDC issuer the operator trusts is the only source of identity and authorization: Auth0, Keycloak, Entra ID, Okta, Dex, or any other that publishes discovery and JWKS. No local users, passwords, or long-lived SSH keys.
- No database in ritesh. Identity and permissions come from the token; hosts and session records go behind a `Store` interface with a file-backed default. A consumer plugs in its own.
- The SSH client runs on a sensor, not in the browser. The session lives on the sensor and survives a closed tab, a sleeping laptop, and a hub restart.
- Sensors connect outbound only (NAT, CI, a customer's network).
- On target servers: `TrustedUserCAKeys` and `AuthorizedPrincipalsFile` in sshd, nothing installed.
- The core riteshjs bundle grows only by the raw-tty change and its output filter.
- ritesh names no product: its consumers are hosts that embed it.

## Where things are today

ritesh has the rite.1 server (`server`), the tool package (`server/tool`), and, since server/v0.7.3, `server/link` (the signed wire), `server/hub` (enrollment, the directory, remote runs, a `Store` with a file-backed default), and `server/sensor` (the sensor's side). Hub and sensor run one-shot commands; nothing interactive.

rite.1 today: one-shot commands, output filtered by the client (`sgr` policy, no raw terminal control), sessions that resume for ten minutes on the same client session id, matched by `Principal.ID` alone. None of that carries an interactive ssh session.

## Design

```mermaid
flowchart LR
  B[rite terminal] -->|rite.1 wss, OIDC access token| H[hub]
  H -->|link: signed frames, leases| S[sensor]
  S -->|ssh, short-lived cert| T[target sshd]
  H -.->|sign cert| CA[(tenant CA key)]
  H -.->|discovery, JWKS| I[trusted issuers]
  H -.->|optional: still allowed?| R[revocation hook]
```

### What moves into ritesh

Into the Go module `github.com/jarrodb/ritesh/server`, as public packages:

| Package | Origin | Change |
|---|---|---|
| `server/link` | `internal/link` | gains session frames (below) |
| `server/hub` | `internal/hub` | storage behind its `Store` interface; directory types move out of `internal/tools` |
| `server/sensor` | `internal/sensor` | runs any `tool.Registry`, plus session handlers |
| `server/oidc` | new | trusted issuers, token verification, claim mapping, runtime issuer updates |

A consumer's database, members, identity provider admin client, and its own tools stay with the consumer, which imports these packages through adapters. The packages are MIT.

### Who someone is

`server/oidc` implements `server.Options.Authenticate`. The operator lists the issuers it trusts in a JSON file:

```json
{
  "issuers": [
    {
      "issuer": "https://example.us.auth0.com/",
      "audiences": ["https://hop.example.com"],
      "tenant": "org_id",
      "claims": { "permissions": "permissions", "settings": "https://hop.example.com/settings" }
    },
    {
      "issuer": "https://sso.example.org/realms/ops",
      "audiences": ["hop"],
      "tenant": "",
      "claims": { "permissions": "realm_access.roles" }
    }
  ]
}
```

- The token's `iss` picks the issuer entry. An issuer not listed is refused before any network call. Discovery (`/.well-known/openid-configuration`) and the JWKS are fetched on first use and cached; `jwks_uri` in an entry skips discovery.
- Verification: signature against the issuer's JWKS, `iss` exactly equal, one of `audiences` in `aud`, `exp`, and the allowed algorithms (RS256 and ES256 by default).
- `tenant` names the claim that carries the tenant (Auth0 `org_id`). With `tenant` set, a token without that claim is refused. With it empty, the issuer is one tenant.
- `claims` maps principal attributes to claim paths (dots walk into objects). Lists become space-separated, objects become JSON. `iss`, `sub`, and `tenant` are always set.
- A person's key everywhere (sessions, settings, listings) is `(issuer, tenant, sub)`, and `Principal.ID` encodes it, so two issuers cannot collide.
- The issuer list is swapped at runtime (`Authenticator.Update`, or `Load` and `Update` on SIGHUP). A connection already admitted keeps its principal; a removed issuer admits no one new and its leases are not renewed.
- When an issuer cannot be reached, authentication answers `server.ErrUnavailable`, and rite.1 closes with 4500, which the client retries, not 4001.
- The browser gets the token from its provider (Authorization Code with PKCE) and passes it as `remote.token`. ritesh ships no login flow.
- rite.1 resume changes with it: a resume must present a principal with the same key, and the session takes the new principal. Today resume compares `ID` only.
- `rite.auth` (new, client to server, with a fresh token) replaces the connection's token without reconnecting. The new token must carry the same key; a different key is refused and the connection closed. riteshjs calls it before the old token expires. When the token expires with no replacement, the hub starts nothing new for that connection and detaches its sessions; the sessions keep running on their leases.

### What someone may do

Permissions come from the claim the issuer entry maps to `permissions` (Auth0 RBAC with "Add Permissions in the Access Token", Keycloak roles, Entra app roles). A token without it has no permissions.

- `ssh:<group>:<login>`: open a session as `<login>` to hosts in host group `<group>`.
- `ssh-agent:<group>`: forward the agent on sessions to that group.
- `hop:hosts`, `hop:sensors`, `hop:settings`: manage the tenant's hosts, sensors, and settings.

Groups, not host patterns, keep the permission count small (the API holds at most 1,000) and give sshd something to enforce (below). Every action checks permissions at dispatch, not only when listing. Opening a session or renewing a cert checks the token, and the revocation hook when one is set (below).

A sensor tool declares the permission it needs (`tool.Tool.Permission`); the hub checks it at dispatch on every sensor, public ones included. An empty permission means anyone the hub admits.

### Leases: how revocation reaches a session

A token cannot change after it is issued, and a closed tab cannot refresh one. So a session runs on a lease. Revocation is an optional hook, `Revoked(ctx, key) (bool, error)`; without one, a person removed at the issuer loses access when their last token expires, so issuers should keep access tokens short (15 minutes or less).

1. On `open` the hub sends the sensor a lease: session id, owner key, expiry 30 minutes, signed like every link frame.
2. Every 5 minutes, for each open session, and before every `open`, the hub sends a new lease if the owner still holds the permission: the permissions from their latest token, the issuer still trusted, and the revocation hook (cached 5 minutes per person) not answering revoked. A consumer on Auth0 implements the hook with the Management API.
3. Renewal checks everything the session was opened on: the permission, the host entry (still there, same group and address), the sensor still allowed for it, and the tenant's `agent` setting. A permission, entry, or sensor gone: the hub sends `close`. Forwarding turned off: the sensor's agent stops signing. A lease that expires with no renewal: the sensor closes the session itself, ending the ssh connection. This covers a lost hub, and a revoked person whose cert has not expired but whose connection is open.

Leases are renewed every 5 minutes, so a hub outage under 25 minutes ends no session.

### Scopes and settings

Every sensor, host, and setting has an owner: public, a tenant, or a person in a tenant.

- A caller sees public sensors, their tenant's, and their own. Another tenant's or person's sensor answers as no such sensor, at listing and at dispatch.
- Settings have tenant defaults and tenant ceilings. A person may lower a value, never raise it past the ceiling or turn on what the tenant turned off: `idle` (detached session lifetime, default 24 h), `sessions` (per person, default 8), `agent` (forwarding allowed at all), `sensor` (default sensor).
- Settings arrive in the token, in the claim mapped to `settings` (a JSON object with `tenant` and `person` keys, added by the issuer: an Auth0 Action from organization and user metadata, a Keycloak mapper). The hub applies the ceilings. With no settings claim, the hub's defaults apply. Changing a setting is done at the issuer, not through the hub.

### Sensors expose commands and capabilities

A sensor's hello lists its tools (name, schema hash) and capabilities, each capability with a proof. The hub dispatches only tools it also has registered with a matching schema hash, only on sensors the caller sees, and only when the caller holds the tool's permission. Enrollment ownership is decided by the hub (the join token's owner, or the operator for public sensors), never by the sensor.

A sensor gains capability `ssh` when its operator turns sessions on: `--ssh --allow 10.0.0.0/16:22`. The allow list is the only egress for sessions: the sensor checks the concrete address and port it is about to dial, after resolution, and dials nothing outside it, whatever a host entry says.

### Hosts

Named targets, owned by a tenant (needs `hop:hosts`) or a person:

```text
hosts add prod-db 10.0.4.12:22 --group prod --via dal5
```

- An entry has a name, address and port, group, the sensors it may be reached through (`--via`, one or more), and a pinned host key.
- The sensor for a session: `ssh --via` if the entry lists it, else the entry's first sensor. Person and tenant `sensor` defaults apply only when an entry is added without `--via`.
- `ssh` reaches entries only. The hub resolves the name once, and that same address, port, and login are what it authorizes, what the cert is for, what the host key is checked against, and what the sensor dials.
- A person's own entries get the group they name. A cert carries only principals the person holds, so a person who labels their own server `prod` gains nothing on real prod servers.
- First connect: the sensor completes key exchange, stops before user authentication, and sends the host key (`hostkey`). The terminal shows the fingerprint; yes pins it in the entry (`trust`, carrying the fingerprint and the entry's version), and only then does the sensor authenticate. The hub writes the pin only if the entry is unchanged since the session opened and still has no pin; otherwise the session ends and nothing is pinned. A tenant host CA (`@cert-authority`) skips the question. A pinned key that differs ends the session before authentication.

### SSH certificates

- Each tenant has a CA key held by the hub (a secret manager in production, a file in development). Servers trust it with `TrustedUserCAKeys`, and list the principals they accept in `AuthorizedPrincipalsFile`, one per group and login they serve: `prod:deploy`.
- For each `open` the sensor makes an Ed25519 key in memory and sends the public half (`key`). The hub returns a certificate (`cert`): key id `<sub> <org_id> <session id>`, principal `<group>:<login>` for the target's group, valid 10 minutes, `permit-pty`. All other extensions are off, forwarding included.
- The private key never leaves the sensor's memory, on a sensor run by the operator or a tenant. A person-owned sensor is run by that person, who could keep the key, so it never gets a cert with a tenant group: its sessions reach only that person's own hosts, with principal `me-<hash of sub>:<login>`, which only that person's servers list.

### Sessions on the link

| Frame | From | Body |
|---|---|---|
| `open` | hub | session id, owner key, host entry, login, cols, rows |
| `key` | sensor | session id, public key |
| `cert` | hub | session id, certificate, lease |
| `hostkey` | sensor | session id, host key (only when not pinned) |
| `trust` | hub | session id, yes or no |
| `lease` | hub | session id, expiry |
| `attach` | hub | session id, generation, cols, rows |
| `data` | both | session id, generation, bytes (base64) |
| `ack` | hub | session id, generation, bytes received |
| `resize` | hub | session id, generation, cols, rows |
| `detach` | hub | session id, generation |
| `close` | both | session id, exit status or reason |

- Same signing, numbering, and replay rules as runs.
- Each attach has a generation. The hub keeps which rite.1 connection holds the current generation and refuses input, resize, detach, and close from any other before forwarding; the sensor also drops frames from older generations.
- Attach sends the screen drawn once by the sensor's terminal emulator (a Go VT library, chosen in phase 4), then live bytes, in order. The redraw restores modes along with the screen: alternate screen, bracketed paste, mouse reporting, application cursor and keypad keys, cursor visibility and shape, scroll region. Scrollback is not replayed.
- While attached, the sensor stops reading from sshd when 256 KiB are unacknowledged by the hub. The hub queues at most 1 MiB per attachment toward the browser; past that it detaches the attachment (`detached: terminal too slow`), and the sensor goes back to reading into the emulator. While detached, the sensor keeps reading into the emulator, so a detached program never blocks on output.
- The hub keeps a record per session in its `Store`: owner key, tenant, sensor fingerprint, host entry, created, current generation. A sensor reconnecting after a hub restart reports its sessions with their generations, lease expiries, and detached-since times; every session counts as detached then (no browser connection survives a hub restart), and its idle deadline runs from its detached-since time; one with no matching record, or reported by a different sensor key, is closed. The next attach uses one more than the larger of the two generations.
- One attached terminal at a time; a second attach by the owner takes over, and the first prints `detached: attached elsewhere`.

### The terminal

rite.1 gains `tty.raw`:

- The host opts in per remote and per command: `remote: { raw: ["ssh", "attach"] }`. Only then does riteshjs send capability `tty.raw`, and it accepts a raw process only for a command on that list.
- A server marks a process raw only for commands registered raw (`server.Command{Raw: true}`). For a raw process the client takes raw keys (`Tty.keys`) and sends them as `proc.stdin`, and writes `proc.stdout` through the raw filter.
- The raw filter passes text, SGR, cursor movement, erase, scroll regions, modes programs need (alternate screen, bracketed paste, mouse, cursor keys), and OSC 0 and 2 (titles). It drops every other OSC (52 clipboard among them), DCS, APC, PM, SOS, and window operations (CSI `t`). Replies xterm generates (device attributes, cursor position) go back as input. The same filter applies to the sensor's redraw.
- On exit or kill the kernel's existing cleanup resets modes and leaves the alternate screen.

Commands, from the hub:

```text
ssh [login@]name [--via sensor]   open a session to a host entry
sessions                          yours: id, host, sensor, state, idle
attach [id]                       the most recent detached one by default
hosts [add|rm|ls]                 named targets
```

Inside a session, Enter then `~.` closes it and Enter then `~d` detaches. Closing the tab detaches. `sessions` and `attach` work from any device signed in as the same person in the same organization.

## Agent forwarding (phase 6)

With `ssh-agent:<group>` on the session's group and the tenant's `agent` setting on (a tenant-level setting in this phase):

- The cert gets `permit-agent-forwarding` and principals `<group>:<login>` for the session's login only, in every group the person holds both `ssh:<group>:<login>` and `ssh-agent:<group>` for.
- The sensor runs an agent per session with that key and cert. It signs only while the session is attached and its lease is current; detached, it refuses. A sign request after the cert expires gets a new cert from the hub, with permissions and roles-now checked again.
- Root on the forwarded-to host can use the agent while the session is attached; the principals bound where. An onward connection already made from that host keeps running after the session ends: it lives on the target, out of the sensor's reach. Accepted, and stated in the docs.

## Hosting

The hub and at least one sensor need a host with a public endpoint. A consumer's existing hub can serve sessions too, or a deployment of its own. A static site reaches it as a riteshjs remote.

## Not in scope

- Session recording and replay (asciicast): later, a tenant setting.
- mosh: the session lives on the sensor, so a dropped browser connection reattaches without it.
- Shared sessions, port forwarding (`-L`, `-R`, `-D`), ssh to addresses with no host entry.

## Built on feat/hop

- `server/oidc` (phase 1), complete.
- Sessions on the link (part of phase 4): features `session/1` in hello and ready, session frames fenced by attachment number, sessions owned by `(owner, tenant)`, the sensor's emulator (`charm.land/cvt`) and redraw, idle expiry, sessions surviving a hub reconnect. Leases, the hub `Store` record, and acknowledged flow control are not built: the hub queues 64 chunks per attachment and detaches a reader further behind.
- `server/hop` (part of phase 5): `ssh`, `attach`, `sessions`, and a sensor `Starter` for ssh with pluggable auth, a required host key check, and an allow check on the resolved address. No tenant CA, host entries, or `hosts` command yet.
- The browser side is riteshjs 0.7.6 (`Command.AllKeys`, `Proc.Resized`, the terminal output policy). hop needs clients at 0.7.6 or later.

## Phases

0. Decisions and provisioning: MIT for the moved packages, where the hub runs, an API and SPA client at the operator's issuer with permissions and settings in the token (infra repo).
1. `server/oidc`: trusted issuers from a file, verification, claim mapping, `(issuer, tenant, sub)` keys, runtime updates, `server.ErrUnavailable`.
2. Move `link`, `hub`, `sensor` into ritesh `server/` with no behavior change, `Store` with a file-backed default; consumers import them through adapters. rite.1 resume by key, `rite.auth`, the revocation hook.
3. term.screen additions for ssh: application cursor and keypad keys, bracketed paste, mouse modes, window titles (OSC 0 and 2), device attribute and cursor position replies sent upstream, opted into per command (`ssh`, `attach`) in `term/filter.ts` and `remote/procs.ts`.
4. Session frames, leases, generations, the sensor's emulator and redraw, the hub's session records, tested against a test PTY on the sensor.
5. SSH: tenant CA, group principals, hosts with pinning, the sensor's allow list, `ssh`, `sessions`, `attach`, `hosts`.
6. Agent forwarding with renewal.
7. Settings with ceilings and person overrides, person-owned sensors and hosts, generic tool discovery.
8. Deployment: SPA login, remote, a sensor.

## Decisions

- The SSH client runs on a sensor, not in the browser (wasm). In the browser the session dies with the tab; on a sensor it is reattached from anywhere. The cost: the hub and sensor see session plaintext, so they are trusted.
- Sessions live on the sensor, not the hub, so a hub restart does not end them, and a tenant's traffic to its servers stays on its sensor.
- Leases enforced by the sensor over trusting cert expiry: an established ssh connection outlives its cert, so revocation must end the connection.
- Group principals over login principals: a login cert is valid on every server that accepts the login; a group principal is valid only where sshd lists it.
- Host entries only, no free-form `ssh host`: authorization, host key, and dial bind to one resolved destination, and the sensor's allow list bounds the rest.
- Settings in token claims, with tenant ceilings, over a hub database. Hosts and session records are many and per person, so they go in the hub's `Store`.

<<<<<<< claude (2026-12-04)
Auth0 is the only identity source. `server/auth0` verifies tokens, reads roles now through the Management API, and keeps settings in organization and user metadata.
||| user (2026-12-06)
No Postgres or other database in ritesh. Identity is understood from the JWT and issuer trust, so anyone can deploy ritesh against their own provider.
=======
Generic OIDC with operator-listed trusted issuers (`server/oidc`), updatable at runtime. Permissions and settings come from token claims. Revocation is an optional hook; Auth0 Management API use stays with the consumer. Hosts and sessions use a `Store` with a file-backed default.
>>>>>>> resolved
- Screen redraw on attach over replaying a byte log: replaying a full-screen program's log breaks once the log wraps.
- The first release is phases 0 to 5: one operator-enrolled sensor, tenant hosts, reattachable ssh. Forwarding, person-owned sensors, and settings follow.

<<<<<<< claude (2026-12-04)
rite.1 gains `tty.raw`, opted into per remote and per command, with a raw output filter in riteshjs.
||| user (2026-12-07)
ssh working now.
=======
A command registered `AllKeys` takes every key, and riteshjs writes its output under the terminal policy (alternate screen, modes, DECSTR, titles) shipped in 0.7.6. No new capability on the wire.
>>>>>>> resolved

<<<<<<< claude (2026-12-04)
Host entries only, no free-form `ssh host`. Enter `~.` closes a session and Enter `~d` detaches.
||| user (2026-12-07)
ssh working now.
=======
`ssh [user@]host` takes a free-form host for now; `Options.Allow` on the hub and `SSHOptions.Allow` on the sensor, checked against the resolved address, bound it. Host entries and `hosts` follow with the tenant CA. Enter `~.` detaches and never closes, since a session that outlives the tab is the point; `exit` in the shell closes it.
>>>>>>> resolved
