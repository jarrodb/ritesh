// Saving and restoring a home: snapshotHome and restoreHome.
import { describe, expect, it } from "vitest"
import type { MountProvider, SavedHome } from "../../src/contracts.js"
import { compose } from "../../src/persist/index.js"
import { createVfs, type LocalVfs } from "../../src/vfs/index.js"

const HOME = "/home/guest"

/** The host's tree, as createRite builds it, at a given site version. */
function host(files: Record<string, string> = { "about.md": "about v1\n", "posts/one.md": "one\n" }, o: { maxTotalBytes?: number } = {}): LocalVfs {
  let t = 1_000
  const vfs = createVfs({ now: () => t++, ...o })
  vfs.put("/tmp", { type: "dir", mode: 0o777 })
  vfs.put(HOME, { type: "dir", uid: 1000 })
  for (const [path, content] of Object.entries(files)) vfs.put(`${HOME}/${path}`, { type: "file", content })
  return vfs
}

/** One visit: restore over a fresh host tree, run the session, return what rite would store. */
async function visit(saved: SavedHome | undefined, session: (vfs: LocalVfs) => Promise<void>, files?: Record<string, string>): Promise<{ vfs: LocalVfs; saved: SavedHome }> {
  const vfs = host(files)
  const prior = saved ?? { version: 1, base: [], entries: [] }
  const restored = vfs.restoreHome(HOME, prior)
  await session(vfs)
  return { vfs, saved: compose(prior, restored, vfs.snapshotHome(HOME)) }
}

const read = (vfs: LocalVfs, path: string) => vfs.read(path, HOME).catch((e: unknown) => (e as { errno: string }).errno)
const truncate = { mode: "truncate" } as const

describe("persisted home", () => {
  it("keeps host files untouched as keep, and own files whole", async () => {
    const { saved } = await visit(undefined, (vfs) => vfs.write("notes.md", HOME, "mine\n", truncate))
    expect(saved.entries.find((e) => e.path === `${HOME}/about.md`)).toEqual({ path: `${HOME}/about.md`, type: "keep" })
    expect(saved.entries.find((e) => e.path === `${HOME}/notes.md`)).toMatchObject({ type: "file", content: "mine\n" })
  })

  it("brings back writes, edits of host files, and directories", async () => {
    const first = await visit(undefined, async (vfs) => {
      await vfs.write("about.md", HOME, "edited\n", truncate)
      await vfs.mkdir("a/b", HOME, { parents: true })
      await vfs.write("a/b/c.txt", HOME, "deep\n", truncate)
    })
    const { vfs } = await visit(first.saved, () => Promise.resolve())
    expect(await read(vfs, "about.md")).toBe("edited\n")
    expect(await read(vfs, "a/b/c.txt")).toBe("deep\n")
    expect((await vfs.stat("a/b", HOME)).type).toBe("dir")
  })

  it("follows the host for files the user never changed", async () => {
    const first = await visit(undefined, (vfs) => vfs.write("notes.md", HOME, "x", truncate))
    const { vfs } = await visit(first.saved, () => Promise.resolve(), { "about.md": "about v2\n", "posts/one.md": "one\n" })
    expect(await read(vfs, "about.md")).toBe("about v2\n")
  })

  it("keeps a removed host file removed, and shows files the host adds later", async () => {
    const first = await visit(undefined, (vfs) => vfs.remove("about.md", HOME))
    const { vfs } = await visit(first.saved, () => Promise.resolve(), { "about.md": "about v2\n", "posts/one.md": "one\n", "posts/two.md": "two\n" })
    expect(await read(vfs, "about.md")).toBe("ENOENT")
    expect(await read(vfs, "posts/two.md")).toBe("two\n")
  })

  it("keeps a removal after the host withdraws the file and ships it again", async () => {
    const first = await visit(undefined, (vfs) => vfs.remove("about.md", HOME))
    const second = await visit(first.saved, (vfs) => vfs.write("n", HOME, "1", truncate), { "posts/one.md": "one\n" })
    const { vfs } = await visit(second.saved, () => Promise.resolve())
    expect(await read(vfs, "about.md")).toBe("ENOENT")
  })

  it("does not bring back host files under a directory removed and made again", async () => {
    const first = await visit(undefined, async (vfs) => {
      await vfs.remove("posts", HOME, { recursive: true })
      await vfs.mkdir("posts", HOME)
    })
    const { vfs } = await visit(first.saved, () => Promise.resolve())
    expect(await vfs.list("posts", HOME)).toEqual([])
  })

  it("restores the exact link, not what it points at", async () => {
    const vfs0 = host()
    vfs0.restoreHome(HOME, { version: 1, base: [], entries: [
      { path: `${HOME}/l`, type: "link", target: "about.md", mode: 0o777, uid: 1000, mtime: 5 },
    ] })
    expect(await read(vfs0, "l")).toBe("about v1\n")
    expect(vfs0.snapshotHome(HOME).find((e) => e.path === `${HOME}/l`)).toMatchObject({ type: "link", target: "about.md" })
  })

  it("restores mode, owner, and mtime", async () => {
    const vfs = host()
    vfs.restoreHome(HOME, { version: 1, base: [], entries: [
      { path: `${HOME}/d`, type: "dir", mode: 0o700, uid: 1000, mtime: 7 },
      { path: `${HOME}/d/f`, type: "file", content: "x", mode: 0o600, uid: 1000, mtime: 9 },
    ] })
    expect(await vfs.stat("d", HOME)).toMatchObject({ mode: 0o700, mtime: 7 })
    expect(await vfs.stat("d/f", HOME)).toMatchObject({ mode: 0o600, mtime: 9, size: 1 })
  })

  it("replaces a host file that sits where a saved directory goes", async () => {
    const vfs = host({ "x": "host file\n" })
    vfs.restoreHome(HOME, { version: 1, base: [`${HOME}/x`], entries: [
      { path: `${HOME}/x/y`, type: "file", content: "mine", mode: 0o644, uid: 1000, mtime: 1 },
    ] })
    expect(await read(vfs, "x/y")).toBe("mine")
  })

  it("skips files past the total cap and says how many", () => {
    const vfs = host({}, { maxTotalBytes: 10 })
    const r = vfs.restoreHome(HOME, { version: 1, base: [], entries: [
      { path: `${HOME}/a`, type: "file", content: "123456", mode: 0o644, uid: 1000, mtime: 1 },
      { path: `${HOME}/b`, type: "file", content: "123456", mode: 0o644, uid: 1000, mtime: 1 },
    ] })
    expect(r.skipped).toBe(1)
  })

  it("leaves mounts alone and carries entries under them", async () => {
    const provider: MountProvider = {
      readonly: true,
      stat: () => Promise.resolve({ type: "dir", mode: 0o755, uid: 0, gid: 0, size: 0, mtime: 0 }),
      list: () => Promise.resolve([]),
      read: () => Promise.reject(new Error("no")),
    }
    const vfs = host()
    vfs.mount(`${HOME}/posts/remote`, provider)
    const r = vfs.restoreHome(HOME, { version: 1, base: [`${HOME}/posts`, `${HOME}/posts/one.md`], entries: [
      { path: `${HOME}/posts/remote/x`, type: "file", content: "x", mode: 0o644, uid: 1000, mtime: 1 },
    ] })
    expect(r.pending.map((e) => e.path)).toEqual([`${HOME}/posts/remote/x`])
    // posts was removed by the user, but it holds a mount point, so it stays.
    expect((await vfs.stat("posts/remote", HOME)).type).toBe("dir")
    expect(await read(vfs, "posts/one.md")).toBe("ENOENT")
    expect(vfs.snapshotHome(HOME).some((e) => e.path.startsWith(`${HOME}/posts/remote`))).toBe(false)
  })

  it("follows the host for an untouched file it leaves out for a while", async () => {
    const first = await visit(undefined, (vfs) => vfs.write("n", HOME, "1", truncate))
    const second = await visit(first.saved, (vfs) => vfs.write("n", HOME, "2", truncate), { "posts/one.md": "one\n" })
    const { vfs } = await visit(second.saved, () => Promise.resolve(), { "about.md": "about v3\n", "posts/one.md": "one\n" })
    expect(await read(vfs, "about.md")).toBe("about v3\n")
  })

  it("shows a host file at a path where the user once made and removed their own", async () => {
    const first = await visit(undefined, async (vfs) => {
      await vfs.write("new.md", HOME, "mine", truncate)
      await vfs.remove("new.md", HOME)
    })
    const { vfs } = await visit(first.saved, () => Promise.resolve(), { "about.md": "a", "posts/one.md": "one\n", "new.md": "host\n" })
    expect(await read(vfs, "new.md")).toBe("host\n")
  })

  it("ignores saved entries outside home", async () => {
    const vfs = host()
    vfs.restoreHome(HOME, { version: 1, base: [], entries: [
      { path: "/home/other/x", type: "file", content: "x", mode: 0o644, uid: 1000, mtime: 1 },
      { path: "/etc/evil", type: "file", content: "x", mode: 0o644, uid: 1000, mtime: 1 },
    ] })
    expect(await read(vfs, "/home/other/x")).toBe("ENOENT")
    expect(await read(vfs, "/etc/evil")).toBe("ENOENT")
  })

  it("keeps a saved file a mount blocks across later saves", async () => {
    const provider: MountProvider = {
      readonly: true,
      stat: () => Promise.resolve({ type: "dir", mode: 0o755, uid: 0, gid: 0, size: 0, mtime: 0 }),
      list: () => Promise.resolve([]),
      read: () => Promise.reject(new Error("no")),
    }
    const prior: SavedHome = { version: 1, base: [], entries: [{ path: `${HOME}/posts`, type: "file", content: "mine", mode: 0o644, uid: 1000, mtime: 1 }] }
    const vfs = host()
    vfs.mount(`${HOME}/posts/remote`, provider)
    const restored = vfs.restoreHome(HOME, prior)
    await vfs.write("n", HOME, "1", truncate)
    const next = compose(prior, restored, vfs.snapshotHome(HOME))
    expect(next.entries.find((e) => e.path === `${HOME}/posts`)).toMatchObject({ type: "file", content: "mine" })
  })

  it("keeps a removed directory removed while it stands only for a mount", async () => {
    const provider: MountProvider = {
      readonly: true,
      stat: () => Promise.resolve({ type: "dir", mode: 0o755, uid: 0, gid: 0, size: 0, mtime: 0 }),
      list: () => Promise.resolve([]),
      read: () => Promise.reject(new Error("no")),
    }
    const first = await visit(undefined, (vfs) => vfs.remove("posts", HOME, { recursive: true }))
    const vfs = host()
    vfs.mount(`${HOME}/posts/remote`, provider)
    const restored = vfs.restoreHome(HOME, first.saved)
    expect(restored.held).toEqual([`${HOME}/posts`])
    const next = compose(first.saved, restored, vfs.snapshotHome(HOME))
    const { vfs: later } = await visit(next, () => Promise.resolve())
    expect(await read(later, "posts")).toBe("ENOENT")
  })

  it("carries files past the cap so a roomier session gets them", () => {
    const prior: SavedHome = { version: 1, base: [], entries: [{ path: `${HOME}/big`, type: "file", content: "123456789012", mode: 0o644, uid: 1000, mtime: 1 }] }
    const vfs = host({}, { maxTotalBytes: 10 })
    const restored = vfs.restoreHome(HOME, prior)
    expect(compose(prior, restored, vfs.snapshotHome(HOME)).entries.some((e) => e.path === `${HOME}/big`)).toBe(true)
  })

  it("ignores saved paths that leave home once normalized", async () => {
    const vfs = host()
    vfs.restoreHome(HOME, { version: 1, base: [], entries: [
      { path: `${HOME}/../../etc/x`, type: "file", content: "x", mode: 0o644, uid: 1000, mtime: 1 },
    ] })
    expect(await read(vfs, "/etc/x")).toBe("ENOENT")
  })

  it("reports the real path of each change", async () => {
    const paths: string[] = []
    const vfs = createVfs({ onChange: (path) => { paths.push(path) } })
    vfs.put("/f", { type: "file", content: "" })
    vfs.put("/l", { type: "link", target: "/f" })
    await vfs.write("/a", "/", "x", truncate)
    await vfs.mkdir("/b/c", "/", { parents: true })
    await vfs.mkdir("/f/x", "/", { parents: true }).catch(() => undefined)
    await vfs.write("/l", "/", "y", truncate)
    await vfs.remove("/a", "/")
    expect(paths).toEqual(["/a", "/b", "/b/c", "/f", "/a"])
  })

  it("drops a carried host file with the directory the user removed", async () => {
    const first = await visit(undefined, (vfs) => vfs.write("n", HOME, "1", truncate))
    // posts/one.md is left out by the host this visit; the user removes posts.
    const second = await visit(first.saved, (vfs) => vfs.remove("posts", HOME, { recursive: true }), { "about.md": "a", "posts/two.md": "two\n" })
    const { vfs } = await visit(second.saved, () => Promise.resolve())
    expect(await read(vfs, "posts/one.md")).toBe("ENOENT")
  })

  it("keeps a removed directory removed after the host file that held it goes", async () => {
    const first = await visit(undefined, (vfs) => vfs.remove("posts", HOME, { recursive: true }))
    const second = await visit(first.saved, (vfs) => vfs.write("n", HOME, "1", truncate), { "about.md": "a", "posts/one.md": "one\n", "posts/new.md": "new\n" })
    const { vfs } = await visit(second.saved, () => Promise.resolve())
    expect(await read(vfs, "posts")).toBe("ENOENT")
  })
})
