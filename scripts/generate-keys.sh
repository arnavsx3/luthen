#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ENV_FILE=".env"
SECRETS_DIR="secrets"
PRIVATE_KEY_PATH="${SECRETS_DIR}/verifier-signing-key"
TRUSTED_KEY_PATH="${SECRETS_DIR}/trusted-key.json"

if [ ! -f "$ENV_FILE" ]; then
  cp .env.example "$ENV_FILE"
fi
chmod 600 "$ENV_FILE"

key_id="${VERIFIER_KEY_ID:-}"
if [ -z "$key_id" ] && grep -Eq '^VERIFIER_KEY_ID=.+' "$ENV_FILE"; then
  key_id="$(grep -E '^VERIFIER_KEY_ID=.+' "$ENV_FILE" | tail -n 1 | cut -d= -f2- | tr -d '[:space:]')"
fi
key_id="${key_id:-verifier-dev-1}"

mkdir -p "$SECRETS_DIR"
chmod 700 "$SECRETS_DIR"

go run ./cmd/keygen \
  --private-key "$PRIVATE_KEY_PATH" \
  --trusted-key "$TRUSTED_KEY_PATH" \
  --key-id "$key_id"
echo "keys: trusted public key at ${TRUSTED_KEY_PATH} (key_id ${key_id})"

if ! grep -Eq '^VERIFIER_SUBJECT_PEPPER_B64=.+' "$ENV_FILE"; then
  pepper_b64="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"
  if ! [[ "$pepper_b64" =~ ^[A-Za-z0-9+/]{43}=$ ]]; then
    echo "keys: generated pepper is not base64-encoded 32 bytes" >&2
    exit 1
  fi
  if grep -q '^# VERIFIER_SUBJECT_PEPPER_B64=' "$ENV_FILE"; then
    tmp_file="${ENV_FILE}.tmp"
    sed "s|^# VERIFIER_SUBJECT_PEPPER_B64=.*|VERIFIER_SUBJECT_PEPPER_B64=${pepper_b64}|" "$ENV_FILE" > "$tmp_file"
    chmod 600 "$tmp_file"
    mv "$tmp_file" "$ENV_FILE"
  else
    printf '\nVERIFIER_SUBJECT_PEPPER_B64=%s\n' "$pepper_b64" >> "$ENV_FILE"
  fi
  echo "keys: generated local VERIFIER_SUBJECT_PEPPER_B64 in .env (mode 600)"
else
  echo "keys: VERIFIER_SUBJECT_PEPPER_B64 is already set in .env; leaving it unchanged"
fi

chmod 600 "$ENV_FILE"
