#!/usr/bin/env bash
# Read-only Micropod cache & storage audit collector.
# Collects live CLI, API, disk, and telemetry snapshots without modifying any state.
set -euo pipefail

MICROPOD_BIN="${MICROPOD_BIN:-$(command -v micropod 2>/dev/null || echo "$HOME/.local/bin/micropod")}"
API_SOCK="${MICROPOD_API_SOCK:-$HOME/.micropod/api.sock}"
HVF_ROOT="${MICROPOD_HVF_ROOT:-$HOME/.micropod/hvf}"
BUCKETS="${MICROPOD_DEDUPE_BUCKETS:-32}"

section() {
  printf '\n==================== %s ====================\n' "$1"
}

run_ro() {
  local label="$1"
  shift
  printf -- '--- %s ---\n' "$label"
  if "$@" 2>&1; then
    :
  else
    printf '(unavailable or non-zero exit: %s)\n' "$?"
  fi
}

section "ENVIRONMENT"
printf 'Date:        %s\n' "$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
printf 'Host:        %s (%s)\n' "$(uname -m)" "$(sw_vers -productVersion 2>/dev/null || uname -s)"
printf 'micropod:    %s\n' "${MICROPOD_BIN:-not found}"
printf 'HVF root:    %s\n' "$HVF_ROOT"
printf 'API socket:  %s\n' "$API_SOCK"
df -h / "$HOME" 2>/dev/null || true

section "HOST DISK BREAKDOWN (~/.micropod & ~/micropod)"
for dir in "$HOME/.micropod" "$HOME/micropod" "$HOME/Library/Application Support/com.apple.container"; do
  if [[ -d "$dir" ]]; then
    printf '\n[%s]\n' "$dir"
    du -sh "$dir" 2>/dev/null || true
    du -sh "$dir"/* 2>/dev/null | sort -hr | head -n 20 || true
  fi
done

if [[ -d "$HVF_ROOT" ]]; then
  printf '\n[HVF ext4 sparse vs apparent sizes (%s)]\n' "$HVF_ROOT"
  ls -lsh "$HVF_ROOT"/*.ext4* 2>/dev/null || printf '(no ext4 files found)\n'
  if command -v stat >/dev/null 2>&1; then
    for img in "$HVF_ROOT"/*.ext4; do
      [[ -f "$img" ]] || continue
      apparent=$(stat -f '%z' "$img" 2>/dev/null || echo 0)
      blocks=$(stat -f '%b' "$img" 2>/dev/null || echo 0)
      allocated=$((blocks * 512))
      printf '  %s: apparent=%s bytes, allocated=%s bytes\n' "$(basename "$img")" "$apparent" "$allocated"
    done
  fi
fi

if [[ -x "$MICROPOD_BIN" ]]; then
  section "MICROPOD STATUS & CAPACITY"
  run_ro "micropod status" "$MICROPOD_BIN" status
  run_ro "micropod machine status --json" "$MICROPOD_BIN" machine status --json
  run_ro "micropod machine disk --json" "$MICROPOD_BIN" machine disk --json
  run_ro "micropod machine capacity --json" "$MICROPOD_BIN" machine capacity --json

  section "HVF 15-ECOSYSTEM CACHE"
  run_ro "micropod cache status" "$MICROPOD_BIN" cache status
  run_ro "micropod cache ls" "$MICROPOD_BIN" cache ls
  run_ro "micropod cache policy show" "$MICROPOD_BIN" cache policy show
  run_ro "micropod cache dedupe --buckets $BUCKETS" "$MICROPOD_BIN" cache dedupe --buckets "$BUCKETS"
  run_ro "micropod cache prune --older-than 14d --dry-run" "$MICROPOD_BIN" cache prune --older-than 14d --dry-run
  run_ro "micropod cache prune --older-than 7d --dry-run" "$MICROPOD_BIN" cache prune --older-than 7d --dry-run

  section "BUILD-CONTEXT, SHAREDFS, STORAGE & DF"
  run_ro "micropod build-cache stats" "$MICROPOD_BIN" build-cache stats
  run_ro "micropod share list" "$MICROPOD_BIN" share list
  run_ro "micropod storage show" "$MICROPOD_BIN" storage show
  run_ro "micropod df --json" "$MICROPOD_BIN" df --json
  run_ro "micropod update hvf status" "$MICROPOD_BIN" update hvf status
  run_ro "micropod sandbox status" "$MICROPOD_BIN" sandbox status

  section "TELEMETRY & OBSERVABILITY"
  run_ro "micropod telemetry show" "$MICROPOD_BIN" telemetry show
  run_ro "micropod telemetry health" "$MICROPOD_BIN" telemetry health
  run_ro "micropod telemetry issues" "$MICROPOD_BIN" telemetry issues
else
  printf '\nmicropod CLI not found at %s\n' "$MICROPOD_BIN"
fi

if [[ -S "$API_SOCK" ]] && command -v curl >/dev/null 2>&1; then
  section "API SOCKET PROBES ($API_SOCK)"
  run_ro "GET /health" curl -fsS --unix-socket "$API_SOCK" http://localhost/health
  run_ro "GET /v1/rig/health" curl -fsS --unix-socket "$API_SOCK" http://localhost/v1/rig/health
  run_ro "GET /v1/caches" curl -fsS --unix-socket "$API_SOCK" http://localhost/v1/caches
  run_ro "GET /metrics (cache lines)" bash -c 'curl -fsS --unix-socket "$1" http://localhost/metrics | grep -iE "(cache|disk|evict|storage|build|share)" | head -n 60 || true' _ "$API_SOCK"
fi

if [[ -S "$HVF_ROOT/run/docker.sock" ]] && command -v curl >/dev/null 2>&1; then
  section "HVF GUEST CACHE METRICS & ACTIVE CONTAINER EXPLAINS"
  run_ro "Guest /micropod/caches?stats=0 (attach/skip/evictions/empty-scopes)" bash -c '
    curl -fsS --unix-socket "$1" "http://localhost/micropod/caches?stats=0" | python3 -c "
import sys, json
d = json.load(sys.stdin)
out = {
  \"metrics\": d.get(\"metrics\"),
  \"evictions\": d.get(\"evictions\"),
  \"empty_scopes\": [k for k, v in (d.get(\"scopes\") or {}).items() if not v],
  \"sealed_mode\": (d.get(\"sealed\") or {}).get(\"mode\"),
  \"sealed_queue_depth\": (d.get(\"sealed\") or {}).get(\"queueDepth\"),
}
print(json.dumps(out, indent=2))
"' _ "$HVF_ROOT/run/docker.sock"

  if command -v docker >/dev/null 2>&1; then
    section "HVF ENGINE DOCKER / BUILDKIT / VOLUME USAGE"
    run_ro "HVF docker system df" env DOCKER_HOST="unix://$HVF_ROOT/run/docker.sock" docker system df
    if [[ -x "$MICROPOD_BIN" ]]; then
      printf -- '--- Active container cache explain (up to 5 running) ---\n'
      while IFS= read -r cname; do
        [[ -n "$cname" ]] || continue
        printf '\n[cache explain %s]\n' "$cname"
        "$MICROPOD_BIN" cache explain "$cname" 2>&1 || true
      done < <(DOCKER_HOST="unix://$HVF_ROOT/run/docker.sock" docker ps --format '{{.Names}}' 2>/dev/null | head -n 5)
    fi
  fi
fi

if command -v curl >/dev/null 2>&1; then
  section "LOCAL DEPENDENCY PROXY (127.0.0.1:7677)"
  run_ro "GET http://127.0.0.1:7677/metrics" curl -fsS --max-time 2 http://127.0.0.1:7677/metrics
fi

printf '\nAudit collection complete (read-only).\n'
