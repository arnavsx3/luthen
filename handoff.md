# Handoff

**Last updated:** 2026-12-26
**Repository:** https://github.com/arnavsx3/luthen
**Branch:** `main`
**Current milestone:** **M4 complete** — Search source, metadata-only outbox, derived index with its own fence, worker, attestation, and orchestrator steps 4, 7 verified; **M5 is next**
**Remote:** `origin` is linked; M0–M4 commits are pushed to `main`.

This file is the first thing to read after `AGENTS.md`. It records what actually exists,
what was decided, and exactly what the next session should do. Keep it short enough to read
in five minutes and current enough to trust.

## 1. What has been done

The repository was created from scratch with intentional, reviewable history:

| Commit | Message | Contents |
|---|---|---|
| 1 | `docs: add initial README` | Project pitch, architecture sketch, scope, guarantees, limitations, milestone plan |
| 2 | `docs: add agent working rules` | `AGENTS.md` — read order, locked scope, correctness rules, testing and commit hygiene |
| 3 | `docs: add project handoff` | This file |
| 4 | `docs: add architecture, implementation guide, and ADRs` | `docs/architecture.md`, `docs/implementation.md`, `docs/adr/001`–`008`, ADR index, future work |

Commit 4 lands immediately after this file. If any of those docs are missing, the setup was
not completed; restore them before starting code.

**M0 is complete.** The repository has a Go 1.27 module with health-only service
binaries, a multi-stage Dockerfile, a Docker Compose topology with one Postgres 17 server
(seven logical databases and restricted roles), named `pgdata`, `ledger`, and `blobs`
volumes, plain SQL migrations for all seven databases, an idempotent migration runner, Make
targets, `.env.example`, structured logging, `/healthz` and `/readyz` on every service, and
a deterministic, rerunnable synthetic seed fixture. At M0 the CLI was a usage-only stub;
M1 added fencing/Identity/Profile and M2 added the orchestrator and minimal CLI
request/status commands.

**M1 is complete.** The write-fencing protocol and both Identity and Profile M1 slices
exist and are covered by real-Postgres integration tests:

- `internal/fence`: `AcquireForWrite`, `Install`, and `LockFencedForErase` operate on an
  existing `pgx.Tx`; callers begin `READ COMMITTED` explicitly. The write path creates an
  `active` fence row if needed and locks it with `FOR SHARE`; `fenced` returns `ErrFenced`;
  a zero-row select fails closed with `MissingFenceRowError`. `Install` is the monotonic
  fence upsert. Erase locks `FOR UPDATE` first and rejects missing/active fences
  (`ErrNotFenced`) or wrong epochs (`ErrEpochMismatch`).
- `internal/api`: `DecodeJSON` rejects unknown/trailing fields; UUID path/body helpers use
  `pgtype.UUID` consistently.
- Identity: `POST /internal/v1/tombstones` (fence epoch 1 + tombstone + revoke active
  sessions in one transaction; idempotent by user; request ID reuse by another user gives
  `409 idempotency_conflict`), `GET /internal/v1/tombstones/{user_id}`, and
  `POST /v1/sessions` (fence write protocol first; returns token once; stores SHA-256 hash
  only).
- Profile: `PUT/GET /v1/profiles/{user_id}` (fence check first for writes; reads not
  fenced), `POST /internal/v1/users/{user_id}/fence`, `POST .../erase` (fence `FOR UPDATE`
  first; hard delete; retry returns 0 rows; fence row remains), and `GET .../attestation`.
- Tests: unit tests for JSON/UUID/session hashing/validation; integration tests under
  `-tags=integration` cover fence lock blocking with deterministic hooks/barriers, held
  pre-fence write then erase deletes it, post-fence write 409 without mutation, erase
  without fence 409, erase retries, attestation, Identity tombstone/session behavior, and
  request-ID conflicts. `make integration` is wired to real Postgres via
  `IDENTITY_TEST_DATABASE_URL`/`PROFILE_TEST_DATABASE_URL`.
- `scripts/acceptance-m1.sh` resets the seed and exercises the seeded demo user through
  Profile HTTP endpoints: pre-fence write, fence, post-fence 409, erase, 404 read,
  attestation, and idempotent erase retry.

**M2 is complete.** The durable orchestrator and its first three real steps exist:

- `migrations/orchestrator/0001_init.sql` already contained the durable tables; M2 wires
  them. `internal/orchestrator` owns request creation, status/evidence reads, the worker,
  and Identity/Profile step clients.
- Request creation validates `Idempotency-Key` (required, ≤128 chars) and JSON `user_id`;
  one transaction inserts `deletion_requests` and the M2 step rows (`tombstone_identity`
  position 1, `fence_profile` position 2, `delete_profile` position 5). Duplicate key +
  same user returns `202` with the same request ID and current status; key reuse by a
  different user returns `409 idempotency_conflict`; another key while the user has an
  active request returns `409 request_in_progress` with `details.request_id`; unique
  races re-read and resolve.
- Status endpoint returns the request fields, ordered steps, sanitized `last_error`, and
  `evidence_available`. Evidence endpoint serves stored envelope bytes verbatim when
  present, `409 evidence_not_ready` otherwise, and `404` for unknown requests; evidence
  remains empty until M6.
- Worker claims the oldest runnable step with `FOR UPDATE SKIP LOCKED`, increments
  attempts, sets a lease, marks the request `running`, and rejects later steps until every
  lower-position step is `done`. Completion/retry/failure updates are fenced by
  `attempts`, so stale workers lose after a lease takeover. Retry classification covers
  network/timeouts, 5xx/429/408, and verifier `409 verification_failed`; other 409/4xx are
  terminal. Exponential backoff uses `ORCH_RETRY_BASE`/`ORCH_RETRY_MAX`, and attempts are
  capped by `ORCH_MAX_ATTEMPTS`. Stored errors are sanitized codes/messages, never raw
  response bodies. `tombstone_epoch` is persisted from step 1 and read by steps 2/5.
- `cmd/orchestrator` requires `DATABASE_URL`, `IDENTITY_URL`, `PROFILE_URL`, parses the
  `ORCH_*` tuning envs, runs the worker loop, and shuts down gracefully. Compose sets the
  Identity/Profile URLs and tuning defaults.
- `cmd/luthen` now implements minimal `request [--wait]` and `status` commands for M2.
- Tests: unit tests for backoff, error sanitization/classification, network failures, and
  config defaults; integration tests (real Postgres + in-process Identity/Profile HTTP
  servers) cover lifecycle/effects, idempotency and validation, concurrent key/active
  races, controlled-clock retry backoff, non-retryable and max-attempt terminal failures,
  and lease takeover after a paused post-effect hook without duplicate effects. The test
  clock is far-future and test cleanup is scoped to those rows so the Compose worker
  (wall clock) cannot claim test requests. `make integration` passes
  `ORCHESTRATOR_TEST_DATABASE_URL`.
- `scripts/acceptance-m2.sh` seeds, stops Identity to hold a request non-terminal, creates
  via CLI, checks duplicate key returns the same request ID, stops/restarts Orchestrator
  while non-terminal, waits for completion, verifies ordered steps, evidence 409, exactly
  one tombstone, no profile, and CLI status output.

**M3 is complete.** Orders anonymizes PII while retaining financial rows. At the end of M3
the orchestrator ran five real steps (M4 later added the two Search steps):

- `internal/orders`: `PUT /v1/customers/{user_id}` and `POST /v1/orders` use explicit
  `READ COMMITTED` transactions with `fence.AcquireForWrite` first (`409 fenced`, failing
  closed on missing fence rows; `409 customer_not_found` when the customer row is absent).
  `POST /internal/v1/users/{user_id}/fence` is the monotonic fence upsert;
  `POST .../erase` locks the fence `FOR UPDATE` first, nulls customer PII with the
  `anonymized_at IS NULL` guard, nulls order shipping PII, and retains customer/order rows,
  IDs, financial columns, and FK links; retries are no-ops. `GET .../attestation` reports
  residual PII, retained orders, broken references, and `checked_at`. `cmd/orders` wires
  these routes.
- `internal/orchestrator`: real Orders clients and registered steps 3 (`fence_orders`) and
  6 (`anonymize_orders`); request plans now contain five steps at positions 1, 2, 3, 5, 6.
  `cmd/orchestrator` requires `ORDERS_URL` and Compose sets `ORDERS_URL: http://orders:8083`.
- Tests: Orders handler validation plus real-Postgres integration coverage for fence-before-
  write ordering, held pre-fence customer/order writes blocking fence then being anonymized,
  post-fence 409s without mutation, wrong-epoch rejection, financial signature/count
  preservation, FK/reference integrity, attestation counts, and `anonymized_at` no-op retry.
  Orchestrator integration tests cover the five-step lifecycle and real Orders effects;
  `make integration` passes `ORDERS_TEST_DATABASE_URL`.
- `scripts/acceptance-m3.sh` seeds the demo user, runs a deletion request through Compose,
  and verifies retained order rows with unchanged financial fields/counts/FKs, all customer
  and shipping PII nulled, attestation residual PII 0 and broken references 0, erase retry
  leaving `anonymized_at` and financials unchanged, and post-fence writes returning
  `409 fenced`. `scripts/acceptance-m2.sh` expectations were updated to the five-step plan.

**M4 is complete.** Search evicts across its source database and derived index, and the
orchestrator runs seven real steps:

- `internal/search`: explicit `READ COMMITTED` source transactions use
  `fence.AcquireForWrite` first for document writes; writes upsert a monotonic version and
  enqueue metadata-only `upsert` outbox rows (IDs/op/epoch/timestamps only). `InstallFence`
  and `Erase` use the shared fence protocol; erase locks `user_fence FOR UPDATE`, deletes
  source documents, and enqueues at most one `evict` event per `(user, epoch)` via the
  partial unique index plus `ON CONFLICT DO NOTHING`, so retries are idempotent.
  `Search` implements the optional literal case-insensitive substring query over the
  derived index. `Attestation` reports `residual_pii = source + derived`, both residual doc
  counts, pending outbox count, oldest-pending age in ms, and `checked_at`.
- Index handlers: `ApplyUpsert` locks/creates `derived_user_fence FOR SHARE` inside the
  index transaction, drops missing/fenced/old-epoch events without writing, enforces
  `EXCLUDED.version >= documents.version`, and commits atomically. `ApplyEvict`
  monotonically upserts the derived fence to `fenced` and deletes all derived documents;
  the fence row is never deleted and repeat evictions are harmless.
- Worker: `ProcessOnce` claims the oldest pending source outbox row with
  `FOR UPDATE SKIP LOCKED` in a source transaction, reads the current source document for
  upserts (skipping if deleted), applies the index transaction, and only then marks
  `processed_at`. On failure it rolls back the source transaction so the event stays
  pending and records a sanitized `last_error` separately. `RunWorker` polls and shuts
  down gracefully; `cmd/search` wires routes, both database readiness checks, and
  `WORKER_ENABLED`/`WORKER_POLL_INTERVAL`.
- Orchestrator: real Search clients call `POST /internal/v1/users/{id}/fence` at position 4
  (`fence_search`) and `POST .../erase` at position 7 (`evict_search`); plans now contain
  seven steps at positions 1–7. `cmd/orchestrator` requires `SEARCH_URL` (Compose sets
  `http://search:8084`), and `make integration` passes both Search test DSNs.
- Tests: unit handler/validation tests plus real-Postgres integration coverage for
  source fence ordering and post-fence 409s, version increment, PII-free metadata-only
  outbox rows, deterministic held-before-index-apply barrier proving a stalled pre-fence
  upsert cannot resurrect after eviction, delayed stale upsert after eviction, redelivery
  idempotency, derived fence lock serialization, erase idempotency, and attestation
  convergence. Orchestrator integration tests cover the seven-step lifecycle and Search
  source/index effects, with a far-future test clock keeping Compose workers from claiming
  test rows.
- `scripts/acceptance-m4.sh` seeds the demo user, verifies seeded source/derived
  convergence and metadata-only outbox, searches the derived index, runs a full deletion
  request through Compose, verifies all seven steps and Search attestation zeros, rejects
  post-fence document writes with `409 fenced` without mutation, verifies erase retry
  enqueues no duplicate evict, injects a delayed stale upsert and proves it is dropped and
  cannot resurrect a document, then confirms final convergence. `scripts/acceptance-m2.sh`
  and `scripts/acceptance-m3.sh` were updated to the seven-step plan and remain green.

The next session starts at M5 (see §6). Do not start M5 until reading ADR-006 and the M5
sections of `docs/implementation.md`.

## 2. Project in one paragraph

Luthen is a distributed data-deletion orchestrator. One request deletes or anonymizes a
user across three services, fences live writes so they cannot resurrect deleted data,
revokes the user's backup key through a durable ledger, and produces tamper-evident signed
evidence that the registered services reported zero residual PII at a point in time.

- **Profile:** hard delete.
- **Orders:** anonymize PII, retain financial fields and foreign keys.
- **Search:** source DB + outbox + worker + derived index; evict from both.
- **Identity:** tombstone, session revocation, deletion epoch.
- **Keys:** per-user DEKs, ledger-first revocation, local encrypted blobs.
- **Orchestrator:** durable, idempotent, resumable deletion saga.
- **Verifier:** residual checks + Ed25519-signed evidence, separate trust boundary.

Tagline: **Erase the data. Keep the proof.**

## 3. Locked decisions (do not re-litigate)

These are accepted in the ADRs. The user has explicitly closed the scope-debate phase.

- **Stack:** Go 1.27, Postgres 17, REST/JSON, Docker Compose. One Go module; small `cmd/`
  binaries; stdlib `net/http`; `pgx/v5`. No framework, ORM, Kafka, Temporal, Kubernetes,
  Terraform, MinIO, Toxiproxy, or external search engine.
- **Topology:** one Postgres server with separate logical databases and restricted roles per
  service. The revocation ledger is the only separate data volume that matters for the
  threat model. Local encrypted blob store behind a `BlobStore` interface.
- **Write fencing:** per-service `user_fence` row, `READ COMMITTED`, fence lock first,
  fail closed on zero rows, monotonic epoch, never purge fence rows. See ADR-002.
- **Orchestration:** persisted request + step rows, idempotency keys, leases, at-least-once
  step execution, forward recovery (no undo). See ADR-003.
- **Deletion semantics:** Orders keeps the customer row and orders; PII fields are nulled;
  financial fields untouched; `anonymized_at` guards retries. See ADR-004.
- **Search:** outbox events contain document IDs/metadata, never PII content. Derived index
  DB has its own `derived_user_fence`; stale/out-of-order upserts are dropped there. See
  ADR-005.
- **Keys:** ledger-first + `fsync`, checksummed/hash-chained lines, torn-EOF recovery,
  separate volume, check ledger on both unwrap and key creation, revoke by `user_id`, opaque
  blob names. This is **scoped key revocation**, not true crypto-shredding. See ADR-006.
- **Evidence:** envelope `{payload_b64, signature_b64, key_id}`; Ed25519 over the exact
  decoded payload bytes; verifier keypair separate from orchestrator credentials; HMAC
  subject reference; manifest-bound scope; limitations included. Call it tamper-evident
  completion evidence, not proof of deletion. See ADR-007.
- **Testing:** deterministic barriers and test-only hooks, real Postgres, no chaos
  infrastructure. A 1,000-case randomized correctness harness (sequential/low concurrency,
  not a load test). See ADR-008.
- **Name:** Luthen (Andor). Repo, binary, and docs use it consistently.

## 4. Guarantees and limits

**Guarantees for v1:**

1. Fence-honoring services reject writes after the fence commits; pre-fence writes are
   removed by the policy.
2. After completion, every registered service reports zero residual PII at `verified_at`.
3. The key service refuses to unwrap or create keys for revoked users, including after a
   key-DB restore, assuming the revocation ledger is durable.
4. Duplicate requests are idempotent; retries do not double-apply effects.

**Limits that stay visible:**

- Registered services only; no claim about unknown copies or third-party systems.
- Point-in-time observation; no guarantee against a future rogue write.
- Scoped key revocation, not true crypto-shredding. An attacker with the KEK and a wrapped
  DEK can decrypt offline.
- Legal holds are out of v1.
- v1 is a local demo; it is not hardened for public exposure and has no user auth.

## 5. Build plan and current status

| Milestone | Scope | Status | Acceptance |
|---|---|---|---|
| M0 | Go module, Compose, Postgres DBs/roles, migrations, health checks, Makefile, seed | **Done** | `make up` healthy; `make migrate` clean-volume idempotent; `make seed` rerunnable; `make test` and `go vet ./...` pass |
| M1 | Identity tombstone + fence protocol + Profile write/delete | **Done** | Post-fence write gets 409; pre-fence write is deleted |
| M2 | Orchestrator state machine, idempotency, retries, step leases | **Done** | Duplicate request same ID; restart resumes without duplicate effects |
| M3 | Orders anonymize + retain | **Done** | 0 residual PII; financial totals/count unchanged; retry is a no-op |
| M4 | Search source + outbox + worker + derived index | **Done** | Index converges to 0; delayed stale upsert cannot resurrect a doc |
| M5 | Keys + ledger + encrypted backup/restore | **Next** | Unwrap fails after revocation and after key-DB restore |
| M6 | Verifier + signed evidence + offline verify CLI | Pending | Report verifies; tampering fails; scope/limitations present |
| M7 | Demo, README polish, randomized correctness harness, resume bullets | Pending | One-command seed → delete → evidence → restore → decrypt fails |

The full milestone details, APIs, schemas, and repository layout are in
`docs/implementation.md`. Do not duplicate them here; update this table as work lands.

## 6. M4 complete and exact next step: M5

### M4 delivered (verified)

- `internal/search`: explicit `READ COMMITTED` source store with fence-first document
  writes, monotonic versions, metadata-only upsert outbox rows, monotonic source fence
  install, fence-locked erase with idempotent single-evict enqueue, derived index
  upsert/evict handlers, worker claiming with `FOR UPDATE SKIP LOCKED` and
  mark-processed-only-after-index-commit, optional substring search, and attestation
  counts/lag.
- `cmd/search`: document PUT, search query, fence, erase, and attestation HTTP endpoints,
  both database readiness checks, configurable worker enablement/poll interval, and
  graceful shutdown.
- Orchestrator steps 4 (`fence_search`) and 7 (`evict_search`) call real Search HTTP
  endpoints; plans have seven steps at positions 1–7. `cmd/orchestrator` requires
  `SEARCH_URL`, Compose supplies `http://search:8084`, and `make integration` passes
  `SEARCH_SOURCE_TEST_DATABASE_URL`/`SEARCH_INDEX_TEST_DATABASE_URL`.
- Tests: real-Postgres Search and orchestrator integration tests cover deterministic
  source and derived fence ordering, paused stale upsert dropped after eviction, delayed
  stale upsert cannot resurrect, version guard, redelivery idempotency, metadata-only
  outbox rows, post-fence 409s/erase retries/attestation, and the seven-step lifecycle.
- `scripts/acceptance-m4.sh` verifies full convergence, metadata-only outbox, post-fence
  409, erase retry no-op, and delayed stale-upsert rejection through Compose.
  `scripts/acceptance-m2.sh` and `scripts/acceptance-m3.sh` remain green with updated
  seven-step expectations.

M4 clean-volume acceptance command (wipes local Compose volumes):

```bash
docker compose down -v && make up && make health && make test && make integration && ./scripts/acceptance-m4.sh && test -z "$(gofmt -l .)" && go vet ./...
```

Verified 2026-12-26; step-by-step:

```text
make up                      # rebuild image, fresh Postgres, migrate, start 7 services
make health                  # every /healthz and /readyz green
make test                    # unit tests pass
make integration             # real-Postgres identity/profile/orders/search/orchestrator tests pass
./scripts/acceptance-m4.sh   # Search convergence, outbox privacy, and stale-upsert rejection pass
gofmt -l .                   # clean
go vet ./...                 # clean
```

`./scripts/acceptance-m2.sh` and `./scripts/acceptance-m3.sh` were also verified against
the same seven-step stack.

### Exact next step: M5

Read ADR-006, `docs/implementation.md` §4.7 (keys schema), §5.5 (Keys endpoints), §6
(step 8 `revoke_keys`), §7.3 (key ledger and crypto), §7.5 (backup helper), §7.6 (key DB
restore test), §8.2, and §9 (M5). Implement M5 only: keys service, ledger-first scoped key
revocation, local `BlobStore` and backup helper/CLI commands, key-DB backup/restore scripts
and local secret generation, orchestrator step 8, and the keys/restore integration tests.
Do not start M6 before M5 acceptance passes.

## 7. Things that will bite if forgotten

- **`READ COMMITTED` + fail closed:** write transactions must explicitly use it, and a
  zero-row fence select is an error, not "active".
- **Lock order:** `user_fence` first, then data. No external calls while holding the lock.
- **Search fence location:** the check that matters is inside `search_index`; source-only
  checks have a TOCTOU window.
- **Outbox contents:** document IDs/metadata only. Never copy profile/order PII into events.
- **Ledger first:** fsync the ledger before touching the key DB. Never invert this.
- **Evidence bytes:** sign the exact payload bytes. Do not unmarshal/re-marshal before
  verifying, and do not put raw user IDs/PII in the payload.
- **Test determinism:** use barriers/hooks, not sleeps. Real Postgres for lock behaviour.
- **Orchestrator leases:** step transitions are fenced by the claimed `attempts`; stale
  workers must lose. Handlers stay idempotent because at-least-once execution is expected.
  Orchestrator integration rows use far-future timestamps so the Compose worker cannot
  claim them; Search integration tests use the same far-future clock isolation for outbox
  events and lag.
- **Scope discipline:** no legal holds, analytics, chaos matrix, or performance marketing.

## 8. How the next session should begin

1. `git pull` and `git log --oneline` — confirm M4 commit(s) are present.
2. Read `AGENTS.md`, this file, `docs/architecture.md`, `docs/implementation.md`, and
   ADR-006 (plus ADR-003 and ADR-007 for existing orchestrator/evidence constraints).
3. Confirm the working tree is clean and Docker is available.
4. Run the M4 clean-volume acceptance command in §6 if baseline verification is needed.
5. Start the M5 slice exactly as described in §6. Do not start M6 early.

If the user asks a conceptual question, answer it and connect it to the relevant ADR. If
they ask for a new feature, put it in `docs/future-work.md` unless they explicitly change
the v1 scope.

## 9. Useful links

- [README](README.md)
- [Agent rules](AGENTS.md)
- [Architecture](docs/architecture.md)
- [Implementation guide](docs/implementation.md)
- [ADR index](docs/adr/README.md)
- [Future work](docs/future-work.md)
