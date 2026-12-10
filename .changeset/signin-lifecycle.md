---
"riteshjs": patch
---

Tokens that change while connected: rite.auth replaces a token on an open connection, an expired token closes with 4002 and the client connects again with a new one, and a host may revoke access (`Revoked`). `remote({ auth })` follows a token source that refreshes itself. server/oidc accepts only access tokens (at+jwt, or `untyped_access_tokens`), sets `Principal.Expires`, and `For(audience, scopes...)` binds a token to one resource.
