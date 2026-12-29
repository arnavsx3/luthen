#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: scripts/restore-keydb.sh <dump-file>" >&2
  exit 2
fi
DUMP="$1"

if [ ! -f "$DUMP" ]; then
  echo "restore-keydb: dump file not found: ${DUMP}" >&2
  exit 1
fi
if ! grep -q 'CREATE TABLE public.user_keys' "$DUMP"; then
  echo "restore-keydb: ${DUMP} does not look like a keys database dump" >&2
  exit 1
fi

if ! docker compose ps --status running --services | grep -qx postgres; then
  echo "restore-keydb: postgres is not running; run 'make up' first" >&2
  exit 1
fi

KEYS_STOPPED=0
cleanup() {
  if [ "$KEYS_STOPPED" = "1" ]; then
    docker compose start keys >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

# Stop the key service before replacing its database so the restored rows are
# reconciled against the untouched revocation ledger on startup.
docker compose --progress quiet stop keys >/dev/null
KEYS_STOPPED=1

docker compose exec -T postgres psql -X -v ON_ERROR_STOP=1 -U postgres -d keys \
  -c 'SET client_min_messages TO WARNING' \
  -c 'DROP SCHEMA public CASCADE' \
  -c 'CREATE SCHEMA public AUTHORIZATION keys_app' \
  -c 'GRANT USAGE, CREATE ON SCHEMA public TO keys_app' >/dev/null

# Apply the logical dump as keys_app so restored objects keep the service role.
{
  printf 'SET ROLE keys_app;\n'
  cat "$DUMP"
} | docker compose exec -T postgres psql -X -v ON_ERROR_STOP=1 -U postgres -d keys >/dev/null

# Restarting keys runs startup reconciliation against the intact ledger.
docker compose --progress quiet up -d --no-deps keys >/dev/null
KEYS_STOPPED=0
echo "restore-keydb: restored keys database from ${DUMP}; ledger volume untouched"
