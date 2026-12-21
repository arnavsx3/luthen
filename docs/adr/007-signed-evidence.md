# ADR-007: Tamper-evident completion evidence with exact-byte signatures

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-004](004-deletion-semantics.md),
  [ADR-006](006-scoped-key-revocation.md)

## Context

After a deletion finishes, the caller needs a portable artifact that says what was checked
and that the artifact has not been altered. It should be verifiable offline, without
trusting the orchestrator or calling the services again. It must not leak the user's
identity, and it must not overclaim: any such artifact is only as good as the verifier's
checks and the honesty of the registered service adapters.

Naive JSON signing has a trap in Go (and most languages): `encoding/json` is not RFC 8785
JSON Canonicalization Scheme (JCS). Map ordering, whitespace, escaping of `<`, `>`, `&`,
and struct evolution can all change the bytes. If a producer signs one serialization and a
consumer re-marshals a struct to verify, legitimate reports can fail or, worse, subtle
ambiguity enters the format. The design should avoid depending on a canonicalization
library or on re-marshaling.

The scope also matters. A report generated with only two services configured must not be
indistinguishable from a full three-service sweep. Evidence should name the scope it was
issued under.

## Decision

### Verifier as a separate trust boundary

- The verifier is a separate process with its own Ed25519 signing keypair and its own
  configuration. It does not hold orchestrator DB credentials.
- It loads the expected policy manifest itself (it does not trust the orchestrator to pass
  a service list). It calls the registered services' attestation endpoints and the key
  revocation endpoint, waits within a bound for search convergence, and signs **only** if:
  - every registered service reports `residual_pii = 0`,
  - Orders reports `broken_references = 0`,
  - Search reports no pending outbox events and no residual source/index docs,
  - Keys reports the user revoked with a ledger index/hash.
- If a check fails, no evidence is produced; the request stays failed/retrying.

### Envelope

```json
{
  "payload_b64": "<base64 of exact payload bytes>",
  "signature_b64": "<base64 of Ed25519 signature over those bytes>",
  "key_id": "verifier-dev-1"
}
```

The envelope field order is `payload_b64`, `signature_b64`, `key_id`.

### Payload

The payload is a JSON object with fixed struct field order. It includes:

- `schema_version` (1),
- `request_id`,
- `subject_ref` (`hmac-sha256:<hex>`),
- `tombstone_epoch`,
- `verified_at` (UTC RFC 3339Nano, verifier clock after checks pass),
- `verifier_key_id`,
- `registered_services` (sorted; from the verifier's manifest),
- `policy_manifest_hash` (`sha256:` + SHA-256 of the manifest's exact file bytes),
- `services`: one entry per registered service with residual counts, retention counts, and
  per-service `checked_at`; Orders includes `retained_records` and `broken_references`,
  Search includes `outbox_pending` and `index_lag_ms`,
- `key_revocation`: `{revoked, revoked_at, ledger_index, ledger_hash}`,
- `limitations`: fixed strings for registered services only, point-in-time observation,
  and scoped key revocation (not true crypto-shredding).

### Exact bytes, not re-marshaled JSON

1. The verifier builds the payload once with `encoding/json` over structs (no maps).
2. It signs the **exact bytes** with Ed25519.
3. It base64-encodes those bytes into `payload_b64` and the signature into
   `signature_b64`.
4. The orchestrator stores/serves the raw envelope bytes verbatim.
5. The verifier CLI base64-decodes `payload_b64` and verifies the signature over those
   decoded bytes **before** unmarshaling or trusting any payload field.
6. Only after the signature verifies does it parse the payload for display and semantic
   checks (`verifier_key_id == key_id`, schema version, manifest hash/services if a manifest
   was supplied).

This makes the signed bytes the canonical artifact. No JCS library is required and no code
re-marshals a struct before verifying.

### Privacy

- `subject_ref = "hmac-sha256:" + hex(HMAC-SHA256(pepper, canonicalLowercaseUUID))`.
  The pepper is a verifier secret separate from DB credentials and is never included in
  the report.
- No raw `user_id`, email, name, phone, address, DEK, or token appears in the envelope or
  payload. The manifest hash is over config, not personal data.
- Tests assert that seeded PII strings and the raw user ID do not occur in the generated
  report bytes.

### Offline verification

`luthen verify --report report.json --trusted-key verifier.pub.json [--manifest ...]`:

- Trusted key file: `{"key_id": "...", "public_key_b64": "..."}` (public key only).
- Checks signature over decoded payload bytes, `key_id` matching `verifier_key_id`, known
  schema version, and, if a manifest is supplied, `registered_services` and
  `policy_manifest_hash`.
- Exits non-zero on tampering, key mismatch, malformed encodings, or manifest mismatch.

### What it claims

The report is **tamper-evident completion evidence**: "this verifier observed zero residual
PII in these registered services at `verified_at`, and this report has not changed since
signing." It is not "proof of deletion." It does not prove unknown copies are gone, that a
service adapter is correct/honest, that no future write occurs, or that an offline holder
of the KEK cannot decrypt a backup.

Key rotation is out of scope, but `key_id` in the envelope and trusted key file leaves room
for multiple trusted keys later. Merkle transparency logs/witnesses are deferred.

## Alternatives considered

- **Unsigned JSON report.** Not tamper-evident. Rejected.
- **HMAC-SHA256 signature.** Symmetric: every verifier needs the signing secret and could
  forge reports. Ed25519 lets holders verify with a public key and keeps the private key in
  the verifier. Rejected.
- **JWS/JWT or minisign/cosign.** Standard tools, but add format/library/tool dependencies
  and header complexity for a small artifact. A tiny base64 envelope is easy to inspect
  and verify with the standard library. Deferred if interoperability becomes a goal.
- **Sign re-marshaled structs or rely on JCS.** Go JSON is not JCS; canonicalization
  libraries/edge cases add fragility. Signing exact bytes is simpler and unambiguous.
  Rejected.
- **Let the orchestrator supply the service list/manifest to the verifier.** A caller
  could omit a failing service and get a "clean" report. The verifier owns its manifest.
  Rejected.
- **Verify by re-parsing first, then checking a hash.** The safe order is verify signature
  over raw bytes first; do not trust unverified fields for anything but key selection.
- **Put raw `user_id` or email in the report for readability.** Leaks PII in an artifact
  meant to be shared. HMAC subject reference is sufficient. Rejected.
- **Call it "proof of deletion" / "certificate".** Overclaims what a verifier can observe
  and invites trust problems. Rejected in favor of scoped, tamper-evident completion
  evidence.
- **Merkle audit log / transparency service.** Stronger non-equivocation/audit properties
  but out of scope for v1.

## Consequences

**Positive**

- Offline verification is simple, deterministic, and dependency-free.
- No canonicalization ambiguity; payload evolution must respect schema versioning, but
  exact signed bytes remain stable.
- Scope is explicit via manifest hash and registered services list.
- No PII or raw identifiers in evidence; tests enforce this.
- Trust boundary is clear: verifier key and manifest are separate from orchestrator state.

**Costs and risks**

- A compromised verifier signing key or malicious service adapter can produce a valid
  report that is wrong; the evidence proves observation by that verifier, not ground truth.
- Relying parties must obtain the trusted public key through a trustworthy channel and
  know the expected manifest hash.
- No key rotation in v1; a key compromise requires replacing trusted keys and issuing a
  new key ID.
- The payload format is versioned (`schema_version`); changing fields needs a new version
  and verifier support.
- Storing raw envelope bytes is intentional but means evidence retrieval must not
  re-encode JSON.

## Interview questions

1. Why sign the exact payload bytes instead of unmarshaling the payload, re-marshaling it,
   and verifying the signature? What could go wrong with Go's `encoding/json`?
2. Why is Ed25519 with a public key preferable to HMAC for this evidence format?
3. What exactly does the evidence prove, and what are three things it does not prove?
4. Why does the verifier own the policy manifest instead of accepting it from the
   orchestrator? How do `registered_services` and `policy_manifest_hash` prevent a partial
   sweep from looking complete?
5. Why use `subject_ref = HMAC(pepper, user_id)` instead of the raw user UUID, and what
   would an attacker need to link two reports for the same user?
