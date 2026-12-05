---
"riteshjs": minor
---

Remote commands can draw full screen. With `screen: true`, the client offers `term.screen`: a remote command whose stdout is the terminal switches to the alternate screen and draws there (cursor movement, erase, colors; OSC, DCS, and terminal queries stay filtered), its stdin becomes the raw keys, ^C stays an interrupt, and the terminal is restored when it switches back or ends. The Go server tells processes (`TTY.Screen`), tools get the terminal from `tool.TermFrom`, and the new `screen` package draws on it as ncurses does.
