# Handoff

**Last updated:** 2026-12-26
**Repository:** https://github.com/arnavsx3/luthen
**Branch:** `main`
**Current milestone:** **M5 complete** — Keys service, ledger-first scoped key revocation, orchestrator step 8 (`revoke_keys`), encrypted backup/restore helper and CLI, local `BlobStore`, key-DB backup/restore scripts, and local secret generation verified; **M6 is next**
**Remote:** `origin` is linked; M0–M5 commits are pushed to `main`.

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
orchestrator ran seven real steps at that milestone (M5 adds step 8):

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

**M5 is complete.** Keys provides ledger-first scoped key revocation, and the orchestrator
now runs eight real steps:

- `internal/keys`: AES-256-GCM wraps 32-byte DEKs under a 32-byte KEK with
  `user_id:key_id` AAD; `ParseKEK` validates base64; plaintext DEKs are returned to callers
  only, never cached or logged. The ledger stores `<sha256> <compact-json>\n` hash-chained
  records with field order `index`, `prev_hash`, `type=revoke_user`, `user_id`, `key_ids`,
  `revocation_epoch`, `request_id`, `revoked_at`. Startup verifies every line; an invalid or
  incomplete final record/fragment is truncated and fsynced, while earlier corruption fails
  closed without mutating the file. `Reconcile` deletes `user_keys` rows for ledger-revoked
  users. One service mutex serializes get-or-create, unwrap, revoke, reconcile, and ledger
  checks. Revocation appends+fsyncs the ledger before deleting live rows; replays return
  the original record and ensure DB cleanup. Unwrap, `UnwrapWrapped`, and get-or-create
  check the ledger first and return `ErrUserRevoked` (`403 user_revoked`) for revoked
  users. HTTP routes: `POST /internal/v1/keys/get-or-create`,
  `POST /internal/v1/keys/unwrap`, `POST /internal/v1/users/{user_id}/revoke`, and
  `GET /internal/v1/users/{user_id}/revocation`.
- `cmd/keys`: requires `DATABASE_URL` and `LUTHEN_KEK_B64`, reads `LEDGER_PATH`, runs startup
  reconciliation, and checks DB + ledger readiness. Compose provides a documented local-dev
  default KEK for clean checkout; `make secrets`/`scripts/generate-secrets.sh` writes a
  random KEK to gitignored `.env` (mode 600).
- `internal/blobstore`: `BlobStore` interface (`Put`/`Get`), local implementation validating
  canonical UUID IDs, atomic temp-file writes + rename, directory fsync, mode `0600`, blobs
  at `/var/lib/luthen/blobs/<uuid>.bin`.
- `internal/backup` + `cmd/luthen`: `backup create --user <uuid> --in <file>` obtains a DEK
  from keys, encrypts with AES-256-GCM as `nonce||ciphertext`, stores under a fresh opaque
  UUID blob ID, prints `{blob_id,key_id}`. `backup restore --user --blob-id --key-id
  [--out]` calls keys unwrap before reading/decrypting the blob, so revoked users fail
  without plaintext output and without touching the blob.
- `scripts/backup-keydb.sh` and `scripts/restore-keydb.sh`: demo/test key-DB-only backup and
  restore helpers. Backup uses `pg_dump --no-owner --no-privileges` and checks the dump for
  `public.user_keys`. Restore stops keys, drops/recreates `public` owned by `keys_app`,
  applies the dump as `keys_app`, and restarts keys so startup reconciliation runs. The
  separate ledger volume is never touched.
- Orchestrator step 8 (`revoke_keys`) calls keys revoke and validates `revoked=true`,
  matching `user_id`, `ledger_index > 0`, and a 64-char `ledger_hash`. Plans contain eight
  steps at positions 1–8. `cmd/orchestrator` requires `KEYS_URL`; Compose sets
  `http://keys:8085`. `make integration` passes `KEYS_TEST_DATABASE_URL`.
- Tests: keys unit tests for crypto/ledger/handlers plus real-Postgres integration tests for
  the HTTP lifecycle, ledger-first append before DB delete with injected post-ledger failure,
  idempotent replay (no extra ledger line), mutex serialization of get-or-create against
  revoke, key-DB restore keeping revocation denied and startup reconciliation clearing
  resurrected rows, torn-EOF truncation recovery, and fatal earlier corruption. Blobstore
  and backup unit tests cover opaque IDs/atomic writes and encrypt/decrypt/restore-denied
  behavior. Orchestrator integration/recovery tests run all eight steps, seed a live key,
  assert unwrap works before revocation and returns `403 user_revoked` after step 8, the
  live key row is deleted, and recovery resumes through step 8. M2–M4 acceptance scripts
  were updated to eight-step expectations.
- `scripts/acceptance-m5.sh`: exercises key mint + encrypted backup create/restore, a
  pre-revocation key-DB dump, a full deletion through Compose (8 steps), denied unwrap /
  get-or-create / restore after revocation with no plaintext file or stdout, durable
  revocation record + idempotent replay that leaves ledger bytes unchanged, key-DB restore
  with untouched ledger + reconciliation cleanup still denying access, and torn-EOF
  recovery truncating the appended fragment while revocation remains intact.

The next session starts at M6 (see §6). Do not start M6 until reading ADR-007 and the M6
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
| M5 | Keys + ledger + encrypted backup/restore | **Done** | Unwrap fails after revocation and after key-DB restore |
| M6 | Verifier + signed evidence + offline verify CLI | **Next** | Report verifies; tampering fails; scope/limitations present |
| M7 | Demo, README polish, randomized correctness harness, resume bullets | Pending | One-command seed → delete → evidence → restore → decrypt fails |

The full milestone details, APIs, schemas, and repository layout are in
`docs/implementation.md`. Do not duplicate them here; update this table as work lands.

## 6. M5 complete and exact next step: M6

### M5 delivered (verified)

- `internal/keys`: AES-256-GCM KEK wrap/unwrap with `user_id:key_id` AAD, checksummed
  hash-chained ledger (`<sha256> <compact-json>\n`, genesis prev_hash 64 zeros, fixed
  field order), startup verification, invalid/incomplete final record or fragment
  truncation + fsync, fatal earlier corruption without mutation, startup reconciliation
  deleting `user_keys` rows for ledger-revoked users, one mutex serializing all key
  operations, ledger-first revoke append+fsync before DB delete, idempotent replay, and
  ledger-first checks on get-or-create/unwrap/`UnwrapWrapped`.
- `cmd/keys`: requires `DATABASE_URL` and `LUTHEN_KEK_B64`, reads `LEDGER_PATH`, reconciles
  at startup, exposes `/healthz`, `/readyz` (DB + ledger validation), and the four key
  endpoints. Compose supplies the documented local-dev default KEK; `make secrets` runs
  `scripts/generate-secrets.sh` to write a random KEK into gitignored `.env` (mode 600).
- `internal/blobstore` + `internal/backup` + `cmd/luthen`: local `BlobStore` with canonical
  UUID validation, atomic temp+rename writes, directory fsync, and `0600`; AES-256-GCM
  backup helper storing `nonce||ciphertext` under opaque UUID blob IDs; CLI `backup create`
  and `backup restore` returning `{blob_id,key_id}` and restoring through keys unwrap so
  revoked users fail before the blob is read and write no plaintext.
- `scripts/backup-keydb.sh` and `scripts/restore-keydb.sh`: key-DB-only backup/restore demo
  helpers (dump validation, stop keys, recreate `public` owned by `keys_app`, apply as
  `keys_app`, restart keys for reconciliation); the ledger volume is untouched.
- Orchestrator step 8 (`revoke_keys`) calls keys revoke and validates response fields;
  plans contain eight steps at positions 1–8; `cmd/orchestrator` requires `KEYS_URL`
  (Compose `http://keys:8085`); `make integration` passes `KEYS_TEST_DATABASE_URL`.
- Tests: keys unit tests plus real-Postgres integration tests for HTTP lifecycle, ledger-
  first crash window with injected post-ledger DB failure, idempotent revoke replay,
  get-or-create/revoke mutex serialization, key-DB restore still denying and reconciliation
  clearing resurrected rows, torn EOF recovery, and fatal earlier corruption. Blobstore and
  backup unit tests cover opaque IDs/atomic writes and encryption/decryption/denied restore.
  Orchestrator integration/recovery tests exercise all eight steps, seed a live key,
  verify unwrap before revocation and `403 user_revoked` after step 8, assert live rows are
  deleted, and resume recovery through step 8. M2–M4 acceptance scripts now expect eight
  steps.
- `scripts/acceptance-m5.sh` verifies encrypted backup create/restore, pre-revocation key-DB
  dump, eight-step deletion, denied unwrap/get-or-create/restore after revocation with no
  plaintext output, durable/idempotent revocation record (ledger bytes unchanged on replay),
  key-DB restore leaving the ledger untouched and still denying after reconciliation, and
  torn-EOF truncation recovery preserving revocation.

M5 clean-volume acceptance command (wipes local Compose volumes):

```bash
docker compose down -v && make up && make health && make test && make integration && ./scripts/acceptance-m5.sh && test -z "$(gofmt -l .)" && go vet ./...
```

Verified 2026-12-26; step-by-step:

```text
make up                      # rebuild image, fresh Postgres/ledger/blobs volumes, start 7 services
make health                  # every /healthz and /readyz green
make test                    # unit tests pass
make integration             # real-Postgres identity/profile/orders/search/keys/orchestrator tests
./scripts/acceptance-m5.sh   # revocation, backup/restore, key-DB restore, torn-EOF pass
gofmt -l .                   # clean
go vet ./...                 # clean
```

`./scripts/acceptance-m2.sh`, `./scripts/acceptance-m3.sh`, and `./scripts/acceptance-m4.sh`
were also updated to the eight-step expectations and remain green.

### Exact next step: M6

Read ADR-007, `docs/implementation.md` §5.6 (Verifier endpoints), §5.7 (orchestrator
evidence endpoint), §5.8 (CLI `report`/`verify`), §6 (step 9 `verify_and_sign`), §7.4
(evidence assembly), §8.2, and §9 (M6). Implement M6 only: verifier service, manifest
load/hash, attestation polling and validation, HMAC subject reference, payload building,
Ed25519 signing, evidence storage/endpoint, orchestrator step 9 and evidence page, CLI
report/verify, local signing-key generation/trusted key file, and deterministic tests for
tamper failure, manifest mismatch, missing service, exact-bytes signing, and PII-free
reports. Do not start M7 before M6 acceptance passes.

## 7. Things that will bite if forgotten

- **`READ COMMITTED` + fail closed:** write transactions must explicitly use it, and a
  zero-row fence select is an error, not "active".
- **Lock order:** `user_fence` first, then data. No external calls while holding the lock.
- **Search fence location:** the check that matters is inside `search_index`; source-only
  checks have a TOCTOU window.
- **Outbox contents:** document IDs/metadata only. Never copy profile/order PII into events.
- **Ledger first:** fsync the ledger before touching the key DB. Never invert this.
- **Key checks:** both `Unwrap` and `GetOrCreateDEK` (and `UnwrapWrapped`) check the ledger
  before touching/decrypting; backups call keys unwrap before reading blobs. Never cache a
  plaintext DEK or treat key-DB state as revocation truth.
- **Keys test DB:** `make integration` passes `KEYS_TEST_DATABASE_URL`; keys integration
  tests must use unique user UUIDs and clean up their rows because the ledger is global and
  append-only (recording a revocation in a shared temp ledger is scoped to the test).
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

1. `git pull` and `git log --oneline` — confirm M5 commit(s) are present.
2. Read `AGENTS.md`, this file, `docs/architecture.md`, `docs/implementation.md`, and
   ADR-007 (plus ADR-003 and ADR-006 for orchestrator/ledger constraints).
3. Confirm the working tree is clean and Docker is available.
4. Run the M5 clean-volume acceptance command in §6 if baseline verification is needed.
5. Start the M6 slice exactly as described in §6. Do not start M7 early.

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
