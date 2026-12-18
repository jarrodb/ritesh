/* eslint-disable no-control-regex -- this module exists to match control sequences */
import type { OutputPolicy } from "../contracts.js"

const ESC = 0x1b
const BEL = 0x07

/** A filter for one output stream. It keeps an escape sequence split across chunks until it completes. */
export interface OutputFilter {
  (chunk: string): string
}

export function createOutputFilter(policy: OutputPolicy): OutputFilter {
  let pending = ""
  return (chunk) => {
    const { text, rest } = filterChunk(pending + chunk, policy)
    pending = rest
    return text
  }
}

/**
 * Filters text for a policy and converts "\n" to "\r\n".
 *
 * plain:  printable text, "\n", "\t". Every escape sequence is removed whole.
 * sgr:    plain plus CSI sequences ending in "m" (colors and styles).
 * screen: sgr plus what a full-screen program draws with, for a remote
 *         command on the alternate screen: "\r" and backspace, cursor
 *         movement and position, erase, insert and delete, scroll region,
 *         save and restore, and the cursor and wrap modes. OSC, DCS, other modes, and queries the terminal would answer
 *         (device status, attributes, window reports) are removed.
 * terminal: unchanged, for a terminal in the terminal (ssh, hop). What it may
 *         not do is refused inside xterm's own parser (term.ts guards), so
 *         it is judged as xterm reads it.
 * raw:    unchanged, including newlines.
 *
 * An unterminated sequence at the end is dropped; streams use createOutputFilter.
 */
export function filterOutput(data: string, policy: OutputPolicy): string {
  return filterChunk(data, policy).text
}

function filterChunk(data: string, policy: OutputPolicy): { text: string; rest: string } {
  if (policy === "raw" || policy === "terminal") return { text: data, rest: "" }
  const drawing = policy === "screen"
  let out = ""
  let i = 0
  while (i < data.length) {
    const c = data.charCodeAt(i)
    if (c === ESC || c === 0x9b || c === 0x9d || c === 0x90 || (c >= 0x98 && c <= 0x9f)) {
      const end = sequenceEnd(data, i)
      if (end < 0) return { text: out, rest: data.slice(i) }
      const keep = (policy !== "plain" && isSgr(data, i, end)) || (drawing && isScreenSafe(data, i, end))
      if (keep) out += normalizeSgr(data.slice(i, end))
      i = end
      continue
    }
    if (c === 0x0a) {
      out += "\r\n"
    } else if (c === 0x09) {
      out += "\t"
    } else if (drawing && (c === 0x0d || c === 0x08)) {
      out += data.charAt(i)
    } else if (c >= 0x20 && c !== 0x7f && !(c >= 0x80 && c <= 0x9f)) {
      out += data.charAt(i)
    }
    i++
  }
  return { text: out, rest: "" }
}

/** Index just past the escape sequence that starts at i, or -1 when the data ends first. */
function sequenceEnd(s: string, i: number): number {
  const c = s.charCodeAt(i)
  let j = i + 1
  let kind: "csi" | "string" | "single"
  if (c === 0x9b) {
    kind = "csi"
  } else if (c === 0x9d || c === 0x90 || (c >= 0x98 && c <= 0x9f)) {
    kind = "string"
  } else {
    const n = s[j]
    if (n === undefined) return -1
    j++
    if (n === "[") kind = "csi"
    else if (n === "]" || n === "P" || n === "X" || n === "^" || n === "_") kind = "string"
    else kind = "single"
  }
  if (kind === "single") {
    // ESC, then intermediates (0x20-0x2f), then one final byte. The byte
    // after ESC is either the final or the first intermediate.
    if (s.charCodeAt(j - 1) < 0x20 || s.charCodeAt(j - 1) > 0x2f) return j
    while (j < s.length && s.charCodeAt(j) >= 0x20 && s.charCodeAt(j) <= 0x2f) j++
    return j < s.length ? j + 1 : -1
  }
  if (kind === "csi") {
    while (j < s.length) {
      const b = s.charCodeAt(j)
      j++
      if (b >= 0x40 && b <= 0x7e) return j
    }
    return -1
  }
  // OSC, DCS, SOS, PM, APC: until BEL or ST (ESC \ or 0x9c).
  while (j < s.length) {
    const b = s.charCodeAt(j)
    if (b === BEL || b === 0x9c) return j + 1
    if (b === ESC && s[j + 1] === "\\") return j + 2
    j++
  }
  return -1
}

function isSgr(s: string, start: number, end: number): boolean {
  const seq = s.slice(start, end)
  return /^(?:\x1b\[|\x9b)[0-9;:]*m$/.test(seq)
}

/** CSI finals a full-screen program draws with: cursor, erase, insert and delete, scroll, region, save and restore. */
const SCREEN_FINALS = "ABCDEFGHJKLMPSTXdfr@`su"
/**
 * Private modes it may set: cursor visibility and autowrap. The switch to and
 * from the alternate screen is the client's to make (remote/procs), so it
 * never passes here, alone or combined with others.
 */
const SCREEN_MODES = new Set(["?25", "?7"])

/** A sequence that only draws: never one the terminal answers, nor an OSC, DCS, or other mode. */
function isScreenSafe(s: string, start: number, end: number): boolean {
  const seq = normalizeSgr(s.slice(start, end))
  // ESC 7 and ESC 8 save and restore the cursor; ESC M moves up a line, scrolling.
  if (/^\x1b[78M]$/.test(seq)) return true
  const m = /^\x1b\[([?]?[0-9;]*)([\x40-\x7e])$/.exec(seq)
  if (!m) return false
  const [, params = "", final = ""] = m
  if (final === "h" || final === "l") return params.split(";").every((p) => SCREEN_MODES.has(p.startsWith("?") ? p : "?" + p) && params.startsWith("?"))
  return !params.startsWith("?") && SCREEN_FINALS.includes(final)
}

function normalizeSgr(seq: string): string {
  return seq.startsWith("\x9b") ? "\x1b[" + seq.slice(1) : seq
}

/** True for input that is a terminal reply, not a key: cursor, device, and mode reports, OSC and DCS strings. */
export function isTerminalReply(data: string): boolean {
  return /^\x1b\[[?>]?[\d;]*(?:[Rcn]|\$y)$/.test(data) || /^\x1b[\]P]/.test(data)
}

/** The most text one OSC 52 write may put on the clipboard. */
const CLIPBOARD_MAX = 1 << 20

/** An OSC 52 body ("c;<base64>") as text, or undefined for a read or what does not decode. */
export function clipboardText(body: string): string | undefined {
  const data = body.slice(body.indexOf(";") + 1)
  if (body.indexOf(";") < 0 || data === "?" || data.length > (CLIPBOARD_MAX * 4) / 3 + 4) return undefined
  try {
    const bytes = Uint8Array.from(atob(data), (ch) => ch.charCodeAt(0))
    return new TextDecoder("utf-8", { fatal: true }).decode(bytes)
  } catch {
    return undefined
  }
}
