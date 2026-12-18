# ritesh terminal passthrough

## Goal

A terminal in the terminal (ssh, hop) runs what a person runs in a desktop terminal: tmux, herdr, neovim, htop, Claude Code. Today the `"terminal"` output policy passes a listed set of sequences and drops the rest, terminal replies never reach the remote program, and a reattach redraw leaves the scroll region and cursor shape behind. Programs lose characters (`CSI b`), misplace text (`CSI I`, `CSI Z`), wait on queries nobody answers, flicker without synchronized output, and scroll the whole screen after a reattach.

## Constraints

- Only the `"terminal"` policy changes. `"plain"`, `"sgr"`, and `"screen"` keep their allow lists: local commands and remote commands that are not terminals stay as they are.
- Remote output still cannot read the clipboard, change the window, or reach the page.
- The terminal stays xterm.js. Its adapter (`term/xterm.ts`) stays the only place that names it.

## Design

### Output: guards in xterm's parser

`"terminal"` output reaches xterm unchanged. While xterm parses it, and only then, handlers on xterm's own parser swallow:

| Swallowed | Why |
|---|---|
| ESC `c` (RIS) | a full reset clears rite's own scrollback and modes |
| CSI `t` (window operations) | resizes, moves, and reports the window |
| OSC 4, 10, 11, 12 that set a color, and 104, 110, 111, 112 that reset one | the palette and colors stay the page's; queries (`?`) are answered, unless one OSC 4 both asks and sets |
| OSC 52 | a write goes to the clipboard only with `clipboard` set; a read is never answered |

Everything else is xterm's to handle: it draws what it implements, answers queries, and ignores what it does not know (other OSC numbers, DCS but DECRQSS, sixel without its addon, APC, PM, SOS). The guards go on and off with write callbacks around each chunk, so rite's own writes queued around it are not guarded; rite's next write after the terminal's text starts with CAN, so a sequence the terminal left open is aborted rather than finished, outside the guards, by rite's text. A terminal command's buffer switches reach xterm with the rest of its output, through the guards: written apart, unguarded, a switch's ESC would end a string the command left open outside them (CAN and SUB abort a string without running it, so the reset on leaving starts with CAN). When the command ends, remote/procs asks the terminal which buffer it is on and which mode switched it there (a handler on xterm's parser notes the mode as xterm parsed it, in whatever form it came, the first in a list that switches from the normal buffer), and leaves it the same way: `1049` restores the cursor it saved, `47` and `1047` carry the alternate buffer's cursor back, so nothing moves it first (no CSI r there; DECSTR has reset the margins). The main buffer's own margins are reset after, without moving the cursor.

### Replies go back to the program

Mouse reports in the X10 and default encodings, which xterm sends as bytes apart from other input, go to the program with its keys. A report past column or row 95 has a byte the stdin channel's text cannot carry, and is dropped rather than sent malformed; programs that ask for SGR reports (1006) are not limited.

`Term.onInput` takes `{ replies: true }` to receive terminal replies (cursor and device reports, mode reports, DECRQSS, color reports). The shell's own input keeps dropping them. A command holding raw keys with `terminal` set receives them, so a remote program's query is answered by xterm.js. xterm.js's window operations stay off, so no reply echoes text the program chose.

### Links and the clipboard

- OSC 8 links open through the same `safeOpen` as detected links: http and https only, `noopener`.
- OSC 52 writes reach the clipboard only when the embedder sets `clipboard: true` in `createRite`, through `navigator.clipboard.writeText` where the page has it (a secure context). Without it they are dropped. Reads are never answered.

### Leaving

When a terminal command ends, the modes it may have set are reset, also when it ended before its output was drawn (that output is drawn first, without the keys): CAN, ending a sequence its output left unfinished, then DECSTR (which, unlike resetting origin mode alone, leaves the cursor where it is), then mouse (9, 1000, 1002, 1003, 1005, 1006, 1015, 1016), focus (1004), synchronized output (2026), bracketed paste, application cursor and keypad, alternate scroll (1007), reverse video (5), insert mode, charsets, cursor shape, margins.

### Reattach redraw on the sensor

- The scroll region the program set (DECSTBM) on the screen it is on is restored after the screen is drawn. A tracker on the same output records one per screen, main and alternate, as xterm keeps them; cvt keeps them private. A resize, DECSTR, and RIS clear them.
- cvt does not apply a soft reset (DECSTR): the output is split after each one and cvt given the sequences it applies for what DECSTR resets, the cursor put back, so its screen and the modes a redraw sets agree with xterm's.
- The cursor shape is restored: the last DECSCUSR the program sent, one for both screens as xterm keeps it (cvt keeps one per screen), none after a soft reset.
- With origin mode on, the cursor's row counts from the region's top and stays within the region.
- Synchronized output (`?2026`) is not set again: set with nothing to end it, the screen would stop updating.
- The main screen behind an alternate screen is not restored, as now.
- Known difference: entering the alternate screen again, xterm starts it with no region while cvt keeps the last one. A program that set a region there, left, came back without setting one, and scrolled while detached is redrawn without the region cvt scrolled in.

## Not in scope

- The kitty keyboard protocol and images (sixel, kitty graphics): xterm.js has no kitty keyboard support, and images need its image addon.
- Swapping xterm.js for ghostty-web. The adapter keeps that a contained change for later.

## Phases

1. Client: `"terminal"` output unchanged with the parser guards, replies to terminal commands, OSC 8 links, OSC 52 behind `clipboard`, the reset on leaving; tests through `@xterm/headless` for each guard, the guards' scope, and recorded tmux and neovim output drawn as it is unguarded.
2. Sensor: scroll region and cursor shape in the redraw, `?2026` left out; tests with a program that sets them, detached and reattached.

## Decisions

- Passing `"terminal"` output whole over adding sequences to the allow list: a terminal in the terminal is the person's own session on a host they chose, and each program added later would need another entry. What may not happen is refused by name; a feature xterm.js learns later passes by default.
- Guards in xterm's parser over a deny list in rite's filter: a filter splits the bytes into sequences itself, and wherever it splits them differently from xterm (a control inside a sequence, one cut short, a C1 introducer, DEL), a refused sequence passes as part of one that is allowed. Four review rounds found such cases in a filter of our own. xterm's handlers see sequences as xterm parsed them.
- Replies through xterm.js over answering queries in the sensor's emulator: xterm.js knows the real size, colors, and modes of what the person sees.
- The clipboard behind an embedder option over a prompt per write: a prompt in the terminal would interleave with the program's own drawing.
