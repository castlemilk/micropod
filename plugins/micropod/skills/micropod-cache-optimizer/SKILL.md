---
name: micropod-cache-optimizer
description: Review, audit, and optimize cache utilization across Micropod's entire storage and cache stack (15-ecosystem persistent caches.ext4, L0/L1 layers, sealed Go build store, BuildKit, content-addressed build-context cache, SharedFS chunk store, virtual disks, OCI images, and sandbox checkpoints). Diagnoses cache misses/skips, cross-scope duplication, trust-tier safety, crash-fence health, and observability gaps, then produces a structured Options Report with quantified reclaim/speedup estimates and reversible commands.
---

# Micropod Cache Utilization Review & Optimizer

Use this workflow to perform an end-to-end cache audit on a Micropod host or codebase, uncover wasted bytes, cache misses, policy misconfigurations, and observability blind spots, and present **concrete optimization options** with measured tradeoffs before making any destructive changes.

> **Safety Rule:** Auditing is strictly **read-only** until the user approves an option. Always run `micropod cache prune --dry-run` (or MCP `cache_prune` without `apply: true`) to report exact reclaimable bytes before ever evicting data.

## Micropod's Cache Architecture (What to Audit)

Micropod manages **five distinct cache and storage layers** — a thorough review inspects ALL of them, not just one:

1. **HVF 15-Ecosystem Persistent Dependency Caches (`caches.ext4`)**
   - Mounted inside the shared HVF VM; automatically attached via env vars + mounts across 15 tools: `gomod`, `gobuild`, `npm`, `pnpm`, `yarn`, `yarnberry`, `pip`, `uv`, `cargo`, `corepack`, `maven`, `gradle`, `bun`, `sccache`, `playwright`.
   - **L0 (fleet-shareable, content-hash-verified):** `gomod`, `npm`, `pnpm` (shared across scopes when `--share-l0 on`).
   - **L1 (scope-isolated build caches):** `gobuild`, `cargo`, `pip`, `uv`, `yarn`, `yarnberry`, `corepack`, `maven`, `gradle`, `bun`, `sccache`, `playwright`.
   - **Sealed Go build store:** immutable std/mod Go cache series served via overlayfs (`metacopy`) for high-concurrency Go jobs.
   - **Safety guarantees:** POSIX default ACLs across UIDs, volatile CoW overlayfs upperdirs for `untrusted` containers, and crash fence (`.dirty` marks, `.meta/clean-stop`, `.trash` recovery).
2. **Host Content-Addressed Build-Context Cache (`~/.micropod/builds/cache`)**
   - Tree-hash-keyed extracted Docker build contexts; LRU-capped (`MICROPOD_BUILD_CACHE_MAX_BYTES`, default 5 GiB). Inspected via `micropod build-cache stats` / MCP `build_cache_stats`.
3. **SharedFS Chunk Store & Views (`~/micropod/share-cache`)**
   - SHA-256 / 256 KiB content-addressed chunk store + APFS `clonefile` views. Inspected via `micropod share list`, cleaned via `micropod share gc`.
4. **HVF Virtual Disks, Containerd/OCI Images, BuildKit & Volumes (`~/.micropod/hvf/`)**
   - Sparse APFS ext4 images (`disk.ext4` OS/containerd/BuildKit + `caches.ext4`). Inspected via `micropod machine disk --json`, `micropod df --json`, and `docker system df -v`.
5. **Sandbox Base Disks, Checkpoints & Staged Updates (`~/.micropod/sandbox/`, `~/.micropod/releases/`)**
   - Ephemeral VM base images, saved APFS CoW checkpoints, and staged release payloads (`micropod update hvf status`).

## Step 1: Collect Complete Read-Only Audit Evidence

Run the bundled read-only collector script (or execute the commands / MCP tools below):

```bash
bash "$(dirname "$0")/scripts/collect_cache_audit.sh"
```
*(Or invoke directly from the installed skill directory: `bash <skill-dir>/scripts/collect_cache_audit.sh`.)*

If using MCP tools or running commands manually, collect every one of these inputs:

| Layer | CLI Command | MCP Tool / REST Endpoint |
|---|---|---|
| Machine & API health | `micropod status --json` | `rig_health` / `GET /v1/rig/health` |
| 15-tool cache overview | `micropod cache status --json` | `cache_status` / `GET /v1/caches` |
| Per-scope & per-unit breakdown | `micropod cache ls --json` | `cache_ls` / `GET /v1/caches` |
| Active cache & trust policy | `micropod cache policy --json` | `cache_policy` / `GET /v1/caches/policy` |
| Cross-scope Go build duplication | `micropod cache dedupe --buckets 32 --json` | `cache_dedupe` / `GET /v1/caches/dedupe?buckets=32` |
| Per-container attach/skip diagnosis | `micropod cache explain <id> --json` | `cache_explain` / `GET /v1/caches/explain/{id}` |
| Dry-run prune simulation (reclaimable) | `micropod cache prune --older-than 14d --dry-run --json` | `cache_prune` (`apply: false`) |
| Sparse vs virtual ext4 disk sizes | `micropod machine disk --json` | `GET /v1/rig/capacity` |
| Engine capacity & PSI pressure | `micropod machine capacity --json` | `GET /v1/rig/capacity` |
| Build-context cache | `micropod build-cache stats` | `build_cache_stats` |
| SharedFS active views | `micropod share list` | `share_list` |
| Container/Image/Volume disk usage | `micropod df --json` | `df` / `GET /v1/usage` |
| Docker/BuildKit breakdown (if HVF running) | `docker system df -v` | Docker Engine socket |
| Telemetry & Prometheus metrics | `micropod telemetry health` & `micropod telemetry issues --json` | `telemetry_health`, `telemetry_issues`, `GET /metrics`, `GET /v1/ci/metrics` |
| Host disk allocation | `du -sh ~/.micropod/* ~/.micropod/hvf/* 2>/dev/null` + `ls -lsh ~/.micropod/hvf/*.ext4` | Local filesystem |

> **Important sparse-file nuance on macOS APFS:** Always compare **apparent/virtual size** (`ls -lh`) against **real allocated host blocks** (`ls -lsh` or `stat -f '%b * 512'`). A 32 GiB sparse `caches.ext4` with 1.5 GiB allocated on APFS is healthy; a 32 GiB `caches.ext4` with 31 GiB allocated and no janitor cap is an imminent ENOSPC risk!

## Step 2: Run the 10-Point Cache Diagnostic Checklist

Evaluate every item against the collected evidence:

1. **Disk & Budget Headroom:**
   - Is `caches.ext4` mounted and healthy (`sharedCachesOffReason == nil`)?
   - Is `budget.maxBytes` unbounded (`0`)? Without `maxBytes`, `maxAgeDays`, and `minFreeBytes`, `caches.ext4` grows until ext4 fills up.
   - How close is `totals.totalBytes` to `budget.maxBytes` and the ext4 filesystem capacity? (Warning at >= 75%, critical at >= 88%.)
   - Are sparse APFS blocks significantly larger than logical `totals.totalBytes`? (ext4 does not automatically punch holes back to APFS after large deletions without `fstrim` or offline compaction — flag sparse bloat if host allocated bytes >> logical used bytes!)
2. **L0 Cross-Scope Sharing (`sharedL0`):**
   - Is `sharedL0` disabled while multiple scopes store duplicate `gomod`, `npm`, or `pnpm` caches? Enabling `--share-l0 on` collapses duplicate immutable package stores across scopes immediately.
3. **Go Build-Cache Cross-Scope Duplication (`cache dedupe`):**
   - Check `estimatedFullDuplicateBytes` and `duplicateObjects / totalObjects`. If > 15% duplicate across scopes, flag scope consolidation, `--go-trimpath on`, or sealed Go store tuning.
4. **Scope Fragmentation & Stale Units (`cache ls`):**
   - Look for one-off or abandoned scopes (e.g., per-PR or per-branch scopes older than 7–14 days) consuming significant bytes while idle.
   - Measure exact reclaimable bytes for `older-than 7d`, `14d`, and `30d` via `--dry-run`.
5. **Attach/Skip Failures & Silent Cache Misses (`cache explain`):**
   - Inspect running or recently exited containers. Check for:
     - `policyDigest` mismatch (container created before latest policy update).
     - `trustFrom == "claim-refused"` (container asked for `trusted`, refused under `defaultTrust=untrusted`, so writes go to discarded CoW overlayfs and NEVER warm the cache!).
     - `proxy` skips (`request-env`, `npmrc-registry`, `goenv-proxy`, `proxy-unreachable`, `reader-tier`).
     - Tools skipped due to custom env vars (`GOMODCACHE`, `GOCACHE`, `NPM_CONFIG_CACHE`, `CARGO_HOME`, etc.) already set in the image or Dockerfile.
6. **Crash-Fence & Dirty-Unit Hygiene:**
   - Check `totals.dirtyCount`, `discardedAtStart`, and `keptAtStart`. Repeated unclean stops (missing `micropod machine autostart on` clean logout hook or SIGKILLed VMM) discard dirty cache units and force cold rebuilds.
7. **Dependency Proxy Wiring (`goProxy`, `npmRegistry`):**
   - On multi-runner CI rigs, missing `goProxy` / `npmRegistry` means every cold L0 miss hits the public internet instead of a local LAN/rig depproxy.
8. **Host-Side Secondary Caches (Build Contexts, SharedFS, Sandbox, Releases):**
   - Check `~/.micropod/builds/cache` (`contentAccountingComplete`, unknown entries, unused space vs 5 GiB cap).
   - Check `~/micropod/share-cache` unreferenced chunks (`micropod share gc`).
   - Check stale sandbox base disks / old HVF release payloads (`micropod update hvf prune`, `micropod sandbox prune`).
9. **BuildKit & OCI Image Bloat:**
   - Check `docker system df -v` / `micropod df`: dangling layers, multi-arch bloat, unused BuildKit cache layers inside `disk.ext4`.
10. **Observability & App Telemetry Gaps:**
    - Check whether cache metrics are exposed in `/metrics` and `/v1/ci/metrics`, whether hit/miss ratios or per-container attach rates are tracked over time, whether `observability.yaml` is configured, and whether the desktop `CacheView` / `MenuBarCacheView` surface all active layers, policy controls, dedupe estimates, and alerts.

## Step 3: Produce the Structured Options Report

Present findings in this exact structure so the user can compare tradeoffs and choose cleanly:

### 1. Executive Cache Utilization Snapshot
A single table covering **every layer** (HVF `caches.ext4` L0 & L1, HVF `disk.ext4` images/BuildKit, Build-Context Cache, SharedFS Chunk Store, Sandbox Disks/Checkpoints, Staged Releases):
- Columns: `Layer | Path / Store | Logical Used | Host APFS Allocated | Cap / Virtual | Reclaimable (Measured) | Health`

### 2. Deep-Dive Findings
- **15-Ecosystem Breakdown:** Top units by bytes, L0 vs L1 ratio, scope count, idle age distribution, dirty/in-use counts, sealed Go store status.
- **Policy & Safety Posture:** Current `mode`, `defaultTrust`, `sharedL0`, `budget` (`maxBytes`, `maxAgeDays`, `minFreeBytes`), `dockerSocket`, `defaultLimits`, proxy wiring, crash-fence recovery history.
- **Deduplication & Explain Findings:** `cache dedupe` duplicate % and estimated reclaimable bytes; any `cache explain` skip or `claim-refused` findings.
- **Host vs Guest Accounting Discrepancies:** Sparse disk bloat, unmounted/stale legacy paths, or uncounted directories.

### 3. Ranked Optimization Options (With Tradeoffs)
Group actionable recommendations into **3–4 clear options** so the user can pick their comfort level:
- **Option A — Zero-Disruption Quick Wins** (e.g., enable `--share-l0 on`, set sane janitor bounds `--max-bytes` / `--max-age-days` / `--min-free-bytes`, prune idle stale units > 14d, prune old HVF payloads, run `share gc`).
- **Option B — Deduplication & Warm-Hit Acceleration** (e.g., consolidate fragmented scopes, enable `--go-trimpath on`, configure local `goProxy`/`npmRegistry`, fix `cache explain` skips, switch dev laptop `--default-trust` / `--default-limits`, add BuildKit `--mount=type=cache`).
- **Option C — Deep Reclaim & Storage Re-Architecture** (e.g., partial Go build prune, Docker/BuildKit prune, offline `caches.ext4` resize via `micropod machine disk grow --cache`, sparse compaction, or moving runtime root to external APFS SSD via `micropod storage set ... --migrate`).
- **Option D — CI Rig / Multi-Tenant Hardening** (if applicable: `--default-trust untrusted`, `--docker-socket any`, explicit `--allow-scopes`, autostart clean-stop LaunchAgent).

For **every** option, specify:
- **Exact command(s) or code/config change**
- **Measured / estimated impact** (bytes reclaimed or seconds saved)
- **Risk & blast radius** (e.g., none / next cold build adds ~N sec / requires brief VM stop)
- **Rollback command**

### 4. Observability & App Improvement Opportunities
List concrete gaps discovered in telemetry, Prometheus/OTLP metrics, API/MCP visibility, CLI diagnostics, or the macOS desktop/menu-bar app (`CacheView`, `MenuBarCacheView`, `DashboardView`), prioritized by P0 / P1 / P2 with exact file or endpoint references when auditing the Micropod codebase itself.
