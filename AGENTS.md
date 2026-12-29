# AGENTS.md — working rules for Luthen

This file is the operating manual for any AI agent (or human) working in this repository.
Read it before touching code.

## 1. Read order for every session

1. `AGENTS.md` (this file)
2. `docs/architecture.md` — how the system works and why
3. `docs/implementation.md` — repository layout, APIs, schemas, milestone plan
4. The ADR(s) relevant to the milestone you are building (`docs/adr/`)

Do not ask the user to re-explain the project or re-open scope decisions that are locked in
the docs. The ADRs are the source of truth for **what was decided**. The architecture and
implementation guide are the source of truth for **what exists**. If those conflict, stop
and flag the conflict explicitly, then fix the docs in the same change.

## 2. Ownership and working agreement

- The agent writes all code, tests, scripts, and docs.
- The user is the product owner and reviewer. Their job is to learn the design, read the
  ADRs, run the demo, and ask questions.
- Explain decisions as you build; do not just dump code. For each milestone, give the user:
  - a short walkthrough of the relevant ADR,
  - the exact command to run the acceptance test.
- Defer the five interview questions until the final project wrap-up (M7), not per milestone.
- Scope is locked. Do not start a scope debate, do not produce another "v0.next" scope doc,
  and do not add features because they seem interesting. Build v1 one milestone at a time.
- If a real blocker requires a scope or design change, ask one crisp question with a
  recommendation. Otherwise decide and move.
- Prefer finishing the current milestone over polishing future milestones.

## 3. What Luthen is (locked v1)

Luthen is a small distributed data-deletion orchestrator. One API call deletes or anonymizes
a user across three services, fences live writes, revokes the user's backup key, and returns
tamper-evident signed evidence.

**Tagline:** *Erase the data. Keep the proof.*

**Services:** Identity, Profile, Orders, Search, Keys, Orchestrator, Verifier.

| Service | Data / job | Policy |
|---|---|---|
| Identity | Tombstones and sessions | Tombstone user, revoke sessions |
| Profile | User profiles | Hard delete |
| Orders | Customers and orders | Anonymize PII, retain financial fields |
| Search | Source docs + outbox + derived index | Evict from source and derived index |
| Keys | Per-user DEKs + revocation ledger | Revoke all keys for the user |
| Orchestrator | Deletion request and step state | Run the saga idempotently |
| Verifier | Residual checks + Ed25519 signing key | Verify and sign the evidence report |

**Stack:** Go, Postgres (one server, separate logical DB per service), REST/JSON, Docker
Compose, local encrypted blob store behind a `BlobStore` interface, append-only ledger file
on its own volume, Ed25519.

**Explicitly out of scope for v1:** legal holds, analytics service, UI, Kubernetes,
Terraform, Temporal, Kafka, MinIO/S3, Toxiproxy, LocalStack, external search engine,
KMS/HSM, key rotation, Merkle audit log, multi-region, load testing, and a crash/chaos
"resilience" identity. Put future ideas in `docs/future-work.md`; do not implement them.

## 4. Non-negotiable correctness rules

These are the rules that make the guarantees true. Do not "simplify" them away.

### 4.1 Write fencing (ADR-002)

- Every mutating transaction in a fenced service runs at `READ COMMITTED`, explicitly.
- `user_fence` is the **first lock** acquired in the same database transaction as the data
  mutation. No separate connection, no helper that checks on another pool connection, and
  no external RPC while holding the lock.
- Write path: `INSERT INTO user_fence (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, then
  `SELECT status, epoch FROM user_fence WHERE user_id = $1 FOR SHARE`.
  Never use `FOR KEY SHARE` (it does not conflict with the fence update).
- If the `SELECT ... FOR SHARE` returns zero rows, fail closed. If status is `fenced`,
  reject with HTTP 409. Do not mutate data.
- Fence install: upsert `status = 'fenced'` with a monotonic epoch, using:
  `WHERE user_fence.epoch < EXCLUDED.epoch OR (user_fence.epoch = EXCLUDED.epoch AND user_fence.status <> 'fenced')`.
- Delete/erase path locks `user_fence` first (`FOR UPDATE`), then mutates data rows.
- Lock order everywhere: `user_fence` first, then data rows.
- Never delete or purge `user_fence` rows. They contain only opaque UUIDs and epochs.
- Fence all registered services before applying deletion policies.
- Guarantee #1 is defined by **fence commit time**: a write whose fence lock is acquired
  after the fence commit is post-fence and gets 409; earlier writes are pre-fence and must
  be removed by the policy.

### 4.2 Search derived index (ADR-005)

- The derived index DB has its own `derived_user_fence` table. Checking only the source DB
  fence is a TOCTOU bug and is forbidden.
- Index upsert handler (one transaction in the index DB): fence-row `INSERT ... ON CONFLICT
  DO NOTHING` + `SELECT ... FOR SHARE`; drop the event if the row is missing/fenced or if
  `event.epoch < fence.epoch`; otherwise upsert the document.
- Index evict handler (one transaction in the index DB): monotonic upsert of `fenced` into
  `derived_user_fence`, then delete all documents for the user.
- Outbox events carry document IDs and metadata only, never document content/PII.
- The worker is at-least-once; re-delivery must be harmless. Processed events are marked
  only after the index update succeeds.
- The verifier polling for convergence is a backstop, never the race-prevention mechanism.

### 4.3 Scoped key revocation (ADR-006)

- Backups are encrypted with per-user DEKs; DEKs are wrapped by a KEK that is not stored in
  the key DB.
- Revocation is **ledger-first**: append to the ledger file, `fsync()` the file, then update
  the key DB. Never DB-first.
- Ledger lines are checksummed and hash-chained. A torn final line is detected and truncated
  to the last valid record on startup; corruption before the tail is fatal (fail closed).
- The ledger lives on its own Docker volume, isolated from Postgres volumes.
- Both `Unwrap` and `GetOrCreateDEK` check the ledger. No un-invalidated plaintext DEK cache.
- Revocation is by `user_id`, blocking all current and historical keys for that user.
- Key operations are serialized so a concurrent backup cannot mint a key after a revocation
  commits.
- Blob names are opaque UUIDs; never use raw `user_id` or email as a filename.
- Call it **scoped key revocation**, not true crypto-shredding. The offline KEK + wrapped
  DEK limitation must stay documented.

### 4.4 Signed evidence (ADR-007)

- Envelope: `{"payload_b64": "...", "signature_b64": "...", "key_id": "..."}`.
- Sign and verify the **decoded `payload_b64` bytes directly**. Never unmarshal and
  re-marshal before verifying.
- Ed25519 signing keypair belongs to the verifier and is separate from orchestrator DB
  credentials. Private keys are never committed.
- `subject_ref = HMAC-SHA256(pepper, user_id)`; no raw user IDs or PII in the report.
- Payload includes `schema_version`, `request_id`, `subject_ref`, `tombstone_epoch`,
  `verified_at`, `verifier_key_id`, `registered_services`, `policy_manifest_hash`,
  per-service results, key revocation status, and `limitations`.
- Only sign after every registered service reports zero residual PII, search has converged,
  and key revocation is confirmed. Evidence is issued only for completed requests.
- Wording: **tamper-evident completion evidence**, not "proof of deletion". Keep the
  limitations in the payload and docs.

### 4.5 Orchestrator and Orders

- Orchestrator requests and steps are persisted in Postgres. Duplicate idempotency keys
  return the same request ID. Steps use leases and idempotent handlers so a restarted
  orchestrator can resume without duplicate effects. There is no compensation/undo for a
  deletion; recovery is forward completion.
- Orders anonymization keeps the customer row and order rows so foreign keys and financial
  fields stay intact. PII columns are nulled, guarded by `anonymized_at IS NULL` so retries
  do not mutate twice. Never touch `amount_cents`, `currency`, `status`, or order IDs.

## 5. Milestone workflow

The build plan is M0 through M7 in `docs/implementation.md`.

1. Read `AGENTS.md` and the current docs to confirm the milestone state.
2. Read the ADR(s) for that milestone.
3. Implement the smallest complete slice for the milestone, including migrations, handlers,
   and an acceptance test.
4. Run formatting, unit tests, integration tests, and the milestone acceptance command.
5. Update the relevant docs (README, architecture, implementation, or ADR index) and any
   docs that became stale. ADRs are immutable once accepted: if a decision changes, add a
   new ADR that supersedes the old one.
6. Commit with good hygiene. Tell the user what to run; defer the five interview questions until
   the final project wrap-up.

Do not start milestone N+1 until milestone N's acceptance test passes.

## 6. Definition of done for a milestone

- [ ] Code builds with `go build ./...`
- [ ] `gofmt` / `go vet ./...` clean
- [ ] Unit and integration tests for the new behaviour pass
- [ ] The milestone acceptance test runs from a clean `make up`
- [ ] No secrets, PII, plaintext DEKs, or generated binaries committed
- [ ] Relevant ADR read; deviations resolved or documented
- [ ] Relevant docs updated with any changed behavior or status
- [ ] User-facing summary includes ADR explanation and run command (interview questions are
      deferred to final project wrap-up)

## 7. Commit hygiene

Use Conventional Commits, imperative lowercase summaries, no trailing period:

- `docs:` documentation, ADRs, repository guides
- `feat(scope):` new behaviour
- `fix(scope):` bug fix
- `test(scope):` tests only
- `refactor(scope):` no behaviour change
- `chore(scope):` tooling, deps, repo maintenance
- `build(scope):` build/Compose/Makefile changes

Rules:

- One logical change per commit. Keep commits buildable when code exists.
- Commit in small, reviewable slices; do not batch a whole milestone into one commit.
  Split large features by layer (types/store, clients, worker/API, binary wiring, CLI,
  tests, acceptance script, docs) and split large test files by test group when practical.
- Push after every verified commit. Run the relevant build/tests before pushing; do not
  leave a stack of local commits unpushed. If a pushed slice needs correction, add a
  small `fix(...)` commit and push it immediately.
- Fold documentation updates into the normal milestone commit (or an unscoped `docs:` commit).
- Do not commit `.env`, keys, database volumes, binaries, coverage files, or downloaded data.
- Do not rewrite pushed history without explicit user approval.
- Never leave the repo dirty at the end of a session.
- The initial repository history is intentionally three commits: README, AGENTS, and docs.
  After that, follow normal milestone commits.

## 8. Code and repo conventions

- One Go module: `github.com/arnavsx3/luthen`. Small binaries under `cmd/`, shared logic
  under `internal/`.
- Standard library `net/http` for HTTP; `pgx/v5` for Postgres. No web framework, ORM, or
  message broker.
- REST/JSON APIs. Validate input at the boundary. Return consistent JSON errors.
- Each service owns its database and DB role. No cross-database SQL. Cross-service state
  moves only through APIs (except keys' own DB/ledger, search's two owned DBs, and tests
  that simulate restores).
- SQL must be parameterized. Migrations are plain `.sql` files per service.
- Use `context.Context` on all I/O. Handle shutdown gracefully. Log structured messages,
  never PII, tokens, plaintext DEKs, or secrets.
- Keep functions small and names direct. Comment only non-obvious invariants (especially
  fence/lock ordering).
- Prefer clarity over cleverness. This is a portfolio project: an interviewer should be able
  to read any core file and understand it.

## 9. Testing rules

- Every guarantee and every non-negotiable rule above needs a test.
- Unit-test pure logic; use real Postgres for integration and concurrency tests. Do not
  fake row-lock behaviour with mocks.
- Concurrency tests must use deterministic barriers/latches, not sleeps. Use test-only
  hooks (ADR-008) for delays, failures, and ordering.
- The randomized correctness harness is sequential/low-concurrency, defaults to 1,000
  fixed-seed scenarios, and is not a load test. Print the seed on failure.
- Include a CI check that generated evidence JSON contains none of the seeded PII strings.
- No Toxiproxy, MinIO, LocalStack, chaos frameworks, or load-testing infrastructure.

## 10. Security and data handling

- v1 is a local demo system. Do not expose it to the public internet; no multi-tenant auth
  is in scope. State this in docs rather than inventing an auth system.
- Synthetic data only in seeds and tests. Never put real personal data in the repo.
- Secrets live in env vars or gitignored local files. Provide `.env.example` with safe
  placeholders.
- Fail closed: on ambiguous fence state or ledger/key-service errors, reject the operation
  and let the orchestrator retry.
- Do not silently broaden a guarantee. Every claim in the README must match the guarantees
  and limitations in the ADRs.

## 11. Current state

See `README.md`, `docs/architecture.md`, and `docs/implementation.md` for the current
system state. Keep those docs accurate so the next session can start in under five minutes.
