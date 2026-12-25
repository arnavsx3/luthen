# Handoff

**Last updated:** 2026-12-25
**Repository:** https://github.com/arnavsx3/luthen
**Branch:** `main`
**Current milestone:** **M1 complete** — write fencing, Identity tombstone/sessions, and Profile write/erase/attestation verified; **M2 is next**
**Remote:** `origin` is linked; M0 and M1 commits are pushed to `main`.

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
a deterministic, rerunnable synthetic seed fixture. The CLI is a usage-only stub; no
deletion, fencing, outbox, key, or evidence behavior exists beyond M1.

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

The next session starts at M2 (see §6). Do not start M2 until reading ADR-003 and the M2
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
| M2 | Orchestrator state machine, idempotency, retries, step leases | **Next** | Duplicate request same ID; restart resumes without duplicate effects |
| M3 | Orders anonymize + retain | Pending | 0 residual PII; financial totals/count unchanged; retry is a no-op |
| M4 | Search source + outbox + worker + derived index | Pending | Index converges to 0; delayed stale upsert cannot resurrect a doc |
| M5 | Keys + ledger + encrypted backup/restore | Pending | Unwrap fails after revocation and after key-DB restore |
| M6 | Verifier + signed evidence + offline verify CLI | Pending | Report verifies; tampering fails; scope/limitations present |
| M7 | Demo, README polish, randomized correctness harness, resume bullets | Pending | One-command seed → delete → evidence → restore → decrypt fails |

The full milestone details, APIs, schemas, and repository layout are in
`docs/implementation.md`. Do not duplicate them here; update this table as work lands.

## 6. M1 complete and exact next step: M2

### M1 delivered (verified)

- `internal/fence` helpers with typed errors and fail-closed zero-row behavior; all
  mutating callers use `pgx.TxOptions{IsoLevel: pgx.ReadCommitted}` and keep the fence
  lock and data mutation in one transaction.
- Identity and Profile HTTP endpoints from `docs/implementation.md` §5.1–§5.2, wired into
  `cmd/identity` and `cmd/profile`.
- `make integration` runs real-Postgres tests (`-tags=integration -p 1`) with deterministic
  hooks/barriers, no sleeps for ordering; `internal/testutil` provides connection and
  lock-wait helpers for tests only.
- `scripts/acceptance-m1.sh` exercises the seeded demo user via Profile endpoints.

M1 clean-volume acceptance command (wipes local Compose volumes):

```bash
docker compose down -v && make up && make health && make test && make integration && ./scripts/acceptance-m1.sh && test -z "$(gofmt -l .)" && go vet ./...
```

Verified 2026-12-25; step-by-step:

```text
make up        # rebuild image, fresh Postgres, migrate, start 7 services
make health    # every /healthz and /readyz green
make test      # unit tests pass
make integration  # real-Postgres fence/Identity/Profile tests pass
./scripts/acceptance-m1.sh  # seeded Profile endpoints fence/erase/attestation pass
gofmt -l .     # clean
go vet ./...   # clean
```

### Exact next step: M2

Read ADR-003 and `docs/implementation.md` §5.7, §6, §6.1, §6.2, §7 (only if touching
fences), and §9 (M2). Implement M2 only: orchestrator schema/store, request creation and
idempotency key handling, step worker with leases/retries and forward recovery, HTTP
status/evidence endpoints (evidence empty until M6), and register steps 1, 2, and 5
(`tombstone_identity`, `fence_profile`, `delete_profile`) using real Identity/Profile
calls. Add deterministic test hooks and controlled-clock tests.

Acceptance for M2: duplicate idempotency key returns the same request ID; stopping and
restarting the orchestrator (or expiring a lease) resumes a non-terminal request without
duplicate effects.

Do not start M3 before M2 acceptance passes.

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
- **Scope discipline:** no legal holds, analytics, chaos matrix, or performance marketing.

## 8. How the next session should begin

1. `git pull` and `git log --oneline` — confirm the four setup commits.
2. Read `AGENTS.md`, this file, `docs/architecture.md`, `docs/implementation.md`, and
   ADR-001.
3. Confirm the working tree is clean and Docker is available.
4. Start the M0 checklist above.
5. Do not ask the user to choose a project or re-review scope. M0 is locked.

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
