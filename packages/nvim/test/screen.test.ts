import { describe, expect, it } from "vitest"
import { Screen } from "../src/screen.js"

// eslint-disable-next-line no-control-regex -- strips CSI sequences to read the text
const plain = (s: string) => s.replace(/\x1b\[[0-9;?]* ?[A-Za-z]/g, "")

describe("Screen", () => {
  it("paints grid_line cells with repeats and highlights on flush", () => {
    const s = new Screen(10, 2)
    expect(s.redraw([["grid_line", [1, 0, 0, [["h", 1], ["i"], ["!", 0, 2]]]]])).toBeUndefined()
    s.redraw([["hl_attr_define", [1, { foreground: 0xff0000, bold: true }, {}, []]]])
    const out = s.redraw([["flush", []]]) ?? ""
    expect(out).toContain("\x1b[0;1;38;2;255;0;0;48;2;40;42;54mhi")
    expect(plain(out)).toContain("hi!!")
  })

  it("repaints only rows that changed", () => {
    const s = new Screen(4, 3)
    s.redraw([["flush", []]])
    const out = s.redraw([["grid_line", [1, 1, 0, [["x", 0]]]], ["grid_cursor_goto", [1, 2, 3]], ["flush", []]]) ?? ""
    expect(out).toContain("\x1b[2;1H")
    expect(out).not.toContain("\x1b[1;1H")
    expect(out).not.toContain("\x1b[3;1H")
  })

  it("scrolls a region up", () => {
    const s = new Screen(2, 3)
    s.redraw([["grid_line", [1, 0, 0, [["a", 0, 2]]], [1, 1, 0, [["b", 0, 2]]], [1, 2, 0, [["c", 0, 2]]]], ["flush", []]])
    const out = s.redraw([["grid_scroll", [1, 0, 3, 0, 2, 1, 0]], ["flush", []]]) ?? ""
    // The rows a scroll exposes keep their old cells until nvim redraws them.
    expect(plain(out).replace(/\s+/g, "")).toBe("bbcccc")
  })

  it("skips the empty cell after a double-width character", () => {
    const s = new Screen(3, 1)
    const out = s.redraw([["grid_line", [1, 0, 0, [["界", 0], [""], ["x"]]]], ["flush", []]]) ?? ""
    expect(plain(out)).toBe("界x")
  })

  it("sets the cursor shape from the mode", () => {
    const s = new Screen(2, 1)
    s.redraw([["mode_info_set", [true, [{ cursor_shape: "block" }, { cursor_shape: "vertical" }]]], ["mode_change", ["insert", 1]]])
    const out = s.redraw([["grid_cursor_goto", [1, 0, 1]], ["flush", []]]) ?? ""
    // eslint-disable-next-line no-control-regex -- matches the trailing cursor escapes
    expect(out).toMatch(/\x1b\[1;2H\x1b\[6 q\x1b\[\?25h$/)
  })
})
