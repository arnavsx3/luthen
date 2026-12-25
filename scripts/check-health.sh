#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

services=(
  "orchestrator:8080"
  "identity:8081"
  "profile:8082"
  "orders:8083"
  "search:8084"
  "keys:8085"
  "verifier:8086"
)

timeout="${HEALTH_TIMEOUT:-60}"
deadline=$((SECONDS + timeout))

while true; do
  failures=()
  for entry in "${services[@]}"; do
    name="${entry%%:*}"
    port="${entry##*:}"
    for endpoint in healthz readyz; do
      url="http://127.0.0.1:${port}/${endpoint}"
      if ! curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
        failures+=("${name} /${endpoint} (${url})")
      fi
    done
  done

  if [ "${#failures[@]}" -eq 0 ]; then
    echo "health: all 7 services are healthy and ready"
    exit 0
  fi

  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "health: unhealthy endpoints:" >&2
    printf '  - %s\n' "${failures[@]}" >&2
    exit 1
  fi
  sleep 1
done
