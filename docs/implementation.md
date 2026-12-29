# Implementation guide

**Status:** design accepted; **v1 complete through M7** (seven services, nine-step saga, signed evidence, offline `luthen report`/`verify` CLI, one-command demo, and the 1,000-scenario randomized correctness harness).
**Audience:** whoever is building the next milestone.
**Read first:** [Architecture](architecture.md) and [AGENTS.md](../AGENTS.md). The ADRs are
linked throughout.

This guide turns the architecture into concrete repository, API, schema, and milestone
decisions. It is intentionally specific enough to start M0 without re-opening design
questions. When implementation discovers a detail not covered here, choose the smallest
option consistent with the ADRs and update this file (or supersede an ADR if a decision
changes).

---

## 1. Repository layout

Target layout after all milestones:

```text
luthen/
├── AGENTS.md
├── README.md
├── Dockerfile                    # one multi-stage image building all cmd/ binaries
├── docker-compose.yml
├── Makefile
├── go.mod
├── go.sum
├── .env.example
├── .gitignore
├── cmd/
│   ├── orchestrator/main.go
│   ├── identity/main.go
│   ├── profile/main.go
│   ├── orders/main.go
│   ├── search/main.go
│   ├── keys/main.go
│   ├── verifier/main.go
│   ├── migrate/main.go           # small migration runner
│   └── luthen/main.go            # CLI: request, status, report, verify, backup
├── config/
│   └── policy-manifest.json      # registered services + policies; hashed into evidence
├── internal/
│   ├── api/                      # HTTP server helpers, JSON, errors, health, logging
│   ├── config/                   # env parsing shared by binaries
│   ├── fence/                    # shared fence SQL helpers operating on a pgx.Tx
│   ├── identity/                 # tombstone, sessions, store, HTTP handlers
│   ├── profile/                  # profile store, HTTP handlers
│   ├── orders/                   # customer/order store, anonymization, HTTP handlers
│   ├── search/                   # source store, index handlers, outbox worker, HTTP
│   ├── keys/                     # crypto, ledger, key store, HTTP handlers
│   ├── orchestrator/             # request store, step worker, service clients
│   ├── verifier/                 # attestation client, evidence assembly, signing
│   ├── evidence/                 # payload/envelope types, HMAC subject, sign/verify
│   ├── blobstore/                # BlobStore interface + local filesystem implementation
│   ├── backup/                   # demo helper: encrypt/decrypt export via keys + blobstore
│   └── testutil/                 # fixtures, deterministic hooks, scenario harness
├── migrations/
│   ├── identity/0001_init.sql
│   ├── profile/0001_init.sql
│   ├── orders/0001_init.sql
│   ├── search_source/0001_init.sql
│   ├── search_index/0001_init.sql
│   ├── orchestrator/0001_init.sql
│   └── keys/0001_init.sql
├── scripts/
│   ├── postgres-init.sh          # creates databases + restricted roles
│   ├── check-health.sh
│   ├── seed.sh
│   ├── demo.sh
│   ├── backup-keydb.sh
│   └── restore-keydb.sh
├── docs/
│   ├── README.md
│   ├── architecture.md
│   ├── implementation.md
│   ├── future-work.md
│   └── adr/
│       ├── README.md
│       ├── 001-stack-and-boundaries.md
│       ├── 002-write-fencing.md
│       ├── 003-orchestrator-state-machine.md
│       ├── 004-deletion-semantics.md
│       ├── 005-derived-search-index.md
│       ├── 006-scoped-key-revocation.md
│       ├── 007-signed-evidence.md
│       └── 008-deterministic-testing.md
└── tests/                        # optional integration/acceptance shell or Go tests
```

### Package responsibilities

- `cmd/*` only parses config, wires dependencies, starts HTTP servers and workers, and
  handles graceful shutdown. Business logic lives in `internal/`.
- `internal/fence` exposes functions that take an existing `pgx.Tx`; it must be impossible
  to use it accidentally on a different connection. For example:
  - `AcquireForWrite(ctx, tx, userID) (status string, epoch int64, err error)`
  - `Install(ctx, tx, userID, epoch) error`
  - `LockFencedForErase(ctx, tx, userID, epoch) error`
- Each service package owns its queries and handlers. There is no shared data-access layer
  across service databases.
- `internal/evidence` is shared by verifier and CLI because both need the envelope/payload
  format and signature verification. The signing private key stays only in the verifier.
- `internal/testutil` holds test-only hooks and the randomized correctness harness. Hooks
  are never reachable through production HTTP endpoints.

## 2. Technology and conventions

- **Go 1.27**, module `github.com/arnavsx3/luthen`.
- **HTTP:** standard library `net/http` with Go 1.22+ method/path patterns on `ServeMux`.
- **Postgres:** `pgx/v5` with `pgxpool`; no ORM. UUIDs via `github.com/google/uuid` (or
  `pgtype.UUID`; pick one and stay consistent).
- **Logging:** `log/slog` structured logs. Never log PII, session tokens, plaintext DEKs,
  raw request bodies containing PII, or secret env values.
- **JSON:** standard `encoding/json`; structs with fixed field order for evidence payloads.
  No `map[string]any` in the signed payload.
- **Timestamps:** UTC RFC 3339 with nanoseconds in JSON; `timestamptz` in Postgres.
- **Config:** environment variables, parsed once at startup. Fail startup on missing or
  invalid required config. Provide safe placeholders in `.env.example`.
- **Shutdown:** catch `SIGINT`/`SIGTERM`, stop accepting requests, cancel worker context,
  wait briefly, close pools.
- **Build:** one multi-stage `Dockerfile` builds all `cmd/` binaries into one runtime
  image. Compose services share the image and select a binary with `command`.
- **Local only:** v1 has no authentication/authorization between services. Services bind
  to the private Compose network; published ports bind to `127.0.0.1` for local
  inspection. Do not deploy this as-is.

### 2.1 Policy manifest

`config/policy-manifest.json` is loaded by the orchestrator and verifier. Keep it sorted and
formatting stable because the manifest hash covers the **exact file bytes**:

```json
{
  "schema_version": 1,
  "registered_services": ["orders", "profile", "search"],
  "policies": {
    "orders": "anonymize_retain",
    "profile": "delete",
    "search": "evict"
  },
  "key_policy": "revoke_by_user"
}
```

- `policy_manifest_hash = "sha256:" + hex(SHA-256(exact file bytes))`.
- `registered_services` is sorted alphabetically and becomes the evidence
  `registered_services` array.
- The verifier owns the manifest it checks; it must not accept a caller-supplied service
  list that could omit a service.
- Services in the evidence `services` array are emitted in the same order as
  `registered_services`.

### 2.2 Ports, databases, roles

| Component | Host port (localhost) | Database | Restricted role |
|---|---|---|---|
| Postgres | 5432 | — | admin only for init tooling; migrations use service roles |
| Orchestrator | 8080 | `orchestrator` | `orchestrator_app` |
| Identity | 8081 | `identity` | `identity_app` |
| Profile | 8082 | `profile` | `profile_app` |
| Orders | 8083 | `orders` | `orders_app` |
| Search | 8084 | `search_source`, `search_index` | `search_source_app`, `search_index_app` |
| Keys | 8085 | `keys` | `keys_app` |
| Verifier | 8086 | none | — |

Postgres init creates the databases and roles (no superuser, no `CREATEDB`, no
`CREATEROLE`), grants each role ownership of its database only, and revokes public connect
where practical. `scripts/postgres-init.sh` runs from
`/docker-entrypoint-initdb.d/` on a fresh Postgres volume. Changing it requires recreating
the volume or documenting a reset (`make clean` later).

Volumes:

| Volume | Mounted in | Purpose |
|---|---|---|
| `pgdata` | postgres | All logical databases |
| `ledger` | keys | `/var/lib/luthen/ledger/revocations.log` |
| `blobs` | backup/demo tooling | `/var/lib/luthen/blobs/<uuid>.bin` |

The ledger volume is **never** mounted into Postgres and is never part of a key-DB dump or
restore. That separation is the point of ADR-006.

### 2.3 Environment variables

Use these names consistently (document all in `.env.example`; secrets get placeholders):

| Variable | Used by | Notes |
|---|---|---|
| `PORT` | every service | HTTP listen port |
| `DATABASE_URL` | single-DB services | Role-specific DSN |
| `SEARCH_SOURCE_DSN`, `SEARCH_INDEX_DSN` | search | Two separate roles/DBs |
| `IDENTITY_DATABASE_URL`, `PROFILE_DATABASE_URL`, `ORDERS_DATABASE_URL`, `SEARCH_SOURCE_DSN`, `SEARCH_INDEX_DSN`, `ORCHESTRATOR_DATABASE_URL`, `KEYS_DATABASE_URL` | migrate | Role-specific DSN for all seven databases; Compose sets these |
| `MIGRATIONS_DIR` | migrate | Default `migrations`; Compose sets `/app/migrations` |
| `IDENTITY_URL`, `PROFILE_URL`, `ORDERS_URL`, `SEARCH_URL`, `KEYS_URL`, `VERIFIER_URL` | orchestrator | Base URLs on Compose network |
| `PROFILE_URL`, `ORDERS_URL`, `SEARCH_URL`, `KEYS_URL` | verifier | Read-only attestation calls |
| `POLICY_MANIFEST_PATH` | orchestrator, verifier | Default `/config/policy-manifest.json` |
| `LEDGER_PATH` | keys | `/var/lib/luthen/ledger/revocations.log` |
| `LUTHEN_KEK_B64` | keys | Base64 32-byte KEK; local secret only |
| `VERIFIER_SIGNING_KEY_PATH` | verifier | Gitignored local key file; 32-byte seed base64 |
| `VERIFIER_KEY_ID` | verifier | E.g. `verifier-dev-1` |
| `VERIFIER_SUBJECT_PEPPER_B64` | verifier | Base64 pepper for `subject_ref`; local secret |
| `WORKER_ENABLED`, `WORKER_POLL_INTERVAL` | search | Default enabled, 200ms |
| `ORCHESTRATOR_URL`, `KEYS_URL`, `BLOB_ROOT` | `luthen` CLI | `KEYS_URL`/`BLOB_ROOT` for backup demo commands |
| `ORCH_MAX_ATTEMPTS`, `ORCH_RETRY_BASE`, `ORCH_RETRY_MAX`, `ORCH_LEASE_DURATION` | orchestrator | Retry/lease tuning; sensible defaults in code |
| `VERIFY_WAIT` | verifier | Bounded convergence polling, e.g. 5s |

Secrets must never be committed to `.env`, keys files, `config/`, or test fixtures.

## 3. Common API conventions

- Base path for user-facing APIs: `/v1/...`.
- Internal service-to-service APIs: `/internal/v1/...` (still on the private container
  network; not exposed publicly).
- Every service: `GET /healthz` → `200 {"status":"ok"}` (liveness); `GET /readyz` → `200`
  when own DB(s) are reachable (and keys can read/validate its ledger), else `503`.
- JSON request/response bodies; reject unknown/malformed required fields with `400`.
- Error response shape:

```json
{
  "error": {
    "code": "fenced",
    "message": "user is fenced",
    "details": {}
  }
}
```

`details` is optional. Use stable codes: `invalid_request`, `not_found`, `fenced`,
`not_fenced`, `epoch_mismatch`, `customer_not_found`, `user_revoked`,
`idempotency_conflict`, `request_in_progress`, `evidence_not_ready`,
`verification_failed`, `unavailable`, `internal`.

- Status codes:
  - `400` invalid input
  - `403` key operation for a revoked user (`user_revoked`)
  - `404` missing resource/key
  - `409` state conflict: fenced write, not fenced, epoch mismatch, duplicate active
    request, idempotency conflict
  - `503` dependency/DB unavailable
- Reads and writes never accept raw SQL from clients. Always parameterize queries.

## 4. Database schemas

These are the initial M0 migrations. Keep the SQL in plain `.sql` files and follow the
exact constraints below; they encode parts of the correctness argument.

### 4.1 `identity`

```sql
CREATE TABLE user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);

CREATE TABLE tombstones (
  request_id    uuid PRIMARY KEY,
  user_id       uuid NOT NULL UNIQUE,
  epoch         bigint NOT NULL CHECK (epoch > 0),
  tombstoned_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE sessions (
  id         uuid PRIMARY KEY,
  user_id    uuid NOT NULL,
  token_hash bytea NOT NULL UNIQUE,
  created_at timestamptz NOT NULL DEFAULT now(),
  revoked_at timestamptz
);

CREATE INDEX sessions_active_user_idx
  ON sessions (user_id) WHERE revoked_at IS NULL;
```

- `tombstones.user_id` is unique: v1 supports one tombstone per user. A repeated tombstone
  request returns the existing row and epoch.
- A new tombstone uses epoch `1`. Do not add an un-tombstone path in v1.
- Session creation uses the fence write protocol on Identity's `user_fence` table.
- Token plaintext is returned once to the caller; only `SHA-256(token)` is stored.

### 4.2 `profile`

```sql
CREATE TABLE user_fence ( ...same as identity... );

CREATE TABLE profiles (
  user_id    uuid PRIMARY KEY,
  email      text NOT NULL,
  full_name  text NOT NULL,
  bio        text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
```

The profile row is hard-deleted. `user_fence` remains.

### 4.3 `orders`

```sql
CREATE TABLE user_fence ( ...same as identity... );

CREATE TABLE customers (
  user_id       uuid PRIMARY KEY,
  email         text,
  full_name     text,
  phone         text,
  anonymized_at timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE orders (
  id               uuid PRIMARY KEY,
  customer_id      uuid NOT NULL REFERENCES customers(user_id),
  amount_cents     bigint NOT NULL CHECK (amount_cents >= 0),
  currency         char(3) NOT NULL,
  status           text NOT NULL,
  shipping_name    text,
  shipping_address text,
  created_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX orders_customer_idx ON orders (customer_id);
```

- PII columns in `customers` are nullable so anonymization can set them to `NULL`.
- The order's shipping PII is also nulled; financial fields (`amount_cents`, `currency`,
  `status`, `id`, `customer_id`, `created_at`) are never updated by anonymization.
- Do not delete the `customers` row. It is the FK target for retained orders.

### 4.4 `search_source`

```sql
CREATE TABLE user_fence ( ...same as identity... );

CREATE TABLE documents (
  user_id    uuid NOT NULL,
  doc_id     uuid NOT NULL,
  title      text NOT NULL,
  body       text NOT NULL,
  version    bigint NOT NULL DEFAULT 1,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, doc_id)
);

CREATE TABLE outbox (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  user_id      uuid NOT NULL,
  doc_id       uuid,
  op           text NOT NULL CHECK (op IN ('upsert', 'evict')),
  epoch        bigint NOT NULL DEFAULT 0,
  created_at   timestamptz NOT NULL DEFAULT now(),
  processed_at timestamptz,
  last_error   text,
  CHECK ((op = 'upsert' AND doc_id IS NOT NULL)
      OR (op = 'evict' AND doc_id IS NULL))
);

CREATE INDEX outbox_pending_idx ON outbox (id) WHERE processed_at IS NULL;

-- Makes erase retries enqueue at most one evict event per user/epoch.
CREATE UNIQUE INDEX outbox_evict_once_idx
  ON outbox (user_id, epoch) WHERE op = 'evict';
```

Outbox rows contain IDs, operation, epoch, timestamps, and an error string only. Never put
document title/body or any customer PII in an outbox row.

### 4.5 `search_index`

```sql
CREATE TABLE derived_user_fence (
  user_id   uuid PRIMARY KEY,
  epoch     bigint NOT NULL DEFAULT 0,
  status    text   NOT NULL DEFAULT 'active',
  fenced_at timestamptz,
  CHECK ((status = 'active' AND epoch = 0)
      OR (status = 'fenced' AND epoch > 0))
);

CREATE TABLE documents (
  user_id    uuid NOT NULL,
  doc_id     uuid NOT NULL,
  title      text NOT NULL,
  body       text NOT NULL,
  version    bigint NOT NULL,
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (user_id, doc_id)
);

CREATE INDEX documents_user_idx ON documents (user_id);
```

`derived_user_fence` is a separate table from the source `user_fence`. It lives inside the
index DB so the index mutation and the fence check share one transaction.

### 4.6 `orchestrator`

```sql
CREATE TABLE deletion_requests (
  request_id      uuid PRIMARY KEY,
  idempotency_key text NOT NULL UNIQUE,
  user_id         uuid NOT NULL,
  tombstone_epoch bigint,
  status          text NOT NULL CHECK (status IN ('pending', 'running', 'completed', 'failed')),
  last_error      text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  completed_at    timestamptz
);

CREATE UNIQUE INDEX deletion_requests_one_active_per_user
  ON deletion_requests (user_id) WHERE status IN ('pending', 'running');

CREATE TABLE deletion_steps (
  request_id      uuid NOT NULL REFERENCES deletion_requests(request_id) ON DELETE CASCADE,
  step_name       text NOT NULL,
  position        int NOT NULL,
  status          text NOT NULL CHECK (status IN ('pending', 'running', 'done', 'failed')),
  attempts        int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  lease_until     timestamptz,
  last_error      text,
  started_at      timestamptz,
  finished_at     timestamptz,
  PRIMARY KEY (request_id, step_name),
  UNIQUE (request_id, position)
);

CREATE TABLE evidence_reports (
  request_id uuid PRIMARY KEY REFERENCES deletion_requests(request_id) ON DELETE CASCADE,
  envelope   bytea NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
```

`evidence_reports.envelope` stores the exact raw envelope JSON bytes returned by the
verifier. Serve those bytes verbatim on the evidence endpoint; do not unmarshal into a map
and re-encode.

### 4.7 `keys`

```sql
CREATE TABLE user_keys (
  user_id     uuid NOT NULL,
  key_id      uuid NOT NULL,
  wrapped_dek bytea NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, key_id)
);
```

The key database has no revocation flag that is trusted. The revocation ledger is the
source of truth. Revocation deletes live `user_keys` rows only after the ledger append is
durable; a restored DB may bring rows back, but every key operation checks the ledger first.
`key_id` lists live keys; revoked keys are remembered in the ledger (by `user_id` and
`key_ids` at revocation time).

## 5. HTTP APIs

All endpoints below are required unless marked optional. Return JSON content type.

### 5.1 Identity

| Method + path | Body | Response / behaviour |
|---|---|---|
| `POST /internal/v1/tombstones` | `{"user_id":uuid,"request_id":uuid}` | `200 {"user_id","epoch":1,"request_id","tombstoned_at"}`. Idempotent by user: if already tombstoned, return existing row/epoch. If `request_id` belongs to another user, `409`. One transaction: install Identity fence (`fenced`, epoch 1), insert tombstone, revoke all active sessions |
| `GET /internal/v1/tombstones/{user_id}` | — | `200` same shape, or `404` |
| `POST /v1/sessions` | `{"user_id":uuid}` | `201 {"session_id","token"}`; fence-write protocol first; `409 fenced` if tombstoned. Store hash only |

### 5.2 Profile

| Method + path | Body | Response / behaviour |
|---|---|---|
| `PUT /v1/profiles/{user_id}` | `{"email","full_name","bio"}` | `200` (or `201`) `{"user_id"}`. Fence check first; upsert profile; `409 fenced` |
| `GET /v1/profiles/{user_id}` | — | `200` profile or `404` (read-only; not fenced) |
| `POST /internal/v1/users/{user_id}/fence` | `{"epoch":1,"request_id":uuid}` | `200 {"fenced":true,"epoch":1}`. Monotonic fence upsert |
| `POST /internal/v1/users/{user_id}/erase` | `{"request_id":uuid,"epoch":1}` | One tx: lock `user_fence FOR UPDATE`, require `fenced` at matching epoch (else `409 not_fenced`/`epoch_mismatch`), delete profile, commit. `200 {"deleted_rows":N,"residual_pii":0}`; retry returns 0 rows |
| `GET /internal/v1/users/{user_id}/attestation` | — | `200 {"service":"profile","residual_pii":N,"checked_at":"..."}`; residual = profile rows for user |

### 5.3 Orders

| Method + path | Body | Response / behaviour |
|---|---|---|
| `PUT /v1/customers/{user_id}` | `{"email","full_name","phone"}` | `200 {"user_id"}`; fence check first; upsert PII; `409 fenced` |
| `POST /v1/orders` | `{"customer_id":uuid,"amount_cents":int,"currency":"USD","status":"paid","shipping_name":"...","shipping_address":"..."}` | `201 {"order_id":uuid}`; fence check on `customer_id` first; insert order; `409 fenced`; `409 customer_not_found` if no customer row |
| `POST /internal/v1/users/{user_id}/fence` | `{"epoch":1,"request_id":uuid}` | Same monotonic fence upsert |
| `POST /internal/v1/users/{user_id}/erase` | `{"request_id":uuid,"epoch":1}` | One tx: lock fence `FOR UPDATE`, verify fenced/matching epoch; `UPDATE customers SET email=NULL, full_name=NULL, phone=NULL, anonymized_at=now() WHERE user_id=$1 AND anonymized_at IS NULL`; `UPDATE orders SET shipping_name=NULL, shipping_address=NULL WHERE customer_id=$1 AND (shipping_name IS NOT NULL OR shipping_address IS NOT NULL)`; commit. `200 {"anonymized":true,"retained_records":N}`; retry is a no-op for already-nulled data |
| `GET /internal/v1/users/{user_id}/attestation` | — | `200 {"service":"orders","residual_pii":N,"retained_records":M,"broken_references":B,"checked_at":"..."}`. `residual_pii` counts rows with any identifying column still non-null (customer + order shipping fields). `retained_records` counts orders (`o.customer_id = $1`). `broken_references` counts orders whose `customer_id = $1` has no customer row (must be 0) |

### 5.4 Search

| Method + path | Body | Response / behaviour |
|---|---|---|
| `PUT /v1/users/{user_id}/documents/{doc_id}` | `{"title","body"}` | `200 {"user_id","doc_id","version"}`. Source tx: fence check first; upsert doc (increment version); insert outbox `upsert` event (epoch 0, doc ID only); commit. `409 fenced` |
| `GET /v1/search?q=...` | — | Optional demo/search endpoint querying derived `documents` with a simple case-insensitive substring match. No PII after eviction |
| `POST /internal/v1/users/{user_id}/fence` | `{"epoch":1,"request_id":uuid}` | Monotonic fence upsert in `search_source` |
| `POST /internal/v1/users/{user_id}/erase` | `{"request_id":uuid,"epoch":1}` | One source tx: lock fence `FOR UPDATE`, verify fenced/matching epoch; delete user's source documents; insert `evict` outbox event `(user_id, doc_id=NULL, epoch=event epoch)` with `ON CONFLICT (user_id, epoch) WHERE op='evict' DO NOTHING`; commit. `200 {"deleted_source_docs":N}` |
| `GET /internal/v1/users/{user_id}/attestation` | — | `200 {"service":"search","residual_pii":N,"source_residual_docs":S,"derived_residual_docs":D,"outbox_pending":P,"index_lag_ms":L,"checked_at":"..."}`. `residual_pii = S + D`; `outbox_pending` counts unprocessed events for user; `index_lag_ms` is age in ms of the oldest pending event for user, `0` when none |

### 5.5 Keys

| Method + path | Body | Response / behaviour |
|---|---|---|
| `POST /internal/v1/keys/get-or-create` | `{"user_id":uuid}` | Under key mutex: check ledger; if revoked → `403 user_revoked`. Otherwise return existing latest key or mint a new 32-byte DEK, wrap it, insert `user_keys`, return `200 {"key_id","dek_b64"}`. Do not cache/log the DEK |
| `POST /internal/v1/keys/unwrap` | `{"user_id":uuid,"key_id":uuid}` | Under key mutex: check ledger first; if revoked → `403 user_revoked`. Look up `(user_id,key_id)`; if missing → `404 key_not_found`; else unwrap and return `200 {"dek_b64"}` |
| `POST /internal/v1/users/{user_id}/revoke` | `{"request_id":uuid,"epoch":1}` | Under key mutex: if already revoked in ledger, return existing record (and ensure DB cleanup). Else append ledger `revoke_user` record using current live `key_ids`, `fsync`, delete live `user_keys` rows, return `200 {"user_id","revoked":true,"revoked_at","ledger_index","ledger_hash","key_ids"}`. Idempotent |
| `GET /internal/v1/users/{user_id}/revocation` | — | `200 {"user_id","revoked":bool,"revoked_at":...,"ledger_index":N,"ledger_hash":"..."}`. Not revoked returns `revoked:false` with null/zero fields |

`ledger_hash` is the checksum (record hash) of the `revoke_user` ledger record at
`ledger_index`. The ledger itself is not exposed over HTTP.

### 5.6 Verifier

| Method + path | Body | Response / behaviour |
|---|---|---|
| `POST /internal/v1/evidence` | `{"request_id":uuid,"user_id":uuid,"tombstone_epoch":1}` | Loads configured manifest, queries each registered service's attestation and keys' revocation endpoint. Polls up to `VERIFY_WAIT` for convergence. If any residual PII/outbox/broken reference or revocation check fails → `409 verification_failed` with details (no signature). Otherwise builds payload, signs exact bytes, returns `200` envelope JSON (compact) |

The verifier does not accept a manifest in the request body; it uses its own configured
manifest. It never returns a partially signed report or evidence for a failed check.

### 5.7 Orchestrator

| Method + path | Body / headers | Response / behaviour |
|---|---|---|
| `POST /v1/deletion-requests` | Header `Idempotency-Key: <string>` required; body `{"user_id":uuid}` | New request: one tx inserts request (`pending`) and its ordered step rows, returns `202 {"request_id","status":"pending"}`. Existing key + same user: returns `202` with the existing `request_id` and current status. Existing key + different user: `409 idempotency_conflict`. Different key while same user has an active request: `409 request_in_progress` with `details.request_id`. After a terminal request, a new key may start a new request; all service operations are idempotent |
| `GET /v1/deletion-requests/{request_id}` | — | `200 {"request_id","user_id","status","tombstone_epoch","created_at","updated_at","completed_at","last_error","steps":[{"name","position","status","attempts","last_error"}],"evidence_available":bool}` or `404` |
| `GET /v1/deletion-requests/{request_id}/evidence` | — | If completed and stored: `200` with exact stored envelope bytes. If not ready: `409 evidence_not_ready`. `404` unknown request |

### 5.8 CLI (`luthen`)

| Command | Behaviour |
|---|---|
| `luthen request --user <uuid> [--idempotency-key <key>] [--wait]` | Generates a key if omitted; POSTs request; prints `request_id`; with `--wait`, polls until terminal and exits non-zero on `failed` |
| `luthen status --request <uuid>` | Prints status and step table |
| `luthen report --request <uuid> [--out report.json]` | Fetches raw envelope; writes to file or stdout if no `--out` |
| `luthen verify --report <file> --trusted-key <file> [--manifest <file>]` | Offline: checks base64, Ed25519 signature over decoded payload bytes, `key_id` against trusted key file, payload fields, optional manifest service list/hash. Prints a readable summary; exit 0 only if valid |
| `luthen backup create --user <uuid> --in <file>` | Demo helper: gets/creates DEK from keys, encrypts file bytes with AES-256-GCM, stores blob under random UUID, prints `{"blob_id","key_id"}` |
| `luthen backup restore --user <uuid> --blob-id <uuid> --key-id <uuid> [--out <file>]` | Demo helper: unwraps DEK via keys (fails if revoked), reads/decrypts blob, writes plaintext or prints error. Does not fall back to cached keys |

`luthen verify` must verify the signature **before** trusting parsed payload fields. It
decodes `payload_b64` into bytes, verifies `signature_b64` with the trusted Ed25519 key for
the envelope `key_id`, and only then unmarshals the payload for display/checks.

Trusted key file shape (public key only):

```json
{"key_id": "verifier-dev-1", "public_key_b64": "<32-byte Ed25519 public key>"}
```

## 6. Orchestrator step contract

Final step order (positions 1–9):

| Pos | Step name | Call | Idempotency / notes |
|---|---|---|---|
| 1 | `tombstone_identity` | `POST identity /internal/v1/tombstones` | Returns `epoch`; store it on the request. Retry returns same epoch |
| 2 | `fence_profile` | `POST profile .../fence` with epoch | Monotonic upsert |
| 3 | `fence_orders` | `POST orders .../fence` with epoch | Monotonic upsert |
| 4 | `fence_search` | `POST search .../fence` with epoch | Monotonic upsert (source DB) |
| 5 | `delete_profile` | `POST profile .../erase` | Lock fence; delete; repeat returns 0 rows |
| 6 | `anonymize_orders` | `POST orders .../erase` | `anonymized_at IS NULL` guard; repeat no-op |
| 7 | `evict_search` | `POST search .../erase` | Source delete + unique evict outbox event |
| 8 | `revoke_keys` | `POST keys .../revoke` | Ledger idempotent per user |
| 9 | `verify_and_sign` | `POST verifier /internal/v1/evidence` | Store returned envelope bytes and mark step done in one orchestrator DB tx; keep the first stored envelope on conflict |

### 6.1 Worker loop

- The orchestrator runs one worker goroutine in v1 (single instance in Compose).
- It finds the oldest non-terminal request and claims its next runnable step: status
  `pending` with `next_attempt_at <= now()`, or status `running` with `lease_until < now()`.
  Use `FOR UPDATE SKIP LOCKED` in a short claim transaction; set status `running`,
  `attempts = attempts + 1`, `lease_until = now() + lease`, `started_at` if null.
- Before executing, mark the request `running` if it is `pending`.
- Execute the step. On success, set step `done`; if all steps are done, set request
  `completed` and `completed_at = now()`.
- Handlers are interfaces: `type Step struct { Name string; Run func(ctx, Request) error }`.
  Register steps incrementally as milestones land (M2: positions 1,2,5; M3: 3,6; M4: 4,7;
  M5: 8; M6: 9). The final table above is the target. The request's step rows are created
  from the currently registered plan.
- Error handling:
  - Retryable: network errors, timeouts, HTTP 5xx/429, verifier `409 verification_failed`
    (search may still be converging). Set step back to `pending`, clear lease, set
    `next_attempt_at` with exponential backoff (base `ORCH_RETRY_BASE`, cap
    `ORCH_RETRY_MAX`), record `last_error`. After `ORCH_MAX_ATTEMPTS`, mark step and
    request `failed`.
  - Non-retryable: validation/state conflicts such as `not_fenced`/`epoch_mismatch`/unexpected
    4xx. Mark step and request `failed` immediately with `last_error`.
- A crash after a downstream effect but before marking `done` causes re-execution after the
  lease expires. That is why every step handler is idempotent. Do not add two-phase commit.

Tests can drive `RunOnce` with a controlled clock and step hooks rather than waiting on
real leases/backoff.

### 6.2 Idempotency key handling

- Validate `Idempotency-Key` is non-empty and bounded (e.g. ≤128 chars).
- Look up by key first; then by active user; then insert request + steps in one
  transaction. Handle unique-violation races by re-reading and returning the existing
  request or `409 request_in_progress`.
- `GET` status never exposes raw service error bodies that might contain PII; store/sanitize
  `last_error` as a short code/message.

## 7. Core implementation notes

### 7.1 Fence helper

- All three helpers accept `pgx.Tx`, not `*pgxpool.Pool`. Callers begin a
  `pgx.TxOptions{IsoLevel: pgx.ReadCommitted}` transaction explicitly.
- `AcquireForWrite` executes the `INSERT ... ON CONFLICT DO NOTHING` then
  `SELECT ... FOR SHARE`. It returns a typed error for zero rows and a sentinel
  `ErrFenced` for `status='fenced'`. HTTP handlers map that to 409 and roll back.
- `Install` runs the monotonic upsert. Verify `rowsAffected`; an already-fenced same-epoch
  replay may affect 0 rows and is still success.
- `LockFencedForErase` executes `SELECT status, epoch FROM user_fence WHERE user_id=$1 FOR
  UPDATE`, requires `status='fenced'` and `epoch == expected`; otherwise typed conflict.
- Never call `AcquireForWrite` on one connection and mutate on another. Integration tests
  should include a failure case where a fence wins and verify data is unchanged.

### 7.2 Search worker handlers

- Index upsert transaction (index DB, `READ COMMITTED`):
  1. `INSERT INTO derived_user_fence (user_id) VALUES ($1) ON CONFLICT DO NOTHING`.
  2. `SELECT status, epoch FROM derived_user_fence WHERE user_id=$1 FOR SHARE`.
  3. If zero rows, `status='fenced'`, or `event.epoch < fence.epoch`: drop (do not write
     the document).
  4. Else upsert index doc, only updating when `EXCLUDED.version >= documents.version`.
- Index evict transaction:
  1. Monotonic upsert `derived_user_fence` to `('fenced', event.epoch)` with
     `fenced_at = COALESCE(derived_user_fence.fenced_at, now())`.
  2. Delete all documents for the user in the index DB
     (`DELETE FROM documents WHERE user_id=$1` on the `search_index` connection).
- Worker event handling (source DB + index DB):
  1. In a source transaction, claim the oldest unprocessed event with
     `FOR UPDATE SKIP LOCKED`.
  2. For `upsert`: read the current source document. If missing, skip index write. Else
     apply the index upsert transaction with the document's current content/version and
     event epoch.
  3. For `evict`: apply the index evict transaction with event epoch.
  4. Update `outbox.processed_at = now()` and commit the source transaction.
  5. On index error, roll back the source transaction so the event remains pending; record
     `last_error` in a separate best-effort update if useful.
- One worker is enough for v1. Processed outbox rows may be pruned later; do not prune
  pending rows or fence rows. Outbox rows are metadata-only, so retaining them is not a PII
  issue.
- The worker must be able to be disabled in tests so the harness can hold an event before
  index apply and force evict first.

### 7.3 Key ledger and crypto

- Ledger line:
  `<sha256_hex_of_payload> <compact-json-payload>\n`.
  Payload fields in fixed order if marshaled with a struct: `index`, `prev_hash`,
  `type`, `user_id`, `key_ids`, `revocation_epoch`, `request_id`, `revoked_at`.
  `prev_hash` is the previous line's checksum, or 64 zeros for record 1.
- Startup scan:
  - Parse lines sequentially, verify checksum and `prev_hash` and `index`.
  - If the **final** fragment is incomplete/invalid (e.g., no newline or bad checksum),
    truncate the file to the end of the last valid line and fsync.
  - If any earlier line is invalid, fail startup (do not skip it).
  - Rebuild the in-memory `revokedByUser` map from ledger records.
  - Reconcile: delete `user_keys` rows for all ledger-revoked users (idempotent).
- Append:
  - While holding the key-service mutex, append the full line with one write, `fsync()`.
  - On initial file creation, fsync the parent directory.
  - Only after fsync returns success, update in-memory map and delete DB rows. If DB delete
    fails, return an error but the in-memory/ledger state is revoked; startup retry
    reconciles. Do not report successful unrevoked state.
- All key operations (`get-or-create`, `unwrap`, `revoke`, startup reconcile) take the same
  mutex. No plaintext DEK cache.
- Crypto:
  - DEK and KEK are 32 random bytes. KEK comes from `LUTHEN_KEK_B64`.
  - Wrap/unwrap DEK with AES-256-GCM; random 12-byte nonce; AAD binds `user_id` and
    `key_id` (e.g., `user_id || ":" || key_id`).
  - Backup helper encrypts file bytes with the DEK using AES-256-GCM (random nonce),
    storing `nonce || ciphertext` in the blob. Blob IDs are random UUIDs.
  - `BlobStore` interface: `Put(ctx, id string, data []byte) error`,
    `Get(ctx, id string) ([]byte, error)`. Local implementation validates UUID-shaped IDs
    (no path traversal), writes temp file + rename atomically, mode `0600`.

### 7.4 Evidence assembly

- Payload struct fields, in order (exactly as in Architecture §12.2):
  `schema_version`, `request_id`, `subject_ref`, `tombstone_epoch`, `verified_at`,
  `verifier_key_id`, `registered_services`, `policy_manifest_hash`, `services`,
  `key_revocation`, `limitations`.
- `services` entries in manifest order (`orders`, `profile`, `search`) with the fields
  from Architecture §12.2. `orders` includes `retained_records` and `broken_references`;
  `search` includes `outbox_pending` and `index_lag_ms`.
- `subject_ref`: `"hmac-sha256:" + hex(HMAC-SHA256(pepper, []byte(canonicalLowercaseUUID)))`.
  Pepper is a 32-byte secret from verifier config, never in the report.
- `verified_at`: verifier clock when all checks pass, UTC RFC 3339Nano.
- `limitations`: fixed strings for registered services only, point-in-time observation, and
  scoped key revocation not true crypto-shredding.
- Sign `json.Marshal(payload)` bytes once with Ed25519. Base64 standard encoding for
  payload/signature. Envelope field order: `payload_b64`, `signature_b64`, `key_id`.
- Verification helper: decode `payload_b64`; verify signature over those decoded bytes with
  the trusted public key selected by envelope `key_id`; only then unmarshal payload; check
  `payload.verifier_key_id == envelope.key_id`, schema version, and manifest (if supplied).
- Verifier checks in this order: load manifest; query attestations (poll search until
  residual/outbox clean or `VERIFY_WAIT` expires); query keys revocation; validate
  residual PII = 0, outbox pending = 0, broken references = 0, key revoked = true; only then
  sign.
- Verifier key setup for local demo: generate Ed25519 keypair with `make keys` (or a small
  helper), write private seed to a gitignored file and public trusted-key JSON to a
  gitignored local path for the demo. Tests generate ephemeral keys in memory/temp dirs.
  Never commit private keys or real peppers.

### 7.5 Backup demo helper (M5)

The full backup pipeline is out of scope. For M5 and the demo, `luthen backup create/restore`
is a helper that exercises the real key service and blob store with a synthetic export
file:

1. `create --user U --in export.json`: call keys `get-or-create`, encrypt bytes with the
   returned DEK, `BlobStore.Put` under a random UUID, print `{blob_id, key_id}`. Do not
   write `user_id` into the blob filename or blob contents.
2. `restore --user U --blob-id B --key-id K --out file`: call keys `unwrap`; if revoked,
   fail without reading/decrypting; otherwise decrypt and write plaintext.

The helper runs in the Compose `luthen` tool context so it can reach keys and the blob
volume (`docker compose run --rm luthen ...`). M5 tests keep a copy of the wrapped DEK/key
DB dump and prove that restore fails both before and after a key-DB restore.

### 7.6 Key DB restore test (M5)

- Snapshot key DB with `pg_dump` (or create a second backup schema/database) while the
  user is active and has a key. Save the wrapped DEK output/key ID.
- Revoke via the key service; verify unwrap and get-or-create fail.
- Restore the dump into the `keys` database (drop/recreate objects or database), restart
  the key service, leaving the ledger volume untouched.
- Verify unwrap by `key_id` fails with `user_revoked`. Also test the key package/library
  path that takes the saved wrapped DEK directly: it must check the ledger before
  decrypting and fail with `user_revoked`. Verify `GET revocation` still returns the
  ledger record.
- Also test ledger idempotency: revoking twice appends one record and returns the same
  index/hash.

## 8. Testing plan

### 8.1 Layers

1. **Unit tests:** evidence encode/sign/verify, HMAC subject, ledger parsing/truncation,
   crypto wrap/unwrap, retry state transitions, pure helpers.
2. **Integration tests:** real Postgres, one logical DB per test service or a dedicated test
   database per run; handlers and stores against real transactions. Use build tags or
   `make integration`; tests skip clearly if no DSN is configured.
3. **Concurrency/race tests:** real Postgres plus deterministic barriers/hooks. Never fake
   row-lock behaviour with mocks.
4. **Randomized correctness harness (M7):** default 1,000 deterministic scenario seeds,
   sequential/low concurrency, real services/stores where practical. Not a load test.
5. **Demo script:** one-command narrative in M7.

### 8.2 Required deterministic tests by risk

- **Fence / pre-fence write:** hold a write transaction after it acquires the share lock;
  start fence install in another transaction and assert it waits; commit the write; fence
  completes; erase deletes the row. Also assert a post-fence transaction gets 409 and
  leaves data untouched.
- **Fence / delete ordering:** erase without fence returns 409 and deletes nothing.
- **Lock behavior:** optionally assert write tx isolation is `read committed` and that
  `FOR SHARE` blocks the fence update.
- **Orchestrator idempotency:** duplicate `Idempotency-Key` returns same request ID; hook
  after a step's downstream effect but before marking done, expire lease, restart worker,
  verify the step reruns and the end state has no duplicate effect.
- **Orders:** snapshot order count, sum of `amount_cents`, currency/status before and after
  anonymization; assert unchanged, PII null, FK valid, `anonymized_at` set, residual 0;
  retry leaves `anonymized_at` unchanged.
- **Search stale upsert:** claim an upsert event/read source doc, pause before index apply
  via hook; run erase and evict in index DB; release paused upsert; assert it is dropped by
  `derived_user_fence` and index has 0 docs for user. Also test evict then a fresh queued
  old upsert event out of order.
- **Worker redelivery:** crash/retry after index apply before marking outbox processed;
  verify idempotent convergence.
- **Keys:** ledger-first crash simulation (fail DB update after ledger fsync, service still
  denies, restart reconciles); torn final line truncation; earlier corruption fails
  startup; revoke idempotency; get-or-create vs revoke serialization; key-DB restore.
- **Evidence:** valid report verifies; tampering payload/signature/key_id fails; manifest
  mismatch fails; missing registered service fails; signed bytes are exact (no
  re-marshal); seeded PII strings and raw user ID never appear in envelope/payload;
  `subject_ref` matches HMAC; limitations present.
- **Search/verifier convergence:** verifier returns `409 verification_failed` while
  pending, succeeds after worker drains; no evidence stored on failure.

### 8.3 Randomized correctness harness (M7)

Default: 1,000 scenarios, fixed seed (configurable via env/flag), print scenario index and
seed on failure. Each scenario uses a unique synthetic user and exercises a random
combination of:

- data shape: 0–3 orders, 0–3 search docs, backup present/absent,
- concurrent/pre-fence writes and post-fence write attempts scheduled with barriers,
- duplicate deletion requests and step retries,
- injected transient service failures / delayed outbox / stale upsert delivery,
- optional key-DB restore scenario.

Assert the four guarantees plus invariants:

- post-fence writes: 0 accepted,
- pre-fence writes: 0 surviving in profile/orders PII/search docs,
- 0 residual PII in registered services at completion,
- 0 broken order references; financial count/sum unchanged; retained records present,
- backup decrypt/unwrap fails after revocation, including after key-DB restore,
- evidence verifies and contains no seeded PII/raw user ID.

The harness is sequential or low concurrency and runs in CI; label it a **randomized
correctness run**, never a load test.

### 8.4 Make targets

Makefile contract (M0 makes the first group real; later targets may be placeholders until
their milestone):

```text
up            build + start the Compose stack
down          stop and remove containers (keep volumes unless documented otherwise)
ps            show container status
logs          tail logs
health        check /healthz and /readyz on every service
migrate       apply migrations to all databases (idempotent)
seed          reset + insert the synthetic demo fixture (local dev only, destructive)
test          go test ./... (unit; integration skipped without DSNs)
integration   run integration tests against Compose Postgres
correctness   run the randomized harness (default 1000 scenarios)
demo          run the one-command M7 demo
fmt           gofmt -w .
vet           go vet ./...
```

M7 `make demo` flow:

1. Reset/seed the demo user and create an encrypted backup blob via the helper.
2. Submit a deletion request via `luthen request --wait`; show step statuses.
3. Fetch and print the evidence report; run `luthen verify` offline; show success.
4. Tamper a copy of the report; `luthen verify` fails.
5. Show retained Orders rows (financial fields intact, PII null).
6. Back up the keys DB, restore it over the live keys DB, leaving the ledger untouched.
7. Try to restore/decrypt the backup: key service refuses; demo prints the failure.
8. Leave the stack running (or document cleanup with `make down`).

## 9. Milestone implementation plan

Each milestone ships code, migrations (if changed), tests, acceptance evidence, and a
milestone status update in the docs. Do not start the next until the acceptance passes.
ADRs are already written; read the listed one before coding.

### M0 — Scaffold and local topology (complete)

**ADR:** [001](adr/001-stack-and-boundaries.md) · **Depends on:** nothing

- `go.mod`, `cmd/*` health-only entrypoints, `internal/api` server/health/log helpers.
- `Dockerfile`, `docker-compose.yml`, Postgres init script/roles/DBs, volumes, healthchecks.
- `cmd/migrate` + all `migrations/*/0001_init.sql` from §4; `make migrate`.
- `Makefile` contract, `.env.example`, `.gitignore`, `scripts/check-health.sh`.
- `scripts/seed.sh` synthetic demo fixture: fixed UUID, fake PII, active fences,
  2 orders, 2 search docs (+ outbox upsert events; matching index rows are acceptable for
  pre-worker milestones), deterministic and rerunnable. No key/backup fixture until M5.
- Smoke tests for health/ready; `go vet ./...`.

**Acceptance:** `make up` starts all services; `make health` green; `make migrate` works
from a clean volume; `make seed` is rerunnable; `make test` passes.

**Acceptance command:** `docker compose down -v && make up && make health && make migrate && make seed && make seed && make test && go vet ./...`

### M1 — Identity, fence helper, Profile (complete)

**ADR:** [002](adr/002-write-fencing.md) · **Depends on:** M0

- `internal/fence` helpers and integration tests for the SQL/lock behavior.
- Identity tombstone + session endpoints.
- Profile write/read/fence/erase/attestation endpoints.
- Concurrency tests: fence blocks behind in-flight pre-fence write; pre-fence write is
  deleted; post-fence write gets 409.

**Acceptance:** delete a seeded user via Profile endpoints → row gone; a write after fence
gets 409; a write held before fence and committed is deleted.

### M2 — Orchestrator state machine (complete)

**ADR:** [003](adr/003-orchestrator-state-machine.md) · **Depends on:** M1

- Orchestrator schema/store, request creation/idempotency, step worker with leases/retries,
  HTTP status/evidence endpoints (evidence empty until M6).
- Register step 1 (`tombstone_identity`), 2 (`fence_profile`), 5 (`delete_profile`) using
  real Identity/Profile calls. Remaining steps are added in later milestones.
- Test hooks for pause/fail/restart; tests use controlled clock for leases/backoff.
- CLI `request`, `status` minimal implementation (or test client) for acceptance.

**Acceptance:** duplicate idempotency key returns same request ID; stopping/restarting the
orchestrator (or expiring a lease) resumes a non-terminal request without duplicate
effects.

### M3 — Orders anonymize + retain (complete)

**ADR:** [004](adr/004-deletion-semantics.md) · **Depends on:** M2

- Orders write endpoints (customer, order), fence/erase/attestation, fence-write helper.
- Orchestrator adds steps 3 (`fence_orders`), 6 (`anonymize_orders`).
- Tests for PII removal, financial invariants, FK/reference integrity, `anonymized_at`
  retry guard, 409 after fence.

**Acceptance:** after deletion orders are anonymized, financial count/sum unchanged,
retained records exist, residual PII 0; retrying erase does not mutate twice.

### M4 — Search source, outbox, worker, derived index (complete)

**ADR:** [005](adr/005-derived-search-index.md) · **Depends on:** M3

- Search source endpoints, index handlers, worker loop, attestation.
- Orchestrator adds steps 4 (`fence_search`), 7 (`evict_search`).
- Tests: stale upsert paused then evict; redelivery; source write fence; outbox metadata
  contains no PII; convergence via attestation.
- Optional `GET /v1/search` for demo.

**Acceptance:** delete user → source/outbox/index converge to 0 residual; a deliberately
delayed stale upsert cannot resurrect a document.

### M5 — Keys, ledger, encrypted backup/restore (complete)

**ADR:** [006](adr/006-scoped-key-revocation.md) · **Depends on:** M4 (can be developed
alongside with orchestrator step added when ready)

- Keys service: KEK wrap/unwrap, user_keys, ledger append/verify/truncate/reconcile,
  mutex-serialized operations, endpoints.
- Orchestrator adds step 8 (`revoke_keys`).
- BlobStore local implementation, backup helper, CLI backup create/restore, key DB
  backup/restore scripts, local secret generation.
- Tests from §8.2 for keys/restore.

**Acceptance:** delete user → unwrap and get-or-create fail; restore key DB from backup
still fails (ledger intact); old wrapped DEK/key_id still fails; torn EOF recovered.

### M6 — Verifier, evidence, offline CLI (complete)

**ADR:** [007](adr/007-signed-evidence.md) · **Depends on:** M5

- Verifier service: manifest load/hash, attestation calls, bounded wait, payload build,
  Ed25519 sign, endpoint.
- Orchestrator adds step 9 (`verify_and_sign`), stores raw envelope; evidence endpoint.
- `internal/evidence` verification helpers; `luthen report`, `luthen verify`; trusted key
  file handling; local signing key/pepper generation.
- Full 9-step saga runnable end-to-end.
- Tests: tamper failure, manifest mismatch, missing service, no PII/raw user ID in report,
  exact-bytes signing, no evidence on failed verification.

**Acceptance:** `luthen verify --report report.json --trusted-key ... --manifest ...`
passes; tampering fails; report states scope/limitations; seeded PII absent.

### M7 — Demo, randomized correctness harness, polish (complete)

**ADR:** [008](adr/008-deterministic-testing.md) · **Depends on:** M6

- `internal/testutil` randomized harness, `make correctness` (default 1,000).
- `scripts/demo.sh` one-command demo; `make demo`.
- README polish with actual verified commands/output, updated architecture/implementation
  if code changed, `docs/future-work.md` check, final docs pass.
- Optional small CI workflow if it stays lightweight (`go test`, `go vet`; integration/
  correctness documented).
- Resume bullets based only on measured results actually produced. Do not invent metrics.

**Acceptance:** one-command demo: seed → delete → show steps → show/verify report →
tamper fails → restore key DB → decrypt fails; 1,000 correctness scenarios pass.

## 10. Local development and recovery notes

- `make up` builds one image and starts Compose; first run creates Postgres roles/DBs via
  init script. If `scripts/postgres-init.sh` changes, reset the volume explicitly (e.g.,
  `docker compose down -v`) — this destroys local data only.
- M0 topology detail: Compose runs a one-shot `migrate` service after Postgres is healthy,
  and app services wait for it via `service_completed_successfully`, so `make up` on a
  clean volume applies migrations before `/readyz` schema checks. `make migrate` runs the
  same service again and is a no-op when current. Service and Postgres ports bind to
  `127.0.0.1` on a private Compose bridge network; `ledger` and `blobs` are named volumes
  separate from `pgdata`.
- `make seed` is a destructive **local demo** reset. It may delete/reset the synthetic demo
  user's fixture rows (including fence/tombstone rows for that UUID) so the demo can be
  replayed. It is not part of deletion semantics and must never run against non-demo data.
- Migrations are applied per DB with `schema_migrations`; rerunning is a no-op. Services
  should fail readiness if their schema is missing rather than serving 500s silently (check
  a known table in `/readyz` if cheap).
- Key DB restore scripts are demo/test tools, not production backup automation. They must
  leave the `ledger` volume untouched and restart keys so startup reconciliation runs.
- No service should log request bodies with PII or DEKs. Tests for evidence/PII should
  assert on generated report bytes, not just parsed structs.

## 11. Open details for M0 and beyond

These are intentionally left to the milestone that needs them; decide, test, and record in
the implementation guide when implemented:

- Exact retry/lease/verify-wait defaults (env-overridable; pick values that make local
  acceptance quick and tests controllable).
- [Decided in M6] Local verifier signing key file is base64 of the 32-byte Ed25519 seed
  plus a trailing newline (mode 0600); the public trusted-key file is
  `{"key_id":"...","public_key_b64":"<32-byte public key>"}`. `make keys` (`make up` runs it)
  creates both under gitignored `secrets/` and stores `VERIFIER_SUBJECT_PEPPER_B64` in
  `.env`. Verifier `VERIFY_WAIT` defaults to 5s, poll interval 200ms, per-call timeout 2s.
- [Decided in M0] `/readyz` pings the service DB(s) and checks that a known schema table
  exists (`tombstones`, `profiles`, `orders`, `documents` in both search DBs,
  `deletion_requests`, `user_keys`); keys also checks ledger readability. Missing schema
  returns `503`.
- CLI packaging inside Compose (`docker compose run --rm luthen ...`) vs host binary;
  Make targets should hide the difference for the demo.

Everything else in this guide is a locked implementation decision unless an ADR is
superseded.
