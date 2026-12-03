import type { CommandDef } from "../../contracts.js"
import { defineCommand } from "../../define.js"
import { gameKeys, type GameOptions, printable, scoresFor } from "../input.js"
import { waker } from "../wait.js"
import { boardRows, startBot } from "./bot.js"
import { cells, fall, ghost, gravity, H, hardDrop, HIDDEN, move, newWell, receive, rotate, W, type Kind, type Lock, type Well } from "./engine.js"
import { pair, type Link, type Msg } from "./link.js"

const ESC = "\x1b["
const bold = (s: string) => `${ESC}1m${s}${ESC}0m`
const dim = (s: string) => `${ESC}90m${s}${ESC}0m`
// Background-colored spaces stay on the cell grid in any font.
const BG = ["", "46", "43", "45", "42", "41", "44", "103", "100"]
const cell = (c: number, width: number) => (c === 0 ? " ".repeat(width) : `${ESC}${BG[c] ?? "100"}m${" ".repeat(width)}${ESC}0m`)
const GHOST = `${ESC}40m  ${ESC}0m`
const wall = (n: number) => `${ESC}100m${" ".repeat(n)}${ESC}0m`

const PACE = { easy: 900, normal: 600, hard: 350 } as const
type Level = keyof typeof PACE

export interface Opponent {
  link: Link
  name: string
  stop: () => void
  /** Local opponents freeze with the player; a remote one ignores this. */
  setPaused: (on: boolean) => void
}

/** Starts the opponent for one game. The bot today; a relay connection later. */
export type Connect = (seed: number) => Opponent

export function botOpponent(level: Level): Connect {
  return (seed) => {
    const [mine, theirs] = pair()
    const bot = startBot(theirs, seed, PACE[level])
    return { link: mine, name: `bot (${level})`, stop: () => { bot.stop(); mine.close() }, setPaused: bot.setPaused }
  }
}

function myRows(w: Well): string[] {
  const g = ghost(w)
  const grid = w.cells.map((r) => r.map((c) => (c === 0 ? " " : String(c))))
  if (!w.over) {
    for (const [x, y] of cells(g)) {
      const row = grid[y]
      if (row?.[x] === " ") row[x] = "g"
    }
    for (const [x, y] of cells(w.piece)) {
      const row = grid[y]
      if (row) row[x] = String(w.piece.kind + 1)
    }
  }
  return grid.slice(HIDDEN, HIDDEN + H).map((r) => r.join(""))
}

function drawRow(row: string, width: number): string {
  let out = ""
  for (const ch of row) out += ch === "g" ? (width === 2 ? GHOST : " ") : cell(ch === " " ? 0 : Number(ch), width)
  return out
}

function nextPiece(kind: Kind): string[] {
  const grid = [Array<number>(4).fill(0), Array<number>(4).fill(0)]
  for (const [x, y] of cells({ kind, rot: 0, x: 0, y: 0 })) {
    const row = grid[y]
    if (row && x < 4) row[x] = kind + 1
  }
  return grid.map((r) => r.map((c) => cell(c, 2)).join(""))
}

export interface View {
  me: Well
  opp: { rows: string[]; lines: number; name: string }
  wins: number
  status: string
}

/** Wide: both wells full size. Narrow: the opponent's well at one column per cell. */
const HELP = "←→ move · ↑ x rotate · z back · ↓ soft · space drop · q quits"
const HELP_SHORT = "↑ rotate · ↓ soft · space drop · q quits"
// Wide: title, wall, H rows, wall, status. Narrow adds the 7 side lines under the wells.
const WIDE = { cols: 2 + HELP.length, rows: H + 4 }
const NARROW = { cols: 2 + HELP_SHORT.length, rows: H + 4 + 7 }

/** The key panel under the stats in the wide layout. `?` hides and shows it. */
export const KEYS: ReadonlyArray<readonly [string, string]> = [
  ["←→ hl", "move"],
  ["↑ x k", "rotate"],
  ["z", "rotate back"],
  ["↓ j", "soft drop"],
  ["space", "hard drop"],
  ["p", "pause"],
  ["q", "quit"],
]
const KEY_COL = 7
const keyLines = [`${dim("keys")}  ${dim("? hides")}`, ...KEYS.map(([k, a]) => `${bold(k.padEnd(KEY_COL))}${dim(a)}`)]
// The side panel starts after both wells: 2 + 22 + 3 + 22 + 3.
const SIDE_X = 52
const KEYS_COLS = SIDE_X + Math.max(13, ...KEYS.map(([, a]) => KEY_COL + a.length))

export interface Layout {
  oppWidth: 1 | 2
  /** The key panel fits beside the wells. */
  keys: boolean
}

/** Wide: both wells full size. Narrow: the opponent's well at one column per cell. */
export function layout(cols: number, rows: number): Layout | undefined {
  if (cols >= WIDE.cols && rows >= WIDE.rows) return { oppWidth: 2, keys: cols >= KEYS_COLS }
  if (cols >= NARROW.cols && rows >= NARROW.rows) return { oppWidth: 1, keys: false }
  return undefined
}

export function frame(v: View, oppWidth: 1 | 2, keys = false): string {
  const mine = myRows(v.me)
  const opp = v.opp.rows.length === H ? v.opp.rows : Array.from({ length: H }, () => "0".repeat(W))
  const next = nextPiece(v.me.next)
  const side = [
    dim("next"), ...next, "",
    `lines ${v.me.lines}`, `sent ${v.me.sent}`,
    v.me.incoming > 0 ? `${ESC}91mincoming ${v.me.incoming}${ESC}0m` : "incoming 0",
    "", `wins ${v.wins}`,
    ...(keys && oppWidth === 2 ? ["", ...keyLines] : []),
  ]
  const ow = W * oppWidth
  const lines = [
    oppWidth === 2 ? `  ${bold("netris")}  you vs ${v.opp.name}  ${dim(`their lines ${v.opp.lines}`)}` : `  ${bold("netris")} vs ${v.opp.name}`,
    `  ${wall(22)}  ${oppWidth === 2 ? " " : ""}${wall(ow + 2)}`,
  ]
  for (let y = 0; y < H; y++) {
    const o = drawRow((opp[y] ?? "").replace(/0/g, " "), oppWidth)
    const s = oppWidth === 2 ? `   ${side[y] ?? ""}` : ""
    lines.push(`  ${wall(1)}${drawRow(mine[y] ?? "", 2)}${wall(1)}  ${oppWidth === 2 ? " " : ""}${wall(1)}${o}${wall(1)}${s}`)
  }
  lines.push(`  ${wall(22)}  ${oppWidth === 2 ? " " : ""}${wall(ow + 2)}`)
  if (oppWidth === 1) lines.push(...side.filter((l) => l !== "").map((l) => `  ${l}`))
  lines.push(`  ${v.status}`)
  return `${ESC}H` + lines.map((l) => `${l}${ESC}K`).join("\r\n") + `${ESC}J`
}

export function netrisCommand(o: GameOptions = {}, connectFor: (level: Level) => Connect = botOpponent): CommandDef {
  return defineCommand({
    name: "netris",
    summary: "falling-block versus: clear lines to bury your opponent",
    usage: "netris [easy|normal|hard]",
    run: async (p) => {
      const tty = p.tty
      if (!tty?.keys || p.stdio.stdin !== "tty") {
        await p.err("netris: needs a terminal\n")
        return 1
      }
      const arg = p.args[0] ?? "normal"
      if (!Object.hasOwn(PACE, arg)) {
        await p.err("netris: usage: netris [easy|normal|hard]\n")
        return 2
      }
      const connect = connectFor(arg as Level)
      if (!layout(tty.cols, tty.rows)) {
        await p.err("netris: terminal too small; make the window bigger\n")
        return 1
      }

      // Flipped by key and link handlers between awaits.
      const st: { quit: boolean; paused: boolean; dirty: boolean; keys: boolean; result: "" | "won" | "lost" } = { quit: false, paused: false, dirty: true, keys: true, result: "" }
      const quitting = () => st.quit
      const scores = scoresFor(p, o)
      let wins = scores.get("netris-wins")
      // Replaced by begin() before the first frame.
      let me: Well = newWell(0)
      let opp: View["opp"] = { rows: [], lines: 0, name: "" }
      let opponent: Opponent | undefined
      let offMsg: (() => void) | undefined
      let deadline = 0
      // Gravity time left when paused, restored on resume so a pause never costs a drop.
      let left = 0

      const send = (m: Msg) => { opponent?.link.send(m) }
      const setPaused = (on: boolean) => {
        if (on === st.paused) return
        if (on) left = Math.max(0, deadline - performance.now())
        else deadline = performance.now() + left
        st.paused = on
        opponent?.setPaused(on)
        st.dirty = true
      }
      const finish = (r: "won" | "lost") => {
        if (st.result) return
        st.result = r
        if (r === "won") {
          wins++
          scores.set("netris-wins", wins)
        }
        st.dirty = true
      }
      const afterLock = (res: Lock) => {
        me = res.well
        if (res.send > 0) send({ t: "garbage", rows: res.send })
        send({ t: "board", rows: boardRows(me), lines: me.lines })
        if (me.over) {
          send({ t: "topout" })
          finish("lost")
        }
        deadline = performance.now() + gravity(me.lines)
      }
      const begin = () => {
        offMsg?.()
        opponent?.stop()
        const seed = Math.floor(Math.random() * 2 ** 32)
        me = newWell(seed)
        st.result = ""
        st.paused = false
        opponent = connect(seed)
        opp = { rows: [], lines: 0, name: printable(opponent.name) }
        offMsg = opponent.link.onMessage((m) => {
          if (m.t === "garbage" && !st.result) me = receive(me, m.rows)
          else if (m.t === "board") opp = { ...opp, rows: m.rows, lines: m.lines }
          else if (m.t === "topout") finish("won")
          st.dirty = true
          poke()
        })
        deadline = performance.now() + gravity(0)
        st.dirty = true
      }

      const { nap, poke } = waker()

      const onAbort = () => { st.quit = true; poke() }
      p.signal.addEventListener("abort", onAbort)
      const off = gameKeys(p, (key) => {
        if (key === "q" || key === "Escape" || key === "C-c") { st.quit = true; poke(); return }
        if (key === "?") { st.keys = !st.keys; st.dirty = true; poke(); return }
        if (st.result) {
          if (key === "r" || key === "Enter") { begin(); poke() }
          return
        }
        if (key === "p") { setPaused(!st.paused); poke(); return }
        if (st.paused) return
        switch (key) {
          case "ArrowLeft": case "h": me = move(me, -1, 0); break
          case "ArrowRight": case "l": me = move(me, 1, 0); break
          case "ArrowUp": case "x": case "k": me = rotate(me, 1); break
          case "z": me = rotate(me, -1); break
          case "ArrowDown": case "j": afterLock(fall(me)); break
          case " ": case "tap": afterLock(hardDrop(me)); break
          default: return
        }
        st.dirty = true
        poke()
      })

      let size = { cols: tty.cols, rows: tty.rows }
      begin()
      await tty.raw(`${ESC}?1049h${ESC}?25l${ESC}2J`)
      try {
        while (!quitting()) {
          const lay = layout(tty.cols, tty.rows)
          // A resize changes the layout: draw again.
          if (tty.cols !== size.cols || tty.rows !== size.rows) {
            size = { cols: tty.cols, rows: tty.rows }
            st.dirty = true
          }
          if (!lay) {
            setPaused(true)
            await tty.raw(`${ESC}H${ESC}2J  ${bold("netris")}: window too small. make it bigger, or q quits.`)
            await nap(250)
            st.dirty = true
            continue
          }
          if (st.dirty) {
            st.dirty = false
            const shows = lay.keys && !st.keys ? " · ? shows keys" : ""
            const status = st.result === "won" ? `${bold("you win")}. ${dim(`r rematch · q quits${shows}`)}`
              : st.result === "lost" ? `${bold("you lose")}. ${dim(`r rematch · q quits${shows}`)}`
              : st.paused ? `${bold("paused")}. ${dim(`p resumes${shows}`)}`
              : lay.keys ? dim(shows.slice(3))
              : dim(lay.oppWidth === 2 ? HELP : HELP_SHORT)
            await tty.raw(frame({ me, opp, wins, status }, lay.oppWidth, lay.keys && st.keys))
          }
          if (st.result || st.paused) {
            // Short, so a resize is seen while paused or between games.
            await nap(250)
            continue
          }
          const wait = deadline - performance.now()
          if (wait > 0) {
            await nap(wait)
            continue
          }
          afterLock(fall(me))
          st.dirty = true
        }
      } finally {
        offMsg?.()
        opponent?.stop()
        off()
        p.signal.removeEventListener("abort", onAbort)
        await tty.raw(`${ESC}?25h${ESC}?1049l`)
      }
      await p.out(`netris: ${me.lines} lines, ${wins} wins\n`)
      return 0
    },
  })
}
