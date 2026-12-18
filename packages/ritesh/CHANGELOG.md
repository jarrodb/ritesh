# riteshjs

## 0.7.18

### Patch Changes

- 7207b3c: A terminal in the terminal (ssh, hop) runs tmux, herdr, neovim, and htop as a desktop terminal does: its output reaches xterm whole, with xterm's own parser refusing a full reset, window operations, color changes, and clipboard reads, and xterm's replies to its queries come back to it as input. `createRite({ clipboard: true })` lets it copy with OSC 52. On the server, a hop session reattached gets back its scroll region and cursor shape.

## 0.7.17

### Patch Changes

- 9e47b27: Server: a terminal's redraw and live output stop when its attachment is replaced or detached, and a session's last redraw goes before its end, so a program that exits right after an attach still shows its final screen.

## 0.7.16

### Patch Changes

- 5c8213f: Server: the hub and sensor hold no lock across the network. Each link has one reader, one owner goroutine, and one writer (`link.Sender`) that alone signs and sends, in order; a stuck write holds back only the frames behind it. Typed input waits for room instead of failing the link. Frames on the wire are unchanged (golden transcripts).

## 0.7.15

### Patch Changes

- 6a254cd: Sign-in in the browser: `riteshjs/signin` signs in at the issuers a server offers (OAuth with PKCE, on oauth4webapi) and gives `remote({ auth })` access tokens that refresh themselves, with the refresh token kept in `"local"` (default), `"session"`, or `"memory"` storage. `commands(auth)` adds `login [organization]`, `logout`, and `whoami`. On the server, an oidc issuer's `signin` block offers it, and `signin.Config` serves `/.well-known/rite-signin`.

## 0.7.14

### Patch Changes

- 7042790: MCP behind the same tokens: `server/signin.MCP` checks the bearer token on every MCP request with the rite.1 `Authenticate`, answers 401 with the protected resource metadata URL, 403 for a missing scope or an `Authorize` refusal, and 503 when the provider does not answer, and ends each request and tool call at the token's expiry; refusal details go to `Logger`, not the client. `signin.Metadata` serves RFC 9728 metadata. `tool.MCPOptions.Caller` (`signin.Caller`) gives `Admit` the whole principal of each request in `Call.Caller`; rite.1 calls fill it too. server/oidc puts the granted scopes in the `scope` attribute.

## 0.7.13

### Patch Changes

- 8b2bac0: Cleanup over the sensor, hub, link, and ssh code: shared test setup, one helper per repeated pattern (attachment size checks, jittered waits, the escape tail), standard library sorting and slicing. No behaviour change.

## 0.7.12

### Patch Changes

- 96a7607: Tokens that change while connected: rite.auth replaces a token on an open connection, an expired token closes with 4002 and the client connects again with a new one, and a host may revoke access (`Revoked`). `remote({ auth })` follows a token source that refreshes itself. server/oidc accepts only access tokens (at+jwt, or `untyped_access_tokens`), sets `Principal.Expires`, and `For(audience, scopes...)` binds a token to one resource.

## 0.7.11

### Patch Changes

- 588464c: Server security: `hop.Options.Owner` names who owns a session (the person, not where they connect from; nil keeps the principal's ID, "" refuses ssh). `attach` and `sessions` ask `Allow` again, so access taken away takes the sessions. A login answer is bounded at 1024 characters.

## 0.7.10

### Patch Changes

- 97aed2c: Server: `hop.SSHOptions.Prompt` lets an ssh server ask for a password or keyboard-interactive answers on the session's own terminal, after the sensor's own methods. Answers are not echoed, kept, or logged; ^C or ^D at a prompt ends the login.

## 0.7.9

### Patch Changes

- 2697fec: Faster terminals in the terminal. The client writes stdout that arrives while a write is under way as one write, instead of one xterm timer turn per message (a redraw in 200 messages took about 220 ms in node; now one write). The Go server: `ssh`'s bridge sends what is already waiting as one write; the sensor sends a session's output outside its lock and reads frames without the send lock, so keys reach the program while the uplink is busy; a command that takes all keys has no output cap or wall time, so a long ssh session or a large `show` is not killed.

## 0.7.8

### Patch Changes

- bdfbf76: server: an identity document over the size limit fails its fetch, so it counts as the provider being unavailable; keys queued by a replaced attachment, or by one on an earlier hub connection, no longer reach a session's program.

## 0.7.7

### Patch Changes

- Server: ssh through sensors. `server/hop` gives a host `ssh`, `attach`, and `sessions` commands and the sensor's ssh program; sessions run on the sensor, outlive the browser tab, and redraw on attach (hub `Open`/`Attach`/`Sessions`, sensor `Programs`, link session frames offered by feature so older sensors are unaffected). `server/oidc` verifies tokens from trusted issuers. Clients need riteshjs 0.7.6 or later.

## 0.7.6

### Patch Changes

- c2eb701: Release of 0.7.5's changes (the terminal policy for commands that take all keys): 0.7.5's release stopped on the package size check, so it was never published.

## 0.7.5

### Patch Changes

- 3568be6: A command that takes all keys runs as a terminal in the terminal: it has the keys from its start, draws on this terminal's buffers with "\n" as sent, its own switches to and from the alternate screen pass through (so vim under ssh returns to the shell's screen), and application cursor and keypad, bracketed paste, mouse reports, cursor shape, and charsets reach xterm (the "terminal" output policy). When it ends its modes go off and what it drew on the main buffer stays.

## 0.7.4

### Patch Changes

- c596576: `allKeys` on a command's descriptor (`Command.AllKeys` in the Go server): on the alternate screen every key, ^C included, goes to the command as input instead of interrupting it. For commands that are terminals themselves, such as ssh.

  Go server: `Proc.Resized` returns a channel closed at the client's next resize, so a command (ssh) follows the terminal's size without polling `Size`.

## 0.7.3

### Patch Changes

- f977d2e: Server: sensors. `server/link` (a signed, connection-bound wire between a hub and its sensors), `server/hub` (enrollment by approved code or a tenant's join token, a per-tenant directory, commands carried to sensors, a `Store` with `NewFileStore`), and `server/sensor` (a sensor that connects out and runs a `tool.Registry`'s commands). Moved from a production host, unchanged on the wire.

## 0.7.2

### Patch Changes

- c3ae82d: `onEnd`: the host hears when `exit` or Ctrl-D on an empty line ends the session, and can close the terminal instead of offering a restart.

## 0.7.1

### Patch Changes

- Server: a schema tool called over MCP with null arguments runs with none.

## 0.7.0

### Minor Changes

- d810946: Remote commands can draw full screen. With `screen: true`, the client offers `term.screen`: a remote command whose stdout is the terminal switches to the alternate screen and draws there (cursor movement, erase, colors; OSC, DCS, and terminal queries stay filtered), its stdin becomes the raw keys, ^C stays an interrupt, and the terminal is restored when it switches back or ends. The Go server tells processes (`TTY.Screen`), tools get the terminal from `tool.TermFrom`, and the new `screen` package draws on it as ncurses does.

## 0.6.1

### Patch Changes

- 52197dc: Server: `server.Command.Visible`, `tool.RiteOptions.Visible` and `tool.MCPOptions.Include` pick the tools each caller sees.

  Server: `tool.RegisterSchema` adds a tool whose input is a JSON Schema; `Args` keeps absent arguments absent.

## 0.6.0

### Minor Changes

- c346211: `Tty.keys`: full-screen commands read raw keys (VT sequences, pastes, IME text) and touch gestures; ^C goes to the command, and the screen is reset if it ends still holding them. `splitKeys` and `keyName` name the keys. `riteshjs/games` adds `snake` and `netris` (with its bot), best scores per host and user or in the host's store. `themes.dracula`. An `emacs` egg runs where there is no emacs. With `persist`, `Rite.saved()` rejects when storage could not be opened.

## 0.5.0

### Minor Changes

- d3f144f: `persist` on `createRite`: the user's home survives reloads. What they write, make, or remove in `/home/<user>` is saved to IndexedDB, one home per key, and laid over the host's files at the next start: untouched host files follow the site, edits and removals stay. `Rite.saved()` resolves once every change is stored. `store` swaps IndexedDB for the host's own.

## 0.4.0

### Minor Changes

- beca6dc: `builtins` on `createRite`: a host's own builtins run on the session, like `cd` and `export`, so they can set variables and the prompt. The Go server gains `Server.Broadcast` (`term.notify` to every connected session) and `tool.Registry.Invoke` (run a tool from JSON input through the hooks, for hosts that carry runs over a transport of their own).

## 0.3.1

### Patch Changes

- 624fe20: The prompt comes back after a remote command that had the terminal as stdin: the line read for it ends when the command does (`Editor.cancelText`), instead of blocking the next prompt with "a line is already being read".

## 0.3.0

### Minor Changes

- 6d86f82: Remote: `toolSchemas` asks a rite.1 server for its tool commands' JSON Schemas (capability `tool.schema`); a command's `info().schemas` holds them, and `link.hello.capabilities` lists the server's capabilities.

## 0.2.0

### Minor Changes

- 59786fa: `riteshjs/jq`: real jq (1.8.2, WebAssembly via jq-wasm) as an opt-in command, in a Web Worker that sees only its input. Input, output, and time limits; control characters in the output are written as text. `jq-worker.js` and `jq.wasm` ship beside it; a strict CSP adds `'wasm-unsafe-eval'` for the worker file alone.
- 59786fa: `riteshjs/net` (and `Rite.net` in the bundle): opt-in network commands that run in the visitor's browser. `ipcalc` (IPv4 and IPv6 address math, strict parsing), `dig` (DNS over HTTPS, the site's resolvers only), `ipv6` (the visitor's IPv4 and IPv6 reachability), and `httping` (HTTPS round trips to endpoints the site names). Output from the network is shown as text, escape sequences included.

## 0.1.0

### Minor Changes

- First release: rite, a shell for the browser on xterm.js. Its own language, an in-memory filesystem with mounts and actions, a line editor with completion and history, 29 commands, easter eggs, and the rite.1 remote protocol with a Go server.
- Themes: `themes.brass`, `themes.tide`, and `themes.dusk` (dark) and `themes.paper` (light), with `rite.setTheme()` to switch at runtime. `rite.size` and `rite.onResize()` report the terminal's size. The host's own motd keeps its SGR colors; one a mount serves is plain.
