# Handoff

**Last updated:** 2026-12-25
**Repository:** https://github.com/arnavsx3/luthen
**Branch:** `main`
**Current milestone:** **M0 complete** — scaffold and local topology verified; **M1 is next**
**Remote:** `origin` is linked; M0 commits are pushed to `main`.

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

**M0 is complete.** The repository now has a Go 1.27 module with health-only service
binaries, a multi-stage Dockerfile, a Docker Compose topology with one Postgres 17 server
(seven logical databases and restricted roles), named `pgdata`, `ledger`, and `blobs`
volumes, plain SQL migrations for all seven databases, an idempotent migration runner, Make
targets, `.env.example`, structured logging, `/healthz` and `/readyz` on every service, and
a deterministic, rerunnable synthetic seed fixture. The CLI is a usage-only stub; no
deletion, fencing, outbox, key, or evidence behavior exists yet. The next session starts at
M1 (see §6).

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
| M1 | Identity tombstone + fence protocol + Profile write/delete | **Next** | Post-fence write gets 409; pre-fence write is deleted |
| M2 | Orchestrator state machine, idempotency, retries, step leases | Pending | Duplicate request same ID; restart resumes without duplicate effects |
| M3 | Orders anonymize + retain | Pending | 0 residual PII; financial totals/count unchanged; retry is a no-op |
| M4 | Search source + outbox + worker + derived index | Pending | Index converges to 0; delayed stale upsert cannot resurrect a doc |
| M5 | Keys + ledger + encrypted backup/restore | Pending | Unwrap fails after revocation and after key-DB restore |
| M6 | Verifier + signed evidence + offline verify CLI | Pending | Report verifies; tampering fails; scope/limitations present |
| M7 | Demo, README polish, randomized correctness harness, resume bullets | Pending | One-command seed → delete → evidence → restore → decrypt fails |

The full milestone details, APIs, schemas, and repository layout are in
`docs/implementation.md`. Do not duplicate them here; update this table as work lands.

## 6. M0 complete and exact next step: M1

### M0 delivered (verified)

- Go 1.27 module `github.com/arnavsx3/luthen` with `pgx/v5` only; `internal/api` provides
  JSON/error helpers, `slog` logging, graceful HTTP serving, `/healthz`, and `/readyz`;
  `internal/config` provides env/port parsing.
- `cmd/{orchestrator,identity,profile,orders,search,keys,verifier,migrate,luthen}/main.go`;
  service binaries are health-only; `luthen` prints usage.
- Multi-stage `Dockerfile` builds every binary into one non-root runtime image.
- `docker-compose.yml`: one `postgres:17-alpine` (`127.0.0.1:5432`), seven databases and
  restricted roles via `scripts/postgres-init.sh`, one-shot `migrate` service gated before
  the seven app services, ports `127.0.0.1:8080`–`8086`, private Compose bridge network,
  named `pgdata`, `ledger`, and `blobs` volumes, Postgres and service healthchecks.
- `migrations/*/0001_init.sql` contain the §4 base schemas for all seven databases.
  `cmd/migrate` applies files lexically with `schema_migrations` tracking and per-file
  transactions, and is idempotent.
- `/readyz` checks DB ping + a known schema table (Search checks both DBs; Keys checks DB
  and ledger directory/file readability); returns 503 on failure.
- `Makefile` contract is present: `up`, `down`, `ps`, `logs`, `health`, `migrate`, `seed`,
  `test`, `integration`, `correctness`, `demo`, `fmt`, `vet` (later-milestone targets fail
  with "not implemented until Mx").
- `scripts/seed.sh` deterministically resets only demo UUID
  `11111111-1111-4111-8111-111111111111`: active fences, synthetic Profile (`.test` PII),
  Orders customer + 2 orders, 2 Search source docs + metadata-only outbox upsert events +
  matching index rows. No key/backup fixture.
- `.env.example`, `.gitignore`, `.dockerignore`, `config/policy-manifest.json` are in place.

M0 decisions recorded in `docs/implementation.md`: Compose runs migrations automatically as
a one-shot dependency before app services (so a clean `make up` is ready); `make migrate`
reruns the same service idempotently; migrate uses per-database DSN env vars; `/readyz`
performs the schema-table check.

Clean-volume acceptance command (wipes local Compose volumes):

```bash
docker compose down -v && make up && make health && make migrate && make seed && make seed && make test && go vet ./...
```

Verified 2026-12-25; step-by-step:

```text
make up        # build image, start Postgres, run migrate, start 7 services
make health    # every /healthz and /readyz green
make migrate   # idempotent no-op rerun
make seed      # deterministic; rerunning resets only demo rows
make test
go vet ./...
```

### Exact next step: M1

Read ADR-002 and `docs/implementation.md` §5.1, §5.2, §7.1, §9 (M1). Implement M1 only:

1. `internal/fence` helpers taking `pgx.Tx`: `AcquireForWrite`, `Install`,
   `LockFencedForErase`; callers begin `READ COMMITTED` explicitly; zero-row select fails
   closed; typed errors for fenced/not-fenced/epoch mismatch.
2. Identity endpoints: `POST /internal/v1/tombstones`, `GET /internal/v1/tombstones/{user_id}`,
   `POST /v1/sessions`; tombstone transaction installs fence epoch 1, inserts tombstone,
   revokes active sessions; sessions store SHA-256 token hash only.
3. Profile endpoints: `PUT/GET /v1/profiles/{user_id}`, `POST /internal/v1/users/{user_id}/fence`,
   `POST .../erase`, `GET .../attestation`; fence check first; hard delete; erase locks
   `user_fence FOR UPDATE` first and returns 0 rows on retry.
4. Wire `make integration` and real-Postgres tests with deterministic barriers (no sleeps):
   held pre-fence write commits then erase deletes it; post-fence write gets 409; erase
   without fence fails closed. Keep unit smoke tests.
5. Acceptance: delete the seeded demo user via Profile endpoints; post-fence write gets 409;
   held pre-fence write is deleted; `gofmt`, `go vet ./...`, `make test`, `make integration`
   pass; update handoff in the milestone commit; commit and push; give user ADR-002
   walkthrough and acceptance command (defer interview questions until final wrap-up).

Do not start M2.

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
