import { describe, expect, it } from "vitest"
import { attack, cells, fall, fits, GARBAGE, gravity, H, hardDrop, HIDDEN, move, newWell, receive, rotate, W, type Well } from "../../../src/games/netris/engine.js"

const empty = () => Array.from({ length: H + HIDDEN }, () => Array<number>(W).fill(0))

function withPiece(w: Well, kind: Well["piece"]["kind"], x: number): Well {
  return { ...w, piece: { kind, rot: 0, x, y: HIDDEN - 1 } }
}

describe("newWell", () => {
  it("is deterministic for a seed", () => {
    const a = newWell(42)
    const b = newWell(42)
    expect(a).toEqual(b)
    const seq = (w: Well) => {
      const out: number[] = []
      let cur = w
      for (let i = 0; i < 14; i++) {
        out.push(cur.piece.kind)
        cur = hardDrop(cur).well
      }
      return out
    }
    expect(seq(a)).toEqual(seq(b))
  })

  it("deals the same pieces to both peers whatever garbage they take", () => {
    const pieces = (garbageEvery: number) => {
      let w = newWell(99)
      const out: number[] = []
      for (let i = 0; i < 30; i++) {
        out.push(w.piece.kind)
        if (garbageEvery && i % garbageEvery === 0) w = receive(w, 1)
        w = { ...hardDrop(w).well, cells: empty() }
      }
      return out
    }
    expect(pieces(2)).toEqual(pieces(0))
  })

  it("deals every kind once per bag of seven", () => {
    let w = newWell(7)
    const seen: number[] = []
    for (let i = 0; i < 7; i++) {
      seen.push(w.piece.kind)
      w = { ...hardDrop(w).well, cells: empty() }
    }
    expect([...seen].sort()).toEqual([0, 1, 2, 3, 4, 5, 6])
  })
})

describe("move and rotate", () => {
  it("stops at the walls", () => {
    let w = withPiece(newWell(1), 1, 3)
    for (let i = 0; i < 10; i++) w = move(w, -1, 0)
    expect(Math.min(...cells(w.piece).map(([x]) => x))).toBe(0)
    for (let i = 0; i < 10; i++) w = move(w, 1, 0)
    expect(Math.max(...cells(w.piece).map(([x]) => x))).toBe(W - 1)
  })

  it("rotates a T four times back to the start", () => {
    let w = withPiece(newWell(1), 2, 4)
    w = { ...w, piece: { ...w.piece, y: 5 } }
    const start = cells(w.piece)
    for (let i = 0; i < 4; i++) w = rotate(w, 1)
    expect(cells(w.piece).sort()).toEqual(start.sort())
  })

  it("kicks off the wall when rotating an I against it", () => {
    let w = withPiece(newWell(1), 0, 0)
    w = { ...w, piece: { ...w.piece, rot: 1, x: -2, y: 5 } }
    expect(fits(w, w.piece)).toBe(true)
    const r = rotate(w, 1)
    expect(r).not.toBe(w)
    expect(fits(r, r.piece)).toBe(true)
  })
})

describe("locking", () => {
  it("clears a full line and sends nothing for a single", () => {
    const grid = empty()
    const bottom = grid[H + HIDDEN - 1]
    if (bottom) for (let x = 0; x < W; x++) bottom[x] = x < 6 ? 8 : 0
    // An I lying flat fills the last four columns of the bottom row.
    const w: Well = { ...withPiece(newWell(3), 0, 6), cells: grid }
    const res = hardDrop(w)
    expect(res.cleared).toBe(1)
    expect(res.send).toBe(0)
    expect(res.well.cells[H + HIDDEN - 1]?.every((c) => c === 0)).toBe(true)
  })

  it.each([[0, 0], [1, 0], [2, 1], [3, 2], [4, 4]])("attack(%d) = %d", (lines, rows) => {
    expect(attack(lines)).toBe(rows)
  })

  it("raises incoming garbage with one hole on a lock that clears nothing", () => {
    const w = receive(withPiece(newWell(5), 1, 0), 2)
    const res = hardDrop(w)
    const rows = res.well.cells.slice(-2)
    for (const row of rows) {
      expect(row.filter((c) => c === GARBAGE)).toHaveLength(W - 1)
      expect(row.filter((c) => c === 0)).toHaveLength(1)
    }
    expect(res.well.incoming).toBe(0)
  })

  it("cancels incoming garbage with garbage sent", () => {
    const grid = empty()
    for (const y of [H + HIDDEN - 1, H + HIDDEN - 2]) {
      const row = grid[y]
      if (row) for (let x = 0; x < W; x++) row[x] = x === 0 ? 0 : 8
    }
    // A vertical I in column 0 clears two lines: attack 1, which cancels 1 of 3 incoming.
    const w: Well = { ...newWell(9), cells: grid, piece: { kind: 0, rot: 1, x: -2, y: 5 }, incoming: 3 }
    const res = hardDrop(w)
    expect(res.cleared).toBe(2)
    expect(res.send).toBe(0)
    expect(res.well.incoming).toBe(2)
  })

  it("tops out when the spawn is blocked", () => {
    const grid = empty()
    for (let y = 0; y < H + HIDDEN; y++) {
      const row = grid[y]
      if (row && y > 1) for (let x = 0; x < W; x++) row[x] = x === 9 ? 0 : 8
    }
    const w: Well = { ...withPiece(newWell(2), 1, 3), cells: grid }
    expect(hardDrop(w).well.over).toBe(true)
  })

  it("fall moves down, then locks", () => {
    const w = withPiece(newWell(4), 1, 3)
    const once = fall(w)
    expect(once.well.piece.y).toBe(w.piece.y + 1)
  })
})

describe("gravity", () => {
  it.each([[0, 800], [10, 720], [95, 80], [500, 80]])("%d lines is %dms", (lines, ms) => {
    expect(gravity(lines)).toBe(ms)
  })
})
