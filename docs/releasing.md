# Releasing Micropod

Micropod ships signed, notarized, offline-capable releases driven from `Taskfile.yml`
and GitHub Actions (`.github/workflows/hvf-runtime.yml`, `.github/workflows/release.yml`,
and `.github/workflows/gh-pages.yml`).

Every release produces:

- `Micropod.dmg` + `Micropod.dmg.sha256` — Developer ID signed, Apple notarized, stapled `.app` and `.dmg`.
- `Micropod.<version>.tgz` + `.sha256` — deduplicated signed `Micropod.app` + `bin/` symlinks (CLI, MCP, API, Docker shim, SharedFS) + bundled offline HVF runtime (`micropod-vmm`, `vmlinux-hvf`, `mp-hvf-init.cpio`, `micropod-oci-tools`, `hvf-base-disk.ext4.zst`).
- `release-manifest.json` + `release-manifest.json.sig` — `schema: 1` manifest signed with Micropod's Ed25519 release key, hashing every host binary, HVF payload file, sandbox asset, DMG, and tarball. Consumed by `scripts/install.sh`, `micropod update`, and `cuttle micropod install` / `upgrade`.
- `micropod-sdk-<version>.tgz` + Go module tag `sdk/go/v<version>`.
- Updated Sparkle `landing/appcast.xml` + GitHub Pages deploy (`https://castlemilk.github.io/micropod/`).

The landing page download button always points at the stable permalink:

```text
https://github.com/castlemilk/micropod/releases/latest/download/Micropod.dmg
```

## Releasing so that hosts can reach it

A release reaches hosts only through a feed entry, and only
`release.yml`'s publication job writes feeds, from a reviewed
`docs/qualified-releases/vX.Y.Z.json`. A `v*` tag build (`release:cut`)
publishes a GitHub Release that **no feed offers**, and that version can
never be qualified afterwards: v0.14.0 and v0.14.1 went out that way. See
[update-system.md](update-system.md) for the whole map.

From a clean, pushed `master` checkout on which `ci.yml` has passed:

```sh
task release:all VERSION=0.14.2          # preflight -> hvf -> qualify -> record
# review docs/qualified-releases/v0.14.2.json, merge it to master by pull request, then:
task release:publish VERSION=0.14.2      # waits for ci.yml, publishes + feed entry, then release:verify
```

`task release:all` can be run again after any failure: `release:hvf` reuses a
run of this commit with the requested kernel (pinned, finished or still
going), `release:qualify` waits for this version's qualification run still
going (draft made or not) or picks up the finished draft, and hands the run ID
to `release:record`. A run counts as this version's qualification only by its
dispatch inputs (`release.yml`'s run-name, "Qualify vX.Y.Z"; for older runs,
the inputs its `publication-inputs` job logged), so a publication run of the
same commit is never taken for it. `task release:publish` can be run again
too: it takes up this version's publication from the same master commit (so
to the same feed) that is still going, whatever its status (queued, running,
waiting for the `release-publication` approval, pending behind another run of
the `release` concurrency group) and however old, or verifies one that
succeeded; it dispatches only when there is none, or every earlier one failed
or was cancelled. Of several still going, it waits for the oldest and names
the others, each of which would ask for its own approval. The scripts wait on
runs by polling (`scripts/release_lib.sh`) every minute, and every five while
a run waits for an approval, so a GitHub API error costs a poll, not the step,
and a rate-limited answer waits until the limit resets; a run GitHub answers
not found for 2 minutes ends the wait; a wait that outlasts
`RELEASE_WAIT_TIMEOUT` (2 hours) names the run and stops, and rerunning
resumes it.

**CI for the release source.** `release:qualify` and `release.yml` require a
successful `ci.yml` run of the source commit in which every job ran. A push
run skips jobs whose inputs did not change since a recent run of them, so when
no run of the source ran them all, `release:qualify` dispatches `ci.yml` with
`full: true` on master and waits for it.

**CI for the record.** A commit that changes only reviewed records
(`docs/qualified-releases/vX.Y.Z.json`) does not rerun the suites: `ci.yml`
runs its `release-record` job instead (`scripts/ci_record_check.mjs`, about a
minute). That job requires each record's source to be an ancestor that passed
a `ci.yml` run in which every job ran, its qualification run to be the
successful `release.yml` dispatch of that source for this version, its tag to
name the source and its feed item to render under the policy. A suite is
skipped only on evidence (`scripts/ci_changes.mjs`): a green master run, at
most 7 days old, in which that job ran and passed on the runner image it
would get now, with none of its inputs changed since; the same evidence lets
other commits skip the jobs whose inputs they do not touch. Any workflow
change, missing evidence or error runs everything.

| Task | Script | What it does |
| --- | --- | --- |
| `task release:preflight` | inline checks | Verifies `master == origin/master`, clean tree, `swift format lint --strict`, `check_shell_syntax.sh`, `actionlint`, `gen-sdk.sh --check`, `vmm` `cargo check --locked`, and the Node and Python release tests. |
| `task release:hvf` | [scripts/release_hvf_runtime.sh](../scripts/release_hvf_runtime.sh) | Dispatches & watches `.github/workflows/hvf-runtime.yml` on `master` (or reuses a run of this commit whose artifact carries the requested kernel), verifies `micropod-hvf-runtime.tgz` SHA-256, and pins `MICROPOD_HVF_RUN_ID` + `MICROPOD_HVF_PAYLOAD_SHA256` repo variables. |
| `task release:qualify VERSION=X.Y.Z` | [scripts/release_qualify.sh](../scripts/release_qualify.sh) | Dispatches `release.yml` with `qualification_version` on master's head (a `ci.yml` run of it with every job run, dispatched with `full: true` if needed; HVF pin for `HEAD`; no release of that version yet). It reserves the tag and leaves a draft carrying `qualification-source.txt` and `qualification-appcast.xml`. Nothing is public. |
| `task release:record VERSION=X.Y.Z [POLICY=…] [EVIDENCE=…]` | [scripts/release_record.sh](../scripts/release_record.sh), [write_qualified_record.mjs](../scripts/write_qualified_record.mjs) | Downloads the draft and finds its qualification run (`--run`, else the one `release:qualify` handed on, else the successful dispatch of the source for this version), which must be a successful dispatch whose `qualification_version` is this version. Writes the record, pinning every asset ID, size and SHA-256, the DMG's Sparkle signature, the updater policy and the runtime security floor, and checks it as publication will. `POLICY` picks the feed: `workload-preserving-candidate` (default) the qualification feed; `informational` the stable feed, link only; `hvf-v1` or `workload-preserving-v1` the stable feed, installable, given `EVIDENCE`. |
| `task release:publish VERSION=X.Y.Z` | [scripts/release_publish.sh](../scripts/release_publish.sh) | Requires the record on `origin/master`, with CI passed there (a run still going is waited for). Dispatches `release.yml` with `publication_version`. Its `publish-qualified` job runs in the `release-publication` environment, which waits for the repository owner's approval: no one else can approve it. Then runs `release:verify` for the record's channel, waiting up to 15 minutes for Pages. |
| `task release:verify VERSION=X.Y.Z [CHANNEL=auto\|stable\|qualification]` | [scripts/release_verify.sh](../scripts/release_verify.sh) | Read-only checks: the GitHub Release assets (qualified or tag-build set), live Ed25519 verification of `release-manifest.json` + `.sig`, the bundled `hvf-base-disk.ext4.zst`, the `sdk/go/vX.Y.Z` tag and the live Pages routes. **It fails unless a feed offers the version**, and an installable item must carry the signed manifest's DMG URL, signature, length and source. `-- --check-dmg` also downloads the DMG and runs `spctl`. |
| `task release:cut VERSION=X.Y.Z -- --no-feed` | [scripts/release_cut.sh](../scripts/release_cut.sh) | The tag build: tags `vX.Y.Z` and watches `release.yml`. It reaches no feed, so it requires `--no-feed`. |

The stable feed installs only with evidence. `hvf-v1` takes
`docs/hvf-qualification/vX.Y.Z.json` (`schema`, `source`, `targetVersion`,
`payloadVerified`, `smokePassed`, `upgradePassed`, `rollbackPassed`).
`workload-preserving-v1` takes `docs/updater-acceptance/vX.Y.Z.json`
([qualified-release-publication.md](qualified-release-publication.md)). No
tool writes either file: the evidence is recorded by hand after the
release was upgraded to, smoke-tested and rolled back on a rig.
[docs/hvf-qualification/v0.14.6.json](hvf-qualification/v0.14.6.json) is
the first, behind v0.14.6, the first stable `hvf-v1` release; its
`evidence` and `notCovered` fields show what such a file holds. A release
without evidence reaches rigs through the qualification feed, or by
pinning (`micropod update apply --disruptive --version X.Y.Z`,
`cuttle micropod upgrade --version X.Y.Z`).

Run names tell the runs apart (`release.yml` `run-name`): `Qualify vX.Y.Z`
for a qualification dispatch, `Publish vX.Y.Z` for a publication, and
`Release <ref>` for a tag build. The scripts find their runs by these names,
never by timing.

### Updating the pinned ARM64 HVF kernel

`task release:hvf` defaults to the pinned immutable kernel URL and SHA-256 in
`scripts/release_hvf_runtime.sh`. When shipping a new kernel built with
`ci/build-worker-kernel.sh`, upload it once with immutable cache headers:

```sh
task release:kernel:publish IMAGE=~/.micropod/hvf/Image LABEL=7.3.5-micropod-cc-5a3cb6b86c7b
```

Then either pass `KERNEL_URL=... KERNEL_SHA256=... task release:hvf` or update the
defaults in `scripts/release_hvf_runtime.sh`.

Keep the source archive, every patch, the configuration and `PROVENANCE.json` of that build, and
update `ci/kernel/`, `guest/SOURCES.md` and `guest/sources.lock.json` to match. The kernel is under the GPL, so whoever gets
it has a right to exactly that source.

### Updating the Linux tools

When crun, QEMU, BuildKit, containerd, the CNI plugins, e2fsprogs or the base disk change, update
`guest/NOTICE`, `guest/SOURCES.md` and `guest/sources.lock.json`. `scripts/test_guest_notices.py` and
`scripts/test_source_archives.py` fail when a pinned version isn't in them.

### Source archives

The GPL, LGPL and MPL parts of the app ask for their source. `release.yml` packs it from
`guest/sources.lock.json` and attaches it to the release: one `micropod-source-<part>.tar` for the
kernel, crun, QEMU, e2fsprogs, the base disk and the MPL Go modules, and
`micropod-source-SHA256SUMS`. The lock has where each project publishes its source, and its checksum.
To make the archives yourself, which uploads nothing:

```sh
python3 scripts/source_archives.py build    # into dist/sources
python3 scripts/source_archives.py check /Applications/Micropod.app/Contents/Resources
```

`check` compares the app's own files, and the packages on its base disk, with the ones the lock
names. A release stops when they differ, because the source would then be another version's. The
base disk takes Alpine's newest packages, so a rebuilt disk can need new entries even when nothing
here changed: `check` names the packages.

Debian's sources of QEMU and of the libraries linked into it are recorded with
`python3 scripts/source_archives.py pin`, which reads their names from the Debian package. Run it
again when QEMU changes, and commit the lock.

Keep each release's archives for as long as the release can be downloaded.

### Rebuilding the website and API docs locally

```sh
task site:api     # regenerates OpenAPI specs, proto reference, rest-routes.json, mcp-tools.json
task site:blog    # compiles blog/posts/*.mdx -> landing/blog/
task site:build   # runs site:api, site:blog, and builds the Next.js API explorer (web/)
```

Pushing changes under `landing/`, `blog/`, `web/`, `proto/`, or `Sources/MicropodAPI/APIHandlers.swift`
to `master` automatically triggers `.github/workflows/gh-pages.yml`.

## What `.github/workflows/release.yml` does

A `qualification_version` dispatch runs the build below as a draft, with no
SDK upload. A `publication_version` dispatch rebuilds nothing: it promotes
the frozen draft and commits its feed entry. On `v*` tag push (`macos-26`
runner):

1. Imports the Developer ID certificate into a throwaway keychain and configures `micropod-notary`.
2. Builds from a clean `.build`: no cache is restored, so nothing from an older commit can reach the signed app.
3. Runs `node --test scripts/verify_release_payload.test.mjs` to qualify the payload verifier itself.
4. Fetches the pinned `micropod-hvf-runtime` and optional `micropod-hvf-base-disk` (`hvf-base-disk.ext4.zst`) from `MICROPOD_HVF_RUN_ID`, verifying both SHA-256 digests and exact commit match (`scripts/fetch_hvf_distribution.sh`).
5. Runs `scripts/package_app.sh` and `scripts/verify_release_payload.sh --source "$GITHUB_SHA"`.
6. Fetches and verifies Sparkle's pinned `sign_update` binary (`scripts/verify_sparkle_tools.sh`).
7. Runs `scripts/make_dmg.sh --sign ... --notarize --key-profile micropod-notary`:
   - Inside-out signing of all Mach-O binaries in `Contents/MacOS` (including `micropod-vmm` with hypervisor entitlement), `runtime-components.json.sig`, and bundled `release-manifest.json` + `.sig`.
   - `codesign --verify --deep --strict`, UDZO DMG creation, DMG signing, Apple notarization, and stapling of both `.app` and `.dmg`.
8. Repacks `Micropod.<version>.tgz` from the signed bundle (deduplicated `Micropod.app` + `bin/` symlinks), signs the top-level `release-manifest.json` covering both DMG and tarball, and verifies everything with `scripts/verify_release_payload.sh --developer-id`.
9. Publishes the GitHub Release (Latest when it is the highest version). It computes an appcast entry in the runner's checkout but never commits it: **no feed changes**. A qualification dispatch instead uploads that entry to the draft as `qualification-appcast.xml`.
10. In parallel, `sdk` verifies/builds/tests Go, TypeScript, and Swift SDKs, then `sdk-publish` uploads `micropod-sdk-<version>.tgz` and tags `sdk/go/v<version>`.

For staged qualification and feed-policy promotion, see [qualified-release-publication.md](qualified-release-publication.md).

## CI (`.github/workflows/ci.yml`)

`ci.yml` runs on pushes to `master`, on pull requests, and on a manual
dispatch whose `full` input (default `true`) runs every job. A new push to a
pull request cancels its run in progress.

| Job | Runner | What it runs |
| --- | --- | --- |
| `changes` | ubuntu-latest | `node scripts/ci_changes.mjs`: which jobs this change needs |
| `release-record` | ubuntu-latest | for a change to `docs/qualified-releases/vX.Y.Z.json` (or to the checker): the release script tests and `scripts/ci_record_check.mjs` |
| `generated-sdk` | ubuntu-latest | `scripts/gen-sdk.sh --check` |
| `lint` | ubuntu-latest | on every change: `actionlint`, `bash scripts/check_shell_syntax.sh`, `buf lint`, every script test but the payload verifier's (`node --test`), and `python3 -m unittest discover -s scripts -p 'test_*.py'` |
| `macos-scripts` | macos-26 | the shell syntax check and the tests in `MACOS_TESTS` (`scripts/ci_changes.mjs`) under macOS's `/bin/bash` 3.2, first on `PATH`; it fails if `bash` there is not 3.2 |
| `build-test (part 1)`, `(part 2)` | macos-26 | `swift build --build-tests`, then `scripts/ci_swift_test.py`: part 1 runs `MicropodAppTests` and `MicropodIntegrationTests` three classes at a time, part 2 every other target four at a time, plus `swift format lint --strict` |
| `build-test` | ubuntu-latest | one check for the Swift result: passes when both parts passed, or when nothing the Swift build reads changed since a green ancestor |
| `vmm-rust` | macos-26 | `cargo check --locked` and `cargo test --locked` in `vmm/` |
| `guest-go` | ubuntu-24.04-arm | `gofmt`; vet and tests of `vmm/guest-init` and `guest/runner` (as root); vet and build of `guest/` |
| `cache-eval-fast` | ubuntu-latest | the cache scorecard's host layer, when its benchmark changes |

**Skipping on evidence.** `scripts/ci_changes.mjs` skips a job only when a
successful `ci.yml` push run on `master`, at most 7 days old, at a
first-parent ancestor, ran and passed that job on the runner image the job
would get now, and none of the job's inputs changed since. A change under
`.github/` or to `scripts/ci_changes.mjs` or `scripts/ci_record_check.mjs`,
missing evidence, any lookup error, or a dispatch runs everything. Skipped
jobs report as skipped. `node scripts/ci_changes.mjs --explain` prints the
decision for `HEAD`. A change only under `docs/` (but not `docs/contracts/`) or to
`README.md` runs `lint`, and other jobs only where evidence is missing.

**The lint job's guards.** The script tests in `lint` also check CI's inputs:
Swift code may read a file under `docs/`, `landing/`, `blog/`, `web/`,
`vmm/`, `guest/` or `README.md` only when `SWIFT_READS` covers it; guest-go,
vmm-rust, macos-scripts and cache-eval-fast read nothing outside their
listed inputs; a script test that runs a shell script the Macs run must be
in `MACOS_TESTS`; and workflows carry no version literal outside comments.

**Every listed test must run.** `scripts/ci_swift_test.py` runs one xctest
process per test class. It fails when a class ran a different number of
tests than `swiftpm-xctest-helper` listed for it, ran none or printed no
summary, when Swift Testing ran a different number than it listed, or when
`--only` names a target with no class.

**Build cache.** The `.build` cache key is
`swiftpm-debug-build-<os>-<arch>-<TOOLCHAIN>-<INPUTS>-<IMAGE>-<sha>`.
`scripts/ci_swift_env.sh` computes `TOOLCHAIN` (a hash of `swift --version`,
`xcodebuild -version` and the SDK build), `INPUTS` (a hash of
`Package.swift`, `Package.resolved`, `signing/micropod-cli-info.plist`, the
C headers and the module maps) and `IMAGE` (the runner image version). A
pull request restores its base commit's build and saves nothing. A push to
`master` restores the newest earlier build, and part 1 saves the new one
before its tests run. `scripts/ci_source_mtimes.py` sets file times so the
restored build is incremental.

**The release gate.** `release:qualify` and `release.yml` need a successful
`ci.yml` run of the source commit in which every job ran. When no push run
ran them all, `release:qualify` dispatches `ci.yml` with `full: true` on
`master` and waits for it.

Pending, not merged: [#296](https://github.com/castlemilk/micropod/pull/296)
moves the macOS jobs to the Cuttlefish rigs' self-hosted runners. Until it
merges, they run on GitHub's `macos-26` runners as above.

## Self-update & Cuttlefish integration

- **Desktop app (`Micropod.app`)**: Sparkle reads `https://castlemilk.github.io/micropod/appcast.xml` (or `qualification-appcast.xml` on the qualification channel) and verifies `SUPublicEDKey`. It installs by itself only once the user is idle and the app is in the background; running containers do not block it ([update-system.md](update-system.md#automatic-installs-what-idle-means)).
- **Standalone CLI / headless rigs**: `micropod update stage` and `micropod update apply --disruptive` verify `release-manifest.json` + `.sig` against the embedded Ed25519 key, atomically swap host binaries (retaining a rollback snapshot), and stage and activate the HVF payload; `micropod update hvf rollback [--previous]` rolls the payload back.
- **Cuttlefish fleets**: `cuttle micropod install` and `cuttle micropod upgrade` verify the same signed `release-manifest.json`, stage updates *before* draining runner jobs, and run `micropod update apply --disruptive --already-drained`.

## Secrets (repo → Settings → Secrets → Actions)

| Secret | Value |
| --- | --- |
| `MACOS_CERTIFICATE` | base64 `.p12` export of the Developer ID Application identity |
| `MACOS_CERTIFICATE_PASSWORD` | `.p12` export password |
| `APPLE_SIGNING_IDENTITY` | `Developer ID Application: Ben Ebsworth (WFTX6CN23F)` |
| `NOTARY_API_KEY_BASE64` | base64 `AuthKey_*.p8` (App Store Connect API) |
| `NOTARY_KEY_ID` | App Store Connect key ID |
| `NOTARY_ISSUER` | App Store Connect issuer UUID |
| `APPLE_TEAM_ID` | `WFTX6CN23F` |
| `SPARKLE_ED25519_KEY` | base64 Ed25519 private key for Sparkle appcast and `release-manifest.json` signing |

> **Do not rotate `SPARKLE_ED25519_KEY`**: it is paired with `MicropodReleaseSigning.publicKey` (`SUPublicEDKey`) embedded in shipped apps, CLIs, and Cuttlefish.

## Local fallback & rollback

```sh
# Local unsigned dev bundle + install
task package
task install

# Remove a bad release and tag
gh release delete v0.14.1 --yes --cleanup-tag
```

## Git hooks

Install the local hooks once with `task hooks`:

- **pre-commit**: `bash -n` on staged scripts, `actionlint` on staged workflows, `swift format lint --strict` on staged Swift files.
- **pre-push**: `swift build` + relevant `swift test` targets (automatically skipped for tag-only pushes).
