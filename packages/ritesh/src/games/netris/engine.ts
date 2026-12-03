// netris: a falling-block versus game. Pure and deterministic: the same seed and
// the same inputs give the same game, so two peers can later run in lockstep.

export const W = 10
export const H = 20
/** Hidden rows above the visible well where pieces spawn. */
export const HIDDEN = 2
export const GARBAGE = 8

export type Kind = 0 | 1 | 2 | 3 | 4 | 5 | 6
export const KINDS: readonly Kind[] = [0, 1, 2, 3, 4, 5, 6]

// Each piece as cells in a 4x4 box for rotation 0; rotations are computed.
const SHAPES: Record<Kind, ReadonlyArray<readonly [number, number]>> = {
  0: [[0, 1], [1, 1], [2, 1], [3, 1]], // I
  1: [[1, 0], [2, 0], [1, 1], [2, 1]], // O
  2: [[1, 0], [0, 1], [1, 1], [2, 1]], // T
  3: [[1, 0], [2, 0], [0, 1], [1, 1]], // S
  4: [[0, 0], [1, 0], [1, 1], [2, 1]], // Z
  5: [[0, 0], [0, 1], [1, 1], [2, 1]], // J
  6: [[2, 0], [0, 1], [1, 1], [2, 1]], // L
}
const BOX: Record<Kind, number> = { 0: 4, 1: 4, 2: 3, 3: 3, 4: 3, 5: 3, 6: 3 }

export interface Piece {
  kind: Kind
  rot: number
  x: number
  y: number
}

export interface Well {
  /** (H + HIDDEN) rows of W cells, top first. 0 empty, 1-7 a piece kind + 1, 8 garbage. */
  cells: number[][]
  piece: Piece
  next: Kind
  bag: Kind[]
  /** Bag randomness. Kept apart from garbage so both peers see the same pieces whatever garbage they take. */
  rng: number
  /** Garbage hole randomness. */
  grng: number
  /** Garbage rows waiting to rise on the next lock that clears nothing. */
  incoming: number
  lines: number
  sent: number
  over: boolean
}

/** mulberry32: small, fast, and identical on every peer. Returns the next state and a float in [0, 1). */
export function rand(state: number): [number, number] {
  const s = (state + 0x6d2b79f5) >>> 0
  let t = s
  t = Math.imul(t ^ (t >>> 15), t | 1)
  t ^= t + Math.imul(t ^ (t >>> 7), t | 61)
  return [s, ((t ^ (t >>> 14)) >>> 0) / 4294967296]
}

function draw(bag: Kind[], rng: number): { kind: Kind; bag: Kind[]; rng: number } {
  let b = bag
  let r = rng
  if (b.length === 0) {
    const fresh = [...KINDS]
    for (let i = fresh.length - 1; i > 0; i--) {
      let f: number
      ;[r, f] = rand(r)
      const j = Math.floor(f * (i + 1))
      const a = fresh[i]
      const c = fresh[j]
      if (a !== undefined && c !== undefined) {
        fresh[i] = c
        fresh[j] = a
      }
    }
    b = fresh
  }
  const [kind, ...rest] = b
  return { kind: kind ?? 0, bag: rest, rng: r }
}

export function cells(p: Piece): Array<[number, number]> {
  const n = BOX[p.kind]
  return SHAPES[p.kind].map(([x0, y0]) => {
    let x = x0
    let y = y0
    for (let i = 0; i < ((p.rot % 4) + 4) % 4; i++) [x, y] = [n - 1 - y, x]
    return [p.x + x, p.y + y]
  })
}

function spawn(kind: Kind): Piece {
  return { kind, rot: 0, x: 3, y: HIDDEN - 1 }
}

export function fits(w: Pick<Well, "cells">, p: Piece): boolean {
  return cells(p).every(([x, y]) => x >= 0 && x < W && y >= 0 && y < H + HIDDEN && w.cells[y]?.[x] === 0)
}

export function newWell(seed: number): Well {
  const first = draw([], seed >>> 0)
  const second = draw(first.bag, first.rng)
  const cellsArr = Array.from({ length: H + HIDDEN }, () => Array<number>(W).fill(0))
  return { cells: cellsArr, piece: spawn(first.kind), next: second.kind, bag: second.bag, rng: second.rng, grng: (seed ^ 0x9e3779b9) >>> 0, incoming: 0, lines: 0, sent: 0, over: false }
}

export function move(w: Well, dx: number, dy: number): Well {
  if (w.over) return w
  const p = { ...w.piece, x: w.piece.x + dx, y: w.piece.y + dy }
  return fits(w, p) ? { ...w, piece: p } : w
}

// Kicks tried in order when a rotation collides: in place, sideways, then up.
const KICKS: ReadonlyArray<readonly [number, number]> = [[0, 0], [-1, 0], [1, 0], [-2, 0], [2, 0], [0, -1]]

export function rotate(w: Well, dir: 1 | -1): Well {
  if (w.over || w.piece.kind === 1) return w
  for (const [dx, dy] of KICKS) {
    const p = { ...w.piece, rot: w.piece.rot + dir, x: w.piece.x + dx, y: w.piece.y + dy }
    if (fits(w, p)) return { ...w, piece: p }
  }
  return w
}

/** Lines cleared at once to garbage rows sent: 1 sends none, 2 one, 3 two, 4 four. */
export function attack(cleared: number): number {
  return [0, 0, 1, 2, 4][cleared] ?? 0
}

export interface Lock {
  well: Well
  cleared: number
  /** Garbage rows to send to the opponent. */
  send: number
}

function lock(w: Well): Lock {
  const grid = w.cells.map((r) => [...r])
  for (const [x, y] of cells(w.piece)) {
    const row = grid[y]
    if (row) row[x] = w.piece.kind + 1
  }
  const kept = grid.filter((r) => r.some((c) => c === 0))
  const cleared = grid.length - kept.length
  let rows = [...Array.from({ length: cleared }, () => Array<number>(W).fill(0)), ...kept]
  let attackRows = attack(cleared)
  let incoming = w.incoming
  let g = w.grng
  // Sent rows cancel incoming ones first; what is left of either goes on.
  const cancel = Math.min(attackRows, incoming)
  attackRows -= cancel
  incoming -= cancel
  let over = false
  if (cleared === 0 && incoming > 0) {
    let f: number
    ;[g, f] = rand(g)
    const hole = Math.floor(f * W)
    const add = Array.from({ length: incoming }, () => Array.from({ length: W }, (_, x) => (x === hole ? 0 : GARBAGE)))
    // Rows pushed off the top end the game if they held blocks.
    over = rows.slice(0, incoming).some((row) => row.some((c) => c !== 0))
    rows = [...rows.slice(incoming), ...add]
    incoming = 0
  }
  const nx = draw(w.bag, w.rng)
  const piece = spawn(w.next)
  const well: Well = { cells: rows, piece, next: nx.kind, bag: nx.bag, rng: nx.rng, grng: g, incoming, lines: w.lines + cleared, sent: w.sent + attackRows, over }
  if (!fits(well, piece)) well.over = true
  return { well, cleared, send: attackRows }
}

/** One gravity step: fall a row, or lock if the piece cannot. */
export function fall(w: Well): Lock {
  if (w.over) return { well: w, cleared: 0, send: 0 }
  const moved = move(w, 0, 1)
  return moved !== w ? { well: moved, cleared: 0, send: 0 } : lock(w)
}

export function hardDrop(w: Well): Lock {
  if (w.over) return { well: w, cleared: 0, send: 0 }
  let cur = w
  for (;;) {
    const moved = move(cur, 0, 1)
    if (moved === cur) return lock(cur)
    cur = moved
  }
}

export function ghost(w: Well): Piece {
  let p = w.piece
  for (;;) {
    const q = { ...p, y: p.y + 1 }
    if (!fits(w, q)) return p
    p = q
  }
}

export function receive(w: Well, rows: number): Well {
  return w.over ? w : { ...w, incoming: w.incoming + rows }
}

/** Milliseconds per gravity step: 800 at the start, faster every 10 lines, down to 80. */
export function gravity(lines: number): number {
  return Math.max(80, 800 - Math.floor(lines / 10) * 80)
}
