// Remote commands as a CommandSource: proc.start, stdin, output, signals, exit.
import {
  type Candidate, type CommandInfo, type CommandSource, type Env, EXIT, type Proc, RiteError, type StdioKind, type Tty,
} from "../contracts.js"
import { byteLength, splitByJsonBytes } from "./chunk.js"
import type { Link } from "./link.js"
import { parseCandidates } from "./parse.js"
import type { CompleteParams, ResizeParams, SignalParams, StartParams, StdinParams } from "./protocol.gen.js"
import { type Clock, isRecord, messageOf } from "./wire.js"

/** What the server reports for a killed process; used when the client ends one itself. */
const EXIT_KILLED = 137
const CONNECTION_LOST = "rite: connection lost\n"
/** stdin waits while the socket holds more than this many unsent bytes. */
export const STDIN_HIGH_WATER_BYTES = 256 * 1024
export const STDIN_POLL_MS = 20
/** Used only if a process starts before any hello reported limits. */
const DEFAULT_MAX_MESSAGE_BYTES = 65_536

export interface ProcsConfig {
  link: Link
  clock: Clock
  /** The mount root, absolute, without a trailing slash ("" for "/"). */
  root: string
  /** Names of the variables sent with proc.start. */
  env: readonly string[]
  /** Command names known before the first hello. */
  declared: readonly string[]
  /** Commands may draw full screen (capability term.screen). */
  screen?: boolean
}

/* eslint-disable no-control-regex -- these match the switch to and from the alternate screen */
/** A program switching to and from the alternate screen. */
const SCREEN_ON = /\x1b\[\?(?:1049|1047|47)h/
const SCREEN_OFF = /\x1b\[\?(?:1049|1047|47)l/
/* eslint-enable no-control-regex */
const SWITCHES = ["1049", "1047", "47"].flatMap((m) => [`\x1b[?${m}h`, `\x1b[?${m}l`])
/** The most stdout one write to the terminal carries: xterm yields between writes, not inside one. */
const MAX_BATCH = 64 * 1024
/** What the client writes to leave the screen whatever state it was left in. */
export const SCREEN_RESTORE = "\x1b[0m\x1b[?25h\x1b[?7h\x1b[r\x1b[?1049l"
/** After a terminal command that ended on the alternate buffer: the main buffer keeps margins of its own, reset without moving the cursor. */
export const MAIN_MARGINS_OFF = "\x1b7\x1b[r\x1b8"
/**
 * What the client writes when a terminal command ends: its modes off, and,
 * on the alternate buffer, off it by the mode that switched to it (0: on the
 * normal one). No CSI r on the alternate buffer first: 47 and 1047 carry its
 * cursor back, and CSI r homes it.
 */
export function terminalLeave(altMode: number): string {
  return TERMINAL_MODES_OFF + TERMINAL_RESTORE + (altMode ? `\x1b[?${altMode}l${MAIN_MARGINS_OFF}` : "")
}
/** What the client writes after a terminal command that ended on the main buffer. */
export const TERMINAL_RESTORE = "\x1b[0m\x1b[?25h\x1b[?7h"
/**
 * The modes a terminal command may leave on, turned off when it ends. CAN
 * first, ending a sequence its output left unfinished, then a soft reset
 * (DECSTR): margins, origin, insert, wrap, reverse wrap, cursor
 * keys, and charsets, without moving the cursor, as resetting origin mode
 * alone would. Then what it leaves: keypad, reverse video, left and right
 * margins, cursor blink, mouse, focus, alternate scroll, bracketed paste,
 * synchronized output, automatic newline, the G1 charset, cursor shape, and
 * an open link.
 */
export const TERMINAL_MODES_OFF = "\x18\x1b[!p\x1b[20l\x1b>\x1b[?5l\x1b[?69l\x1b[?12l\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?1004l\x1b[?1007l\x1b[?2004l\x1b[?2026l\x1b(B\x1b)B\x0f\x1b[0 q\x1b]8;;\x07"
/** Whether text may be the start of a switch the next chunk finishes. */
function switchPrefix(text: string): boolean {
  return SWITCHES.some((sw) => sw.length > text.length && sw.startsWith(text))
}

interface Running {
  readonly pid: number
  readonly proc: Proc
  readonly done: Promise<number>
  resolve: (code: number) => void
  /** Output writes, in arrival order. Never rejects. */
  tail: Promise<void>
  /** Nothing more is sent or accepted for this pid. */
  ended: boolean
  /** stdout's reader is gone; further stdout is dropped. */
  broken: boolean
  killed: boolean
  reader: ReadableStreamDefaultReader<string> | undefined
  onAbort: () => void
  /** On the alternate screen: output is drawn raw (filtered as "screen"). */
  screen: boolean
  /** Stdout held back because it may begin a switch to or from the screen. */
  held: string
  /** Draws on the screen, filtered by the terminal. */
  draw: ((data: string) => Promise<void>) | undefined
  /** Keys sent so far, in order. */
  keyTail: Promise<void>
  /** Gives the keys back; set while the process holds them. */
  releaseKeys: (() => void) | undefined
  /** The command's name, as run. */
  name: string
  /**
   * The command is a terminal itself (allKeys, its stdin and stdout this
   * terminal, and the terminal draws): it takes the keys from its start and
   * draws on this terminal's buffers, its switches to and from the alternate
   * screen passed through, until it ends.
   */
  terminal: boolean
  /** Stdout queued on tail and not yet written: what else comes joins it. */
  batch: { text: string } | undefined
  /** Stdin is the raw keys now, not lines: no eof is sent for it. */
  rawKeys: boolean
}

/** The client's cwd relative to the remote root, or "" when it is outside the remote. */
export function remoteCwd(root: string, cwd: string): string {
  if (cwd === root || cwd === root + "/") return ""
  return cwd.startsWith(root + "/") ? cwd.slice(root.length + 1) : ""
}

/** Only the variables the host allows leave the page. */
export function pickEnv(env: Readonly<Env>, allow: readonly string[]): Env {
  const out: Env = {}
  for (const name of allow) {
    const value = Object.hasOwn(env, name) ? env[name] : undefined
    if (value !== undefined) out[name] = value
  }
  return out
}

function wireStdio(kind: StdioKind): "tty" | "pipe" {
  return kind === "tty" ? "tty" : "pipe"
}

/** Read through a call: an abort or an exit can land during any await. */
function isAborted(signal: AbortSignal): boolean {
  return signal.aborted
}

function hasEnded(entry: Running): boolean {
  return entry.ended
}

function abortedCode(signal: AbortSignal): number {
  return signal.reason === "INT" ? EXIT.INTERRUPTED : EXIT_KILLED
}

function exitCode(params: unknown): number {
  const code = isRecord(params) ? params.code : undefined
  if (typeof code !== "number" || !Number.isInteger(code)) return EXIT.FAILURE
  return Math.min(255, Math.max(0, code))
}

export class RemoteProcs implements CommandSource {
  private readonly cfg: ProcsConfig
  private readonly running = new Map<number, Running>()
  /** Pids increase from 1 on each connection and are never reused on it. */
  private lastPid = 0

  constructor(cfg: ProcsConfig) {
    this.cfg = cfg
  }

  get busy(): boolean {
    return this.running.size > 0
  }

  names(): string[] {
    const hello = this.cfg.link.hello
    return hello ? hello.commands.map((command) => command.name) : [...this.cfg.declared]
  }

  info(name: string): CommandInfo | undefined {
    const hello = this.cfg.link.hello
    if (hello) return hello.commands.find((command) => command.name === name)
    if (!this.cfg.declared.includes(name)) return undefined
    return { name, summary: "", usage: name, builtin: false, remote: true }
  }

  async run(name: string, proc: Proc): Promise<number> {
    const { link } = this.cfg
    if (proc.signal.aborted) return abortedCode(proc.signal)
    try {
      await link.ensure(proc.signal)
    } catch (error) {
      if (isAborted(proc.signal)) return abortedCode(proc.signal)
      await proc.err(`rite: ${name}: ${messageOf(error)}\n`).catch(() => undefined)
      return EXIT.CONNECTION_LOST
    }
    // An abort that landed as the connection came up would never reach the listener below.
    if (isAborted(proc.signal)) return abortedCode(proc.signal)
    const pid = ++this.lastPid
    let resolve: (code: number) => void = () => undefined
    const done = new Promise<number>((res) => { resolve = res })
    const entry: Running = {
      pid, name, proc, done, resolve,
      terminal: false,
      batch: undefined,
      tail: Promise.resolve(),
      ended: false,
      broken: false,
      killed: false,
      reader: undefined,
      screen: false,
      held: "",
      draw: undefined,
      keyTail: Promise.resolve(),
      releaseKeys: undefined,
      rawKeys: false,
      onAbort: () => {
        if (proc.signal.reason === "INT") this.signal(entry, "INT")
        else this.kill(entry)
      },
    }
    // Registered before the request leaves: output may follow the result in the same turn.
    this.running.set(pid, entry)
    entry.terminal = this.allKeys(name) && this.canDraw(entry) && proc.stdio.stdin === "tty"
    if (proc.tty) this.syncTty(proc.tty)
    const params: StartParams = {
      pid,
      argv: [name, ...proc.argv.slice(1)],
      cwd: remoteCwd(this.cfg.root, proc.cwd),
      env: pickEnv(proc.env, this.cfg.env),
      stdio: { stdin: wireStdio(proc.stdio.stdin), stdout: wireStdio(proc.stdio.stdout), stderr: wireStdio(proc.stdio.stderr) },
    }
    proc.signal.addEventListener("abort", entry.onAbort, { once: true })
    link.request("proc.start", params).then(
      () => {
        if (!entry.terminal) {
          void this.pump(entry)
          return
        }
        entry.tail = entry.tail.then(() => this.enterTerminal(entry)).catch(() => undefined)
      },
      (error: unknown) => { this.startFailed(entry, name, error) },
    )
    return done
  }

  async complete(argv: readonly string[], index: number, signal: AbortSignal): Promise<Candidate[]> {
    const params: CompleteParams = { argv: [...argv], index }
    const candidates = parseCandidates(await this.cfg.link.request("proc.complete", params, signal))
    if (!candidates) throw new RiteError("EIO", undefined, "malformed proc.complete result")
    return candidates
  }

  /** proc.stdout, proc.stderr, and proc.exit from the server. */
  notification(method: string, params: unknown): void {
    if (!isRecord(params) || typeof params.pid !== "number") return
    const entry = this.running.get(params.pid)
    if (!entry) return
    if (method === "proc.exit") {
      this.end(entry, exitCode(params))
    } else if (typeof params.data === "string") {
      this.output(entry, method === "proc.stdout" ? "stdout" : "stderr", params.data)
    }
  }

  /** A new connection: its pids start again from 1. */
  connected(): void {
    this.lastPid = 0
  }

  /** The connection is gone: no process survives it. */
  lost(): void {
    for (const entry of [...this.running.values()]) this.end(entry, EXIT.CONNECTION_LOST, CONNECTION_LOST)
  }

  /** The host is done: KILL what runs. Call before the link is disposed. */
  dispose(): void {
    for (const entry of [...this.running.values()]) {
      this.kill(entry)
      // The terminal is going away with the host: do not wait on writes it may never take.
      this.end(entry, EXIT_KILLED, undefined, false)
    }
  }

  // ------------------------------------------------------------ one process

  private startFailed(entry: Running, name: string, error: unknown): void {
    // When the connection dropped first, lost() has already ended it.
    if (entry.ended) return
    const errno = error instanceof RiteError ? error.errno : "EIO"
    if (errno === "ENOTCONN") this.end(entry, EXIT.CONNECTION_LOST, CONNECTION_LOST)
    else if (errno === "ENOENT") this.end(entry, EXIT.NOT_FOUND, `rite: command not found: ${name}\n`)
    else if (errno === "EACCES" || errno === "EPERM") this.end(entry, EXIT.NOT_EXECUTABLE, `${name}: ${messageOf(error)}\n`)
    else this.end(entry, EXIT.FAILURE, `${name}: ${messageOf(error)}\n`)
  }

  private output(entry: Running, to: "stdout" | "stderr", data: string): void {
    if (to === "stderr") {
      // Stdout after this goes after it.
      entry.batch = undefined
      entry.tail = entry.tail.then(() => entry.proc.err(data)).catch(() => undefined)
      return
    }
    // Stdout that comes while a write is under way joins the next write: a
    // redraw in many notifications is one draw, not one timer turn of
    // xterm's each.
    if (entry.batch && entry.batch.text.length < MAX_BATCH) {
      entry.batch.text += data
      return
    }
    const batch = { text: data }
    entry.batch = batch
    entry.tail = entry.tail
      .then(() => {
        if (entry.batch === batch) entry.batch = undefined
        if (entry.broken) return undefined
        return this.canDraw(entry) ? this.screenOutput(entry, batch.text) : entry.proc.out(batch.text)
      })
      .catch(() => {
        // The local reader of stdout has exited, or the terminal failed.
        entry.broken = true
        this.kill(entry)
      })
  }

  /** The command takes every key on the screen, ^C included (allKeys in rite.hello). */
  private allKeys(name: string): boolean {
    return this.cfg.link.hello?.commands.find((command) => command.name === name)?.allKeys === true
  }

  /** A process may draw full screen: the client offered it, its stdout is this terminal, and the terminal draws. */
  private canDraw(entry: Running): boolean {
    return this.cfg.screen === true && entry.proc.tty?.screen !== undefined && entry.proc.stdio.stdout === "tty"
  }

  /** Stdout of a process that may draw: lines until it switches to the alternate screen, drawing on it until it switches back. */
  private async screenOutput(entry: Running, chunk: string): Promise<void> {
    // Output that came before the exit is still drawn: end() flushes it.
    if (!entry.proc.tty) return
    if (entry.terminal) {
      await this.terminalOutput(entry, chunk)
      return
    }
    let data = entry.held + chunk
    entry.held = ""
    for (;;) {
      const sw = entry.screen ? SCREEN_OFF.exec(data) : SCREEN_ON.exec(data)
      if (!sw) break
      const before = data.slice(0, sw.index)
      data = data.slice(sw.index + sw[0].length)
      if (entry.screen) {
        await this.draw(entry, before)
        await this.leaveScreen(entry)
      } else {
        if (before !== "") await entry.proc.out(before)
        await this.enterScreen(entry)
      }
    }
    data = this.holdTail(entry, data)
    if (data === "") return
    if (entry.screen) await this.draw(entry, data)
    else await entry.proc.out(data)
  }

  /**
   * A terminal command's output: drawn whole through the terminal's guards,
   * its buffer switches too, since a switch written apart, unguarded, would
   * end a string the command left open outside them.
   */
  private async terminalOutput(entry: Running, chunk: string): Promise<void> {
    await this.enterTerminal(entry)
    if (entry.proc.tty) await this.draw(entry, chunk)
  }

  /** A tail that may begin a switch waits for the next chunk; the rest is returned. */
  private holdTail(entry: Running, data: string): string {
    const esc = data.lastIndexOf("\x1b")
    if (esc < 0 || !switchPrefix(data.slice(esc))) return data
    entry.held = data.slice(esc)
    return data.slice(0, esc)
  }

  /**
   * A terminal command takes the keys and draws, once, on the buffer it is
   * on. Output that comes after it ended (an exit faster than its first
   * draw) is still drawn on its screen, without the keys, so the reset on
   * leaving, queued after it, follows it.
   */
  private async enterTerminal(entry: Running): Promise<void> {
    if (entry.screen) return
    if (entry.ended) entry.screen = true
    else await this.enterScreen(entry, false)
  }

  private async draw(entry: Running, data: string): Promise<void> {
    if (data === "") return
    entry.draw ??= entry.proc.tty?.screen?.(entry.terminal ? "terminal" : "screen")
    await entry.draw?.(data)
  }

  private async enterScreen(entry: Running, alternate = true): Promise<void> {
    const tty = entry.proc.tty
    if (!tty) return
    entry.screen = true
    entry.draw = tty.screen?.(entry.terminal ? "terminal" : "screen")
    if (alternate) await tty.raw("\x1b[?1049h")
    if (entry.proc.stdio.stdin !== "tty" || !tty.keys || entry.releaseKeys) return
    // Stdin becomes the keys: the line being read for it is given up first.
    entry.rawKeys = true
    await entry.reader?.cancel().catch(() => undefined)
    for (let tries = 0; tries < 50 && !entry.ended; tries++) {
      try {
        entry.releaseKeys = tty.keys((keys) => { this.key(entry, keys) }, { replies: entry.terminal })
        return
      } catch {
        // The line read is still unwinding.
        await new Promise<void>((resolve) => { this.cfg.clock.setTimeout(resolve, 0) })
      }
    }
  }

  /** A key on the screen goes to the process, as stdin is sent (split to fit a message, waiting on the socket); ^C is still an interrupt unless the command takes all keys. */
  private key(entry: Running, keys: string): void {
    if (entry.ended || keys === "") return
    if (keys.includes("\x03") && !this.allKeys(entry.name)) {
      this.signal(entry, "INT")
      return
    }
    const budget = this.stdinBudget(entry.pid)
    entry.keyTail = entry.keyTail.then(async () => {
      for (const piece of splitByJsonBytes(keys, budget)) {
        await this.drained(entry)
        if (entry.ended) return
        this.stdin({ pid: entry.pid, data: piece })
      }
    }).catch(() => undefined)
  }

  private async leaveScreen(entry: Running): Promise<void> {
    const tty = entry.proc.tty
    entry.screen = false
    entry.draw = undefined
    const held = entry.releaseKeys !== undefined
    entry.releaseKeys?.()
    entry.releaseKeys = undefined
    // A terminal command's modes go off; on the main buffer, what it drew stays. The terminal
    // says which buffer it is on, and which mode switched it there, as it parsed them.
    if (tty && entry.terminal) await tty.raw(terminalLeave(tty.alternate?.() ?? 0))
    else if (tty) await tty.raw(SCREEN_RESTORE)
    // The line read stdin had was given up for the keys and cannot come
    // back: stdin ends, so a read for a line after the screen is not left
    // waiting.
    if (held && !entry.ended) {
      await entry.keyTail
      this.stdin({ pid: entry.pid, eof: true })
    }
  }

  private signal(entry: Running, signal: SignalParams["signal"]): void {
    if (entry.ended) return
    const params: SignalParams = { pid: entry.pid, signal }
    this.cfg.link.notify("proc.signal", params)
  }

  private kill(entry: Running): void {
    if (entry.killed) return
    entry.killed = true
    this.signal(entry, "KILL")
  }

  /** Resolves run once the output already received is written (unless `flush` is false), then `last` on stderr. */
  private end(entry: Running, code: number, last?: string, flush = true): void {
    if (entry.ended) return
    entry.ended = true
    this.running.delete(entry.pid)
    entry.proc.signal.removeEventListener("abort", entry.onAbort)
    void entry.reader?.cancel().catch(() => undefined)
    // Whatever state a full-screen process left the terminal in, it is restored.
    entry.tail = entry.tail.then(() => (entry.screen ? this.leaveScreen(entry) : undefined)).catch(() => undefined)
    if (last !== undefined) entry.tail = entry.tail.then(() => entry.proc.err(last)).catch(() => undefined)
    if (flush) void entry.tail.then(() => { entry.resolve(code) })
    else entry.resolve(code)
  }

  private async pump(entry: Running): Promise<void> {
    if (entry.ended) return
    const { pid, proc } = entry
    try {
      const reader = proc.stdin.getReader()
      entry.reader = reader
      const budget = this.stdinBudget(pid)
      for (;;) {
        const chunk = await reader.read()
        if (hasEnded(entry)) return
        if (chunk.done) break
        for (const piece of splitByJsonBytes(chunk.value, budget)) {
          await this.drained(entry)
          if (hasEnded(entry)) return
          this.stdin({ pid, data: piece })
        }
      }
    } catch {
      // ^C errors the pipeline's streams; the abort listener has already signaled the process.
      if (proc.signal.aborted || entry.rawKeys) return
    }
    if (!hasEnded(entry) && !entry.rawKeys) this.stdin({ pid, eof: true })
  }

  private stdin(params: StdinParams): void {
    this.cfg.link.notify("proc.stdin", params)
  }

  /** The bytes left for `data` in a proc.stdin message for this pid. */
  private stdinBudget(pid: number): number {
    const max = this.cfg.link.hello?.limits.maxMessageBytes ?? DEFAULT_MAX_MESSAGE_BYTES
    const params: StdinParams = { pid, data: "" }
    const envelope = byteLength(JSON.stringify({ jsonrpc: "2.0", method: "proc.stdin", params }))
    return Math.max(1, max - envelope)
  }

  /** WebSocket has no drain event: poll bufferedAmount until the socket has caught up. */
  private async drained(entry: Running): Promise<void> {
    const { link, clock } = this.cfg
    while (!entry.ended && link.bufferedAmount > STDIN_HIGH_WATER_BYTES) {
      await new Promise<void>((resolve) => { clock.setTimeout(resolve, STDIN_POLL_MS) })
    }
  }

  /** A process with a terminal: tell the server when its size is not the one last sent. */
  private syncTty(tty: Tty): void {
    const { link } = this.cfg
    const { cols, rows } = tty
    if (!Number.isInteger(cols) || !Number.isInteger(rows) || cols <= 0 || rows <= 0) return
    if (cols === link.tty.cols && rows === link.tty.rows) return
    link.tty = { cols, rows }
    const params: ResizeParams = { cols, rows }
    link.notify("tty.resize", params)
  }
}
