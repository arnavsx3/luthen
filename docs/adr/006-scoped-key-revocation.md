# ADR-006: Scoped key revocation with a ledger-first protocol

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-001](001-stack-and-boundaries.md), [ADR-003](003-orchestrator-state-machine.md),
  [ADR-007](007-signed-evidence.md)

## Context

Backups are immutable snapshots. Rewriting every backup to remove a user's rows is slow,
error-prone, and impossible for write-once storage. The practical pattern is envelope
encryption: each user's backup is encrypted with a per-user data encryption key (DEK), and
that DEK is wrapped by a key encryption key (KEK). To make backups unreadable "through the
key service", revoke the user's ability to unwrap the DEK.

But the revocation state itself can be restored away. If a key database is backed up,
revoked, and later restored from an older backup, the restored rows might still contain
the wrapped DEK and look active. The design must keep the revocation record somewhere that
is not restored together with the key database, and the write order must fail toward
"revoked" if the process crashes halfway.

The guarantee must also be stated honestly. This is not true crypto-shredding: anyone who
possesses the KEK and a wrapped DEK can decrypt the backup offline without asking the key
service. Luthen controls access through the key service, not the mathematics of the
ciphertext.

## Decision

### Keys and backups

- Each user has a random 32-byte DEK. A backup payload is encrypted with AES-256-GCM using
  that DEK.
- The DEK is wrapped with AES-256-GCM using a 32-byte KEK. The KEK comes from the
  environment/secret configuration and is **not** stored in the key database or its
  backups. AAD binds the wrapped DEK to `user_id` and `key_id`.
- `keys.user_keys(user_id, key_id, wrapped_dek, created_at)` stores wrapped DEKs. In v1
  there is at most one live key per user, but the schema allows history.
- Encrypted blobs live in a `BlobStore` under opaque UUID filenames
  (`<uuid>.bin`). Never use `user_id`, email, or other identifying data as a filename or in
  blob metadata.
- The backup creation helper obtains a DEK through the key service, encrypts, and stores
  the blob. A restore helper must unwrap through the key service; it has no key fallback.

### Revocation ledger

- One append-only file, `revocations.log`, on its **own Docker volume** separate from
  Postgres. It is never included in a key-DB dump/restore.
- Each line is `<sha256-hex> <compact-json-payload>\n`, where the checksum covers the exact
  payload bytes and the payload contains:
  `index` (1-based), `prev_hash` (genesis is 64 zeros), `type` (`revoke_user`), `user_id`,
  `key_ids` known at revocation time, `revocation_epoch`, `request_id`, `revoked_at` (UTC
  RFC 3339 with nanoseconds).
- `prev_hash` chains each record to the previous record, giving tamper evidence for
  earlier lines. `ledger_hash` in the API/evidence is the record checksum at `ledger_index`.
- Startup scans the whole file, verifying checksums, indices, and chain links:
  - If the final fragment is incomplete or invalid (torn append/no newline/bad checksum),
    truncate to the end of the last valid record and `fsync`.
  - If any earlier record is invalid, fail startup. Never skip a corrupt record in the
    middle.
  - Rebuild the in-memory revoked-by-user map from the ledger.
- A record is appended with a single write and `fsync()`; the parent directory is fsynced
  when the file is created. Restrictive permissions; single writer.

### Revocation protocol (ledger-first)

All key operations (`GetOrCreateDEK`, `Unwrap`, `Revoke`, startup reconciliation) take the
same in-process mutex in v1. Under the mutex:

1. If the user is already in the ledger, return the existing revocation record without
   appending (idempotent); still ensure the DB cleanup below.
2. Otherwise read the user's current live `key_ids`.
3. Append the `revoke_user` record to the ledger and `fsync()`. The in-memory revocation
   map is updated only after fsync succeeds.
4. Delete the user's live rows from `keys.user_keys`.
5. Return `{revoked: true, revoked_at, ledger_index, ledger_hash, key_ids}`.

If the process crashes between steps 3 and 4, the ledger already says revoked. Every key
operation checks the ledger first, so they fail closed. On startup, reconciliation deletes
any `user_keys` rows for ledger-revoked users. Never write the DB first.

### Checks on every key path

- `Unwrap(user_id, key_id)` checks the ledger for `user_id` before looking up or decrypting
  the wrapped DEK. Revoked → `403 user_revoked`.
- `GetOrCreateDEK(user_id)` checks the ledger before returning an existing key or minting a
  new one. This prevents a late backup job from creating a brand-new DEK for a revoked user
  after the revoke committed.
- The mutex serializes `GetOrCreateDEK` and `Revoke`, so a backup cannot mint a key "after"
  revocation commits. A backup that obtained a DEK just before revocation still has its
  blob blocked afterward because revocation is recorded against the **user**, not just one
  key ID.
- Revocation is by `user_id`, covering all current and historical keys. `key_ids` in the
  record is informational for what existed at the time; the user-level entry blocks any
  future/historical key.
- No plaintext DEK cache. The ledger map is an in-memory index of revocations, not key
  material.

### Threat model and guarantee

> The key service refuses `Unwrap` and `GetOrCreateDEK` for a revoked user, including after
> the keys database is restored from a backup, provided the revocation ledger is durable
> and startup reconciliation runs.

| Scenario | Outcome |
|---|---|
| Key DB restored, ledger intact | Denied through key service; live key rows may be resurrected but ledger overrides |
| Key DB copied without KEK | Wrapped DEKs are useless |
| Key DB + KEK, no ledger | Offline decryption possible; **outside the guarantee** |
| Ledger lost/rolled back | Revocation guarantee void; ledger durability is an explicit assumption |
| Key service down or ledger unreadable | Fail closed; no unwrap/get-or-create; orchestrator retries |
| Already decrypted or exported plaintext | Outside scope; Luthen cannot erase copies it never controlled |
| Host with KEK, DB, and ledger compromised | Outside scope |

## Alternatives considered

- **Delete backups or rewrite every snapshot.** Slow, operationally complex, and often
  impossible for immutable storage. Rejected.
- **Revoke by deleting the wrapped DEK row or setting a flag only in the key DB.** A
  restore from an older backup brings the row/flag back. Rejected as the sole mechanism.
- **Keep the revocation ledger as another table in the key DB.** It is restored away with
  the very database it is supposed to protect. Rejected.
- **Write DB first, then ledger.** A crash between them leaves the DB denying while the
  ledger has no record; a later DB restore resurrects the key. Ledger-first fails closed.
  Rejected.
- **Rely on KMS/HSM or cloud key revocation.** Real systems do use KMS/HSM for this, but it
  is out of v1 scope and would move the key logic into a managed service. The local KEK +
  ledger demonstrates the protocol and its limits.
- **True crypto-shredding.** Would require destroying the wrapped DEK/KEK material in a way
  no backup can restore, and proving no copies exist. Not achievable in this local model.
  Rejected and documented as a limitation.
- **Merkle transparency log or external witness for the ledger.** Stronger tamper evidence,
  but extra complexity; the hash chain plus isolated volume is enough for v1. Deferred.
- **Delete wrapped DEKs only, without a ledger.** Live state would be gone, but a key-DB
  restore would resurrect it. Rejected.

## Consequences

**Positive**

- Revocation survives a key-DB restore without rewriting immutable backups.
- A crash during revocation fails closed: the ledger is authoritative.
- Torn appends are detected and handled deterministically; mid-file corruption fails fast.
- The guarantee and its assumptions are explicit and testable.
- Blob names reveal nothing about account existence.

**Costs and risks**

- The ledger volume is critical state. Losing or rolling it back voids the guarantee; it
  needs its own backup/durability story in production (out of scope).
- Revocation is not true crypto-shredding. An attacker with the KEK and a wrapped DEK can
  still decrypt offline. Evidence and docs must say "scoped key revocation".
- One key-service instance and one mutex in v1; scaling writers would require a real
  single-writer/consensus design for the file (out of scope).
- `GetOrCreateDEK` and `Unwrap` return plaintext DEKs over the private network. They are
  never logged/cached, but they are visible in process memory and to a compromised host.
- v1 has no key rotation. The ledger format has `key_id`s and a key ID in evidence so
  rotation can be added later without changing the model.

## Interview questions

1. Why does the revocation ledger live outside the key database, and what specific failure
   does that prevent?
2. Why is the order "append ledger, fsync, then update DB" instead of the reverse? What
   does a crash between the steps leave behind?
3. How do you recover from a torn write at the end of the ledger file? Why is a corrupt
   record in the middle handled differently?
4. Why must `GetOrCreateDEK` also check the ledger, not just `Unwrap`? Describe the race
   with a late backup job.
5. Does this design crypto-shred backups? What can an attacker with the KEK and a wrapped
   DEK still do, and why is that limitation documented in the evidence?
