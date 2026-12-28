#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
ORDERS_URL="${ORDERS_URL:-http://127.0.0.1:8083}"
DEMO_USER_ID="11111111-1111-4111-8111-111111111111"
KEY="m3-acceptance-$(cat /proc/sys/kernel/random/uuid)"
REQUEST_ID=""

TMP_DIR="$(mktemp -d)"
BODY_FILE="${TMP_DIR}/body.json"

cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

http_call() {
  local base="$1"
  local method="$2"
  local path="$3"
  local data="${4:-}"
  local header="${5:-}"
  local args=(-sS -o "$BODY_FILE" -w '%{http_code}' -X "$method")
  if [ -n "$header" ]; then
    args+=(-H "$header")
  fi
  if [ -n "$data" ]; then
    args+=(-H 'Content-Type: application/json' -d "$data")
  fi
  STATUS="$(curl "${args[@]}" "${base}${path}")"
}

expect_status() {
  local want="$1"
  local label="$2"
  if [ "$STATUS" != "$want" ]; then
    echo "acceptance-m3: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  shift 2
  if ! jq -e "$@" "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m3: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

fail() {
  echo "acceptance-m3: $*" >&2
  exit 1
}

orders_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d orders -c "$1"
}

./scripts/seed.sh >/dev/null

# Snapshot the retained financial state before the deletion request.
FINANCIAL_BEFORE="$(orders_sql "
SELECT count(*)::text || '|' || coalesce(sum(amount_cents), 0)::text || '|' ||
       coalesce(string_agg(
         id::text || ':' || customer_id::text || ':' || amount_cents::text || ':' ||
         currency::text || ':' || status::text || ':' || created_at::text,
         ',' ORDER BY id
       ), '')
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$FINANCIAL_BEFORE" != "2|6799|22222222-2222-4222-8222-222222222221:${DEMO_USER_ID}:2599:USD:paid:2026-01-02 00:00:00+00,22222222-2222-4222-8222-222222222222:${DEMO_USER_ID}:4200:EUR:shipped:2026-01-03 00:00:00+00" ]; then
  fail "unexpected seeded financial snapshot: ${FINANCIAL_BEFORE}"
fi
CUSTOMER_CREATED_BEFORE="$(orders_sql "
SELECT created_at::text FROM customers WHERE user_id = '${DEMO_USER_ID}'")"
if [ -z "$CUSTOMER_CREATED_BEFORE" ]; then
  fail "seeded customer row is missing"
fi

# Pre-deletion attestation reports the seeded identifying rows.
http_call "$ORDERS_URL" GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
expect_status 200 "seeded orders attestation"
expect_json '.service == "orders" and .residual_pii == 3 and .retained_records == 2 and .broken_references == 0' \
  "seeded orders residual counts"

# Start the deletion request; it runs all nine registered steps.
http_call "$ORCHESTRATOR_URL" POST "/v1/deletion-requests" \
  "{\"user_id\":\"${DEMO_USER_ID}\"}" "Idempotency-Key: ${KEY}"
expect_status 202 "create deletion request"
REQUEST_ID="$(jq -r '.request_id' "$BODY_FILE")"
if ! [[ "$REQUEST_ID" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
  fail "create deletion request returned invalid request_id: ${REQUEST_ID}"
fi

deadline=$((SECONDS + 60))
while true; do
  http_call "$ORCHESTRATOR_URL" GET "/v1/deletion-requests/${REQUEST_ID}"
  expect_status 200 "poll request status"
  STATUS_VALUE="$(jq -r '.status' "$BODY_FILE")"
  if [ "$STATUS_VALUE" = "completed" ] || [ "$STATUS_VALUE" = "failed" ]; then
    break
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "timed out waiting for request ${REQUEST_ID}; last status: ${STATUS_VALUE}"
  fi
  sleep 0.2
done

expect_status 200 "completed request status"
expect_json '.status == "completed" and .tombstone_epoch == 1 and .last_error == null and .completed_at != null' \
  "completed request fields"
expect_json '.steps | length == 9' "registered step count"
expect_json '[.steps[] | {name, position, status}] == [
  {"name":"tombstone_identity","position":1,"status":"done"},
  {"name":"fence_profile","position":2,"status":"done"},
  {"name":"fence_orders","position":3,"status":"done"},
  {"name":"fence_search","position":4,"status":"done"},
  {"name":"delete_profile","position":5,"status":"done"},
  {"name":"anonymize_orders","position":6,"status":"done"},
  {"name":"evict_search","position":7,"status":"done"},
  {"name":"revoke_keys","position":8,"status":"done"},
  {"name":"verify_and_sign","position":9,"status":"done"}
]' "registered step order and status"

# Orders financial rows are retained unchanged.
FINANCIAL_AFTER="$(orders_sql "
SELECT count(*)::text || '|' || coalesce(sum(amount_cents), 0)::text || '|' ||
       coalesce(string_agg(
         id::text || ':' || customer_id::text || ':' || amount_cents::text || ':' ||
         currency::text || ':' || status::text || ':' || created_at::text,
         ',' ORDER BY id
       ), '')
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$FINANCIAL_AFTER" != "$FINANCIAL_BEFORE" ]; then
  fail "financial fields changed: before=${FINANCIAL_BEFORE}; after=${FINANCIAL_AFTER}"
fi
CUSTOMER_ROWS="$(orders_sql "
SELECT count(*) FROM customers WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$CUSTOMER_ROWS" != "1" ]; then
  fail "customer row was not retained: count=${CUSTOMER_ROWS}"
fi
CUSTOMER_CREATED_AFTER="$(orders_sql "
SELECT created_at::text FROM customers WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$CUSTOMER_CREATED_AFTER" != "$CUSTOMER_CREATED_BEFORE" ]; then
  fail "customer created_at changed: before=${CUSTOMER_CREATED_BEFORE}; after=${CUSTOMER_CREATED_AFTER}"
fi

# All direct identifiers and shipping PII are nulled.
CUSTOMER_PII="$(orders_sql "
SELECT
  (email IS NULL)::text || '|' ||
  (full_name IS NULL)::text || '|' ||
  (phone IS NULL)::text || '|' ||
  (anonymized_at IS NOT NULL)::text || '|' ||
  coalesce(anonymized_at::text, '')
FROM customers
WHERE user_id = '${DEMO_USER_ID}'")"
if [ "${CUSTOMER_PII%%|*}" != "true" ]; then
  fail "customer PII columns were not all nulled: ${CUSTOMER_PII}"
fi
IFS='|' read -r PII_EMAIL_NULL PII_NAME_NULL PII_PHONE_NULL ANONYMIZED_SET ANONYMIZED_AT <<< "$CUSTOMER_PII"
if [ "$PII_EMAIL_NULL|$PII_NAME_NULL|$PII_PHONE_NULL|$ANONYMIZED_SET" != "true|true|true|true" ] ||
   [ -z "$ANONYMIZED_AT" ]; then
  fail "customer anonymization state unexpected: ${CUSTOMER_PII}"
fi

ORDER_PII="$(orders_sql "
SELECT count(*)::text || '|' ||
       count(*) FILTER (WHERE shipping_name IS NULL AND shipping_address IS NULL)::text
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$ORDER_PII" != "2|2" ]; then
  fail "order shipping PII was not fully nulled: ${ORDER_PII}"
fi
BROKEN_FK="$(orders_sql "
SELECT count(*) FROM orders o
WHERE o.customer_id = '${DEMO_USER_ID}'
  AND NOT EXISTS (SELECT 1 FROM customers c WHERE c.user_id = o.customer_id)")"
if [ "$BROKEN_FK" != "0" ]; then
  fail "retained orders have ${BROKEN_FK} broken customer references"
fi
FENCE_ROW="$(orders_sql "
SELECT status || ':' || epoch::text FROM user_fence WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$FENCE_ROW" != "fenced:1" ]; then
  fail "orders fence row = ${FENCE_ROW}, want fenced:1"
fi

# Attestation reports zero residual PII while retention is intact.
http_call "$ORDERS_URL" GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
expect_status 200 "post-anonymize orders attestation"
expect_json '.service == "orders" and .residual_pii == 0 and .retained_records == 2 and .broken_references == 0 and .checked_at != null' \
  "post-anonymize residual counts"

# Erase retry is a no-op: anonymized_at and financial fields stay identical.
http_call "$ORDERS_URL" POST "/internal/v1/users/${DEMO_USER_ID}/erase" \
  "{\"request_id\":\"${REQUEST_ID}\",\"epoch\":1}"
expect_status 200 "erase retry"
expect_json '.anonymized == true and .retained_records == 2' "erase retry response"

ANONYMIZED_AT_AFTER_RETRY="$(orders_sql "
SELECT anonymized_at::text FROM customers WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$ANONYMIZED_AT_AFTER_RETRY" != "$ANONYMIZED_AT" ]; then
  fail "erase retry rewrote anonymized_at: before=${ANONYMIZED_AT}; after=${ANONYMIZED_AT_AFTER_RETRY}"
fi
FINANCIAL_AFTER_RETRY="$(orders_sql "
SELECT count(*)::text || '|' || coalesce(sum(amount_cents), 0)::text || '|' ||
       coalesce(string_agg(
         id::text || ':' || customer_id::text || ':' || amount_cents::text || ':' ||
         currency::text || ':' || status::text || ':' || created_at::text,
         ',' ORDER BY id
       ), '')
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$FINANCIAL_AFTER_RETRY" != "$FINANCIAL_BEFORE" ]; then
  fail "erase retry changed financial fields: ${FINANCIAL_AFTER_RETRY}"
fi
CUSTOMER_PII_AFTER_RETRY="$(orders_sql "
SELECT
  (email IS NULL)::text || '|' ||
  (full_name IS NULL)::text || '|' ||
  (phone IS NULL)::text || '|' ||
  (anonymized_at IS NOT NULL)::text
FROM customers
WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$CUSTOMER_PII_AFTER_RETRY" != "true|true|true|true" ]; then
  fail "erase retry left customer state unexpected: ${CUSTOMER_PII_AFTER_RETRY}"
fi

# Post-fence writes are rejected and do not mutate retained rows.
http_call "$ORDERS_URL" PUT "/v1/customers/${DEMO_USER_ID}" \
  '{"email":"blocked@example.test","full_name":"Blocked Customer","phone":"+1-555-0199"}'
expect_status 409 "post-fence customer write"
expect_json '.error.code == "fenced"' "post-fence customer write code"

http_call "$ORDERS_URL" POST "/v1/orders" \
  "{\"customer_id\":\"${DEMO_USER_ID}\",\"amount_cents\":9999,\"currency\":\"USD\",\"status\":\"paid\",\"shipping_name\":\"Blocked\",\"shipping_address\":\"Blocked\"}"
expect_status 409 "post-fence order write"
expect_json '.error.code == "fenced"' "post-fence order write code"

FINANCIAL_FINAL="$(orders_sql "
SELECT count(*)::text || '|' || coalesce(sum(amount_cents), 0)::text || '|' ||
       coalesce(string_agg(
         id::text || ':' || customer_id::text || ':' || amount_cents::text || ':' ||
         currency::text || ':' || status::text || ':' || created_at::text,
         ',' ORDER BY id
       ), '')
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$FINANCIAL_FINAL" != "$FINANCIAL_BEFORE" ]; then
  fail "post-fence writes changed financial fields: ${FINANCIAL_FINAL}"
fi
FINAL_PII="$(orders_sql "
SELECT count(*)::text || '|' || count(*) FILTER (WHERE shipping_name IS NULL AND shipping_address IS NULL)::text
FROM orders
WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$FINAL_PII" != "2|2" ]; then
  fail "post-fence writes changed order shipping state: ${FINAL_PII}"
fi
FINAL_CUSTOMER_PII="$(orders_sql "
SELECT (email IS NULL)::text || '|' || (full_name IS NULL)::text || '|' || (phone IS NULL)::text
FROM customers
WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$FINAL_CUSTOMER_PII" != "true|true|true" ]; then
  fail "post-fence writes changed customer PII state: ${FINAL_CUSTOMER_PII}"
fi

http_call "$ORDERS_URL" GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
expect_status 200 "final orders attestation"
expect_json '.service == "orders" and .residual_pii == 0 and .retained_records == 2 and .broken_references == 0' \
  "final residual counts"

echo "acceptance-m3: orders anonymization, retention, and idempotent retry passed (request ${REQUEST_ID})"
