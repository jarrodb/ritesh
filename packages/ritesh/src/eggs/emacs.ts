import { EXIT, type Proc } from "../contracts.js"
import { defineEgg } from "../define.js"

const PACKAGES = [
  "use-package", "org-mode", "magit", "helm", "ivy", "projectile", "lsp-mode", "company", "flycheck",
  "doom-themes", "which-key", "treemacs", "elfeed", "mu4e", "emms", "tetris", "doctor", "evil-mode",
]
const TOTAL = 1204
const WIDTH = 30

/** Waits, or resolves early (true) when a key arrives or the command is interrupted. */
type Wait = (ms: number) => Promise<boolean>

function waiter(p: Proc): { wait: Wait; done: () => void } {
  let wake = (): void => undefined
  let woken = false
  const onKey = (): void => { woken = true; wake() }
  const release = p.tty?.keys?.(onKey, { gesture: onKey })
  p.signal.addEventListener("abort", onKey, { once: true })
  const wait: Wait = (ms) => new Promise((resolve) => {
    if (woken) { resolve(true); return }
    const t = setTimeout(() => { resolve(false) }, ms)
    wake = () => { clearTimeout(t); resolve(true) }
  })
  return { wait, done: () => { release?.(); p.signal.removeEventListener("abort", onKey) } }
}

const bar = (n: number): string => {
  const filled = Math.round((n / 100) * WIDTH)
  return `[${"#".repeat(filled)}${"-".repeat(WIDTH - filled)}] ${String(n).padStart(2)}%`
}

/**
 * `emacs`, where there is none: it boots, loads 1,204 packages, stalls at 99%,
 * and gives up. Any key ends it early. `step` is the frame time, for tests.
 */
export function emacsEgg(step = 140) {
  return defineEgg({
    id: "emacs",
    trigger: { missing: "emacs" },
    run: async (p) => {
      const tty = p.tty
      if (!tty?.keys || p.stdio.stdin !== "tty") {
        await p.out("emacs: Eight Megabytes And Constantly Swapping. try vi.\n")
        return EXIT.OK
      }
      const { wait, done } = waiter(p)
      try {
        const raw = (s: string) => tty.raw(s)
        await raw("\x1b[?25l\x1b[1mGNU Emacs 31.0.50\x1b[0m (wasm32-unknown-rite, a browser tab)\r\n")
        await raw("\x1b[2mEight Megabytes And Constantly Swapping\x1b[0m\r\n\r\nLoading ~/.emacs.d/init.el ...\r\n")
        let skipped = false
        for (let i = 0; i < PACKAGES.length && !skipped; i++) {
          const pct = Math.min(99, Math.round(((i + 1) / PACKAGES.length) * 99))
          const n = Math.round((TOTAL * pct) / 99) - (pct === 99 ? 1 : 0)
          await raw(`\r\x1b[2K${bar(pct)}  package ${n.toLocaleString("en-US")} of 1,204: ${PACKAGES[i] ?? ""}`)
          skipped = await wait(step)
        }
        if (!skipped) {
          await raw("\r\n\r\nGarbage collecting... (this is normal)")
          for (let i = 0; i < 6 && !skipped; i++) {
            skipped = await wait(step * 2)
            await raw(".")
          }
        }
        await raw("\r\n\r\n\x1b[?25h")
        await p.out("Your left pinky has filed a complaint.\n")
        await p.out("emacs: a great operating system, lacking only a decent editor. try: vi\n")
        return EXIT.OK
      } finally {
        done()
      }
    },
  })
}

export const emacs = emacsEgg()
