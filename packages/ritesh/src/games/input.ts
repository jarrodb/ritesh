import type { Gesture, Proc } from "../contracts.js"
import { keyName, splitKeys } from "../keys.js"

/** Where best scores live. The default is localStorage, per host and user. */
export interface Scores {
  get(game: string): number
  set(game: string, score: number): void
}

export interface GameOptions {
  scores?: Scores
}

const ARROW: Record<Exclude<Gesture, "tap">, string> = { up: "ArrowUp", down: "ArrowDown", left: "ArrowLeft", right: "ArrowRight" }

/**
 * Keys for a game, one at a time: "ArrowUp", "Enter", "Escape", "C-c", "tap",
 * or a character, lowercased. Swipes arrive as arrows. Returns the release.
 */
export function gameKeys(p: Proc, onKey: (key: string) => void): () => void {
  const tty = p.tty
  if (!tty?.keys) throw new Error("needs a terminal it can read keys from")
  return tty.keys((data) => {
    for (const k of splitKeys(data)) {
      const name = keyName(k)
      onKey(name.length === 1 ? name.toLowerCase() : name)
    }
  }, { gesture: (g) => { onKey(g === "tap" ? "tap" : ARROW[g]) } })
}

function storage(): Pick<Storage, "getItem" | "setItem"> | undefined {
  try {
    return globalThis.localStorage
  } catch {
    return undefined
  }
}

/** Text from outside (a remote opponent's name) with control characters removed, so it cannot steer the terminal. */
export function printable(s: string): string {
  // eslint-disable-next-line no-control-regex -- removing control characters is the point
  return s.replace(/[\x00-\x1f\x7f-\x9f]/g, "")
}

/** The host's scores, or localStorage under rite:<host>:<user>:best:<game>. A failing store never stops a game. */
export function scoresFor(p: Proc, o: GameOptions): Scores {
  const host = o.scores
  if (host) {
    return {
      get: (game) => {
        try {
          return host.get(game)
        } catch {
          return 0
        }
      },
      set: (game, score) => {
        try {
          host.set(game, score)
        } catch {
          // not remembered
        }
      },
    }
  }
  const prefix = `rite:${p.env.HOSTNAME ?? "rite"}:${p.env.USER ?? "guest"}:best:`
  return {
    get: (game) => {
      try {
        const n = Number(storage()?.getItem(prefix + game))
        return Number.isSafeInteger(n) && n > 0 ? n : 0
      } catch {
        return 0
      }
    },
    set: (game, score) => {
      try {
        storage()?.setItem(prefix + game, String(score))
      } catch {
        // not remembered
      }
    },
  }
}
