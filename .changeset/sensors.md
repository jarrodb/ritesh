---
"riteshjs": minor
---

Server: sensors. `server/link` (a signed, connection-bound wire between a hub and its sensors), `server/hub` (enrollment by approved code or a tenant's join token, a per-tenant directory, commands carried to sensors, a `Store` with `NewFileStore`), and `server/sensor` (a sensor that connects out and runs a `tool.Registry`'s commands). Moved from a production host, unchanged on the wire.
