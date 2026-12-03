import {
  type ActionResult, type ActionVia, type CallOptions, type Entry, type Errno, type Inode,
  type InodeSpec, type InodeType, type MountProvider, RiteError, type SavedEntry, type SavedHome, type Stat,
  type Vfs, type WriteOptions,
} from "../contracts.js"
import { checkAction, runAction } from "./action.js"
import { Mount } from "./mount.js"
import { compareCodePoints, joinPath, normalize, splitPath } from "./path.js"
import {
  byteLength, type DirNode, type FileNode, fromSpec, inodeOf, newDir, newFile, type Node, ownerIn,
  permits, ROOT_UID, statOf,
} from "./tree.js"

export interface VfsOptions {
  /** Milliseconds since the epoch. Stamps mtimes and ages the mount cache. */
  now?: () => number
  /** Largest file `write` accepts, in UTF-8 bytes. Default 1 MiB. */
  maxFileBytes?: number
  /** Largest total `write` may hold, in UTF-8 bytes. Default 8 MiB. */
  maxTotalBytes?: number
  /** Opens a URL for an `open` action. False means the browser refused, and the URL is printed instead. */
  open?: (url: string) => boolean
  /** Called with the real path of each local inode a write, mkdir, or remove made, changed, or removed. */
  onChange?: (path: string) => void
}

export interface Restored {
  /** The saved base plus the host paths under home before the restore. */
  base: string[]
  /** The host paths under home before the restore. */
  host: string[]
  /** Directories the user removed, kept only for a mount or a host file added since: still removed when saved. */
  held: string[]
  /** Entries not applied, carried into later snapshots: on or under a mount point, or past a cap. */
  pending: SavedEntry[]
  /** How many of `pending` are files left out because they would pass a cap. */
  skipped: number
}

/** The vfs rite builds, with the home persistence hooks. */
export interface LocalVfs extends Vfs {
  /** The local tree under home, mount points skipped, as saved entries. */
  snapshotHome(home: string): SavedEntry[]
  /** Lays a saved home over the host's: see docs/specs/2026-12-02-ritesh-persist-design.md. */
  restoreHome(home: string, saved: SavedHome): Restored
}

const MAX_LINK_DEPTH = 16
const MIB = 1024 * 1024

type Located =
  | { kind: "node"; node: Node; parent: DirNode | undefined; name: string; path: string }
  | { kind: "missing"; parent: DirNode; name: string; path: string }
  | { kind: "mount"; mount: Mount; rel: string }

export function createVfs(options: VfsOptions = {}): LocalVfs {
  const now = options.now ?? (() => Date.now())
  const maxFileBytes = options.maxFileBytes ?? MIB
  const maxTotalBytes = options.maxTotalBytes ?? 8 * MIB
  const open = options.open ?? (() => false)
  const changed = (path: string): void => { options.onChange?.(path) }

  const root = newDir(ROOT_UID, now())
  const mounts = new Map<string, Mount>()
  let used = 0

  /**
   * Walks the local tree to `path`, following links in every component but
   * the last, and in the last when `follow` is set. Stops at a mount point.
   * With `uid`, entering a directory needs `x` and a refusal is EACCES.
   * Errors carry `path` as the caller gave it.
   */
  const locate = (path: string, cwd: string, follow: boolean, uid?: number): Located => {
    let parts = splitPath(path, cwd)
    let hops = 0
    restart: for (;;) {
      let dir = root
      const at: string[] = []
      for (const [i, name] of parts.entries()) {
        if (uid !== undefined && !permits(dir.mode, dir.uid, uid, "x")) throw new RiteError("EACCES", path)
        const here = joinPath([...at, name])
        const mount = mounts.get(here)
        if (mount) return { kind: "mount", mount, rel: parts.slice(i + 1).join("/") }
        const child = dir.children.get(name)
        const last = i === parts.length - 1
        if (!child) {
          if (last) return { kind: "missing", parent: dir, name, path: here }
          throw new RiteError("ENOENT", path)
        }
        if (child.type === "link" && (follow || !last)) {
          if (++hops > MAX_LINK_DEPTH) throw new RiteError("ELOOP", path)
          parts = [...splitPath(child.target, joinPath(at)), ...parts.slice(i + 1)]
          continue restart
        }
        if (last) return { kind: "node", node: child, parent: dir, name, path: here }
        if (child.type !== "dir") throw new RiteError("ENOTDIR", path)
        dir = child
        at.push(name)
      }
      return { kind: "node", node: root, parent: undefined, name: "", path: "/" }
    }
  }

  /** What a provider is handed: the signal and nothing else. */
  const only = (o: CallOptions | undefined): CallOptions => (o?.signal ? { signal: o.signal } : {})

  const begin = (path: string, o: CallOptions | undefined): void => {
    if (path === "") throw new RiteError("ENOENT", path)
    if (o?.signal?.aborted) throw new RiteError("ECANCELED", path)
  }

  const hasMountUnder = (path: string): boolean => {
    const prefix = path === "/" ? "/" : `${path}/`
    for (const at of mounts.keys()) {
      if (at.startsWith(prefix)) return true
    }
    return false
  }

  const release = (node: Node): void => {
    if (node.type === "file") used -= node.charged
    else if (node.type === "dir") node.children.forEach(release)
  }

  /** Bytes a subtree holds against the total cap. */
  const charged = (node: Node): number => {
    if (node.type === "file") return node.charged
    if (node.type !== "dir") return 0
    let n = 0
    for (const child of node.children.values()) n += charged(child)
    return n
  }

  const attach = (parent: DirNode, name: string, node: Node): void => {
    parent.children.set(name, node)
    parent.mtime = now()
  }

  /** Sets a file's content, or refuses with ENOSPC and leaves the file as it was. */
  const store = (file: FileNode, content: string, path: string): void => {
    const size = byteLength(content)
    if (size > maxFileBytes || used - file.charged + size > maxTotalBytes) throw new RiteError("ENOSPC", path)
    used += size - file.charged
    file.content = content
    file.size = size
    file.charged = size
    file.mtime = now()
  }

  /**
   * Creates the missing directories along `parts`. Returns the mount the
   * walk ran into, with the rest of the path, for the caller to handle.
   * `leaf` is the errno when the last component exists and is not a directory.
   */
  const makeDirs = (parts: readonly string[], path: string, leaf: Errno, own = false): { mount: Mount; rel: string } | undefined => {
    for (let i = 1; i <= parts.length; i++) {
      let loc: Located
      try {
        loc = locate(joinPath(parts.slice(0, i)), "/", true)
      } catch (e) {
        throw e instanceof RiteError ? new RiteError(e.errno, path) : e
      }
      if (loc.kind === "mount") {
        return { mount: loc.mount, rel: [...(loc.rel === "" ? [] : [loc.rel]), ...parts.slice(i)].join("/") }
      }
      if (loc.kind === "missing") {
        attach(loc.parent, loc.name, made(newDir(ownerIn(loc.parent), now()), own))
        if (own) changed(loc.path)
      } else if (loc.node.type !== "dir") throw new RiteError(i === parts.length ? leaf : "ENOTDIR", path)
    }
    return undefined
  }

  const made = <T extends Node>(node: T, own: boolean): T => {
    if (own) node.own = true
    return node
  }

  /** The mount-table key for a path: the real path of its parent, plus its name. */
  const mountKey = (parts: readonly string[], path: string): string => {
    const name = parts.at(-1)
    if (name === undefined) throw new RiteError("EINVAL", path, "cannot mount on /")
    const parent = locate(joinPath(parts.slice(0, -1)), "/", true)
    if (parent.kind === "mount") throw new RiteError("ENOTSUP", path, "mounts do not nest")
    if (parent.kind === "missing") throw new RiteError("ENOENT", path)
    if (parent.node.type !== "dir") throw new RiteError("ENOTDIR", path)
    return normalize(name, parent.path)
  }

  const stat = async (path: string, cwd: string, o?: CallOptions): Promise<Stat> => {
    begin(path, o)
    const loc = locate(path, cwd, true)
    if (loc.kind === "mount") return loc.mount.stat(loc.rel, path, only(o))
    if (loc.kind === "missing") throw new RiteError("ENOENT", path)
    return statOf(loc.node)
  }

  const list = async (path: string, cwd: string, o?: CallOptions): Promise<Entry[]> => {
    begin(path, o)
    const loc = locate(path, cwd, true)
    if (loc.kind === "mount") return loc.mount.list(loc.rel, path, only(o))
    if (loc.kind === "missing") throw new RiteError("ENOENT", path)
    if (loc.node.type !== "dir") throw new RiteError("ENOTDIR", path)
    const types = new Map<string, InodeType>()
    for (const [name, child] of loc.node.children) types.set(name, child.type)
    // Mounts are table entries, not inodes: each shows in its parent as a directory.
    const prefix = loc.path === "/" ? "/" : `${loc.path}/`
    for (const at of mounts.keys()) {
      if (at.startsWith(prefix) && !at.includes("/", prefix.length)) types.set(at.slice(prefix.length), "dir")
    }
    return [...types]
      .map(([name, type]) => ({ name, type }))
      .sort((a, b) => compareCodePoints(a.name, b.name))
  }

  const read = async (path: string, cwd: string, o?: CallOptions): Promise<string> => {
    begin(path, o)
    const loc = locate(path, cwd, true)
    if (loc.kind === "mount") return loc.mount.read(loc.rel, path, only(o))
    if (loc.kind === "missing") throw new RiteError("ENOENT", path)
    const { node } = loc
    switch (node.type) {
      case "dir":
        throw new RiteError("EISDIR", path)
      case "file":
        return typeof node.content === "string" ? node.content : await produce(node.content, path)
      case "dev":
        return node.read?.() ?? ""
      default:
        // cmd and action inodes hold no data to read.
        throw new RiteError("EINVAL", path)
    }
  }

  const write = async (path: string, cwd: string, data: string, o: WriteOptions): Promise<void> => {
    begin(path, o)
    const loc = locate(path, cwd, true)
    if (loc.kind === "mount") {
      await loc.mount.write(loc.rel, path, data, o)
      return
    }
    if (loc.kind === "missing") {
      const file = made(newFile(ownerIn(loc.parent), now()), true)
      store(file, data, path)
      attach(loc.parent, loc.name, file)
      changed(loc.path)
      return
    }
    const { node } = loc
    switch (node.type) {
      case "dir":
        throw new RiteError("EISDIR", path)
      case "file": {
        let prior = ""
        if (o.mode === "append") prior = typeof node.content === "string" ? node.content : await produce(node.content, path)
        store(node, prior + data, path)
        node.own = true
        changed(loc.path)
        return
      }
      case "dev":
        node.write?.(data)
        return
      default:
        throw new RiteError("EINVAL", path)
    }
  }

  const mkdir = async (path: string, cwd: string, o?: CallOptions & { parents?: boolean }): Promise<void> => {
    begin(path, o)
    if (o?.parents) {
      const hit = makeDirs(splitPath(path, cwd), path, "EEXIST", true)
      if (hit) await hit.mount.mkdir(hit.rel, path, only(o), true)
      return
    }
    const loc = locate(path, cwd, false)
    if (loc.kind === "mount") {
      await loc.mount.mkdir(loc.rel, path, only(o), false)
      return
    }
    if (loc.kind === "node") throw new RiteError("EEXIST", path)
    attach(loc.parent, loc.name, made(newDir(ownerIn(loc.parent), now()), true))
    changed(loc.path)
  }

  const remove = async (path: string, cwd: string, o?: CallOptions & { recursive?: boolean }): Promise<void> => {
    begin(path, o)
    const loc = locate(path, cwd, false)
    if (loc.kind === "mount") {
      await loc.mount.remove(loc.rel, path, only(o), o?.recursive === true)
      return
    }
    if (loc.kind === "missing") throw new RiteError("ENOENT", path)
    if (!loc.parent) throw new RiteError("EPERM", path, "cannot remove /")
    if (loc.node.type === "dir") {
      if (hasMountUnder(loc.path)) throw new RiteError("EPERM", path, "holds a mount point")
      if (loc.node.children.size > 0 && !o?.recursive) throw new RiteError("ENOTEMPTY", path)
    }
    release(loc.node)
    loc.parent.children.delete(loc.name)
    loc.parent.mtime = now()
    changed(loc.path)
  }

  const activate = (path: string, cwd: string, via: ActionVia): Promise<ActionResult | null> =>
    new Promise((resolve) => {
      let loc: Located
      try {
        loc = locate(path, cwd, true)
      } catch (e) {
        // Not an action as far as this call can tell; the caller's own stat or read reports the error.
        if (!(e instanceof RiteError)) throw e
        resolve(null)
        return
      }
      if (loc.kind !== "node" || loc.node.type !== "action") resolve(null)
      else resolve(runAction(loc.node.action, loc.path, via, open))
    })

  const peek = (path: string, cwd: string): Inode | undefined => {
    try {
      const loc = locate(path, cwd, true)
      if (loc.kind === "mount") return loc.mount.peek(loc.rel)
      return loc.kind === "node" ? inodeOf(loc.node) : undefined
    } catch {
      return undefined
    }
  }

  const put = (path: string, spec: InodeSpec): void => {
    if (spec.type === "action") checkAction(spec.action, path)
    const parts = splitPath(path, "/")
    if (makeDirs(parts.slice(0, -1), path, "ENOTDIR")) throw new RiteError("ENOTSUP", path, "is inside a mount")
    const loc = locate(joinPath(parts), "/", false)
    if (loc.kind === "mount") throw new RiteError("ENOTSUP", path, "is inside a mount")
    if (loc.kind === "node" && loc.node.type === "dir") {
      if (spec.type === "dir") {
        // A directory over a directory keeps its entries.
        loc.node.mode = (spec.mode ?? loc.node.mode) & 0o777
        loc.node.uid = spec.uid ?? loc.node.uid
        return
      }
      if (!loc.parent) throw new RiteError("EINVAL", path, "/ is a directory")
      if (hasMountUnder(loc.path)) throw new RiteError("EPERM", path, "holds a mount point")
    }
    // The root is a directory, so a located node here has a parent.
    if (!loc.parent) return
    if (loc.kind === "node") release(loc.node)
    attach(loc.parent, loc.name, fromSpec(spec, ownerIn(loc.parent), now()))
  }

  const mount = (path: string, provider: MountProvider): void => {
    const parts = splitPath(path, "/")
    if (makeDirs(parts.slice(0, -1), path, "ENOTDIR")) throw new RiteError("ENOTSUP", path, "mounts do not nest")
    const key = mountKey(parts, path)
    if (mounts.has(key)) throw new RiteError("EEXIST", path, "already mounted")
    if (hasMountUnder(key)) throw new RiteError("ENOTSUP", path, "mounts do not nest")
    mounts.set(key, new Mount(key, provider, now))
  }

  const unmount = (path: string): void => {
    const key = mountKey(splitPath(path, "/"), path)
    const mounted = mounts.get(key)
    if (!mounted) throw new RiteError("EINVAL", path, "not mounted")
    mounted.dispose()
    mounts.delete(key)
  }

  const access = async (path: string, cwd: string, uid: number, want: "r" | "w" | "x"): Promise<boolean> => {
    begin(path, undefined)
    try {
      const loc = locate(path, cwd, true, uid)
      if (loc.kind === "mount") return await loc.mount.access(loc.rel, path, uid, want)
      if (loc.kind === "missing") throw new RiteError("ENOENT", path)
      return permits(loc.node.mode, loc.node.uid, uid, want)
    } catch (e) {
      if (e instanceof RiteError && e.errno === "EACCES") return false
      throw e
    }
  }

  /** The local inodes from `home` down, mount points and what is under them left out. */
  const localTree = (home: string): Array<{ path: string; node: Node; parent: DirNode; name: string }> => {
    const parts = splitPath(home, "/")
    let dir: Node = root
    let parent: DirNode = root
    for (const [i, name] of parts.entries()) {
      if (mounts.has(joinPath(parts.slice(0, i + 1))) || dir.type !== "dir") return []
      const child = dir.children.get(name)
      if (!child) return []
      parent = dir
      dir = child
    }
    const name = parts.at(-1)
    if (name === undefined) return []
    const out: Array<{ path: string; node: Node; parent: DirNode; name: string }> = []
    const visit = (path: string, node: Node, parent: DirNode, name: string): void => {
      if (mounts.has(path)) return
      out.push({ path, node, parent, name })
      if (node.type !== "dir") return
      for (const child of [...node.children.keys()].sort(compareCodePoints)) {
        const n = node.children.get(child)
        if (n) visit(`${path}/${child}`, n, node, child)
      }
    }
    visit(joinPath(parts), dir, parent, name)
    return out
  }

  const snapshotHome = (home: string): SavedEntry[] => localTree(home).map(({ path, node }): SavedEntry => {
    if (node.own) {
      const meta = { mode: node.mode, uid: node.uid, mtime: node.mtime }
      if (node.type === "dir") return { path, type: "dir", ...meta }
      if (node.type === "link") return { path, type: "link", target: node.target, ...meta }
      if (node.type === "file" && typeof node.content === "string") return { path, type: "file", content: node.content, ...meta }
    }
    return { path, type: "keep" }
  })

  const underMount = (parts: readonly string[]): boolean => {
    for (let i = 1; i <= parts.length; i++) if (mounts.has(joinPath(parts.slice(0, i)))) return true
    return false
  }

  const restoreHome = (home: string, saved: SavedHome): Restored => {
    home = normalize(home, "/")
    const inHome = (path: string): boolean => path === home || path.startsWith(`${home}/`)
    const host = localTree(home)
    const base = [...new Set([...saved.base.filter(inHome), ...host.map((h) => h.path)])].sort(compareCodePoints)
    const keep = new Set(saved.entries.filter((e) => e.type === "keep").map((e) => e.path))
    const known = new Set(saved.base)
    const held = new Set<string>()
    // Deepest first, so a directory is dropped only once nothing it holds is kept.
    for (const h of [...host].reverse()) {
      if (keep.has(h.path) || !known.has(h.path)) continue
      if (h.node.type === "dir" && (h.node.children.size > 0 || hasMountUnder(h.path))) {
        held.add(h.path)
        continue
      }
      release(h.node)
      h.parent.children.delete(h.name)
    }

    const pending: SavedEntry[] = []
    let skipped = 0
    const stamps: Array<[Node, number]> = []
    // Only home, in canonical form: a key reused for another user, or a damaged
    // record, must not write outside this one's.
    const entries = saved.entries
      .filter((e): e is Exclude<SavedEntry, { type: "keep" }> => e.type !== "keep")
      .filter((e) => normalize(e.path, "/") === e.path && inHome(e.path))
      .sort((a, b) => compareCodePoints(a.path, b.path))
    for (const e of entries) {
      const parts = splitPath(e.path, "/")
      const name = parts.at(-1)
      if (name === undefined) continue
      if (underMount(parts)) {
        pending.push(e)
        continue
      }
      let dir = root
      for (const part of parts.slice(0, -1)) {
        let child = dir.children.get(part)
        if (child?.type !== "dir") {
          if (child) release(child)
          child = made(newDir(ownerIn(dir), now()), true)
          dir.children.set(part, child)
        }
        dir = child
      }
      const existing = dir.children.get(name)
      if (existing?.type === "dir" && e.type === "dir") {
        existing.mode = e.mode & 0o777
        existing.uid = e.uid
        existing.own = true
        stamps.push([existing, e.mtime])
        continue
      }
      if (existing?.type === "dir" && hasMountUnder(e.path)) {
        pending.push(e)
        continue
      }
      let node: Node
      if (e.type === "dir") node = newDir(e.uid, e.mtime, e.mode & 0o777)
      else if (e.type === "link") node = { type: "link", mode: 0o777, uid: e.uid, mtime: e.mtime, target: e.target }
      else {
        const size = byteLength(e.content)
        const freed = existing ? charged(existing) : 0
        if (size > maxFileBytes || used - freed + size > maxTotalBytes) {
          skipped++
          pending.push(e)
          continue
        }
        node = { type: "file", mode: e.mode & 0o777, uid: e.uid, mtime: e.mtime, content: e.content, size, charged: size }
        used += size
      }
      if (existing) release(existing)
      node.own = true
      dir.children.set(name, node)
      stamps.push([node, e.mtime])
    }
    // Last, so creating children does not restamp their directories.
    for (const [node, mtime] of stamps) node.mtime = mtime
    return { base, host: host.map((h) => h.path), held: [...held], pending, skipped }
  }

  return {
    stat, list, read, write, mkdir, remove, activate, peek, put, mount, unmount, access,
    resolve: normalize, snapshotHome, restoreHome,
  }
}

/** Runs a host content function. Whatever it throws leaves as a RiteError. */
async function produce(content: () => string | Promise<string>, path: string): Promise<string> {
  try {
    return await content()
  } catch (e) {
    if (e instanceof RiteError) throw e
    throw new RiteError("EIO", path, e instanceof Error ? e.message : undefined)
  }
}
