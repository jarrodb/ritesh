import { FitAddon } from "@xterm/addon-fit"
import { Unicode11Addon } from "@xterm/addon-unicode11"
import { WebLinksAddon } from "@xterm/addon-web-links"
import { Terminal } from "@xterm/xterm"
import type { Gesture, Term, Theme } from "../contracts.js"
import { createTerm } from "./term.js"

export interface BrowserTermOptions {
  theme?: Theme
  font?: { family?: string; size?: number }
  screenReaderMode?: boolean
  /** OSC 52 writes from a terminal in the terminal reach the clipboard; reads are never answered. */
  clipboard?: boolean
}

function safeOpen(uri: string): void {
  let url: URL
  try {
    url = new URL(uri)
  } catch {
    return
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return
  window.open(url.href, "_blank", "noopener,noreferrer")
}

/** The browser Term: xterm 6 with fit, unicode11, and web links limited to http and https. */
export function createBrowserTerm(element: HTMLElement, options: BrowserTermOptions = {}): Term {
  const xterm = new Terminal({
    allowProposedApi: true,
    macOptionIsMeta: true,
    screenReaderMode: options.screenReaderMode ?? false,
    convertEol: false,
    cursorBlink: true,
    ...(options.font?.family ? { fontFamily: options.font.family } : {}),
    ...(options.font?.size ? { fontSize: options.font.size } : {}),
    linkHandler: { activate: (_event, uri) => { safeOpen(uri) } },
  })
  const fit = new FitAddon()
  xterm.loadAddon(fit)
  xterm.loadAddon(new WebLinksAddon((_event, uri) => { safeOpen(uri) }))
  // Esc then Tab moves focus out of the terminal, so keyboard users are
  // never trapped. Any other key after Esc goes to the shell as usual.
  let escaped = false
  xterm.attachCustomKeyEventHandler((e) => {
    if (e.type !== "keydown") return true
    if (escaped && e.key === "Tab" && !e.ctrlKey && !e.altKey && !e.metaKey) {
      // Not handled by xterm: the browser's own Tab moves focus onward.
      escaped = false
      return false
    }
    escaped = e.key === "Escape"
    return true
  })
  xterm.open(element)
  fit.fit()
  // Missing outside a secure context; a throw inside xterm's parser would stop it.
  const clipboard = options.clipboard && "clipboard" in navigator
    ? (text: string) => { navigator.clipboard.writeText(text).catch(() => undefined) }
    : undefined
  const term = createTerm(xterm, new Unicode11Addon(), { fit: () => { fit.fit() }, ...(clipboard ? { clipboard } : {}) })
  if (options.theme) term.setTheme(options.theme)
  return Object.assign(term, {
    onGesture: (listener: (g: Gesture) => void) => gestures(element, listener),
  })
}

/** Shorter than this, in CSS pixels, a touch is a tap. */
const SWIPE = 24

export function gestureOf(dx: number, dy: number): Gesture {
  if (Math.max(Math.abs(dx), Math.abs(dy)) < SWIPE) return "tap"
  if (Math.abs(dx) > Math.abs(dy)) return dx > 0 ? "right" : "left"
  return dy > 0 ? "down" : "up"
}

function gestures(el: HTMLElement, listener: (g: Gesture) => void): () => void {
  let start: { x: number; y: number } | undefined
  const down = (e: TouchEvent): void => {
    const t = e.touches[0]
    if (t) start = { x: t.clientX, y: t.clientY }
  }
  // The page does not scroll under a game.
  const move = (e: TouchEvent): void => { e.preventDefault() }
  const up = (e: TouchEvent): void => {
    const t = e.changedTouches[0]
    if (!start || !t) return
    const g = gestureOf(t.clientX - start.x, t.clientY - start.y)
    start = undefined
    listener(g)
  }
  el.addEventListener("touchstart", down, { passive: true })
  el.addEventListener("touchmove", move, { passive: false })
  el.addEventListener("touchend", up)
  return () => {
    el.removeEventListener("touchstart", down)
    el.removeEventListener("touchmove", move)
    el.removeEventListener("touchend", up)
  }
}
