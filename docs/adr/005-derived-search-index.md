# ADR-005: Search as a derived index with an outbox and an index-side fence

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-001](001-stack-and-boundaries.md)

## Context

Search is a derived copy of user documents. Its source and its queryable index live in two
different databases (`search_source` and `search_index`). There is no transaction spanning
both, so index updates happen asynchronously through an outbox and a worker. That creates
two real failure modes beyond ordinary lag:

1. **Stalled worker resurrection.** Worker A reads an upsert while the user is active,
   pauses (GC, network, scheduling), Worker B evicts the user and deletes the index
   documents, then Worker A wakes and inserts the document again.
2. **Out-of-order delivery.** An old upsert event is processed after the eviction event
   and resurrects a document.

A worker that checks the **source** fence before writing to the index has a
time-of-check-to-time-of-use window: the check and the index write are in different
databases and cannot be serialized by a lock on the source fence. Relying on the verifier
to poll and notice a resurrected document is also not prevention; the bug has already
happened and a later event can happen again.

## Decision

Search uses a transactional outbox and owns a **second fence table inside the index
database**.

### Source database

- `user_fence`: the standard per-user fence from [ADR-002](002-write-fencing.md).
- `documents(user_id, doc_id, title, body, version, updated_at)`.
- `outbox(id, user_id, doc_id, op, epoch, created_at, processed_at, last_error)`.

Outbox rows carry **IDs and metadata only** — never title, body, or any PII. If the
payload were stored in the outbox, a pending event could retain PII after the source
document was deleted.

A document write is one source transaction:

1. Acquire/check `user_fence` (`FOR SHARE`) first.
2. Upsert the document, incrementing `version`.
3. Insert `outbox` row `op='upsert'`, `doc_id`, current epoch (0 while active).
4. Commit.

Erase is one source transaction:

1. Lock `user_fence FOR UPDATE`, require `fenced` at the expected epoch.
2. Delete the user's source documents.
3. Insert `op='evict'` with `doc_id = NULL` and the deletion epoch. A partial unique index
   on `(user_id, epoch) WHERE op = 'evict'` plus `ON CONFLICT DO NOTHING` makes retries
   enqueue at most one evict event.
4. Commit.

### Index database

`search_index` has its own fence:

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

The worker has two handlers, each a single `READ COMMITTED` transaction in the index DB.

**Upsert handler**

```text
BEGIN READ COMMITTED
INSERT INTO derived_user_fence (user_id) VALUES ($user)
  ON CONFLICT (user_id) DO NOTHING
SELECT status, epoch FROM derived_user_fence
  WHERE user_id = $user FOR SHARE
if 0 rows, or status = 'fenced', or event.epoch < fence.epoch:
    drop the event (no document write)
else:
    upsert the index document (only if incoming version >= stored version)
COMMIT
```

**Evict handler**

```text
BEGIN READ COMMITTED
INSERT INTO derived_user_fence (user_id, epoch, status, fenced_at)
VALUES ($user, $epoch, 'fenced', now())
ON CONFLICT (user_id) DO UPDATE
SET status = 'fenced',
    epoch = EXCLUDED.epoch,
    fenced_at = COALESCE(derived_user_fence.fenced_at, now())
WHERE derived_user_fence.epoch < EXCLUDED.epoch
   OR (derived_user_fence.epoch = EXCLUDED.epoch AND derived_user_fence.status <> 'fenced')
DELETE FROM documents WHERE user_id = $user
COMMIT
```

The upsert and evict handlers lock the same `derived_user_fence` row. Therefore:

- A stalled upsert either holds `FOR SHARE` first and commits before the eviction (which
  then deletes its document), or waits for the eviction and then sees `fenced` and drops.
- An old upsert event delivered after the eviction sees `fenced` (and a lower epoch) and is
  dropped regardless of worker count or ordering.
- The evict is idempotent and the fence row is never deleted.

### Worker

- One goroutine in v1, polling every ~200 ms for pending outbox rows ordered by `id`.
- Claims the oldest pending row with `FOR UPDATE SKIP LOCKED`.
- For `upsert`: reads the **current** source document by `(user_id, doc_id)`; if it no
  longer exists, there is nothing to index; otherwise applies the index upsert using the
  current content/version and event epoch.
- For `evict`: applies the index evict handler.
- Marks `processed_at` in the source transaction after the index transaction succeeds.
- On index failure, the source transaction rolls back so the event stays pending. A crash
  after the index commit but before marking processed causes re-delivery; both handlers are
  idempotent.

One worker makes local reasoning easy; the derived fence makes the safety argument
independent of single-worker ordering. `SKIP LOCKED` leaves room for future workers.

### Verification

The verifier waits for search's attestation to report:

- source documents for user = 0,
- index documents for user = 0,
- pending outbox events for user = 0.

Polling is a **convergence backstop**. Stale writes are prevented by the derived fence
even if the verifier is slow or not running.

## Alternatives considered

- **Dual write to source and index in the request handler.** One write can succeed and the
  other fail, or a stalled request can arrive after eviction. No atomicity. Rejected.
- **Check the source fence in the worker before updating the index.** TOCTOU across
  databases; the source lock does not protect the index. Rejected.
- **Only order events in a single worker and rely on that for correctness.** A paused
  worker, retry, restart, or second worker breaks the assumption. Ordering is useful, but
  not a safety mechanism. Rejected.
- **Rely on verifier polling to detect resurrected docs.** Detection after the fact is not
  prevention, and evidence would be delayed/failed repeatedly. Rejected.
- **Put document content in the outbox.** The outbox would duplicate PII and could retain
  it after source deletion. Rejected; events hold IDs/metadata only.
- **Put the index in the same database and update it in one transaction.** That removes the
  outbox problem and is a legitimate simpler design, but it erases the cross-database
  consistency lesson at the heart of this project. Rejected for v1.
- **Change data capture (Debezium/logical replication).** Heavy infrastructure for a small
  project and still needs a deletion/fence strategy for the index. Rejected.
- **External search engine (Elasticsearch/OpenSearch) or Redis.** Extra operational
  dependency, no new lesson for v1. Excluded by scope.

## Consequences

**Positive**

- No ordering assumption or retry can resurrect an evicted document.
- The source outbox never contains PII.
- The convergence check is simple: no docs in either DB, no pending events.
- The design works with one worker and remains safe with more workers or duplicate
  delivery.

**Costs and risks**

- Search is eventually consistent; requests remain running until the worker converges, and
  the verifier may need bounded polling.
- Every relevant index mutation must go through the derived fence protocol; a direct index
  writer bypasses the guarantee.
- One more permanent table of small fence rows (`derived_user_fence`), and a worker that
  must run for completion.
- Version guard on index upsert requires source documents to carry a monotonic version.
- Processed outbox rows may need pruning in a real system; v1 can keep them because they
  contain no PII.

## Interview questions

1. Why can't the worker check the source fence before writing to the index? Walk through
   the exact interleaving that resurrects a document.
2. What does `derived_user_fence` protect that the source `user_fence` does not, and why
   must it be in the index database?
3. Why does the outbox store only document IDs and metadata instead of the document body?
4. How does the worker behave if it crashes after committing the index transaction but
   before marking the outbox row processed? Which operations make redelivery safe?
5. Is the verifier's polling required for correctness? What would happen if it were
   removed or ran much later?
