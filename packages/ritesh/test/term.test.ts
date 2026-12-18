import { readFileSync } from "node:fs"
import { Unicode11Addon } from "@xterm/addon-unicode11"
import type { Terminal as HeadlessTerminal } from "@xterm/headless"
// @ts-expect-error: no types for the deep path; the shape is HeadlessTerminal.
import { Terminal } from "@xterm/headless/lib-headless/xterm-headless.mjs"
import { describe, expect, it } from "vitest"
import { terminalLeave } from "../src/remote/procs.js"
import { clipboardText, createOutputFilter, filterOutput, isTerminalReply } from "../src/term/filter.js"
import { createTerm } from "../src/term/term.js"
import { headlessTerm } from "./support/headless.js"

describe("filterOutput", () => {
  const cases: Array<[string, Parameters<typeof filterOutput>[1], string, string]> = [
    ["newline to CRLF", "plain", "a\nb", "a\r\nb"],
    ["tab kept", "plain", "a\tb", "a\tb"],
    ["SGR stripped in plain", "plain", "\x1b[31mred\x1b[0m", "red"],
    ["SGR kept in sgr", "sgr", "\x1b[31mred\x1b[0m", "\x1b[31mred\x1b[0m"],
    ["cursor move stripped in sgr", "sgr", "a\x1b[2Jb\x1b[10;10Hc", "abc"],
    ["OSC 8 link stripped", "sgr", "\x1b]8;;https://x\x07link\x1b]8;;\x07", "link"],
    ["OSC with ST stripped", "sgr", "\x1b]52;c;Zm9v\x1b\\ok", "ok"],
    ["DCS stripped", "sgr", "\x1bPq#0;2;0;0;0\x1b\\ok", "ok"],
    ["C1 CSI normalized", "sgr", "\x9b1mbold", "\x1b[1mbold"],
    ["C0 and DEL dropped", "plain", "a\x07b\x7fc\x00d", "abcd"],
    ["single ESC sequence dropped", "plain", "a\x1bcb", "ab"],
    ["ESC with intermediate dropped", "plain", "a\x1b(Bb", "ab"],
    ["raw untouched", "raw", "\x1b[2J\n", "\x1b[2J\n"],
    ["wide characters kept", "plain", "日本", "日本"],
  ]
  it.each(cases)("%s", (_name, policy, input, want) => {
    expect(filterOutput(input, policy)).toBe(want)
  })

  it("recognizes terminal replies", () => {
    expect(isTerminalReply("\x1b[12;40R")).toBe(true)
    expect(isTerminalReply("\x1b[?1;2c")).toBe(true)
    expect(isTerminalReply("\x1b[>0;276;0c")).toBe(true)
    expect(isTerminalReply("\x1b]11;rgb:0000/0000/0000\x07")).toBe(true)
    expect(isTerminalReply("\x1b[A")).toBe(false)
    expect(isTerminalReply("a")).toBe(false)
  })
})

describe("createOutputFilter", () => {
  it("keeps a sequence split across chunks", () => {
    const f = createOutputFilter("sgr")
    expect(f("a\x1b[31")).toBe("a")
    expect(f("mred")).toBe("\x1b[31mred")
  })
  it("drops an OSC payload split across chunks", () => {
    const f = createOutputFilter("sgr")
    expect(f("x\x1b]8;;https://ev")).toBe("x")
    expect(f("il\x07link")).toBe("link")
  })
  it("keeps a lone ESC at a chunk end until the next byte", () => {
    const f = createOutputFilter("plain")
    expect(f("a\x1b")).toBe("a")
    expect(f("cb")).toBe("b")
  })
})

describe("term writers", () => {
  it("keeps each writer's pending sequence apart", async () => {
    const h = headlessTerm(20, 4)
    const a = h.term.writer("sgr")
    const b = h.term.writer("plain")
    await a("x\x1b[3")
    await b("yz")
    await a("1mred")
    expect(h.screen()[0]).toBe("xyzred")
    h.term.dispose()
  })

  it("write is self-contained: a cut sequence cannot swallow later text", async () => {
    const h = headlessTerm(20, 4)
    await h.term.write("cut \x1b", "plain")
    await h.term.write("next", "plain")
    expect(h.screen()[0]).toBe("cut next")
    h.term.dispose()
  })
})

describe("term over headless xterm", () => {
  it("writes filtered output and resolves after parsing", async () => {
    const h = headlessTerm(20, 4)
    await h.term.write("hi\x1b[2J\nthere", "sgr")
    expect(h.screen().slice(0, 2)).toEqual(["hi", "there"])
    h.term.dispose()
  })

  it("delivers keys and drops terminal replies", () => {
    const h = headlessTerm()
    const got: string[] = []
    h.term.onInput((d) => got.push(d))
    h.type("a")
    h.type("\x1b[5;5R")
    h.type("\r")
    expect(got).toEqual(["a", "\r"])
    h.term.dispose()
  })

  it("measures width with the unicode11 provider", () => {
    const h = headlessTerm()
    expect(h.term.width("a".codePointAt(0) ?? 0)).toBe(1)
    expect(h.term.width("日".codePointAt(0) ?? 0)).toBe(2)
    expect(h.term.width(0x0301)).toBe(0)
    h.term.dispose()
  })
})

describe("the screen policy", () => {
  it("keeps what a full-screen program draws with and drops the rest", () => {
    const keep = "\x1b[H\x1b[2J\x1b[3;5H\x1b[K\x1b[1;31mred\x1b[0m\r\x1b[?25l\x1b[?25h\x1b7\x1b8\x1b[2A\x1b[5;20r"
    expect(filterOutput(keep, "screen")).toBe(keep)
    for (const drop of ["\x1b]0;title\x07", "\x1b]52;c;cGFzdGU=\x07", "\x1b[6n", "\x1b[c", "\x1b[>c", "\x1b[14t", "\x1b[?1000h", "\x1bP+q\x1b\\", "\x1b[4h", "\x1b[?1049h", "\x1b[?25;1049l", "\x9b?1049h"]) {
      expect(filterOutput("a" + drop + "b", "screen")).toBe("ab")
    }
  })
})

/** A Term over its own headless xterm, with a spy behind the guards: it sees what they let through. */
function guardedTerm(o: { clipboard?: (text: string) => void } = {}) {
  const xterm = new (Terminal as typeof HeadlessTerminal)({ cols: 80, rows: 24, allowProposedApi: true, scrollback: 100 })
  const seen: string[] = []
  // Registered first, so asked last: only what the guards do not swallow reaches it.
  xterm.parser.registerEscHandler({ final: "c" }, () => { seen.push("RIS"); return true })
  xterm.parser.registerCsiHandler({ final: "t" }, () => { seen.push("window"); return true })
  for (const n of [4, 10, 11, 12, 104, 110, 111, 112]) xterm.parser.registerOscHandler(n, (d) => { seen.push(`${n};${d}`); return true })
  const term = createTerm(xterm, new Unicode11Addon(), o)
  return { xterm, term, seen }
}

describe("the terminal policy", () => {
  it("writes text unchanged", () => {
    const data = "a\nb\x1b[9b\x1b]0;t\x07\x1b[c\x1bc\x0e"
    expect(filterOutput(data, "terminal")).toBe(data)
  })

  it("refuses, in xterm's own parser, what reaches outside the terminal", async () => {
    const { term, seen } = guardedTerm()
    await term.write("\x1bc\x1b[14t\x1b[8;50;100t\x1b]11;rgb:ff/00/00\x07\x1b]4;1;rgb:00/ff/00\x07\x1b]10;?;#fff\x07\x1b]104\x07\x1b]110\x07\x1b]111\x07\x1b]112\x07", "terminal")
    expect(seen).toEqual([])
    // Read as xterm reads it: a control inside a sequence, a sequence cut short, a C1 introducer.
    await term.writer("terminal")("\x1b\x08c\x1b[1\x1bc\x1b]0;t\x1bc\x9b14t")
    expect(seen).toEqual([])
  })

  it("lets color queries through to be answered", async () => {
    const { term, seen } = guardedTerm()
    await term.write("\x1b]11;?\x07\x1b]4;1;?;2;?\x07\x1b]10;?;?\x07", "terminal")
    expect(seen).toEqual(["11;?", "4;1;?;2;?", "10;?;?"])
  })

  it("guards only the terminal's own text: rite's writes around it pass", async () => {
    const { term, seen } = guardedTerm()
    const draw = term.writer("terminal")
    // Queued together, parsed in order: the guards are on for the terminal's chunk alone.
    await Promise.all([term.write("\x1b]11;#000000\x07", "raw"), draw("\x1bc"), term.write("\x1bc", "raw")])
    expect(seen).toEqual(["11;#000000", "RIS"])
  })

  it("keeps the scrollback through a reset a remote program sends", async () => {
    const { xterm, term } = headlessTerm()
    for (let i = 0; i < 40; i++) await term.write(`line ${i}\n`, "plain")
    const before = xterm.buffer.active.length
    await term.write("\x1b[1\x08\x1bc", "terminal")
    expect(xterm.buffer.active.length).toBe(before)
    // The same reset from rite itself clears it, as a reset does.
    await term.write("\x1bc", "raw")
    expect(xterm.buffer.active.length).toBeLessThan(before)
  })

  it("hands a clipboard write on, and never a read", async () => {
    const copied: string[] = []
    const { term } = guardedTerm({ clipboard: (text) => { copied.push(text) } })
    await term.write("\x1b]52;c;aGk=\x07\x1b]52;c;?\x07", "terminal")
    await term.write("\x1b]52;c;bm8=\x07", "raw")
    expect(copied).toEqual(["hi"])
  })

  it("aborts a sequence the terminal left open before rite's next write, which would finish it unguarded", async () => {
    const { term, seen } = guardedTerm()
    await term.writer("terminal")("\x1b]11;rgb:ff/00/00")
    await term.write("\x1b[31mshell\x1b[0m", "sgr")
    await term.write("\x1b]11;#000000\x07", "raw")
    expect(seen).toEqual(["11;#000000"])
  })

  it("says which buffer the terminal is on, and the mode that switched it, as xterm parsed it", async () => {
    const { term } = guardedTerm()
    expect(term.alternate?.()).toBe(0)
    await term.write("\x1b[?1;1049h", "terminal")
    expect(term.alternate?.()).toBe(1049)
    await term.write("\x1b[?1049l\x9b?1047h", "terminal")
    expect(term.alternate?.()).toBe(1047)
    await term.write("\x1b[?1047l\x1b[?4\x087h", "terminal")
    expect(term.alternate?.()).toBe(47)
    await term.write("\x1b[?47l", "terminal")
    expect(term.alternate?.()).toBe(0)
    // Set again on the alternate buffer, or second in a list, a mode switches nothing.
    await term.write("\x1b[?1049h\x1b[?47h\x1b[?1047;1049h", "terminal")
    expect(term.alternate?.()).toBe(1049)
    await term.write("\x1b[?1049l\x1b[?1047;1049h", "terminal")
    expect(term.alternate?.()).toBe(1047)
  })

  it("passes on mouse reports xterm sends as bytes (X10 and the default encoding)", () => {
    const { xterm, term } = guardedTerm()
    const got: string[] = []
    term.onInput((d) => { got.push(d) })
    // xterm's own path for a binary report; no public API makes one without a mouse.
    const core = (xterm as unknown as { _core: { coreService: { triggerBinaryEvent(d: string): void } } })._core
    core.coreService.triggerBinaryEvent("\x1b[M $%")
    // Past column 95: a byte text cannot carry, dropped rather than sent malformed.
    core.coreService.triggerBinaryEvent("\x1b[M \x81%")
    expect(got).toEqual(["\x1b[M $%"])
  })
})

/** A recorded program's output, until it leaves the alternate screen, with the switches remote/procs makes taken out. */
function recorded(name: string): string {
  const raw = readFileSync(new URL(`./fixtures/terminal/${name}`, import.meta.url), "latin1")
  const text = new TextDecoder().decode(Uint8Array.from(raw, (ch) => ch.charCodeAt(0)))
  const end = text.slice(0, text.lastIndexOf("\x1b[?1049l"))
  return ["1049", "1047", "47"].reduce((t, m) => t.replaceAll(`\x1b[?${m}h`, "").replaceAll(`\x1b[?${m}l`, ""), end)
}

/** Each line's text and each cell's colors and bold, as xterm draws data, and the cursor. */
async function drawn(data: string, policy: "raw" | "terminal"): Promise<string[]> {
  const { xterm, term } = guardedTerm()
  await term.write(data, policy)
  const buf = xterm.buffer.active
  const out: string[] = []
  for (let y = 0; y < xterm.rows; y++) {
    const line = buf.getLine(buf.viewportY + y)
    let cells = ""
    for (let x = 0; x < xterm.cols; x++) {
      const c = line?.getCell(x)
      cells += c ? `${c.getChars() || " "}${c.getFgColor()}/${c.getBgColor()}${c.isBold() ? "b" : ""}|` : "?"
    }
    out.push(cells)
  }
  out.push(`cursor ${buf.cursorX},${buf.cursorY}`)
  term.dispose()
  return out
}

describe("recorded programs through the terminal policy", () => {
  for (const name of ["tmux.txt", "nvim.txt"]) {
    it(`draws ${name} as it is drawn unguarded`, async () => {
      const data = recorded(name)
      expect(data.length).toBeGreaterThan(1000)
      expect(await drawn(data, "terminal")).toEqual(await drawn(data, "raw"))
    })
  }
})

describe("clipboardText", () => {
  it("decodes a write, and gives nothing for a read or what does not decode", () => {
    expect(clipboardText("c;" + Buffer.from("héllo").toString("base64"))).toBe("héllo")
    expect(clipboardText(";aGk=")).toBe("hi")
    expect(clipboardText("c;?")).toBeUndefined()
    expect(clipboardText("c")).toBeUndefined()
    expect(clipboardText("c;!!!")).toBeUndefined()
    expect(clipboardText("c;" + Buffer.from([0xff, 0xfe]).toString("base64"))).toBeUndefined()
    expect(clipboardText("c;" + "A".repeat(2 << 20))).toBeUndefined()
  })
})

describe("a terminal command ending on the main buffer", () => {
  it("turns its modes off and leaves the cursor below what it drew", async () => {
    const xterm = new (Terminal as typeof HeadlessTerminal)({ cols: 80, rows: 24, allowProposedApi: true })
    const left = "\x1b[20h\x1b[5;20r\x1b[?6h\x1b[?45h\x1b[?1h\x1b[4h\x1b[?1000;1006;2004;1004;2026h\x1b[5 q\x1b]8;;https://x\x07\x1b[3;7Hx"
    await new Promise<void>((resolve) => { xterm.write(left + terminalLeave(0), resolve) })
    const b = xterm.buffer.active
    expect([b.cursorX, b.cursorY]).toEqual([7, 6])
    // Automatic newline off again: a line feed keeps the column.
    await new Promise<void>((resolve) => { xterm.write("\n", resolve) })
    expect(b.cursorX).toBe(7)
    const m = xterm.modes
    expect([m.originMode, m.reverseWraparoundMode, m.applicationCursorKeysMode, m.insertMode, m.bracketedPasteMode, m.sendFocusMode, m.synchronizedOutputMode, m.mouseTrackingMode])
      .toEqual([false, false, false, false, false, false, false, "none"])
    xterm.dispose()
  })
})

describe("a terminal command ending on the alternate buffer", () => {
  it("leaves the main buffer with no region of the command's", async () => {
    const xterm = new (Terminal as typeof HeadlessTerminal)({ cols: 80, rows: 24, allowProposedApi: true })
    const write = (d: string) => new Promise<void>((resolve) => { xterm.write(d, resolve) })
    // A region on the main buffer, then the alternate one entered in a mode list, then the end.
    await write("\x1b[5;20r\x1b[?1;1049hvim")
    await write(terminalLeave(1049))
    const b = xterm.buffer.active
    expect(b.type).toBe("normal")
    // On the last row, a line feed scrolls the whole screen: no region is left.
    await write("\x1b[24;1H\n")
    expect(b.baseY).toBe(1)
    xterm.dispose()
  })

  for (const mode of [47, 1047]) {
    it(`leaves ${mode} with the cursor where the command left it, as ${mode} carries it back`, async () => {
      const xterm = new (Terminal as typeof HeadlessTerminal)({ cols: 80, rows: 24, allowProposedApi: true })
      const write = (d: string) => new Promise<void>((resolve) => { xterm.write(d, resolve) })
      await write(`\x1b[?${mode}h\x1b[5;20r\x1b[18;3Hx`)
      await write(terminalLeave(mode))
      const b = xterm.buffer.active
      expect([b.type, b.cursorX, b.cursorY]).toEqual(["normal", 3, 17])
      xterm.dispose()
    })
  }
})
