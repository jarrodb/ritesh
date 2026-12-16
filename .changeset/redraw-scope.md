---
"riteshjs": patch
---

Server: a terminal's redraw and live output stop when its attachment is replaced or detached, and a session's last redraw goes before its end, so a program that exits right after an attach still shows its final screen.
