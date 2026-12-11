image := "ghcr.io/dotlabshq/foldbase"

# ── build ─────────────────────────────────────────────────────────────────────

# Go implementation — the sole backend (ADR-006, ADR-011). GOWORK=off: standalone module.
build-go:
    cd go && GOWORK=off go build -o bin/foldbase .

# Go-native unit tests (store, auth, query engine).
test-go:
    cd go && GOWORK=off go test ./...

# Needs the disposable container conformance-pg also uses:
#   docker run -d --rm --name fbpg -e POSTGRES_PASSWORD=fb -e POSTGRES_DB=foldbase \
#     -p 127.0.0.1:55432:5432 postgres:16-alpine
# Go HTTP tests against a real Postgres (each test in its own schema, dropped after).
test-go-pg:
    cd go && GOWORK=off FOLDBASE_TEST_PG="postgres://postgres:fb@localhost:55432/foldbase" go test ./internal/httpapi/

# ── conformance (the behavior lock, ADR-001) ─────────────────────────────────────────────────────────────────

# Run the language-agnostic HTTP conformance suite against the Go binary — the
# machine oracle that locks openapi.yaml (ADR-001).
conformance-go: build-go
    node conformance/run.mjs --cmd "./bin/foldbase" --dir ./go

# Go is the sole implementation (ADR-011); conformance == conformance-go.
conformance: conformance-go

# Conformance against a real Postgres (needs a running instance; set FB_DB_URL
# and FB_DB_RESET). Example with the disposable docker container:
#   just conformance-pg
conformance-pg: build-go
    FB_DB_URL="postgres://postgres:fb@localhost:55432/foldbase" \
    FB_DB_RESET="docker exec fbpg psql -U postgres -d foldbase -c 'DROP SCHEMA public CASCADE; CREATE SCHEMA public;'" \
    node conformance/run.mjs --cmd "./bin/foldbase" --dir ./go

# Conformance against a real Turso/sqld (needs a running libsql-server; a fresh
# DB per suite via a drop-all-tables reset). Example with a local sqld on :8090:
conformance-libsql: build-go
    FB_DB_URL="http://localhost:8090" DB_URL="http://localhost:8090" \
    FB_DB_RESET="$FBRESET" \
    node conformance/run.mjs --cmd "./bin/foldbase" --dir ./go

# Persistence: the log, registry and read models survive a crash (SIGKILL) and
# restart. Default target is a fresh file: SQLite; FB_DB_URL points it at a real
# store instead — non-destructive, it writes under a tenant unique to the run.
persistence: build-go
    node conformance/persistence.mjs --cmd "./bin/foldbase" --dir ./go

# The same suite against Turso (or any libsql/sqld): pass the database url,
# e.g. just persistence-turso "libsql://<db>-<org>.turso.io?authToken=<token>"
persistence-turso url: build-go
    FB_DB_URL="{{url}}" node conformance/persistence.mjs --cmd "./bin/foldbase" --dir ./go

# The same suite through DB_URL=flect://DB (ADR-013): a namespaced sqld in
# docker, a namespace created through its admin API, and a stand-in broker in
# direct mode. Gateway mode needs Flect's gateway; see ADR-013.
persistence-flect: build-go
    #!/usr/bin/env bash
    set -euo pipefail
    docker rm -f fb-flect-sqld >/dev/null 2>&1 || true
    docker run -d --name fb-flect-sqld -p 18092:8080 -p 18093:9090 ghcr.io/tursodatabase/libsql-server:latest \
        sqld --http-listen-addr 0.0.0.0:8080 --admin-listen-addr 0.0.0.0:9090 --enable-namespaces >/dev/null
    trap 'kill $broker 2>/dev/null; wait $broker 2>/dev/null || true; docker rm -f fb-flect-sqld >/dev/null' EXIT
    for i in $(seq 1 50); do curl -sf -X POST -H 'content-type: application/json' -d '{}' \
        http://127.0.0.1:18093/v1/namespaces/acme-clave-db-1/create >/dev/null && break; sleep 0.3; done
    MODE=direct node conformance/flect-broker.mjs & broker=$!
    sleep 0.5
    FB_DB_URL=flect://DB FLECT_BROKER_URL=http://127.0.0.1:18094 FLECT_TOKEN=app-token \
        node conformance/persistence.mjs --cmd "./bin/foldbase" --dir ./go

# Realtime (SSE) conformance — Go-first (ADR-009); targets the Go binary.
realtime: build-go
    node conformance/realtime.mjs --cmd "./bin/foldbase" --dir ./go

# ── client smokes (ADR-007) ───────────────────────────────────────────────────

smoke-ts: build-go
    cd clients/ts && node --import tsx test/smoke.mjs

smoke-py: build-go
    cd clients/python && python3 tests/smoke.py

subscribe-ts: build-go
    cd clients/ts && node --import tsx test/subscribe.mjs

subscribe-py: build-go
    cd clients/python && python3 tests/subscribe.py

# Python typed authoring layer test (needs pydantic; sets up a local venv).
authoring-py: build-go
    cd clients/python && python3 -m venv .venv && .venv/bin/pip install -q pydantic && .venv/bin/python tests/authoring.py

# TS client token source (string or function, per request and per reconnect) — no server.
token-ts:
    cd clients/ts && node --import tsx test/token.mjs

# ADR 0013 end to end: Go binary verifies ES256 through a local JWKS; TS client renews tokens.
jwks-ts: build-go
    cd clients/ts && node --import tsx test/jwks.mjs

# TS typed authoring layer test — pure assertions, no server.
authoring-ts:
    cd clients/ts && node --import tsx test/authoring.mjs

# ── examples ──────────────────────────────────────────────────────────────────

demo-ts: build-go
    cd examples/taskboard-ts && node --import tsx board.mjs

demo-py: build-go
    cd examples/taskboard-py && python3 board.py

# Everything: conformance + realtime + both client smokes + both authoring layers + token sources.
test-all: conformance realtime smoke-ts smoke-py subscribe-ts subscribe-py authoring-ts token-ts jwks-ts

# The Spek gate (loop/ACCEPTANCE.md): the single machine oracle that proves the
# behavioral contract. Exit 0 ⇔ the Go binary upholds openapi.yaml.
gate: test-go conformance realtime persistence

# ── dev servers ───────────────────────────────────────────────────────────────

# Go binary, none-mode, local file DB (persists across restarts). → :3001
dev-go: build-go
    DB_URL=file:.dev.db FOLDBASE_AUTH=none ./go/bin/foldbase

# Taskboard UI — boots its own foldbase sibling. → http://localhost:4000
dev-web: build-go
    cd examples/taskboard-web && node --import tsx server.mjs

# ── docker (Go static binary → ghcr; context is the go/ dir) ──────────────────
# The shipped image is the Go implementation (ADR-006/ADR-011): a distroless
# static binary, running as uid 65532. The build context is go/ so nothing else
# in the repo reaches the daemon.

# One image for this machine, loaded into the local daemon.
build-docker tag="latest":
    docker build -f go/Dockerfile -t {{image}}:{{tag}} go

# Pushes whatever build-docker left behind — which is this machine's
# architecture alone. For anything anyone else pulls, use release-docker.
push-docker tag="latest":
    docker push {{image}}:{{tag}}

# Multi-arch release: one manifest covering amd64 and arm64, pushed in one go.
# buildx must push rather than load, because the local daemon holds one
# architecture at a time and cannot store a manifest list.
#
# Needs a builder that can target more than one platform — the containerd image
# store, or `docker buildx create --use`. The default docker driver on the
# classic image store refuses a multi-platform build.
release-docker tag="latest":
    docker buildx build --platform linux/amd64,linux/arm64 \
        -f go/Dockerfile -t {{image}}:{{tag}} --push go
