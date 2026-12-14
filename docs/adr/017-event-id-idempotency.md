# ADR-017: A client-supplied event id is an idempotency key

- **Status**: accepted
- **Date**: 2026-12-15
- **Issues**: #17 (roadmap #36)

## Context

A client may supply an event's `id` (a UUID); the store keeps it. The code
said this was "for idempotency / offline", but the server never recognised a
retry. An append that landed and whose answer was lost, sent again:

- with the same `expectedVersion`: the version check failed first,
  `409 concurrency_conflict`;
- with a refreshed `expectedVersion`: `UNIQUE(id)` fired and was mapped to the
  same `409 concurrency_conflict`.

So the caller could not tell "my write landed" from "someone else wrote"
without reading the stream back and looking for its own event. A caller that
did not either reported a success as a failure or wrote the fact again under a
new id.

## Decision

**An id that exists decides the append before the version does.** Inside the
append transaction, when the request carries ids, they are looked up (one
indexed read; an append without ids pays nothing).

- **None exists**: the normal path.
- **Replay**: every event of the request is stored in this tenant, on this
  stream, at versions `expectedVersion+1 …` in order, with the same type, actor
  and payload (and stream type, when one is sent). The answer is 200 with the
  stored events, `version = expectedVersion + n` and `replayed: true`. Nothing
  is written and nothing is published to subscribers. The fold catch-up still
  runs: it may be what the first attempt missed.
- **Anything else that touches an existing id**: `409 duplicate_event` with the
  first such id of the request. That covers another payload, type or actor,
  another stream or position, a request where only some ids exist, one id
  twice in a request, and an id held by another tenant.

`concurrency_conflict` keeps one meaning: the stream is not at
`expectedVersion`.

**Ids stay unique across all tenants** (operator, 2026-12-15). An id taken by
another tenant is `duplicate_event`, and the answer says nothing about the
event that holds it. Per-tenant uniqueness would mean rebuilding the `events`
table on SQLite and sqld, a migration of the log for no gain with UUIDv7 ids.

Metadata is not compared: the server stamps `writtenBy` into it.

## Consequences

- After a timeout a client sends the same request again, same ids, same
  `expectedVersion`, and gets the result it missed (store tests, conformance
  `none:` checks; SQLite, Postgres, sqld).
- Batch boundaries are not recorded. A request holding the first events of a
  landed batch, exactly as sent, is a replay of those events.
- Payloads are compared as the JSON the server would store. Two payloads that
  differ only in key order are the same.
- A new 409 code. Callers that treat any 409 as a conflict (every baseworks
  service today) keep working; none of them sends event ids.
- Not done here: a retry helper and typed errors in the clients (#28).
