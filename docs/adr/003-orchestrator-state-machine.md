# ADR-003: A durable orchestrator state machine with idempotent steps

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-004](004-deletion-semantics.md),
  [ADR-005](005-derived-search-index.md), [ADR-006](006-scoped-key-revocation.md)

## Context

Deleting a user touches Identity, Profile, Orders, Search, Keys, and the Verifier. These
are separate services with separate databases; there is no distributed transaction across
them. The orchestrator must handle:

- a caller retrying the same request,
- a service being temporarily unavailable,
- the orchestrator process stopping mid-saga,
- progress being visible to an operator,
- at-least-once execution without applying a step twice.

The work is monotonic: once profile data is deleted or a key is revoked, there is no safe
or useful way to undo it. A saga with compensation would be the wrong mental model.
Recovery means continuing forward from durable state.

## Decision

The orchestrator is a Postgres-backed state machine with persisted requests and steps.

### Data model

- `deletion_requests`: request ID, user ID, unique idempotency key, status
  (`pending → running → completed | failed`), tombstone epoch, timestamps, sanitized last
  error. A partial unique index on `user_id` for non-terminal statuses prevents two active
  requests for the same user.
- `deletion_steps`: one row per step with a fixed position, status
  (`pending → running → done | failed`), attempts, `next_attempt_at`, lease deadline,
  timestamps, and last error.
- `evidence_reports`: the exact raw signed envelope bytes for a completed request.

Request creation inserts the request and all its step rows in one transaction. The API
returns `202 Accepted` with `request_id`; a worker executes steps asynchronously. The CLI
can poll status or wait.

### Fixed step order

Final order in v1:

1. `tombstone_identity`
2. `fence_profile`
3. `fence_orders`
4. `fence_search`
5. `delete_profile`
6. `anonymize_orders`
7. `evict_search`
8. `revoke_keys`
9. `verify_and_sign`

The order is intentional: establish the canonical tombstone/epoch, fence every service
before mutating policy data, apply policies, revoke keys, then verify and sign. Steps are
registered incrementally as their services are built during milestones M2–M6; the final
list above is the target.

### Claiming and retries

- A worker claims a runnable step (`pending` and due, or `running` with an expired lease)
  using `FOR UPDATE SKIP LOCKED`, sets a lease deadline, and increments attempts.
- On success it marks the step `done`. When all steps are done, the request becomes
  `completed`.
- On a retryable failure (network error, 5xx, unavailable dependency, verifier "not yet
  converged"), the step returns to `pending` with exponential backoff and an attempt cap.
- On a non-retryable state error (for example erase before fence), the step and request
  become `failed` with a visible error. A later request with a new idempotency key can
  safely resume because tombstones and fences are durable and every handler is idempotent.
- If the orchestrator crashes after a downstream effect but before marking the step done,
  the lease expires and another worker re-runs the step. Execution is therefore
  **at-least-once**; every handler must be idempotent.

### Idempotency at each boundary

| Boundary | Mechanism |
|---|---|
| Client → orchestrator | Unique `Idempotency-Key`; duplicate returns the same request ID |
| Active request per user | Partial unique index; conflicting POST returns `409` with the active request ID |
| Identity tombstone | Unique user tombstone; repeated call returns the same epoch |
| Fence install | Monotonic upsert; same epoch is a no-op |
| Profile delete | `DELETE` is naturally idempotent |
| Orders anonymize | `WHERE anonymized_at IS NULL` guard |
| Search evict | Set delete + unique evict outbox event per `(user_id, epoch)` |
| Key revoke | Ledger lookup returns the existing revocation record without appending |
| Evidence | Store envelope + mark step done in one orchestrator transaction; keep the first envelope on conflict |

### Forward recovery, not rollback

If a step fails, the request either retries or becomes visibly failed. Nothing tries to
recreate deleted rows or un-revoke a key. Tombstone and fence rows remain, so a later
attempt cannot let ordinary writes back in. The user/operator can inspect the failed step
and retry with a new request if needed.

## Alternatives considered

- **Synchronous HTTP orchestration.** The caller waits for all services, partial progress
  is lost on a timeout, and there is no durable record of which steps completed.
  Rejected.
- **In-memory goroutines or a queue without persistence.** Fast to write, but a restart
  loses work and duplicate requests are hard to make idempotent. Rejected.
- **Temporal, Cadence, or a Kafka-based saga.** These solve the problem but hide the state
  machine, leases, and idempotency that make this project educational. They also add local
  infrastructure. Excluded by scope.
- **Two-phase commit / XA.** Not supported across all participants (especially the ledger
  and HTTP services), blocking on failures, and unnecessary when effects are monotonic.
  Rejected.
- **Pure choreography (services react to events).** Harder to observe and debug; still
  requires durable state and idempotent consumers. A central state machine is easier to
  explain and demo. Rejected for v1.
- **Compensation/undo.** Deleting data is not reversible; recreating it from an old copy
  could violate the deletion request. Forward completion is the only safe recovery.
- **One giant database transaction across services.** Impossible with separate databases
  and would hold locks across network calls. Rejected.

## Consequences

**Positive**

- Client retries, service outages, and orchestrator restarts do not silently duplicate
  effects or lose the request.
- The request's progress is queryable; the demo can show each step.
- The design does not require new infrastructure beyond Postgres.
- Forward-only recovery matches the semantics of deletion.

**Costs and risks**

- The orchestrator database is critical state; losing it loses request progress (tombstones
  and fences still protect data in services).
- Every downstream operation must be idempotent; adding a new step requires an explicit
  idempotency story.
- Lease expiry can cause a paused worker's step to execute concurrently with a new worker;
  handlers must tolerate at-least-once execution.
- There is no automatic undo if a step fails permanently. A failed request is visible and
  may require operator action.
- Retry tuning (attempts, backoff, verify wait) is configuration, not correctness; defaults
  should make tests fast and must be documented in the implementation guide.

## Interview questions

1. Why is at-least-once step execution acceptable here? What property must every handler
   have, and how is it achieved for Orders, Search, and Keys?
2. How does the orchestrator recover if it crashes after calling a service but before
   marking the step done? What prevents a duplicate effect?
3. Why is there no compensation step in this saga? When would compensation make sense in a
   different system?
4. How do duplicate client requests and concurrent different requests for the same user
   behave? Which database constraints enforce that?
5. What is a step lease, why can two workers execute the same step, and why is that still
   safe?
