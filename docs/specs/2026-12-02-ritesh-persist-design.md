# ritesh persist: a home that survives reloads

## Goal

Files a user creates, edits, or removes in their home are there after a reload or a later visit, whatever wrote them: shell redirects, `tee`, `touch`, `mkdir`, `rm`, or a host command such as an editor. Today the vfs is memory only (design spec, Filesystem).

## Constraints

- Opt-in. Without `persist`, behavior is unchanged: memory only, per page load.
- The host's files stay the base. A host file the user never changed follows the host, so a site update reaches returning users. A host file the user changed or removed stays changed or removed. A host file added after the user's last save appears.
- Reads and writes stay synchronous against the in-memory tree; storage is behind it.
- The caps (1 MiB per file, 8 MiB total) apply to restored files.
- The user's home only. Mounts are untouched: a mount's files belong to its provider.
- Chromium, Firefox, and WebKit.

## Design

```mermaid
flowchart LR
  cmd[commands, host] -->|write mkdir remove| vfs
  vfs -->|changed| saver
  saver -->|snapshot of home| idb[(IndexedDB)]
  idb -->|restore before ready| vfs
```

### Host option

```ts
createRite({ user: "guest", persist: { key: "jarrod.md:guest" } })
```

`persist?: { key: string }`. One saved home per key. The host picks the key; per user is the usual choice.

### What is saved

One record per key: a snapshot of the home subtree, written whole.

```ts
interface Saved {
  version: 1
  /** Every host path under home seen at any startup so far, home itself included. Never a path only the user made. */
  base: string[]
  entries: Array<
    | { path: string; type: "file"; content: string; mode: number; uid: number; mtime: number }
    | { path: string; type: "dir"; mode: number; uid: number; mtime: number }
    | { path: string; type: "link"; target: string; mode: number; uid: number; mtime: number }
    | { path: string; type: "keep" }
  >
}
```

The vfs marks a node `own` when `write` or `mkdir` creates or changes it; `put` leaves it unmarked. At snapshot time each local node under home becomes:

- `own` file, dir, or link: its full record.
- Anything else (a host file never written, including lazy function content, and host `cmd`, `action`, `dev` nodes): `keep`, path only.

Paths are absolute and include home itself. A path in `base` but absent from `entries` was removed by the user; `base` only grows, so a removal holds even if the host withdraws the file for a while and ships it again. Mount points under home are skipped; the walk does not enter them.

A snapshot is the exact state, so removal and recreation need no markers: `rm -r ~/d; mkdir ~/d` saves an empty `~/d` (own) and nothing under it.

### Restore

In `createRiteOn`, after the default tree, `files`, `inodes`, `mounts`, the remote mount, and command registration, and before `ready` resolves. The motd, `kernel.init()` (and so `.riterc`), and queued `exec` calls all wait on `ready`. If the rite is disposed while storage loads, restore stops and the loop checks disposal before `kernel.init()`.

The vfs gets an internal `restoreHome(home, saved)`. Entries outside home, or not in canonical form, are ignored.

1. For each local host node under home, home included (mount points and their contents excluded): keep it when its path is a `keep` entry, or when the path is not in `saved.base` (added by the host since). Otherwise drop it, unless it is a directory that still holds a mount point or a kept host node. Such a directory is `held`: it stays this session, but the next save leaves it out, so it stays removed once nothing needs it.
2. Apply `own` entries in path order, so parents come first: create the exact node at the exact path, links not followed, with the saved mode, uid, and mtime, marked `own`. A missing parent is created as an `own` directory; a host non-directory in the way is replaced. An entry on or under a mount point is not applied but is carried into every later snapshot until it can be.
3. File content is charged against the caps. A file that would pass a cap is skipped, carried into later saves like a blocked entry, and one notice says how many.

Each later save is the current snapshot plus what this session could not show: blocked and skipped entries, and `keep` entries for host files the host left out this time, as long as their directory is still the host's.

`own` directories hold the host nodes kept under them. The new `base` is `saved.base` plus the host paths present at startup.

### Saving

`VfsOptions.onChange(path)` fires with the real path of each local inode a `write`, `mkdir`, or `remove` made, changed, or removed, including the directories a `mkdir -p` made before it failed. rite starts a save only for paths under home. The saver takes a snapshot on the next task and writes it in one IndexedDB transaction. A save in flight is followed by at most one more; changes during it coalesce. On `pagehide` with a pending change it starts a save at once.

Durability: a change is saved once its transaction commits, normally within a few milliseconds. A reload in that window can lose the last change. `Rite.saved(): Promise<void>` resolves when every change so far is committed, and rejects when the last save failed, for hosts and tests that need to know. A snapshot equal to the stored one is not written.

A failed save (quota, blocked storage) prints one notice and keeps retrying on later changes.

### Storage

`idb-keyval` (pinned): one database `rite`, one store, key to `Saved`. If IndexedDB is unavailable, rite prints one notice and runs memory only. A record with an unknown `version` is ignored, not overwritten, until a change is saved.

### Tabs

Two tabs on one key: each saves its whole home, so the last save wins whole. Homes never mix, but one tab's changes can overwrite the other's. Cross-tab sync is out of scope.

### Not in scope

- Paths outside home (`/tmp`, `/etc`).
- Cross-tab sync, a reset command (`Rite.forget()` later), moving jarrod.md's localStorage saves (done when that site adopts the release).

## Phases

1. Spec and design-doc update (Filesystem section).
2. vfs `own` mark, `onChange`, snapshot, `restoreHome`; the saver and IndexedDB store; `persist` and `Rite.saved()`. Unit tests with a memory store.
3. Playwright e2e on three browsers: edit, reload, see it; `rm` a host file, reload, still gone; host adds a file, it appears.
4. Docs (README, AGENTS.md), changeset, release riteshjs 0.5.0.

## Decisions

- Snapshot of home over a per-path journal. A journal needs whiteouts that survive recreation, projection of ancestor removals, and cross-tab ordering rules; a snapshot is the exact state and replaces all three. Its cost is rewriting the home (at most 8 MiB, usually a few KB) per change, once per task.
- Snapshot over a `MountProvider` at home: a mount hides the host's home files unless copied in, cannot hold a nested mount, and adds a 30 s cache.
- IndexedDB over localStorage: the 8 MiB cap exceeds localStorage's usual 5 MB.
- Home only. Other roots bring command registration, the default tree, and mount scaffolding into the contract.
