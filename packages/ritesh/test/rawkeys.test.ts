// Tty.keys end to end: a command holding raw keys, its release, and the emacs egg.
import { describe, expect, it } from "vitest"
import { defineCommand } from "../src/define.js"
import { createRiteOn } from "../src/rite.js"
import { headlessTerm } from "./support/headless.js"

async function settle(h: ReturnType<typeof headlessTerm>, rounds = 30): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => { setImmediate(r) })
    await h.term.write("", "plain")
  }
}

const screen = (h: ReturnType<typeof headlessTerm>) => h.screen().join("\n")

/** Collects raw input until it sees "q", then prints it. Leaves the alternate screen on unless asked. */
const grab = (log: string[]) => defineCommand({
  name: "grab", summary: "raw keys", usage: "grab [-c]",
  flags: { c: { short: "c", type: "boolean" } },
  run: async (p) => {
    const tty = p.tty
    if (!tty?.keys) throw new Error("no raw keys")
    await tty.raw("\x1b[?1049h")
    await new Promise<void>((resolve) => {
      const release = tty.keys?.((data) => {
        log.push(data)
        if (data.includes("q")) {
          if (p.flags.c === true) release?.()
          resolve()
        }
      })
    })
    if (p.flags.c === true) await tty.raw("\x1b[?1049l")
  },
})

describe("raw keys", () => {
  it("gives a command every key, ^C included, and the editor none", async () => {
    const log: string[] = []
    const h = headlessTerm(80, 24)
    const rite = createRiteOn(h.term, { history: "memory", commands: [grab(log)] })
    await rite.ready
    await settle(h)
    h.type("grab\r")
    await settle(h)
    h.type("ab\x03\x1b[A")
    await settle(h)
    h.type("q")
    await settle(h)
    expect(log.join("")).toBe("ab\x03\x1b[Aq")
    h.type("echo back\r")
    await settle(h)
    // The command never released: the kernel did, and reset the screen, so the prompt is on the main screen.
    // On the alternate screen the earlier prompt line would not show.
    expect(screen(h)).toMatch(/% grab$/m)
    expect(screen(h)).toMatch(/^back$/m)
    expect(screen(h)).not.toMatch(/\^C/)
    rite.dispose()
  })

  it("gives terminal replies to a command that asks for them, and to nothing else", async () => {
    const asked = (replies: boolean, log: string[]) => defineCommand({
      name: replies ? "term" : "plain", summary: "asks the terminal", usage: "term",
      run: async (p) => {
        const tty = p.tty
        if (!tty?.keys || !tty.screen) throw new Error("no raw keys")
        const draw = tty.screen("terminal")
        await new Promise<void>((resolve) => {
          const release = tty.keys?.((data) => {
            log.push(data)
            if (data.includes("q")) { release?.(); resolve() }
          }, { replies })
          void draw("\x1b[c\x1b[6n")
        })
      },
    })
    const withReplies: string[] = []
    const without: string[] = []
    const h = headlessTerm(80, 24)
    const rite = createRiteOn(h.term, { history: "memory", commands: [asked(true, withReplies), asked(false, without)] })
    await rite.ready
    await settle(h)
    h.type("term\r")
    await settle(h)
    h.type("q")
    await settle(h)
    const got = withReplies.join("")
    expect(got.startsWith("\x1b[?") && got.includes("c\x1b[") && got.endsWith("Rq")).toBe(true)
    h.type("plain\r")
    await settle(h)
    h.type("q")
    await settle(h)
    expect(without.join("")).toBe("q")
    // Asked with no command holding the keys, the reply never reaches the line being edited.
    await h.term.write("\x1b[c", "raw")
    await settle(h)
    h.type("echo done\r")
    await settle(h)
    expect(screen(h)).toMatch(/^done$/m)
    expect(screen(h)).not.toMatch(/\[\?\d/)
    rite.dispose()
  })

  it("refuses raw keys when stdin is not the terminal", async () => {
    const log: string[] = []
    const h = headlessTerm(80, 24)
    const rite = createRiteOn(h.term, { history: "memory", commands: [grab(log)] })
    await rite.ready
    expect((await rite.exec("echo x | grab")).code).toBe(1)
    await settle(h)
    expect(screen(h)).toContain("raw keys need the terminal as stdin")
    rite.dispose()
  })

  it("runs emacs only where there is none, and any key ends it", async () => {
    const h = headlessTerm(80, 24)
    const rite = createRiteOn(h.term, { history: "memory" })
    await rite.ready
    await settle(h)
    h.type("emacs\r")
    await settle(h)
    expect(screen(h)).toContain("Eight Megabytes And Constantly Swapping")
    h.type("x")
    await settle(h, 60)
    expect(screen(h)).toContain("try: vi")
    expect((await rite.exec("emacs | cat")).code).toBe(0)
    await settle(h)
    expect(screen(h)).toContain("try vi.")
    rite.dispose()

    const real = defineCommand({ name: "emacs", summary: "", usage: "emacs", run: async (p) => { await p.out("the real one\n") } })
    const h2 = headlessTerm(80, 24)
    const rite2 = createRiteOn(h2.term, { history: "memory", commands: [real] })
    await rite2.ready
    await rite2.exec("emacs")
    await settle(h2)
    expect(screen(h2)).toContain("the real one")
    expect(screen(h2)).not.toContain("Constantly Swapping")
    rite2.dispose()
  })
})
