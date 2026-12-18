---
"riteshjs": patch
---

A terminal in the terminal (ssh, hop) runs tmux, herdr, neovim, and htop as a desktop terminal does: its output reaches xterm whole, with xterm's own parser refusing a full reset, window operations, color changes, and clipboard reads, and xterm's replies to its queries come back to it as input. `createRite({ clipboard: true })` lets it copy with OSC 52. On the server, a hop session reattached gets back its scroll region and cursor shape.
