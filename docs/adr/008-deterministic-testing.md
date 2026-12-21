# ADR-008: Deterministic fault hooks and correctness-focused testing

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-003](003-orchestrator-state-machine.md),
  [ADR-005](005-derived-search-index.md), [ADR-006](006-scoped-key-revocation.md)

## Context

The guarantees depend on races and failure timing: a write committing around the fence, a
stale index upsert arriving after eviction, an orchestrator restarting between steps, a
crash between ledger fsync and DB update, or a key DB restore. Tests that rely on
`sleep`/retries or random timing are flaky, and tests that mock the database cannot verify
row-lock behavior. On the other hand, adding Toxiproxy, MinIO, LocalStack, a chaos
framework, or a load-testing setup would add lots of infrastructure and push the project
toward an operations/chaos identity that this project explicitly does not want.

The project needs high confidence in a small set of correctness invariants, reproducible
in CI/local development, without pretending to be a production resilience benchmark.

## Decision

### Test layers

1. **Unit tests:** evidence encode/sign/verify, HMAC subject, ledger line/checksum/truncation,
   crypto wrap/unwrap, retry/backoff state transitions, pure helpers.
2. **Integration tests:** real Postgres, real transactions and SQL, HTTP handlers through
   `httptest` where useful. No fake row locks. Tests use dedicated test databases/DSNs and
   skip clearly when not configured.
3. **Concurrency/race tests:** real Postgres + deterministic barriers/hooks.
4. **Randomized correctness harness:** default 1,000 deterministic scenario seeds,
   sequential/low concurrency, checking invariants across generated data shapes and injected
   events. This is **not** a load test.
5. **One-command demo:** the end-to-end narrative; see `scripts/demo.sh`.

### Deterministic fault hooks instead of chaos infrastructure

Hooks are test-only Go interfaces/callbacks in `internal/testutil` (or injected into
workers/handlers through constructors). They are never exposed as production HTTP
endpoints, and production wiring leaves them nil/no-op.

Examples:

- Pause a source worker after it reads a document but before the index transaction
  (`BeforeIndexApply`), run eviction, then release it.
- Pause a write transaction after acquiring the fence share lock and before commit; start
  fence install and assert it blocks; release the write; assert deletion removes the row.
- Pause the orchestrator after a downstream effect but before marking a step done; expire
  the lease / restart the worker; assert idempotent completion.
- Fail the Nth HTTP call or key-DB update to exercise retry/backoff and ledger-first crash
  recovery.
- Hold an outbox event to force out-of-order/stale delivery; drive the worker with
  `ProcessOne` instead of the polling loop.
- Use controlled clocks for leases, backoff, and verify-wait timeouts.
- Simulate a key-DB restore with `pg_dump`/restore while leaving the ledger volume intact;
  restart the key service so startup reconciliation runs.

Use channels/barriers to order operations. Avoid sleeps for ordering or assertions; a
bounded polling helper (with a generous timeout) may wait for a condition after releasing
a barrier, but it must not be the mechanism that creates the race.

Service process restart tests (stopping/restarting the orchestrator or key service) are
normal lifecycle tests with the deterministic hooks above. There is **no** kill -9 chaos
matrix, no network fault proxy, no disk-failure simulation, and no multi-node partition
suite in v1.

### Required deterministic scenarios

- **Fence:** pre-fence write first → fence waits → erase deletes it; fence first →
  post-fence write gets 409; erase before fence → 409.
- **Search:** stale upsert paused then evicted → dropped; out-of-order old upsert after
  evict → dropped; worker crash after index commit before mark → redelivery converges.
- **Orchestrator:** duplicate idempotency keys; duplicate active request; crash/restart
  mid-step; retry of a completed effect does not double apply.
- **Orders:** PII nulled, financial count/sum/currency/status unchanged, FK valid, retry
  leaves `anonymized_at` unchanged.
- **Keys:** revoked user denied on both unwrap and get-or-create; key DB restore still
  denied; old wrapped DEK/key ID denied; ledger-first crash test; double revoke appends one
  record; torn tail truncated; mid-file corruption fails startup.
- **Evidence:** valid report passes offline verification; tamper payload/signature/key_id
  fails; manifest mismatch/missing service fails; no seeded PII or raw user ID in report;
  exact-byte signature check; no evidence on failed convergence.

### Randomized correctness harness

- Default 1,000 scenarios with a fixed default seed; seed and scenario index are printed on
  failure and overridable for extra runs. The number is a repetition count; **scenario
  diversity** is what matters.
- Each scenario uses a unique synthetic user and randomizes:
  - data shape (0–3 orders, 0–3 search docs, backup present/absent),
  - pre-fence/post-fence concurrent writes scheduled with barriers,
  - duplicate requests and retried steps,
  - delayed/reordered upsert events and injected transient failures via hooks,
  - occasional key-DB restore.
- Assertions: 0 post-fence writes accepted; 0 pre-fence writes surviving; 0 residual PII at
  completion; 0 broken order references and unchanged financial totals; retained records
  intact; unwrap/restore fails after revocation (including after key-DB restore); evidence
  verifies and contains no seeded PII/raw user ID.
- Runs sequentially or at low concurrency; quick enough for local/CI use. It is reported as
  a randomized correctness run, never as throughput/latency evidence or "5,000 scenarios"
  marketing.

### What we explicitly do not test or claim

- High availability, failover, multi-region, or network partitions.
- Power-loss/filesystem crash consistency beyond simulated torn ledger appends and
  restart hooks.
- Disk-full, memory exhaustion, or adversarial security/penetration testing.
- Throughput, sustained load, or latency SLOs. `p50/p95` completion time may be reported
  as informational for the demo, not as a load-test result.
- Toxiproxy, MinIO, LocalStack, chaos tooling, external search engines.

## Alternatives considered

- **Toxiproxy / network fault proxies.** Useful for network fault injection, but most races
  here are database lock/ordering races, which deterministic barriers reproduce better
  and more reliably. Adds another container and scope creep. Rejected.
- **Sleeps and probabilistic timing.** Flaky, slow, and often fail to hit the exact
  interleaving. Rejected for ordering/races.
- **Mocks/fakes for Postgres row locks.** Cannot prove the actual lock conflict behavior
  (`FOR SHARE` vs fence update, READ COMMITTED visibility). Rejected for the core
  invariants.
- **Only unit tests with a few happy-path integration tests.** Would miss the resurrection
  and restore races that are the point of the project. Rejected.
- **A chaos engineering suite / kill -9 matrix / SRE-style fault drills.** Different project
  identity and overlaps infrastructure/DR work; the user explicitly rejected framing Luthen
  around crash resilience. Rejected.
- **Load testing as the primary metric.** Correctness across 1,000 varied scenarios is more
  relevant than RPS for a deletion orchestrator; metrics must be honest. Rejected as a v1
  goal.
- **MinIO/LocalStack for blob storage.** Extra service, archived/community images, no
  correctness gain over a small `BlobStore` local implementation. Rejected.

## Consequences

**Positive**

- Races are reproduced deterministically and quickly against real Postgres.
- CI/local tests are stable and explain failures with seed/scenario information.
- No additional fault-injection infrastructure or cloud dependencies.
- The harness explores scenario diversity without inflating claims.
- Test hooks make failure paths (crash between ledger and DB, paused upsert) teachable and
  debuggable.

**Costs and risks**

- Test hooks and constructors add seams to internal code; they must remain test-only and
  obvious. Production wiring must leave them disabled.
- The randomized harness is only as good as its scenario matrix; 1,000 repetitions do not
  compensate for missing scenario types.
- Some real-world failures (power loss, kernel/filesystem behavior, multi-node partitions)
  are not covered and must be documented as out of scope.
- Restore integration tests need care to keep the ledger volume untouched and not corrupt
  other tests' state; run them serially or with isolated resources.

## Interview questions

1. How would you deterministically reproduce the "stalled worker resurrects a search
   document" race without sleeps or a network fault proxy?
2. Why use real Postgres instead of mocking the fence helper and data layer in tests?
3. What does the randomized correctness harness assert, and why is 1,000 scenarios with
   diverse scenarios more useful than 5,000 repetitions of the same case?
4. Which failure modes are intentionally outside the test suite, and how do you keep the
   README/evidence from overclaiming coverage?
5. How do you test "ledger-first" revocation ordering and recovery from a crash between
   the ledger append and the key DB update?
