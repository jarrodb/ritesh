import type { Clock, SocketFactory } from "./wire.js"

/** A source of tokens that refreshes them itself, such as riteshjs/signin. */
export interface RemoteAuth {
  /** A current token. */
  token: () => string | Promise<string>
  /** Hears each new token, and undefined on sign-out. Returns the unsubscribe. */
  subscribe: (listener: (state: { token: string, expires: number } | undefined) => void) => () => void
}

export interface RemoteOptions {
  /** The server's WebSocket URL (wss://...). */
  url: string
  /** Where the remote filesystem is mounted. Absolute. */
  at: string
  /** Where remote commands land. Defaults to `<at>/bin`. */
  bin?: string
  /** Names of the variables sent with proc.start. Default: none. */
  env?: string[]
  /** Called on every connection attempt. Ignored when auth is given. */
  token?: () => string | Promise<string>
  /**
   * Tokens that change while connected: a new one is sent with rite.auth to a
   * server that offers it, and sign-out disconnects.
   */
  auth?: RemoteAuth
  /** "lazy" (default) connects on first use and disconnects when idle. "eager" connects at once and stays. */
  connect?: "lazy" | "eager"
  /** Command names known before the first connection. */
  commands?: string[]
  /** Ask the server for its tool commands' JSON Schemas (capability `tool.schema`). Default: false. */
  toolSchemas?: boolean
  /**
   * Let a remote command whose stdout is the terminal draw full screen
   * (capability `term.screen`): once it switches to the alternate screen it
   * may move the cursor and erase there, and its stdin becomes the raw keys,
   * as a local game's does. OSC, DCS, and terminal queries stay filtered, and
   * the terminal is restored when it leaves the screen or ends. Default: false.
   */
  screen?: boolean
  /** Opens the socket. Defaults to globalThis.WebSocket. */
  socket?: SocketFactory
  /** Time and timers. Defaults to Date.now and the global timers. */
  clock?: Clock
  /** Jitter source in [0, 1). Defaults to Math.random. */
  random?: () => number
}
