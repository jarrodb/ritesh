// Neovim's ext_linegrid UI events to ANSI for the terminal. Keeps grid 1 in
// memory and repaints only the rows that changed since the last flush.

const ESC = "\x1b["

interface Hl {
  foreground?: number
  background?: number
  reverse?: boolean
  bold?: boolean
  italic?: boolean
  underline?: boolean
  undercurl?: boolean
  strikethrough?: boolean
}

interface ModeInfo {
  cursor_shape?: "block" | "horizontal" | "vertical"
}

const rgb = (n: number) => `${(n >> 16) & 255};${(n >> 8) & 255};${n & 255}`

export class Screen {
  private cols: number
  private rows: number
  private text: string[][]
  private hl: number[][]
  private dirty = new Set<number>()
  private hls = new Map<number, Hl>()
  private sgrCache = new Map<number, string>()
  private fg = 0xf8f8f2
  private bg = 0x282a36
  private cursor = { row: 0, col: 0 }
  private modes: ModeInfo[] = []
  private mode = 0

  constructor(cols: number, rows: number) {
    this.cols = cols
    this.rows = rows
    this.text = []
    this.hl = []
    this.resize(cols, rows)
  }

  /** Applies one `redraw` notification. Returns ANSI to write when it held a flush. */
  redraw(events: unknown[]): string | undefined {
    let out: string | undefined
    for (const ev of events) {
      if (!Array.isArray(ev)) continue
      const [name, ...calls] = ev as [string, ...unknown[][]]
      for (const args of calls) {
        switch (name) {
          case "grid_resize": this.resize(args[1] as number, args[2] as number); break
          case "grid_clear": this.clear(); break
          case "grid_line": this.line(args[1] as number, args[2] as number, args[3] as unknown[][]); break
          case "grid_scroll": this.scroll(args[1] as number, args[2] as number, args[3] as number, args[4] as number, args[5] as number); break
          case "grid_cursor_goto": this.cursor = { row: args[1] as number, col: args[2] as number }; break
          case "hl_attr_define": this.hls.set(args[0] as number, args[1] as Hl); this.sgrCache.clear(); break
          case "default_colors_set":
            this.fg = (args[0] as number) < 0 ? this.fg : (args[0] as number)
            this.bg = (args[1] as number) < 0 ? this.bg : (args[1] as number)
            this.sgrCache.clear()
            this.all()
            break
          case "mode_info_set": this.modes = args[1] as ModeInfo[]; break
          case "mode_change": this.mode = args[1] as number; break
          case "flush": out = (out ?? "") + this.paint(); break
        }
      }
    }
    return out
  }

  /** Marks every row for repaint, e.g. after the terminal was cleared. */
  all(): void {
    for (let r = 0; r < this.rows; r++) this.dirty.add(r)
  }

  private resize(cols: number, rows: number): void {
    this.cols = cols
    this.rows = rows
    this.text = Array.from({ length: rows }, () => Array<string>(cols).fill(" "))
    this.hl = Array.from({ length: rows }, () => Array<number>(cols).fill(0))
    this.all()
  }

  private clear(): void {
    for (const row of this.text) row.fill(" ")
    for (const row of this.hl) row.fill(0)
    this.all()
  }

  private line(row: number, col: number, cells: unknown[][]): void {
    const t = this.text[row]
    const h = this.hl[row]
    if (!t || !h) return
    let c = col
    let id = 0
    for (const cell of cells) {
      const ch = cell[0] as string
      if (cell.length > 1) id = cell[1] as number
      const n = cell.length > 2 ? (cell[2] as number) : 1
      for (let i = 0; i < n && c < this.cols; i++, c++) {
        t[c] = ch
        h[c] = id
      }
    }
    this.dirty.add(row)
  }

  private scroll(top: number, bot: number, left: number, right: number, n: number): void {
    const move = (to: number, from: number) => {
      const tt = this.text[to]
      const tf = this.text[from]
      const ht = this.hl[to]
      const hf = this.hl[from]
      if (!tt || !tf || !ht || !hf) return
      for (let c = left; c < right; c++) {
        tt[c] = tf[c] ?? " "
        ht[c] = hf[c] ?? 0
      }
    }
    if (n > 0) for (let r = top; r < bot - n; r++) move(r, r + n)
    else for (let r = bot - 1; r >= top - n; r--) move(r, r + n)
    for (let r = top; r < bot; r++) this.dirty.add(r)
  }

  private sgr(id: number): string {
    const hit = this.sgrCache.get(id)
    if (hit !== undefined) return hit
    const a = this.hls.get(id) ?? {}
    let fg = a.foreground ?? this.fg
    let bg = a.background ?? this.bg
    if (a.reverse) [fg, bg] = [bg, fg]
    let s = `${ESC}0`
    if (a.bold) s += ";1"
    if (a.italic) s += ";3"
    if (a.underline || a.undercurl) s += ";4"
    if (a.strikethrough) s += ";9"
    s += `;38;2;${rgb(fg)};48;2;${rgb(bg)}m`
    this.sgrCache.set(id, s)
    return s
  }

  private paint(): string {
    let out = `${ESC}?25l`
    for (const r of [...this.dirty].sort((a, b) => a - b)) {
      const t = this.text[r]
      const h = this.hl[r]
      if (!t || !h) continue
      out += `${ESC}${r + 1};1H`
      let cur = -1
      for (let c = 0; c < this.cols; c++) {
        const ch = t[c] ?? " "
        // The cell after a double-width character arrives empty.
        if (ch === "") continue
        const id = h[c] ?? 0
        if (id !== cur) {
          out += this.sgr(id)
          cur = id
        }
        out += ch
      }
    }
    this.dirty.clear()
    const shape = this.modes[this.mode]?.cursor_shape
    const style = shape === "vertical" ? 6 : shape === "horizontal" ? 4 : 2
    return `${out}${ESC}0m${ESC}${this.cursor.row + 1};${this.cursor.col + 1}H${ESC}${style} q${ESC}?25h`
  }
}
