// The saved home: an IndexedDB store, a check on what comes back, and the
// saver that writes a snapshot after each change. See
// docs/specs/2026-12-02-ritesh-persist-design.md.
import { createStore, get, set } from "idb-keyval"
import type { PersistStore, SavedEntry, SavedHome } from "../contracts.js"

/** One IndexedDB database, `rite`, keyed by the host's persist key. Opened on first use. */
export function idbStore(): PersistStore {
  let store: ReturnType<typeof createStore> | undefined
  const open = (): ReturnType<typeof createStore> => (store ??= createStore("rite", "homes"))
  return {
    get: (key) => get(key, open()),
    set: (key, value) => set(key, value, open()),
  }
}

const isNum = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v)
const isStr = (v: unknown): v is string => typeof v === "string"

function entryOf(v: unknown): SavedEntry | undefined {
  if (typeof v !== "object" || v === null) return undefined
  const e = v as Record<string, unknown>
  const { path, type } = e
  if (!isStr(path) || !path.startsWith("/")) return undefined
  if (type === "keep") return { path, type }
  const { mode, uid, mtime } = e
  if (!isNum(mode) || !isNum(uid) || !isNum(mtime)) return undefined
  if (type === "dir") return { path, type, mode, uid, mtime }
  if (type === "file" && isStr(e.content)) return { path, type, content: e.content, mode, uid, mtime }
  if (type === "link" && isStr(e.target)) return { path, type, target: e.target, mode, uid, mtime }
  return undefined
}

/** A stored value as a saved home, or undefined when it is not one this version reads. */
export function parseSaved(v: unknown): SavedHome | undefined {
  if (typeof v !== "object" || v === null) return undefined
  const { version, base, entries } = v as Record<string, unknown>
  if (version !== 1 || !Array.isArray(base) || !Array.isArray(entries)) return undefined
  // Index loops, not every/map: those skip the holes of a sparse array.
  const paths: string[] = []
  for (let i = 0; i < base.length; i++) {
    const p: unknown = base[i]
    if (!isStr(p)) return undefined
    paths.push(p)
  }
  const parsed: SavedEntry[] = []
  for (let i = 0; i < entries.length; i++) {
    const e = entryOf(entries[i])
    if (!e) return undefined
    parsed.push(e)
  }
  return { version, base: paths, entries: parsed }
}

/**
 * The next record to store: the current home, plus saved entries this
 * session could not show, so a later session can. Those are files a mount
 * blocks (`pending`) and keeps for host files the host left out this time.
 * `base` holds host paths only: a file the user made and then removed is not
 * a host file removed.
 */
export function compose(
  saved: SavedHome,
  restored: { base: string[]; host: string[]; held: string[]; pending: SavedEntry[] },
  current: SavedEntry[],
): SavedHome {
  const present = new Set(restored.host)
  const base = new Set(restored.base)
  const carried = [
    ...restored.pending,
    ...saved.entries.filter((e) => e.type === "keep" && !present.has(e.path) && base.has(e.path)),
  ]
  const entries = new Map(current.map((e) => [e.path, e]))
  // Removed by the user, standing only for a mount or a newer host file: still removed.
  for (const path of restored.held) if (entries.get(path)?.type === "keep") entries.delete(path)
  const parentOf = (path: string): string => path.slice(0, path.lastIndexOf("/"))
  for (const e of carried.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0))) {
    const type = entries.get(e.path)?.type
    if (type !== undefined && type !== "keep") continue
    // A host file left out this time is carried only while its directory is still the host's:
    // removed or made again by the user, it goes with it.
    if (e.type === "keep" && entries.get(parentOf(e.path))?.type !== "keep") continue
    entries.set(e.path, e)
  }
  return { version: 1, base: restored.base, entries: [...entries.values()] }
}

export interface Saver {
  /** Something changed: save a snapshot on the next task. */
  changed(): void
  /** Resolves when nothing is waiting to be saved; rejects if the last save failed. */
  saved(): Promise<void>
  /** Start a waiting save now (pagehide, dispose). */
  flush(): void
  dispose(): void
}

export function createSaver(o: {
  store: PersistStore
  key: string
  snapshot: () => SavedHome
  /** The first failure after a success, for one notice. */
  onError: (e: unknown) => void
  /** What the store already reflects: a snapshot equal to it is not written. */
  baseline?: SavedHome
}): Saver {
  let dirty = false
  let timer: ReturnType<typeof setTimeout> | undefined
  let inflight = false
  let failed: unknown
  let hasFailed = false
  let last = o.baseline ? JSON.stringify(o.baseline) : undefined
  let disposed = false
  const waiters: Array<{ resolve: () => void; reject: (e: unknown) => void }> = []

  const idle = (): void => {
    if (dirty || timer !== undefined || inflight) return
    for (const w of waiters.splice(0)) {
      if (hasFailed) w.reject(failed)
      else w.resolve()
    }
  }

  const run = async (): Promise<void> => {
    timer = undefined
    if (dirty) {
      dirty = false
      const snap = o.snapshot()
      const text = JSON.stringify(snap)
      if (text === last) hasFailed = false
      else {
        inflight = true
        try {
          await o.store.set(o.key, snap)
          last = text
          hasFailed = false
        } catch (e) {
          if (!hasFailed) o.onError(e)
          hasFailed = true
          failed = e
        } finally {
          inflight = false
        }
      }
    }
    // Read again: a change may have come in during the save.
    if (isDirty()) schedule()
    else idle()
  }
  const isDirty = (): boolean => dirty

  const schedule = (): void => {
    if (timer !== undefined || inflight) return
    timer = setTimeout(() => { void run() }, 0)
  }

  return {
    changed: () => {
      if (disposed) return
      dirty = true
      schedule()
    },
    saved: () => new Promise((resolve, reject) => {
      waiters.push({ resolve, reject })
      idle()
    }),
    flush: () => {
      if (timer === undefined) return
      clearTimeout(timer)
      void run()
    },
    dispose: () => {
      if (disposed) return
      disposed = true
      if (timer !== undefined) {
        clearTimeout(timer)
        void run()
      }
    },
  }
}
