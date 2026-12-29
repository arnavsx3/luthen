# Architecture Decision Records

An ADR records a decision that was made, the context around it, the alternatives that were
rejected, and the consequences. The goal is that a future reader (or interviewer) can see
**why** Luthen works the way it does, not just what the code does.

All ADRs below are **Accepted** and dated 2026-12-21. They are immutable once accepted: if
a decision changes, add a new ADR that supersedes the old one and update the links here.
See [AGENTS.md](../../AGENTS.md) for the workflow.

## Index

| ADR | Decision | Why it matters |
|---|---|---|
| [ADR-001](001-stack-and-boundaries.md) | Go, Postgres, REST, Docker Compose; one Postgres server with service-owned logical DBs; local BlobStore; separate ledger volume | Keeps the stack small while preserving real service/transaction boundaries |
| [ADR-002](002-write-fencing.md) | Per-service `user_fence` row; `READ COMMITTED`; fence lock first; `FOR SHARE` writes; monotonic `FOR UPDATE`-conflicting upsert; fail closed on zero rows | Prevents a write racing deletion from resurrecting data |
| [ADR-003](003-orchestrator-state-machine.md) | Persisted request + ordered steps; idempotency keys; leases; at-least-once execution; forward recovery | Makes multi-service deletion retryable and resumable without distributed transactions or undo |
| [ADR-004](004-deletion-semantics.md) | Profile hard delete; Orders customer row retained with PII nulled and financial fields untouched; `anonymized_at` guard | Defines "deleted" per service and keeps financial records referentially valid |
| [ADR-005](005-derived-search-index.md) | Source outbox with IDs/metadata only; worker; `derived_user_fence` inside the index DB; stale/fenced upserts dropped | Eliminates the cross-database TOCTOU race that could resurrect search documents |
| [ADR-006](006-scoped-key-revocation.md) | Per-user DEK/KEK envelope encryption; ledger-first + fsync; checksummed hash chain; separate volume; checks on unwrap and key creation | Revocation survives key-DB restore; honest "scoped key revocation, not crypto-shredding" claim |
| [ADR-007](007-signed-evidence.md) | Separate verifier + Ed25519; envelope `{payload_b64, signature_b64, key_id}`; sign exact bytes; HMAC subject; manifest hash; limitations | Offline-verifiable, tamper-evident evidence without PII or canonicalization ambiguity |
| [ADR-008](008-deterministic-testing.md) | Unit + real-Postgres integration + deterministic barriers/hooks + 1,000-scenario randomized correctness harness; no chaos/load infra | Reproduces the races that matter without turning the project into an ops/chaos project |

## Reading paths

- **New to the project:** ADR-001 → ADR-002 → ADR-005 → ADR-006 → ADR-007.
- **Building M0:** ADR-001.
- **Building M1:** ADR-002.
- **Building M2:** ADR-003.
- **Building M3:** ADR-004.
- **Building M4:** ADR-005.
- **Building M5:** ADR-006.
- **Building M6:** ADR-007.
- **Understanding the test strategy:** ADR-008.

## Related documents

- [Architecture](../architecture.md) — how the pieces fit together.
- [Implementation guide](../implementation.md) — layout, APIs, schemas, milestones.
- [Handoff](../../handoff.md) — what exists now and what is next.
