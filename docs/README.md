# Luthen documentation

> Erase the data. Keep the proof.

Luthen is a distributed data-deletion orchestrator. These docs explain the problem, the
design, and how the system will be built. They are written for a reader who has not seen
the project before.

## Start here

| Document | What it answers |
|---|---|
| [Architecture](architecture.md) | What Luthen does, how a deletion flows, why the guarantees hold, and what they do **not** cover |
| [Implementation guide](implementation.md) | Repository layout, APIs, schemas, build order, and test plan |
| [ADR index](adr/README.md) | The accepted decisions and the trade-offs behind them |
| [Future work](future-work.md) | Deliberately deferred ideas; not part of v1 |
| [Handoff](../handoff.md) | What exists today and the exact next step |
| [Agent rules](../AGENTS.md) | Rules for anyone (human or AI) changing the repository |

## Reading order

If you are new to the project:

1. Read the [README](../README.md) for the pitch.
2. Read [Architecture](architecture.md), especially sections 3–6.
3. Skim [ADR-001](adr/001-stack-and-boundaries.md) and [ADR-002](adr/002-write-fencing.md).
4. Read the ADR for whichever part you are working on.
5. Use [Implementation](implementation.md) when you are ready to build.

If you are continuing implementation in a new session, read `AGENTS.md` and `handoff.md`
first. The handoff is the source of truth for current state.

## What is in v1

- **Services:** Identity, Profile, Orders, Search, Keys, Orchestrator, Verifier.
- **Deletion policies:** hard delete (Profile), anonymize and retain (Orders), evict
  (Search).
- **Correctness features:** live-write fencing, durable saga state, a derived-index outbox,
  scoped key revocation, and signed evidence.
- **Stack:** Go, Postgres, REST, Docker Compose, local blob storage, Ed25519.

## What is not in v1

Legal holds, analytics, UI, Kubernetes, Kafka, Temporal, MinIO/S3, KMS/HSM, key rotation,
Merkle transparency logs, multi-region deployment, load testing, and a crash/chaos
"resilience" identity. See [Future work](future-work.md) for why each is deferred.

## A note on honesty

Luthen calls its output **tamper-evident completion evidence**, not "proof of deletion".
It proves that a particular verifier observed zero residual PII in the registered services
at a particular time, and that the evidence has not been modified since signing. It does not
prove that unknown copies never existed, that a buggy service told the truth, or that an
attacker with the KEK cannot decrypt a backup offline.

The guarantees and limitations are part of the design, not fine print.
