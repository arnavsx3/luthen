#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$(pwd)"

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
DEMO_USER_ID="${DEMO_USER_ID:-$(cat /proc/sys/kernel/random/uuid)}"
ORDER_1_ID="${ORDER_1_ID:-$(cat /proc/sys/kernel/random/uuid)}"
ORDER_2_ID="${ORDER_2_ID:-$(cat /proc/sys/kernel/random/uuid)}"
DOC_1_ID="${DOC_1_ID:-$(cat /proc/sys/kernel/random/uuid)}"
DOC_2_ID="${DOC_2_ID:-$(cat /proc/sys/kernel/random/uuid)}"
export DEMO_USER_ID ORDER_1_ID ORDER_2_ID DOC_1_ID DOC_2_ID
IDEMPOTENCY_KEY="demo-$(cat /proc/sys/kernel/random/uuid)"
TMP_DIR="$(mktemp -d)"
WORK_DIR="${TMP_DIR}/work"
mkdir -p "$WORK_DIR"
chmod 0777 "$WORK_DIR"

cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

section() {
  printf '\n== %s ==\n' "$1"
}

fail() {
  echo "demo: $*" >&2
  exit 1
}

run_luthen() {
  docker compose --progress quiet run --rm -T --no-deps -v "${WORK_DIR}:/work" luthen \
    /app/bin/luthen "$@"
}

verify_offline() {
  docker run --rm --network none \
    -v "${WORK_DIR}:/work:ro" \
    -v "${REPO_ROOT}/secrets/trusted-key.json:/keys/trusted-key.json:ro" \
    -v "${REPO_ROOT}/config/policy-manifest.json:/policy-manifest.json:ro" \
    luthen:local /app/bin/luthen verify "$@"
}

keys_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d keys -c "$1"
}

orders_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d orders -c "$1"
}

search_source_sql() {
  docker compose exec -T postgres psql -X -A -t -v ON_ERROR_STOP=1 -U postgres -d search_source -c "$1"
}

ledger_sha() {
  docker compose --progress quiet run --rm -T --no-deps --entrypoint sha256sum keys \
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

wait_seeded_search_drain() {
  local deadline=$((SECONDS + 30))
  while true; do
    local pending
    pending="$(search_source_sql "SELECT count(*) FROM outbox WHERE user_id = '${DEMO_USER_ID}' AND processed_at IS NULL")"
    if [ "$pending" = "0" ]; then
      return
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      fail "timed out waiting for seeded search outbox to drain (pending=${pending})"
    fi
    sleep 0.2
  done
}

for service in postgres orchestrator keys verifier; do
  if ! docker compose ps --status running --services | grep -qx "$service"; then
    fail "${service} service is not running; run 'make up' first"
  fi
done
if [ ! -f secrets/trusted-key.json ] || [ ! -f secrets/verifier-signing-key ]; then
  fail "local verifier keys are missing; run 'make up' or 'make keys' first"
fi

section "1/7 Seed the synthetic demo user and create an encrypted backup"
./scripts/seed.sh >/dev/null
echo "Synthetic demo user: ${DEMO_USER_ID} (fixture reset)"
wait_seeded_search_drain
printf 'Synthetic demo backup payload for %s\n' "${DEMO_USER_ID}" >"${WORK_DIR}/backup-input.txt"
chmod 0644 "${WORK_DIR}/backup-input.txt"
CREATE_OUT="$(run_luthen backup create --user "${DEMO_USER_ID}" --in /work/backup-input.txt)"
printf '%s\n' "$CREATE_OUT" | jq .
BLOB_ID="$(printf '%s' "$CREATE_OUT" | jq -r '.blob_id')"
KEY_ID="$(printf '%s' "$CREATE_OUT" | jq -r '.key_id')"
if [ -z "$BLOB_ID" ] || [ "$BLOB_ID" = "null" ] || [ -z "$KEY_ID" ] || [ "$KEY_ID" = "null" ]; then
  fail "backup create did not return blob_id and key_id"
fi
run_luthen backup restore --user "${DEMO_USER_ID}" --blob-id "${BLOB_ID}" \
  --key-id "${KEY_ID}" >"${TMP_DIR}/restored-before.txt"
if ! cmp -s "${TMP_DIR}/restored-before.txt" "${WORK_DIR}/backup-input.txt"; then
  fail "backup round-trip before revocation did not match the input"
fi
echo "Pre-revocation backup round-trip: OK (blob ${BLOB_ID}, key ${KEY_ID})"
./scripts/backup-keydb.sh "${TMP_DIR}/keydb.sql"

section "2/7 Submit a deletion request and show step statuses"
REQUEST_ID="$(run_luthen request --user "${DEMO_USER_ID}" \
  --idempotency-key "${IDEMPOTENCY_KEY}" --wait)"
echo "Deletion request: ${REQUEST_ID}"
run_luthen status --request "${REQUEST_ID}"
STATUS_JSON="$(curl -fsS "${ORCHESTRATOR_URL}/v1/deletion-requests/${REQUEST_ID}")"
if ! printf '%s' "$STATUS_JSON" | jq -e '
  .status == "completed" and .last_error == null and .completed_at != null and
  .evidence_available == true and (.steps | length) == 9 and
  ([.steps[].status] | all(. == "done"))
' >/dev/null; then
  fail "deletion request did not complete all nine steps: ${STATUS_JSON}"
fi

section "3/7 Fetch and verify the signed evidence report"
run_luthen report --request "${REQUEST_ID}" --out /work/report.json
jq '{
  key_id,
  payload: (.payload_b64 | @base64d | fromjson),
  signature_b64_chars: (.signature_b64 | length)
}' "${WORK_DIR}/report.json"
verify_offline --report /work/report.json --trusted-key /keys/trusted-key.json \
  --manifest /policy-manifest.json | tee "${TMP_DIR}/verify.out"
grep -q '^report valid: signature verified' "${TMP_DIR}/verify.out" ||
  fail "offline verification did not report a valid signature"

section "4/7 Tamper with the report and show verification fails"
jq -er '.payload_b64' "${WORK_DIR}/report.json" | base64 -d >"${TMP_DIR}/payload.json"
jq '.tombstone_epoch = 9' "${TMP_DIR}/payload.json" >"${TMP_DIR}/payload-tampered.json"
TAMPERED_B64="$(base64 "${TMP_DIR}/payload-tampered.json" | tr -d '\n')"
jq --arg b64 "$TAMPERED_B64" '.payload_b64 = $b64' "${WORK_DIR}/report.json" \
  >"${WORK_DIR}/report-tampered.json"
chmod 0644 "${WORK_DIR}/report-tampered.json"
if verify_offline --report /work/report-tampered.json --trusted-key /keys/trusted-key.json \
  --manifest /policy-manifest.json >"${TMP_DIR}/tampered.out" 2>"${TMP_DIR}/tampered.err"; then
  fail "tampered report passed offline verification"
fi
if [ -s "${TMP_DIR}/tampered.out" ]; then
  fail "tampered report verification wrote a success summary"
fi
grep -q 'signature verification failed' "${TMP_DIR}/tampered.err" ||
  fail "tampered report failed for the wrong reason: $(cat "${TMP_DIR}/tampered.err")"
echo "Tampered report rejected: $(cat "${TMP_DIR}/tampered.err")"

section "5/7 Show retained Orders rows: financial fields intact, PII null"
docker compose exec -T postgres psql -X -P pager=off -P null='(null)' -U postgres -d orders -c "
SELECT o.id, o.amount_cents, o.currency, o.status,
       o.shipping_name, o.shipping_address,
       c.email, c.full_name, c.phone,
       (c.anonymized_at IS NOT NULL) AS customer_anonymized
FROM orders o
JOIN customers c ON c.user_id = o.customer_id
WHERE o.customer_id = '${DEMO_USER_ID}'
ORDER BY o.id;"
ORDER_FINANCIALS="$(orders_sql "SELECT count(*) || ':' || COALESCE(sum(amount_cents), 0) FROM orders WHERE customer_id = '${DEMO_USER_ID}'")"
if [ "$ORDER_FINANCIALS" != "2:6799" ]; then
  fail "retained order count/total changed: ${ORDER_FINANCIALS}, want 2:6799"
fi
ORDER_PII="$(orders_sql "SELECT count(*) FROM orders WHERE customer_id = '${DEMO_USER_ID}' AND (shipping_name IS NOT NULL OR shipping_address IS NOT NULL)")"
if [ "$ORDER_PII" != "0" ]; then
  fail "order shipping PII survived anonymization (${ORDER_PII} rows)"
fi
CUSTOMER_ANON="$(orders_sql "SELECT count(*) FROM customers WHERE user_id = '${DEMO_USER_ID}' AND anonymized_at IS NOT NULL AND email IS NULL AND full_name IS NULL AND phone IS NULL")"
if [ "$CUSTOMER_ANON" != "1" ]; then
  fail "customer row was not anonymized as expected"
fi
echo "Checks: 2 orders retained, 6799 cents total, shipping/customer PII null, anonymized_at set"

section "6/7 Restore the pre-revocation keys DB over the live keys DB (ledger untouched)"
LEDGER_SHA_BEFORE="$(ledger_sha)"
echo "Ledger sha256 before restore: ${LEDGER_SHA_BEFORE}"
./scripts/restore-keydb.sh "${TMP_DIR}/keydb.sql"
wait_keys_ready
LEDGER_SHA_AFTER="$(ledger_sha)"
if [ "$LEDGER_SHA_BEFORE" != "$LEDGER_SHA_AFTER" ]; then
  fail "key DB restore modified or lost the revocation ledger"
fi
LIVE_KEYS="$(keys_sql "SELECT count(*) FROM user_keys WHERE user_id = '${DEMO_USER_ID}'")"
if [ "$LIVE_KEYS" != "0" ]; then
  fail "startup reconciliation left ${LIVE_KEYS} restored live key rows"
fi
echo "Ledger sha256 after restore:  ${LEDGER_SHA_AFTER} (unchanged)"
echo "Startup reconciliation cleared the restored key row (live user_keys rows: ${LIVE_KEYS})"

section "7/7 Try to decrypt the backup after revocation and key-DB restore"
if run_luthen backup restore --user "${DEMO_USER_ID}" --blob-id "${BLOB_ID}" \
  --key-id "${KEY_ID}" >"${TMP_DIR}/restore.out" 2>"${TMP_DIR}/restore.err"; then
  fail "backup restore succeeded after revocation and key-DB restore"
fi
if ! grep -q 'user_revoked' "${TMP_DIR}/restore.err"; then
  fail "backup restore failed for the wrong reason: $(cat "${TMP_DIR}/restore.err")"
fi
if [ -s "${TMP_DIR}/restore.out" ]; then
  fail "backup restore wrote plaintext output after revocation"
fi
echo "Backup decrypt refused: $(head -n 1 "${TMP_DIR}/restore.err")"
echo "No plaintext output was produced."

section "Demo complete"
echo "The Compose stack is still running. Stop it with: make down"
