# ADR-002: Write fencing with a per-service fence row

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-001](001-stack-and-boundaries.md), [ADR-005](005-derived-search-index.md)

## Context

Deletion across services has a race. A write request can pass a check that the user is
still active, pause, and commit **after** the deletion has removed the user's rows:

```text
write:    check active
delete:                       fence + delete rows
write:    insert row  ---------------------> data is resurrected
```

A pre-check against Identity does not help: the check and the data mutation are not
serialized. A soft-delete flag checked outside the mutation transaction has the same
problem. The fix must make the "is this user active?" decision and the data mutation part
of one atomic unit in the **service's own database**, where the data lives.

Postgres row locks provide the needed serialization. A write can take a shared lock on a
per-user fence row and mutate the data in the same transaction. Fence installation takes
an exclusive-enough row lock on that same row, so it waits for any in-flight pre-fence
write to commit or abort before it deletes anything. Writes that arrive after the fence
commits are rejected.

## Decision

Every fenced service owns a `user_fence` table:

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

### Write path

Every mutating transaction in a fence-honoring service does the following in **one
transaction**, at `READ COMMITTED`:

```sql
BEGIN ISOLATION LEVEL READ COMMITTED;

INSERT INTO user_fence (user_id) VALUES ($1)
ON CONFLICT (user_id) DO NOTHING;

SELECT status, epoch
FROM user_fence
WHERE user_id = $1
FOR SHARE;

-- 0 rows -> fail closed (rollback, 409 conflict)
-- status = 'fenced' -> rollback, 409
-- otherwise mutate data rows in this same transaction

COMMIT;
```

Rules:

1. **Fence row first.** `user_fence` is the first lock acquired in the transaction, before
   any data row. This keeps a single lock order with the delete path.
2. **Same transaction.** The fence check runs on the transaction that performs the
   mutation. A helper on another connection or pool is not a lock.
3. **No external RPCs while holding the lock.** Check and mutate locally, then commit.
4. **`READ COMMITTED` explicitly.** Under `REPEATABLE READ`, a transaction that starts
   before the fence row exists can wait on the concurrent insert and then run its `SELECT`
   against an old snapshot, returning zero rows. Zero rows is always treated as an error,
   never as "active".
5. **`FOR SHARE`, never `FOR KEY SHARE`.** `FOR SHARE` conflicts with the non-key row update
   performed by the fence upsert. `FOR KEY SHARE` does not conflict with a non-key update
   and would let the fence slip past a write.

### Fence install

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

- The epoch is monotonic. An equal-epoch replay against an already fenced row updates
  nothing and is treated as success; the `status <> 'fenced'` branch keeps the predicate
  correct if the status ever differs at the same epoch. v1 has no un-fence: the first
  deletion uses epoch 1, and repeated deletion requests return the existing epoch.
- The upsert waits for any transaction holding `FOR SHARE`. When it commits, all
  pre-fence writes have committed or aborted. The subsequent policy step therefore cannot
  miss an in-flight write.

### Delete path

The erase handler runs in one transaction:

1. `SELECT status, epoch FROM user_fence WHERE user_id = $1 FOR UPDATE` — fence first.
2. Require `status = 'fenced'` and the expected epoch; otherwise reject with 409.
3. Delete or anonymize the user's data rows.
4. Commit.

The fence row is **never deleted or purged**. It contains an opaque UUID, an epoch, and
status/timestamp values, so keeping it is not a PII-retention problem. Without it, future
writes could create a new active row for a deleted user.

### Ordering and linearization

- The orchestrator installs the fence in every service **before** running any deletion
  policy. A policy step expects the fence to exist; if it does not, that is a bug and the
  step fails.
- The guarantee is defined by **fence commit time**, not HTTP arrival time. A request that
  passed Identity's tombstone check, stalled in the network, and opens its data
  transaction after the fence commits is a post-fence write and receives 409.
- A write that acquired `FOR SHARE` before the fence commit is pre-fence. It may commit;
  the erase step runs after the fence and removes or anonymizes it.
- If write and fence race, Postgres serializes them on the row lock. Either the write
  finishes first and is later deleted, or the fence finishes first and the write sees
  `fenced`.

## Alternatives considered

- **Check "is tombstoned?" against Identity before each write.** A time-of-check race;
  rejected. It also adds a network dependency to every mutation.
- **Soft-delete flag checked in the write path.** Same race if checked separately; if
  updated in the same transaction it still needs a lock/ordering protocol. The explicit
  fence row is simpler to audit.
- **`SERIALIZABLE` isolation for writes and fences.** Could detect conflicts, but requires
  retry handling and makes the protocol less obvious. Row-level locking is sufficient and
  easier to demonstrate. Rejected.
- **`pg_advisory_xact_lock` or an in-process mutex.** Advisory locks work only if every
  writer uses the exact same lock key convention; a row is easier to inspect and is
  naturally tied to the user. An in-process mutex does not protect across processes or
  instances. Rejected as the primary mechanism.
- **A distributed lock service (ZooKeeper/Redis).** Adds infrastructure and still does not
  replace enforcement inside the database. Rejected.
- **Database triggers that consult a deleted-users table.** Could enforce fencing without
  application helpers, but makes policy and error mapping more obscure and does not remove
  the need for ordered orchestration. An explicit transaction helper is more teachable for
  v1.
- **Purge fence rows after some TTL.** Would reopen writes for deleted users. Rejected.

## Consequences

**Positive**

- The check and mutation are atomic in the database that owns the data.
- The lock order (`user_fence` first, then data) is uniform across writes and deletes and
  avoids deadlocks between them.
- The guarantee has a precise linearization point and is testable with two Postgres
  transactions and a barrier.
- Fence rows are small, opaque, and permanent.

**Costs and risks**

- Every mutating transaction pays one extra row lookup/lock and must follow the protocol.
  A handler that forgets the fence helper breaks the guarantee; code review and tests must
  treat this as a critical invariant.
- The lock is held until transaction commit. Handlers must not call other services while
  holding it, or deletion can stall behind a slow network call.
- Reads are not fenced. A read concurrent with deletion may see old data; a read after
  hard delete returns 404. v1 guarantees mutation fencing only.
- Direct database access, unknown services, or a buggy service bypass the guarantee. The
  scope is "fence-honoring registered services".
- Fence rows accumulate one per user. This is an accepted, documented storage cost.

## Interview questions

1. Why is a pre-check against Identity not enough to prevent a write from resurrecting a
   deleted user?
2. Walk through the lock interaction between `INSERT ... ON CONFLICT DO NOTHING`,
   `SELECT ... FOR SHARE`, and the fence upsert. Which lock does the upsert need, and why
   would `FOR KEY SHARE` break the protocol?
3. What goes wrong under `REPEATABLE READ`, and why must zero rows from the fence select be
   an error?
4. Why must `user_fence` be the first lock in the transaction, and why can't you make an
   RPC while holding it?
5. When is a write "post-fence"? What happens to a request that passed the tombstone check
   before deletion but opens its database transaction after the fence commits?
