---
"riteshjs": patch
---

A command that takes all keys runs as a terminal in the terminal: it has the keys from its start, draws on this terminal's buffers with "\n" as sent, its own switches to and from the alternate screen pass through (so vim under ssh returns to the shell's screen), and application cursor and keypad, bracketed paste, mouse reports, cursor shape, and charsets reach xterm (the "terminal" output policy). When it ends its modes go off and what it drew on the main buffer stays.
