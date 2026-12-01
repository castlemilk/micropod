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

  section "TELEMETRY & OBSERVABILITY (HVF / PROMETHEUS / TRACING)"
  run_ro "micropod telemetry show" "$MICROPOD_BIN" telemetry show
  run_ro "micropod telemetry issues" "$MICROPOD_BIN" telemetry issues
  run_ro "micropod telemetry trace status" "$MICROPOD_BIN" telemetry trace status
  run_ro "micropod telemetry metrics (cache, disk, sealed, janitor, VMM, depproxy)" bash -c '
    "$1" telemetry metrics --format prometheus 2>&1 \
      | grep -E "^(micropod_vmm_(up|uptime_seconds|host_phys_footprint_bytes|balloon_reclaimed_bytes)|micropod_storage_bytes|micropod_cache_(total|disk|budget|units_total|scopes|attach_total|skip_total|evict|sealed_go|janitor|discarded)|micropod_hvf_disk_bytes|depcache_)" \
      | head -n 120 || true
  ' _ "$MICROPOD_BIN"
else
  printf '\nmicropod CLI not found at %s\n' "$MICROPOD_BIN"
fi

if [[ -S "$API_SOCK" ]] && command -v curl >/dev/null 2>&1; then
  section "API SOCKET PROBES ($API_SOCK)"
  run_ro "GET /health" curl -fsS --unix-socket "$API_SOCK" http://localhost/health
  run_ro "GET /v1/rig/health" curl -fsS --unix-socket "$API_SOCK" http://localhost/v1/rig/health
  run_ro "GET /metrics (cache + hvf disk + depproxy lines)" bash -c '
    curl -fsS --unix-socket "$1" http://localhost/metrics \
      | grep -E "^(micropod_cache_(total|disk|budget|units_total|scopes|attach_total|skip_total|evict|sealed_go|janitor)|micropod_hvf_disk_bytes|depcache_|micropod_api_requests_total\{route=\"/v1/caches)" \
      | head -n 90 || true
  ' _ "$API_SOCK"
fi

if [[ -S "$HVF_ROOT/run/docker.sock" ]] && command -v curl >/dev/null 2>&1; then
  section "HVF GUEST CACHE SUMMARY & ACTIVE CONTAINER EXPLAINS"
  run_ro "Derived guest cache & depproxy health summary" bash -c '
    guest_json=$(curl -fsS --unix-socket "$1" "http://localhost/micropod/caches" 2>/dev/null || echo "{}")
    dep_prom=$(curl -fsS --max-time 2 http://127.0.0.1:7677/metrics 2>/dev/null || true)
    python3 - "$guest_json" "$dep_prom" "$2" << "PY"
import json, os, re, sys

raw = sys.argv[1]
dep_prom = sys.argv[2]
hvf_root = sys.argv[3]

try:
    d = json.loads(raw) if raw.strip() else {}
except Exception:
    d = {}

units = d.get("units") or []
scopes = d.get("scopes") or {}
metrics = d.get("metrics") or {}
skips = metrics.get("cache_skip") or {}
actionable_skips = {k: v for k, v in skips.items() if k != "not-installed" and v}
empty_units = sum(1 for u in units if (u.get("bytes") or 0) == 0)
empty_scopes = [k for k, v in scopes.items() if not v]

sealed = d.get("sealed") or {}
sealed_batches = [b for k in (sealed.get("keys") or []) for b in (k.get("batches") or [])]
sealed_err_batches = sum(1 for b in sealed_batches if b.get("errors"))
sealed_failed_batches = sum(1 for b in sealed_batches if b.get("status") == "failed")

def disk_stat(name):
    p = os.path.join(hvf_root, name)
    if not os.path.isfile(p):
        return None
    st = os.stat(p)
    return {"apparentBytes": st.st_size, "allocatedBytes": st.st_blocks * 512}

dep_reqs = {}
dep_bytes = {}
dep_store = None
for line in dep_prom.splitlines():
    m = re.match(r"^depcache_requests_total\{eco=\"([^\"]+)\",tier=\"([^\"]+)\"\}\s+(\d+)", line)
    if m:
        dep_reqs.setdefault(m.group(1), {})[m.group(2)] = int(m.group(3))
    m = re.match(r"^depcache_bytes_total\{eco=\"([^\"]+)\",source=\"([^\"]+)\"\}\s+(\d+)", line)
    if m:
        dep_bytes.setdefault(m.group(1), {})[m.group(2)] = int(m.group(3))
    m = re.match(r"^depcache_store_bytes\s+(\d+)", line)
    if m:
        dep_store = int(m.group(1))

dep_hit_rates = {}
for eco, tiers in sorted(dep_reqs.items()):
    loc = tiers.get("local", 0)
    up = tiers.get("upstream", 0)
    err = tiers.get("error", 0)
    denom = loc + up
    dep_hit_rates[eco] = {
        "local": loc,
        "upstream": up,
        "errors": err,
        "localHitPct": round((loc * 100.0 / denom), 1) if denom else None,
        "localBytes": dep_bytes.get(eco, {}).get("local", 0),
        "upstreamBytes": dep_bytes.get(eco, {}).get("upstream", 0),
    }

top_units = sorted(units, key=lambda u: u.get("bytes") or 0, reverse=True)[:8]
summary = {
    "totals": d.get("totals"),
    "budget": d.get("budget"),
    "cacheDisk": d.get("cacheDisk"),
    "emptyUnitCount": empty_units,
    "nonEmptyUnitCount": len(units) - empty_units,
    "emptyScopeCount": len(empty_scopes),
    "emptyScopes": empty_scopes,
    "topUnits": [
        {"scope": u.get("scope"), "unit": u.get("unit"), "layer": u.get("layer"), "bytes": u.get("bytes"), "files": u.get("files"), "inUse": u.get("inUse")}
        for u in top_units if (u.get("bytes") or 0) > 0
    ],
    "attachTotal": sum((metrics.get("cache_attach") or {}).values()),
    "actionableSkips": actionable_skips,
    "janitorPasses": metrics.get("cache_janitor_passes"),
    "janitorShortfalls": metrics.get("cache_janitor_shortfalls"),
    "evictions": d.get("evictions"),
    "sealedGo": {
        "mode": sealed.get("mode"),
        "usedBytes": sealed.get("usedBytes"),
        "maxBytes": sealed.get("maxBytes"),
        "batchesTotal": len(sealed_batches),
        "batchesFailed": sealed_failed_batches,
        "batchesWithErrors": sealed_err_batches,
    } if sealed else None,
    "hostDisks": {
        "os": disk_stat("disk.ext4"),
        "cache": disk_stat("caches.ext4"),
    },
    "depproxy": {
        "storeBytes": dep_store,
        "ecosystems": dep_hit_rates,
    } if dep_reqs or dep_store is not None else None,
}
print(json.dumps(summary, indent=2))
PY
  ' _ "$HVF_ROOT/run/docker.sock" "$HVF_ROOT"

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

printf '\nAudit collection complete (read-only).\n'
