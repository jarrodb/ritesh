# rite.1 protocol

rite.1 connects a rite client (the browser) to a server that serves a read-only filesystem and commands. It is JSON-RPC 2.0 over WebSocket. rite.1 is a draft until ritesh 1.0; after 1.0 an incompatible change is `rite.2`.

Machine-readable: `protocol/rite.1.schema.json` (JSON Schema 2020-12). Conformance: `protocol/traces/*.jsonl` against the server and client described by `protocol/world.json`.

```mermaid
sequenceDiagram
  participant C as client
  participant S as server
  C->>S: WebSocket upgrade, Sec-WebSocket-Protocol: rite.1
  C->>S: rite.hello {token, tty, capabilities}
  S-->>C: {session, commands, limits}
  C->>S: proc.start {pid: 1, argv, cwd, env, stdio}
  S-->>C: {}
  S--)C: proc.stdout {pid: 1, data}
  C--)S: proc.stdin {pid: 1, eof: true}
  S--)C: proc.exit {pid: 1, code: 0}
```

## Transport

- WebSocket with subprotocol `rite.1`. A server that does not offer it closes the connection.
- Text frames. One JSON-RPC message per frame. No batches.
- Requests carry an `id` (integer, increasing per connection). Notifications carry none.
- Unknown notifications are ignored. Unknown requests answer `-32601`. Unknown fields are ignored.

## Handshake

The first message is the `rite.hello` request. Until it succeeds the server accepts nothing else.

Params: `protocol` (`"rite.1"`), `version` (client version), `token`, optional `session` (to resume), `tty` (`cols`, `rows`), `capabilities` (strings).

Result: `session`, `resumed`, `commands` (descriptors: `name`, `summary`, `usage`, optional `flags`, `subcommands`, `inputSchema`, `outputSchema`, `eventSchema`, `allKeys`: the command is a terminal itself; with term.screen it takes every key, ^C included, from its start and draws on the terminal's buffers, its alternate-screen switches passed through, and the terminal's replies to its queries sent back as its input; its output reaches the terminal whole, which refuses from it a full reset, window operations, color changes, and clipboard reads), `limits` (`maxMessageBytes`, `maxProcs`, `maxOutputBytes`, `idleSeconds`), `capabilities`, optional `motd`.

- The token comes from a host callback, called on every connection attempt. The server never logs it.
- A session id is 128 random bits, bound to the principal that authenticated it, valid for 10 minutes after a disconnect.
- Resuming with another principal's session closes with 4001. A resume closes the previous connection for that session with 4040.
- No process survives a disconnect. Resume restores the session's identity, not its processes.

### Capabilities

| Capability | Sent by | Meaning |
|---|---|---|
| `tool.schema` | client | Send the schemas of tool commands. |
| `tool.schema` | server | The descriptors carry `inputSchema`, `outputSchema`, and `eventSchema` for each tool command. |
| `term.screen` | client | A process whose stdout is the terminal may draw full screen. |
| `term.screen` | server | Processes are told whether they may (`TTY.Screen` in the Go server). |
| `auth` | server | The client may replace its token with `rite.auth`. |
| `tool.json`, `tool.jsonl` | server | Tool commands take `--json` (the result as one JSON document) and `--jsonl` (`{"event": ...}` lines, then `{"result": ...}`). |

- A tool command is a command with schemas. Every client gets its `usage` and `flags`; only a client that sent `tool.schema` gets the schemas.
- When the result with schemas would exceed `maxMessageBytes`, the server sends it without them and leaves `tool.schema` out of its capabilities.
- `term.screen`: a process starts in lines, as every process does. When its stdout carries `ESC [ ? 1049 h` (or `47`, `1047`), the client switches to the alternate screen and draws what follows filtered as `screen`: text, colors, "\r", backspace, cursor movement and position, erase, insert and delete, scroll region, save and restore, and the cursor, wrap, and alternate screen modes. OSC, DCS, other modes, and anything the terminal would answer stay out. While it is there, a process whose stdin is the terminal reads the keys as the terminal encodes them, in `proc.stdin`; ^C is still `proc.signal` `INT`. `ESC [ ? 1049 l`, or the process ending, switches back, and the client restores the colors, cursor, wrap, and scroll region whatever the process left. What was drawn goes with the alternate screen.
- Unknown capabilities are ignored.

## Requests

| Method | Params | Result |
|---|---|---|
| `rite.hello` | above | above |
| `rite.auth` | `token` | `expires` (Unix seconds; 0 for never) |
| `fs.stat` | `path` | `type` (`dir` or `file`), `size` (bytes), `mode`, `mtime` (milliseconds since the epoch) |
| `fs.list` | `path` | `entries` (`name`, `type`), `truncated` |
| `fs.read` | `path`, optional `offset`, `length` (UTF-8 bytes) | `data`, `eof` |
| `proc.start` | `pid`, `argv`, `cwd`, `env`, `stdio` (`stdin`, `stdout`, `stderr`: `tty` or `pipe`) | `{}` |
| `proc.complete` | `argv`, `index` | `candidates` (`value`, optional `display`, `description`, `suffix`) |

- Paths are relative to the remote's root: `""` is the root, segments are separated by `/`, and `..` or NUL is `EINVAL`.
- `cwd` is relative to the root, or `""` when the client's cwd is outside the remote.
- `env` holds only the variables the host allows.
- The filesystem is read-only. There are no write methods; a client write to a remote path fails `EROFS` without a request.

## Tokens

- A token may expire. When it does with no `rite.auth` replacing it, the server refuses further requests and closes the connection with 4002; the client connects again with a new token from its callback, at once when it stays connected, on next use otherwise. Running processes end, as on any disconnect.
- `rite.auth` replaces the token on an open connection. The new token must authenticate the same principal: another principal closes with 4001. When its attributes differ from the old token's (a role granted or removed), the server answers, then closes with 4002 once the answer is written, so the client connects again and gets the commands the new principal may see.
- A refused token answers `-32001` and the connection keeps its token until it expires. An identity provider that did not answer gives `-32003`. One `rite.auth` at a time and at most one per 10 seconds; more answer `-32029`.
- A host may revoke access before a token expires. It is checked at `rite.hello`, at `rite.auth`, and once a minute; a revoked connection closes with 4001.

## Notifications

| Direction | Method | Params |
|---|---|---|
| client to server | `proc.stdin` | `pid`, and `data` or `eof: true` |
| client to server | `proc.signal` | `pid`, `signal` (`INT` or `KILL`) |
| client to server | `tty.resize` | `cols`, `rows` |
| server to client | `proc.stdout`, `proc.stderr` | `pid`, `data` |
| server to client | `proc.exit` | `pid`, `code` (0 to 255) |
| server to client | `fs.changed` | `path`, `kind` (`create`, `delete`, `modify`) |
| server to client | `term.notify` | `text`, `level` (`info`, `warn`, `error`) |

## Processes

- The client allocates pids: integers, increasing, unique for the connection, never reused. A duplicate pid fails `proc.start` with `EINVAL`. pids are scoped to the connection.
- Every `proc.stdout` and `proc.stderr` for a pid comes before its `proc.exit`. Nothing for that pid follows `proc.exit`.
- `data` is UTF-8 text. The server holds an incomplete code point until its remaining bytes arrive and replaces invalid bytes with U+FFFD.
- `INT` asks the process to stop; the process decides its exit code (130 by convention). `KILL` ends it; the server sends `proc.exit` with 137.
- Exit codes by convention: 0 success, 1 failure, 2 usage, 70 internal error, 124 timed out, 130 interrupted, 137 killed. The client sends `KILL` when the local reader of a pipeline has exited and on dispose.
- Output from the server is filtered by the client (`sgr` policy). The server cannot send raw terminal control.

## Errors

- Protocol faults use JSON-RPC codes: `-32700` parse, `-32600` invalid request, `-32601` unknown method, `-32602` invalid params.
- Application errors use `-32000` with `data`: `errno` (the set in `src/contracts.ts`) and optional `path`.
- `rite.auth` errors: `-32001` token refused, `-32003` identity provider unavailable, `-32029` too many.

## Close codes

| Code | Meaning | Client retries |
|---|---|---|
| 4000 | bad hello | no |
| 4001 | unauthorized | no |
| 4002 | reauthenticate: the token expired or the principal changed | yes, at once, with a new token |
| 4003 | origin not allowed | no |
| 4008 | hello timeout | yes |
| 4029 | rate limited | yes, after backoff |
| 4040 | session replaced | no |
| 4500 | server error | yes |

## Limits

The server enforces, and reports the first four in `rite.hello`:

- `maxMessageBytes`: the largest message either side may send. The client splits stdin under it.
- `maxProcs`: processes running at once per session.
- `maxOutputBytes`: output per process; past it the process is killed and `proc.stderr` says why. A command whose descriptor says `allKeys` is a terminal in the terminal and has no output cap.
- `idleSeconds`: a connection is idle when no message has passed in either direction and no process is running. The server closes it after that long with close code 1000 and reason `idle`; the client reconnects on next use. Pings do not count as traffic.
- Not reported: messages per second, sessions per principal, wall time per process (none for an `allKeys` command), stdin buffer per process, argv, env, and path lengths, `fs.read` and `fs.list` sizes, unauthenticated connections per address (5 s to send `rite.hello`, at most 8 KiB).

## Origin and paths

- The server compares `Origin` to its allowlist by exact scheme, host, and port. A missing or `null` Origin is rejected (4003).
- The server resolves every path against its own root and never follows a link out of it. The client's normalization is not a security boundary.

## Traces

Each line of `protocol/traces/*.jsonl`:

| Field | Meaning |
|---|---|
| `dir` | `c2s` or `s2c` |
| `msg` | the message |
| `match` | `exact`, or `shape`: values of `session` and `data` in strings may differ, keys and types must match |
| `close` | instead of `msg`: the close code expected |

A server replay sends the `c2s` lines in order and checks each `s2c` line. A client replay feeds the `s2c` lines to the client under test and checks what it sends. `protocol/world.json` is the filesystem and commands the test server registers.
