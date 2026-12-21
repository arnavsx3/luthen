# ADR-004: Deletion semantics — hard delete, anonymize and retain, evict

- **Status:** Accepted
- **Date:** 2026-12-21
- **Deciders:** Project owner and implementation agent
- **Related:** [ADR-002](002-write-fencing.md), [ADR-005](005-derived-search-index.md),
  [ADR-006](006-scoped-key-revocation.md)

## Context

"Delete the user" means different things in different services. A profile is worthless
without its identifying fields, so it should be removed. Orders are financial records that
usually must be retained for accounting, tax, and dispute purposes, but they contain
personal data such as a customer's name, email, phone number, and shipping address. Search
documents are derived copies that can be rebuilt from source data and should disappear with
the user.

A single approach — soft-deleting everything, or cascading deletes everywhere — is wrong:

- Soft-deleting keeps PII and pretends the deletion happened.
- Cascading a customer delete into orders destroys financial records or breaks foreign
  keys.
- Overwriting a primary key or customer reference breaks referential integrity and makes
  retained records unattributable.
- Leaving shipping PII on orders defeats the purpose of removing the customer's PII.

The system also needs a precise definition of "residual PII" so the verifier can check a
service's claim. That definition belongs to the policy, not to an ad hoc query.

## Decision

Each service has an explicit, named policy in the shared policy manifest.

### Policy 1 — Profile: hard delete

`DELETE FROM profiles WHERE user_id = $1`, inside the erase transaction after locking the
fence. The row is gone. On retry, zero rows affected is success. Profile attestation reports
`residual_pii = count(profile rows for user)` and must be 0.

### Policy 2 — Orders: anonymize and retain

The schema separates identifying columns from financial columns:

- `customers(user_id, email, full_name, phone, anonymized_at, created_at)`
- `orders(id, customer_id, amount_cents, currency, status, shipping_name,
  shipping_address, created_at)`

PII for this policy is:

- `customers.email`, `customers.full_name`, `customers.phone`,
- `orders.shipping_name`, `orders.shipping_address`.

Anonymization, in one erase transaction after locking the fence:

```sql
UPDATE customers
SET email = NULL, full_name = NULL, phone = NULL, anonymized_at = now()
WHERE user_id = $1 AND anonymized_at IS NULL;

UPDATE orders
SET shipping_name = NULL, shipping_address = NULL
WHERE customer_id = $1
  AND (shipping_name IS NOT NULL OR shipping_address IS NOT NULL);
```

Retained unchanged:

- the `customers` row itself,
- `customers.user_id` / `orders.customer_id` as a pseudonymous link,
- order `id`, `amount_cents`, `currency`, `status`, `created_at`,
- all order rows and their count.

The customer row is **not deleted**, so every order's foreign key remains valid
(`broken_references = 0`). The `anonymized_at IS NULL` guard makes retries no-ops: a second
erase attempt does not rewrite `anonymized_at` or touch financial columns. Updates are
written so they never assign any financial column.

Orders attestation reports:

- `residual_pii`: count of rows with any identifying column above still non-null
  (customer row count + order shipping-PII row count),
- `retained_records`: number of orders for the user,
- `broken_references`: number of orders for the user whose customer row is missing (must
  be 0).

### Policy 3 — Search: evict derived data

Source documents are deleted in the erase transaction; an evict event is enqueued for the
derived index. The source/index mechanics are in [ADR-005](005-derived-search-index.md).
Search attestation counts residual documents in both source and index, plus pending outbox
events; all must reach 0.

### Policy 4 — Identity: tombstone, keep the fence

Identity retains a tombstone row with the deletion epoch, revokes sessions, and keeps its
fence row. These contain an opaque UUID and timestamps, not direct identifiers. They are
needed to reject future sessions/writes and to identify the deletion epoch.

### Policy 5 — Backups: revoke the key, keep the bytes

Encrypted backup blobs are immutable and stay where they are. The key service revokes all
keys for the user; see [ADR-006](006-scoped-key-revocation.md).

### Pseudonymous identifiers

The retained `user_id` UUID in Orders (and Identity's tombstone) is an internal
pseudonymous link, not an email, name, phone number, or address. It is what keeps order
foreign keys valid and lets a future request find the same user. It never appears in the
signed evidence, which uses an HMAC subject reference. If a stricter policy classified
even the internal UUID as PII, v1 would need a re-keying step to an anonymous customer ID;
that is a documented future extension, not part of v1.

### Legal holds

Legal holds are out of v1. There is no per-user hold state or "skip anonymization" branch.
If a service is asked to erase a held user, there is no such user in this version; adding
holds requires a policy/state design (see `docs/future-work.md`).

## Alternatives considered

- **Hard delete orders / cascade delete.** Destroys financial records or breaks
  referential integrity. Rejected.
- **Soft-delete flag on every table.** Retains all PII and makes "deleted" ambiguous.
  Rejected.
- **Replace PII with placeholders or per-user tokens instead of `NULL`.** `NULL` is
  unambiguous for v1 and makes residual checks simple. Placeholders risk being mistaken
  for real data and add a format to maintain. Rejected.
- **Move retained orders to a separate archive table.** Adds migration and dual-read
  complexity without changing the core lesson. Keeping the row and nulling PII is simpler
  and preserves FKs. Rejected.
- **Anonymize by deleting the customer row and dropping the FK.** Breaks referential
  integrity and makes `broken_references` impossible to assert. Rejected.
- **Treat all columns as PII except `id`.** Would drop currency/amount/status needed for
  accounting; too blunt. Policy must be per column.
- **Keep shipping address on orders because they are financial.** It is identifying PII and
  not needed for the retained financial record in this demo. Null it.

## Consequences

**Positive**

- Each service has a concrete, testable definition of "deleted".
- Financial records remain intact and referentially valid.
- Anonymization is idempotent and cannot silently mutate twice on retry.
- Residual checks are straightforward, auditable SQL counts.
- The evidence can report retained record counts as positive proof that retention worked,
  not just that PII is gone.

**Costs and risks**

- The retained pseudonymous UUID means v1 is not full anonymization against an attacker
  who can join on that UUID across other datasets. The limitation is documented.
- Retained orders keep financial data by design; `residual_pii` must be understood as
  identifying columns, not "zero rows for the user".
- Adding a new PII column requires updating the anonymization SQL and attestation query;
  tests should fail if a seed PII field survives.
- Legal holds are not supported. A real system needs a policy/state machine for them.
- `anonymized_at` is a business timestamp, not a correctness lock. The fence lock and
  first-lock ordering are still required for concurrent writes.

## Interview questions

1. Why does Orders keep the customer row instead of deleting it? What breaks if you delete
   it, and how would you retain financial records without a row?
2. What exactly counts as residual PII in Orders, and how does the attestation query prove
   it is zero?
3. Why is `anonymized_at IS NULL` in the update, and what would happen on a retried erase
   without it?
4. Which fields are retained and why? Is the retained customer UUID PII? What would you do
   if policy said yes?
5. How would you add legal holds to this model without weakening the deletion guarantee for
   users who are not held?
