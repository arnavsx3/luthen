# ADR-001: Go, Postgres, REST, and service-owned databases

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-005](005-derived-search-index.md),
  [ADR-006](006-scoped-key-revocation.md)

## Context

Luthen is a portfolio project for backend engineering roles. It needs to demonstrate
depth in transactions, concurrency, data modeling, and distributed consistency without
turning into an operations project. The whole system must run locally, be explainable in
an interview, and be buildable in a few weeks by one developer.

The design needs real database transactions and row locks (for write fencing), a durable
saga store (for deletion orchestration), a source/index split with an outbox, and a key
database that can be backed up and restored independently of a revocation ledger. At the
same time, adding a message broker, workflow engine, container orchestrator, or cloud
service would add setup and failure modes that are not the point of the project.

## Decision

1. **Go 1.27 for all services and the CLI**, in one module
   (`github.com/arnavsx3/luthen`). Each service is a small binary under `cmd/`, sharing
   packages under `internal/`.
2. **Standard library `net/http` + `pgx/v5`**, REST/JSON between services. No web
   framework, ORM, or message broker.
3. **Seven services with clear ownership:** Identity, Profile, Orders, Search, Keys,
   Orchestrator, and Verifier. Each service owns its data and exposes an API; there is no
   cross-database SQL.
4. **One Postgres 17 server with separate logical databases and restricted roles:**
   `identity`, `profile`, `orders`, `search_source`, `search_index`, `orchestrator`,
   `keys`. Each role can access only its own database. Search uses two roles/DSNs because
   it owns two databases.
5. **Local Docker Compose** for the whole stack, with one Postgres container, service
   containers, a private network, and named volumes. A single multi-stage image builds the
   Go binaries.
6. **Local storage behind interfaces:** encrypted backups use a `BlobStore` interface with
   a local filesystem implementation; revocation records use an append-only file on a
   **separate Docker volume**, not Postgres.
7. **Ed25519** for evidence signatures. The verifier is a separate process with its own
   signing keypair and no orchestrator database credentials.
8. **No external infrastructure** for v1: no Kafka, Temporal, Kubernetes, Terraform,
   MinIO, Toxiproxy, LocalStack, KMS/HSM, or external search engine.

The logical database boundaries are deliberate even though they share a physical Postgres
server. They preserve the interesting properties — separate transactions, separate row
locks, separate credentials, separate backup/restore — while keeping local setup small.
This is a local development topology, not a production high-availability claim.

## Alternatives considered

- **One monolith with one database.** Simpler to deploy, but the search outbox loses its
  reason to exist because a single transaction could update both source and index. It also
  weakens the "row locks do not cross databases" lesson and the realistic deletion-saga
  boundary. Rejected.
- **A separate Postgres container per service.** Closer to production isolation, but more
  containers, more init scripts, and no additional correctness signal for v1. A single
  server plus separate databases and roles is enough; the key-DB restore test still works
  with logical dumps. Rejected for v1.
- **Kafka, Temporal, or another workflow/queue system.** These would supply durability and
  retries, hiding the orchestration and outbox mechanics the project is meant to show. They
  also raise local setup cost. Rejected.
- **Kubernetes/Terraform.** Operations-heavy and repeats infrastructure-oriented projects;
  this project targets backend correctness. Rejected.
- **SQLite or an embedded database.** No realistic concurrent multi-connection row-lock
  behavior across services, and not representative of service database backups. Rejected.
- **An ORM or web framework.** Hides SQL and lock ordering, which are the core of the
  design. Standard `net/http`, `pgx`, and plain SQL keep every query reviewable.
- **Separate repositories/languages per service.** Too much overhead for one developer and
  unnecessary for the concurrency lessons. One module with small binaries is enough.

## Consequences

**Positive**

- One command starts the stack; tests and demos run locally without cloud credentials.
- SQL, lock ordering, and transaction boundaries are explicit and reviewable.
- Service boundaries still force real distributed problems: idempotent APIs, an outbox,
  and a separate ledger volume.
- Restricted roles make accidental cross-database access a configuration error.
- No framework churn; the code should age well.

**Costs and risks**

- One Postgres server is a single local failure domain, and all logical DBs share a
  physical backup. The key threat model depends on the ledger's **separate volume**, not on
  separate Postgres servers.
- More binaries/containers than a monolith; Compose and Makefile hide most of that.
- No inter-service auth in v1; the stack is for local use only and must not be exposed
  publicly.
- Logical separation is weaker than physical separation; docs must not overstate it.

## Interview questions

1. Why use separate logical databases on one Postgres server instead of separate Postgres
   containers or one shared database?
2. Which parts of the design would change if Search's index shared a database with its
   source? Which problem would disappear?
3. Why is the revocation ledger a file on a separate volume instead of another Postgres
   table?
4. What does the verifier gain from running as a separate process with its own keypair and
   no orchestrator DB credentials?
5. Where are the boundaries that prevent one service from reading another service's data,
   and what is still shared at the physical level?
