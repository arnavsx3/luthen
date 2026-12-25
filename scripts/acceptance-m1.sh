#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

PROFILE_URL="${PROFILE_URL:-http://127.0.0.1:8082}"
DEMO_USER_ID="11111111-1111-4111-8111-111111111111"
REQUEST_ID="$(cat /proc/sys/kernel/random/uuid)"
BODY_FILE="$(mktemp)"
trap 'rm -f "$BODY_FILE"' EXIT

call() {
  local method="$1"
  local path="$2"
  local data="${3:-}"
  if [ -n "$data" ]; then
    STATUS="$(curl -sS -o "$BODY_FILE" -w '%{http_code}' \
      -X "$method" -H 'Content-Type: application/json' -d "$data" "${PROFILE_URL}${path}")"
  else
    STATUS="$(curl -sS -o "$BODY_FILE" -w '%{http_code}' \
      -X "$method" "${PROFILE_URL}${path}")"
  fi
}

expect_status() {
  local want="$1"
  local label="$2"
  if [ "$STATUS" != "$want" ]; then
    echo "acceptance-m1: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  if ! jq -e "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m1: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

./scripts/seed.sh

call GET "/v1/profiles/${DEMO_USER_ID}"
expect_status 200 "seeded profile read"
expect_json '.email == "demo.user@example.test"' "seeded profile fixture"

call PUT "/v1/profiles/${DEMO_USER_ID}" \
  '{"email":"demo.user+fence@example.test","full_name":"Dana Demo","bio":"pre-fence update"}'
expect_status 200 "pre-fence profile write"
expect_json '.user_id == "'"${DEMO_USER_ID}"'"' "pre-fence write response"

call POST "/internal/v1/users/${DEMO_USER_ID}/fence" \
  '{"epoch":1,"request_id":"'"${REQUEST_ID}"'"}'
expect_status 200 "install profile fence"
expect_json '.fenced == true and .epoch == 1' "fence response"

call PUT "/v1/profiles/${DEMO_USER_ID}" \
  '{"email":"post.fence@example.test","full_name":"Should Not Land"}'
expect_status 409 "post-fence profile write"
expect_json '.error.code == "fenced"' "post-fence rejection code"

call GET "/v1/profiles/${DEMO_USER_ID}"
expect_status 200 "profile read after rejected post-fence write"
expect_json '.email == "demo.user+fence@example.test"' "post-fence write was not applied"

call POST "/internal/v1/users/${DEMO_USER_ID}/erase" \
  '{"request_id":"'"${REQUEST_ID}"'","epoch":1}'
expect_status 200 "erase profile"
expect_json '.deleted_rows == 1 and .residual_pii == 0' "erase response"

call GET "/v1/profiles/${DEMO_USER_ID}"
expect_status 404 "profile after erase"
expect_json '.error.code == "not_found"' "profile not found code"

call GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
expect_status 200 "profile attestation"
expect_json '.service == "profile" and .residual_pii == 0' "attestation residual PII"

call POST "/internal/v1/users/${DEMO_USER_ID}/erase" \
  '{"request_id":"'"${REQUEST_ID}"'","epoch":1}'
expect_status 200 "erase retry"
expect_json '.deleted_rows == 0 and .residual_pii == 0' "erase retry is a no-op"

echo "acceptance-m1: Profile fence/erase/attestation passed"
