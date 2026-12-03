import { describe, expect, it, vi } from "vitest"
import { choose, startBot } from "../../../src/games/netris/bot.js"
import { H, hardDrop, HIDDEN, newWell, W, type Well } from "../../../src/games/netris/engine.js"
import { pair, type Msg } from "../../../src/games/netris/link.js"

describe("choose", () => {
  it("takes the line when a well needs one I", () => {
    const grid = Array.from({ length: H + HIDDEN }, () => Array<number>(W).fill(0))
    for (let y = H + HIDDEN - 4; y < H + HIDDEN; y++) {
      const row = grid[y]
      if (row) for (let x = 0; x < W; x++) row[x] = x === 7 ? 0 : 8
    }
    const w: Well = { ...newWell(1), cells: grid, piece: { kind: 0, rot: 0, x: 3, y: HIDDEN - 1 } }
    const pick = choose(w)
    const placed = hardDrop({ ...w, piece: { ...w.piece, ...pick } })
    expect(placed.cleared).toBe(4)
  })

  it("survives a long game without topping out early", () => {
    let w = newWell(123)
    for (let i = 0; i < 200 && !w.over; i++) {
      const pick = choose(w)
      w = hardDrop({ ...w, piece: { ...w.piece, ...pick } }).well
    }
    expect(w.over).toBe(false)
    expect(w.lines).toBeGreaterThan(50)
  })
})

describe("pair", () => {
  it("delivers each side's messages to the other, asynchronously", async () => {
    const [a, b] = pair()
    const got: Msg[] = []
    b.onMessage((m) => got.push(m))
    a.send({ t: "garbage", rows: 2 })
    expect(got).toEqual([])
    await Promise.resolve()
    expect(got).toEqual([{ t: "garbage", rows: 2 }])
    a.close()
    a.send({ t: "topout" })
    await Promise.resolve()
    expect(got).toHaveLength(1)
  })
})

describe("startBot", () => {
  async function boards(run: (step: (ms: number) => Promise<void>, send: (m: Msg) => void) => Promise<void>, pace = 100): Promise<number> {
    vi.useFakeTimers()
    const [me, them] = pair()
    let count = 0
    me.onMessage((m) => { if (m.t === "board") count++ })
    const bot = startBot(them, 1, pace)
    await run(async (ms) => { await vi.advanceTimersByTimeAsync(ms) }, (m) => { me.send(m) })
    bot.stop()
    vi.useRealTimers()
    return count
  }

  it("places a piece every pace", async () => {
    expect(await boards(async (step) => { await step(350) })).toBe(1 + 3)
  })

  it("stops when the player tops out", async () => {
    expect(await boards(async (step, send) => {
      await step(150)
      send({ t: "topout" })
      await step(1000)
    })).toBe(1 + 1)
  })
})

describe("bot pause", () => {
  it("freezes and resumes", async () => {
    vi.useFakeTimers()
    const [me, them] = pair()
    let count = 0
    me.onMessage((m) => { if (m.t === "board") count++ })
    const bot = startBot(them, 1, 100)
    await vi.advanceTimersByTimeAsync(150)
    bot.setPaused(true)
    await vi.advanceTimersByTimeAsync(1000)
    expect(count).toBe(2)
    bot.setPaused(false)
    await vi.advanceTimersByTimeAsync(100)
    expect(count).toBe(3)
    bot.stop()
    vi.useRealTimers()
  })
})
