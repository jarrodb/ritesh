---
"riteshjs": patch
---

Server security: `hop.Options.Owner` names who owns a session (the person, not where they connect from; nil keeps the principal's ID, "" refuses ssh). `attach` and `sessions` ask `Allow` again, so access taken away takes the sessions. A login answer is bounded at 1024 characters.
