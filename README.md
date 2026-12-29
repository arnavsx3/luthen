# Luthen

> **Erase the data. Keep the proof.**

![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white)
![Postgres 17](https://img.shields.io/badge/Postgres-17-4169E1?style=flat-square&logo=postgresql&logoColor=white)
![Docker Compose](https://img.shields.io/badge/Docker-Compose-2496ED?style=flat-square&logo=docker&logoColor=white)
![v1 complete](https://img.shields.io/badge/v1-complete-2ea043?style=flat-square)
![correctness](https://img.shields.io/badge/correctness-1000%2F1000%20scenarios-8957e5?style=flat-square)

Luthen is a distributed data deletion orchestrator. One request deletes or anonymizes a
user across heterogeneous services, fences live writes, revokes backup keys, and produces
signed evidence that the deletion happened.

Named after Luthen Rael from *Andor* — a spymaster who erases identities and keeps the
receipts.

**Status:** v1 complete (M0–M7). Seven services, nine orchestrator steps, signed evidence,
offline verification, a one-command demo, and a 1,000-scenario deterministic correctness
harness are implemented and verified.

## Why

Deleting an account is easy in one database and miserable across many.

- Profiles should be hard-deleted.
- Orders must keep financial fields but lose PII.
- Search indexes are derived and eventually consistent.
- Backups are immutable, so you cannot delete rows from them.

Most teams either hand-write one-off scripts or soft-delete everything and call it done.
Luthen is a small, verifiable system that shows the hard parts: multi-semantics deletion,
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

## Try it

The one-command demo runs on the real Compose stack. It resets a fresh synthetic user,
creates an encrypted backup, deletes the user through `luthen request --wait`, prints the
nine step statuses, fetches and verifies the signed report, tampers with it, shows the
retained Orders rows, restores a pre-revocation key-DB snapshot, and proves decryption is
still refused.

```bash
make up       # build image, generate local verifier keys/pepper, start Postgres + 7 services
make health   # check /healthz and /readyz everywhere
make demo     # seed -> delete -> evidence -> tamper fails -> key-DB restore -> decrypt fails
```

Trimmed output from a verified local run on 2026-12-29:

```text
== 2/7 Submit a deletion request and show step statuses ==
status: pending
status: running
status: completed
  8 revoke_keys done attempts=1
  9 verify_and_sign done attempts=1

== 3/7 Fetch and verify the signed evidence report ==
services:
  orders residual_pii=0 retained_records=2 broken_references=0 ...
  profile residual_pii=0 ...
  search residual_pii=0 outbox_pending=0 index_lag_ms=0 ...
report valid: signature verified; tamper-evident completion evidence, not proof of deletion

== 4/7 Tamper with the report and show verification fails ==
Tampered report rejected: luthen: report verification failed: verify evidence: signature verification failed

== 5/7 Show retained Orders rows: financial fields intact, PII null ==
Checks: 2 orders retained, 6799 cents total, shipping/customer PII null, anonymized_at set

== 6/7 Restore the pre-revocation keys DB over the live keys DB (ledger untouched) ==
Ledger sha256 before restore: 9411614c646f6e6e44d9d66255f04898b6999bc1ef4eb86bc9164167cf8c3fd3
Ledger sha256 after restore:  9411614c646f6e6e44d9d66255f04898b6999bc1ef4eb86bc9164167cf8c3fd3 (unchanged)
Startup reconciliation cleared the restored key row (live user_keys rows: 0)

== 7/7 Try to decrypt the backup after revocation and key-DB restore ==
Backup decrypt refused: luthen: backup restore: unwrap backup key: user_revoked: user keys are revoked

== Demo complete ==
The Compose stack is still running. Stop it with: make down
```

The demo picks fresh synthetic UUIDs each run, so it is rerunnable while the ledger stays
append-only. The stack is left running on purpose; stop it with `make down` (add `-v` to
wipe local volumes).

## Testing and correctness

| Command | What it covers |
|---|---|
| `make test` | Unit tests. No Docker required; integration tests skip without DSNs. |
| `make integration` | Real-Postgres integration and concurrency tests across all services, using deterministic hooks/barriers. |
| `make correctness` | Randomized correctness harness: default 1,000 fixed-seed scenarios against real Postgres and in-process services. Sequential/low concurrency; **not a load test**. |
| `make demo` | End-to-end Compose narrative described above. |
| `./scripts/acceptance-m1.sh` … `acceptance-m6.sh` | Per-milestone live-Compose acceptance scripts. `acceptance-m6.sh` is the full signed-evidence walkthrough. |

```bash
make test
make integration    # requires the Compose Postgres from `make up`
make correctness    # default 1,000 scenarios; override with CORRECTNESS_SCENARIOS / CORRECTNESS_SEED
./scripts/acceptance-m6.sh
```

Measured locally on 2026-12-29 from a clean volume:

```text
$ make correctness
    correctness_test.go:70: correctness harness: seed=20261221 scenarios=1000 (randomized correctness run, not a load test)
    correctness_test.go:82: correctness harness: 1000/1000 scenarios passed
--- PASS: TestCorrectnessHarness (111.34s)
```

The harness randomizes 0–3 orders and 0–3 search documents, backup present/absent, held
pre-fence writes racing each fence step, post-fence 409 attempts, duplicate requests and
step retries, transient failures, delayed/stale search upserts, lease expiry, and optional
key-DB restore. It asserts the four guarantees, verifies evidence with the trusted key and
manifest, and checks that raw report bytes contain no seeded PII or raw user ID. Failures
print the scenario index and seed; pass counts are repetition/diversity checks, not
throughput claims. See [ADR-008](docs/adr/008-deterministic-testing.md).

CI (`.github/workflows/ci.yml`) runs formatting, `go vet ./...`, unit tests, and shell
syntax checks. Integration, correctness, and acceptance suites require the Compose
Postgres and are run locally with the commands above.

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

## v1 scope

- **Services:** Identity, Profile, Orders, Search, Keys, Orchestrator, Verifier.
- **Stack:** Go 1.27, Postgres 17 (separate logical DBs), REST/JSON, Docker Compose, local
  encrypted blob store, append-only ledger file, Ed25519.
- **Explicitly out:** legal holds, analytics service, UI, Kubernetes, Terraform, Temporal,
  Kafka, MinIO/S3, Toxiproxy, LocalStack, external search engine, KMS/HSM, key rotation,
  Merkle audit log, multi-region, load testing, chaos/DR matrices.

## Build plan

| Milestone | What | Status |
|---|---|---|
| M0 | Repo, Compose, Postgres, health checks, seed | Done |
| M1 | Identity + fence protocol + Profile delete | Done |
| M2 | Orchestrator state machine + idempotency | Done |
| M3 | Orders anonymize + retain | Done |
| M4 | Search source + outbox + worker + derived index | Done |
| M5 | Keys + revocation ledger + encrypted backups | Done |
| M6 | Verifier + signed evidence + offline verify CLI | Done |
| M7 | Demo, randomized correctness harness, README/polish, CI | Done |

## Documentation

- [Architecture](docs/architecture.md)
- [Implementation guide](docs/implementation.md)
- [ADRs](docs/adr/README.md)
- [Future work](docs/future-work.md)
- [Handoff](handoff.md)
- [Agent rules](AGENTS.md)

## Running locally and local secrets

Run the local stack (Docker and Go 1.27 required):

```bash
make up        # build, generate local verifier keys/pepper, start Postgres, migrate, start services
make health    # check /healthz and /readyz on all seven services
make seed      # reset the synthetic demo fixture (destructive local demo reset)
make test
make integration
make correctness
make demo
go vet ./...
```

Clean-checkout Compose starts with a documented local-dev default KEK. Run `make secrets`
to generate a random `LUTHEN_KEK_B64` into gitignored `.env` (mode 600). `make up` also runs
`make keys`, which generates a local verifier Ed25519 keypair under gitignored `secrets/`
(`verifier-signing-key` mode 0600 and public `trusted-key.json`) and a random subject pepper
in `.env`. Never commit `.env`, `secrets/`, or real keys; delete both files to rotate local
keys and re-run `make keys`.

## Name

Luthen Rael is a spymaster in *Andor*. He erases identities, keeps secrets, and trades in
evidence. Seemed appropriate.
