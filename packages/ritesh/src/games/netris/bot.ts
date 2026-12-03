import { cells, fits, H, hardDrop, HIDDEN, newWell, receive, W, type Piece, type Well } from "./engine.js"
import type { Link, Msg } from "./link.js"

export interface Placement {
  rot: number
  x: number
}

// Weights from the well-known "El-Tetris"-style linear evaluation.
const WEIGHTS = { height: -0.51, lines: 0.76, holes: -0.36, bumpiness: -0.18 }

function score(grid: number[][], cleared: number): number {
  const heights: number[] = []
  let holes = 0
  for (let x = 0; x < W; x++) {
    let top = -1
    for (let y = 0; y < grid.length; y++) {
      if (grid[y]?.[x] !== 0) {
        if (top < 0) top = y
      } else if (top >= 0) {
        holes++
      }
    }
    heights.push(top < 0 ? 0 : grid.length - top)
  }
  const height = heights.reduce((a, b) => a + b, 0)
  let bumpiness = 0
  for (let x = 1; x < W; x++) bumpiness += Math.abs((heights[x] ?? 0) - (heights[x - 1] ?? 0))
  return WEIGHTS.height * height + WEIGHTS.lines * cleared + WEIGHTS.holes * holes + WEIGHTS.bumpiness * bumpiness
}

/** The best rotation and column for the current piece, by a one-piece lookahead. */
export function choose(w: Well): Placement {
  let best: { s: number; p: Placement } | undefined
  for (let rot = 0; rot < 4; rot++) {
    for (let x = -2; x < W; x++) {
      const p: Piece = { ...w.piece, rot, x, y: w.piece.y }
      if (!fits(w, p)) continue
      let q = p
      for (;;) {
        const n = { ...q, y: q.y + 1 }
        if (!fits(w, n)) break
        q = n
      }
      const grid = w.cells.map((r) => [...r])
      for (const [cx, cy] of cells(q)) {
        const row = grid[cy]
        if (row) row[cx] = 1
      }
      const kept = grid.filter((r) => r.some((c) => c === 0))
      const s = score(kept, grid.length - kept.length)
      if (!best || s > best.s) best = { s, p: { rot, x } }
    }
  }
  return best?.p ?? { rot: 0, x: w.piece.x }
}

export function boardRows(w: Well): string[] {
  return w.cells.slice(HIDDEN, HIDDEN + H).map((r) => r.map((c) => c.toString(9)).join(""))
}

export interface Bot {
  stop: () => void
  /** Freezes the bot while the player is paused. */
  setPaused: (on: boolean) => void
}

/**
 * A bot on one end of a link. It places a piece every `pace` ms, sends garbage
 * and board snapshots, and takes garbage like a player would. It stops when the
 * other side tops out.
 */
export function startBot(link: Link, seed: number, pace: number): Bot {
  let well = newWell(seed)
  let timer: ReturnType<typeof setTimeout> | undefined
  let done = false
  let paused = false
  const halt = () => {
    done = true
    clearTimeout(timer)
  }
  const off = link.onMessage((m: Msg) => {
    if (m.t === "garbage") well = receive(well, m.rows)
    else if (m.t === "topout") halt()
  })
  const turn = () => {
    if (done || paused || well.over) return
    const { rot, x } = choose(well)
    const placed: Well = { ...well, piece: { ...well.piece, rot, x } }
    const res = hardDrop(fits(placed, placed.piece) ? placed : well)
    well = res.well
    if (res.send > 0) link.send({ t: "garbage", rows: res.send })
    link.send({ t: "board", rows: boardRows(well), lines: well.lines })
    if (well.over) {
      link.send({ t: "topout" })
      return
    }
    timer = setTimeout(turn, pace)
  }
  link.send({ t: "board", rows: boardRows(well), lines: 0 })
  timer = setTimeout(turn, pace)
  return {
    stop: () => {
      halt()
      off()
    },
    setPaused: (on) => {
      if (done || on === paused) return
      paused = on
      clearTimeout(timer)
      if (!on) timer = setTimeout(turn, pace)
    },
  }
}
