import { addExtension, pack, unpack, unpackMultiple } from "msgpackr"

// Buffer, Window, and Tabpage handles arrive as msgpack EXT 0, 1, 2.
for (const type of [0, 1, 2]) {
  addExtension({
    type,
    unpack: (data: Uint8Array): unknown => ({ ext: type, id: unpack(data) as unknown }),
    pack: (v: { id: number }) => pack(v.id),
  })
}

const CAP = 1 << 16
const STDIN_FD = 9

export type WorkerMsg =
  | { type: "stdout"; bytes: Uint8Array }
  | { type: "shared"; memory: SharedArrayBuffer; statePtr: number }
  | { type: "ready" }
  | { type: "exited"; code: number }
  | { type: "error"; text: string }

export interface Boot {
  args: string[]
  files: Array<{ path: string; data: string | null }>
  config: string
  cwd: string
  user: string
  /** The shell user's home, so ~ means the same in the editor. */
  home: string
}

type Pending = { resolve: (v: unknown) => void; reject: (e: Error) => void }

/**
 * One embedded Neovim in a worker. Requests go in through a SharedArrayBuffer
 * ring that the C side polls; responses and redraw notifications come back as
 * msgpack-RPC on stdout.
 */
export class Nvim {
  private readonly worker: Worker
  private readonly sab = new SharedArrayBuffer(12 + CAP)
  private readonly state = new Int32Array(this.sab, 0, 3)
  private readonly ring = new Uint8Array(this.sab, 12, CAP)
  private shared: Int32Array | undefined
  private buf = new Uint8Array(0)
  /** Bytes waiting for room in the ring; long pastes go in over several flushes. */
  private out: Uint8Array[] = []
  private flushTimer: ReturnType<typeof setTimeout> | undefined
  private nextId = 1
  private readonly pending = new Map<number, Pending>()
  private readonly handlers = new Map<string, (params: unknown[]) => void>()
  private readonly methods = new Map<string, (params: unknown[]) => Promise<unknown>>()
  readonly ready: Promise<void>
  readonly exited: Promise<number>

  constructor(base: string, boot: Boot) {
    this.worker = new Worker(`${base}worker.js`, { name: "nvim" })
    let onReady: () => void = () => undefined
    let onExit: (code: number) => void = () => undefined
    let onFail: (e: Error) => void = () => undefined
    this.ready = new Promise<void>((res, rej) => { onReady = res; onFail = rej })
    this.exited = new Promise<number>((res) => { onExit = res })
    this.worker.onmessage = (ev: MessageEvent<WorkerMsg>) => {
      const m = ev.data
      if (m.type === "stdout") this.feed(m.bytes)
      else if (m.type === "shared") this.shared = new Int32Array(m.memory, m.statePtr, 1 + 256 + 256)
      else if (m.type === "ready") onReady()
      else if (m.type === "exited") onExit(m.code)
      else { onFail(new Error(m.text)); onExit(1) }
    }
    this.worker.onerror = (e) => { onFail(new Error(e.message)); onExit(1) }
    this.worker.postMessage({ type: "init", sab: this.sab, ...boot })
  }

  on(method: string, cb: (params: unknown[]) => void): void {
    this.handlers.set(method, cb)
  }

  /** Answers the editor's rpcrequest calls; a throw becomes the request's error. */
  handle(method: string, fn: (params: unknown[]) => Promise<unknown>): void {
    this.methods.set(method, fn)
  }

  request(method: string, params: unknown[] = []): Promise<unknown> {
    const id = this.nextId++
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject })
      this.send(pack([0, id, method, params]))
    })
  }

  notify(method: string, params: unknown[] = []): void {
    this.send(pack([2, method, params]))
  }

  kill(): void {
    clearTimeout(this.flushTimer)
    for (const p of this.pending.values()) p.reject(new Error("nvim stopped"))
    this.pending.clear()
    this.worker.terminate()
  }

  private send(bytes: Uint8Array): void {
    this.out.push(bytes)
    if (this.flushTimer === undefined) this.flush()
  }

  private flush(): void {
    this.flushTimer = undefined
    let head = Atomics.load(this.state, 0)
    const start = head
    while (this.out.length > 0) {
      const chunk = this.out[0] ?? new Uint8Array(0)
      let i = 0
      for (; i < chunk.length; i++) {
        const next = (head + 1) % CAP
        if (next === Atomics.load(this.state, 1)) break
        this.ring[head] = chunk[i] ?? 0
        head = next
      }
      if (i < chunk.length) {
        this.out[0] = chunk.subarray(i)
        break
      }
      this.out.shift()
    }
    // Full: try again once the editor has read some.
    if (this.out.length > 0) this.flushTimer = setTimeout(() => { this.flush() }, 5)
    if (head === start) return
    Atomics.store(this.state, 0, head)
    if (this.shared) {
      // Wake the C side poll if it is waiting now; the hint below covers it if not.
      const n = (head - Atomics.load(this.state, 1) + CAP) % CAP
      Atomics.store(this.shared, 1 + STDIN_FD, n)
      Atomics.add(this.shared, 0, 1)
      Atomics.notify(this.shared, 0, 1)
    }
    this.worker.postMessage({ type: "stdin-hint" })
  }

  private feed(bytes: Uint8Array): void {
    const all = new Uint8Array(this.buf.length + bytes.length)
    all.set(this.buf)
    all.set(bytes, this.buf.length)
    let used = 0
    try {
      unpackMultiple(all, (msg: unknown, _start?: number, end?: number) => {
        used = end ?? all.length
        this.dispatch(msg)
      })
      used = all.length
    } catch (e) {
      // A message cut across chunks: keep the tail for the next one.
      const incomplete = e instanceof Error && ((e as { incomplete?: boolean }).incomplete === true || /end of|incomplete|outside the bounds/i.test(e.message))
      if (!incomplete) throw e
    }
    this.buf = all.slice(used)
  }

  private dispatch(msg: unknown): void {
    if (!Array.isArray(msg)) return
    const [kind, a, b, c] = msg as [number, unknown, unknown, unknown]
    if (kind === 1) {
      const p = this.pending.get(a as number)
      if (!p) return
      this.pending.delete(a as number)
      if (b) p.reject(new Error(Array.isArray(b) ? String(b[1]) : JSON.stringify(b)))
      else p.resolve(c)
    } else if (kind === 2) {
      this.handlers.get(a as string)?.(b as unknown[])
    } else if (kind === 0) {
      const fn = this.methods.get(b as string)
      const reply = (err: string | null, result: unknown) => { this.send(pack([1, a, err, result])) }
      if (!fn) { reply(`no method ${String(b)}`, null); return }
      fn(c as unknown[]).then((r) => { reply(null, r ?? null) }, (e: unknown) => { reply(e instanceof Error ? e.message : String(e), null) })
    }
  }
}
