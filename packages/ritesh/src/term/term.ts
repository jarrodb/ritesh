import type { OutputPolicy, Term, TermSize, Theme } from "../contracts.js"
import { clipboardText, createOutputFilter, filterOutput, isTerminalReply } from "./filter.js"

interface Disposable {
  dispose(): void
}

interface UnicodeProvider {
  wcwidth(codePoint: number): 0 | 1 | 2
}

/** The parts of xterm's parser that guard a terminal in the terminal. A handler returning true swallows the sequence. */
interface ParserLike {
  registerEscHandler(id: { final: string }, handler: () => boolean): Disposable
  registerCsiHandler(id: { prefix?: string; final: string }, handler: (params: (number | number[])[]) => boolean): Disposable
  registerOscHandler(ident: number, handler: (data: string) => boolean): Disposable
}

/** The part of xterm's Terminal (browser or headless) that rite uses. */
export interface XtermLike {
  readonly cols: number
  readonly rows: number
  readonly parser: ParserLike
  readonly buffer: { readonly active: { readonly type: string } }
  write(data: string, callback?: () => void): void
  onData(listener: (data: string) => void): Disposable
  /** Mouse reports in the X10 and default encodings, one byte per character. */
  onBinary(listener: (data: string) => void): Disposable
  onResize(listener: (size: { cols: number; rows: number }) => void): Disposable
  readonly unicode: { register(provider: UnicodeProvider): void; activeVersion: string }
  dispose(): void
  focus?(): void
  /** Browser and headless xterm both have options; a theme change applies on the next render. */
  readonly options?: { theme?: object }
}

export interface UnicodeAddonLike {
  activate(terminal: { unicode: { register(provider: UnicodeProvider): void } }): void
}

/**
 * Builds the Term contract over an xterm instance. The unicode11 addon is
 * activated against a capture object first so rite keeps the provider for
 * its own width calculations, then the provider is registered on the real
 * terminal.
 */
export function createTerm(xterm: XtermLike, unicode: UnicodeAddonLike, hooks: { fit?: () => void; clipboard?: (text: string) => void } = {}): Term {
  let provider: UnicodeProvider | undefined
  unicode.activate({ unicode: { register: (p) => { provider = p } } })
  if (provider) {
    xterm.unicode.register(provider)
    xterm.unicode.activeVersion = "11"
  }
  const disposables: Disposable[] = []
  // After the terminal's own text, rite's next write starts with CAN: a
  // sequence it left open is aborted (CAN never runs one) rather than
  // finished, outside the guards, by rite's text.
  let afterTerminal = false
  const send = (text: string): Promise<void> => {
    const lead = afterTerminal ? "\x18" : ""
    afterTerminal = false
    return new Promise((resolve) => { xterm.write(lead + text, resolve) })
  }
  // A terminal in the terminal (ssh, hop) writes unchanged ("terminal"),
  // and while xterm parses what it wrote, these refuse what reaches outside
  // the terminal: a full reset, window operations, color changes and resets
  // (queries are answered), and clipboard reads. xterm reads every byte, so nothing
  // passes by being read differently here.
  let guarded = false
  const colorSet = (data: string, pairs: boolean): boolean =>
    guarded && data.split(";").some((v, k) => (!pairs || k % 2 === 1) && v !== "?")
  disposables.push(
    xterm.parser.registerEscHandler({ final: "c" }, () => guarded),
    xterm.parser.registerCsiHandler({ final: "t" }, () => guarded),
    xterm.parser.registerOscHandler(4, (data) => colorSet(data, true)),
    ...[10, 11, 12].map((n) => xterm.parser.registerOscHandler(n, (data) => colorSet(data, false))),
    ...[104, 110, 111, 112].map((n) => xterm.parser.registerOscHandler(n, () => guarded)),
    xterm.parser.registerOscHandler(52, (data) => {
      const text = guarded ? clipboardText(data) : undefined
      if (text !== undefined) hooks.clipboard?.(text)
      return true
    }),
  )
  // Which mode switched to the alternate buffer, as xterm parsed it: 47 and
  // 1047 are left otherwise than 1049. Only a switch from the normal buffer
  // counts, the first in a list. Noted, not handled: xterm switches.
  let altMode = 1049
  disposables.push(xterm.parser.registerCsiHandler({ prefix: "?", final: "h" }, (params) => {
    if (xterm.buffer.active.type !== "normal") return false
    const mode = params.map((p) => (Array.isArray(p) ? p[0] : p)).find((m) => m === 47 || m === 1047 || m === 1049)
    if (mode !== undefined) altMode = mode
    return false
  }))
  // The guards are on from just before this text is parsed to just after: writes are parsed in order.
  const sendGuarded = (text: string): Promise<void> => new Promise((resolve) => {
    afterTerminal = true
    xterm.write("", () => { guarded = true })
    xterm.write(text, () => { guarded = false; resolve() })
  })
  return {
    write(data: string, policy: OutputPolicy): Promise<void> {
      return policy === "terminal" ? sendGuarded(data) : send(filterOutput(data, policy))
    },
    writer(policy: OutputPolicy): (chunk: string) => Promise<void> {
      if (policy === "terminal") return sendGuarded
      const filter = createOutputFilter(policy)
      return (chunk) => send(filter(chunk))
    },
    alternate(): number {
      return xterm.buffer.active.type === "alternate" ? altMode : 0
    },
    onInput(listener: (data: string) => void, o: { replies?: boolean } = {}): () => void {
      const d = xterm.onData((data) => {
        if (o.replies || !isTerminalReply(data)) listener(data)
      })
      // A report past column or row 95 has a byte stdin's text cannot carry: dropped, not sent malformed.
      // eslint-disable-next-line no-control-regex -- one byte per character
      const b = xterm.onBinary((data) => { if (/^[\x00-\x7f]*$/.test(data)) listener(data) })
      disposables.push(d, b)
      return () => { d.dispose(); b.dispose() }
    },
    onResize(listener: (size: TermSize) => void): () => void {
      const d = xterm.onResize(({ cols, rows }) => { listener({ cols, rows }) })
      disposables.push(d)
      return () => { d.dispose() }
    },
    get size(): TermSize {
      return { cols: xterm.cols, rows: xterm.rows }
    },
    setTheme(theme: Theme): void {
      if (xterm.options) xterm.options.theme = { ...theme }
    },
    width(codePoint: number): 0 | 1 | 2 {
      if (provider) return provider.wcwidth(codePoint)
      return codePoint < 0x20 ? 0 : 1
    },
    focus(): void {
      xterm.focus?.()
    },
    fit(): void {
      hooks.fit?.()
    },
    dispose(): void {
      for (const d of disposables) d.dispose()
      xterm.dispose()
    },
  }
}
