# ritesh: sensors, a hub, and the link between them

## Goal

Generic, public (MIT) packages for running commands on machines that connect out to a hub: a signed link, a hub that enrolls and lists sensors and runs commands on them, and the sensor's side. A host registers what its sensors run (network tools, ssh, checks); the plumbing is the same for all. The first host is ipv6tools, whose `internal/{link,hub,sensor}` this moves out, unchanged on the wire: sensors already deployed keep connecting.

## Constraints

- Wire compatible with ipv6tools 0.7.x sensors and hubs: the frames, their JSON, the challenge, and enrollment are unchanged.
- No database in ritesh: storage is an interface with a file-backed default; a host plugs its own (ipv6tools: Postgres).
- No identity provider in ritesh's hub: sensors are known by their Ed25519 keys; callers are the host's (rite.1 `Authenticate`, `server/oidc`), and reach the hub as a tenant and a name.
- No product names in ritesh.

## Packages

| Package | From ipv6tools | Change |
|---|---|---|
| `server/link` | `internal/link` | none on the wire; the doc speaks of commands, not tools |
| `server/hub` | `internal/hub` | its own types (`Sensor`, `Record`, `JoinToken`, `Reply`), the tenant passed in, `Store` with `FileStore`, the hub's own sensor and the static list as options |
| `server/sensor` | `internal/sensor` (not its CLI) | runs what a host's `Runner` runs; capabilities from a host's function; no default hub |

### server/hub

- `hub.New(Options{Key, Origin, Store, List, Self, Commands, Log, Announce})`; `Start(ctx)`; it serves sensors' websockets (`ServeHTTP`) and an admin socket.
- Tenants are strings; `hub.Public` ("public") is the operator's, seen by every tenant. A tenant sees its own sensors and public's; another tenant's answer as no such sensor.
- `Sensors(ctx, tenant)`, `Sensor(ctx, tenant, name)`: the directory (`Sensor`: name, tenant, location, network, capabilities and why, commands and their hashes, version, online).
- `Run(ctx, tenant, sensor, Call{Command, Input, Caller}, emit)` → `Reply{Status, Out, Message}`: a command on a sensor, its events streamed.
- Enrollment: `Pending`, `Approve(ctx, tenant, code, key, Record, by)`, `Remove`; join tokens: `NewToken`, `Tokens`, `RevokeToken`, and a sensor's `hello.join`.
- `Store`: sensors (`Record`) and join tokens, with `Join` redeeming a token atomically. `NewFileStore(path)`: one JSON file, written atomically, for hosts without a database. Every token refusal is one error; only a hash of a token's secret is kept.
- `List`: a static list of public sensors (a file), as ipv6tools' chart has.
- `Self`: the hub's own sensor, when the hub process runs commands too (ipv6tools' serve does).

### server/sensor

- `sensor.New(Options{Hub, HubKeys, Key, Version, Join, Name, Location, Network, Commands, Caps, Run, MaxRuns, Log})`; `Run(ctx)` connects, reconnects with backoff, and runs what the hub sends within `MaxRuns`.
- `Runner` runs one command: its input, the caller, an emit for events; it returns the `Reply`. A host's limits and address policy live in its runner.
- `Caps` says what the sensor proved and why it lacks the rest; `Sensor.ProveEvery` re-sends them.
- Keys: `LoadKey(path)` makes or reads the sensor's key (0600).

## What stays in hosts

ipv6tools keeps its tools and their limits, the sensor's CLI and image, its Postgres store (as a `hub.Store`), capability proofs (which tools need what), and its pages. It adapts `hub` to its `tools.Directory`, `tools.Remote`, and `tools.Enroll`.

## Proving it

1. ritesh: the three packages, with ipv6tools' tests moved and generalized, and a test of a hub and sensor built only from ritesh (a host with one command).
2. A riteshjs minor release (changeset) and `server/vX.Y.Z` by CI.
3. ipv6tools on the release: its internal packages deleted, its tests passing against the adapters; a sensor binary built from it connects to the running 0.7.5 hub, and a 0.7.5 sensor to the new hub, before release.
4. Release and deploy ipv6tools; dal4's sensors stay connected; `sensors`, `--from`, join tokens, and approval work in production.
5. The ssh host (another session) builds on the released packages.

## Phase plan

1. `server/link`, `server/hub` (with `FileStore`), `server/sensor`, tests, docs.
2. Release.
3. ipv6tools port, cross-version tests, release, deploy, verify.
4. term.screen additions for ssh (application cursor and keypad, bracketed paste, mouse, OSC 0 and 2, terminal replies upstream).
