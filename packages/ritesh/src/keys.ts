// Raw terminal input, as Tty.keys hands it over, split into keys and named.

// CSI (ESC [ params final), SS3 (ESC O x), ESC plus one character (Alt), or one code point.
// eslint-disable-next-line no-control-regex -- matching terminal escape sequences is the point
const KEY = /\x1b\[[0-?]*[ -/]*[@-~]|\x1bO.|\x1b[^[O]|\x1b|[\s\S]/gu

/** One key each: a VT sequence, an Alt combination, or one character. */
export function splitKeys(data: string): string[] {
  return data.match(KEY) ?? []
}

const NAMED = new Map(Object.entries({
  "\x1b[A": "ArrowUp", "\x1b[B": "ArrowDown", "\x1b[C": "ArrowRight", "\x1b[D": "ArrowLeft",
  "\x1bOA": "ArrowUp", "\x1bOB": "ArrowDown", "\x1bOC": "ArrowRight", "\x1bOD": "ArrowLeft",
  "\x1b[H": "Home", "\x1b[F": "End", "\x1bOH": "Home", "\x1bOF": "End",
  "\x1b[2~": "Insert", "\x1b[3~": "Delete", "\x1b[5~": "PageUp", "\x1b[6~": "PageDown",
  "\r": "Enter", "\n": "Enter", "\t": "Tab", "\x1b": "Escape", "\x7f": "Backspace", "\b": "Backspace",
}))

/**
 * A key from splitKeys as a name: "ArrowUp", "Enter", "Escape", "C-c", "M-x",
 * or the character itself ("q", "Q", " "). Unknown sequences come back as given.
 */
export function keyName(key: string): string {
  const named = NAMED.get(key)
  if (named) return named
  const code = key.length === 1 ? key.charCodeAt(0) : -1
  if (code >= 1 && code <= 26) return `C-${String.fromCharCode(code + 96)}`
  if (key.length === 2 && key.startsWith("\x1b")) return `M-${key.slice(1)}`
  return key
}
