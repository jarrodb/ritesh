/**
 * A sleep that a key or message can cut short. A poke that lands while nobody
 * is sleeping is kept, so the next nap returns at once instead of missing it.
 */
export function waker(): { nap: (ms: number) => Promise<void>; poke: () => void } {
  let wake: (() => void) | undefined
  let pending = false
  return {
    nap: (ms) => new Promise<void>((resolve) => {
      if (pending) {
        pending = false
        resolve()
        return
      }
      const t = setTimeout(() => { wake = undefined; resolve() }, ms)
      wake = () => { clearTimeout(t); wake = undefined; resolve() }
    }),
    poke: () => {
      if (wake) wake()
      else pending = true
    },
  }
}
