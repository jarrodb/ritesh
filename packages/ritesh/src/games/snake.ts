// Snake rules, free of timers and the terminal so they can be tested directly.

export type Dir = "up" | "down" | "left" | "right"

export interface Point {
  x: number
  y: number
}

export interface Snake {
  w: number
  h: number
  /** Head first. */
  body: Point[]
  dir: Dir
  /** Turns queued since the last step, so two quick presses both count. */
  queue: Dir[]
  food: Point
  score: number
  over: boolean
}

const DELTA: Record<Dir, Point> = { up: { x: 0, y: -1 }, down: { x: 0, y: 1 }, left: { x: -1, y: 0 }, right: { x: 1, y: 0 } }
const OPPOSITE: Record<Dir, Dir> = { up: "down", down: "up", left: "right", right: "left" }

/** rand returns a number in [0, 1), like Math.random. */
export type Rand = () => number

export function placeFood(w: number, h: number, body: readonly Point[], rand: Rand): Point {
  const taken = new Set(body.map((p) => p.y * w + p.x))
  const free: number[] = []
  for (let i = 0; i < w * h; i++) if (!taken.has(i)) free.push(i)
  const cell = free[Math.floor(rand() * free.length)] ?? 0
  return { x: cell % w, y: Math.floor(cell / w) }
}

export function newGame(w: number, h: number, rand: Rand): Snake {
  const y = Math.floor(h / 2)
  const x = Math.floor(w / 3)
  const body = [{ x, y }, { x: x - 1, y }, { x: x - 2, y }]
  return { w, h, body, dir: "right", queue: [], food: placeFood(w, h, body, rand), score: 0, over: false }
}

export function turn(s: Snake, dir: Dir): Snake {
  const last = s.queue.at(-1) ?? s.dir
  if (s.over || dir === last || dir === OPPOSITE[last] || s.queue.length >= 3) return s
  return { ...s, queue: [...s.queue, dir] }
}

export function step(s: Snake, rand: Rand): Snake {
  if (s.over) return s
  const [next, ...queue] = s.queue
  const dir = next ?? s.dir
  const head = s.body[0]
  if (!head) return { ...s, over: true }
  const d = DELTA[dir]
  const to = { x: head.x + d.x, y: head.y + d.y }
  const eats = to.x === s.food.x && to.y === s.food.y
  // The tail moves away this step unless the snake grows, so moving into it is allowed.
  const rest = eats ? s.body : s.body.slice(0, -1)
  const hitsWall = to.x < 0 || to.y < 0 || to.x >= s.w || to.y >= s.h
  const hitsSelf = rest.some((p) => p.x === to.x && p.y === to.y)
  if (hitsWall || hitsSelf) return { ...s, dir, queue, over: true }
  const body = [to, ...rest]
  if (!eats) return { ...s, body, dir, queue }
  if (body.length === s.w * s.h) return { ...s, body, dir, queue, score: s.score + 1, over: true }
  return { ...s, body, dir, queue, score: s.score + 1, food: placeFood(s.w, s.h, body, rand) }
}

/** Milliseconds per step: starts at 140 and speeds up with each bite, down to 60. */
export function interval(score: number): number {
  return Math.max(60, 140 - score * 4)
}
