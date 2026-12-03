import { describe, expect, it } from "vitest"
import { frame, layout } from "../../../src/games/netris/command.js"
import { newWell } from "../../../src/games/netris/engine.js"

// eslint-disable-next-line no-control-regex -- strips CSI sequences to count visible cells
const visible = (s: string) => s.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, "")

describe("layout", () => {
  it.each([
    [120, 30, 2],
    [80, 24, 2],
    [60, 40, 1],
    [42, 31, 1],
    [41, 40, undefined],
    [60, 30, undefined],
  ])("%dx%d", (cols, rows, want) => {
    expect(layout(cols, rows)?.oppWidth).toBe(want)
  })

  it.each([[120, 30, true], [70, 24, true], [69, 24, false], [60, 40, false]])("%dx%d key panel %s", (cols, rows, want) => {
    expect(layout(cols, rows)?.keys).toBe(want)
  })

  it("the key panel fits beside the wells at its threshold", () => {
    const v = { me: newWell(1), opp: { rows: [], lines: 0, name: "bot (normal)" }, wins: 0, status: "" }
    const lines = visible(frame(v, 2, true)).split("\r\n")
    expect(lines.length).toBeLessThanOrEqual(24)
    expect(lines.join("\n")).toContain("space  hard drop")
    for (const l of lines) expect(Array.from(new Intl.Segmenter().segment(l)).length).toBeLessThanOrEqual(70)
  })

  it.each([[2, 80, 24], [1, 42, 31]] as const)("the oppWidth %d frame fits in %dx%d", (oppWidth, cols, rows) => {
    const v = { me: newWell(1), opp: { rows: [], lines: 0, name: "bot (normal)" }, wins: 0, status: oppWidth === 2 ? "←→ move · ↑ x rotate · z back · ↓ soft · space drop · q quits" : "↑ rotate · ↓ soft · space drop · q quits" }
    const lines = visible(frame(v, oppWidth)).split("\r\n")
    expect(lines.length).toBeLessThanOrEqual(rows)
    for (const l of lines) expect(Array.from(new Intl.Segmenter().segment(l)).length).toBeLessThanOrEqual(cols)
  })
})
