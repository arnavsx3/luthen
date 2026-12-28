#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
SEARCH_URL="${SEARCH_URL:-http://127.0.0.1:8084}"
DEMO_USER_ID="11111111-1111-4111-8111-111111111111"
DOC_1_ID="33333333-3333-4333-8333-333333333331"
KEY="m4-acceptance-$(cat /proc/sys/kernel/random/uuid)"
STALE_DOC_ID="$(cat /proc/sys/kernel/random/uuid)"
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
    echo "acceptance-m4: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  shift 2
  if ! jq -e "$@" "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m4: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

fail() {
  echo "acceptance-m4: $*" >&2
  exit 1
}

search_source_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d search_source -c "$1"
}

search_index_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d search_index -c "$1"
}

wait_search_attestation() {
  local label="$1"
  local filter="$2"
  local deadline=$((SECONDS + 30))
  while true; do
    http_call "$SEARCH_URL" GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
    if [ "$STATUS" = "200" ] && jq -e "$filter" "$BODY_FILE" >/dev/null 2>&1; then
      return 0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      fail "timed out waiting for ${label}: status=${STATUS} body=$(cat "$BODY_FILE")"
    fi
    sleep 0.2
  done
}

./scripts/seed.sh >/dev/null

# Source and derived fixtures start clean, the worker drains seeded events, and
# the outbox contains metadata only.
wait_search_attestation "seeded search convergence" \
  '.service == "search" and .source_residual_docs == 2 and .derived_residual_docs == 2 and .residual_pii == 4 and .outbox_pending == 0 and .index_lag_ms == 0 and .checked_at != null'

OUTBOX_CONTENT_COLUMNS="$(search_source_sql "
SELECT count(*) FROM information_schema.columns
WHERE table_schema = 'public' AND table_name = 'outbox'
  AND column_name IN ('title', 'body')")"
if [ "$OUTBOX_CONTENT_COLUMNS" != "0" ]; then
  fail "search_source.outbox has content columns: ${OUTBOX_CONTENT_COLUMNS}"
fi
OUTBOX_PII="$(search_source_sql "
SELECT coalesce(bool_or(row_to_json(o)::text ~* 'Synthetic demo note|Synthetic search document'), false)
FROM outbox o WHERE o.user_id = '${DEMO_USER_ID}'")"
if [ "$OUTBOX_PII" != "f" ]; then
  fail "search_source.outbox leaked document content"
fi

http_call "$SEARCH_URL" GET "/v1/search?q=synthetic+demo+note"
expect_status 200 "seeded search query"
expect_json '[.results[] | select(.user_id == $user)] | length == 2' "seeded derived results" \
  --arg user "$DEMO_USER_ID"

# Run the full deletion request: steps 4 (fence_search) and 7 (evict_search)
# execute against the real Search service.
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

# Source is cleaned synchronously by evict_search; the worker converges the
# derived index and clears pending outbox events.
wait_search_attestation "post-deletion search convergence" \
  '.service == "search" and .residual_pii == 0 and .source_residual_docs == 0 and .derived_residual_docs == 0 and .outbox_pending == 0 and .index_lag_ms == 0 and .checked_at != null'
expect_json '.service == "search" and .residual_pii == 0 and .source_residual_docs == 0 and .derived_residual_docs == 0 and .outbox_pending == 0 and .index_lag_ms == 0' \
  "final search attestation fields"

SOURCE_DOCS="$(search_source_sql "
SELECT count(*) FROM documents WHERE user_id = '${DEMO_USER_ID}'")"
SOURCE_FENCE="$(search_source_sql "
SELECT status || ':' || epoch::text FROM user_fence WHERE user_id = '${DEMO_USER_ID}'")"
EVICT_EVENTS="$(search_source_sql "
SELECT count(*) FROM outbox WHERE user_id = '${DEMO_USER_ID}' AND op = 'evict' AND epoch = 1")"
DERIVED_DOCS="$(search_index_sql "
SELECT count(*) FROM documents WHERE user_id = '${DEMO_USER_ID}'")"
DERIVED_FENCE="$(search_index_sql "
SELECT status || ':' || epoch::text FROM derived_user_fence WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$SOURCE_DOCS" != "0" ] || [ "$SOURCE_FENCE" != "fenced:1" ] ||
   [ "$EVICT_EVENTS" != "1" ] || [ "$DERIVED_DOCS" != "0" ] || [ "$DERIVED_FENCE" != "fenced:1" ]; then
  fail "unexpected search state: source_docs=${SOURCE_DOCS} source_fence=${SOURCE_FENCE} evict_events=${EVICT_EVENTS} derived_docs=${DERIVED_DOCS} derived_fence=${DERIVED_FENCE}"
fi

http_call "$SEARCH_URL" GET "/v1/search?q=synthetic+demo+note"
expect_status 200 "search query after deletion"
expect_json '[.results[] | select(.user_id == $user)] | length == 0' "evicted derived results" \
  --arg user "$DEMO_USER_ID"

# Post-fence document writes are rejected without adding documents or events.
OUTBOX_BEFORE="$(search_source_sql "
SELECT count(*) FROM outbox WHERE user_id = '${DEMO_USER_ID}'")"
http_call "$SEARCH_URL" PUT "/v1/users/${DEMO_USER_ID}/documents/${DOC_1_ID}" \
  '{"title":"Blocked post-fence note","body":"Blocked synthetic body"}'
expect_status 409 "post-fence document write"
expect_json '.error.code == "fenced"' "post-fence document write code"
SOURCE_DOCS_AFTER="$(search_source_sql "
SELECT count(*) FROM documents WHERE user_id = '${DEMO_USER_ID}'")"
OUTBOX_AFTER="$(search_source_sql "
SELECT count(*) FROM outbox WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$SOURCE_DOCS_AFTER" != "0" ] || [ "$OUTBOX_AFTER" != "$OUTBOX_BEFORE" ]; then
  fail "post-fence write mutated search state: docs=${SOURCE_DOCS_AFTER} outbox before=${OUTBOX_BEFORE} after=${OUTBOX_AFTER}"
fi

# Erase retry deletes nothing new and does not enqueue a duplicate evict event.
http_call "$SEARCH_URL" POST "/internal/v1/users/${DEMO_USER_ID}/erase" \
  "{\"request_id\":\"${REQUEST_ID}\",\"epoch\":1}"
expect_status 200 "erase retry"
expect_json '.deleted_source_docs == 0' "erase retry response"
EVICT_EVENTS_AFTER_RETRY="$(search_source_sql "
SELECT count(*) FROM outbox WHERE user_id = '${DEMO_USER_ID}' AND op = 'evict' AND epoch = 1")"
if [ "$EVICT_EVENTS_AFTER_RETRY" != "1" ]; then
  fail "erase retry enqueued duplicate evict events: ${EVICT_EVENTS_AFTER_RETRY}"
fi

# Simulate a deliberately delayed pre-fence upsert arriving after eviction.
# The derived fence in search_index must drop it instead of resurrecting a doc.
search_source_sql "
BEGIN;
INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
VALUES ('${DEMO_USER_ID}', '${STALE_DOC_ID}', 'Delayed stale note', 'Delayed stale body', 1, now());
INSERT INTO outbox (user_id, doc_id, op, epoch, created_at)
VALUES ('${DEMO_USER_ID}', '${STALE_DOC_ID}', 'upsert', 0, now() - interval '1 second');
COMMIT;" >/dev/null

deadline=$((SECONDS + 30))
while true; do
  STALE_PENDING="$(search_source_sql "
SELECT count(*) FROM outbox
WHERE user_id = '${DEMO_USER_ID}' AND doc_id = '${STALE_DOC_ID}' AND processed_at IS NULL")"
  if [ "$STALE_PENDING" = "0" ]; then
    break
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "timed out waiting for stale upsert event to be processed"
  fi
  sleep 0.2
done

STALE_EVENT_STATE="$(search_source_sql "
SELECT (processed_at IS NOT NULL)::text || '|' || coalesce(last_error, '')
FROM outbox
WHERE user_id = '${DEMO_USER_ID}' AND doc_id = '${STALE_DOC_ID}'
ORDER BY id DESC LIMIT 1")"
if [ "$STALE_EVENT_STATE" != "true|" ]; then
  fail "stale upsert event did not process cleanly: ${STALE_EVENT_STATE}"
fi

DERIVED_DOCS_AFTER_STALE="$(search_index_sql "
SELECT count(*) FROM documents WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$DERIVED_DOCS_AFTER_STALE" != "0" ]; then
  fail "delayed stale upsert resurrected ${DERIVED_DOCS_AFTER_STALE} derived docs"
fi
http_call "$SEARCH_URL" GET "/v1/search?q=delayed+stale+note"
expect_status 200 "search query after stale upsert"
expect_json '[.results[] | select(.user_id == $user)] | length == 0' "stale upsert did not resurrect" \
  --arg user "$DEMO_USER_ID"

# Remove the synthetic stale source fixture and confirm convergence again.
search_source_sql "
DELETE FROM documents WHERE user_id = '${DEMO_USER_ID}' AND doc_id = '${STALE_DOC_ID}'" >/dev/null
wait_search_attestation "convergence after stale upsert" \
  '.residual_pii == 0 and .source_residual_docs == 0 and .derived_residual_docs == 0 and .outbox_pending == 0 and .index_lag_ms == 0'

OUTBOX_PII_FINAL="$(search_source_sql "
SELECT coalesce(bool_or(row_to_json(o)::text ~* 'Synthetic demo note|Synthetic search document|Delayed stale'), false)
FROM outbox o WHERE o.user_id = '${DEMO_USER_ID}'")"
if [ "$OUTBOX_PII_FINAL" != "f" ]; then
  fail "search_source.outbox retained document content after deletion"
fi
FINAL_SOURCE_DOCS="$(search_source_sql "
SELECT count(*) FROM documents WHERE user_id = '${DEMO_USER_ID}'")"
FINAL_DERIVED_FENCE="$(search_index_sql "
SELECT status || ':' || epoch::text FROM derived_user_fence WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$FINAL_SOURCE_DOCS" != "0" ] || [ "$FINAL_DERIVED_FENCE" != "fenced:1" ]; then
  fail "final search state unexpected: source_docs=${FINAL_SOURCE_DOCS} derived_fence=${FINAL_DERIVED_FENCE}"
fi

echo "acceptance-m4: search source, outbox, derived index, and stale-upsert rejection passed (request ${REQUEST_ID})"
