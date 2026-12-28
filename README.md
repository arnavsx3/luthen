# Luthen

> Erase the data. Keep the proof.

Luthen is a distributed data deletion orchestrator. One request deletes or anonymizes a user across heterogeneous services, fences live writes, revokes backup keys, and produces signed evidence that the deletion happened.

Named after Luthen Rael from *Andor* — a spymaster who erases identities and keeps the receipts.

**Status:** M6 complete — Verifier service with bounded convergence polling and Ed25519
signing, orchestrator step 9 (`verify_and_sign`), signed evidence envelope storage/endpoint,
offline `luthen verify` CLI, and local key/pepper generation are verified alongside all
prior steps. M7 (demo, randomized correctness harness, polish) is next.

## Why

Deleting an account is easy in one database and miserable across many.

- Profiles should be hard-deleted.
- Orders must keep financial fields but lose PII.
- Search indexes are derived and eventually consistent.
- Backups are immutable, so you cannot delete rows from them.

Most teams either hand-write one-off scripts or soft-delete everything and call it done. Luthen is a small, verifiable system that shows the hard parts: multi-semantics deletion, live-write fencing, derived-index convergence, scoped key revocation, and signed evidence.

## What it does

One API call starts a deletion saga:

1. **Tombstone** the user in Identity (blocks new writes, revokes sessions).
2. **Fence** every registered service.
3. **Apply the service policy:** delete (Profile), anonymize + retain (Orders), evict (Search).
4. **Revoke** the user's backup key in the key service.
5. **Verify** residual PII and key revocation, then sign an evidence report.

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

Each service owns its own Postgres database. The only cross-service state is the deletion request, the fence epoch, and the evidence report.

## The four hard parts

**1. Write fencing.** A write can pass a pre-check and commit after deletion. Luthen uses a per-service `user_fence` row locked in the same transaction as the write. Pre-fence writes commit and get deleted; post-fence writes get `409`.

**2. Derived search index.** Row locks do not cross databases. Search uses a source DB, an outbox, a worker, and a derived index DB with its own fence table. Stale index events are dropped deterministically.

**3. Scoped key revocation.** Backups are encrypted with per-user DEKs. Revocation is appended to a durable ledger before the key DB is updated, so a key-DB restore cannot resurrect the key. This is revocation through the key service, not true crypto-shredding.

**4. Signed evidence.** The verifier produces a canonical payload, signs the exact bytes with Ed25519, and wraps it in an envelope. The report states its scope and limitations.

## v1 scope

- **Services:** Identity, Profile, Orders, Search, Keys, Orchestrator, Verifier.
- **Stack:** Go, Postgres (separate logical DBs), REST, Docker Compose, local encrypted blob store, append-only ledger file, Ed25519.
- **No:** analytics service, legal holds, chaos/load testing, external search engine, MinIO/S3, KMS/HSM, key rotation, UI, multi-region, Kubernetes, Temporal, Kafka.

## Guarantees

1. Fence-honoring services reject writes after the fence commits; pre-fence writes are deleted.
2. After completion, registered services report 0 residual PII at `verified_at`.
3. The key service refuses to unwrap or create keys for revoked users, including after key-DB restore, assuming the ledger is durable.
4. Duplicate requests are idempotent; retries do not double-apply.

## Limitations

- Registered services only; no claim about unknown copies.
- Point-in-time observation; no future rogue-write guarantee.
- Scoped key revocation, not true crypto-shredding.
- Legal holds are out of v1.

## Build plan

| Milestone | What |
|---|---|
| M0 | Repo, Compose, Postgres, health checks, seed |
| M1 | Identity + fence + Profile delete |
| M2 | Orchestrator state machine + idempotency |
| M3 | Orders anonymize + retain |
| M4 | Search source + outbox + worker + derived index |
| M5 | Keys + revocation ledger + encrypted backups | Done |
| M6 | Verifier + signed evidence | Done |
| M7 | Demo, README, tests, resume bullets | Next |

## Documentation

- [Architecture](docs/architecture.md)
- [Implementation guide](docs/implementation.md)
- [ADRs](docs/adr/README.md)
- [Handoff](handoff.md)
- [Agent rules](AGENTS.md)

## Getting started

Run the local stack (Docker and Go 1.27 required):

```bash
make up        # build, start Postgres, migrate, start services
make health    # check /healthz and /readyz on all seven services
make seed      # reset and insert the synthetic demo fixture
make test
make integration
./scripts/acceptance-m6.sh
go vet ./...
```

Local secrets: clean-checkout Compose starts with a documented local-dev default KEK.
Run `make secrets` to generate a random `LUTHEN_KEK_B64` into gitignored `.env` (mode 600).
`make up` also runs `make keys`, which generates a local verifier Ed25519 keypair under
gitignored `secrets/` (`verifier-signing-key` mode 0600 and public `trusted-key.json`) and a
random subject pepper in `.env`. Never commit `.env`, `secrets/`, or real keys; delete both
files to rotate local keys and re-run `make keys`.

## Name

Luthen Rael is a spymaster in *Andor*. He erases identities, keeps secrets, and trades in evidence. Seemed appropriate.
