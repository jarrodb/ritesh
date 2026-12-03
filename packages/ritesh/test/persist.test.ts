// The saver, the stored-value check, and a persisted home across rite sessions.
import { describe, expect, it } from "vitest"
import type { PersistStore, SavedHome } from "../src/contracts.js"
import { createSaver, parseSaved } from "../src/persist/index.js"
import { createRiteOn } from "../src/rite.js"
import { headlessTerm } from "./support/headless.js"

function memoryStore(): PersistStore & { data: Map<string, unknown>; sets: number } {
  const data = new Map<string, unknown>()
  const store = {
    data,
    sets: 0,
    get: (key: string) => Promise.resolve(structuredClone(data.get(key))),
    set: (key: string, value: SavedHome) => {
      store.sets++
      data.set(key, structuredClone(value))
      return Promise.resolve()
    },
  }
  return store
}

const empty = (): SavedHome => ({ version: 1, base: [], entries: [] })

async function settle(h: ReturnType<typeof headlessTerm>, rounds = 30): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => { setImmediate(r) })
    await h.term.write("", "plain")
  }
}

async function session(store: PersistStore, lines: string[], o: { files?: Record<string, string> } = {}) {
  const h = headlessTerm(80, 24)
  const rite = createRiteOn(h.term, { user: "guest", history: "memory", persist: { key: "k", store }, ...o })
  await rite.ready
  await settle(h)
  for (const line of lines) {
    h.type(`${line}\r`)
    await settle(h)
  }
  await rite.saved().catch(() => undefined)
  rite.dispose()
  return h.screen().join("\n")
}

describe("parseSaved", () => {
  it("reads a saved home and refuses anything else", () => {
    const ok: SavedHome = { version: 1, base: ["/home/g"], entries: [{ path: "/home/g", type: "keep" }, { path: "/home/g/f", type: "file", content: "x", mode: 420, uid: 1000, mtime: 1 }] }
    expect(parseSaved(ok)).toEqual(ok)
    expect(parseSaved({ ...ok, version: 2 })).toBeUndefined()
    expect(parseSaved({ ...ok, entries: [{ path: "rel", type: "keep" }] })).toBeUndefined()
    expect(parseSaved({ ...ok, entries: [{ path: "/f", type: "file", mode: 420, uid: 1, mtime: 1 }] })).toBeUndefined()
    expect(parseSaved(null)).toBeUndefined()
    expect(parseSaved("x")).toBeUndefined()
    const sparse: unknown[] = []
    sparse[1] = { path: "/a", type: "keep" }
    expect(parseSaved({ ...ok, entries: sparse })).toBeUndefined()
  })
})

describe("saver", () => {
  it("coalesces changes into one save and skips a snapshot it already stored", async () => {
    const store = memoryStore()
    const saver = createSaver({ store, key: "k", snapshot: empty, onError: () => undefined })
    saver.changed()
    saver.changed()
    await saver.saved()
    expect(store.sets).toBe(1)
    saver.changed()
    await saver.saved()
    expect(store.sets).toBe(1)
  })

  it("saves a change that lands while a save is in flight", async () => {
    let release = (): void => undefined
    let n = 0
    const sets: number[] = []
    const store: PersistStore = {
      get: () => Promise.resolve(undefined),
      set: (_k, v) => {
        sets.push(v.base.length)
        return sets.length === 1 ? new Promise((r) => { release = r }) : Promise.resolve()
      },
    }
    const saver = createSaver({ store, key: "k", snapshot: () => ({ version: 1, base: Array<string>(++n).fill("/x"), entries: [] }), onError: () => undefined })
    saver.changed()
    await new Promise((r) => { setTimeout(r, 0) })
    saver.changed()
    release()
    await saver.saved()
    expect(sets).toEqual([1, 2])
  })

  it("reports the first failure once, rejects saved, and retries on the next change", async () => {
    let fail = true
    const errors: unknown[] = []
    let n = 0
    const store: PersistStore = { get: () => Promise.resolve(undefined), set: () => (fail ? Promise.reject(new Error("quota")) : Promise.resolve()) }
    const saver = createSaver({ store, key: "k", snapshot: () => ({ version: 1, base: [String(++n)], entries: [] }), onError: (e) => errors.push(e) })
    saver.changed()
    await expect(saver.saved()).rejects.toThrow("quota")
    saver.changed()
    await expect(saver.saved()).rejects.toThrow("quota")
    expect(errors).toHaveLength(1)
    fail = false
    saver.changed()
    await expect(saver.saved()).resolves.toBeUndefined()
  })

  it("clears a failure once the home matches what is stored again", async () => {
    let fail = false
    let snap: SavedHome = empty()
    const store: PersistStore = { get: () => Promise.resolve(undefined), set: () => (fail ? Promise.reject(new Error("quota")) : Promise.resolve()) }
    const saver = createSaver({ store, key: "k", snapshot: () => snap, onError: () => undefined })
    saver.changed()
    await saver.saved()
    fail = true
    snap = { version: 1, base: ["/x"], entries: [] }
    saver.changed()
    await expect(saver.saved()).rejects.toThrow("quota")
    snap = empty()
    saver.changed()
    await expect(saver.saved()).resolves.toBeUndefined()
  })
})

describe("rite with persist", () => {
  it("keeps what a session writes and removes for the next one", async () => {
    const store = memoryStore()
    await session(store, ["echo kept > ~/notes.txt", "mkdir ~/dir", "rm ~/.riterc"])
    const screen = await session(store, ["cat ~/notes.txt", "ls -a ~"])
    expect(screen).toContain("kept")
    expect(screen).toMatch(/dir/)
    expect(screen).not.toMatch(/\.riterc/)
  })

  it("saves nothing outside home", async () => {
    const store = memoryStore()
    await session(store, ["echo gone > /tmp/x"])
    expect(store.sets).toBe(0)
    expect(await session(store, ["cat /tmp/x"])).toMatch(/No such file|ENOENT|not found/i)
  })

  it("runs memory only, with a notice, when storage refuses", async () => {
    const store: PersistStore = { get: () => Promise.reject(new Error("blocked")), set: () => Promise.reject(new Error("blocked")) }
    const screen = await session(store, ["echo hi > ~/f", "cat ~/f"])
    expect(screen).toContain("will not keep your files")
    const h = headlessTerm(80, 24)
    const rite = createRiteOn(h.term, { user: "guest", history: "memory", persist: { key: "k", store } })
    await expect(rite.saved()).rejects.toThrow("not kept")
    rite.dispose()
    expect(screen).toContain("hi")
  })

  it("sources a saved .riterc", async () => {
    const store = memoryStore()
    await session(store, ["echo 'alias hey=\"echo from-rc\"' >> ~/.riterc"])
    expect(await session(store, ["hey"])).toContain("from-rc")
  })
})
