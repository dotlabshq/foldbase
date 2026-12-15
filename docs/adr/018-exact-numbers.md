# ADR-018: A payload's numbers are kept as they were sent

- **Status**: accepted
- **Date**: 2026-12-15
- **Issues**: #10 (roadmap #36)

## Context

Every JSON number in a request was decoded into a float64. Past 2^53 a float64
is no longer the integer the client wrote:

```
{"orderId": 9007199254740993}  →  float64  →  9007199254740992
```

Issue #10 reported this for the fold (`set` wrote the rounded value into an
integer column) and assumed the log held the exact text. It did not: the
append handler decoded the body and the store wrote `json.Marshal` of the
decoded map, so the **log** stored the rounded number, and so did the append
response, stream reads and metadata. The one copy nothing can rebuild was the
one that lost the value. Snowflake-style ids and anything from a 64-bit
counter are above 2^53.

## Decision

**Ingest keeps the text.** The append body and the stored event are decoded
with `json.Number` (`store.DecodeExact`). A number is written to the log, and
returned, with the digits it arrived with.

**The fold binds a number by the column's type** (`readmodel.bindNumber`):

| column | bound as |
|---|---|
| `integer`, `boolean` | an int64 when the number is whole and fits; a fraction binds as before |
| `real` | a float64 (rounding is what `real` means) |
| `text` | the literal as sent |

A whole number an integer column cannot hold is a fold error: the event is
skipped (`projected: false`) and stays in the log. Nothing rounded is written.

**`inc`** adds a whole number as an integer, so a total in an integer column
stays exact. **`key`**: an integer literal is its digits at any size; the
refusal of numeric keys at or past 2^53 (ADR for #6) is gone for them. `1`,
`1.0` and `1e0` are still one row.

**Query filters** are decoded the same way: `eq`, `in` and the comparisons
bind the exact integer.

Definitions keep their plain decode. Their literals are small, and a
definition's revision (ADR-016) is a hash of its stored form, which must not
move.

## Consequences

- A number round-trips append → log → read → view → query unchanged (httpapi
  `numbers_test.go`, conformance `none:` checks; SQLite and Postgres).
- **Events stored before this are not repaired, and cannot be found**: the
  rounded value is a valid number. A rebuild folds what the log holds.
- **Visible change:** a number `set` into a `text` column is its literal. On
  SQLite and sqld it used to be the float's text (`42` became `"42.0"`); it is
  now `"42"`. Rows change when their view is next rebuilt, which the 0.8.0
  upgrade does for every tenant (ADR-016).
- **Visible change:** a whole number too large for an integer column used to
  be stored rounded; the event is now skipped and logged.
- The log stores the spelling too: `1.0` stays `1.0`, `1e3` stays `1e3`. The
  replay comparison of ADR-017 compares that text, so a retry must send the
  same bytes, which a retry does.
- **JavaScript callers are still bound by their own parser.** `JSON.parse`
  and `JSON.stringify` round past 2^53 before the request leaves and after the
  answer arrives. The TypeScript client cannot carry such a number; an id that
  large belongs in a string. Python is exact.
