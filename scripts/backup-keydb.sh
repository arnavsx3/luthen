#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: scripts/backup-keydb.sh <dump-file>" >&2
  exit 2
fi
OUT="$1"

if ! docker compose ps --status running --services | grep -qx postgres; then
  echo "backup-keydb: postgres is not running; run 'make up' first" >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT")"
TMP="${OUT}.tmp.$$"
cleanup() {
  rm -f "$TMP"
}
trap cleanup EXIT

# Logical snapshot of the keys database only. The revocation ledger lives on a
# separate volume and is never included or modified by this tool.
docker compose exec -T postgres pg_dump -U postgres -d keys \
  --no-owner --no-privileges >"$TMP"

if ! grep -q 'CREATE TABLE public.user_keys' "$TMP"; then
  echo "backup-keydb: dump is missing user_keys table" >&2
  exit 1
fi

chmod 600 "$TMP"
mv "$TMP" "$OUT"
trap - EXIT
echo "backup-keydb: wrote keys database dump to ${OUT}"
