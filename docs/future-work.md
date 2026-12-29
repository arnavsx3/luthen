# Future work

These ideas are deliberately **not** part of Luthen v1. They are recorded so scope stays
locked and so future sessions do not accidentally rebuild the "maximal" version. Do not
implement anything here without an explicit scope change from the project owner.

## Deferred by design

- **Legal holds.** Real deletion systems must skip or defer deletion for users under
  litigation/regulatory hold. This needs a hold state, policy decisions for each service,
  an approval flow, and a clear statement of what evidence can be issued for held users.
  Out of scope for v1; adding it would complicate the guarantee that every registered
  service reaches zero residual PII.

- **Analytics service.** A fourth deletion policy (e.g., aggregate-only retention) would
  add width without a new core lesson. Three services already cover hard delete,
  anonymize/retain, and derived eviction.

- **True crypto-shredding / HSM-backed keys.** v1 demonstrates scoped key revocation with
  a local KEK. True crypto-shredding needs hardware/managed key custody, destruction
  proofs, and a threat model covering offline wrapped-DEK copies. KMS/HSM is explicitly out
  of v1.

- **Key rotation and key revocation/rotation policy.** `key_id` appears in the evidence
  envelope and ledger, but v1 has one live key per user and no rotation. Adding rotation
  needs multi-key unwrap semantics, old-key retention/re-wrap rules, and trusted-key
  history for verification.

- **Ledger backup, replication, and Merkle transparency.** The revocation ledger is a
  single append-only file on one volume; losing it voids the revocation guarantee. A real
  deployment needs durable replication and possibly an external witness/Merkle log. Out of
  scope for v1; the ADR explicitly states the durability assumption.

- **Full backup pipeline and backup inventory.** v1 uses a local `BlobStore` + demo helper
  to exercise encryption/revocation. Real work would include identifying every backup
  containing a user, deleting/re-wrapping keys across snapshots, and proving coverage.

- **Re-keying the retained customer UUID.** Orders retains `user_id` as a pseudonymous FK.
  If policy classifies that identifier as PII, a future version needs an anonymization
  step that creates an anonymous customer ID and rewrites order FKs (or an equivalent
  unlinkable reference).

- **UI.** A small status page could be nice, but the CLI and HTTP API tell the whole story.
  Not needed for a backend portfolio project.

- **External search engine (Elasticsearch/OpenSearch/Redis/etc.).** v1 deliberately uses a
  second Postgres database to focus on cross-database consistency rather than search
  infrastructure.

- **MinIO / S3 / LocalStack.** v1 uses a `BlobStore` interface with a local filesystem
  implementation. Adding object storage adds an image/service without adding a new deletion
  lesson.

- **Kubernetes, Terraform, multi-region, Temporal, Kafka.** Operations/distributed-runtime
  choices excluded from v1 so the project stays local, small, and backend-focused.

- **Load testing and throughput/latency SLOs.** The 1,000-scenario deterministic
  correctness harness (M7) is a correctness run, not a load test. Any completion-time
  observation is informational only and must not be presented as throughput evidence.

- **Crash/chaos matrix and kill -9 drills.** Deterministic hooks and restart/restore tests
  cover the correctness races. A chaos program would change the project's identity and
  overlap infrastructure/DR work; it was explicitly rejected as a framing.

- **Multi-tenant authn/authz and public deployment hardening.** v1 is a local demo on a
  private Compose network with no inter-service authentication. A production system would
  need mTLS/service identity, tenant isolation, rate limits, secret management, audit
  access controls, and more.

- **Schema/evidence versioning migration tooling.** Evidence includes `schema_version` and
  the manifest includes `schema_version`, but v1 only emits version 1. A real rollout
  needs compatibility rules and verifier support for older versions.

- **Outbox pruning and multi-worker scaling.** v1 uses one worker and can retain metadata
  outbox rows indefinitely. A larger deployment needs retention policies, metrics, and a
  scaling plan that still uses `derived_user_fence` and `SKIP LOCKED`.

- **Observability stack (Prometheus/Grafana/tracing).** Structured logs and `/healthz` /
  `/readyz` are enough for v1. Adding a metrics/tracing stack would be extra infrastructure
  without strengthening the core guarantees.

## Known v1 limitations to keep telling the truth about

These are not bugs to quietly fix later; they are explicit boundaries:

- Registered, fence-honoring services only; no claim about unknown copies.
- Evidence is a point-in-time observation, not proof of future non-reappearance.
- Key revocation is scoped to the key service; KEK + wrapped DEK can decrypt offline.
- One Postgres server is a local simplification; logical DB isolation is not physical
  isolation.
- Seed is a destructive local demo reset of the synthetic fixture, not a production
  operation.
