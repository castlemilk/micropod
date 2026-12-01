# Cutting a desktop Apple-runtime rig over to the HVF machine

The procedure for Gamma-64GB: Micropod 0.13.9 as a desktop app on Apple's
`container` 1.5.0 (no dedicated runtime), a Cuttlefish rig reported as
"desktop app only", about 36 GB of Apple images and containers. It applies
to any host of that kind. [update-system.md](update-system.md) explains the
update paths it uses.

## Target state and why

| | Stay a desktop Apple-runtime host on 0.14.1 | Become an HVF-machine host (recommended) |
| --- | --- | --- |
| Container start | One VM per container: ~0.5–0.9 s, ten at once 6.5–9 s; the Apple apiserver serialises deletes and reads (`docs/performance.md`, `docs/native-runtime.md`). The 42 s cold `docker run` fits this, though it was not measured. | One shared VM: `docker run --rm` in 0.1–0.25 s (`docs/shared-engine-rig.md`). |
| Updates | The app's guarded install can never run. Every update is disruptive. | Guarded rootless install is available. Rigs still use `update policy disruptive`. |
| Isolation | A VM per attempt. | One kernel, one image store and one BuildKit cache for every job. Docker-in-VM jobs need Cuttlefish's shared-engine mode, and its host-access check: on 29 Nov Gamma served `*:5560`, `*:5000`, `*:7000` and `*:3000` (Cuttlefish `consolidated-rig.md`). Until those listen on loopback only, the rig does not advertise `docker-in-vm` and takes only other jobs. |
| Fleet | Different from the primary rig. | Same as the primary rig (`micropod machine serve`, shared engine). |
| One-off cost | None. | Starts empty, so images are pulled again. Needs `zstd` on the host. Grow the 4 GiB OS disk. Re-wire Cuttlefish. |

Recommendation: become an HVF-machine host. Leave the Apple runtime installed
but disabled, and leave its store untouched, so rollback is a switch, not a
restore. Remove the store after a week of clean running. If the shared-engine
trust model is not acceptable for Gamma's jobs, stop after phase 2: that is
the "stay" option, with nothing else changed.

## What the v0.14.1 release must carry

The procedure pins the version, so it needs no appcast entry. v0.14.1 is a
tag build and is on no feed. Check the release first:
`scripts/release_verify.sh 0.14.1` passes every check except the feed. The
release must have:

- `Micropod.dmg`, `Micropod.0.14.1.tgz`, both `.sha256` files, and
  `release-manifest.json` + `.sig`. The manifest must verify against the key
  the app embeds.
- In the manifest: `minimumUpdateVersion` ≤ 0.13.9 (it is 0.13.6),
  `sourceRevision` 3843eb93cdec…, and `hvfPayload.files` naming `micropod-vmm`,
  `vmlinux-hvf`, `mp-hvf-init.cpio`, `micropod-oci-tools/*` and
  `hvf-base-disk.ext4.zst`. These are inside the app bundle. There is no
  separate base-disk asset, and none is needed.
- An app whose Info.plist declares `MicropodSourceRevision`, and whose
  `micropod-vmm` is Developer ID signed with the hypervisor entitlement.
  `verify_release_payload.sh` in `release.yml` checked both.

The published v0.14.1 meets all of this. It was built from 3843eb93, so it
does not include the fixes in this change, and none of the steps below
depend on them. Gamma's 0.13.9 already declares its source revision, so
v0.14.1's own CLI upgrades it.

## Before you start

Run everything over SSH as the user who owns `/Applications/Micropod.app`
and is logged in at the console: launchd's GUI domain needs that session.

```sh
export PATH="$HOME/.local/bin:/opt/homebrew/bin:$PATH"
micropod version; micropod update status; cuttle micropod status; cuttle agent status
command -v zstd || brew install zstd
df -h "$HOME"                                   # 40 GiB free at least
du -sh "$HOME/Library/Application Support/com.apple.container"

B="$HOME/cutover-backup-$(date +%Y%m%d)"; mkdir -p "$B"
cp ~/Library/LaunchAgents/dev.cuttlefish.agent.desktop.plist "$B/" 2>/dev/null || true
cp ~/.cuttlefish/rig.conf "$B/" 2>/dev/null || true
cp ~/.micropod/runtimes.json "$B/"
defaults export com.skunkworq.micropod "$B/com.skunkworq.micropod.plist"
docker context ls >"$B/docker-contexts.txt"
container list --all >"$B/apple-containers.txt"; container image list >"$B/apple-images.txt"
```

The Apple store itself is not backed up, because nothing below writes to it.
Note any long-running containers in `apple-containers.txt`. They keep running
under Apple's apiserver, but Micropod stops managing them once Apple is
disabled. Recreate the ones CI needs on the HVF machine.

Copy the cutover script to Gamma from a checkout of this change:
`scp scripts/rig_cutover_hvf.sh gamma:` (or fetch it from the merge commit).

## Phase 1: stop intake

```sh
RIG=<this rig's runner id, as `cuttle micropod status` shows it>
cuttle runners pause "$RIG"          # control plane
cuttle agent pause --wait 30m        # this Mac; returns once idle
```

Pause first. `cuttle micropod upgrade` reopens only intake it closed itself.
A pause already in force stays, so the rig stays paused through phases 2–4.

## Phase 2: Micropod 0.13.9 → 0.14.1, still on Apple

```sh
cuttle micropod upgrade --version 0.14.1 --print-commands    # read the plan
cuttle micropod upgrade --version 0.14.1 --yes
```

This runs v0.14.1's own signed CLI. It fetches the signed manifest, verifies
the tarball and signatures, and runs `micropod update stage --manifest …` and
then `micropod update apply --disruptive --already-drained …` (the journal is
`~/.micropod/rig-upgrade/journal.json`). It then verifies.

- Exit 0: upgraded.
- Exit 3: refused, nothing changed. Read the reason in `micropod update status`.
- Exit 4: outcome unknown. Run `micropod update status`, then `cuttle micropod recover`.

If `cuttle` cannot run it, the same steps by hand:

```sh
W=$(mktemp -d); cd "$W"
M=https://github.com/castlemilk/micropod/releases/download/v0.14.1
curl -fLO "$M/Micropod.0.14.1.tgz" -fLO "$M/Micropod.0.14.1.tgz.sha256" -fLO "$M/release-manifest.json"
shasum -a 256 -c Micropod.0.14.1.tgz.sha256
[ "$(shasum -a 256 Micropod.0.14.1.tgz | cut -d' ' -f1)" = "$(jq -r .artifacts.tarball.sha256 release-manifest.json)" ]
tar -xzf Micropod.0.14.1.tgz && codesign --verify --strict Micropod.app
NEW=./Micropod.app/Contents/MacOS/micropod-cli
"$NEW" update stage --manifest "$M/release-manifest.json"
"$NEW" update apply --disruptive --already-drained --manifest "$M/release-manifest.json"
```

The manifest's signature is checked by the CLI itself. Check the result:
`micropod version` reports 0.14.1, the app is running, and
`docker -H unix://$HOME/.micropod/docker.sock run --rm alpine:3.20 echo ok`
succeeds. 0.14.1 still prints "Automatic installation: on" on this kind of
host. The corrected line arrives with the next release.

To roll back phase 2: the swapped-out 0.13.9 app is kept in
`~/.micropod/releases/0.13.9-262b8f96f3dd/Micropod.app`. Quit Micropod, then
`ditto` that app over `/Applications/Micropod.app`, and reopen it. A failed
health gate during the upgrade rolls back by itself.

## Phase 3: the HVF machine

```sh
bash ~/rig_cutover_hvf.sh preflight --expect-version 0.14.1 --cpus 12 --memory-mib 32768 --os-disk 128g --cache-disk 64g
bash ~/rig_cutover_hvf.sh convert --cpus 12 --memory-mib 32768 --os-disk 128g --cache-disk 64g   # prints the plan
bash ~/rig_cutover_hvf.sh convert --execute --cpus 12 --memory-mib 32768 --os-disk 128g --cache-disk 64g
bash ~/rig_cutover_hvf.sh verify
```

`convert --execute` runs these, stopping at the first failure. Its log is in
`~/.micropod/cutover/`.

1. `micropod setup --cpus 12 --memory-mib 32768 --cache-disk-size 64g --no-start` copies the runtime files, the disk (decompressed from the bundled `hvf-base-disk.ext4.zst`) and the cache disk.
2. `micropod machine disk grow --os 128g`: the base disk is 4 GiB.
3. `micropod machine autostart on`: launchd starts the machine now and at login. The script then waits for `~/.micropod/hvf/run/docker.sock`.
4. `micropod docker install --use`: the docker context `micropod`.
5. `micropod runtime use hvf`, then `micropod runtime disable apple`. Without the second, the Apple Docker shim takes `~/.micropod/docker.sock` back.
6. Quit and reopen the app, unless an update is staged for installation on quit. `~/.micropod/docker.sock` then links to the machine.

`verify` prints `runtime ls`, `machine status` and `update status`, and times a
throwaway `docker run` on both sockets.

12 vCPU and 32 GiB is a starting size for a 64 GB Mac (the primary runs
16 vCPU and 48 GiB). `micropod machine resize --cpus N --memory 32g` (or the
app's Engine resources) resizes it later, within this Mac's bounds:
[Sizing the machine](shared-engine-rig.md#sizing-the-machine).

## Phase 4: Cuttlefish

Apply the settings the primary rig runs. These come from Cuttlefish's
`docs/runbooks/consolidated-rig.md` ("Shared-engine mode", "The agent's
settings") and the primary rig's `~/.cuttlefish/rig.conf`. They are
Cuttlefish's side, and this change did not run them. In
`~/.cuttlefish/rig.conf`:

```sh
CUTTLEFISH_AGENT_RENDER=1
CUTTLEFISH_AGENT_SHARED_ENGINE=1
CUTTLEFISH_MICROPOD_DOCKER_SOCKET_POLICY=any
CUTTLEFISH_AGENT_ENV="RUNNER_PREFER_MICROPOD=true RUNNER_MICROPOD_TRANSPORT=connect MICROPOD_DOCKER_SOCK=$HOME/.micropod/hvf/run/docker.sock RUNNER_MICROPOD_START_CONCURRENCY=16 CUTTLE_SHARED_ENGINE_VM_JOBS=auto"
```

Then:

```sh
cuttle rig install                                    # renders the agent LaunchAgent; does not restart it
<cuttlefish checkout>/scripts/macos/rig/rig-wire-micropod.sh   # cache policy, socket policy, runner .env
cuttle agent restart
cuttle agent doctor; cuttle micropod status           # expect "HVF runtime", not "desktop app only"
```

`cuttle agent restart` keeps only the keys its writer knows. Set these keys
through `rig.conf` and `cuttle rig install`, never by editing the plist. On
any shim-transport rig, an HVF socket that exists takes precedence
(`~/.micropod/hvf/run/docker.sock` before `~/.micropod/docker.sock`).

## Phase 5: resume

```sh
cuttle agent resume
cuttle runners resume "$RIG"
micropod update policy disruptive      # the app never installs by itself on a rig
```

Watch the first jobs: `micropod machine top --families` and `cuttle micropod status`.

## Rollback

| From | Do |
| --- | --- |
| Phase 3 or 4 | `bash ~/rig_cutover_hvf.sh rollback` (read the plan), then `--execute`. It turns autostart off, stops the machine, runs `runtime enable apple` and `runtime use apple`, uninstalls the docker context, and restarts the app so the shim takes the socket back. Restore Cuttlefish: `cp "$B/dev.cuttlefish.agent.desktop.plist" ~/Library/LaunchAgents/` and `cp "$B/rig.conf" ~/.cuttlefish/`, then `cuttle agent restart` and `cuttle micropod status` (expect "desktop app only"). If Apple's runtime is down: `container system start`. `~/.micropod/hvf` is kept. Remove it once you are done with it. |
| Phase 2 | As above, then the 0.13.9 app from `~/.micropod/releases/`. |

## Afterwards

After a week without a rollback, reclaim the Apple store:
`container system stop`, then remove
`~/Library/Application Support/com.apple.container` (irreversible). Re-run
`micropod runtime ls` afterwards: Apple stays disabled.
