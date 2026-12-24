#!/usr/bin/env node
// Conformance suite for foldbase v1 (openapi.yaml + ADR 001-007).
//
// The behavior lock: any implementation (TS reference, Go, …) must green EVERY
// check here over HTTP. Run against a built server:
//
//   node conformance/run.mjs --cmd "node dist/index.js" --dir .
//   node conformance/run.mjs --cmd "./bin/foldbase"   --dir ./go
//
// Each suite boots a fresh server with a specific auth env, runs an end-to-end
// scenario, and tears it down.

import { execSync } from 'node:child_process'
import { bootServer, client, makeChecker, signHs256With, signJwt, startJwks } from './harness.mjs'

// Each suite expects a fresh database (:memory: gives one per boot). When
// targeting a persistent DB (Postgres via FB_DB_URL), FB_DB_RESET is a shell
// command run before each boot to wipe it — e.g. a `psql "DROP SCHEMA …"`.
function resetDb() {
  if (process.env.FB_DB_RESET) execSync(process.env.FB_DB_RESET, { stdio: 'ignore' })
}

const SECRET = 'conformance-realm-secret-32chars-min!'

// ── shared fixtures ───────────────────────────────────────────────────────────
const NOTES_DEF = {
  name: 'notes',
  columns: { owner: 'text', text: 'text', created_at: 'integer' },
  on: {
    NoteAdded: { op: 'upsert', set: { owner: '$.owner', text: '$.text', created_at: '$.createdAt' } },
    NoteDeleted: { op: 'delete' },
  },
}
const NOTES_POLICY = { name: 'notes', role: '*', using: 'owner = :auth_uid' }
const STATS_DEF = {
  name: 'note_stats',
  columns: { added: 'integer' },
  on: { NoteAdded: { op: 'upsert', inc: { added: 1 } } },
}

const svc = (extra = {}) => signJwt({ sub: 'app', type: 'service', ...extra }, SECRET)
const usr = (org, extra = {}) => signJwt({ sub: 'u1', type: 'user', org_id: org, role: 'member', ...extra }, SECRET)

function appendBody(streamId, expectedVersion, type, payload) {
  return { expectedVersion, events: [{ type, streamId, actor: 'tester', payload }] }
}

// ── SUITE 1: none mode — the current-behavior baseline (mirrors app.test.ts) ──
async function suiteNone(call, c) {
  const T = { 'X-Tenant-ID': 't1' }

  // register projection + policy (control plane open in `none`)
  c.status('none: PUT projection', await call('PUT', '/v1/projections', { body: NOTES_DEF, headers: T }), 200)
  c.status('none: PUT policy', await call('PUT', '/v1/policies', { body: NOTES_POLICY, headers: T }), 200)

  // append → projected:true
  const a = await call('POST', '/v1/streams/n1', { body: appendBody('n1', 0, 'NoteAdded', { owner: 'u1', text: 'hello', createdAt: 111 }), headers: T })
  c.status('none: append', a, 200)
  c.eq('none: projected true', a.json?.projected, true)
  c.eq('none: append version', a.json?.version, 1)

  // query scoped by policy (owner = :auth_uid)
  const q = await call('POST', '/v1/query/notes', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.status('none: query', q, 200)
  c.eq('none: query row count', q.json?.rows?.length, 1)
  c.eq('none: query row shape', { id: q.json?.rows?.[0]?.id, owner: q.json?.rows?.[0]?.owner, text: q.json?.rows?.[0]?.text }, { id: 'n1', owner: 'u1', text: 'hello' })

  // events-first: register a NEW projection after events exist → auto-rebuild
  const reg = await call('PUT', '/v1/projections', { body: STATS_DEF, headers: T })
  c.eq('none: auto-rebuild rebuiltFrom', reg.json?.rebuiltFrom, 1)
  await call('PUT', '/v1/policies', { body: { name: 'note_stats', role: '*' }, headers: T })
  const qs = await call('POST', '/v1/query/note_stats', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: inc counter', qs.json?.rows?.[0]?.added, 1)

  // concurrency conflict → 409 with actual (NOT 500)
  const conflict = await call('POST', '/v1/streams/n1', { body: appendBody('n1', 0, 'NoteAdded', { owner: 'u1', text: 'dup', createdAt: 1 }), headers: T })
  c.status('none: concurrency 409', conflict, 409)
  c.eq('none: conflict error code', conflict.json?.error, 'concurrency_conflict')
  c.eq('none: conflict actual version', conflict.json?.actual, 1)

  // delete event removes the row
  await call('POST', '/v1/streams/n1', { body: appendBody('n1', 1, 'NoteDeleted', {}), headers: T })
  const afterDel = await call('POST', '/v1/query/notes', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: delete removes row', afterDel.json?.rows?.length, 0)

  // deny-by-default: no uid → policy unsatisfiable → 403
  c.status('none: deny without uid', await call('POST', '/v1/query/notes', { body: {}, headers: T }), 403)
  // unknown projection → 404
  c.status('none: unknown projection 404', await call('POST', '/v1/query/nope', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } }), 404)
  // physical/underscore tables unreachable → 404
  c.status('none: _policies unreachable 404', await call('POST', '/v1/query/_policies', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } }), 404)
  // hostile query (SQL injection attempt in select) → 400
  c.status('none: hostile select 400', await call('POST', '/v1/query/notes', { body: { select: ['id; DROP TABLE read_notes'] }, headers: { ...T, 'X-Auth-UID': 'u1' } }), 400)

  // structured fold: a payload array/object stored via a mode-A upsert is
  // JSON-encoded server-side (the jsonCol counterpart), retrievable as text.
  await call('PUT', '/v1/projections', {
    body: { name: 'docs', columns: { tags: 'text', body: 'text' }, on: { DocSaved: { op: 'upsert', set: { tags: '$.tags', body: '$.body' } } } },
    headers: T,
  })
  await call('PUT', '/v1/policies', { body: { name: 'docs', role: '*' }, headers: T })
  const ds = await call('POST', '/v1/streams/d1', { body: appendBody('d1', 0, 'DocSaved', { tags: ['x', 'y'], body: 'hello' }), headers: T })
  c.eq('none: structured fold projected', ds.json?.projected, true)
  const dq = await call('POST', '/v1/query/docs', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: json array stored as text', dq.json?.rows?.[0]?.tags, '["x","y"]')

  // boolean columns: stored as 0/1 (same as integer), handed back over the
  // wire as JSON booleans. Absence stays null — unset is not false. Filtering
  // accepts a boolean on every operator, `in` included.
  await call('PUT', '/v1/projections', {
    body: {
      name: 'flags',
      columns: { owner: 'text', done: 'boolean' },
      on: {
        FlagSet: { op: 'upsert', set: { owner: '$.owner', done: '$.done' } },
        FlagFiled: { op: 'upsert', set: { owner: '$.owner' } },
      },
    },
    headers: T,
  })
  await call('PUT', '/v1/policies', { body: { name: 'flags', role: '*' }, headers: T })
  await call('POST', '/v1/streams/f1', { body: appendBody('f1', 0, 'FlagSet', { owner: 'u1', done: true }), headers: T })
  await call('POST', '/v1/streams/f2', { body: appendBody('f2', 0, 'FlagSet', { owner: 'u1', done: false }), headers: T })
  await call('POST', '/v1/streams/f3', { body: appendBody('f3', 0, 'FlagFiled', { owner: 'u1' }), headers: T })
  const fq = await call('POST', '/v1/query/flags', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.status('none: boolean column query', fq, 200)
  c.eq('none: boolean true round-trips', fq.json?.rows?.[0]?.done, true)
  c.eq('none: boolean false round-trips', fq.json?.rows?.[1]?.done, false)
  c.eq('none: unset boolean stays null', fq.json?.rows?.[2]?.done, null)
  const fEq = await call('POST', '/v1/query/flags', { body: { where: { done: { eq: true } } }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: boolean eq filters', fEq.json?.rows?.map((r) => r.id), ['f1'])
  const fIn = await call('POST', '/v1/query/flags', { body: { where: { done: { in: [true] } }, sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: boolean in filters', fIn.json?.rows?.map((r) => r.id), ['f1'])
  // inc reads the payload: a total is maintained by the fold, not by the app.
  // A literal still counts (note_stats above); a "$." path adds the number the
  // event carries, negatives included.
  await call('PUT', '/v1/projections', {
    body: {
      name: 'stock',
      columns: { on_hand: 'real', moves: 'integer' },
      on: { StockMoved: { op: 'upsert', inc: { on_hand: '$.quantity', moves: 1 } } },
    },
    headers: T,
  })
  await call('PUT', '/v1/policies', { body: { name: 'stock', role: '*' }, headers: T })
  await call('POST', '/v1/streams/sku1', { body: appendBody('sku1', 0, 'StockMoved', { quantity: 10 }), headers: T })
  const moveOut = await call('POST', '/v1/streams/sku1', { body: appendBody('sku1', 1, 'StockMoved', { quantity: -3 }), headers: T })
  c.eq('none: inc path projected', moveOut.json?.projected, true)
  const sq = await call('POST', '/v1/query/stock', { body: {}, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: inc resolves payload path', sq.json?.rows?.[0]?.on_hand, 7)
  c.eq('none: inc literal still counts', sq.json?.rows?.[0]?.moves, 2)

  // an explicit null is the app saying "no movement" — deliberate, counts as 0
  const nullMove = await call('POST', '/v1/streams/sku2', { body: appendBody('sku2', 0, 'StockMoved', { quantity: null }), headers: T })
  c.eq('none: inc explicit null projects', nullMove.json?.projected, true)
  const sq2 = await call('POST', '/v1/query/stock', { body: { where: { id: { eq: 'sku2' } } }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: inc explicit null counts as zero', sq2.json?.rows?.[0]?.on_hand, 0)

  // a field the definition names but the event does not carry is a definition
  // bug: the append still succeeds (log-first) and the view goes stale, rather
  // than a 0 that reads like a real total
  const missing = await call('POST', '/v1/streams/sku3', { body: appendBody('sku3', 0, 'StockMoved', { qty: 5 }), headers: T })
  c.status('none: append survives a failed fold', missing, 200)
  c.eq('none: unresolvable inc path → projected false', missing.json?.projected, false)
  const sq3 = await call('POST', '/v1/query/stock', { body: { where: { id: { eq: 'sku3' } } }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: failed fold leaves no row', sq3.json?.rows?.length, 0)

  // an inc value is a number or a "$." path — anything else is rejected when
  // the definition is registered, not when an event arrives
  c.status('none: malformed inc value 400', await call('PUT', '/v1/projections', {
    body: { name: 'badinc', columns: { n: 'integer' }, on: { Thing: { op: 'upsert', inc: { n: 'quantity' } } } },
    headers: T,
  }), 400)

  // a rebuild is the repair mechanism, so one event the current rules cannot
  // fold must not take the repair away from every event that can be: it is
  // skipped, counted and reported, never fatal
  const rbSkip = await call('POST', '/admin/rebuild', { body: { name: 'stock' }, headers: T })
  c.status('none: rebuild survives an unfoldable event', rbSkip, 200)
  c.eq('none: rebuild reports what it could not fold', rbSkip.json?.skipped, 1)
  const sq4 = await call('POST', '/v1/query/stock', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: rebuild still folded the good events', sq4.json?.rows?.map((r) => r.id), ['sku1', 'sku2'])

  // the row key is a rule: a total that spans streams. Movements live on order
  // and shipment streams; the row is the sku.
  await call('PUT', '/v1/projections', {
    body: {
      name: 'on_hand',
      columns: { qty: 'real', warehouse: 'text' },
      on: {
        StockMoved: { op: 'upsert', key: '$.sku', set: { warehouse: '$.warehouse' }, inc: { qty: '$.quantity' } },
        SkuDiscontinued: { op: 'delete', key: '$.sku' },
      },
    },
    headers: T,
  })
  await call('PUT', '/v1/policies', { body: { name: 'on_hand', role: '*' }, headers: T })
  const moveOn = (stream, ver, sku, quantity) =>
    call('POST', `/v1/streams/${stream}`, { body: appendBody(stream, ver, 'StockMoved', { sku, quantity, warehouse: 'w1' }), headers: T })
  await moveOn('order-1', 0, 'A1', 10)
  await moveOn('shipment-9', 0, 'A1', -3)
  await moveOn('order-1', 1, 'B2', 5)
  const kq = await call('POST', '/v1/query/on_hand', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: key groups rows across streams', kq.json?.rows?.map((r) => r.id), ['A1', 'B2'])
  c.eq('none: keyed total spans streams', kq.json?.rows?.[0]?.qty, 7)
  c.eq('none: one stream writes several keys', kq.json?.rows?.[1]?.qty, 5)

  // rebuild replays payload-keyed rows identically — the repair still works
  const kRb = await call('POST', '/admin/rebuild', { body: { name: 'on_hand' }, headers: T })
  c.status('none: rebuild keyed projection', kRb, 200)
  const kq2 = await call('POST', '/v1/query/on_hand', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: keyed rebuild is deterministic', kq2.json?.rows?.map((r) => [r.id, r.qty]), [['A1', 7], ['B2', 5]])

  // delete follows the same key, from a stream that never wrote the row
  await call('POST', '/v1/streams/catalog-7', { body: appendBody('catalog-7', 0, 'SkuDiscontinued', { sku: 'A1' }), headers: T })
  const kq3 = await call('POST', '/v1/query/on_hand', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: keyed delete removes the right row', kq3.json?.rows?.map((r) => r.id), ['B2'])

  // a key that does not resolve has no safe default: the append still lands,
  // the view goes stale, and no row is written under a borrowed identity
  const noKey = await call('POST', '/v1/streams/order-3', { body: appendBody('order-3', 0, 'StockMoved', { quantity: 1, warehouse: 'w1' }), headers: T })
  c.status('none: append survives an unresolvable key', noKey, 200)
  c.eq('none: unresolvable key → projected false', noKey.json?.projected, false)
  const kq4 = await call('POST', '/v1/query/on_hand', { body: { sort: ['id'] }, headers: { ...T, 'X-Auth-UID': 'u1' } })
  c.eq('none: unresolvable key writes no row', kq4.json?.rows?.map((r) => r.id), ['B2'])

  // one projection, one identity scheme
  c.status('none: mixed keying 400', await call('PUT', '/v1/projections', {
    body: { name: 'mixed', columns: { n: 'integer' }, on: { Thing: { op: 'upsert', key: '$.sku', inc: { n: 1 } }, ThingGone: { op: 'delete' } } },
    headers: T,
  }), 400)
  c.status('none: key must be a payload path 400', await call('PUT', '/v1/projections', {
    body: { name: 'badkey', columns: { n: 'integer' }, on: { Thing: { op: 'upsert', key: 'sku', inc: { n: 1 } } } },
    headers: T,
  }), 400)

  // client-supplied event id: honored verbatim; invalid id → 400
  const cid = '01920000-0000-7000-8000-000000000abc'
  const withId = await call('POST', '/v1/streams/cid1', { body: { expectedVersion: 0, events: [{ id: cid, type: 'NoteAdded', streamId: 'cid1', actor: 't', payload: { owner: 'u1', text: 'x', createdAt: 1 } }] }, headers: T })
  c.eq('none: client-supplied id honored', withId.json?.events?.[0]?.id, cid)
  // a client-supplied id is an idempotency key (#17): the same append again
  // returns the original result and writes nothing; any other use of the id
  // is duplicate_event, and concurrency_conflict keeps meaning "stream moved"
  const cidBody = { expectedVersion: 0, events: [{ id: cid, type: 'NoteAdded', streamId: 'cid1', actor: 't', payload: { owner: 'u1', text: 'x', createdAt: 1 } }] }
  const retry = await call('POST', '/v1/streams/cid1', { body: cidBody, headers: T })
  c.status('none: retry of a landed append 200', retry, 200)
  c.eq('none: retry returns the stored event', [retry.json?.events?.[0]?.globalSeq, retry.json?.version, retry.json?.replayed], [withId.json?.events?.[0]?.globalSeq, 1, true])
  c.eq('none: first append is not marked replayed', withId.json?.replayed, undefined)
  c.eq('none: retry wrote nothing', (await call('GET', '/v1/streams/cid1/version', { headers: T })).json?.version, 1)
  const dupPayload = await call('POST', '/v1/streams/cid1', { body: { expectedVersion: 0, events: [{ ...cidBody.events[0], payload: { owner: 'u1', text: 'other', createdAt: 1 } }] }, headers: T })
  c.eq('none: same id, other payload → 409 duplicate_event', [dupPayload.status, dupPayload.json?.error, dupPayload.json?.id], [409, 'duplicate_event', cid])
  const dupTenant = await call('POST', '/v1/streams/cid1', { body: cidBody, headers: { 'X-Tenant-ID': 't2' } })
  c.eq('none: id of another tenant → 409 duplicate_event', [dupTenant.status, dupTenant.json?.error], [409, 'duplicate_event'])
  const moved = await call('POST', '/v1/streams/cid1', { body: { expectedVersion: 0, events: [{ ...cidBody.events[0], id: '01920000-0000-7000-8000-000000000abd' }] }, headers: T })
  c.eq('none: new id on a moved stream is still concurrency_conflict', [moved.status, moved.json?.error, moved.json?.actual], [409, 'concurrency_conflict', 1])
  c.status('none: invalid client id 400', await call('POST', '/v1/streams/cid2', { body: { expectedVersion: 0, events: [{ id: 'not-a-uuid', type: 'NoteAdded', streamId: 'cid2', actor: 't', payload: {} }] }, headers: T }), 400)

  // stream_type: fixed by first append; category filter; conflict → 400
  const typedBody = (sid, ver, type, payload) => ({ streamType: 'note', ...appendBody(sid, ver, type, payload) })
  const st = await call('POST', '/v1/streams/st1', { body: typedBody('st1', 0, 'NoteAdded', { owner: 'u1', text: 's', createdAt: 5 }), headers: T })
  c.status('none: typed append', st, 200)
  c.eq('none: streamType stored on event', st.json?.events?.[0]?.streamType, 'note')
  // category read: only 'note' streams
  const cat = await call('GET', '/v1/events?type=note', { headers: T })
  c.ok('none: category filter matches', Array.isArray(cat.json) && cat.json.length >= 1 && cat.json.every((e) => e.streamType === 'note'))
  const catNone = await call('GET', '/v1/events?type=ghost', { headers: T })
  c.eq('none: category filter empty for unknown type', catNone.json?.length, 0)
  // conflicting type on an existing stream → 400
  c.status('none: streamType conflict 400', await call('POST', '/v1/streams/st1', { body: { streamType: 'other', ...appendBody('st1', 1, 'NoteAdded', { owner: 'u1', text: 'x', createdAt: 6 }) }, headers: T }), 400)
  // untyped appends still work (back-compat) and read limit param honored
  const lim = await call('GET', '/v1/events?limit=1', { headers: T })
  c.eq('none: read limit honored', lim.json?.length, 1)

  // missing tenant → 400
  c.status('none: missing tenant 400', await call('GET', '/v1/events', {}), 400)

  // tenant isolation: t2 sees nothing t1 wrote
  await call('POST', '/v1/streams/a1', { body: appendBody('a1', 0, 'NoteAdded', { owner: 'z', text: 'x', createdAt: 1 }), headers: T })
  const t2 = await call('GET', '/v1/events', { headers: { 'X-Tenant-ID': 't2' } })
  c.eq('none: tenant isolation', t2.json?.length, 0)

  // rebuild replays the whole tenant log
  const rb = await call('POST', '/admin/rebuild', { body: {}, headers: T })
  c.status('none: rebuild', rb, 200)
  c.ok('none: rebuild rebuiltFrom > 0', (rb.json?.rebuiltFrom ?? 0) > 0)

  // definitions are shared by every tenant (ADR-016): one registered or
  // changed by tenant t1 reaches the view of tenant t3, history included.
  const T3 = { 'X-Tenant-ID': 't3' }
  await call('POST', '/v1/streams/m1', { body: appendBody('m1', 0, 'MemberJoined', { name: 'Ada', team: 'core' }), headers: T3 })
  const MEMBERS = { name: 'members', columns: { name: 'text' }, on: { MemberJoined: { op: 'upsert', set: { name: '$.name' } } } }
  const mreg = await call('PUT', '/v1/projections', { body: MEMBERS, headers: T })
  c.eq('none: new definition rebuilds the calling tenant only from its own log', mreg.json?.rebuiltFrom, (await call('GET', '/v1/events', { headers: T })).json?.length)
  await call('PUT', '/v1/policies', { body: { name: 'members', role: '*' }, headers: T })
  const m1 = await call('POST', '/v1/query/members', { body: {}, headers: T3 })
  c.eq("none: new definition covers another tenant's history", m1.json?.rows?.map((r) => r.name), ['Ada'])
  c.eq('none: same definition again rebuilds nothing', (await call('PUT', '/v1/projections', { body: MEMBERS, headers: T })).json?.rebuiltFrom, 0)
  await call('PUT', '/v1/projections', { body: { ...MEMBERS, columns: { name: 'text', team: 'text' }, on: { MemberJoined: { op: 'upsert', set: { name: '$.name', team: '$.team' } } } }, headers: T })
  const m2 = await call('POST', '/v1/query/members', { body: {}, headers: T3 })
  c.eq("none: changed definition reaches another tenant's view", m2.json?.rows?.map((r) => r.team), ['core'])

  // numbers are kept as sent (#10, ADR-018): past 2^53 a float64 is another
  // number. Everything here is raw text; JSON.parse would round it again.
  const BIG = '9007199254740993'
  await call('PUT', '/v1/projections', { headers: T, body: { name: 'bigs', columns: { n: 'integer', t: 'text', total: 'integer' },
    on: { BigSeen: { op: 'upsert', key: '$.n', set: { n: '$.n', t: '$.n' }, inc: { total: '$.n' } } } } })
  await call('PUT', '/v1/policies', { body: { name: 'bigs', role: '*' }, headers: T })
  const bigApp = await call('POST', '/v1/streams/big1', { headers: T,
    raw: `{"expectedVersion":0,"events":[{"type":"BigSeen","streamId":"big1","actor":"t","payload":{"n":${BIG}},"metadata":{"trace":${BIG}}},{"type":"BigSeen","streamId":"big1","actor":"t","payload":{"n":9007199254740992}}]}` })
  c.ok('none: append answers with the number as sent', bigApp.status === 200 && bigApp.text.includes(`"n":${BIG}`) && bigApp.text.includes(`"trace":${BIG}`))
  c.ok('none: the log keeps the number as sent', (await call('GET', '/v1/streams/big1', { headers: T })).text.includes(`"payload":{"n":${BIG}}`))
  const bigRows = (await call('POST', '/v1/query/bigs', { headers: T, raw: `{"where":{"n":{"eq":${BIG}}}}` })).text
  c.ok('none: integer column, text column and key hold it exactly', bigRows.includes(`"id":"${BIG}"`) && bigRows.includes(`"n":${BIG}`) && bigRows.includes(`"t":"${BIG}"`) && bigRows.includes(`"total":${BIG}`))
  c.ok('none: a filter matches the exact number only', !bigRows.includes('9007199254740992'))
  const bigSkip = await call('POST', '/v1/streams/big2', { headers: T,
    raw: `{"expectedVersion":0,"events":[{"type":"BigSeen","streamId":"big2","actor":"t","payload":{"n":123456789012345678901234567890}}]}` })
  c.ok('none: an integer the column cannot hold is skipped, not rounded', bigSkip.status === 200 && bigSkip.text.includes('"projected":false') && bigSkip.text.includes('"n":123456789012345678901234567890'))

  // a body over the limit is refused, not read (#18): 8 MiB for an append by
  // default (MAX_BODY_BYTES), 1 MiB for everything else
  const bigAppend = await call('POST', '/v1/streams/toolarge', { headers: T,
    raw: `{"expectedVersion":0,"events":[{"type":"NoteAdded","streamId":"toolarge","actor":"t","payload":{"text":"${'x'.repeat(8 * 1024 * 1024)}"}}]}` })
  c.eq('none: append body over the limit → 413 body_too_large', [bigAppend.status, bigAppend.json?.error, bigAppend.json?.limit], [413, 'body_too_large', 8 * 1024 * 1024])
  c.eq('none: the refused append wrote nothing', (await call('GET', '/v1/streams/toolarge/version', { headers: T })).json?.version, 0)
  const bigQuery = await call('POST', '/v1/query/notes', { headers: T, raw: `{"pad":"${'x'.repeat(1024 * 1024)}"}` })
  c.eq('none: query body over 1 MiB → 413 body_too_large', [bigQuery.status, bigQuery.json?.error], [413, 'body_too_large'])

  // a projection may not fold into the log or a system table: a rebuild
  // deletes the tenant's rows from its table
  const logBefore = (await call('GET', '/v1/events', { headers: T })).json?.length
  const onLog = await call('PUT', '/v1/projections', { body: { ...MEMBERS, name: 'grab', table: 'events' }, headers: T })
  c.status('none: table events is refused', onLog, 400)
  c.eq('none: the log is untouched by the refused definition', (await call('GET', '/v1/events', { headers: T })).json?.length, logBefore)
  c.status("none: another projection's table is refused",
    await call('PUT', '/v1/projections', { body: { ...MEMBERS, name: 'grab', table: 'read_members' }, headers: T }), 400)

  // stream read + version
  const ver = await call('GET', '/v1/streams/a1/version', { headers: T })
  c.eq('none: stream version', ver.json?.version, 1)
  const hist = await call('GET', '/v1/streams/a1', { headers: T })
  c.eq('none: stream history length', hist.json?.length, 1)
  c.eq('none: stored event has globalSeq', typeof hist.json?.[0]?.globalSeq, 'number')
  c.eq('none: stored event actor preserved', hist.json?.[0]?.actor, 'tester')
  // event id is a UUIDv7 — version nibble (first char of the 3rd group) is '7'
  const eid = hist.json?.[0]?.id ?? ''
  c.ok('none: event id is uuidv7', /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(eid), `id=${eid}`)

  // every answer names its request: the caller's X-Request-Id, or a new one
  const kept = await call('GET', '/v1/streams/a1/version', { headers: { ...T, 'X-Request-Id': 'conf-req-0001' } })
  c.eq('none: X-Request-Id is echoed', kept.headers.get('x-request-id'), 'conf-req-0001')
  const minted = await call('GET', '/v1/streams/a1/version', { headers: { ...T, 'X-Request-Id': 'not an id' } })
  const mid = minted.headers.get('x-request-id') ?? ''
  c.ok('none: a missing or malformed X-Request-Id is replaced', /^[A-Za-z0-9._-]{8,128}$/.test(mid), `id=${mid}`)

  // /metrics: Prometheus text, counts by route, never a tenant
  const m = await call('GET', '/metrics')
  c.status('none: GET /metrics', m, 200)
  c.ok('none: /metrics is Prometheus text', (m.headers.get('content-type') ?? '').startsWith('text/plain'), m.headers.get('content-type'))
  const appended = Number(/^foldbase_events_appended_total (\S+)$/m.exec(m.text)?.[1])
  c.ok('none: /metrics counts appended events', appended >= 1, `foldbase_events_appended_total=${appended}`)
  c.ok('none: /metrics counts requests by route',
    /^http_server_request_duration_seconds_count\{http_request_method="POST",http_route="\/v1\/streams\/\{streamId\}",http_response_status_code="200"\} [1-9]/m.test(m.text))
  c.ok('none: /metrics names no tenant and no stream', !/tenant=|"t1"|\/streams\/a1/.test(m.text))
}

// ── SUITE 2: service-jwt mode (ADR-002/003/004) ──────────────────────────────
async function suiteServiceJwt(call, c) {
  // no token → 401
  c.status('svc: no token 401', await call('GET', '/v1/events', { headers: { 'X-Tenant-ID': 'acme' } }), 401)
  // /metrics is open like /healthz (no tenant, no data), and a refusal still names its request
  c.status('svc: /metrics needs no token', await call('GET', '/metrics'), 200)
  const refused = await call('GET', '/v1/events', { headers: { 'X-Tenant-ID': 'acme', 'X-Request-Id': 'conf-req-0002' } })
  c.eq('svc: a 401 echoes X-Request-Id', refused.headers.get('x-request-id'), 'conf-req-0002')
  // wrong secret → 401
  const forged = signJwt({ sub: 'x', type: 'service' }, 'wrong-secret-wrong-secret-wrong!')
  c.status('svc: forged token 401', await call('GET', '/v1/events', { headers: { Authorization: `Bearer ${forged}`, 'X-Tenant-ID': 'acme' } }), 401)
  // user token rejected outright in service-jwt mode → 401
  c.status('svc: user token rejected 401', await call('GET', '/v1/events', { headers: { Authorization: `Bearer ${usr('acme')}`, 'X-Tenant-ID': 'acme' } }), 401)

  // service token WITHOUT X-Tenant-ID → 400 (ADR-004: no default tenant)
  c.status('svc: no tenant header 400', await call('GET', '/v1/events', { headers: { Authorization: `Bearer ${svc()}` } }), 400)

  const A = { Authorization: `Bearer ${svc()}`, 'X-Tenant-ID': 'acme' }
  // control plane with service token → ok
  c.status('svc: control-plane PUT projection', await call('PUT', '/v1/projections', { body: NOTES_DEF, headers: A }), 200)
  c.status('svc: control-plane PUT policy', await call('PUT', '/v1/policies', { body: NOTES_POLICY, headers: A }), 200)
  // append with service token
  const ap = await call('POST', '/v1/streams/n1', { body: appendBody('n1', 0, 'NoteAdded', { owner: 'u1', text: 'hi', createdAt: 1 }), headers: A })
  c.status('svc: append', ap, 200)
  // query with forwarded X-Auth-UID (trusted-caller)
  const q = await call('POST', '/v1/query/notes', { body: {}, headers: { ...A, 'X-Auth-UID': 'u1' } })
  c.eq('svc: forwarded auth query', q.json?.rows?.length, 1)

  // org_id pinning: token pinned to acme, header says evil → 403
  const pinned = { Authorization: `Bearer ${svc({ org_id: 'acme' })}`, 'X-Tenant-ID': 'evil' }
  c.status('svc: pin mismatch 403', await call('GET', '/v1/events', { headers: pinned }), 403)
  // pinned + matching header → ok
  const pinnedOk = { Authorization: `Bearer ${svc({ org_id: 'acme' })}`, 'X-Tenant-ID': 'acme' }
  c.status('svc: pin match ok', await call('GET', '/v1/events', { headers: pinnedOk }), 200)
  // a pinned token acts for one tenant; definitions belong to all (ADR-016)
  c.status('svc: pinned token cannot PUT projection', await call('PUT', '/v1/projections', { body: NOTES_DEF, headers: pinnedOk }), 403)
  c.status('svc: pinned token cannot PUT policy', await call('PUT', '/v1/policies', { body: NOTES_POLICY, headers: pinnedOk }), 403)
  c.status('svc: pinned token cannot reload definitions', await call('POST', '/admin/reload', { body: {}, headers: pinnedOk }), 403)
  c.status('svc: pinned token may rebuild its own tenant', await call('POST', '/admin/rebuild', { body: {}, headers: pinnedOk }), 200)

  // spoof isolation: append under acme while spoofing header is impossible now
  // (header IS the selector for service tokens, so we verify cross-tenant isolation instead)
  const B = { Authorization: `Bearer ${svc()}`, 'X-Tenant-ID': 'other' }
  const otherEvents = await call('GET', '/v1/events', { headers: B })
  c.eq('svc: cross-tenant isolation', otherEvents.json?.length, 0)
}

// ── SUITE 3: user-jwt mode (ADR-003/004/005) ─────────────────────────────────
async function suiteUserJwt(call, c) {
  // bootstrap definitions with a service token (control plane)
  const S = { Authorization: `Bearer ${svc()}`, 'X-Tenant-ID': 'acme' }
  await call('PUT', '/v1/projections', { body: NOTES_DEF, headers: S })
  await call('PUT', '/v1/policies', { body: NOTES_POLICY, headers: S })
  // service also seeds an all-rows policy for its own role (ADR-005: no bypass)
  await call('PUT', '/v1/policies', { body: { name: 'notes', role: 'service' }, headers: S })
  await call('POST', '/v1/streams/n1', { body: appendBody('n1', 0, 'NoteAdded', { owner: 'u1', text: 'mine', createdAt: 1 }), headers: S })
  await call('POST', '/v1/streams/n2', { body: appendBody('n2', 0, 'NoteAdded', { owner: 'u2', text: 'theirs', createdAt: 2 }), headers: S })

  // user token: tenant from org_id, identity from claims — sees only own row
  const U = { Authorization: `Bearer ${usr('acme', { sub: 'u1' })}` }
  const q = await call('POST', '/v1/query/notes', { body: {}, headers: U })
  c.status('user: query ok', q, 200)
  c.eq('user: policy scopes to claim uid', q.json?.rows?.length, 1)
  c.eq('user: sees own row', q.json?.rows?.[0]?.owner, 'u1')

  // X-Auth-UID header is IGNORED for user tokens (spoof attempt to see u2's row)
  const spoof = await call('POST', '/v1/query/notes', { body: {}, headers: { ...U, 'X-Auth-UID': 'u2' } })
  c.eq('user: X-Auth-UID ignored', spoof.json?.rows?.[0]?.owner, 'u1')

  // X-Tenant-ID header is IGNORED for user tokens
  const spoofT = await call('POST', '/v1/query/notes', { body: {}, headers: { ...U, 'X-Tenant-ID': 'other' } })
  c.eq('user: X-Tenant-ID ignored', spoofT.json?.rows?.length, 1)

  // user token append → 403 (query-only in v1, ADR-005)
  c.status('user: append forbidden 403', await call('POST', '/v1/streams/x', { body: appendBody('x', 0, 'NoteAdded', { owner: 'u1', text: 'no', createdAt: 1 }), headers: U }), 403)
  // user token control plane → 403 (ADR-003)
  c.status('user: control-plane forbidden 403', await call('PUT', '/v1/projections', { body: STATS_DEF, headers: U }), 403)
  // the raw log is for service tokens: policies cover queries, not the log (ADR-005)
  for (const [what, path] of [
    ['read all', '/v1/events'],
    ['read stream', '/v1/streams/n2'],
    ['by correlation', '/v1/events/by-correlation/any'],
    ['stream version', '/v1/streams/n2/version'],
  ]) {
    c.status(`user: ${what} forbidden 403`, await call('GET', path, { headers: U }), 403)
    c.status(`user: ${what} with a service token ok`, await call('GET', path, { headers: S }), 200)
  }

  // service role policy: service reading WITHOUT end-user context sees all rows
  const svcRead = await call('POST', '/v1/query/notes', { body: {}, headers: { ...S, 'X-Auth-Role': 'service' } })
  c.eq('user: service role policy sees all', svcRead.json?.rows?.length, 2)

  // no token → 401
  c.status('user: no token 401', await call('POST', '/v1/query/notes', { body: {} }), 401)
}

// ── SUITE 4: JWKS (ADR 0013) — ES256 from auth-service beside HS256 ─────────
async function suiteJwks(call, c, { jwks }) {
  const T = (tok) => ({ Authorization: `Bearer ${tok}`, 'X-Tenant-ID': 'acme' })
  const get = (tok) => call('GET', '/v1/events', { headers: T(tok) })
  const svcClaims = { sub: 'billing', type: 'service' }

  c.status('jwks: ES256 service token ok', await get(jwks.sign(svcClaims)), 200)
  c.status('jwks: HS256 service token still ok', await get(svc()), 200)
  c.status('jwks: aud array containing foldbase ok', await get(jwks.sign({ ...svcClaims, aud: ['realm', 'foldbase'] })), 200)
  c.status('jwks: wrong aud 401', await get(jwks.sign({ ...svcClaims, aud: 'integrations-vault' })), 401)
  c.status('jwks: wrong iss 401', await get(jwks.sign({ ...svcClaims, iss: 'http://evil' })), 401)
  c.status('jwks: expired 401', await get(jwks.sign(svcClaims, { ttl: -120 })), 401)
  c.status('jwks: unknown kid 401', await get(jwks.sign(svcClaims, { kid: 'nope' })), 401)
  c.status('jwks: alg none 401', await get(jwks.sign(svcClaims).replace(/^[^.]+/, Buffer.from('{"alg":"none","kid":"k1"}').toString('base64url'))), 401)
  c.status('jwks: HS256 signed with the public key 401', await get(signHs256With(jwks.publicBytes, svcClaims)), 401)

  // capabilities and tenant rules are unchanged for JWKS tokens
  const A = T(jwks.sign(svcClaims))
  c.status('jwks: control plane with ES256 service token', await call('PUT', '/v1/projections', { body: NOTES_DEF, headers: A }), 200)
  const ap = await call('POST', '/v1/streams/n1', { body: appendBody('n1', 0, 'NoteAdded', { owner: 'u1', text: 'hi', createdAt: 1 }), headers: A })
  c.eq('jwks: append stamps writtenBy from sub', ap.json?.events?.[0]?.metadata?.writtenBy, 'billing')
  c.status('jwks: org_id pin mismatch 403', await call('GET', '/v1/events', { headers: { Authorization: `Bearer ${jwks.sign({ ...svcClaims, org_id: 'acme' })}`, 'X-Tenant-ID': 'evil' } }), 403)
  c.status('jwks: user token rejected in service-jwt 401', await get(jwks.sign({ sub: 'u1', type: 'user', org_id: 'acme' })), 401)

  // auth unreachable after the first fetch: cached keys keep serving
  jwks.state.down = true
  c.status('jwks: cached key serves while auth is down', await get(jwks.sign(svcClaims)), 200)
  jwks.state.down = false
}

async function suiteJwksRequired(call, c, { jwks }) {
  const T = (tok) => ({ Authorization: `Bearer ${tok}`, 'X-Tenant-ID': 'acme' })
  c.status('jwks-required: HS256 refused 401', await call('GET', '/v1/events', { headers: T(svc()) }), 401)
  c.status('jwks-required: ES256 ok', await call('GET', '/v1/events', { headers: T(jwks.sign({ sub: 'billing', type: 'service' })) }), 200)
}

// ── SUITE 5: fail-closed boot (ADR-002) ───────────────────────────────────────
// This one is checked by the runner (boot expected to FAIL), see main().

const SUITES = [
  { name: 'none', env: { FOLDBASE_AUTH: 'none' }, run: suiteNone },
  { name: 'service-jwt', env: { FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWT_SECRET: SECRET }, run: suiteServiceJwt },
  { name: 'user-jwt', env: { FOLDBASE_AUTH: 'user-jwt', FOLDBASE_JWT_SECRET: SECRET }, run: suiteUserJwt },
  {
    name: 'jwks',
    env: ({ jwks }) => ({ FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWT_SECRET: SECRET, FOLDBASE_JWKS_URI: jwks.uri, FOLDBASE_JWT_ISSUER: jwks.issuer }),
    run: suiteJwks,
  },
  {
    name: 'jwks-required',
    env: ({ jwks }) => ({ FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWT_SECRET: SECRET, FOLDBASE_JWKS_URI: jwks.uri, FOLDBASE_JWT_ISSUER: jwks.issuer, FOLDBASE_REQUIRE_JWKS: '1' }),
    run: suiteJwksRequired,
  },
]

// ── runner ────────────────────────────────────────────────────────────────────
function parseArgs() {
  const a = process.argv.slice(2)
  const out = { cmd: 'node dist/index.js', dir: '.' }
  for (let i = 0; i < a.length; i++) {
    if (a[i] === '--cmd') out.cmd = a[++i]
    else if (a[i] === '--dir') out.dir = a[++i]
  }
  return out
}

async function main() {
  const { cmd, dir } = parseArgs()
  console.log(`\n▶ conformance: ${cmd}  (cwd ${dir})\n`)
  const all = []
  const ctx = { jwks: await startJwks() }

  for (const suite of SUITES) {
    let server
    const c = makeChecker(suite.name)
    try {
      resetDb() // fresh DB per suite (no-op for :memory:)
      const env = typeof suite.env === 'function' ? suite.env(ctx) : suite.env
      server = await bootServer({ cmd, dir, env })
    } catch (err) {
      c.ok(`boot (${suite.name})`, false, String(err.message))
      all.push(...c.results)
      continue
    }
    try {
      await suite.run(client(server.base), c, ctx)
    } catch (err) {
      c.ok(`suite threw (${suite.name})`, false, String(err.stack || err))
    } finally {
      await server.stop()
    }
    all.push(...c.results)
  }

  // fail-closed: service-jwt with NO secret must refuse to boot (ADR-002)
  {
    const c = makeChecker('fail-closed')
    let booted = false
    try {
      const s = await bootServer({ cmd, dir, env: { FOLDBASE_AUTH: 'service-jwt' } })
      booted = true
      await s.stop()
    } catch {
      /* expected */
    }
    c.ok('fail-closed: service-jwt without secret refuses boot', booted === false, 'server booted despite missing secret')
    // ADR 0013: requiring JWKS without a JWKS URI, or a JWKS URI without an issuer, refuses to boot
    for (const [name, env] of [
      ['FOLDBASE_REQUIRE_JWKS=1 without FOLDBASE_JWKS_URI', { FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWT_SECRET: SECRET, FOLDBASE_REQUIRE_JWKS: '1' }],
      ['FOLDBASE_JWKS_URI without FOLDBASE_JWT_ISSUER', { FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWKS_URI: ctx.jwks.uri }],
    ]) {
      let up = false
      try {
        const s = await bootServer({ cmd, dir, env })
        up = true
        await s.stop()
      } catch {
        /* expected */
      }
      c.ok(`fail-closed: ${name} refuses boot`, up === false, 'server booted')
    }
    // Deprecated but kept in 0.6.x: a bare JWT_SECRET still boots service-jwt and
    // verifies HS256 tokens, with a boot warning that never shows the value.
    {
      let s
      try {
        s = await bootServer({ cmd, dir, env: { FOLDBASE_AUTH: 'service-jwt', FOLDBASE_JWT_SECRET: '', JWT_SECRET: SECRET } })
        const r = await client(s.base)('GET', '/v1/events', { headers: { Authorization: `Bearer ${svc()}`, 'X-Tenant-ID': 'acme' } })
        c.status('deprecated: bare JWT_SECRET still verifies HS256', r, 200)
        const log = s.log()
        c.ok('deprecated: boot warns to rename JWT_SECRET', /deprecated/i.test(log) && log.includes('FOLDBASE_JWT_SECRET'), log)
        c.ok('deprecated: boot log never shows the secret', !log.includes(SECRET), 'secret value in the log')
      } catch (err) {
        c.ok('deprecated: bare JWT_SECRET boots', false, String(err.message))
      } finally {
        await s?.stop()
      }
    }
    all.push(...c.results)
  }
  await ctx.jwks.close()

  // report
  const pass = all.filter((r) => r.pass).length
  const fail = all.filter((r) => !r.pass)
  let cur = ''
  for (const r of all) {
    if (r.suite !== cur) {
      cur = r.suite
      console.log(`\n  ── ${cur} ──`)
    }
    console.log(`  ${r.pass ? '✓' : '✗'} ${r.name}${r.pass ? '' : `\n      ${r.detail}`}`)
  }
  console.log(`\n${fail.length === 0 ? '✅' : '❌'} ${pass}/${all.length} checks passed\n`)
  process.exit(fail.length === 0 ? 0 : 1)
}

main().catch((e) => {
  console.error(e)
  process.exit(1)
})
