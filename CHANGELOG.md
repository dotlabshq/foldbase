# Changelog — foldbase (server)

The TypeScript client has its own changelog: [clients/ts/CHANGELOG.md](./clients/ts/CHANGELOG.md).
This file starts at 0.6.0; earlier releases are described in their commits.

## 0.6.0

foldbase accepts auth-service's tokens through JWKS, beside the HS256 realm
secret (baseworks ADR 0013, steps 1 and 2).

Nothing breaks: every 0.5.x configuration boots and verifies as before.

**Deprecated:** the fallback to a bare `JWT_SECRET`. It still works when
`FOLDBASE_JWT_SECRET` is unset (which wins when both are set), and the server
now logs a warning at boot asking to rename it. It is removed in the next
breaking release.

- **ES256 through JWKS.** New settings: `FOLDBASE_JWKS_URI` (auth's
  `/.well-known/jwks.json`), `FOLDBASE_JWT_ISSUER` (expected `iss`, required
  with a JWKS URI), `FOLDBASE_JWT_AUDIENCE` (expected `aud`, default
  `foldbase`). An ES256 token is checked for its signature (key by `kid`),
  `exp` (required), `nbf`, `iss` and `aud` (a string or an array containing
  it), with 30 s of clock leeway.
- **Both kinds side by side.** HS256 tokens still verify with
  `FOLDBASE_JWT_SECRET` (standalone use, test suites, realms not yet moved).
  `FOLDBASE_REQUIRE_JWKS=1` refuses them; it needs `FOLDBASE_JWKS_URI` or the
  server refuses to boot. `service-jwt` and `user-jwt` boot with a secret, a
  JWKS URI, or both.
- **The verifier follows configuration, not the token.** `HS256` runs only
  HMAC with the secret, `ES256` only ECDSA with a JWKS key; `none` and every
  other alg are refused. The HS256 check now also requires `alg: HS256` in the
  header (every token @baseworks/auth signed already says so).
- **JWKS cache** (`go/internal/jwks`, standard library only): fetched on first
  use, held in memory, refetched on an unknown `kid` at most every 30 s,
  refreshed in the background after 15 min, and kept when auth is unreachable.
  Only EC P-256 signing keys are used.
- **Unchanged:** the claims read after verification (`type`, `sub`, `org_id`,
  `role`, `email`), the modes, tenant selection and pinning, and capabilities.
- **SSE:** `GET /v1/subscribe` checks the token when the stream opens; a token
  that expires later does not cut an open stream. Documented in `openapi.yaml`.
- The boot log names the token kinds in use.
- Conformance: 21 new checks (two JWKS suites, two fail-closed boots, and the
  deprecated `JWT_SECRET` fallback), 108 in all.
