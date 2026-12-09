---
"riteshjs": patch
---

Faster terminals in the terminal. The client writes stdout that arrives while a write is under way as one write, instead of one xterm timer turn per message (a redraw in 200 messages took about 220 ms in node; now one write). The Go server: `ssh`'s bridge sends what is already waiting as one write; the sensor sends a session's output outside its lock and reads frames without the send lock, so keys reach the program while the uplink is busy; a command that takes all keys has no output cap or wall time, so a long ssh session or a large `show` is not killed.
