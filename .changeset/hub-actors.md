---
"riteshjs": patch
---

Server: the hub and sensor hold no lock across the network. Each link has one reader, one owner goroutine, and one writer (`link.Sender`) that alone signs and sends, in order; a stuck write holds back only the frames behind it. Typed input waits for room instead of failing the link. Frames on the wire are unchanged (golden transcripts).
