import { describe, expect, it, vi } from "vitest"
import { waker } from "../../src/games/wait.js"

describe("waker", () => {
  it("a poke ends a nap early", async () => {
    vi.useFakeTimers()
    const w = waker()
    let done = false
    const n = w.nap(10_000).then(() => { done = true })
    w.poke()
    await n
    expect(done).toBe(true)
    vi.useRealTimers()
  })

  it("keeps a poke that lands between naps", async () => {
    vi.useFakeTimers()
    const w = waker()
    w.poke()
    let done = false
    await w.nap(10_000).then(() => { done = true })
    expect(done).toBe(true)
    vi.useRealTimers()
  })

  it("a nap without a poke waits for its timer", async () => {
    vi.useFakeTimers()
    const w = waker()
    let done = false
    void w.nap(100).then(() => { done = true })
    await vi.advanceTimersByTimeAsync(99)
    expect(done).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    expect(done).toBe(true)
    vi.useRealTimers()
  })
})
