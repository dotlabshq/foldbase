# ADR-019: Leveled logs and `/metrics`, with OpenTelemetry's names and no SDK

- **Status**: accepted
- **Date**: 2026-12-15
- **Issues**: #19 (roadmap #36)

## Context

foldbase wrote about two dozen free-text lines (`[foldbase] …`) with no level,
no request identity and no way to turn any of them off. It counted nothing: how
many appends, how many conflicts, how long a request takes and whether folds
fail could only be guessed from those lines.

A per-request access log was considered and is **not** on by default. The event
log already records every successful write, for good, with its actor and time;
failures are logged; counts and durations belong in metrics. What an access
line adds is the refused requests one by one and who read what, and that is
worth its volume only while someone is looking into a problem.

## Decision

**One knob, four levels.** `LOG_LEVEL` is `error`, `warn`, `info` (default) or
`debug`; each includes the ones before it.

| Level | Adds |
|---|---|
| `error` | failures: a 5xx, a panic, a fold or sweep that failed, a refused boot |
| `warn` | what healed itself: a skipped event, a retried lock, a failed key or credential refresh that kept the old one, a deprecated setting |
| `info` | lifecycle: boot, shutdown, checkpoints created, a sweep that rebuilt |
| `debug` | one line per request |

At the default the output holds what it held before, plus `time` and `level`.

**Structured lines on stderr.** One record per line through the standard
library's `log/slog`: `LOG_FORMAT=text` (logfmt, default) or `json`. Times are
UTC, RFC 3339. foldbase writes no file and rotates nothing; the platform that
runs the container owns that.

**The request line** (debug) uses OpenTelemetry's HTTP attribute names:
`http.request.method`, `http.route`, `http.response.status_code`,
`http.response.body.size`, `error.type` (the answer's `error` code), plus
`duration_ms`, `tenant`, `request_id`. It holds the route's **pattern**, never
the path, the query string, a header, a token or a body. `/healthz` and
`/metrics` are not logged; an event stream is logged when it ends.

**Every answer names its request.** `X-Request-Id` is kept when it matches
`^[A-Za-z0-9._-]{8,128}$` (the rule the baseworks services use) and replaced
with a UUIDv7 otherwise; it is returned on every response, at every level, and
written on the error lines a request causes.

**Trace context is read, not produced.** A valid W3C `traceparent` puts
`trace_id` and `parent_span_id` on the request's lines. foldbase starts no
span, sends nothing anywhere and does not forward the header (it calls no
other service on a request's behalf).

**`GET /metrics`**, Prometheus text format, written by hand:

| Metric | Type | Labels |
|---|---|---|
| `http_server_request_duration_seconds` | histogram | `http_request_method`, `http_route`, `http_response_status_code` |
| `foldbase_events_appended_total` | counter | |
| `foldbase_append_replays_total` | counter | |
| `foldbase_append_conflicts_total` | counter | `kind` = `concurrency` \| `duplicate` |
| `foldbase_fold_failures_total` | counter | |
| `foldbase_fold_skipped_events_total` | counter | |
| `foldbase_rebuilds_total` | counter | |
| `foldbase_sse_subscribers` | gauge | |

The histogram is OpenTelemetry's `http.server.request.duration` in its
Prometheus spelling with the advised buckets; its `_count` is the request
count. A method outside the standard nine is `_OTHER` and a request no route
matched has route `unmatched`, so a caller cannot create series. Event streams,
`/healthz` and `/metrics` are not measured.

**No tenant in any metric.** A tenant id names an organisation and one label
per tenant grows without bound.

**`/metrics` is open**, like `/healthz`. It holds counts and durations by
route and nothing else, and foldbase's deployment model keeps it off public
routes (a sibling container, no gateway route). **If foldbase is ever put
behind a public route, `/metrics` is public with it** and must be blocked at
that gateway.

**No OpenTelemetry SDK.** Names and trace context are adopted now because they
are free and renaming later would break dashboards and log queries. The SDK,
spans and OTLP export are left out: they would about double the module's
dependencies, nothing in the platform collects spans and no caller sends a
`traceparent` today.

## Consequences

- Anything that matched the old `[foldbase] ` prefix in the output no longer
  matches. The messages are otherwise unchanged.
- Counters live in the process: they start at zero on every boot and each
  replica has its own.
- With the access line off, nothing records who ran which query, and refused
  requests are counted but not listed.
- `debug` on a busy instance writes one line per request to wherever the
  container's log driver keeps them; docker's default `json-file` driver does
  not rotate unless told to.
- When a collector exists and a caller sends trace context, adding the SDK is
  a change inside `internal/obs` and `httpapi/observe.go`.
