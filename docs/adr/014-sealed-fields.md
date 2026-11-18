# ADR-014: Sealed fields — classify, encrypt per subject, erase by destroying a key

- **Status**: proposed (draft for review; nothing here is implemented yet)
- **Date**: 2026-11-19
- **Depends on**: #14 (ordered fold, checkpoint) and #15 (atomic rebuild) for the refold after an erasure

## Context

The log is append-only and the manifesto calls it sacred. That is the product,
and it is also a compliance gap:

- **No erasure** (GDPR Art. 17). No code path deletes or updates `events`. A
  service can null a read-model row (iam's `UserRemoved` does), but the first
  `UserCreated` still carries the email and is readable through
  `GET /v1/events`, `GET /v1/streams/{id}` and `/v1/subscribe`.
- **No storage limit** (Art. 5(1)(e)). The log grows forever.
- **No per-person access or export** (Art. 15, 20). Reads go by stream,
  correlation id, or a full scan.
- **No tenant offboarding** (Art. 28(3)(g)).
- **No classification** (Art. 25; ISO 27001 A.5.12). The server cannot tell an
  email from a counter.

Consumers already write personal data into payloads: customers-service (name,
email, phone, tax id, address), iam-service (email, name, picture, IdP
subject), org-service (invitation email).

Two constraints shaped the decision. The owning application must not need a
"delete" API: erasure has to be possible from outside it, by a job that
connects to the database. And the log's immutability is worth keeping, because
ordering, rebuilds and any future tamper evidence all rest on it.

## Decision

**Classified fields never enter `events.payload`.** At append they are split
off, encrypted with a key that belongs to the data subject, and stored in a
sidecar table. `events` stays immutable. Erasing a person is destroying one
key row.

### 1. Classification lives on the event type

The app registers its event types on boot, next to projections and policies
(control plane, service token):

```json
PUT /v1/event-types
{ "type": "CustomerCreated",
  "subject": "$.customer_id",
  "fields": {
    "$.email":  "personal",
    "$.tax_id": "personal",
    "$.diagnosis": "sensitive",
    "$.webhook_secret": "secret",
    "$.invitee_email": { "class": "personal", "subject": "$.invitee_id" }
  } }
```

- `subject` names the data subject; a field may override it (an event can
  concern two people).
- A subject with no id yet (an invitation by email) uses a keyed hash of the
  value as its subject id; the app computes it, foldbase treats it as opaque.
- Paths use the existing payload-path grammar. Stored in `_event_types`.
- The TS and Python authoring layers infer this from the schema
  (`personal(z.string())`), so it is declared once.
- **A projection column inherits the class of the path it is set from.** No
  second marking, and `GET /admin/data-map` can list every classified field
  and the read tables it flows into (Art. 30 record, ISO A.5.9).
- An event type that is not registered passes through unsealed, as today.
  `FOLDBASE_SEAL_STRICT=1` rejects appends of unregistered types.

### 2. Three classes, three behaviors

| | `personal` | `sensitive` | `secret` |
|---|---|---|---|
| Meant for | anything tied to a person | Art. 9 data (health, …) | credentials, tokens |
| Key | the subject's | the subject's, a separate one | the tenant's |
| In `read_<name>` | plaintext | ciphertext, decrypted at query | ciphertext, decrypted at query |
| Filter / index | yes | no | no |
| Log read and SSE | service token | needs an extra grant | needs an extra grant |
| Every read logged | no | yes | yes |
| Gone when the subject is erased | yes | yes | no |
| Refold after erasure | needed | not needed | — |

**Who may read what.** A service token reads `personal` by default. It reads
`sensitive` or `secret` only when it carries the claim
`seal_read: ["sensitive", "secret"]` (either or both). The claim is set by
whoever signs the token, like `type: "service"` in ADR-003; it is not a policy
rule, because policies are control-plane data that the same service token can
rewrite, which would let a service grant itself. In `none` mode every class is
readable. A **user token never decrypts** `sensitive` or `secret`: its queries
get the marker, and the owning app, holding a granted service token, reads and
relays under its own rules (ADR-005; foldbase is not browser-facing).
`personal` columns stay visible to user tokens under the row policy, as today.

One key per subject *per class* lets a person's sensitive data be erased on
its own (consent withdrawn) while the account stays. A class is added only
when its behavior differs; an "identifier" class for emails was considered and
dropped, since it would be erased exactly like `personal` and masking is a
policy matter.

### 3. Storage

```sql
_keys (
  tenant, subject,           -- subject '' is the tenant key
  class,                     -- personal | sensitive | secret ('' for the tenant key)
  alg, wrapped_key, nonce,   -- the key, wrapped by its parent; NULL = destroyed
  parent_key_id,             -- which root key (or tenant key) wrapped it
  created_at, erased_at,
  PRIMARY KEY (tenant, subject, class)
)

_sealed (
  global_seq, subject, class,
  tenant, alg, nonce, ciphertext,   -- this event's fields for that subject+class, one JSON
  PRIMARY KEY (global_seq, subject, class)
)
```

Two tables, not one per class: the classes differ in key scope and read
behavior, not in shape. Both are underscore tables, so the query engine can
never reach them (table taxonomy, rule 3).

In `events.payload` a sealed field leaves a marker, `{"$sealed":"personal"}`.
A read merges the plaintext back when the key exists and the caller may see
the class; otherwise the field reads `{"$erased":true}` or stays a marker.

### 4. Keys and algorithm

- **Hierarchy**: root key → tenant key → subject key. Destroying a tenant key
  makes the whole tenant unreadable at once (offboarding).
- **Root key from the environment**: `FOLDBASE_ROOT_KEY` (32 random bytes,
  base64), with `FOLDBASE_ROOT_KEY_PREVIOUS` accepted for unwrapping during a
  rotation. It never touches the database, so backups and replicas hold only
  ciphertext. Wrapping goes through one small interface, so a KMS (Vault
  transit) can replace the env key per deployment without a format change.
- **Fail closed**: if any event type classifies a field and no root key is
  set, the boot is refused (same rule as ADR-002).
- **Algorithm**: AES-256-GCM from the Go standard library, random 96-bit
  nonce. Associated data is `alg | tenant | event id | subject | class`, so a
  ciphertext moved to another event or tenant, or read under another
  algorithm, does not open.
- **Algorithm agility in the format, one implementation for now.** Every
  `_keys` and `_sealed` row records its `alg`; `FOLDBASE_SEAL_ALG` picks the
  algorithm for new writes from an allow-list of AEADs. Old rows keep
  decrypting with the algorithm they name. Only `aes-256-gcm` ships first.
  What agility costs: one short column per row, a test matrix per algorithm,
  and a second algorithm (XChaCha20-Poly1305) would add `golang.org/x/crypto`
  as a dependency and is not FIPS-approved. What it buys: a later change needs
  no migration.
- **Encryption happens in the Go process**, never in SQL. Supabase Vault
  encrypts through SQL functions, which lets plaintext reach statement logs;
  here the database never sees it.

### 5. The write path is synchronous

Split, encrypt and insert into `_sealed` run inside the append transaction.
Async sealing was rejected: plaintext written once reaches the WAL, backups
and SSE subscribers within the window, and moving it later means rewriting
`events`. The expected cost is one extra row per append that has classified
fields (and one key row the first time a subject appears); the classification
and keys are served from memory. An append with no classified field costs
nothing. To be measured with a benchmark when implemented.

### 6. Erasure is a row update, from outside the application

```sql
UPDATE _keys SET wrapped_key = NULL, nonce = NULL, erased_at = :now
WHERE tenant = :tenant AND subject = :subject        -- optionally AND class = 'sensitive'
```

- There is **no erase endpoint on the HTTP API**. The same binary offers
  `foldbase erase --tenant … --subject …` to run as a batch job with its own
  database credentials; the app's service token cannot destroy anything
  (ISO A.5.3, segregation of duties).
- The row is both the destruction and its evidence (`erased_at`).
- A **reconciler** inside foldbase polls for new `erased_at` rows. It drops
  the key from its cache, deletes the subject's `_sealed` rows, refolds the
  rows that held `personal` columns, and appends a `$foldbase.SubjectErased`
  event (subject id and class only) so subscribers can erase their own copies
  (Art. 19).
- Keys are cached in memory, so an erasure takes effect within the cache
  lifetime (default 60 s). That bound is part of the contract.
- **Retention** uses the same mechanism: an event type may declare a period
  per class, and a job destroys what has expired.

### 7. Operations this depends on

- **Backups of `_keys`** are kept short and apart from the data backups. An
  erasure is complete when the last backup holding the key has expired; the
  deployment documents that period.
- **A restore must not resurrect a key.** The erasure job also records each
  erasure outside the database; after a restore that record is replayed.
- SQLite runs with `secure_delete` and vacuums after a purge.
- `actor` and `metadata.writtenBy` must be opaque ids. An email there is
  outside the seal.
- A background **leak scanner** samples unclassified payload fields for
  email- and phone-shaped values and reports them. It detects; it does not fix.

## Rejected alternatives

- **Redact `events` in place.** Simple and a real deletion, but the log stops
  being immutable, backups still hold plaintext, and a hash chain over the log
  becomes impossible.
- **A second JSON column, emptied on erasure.** Same backup problem; no
  instant tenant offboarding.
- **Encryption only, ciphertext left in place.** Ciphertext with a destroyed
  key may still count as personal data, so the rows are deleted as well.
- **Client-side encryption in the SDKs.** The fold could not read the fields,
  and every language would carry key handling.
- **One table per class.** No behavior depends on it.

## Consequences

- The manifesto's rule narrows from "the log is sacred" to "`events` is never
  rewritten; personal data is on loan and lives beside it".
- New surface: `PUT /v1/event-types`, `GET /admin/data-map`, the
  `foldbase erase` command, two env vars; `openapi.yaml` and the conformance
  suite grow with them.
- Existing history needs a one-time migration that moves classified fields
  out of `events.payload`. It is the only time `events` is rewritten, and it
  is run deliberately, per deployment.
- Consumers (SDKs, webhooks-service) must handle the markers and
  `$foldbase.SubjectErased`.
- Losing the root key or the `_keys` table loses every sealed field.

## Control mapping

| Requirement | Met by |
|---|---|
| GDPR Art. 17, 19 | key destruction, `_sealed` purge, `SubjectErased` |
| GDPR Art. 5(1)(e) | retention period per class |
| GDPR Art. 15, 20 | `_sealed` is indexed by subject |
| GDPR Art. 25, 32 | classification at the source; encryption per subject |
| GDPR Art. 28(3)(g) | tenant key destruction |
| GDPR Art. 30; ISO A.5.9, A.5.12 | `/admin/data-map` |
| ISO A.8.10, A.8.11 | erasure; markers and query-time decryption |
| ISO A.8.24 | key hierarchy, root key outside the database, rotation |
| ISO A.8.15, A.5.3 | logged sensitive reads; erasure only from a separate job |

Legal questions (lawful basis, retention periods, whether a subject id left
in `SubjectErased` is acceptable) belong to compliance and are not decided
here.

## Deferred

- **Blind index** for equality search on sealed columns. Nothing needs it:
  fields that are searched (an email) are `personal` and plaintext in the read
  table. It also leaks equality and would need its own cleanup on erasure. It
  can be added later as a sibling column with no format change.
- **Hash chain over `events`** (tamper evidence, ISO A.8.15). Worth doing, in
  an ADR of its own, and only after the history migration below: that
  migration rewrites `events.payload` once and would break a chain started
  before it.

## Phases

1. Event-type registry, classification, column inheritance, data map.
2. `_keys` and `_sealed`, sealing on append, merge on read, fold.
3. `foldbase erase`, reconciler, `SubjectErased`, retention.
4. History migration, SDK and consumer updates, leak scanner.

## Rollout gate

**No consumer starts on this until phases 1–3 are tested green in foldbase.**
Until then this ADR stays `proposed`, no issue or request is opened in a
consumer repository (the baseworks services, webhooks-service), and the SDK
helpers (`personal()` and its siblings) are not published. The feature is off
by default: with no event type registered, nothing changes for a running
service.

The gate is green when all of these pass on SQLite, PostgreSQL and sqld:

- Crypto unit tests: seal and open, wrong associated data, wrong algorithm,
  boot refused without a root key.
- Conformance checks: after an append neither `events.payload` nor the
  database file holds the plaintext; a read merges it back; the class grants
  hold for service and user tokens; after an erasure the log read, the read
  table and `$foldbase.SubjectErased` are as specified, within the cache bound.
- A concurrency test: an erasure racing appends for the same subject.
- A crash-and-restart test.
- A copy of the database taken before an erasure cannot be read without the
  key.
- A benchmark of the append overhead, with the number recorded here.

After the gate: one pilot consumer first (customers-service, which carries the
most personal fields). The others follow once the pilot is green.
