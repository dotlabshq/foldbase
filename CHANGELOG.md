# Changelog — foldbase (server)

The TypeScript client has its own changelog: [clients/ts/CHANGELOG.md](./clients/ts/CHANGELOG.md).
This file starts at 0.6.0; earlier releases are described in their commits.

## 0.8.1

**Security fix — upgrade if you run `FOLDBASE_AUTH=user-jwt`.** See the
[security advisory for 0.8.1](https://github.com/dotlabshq/foldbase/security/advisories).
`none` and `service-jwt` are not affected.

- **The event log needs a service token.** In `user-jwt` mode a signed-in
  user could read their own organization's raw event log
  (`GET /v1/events`, `GET /v1/streams/{streamId}`, its `/version`, and
  `GET /v1/events/by-correlation/{correlationId}`), past the select policies
  that apply to queries. These routes now answer 403 to a user token, as
  `subscribe` and append already did. User tokens are query-only, as
  documented (ADR-005, amended). Other organizations' data was never
  reachable.

## 0.8.0

The views are folded in log order, exactly once, a rebuild is atomic, and a
changed definition reaches every tenant (ADR-015, ADR-016; issues #14, #15,
#16). Every 0.7 configuration boots as before. Two things an app can notice:
re-registering an unchanged definition no longer rebuilds (`rebuiltFrom: 0`),
and a token pinned to one tenant can no longer change definitions. One thing
an operator can notice: log lines have a time and a level and no longer start
with `[foldbase] `.

- **A definition change reaches every tenant.** Definitions are shared by all
  tenants, but `PUT /v1/projections` rebuilt only the calling one. An app that
  registers as one tenant and writes as others (baseworks services: `platform`
  and each organisation) left the organisations' views on the old rules: a
  new projection missed their history, a changed rule mixed old and new rows.
  Now each view records the revision of the definition that built it; a stale
  view is rebuilt in the background and, at the latest, before a query reads
  it. The calling tenant is still rebuilt before the request returns.
- **Unchanged definitions cost nothing.** Registering the same definition
  again, as every app boot does, writes nothing and rebuilds nothing. To force
  a rebuild, call `POST /admin/rebuild`.
- **Pinned tokens cannot change definitions.** A service token with `org_id`
  gets 403 on `PUT /v1/projections`, `PUT /v1/policies` and
  `POST /admin/reload`; it may still rebuild its own tenant.
- **First boot after the upgrade:** every tenant's views are rebuilt once, in
  the background, because nothing recorded which definition built them. A
  tenant's first query waits for its own rebuild if the sweep has not reached
  it. This also repairs views the old behaviour left incomplete.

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
- **Atomic rebuild.** A rebuild folds the log into a table beside the view, in
  pages, and swaps the rows in under the tenant's fold lock: a query sees the
  old view or the new one, and an append racing a rebuild is in the view
  afterwards. It no longer loads the whole log, and it does not hold the
  database's writer for the length of the replay.
- **`projected`** is true when this append's events were folded; false when a
  rule could not be applied to one of them, or the fold failed (the next
  append's fold will include them).
- **Upgrade:** the first boot creates `_fold_checkpoints` and `_fold_views`
  and starts each tenant at its log head, so nothing is folded twice.
  **Rollback:** going back to 0.7 is safe. Before upgrading again after running
  0.7, drop `_fold_checkpoints` and `_fold_views`, or 0.7's folds are folded a
  second time.
- **Reserved table names.** A projection's optional `table` is refused (400)
  when it names the log (`events`), a database system table (`sqlite_*`,
  `pg_*`, `libsql_*`, `information_schema`) or another projection's table.
  Before, a definition with `table: "events"` was accepted, and its rebuild
  deleted the calling tenant's events. Only a service token could register
  one. A definition already stored with such a table is not loaded any more
  (the boot log names it); register it again without that table.
- **A client-supplied event id is an idempotency key** (#17). ADR-008 said
  so, but a retry of an append that had landed answered
  `409 concurrency_conflict`, the same as "someone else wrote". Now the same
  events with the same ids, sent again, return 200 with the stored events,
  the original version and `replayed: true`, and write nothing, also after
  the stream has moved on. Any other use of an id that exists answers the new
  `409 duplicate_event` (another payload, type, actor, stream, position or
  tenant). `concurrency_conflict` means only that the stream moved. Ids stay
  unique across tenants. Appends without ids are unchanged (ADR-017). TS
  client: `AppendResult.replayed`.
- **Numbers are kept as they were sent** (#10, ADR-018). Every JSON number in
  an append was decoded into a float64, so an integer past 2^53
  (`9007199254740993`) was stored as its neighbour (`…992`): in the views,
  and, unlike the issue assumed, **in the log itself**, the append response
  and metadata. Now the log stores and returns the digits it received; an
  `integer` column, an `inc` total, a numeric `key` and a query filter all use
  the exact integer. **Events stored before this release are not repaired and
  cannot be identified.** Two visible changes: a number set into a `text`
  column is its literal (`"42"`; SQLite and sqld used to write `"42.0"`),
  applied to existing rows by the upgrade's rebuild; and a whole number too
  large for an `integer` column is no longer stored rounded, the event is
  skipped (`projected: false`). JavaScript clients still round such numbers
  themselves: send them as strings.
- **The HTTP server is hardened** (#18). Requests have time limits: 10 s for
  the headers, 30 s for the whole request, 120 s for an idle connection, and a
  write timeout (`HTTP_WRITE_TIMEOUT`, default 60 s) that does not apply to
  `/v1/subscribe` or to the calls that rebuild before they answer. A body over
  its limit answers the new `413 body_too_large` and is not read:
  `MAX_BODY_BYTES` (default 8 MiB) for an append, 1 MiB for everything else.
  On SIGTERM the server stops accepting, ends event streams (clients
  reconnect from their cursor), lets requests in flight finish for up to
  `SHUTDOWN_TIMEOUT` (default 8 s) and exits 0. A query that waits for a
  stale view's rebuild longer than the write timeout loses its connection;
  the rebuild completes and the next query reads the view.
- **A failed boot migration fails the boot.** The `events.stream_type`
  migration ignored every error; it now ignores only "the column already
  exists".
- **Logs have levels, and there are metrics** (#19, ADR-019). Log lines are
  structured (`time`, `level`, `msg`, attributes) on stderr: `LOG_LEVEL` is
  `error`, `warn`, `info` (default) or `debug`, `LOG_FORMAT` is `text`
  (default) or `json`. At the default the same messages are written as before,
  **without the `[foldbase] ` prefix** and with a time and a level in front:
  change anything that matches the old prefix. `debug` adds one line per
  request (route pattern, status, duration, tenant; never a path, a token or a
  body). Every response carries `X-Request-Id` (the caller's when valid, a new
  one otherwise) and a W3C `traceparent` is written on the request's lines.
  New `GET /metrics` (Prometheus text, no token, no tenant labels): request
  durations by route and status, appended events, replays, conflicts, fold
  failures, skipped events, rebuilds, open event streams.
- Conformance: 35 new checks (definitions across tenants, pinned tokens,
  reserved tables, idempotent append, exact numbers, body limits, request ids,
  metrics), 143 in all.

## 0.7.0

Workspace ADR 0014 and Flect RFC-0023: inside a realm a service is reached by its name. A minor: every 0.6
configuration that sets `FOLDBASE_JWKS_URI` and `FOLDBASE_JWT_ISSUER` boots as before.

- **`FOLDBASE_JWT_ISSUER` defaults to `APP_PUBLIC_URL`**, which is what auth-service signs with when it is given
  no issuer.
- **`FOLDBASE_JWKS_URI` defaults to `<AUTH_SERVICE_URL>/api/.well-known/jwks.json`**, and the image sets
  `AUTH_SERVICE_URL=http://auth:3000`. The default applies only when `FOLDBASE_AUTH` is `service-jwt` or
  `user-jwt` and an issuer is known; a server that runs open, or has no issuer, is as before.
- Explicit values win. A value that is present but empty means "none".
- **Watch:** a server with `FOLDBASE_AUTH=service-jwt`, `FOLDBASE_JWT_SECRET` and `APP_PUBLIC_URL` set, and no
  JWKS settings, now also accepts ES256 tokens from `http://auth:3000`. Where there is no such service the key
  set cannot be fetched and those tokens are refused, as before. Set `FOLDBASE_JWKS_URI=` (empty) to turn it off.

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
