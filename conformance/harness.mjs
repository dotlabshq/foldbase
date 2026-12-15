// Language-agnostic conformance harness for foldbase.
//
// It boots a server BINARY (any language) via a command, talks to it over real
// HTTP, and asserts the v1 contract (openapi.yaml + ADR 001-007). The server is
// the unit under test; the only coupling is the env contract below — every
// implementation MUST honor it:
//
//   PORT                     — listen port
//   DB_URL                   — libsql url; ":memory:" for an ephemeral run
//   FOLDBASE_AUTH          — none | service-jwt | user-jwt   (ADR-002)
//   FOLDBASE_JWT_SECRET    — HS256 realm secret (when auth != none)
//   FOLDBASE_JWKS_URI      — auth-service JWKS; ES256 tokens verify through it (ADR 0013)
//   FOLDBASE_JWT_ISSUER    — expected `iss` of JWKS tokens (required with a JWKS URI)
//   FOLDBASE_JWT_AUDIENCE  — expected `aud` of JWKS tokens (default "foldbase")
//   FOLDBASE_REQUIRE_JWKS  — "1" refuses HS256 tokens
//   FOLDBASE_ADMIN_TOKEN   — optional control-plane gate in `none` mode (ADR-003)
//
// Run:  node run.mjs --cmd "node dist/index.js" --dir /path/to/service
//
// Exit 0 iff every check in every suite passes.

import { spawn } from 'node:child_process'
import { createHmac, generateKeyPairSync, sign as cryptoSign } from 'node:crypto'
import { createServer } from 'node:http'
import net from 'node:net'

// ── JWT (HS256) — byte-identical to @baseworks/auth signHs256Jwt ──────────────
const b64u = (s) => Buffer.from(s).toString('base64url')

export function signJwt(claims, secret, ttl = 3600) {
  const now = Math.floor(Date.now() / 1000)
  const h = b64u(JSON.stringify({ alg: 'HS256', typ: 'JWT' }))
  const p = b64u(JSON.stringify({ iat: now, exp: now + ttl, ...claims }))
  const sig = createHmac('sha256', secret).update(`${h}.${p}`).digest('base64url')
  return `${h}.${p}.${sig}`
}

// ── JWKS stand-in (ADR 0013): auth-service's /.well-known/jwks.json ─────────
// One ES256 key (kid k1). `sign` mints a token the way auth does; `down`
// makes the endpoint answer 503; `hits` counts fetches.
export async function startJwks({ issuer = 'http://auth.conformance', audience = 'foldbase' } = {}) {
  const { privateKey, publicKey } = generateKeyPairSync('ec', { namedCurve: 'P-256' })
  const jwk = { ...publicKey.export({ format: 'jwk' }), kid: 'k1', alg: 'ES256', use: 'sig' }
  const state = { hits: 0, down: false }
  const srv = createServer((req, res) => {
    state.hits++
    if (state.down) {
      res.statusCode = 503
      return res.end('down')
    }
    res.setHeader('content-type', 'application/json')
    res.end(JSON.stringify({ keys: [jwk] }))
  })
  await new Promise((r) => srv.listen(0, '127.0.0.1', r))
  const uri = `http://127.0.0.1:${srv.address().port}/.well-known/jwks.json`
  function sign(claims, { ttl = 300, kid = 'k1', alg = 'ES256' } = {}) {
    const now = Math.floor(Date.now() / 1000)
    const h = b64u(JSON.stringify({ alg, typ: 'JWT', kid }))
    const p = b64u(JSON.stringify({ iss: issuer, aud: audience, iat: now, exp: now + ttl, ...claims }))
    const sig = cryptoSign('sha256', Buffer.from(`${h}.${p}`), { key: privateKey, dsaEncoding: 'ieee-p1363' })
    return `${h}.${p}.${sig.toString('base64url')}`
  }
  // the public key's JWK coordinates, for alg-confusion checks
  const publicBytes = Buffer.concat([Buffer.from([4]), Buffer.from(jwk.x, 'base64url'), Buffer.from(jwk.y, 'base64url')])
  return { uri, issuer, audience, sign, publicBytes, state, close: () => new Promise((r) => srv.close(r)) }
}

// HS256 with arbitrary key bytes (alg-confusion attempts).
export function signHs256With(key, claims, ttl = 3600) {
  const now = Math.floor(Date.now() / 1000)
  const h = b64u(JSON.stringify({ alg: 'HS256', typ: 'JWT', kid: 'k1' }))
  const p = b64u(JSON.stringify({ iat: now, exp: now + ttl, ...claims }))
  const sig = createHmac('sha256', key).update(`${h}.${p}`).digest('base64url')
  return `${h}.${p}.${sig}`
}

// ── free port ─────────────────────────────────────────────────────────────────
function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer()
    srv.unref()
    srv.on('error', reject)
    srv.listen(0, '127.0.0.1', () => {
      const { port } = srv.address()
      srv.close(() => resolve(port))
    })
  })
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

// ── server lifecycle ────────────────────────────────────────────────────────
export async function bootServer({ cmd, dir, env }) {
  const port = await freePort()
  const [bin, ...args] = cmd.split(' ')
  const child = spawn(bin, args, {
    cwd: dir,
    // FB_DB_URL lets the whole run target a real database (e.g. Postgres);
    // otherwise each boot gets a fresh in-memory SQLite.
    env: { ...process.env, PORT: String(port), DB_URL: process.env.FB_DB_URL || ':memory:', ...env },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  let log = ''
  child.stdout.on('data', (d) => (log += d))
  child.stderr.on('data', (d) => (log += d))

  const base = `http://127.0.0.1:${port}`
  const deadline = Date.now() + 10_000
  while (Date.now() < deadline) {
    if (child.exitCode !== null) throw new Error(`server exited early (code ${child.exitCode}):\n${log}`)
    try {
      const r = await fetch(`${base}/healthz`)
      if (r.ok) return { base, stop: () => stop(child), log: () => log }
    } catch {
      /* not up yet */
    }
    await sleep(120)
  }
  stop(child)
  throw new Error(`server did not become healthy within 10s:\n${log}`)
}

function stop(child) {
  return new Promise((resolve) => {
    if (child.exitCode !== null) return resolve()
    child.on('exit', () => resolve())
    child.kill('SIGKILL')
    setTimeout(resolve, 1000)
  })
}

// ── HTTP client bound to a base url ───────────────────────────────────────────
export function client(base) {
  // `raw` sends a body as written (and `text` is the answer as written): for
  // checks about digits, which JSON.stringify/JSON.parse would round past 2^53.
  return async function call(method, path, { body, raw, headers = {} } = {}) {
    const h = { ...headers }
    if (body !== undefined || raw !== undefined) h['Content-Type'] = 'application/json'
    const res = await fetch(`${base}${path}`, {
      method,
      headers: h,
      ...(raw !== undefined ? { body: raw } : body !== undefined ? { body: JSON.stringify(body) } : {}),
    })
    const text = await res.text()
    let json
    try {
      json = text ? JSON.parse(text) : undefined
    } catch {
      json = undefined
    }
    return { status: res.status, json, text, headers: res.headers }
  }
}

// ── SSE client (for realtime tests) ───────────────────────────────────────────
export async function openSSE(base, path, headers = {}) {
  const ctrl = new AbortController()
  const res = await fetch(`${base}${path}`, { headers, signal: ctrl.signal })
  const events = []
  const waiters = []
  const notify = () => {
    for (let i = waiters.length - 1; i >= 0; i--) {
      if (events.length >= waiters[i].n) waiters.splice(i, 1)[0].resolve()
    }
  }
  if (res.ok && res.body) {
    ;(async () => {
      try {
        const reader = res.body.getReader()
        const dec = new TextDecoder()
        let buf = ''
        for (;;) {
          const { value, done } = await reader.read()
          if (done) break
          buf += dec.decode(value, { stream: true })
          let idx
          while ((idx = buf.indexOf('\n\n')) >= 0) {
            const raw = buf.slice(0, idx)
            buf = buf.slice(idx + 2)
            if (raw.startsWith(':')) continue // heartbeat / comment
            const ev = {}
            for (const line of raw.split('\n')) {
              const c = line.indexOf(':')
              const field = line.slice(0, c)
              const val = line.slice(c + 1).replace(/^ /, '')
              if (field === 'id' || field === 'event' || field === 'data') ev[field] = val
            }
            if (ev.data !== undefined) {
              ev.json = JSON.parse(ev.data)
              events.push(ev)
              notify()
            }
          }
        }
      } catch {
        /* aborted */
      }
    })()
  }
  return {
    status: res.status,
    events,
    waitFor: (n, ms = 2500) =>
      new Promise((resolve, reject) => {
        if (events.length >= n) return resolve()
        const t = setTimeout(() => reject(new Error(`timeout: wanted ${n} SSE events, got ${events.length}`)), ms)
        waiters.push({ n, resolve: () => { clearTimeout(t); resolve() } })
      }),
    close: () => ctrl.abort(),
  }
}

// ── assertion collector ───────────────────────────────────────────────────────
export function makeChecker(suiteName) {
  const results = []
  const ctx = {
    ok(name, cond, detail) {
      results.push({ suite: suiteName, name, pass: !!cond, detail: cond ? '' : detail ?? '' })
    },
    eq(name, actual, expected) {
      const pass = JSON.stringify(actual) === JSON.stringify(expected)
      results.push({
        suite: suiteName,
        name,
        pass,
        detail: pass ? '' : `expected ${JSON.stringify(expected)}, got ${JSON.stringify(actual)}`,
      })
    },
    status(name, res, expected) {
      const pass = res.status === expected
      results.push({
        suite: suiteName,
        name,
        pass,
        detail: pass ? '' : `expected HTTP ${expected}, got ${res.status} — ${res.text?.slice(0, 200)}`,
      })
    },
    results,
  }
  return ctx
}
