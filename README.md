# foldbase

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/dotlabshq/foldbase)

**The append-only log, its folded views, and the way to query them.**

foldbase is a small, self-hostable data-access layer: events go into an
append-only log (the truth), declarative **fold rules** materialize them into
queryable read models, and one generic, policy-gated endpoint serves every
read. Think *Supabase/PostgREST for event-sourced apps* — deploy one instance
per app, register your schema on boot, and never write a per-table endpoint
again.

```
emit(event) ──▶ fold (rules as data) ──▶ read_<name> tables ──▶ POST /v1/query/:name
     │                                                                  ▲
     └── events table (append-only truth) ──── POST /admin/rebuild ─────┘
```

**No shared central instance.** Every app deploys its own foldbase as a
private sibling: one static, CGO-free Go binary. Storage is embedded SQLite
(`file:` / `:memory:`), networked **Turso / libsql** (`libsql://` / `http://sqld:8080`),
or **PostgreSQL** (`postgres://`) — the same 87 conformance checks green on all
three; clients never see the difference (ADR-010/012).

## Why

- **Log first, always.** Facts are immutable; corrections are new events.
  A fold failure can only leave a view stale (`projected:false`) — repaired by
  replaying the log. Never invented, never lost.
- **Read models are disposable.** `read_<name>` tables are derived state:
  wipe and rebuild anytime. Your schema can evolve *after* the events exist.
- **Deny-by-default rows.** Select policies (`owner = :auth_uid`) gate every
  query; tenant isolation is structural (AND-ed into every SQL statement),
  never dependent on policy text. No bypass for anyone — not even services.
- **Contract-first.** Behavior is defined by [openapi.yaml](./openapi.yaml)
  and locked by a language-agnostic [conformance suite](./conformance/run.mjs)
  (87 checks) that the Go binary greens. A language-agnostic suite means a future
  second implementation can re-adopt it (ADR-011 retired the original TS reference).

## Try it in 5 minutes — with nothing but curl

```bash
# 1. build & start (dev mode: no auth, in-memory db)
just build-go
DB_URL=:memory: FOLDBASE_AUTH=none PORT=3001 ./go/bin/foldbase &
BASE=http://localhost:3001
```

**Register a read model** (definitions are data — idempotent, like a migration):

```bash
curl -s -X PUT $BASE/v1/projections -H "X-Tenant-ID: demo" -H "Content-Type: application/json" -d '{
  "name": "tasks",
  "columns": { "owner": "text", "title": "text", "status": "text" },
  "on": {
    "TaskCreated": { "op": "upsert", "set": { "owner": "$.owner", "title": "$.title", "status": "todo" } },
    "TaskMoved":   { "op": "upsert", "set": { "status": "$.status" } },
    "TaskDeleted": { "op": "delete" }
  }
}'
# → {"ok":true,"name":"tasks","rebuiltFrom":0}

curl -s -X PUT $BASE/v1/policies -H "X-Tenant-ID: demo" -H "Content-Type: application/json" \
  -d '{ "name": "tasks", "role": "*", "using": "owner = :auth_uid" }'
```

A column is `text`, `integer`, `real` or `boolean`. `boolean` stores exactly as
`integer` (0/1) and differs only on the way out, where a query hands it back as
JSON `true`/`false`; a column no rule has set reads back as `null`, not `false`.
Because the storage is identical, moving a column from `integer` to `boolean` is
a definition-only change — no migration and no rebuild.
`inc` adds to a column on every matching event. A number is a literal (`{ "inc":
{ "moves": 1 } }` counts events); a `$.` string is a payload path, so a total is
maintained by the fold rather than by the app:

```jsonc
{ "op": "upsert", "inc": { "on_hand": "$.quantity" } }   // negatives included
```

A path the payload does not carry, or a value that is not a number, **fails the
fold** — the append still succeeds and returns `projected:false`. Fix the
definition, then rebuild: a rebuild replays the log through the *current* rules,
so it recovers the true total only once those rules are right. Until then it
skips the same events again and says so. It does not count as zero: zero is a valid
total and could not be told apart from a real one, so nothing would look wrong
and the mistake would never be found. A field present and explicitly `null` is
deliberate and does count as zero.

A rebuild reports the same gap as `skipped`. Events the current rules cannot
fold are counted and stepped over rather than abandoning the whole view — a
rebuild is the repair mechanism, so one bad event must not cost every good one.

`key` decides which row a rule writes. Omitted, it is the stream the event
landed on — one stream, one row, as it has always been. Given a `$.` path, the
row is identified by the payload instead, so a fold can maintain a total that
spans streams:

```jsonc
{
  "StockMoved":      { "op": "upsert", "key": "$.sku", "inc": { "on_hand": "$.quantity" } },
  "SkuDiscontinued": { "op": "delete", "key": "$.sku" }
}
```

Movements living on order and shipment streams now fold into one row per sku,
and one stream can write several rows. A key that does not resolve fails the
fold: there is no safe default, because falling back to the stream id would put
two kinds of identity in one table.

A key must resolve to a **non-empty string**, or a **whole number** (written
as text: `42`, never `42.0`). Everything else fails the fold — `null`, an
absent path, `""`, a fraction, an object, an array. A payload's numbers are
kept as they were sent (ADR-018), so an integer id past 2^53 is its own row;
`1` and `1.0` are the same identity. From JavaScript, send ids that large as
strings: `JSON.stringify` rounds them before they leave. Within a projection every rule carries a key
or none does — mixing them is rejected when the definition is registered.

**Append events** (optimistic concurrency: `expectedVersion` starts at 0):

```bash
curl -s -X POST $BASE/v1/streams/task-1 -H "X-Tenant-ID: demo" -H "Content-Type: application/json" -d '{
  "expectedVersion": 0,
  "streamType": "task",
  "events": [{ "type": "TaskCreated", "streamId": "task-1", "actor": "alice",
               "payload": { "owner": "alice", "title": "Try foldbase" } }]
}'
# → { "events":[...], "version":1, "projected":true }

curl -s -X POST $BASE/v1/streams/task-1 -H "X-Tenant-ID: demo" -H "Content-Type: application/json" -d '{
  "expectedVersion": 1,
  "events": [{ "type": "TaskMoved", "streamId": "task-1", "actor": "alice",
               "payload": { "status": "doing" } }]
}'
```

A stale write is rejected — re-read and retry:

```bash
curl -s -X POST $BASE/v1/streams/task-1 -H "X-Tenant-ID: demo" -H "Content-Type: application/json" \
  -d '{ "expectedVersion": 0, "events": [{ "type": "TaskMoved", "streamId": "task-1", "actor": "alice", "payload": { "status": "done" } }] }'
# → 409 { "error":"concurrency_conflict", "actual":2 }
```

**Query the read model** (POST-only, rich JSON filters; the policy scopes rows
to the caller's identity):

```bash
curl -s -X POST $BASE/v1/query/tasks \
  -H "X-Tenant-ID: demo" -H "X-Auth-UID: alice" -H "Content-Type: application/json" \
  -d '{ "where": { "status": { "eq": "doing" } }, "sort": ["-updated_at"], "limit": 10 }'
# → { "rows":[{ "id":"task-1", "owner":"alice", "title":"Try foldbase", "status":"doing", ...}], ... }

# no identity → deny-by-default
curl -s -X POST $BASE/v1/query/tasks -H "X-Tenant-ID: demo" -d '{}'   # → 403
```

**Read the log itself** (global order, category filter, cursor pagination —
default limit 1000):

```bash
curl -s "$BASE/v1/events?type=task&limit=100" -H "X-Tenant-ID: demo"          # one category
curl -s "$BASE/v1/streams/task-1" -H "X-Tenant-ID: demo"                      # one stream's history
curl -s -X POST $BASE/admin/rebuild -H "X-Tenant-ID: demo" -d '{}'            # replay log → rebuild views
```

**Subscribe in realtime** (SSE — see new events the moment they're appended;
open this in one terminal, append in another):

```bash
curl -sN "$BASE/v1/subscribe?type=task" -H "X-Tenant-ID: demo"
# id: 3
# event: TaskCreated
# data: {"id":"019f…","streamId":"task-1","streamType":"task","type":"TaskCreated",...}
#
# : ping                                       ← heartbeat keeps the stream alive
```

Delivery is ordered and gap-free, also under concurrent appends: on reconnect
the stream resumes from the last `id` (globalSeq) via the `Last-Event-ID`
header — catch-up then live tail, every event read from the log in globalSeq
order. The owning app subscribes with a service token and relays to its users
(ADR-009).

## Client SDKs

**TypeScript** (`@baseworks/foldbase`) — primary. Typed event schemas drive
everything: payload validation, wire rules, even the `read_` table's columns.

```ts
import { FoldBase, defineAggregate, defineProjection } from '@baseworks/foldbase'
import { z } from 'zod'

// the aggregate: stream type + event payload schemas (single source of truth)
const Tasks = defineAggregate('task', {
  TaskCreated: z.object({ owner: z.string(), title: z.string().min(1) }),
  TaskMoved:   z.object({ status: z.enum(['todo', 'doing', 'done']) }),
  TaskDeleted: z.object({}),
})

// projection: typed accessors compile to wire rules; column types are INFERRED
const tasks = defineProjection('tasks', Tasks, (on) => ({
  TaskCreated: on.TaskCreated.upsert((e) => ({ owner: e.owner, title: e.title, status: 'todo' })),
  TaskMoved:   on.TaskMoved.upsert((e) => ({ status: e.status })),
  TaskDeleted: on.TaskDeleted.delete(),
}))

const fb = new FoldBase({ baseUrl: process.env.EVENTS_SERVICE_URL!, token, tenant: 'acme' })
await fb.putProjection(tasks.def)                       // on boot, like a migration
await fb.putPolicy({ name: 'tasks', role: '*', using: 'owner = :auth_uid' })

const write = fb.catalog(Tasks)                         // typed, validated writes
const id = Tasks.newId()                                // uuidv7 stream id = row PK
await write.emit(id, 0, 'TaskCreated', { owner: 'alice', title: 'Ship it' }, { actor: 'alice' })

const { rows } = await fb.withAuth({ uid: 'alice' })
  .query('tasks', { where: { status: { eq: 'todo' } } })
```

**Python** (`foldbase`). The core client is **stdlib-only, zero dependencies**:

```python
from foldbase import FoldBase

fb = FoldBase(base_url, token=svc_token, tenant="acme")
fb.append("task-1", 0, [{"type": "TaskCreated", "streamId": "task-1",
                         "actor": "alice", "payload": {"owner": "alice", "title": "Ship it"}}],
          stream_type="task")
rows = fb.with_auth(uid="alice").query("tasks")["rows"]
```

The **typed authoring layer** (optional extra — `pip install foldbase[schema]`,
needs pydantic) mirrors the TS one: pydantic models are the source of truth,
columns are inferred, and paths are validated at author time:

```python
from pydantic import BaseModel
from foldbase import FoldBase, define_aggregate, define_projection

class TaskCreated(BaseModel):
    owner: str
    title: str
    at: int
class TaskMoved(BaseModel):
    status: str

Tasks = define_aggregate("task", TaskCreated=TaskCreated, TaskMoved=TaskMoved)

# columns INFERRED from model field types; e.owner compiles to "$.owner"
tasks = define_projection("tasks", Tasks, lambda on: {
    "TaskCreated": on.TaskCreated.upsert(lambda e: {"owner": e.owner, "title": e.title, "status": "todo", "created_at": e.at}),
    "TaskMoved":   on.TaskMoved.upsert(lambda e: {"status": e.status}),
})

fb.put_projection(tasks.definition)              # {"columns": {"owner":"text", "created_at":"integer", ...}}
write = fb.catalog(Tasks)                         # typed, payload-validated emit
write.emit(Tasks.new_id(), 0, "TaskCreated",     # stream_type='task' stamped automatically
           {"owner": "alice", "title": "Ship it", "at": 1}, actor="alice")
```

**Go client** — deliberately deferred: the server is Go, in-process use needs
no client, and cross-service callers are TS/Python today. The same conformance
scenario will validate it when it lands.

## Auth — declared, fail-closed

```
FOLDBASE_AUTH = none | service-jwt | user-jwt
```

| Mode | Who calls | Tenant from |
|---|---|---|
| `none` | trusted internal / dev | `X-Tenant-ID` header |
| `service-jwt` | backend services only (`type:"service"` token) | `X-Tenant-ID` (required; token `org_id` pins it) |
| `user-jwt` | services (full) + end users (query-only: no log reads, appends or control plane) | user token's `org_id` claim |

A secured mode without `FOLDBASE_JWT_SECRET` or `FOLDBASE_JWKS_URI`, or
production without an explicit mode, **refuses to boot**. Control-plane routes
(definitions, admin) always require a service token when auth is on. Full model:
[ADR-002…005](./docs/adr/).

### Tokens: HS256 secret, or auth-service through JWKS

Two token kinds verify, chosen by configuration and never by the token's `alg`:

- **HS256** signed with `FOLDBASE_JWT_SECRET`. For standalone use, test suites,
  and realms that have not moved yet. `exp` is checked when present.
- **ES256** issued by auth-service (baseworks ADR 0013), verified against its
  JWKS at `FOLDBASE_JWKS_URI`: the key is picked by `kid`; `exp` is required;
  `nbf`, `iss` (`FOLDBASE_JWT_ISSUER`) and `aud` (`FOLDBASE_JWT_AUDIENCE`,
  default `foldbase`, a string or an array containing it) are checked, with
  30 s of clock leeway.

Both are accepted side by side. `FOLDBASE_REQUIRE_JWKS=1` refuses HS256, for a
realm whose services all get their tokens from auth. Any other `alg` (`none`
included) is refused, and an HS256 token is never checked against a public key.

The JWKS is fetched on the first token that needs it and cached in memory. An
unknown `kid` refetches, at most once every 30 s; a cache older than 15 min is
refreshed in the background. If auth cannot be reached the cached keys keep
serving; until the first fetch succeeds, ES256 tokens are refused (retried
every 2 s).

**Long connections.** `GET /v1/subscribe` checks the token when the stream
opens. A token that expires later does not cut an open stream; a reconnect needs
a valid token (the TS client asks its token function again on every reconnect).

**Deprecated:** the fallback to a bare `JWT_SECRET`. It is still read when
`FOLDBASE_JWT_SECRET` is unset (`FOLDBASE_JWT_SECRET` wins when both are set),
and the server warns at boot. Rename it to `FOLDBASE_JWT_SECRET`; the bare
`JWT_SECRET` is removed in the next breaking release.

## The env contract

| Var | Meaning |
|---|---|
| `PORT` | listen port (default 3001) |
| `MAX_BODY_BYTES` | largest append body, in bytes (default 8388608 = 8 MiB); over it → `413 body_too_large`. Every other body is capped at 1 MiB |
| `HTTP_WRITE_TIMEOUT` | seconds a response may take (default 60; 0 = no limit). Not applied to `/v1/subscribe` or to calls that rebuild before answering |
| `SHUTDOWN_TIMEOUT` | seconds a SIGTERM waits for requests in flight (default 8, under docker's 10 s stop grace) |
| `LOG_LEVEL` | `error` \| `warn` \| `info` (default) \| `debug`; each includes the ones before it, and `debug` adds one line per request (ADR-019) |
| `LOG_FORMAT` | `text` (logfmt, default) \| `json`. Lines go to stderr, times in UTC |
| `DB_URL` | `postgres://…` \| `libsql://…` / `http://sqld:8080` \| `flect://<binding>` \| `:memory:` \| `file:<path>` (default `:memory:`) |
| `FLECT_BROKER_URL`, `FLECT_TOKEN` | set by Flect in the container; a `flect://` DB_URL resolves its binding with them (ADR-013) |
| `FOLDBASE_AUTH` | `none` \| `service-jwt` \| `user-jwt` |
| `FOLDBASE_JWT_SECRET` | HS256 realm secret (secured modes). A bare `JWT_SECRET` is still read as a fallback, deprecated (boot warning) |
| `FOLDBASE_JWKS_URI` | auth-service's JWKS URL (`…/.well-known/jwks.json`); ES256 tokens verify through it |
| `FOLDBASE_JWT_ISSUER` | expected `iss` of JWKS tokens; required when `FOLDBASE_JWKS_URI` is set |
| `FOLDBASE_JWT_AUDIENCE` | expected `aud` of JWKS tokens (default `foldbase`) |
| `FOLDBASE_REQUIRE_JWKS` | `1` refuses HS256 tokens; needs `FOLDBASE_JWKS_URI` or the server refuses to boot |
| `FOLDBASE_ADMIN_TOKEN` | optional control-plane gate in `none` mode |

## Logs and metrics

Logs are structured lines on stderr with a level (`LOG_LEVEL`, `LOG_FORMAT`).
At the default `info` you get boot, shutdown, warnings and failures; requests
are not logged. `LOG_LEVEL=debug` adds one line per request:

```
time=2026-12-15T01:25:10.948Z level=DEBUG msg=request request_id=01a2774d-b4a4-76ce-8c3e-566519f8372b http.request.method=POST http.route=/v1/streams/{streamId} http.response.status_code=409 http.response.body.size=44 duration_ms=0.385 tenant=acme error.type=concurrency_conflict
```

The line holds the route's pattern, never the path, the query string, a token
or a body. Every response carries `X-Request-Id`: yours when you send one
(8–128 of `A-Z a-z 0-9 . _ -`), a new one otherwise; error lines carry it too.
A W3C `traceparent` header adds `trace_id` and `parent_span_id` to the lines.

`GET /metrics` answers in the Prometheus text format: request durations by
route and status (`http_server_request_duration_seconds`), appended events,
replays, conflicts by kind, fold failures, skipped events, rebuilds and open
event streams (`foldbase_*`). No metric carries a tenant. The endpoint needs no
token, like `/healthz`: keep foldbase off public routes, or block `/metrics`
at the gateway that exposes it. Counters start at zero on every boot.

## Reading history written before a rename

A projection path (`$.owner_id`, in `set`, `inc` or `key`, at any depth) that is
**absent** in a payload is read from its camelCase spelling: each `_` is dropped
and the letter after it upper-cased (`external_id` → `externalId`, `a_b_c` →
`aBC`), segment by segment (`$.line_items.unit_price` →
`lineItems.unitPrice`). A snake_case key that exists always wins, even when its
value is `null`; the fallback only fills absence, and only from snake_case to
camelCase. An `inc` path absent under both spellings is still a fold error, and
so is a `key`.

This is what lets a service rename its payload fields without rewriting the log:
old events keep their camelCase payloads, new ones are written snake_case, and
one projection folds both. A server older than this reads old events under a
snake_case projection as NULL columns (healed by a rebuild on the new binary).

## Develop & verify

```bash
just gate            # the Spek gate: Go unit + conformance + realtime — the oracle
just build-go        # static binary → go/bin/foldbase
just conformance     # the behavior lock: Go must green all 87 checks
just conformance-pg  # the same 87 checks against a real PostgreSQL
just test-go-pg      # Go HTTP tests (concurrent subscribe) against a real PostgreSQL
just test-all        # gate + TS & Python client query/subscribe smokes
just authoring-py    # Python typed-authoring test (sets up a pydantic venv)
just dev-web         # taskboard demo UI → http://localhost:4000
```

Layout, decisions, deep-dive: [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md) ·
[docs/adr/](./docs/adr/README.md) · executable examples in [examples/](./examples).

## This project is a Spek

foldbase is authored as an [Open-Spek](https://github.com/open-spek) Spek —
durable knowledge from which any implementation can be (re)generated and
verified. The knowledge is complete and ratified:

| Spek section | File |
|---|---|
| **Vision** — what it is, what it refuses to be | [`MANIFESTO.md`](./MANIFESTO.md) |
| **Design Record** — locked decisions + rejected alternatives | [`docs/DESIGN.md`](./docs/DESIGN.md) → [`docs/adr/`](./docs/adr/README.md) + [`openapi.yaml`](./openapi.yaml) |
| **Acceptance Criteria** — machine-checkable, named gate | [`loop/ACCEPTANCE.md`](./loop/ACCEPTANCE.md) |
| **Constraints** — toolchain | [`docs/TOOLCHAIN.md`](./docs/TOOLCHAIN.md) |

The gate (`just gate`) is the verification oracle: it boots the server binary
and asserts the contract over HTTP, so it proves the implementation, in any
language, on SQLite or Postgres. The suite is language-agnostic by construction —
`go/` is the current implementation; a second one could re-adopt the same
contract (ADR-011).

## Deploy (as a sibling in a Flect app)

```toml
[[apps]]
name  = "events"
image = "ghcr.io/dotlabshq/foldbase:<tag>"
port  = 3001                      # private: no public/expose → internal only

[[services]]
binding = "EVENTS"                # host app discovers it as EVENTS_SERVICE_URL
```

The owning app registers its projections + policies on ITS boot (idempotent,
like migrations), then emits events and queries — zero per-table code.

The published image is the Go binary on `distroless/static`, running as uid
65532 — no shell, no package manager, no libc, because a CGO-free build needs
none. `just release-docker <tag>` pushes one manifest covering `linux/amd64`
and `linux/arm64`; both are cross-compiled natively rather than emulated.

## License

MIT. See [LICENSE](./LICENSE).
