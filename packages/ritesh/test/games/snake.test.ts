import { describe, expect, it } from "vitest"
import { interval, newGame, placeFood, step, turn, type Snake } from "../../src/games/snake.js"

const zero = () => 0

function game(over: Partial<Snake> = {}): Snake {
  return { w: 10, h: 10, body: [{ x: 3, y: 5 }, { x: 2, y: 5 }, { x: 1, y: 5 }], dir: "right", queue: [], food: { x: 9, y: 9 }, score: 0, over: false, ...over }
}

describe("newGame", () => {
  it("starts with three cells heading right and food off the body", () => {
    const g = newGame(12, 8, zero)
    expect(g.body).toHaveLength(3)
    expect(g.dir).toBe("right")
    expect(g.body.some((p) => p.x === g.food.x && p.y === g.food.y)).toBe(false)
  })
})

describe("placeFood", () => {
  it("only picks free cells", () => {
    const body = [{ x: 0, y: 0 }, { x: 1, y: 0 }]
    expect(placeFood(3, 1, body, zero)).toEqual({ x: 2, y: 0 })
  })
})

describe("turn", () => {
  it.each([
    ["accepts a perpendicular turn", game(), "up", ["up"]],
    ["ignores reversing", game(), "left", []],
    ["ignores the current direction", game(), "right", []],
    ["queues a second turn against the queued one", game({ queue: ["up"] }), "left", ["up", "left"]],
    ["ignores reversing the queued turn", game({ queue: ["up"] }), "down", ["up"]],
    ["caps the queue at three", game({ queue: ["up", "left", "down"] }), "right", ["up", "left", "down"]],
    ["ignores turns after game over", game({ over: true }), "up", []],
  ] as const)("%s", (_, g, dir, queue) => {
    expect(turn(g, dir).queue).toEqual(queue)
  })
})

describe("step", () => {
  it("moves forward", () => {
    expect(step(game(), zero).body).toEqual([{ x: 4, y: 5 }, { x: 3, y: 5 }, { x: 2, y: 5 }])
  })

  it("takes one queued turn per step", () => {
    const s = step(game({ queue: ["up", "left"] }), zero)
    expect(s.body[0]).toEqual({ x: 3, y: 4 })
    expect(s.dir).toBe("up")
    expect(s.queue).toEqual(["left"])
  })

  it("grows and scores on food", () => {
    const s = step(game({ food: { x: 4, y: 5 } }), zero)
    expect(s.body).toHaveLength(4)
    expect(s.score).toBe(1)
    expect(s.body.some((p) => p.x === s.food.x && p.y === s.food.y)).toBe(false)
  })

  it.each([
    ["right wall", game({ body: [{ x: 9, y: 5 }, { x: 8, y: 5 }] })],
    ["top wall", game({ body: [{ x: 3, y: 0 }, { x: 3, y: 1 }], dir: "up" })],
    ["itself", game({ body: [{ x: 3, y: 5 }, { x: 4, y: 5 }, { x: 4, y: 6 }, { x: 3, y: 6 }, { x: 2, y: 6 }], dir: "right" })],
  ])("ends on hitting the %s", (_, g) => {
    expect(step(g, zero).over).toBe(true)
  })

  it("may move into the cell the tail is leaving", () => {
    const ring = game({ body: [{ x: 3, y: 5 }, { x: 3, y: 6 }, { x: 4, y: 6 }, { x: 4, y: 5 }], dir: "right" })
    expect(step(ring, zero).over).toBe(false)
  })

  it("ends when the board is full", () => {
    const g: Snake = { w: 2, h: 1, body: [{ x: 0, y: 0 }], dir: "right", queue: [], food: { x: 1, y: 0 }, score: 0, over: false }
    const s = step(g, zero)
    expect(s.over).toBe(true)
    expect(s.score).toBe(1)
  })
})

describe("interval", () => {
  it.each([[0, 140], [5, 120], [50, 60]])("score %d is %dms", (score, ms) => {
    expect(interval(score)).toBe(ms)
  })
})
