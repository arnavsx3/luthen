# Handoff

**Last updated:** 2026-12-21
**Repository:** https://github.com/arnavsx3/luthen
**Branch:** `main`
**Current milestone:** none started — design/docs complete, **M0 is next**
**Remote:** `origin` is linked; the initial history is pushed after the four setup commits.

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

**No application code exists yet.** There is no `go.mod`, `docker-compose.yml`, migration,
Makefile, or test. Do not claim otherwise. The next session starts at M0.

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
| M0 | Go module, Compose, Postgres DBs/roles, migrations, health checks, Makefile, seed | **Next** | `make up` healthy; `make seed` creates demo user |
| M1 | Identity tombstone + fence protocol + Profile write/delete | Pending | Post-fence write gets 409; pre-fence write is deleted |
| M2 | Orchestrator state machine, idempotency, retries, step leases | Pending | Duplicate request same ID; restart resumes without duplicate effects |
| M3 | Orders anonymize + retain | Pending | 0 residual PII; financial totals/count unchanged; retry is a no-op |
| M4 | Search source + outbox + worker + derived index | Pending | Index converges to 0; delayed stale upsert cannot resurrect a doc |
| M5 | Keys + ledger + encrypted backup/restore | Pending | Unwrap fails after revocation and after key-DB restore |
| M6 | Verifier + signed evidence + offline verify CLI | Pending | Report verifies; tampering fails; scope/limitations present |
| M7 | Demo, README polish, randomized correctness harness, resume bullets | Pending | One-command seed → delete → evidence → restore → decrypt fails |

The full milestone details, APIs, schemas, and repository layout are in
`docs/implementation.md`. Do not duplicate them here; update this table as work lands.

## 6. Exact next step: M0

Start in `/home/arnav/luthen` and implement M0 only. Do not add business logic beyond what
M0 needs to prove the local topology.

### M0 tasks

1. **Go module and binaries**
   - `go mod init github.com/arnavsx3/luthen`
   - Create `cmd/{orchestrator,identity,profile,orders,search,keys,verifier,luthen}/main.go`.
   - For M0, each service binary can serve `/healthz` and `/readyz`; the CLI can print usage.
   - Shared HTTP/health/logging helpers under `internal/api`.
2. **Compose topology**
   - One `postgres:17-alpine` service.
   - Logical databases: `identity`, `profile`, `orders`, `search_source`, `search_index`,
     `orchestrator`, `keys`.
   - One restricted role per database; no cross-database grants.
   - Named volumes for Postgres data, ledger (`/var/lib/luthen/ledger`), and blobs
     (`/var/lib/luthen/blobs`).
   - Service containers on an internal Compose network. Expose orchestrator/verifier and
     the demo endpoints locally; do not expose Postgres publicly beyond localhost.
3. **Migrations**
   - Plain SQL under `migrations/<db>/`, applied in lexical order.
   - Land the base schema needed by seed and later milestones: `user_fence`,
     `derived_user_fence`, Identity tombstones/sessions, Profile profiles, Orders
     customers/orders, Search source docs/outbox, Search index docs, Orchestrator
     requests/steps, Keys user_keys. Exact fields are in `docs/implementation.md`.
   - Add `make migrate` and make it idempotent/re-runnable.
4. **Health and readiness**
   - `/healthz` is process liveness.
   - `/readyz` pings the service's own database(s) and returns 503 on failure.
   - Compose healthchecks use these endpoints. Search checks both DBs; keys checks DB and
     ledger readability.
5. **Makefile**
   - Target contract: `up`, `down`, `ps`, `logs`, `health`, `migrate`, `seed`, `test`,
     `integration`, `correctness`, `demo`, `fmt`, `vet`.
   - M0 must make `up`, `health`, `migrate`, and `seed` real. Targets for later milestones
     may exist as clear placeholders that fail with "not implemented until Mx".
6. **Seed**
   - Deterministic synthetic demo user (fixed UUID, clearly fake PII) in Profile, Orders,
     and Search source. Use direct SQL for M0; later milestones can replace it with API
     calls.
   - Seed must be safe to rerun: reset the demo rows, not the whole cluster.
   - Do not add a backup/key fixture until M5; the key service does not exist yet.
7. **Acceptance**
   - `make up` starts all services; every `/healthz` and `/readyz` is green.
   - `make migrate` succeeds from a clean volume.
   - `make seed` creates the demo user and is idempotent.
   - `make test` and `go vet ./...` pass (even if tests are only smoke tests at M0).
8. **Finish**
   - Update this handoff: mark M0 done, record commands that pass, list M1 as next.
   - Commit in logical slices (for example `build: scaffold Go module and services`,
     `build: add Postgres topology`, `feat(health): add health endpoints`,
     `chore(seed): add demo fixtures`, `docs(handoff): record M0`). Push.
   - Tell the user what to run, which ADR to read (ADR-001), and five interview questions.

### M0 anti-goals

- No deletion orchestration, fence handlers, outbox worker, key encryption, or evidence
  signing yet. M0 is infrastructure and schema only.
- Do not add a UI, auth system, Kubernetes manifests, external services, or a second
  Postgres.
- Do not redesign the scope. If a schema detail is genuinely underspecified, make the
  smallest choice consistent with the ADRs and record it in the implementation doc.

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
