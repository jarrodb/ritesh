import type { CommandDef, Proc } from "riteshjs"
import { config, dracula } from "./files.gen.js"
import { decoder } from "./keys.js"
import type { Isolation } from "./isolation.js"
import { Nvim } from "./rpc.js"
import { Screen } from "./screen.js"

const ESC = "\x1b["
export const NAMES = ["nvim", "vim", "vi", "neovim"] as const

export interface NvimOptions {
  /** Where the host serves this package's assets/ (nvim.js, nvim.wasm, nvim.data, worker.js), ending in "/". */
  base: string
  /** Normally `() => rite.saved()`: a save to the home waits for it, and a rejection fails the write. */
  saved?: () => Promise<void>
  /** For hosts that cannot send COOP/COEP: see `isolation()`. */
  isolate?: Isolation
}

type File = { path: string; data: string | null }
// The home tree is small; the bound keeps a runaway one from stalling startup.
const MAX_FILES = 500

/** The user's whole home tree, so :edit and file browsing see what the shell has. */
async function homeFiles(p: Proc, home: string): Promise<File[]> {
  const out: File[] = []
  const walk = async (dir: string): Promise<void> => {
    let entries
    try {
      entries = await p.fs.list(dir, "/")
    } catch {
      return
    }
    for (const e of entries) {
      if (out.length >= MAX_FILES) return
      const path = `${dir}/${e.name}`
      if (e.type === "dir") {
        // Directories, even empty ones, exist on the editor side too.
        out.push({ path: `${path}/`, data: null })
        await walk(path)
      } else if (e.type === "file") {
        try {
          out.push({ path, data: await p.fs.read(path, "/") })
        } catch {
          // unreadable: leave it out
        }
      }
    }
  }
  await walk(home)
  return out
}

/** Files named on the command line, from anywhere in the shell's filesystem. */
async function argFiles(p: Proc): Promise<File[]> {
  const out: File[] = []
  for (const a of p.args) {
    if (a.startsWith("-") || a.startsWith("+")) continue
    const path = p.fs.resolve(a, p.cwd)
    try {
      out.push({ path, data: await p.fs.read(path, p.cwd) })
    } catch {
      // A new file: the editor gets its directory so :w works.
      out.push({ path, data: null })
    }
  }
  return out
}

/** `nvim`, `vim`, `vi`, and `neovim`: Neovim's official wasm build, saving into the shell. */
export function nvimCommands(o: NvimOptions): CommandDef[] {
  return NAMES.map((name): CommandDef => ({
    name,
    summary: name === "nvim" ? "Neovim, the real one, in your browser" : "Neovim",
    usage: `${name} [file...]`,
    run: async (p) => {
      const tty = p.tty
      if (!tty?.keys || p.stdio.stdin !== "tty") {
        await p.err(`${name}: needs a terminal\n`)
        return 1
      }
      if (!globalThis.crossOriginIsolated) {
        if (o.isolate) {
          await p.out(`${name}: one-time reload to turn on shared memory...\n`)
          await o.isolate.ensure([name, ...p.args], p.cwd)
        }
        await p.err(`${name}: this page cannot give the editor shared memory (it needs cross-origin isolation)\n`)
        return 1
      }

      const user = p.env.USER ?? "guest"
      const home = p.env.HOME ?? `/home/${user}`
      let cols = tty.cols
      let rows = tty.rows
      const screen = new Screen(cols, rows)
      // tty.raw is async; keep frames in order. After teardown, frames are dropped.
      let open = true
      let writes = Promise.resolve()
      const write = (s: string) => { writes = writes.then(() => (open ? tty.raw(s) : undefined)) }
      const boot = [...(await homeFiles(p, home)), ...(await argFiles(p))]
      const plugins = Object.entries(dracula).map(([path, data]) => ({ path: `${home}/.local/share/nvim/site/pack/vendor/start/dracula.nvim/${path}`, data }))
      // Before the screen changes: a worker that cannot start (base on another origin) leaves the prompt as it was.
      let nvim: Nvim
      try {
        nvim = new Nvim(o.base, { args: [...p.args], files: [...plugins, ...boot], config, cwd: p.cwd, user, home })
      } catch (e) {
        await p.err(`${name}: ${e instanceof Error ? e.message : String(e)}\n`)
        return 1
      }
      await tty.raw(`${ESC}?1049h${ESC}2J${ESC}H  loading neovim...`)
      // Each write goes into the shell's filesystem before the editor's write
      // finishes, so a failure keeps the buffer modified.
      const loaded = new Set(boot.map((f) => f.path))
      nvim.handle("riteshjs:write", async (params) => {
        const [path, data, how] = params as [string, string, string | undefined]
        const mode = how === "append" ? "append" : "truncate"
        const inHome = path === home || path.startsWith(`${home}/`)
        // Outside home only files the editor was given, or new ones: a shell
        // file it never saw would be replaced by whatever the editor wrote.
        if (!inHome && !loaded.has(path) && (await p.fs.stat(path, "/").then(() => true, () => false))) {
          throw new Error(`${path} was not opened from the shell; open it with nvim ${path}`)
        }
        const dir = path.slice(0, path.lastIndexOf("/")) || "/"
        await p.fs.mkdir(dir, "/", { parents: true }).catch(() => undefined)
        await p.fs.write(path, "/", data, { mode })
        loaded.add(path)
        if (inHome && o.saved) {
          await o.saved().catch((e: unknown) => {
            throw new Error(`the browser would not keep it (${e instanceof Error ? e.message : String(e)})`)
          })
        }
        return true
      })
      nvim.on("redraw", (events) => {
        const out = screen.redraw(events)
        if (out) write(out)
      })
      const timeout = (ms: number, what: string) => {
        const t = new Promise<never>((_, rej) => setTimeout(() => { rej(new Error(`${what} timed out`)) }, ms))
        t.catch(() => undefined)
        return t
      }
      const aborted = new Promise<never>((_, rej) => { p.signal.addEventListener("abort", () => { rej(new Error("interrupted")) }, { once: true }) })
      const exited = nvim.exited.then((c) => { throw new Error(`exited with ${c} while starting`) })
      for (const pr of [aborted, exited]) pr.catch(() => undefined)
      let off = (): void => undefined
      let resize: ReturnType<typeof setInterval> | undefined
      let code = 1
      let failure: string | undefined
      try {
        await Promise.race([nvim.ready, exited, aborted, timeout(90_000, "loading")])
        await Promise.race([nvim.request("nvim_ui_attach", [cols, rows, { rgb: true, ext_linegrid: true }]), exited, aborted, timeout(20_000, "starting")])
        // The write hook calls back on this channel.
        const [chan] = (await nvim.request("nvim_get_api_info")) as [number]
        nvim.notify("nvim_set_var", ["riteshjs_channel", chan])
        // Pastes arrive bracketed, whole.
        await tty.raw(`${ESC}?2004h`)
        const feed = decoder(
          (k) => { nvim.notify("nvim_input", [k]) },
          (text) => { nvim.notify("nvim_paste", [text, true, -1]) },
        )
        off = tty.keys(feed)
        resize = setInterval(() => {
          if (tty.cols === cols && tty.rows === rows) return
          cols = tty.cols
          rows = tty.rows
          nvim.notify("nvim_ui_try_resize", [cols, rows])
        }, 200)
        code = await Promise.race([nvim.exited, aborted])
      } catch (e) {
        failure = e instanceof Error ? e.message : String(e)
      } finally {
        clearInterval(resize)
        off()
        nvim.kill()
        await writes
        open = false
        await tty.raw(`${ESC}?2004l${ESC}0m${ESC}0 q${ESC}?25h${ESC}?1049l`)
      }
      if (failure !== undefined) {
        await p.err(`${name}: ${failure}\n`)
        return 1
      }
      return code
    },
  }))
}
