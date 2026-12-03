// Runs Neovim's official wasm32-emscripten build (nvim.js, nvim.wasm, nvim.data,
// from the neovim nightly release) as `nvim --embed`, speaking msgpack-RPC.
// Adapted from neovim/src/wasm/nvim-worker.js (Apache-2.0) without the debug
// tracing. stdin is a SharedArrayBuffer ring the page writes; stdout chunks go
// back by postMessage.

// Emscripten starts pthreads from this script's URL; hand those to nvim.js.
if (self.name.startsWith("em-pthread")) {
  importScripts("./nvim.js")
} else {
  main()
}

function main() {
  const CAP = 1 << 16
  // libuv polls stdin on this fd in the emscripten build.
  const STDIN_FD = 9
  let state = null
  let ring = null
  let mod = null

  const unread = () => (Atomics.load(state, 0) - Atomics.load(state, 1) + CAP) % CAP

  // Tells uv__io_poll how many stdin bytes are waiting.
  const markReadable = () => {
    if (mod) mod.ccall("uv_browser_set_readable", null, ["number", "number"], [STDIN_FD, unread()])
  }

  const popByte = () => {
    const head = Atomics.load(state, 0)
    const tail = Atomics.load(state, 1)
    if (head === tail) return -1
    const b = ring[tail]
    Atomics.store(state, 1, (tail + 1) % CAP)
    return b
  }

  const makeArgv = (m, args) => {
    const ptrs = args.map((s) => {
      const len = m.lengthBytesUTF8(s) + 1
      const p = m._malloc(len)
      m.stringToUTF8(s, p, len)
      return p
    })
    const argv = m._malloc((ptrs.length + 1) * 4)
    ptrs.forEach((p, i) => m.setValue(argv + i * 4, p, "*"))
    m.setValue(argv + ptrs.length * 4, 0, "*")
    return { argc: ptrs.length, argv }
  }

  const mkdirp = (m, dir) => {
    let cur = ""
    for (const part of dir.split("/").filter(Boolean)) {
      cur += "/" + part
      try { m.FS.mkdir(cur) } catch { /* exists */ }
    }
  }

  const exited = (code) => {
    postMessage({ type: "exited", code })
    try { mod.ccall("emscripten_force_exit", null, ["number"], [code]) } catch { /* already down */ }
  }

  self.onerror = (e) => { postMessage({ type: "error", text: String(e.message) }) }

  self.onmessage = async (ev) => {
    const msg = ev.data
    if (msg.type === "stdin-hint") { markReadable(); return }
    if (msg.type === "shutdown") {
      if (state) {
        Atomics.store(state, 2, 1)
        Atomics.notify(state, 0)
        markReadable()
      }
      return
    }
    if (msg.type !== "init") return
    try {
      await init(msg)
    } catch (e) {
      postMessage({ type: "error", text: String(e && e.message || e) })
    }
  }

  async function init(msg) {
    state = new Int32Array(msg.sab, 0, 3)
    ring = new Uint8Array(msg.sab, 12, CAP)
    importScripts("./nvim.js")
    const m = await self.createNvim({
      locateFile: (p) => "./" + (p.endsWith(".data") ? "nvim.data" : p),
      noInitialRun: true,
      stdout: () => {},
      stderr: () => {},
      print: () => {},
      printErr: () => {},
      preRun: [(m) => {
        m.ENV.TERM = "xterm-256color"
        m.ENV.HOME = msg.home
        m.ENV.VIMRUNTIME = "/runtime"
        m.ENV.USER = msg.user || "guest"
      }],
    })
    mod = m

    const statePtr = m.ccall("uv_browser_get_shared_state_ptr", "number", [], [])
    postMessage({ type: "shared", memory: m.HEAPU8.buffer, statePtr })

    // stdin: a non-blocking get_char on the shared tty; uv__io_poll does the waiting.
    const stdin = m.FS.streams[0]
    stdin.tty.ops.get_char = () => {
      const b = popByte()
      if (b !== -1) { markReadable(); return b }
      if (Atomics.load(state, 2) === 1) return null
      return undefined
    }
    // stdout: one message per write keeps msgpack frames whole.
    m.FS.streams[1].stream_ops.write = (_stream, buffer, offset, length) => {
      // Copy out of the shared heap; set() wraps signed bytes to 0-255.
      const chunk = new Uint8Array(length)
      chunk.set(buffer.subarray(offset, offset + length))
      postMessage({ type: "stdout", bytes: chunk }, [chunk.buffer])
      return length
    }

    // libuv wants stdin to look like a FIFO, and stat results to be complete.
    const fix = (a) => {
      a.dev ??= 1; a.ino ??= 1; a.mode ??= 0o666; a.nlink ??= 1; a.uid ??= 0; a.gid ??= 0; a.rdev ??= 0
      if (typeof a.size !== "number" || Number.isNaN(a.size)) a.size = 0
      a.blksize ??= 4096; a.blocks ??= 0
      for (const k of ["atime", "mtime", "ctime"]) if (!(a[k] instanceof Date) || Number.isNaN(a[k].getTime())) a[k] = new Date(0)
      return a
    }
    const stdinLike = (p) => (p || "").startsWith("pipe[") || p === "/dev/stdin"
    for (const name of ["fstat", "stat", "lstat"]) {
      const orig = m.FS[name].bind(m.FS)
      m.FS[name] = (...args) => {
        const a = orig(...args)
        const path = name === "fstat" ? m.FS.streams[args[0]]?.path : args[0]
        if (stdinLike(path)) a.mode = 0o010666
        return fix(a)
      }
    }

    mkdirp(m, `${msg.home}/.config/nvim`)
    mkdirp(m, `${msg.home}/.local/share/nvim`)
    // The build ships no tree-sitter parsers; empty files keep the defaults from erroring.
    mkdirp(m, "/runtime/parser")
    for (const p of ["lua", "c", "vim", "vimdoc", "query", "markdown", "markdown_inline"]) {
      try { m.FS.writeFile(`/runtime/parser/${p}.so`, "") } catch { /* exists */ }
    }
    // The site's config sits outside the home tree, so a saved ~/.config/nvim cannot replace it.
    mkdirp(m, "/usr/share/riteshjs")
    m.FS.writeFile("/usr/share/riteshjs/init.lua", msg.config)
    // Site files at their own paths; data null is a new file, so only its directory.
    // A path ending in / is a directory.
    for (const f of msg.files || []) {
      mkdirp(m, f.path.slice(0, f.path.lastIndexOf("/")))
      if (f.data !== null && !f.path.endsWith("/")) m.FS.writeFile(f.path, f.data)
    }
    mkdirp(m, msg.cwd || msg.home)
    m.FS.chdir(msg.cwd || msg.home)

    postMessage({ type: "ready" })
    const { argc, argv } = makeArgv(m, ["nvim", "--embed", "-u", "/usr/share/riteshjs/init.lua", "--cmd", "set noautoread", ...(msg.args || [])])
    try {
      exited(await m._nvim_main(argc, argv))
    } catch (e) {
      if (e && e.name === "ExitStatus") exited(e.status)
      else postMessage({ type: "error", text: String(e && e.stack || e) })
    }
  }
}
