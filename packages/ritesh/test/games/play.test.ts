// The games in a whole shell: raw keys in, a frame out, the prompt back.
import { describe, expect, it } from "vitest"
import { commands } from "../../src/games.js"
import { createRiteOn } from "../../src/rite.js"
import { headlessTerm } from "../support/headless.js"

async function settle(h: ReturnType<typeof headlessTerm>, rounds = 30): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => { setImmediate(r) })
    await h.term.write("", "plain")
  }
}

describe("games", () => {
  it.each([["snake", "snake: score 0, best 7"], ["netris easy", "netris: 0 lines, 3 wins"]])("%s takes raw keys and gives the prompt back", async (line, done) => {
    const saved = new Map([["snake", 7], ["netris-wins", 3]])
    const scores = { get: (g: string) => saved.get(g) ?? 0, set: (g: string, n: number) => { saved.set(g, n) } }
    const h = headlessTerm(100, 30)
    const rite = createRiteOn(h.term, { history: "memory", commands: commands({ scores }) })
    await rite.ready
    await settle(h)
    h.type(`${line}\r`)
    await settle(h)
    expect(h.screen().join("\n")).toContain(line.split(" ")[0] ?? "")
    h.type("q")
    await settle(h, 60)
    expect(h.screen().join("\n")).toContain(done)
    h.type("echo after\r")
    await settle(h)
    expect(h.screen().join("\n")).toMatch(/^after$/m)
    rite.dispose()
  })

  it("refuses to run with stdin piped", async () => {
    const h = headlessTerm(100, 30)
    const rite = createRiteOn(h.term, { history: "memory", commands: commands() })
    await rite.ready
    expect((await rite.exec("echo | snake")).code).toBe(1)
    rite.dispose()
  })
})
