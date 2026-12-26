#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

ENV_FILE=".env"

if [ ! -f "$ENV_FILE" ]; then
  cp .env.example "$ENV_FILE"
  chmod 600 "$ENV_FILE"
fi

if grep -Eq '^LUTHEN_KEK_B64=.+' "$ENV_FILE"; then
  chmod 600 "$ENV_FILE"
  echo "secrets: LUTHEN_KEK_B64 is already set in .env; leaving it unchanged"
  exit 0
fi

kek_b64="$(head -c 32 /dev/urandom | base64 | tr -d '\n')"
if ! [[ "$kek_b64" =~ ^[A-Za-z0-9+/]{43}=$ ]]; then
  echo "secrets: generated KEK is not base64-encoded 32 bytes" >&2
  exit 1
fi

if grep -q '^# LUTHEN_KEK_B64=' "$ENV_FILE"; then
  tmp_file="${ENV_FILE}.tmp"
  sed "s|^# LUTHEN_KEK_B64=.*|LUTHEN_KEK_B64=${kek_b64}|" "$ENV_FILE" > "$tmp_file"
  mv "$tmp_file" "$ENV_FILE"
else
  printf '\nLUTHEN_KEK_B64=%s\n' "$kek_b64" >> "$ENV_FILE"
fi

chmod 600 "$ENV_FILE"
echo "secrets: generated local LUTHEN_KEK_B64 in .env (mode 600)"
