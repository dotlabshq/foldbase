# ADR-016: Definitions are shared by every tenant; a view follows its definition's revision

- **Status**: accepted
- **Date**: 2026-12-15
- **Issues**: #16; the boot half of #21 (roadmap #36)
- **Builds on**: ADR-015 (fold checkpoint)

## Context

`_projections` and `_policies` have no tenant column: a definition applies to
every tenant. `PUT /v1/projections` rebuilt only the calling tenant.

That matches no real use. An app registers its definitions on boot as one
tenant and writes each customer's events as that customer (baseworks services
register as `platform` and append with `withTenant(orgId)`). So the tenant that
got the rebuild was the one with no data, and the tenants with data never got
one:

- a projection added in a new release missed every existing tenant's history;
- a changed rule left old rows built by the old rule beside new rows built by
  the new one; adding a `key` left stream-keyed and payload-keyed rows in one
  table, the mix `ValidateProjection` forbids;
- nothing reported it, and "a rebuild repairs" held only if someone called
  `/admin/rebuild` once per tenant by hand.

The same request rebuilt on every boot although nothing had changed (#21), and
a service token pinned to one tenant by `org_id` (ADR-004) could rewrite every
tenant's definitions, a policy's raw-SQL `using` fragment included.

## Decision

**Shared schema.** One app, one set of definitions, many tenants. Per-tenant
definitions are rejected: definitions are the app's code, pushed like
migrations, and an instance belongs to one app.

**A definition has a revision**: a hash of its stored form (`ProjectionDef.Rev`,
computed by the registry). Registering the same definition again writes
nothing and rebuilds nothing.

**A view records the revision that built it**: `_fold_views (tenant,
projection, rev)`, control-plane data. A tenant's view is *stale* when its
revision is not the definition's, or it has none. A stale view is rebuilt:

- at once for the calling tenant in `PUT /v1/projections` (`rebuiltFrom` and
  `skipped` describe that rebuild; both are 0 when the view was current);
- in the background for every other tenant, one tenant at a time (a sweep
  started at boot, after a definition changes, and when a fold meets a stale
  view);
- at the latest before a query reads it: the query rebuilds the tenant's stale
  views first, then answers. Only for a caller some policy lets in.

A tenant folded for the first time is current by construction: its whole log
was folded with the current definitions. The live fold never rebuilds and an
append never waits for a rebuild; it folds into a stale view as it is, and the
rebuild replaces those rows.

**A rebuild folds beside the view and swaps.** It replays the log into a shadow
table (`_rb_<name>`, same columns, never queryable) in pages, one short
transaction each, without the fold lock. Then, under the tenant's fold lock and
in one transaction, it folds the events that arrived meanwhile, catches the
other projections up, replaces the tenant's rows with the shadow's and records
the revision. This supersedes ADR-015's "one transaction for the whole
rebuild": SQLite and sqld have one writer, and a replay of a large log in one
transaction would refuse every other tenant's append for its whole length.
What ADR-015 promised still holds: a query sees the old view or the new one,
and an append that races the rebuild is in the view afterwards.

**A pinned token cannot change definitions.** A service token with `org_id`
gets 403 on `PUT /v1/projections`, `PUT /v1/policies` and `POST /admin/reload`.
It may still rebuild its own tenant.

**Upgrade.** A database from an earlier version has no recorded revisions:
every view is stale and is rebuilt once, by the sweep or its first query. That
also repairs whatever the old behaviour left behind.

## Consequences

- After a definition change no tenant's query answers from the old rules
  (`TestChangedDefinitionReachesEveryTenant`,
  `TestNewProjectionCoversEveryTenantsHistory`, conformance `none:` checks),
  on SQLite and Postgres. A pinned token cannot affect another tenant's
  definitions (conformance `svc:` checks).
- App boots stop rebuilding: an unchanged definition costs one read.
- **Visible change:** `rebuiltFrom` of a re-registration is 0 when the
  definition did not change. A caller that used re-registration to force a
  rebuild must call `POST /admin/rebuild`.
- The first query of a tenant after a definition change can be slow: it waits
  for that tenant's rebuild unless the sweep got there first. The first boot
  after the upgrade rebuilds every tenant in the background.
- A changed column *type* is still not applied (`ensureTable` only adds
  columns, #33). When it is, it takes this path: change the table, and the new
  revision rebuilds every tenant. An erasure refold (ADR-014) can mark a
  tenant's views stale the same way.
- Policies need no revision: they are read at query time.
- Still one instance per app: the staleness cache and the sweep are in the
  process. A second instance would rebuild correctly (the swap is under the
  database lock) but could do the same work twice.
