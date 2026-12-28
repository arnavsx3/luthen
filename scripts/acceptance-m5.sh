#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
KEYS_URL="${KEYS_URL:-http://127.0.0.1:8085}"
USER_ID="$(cat /proc/sys/kernel/random/uuid)"
KEY="m5-acceptance-$(cat /proc/sys/kernel/random/uuid)"
REQUEST_ID=""

TMP_DIR="$(mktemp -d)"
WORK_DIR="${TMP_DIR}/work"
BODY_FILE="${TMP_DIR}/body.json"
mkdir -p "$WORK_DIR"
chmod 0777 "$WORK_DIR"
KEYS_STOPPED=0

cleanup() {
  local code=$?
  if [ "$KEYS_STOPPED" = "1" ]; then
    docker compose start keys >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR"
  exit "$code"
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
    echo "acceptance-m5: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  shift 2
  if ! jq -e "$@" "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m5: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

fail() {
  echo "acceptance-m5: $*" >&2
  exit 1
}

keys_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d keys -c "$1"
}

ledger_sha() {
  docker compose run --rm -T --no-deps --entrypoint sha256sum keys \
    /var/lib/luthen/ledger/revocations.log | awk '{print $1}'
}

wait_keys_ready() {
  local deadline=$((SECONDS + 60))
  while ! curl -fsS --max-time 2 "http://127.0.0.1:8085/readyz" >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      docker compose logs keys >&2 || true
      fail "keys did not become ready after restart"
    fi
    sleep 0.2
  done
}

if ! docker compose ps --status running --services | grep -qx keys; then
  fail "keys service is not running; run 'make up' first"
fi
if ! docker compose ps --status running --services | grep -qx orchestrator; then
  fail "orchestrator service is not running; run 'make up' first"
fi

# 1. Mint a user key, then create and restore an encrypted demo backup via CLI.
http_call "$KEYS_URL" POST "/internal/v1/keys/get-or-create" \
  "{\"user_id\":\"${USER_ID}\"}"
expect_status 200 "get-or-create key"
expect_json '.key_id != null and (.dek_b64 | length > 0)' "get-or-create response"
KEY_ID="$(jq -r '.key_id' "$BODY_FILE")"
if ! [[ "$KEY_ID" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
  fail "invalid key_id: ${KEY_ID}"
fi
DEK_B64="$(jq -r '.dek_b64' "$BODY_FILE")"
if [ "$(printf '%s' "$DEK_B64" | base64 -d | wc -c | tr -d ' ')" != "32" ]; then
  fail "dek_b64 did not decode to 32 bytes"
fi

printf '%s' '{"synthetic":"m5-backup-payload","note":"no real data"}' >"${WORK_DIR}/input.txt"
chmod 0644 "${WORK_DIR}/input.txt"
CREATE_OUT="$(docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work:ro" luthen \
  /app/bin/luthen backup create --user "$USER_ID" --in /work/input.txt)"
BLOB_ID="$(printf '%s' "$CREATE_OUT" | jq -r '.blob_id')"
CLI_KEY_ID="$(printf '%s' "$CREATE_OUT" | jq -r '.key_id')"
if ! [[ "$BLOB_ID" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
  fail "backup create returned invalid blob_id: ${CREATE_OUT}"
fi
if [ "$CLI_KEY_ID" != "$KEY_ID" ]; then
  fail "backup create key_id ${CLI_KEY_ID}, want ${KEY_ID}"
fi
if [ "$BLOB_ID" = "$USER_ID" ] || [[ "$BLOB_ID" == *"$USER_ID"* ]]; then
  fail "blob_id leaks user_id"
fi

# The stored blob exists under an opaque UUID name and does not contain plaintext.
if ! docker compose run --rm -T --no-deps --entrypoint sh luthen -c \
  "test -f '/var/lib/luthen/blobs/${BLOB_ID}.bin' && ! grep -q 'm5-backup-payload' '/var/lib/luthen/blobs/${BLOB_ID}.bin'"; then
  fail "encrypted blob check failed"
fi

# Restore before revocation returns the exact plaintext on stdout.
RESTORE_OUT="${TMP_DIR}/restore-before.json"
if ! docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work:ro" luthen \
  /app/bin/luthen backup restore --user "$USER_ID" --blob-id "$BLOB_ID" --key-id "$KEY_ID" \
  >"$RESTORE_OUT"; then
  fail "backup restore before revocation failed"
fi
if ! cmp -s "$RESTORE_OUT" "${WORK_DIR}/input.txt"; then
  fail "restored plaintext differs from input"
fi

# Snapshot the key database while the user is active and has a live key row.
./scripts/backup-keydb.sh "${TMP_DIR}/keydb.sql" >/dev/null
if ! grep -q "$USER_ID" "${TMP_DIR}/keydb.sql" || ! grep -q "$KEY_ID" "${TMP_DIR}/keydb.sql"; then
  fail "key DB snapshot does not contain the active user's key row"
fi
if [ "$(keys_sql "SELECT count(*) FROM user_keys WHERE user_id = '${USER_ID}'")" != "1" ]; then
  fail "expected one live key row before deletion"
fi

# 2. Run a full deletion request; step 8 (revoke_keys) records the ledger entry
# and step 9 (verify_and_sign) checks and signs the result.
http_call "$ORCHESTRATOR_URL" POST "/v1/deletion-requests" \
  "{\"user_id\":\"${USER_ID}\"}" "Idempotency-Key: ${KEY}"
expect_status 202 "create deletion request"
REQUEST_ID="$(jq -r '.request_id' "$BODY_FILE")"
deadline=$((SECONDS + 60))
while true; do
  http_call "$ORCHESTRATOR_URL" GET "/v1/deletion-requests/${REQUEST_ID}"
  expect_status 200 "poll deletion request"
  STATUS_VALUE="$(jq -r '.status' "$BODY_FILE")"
  if [ "$STATUS_VALUE" = "completed" ] || [ "$STATUS_VALUE" = "failed" ]; then
    break
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "timed out waiting for deletion request ${REQUEST_ID}; last status ${STATUS_VALUE}"
  fi
  sleep 0.2
done
expect_status 200 "completed deletion request"
expect_json '.status == "completed" and .last_error == null and .completed_at != null' \
  "completed request fields"
expect_json '(.steps | length) == 9 and .steps[7].name == "revoke_keys" and
  .steps[7].position == 8 and .steps[7].status == "done" and
  .steps[8].name == "verify_and_sign" and .steps[8].position == 9 and
  .steps[8].status == "done" and ([.steps[].status] | all(. == "done"))' \
  "nine completed steps"

if [ "$(keys_sql "SELECT count(*) FROM user_keys WHERE user_id = '${USER_ID}'")" != "0" ]; then
  fail "live key rows survived revocation"
fi

# Unwrap, get-or-create, and backup restore all fail closed after revocation.
http_call "$KEYS_URL" POST "/internal/v1/keys/unwrap" \
  "{\"user_id\":\"${USER_ID}\",\"key_id\":\"${KEY_ID}\"}"
expect_status 403 "unwrap after revocation"
expect_json '.error.code == "user_revoked"' "unwrap user_revoked code"

http_call "$KEYS_URL" POST "/internal/v1/keys/get-or-create" \
  "{\"user_id\":\"${USER_ID}\"}"
expect_status 403 "get-or-create after revocation"
expect_json '.error.code == "user_revoked"' "get-or-create user_revoked code"

if docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work" luthen \
  /app/bin/luthen backup restore --user "$USER_ID" --blob-id "$BLOB_ID" --key-id "$KEY_ID" \
  --out /work/revoked-restored.txt >"${TMP_DIR}/restore-revoked.out" 2>"${TMP_DIR}/restore-revoked.err"; then
  fail "backup restore succeeded after revocation"
fi
if ! grep -q 'user_revoked' "${TMP_DIR}/restore-revoked.err"; then
  fail "backup restore after revocation did not report user_revoked: $(cat "${TMP_DIR}/restore-revoked.err")"
fi
if [ -s "${TMP_DIR}/restore-revoked.out" ] || [ -e "${WORK_DIR}/revoked-restored.txt" ]; then
  fail "revoked backup restore wrote plaintext output"
fi

# The revocation record is durable and revocation replay is idempotent.
http_call "$KEYS_URL" GET "/internal/v1/users/${USER_ID}/revocation"
expect_status 200 "revocation record"
expect_json '.user_id == $user and .revoked == true and .ledger_index > 0 and (.ledger_hash | length == 64)' \
  "revocation record fields" --arg user "$USER_ID"
LEDGER_INDEX="$(jq -r '.ledger_index' "$BODY_FILE")"
LEDGER_HASH="$(jq -r '.ledger_hash' "$BODY_FILE")"
LEDGER_SHA="$(ledger_sha)"

REPLAY_REQUEST_ID="$(cat /proc/sys/kernel/random/uuid)"
http_call "$KEYS_URL" POST "/internal/v1/users/${USER_ID}/revoke" \
  "{\"request_id\":\"${REPLAY_REQUEST_ID}\",\"epoch\":1}"
expect_status 200 "idempotent revocation replay"
expect_json '.user_id == $user and .revoked == true and .ledger_index == $idx and
  .ledger_hash == $hash and .key_ids == [$key]' "replayed revocation matches original" \
  --arg user "$USER_ID" --argjson idx "$LEDGER_INDEX" --arg hash "$LEDGER_HASH" --arg key "$KEY_ID"
if [ "$(ledger_sha)" != "$LEDGER_SHA" ]; then
  fail "idempotent revocation replay modified the ledger file"
fi

# 3. Restore the pre-revocation key DB snapshot; ledger stays untouched and still denies.
./scripts/restore-keydb.sh "${TMP_DIR}/keydb.sql" >/dev/null
wait_keys_ready
if [ "$(ledger_sha)" != "$LEDGER_SHA" ]; then
  fail "key DB restore modified or lost the ledger"
fi
if [ "$(keys_sql "SELECT count(*) FROM user_keys WHERE user_id = '${USER_ID}'")" != "0" ]; then
  fail "startup reconciliation did not clear the restored live key row"
fi

http_call "$KEYS_URL" GET "/internal/v1/users/${USER_ID}/revocation"
expect_status 200 "revocation after key DB restore"
expect_json '.revoked == true and .ledger_index == $idx and .ledger_hash == $hash' \
  "revocation survives key DB restore" --argjson idx "$LEDGER_INDEX" --arg hash "$LEDGER_HASH"

http_call "$KEYS_URL" POST "/internal/v1/keys/unwrap" \
  "{\"user_id\":\"${USER_ID}\",\"key_id\":\"${KEY_ID}\"}"
expect_status 403 "old wrapped key after key DB restore"
expect_json '.error.code == "user_revoked"' "old key user_revoked code"

http_call "$KEYS_URL" POST "/internal/v1/keys/get-or-create" \
  "{\"user_id\":\"${USER_ID}\"}"
expect_status 403 "get-or-create after key DB restore"
expect_json '.error.code == "user_revoked"' "get-or-create after restore code"

if docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work" luthen \
  /app/bin/luthen backup restore --user "$USER_ID" --blob-id "$BLOB_ID" --key-id "$KEY_ID" \
  --out /work/restored-after-db.txt >"${TMP_DIR}/restore-after-db.out" 2>"${TMP_DIR}/restore-after-db.err"; then
  fail "backup restore succeeded after key DB restore"
fi
if ! grep -q 'user_revoked' "${TMP_DIR}/restore-after-db.err"; then
  fail "backup restore after key DB restore did not report user_revoked"
fi
if [ -s "${TMP_DIR}/restore-after-db.out" ] || [ -e "${WORK_DIR}/restored-after-db.txt" ]; then
  fail "restore after key DB restore wrote plaintext output"
fi

# 4. Torn EOF recovery: append an incomplete fragment, restart keys, and verify
# startup truncates it back to the last valid ledger record.
docker compose stop keys >/dev/null
KEYS_STOPPED=1
LEDGER_SHA_BEFORE_TORN="$(ledger_sha)"
docker compose run --rm -T --no-deps --entrypoint sh keys -c \
  'printf "%s" "{\"index\":999,\"prev_hash\":\"torn" >> /var/lib/luthen/ledger/revocations.log'
if [ "$(ledger_sha)" = "$LEDGER_SHA_BEFORE_TORN" ]; then
  fail "torn fragment append did not change the ledger file"
fi
docker compose start keys >/dev/null
KEYS_STOPPED=0
wait_keys_ready
if [ "$(ledger_sha)" != "$LEDGER_SHA_BEFORE_TORN" ]; then
  fail "keys startup did not truncate the torn EOF fragment"
fi

http_call "$KEYS_URL" GET "/internal/v1/users/${USER_ID}/revocation"
expect_status 200 "revocation after torn EOF recovery"
expect_json '.revoked == true and .ledger_index == $idx and .ledger_hash == $hash' \
  "revocation intact after torn EOF recovery" --argjson idx "$LEDGER_INDEX" --arg hash "$LEDGER_HASH"
http_call "$KEYS_URL" POST "/internal/v1/keys/unwrap" \
  "{\"user_id\":\"${USER_ID}\",\"key_id\":\"${KEY_ID}\"}"
expect_status 403 "unwrap after torn EOF recovery"
expect_json '.error.code == "user_revoked"' "unwrap after torn recovery code"

echo "acceptance-m5: scoped key revocation, encrypted backup, key-db restore, and torn-tail recovery passed (user ${USER_ID})"
