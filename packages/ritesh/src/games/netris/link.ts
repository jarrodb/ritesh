// The wire between two players. Today both ends are in this page (the bot);
// later one end is a WebSocket to the relay. The game only sees Link.

export type Msg =
  | { t: "hello"; seed: number; name: string }
  /** Garbage rows sent to the receiver. */
  | { t: "garbage"; rows: number }
  /** A snapshot of the sender's well for the opponent view: rows top first, H visible rows. */
  | { t: "board"; rows: string[]; lines: number }
  | { t: "topout" }
  | { t: "rematch" }

export interface Link {
  send(msg: Msg): void
  onMessage(cb: (msg: Msg) => void): () => void
  close(): void
}

/** Two connected in-memory ends. Delivery is async, like a socket. */
export function pair(): [Link, Link] {
  const listeners: [Set<(m: Msg) => void>, Set<(m: Msg) => void>] = [new Set(), new Set()]
  let closed = false
  const end = (me: 0 | 1): Link => ({
    send: (msg) => {
      if (closed) return
      const to = listeners[me === 0 ? 1 : 0]
      queueMicrotask(() => { for (const cb of to) cb(msg) })
    },
    onMessage: (cb) => {
      listeners[me].add(cb)
      return () => { listeners[me].delete(cb) }
    },
    close: () => {
      closed = true
      listeners[0].clear()
      listeners[1].clear()
    },
  })
  return [end(0), end(1)]
}
