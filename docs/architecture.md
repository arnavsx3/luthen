# Architecture

**Status:** design accepted; v1 complete through M7 (seven services, nine-step deletion saga, signed evidence, offline report/verify CLI, demo, and randomized correctness harness).
**Audience:** anyone who wants to understand Luthen without reading every ADR first.
**Companion documents:** [Implementation guide](implementation.md) ·
[ADRs](adr/README.md) · [Handoff](../handoff.md)

This document explains **what Luthen does, how a deletion flows, and why its guarantees
hold**. It also states the limits of those guarantees. The ADRs contain the decision records
and alternatives; the implementation guide contains repository layout, APIs, schemas, and
the milestone plan.

---

## 1. The problem

A user asks to delete their account. In a single database this is a `DELETE`. In a real
system it is a policy problem spread across services:

- **Profiles** should be removed completely.
- **Orders** usually must keep financial records for accounting, but must lose names,
  emails, phone numbers, and shipping details.
- **Search indexes** are derived copies. They live in another database and are updated
  asynchronously, so they can still contain the user after the source is gone.
- **Backups** are immutable. You cannot delete one row from yesterday's snapshot.

There is also a race that is easy to miss. A write can check "is this user deleted?",
pause, and then commit **after** the deletion finished:

```text
time  write request                 deletion request
 |    check: user is active
 |                                  delete user's rows
 |    write commits  -------------> row is resurrected
 v
```

Soft-deleting everything hides the problem instead of solving it. Luthen's job is to apply
the right policy in each service, prevent post-deletion writes from resurrecting data, make
backups unreadable through the key service, and produce a signed record of what was
verified.

## 2. Goals and non-goals

### Goals for v1

1. **Per-service deletion semantics.** Delete, anonymize/retain, and evict are different
   operations with different correctness rules.
2. **No resurrection by fenced writes.** A write that commits after the fence must be
   rejected, not silently accepted.
3. **Deterministic derived-index convergence.** Stale or out-of-order index events must not
   resurrect a document.
4. **Scoped key revocation.** Revoking a user's key through the key service must survive a
   restore of the key database.
5. **Tamper-evident evidence.** The verifier signs exactly what it observed, including the
   scope and limitations of the observation.
6. **A small, inspectable system.** One developer can run it locally with Docker Compose and
   explain every core file in an interview.

### Non-goals for v1

Luthen is **not** a production compliance platform. It does not implement legal holds,
multi-tenant authorization, regulatory workflows, a UI, HA, multi-region replication, or
true cryptographic erasure against an attacker who holds the KEK. Those are deliberately
deferred (see [Future work](future-work.md)). The local system is also not hardened for
public exposure.

## 3. Actors and components

```text
                         +----------------------+
   CLI / HTTP client --->|     Orchestrator     |<---- orchestrator DB
                         |  request + steps     |
                         +--+----+----+----+----+
                            |    |    |    |
              +-------------+    |    |    +-------------------+
              v                  v    v                        v
        +-----------+     +-----------+  +-----------+   +-----------+
        | Identity  |     |  Profile  |  |  Orders   |   |  Search   |
        | tombstone |     |  delete   |  | anonymize |   | source +  |
        | sessions  |     |           |  | + retain  |   | outbox +  |
        +-----------+     +-----------+  +-----------+   | index     |
              |                  |            |           +-----+-----+
              |                  |            |                 |
              |                  +------------+-----------------+
              |                               |
              |                        +------v------+
              |                        |    Keys     |<---- keys DB
              |                        | DEKs/ledger |      + ledger volume
              |                        +------+------+
              |                               |
              |                        +------v------+
              |                        |  BlobStore  |
              |                        | encrypted   |
              |                        | backups     |
              |                        +-------------+
              |
              |          +----------------------+
              +--------->|      Verifier        |
                         | residual checks      |
                         | Ed25519 signing key  |
                         +----------------------+
```

The verifier is not just a library inside the orchestrator. It is a separate process with
its own signing keypair. The orchestrator asks the verifier to produce evidence; the
verifier reads the registered services' attestation endpoints itself and signs only if the
checks pass.

| Component | Owns | Responsibility |
|---|---|---|
| **Identity** | `identity` DB | Canonical tombstone and deletion epoch; revoke sessions; reject new sessions after tombstone |
| **Profile** | `profile` DB | User profile; hard delete |
| **Orders** | `orders` DB | Customers and orders; anonymize PII while retaining financial fields and foreign keys |
| **Search** | `search_source` + `search_index` DBs | Source documents, transactional outbox, worker, derived index, derived fence |
| **Keys** | `keys` DB + ledger volume | Per-user DEKs, wrapped DEKs, revocation ledger; unwrap and key creation |
| **Orchestrator** | `orchestrator` DB | Durable deletion request, step state, retries, evidence storage |
| **Verifier** | Signing key + config | Query attestations, wait for convergence, build and sign evidence |
| **CLI** (`luthen`) | — | Start requests, poll status, fetch reports, verify offline |
| **BlobStore** | Local blob volume | Store encrypted backup bytes under opaque IDs; no user IDs in filenames |

### Database boundaries

There is one Postgres server in local development, but **seven logical databases** with
separate roles:

`identity`, `profile`, `orders`, `search_source`, `search_index`, `orchestrator`, `keys`.

Each service has credentials for its own database only. There is no cross-database SQL. This
is a deliberate simplification of production isolation: it preserves the interesting
correctness boundaries (separate transactions, separate row locks, separate backups) while
keeping local setup small. It is not a claim of production fault isolation. The key
revocation ledger is the one piece of state that lives outside Postgres, on its own volume,
because the point of the design is to survive a key-DB restore.

### Shared identifiers

- `user_id` is an opaque UUID used for internal ownership and foreign keys. It is not an
  email or a name.
- Order rows keep `customer_id = user_id` as a pseudonymous foreign key after
  anonymization. This keeps financial records referentially valid without retaining direct
  identifiers.
- Evidence uses `subject_ref = HMAC-SHA256(pepper, user_id)`, not the raw UUID or any PII.

## 4. Data ownership and deletion policy

| Service | Data | Policy in v1 | What remains |
|---|---|---|---|
| Identity | Tombstone, sessions | Tombstone; revoke sessions | Tombstone row (opaque UUID + epoch) and fence row |
| Profile | Profile row | Hard delete | Nothing; fence row remains |
| Orders | Customer PII, order financials | Anonymize PII, retain records | Customer row with PII `NULL`, order rows with amounts/currency/status |
| Search source | Documents, outbox | Delete documents; enqueue evict | Fence rows, metadata-only outbox records |
| Search index | Derived documents | Evict | Derived fence row; no documents |
| Keys | Wrapped DEKs | Revoke all keys for user | Ledger entry; live wrapped DEKs deleted |
| Blobs | Encrypted backups | Key revocation makes them unreadable through the key service | Encrypted bytes remain (immutable) |

The policy manifest is a small shared config file. It lists the registered services, their
policies, and is hashed into the evidence. A report generated with a missing service is
visibly missing that service and its manifest hash will not match the expected config.

## 5. End-to-end deletion flow

### 5.1 Sequence

```text
Client        Orchestrator       Identity    Profile    Orders    Search     Keys      Verifier
  |                |                |          |          |          |         |          |
  | POST request   |                |          |          |          |         |          |
  |--------------->| persist request|          |          |          |         |          |
  | 202 request_id | + steps        |          |          |          |         |          |
  |<---------------|                |          |          |          |         |          |
  |                | tombstone ---->|          |          |          |         |          |
  |                |<--- epoch -----|          |          |          |         |          |
  |                | fence ------------------>|          |          |         |          |
  |                | fence ----------------------------->|          |         |          |
  |                | fence ---------------------------------------->|         |          |
  |                | delete profile ------------------>|          |         |          |
  |                | anonymize orders ---------------------------->|         |          |
  |                | evict search --------------------------------------------->|         |
  |                | revoke keys ---------------------------------------------->|         |
  |                | verify + sign ------------------------------------------------------->|
  |                |<------------------------ signed evidence envelope ---------------------|
  |                | store exact envelope      |          |          |         |          |
  | GET evidence   |                |          |          |          |         |          |
  |--------------->|                |          |          |          |         |          |
  |<--- report ----|                |          |          |          |         |          |
  | verify offline with verifier public key   |          |          |         |          |
```

The flow is asynchronous. `POST /v1/deletion-requests` returns a request ID after the
request and its steps are persisted; an orchestrator worker executes the steps. The CLI can
poll, or `luthen request --wait` can poll for the user.

### 5.2 Steps in order

| # | Step | What happens | Why here |
|---|---|---|---|
| 1 | `tombstone_identity` | Identity installs its fence, records the tombstone, revokes sessions, returns the deletion epoch | Stop new sessions and establish the epoch used everywhere |
| 2 | `fence_profile` | Profile installs a fence at the epoch | No new profile writes |
| 3 | `fence_orders` | Orders installs a fence at the epoch | No new customer/order writes |
| 4 | `fence_search` | Search source installs a fence | No new source documents/outbox events |
| 5 | `delete_profile` | Profile locks its fence, deletes the row | All pre-fence writes are already committed; delete them |
| 6 | `anonymize_orders` | Orders locks its fence, nulls PII, retains financial rows | Same; retry-safe |
| 7 | `evict_search` | Search locks its fence, deletes source docs, enqueues an evict event | Source is clean; worker will clean the derived index |
| 8 | `revoke_keys` | Keys appends to the revocation ledger, fsyncs, deletes live wrapped DEKs | No new or historical backup key can be used |
| 9 | `verify_and_sign` | Verifier checks all registered services and key revocation; waits for index convergence; signs | Evidence only after the system reports clean |

Fences are installed **before** any deletion policy runs. This shrinks the window in which
new writes can arrive and makes the "pre-fence writes are deleted, post-fence writes get
409" rule meaningful. Steps are persisted and retried; the orchestrator may re-run a step,
so every step handler must be idempotent.

### 5.3 What "pre-fence" and "post-fence" mean

The linearization point is the commit of the fence transaction, not the time an HTTP request
arrived.

- A write whose transaction acquires the `user_fence` share lock **before** the fence
  commits is **pre-fence**. It may commit, but the later policy step removes or anonymizes
  it.
- A write whose transaction tries to acquire the lock **after** the fence commits is
  **post-fence**. It sees `fenced` and returns HTTP 409 without changing data.
- If the two transactions race, Postgres serializes them on the row lock. Either the write
  wins and is later removed, or the fence wins and the write is rejected.

Reads are not fenced in v1. A read that started before deletion can still return old data;
after the profile row is gone, a normal read returns 404. The guarantee is about mutations,
not snapshot isolation for readers.

## 6. Guarantees, precisely

### Guarantee 1 — write fencing

> For a fence-honoring service, if a mutating transaction acquires the `user_fence` share
> lock after the fence transaction commits, it writes nothing and receives 409. If it
> acquires the lock before the fence commit, it may commit, and the deletion policy that
> runs after the fence removes or anonymizes that data.

This is conditional on the write going through the service's transaction helper. A direct
database connection, a buggy service that ignores the fence, or an unknown external copy is
outside the guarantee. The fence row is never purged, so the state is durable.

### Guarantee 2 — residual PII

> When a request completes, every service in the policy manifest reported zero residual PII
> at the verifier's observation time (`verified_at`), and search had no pending outbox
> events and no residual index documents.

This is a **point-in-time** observation over **registered services**. It is not a promise
that an unregistered copy, a future rogue write, or a buggy/honest-but-wrong adapter is
clean. The report includes the manifest hash and service list so the scope is auditable.

### Guarantee 3 — key revocation

> After a user is revoked, the key service refuses both `Unwrap` and `GetOrCreateDEK` for
> that user, including after the keys database is restored from a backup, provided the
> revocation ledger is durable and the key service follows its startup reconciliation.

This is **scoped key revocation**, not true crypto-shredding. An attacker who has the KEK
and a copy of a wrapped DEK can decrypt offline; the ledger only controls access through the
key service. The ledger lives on a separate volume from the key database so restoring the
database does not restore the revoked state.

### Guarantee 4 — idempotency

> A duplicate deletion request with the same idempotency key returns the same request ID,
> and retries of a step do not apply its effect twice.

The orchestrator persists requests and step state. Services use natural idempotency:
fence upserts are monotonic, profile deletion returns zero rows on retry, order
anonymization is guarded by `anonymized_at IS NULL`, search eviction is a set delete, key
revocation returns the existing ledger record, and evidence is stored per request.

## 7. Write fencing

### 7.1 Why a check is not enough

A service could ask Identity "is this user tombstoned?" before every write. That is a
check-then-act race:

```text
write:    check identity -> active
delete:                         tombstone + delete rows
write:    insert row -----------------------------------> data is back
```

The check and the mutation must be serialized in the **same database transaction as the
mutation**, using a lock that the deletion path also takes. Luthen uses a per-service
`user_fence` row.

### 7.2 The fence table

```sql
CREATE TABLE user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);
```

The row is created on the first write to a user with status `active`, epoch 0. Fence rows
are never deleted. They contain only an opaque UUID and metadata, so retaining them is not a
PII retention problem.

### 7.3 Write protocol

Every mutating transaction in a fenced service follows this order:

```sql
BEGIN ISOLATION LEVEL READ COMMITTED;

-- 1. First lock in this transaction. No RPCs while holding it.
INSERT INTO user_fence (user_id) VALUES ($1)
ON CONFLICT (user_id) DO NOTHING;

-- 2. Lock the fence row and read its state.
SELECT status, epoch
FROM user_fence
WHERE user_id = $1
FOR SHARE;

-- 3. If zero rows: fail closed (rollback, 409).
--    If status = 'fenced': rollback, 409.
--    Otherwise mutate the data rows.

COMMIT;
```

Why `READ COMMITTED` explicitly:

- A transaction that starts before the fence row exists, under `REPEATABLE READ`, can wait
  on the conflicting insert and then execute its `SELECT` against an old snapshot, seeing
  zero rows. Luthen requires `READ COMMITTED` and treats zero rows as an error, never as
  "active".
- `FOR SHARE` conflicts with the row update that the fence install performs. `FOR KEY
  SHARE` does **not** conflict with a non-key update, so it must not be used here.

Why the fence lock must be first:

- Taking it after another lock can deadlock with the delete path, which also locks the fence
  first.
- Checking on a separate connection or pool is not a lock at all: the transaction can be
  interleaved between the check and the mutation.
- Holding the lock while making an external RPC extends the critical section and can stall
  deletion. Do the fence check, mutate local rows, commit.

### 7.4 Fence install

```sql
INSERT INTO user_fence (user_id, epoch, status, fenced_at)
VALUES ($1, $2, 'fenced', now())
ON CONFLICT (user_id) DO UPDATE
SET status = 'fenced',
    epoch = EXCLUDED.epoch,
    fenced_at = COALESCE(user_fence.fenced_at, now())
WHERE user_fence.epoch < EXCLUDED.epoch
   OR (user_fence.epoch = EXCLUDED.epoch AND user_fence.status <> 'fenced');
```

The epoch is monotonic. When the same epoch is already fenced, the `WHERE` clause makes the
upsert a no-op (treated as success); the `status <> 'fenced'` branch keeps the predicate
correct if the status ever differs at the same epoch. v1 has no un-fence: the first deletion
uses epoch 1 and repeated deletion requests for the user return the existing epoch.

The fence transaction waits for any write that currently holds `FOR SHARE` on the row. When
it commits, every pre-fence writer has either committed or aborted. The delete step then
runs, so it cannot miss a pre-fence write that was in flight.

### 7.5 Delete protocol

The erase handler runs in one transaction:

1. Lock `user_fence` for the user with `FOR UPDATE` (fence first).
2. Verify the row is `fenced` at the expected epoch. If not, return 409; the orchestrator
   has a bug or is out of order.
3. Delete or anonymize the data rows.
4. Commit.

A retry sees the same fence and performs an idempotent set operation. It never deletes the
fence row.

### 7.6 Outcomes

| Race | Result |
|---|---|
| Write locks fence first, fence install waits | Write commits; fence commits; policy deletes/anonymizes the write |
| Fence commits first, write starts after | Write sees `fenced`, returns 409 |
| Write and fence concurrent | Postgres serializes on the row; one of the two outcomes above |
| Write tries to bypass service | Out of guarantee; documented limitation |
| Read starts before deletion | May see old data; not part of the mutation guarantee |

## 8. Orchestrator state machine

### 8.1 Persistence

The orchestrator stores two kinds of state in its own database:

- `deletion_requests`: request ID, user ID, idempotency key, status, tombstone epoch,
  timestamps, last error.
- `deletion_steps`: one row per step with position, status, attempts, lease deadline, and
  error.

A request starts `pending`, becomes `running` when a worker claims it, and ends `completed`
or `failed`. A step starts `pending`, becomes `running` with a lease, and ends `done` or
`failed`. The evidence envelope is stored as raw bytes in `evidence_reports` after the
verifier returns it, so later reads cannot re-encode the signed payload.

### 8.2 Idempotency and leases

- `idempotency_key` is unique. A repeated POST with the same key returns the existing
  request ID; it never starts a second saga.
- A partial unique index prevents two active requests for the same user.
- A worker claims a pending step, or an expired `running` step, with
  `FOR UPDATE SKIP LOCKED`, sets a lease deadline, and executes it.
- If the process dies, the step remains `running` until the lease expires. A restarted
  worker can reclaim it. The old worker may still be alive in a pathological pause, so
  handlers must be idempotent; at-least-once execution is the contract.
- Retryable failures (network errors, 5xx, unavailable dependencies) back off and retry.
  Non-retryable state errors (for example, erase called before fence) fail the step and the
  request visibly. A new request can safely resume from the durable tombstone and fences.

### 8.3 Why forward recovery

Deletion is monotonic. Once data is deleted, there is no useful "undo". Luthen therefore
does not implement compensation transactions. If a step fails, the system either retries it
or stops with a visible failed request; it does not try to recreate deleted data. The
tombstone and fence rows remain, so a later attempt cannot let writes back in.

### 8.4 Asynchronous API

The POST returns `202 Accepted` with `request_id` after the request and steps are persisted.
The CLI can poll `GET /v1/deletion-requests/{request_id}`. Evidence is available only after
the request is completed. This avoids holding an HTTP connection for a multi-service
deletion and gives the demo a visible state machine.

## 9. Deletion semantics

### 9.1 Profile: hard delete

`profiles` is a normal row. The erase step deletes it and returns. On retry, the delete
affects zero rows, which is success. The fence row remains, so a late write gets 409.

### 9.2 Orders: anonymize and retain

Orders has two tables:

- `customers(user_id, email, full_name, phone, anonymized_at, ...)`
- `orders(id, customer_id, amount_cents, currency, status, shipping_name,
  shipping_address, created_at)`

Anonymization sets identifying columns to `NULL` and sets `customers.anonymized_at`. It
also nulls `shipping_name` and `shipping_address` on the user's orders. It does **not**
touch:

- order IDs,
- `customer_id` (the pseudonymous foreign key),
- `amount_cents`,
- `currency`,
- `status`,
- `created_at`,
- the customer row itself.

The customer row remains so order foreign keys stay valid. `anonymized_at IS NULL` guards
the mutation; a retry does not change timestamps or financial data again. The attestation
counts residual PII fields and retained order rows, and checks that no order is orphaned.

### 9.3 Search: evict a derived copy

Search is not part of the source transaction. Its design is covered in section 10. The
policy is to delete source documents and enqueue a user-level eviction for the derived
index. The verifier waits until the index has no documents and no pending outbox events.

### 9.4 Identity: tombstone and sessions

Identity installs its own fence, writes a tombstone row with the deletion epoch, and marks
all active sessions revoked. New session creation uses the same fence protocol, so a
session created after the tombstone gets 409. The tombstone row and fence row are retained
as the durable record that the user was deleted; they contain no direct PII.

### 9.5 Backups: revoke, do not rewrite

Backups are immutable. Luthen does not try to find and rewrite every snapshot. Instead,
backup payloads are encrypted with a per-user DEK, and revocation makes that DEK unusable
through the key service. The blob remains, but it is opaque bytes without the key. See
section 11.

## 10. Search: a derived index across databases

### 10.1 Why this is hard

Search owns two databases:

- `search_source`: documents and the transactional outbox.
- `search_index`: the derived documents used for querying.

A database transaction cannot atomically update both. A worker copies changes from the
outbox to the index, so the index is eventually consistent. Two bad things can happen:

1. **Stale event after deletion.** Worker A reads an upsert event while the user is active,
   pauses, the user is evicted by Worker B, then Worker A writes the document back.
2. **Out-of-order delivery.** An old upsert arrives after the eviction event.

Checking the source fence before applying the index write has a time-of-check-to-time-of-use
window. The check and the index mutation are in a different database, so the source lock
cannot protect the index.

### 10.2 The fix: a fence inside the index database

`search_index` has its own table:

```sql
CREATE TABLE derived_user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);
```

The worker has two handlers, each a single transaction in the index database:

**Upsert handler**

```text
BEGIN READ COMMITTED
INSERT INTO derived_user_fence (user_id) VALUES ($user)
  ON CONFLICT DO NOTHING
SELECT status, epoch FROM derived_user_fence
  WHERE user_id = $user FOR SHARE
if 0 rows or status = 'fenced' or event.epoch < fence.epoch:
    drop the event
else:
    upsert the index document
COMMIT
```

**Evict handler**

```text
BEGIN READ COMMITTED
upsert derived_user_fence to ('fenced', event.epoch)
delete all index documents for user
COMMIT
```

The upsert and evict handlers lock the same fence row. A stalled upsert either commits
before the eviction and is deleted by it, or waits and then sees `fenced` and drops. An
out-of-order old upsert has an epoch lower than the fence and is dropped even if the fence
row was somehow active in a future scenario. This closes the TOCTOU window deterministically.

### 10.3 Source writes and the outbox

A source document write is one transaction in `search_source`:

1. Lock/check the source `user_fence` first.
2. Upsert the document.
3. Insert an outbox row with `op = 'upsert'`, the user ID, document ID, version, and epoch.
4. Commit.

The outbox row contains **IDs and metadata only**. It never contains the title or body,
because those can be PII and could otherwise survive source deletion in an outbox table.
The worker reads the current source document when it processes an upsert; if the document is
gone (because the user was erased), there is nothing to index.

The erase transaction in `search_source`:

1. Lock the source fence.
2. Delete the user's source documents.
3. Insert an `evict` outbox event with the deletion epoch.
4. Commit.

The event can be enqueued before or after the delete inside the transaction; both are
atomic with respect to the source database. The derived fence, not event ordering, is what
prevents resurrection.

### 10.4 Worker

The worker is deliberately small:

- One goroutine per search process in v1.
- Polls every ~200 ms for pending events.
- Claims a row with `FOR UPDATE SKIP LOCKED`.
- Applies the index handler.
- Marks the event processed in the source database.
- On crash after the index commit but before marking, the event is re-delivered. The
  handler is idempotent: an upsert is an upsert, and an eviction is a set delete.

One worker makes ordering easy to reason about; the derived fence still makes the design
safe under duplicate or delayed delivery. The `SKIP LOCKED` claim leaves room for more
workers later without changing the safety argument.

### 10.5 Convergence and verification

The verifier queries search's attestation endpoint. A clean result means:

- source documents for the user: 0,
- derived index documents for the user: 0,
- pending outbox events for the user: 0.

The verifier may poll for a bounded time because the worker is asynchronous. If search does
not converge, the request does not receive evidence; it remains failed/retrying with a
visible error. Polling is a **backstop**; the derived fence is what makes stale writes safe
even if the verifier is slow or absent.

## 11. Scoped key revocation

### 11.1 Envelope encryption

```text
backup plaintext
      |
      | AES-256-GCM with a random per-user DEK
      v
encrypted blob  ---> BlobStore under an opaque UUID filename

DEK (32 random bytes)
      |
      | AES-256-GCM wrap with the KEK (from the environment, not the DB)
      v
wrapped DEK  ---> keys DB
```

The KEK is not stored in the key database or in a Postgres backup. The blob store and the
key database are separate volumes. The revocation ledger is a third, separate volume.

### 11.2 Revocation flow

1. Serialize key operations in the key service (single writer mutex in v1).
2. Check whether the user is already revoked in the ledger. If yes, return the existing
   record (idempotent).
3. Append a `revoke_user` record to the ledger file.
4. `fsync()` the file (and the directory when creating it).
5. Delete the user's live `user_keys` rows from the key DB.
6. Return `{revoked: true, revoked_at, ledger_index, ledger_hash}`.

If the process crashes between steps 4 and 5, the ledger already says revoked. The key
service checks the ledger before every key operation, so it fails closed; startup
reconciliation deletes any live key rows for revoked users. If the key DB is restored from a
backup, the rows come back, but the ledger still denies access. The ledger is authoritative.

### 11.3 Ledger format

Each line is a checksummed, hash-chained record:

```text
<sha256-hex> <compact-json-payload>\n
```

The payload includes:

- `index` (1-based),
- `prev_hash` (64 zeros for the genesis record),
- `type` (`revoke_user`),
- `user_id`,
- `key_ids` known at revocation time (may be empty),
- `revocation_epoch`,
- `request_id`,
- `revoked_at` (UTC RFC 3339 with nanoseconds).

The checksum covers the payload bytes; `prev_hash` chains the record to the previous one.
On startup, the service verifies the entire file. A partial final line (no newline or bad
checksum) is truncated to the last valid record; corruption before the tail is fatal. This
detects a torn append at EOF instead of silently ignoring it.

The ledger has restrictive file permissions, one writer, and its own Docker volume. It is
not stored in Postgres. The evidence includes the ledger index and record hash observed by
the verifier, not the ledger contents.

### 11.4 Threat model

| Scenario | Result |
|---|---|
| Key DB restored, ledger intact | `Unwrap`/`GetOrCreateDEK` denied; live key rows may be resurrected but are useless through the service |
| Key DB stolen without KEK | Wrapped DEKs are opaque |
| Key DB stolen with KEK, no ledger | Attacker can decrypt offline; **out of scope**, documented limitation |
| Ledger lost or rolled back | Revocation guarantee is void; durability is an explicit assumption |
| Key service down | Fail closed; orchestrator retries; no evidence issued |
| Already decrypted plaintext exists | Out of scope; Luthen cannot erase copies it never controlled |
| Full host/KEK/ledger compromise | Out of scope |

This is why the docs call it **scoped key revocation**, never "crypto-shredding" or "proof
that backups are destroyed".

## 12. Signed evidence and trust boundary

### 12.1 What the verifier checks

The verifier is configured with the policy manifest and the service endpoints. It does not
trust the orchestrator to tell it which services to check. For a request, it:

1. Loads the manifest and hashes its exact bytes.
2. Calls each registered service's attestation endpoint.
3. Waits (bounded) for search convergence if needed.
4. Confirms every residual PII count is zero.
5. Confirms key revocation is present in the key service.
6. Builds a deterministic payload with `verified_at` and the observed values.
7. Signs the exact payload bytes with Ed25519.
8. Returns the envelope to the orchestrator, which stores the raw bytes.

### 12.2 Envelope and payload

Envelope:

```json
{
  "payload_b64": "eyJzY2hlbWFfdmVyc2lvbiI6MSw...",
  "signature_b64": "5w6...",
  "key_id": "verifier-dev-1"
}
```

Payload (decoded from `payload_b64`):

```json
{
  "schema_version": 1,
  "request_id": "0f5f...",
  "subject_ref": "hmac-sha256:4c1d...",
  "tombstone_epoch": 1,
  "verified_at": "2026-12-21T20:00:00Z",
  "verifier_key_id": "verifier-dev-1",
  "registered_services": ["orders", "profile", "search"],
  "policy_manifest_hash": "sha256:...",
  "services": [
    {"name": "orders", "residual_pii": 0, "retained_records": 2,
     "broken_references": 0, "checked_at": "..."},
    {"name": "profile", "residual_pii": 0, "checked_at": "..."},
    {"name": "search", "residual_pii": 0, "outbox_pending": 0,
     "index_lag_ms": 0, "checked_at": "..."}
  ],
  "key_revocation": {
    "revoked": true,
    "revoked_at": "...",
    "ledger_index": 1,
    "ledger_hash": "..."
  },
  "limitations": [
    "registered services only",
    "point-in-time observation",
    "scoped key revocation, not true crypto-shredding"
  ]
}
```

The payload field order is fixed by the verifier's struct; the exact serialized bytes are
what is signed. The verifier and CLI never unmarshal and re-marshal before checking the
signature. There is no dependency on a general JSON canonicalization algorithm, and no
ambiguity about whitespace or map ordering.

### 12.3 Offline verification

`luthen verify` takes:

- the report envelope,
- a trusted verifier public key,
- optionally the expected policy manifest.

It base64-decodes `payload_b64`, verifies the Ed25519 signature over those exact bytes,
then parses the payload for display. It checks `key_id` matches the trusted key, and, when a
manifest is supplied, checks `registered_services` and `policy_manifest_hash`. A modified
payload fails the signature; a report from a different manifest is visible.

### 12.4 What the evidence proves

It proves that **this verifier** observed zero residual PII in the registered services at
`verified_at`, and that the report has not been modified since signing. It does **not**
prove:

- that an unregistered service or external copy is clean,
- that a service's attestation code is correct or honest,
- that no write will occur after `verified_at`,
- that an attacker with the KEK cannot decrypt a backup offline,
- that the verifier's private key was never compromised.

The report says this in its `limitations` field. That honesty is part of the design.

## 13. Failure behaviour

| Failure | Behaviour |
|---|---|
| A service is down | Orchestrator retries the step with backoff; no evidence is issued until all checks pass |
| Orchestrator restarts | Requests and steps are in Postgres; leases expire and a restarted worker resumes. Handlers are idempotent |
| Duplicate client request | Same idempotency key returns the same request ID |
| A step is retried | Fence upserts, deletion, anonymization, eviction, revocation, and evidence storage are all idempotent |
| Search worker is delayed | Request stays running; verifier polls within a bound; stale upserts are dropped by the derived fence |
| Search worker crashes after index commit | Event is re-delivered and applied idempotently |
| Key DB restored | Ledger still denies unwrap/get-or-create |
| Key service crashes between ledger append and DB update | Ledger says revoked; operations fail closed; startup reconciles the DB |
| Torn ledger tail | Truncate the incomplete final record; earlier corruption fails startup |
| Verifier unavailable | Request does not complete; retry. No unsigned or partial report is exposed |
| Post-fence write | 409, no mutation |
| Pre-fence write commits late | It committed before the fence; the policy step deletes/anonymizes it |
| Unknown direct DB write | Outside the guarantee; documented |

There is no rollback/compensation path. A deletion that has started is completed forward.
This is intentional: recreating deleted data is not a safe recovery strategy.

## 14. Local topology

Local development uses one Docker Compose project:

- One Postgres 17 container, seven logical databases and seven restricted roles.
- One container per service (Identity, Profile, Orders, Search, Keys, Orchestrator,
  Verifier), plus optional CLI/seed helper containers.
- Named volumes:
  - Postgres data (all logical DBs),
  - revocation ledger (separate from Postgres),
  - encrypted blobs.
- A private Compose network. The orchestrator API is exposed to the host for the CLI; the
  other services can be published on localhost for inspection, but the project is not
  intended for public exposure.
- Health endpoints on every service; readiness checks the service's own database(s).

Exact ports, DSNs, environment variables, and Make targets are in the
[implementation guide](implementation.md).

## 15. Glossary

| Term | Meaning |
|---|---|
| **Fence** | A durable per-user row that marks a service as closed to new writes |
| **Epoch** | A monotonically increasing deletion generation; used to reject stale events |
| **Tombstone** | Identity's durable record that a user was deleted, with the deletion epoch |
| **Pre-fence / post-fence** | Relative to the commit of the fence transaction, not HTTP arrival time |
| **Row lock** | Postgres lock held by a transaction on a row; `FOR SHARE` conflicts with the fence update |
| **READ COMMITTED** | Postgres isolation level where each statement sees the latest committed data; required by the fence protocol |
| **Outbox** | A table written in the same transaction as a source change, later drained by a worker |
| **Derived index** | A copy of data built for search; it can lag and must be repaired/evicted separately |
| **DEK** | Data encryption key; encrypts a user's backup payload |
| **KEK** | Key encryption key; wraps the DEK and is kept outside the key DB |
| **Envelope encryption** | Encrypt data with a DEK, then encrypt/wrap the DEK with a KEK |
| **Ledger** | Append-only file recording revocations, with checksums and a hash chain |
| **Tamper-evident** | Modification is detectable; not the same as "impossible to modify" |
| **HMAC** | Keyed hash used for `subject_ref` so the report does not expose the user ID |
| **Ed25519** | Public-key signature scheme used for evidence |
| **Manifest** | Config listing the registered services and their policies; hashed into evidence |
| **Point-in-time** | The observation describes `verified_at`, not the future |
| **At-least-once** | A worker may process an event more than once; handlers must be idempotent |

## 16. Where to go next

- For the accepted decisions and alternatives: [ADR index](adr/README.md).
- For APIs, schemas, repository layout, and build order: [Implementation guide](implementation.md).
- For current state and the next command: [Handoff](../handoff.md).
- For deliberately deferred ideas: [Future work](future-work.md).
