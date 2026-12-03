// Shared memory needs a cross-origin isolated page. A host that cannot send
// COOP/COEP (GitHub Pages) serves assets/isolate.js and uses this: the first
// nvim registers the worker and reloads once, and the host replays the command.

export interface Resume {
  argv: string[]
  cwd: string
}

export interface Isolation {
  /**
   * Waits for `saved`, registers the worker, keeps argv and cwd for the page
   * after the reload, and reloads. Settles only when it cannot, with false.
   */
  ensure(argv: readonly string[], cwd: string): Promise<boolean>
  /** The command to run again after the reload, once; undefined otherwise. Call it after `rite.ready`. */
  resume(): Resume | undefined
}

export interface IsolationOptions {
  /** URL of assets/isolate.js, at a path whose scope covers the page; `?skip=/path` leaves paths alone. */
  url: string
  /** Normally `() => rite.saved()`, so the home is stored before the page goes away. */
  saved?: () => Promise<void>
  /** sessionStorage key prefix; one per site. */
  key?: string
}

function session(): Storage | undefined {
  try {
    return globalThis.sessionStorage
  } catch {
    return undefined
  }
}

export function isolation(o: IsolationOptions): Isolation {
  const resumeKey = `${o.key ?? "riteshjs-nvim"}:resume`
  const triedKey = `${o.key ?? "riteshjs-nvim"}:isolate-tried`
  return {
    ensure: async (argv, cwd) => {
      const s = session()
      // Once per tab: a hard reload skips the service worker, and some browsers refuse it.
      if (!("serviceWorker" in navigator) || !s || s.getItem(triedKey)) return false
      s.setItem(triedKey, "1")
      s.setItem(resumeKey, JSON.stringify({ argv, cwd }))
      try {
        await navigator.serviceWorker.register(o.url)
        await navigator.serviceWorker.ready
        // The home must be stored before the page goes away; if it cannot be, stay.
        await o.saved?.()
      } catch {
        s.removeItem(resumeKey)
        return false
      }
      location.reload()
      return new Promise<boolean>(() => undefined)
    },
    resume: () => {
      const s = session()
      try {
        const raw = s?.getItem(resumeKey)
        s?.removeItem(resumeKey)
        if (!raw || !globalThis.crossOriginIsolated) return undefined
        const v = JSON.parse(raw) as { argv?: unknown; cwd?: unknown }
        const { argv, cwd } = v
        if (!Array.isArray(argv) || !argv.every((a): a is string => typeof a === "string") || typeof cwd !== "string") return undefined
        return { argv, cwd }
      } catch {
        return undefined
      }
    },
  }
}

/** A word for a rite command line: quoted unless plainly safe, and a leading ~ is quoted so it is not expanded again. */
export function quote(s: string): string {
  return /^[\w./+-][\w./~+-]*$/.test(s) ? s : `'${s.replace(/'/g, "'\\''")}'`
}
