#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ORCHESTRATOR_URL="${ORCHESTRATOR_URL:-http://127.0.0.1:8080}"
SEARCH_URL="${SEARCH_URL:-http://127.0.0.1:8084}"
DEMO_USER_ID="11111111-1111-4111-8111-111111111111"
KEY="m6-acceptance-$(cat /proc/sys/kernel/random/uuid)"
REQUEST_ID=""
REPO_ROOT="$(pwd)"

TMP_DIR="$(mktemp -d)"
WORK_DIR="${TMP_DIR}/work"
BODY_FILE="${TMP_DIR}/body.json"
mkdir -p "$WORK_DIR"
chmod 0777 "$WORK_DIR"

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
    echo "acceptance-m6: ${label}: status ${STATUS}, want ${want}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

expect_json() {
  local filter="$1"
  local label="$2"
  shift 2
  if ! jq -e "$@" "$filter" "$BODY_FILE" >/dev/null; then
    echo "acceptance-m6: ${label}: JSON check failed: ${filter}; body: $(cat "$BODY_FILE")" >&2
    exit 1
  fi
}

fail() {
  echo "acceptance-m6: $*" >&2
  exit 1
}

verify_offline() {
  docker run --rm --network none \
    -v "${WORK_DIR}:/work:ro" \
    -v "${REPO_ROOT}/secrets/trusted-key.json:/keys/trusted-key.json:ro" \
    -v "${REPO_ROOT}/config/policy-manifest.json:/policy-manifest.json:ro" \
    luthen:local /app/bin/luthen verify "$@"
}

for service in postgres orchestrator verifier; do
  if ! docker compose ps --status running --services | grep -qx "$service"; then
    fail "${service} service is not running; run 'make up' first"
  fi
done
if [ ! -f secrets/trusted-key.json ] || [ ! -f secrets/verifier-signing-key ]; then
  fail "local verifier keys are missing; run 'make keys' first"
fi

# Seed the synthetic demo fixture and wait for the search worker to catch up.
./scripts/seed.sh >/dev/null
deadline=$((SECONDS + 30))
while true; do
  http_call "$SEARCH_URL" GET "/internal/v1/users/${DEMO_USER_ID}/attestation"
  if [ "$STATUS" = "200" ] && jq -e \
    '.source_residual_docs == 2 and .derived_residual_docs == 2 and .outbox_pending == 0' \
    "$BODY_FILE" >/dev/null 2>&1; then
    break
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "timed out waiting for seeded search convergence; status=${STATUS} body=$(cat "$BODY_FILE")"
  fi
  sleep 0.2
done

# 1. Run the full nine-step deletion through Compose.
http_call "$ORCHESTRATOR_URL" POST "/v1/deletion-requests" \
  "{\"user_id\":\"${DEMO_USER_ID}\"}" "Idempotency-Key: ${KEY}"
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
expect_json '.status == "completed" and .last_error == null and .completed_at != null and
  .evidence_available == true and (.steps | length) == 9 and
  .steps[8].name == "verify_and_sign" and .steps[8].position == 9 and
  .steps[8].status == "done" and ([.steps[].status] | all(. == "done"))' \
  "nine completed steps and available evidence"

# 2. Fetch the raw stored envelope through the CLI.
docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work" luthen \
  /app/bin/luthen report --request "$REQUEST_ID" --out /work/report.json >/dev/null
if [ ! -s "${WORK_DIR}/report.json" ]; then
  fail "report --out did not write the evidence envelope"
fi
REPORT_STDOUT="${TMP_DIR}/report-stdout.json"
docker compose run --rm -T --no-deps -v "${WORK_DIR}:/work:ro" luthen \
  /app/bin/luthen report --request "$REQUEST_ID" >"$REPORT_STDOUT"
if ! cmp -s "${WORK_DIR}/report.json" "$REPORT_STDOUT"; then
  fail "report stdout and --out bytes differ"
fi

# 3. Decode the signed payload and check scope, limitations, and privacy.
PAYLOAD_FILE="${TMP_DIR}/payload.json"
jq -er '.payload_b64' "${WORK_DIR}/report.json" | base64 -d >"$PAYLOAD_FILE"
MANIFEST_HASH="sha256:$(sha256sum config/policy-manifest.json | awk '{print $1}')"
if ! jq -e --arg request_id "$REQUEST_ID" --arg manifest_hash "$MANIFEST_HASH" '
  .schema_version == 1 and .request_id == $request_id and
  (.subject_ref | startswith("hmac-sha256:")) and
  (.subject_ref | length == 76) and
  .tombstone_epoch >= 1 and
  (.verified_at | length > 0) and
  (.verifier_key_id | length > 0) and
  .registered_services == ["orders", "profile", "search"] and
  .policy_manifest_hash == $manifest_hash and
  (.services | length == 3) and
  (.services | map(.name) == ["orders", "profile", "search"]) and
  ([.services[].residual_pii] | all(. == 0)) and
  (.services[] | select(.name == "orders") |
    .broken_references == 0 and .retained_records >= 0) and
  (.services[] | select(.name == "search") |
    .outbox_pending == 0 and .index_lag_ms >= 0) and
  .key_revocation.revoked == true and
  .key_revocation.ledger_index > 0 and
  (.key_revocation.ledger_hash | length == 64) and
  (.limitations | index("registered services only")) != null and
  (.limitations | index("point-in-time observation")) != null and
  (.limitations | index("scoped key revocation, not true crypto-shredding")) != null
' "$PAYLOAD_FILE" >/dev/null; then
  fail "payload fields/scope/limitations check failed: $(cat "$PAYLOAD_FILE")"
fi

# 4. Offline verification with the trusted public key and policy manifest.
VERIFY_OUT="${TMP_DIR}/verify.out"
if ! verify_offline --report /work/report.json --trusted-key /keys/trusted-key.json \
  --manifest /policy-manifest.json >"$VERIFY_OUT" 2>"${TMP_DIR}/verify.err"; then
  cat "${TMP_DIR}/verify.err" >&2
  fail "offline luthen verify failed on a valid report"
fi
grep -q '^report valid: signature verified' "$VERIFY_OUT" ||
  fail "verify output did not indicate a valid signature"
grep -q "^request_id ${REQUEST_ID}$" "$VERIFY_OUT" ||
  fail "verify output did not show the request_id"
grep -q '^registered_services orders,profile,search$' "$VERIFY_OUT" ||
  fail "verify output did not show registered services"
grep -q '^limitations:$' "$VERIFY_OUT" ||
  fail "verify output did not show limitations"
grep -q '^  - registered services only$' "$VERIFY_OUT" ||
  fail "verify output missing scope limitation"
grep -q '^  - point-in-time observation$' "$VERIFY_OUT" ||
  fail "verify output missing point-in-time limitation"
grep -q '^  - scoped key revocation, not true crypto-shredding$' "$VERIFY_OUT" ||
  fail "verify output missing key-revocation limitation"
grep -q "^policy_manifest_hash ${MANIFEST_HASH}$" "$VERIFY_OUT" ||
  fail "verify output did not show the manifest hash"

# Seeded PII and the raw user ID must not appear in the report, payload, or summary.
FORBIDDEN_VALUES=(
  "$DEMO_USER_ID"
  "demo.user@example.test"
  "Dana Demo"
  "+1-555-0100"
  "100 Example Street, Testville"
  "Synthetic demo profile for Luthen."
  "Synthetic demo note one"
  "Synthetic demo note two"
  "Synthetic search document one for the Luthen demo user."
  "Synthetic search document two for the Luthen demo user."
)
for value in "${FORBIDDEN_VALUES[@]}"; do
  for artifact in "${WORK_DIR}/report.json" "$PAYLOAD_FILE" "$VERIFY_OUT"; do
    if grep -Fq -- "$value" "$artifact"; then
      fail "report artifact contains a seeded PII or raw user ID value"
    fi
  done
done

# 5. Tampering with the signed payload bytes must fail verification.
TAMPERED_PAYLOAD="${TMP_DIR}/payload-tampered.json"
jq '.tombstone_epoch = 9' "$PAYLOAD_FILE" >"$TAMPERED_PAYLOAD"
TAMPERED_B64="$(base64 "$TAMPERED_PAYLOAD" | tr -d '\n')"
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
if ! grep -q 'signature verification failed' "${TMP_DIR}/tampered.err"; then
  fail "tampered report failed for the wrong reason: $(cat "${TMP_DIR}/tampered.err")"
fi

# 6. A manifest whose exact bytes differ must fail verification.
sed 's/"delete"/"delete_modified"/' config/policy-manifest.json \
  >"${WORK_DIR}/manifest-mismatch.json"
chmod 0644 "${WORK_DIR}/manifest-mismatch.json"
if verify_offline --report /work/report.json --trusted-key /keys/trusted-key.json \
  --manifest /work/manifest-mismatch.json >"${TMP_DIR}/mismatch.out" 2>"${TMP_DIR}/mismatch.err"; then
  fail "manifest mismatch passed offline verification"
fi
if [ -s "${TMP_DIR}/mismatch.out" ]; then
  fail "manifest mismatch verification wrote a success summary"
fi
if ! grep -q 'manifest hash mismatch' "${TMP_DIR}/mismatch.err"; then
  fail "manifest mismatch failed for the wrong reason: $(cat "${TMP_DIR}/mismatch.err")"
fi

echo "acceptance-m6: full 9-step deletion, signed report, offline verification, tamper failure, manifest mismatch, limitations, and PII absence passed (request ${REQUEST_ID})"
