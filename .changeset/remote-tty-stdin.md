---
"riteshjs": patch
---

The prompt comes back after a remote command that had the terminal as stdin: the line read for it ends when the command does (`Editor.cancelText`), instead of blocking the next prompt with "a line is already being read".
