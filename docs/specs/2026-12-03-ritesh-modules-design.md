# ritesh modules: raw keys, games, nvim, dracula, emacs

## Goal

Move what jarrod.md built on top of riteshjs into ritesh, so any host gets it: full-screen games, real Neovim, the Dracula theme, and an emacs egg. jarrod.md then imports them.

## Constraints

- Opt-in where it is heavy: games and nvim are not in the core bundle.
- Neovim's wasm build is about 31 MB unpacked; a host that only wants a shell must not install it.
- No new globals in core; output still goes through `term` with a policy.
- Chromium, Firefox, WebKit.

## Design

### Raw keys (core)

`Tty.keys(listener: (data: string) => void, o?: { gesture?: (g: "tap" | "up" | "down" | "left" | "right") => void }): () => void`.

- Only a process whose stdin is the tty can take raw keys; in a pipeline, or with stdin redirected, `keys` throws `ENOTSUP`. Not while a `tty.read` is active, and `tty.read` refuses while raw keys are held.
- Esc then Tab still moves focus off the terminal, for keyboard users. Shift+F3 is lost: its sequence reads as a cursor report.
- While held, input is routed in `rite.ts` before the editor sees it: no decoding, no key eggs, no interrupt. ^C arrives as `"\x03"`; the command decides to quit. The data is what xterm emits: VT sequences for keys, text for pastes and IME commits, possibly several keys per call.
- Gestures (touch on the terminal) go to `gesture`, never as fake keys, so a tap stays apart from Enter.
- Released by the returned function, or by the kernel when the process ends for any reason (exit, abort, dispose). Each grant has a token; a stale release does nothing. One holder at a time; a second call from the same process replaces its listener.
- Release resets bracketed paste, SGR, cursor shape and visibility. When the process ends or is interrupted still holding the keys, the kernel releases them and also leaves the alternate screen (only then: leaving it when not on it moves the cursor).

`riteshjs` exports `splitKeys(data): string[]` (one key each) and `keyName(key)` (`ArrowUp`, `q`, `Q`, `C-c`, `Enter`, `Escape`) for commands that want names.

### Dracula (core)

`themes.dracula`: the owner's palette (#282a36 background), alongside brass, tide, dusk, paper.

### emacs egg (core)

A new trigger, `{ missing: name }`, runs in the kernel's not-found branch, after builtins, PATH, and remote lookup, so a real `emacs` always wins. The egg: a boot screen ("Eight Megabytes And Constantly Swapping"), a package count that climbs, a progress bar that stalls at 99%, then a line pointing at `vi`. It holds `tty.keys`, so ^C or any key ends it early with exit 0. Without a tty it prints one line. Shipped in `eggs`; `eggs: false` turns it off.

### riteshjs/games (subpath of riteshjs)

`games.commands({ scores? })`: `snake` and `netris` (with its bot), moved from jarrod.md with their tests. They read `tty.keys` through `splitKeys` and `keyName`, one key at a time, and touch through `gesture` (netris: tap drops, Enter rematches, as now). Best scores go to `scores` (`{ get(game), set(game, n) }`), default localStorage `rite:<host>:<user>:best:<game>`. `./games` joins the package exports, size-limit, and attw checks.

### riteshjs-nvim (new package, packages/nvim)

`nvimCommands({ base, saved?, isolate? })`, one factory, callable before `createRite` (each option is read when a command runs):

- `base`: URL where the host serves `nvim.js`, `nvim.wasm`, `nvim.data`, `worker.js` from the package's `assets/`. A Vite host imports them with `?url`; others copy the folder.
- `saved`: `() => Promise<void>`, normally `() => rite.saved()`. A home file's save waits on it; a rejection fails the write, so the buffer stays modified and `:wq` stays.
- Moved from jarrod.md: rpc, screen, worker, init.lua, vendored dracula.nvim; the rule that a file outside home the editor never loaded is not overwritten.
- Keys: `tty.keys`, decoded from VT to Neovim notation: arrows, Home/End/PgUp/PgDn/Ins/Del, F1-F12 with modifiers (CSI `;m`), C-a..C-z, ESC-prefixed as M-. Tab and C-i are one key, as in terminal Neovim. Bracketed paste is turned on at start and off at teardown; a paste split across chunks is buffered to its end marker and sent with `nvim_paste`.
- Teardown always, in `finally`: stop the worker, drop frames not yet written, restore the screen; the kernel reset backs it up.

Core change for `saved`: when `persist` is set but storage could not be opened, `Rite.saved()` rejects (`not kept`), so callers see that nothing is stored.

Isolation: `isolate.js` (COOP/COEP/CORP on same-origin responses) ships in `assets/` and must be served at a path whose scope covers the page. `isolation({ url })` returns `{ ensure(argv, cwd): Promise<boolean>, resume(): { argv, cwd } | undefined }`. `ensure` awaits `saved`, registers the worker, records argv and cwd in sessionStorage, and reloads once per tab; false when it cannot. The host calls `resume()` after `rite.ready` and, only when `crossOriginIsolated`, runs `cd` and then argv if `cd` succeeded. A host that sends the headers itself skips all of it.

Packaging: `riteshjs-nvim` with `riteshjs` as a peer (`^0.6.0`), `assets/` (Neovim files unmodified, `LICENSE-neovim` Apache-2.0, dracula.nvim `LICENSE.md` MIT), publint, attw, pack smoke.

### jarrod.md

Drops `src/games`, `src/nvim`, `src/keys.ts`, `public/nvim`, `public/isolate.js`; imports `riteshjs/games`, `riteshjs-nvim`, `themes.dracula`. Its own score keys move through the `scores` option.

## Phases

1. Core: `Tty.keys` with swipes, `keyName`, `themes.dracula`, emacs egg. Tests.
2. `riteshjs/games` subpath. Tests moved and passing.
3. `riteshjs-nvim` package: code, assets, isolation helper, VT-to-notation keys. Unit tests; e2e on Chromium, Firefox, WebKit (CI).
4. Release riteshjs 0.6.0 and riteshjs-nvim 0.1.0. The first publish of riteshjs-nvim is by hand (no package to attach a trusted publisher to yet).
5. jarrod.md on both; delete its copies; deploy.

## Decisions

- nvim as its own package, not a riteshjs subpath: 31 MB on every riteshjs install for a feature most hosts skip.
- Games as a subpath: under 20 kB, no assets.
- Raw input through `Tty`, not page-level key capture: xterm already decodes keys, pastes, and IME; a command stays within its own tty, and a remote command could later use the same path.
