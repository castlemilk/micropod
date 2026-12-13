---
name: release-notes
description: >-
  Craft and publish polished, scannable Micropod GitHub Release notes with clean emoji
  section headers, feature highlights, real benchmark tables, categorized fixes, upgrade
  commands, and cryptographic provenance footers. Use whenever drafting, formatting,
  updating, or publishing release notes or release announcements for a Micropod release
  (e.g. after `task release:publish` or when asked to polish release notes).
---

# Micropod Release Notes

Produce clear, visually structured GitHub Release notes for Micropod releases without
guessing metrics, inventing PR numbers, or dropping qualified-release provenance.

## Workflow

### 1. Gather verified release context

Run the context helper first so every commit, PR, closed issue, asset digest, and
benchmark file comes directly from the repository and qualified-release record:

```bash
bash .agents/skills/release-notes/scripts/gather_release_context.sh <X.Y.Z> [prev-tag]
```

Also inspect any referenced benchmark JSON under `docs/benchmarks/` or matching blog post
under `blog/posts/` before quoting performance numbers.

### 2. Draft the release notes

Read [references/style-guide.md](./references/style-guide.md) and compose the markdown body
using its structure:

1. **Title** (`--title`): `vX.Y.Z — <concise 4–8 word theme>` (never leave the raw
   `workload-preserving updater` boilerplate on public releases).
2. **Hero TL;DR**: 1–2 crisp sentences naming what ships in this release and who benefits,
   followed by a `> [!TIP]` or `> [!NOTE]` channel callout when publishing to the
   `qualification` feed vs `stable`.
3. **Sections** (omit any section that has no real changes in the range):
   - `🚀 Highlights` — 3–5 scannable bullets with bold lead-ins
   - `✨ Features & API` — user-facing capabilities, CLI/API/SDK/MCP additions
   - `⚡ Performance & Benchmarks` — measured deltas with units, hardware/load context,
     honest caveats, and links to raw JSON + blog post / live benchmarks page
   - `🛡️ Reliability, Security & Fixes` — grouped by subsystem (HVF Guest Engine,
     Docker Shim & SharedFS, Runtime & Sandbox, CLI/MCP) with `(#PR)` and `(Fixes #issue)` links
   - `🔧 CI, Build & Developer Experience` — build/test/CI speedups and tooling improvements
   - `📦 Install & Upgrade` — exact copy-paste commands for Cuttlefish rigs
     (`cuttle micropod upgrade`) and desktop/CLI hosts
   - `🔐 Verification & Provenance` — collapsible `<details>` table of signed assets, sizes,
     and SHA-256 digests from `docs/qualified-releases/vX.Y.Z.json`, plus the required
     provenance line (`Source`, `Publication policy`, `Workload protocol`, `Full Changelog` compare URL)

### 3. Verify accuracy before publishing

Check every item before touching GitHub:

- Every PR (`#NNN`) and closed issue appears in `<prev-tag>..vX.Y.Z`.
- Every benchmark number matches the cited JSON/blog/benchmarks source verbatim, with
  units (`ms`, `×`, `GiB`) and measurement context (host, load, sample size).
- Every asset filename, byte size, and SHA-256 matches `docs/qualified-releases/vX.Y.Z.json`.
- No release assets, tags, or draft flags are modified — only the GitHub Release `name` and
  `body` are edited (`scripts/verify_qualified_release.mjs` validates assets, tag, commit,
  and draft state, not `body`/`name`).

### 4. Publish and confirm

Write the notes to a temporary file and update the published GitHub Release:

```bash
gh release edit "vX.Y.Z" -R castlemilk/micropod \
  --title "vX.Y.Z — <concise theme>" \
  --notes-file /tmp/micropod-vX.Y.Z-notes.md
```

Verify the live release body and title render cleanly:

```bash
gh release view "vX.Y.Z" -R castlemilk/micropod --json name,tagName,url,body
```

> **Timing rule:** Only run `gh release edit` *after* `task release:publish VERSION=X.Y.Z`
> has promoted the draft release. Never edit a draft before `release:record` / `release:publish`
> completes, because `release.yml`'s promotion step overwrites the draft title and body once
> when flipping `draft: true -> false`.
