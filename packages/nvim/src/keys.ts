// Terminal input, as riteshjs's Tty.keys delivers it (VT sequences, pastes,
// IME text), to Neovim's key notation for nvim_input. Bracketed pastes come out
// whole, for nvim_paste.

const PASTE_START = "\x1b[200~"
const PASTE_END = "\x1b[201~"

// CSI (ESC [ params final), SS3 (ESC O x), ESC plus one character (Alt), or one code point.
// eslint-disable-next-line no-control-regex -- matching terminal escape sequences is the point
const KEY = /\x1b\[[0-?]*[ -/]*[@-~]|\x1bO.|\x1b[^[O]|\x1b|[\s\S]/gu

const TILDE: Record<string, string> = {
  1: "Home", 2: "Insert", 3: "Del", 4: "End", 5: "PageUp", 6: "PageDown", 7: "Home", 8: "End",
  11: "F1", 12: "F2", 13: "F3", 14: "F4", 15: "F5", 17: "F6", 18: "F7", 19: "F8", 20: "F9", 21: "F10", 23: "F11", 24: "F12",
}
const FINAL: Record<string, string> = {
  A: "Up", B: "Down", C: "Right", D: "Left", H: "Home", F: "End", P: "F1", Q: "F2", R: "F3", S: "F4",
}
const CTRL: Record<number, string> = { 0: "C-Space", 9: "Tab", 13: "CR", 27: "Esc", 28: "C-\\", 29: "C-]", 30: "C-^", 31: "C-_", 127: "BS" }

/** xterm's modifier parameter (1 + shift + 2 alt + 4 ctrl) as notation prefixes. */
function mods(param: string | undefined): string {
  const m = Number(param ?? "1") - 1
  if (!Number.isInteger(m) || m <= 0) return ""
  return (m & 4 ? "C-" : "") + (m & 2 ? "M-" : "") + (m & 1 ? "S-" : "")
}

const char = (c: string): string => (c === "<" ? "<lt>" : c)

/** One key from the terminal as Neovim notation; undefined for sequences it does not know. */
export function notation(key: string): string | undefined {
  if (key.startsWith("\x1b[")) {
    const body = key.slice(2, -1)
    const final = key.at(-1) ?? ""
    const [first, second] = body.split(";")
    if (final === "~") {
      const name = TILDE[first ?? ""]
      return name ? `<${mods(second)}${name}>` : undefined
    }
    if (final === "Z") return "<S-Tab>"
    const name = FINAL[final]
    return name ? `<${mods(second)}${name}>` : undefined
  }
  if (key.startsWith("\x1bO") && key.length === 3) {
    const name = FINAL[key[2] ?? ""]
    return name ? `<${name}>` : undefined
  }
  if (key.length === 2 && key.startsWith("\x1b")) {
    const inner = notation(key.slice(1))
    if (!inner) return undefined
    return inner.startsWith("<") && inner !== "<lt>" ? `<M-${inner.slice(1)}` : `<M-${inner === "<lt>" ? "lt" : inner}>`
  }
  const code = key.codePointAt(0) ?? -1
  if (key.length <= 2 && CTRL[code]) return `<${CTRL[code] ?? ""}>`
  if (code >= 1 && code <= 26) return `<C-${String.fromCharCode(code + 96)}>`
  if (code < 32) return undefined
  return char(key)
}

/**
 * Feeds raw input in; keys come out as notation, bracketed pastes as text. A
 * paste split across calls is held until its end marker.
 */
export function decoder(onKey: (k: string) => void, onPaste: (text: string) => void): (data: string) => void {
  let paste: string | undefined
  return (data) => {
    let rest = data
    while (rest !== "") {
      if (paste !== undefined) {
        const end = rest.indexOf(PASTE_END)
        if (end < 0) {
          paste += rest
          return
        }
        onPaste(paste + rest.slice(0, end))
        paste = undefined
        rest = rest.slice(end + PASTE_END.length)
        continue
      }
      const start = rest.indexOf(PASTE_START)
      const keys = start < 0 ? rest : rest.slice(0, start)
      for (const k of keys.match(KEY) ?? []) {
        const n = notation(k)
        if (n) onKey(n)
      }
      if (start < 0) return
      paste = ""
      rest = rest.slice(start + PASTE_START.length)
    }
  }
}
