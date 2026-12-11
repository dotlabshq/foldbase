// End-to-end ADR 0013: the Go binary verifies ES256 tokens through a JWKS (a
// stand-in for auth-service's /.well-known/jwks.json), the TS client renews
// its token through a token function, and an open SSE stream outlives its
// token. Needs the Go binary: `just build-go`.
// Run: node --import tsx test/jwks.mjs
import { createServer } from 'node:http'
import { generateKeyPairSync, sign as cryptoSign } from 'node:crypto'
import { resolve, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { bootServer, signJwt } from '../../../conformance/harness.mjs'
import { FoldBase, FoldBaseError } from '../src/index.ts'

const here = dirname(fileURLToPath(import.meta.url))
const ISS = 'http://auth.test'
const SECRET = 'ts-jwks-hs256-secret-32-chars-minimum!'
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

let failed = 0
const check = (name, cond, detail = '') => {
  console.log(`  ${cond ? '✓' : '✗'} ${name}${cond ? '' : `\n      ${detail}`}`)
  if (!cond) failed++
}

// ── a stand-in auth: one ES256 key, served as JWKS ─────────────────────────────
const { privateKey, publicKey } = generateKeyPairSync('ec', { namedCurve: 'P-256' })
const jwk = { ...publicKey.export({ format: 'jwk' }), kid: 'k1', alg: 'ES256', use: 'sig' }
let jwksHits = 0
const jwks = createServer((req, res) => {
  jwksHits++
  res.setHeader('content-type', 'application/json')
  res.end(JSON.stringify({ keys: [jwk] }))
})
await new Promise((r) => jwks.listen(0, '127.0.0.1', r))
const jwksUri = `http://127.0.0.1:${jwks.address().port}/.well-known/jwks.json`

const b64u = (s) => Buffer.from(s).toString('base64url')
function es256(claims, { ttl = 300, kid = 'k1' } = {}) {
  const now = Math.floor(Date.now() / 1000)
  const h = b64u(JSON.stringify({ alg: 'ES256', typ: 'JWT', kid }))
  const p = b64u(JSON.stringify({ iss: ISS, aud: 'foldbase', iat: now, exp: now + ttl, ...claims }))
  const sig = cryptoSign('sha256', Buffer.from(`${h}.${p}`), { key: privateKey, dsaEncoding: 'ieee-p1363' })
  return `${h}.${p}.${sig.toString('base64url')}`
}

const goDir = resolve(here, '../../../go')
console.log('\n▶ TS client + Go foldbase over JWKS (ADR 0013)\n')

async function withServer(env, fn) {
  const server = await bootServer({ cmd: './bin/foldbase', dir: goDir, env: { FOLDBASE_AUTH: 'service-jwt', ...env } })
  try { await fn(server) } finally { await server.stop() }
}

async function status(base, token) {
  const r = await fetch(`${base}/v1/streams/s/version`, { headers: { Authorization: `Bearer ${token}`, 'X-Tenant-ID': 'acme' } })
  return r.status
}

// 1. both kinds, FOLDBASE_REQUIRE_JWKS off
await withServer({ FOLDBASE_JWT_SECRET: SECRET, FOLDBASE_JWKS_URI: jwksUri, FOLDBASE_JWT_ISSUER: ISS }, async (server) => {
  check('boot log names both token kinds', /HS256 with FOLDBASE_JWT_SECRET; ES256 via JWKS/.test(server.log()), server.log())
  check('HS256 accepted', (await status(server.base, signJwt({ sub: 'app', type: 'service' }, SECRET))) === 200)
  check('ES256 accepted', (await status(server.base, es256({ sub: 'app', type: 'service' }))) === 200)
  check('ES256 wrong aud refused', (await status(server.base, es256({ sub: 'app', type: 'service', aud: 'integrations-vault' }))) === 401)
  check('ES256 wrong iss refused', (await status(server.base, es256({ sub: 'app', type: 'service', iss: 'http://evil' }))) === 401)
  check('ES256 expired refused', (await status(server.base, es256({ sub: 'app', type: 'service' }, { ttl: -120 }))) === 401)
})

// 2. JWKS only, required; the client renews its token through a function
await withServer({ FOLDBASE_JWKS_URI: jwksUri, FOLDBASE_JWT_ISSUER: ISS, FOLDBASE_REQUIRE_JWKS: '1' }, async (server) => {
  jwksHits = 0 // count this server's fetches only
  check('HS256 refused when JWKS is required', (await status(server.base, signJwt({ sub: 'app', type: 'service' }, SECRET))) === 401)

  let minted = 0
  const fb = new FoldBase({ baseUrl: server.base, token: () => { minted++; return es256({ sub: 'billing', type: 'service' }) }, tenant: 'acme' })
  const r = await fb.append('t1', 0, [{ type: 'TaskCreated', streamId: 't1', actor: 'a', payload: { x: 1 } }], { streamType: 'task' })
  check('append with an ES256 token from the token function', r.version === 1 && r.events[0].metadata.writtenBy === 'billing', JSON.stringify(r))
  const v = await fb.streamVersion('t1')
  check('the function is called per request', v.version === 1 && minted === 2, `minted=${minted}`)
  check('the JWKS was fetched once and cached', jwksHits === 1, `hits=${jwksHits}`)

  // A token that is valid now and expires in ~2s (server leeway is 30s).
  const shortLived = es256({ sub: 'billing', type: 'service' }, { ttl: -28 })
  const sse = new FoldBase({ baseUrl: server.base, token: shortLived, tenant: 'acme' })
  const got = []
  const errors = []
  const sub = sse.subscribe({ type: 'task' }, (e) => got.push(e), (e) => errors.push(e))
  await sleep(300)
  await sleep(2500) // the token is now expired
  let refused
  try { await sse.streamVersion('t1') } catch (e) { refused = e }
  check('the expired token is refused for a new request', refused instanceof FoldBaseError && refused.status === 401, String(refused))
  await fb.append('t1', 1, [{ type: 'TaskMoved', streamId: 't1', actor: 'a', payload: { x: 2 } }], { streamType: 'task' })
  for (let i = 0; i < 30 && !got.some((e) => e.type === 'TaskMoved'); i++) await sleep(50)
  sub.close()
  check('the open stream keeps delivering after its token expired', got.some((e) => e.type === 'TaskMoved'), JSON.stringify(got))
  check('no subscribe error while the stream was open', errors.length === 0, String(errors[0]))
})

// 3. fail closed: REQUIRE_JWKS without a JWKS URI does not boot
let booted = false
try {
  await withServer({ FOLDBASE_JWT_SECRET: SECRET, FOLDBASE_REQUIRE_JWKS: '1' }, async () => { booted = true })
} catch { /* expected: exits at boot */ }
check('FOLDBASE_REQUIRE_JWKS=1 without FOLDBASE_JWKS_URI refuses to boot', booted === false)

jwks.close()
console.log(`\n${failed === 0 ? '✅' : '❌'} TS JWKS e2e ${failed === 0 ? 'passed' : failed + ' failed'}\n`)
process.exit(failed === 0 ? 0 : 1)
