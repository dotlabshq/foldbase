# foldbase — architecture (contract-first, multi-language)

The service is the append-only event log + its materialized read models + a
generic query surface + realtime. It is the **universal data-access layer** for
every project (a Supabase/PostgREST role), so the design is contract-first and
polyglot.

```
                openapi.yaml  ← the contract (source of truth, ADR-001)
                     │
         ┌───────────┴───────────┐
         │                       │
     Go impl                client SDKs
  (go/, net/http)     (clients/ts, clients/python)
         │                       │
         └── conformance/run.mjs ┘
   (language-agnostic HTTP suite — must green;
    any future implementation re-adopts it, ADR-011)
```

## Layout

| Path | What |
|---|---|
| `openapi.yaml` | The v1 contract. Every impl + client targets it. |
| `docs/adr/` | Decisions 001–013 (contract-first, auth, planes, tenant scoping, no-bypass, Go/no-ORM, clients, stream_type, realtime, postgres, TS retirement, libsql, Flect binding). |
| `conformance/` | `run.mjs` (143 checks) + `realtime.mjs` (13 checks) — boot a server binary and assert the contract over HTTP. The behavior lock. |
| `go/` | The sole backend (ADR-011) — one static, CGO-free binary, `database/sql`, no ORM (ADR-006). Internals below. |
| `go/internal/{store,readmodel}` | Event-log repo + the mode-A rules/query engine. |
| `go/internal/dialect` | The thin storage adapter — SQLite / libsql / PostgreSQL: placeholder rewrite, type map, DDL, introspection (ADR-010/012). |
| `go/internal/bus` | In-process pub/sub for realtime SSE fan-out (ADR-009). |
| `go/internal/obs` | Leveled structured logs and the counters behind `GET /metrics`; standard library only (ADR-019). |
| `go/internal/{auth,jwt,jwks,httpapi}` | Trust boundary, HS256 + ES256 verify, JWKS cache, HTTP surface. |
| `clients/ts` | TS client SDK — HTTP + typed authoring (event schemas drive columns). Zod only. |
| `clients/python` | Python client SDK — stdlib-only core; optional pydantic authoring extra. |
| `examples/taskboard-{web,ts,py}` | Runnable kanban demos exercising the whole surface. |

## The env contract (every implementation honors it)

| Var | Meaning |
|---|---|
| `PORT` | listen port (default 3001) |
| `MAX_BODY_BYTES` | largest append body, in bytes (default 8388608 = 8 MiB); over it → `413 body_too_large`. Every other body is capped at 1 MiB |
| `HTTP_WRITE_TIMEOUT` | seconds a response may take (default 60; 0 = no limit). Not applied to `/v1/subscribe` or to calls that rebuild before answering |
| `SHUTDOWN_TIMEOUT` | seconds a SIGTERM waits for requests in flight (default 8, under docker's 10 s stop grace) |
| `LOG_LEVEL` | `error` \| `warn` \| `info` (default) \| `debug`; each includes the ones before it, and `debug` adds one line per request (ADR-019) |
| `LOG_FORMAT` | `text` (logfmt, default) \| `json`. Lines go to stderr, times in UTC |
| `DB_URL` | `postgres://…` (pgx) · `libsql://…` / `http(s)://` / `ws(s)://` (Turso/sqld) · `flect://<binding>` (a Flect database binding, ADR-013) · `:memory:` / `file:…` (embedded SQLite) |
| `FOLDBASE_AUTH` | `none` \| `service-jwt` \| `user-jwt` (ADR-002) |
| `FOLDBASE_JWT_SECRET` | HS256 realm secret (a secured mode needs it or `FOLDBASE_JWKS_URI`); a bare `JWT_SECRET` is a deprecated fallback |
| `FOLDBASE_JWKS_URI` / `FOLDBASE_JWT_ISSUER` / `FOLDBASE_JWT_AUDIENCE` | ES256 tokens from auth-service through its JWKS (`iss` required, `aud` default `foldbase`) |
| `FOLDBASE_REQUIRE_JWKS` | `1` refuses HS256 |
| `FOLDBASE_ADMIN_TOKEN` | optional control-plane gate in `none` mode (ADR-003) |

## HTTP surface (openapi.yaml)

- **Streams (data):** `POST/GET /v1/streams/:id`, `/version`, `GET /v1/events`
  (global order, `?type=` category, cursor + limit), `/by-correlation/:id`
- **Realtime (data):** `GET /v1/subscribe` — SSE; catch-up from a cursor then
  live tail; `?type=` filter; service-token gated (ADR-009)
- **Query (data):** `POST /v1/query/:name` — deny-by-default, policy-scoped
- **Definitions (control):** `PUT /v1/projections`, `PUT /v1/policies`
- **Admin (control):** `POST /admin/reload`, `POST /admin/rebuild`
- **Meta (open):** `GET /healthz`, `GET /metrics` (Prometheus text; ADR-019)

## Run it

```bash
just gate               # unit + conformance + realtime — the Spek oracle
just conformance        # the 143 contract checks (embedded SQLite)
just conformance-pg     # the same checks against a real PostgreSQL
just conformance-libsql # the same checks against a real Turso/sqld
just test-all        # conformance + realtime + TS & Python client + subscribe smokes
just dev-web         # taskboard demo UI → http://localhost:4000
```

Current status: the Go backend greens **all 143 conformance checks** on embedded
SQLite (0.6.0 added 21 checks about tokens), greened the first 105 of them on
real PostgreSQL, and greened the 87 earlier checks on real Turso/sqld (not
re-run for 0.6.0; the new checks are about tokens, not storage), plus the 13 realtime checks; both client SDKs
pass their query + subscribe smokes.

## Data model recap

- `events` — the log, append-only, the truth. Multi-tenant, optimistic
  concurrency (`expectedVersion` → 409), global order (`globalSeq`), UUIDv7
  ids, `stream_type` category (ADR-008).
- `_projections` / `_policies` / `_rpc` — definitions (data, control-plane
  managed, never queryable).
- `_fold_checkpoints` — per tenant, the globalSeq every view is folded up to
  (control-plane, never queryable; ADR-015).
- `_fold_views` — per tenant and projection, the definition revision its rows
  were built with; `_rb_<name>` — the table a rebuild folds into before it
  swaps (ADR-016).
- `read_<name>` — disposable derived read models; rebuild anytime.

Log-first is the iron rule: the fold runs after the append commits; a fold
failure only leaves a projection stale (`projected: false`), never invents or
loses a fact. The fold catches each tenant's views up to the log head in
globalSeq order, exactly once, and a rebuild becomes visible atomically
(ADR-015, `internal/fold`). Definitions are shared by every tenant; a view
built with an older definition is rebuilt in the background and before a query
reads it (ADR-016).

## Storage dialects (ADR-010/012)

Clients speak HTTP, never SQL, so the store is a swappable back end. The engine
emits `?`-placeholder SQL and lowercase column types; `internal/dialect`
rewrites placeholders (`$n` for Postgres), maps types (`integer`→BIGINT on
Postgres so epoch-ms values don't overflow), owns the events DDL
(IDENTITY vs AUTOINCREMENT), introspection, and unique-violation detection.
Turso/libsql (`libsql://` / `http(s)://` / `ws(s)://`, pure-Go Hrana client) is
simply the SQLite dialect over the network. The same conformance suite proves
behavioral identity on all three back ends.

## Roadmap

1. Release the Go image (`ghcr.io/dotlabshq/foldbase`).
2. `payload`/`metadata` TEXT → `jsonb` (Postgres-only, indexed JSON queries).
3. ~~Batch/streamed rebuild + atomic projection swap~~ — paged rebuild beside the view, atomic swap (ADR-015/016).
4. HS256 → EdDSA + `kid` rotation.
5. Phase-2 realtime: row-level (policy-filtered read-model change) subscriptions
   for direct end-user consumers.

Done: contract-first + conformance (ADR-001) · auth modes / planes / tenant
scoping / no-bypass (002–005) · Go, no ORM (006) · TS + Python clients (007) ·
UUIDv7 + stream_type (008) · realtime SSE (009) · PostgreSQL dialect (010) ·
TS reference retired (011) · Turso/libsql (012).
