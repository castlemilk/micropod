# Micropod Release Notes Style Guide

Use this layout and tone whenever writing GitHub Release notes for Micropod.

## Visual & Editorial Principles

- **Scannable first:** Readers skim on GitHub. Lead every bullet with a **bold phrase**,
  keep bullets to 1–2 lines, and put deep asset hashes inside a collapsible `<details>` block.
- **Intentional emoji taxonomy:** Use one consistent emoji per top-level section header
  (below). Do **not** sprinkle random emojis inside every sentence or table cell.
- **Concrete engineering prose:** Prefer measured facts (`2.0 ms create`, `13.4× faster /system/df`,
  `58 coalesced ext4 journal commits`) over marketing fluff ("blazing fast", "game-changing").
- **Honest caveats:** Whenever quoting benchmarks, state the host, load/baseline, and any
  caveat (e.g., live rig vs clean-room, cold vs warm cache, POSIX SIGTERM grace period).
- **Skip empty sections:** If a patch release has no new API features or no new benchmark
  runs, omit that section completely instead of writing "None".
- **Preserve qualified-release provenance:** Always keep the `Source`, `Publication policy`,
  and `Workload protocol` line in the footer so automated auditors and operators retain
  exact traceability.

## Section Taxonomy

| Section | Emoji & Header | What belongs here |
| --- | --- | --- |
| Headline summary | `## 🚀 Highlights` | 3–5 highest-impact takeaways across the whole release |
| New capabilities | `## ✨ Features & API` | New CLI flags, API/proto fields, SDKs, MCP tools, engine features |
| Measured speedups | `## ⚡ Performance & Benchmarks` | Summary KPI table + before/after or competitor comparison + links to raw JSON & blog/benchmarks page |
| Stability & security | `## 🛡️ Reliability, Security & Fixes` | Bug fixes, concurrency/atomicity/confinement hardening, grouped by subsystem |
| Engineering & CI | `## 🔧 CI, Build & Developer Experience` | CI runtime reductions, test reliability, lint/guardrail improvements |
| Rollout commands | `## 📦 Install & Upgrade` | Copy-paste upgrade commands for Cuttlefish rigs (`cuttle micropod upgrade`) and desktop/CLI |
| Assets & audit trail | `## 🔐 Verification & Provenance` | Collapsible signed-asset SHA-256 table, Ed25519 manifest note, source SHA, policy, full compare link |

## Channel Callout

Include a GitHub-flavored alert right below the opening TL;DR when publishing a
qualification-channel candidate:

```markdown
> [!NOTE]
> **Qualification release** (`workload-preserving-candidate` → `qualification-appcast.xml`).
> Signed, notarized, and Ed25519-manifest verified. Promote to `hvf-v1` on the stable feed
> once rig upgrade/rollback qualification evidence is recorded.
```

For a stable `hvf-v1` release, replace with:

```markdown
> [!TIP]
> **Stable release** (`hvf-v1` → `appcast.xml`). Signed, notarized, and qualified on live
> Cuttlefish HVF rigs (upgrade + rollback verified).
```

## Benchmark Block Template

Use a crisp markdown table with right-aligned numeric columns and a short context caption
above or below it:

```markdown
## ⚡ Performance & Benchmarks

Measured live on **Gamma** (18-core Apple M5 Max, 128 GiB RAM, macOS 26.5.1, 16 vCPU HVF VM, `alpine:3.20`, `n=10`):

| Operation | Micropod HVF | Baseline / Comparison | Speedup |
| --- | ---: | ---: | ---: |
| `container create` (p50) | **2.02 ms** | 45.2 ms *(Docker Desktop)* | **22×** |
| `exec start` (p50) | **4.57 ms** | 19.6 ms *(Docker Desktop)* | **4.3×** |
| `10× concurrent lifecycles` | **635.5 ms** | 2,620 ms *(Docker Desktop)* | **4.1×** |
| `GET /system/df?type=volume` | **0.80 ms** | 174.12 ms *(v0.23.2)* | **217×** |

📊 Full breakdown: [Blog Post](https://castlemilk.github.io/micropod/blog/<slug>/) · [Live Benchmarks](https://castlemilk.github.io/micropod/benchmarks/) · [Raw JSON](https://github.com/castlemilk/micropod/blob/master/docs/benchmarks/<path>.json)
```

## Install & Upgrade Block Template

Always respect `AGENTS.md` (Cuttlefish rigs upgrade via `cuttle micropod upgrade`, never
`micropod update apply`):

````markdown
## 📦 Install & Upgrade

**Cuttlefish CI rigs** (drains intake cleanly, stages before pausing, verifies health):
```bash
# Qualification channel:
cuttle micropod upgrade --channel qualification --version X.Y.Z --yes

# Stable channel (once promoted to hvf-v1):
cuttle micropod upgrade --version X.Y.Z --yes
```

**macOS Desktop & standalone CLI**:
- Download `Micropod.dmg` or `Micropod.X.Y.Z.tgz` below (Developer ID signed & Apple notarized).
- Or verify cryptographically against the embedded Ed25519 key:
  ```bash
  task release:verify VERSION=X.Y.Z CHANNEL=qualification
  ```
````

## Provenance & Assets Footer Template

```markdown
## 🔐 Verification & Provenance

<details>
<summary>Signed release assets & SHA-256 digests (Ed25519 manifest verified)</summary>

| Asset | Size | SHA-256 |
| --- | ---: | --- |
| `Micropod.dmg` | 321.1 MiB | `<sha256>` |
| `Micropod.X.Y.Z.tgz` | 291.4 MiB | `<sha256>` |
| `release-manifest.json` | 6.4 KiB | `<sha256>` |
| `release-manifest.json.sig` | 89 B | `<sha256>` |

</details>

- **Full Changelog:** [`vPREV...vX.Y.Z`](https://github.com/castlemilk/micropod/compare/vPREV...vX.Y.Z)
- **Go SDK Tag:** `sdk/go/vX.Y.Z`
- **Provenance:** Source `<40-char-sha>` · Publication policy `<policy>` · Workload protocol `1` · Qualification run [`<run-id>`](https://github.com/castlemilk/micropod/actions/runs/<run-id>)
```
