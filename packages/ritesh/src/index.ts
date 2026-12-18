import type { HostOptions, Rite } from "./contracts.js"
import { createRiteOn } from "./rite.js"
import { createBrowserTerm } from "./term/xterm.js"

export * from "./contracts.js"
export { defineCommand, defineEgg } from "./define.js"
export { keyName, splitKeys } from "./keys.js"
export { renderPrompt, VERSION } from "./rite.js"
export * as themes from "./themes.js"

/** Embed rite in a page. */
export function createRite(options: HostOptions): Rite {
  const term = createBrowserTerm(options.element, {
    ...(options.theme ? { theme: options.theme } : {}),
    ...(options.font ? { font: options.font } : {}),
    ...(options.screenReaderMode !== undefined ? { screenReaderMode: options.screenReaderMode } : {}),
    ...(options.clipboard ? { clipboard: true } : {}),
  })
  return createRiteOn(term, options)
}
