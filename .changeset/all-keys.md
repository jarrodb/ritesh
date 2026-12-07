---
"riteshjs": patch
---

`allKeys` on a command's descriptor (`Command.AllKeys` in the Go server): on the alternate screen every key, ^C included, goes to the command as input instead of interrupting it. For commands that are terminals themselves, such as ssh.
