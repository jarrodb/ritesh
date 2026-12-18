# Embedding rite

## Install

```sh
npm install riteshjs
```

```ts
import { createRite } from "riteshjs"
import "riteshjs/rite.css"

const rite = createRite({ element: document.getElementById("term")! })
```

Without a bundler, load the single-script build from a CDN. Each release lists the SRI hashes:

```html
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/riteshjs@0.7.18/dist/rite.css" integrity="sha384-..." crossorigin="anonymous">
<script src="https://cdn.jsdelivr.net/npm/riteshjs@0.7.18/dist/rite.bundle.min.js" integrity="sha384-..." crossorigin="anonymous"></script>
<script>Rite.createRite({ element: document.getElementById("term") })</script>
```

The bundle includes xterm.js; the page needs no other script.

## Options

| Option | Meaning |
|---|---|
| `element` | where the terminal goes; give it a height |
| `hostname`, `user` | the prompt's `user@host`; the user's home is `/home/<user>` |
| `motd` | printed once at the start; SGR colors are kept |
| `files` | `{ path: content }`; content is a string or a function returning one |
| `inodes` | `{ path: InodeSpec }`: directories, links, devices, commands, and actions |
| `mounts` | `[{ path, provider }]`: a subtree served by your own `MountProvider` |
| `commands` | `CommandDef[]` registered in `/bin` (see `commands.md`) |
| `builtins` | `BuiltinDef[]`: commands that run on the session, like `cd`, so what they set stays (see below) |
| `eggs` | easter eggs added to the shipped ones; `false` turns all off |
| `remote` | one rite.1 server, from `riteshjs/remote`; with `auth` from `riteshjs/signin` |
| `sudo` | `false` (default), `true`, or `(password) => boolean` |
| `history` | `"local"` (default, per host and user), `"memory"`, or `false` |
| `persist` | `{ key, store? }`: keep the user's home across reloads (below) |
| `theme`, `font` | xterm colors (`themes.brass`, `tide`, `dusk`, `paper`, or your own) and font; load web fonts before `createRite` |
| `clipboard` | `true` lets a terminal in the terminal (ssh, hop) copy to the clipboard with OSC 52; reads are never answered. Default `false` |
| `onAction` | called for an action inode; `preventDefault()` stops rite's default |
| `onEnd` | the session ended (`exit`, or Ctrl-D on an empty line); dispose the terminal here to close it, or leave it and rite offers a restart |

## Builtins

A command in `/bin` runs in a child process: what it sets is gone when it ends. A builtin runs on the session, so it can set variables, export them, and change the prompt:

```ts
builtins: [{
  name: "use", summary: "switch environment", usage: "use <name>",
  run: async (p, session) => {
    const [name] = p.args
    session.env.TARGET = name
    session.exported.add("TARGET")
    session.env.PROMPT = `%n@${name} %~ %# `
  },
}],
```

In a pipeline a builtin runs on a copy, as `cd` does, and nothing stays. A builtin cannot take the name of one of rite's own.

## Actions

An action inode does something when a visitor `cd`s into it, `open`s it, or `cat`s it:

```ts
inodes: {
  "/home/guest/code": { type: "action", action: { open: "https://github.com/you" } },
  "/home/guest/blog": { type: "action", action: { navigate: "/blog" } },
}
onAction: (e) => { if (e.kind === "navigate") { e.preventDefault(); router.push(e.href!) } },
```

`open` and links accept only `http:` and `https:` URLs.

## Host API

```ts
await rite.ready
const { code } = await rite.exec("ls /bin")   // runs at the prompt, as if typed
rite.print("notice")                           // above the prompt
rite.focus(); rite.fit()                       // call fit() when the element resizes
rite.size                                      // { cols, rows }
const off = rite.onResize(({ cols, rows }) => {}) // after every fit or resize
rite.setTheme(themes.paper)                    // switch colors at runtime
await rite.saved()                             // every home change stored (with persist)
rite.dispose()
```

## A home that persists

```ts
createRite({ element, user: "guest", persist: { key: "example.com:guest" } })
```

What the user writes, makes, or removes in `/home/<user>` is saved to IndexedDB, one home per `key`, and laid over your `files` at the next start, before the motd and `.riterc`. Your files the user never touched follow your site, so an update reaches them; files they edited or removed stay that way; files you add later appear. `/tmp` and the rest of the tree reset on reload. The 1 MiB per file and 8 MiB caps hold.

A change is stored a few milliseconds after it happens; `await rite.saved()` before a reload you start yourself. It rejects when storage refused the last save. If the browser blocks IndexedDB, rite prints one notice and runs memory only. `store` replaces IndexedDB with your own `{ get(key), set(key, value) }`. Two tabs on one key: the last save wins whole. Design: [docs/specs/2026-12-02-ritesh-persist-design.md](specs/2026-12-02-ritesh-persist-design.md).

## Themes

`themes.brass`, `themes.tide`, and `themes.dusk` are dark; `themes.paper` is light. Every text color in each reads at 4.5:1 or more on its background. Both are plain xterm `ITheme` objects, so spread one to change a few colors:

```ts
import { createRite, themes } from "riteshjs"   // or Rite.themes from the bundle
createRite({ element, theme: { ...themes.tide, cursor: "#e0ac4c" } })
```

## A server

```ts
import { remote } from "riteshjs/remote"

createRite({
  element,
  remote: remote({ url: "wss://example.com/rite", at: "/srv", token: () => fetchToken(), commands: ["deploy"] }),
})
```

The server is `github.com/jarrodb/ritesh/server`; see `protocol.md`.

## Sign-in

`riteshjs/signin` signs a person in at the identity provider the server trusts, in the browser (OAuth with PKCE, no server callback, no client secret), and gives `remote` tokens that refresh themselves:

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

`signin` reads the issuers from the server's `/.well-known/rite-signin` and finishes a sign-in the page was sent back from; `auth.error` says why one failed. `storage` picks where the refresh token is kept: `"local"` (default, across tabs and restarts), `"session"` (until the tab closes), or `"memory"` (until reload). How long a sign-in lasts is the provider's refresh token lifetime; turn on refresh token rotation there. Tabs sharing `"local"` storage refresh one at a time.

On the server, give the issuer a `signin` block and serve `signin.Config`:

```json
{"issuers": [{
  "issuer": "https://example.us.auth0.com/",
  "audiences": ["https://hub.example"],
  "tenant": "org_id",
  "signin": {"client": "<SPA client id>", "audience": "https://hub.example", "organization": "organization"}
}]}
```

```go
mux.Handle(signin.ConfigPath, signin.Config(authenticator))
```

`connect-src` must also allow the provider's origin. Provider setup, MCP, and moving an app onto it: [signin.md](signin.md).

## Content Security Policy

- `style-src 'unsafe-inline'`: xterm writes style elements at runtime.
- `connect-src` must allow the rite.1 server's `wss:` origin.
- `script-src` must allow the CDN, with the SRI hash on the tag.

## Keyboard

Esc then Tab moves focus out of the terminal. The page should say so.

## Network tools and jq

Two opt-in add-ons. Both run in the visitor's browser; neither needs a server of yours.

```ts
import { createRite } from "riteshjs"
import * as net from "riteshjs/net"
import * as jq from "riteshjs/jq"

createRite({
  element,
  commands: [
    ...net.commands({ endpoints: { api: "https://api.example.com/healthz" } }),
    jq.command(),
  ],
})
```

`riteshjs/net` gives `ipcalc`, `dig` (DNS over HTTPS), `ipv6` (the visitor's IPv4 and IPv6 reachability), and `httping` (HTTPS round trips). Every address they reach is yours to set: `resolvers` for `dig` (default Cloudflare's), `reachability` for `ipv6` (default `ipv4.icanhazip.com` and `ipv6.icanhazip.com`, which see the visitor's addresses; `false` leaves the command out), and `endpoints` for `httping` (none by default, so no `httping`). A visitor never passes a URL, and redirects are refused. The bundle has them as `Rite.net`.

`riteshjs/jq` is real jq in a Web Worker that gets only its input. Serve `jq-worker.js` and `jq.wasm` from your own origin, beside `jq.js` (a bundler that understands `new URL(..., import.meta.url)` does this), or pass `createWorker` and `wasmURL`. Under a strict CSP, give the worker file its own policy with `'wasm-unsafe-eval'` added; the page's policy stays as it is. Input is capped at 10 MB, output at 10,000 lines, and a run at 5 seconds (`maxInput`, `maxOutputLines`, `timeoutSeconds`).

ICMP ping, traceroute, and mtr cannot run in a browser; nothing here imitates them.
