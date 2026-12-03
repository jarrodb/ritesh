import { describe, expect, it } from "vitest"
import { keyName, splitKeys } from "../src/keys.js"

describe("raw keys", () => {
  it("splits sequences, Alt combinations, and characters", () => {
    expect(splitKeys("ab\x1b[A\x1bOB\x1bx\x1b[1;5C\x03é😀")).toEqual(["a", "b", "\x1b[A", "\x1bOB", "\x1bx", "\x1b[1;5C", "\x03", "é", "😀"])
    expect(splitKeys("\x1b")).toEqual(["\x1b"])
    expect(splitKeys("")).toEqual([])
    expect(keyName("constructor")).toBe("constructor")
  })

  it("names keys", () => {
    expect(["\x1b[A", "\x1bOD", "\r", "\x1b", "\x7f", "\t", "\x03", "\x1bx", "q", "Q", " ", "\x1b[3~", "\x1b[1;5C"].map(keyName))
      .toEqual(["ArrowUp", "ArrowLeft", "Enter", "Escape", "Backspace", "Tab", "C-c", "M-x", "q", "Q", " ", "Delete", "\x1b[1;5C"])
  })
})
