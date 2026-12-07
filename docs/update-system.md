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
| Sparkle, guarded | the app's scheduler; `micropod update apply` (no flags) while the app runs | app ≥ 0.13.6 (`minimumUpdateVersion` hides newer items from older apps), host kind above, a feed item with `micropodSourceRevision` and workload protocol; policy `guarded` | `~/.micropod/updates/` (continuity receipt) |
| Rig upgrade | `micropod update apply --disruptive [--drain] [--version V \| --manifest URL]`; plain `micropod update apply` under policy `disruptive` | Micropod's signed app installed and writable by this account, same volume as `~/.micropod/releases`, a release with a source revision | `~/.micropod/rig-upgrade/journal.json` (every outcome, refusals included); helper `com.skunkworq.micropod.rig-upgrade` |
| Hard replacement | `micropod update replace`, `micropod update apply --force \| --from <app\|tgz\|dmg>`, and plain `micropod update apply` when the app is not running | a release to download, or a local app, tarball or DMG | none: it replaces the bundle (or `~/.micropod/current`) and the `~/.local/bin` links, stages the HVF payload and activates it even while containers run, restarts `com.skunkworq.micropod.api`, and relaunches the app if it ran. No drain, no journal; the retained `com.skunkworq.micropod.service.*` jobs are left as they are. |
| Stage | `micropod update stage [--channel C \| --version V \| --manifest URL]` | network; verifies EdDSA/SHA-256 and the Developer ID seal | `~/.micropod/releases/<version>-<rev>/staged.json` |
| Standalone CLI | `micropod update cli [--rollback] [--wait-idle] [--no-activate-hvf]` | a CLI not linked into the app; it activates the staged HVF payload at once, even while containers run, unless `--wait-idle` or `--no-activate-hvf` | `~/.micropod/cli-rollback/` |
| HVF payload | `micropod update hvf stage\|apply\|rollback\|prune` | an HVF machine | `~/.micropod/hvf` payload store |
| Dedicated runtime | `micropod runtime update` (chained by the rig upgrade) | root runtime authority | runtime operation journal |
| Recovery | `micropod update recover` (receipt), `micropod update recover --rig` (journal) | | |
| Acceptance | `micropod update verify [--automatic] [--image IMAGE]` | the app, a dedicated (managed) desktop and no retained update transaction; it runs its own test containers | `~/.micropod/updates/verification/` |
| Host settings | `micropod update policy guarded\|disruptive`, `update auto on\|off`, `update channel stable\|qualification` | `auto` and `channel` need the app running | `~/.micropod/rig-upgrade/policy.json`; the app's defaults |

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

### Commands at a glance

| Command | What it does | Interrupts containers |
| --- | --- | --- |
| `micropod update [status] [--json]` | the app's, the CLI's and the HVF payload's versions, and the policy | no |
| `micropod update check` | asks the app to check now; a standalone CLI asks the release channel | no |
| `micropod update stage` | downloads and verifies a release and pre-stages its HVF payload | no |
| `micropod update apply` | the app's guarded install; a hard replacement when the app is not running; a rig upgrade under policy `disruptive` | the last two, yes |
| `micropod update apply --disruptive` | a rig upgrade ([rig-upgrade.md](rig-upgrade.md)) | yes |
| `micropod update apply --abandon` | drops a rig upgrade that has not stopped anything | no |
| `micropod update replace` | a hard replacement | yes |
| `micropod update recover [--rig]` | reconciles a retained update transaction; with `--rig`, resumes or rolls back a rig upgrade | it may |
| `micropod update verify` | the dedicated desktop's acceptance test across an app update | it runs test containers |
| `micropod update cli [--rollback]` | updates or rolls back a standalone CLI | yes, unless `--wait-idle` |
| `micropod update policy guarded\|disruptive` | how this host takes releases | no |
| `micropod update auto on\|off\|status [--idle-after S]` | the app's automatic installs (needs the app) | no |
| `micropod update channel stable\|qualification` | the app's channel (needs the app) | no |
| `micropod update hvf status\|stage\|apply\|rollback\|prune` | the engine payload; `apply` and `rollback` are refused (exit 75) while containers run unless `--force` | with `--force`, yes |

## What a host sees

- **Channel feeds.** `https://castlemilk.github.io/micropod/appcast.xml`
  (stable) and `qualification-appcast.xml` (qualification), from
  `landing/`. The app reads the one its channel names
  (`micropod update channel stable|qualification` sets it; the app must be
  running). The CLI uses `--channel`, else the app's saved channel, else
  `stable`.
- **How the CLI picks a release** (`update cli`, `update stage`,
  `update apply --disruptive`, `update replace`), first match wins:
  1. `--manifest URL`: that signed manifest.
  2. `--version V`: `releases/download/vV/release-manifest.json`, else that
     version's item in the channel feed.
  3. The stable channel with no `--feed` or `MICROPOD_UPDATE_FEED`: GitHub's
     Latest release, `releases/latest/download/release-manifest.json`.
  4. The channel feed's newest item with an enclosure (informational items
     carry none), read through its signed manifest when there is one.

  GitHub's Latest release is the newest publication with an installable
  stable policy (`hvf-v1`, `workload-preserving-v1`), or a tag build that
  was the highest version when it was cut. A qualification publication is
  never marked Latest.
- **Signed release manifest.** Every release carries `release-manifest.json`
  + `.sig` (Ed25519, the key the app embeds). A pinned version needs no
  feed; `cuttle micropod upgrade --version V` resolves it the same way.
- **Who writes the feeds.** Only `release.yml`'s `publish-qualified` job,
  from a reviewed `docs/qualified-releases/vX.Y.Z.json`. Its policy picks
  the feed: `workload-preserving-candidate` → qualification;
  `informational` → stable, link only (can never become installable there);
  `workload-preserving-v1` / `hvf-v1` → stable, installable, with
  continuity or HVF qualification evidence. `release/updater-policy.json`
  holds the floor and workload protocol every writer checks.
- **Tag builds reach no feed.** A `v*` tag push builds, signs and publishes
  the GitHub Release (Latest when it is the highest version) and its
  manifest, and writes no appcast. The app never offers it; the CLI's
  stable channel takes it while it is Latest. A version that has a release
  can no longer be qualified. v0.14.0 and v0.14.1 are such releases, now
  reachable only with `--version`/`--manifest`.

## Automatic installs: what idle means

`micropod update auto on [--idle-after SECONDS]` (0 to 3600; the default is
600) turns on the app's automatic checks and installs. It needs the app
running. The app checks hourly. It installs by itself only when all of
these hold:

- an update is available or downloaded, and automatic installation is on;
- the policy is `guarded` (`disruptive` keeps the checks and never installs);
- the app is not the frontmost app;
- there has been no keyboard or mouse input for the idle time;
- no rig upgrade is in flight.

Running containers do not block it: the machine and the launchd-owned
services keep running while the app is replaced.

## After an app-only update: mixed versions

A Sparkle update replaces `/Applications/Micropod.app` and relaunches the
app. It does not restart what launchd owns, and it does not stage or
activate an engine payload. Afterwards these can report older versions
than the app:

| Component | Runs | Moves to the new release with |
| --- | --- | --- |
| The engine payload (`hvf-machine`) | `~/.micropod/hvf/versions/<version>-<rev>/` | `micropod update hvf stage --from /Applications/Micropod.app`, then `micropod update hvf apply` (exit 75 while containers run) |
| The API, LaunchAgent `com.skunkworq.micropod.api` | the bundle's `MicropodAPI`, loaded when it started | a restart of the job: `launchctl kickstart -k gui/$(id -u)/com.skunkworq.micropod.api` (sandboxes it hosts end) |
| The machine's supervisor, `com.skunkworq.micropod.machine` | the CLI binary it started with | the next machine restart |
| Retained services, `com.skunkworq.micropod.service.<id>` | a copy under `~/.micropod/services/payloads/` | only a rig upgrade |

To see them:

```bash
micropod update status          # app, CLI, and "HVF runtime — <current> (running <version>)"
curl -s --unix-socket ~/.micropod/api.sock -X POST -H 'Content-Type: application/json' -d '{}' \
  http://localhost/api/micropod.v1.SystemService/Ping | jq '.components[] | {name, version, state}'
```

`micropod update apply --disruptive` (on a Cuttlefish rig, `cuttle micropod
upgrade`) moves all of them in one operation.

Micropod's own docker command (`micropod-docker`, [docker-cli.md](docker-cli.md)) is in the app bundle, and
`micropod docker cli install` links it from the bundle's stable path, so it moves with the app on every path above.
Where docker is wired to the engine, the app at launch and `micropod update replace` also make its default links
(`docker` in `~/.local/bin`) only when no other container engine is installed and `micropod docker cli uninstall` did
not opt out.
`micropod update status` shows its version (`Docker command — …`).

## Rollback

| Command | What it does |
| --- | --- |
| `micropod update hvf rollback [--force]` | boots the last known-good engine payload. After a successful apply that is the current one, so it changes nothing. |
| `micropod update hvf rollback --previous [--force]` | boots, probes and activates the payload before the current one: the revert of an apply. |
| `micropod update recover --rig` | resumes or rolls back an interrupted rig upgrade, retries a rollback that gave up, releases its drain. |
| `micropod update cli --rollback` | a standalone CLI: restores the previous CLI, MCP and API binaries and payload. |
| `micropod update replace --version X.Y.Z` | hard-replaces the app with a named release, an older one included. |

Both `hvf rollback` forms are refused (exit 75) while containers run,
unless `--force`. A rig upgrade that fails a step or its health gate rolls
itself back ([rig-upgrade.md](rig-upgrade.md#rollback)).

## Cuttlefish rigs

On a rig whose jobs Cuttlefish runs, Cuttlefish owns updates.
`cuttle micropod upgrade` stages the release, pauses intake and hands back
running work, then runs `micropod update apply --disruptive
--already-drained`, and restores intake. Set the host's policy to
`disruptive` (`micropod update policy disruptive`) so the app never
installs a Sparkle update by itself there, and do not run
`micropod update apply` by hand.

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
