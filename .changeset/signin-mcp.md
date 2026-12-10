---
"riteshjs": patch
---

MCP behind the same tokens: `server/signin.MCP` checks the bearer token on every MCP request with the rite.1 `Authenticate`, answers 401 with the protected resource metadata URL, 403 for a missing scope or an `Authorize` refusal, and 503 when the provider does not answer, and ends each request and tool call at the token's expiry; refusal details go to `Logger`, not the client. `signin.Metadata` serves RFC 9728 metadata. `tool.MCPOptions.Caller` (`signin.Caller`) gives `Admit` the whole principal of each request in `Call.Caller`; rite.1 calls fill it too. server/oidc puts the granted scopes in the `scope` attribute.
