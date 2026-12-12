---
"riteshjs": patch
---

Sign-in in the browser: `riteshjs/signin` signs in at the issuers a server offers (OAuth with PKCE, on oauth4webapi) and gives `remote({ auth })` access tokens that refresh themselves, with the refresh token kept in `"local"` (default), `"session"`, or `"memory"` storage. `commands(auth)` adds `login [organization]`, `logout`, and `whoami`. On the server, an oidc issuer's `signin` block offers it, and `signin.Config` serves `/.well-known/rite-signin`.
