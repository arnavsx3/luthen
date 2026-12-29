# Luthen

> **Erase the data. Keep the proof.**

![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white)
![Postgres 17](https://img.shields.io/badge/Postgres-17-4169E1?style=flat-square&logo=postgresql&logoColor=white)
![Docker Compose](https://img.shields.io/badge/Docker-Compose-2496ED?style=flat-square&logo=docker&logoColor=white)
![v1 complete](https://img.shields.io/badge/v1-complete-2ea043?style=flat-square)
![correctness](https://img.shields.io/badge/correctness-1000%2F1000%20scenarios-8957e5?style=flat-square)

Luthen is a distributed data-deletion orchestrator. One request deletes or anonymizes a
user across heterogeneous services, fences live writes, revokes backup keys, and produces
signed evidence that the deletion happened.

Named after Luthen Rael from *Andor* — a spymaster who erases identities and keeps the
receipts.

**Status:** v1 complete. Seven services, a durable nine-step deletion saga, signed evidence,
offline verification, a one-command demo, and a deterministic correctness harness.

## Quick start

Run the stack and the one-command demo (Docker and Go 1.27 required):

```bash
make up       # build image, generate local keys/pepper, start Postgres + 7 services
make health   # check /healthz and /readyz everywhere
make demo     # seed -> delete -> evidence -> tamper fails -> key-DB restore -> decrypt fails
```

The demo seeds a fresh synthetic user, creates an encrypted backup, deletes the user through
the orchestrator, verifies the signed report, rejects a tampered copy, shows anonymized
Orders rows, restores a pre-revocation key-DB snapshot, and proves decryption is still
refused. It picks fresh UUIDs each run and leaves the stack running; stop it with
`make down` (add `-v` to wipe local volumes).

## Why

Deleting an account is easy in one database and miserable across many.

- Profiles should be hard-deleted.
- Orders must keep financial fields but lose PII.
- Search indexes are derived and eventually consistent.
- Backups are immutable, so you cannot delete rows from them.

Most teams hand-write one-off scripts or soft-delete everything and call it done. Luthen is
a small, verifiable system that handles the hard parts: multi-semantics deletion,
live-write fencing, derived-index convergence, scoped key revocation, and signed evidence.

## What it does

One `POST /v1/deletion-requests` call starts a durable nine-step saga:

1. `tombstone_identity` — tombstone the user and revoke sessions.
2. `fence_profile`, `fence_orders`, `fence_search` — install per-service deletion fences.
3. `delete_profile` — hard-delete the profile.
4. `anonymize_orders` — null PII, retain orders and financial fields.
5. `evict_search` — delete source documents and enqueue a derived-index eviction.
6. `revoke_keys` — append a durable revocation ledger entry and remove wrapped DEKs.
7. `verify_and_sign` — verify zero residual PII and sign evidence with Ed25519.

The orchestrator persists requests and step leases in Postgres, retries transient failures,
and resumes forward after restarts. No distributed transactions, no undo.

## Architecture

```text
CLI / HTTP
    |
    v
Orchestrator ──> Identity (tombstone, deletion epoch)
    |
    +──> Profile  (hard delete)
    +──> Orders   (anonymize PII, retain financials)
    +──> Search   (source DB + outbox + worker + derived index)
    +──> Keys     (per-user DEK, revocation ledger)
    |
    +──> Verifier (residual checks, signed evidence)
```

Each service owns its own Postgres database. The key revocation ledger and encrypted blob
store live on separate Compose volumes. Cross-service state moves through HTTP APIs; the
only cross-service records are the deletion request, fence epochs, and the evidence report.

## The four hard parts

**1. Write fencing.** A write can pass a pre-check and commit after deletion. Every fenced
write locks its service's `user_fence` row in the same `READ COMMITTED` transaction as the
data mutation. Pre-fence writes commit first and are removed by the deletion policy;
post-fence writes receive `409 fenced` and mutate nothing. [ADR-002](docs/adr/002-write-fencing.md)

**2. Derived search index.** Row locks do not cross databases. Search writes enqueue
metadata-only outbox events; the worker updates a derived index that owns its own
`derived_user_fence`. Fenced or stale-epoch upserts are dropped inside the index
transaction, so a paused worker cannot resurrect a document after eviction.
[ADR-005](docs/adr/005-derived-search-index.md)

**3. Scoped key revocation.** Backups are encrypted with per-user DEKs wrapped by an
offline KEK. Revocation appends and fsyncs a hash-chained ledger line before touching the
key database, so restoring a pre-revocation key-DB snapshot cannot resurrect the key.
This is revocation through the key service, not true crypto-shredding.
[ADR-006](docs/adr/006-scoped-key-revocation.md)

**4. Signed evidence.** The verifier polls registered services for zero residual PII,
checks search convergence and key revocation, then signs the exact canonical payload bytes
with Ed25519. The report carries an HMAC subject reference, manifest hash, and explicit
limitations — no raw user ID or PII. `luthen verify` checks it fully offline.
[ADR-007](docs/adr/007-signed-evidence.md)

## Guarantees

1. Fence-honoring services reject writes after the fence commits; pre-fence writes are
   removed by the deletion policy.
2. After completion, registered services report 0 residual PII at `verified_at`.
3. The key service refuses to unwrap or create keys for revoked users, including after a
   key-DB restore, assuming the ledger is durable.
4. Duplicate requests are idempotent; retries do not double-apply effects.

## Limitations

- Registered, fence-honoring services only; no claim about unknown copies.
- Point-in-time observation; no future rogue-write guarantee.
- Scoped key revocation, not true crypto-shredding.
- Legal holds are out of v1.
- v1 is a local demo with no inter-service auth or public deployment hardening.

## Testing and correctness

| Command | What it covers |
|---|---|
| `make test` | Unit tests. No Docker required; integration tests skip without DSNs. |
| `make integration` | Real-Postgres integration and concurrency tests across all services, using deterministic hooks/barriers. |
| `make correctness` | Randomized correctness harness: default 1,000 fixed-seed scenarios against real Postgres and in-process services. Sequential/low concurrency; **not a load test**. |
| `make demo` | End-to-end Compose narrative described above. |

```bash
make test
make integration    # requires the Compose Postgres from `make up`
make correctness    # default 1,000 scenarios; override with CORRECTNESS_SCENARIOS / CORRECTNESS_SEED
go vet ./...
```

Measured locally on 2026-12-29 from a clean volume:

```text
correctness harness: seed=20261221 scenarios=1000 (randomized correctness run, not a load test)
correctness harness: 1000/1000 scenarios passed
```

The harness randomizes 0–3 orders and 0–3 search documents, backup present/absent, held
pre-fence writes racing each fence step, post-fence 409 attempts, duplicate requests and
step retries, transient failures, delayed/stale search upserts, lease expiry, and optional
key-DB restore. It checks the guarantees, verifies evidence with the trusted key and
manifest, and confirms raw report bytes contain no seeded PII or raw user ID. Failures print
the scenario index and seed; pass counts are repetition/diversity checks, not throughput
claims. See [ADR-008](docs/adr/008-deterministic-testing.md).

CI (`.github/workflows/ci.yml`) runs formatting, `go vet ./...`, unit tests, and shell
syntax checks. Integration, correctness, and demo suites require the Compose stack and run
locally with the commands above.

## Stack and scope

- **Services:** Identity, Profile, Orders, Search, Keys, Orchestrator, Verifier.
- **Stack:** Go 1.27, Postgres 17 (separate logical DBs), REST/JSON, Docker Compose, local
  encrypted blob store, append-only ledger file, Ed25519.
- **Explicitly out:** legal holds, analytics service, UI, Kubernetes, Terraform, Temporal,
  Kafka, MinIO/S3, Toxiproxy, LocalStack, external search engine, KMS/HSM, key rotation,
  Merkle audit log, multi-region, load testing, chaos/DR matrices.

## Documentation

- [Architecture](docs/architecture.md)
- [Implementation guide](docs/implementation.md)
- [ADRs](docs/adr/README.md)
- [Future work](docs/future-work.md)
- [Agent rules](AGENTS.md)

## Local secrets

`make up` generates a local verifier Ed25519 keypair under gitignored `secrets/`
(`verifier-signing-key` mode 0600 and public `trusted-key.json`) and a random subject pepper
in `.env`. Clean-checkout Compose starts with a documented local-dev default KEK; run
`make secrets` to generate a random `LUTHEN_KEK_B64` in gitignored `.env` (mode 600). Never
commit `.env`, `secrets/`, or real keys; delete both to rotate local keys and re-run
`make keys`.
