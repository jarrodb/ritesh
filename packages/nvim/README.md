# riteshjs-nvim

Real Neovim in a [riteshjs](https://www.npmjs.com/package/riteshjs) shell: Neovim's official wasm32-emscripten build runs `--embed` in a worker, and its UI is drawn into rite's terminal. `nvim`, `vim`, `vi`, and `neovim`, with a Dracula colorscheme (dracula.nvim, vendored) and saves that go into the shell's filesystem.

```sh
npm install riteshjs riteshjs-nvim
```

```ts
import { createRite } from "riteshjs"
import { nvimCommands } from "riteshjs-nvim"

let rite
rite = createRite({
  element,
  persist: { key: "example.com:guest" },
  commands: nvimCommands({ base: "/nvim/", saved: () => rite.saved() }),
})
```

Serve `node_modules/riteshjs-nvim/assets/` at `base` (about 31 MB; served compressed it is about 9 MB).

## Shared memory

Neovim's build needs `SharedArrayBuffer`, so the page must be cross-origin isolated: send `Cross-Origin-Opener-Policy: same-origin` and `Cross-Origin-Embedder-Policy: require-corp`. A host that cannot set headers (GitHub Pages) serves `assets/isolate.js` at its root and uses `isolation`:

```ts
import { isolation, nvimCommands, quote } from "riteshjs-nvim"

const isolate = isolation({ url: "/isolate.js", saved: () => rite.saved() })
const commands = nvimCommands({ base: "/nvim/", saved: () => rite.saved(), isolate })
// after createRite, once:
await rite.ready
const r = isolate.resume()
if (r && (await rite.exec(`cd ${quote(r.cwd)}`)).code === 0) await rite.exec(r.argv.map(quote).join(" "))
```

The first `nvim` in a tab registers the worker and reloads once; the command runs again after the reload. `isolate.js?skip=/path` leaves pages under `/path` alone (pages that load other origins).

## Saving

The editor gets a copy of the user's home at startup. `:w` writes the shell's filesystem; with `saved`, a save to the home waits until riteshjs has stored it, and a refused store keeps the buffer modified. Outside the home, a file the editor was not given is not overwritten.

## Limits

No tree-sitter parsers in the build (legacy syntax), no other plugins or LSP. Tab and Ctrl-I are one key, as in terminal Neovim.

## Licenses

MIT. Neovim is Apache-2.0 (`assets/LICENSE-neovim`); `nvim.js`, `nvim.wasm`, and `nvim.data` are its unmodified nightly build. dracula.nvim is MIT (`assets/LICENSE-dracula.nvim`).
