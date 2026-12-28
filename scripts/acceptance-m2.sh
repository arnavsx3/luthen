#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
IDENTITY_URL="${IDENTITY_URL:-http://127.0.0.1:8081}"
PROFILE_URL="${PROFILE_URL:-http://127.0.0.1:8082}"
DEMO_USER_ID="11111111-1111-4111-8111-111111111111"
KEY="m2-acceptance-$(cat /proc/sys/kernel/random/uuid)"
REQUEST_ID=""
IDENTITY_STOPPED=0
ORCHESTRATOR_STOPPED=0

TMP_DIR="$(mktemp -d)"
BODY_FILE="${TMP_DIR}/body.json"
CLI_ERR="${TMP_DIR}/cli.err"
STATUS_OUT="${TMP_DIR}/status.out"

cleanup() {
  local code=$?
  if [ "$IDENTITY_STOPPED" = "1" ]; then
    docker compose start identity >/dev/null 2>&1 || true
  fi
  if [ "$ORCHESTRATOR_STOPPED" = "1" ]; then
    docker compose start orchestrator >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR"
  exit "$code"
}
trap cleanup EXIT

compose_stop() {
  local service="$1"
  if ! docker compose stop "$service" >/dev/null 2>&1; then
    fail "failed to stop ${service}"
  fi
}

compose_start() {
  local service="$1"
  if ! docker compose up -d --no-deps "$service" >/dev/null 2>&1; then
    fail "failed to start ${service}"
  fi
}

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
    echo "acceptance-m2: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  shift 2
  if ! jq -e "$@" "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m2: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

cli() {
  docker compose run --rm -T --no-deps luthen /app/bin/luthen "$@"
}

wait_ready() {
  local label="$1"
  local url="$2"
  local deadline=$((SECONDS + 30))
  while [ "$SECONDS" -lt "$deadline" ]; do
    if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "acceptance-m2: timed out waiting for ${label} at ${url}" >&2
  exit 1
}

fail() {
  echo "acceptance-m2: $*" >&2
  exit 1
}

./scripts/seed.sh >/dev/null

http_call "$PROFILE_URL" GET "/v1/profiles/${DEMO_USER_ID}"
expect_status 200 "seeded profile before request"
expect_json '.email == "demo.user@example.test"' "seeded profile fixture"

# Force the first attempt to fail so the request stays non-terminal while we
# stop and restart the orchestrator.
compose_stop identity
IDENTITY_STOPPED=1

if ! REQUEST_ID="$(cli request --user "$DEMO_USER_ID" --idempotency-key "$KEY" 2>"$CLI_ERR")"; then
  cat "$CLI_ERR" >&2
  fail "CLI request failed"
fi
if ! [[ "$REQUEST_ID" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
  fail "CLI printed an invalid request ID: ${REQUEST_ID}"
fi

# Duplicate idempotency key returns the same request ID.
http_call "$ORCHESTRATOR_URL" POST "/v1/deletion-requests" \
  "{\"user_id\":\"${DEMO_USER_ID}\"}" "Idempotency-Key: ${KEY}"
expect_status 202 "duplicate idempotency key"
expect_json '.request_id == $id' "duplicate request ID" --arg id "$REQUEST_ID"

# Stop the orchestrator with the request still non-terminal.
compose_stop orchestrator
ORCHESTRATOR_STOPPED=1

DB_STATUS="$(docker compose exec -T postgres psql -X -A -t -U postgres -d orchestrator \
  -c "SELECT status FROM deletion_requests WHERE request_id = '${REQUEST_ID}'")"
if [ "$DB_STATUS" != "pending" ] && [ "$DB_STATUS" != "running" ]; then
  fail "request was not non-terminal while orchestrator was stopped: status=${DB_STATUS}"
fi

compose_start identity
IDENTITY_STOPPED=0
wait_ready "identity" "${IDENTITY_URL}/readyz"

# Restart the orchestrator; durable state must resume and finish the request.
compose_start orchestrator
ORCHESTRATOR_STOPPED=0
wait_ready "orchestrator" "${ORCHESTRATOR_URL}/readyz"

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
expect_json '.status == "completed" and .tombstone_epoch == 1 and .last_error == null and .completed_at != null and .evidence_available == true' \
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

# Evidence is available and returned as a signed envelope.
http_call "$ORCHESTRATOR_URL" GET "/v1/deletion-requests/${REQUEST_ID}/evidence"
expect_status 200 "evidence report"
expect_json '.payload_b64 != null and .signature_b64 != null and .key_id != null' \
  "evidence envelope fields"

# A duplicate key still resolves to the same completed request.
http_call "$ORCHESTRATOR_URL" POST "/v1/deletion-requests" \
  "{\"user_id\":\"${DEMO_USER_ID}\"}" "Idempotency-Key: ${KEY}"
expect_status 202 "duplicate idempotency key after completion"
expect_json '.request_id == $id and .status == "completed"' "duplicate completed request" \
  --arg id "$REQUEST_ID"

# Real Identity and Profile effects landed exactly once.
http_call "$IDENTITY_URL" GET "/internal/v1/tombstones/${DEMO_USER_ID}"
expect_status 200 "identity tombstone"
expect_json '.user_id == $user and .epoch == 1' "identity tombstone epoch" \
  --arg user "$DEMO_USER_ID"

http_call "$PROFILE_URL" GET "/v1/profiles/${DEMO_USER_ID}"
expect_status 404 "profile after erase"
expect_json '.error.code == "not_found"' "profile not found code"

TOMBSTONES="$(docker compose exec -T postgres psql -X -A -t -U postgres -d identity \
  -c "SELECT count(*) FROM tombstones WHERE user_id = '${DEMO_USER_ID}'")"
PROFILES="$(docker compose exec -T postgres psql -X -A -t -U postgres -d profile \
  -c "SELECT count(*) FROM profiles WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$TOMBSTONES" != "1" ] || [ "$PROFILES" != "0" ]; then
  fail "unexpected effects: tombstones=${TOMBSTONES} profiles=${PROFILES}"
fi

# CLI status renders the persisted state.
if ! cli status --request "$REQUEST_ID" >"$STATUS_OUT" 2>"$CLI_ERR"; then
  cat "$CLI_ERR" >&2
  fail "CLI status failed"
fi
if ! grep -q '^status completed$' "$STATUS_OUT" ||
   ! grep -q '^tombstone_epoch 1$' "$STATUS_OUT" ||
   ! grep -q 'tombstone_identity done' "$STATUS_OUT" ||
   ! grep -q 'fence_profile done' "$STATUS_OUT" ||
   ! grep -q 'fence_search done' "$STATUS_OUT" ||
   ! grep -q 'delete_profile done' "$STATUS_OUT" ||
   ! grep -q 'evict_search done' "$STATUS_OUT" ||
   ! grep -q 'revoke_keys done' "$STATUS_OUT" ||
   ! grep -q 'verify_and_sign done' "$STATUS_OUT"; then
  cat "$STATUS_OUT" >&2
  fail "CLI status did not render completed steps"
fi

echo "acceptance-m2: idempotency and restart recovery passed (request ${REQUEST_ID})"
