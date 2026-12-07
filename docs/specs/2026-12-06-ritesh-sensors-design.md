# ritesh: sensors, a hub, and the link between them

## Goal

Generic, public (MIT) packages for running commands on machines that connect out to a hub: a signed link, a hub that enrolls and lists sensors and runs commands on them, and the sensor's side. A host registers what its sensors run (network tools, ssh, checks); the plumbing is the same for all. The packages come from a host where they run in production, unchanged on the wire: sensors already deployed keep connecting.

## Constraints

- Wire compatible with the sensors and hubs already deployed: the frames, their JSON, the challenge, and enrollment are unchanged.
- No database in ritesh: storage is an interface with a file-backed default; a host plugs its own (a database).
- No identity provider in ritesh's hub: sensors are known by their Ed25519 keys; callers are the host's (rite.1 `Authenticate`, `server/oidc`), and reach the hub as a tenant and a name.
- No product names in ritesh.

## Packages

| Package | From the host | Change |
|---|---|---|
| `server/link` | `internal/link` | none on the wire; the doc speaks of commands, not tools |
| `server/hub` | `internal/hub` | its own types (`Sensor`, `Record`, `JoinToken`, `Reply`), the tenant passed in, `Store` with `FileStore`, the hub's own sensor and the static list as options |
| `server/sensor` | `internal/sensor` (not its CLI) | runs a host's `tool.Registry`; capabilities from a host's function; no default hub |

### server/hub

- `hub.New(Options{Key, Origin, ListFile, Store, Self, Commands, TokenPrefix, Announce, Log})`; `Start(ctx)`; it serves sensors' websockets (`ServeHTTP`) and an admin socket.
- Tenants are strings; `hub.Public` ("public") is the operator's, seen by every tenant. A tenant sees its own sensors and public's; another tenant's answer as no such sensor.
- `Sensors(ctx, tenant)`, `Sensor(ctx, tenant, name)`: the directory (`Sensor`: name, tenant, location, network, capabilities and why, commands and their hashes, version, online).
- `Run(ctx, tenant, sensor, tool.Call, input, emit)` → `Reply{Status, Out, Message}`: a command on a sensor, its events streamed.
- Enrollment: `Pending`, `Approve`, `ApproveKey`, `Remove`; join tokens: `NewToken`, `Tokens`, `RevokeToken`, and a sensor's `hello.join`. Tokens start with `TokenPrefix` (default `join_`).
- `Store`: sensors (`Record`) and join tokens, with `Join` redeeming a token atomically. `NewFileStore(path)`: one JSON file, written atomically, for hosts without a database. Every token refusal is one error; only a hash of a token's secret is kept.
- `ListFile`: a static list of public sensors, reloaded when it changes.
- `Self`: the hub's own sensor, when the hub process runs commands too.

### server/sensor

- `sensor.Run(ctx, Options{Hub, HubKeys, Key, Registry, Prove, ProveEvery, Version, Join, Name, Location, Network, Out, HowToApprove, Log})` connects, reconnects with backoff, and runs what the hub sends from `Registry`. A host's limits and address policy live in its tools.
- `Prove` says what the sensor proved and why it lacks the rest; it runs again every `ProveEvery`, and changes reach the hub once the sensor is enrolled.
- `Execute` and `Hashes` run a call and hash the commands, for a host that serves the same registry itself.
- Keys: `LoadKey(path)` makes or reads the sensor's key (0600); `ParseKey`.

## What stays in hosts

A host keeps its commands and their limits, the sensor's CLI and image, its store (as a `hub.Store`), capability proofs (which commands need what), and its pages. It adapts `hub` to its own directory and enrollment types.

## Proving it

1. ritesh: the three packages, with the host's tests moved and generalized, and a test of a hub and sensor built only from ritesh (a host with one command).
2. A riteshjs minor release (changeset) and `server/vX.Y.Z` by CI.
3. The host on the release: its internal packages deleted, its tests passing against adapters; a sensor built on ritesh connects to the deployed hub, and a deployed sensor to a hub built on ritesh, before release.
4. Release and deploy the host; its sensors stay connected; listing, running on a sensor, join tokens, and approval work in production.
5. An ssh host builds on the released packages.

## Phase plan

1. `server/link`, `server/hub` (with `FileStore`), `server/sensor`, tests, docs.
2. Release.
3. Host port, cross-version tests, release, deploy, verify.
4. term.screen additions for ssh (application cursor and keypad, bracketed paste, mouse, OSC 0 and 2, terminal replies upstream).
