# ritesh

`rite` is a shell for the browser, built on [xterm.js](https://xtermjs.org). Embed it in a page, give it your own files and commands, and optionally connect it to a server.

<a href="https://jarrod.md/ritesh/"><picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/demo-brass.svg">
  <img alt="A rite session: cat, a pipe into head, tee and wc, and sudo refusing the guest" src="docs/demo-paper.svg">
</picture></a>

**[Try it in your browser.](https://jarrod.md/ritesh/)**

rite has its own small language: quoting, `|`, `&&`, `||`, `;`, redirects into an in-memory filesystem (the user's home can persist across visits), `$VARS`, globs, and aliases. It is not bash; see [docs/language.md](docs/language.md).

> Status: 0.7.17.

## Use

```sh
npm install riteshjs
```

```ts
import { createRite, defineCommand } from "riteshjs"
import "riteshjs/rite.css"

const hello = defineCommand({
  name: "hello",
  summary: "say hello",
  usage: "hello [name]",
  run: async (p) => { await p.out(`hello, ${p.args[0] ?? "world"}\n`) },
})

createRite({
  element: document.getElementById("term")!,
  hostname: "example",
  motd: "type help",
  files: { "/home/guest/about.txt": "about this site\n" },
  commands: [hello],
})
```

From a CDN, with no build step:

```html
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/riteshjs@VERSION/dist/rite.css">
<script src="https://cdn.jsdelivr.net/npm/riteshjs@VERSION/dist/rite.bundle.min.js"></script>
<script>Rite.createRite({ element: document.getElementById("term") })</script>
```

Release notes list the SRI hashes for each version.

## Server

`github.com/jarrodb/ritesh/server` serves a read-only filesystem and commands to rite over the [rite.1 protocol](docs/protocol.md).

```mermaid
flowchart LR
  page[page with rite] <-->|WebSocket, rite.1| server[ritesh/server]
  server --> fs[fs.FS]
  server --> cmds[commands]
```

### Tools

`github.com/jarrodb/ritesh/server/tool` defines a command once, with a typed input, result, and events, and serves it three ways: as a command in a shell (`tool.CLI`), as a rite command (`tool.AddRite`), and as an MCP tool for agents (`tool.MCPServer`, over the official Go SDK). argv, `--help`, and validation come from the input's JSON Schema; `--json` and `--jsonl` give the result as JSON. Design: [docs/specs/2026-11-28-ritesh-tools-design.md](docs/specs/2026-11-28-ritesh-tools-design.md).

```go
type pingIn struct {
	Host  string `json:"host" arg:"1" jsonschema:"the host to ping"`
	Count int    `json:"count,omitempty" short:"c" jsonschema:"how many probes"`
}

reg := tool.NewRegistry()
tool.MustRegister(reg, tool.Tool[pingIn, pingOut, tool.None]{Name: "ping", Summary: "ping a host", Run: ping})

tool.AddRite(srv, reg, tool.RiteOptions{})                                   // rite terminal
mcpSrv := tool.MCPServer(reg, &mcp.Implementation{Name: "x", Version: "1"}, tool.MCPOptions{}) // agents
os.Exit(tool.CLI(ctx, reg, os.Args[1:], tool.IO{Stdout: os.Stdout, Stderr: os.Stderr}))  // shell
```

A client that wants the schemas passes `toolSchemas: true` to `remote()`.

### Sign-in

People sign in at the operator's OIDC provider from the browser (`riteshjs/signin`), agents get tokens for MCP from the same provider, and `server/oidc` checks both; `server/signin` serves the sign-in config and puts MCP behind bearer tokens. ritesh keeps no users or sessions. Setup, with an OpenTofu example for Auth0: [docs/signin.md](docs/signin.md).

### Sensors

Run those commands on other machines. A sensor connects out to a hub (no inbound port), proves who it is with its Ed25519 key, and runs what the hub asks; every frame is signed both ways and bound to its connection, so the transport can delay or drop frames but not forge, replay, or reorder them. `server/link` is the wire, `server/hub` enrolls sensors (a code an operator approves, or a tenant's join token), lists them per tenant, and carries runs to them, and `server/sensor` is the sensor's side. Storage is a `hub.Store`: `hub.NewFileStore` keeps it in a file, or bring your own database. Design: [docs/specs/2026-12-06-ritesh-sensors-design.md](docs/specs/2026-12-06-ritesh-sensors-design.md).

## Develop

```sh
npm ci
npm run build
npm run lint
npm test
npm run check:package
(cd server && go test -race ./...)
```

`npm run demo:record` re-records the README's session (`docs/demo-*.svg`) from the real shell; run it after changing the page's look or the shell's output.

## License

MIT. See [LICENSE](LICENSE). The bundle includes xterm.js; see [THIRD_PARTY_NOTICES](packages/ritesh/THIRD_PARTY_NOTICES).
