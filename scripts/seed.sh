#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if ! docker compose ps --status running --services | grep -qx postgres; then
  echo "seed: postgres is not running; run 'make up' first" >&2
  exit 1
fi

DEMO_USER_ID="${DEMO_USER_ID:-11111111-1111-4111-8111-111111111111}"
ORDER_1_ID="${ORDER_1_ID:-22222222-2222-4222-8222-222222222221}"
ORDER_2_ID="${ORDER_2_ID:-22222222-2222-4222-8222-222222222222}"
DOC_1_ID="${DOC_1_ID:-33333333-3333-4333-8333-333333333331}"
DOC_2_ID="${DOC_2_ID:-33333333-3333-4333-8333-333333333332}"
for uuid in "$DEMO_USER_ID" "$ORDER_1_ID" "$ORDER_2_ID" "$DOC_1_ID" "$DOC_2_ID"; do
  if ! [[ "$uuid" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
    echo "seed: fixture IDs must be lowercase UUIDs" >&2
    exit 2
  fi
done

run_sql() {
  local db="$1"
  docker compose exec -T postgres psql -X -v ON_ERROR_STOP=1 -U postgres -d "$db"
}

# Identity: reset the demo user's fence/session/tombstone state.
run_sql identity <<SQL
BEGIN;
DELETE FROM sessions WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM tombstones WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM user_fence WHERE user_id = '${DEMO_USER_ID}';
INSERT INTO user_fence (user_id, epoch, status)
VALUES ('${DEMO_USER_ID}', 0, 'active');
COMMIT;
SQL

# Profile: active fence and a clearly synthetic profile.
run_sql profile <<SQL
BEGIN;
DELETE FROM profiles WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM user_fence WHERE user_id = '${DEMO_USER_ID}';
INSERT INTO user_fence (user_id, epoch, status)
VALUES ('${DEMO_USER_ID}', 0, 'active');
INSERT INTO profiles (user_id, email, full_name, bio, created_at, updated_at)
VALUES (
  '${DEMO_USER_ID}',
  'demo.user@example.test',
  'Dana Demo',
  'Synthetic demo profile for Luthen.',
  '2026-01-01T00:00:00Z',
  '2026-01-01T00:00:00Z'
);
COMMIT;
SQL

# Orders: active fence, one synthetic customer, and two retained orders.
run_sql orders <<SQL
BEGIN;
DELETE FROM orders WHERE customer_id = '${DEMO_USER_ID}';
DELETE FROM customers WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM user_fence WHERE user_id = '${DEMO_USER_ID}';
INSERT INTO user_fence (user_id, epoch, status)
VALUES ('${DEMO_USER_ID}', 0, 'active');
INSERT INTO customers (user_id, email, full_name, phone, anonymized_at, created_at)
VALUES (
  '${DEMO_USER_ID}',
  'demo.user@example.test',
  'Dana Demo',
  '+1-555-0100',
  NULL,
  '2026-01-01T00:00:00Z'
);
INSERT INTO orders (
  id, customer_id, amount_cents, currency, status,
  shipping_name, shipping_address, created_at
)
VALUES
  (
    '${ORDER_1_ID}', '${DEMO_USER_ID}', 2599, 'USD', 'paid',
    'Dana Demo', '100 Example Street, Testville', '2026-01-02T00:00:00Z'
  ),
  (
    '${ORDER_2_ID}', '${DEMO_USER_ID}', 4200, 'EUR', 'shipped',
    'Dana Demo', '100 Example Street, Testville', '2026-01-03T00:00:00Z'
  );
COMMIT;
SQL

# Search source: active fence, two documents, and metadata-only outbox events.
run_sql search_source <<SQL
BEGIN;
DELETE FROM outbox WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM documents WHERE user_id = '${DEMO_USER_ID}';
DELETE FROM user_fence WHERE user_id = '${DEMO_USER_ID}';
INSERT INTO user_fence (user_id, epoch, status)
VALUES ('${DEMO_USER_ID}', 0, 'active');
INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
VALUES
  (
    '${DEMO_USER_ID}', '${DOC_1_ID}',
    'Synthetic demo note one',
    'Synthetic search document one for the Luthen demo user.',
    1, '2026-01-04T00:00:00Z'
  ),
  (
    '${DEMO_USER_ID}', '${DOC_2_ID}',
    'Synthetic demo note two',
    'Synthetic search document two for the Luthen demo user.',
    1, '2026-01-05T00:00:00Z'
  );
INSERT INTO outbox (user_id, doc_id, op, epoch, created_at)
VALUES
  ('${DEMO_USER_ID}', '${DOC_1_ID}', 'upsert', 0, '2026-01-04T00:00:00Z'),
  ('${DEMO_USER_ID}', '${DOC_2_ID}', 'upsert', 0, '2026-01-05T00:00:00Z');
COMMIT;
SQL

# Search index: active derived fence and matching derived documents.
# Upserts keep the reset deterministic even if the running worker applies a
# seeded outbox upsert for this user between the source and index statements.
run_sql search_index <<SQL
BEGIN;
DELETE FROM documents WHERE user_id = '${DEMO_USER_ID}';
INSERT INTO derived_user_fence (user_id, epoch, status)
VALUES ('${DEMO_USER_ID}', 0, 'active')
ON CONFLICT (user_id) DO UPDATE
SET epoch = EXCLUDED.epoch, status = EXCLUDED.status, fenced_at = NULL;
INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
VALUES
  (
    '${DEMO_USER_ID}', '${DOC_1_ID}',
    'Synthetic demo note one',
    'Synthetic search document one for the Luthen demo user.',
    1, '2026-01-04T00:00:00Z'
  ),
  (
    '${DEMO_USER_ID}', '${DOC_2_ID}',
    'Synthetic demo note two',
    'Synthetic search document two for the Luthen demo user.',
    1, '2026-01-05T00:00:00Z'
  )
ON CONFLICT (user_id, doc_id) DO UPDATE
SET title = EXCLUDED.title,
    body = EXCLUDED.body,
    version = EXCLUDED.version,
    updated_at = EXCLUDED.updated_at;
COMMIT;
SQL

# Orchestrator: clear prior demo requests/steps/evidence for replayability.
run_sql orchestrator <<SQL
BEGIN;
DELETE FROM deletion_requests WHERE user_id = '${DEMO_USER_ID}';
COMMIT;
SQL

echo "seed: demo user ${DEMO_USER_ID} reset (profile, orders, search source/index)"
