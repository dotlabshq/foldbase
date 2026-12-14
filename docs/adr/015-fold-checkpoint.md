# ADR-015: Fold to a checkpoint, in log order; rebuild in one transaction

- **Status**: accepted
- **Date**: 2026-12-15
- **Issues**: #14, #15 (roadmap #36)

## Context

The append handler folded its own events right after its commit, statement by
statement, with no lock and no order. Three things followed:

- **Order (#14).** Request A commits seq 5, request B commits seq 6, and B can
  fold first. For a payload `key` (two streams, one row) `set` is
  last-writer-wins, so the live view could end with A's value while a rebuild,
  which replays in globalSeq order, ends with B's.
- **Loss.** A fold that failed on an outage, or a process that stopped between
  commit and fold, left those events out of the views until someone rebuilt.
- **Rebuild (#15).** `DELETE … WHERE tenant = ?`, then a replay from a log read
  taken earlier, outside a transaction. A query saw a half-empty view; an event
  folded live between the read and the `DELETE` was wiped; an error mid-replay
  left a partial view that looked whole. Every app boot re-registers its
  projections, so every boot ran this.

A test that runs 16 concurrent writers against one keyed row, and one that
queries during rebuilds, reproduced both on SQLite and on Postgres.

## Decision

**A fold checkpoint per tenant.** `_fold_checkpoints (tenant, global_seq)` is
control-plane data, like `_projections`: never queryable. Every registered
projection of the tenant has been folded up to that seq.

**Folding is catching up to the log head** (`internal/fold`). After its commit
an append runs one transaction that takes the tenant's fold lock, reads the
events after the checkpoint in globalSeq order (in pages), applies every
projection's rule, writes the new checkpoint and commits. Rows and checkpoint
commit together, so each event is folded exactly once: an `inc` is never
counted twice or lost.

- A rule that cannot be applied (`FoldError`), or a value the database refuses
  (Postgres SQLSTATE class 22/23, SQLite constraint or datatype mismatch), is
  skipped for that projection and logged, exactly as a rebuild skips it, so the
  live view still equals a rebuild. On Postgres, which aborts a transaction on
  any error, the transaction runs again without that fold.
- Any other error (an outage) keeps nothing and moves nothing. The next
  catch-up, from the next append or a rebuild, folds those events.
- `projected` in the append response is true when the catch-up reached this
  append's events and none of them was skipped.

**A rebuild is one transaction under the same lock.** It reads the head H,
clears the rebuilt projections, and makes one pass over the log up to H: the
rebuilt projections take every event, the others only those after the
checkpoint. The checkpoint becomes H. A query sees the old view or the new one
(Postgres read committed; SQLite and sqld hold the writer until commit). An
append that commits during the rebuild has a seq above H and is folded by its
own catch-up once the lock is free.

**The lock.** One fold or rebuild per tenant at a time: a mutex in the process
and, on Postgres, `pg_advisory_xact_lock(hashtext('foldbase.fold'),
hashtext(tenant))`, separate from the append lock so an append never waits for
a fold. SQLite and sqld take one writer at a time; a refused transaction is
retried as a whole (`RetryBusy`).

**Upgrade.** When the table is created on a database that already has events,
each tenant starts at its log head: the views written by the older version are
taken as current, as that version took them. Nothing is folded twice.

## Consequences

- The live view equals a fresh rebuild, under concurrency, on every back end
  (`TestLiveFoldMatchesRebuild`); a rebuild is atomic and loses no racing
  append (`TestRebuildIsAtomic`); outages and refused values do not lose or
  double-count events (`internal/fold` tests). Both suites also run on
  Postgres (`FOLDBASE_TEST_PG`).
- Rebuild and catch-up hold at most a page of events in memory (#21 for these
  two paths; the SSE catch-up is unchanged).
- An append's fold now includes any events the tenant's earlier folds missed.
  A tenant's folds are serialized; different tenants fold in parallel.
- A rebuild holds the tenant's fold lock for its whole replay. Appends still
  commit (the append lock is separate) and their folds wait for it.
- **Rollback.** Going back to a version without checkpoints is safe: it ignores
  the table. Coming forward again after it has run is not: its folds did not
  move the checkpoint, so they would be folded again (`inc` counted twice).
  Before upgrading again, drop `_fold_checkpoints`; the next boot seeds it at
  the head.
- Still out of scope: definitions are global while rebuilds are per tenant
  (#16); more than one instance per app (a cross-instance wake-up, ADR-009).
