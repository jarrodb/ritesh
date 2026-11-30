---
"riteshjs": minor
---

`builtins` on `createRite`: a host's own builtins run on the session, like `cd` and `export`, so they can set variables and the prompt. The Go server gains `Server.Broadcast` (`term.notify` to every connected session) and `tool.Registry.Invoke` (run a tool from JSON input through the hooks, for hosts that carry runs over a transport of their own).
