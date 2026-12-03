import { describe, expect, it } from "vitest"
import { decoder, notation } from "../src/keys.js"

describe("notation", () => {
  it.each([
    ["a", "a"], ["<", "<lt>"], [" ", " "], ["é", "é"],
    ["\r", "<CR>"], ["\t", "<Tab>"], ["\x7f", "<BS>"], ["\x1b", "<Esc>"], ["\x08", "<C-h>"], ["\x01", "<C-a>"], ["\x00", "<C-Space>"], ["\x1d", "<C-]>"],
    ["\x1b[A", "<Up>"], ["\x1bOB", "<Down>"], ["\x1b[1;5C", "<C-Right>"], ["\x1b[1;2D", "<S-Left>"], ["\x1b[1;3H", "<M-Home>"],
    ["\x1b[3~", "<Del>"], ["\x1b[5;5~", "<C-PageUp>"], ["\x1bOP", "<F1>"], ["\x1b[1;2P", "<S-F1>"], ["\x1b[24~", "<F12>"], ["\x1b[15;6~", "<C-S-F5>"], ["\x1b[Z", "<S-Tab>"],
    ["\x1bx", "<M-x>"], ["\x1b<", "<M-lt>"], ["\x1b\r", "<M-CR>"],
  ])("%j is %s", (key, want) => {
    expect(notation(key)).toBe(want)
  })

  it("leaves unknown sequences out", () => {
    expect(notation("\x1b[99~")).toBeUndefined()
    expect(notation("\x1b[?1;2c")).toBeUndefined()
  })
})

describe("decoder", () => {
  it("splits keys and keeps a paste whole across chunks", () => {
    const keys: string[] = []
    const pastes: string[] = []
    const feed = decoder((k) => keys.push(k), (t) => pastes.push(t))
    feed("ix\x1b[A\x1b[200~line one\nli")
    feed("ne <two>\x1b[201~\x1b:wq\r")
    expect(keys).toEqual(["i", "x", "<Up>", "<M-:>", "w", "q", "<CR>"])
    expect(pastes).toEqual(["line one\nline <two>"])
  })
})
