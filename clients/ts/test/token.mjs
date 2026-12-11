// Token source (ADR 0013): `token` may be a string or a function called per
// request and per subscribe reconnect. Server-free: an injected fetch records
// the Authorization header of every request.
// Run: node --import tsx test/token.mjs
import { FoldBase } from '../src/index.ts'

let failed = 0
const check = (name, cond, detail = '') => {
  console.log(`  ${cond ? '✓' : '✗'} ${name}${cond ? '' : `\n      ${detail}`}`)
  if (!cond) failed++
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

/** A fetch that answers JSON for calls and a short SSE stream for /v1/subscribe. */
function fakeFetch() {
  const seen = []
  const fn = async (url, init = {}) => {
    const auth = init.headers?.['Authorization']
    seen.push({ url: String(url), auth, lastEventId: init.headers?.['Last-Event-ID'] })
    if (String(url).includes('/v1/subscribe')) {
      const n = seen.filter((s) => s.url.includes('/v1/subscribe')).length
      const body = new ReadableStream({
        start(c) {
          // one event, then the server ends the stream (as on a restart) → client reconnects
          c.enqueue(new TextEncoder().encode(`id: ${n}\ndata: ${JSON.stringify({ globalSeq: n, type: 'X' })}\n\n`))
          c.close()
        },
      })
      return new Response(body, { status: 200, headers: { 'content-type': 'text/event-stream' } })
    }
    return new Response(JSON.stringify({ version: 0 }), { status: 200, headers: { 'content-type': 'application/json' } })
  }
  return { fn, seen }
}

console.log('\n▶ TS client token source\n')

// 1. a plain string keeps working
{
  const f = fakeFetch()
  const fb = new FoldBase({ baseUrl: 'http://fb', token: 'static-token', tenant: 'acme', fetch: f.fn })
  await fb.streamVersion('s1')
  await fb.streamVersion('s1')
  check('string token sent as Bearer', f.seen.every((s) => s.auth === 'Bearer static-token'), JSON.stringify(f.seen))
}

// 2. a sync function is called per request
{
  const f = fakeFetch()
  let n = 0
  const fb = new FoldBase({ baseUrl: 'http://fb', token: () => `sync-${++n}`, tenant: 'acme', fetch: f.fn })
  await fb.streamVersion('s1')
  await fb.readAll()
  await fb.withTenant('globex').streamVersion('s2') // derived clients keep the source
  check('sync function called once per request', n === 3, `calls=${n}`)
  check('each request carries the fresh token', f.seen.map((s) => s.auth).join(',') === 'Bearer sync-1,Bearer sync-2,Bearer sync-3', JSON.stringify(f.seen))
}

// 3. an async function is awaited per request
{
  const f = fakeFetch()
  let n = 0
  const fb = new FoldBase({
    baseUrl: 'http://fb',
    token: async () => { await sleep(5); return `async-${++n}` },
    tenant: 'acme',
    fetch: f.fn,
  })
  await Promise.all([fb.streamVersion('a'), fb.streamVersion('b')])
  check('async function awaited per request', n === 2 && f.seen.every((s) => /^Bearer async-[12]$/.test(s.auth)), JSON.stringify(f.seen))
}

// 4. an empty result sends no Authorization header (none-mode dev)
{
  const f = fakeFetch()
  const fb = new FoldBase({ baseUrl: 'http://fb', token: () => '', tenant: 'acme', fetch: f.fn })
  await fb.streamVersion('s1')
  check('empty token → no Authorization header', f.seen[0].auth === undefined)
}

// 5. a failing token source fails the call (no request is sent)
{
  const f = fakeFetch()
  const fb = new FoldBase({ baseUrl: 'http://fb', token: async () => { throw new Error('auth unreachable') }, tenant: 'acme', fetch: f.fn })
  let err
  try { await fb.streamVersion('s1') } catch (e) { err = e }
  check('token source error rejects the call', err?.message === 'auth unreachable' && f.seen.length === 0, String(err))
}

// 6. subscribe asks the function again on every reconnect
{
  const f = fakeFetch()
  let n = 0
  const fb = new FoldBase({ baseUrl: 'http://fb', token: () => `sub-${++n}`, tenant: 'acme', fetch: f.fn })
  const got = []
  const sub = fb.subscribe({ type: 'X' }, (e) => got.push(e))
  // first connect at once, reconnect after the client's 1s backoff
  for (let i = 0; i < 40 && f.seen.length < 2; i++) await sleep(100)
  sub.close()
  const subs = f.seen.filter((s) => s.url.includes('/v1/subscribe'))
  check('subscribe reconnected', subs.length >= 2, `connects=${subs.length}`)
  check('each (re)connect carries a fresh token', subs[0]?.auth === 'Bearer sub-1' && subs[1]?.auth === 'Bearer sub-2', JSON.stringify(subs))
  check('reconnect resumes from the last id', subs[1]?.lastEventId === '1', JSON.stringify(subs))
  check('events delivered across the reconnect', got.length >= 2)
}

// 7. subscribe: a failing token source goes to onError and retries
{
  const f = fakeFetch()
  let n = 0
  const errors = []
  const fb = new FoldBase({
    baseUrl: 'http://fb',
    token: () => { n++; if (n === 1) throw new Error('auth down'); return 'ok-token' },
    tenant: 'acme',
    fetch: f.fn,
  })
  const sub = fb.subscribe({}, () => {}, (e) => errors.push(e))
  for (let i = 0; i < 40 && f.seen.length < 1; i++) await sleep(100)
  sub.close()
  check('token error reported to onError', errors[0]?.message === 'auth down', String(errors[0]))
  check('then retried with a fresh token', f.seen[0]?.auth === 'Bearer ok-token', JSON.stringify(f.seen))
}

console.log(`\n${failed === 0 ? '✅' : '❌'} TS token source ${failed === 0 ? 'passed' : failed + ' failed'}\n`)
process.exit(failed === 0 ? 0 : 1)
