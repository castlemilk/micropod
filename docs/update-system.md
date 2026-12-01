# How Micropod updates

One page for every way a Micropod host takes a release, what each path
needs, and what decides which release it sees. Details live in
[updater-admission.md](updater-admission.md) (the app's guarded path),
[rig-upgrade.md](rig-upgrade.md) (the disruptive path),
[runtime-component-update.md](runtime-component-update.md) (the dedicated
runtime), [qualified-release-publication.md](qualified-release-publication.md)
(feeds) and [releasing.md](releasing.md) (the pipeline).

## Host kinds

`micropod update status` names the host kind (the app reports it as
`installationPath.hostKind`, from `runtimeOwnership`).

| Host kind | What runs containers | The app's guarded install | What updates it |
| --- | --- | --- | --- |
| Desktop on the Apple runtime (`existing`) | Apple `container`, no Micropod root helper | **Never available**: nothing coordinates workload admission across the app's relaunch | `micropod update apply --disruptive` (a Cuttlefish rig: `cuttle micropod upgrade`) |
| Dedicated runtime (`managed`) | Apple engine owned by Micropod's root runtime authority | Available with persistent desktop agents and the isolated transport | `micropod update apply`; on a rig `--disruptive`, which then chains `micropod runtime update` |
| HVF machine (`hvf`) | Micropod's own VMM (`micropod machine`), rootless | Available while no root-managed runtime is installed and the bundle declares the workload protocol | `micropod update apply`; the HVF payload with it (`micropod update hvf apply`) |

A fresh 0.14 install defaults to the HVF runtime unless Apple's runtime
store already exists ([InstallOrigin](../Sources/MicropodCore/Support/InstallOrigin.swift)).

## Paths

| Path | Command | Requires | Leaves a record in |
| --- | --- | --- | --- |
| Sparkle, guarded | the app's scheduler; `micropod update apply` (no flags) | app ≥ 0.13.6 (`minimumUpdateVersion` hides newer items from older apps), host kind above, a feed item with `micropodSourceRevision` and workload protocol; policy `guarded` | `~/.micropod/updates/` (continuity receipt) |
| Rig upgrade | `micropod update apply --disruptive [--already-drained] [--version V \| --manifest URL]` | Micropod's signed app installed and writable by this account, same volume as `~/.micropod/releases`, a release with a source revision | `~/.micropod/rig-upgrade/journal.json` (every outcome, refusals included); helper `com.skunkworq.micropod.rig-upgrade` |
| Stage | `micropod update stage [--channel C \| --version V \| --manifest URL]` | network; verifies EdDSA/SHA-256 and the Developer ID seal | `~/.micropod/releases/<version>-<rev>/staged.json` |
| Standalone CLI | `micropod update cli [--rollback]` | a CLI not linked into the app | `~/.micropod/cli-rollback/` |
| HVF payload | `micropod update hvf stage\|apply\|rollback\|prune` | an HVF machine | `~/.micropod/hvf` payload store |
| Dedicated runtime | `micropod runtime update` (chained by the rig upgrade) | root runtime authority | runtime operation journal |
| Recovery | `micropod update recover` (receipt), `micropod update recover --rig` (journal) | | |
| Host settings | `micropod update policy guarded\|disruptive`, `update auto on\|off`, `update channel stable\|qualification` | | `~/.micropod/rig-upgrade/policy.json`; the app's defaults |

`update apply --disruptive` exits 0 when it completed (or there was nothing
to do), 3 when it refused and changed nothing, and 1 otherwise. A refusal
before staging is a `refused` journal too, so a supervisor never has to call
the outcome unknown. An installed app from before 0.13 declares no source
revision; the rig upgrade records it as `unknown` and identifies it by its
version, build and executable digest. The Sparkle floor
(`minimumUpdateVersion`) does not apply to this path.

`update status` shows automatic installation as "not on this host" where
the guarded path can never run, or where the policy is `disruptive`, with
the command that updates the host.

## What a host sees

- **Channel feeds.** `https://castlemilk.github.io/micropod/appcast.xml`
  (stable) and `qualification-appcast.xml` (qualification), from
  `landing/`. The app reads the one its channel names; the CLI reads
  `--feed`, `MICROPOD_UPDATE_FEED`, `--channel`, else the app's saved
  channel, and takes the newest item with an enclosure (informational
  items carry none).
- **Signed release manifest.** Every release carries `release-manifest.json`
  + `.sig` (Ed25519, the key the app embeds). `--version V` resolves
  `releases/download/vV/release-manifest.json` first, so a pinned version
  needs no feed; `cuttle micropod upgrade --version V` does the same.
- **Who writes the feeds.** Only `release.yml`'s `publish-qualified` job,
  from a reviewed `docs/qualified-releases/vX.Y.Z.json`. Its policy picks
  the feed: `workload-preserving-candidate` → qualification;
  `informational` → stable, link only (can never become installable there);
  `workload-preserving-v1` / `hvf-v1` → stable, installable, with
  continuity or HVF qualification evidence. `release/updater-policy.json`
  holds the floor and workload protocol every writer checks.
- **Tag builds reach no feed.** A `v*` tag push builds, signs and publishes
  the GitHub Release (Latest) and its manifest, and writes no appcast. A
  version that has a release can no longer be qualified. v0.14.0 and
  v0.14.1 are such releases: reachable only with `--version`/`--manifest`.

## The pipeline (Taskfile)

`task release:all VERSION=X.Y.Z` runs `release:preflight` → `release:hvf`
(pins `MICROPOD_HVF_RUN_ID`) → `release:qualify` (dispatches
`qualification_version`; a draft with `qualification-source.txt` and
`qualification-appcast.xml`) → `release:record` (writes the record with
`scripts/write_qualified_record.mjs`). The record is merged to master by
pull request; then `task release:publish VERSION=X.Y.Z` dispatches
`publication_version` and runs `release:verify`, which fails unless a feed
offers the version with the signed manifest's DMG signature, length and
source. `release:cut` (the tag build) needs `-- --no-feed`.

The HVF runtime (`micropod-vmm`, `vmlinux-hvf`, `mp-hvf-init.cpio`,
`micropod-oci-tools/`, `hvf-base-disk.ext4.zst`) is inside the app bundle
of every release; there is no separate base-disk asset.
`scripts/stage_hvf_base_disk.sh` and `scripts/fetch_hvf_distribution.sh`
put it there from the pinned `hvf-runtime.yml` run.
