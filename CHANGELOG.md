# Changelog — foldbase (server)

The TypeScript client has its own changelog: [clients/ts/CHANGELOG.md](./clients/ts/CHANGELOG.md).
This file starts at 0.6.0; earlier releases are described in their commits.

## Unreleased (planned 0.8.0)

The views are folded in log order, exactly once, and a rebuild is atomic
(ADR-015; issues #14, #15). No API change; every 0.7 configuration boots as
before.

- **Fold checkpoint.** A new control-plane table, `_fold_checkpoints`, holds
  per tenant the globalSeq every view is folded up to. After its commit an
  append catches the tenant's views up to the log head, in globalSeq order, in
  one transaction that also moves the checkpoint. Before, each request folded
  its own events in whatever order requests finished, so a keyed `set` could
  end differently from a rebuild.
- **Nothing lost, nothing counted twice.** A fold that fails on an outage
  keeps nothing; the next append's fold includes those events (before, they
  stayed out of the views until a rebuild). An `inc` is applied exactly once.
- **Refused values are skipped, not fatal.** A value the database refuses
  (Postgres SQLSTATE class 22/23, SQLite constraint or datatype mismatch) is
  skipped for that projection and logged, like a rule that cannot be applied,
  in the live fold and in a rebuild alike. Before, it aborted a rebuild.
- **Atomic rebuild.** `PUT /v1/projections` and `POST /admin/rebuild` rebuild
  in one transaction under the tenant's fold lock: a query sees the old view or
  the new one, and an append racing a rebuild is in the view afterwards. The
  rebuild reads the log in pages instead of loading all of it.
- **`projected`** is true when this append's events were folded; false when a
  rule could not be applied to one of them, or the fold failed (the next
  append's fold will include them).
- **Upgrade:** the first boot creates the table and starts each tenant at its
  log head, so nothing is folded twice. **Rollback:** going back to 0.7 is
  safe. Before upgrading again after running 0.7, drop `_fold_checkpoints`,
  or 0.7's folds are folded a second time.

## 0.6.1

A security patch. No behavior change; every 0.6.0 configuration boots as before.

- **golang.org/x/text 0.29.0 → 0.41.0** (GO-2026-6629: a panic in
  `secure/precis`; GO-2026-5970: an infinite loop in `unicode/norm`;
  CVE-2026-56851, CVE-2026-56852). foldbase reaches the vulnerable code only
  through pgx's Postgres SCRAM sign-in, which normalizes the password from
  `DB_URL`: no request, payload or token reaches it, and a deployment on SQLite,
  sqld or `flect://` never runs it. Scanners still flag the image, so upgrade.
- Built with Go 1.26.12 (`toolchain` in `go.mod`, which also fixes three
  `net/http` advisories in 1.26.11) on base images pinned by digest.
- golang.org/x/sync 0.22.0.

## 0.5.3

The same dependency fix on the 0.5 line, for deployments that pin 0.5.x and
have not moved to 0.6: x/text 0.41.0, x/sync 0.22.0, Go 1.26.12, pinned
base images. Nothing else from 0.6 is in it.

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
