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

## Quick release (one command)

From a clean, pushed `master` checkout:

```sh
task release:all VERSION=0.14.1
```

That runs the four composable stages in order:

| Task | Script | What it does |
| --- | --- | --- |
| `task release:preflight` | inline checks | Verifies `master == origin/master`, clean tree, `swift format lint --strict`, `check_shell_syntax.sh`, `actionlint`, `gen-sdk.sh --check`, `vmm` `cargo check --locked`, and Node release tests. |
| `task release:hvf` | [scripts/release_hvf_runtime.sh](../scripts/release_hvf_runtime.sh) | Dispatches & watches `.github/workflows/hvf-runtime.yml` on `master`, verifies `micropod-hvf-runtime.tgz` SHA-256, and pins `MICROPOD_HVF_RUN_ID` + `MICROPOD_HVF_PAYLOAD_SHA256` repo variables. |
| `task release:cut VERSION=X.Y.Z` | [scripts/release_cut.sh](../scripts/release_cut.sh) | Confirms the pinned HVF run succeeded for `HEAD`, creates annotated tag `vX.Y.Z`, pushes it, and watches `.github/workflows/release.yml`. |
| `task release:verify VERSION=X.Y.Z` | [scripts/release_verify.sh](../scripts/release_verify.sh) | Read-only check of all 7 GitHub Release assets, live Ed25519 verification of `release-manifest.json` + `.sig`, `hvf-base-disk.ext4.zst` presence, `sdk/go/vX.Y.Z` tag, and live GitHub Pages routes (`-- --check-dmg` also downloads and runs `spctl`). |

### Updating the pinned ARM64 HVF kernel

`task release:hvf` defaults to the pinned immutable kernel URL and SHA-256 in
`scripts/release_hvf_runtime.sh`. When shipping a new kernel built with
`ci/build-worker-kernel.sh`, upload it once with immutable cache headers:

```sh
task release:kernel:publish IMAGE=~/.micropod/hvf/Image LABEL=7.3.5-micropod-cc-5a3cb6b86c7b
```

Then either pass `KERNEL_URL=... KERNEL_SHA256=... task release:hvf` or update the
defaults in `scripts/release_hvf_runtime.sh`.

### Rebuilding the website and API docs locally

```sh
task site:api     # regenerates OpenAPI specs, proto reference, rest-routes.json, mcp-tools.json
task site:blog    # compiles blog/posts/*.mdx -> landing/blog/
task site:build   # runs site:api, site:blog, and builds the Next.js API explorer (web/)
```

Pushing changes under `landing/`, `blog/`, `web/`, `proto/`, or `Sources/MicropodAPI/APIHandlers.swift`
to `master` automatically triggers `.github/workflows/gh-pages.yml`.

## What `.github/workflows/release.yml` does

On `v*` tag push (`macos-26` runner):

1. Imports the Developer ID certificate into a throwaway keychain and configures `micropod-notary`.
2. Restores the warm release `.build` cache maintained by `ci.yml`'s `release-build-cache` job.
3. Runs `node --test scripts/verify_release_payload.test.mjs` to qualify the payload verifier itself.
4. Fetches the pinned `micropod-hvf-runtime` and optional `micropod-hvf-base-disk` (`hvf-base-disk.ext4.zst`) from `MICROPOD_HVF_RUN_ID`, verifying both SHA-256 digests and exact commit match (`scripts/fetch_hvf_distribution.sh`).
5. Runs `scripts/package_app.sh` and `scripts/verify_release_payload.sh --source "$GITHUB_SHA"`.
6. Fetches and verifies Sparkle's pinned `sign_update` binary (`scripts/verify_sparkle_tools.sh`).
7. Runs `scripts/make_dmg.sh --sign ... --notarize --key-profile micropod-notary`:
   - Inside-out signing of all Mach-O binaries in `Contents/MacOS` (including `micropod-vmm` with hypervisor entitlement), `runtime-components.json.sig`, and bundled `release-manifest.json` + `.sig`.
   - `codesign --verify --deep --strict`, UDZO DMG creation, DMG signing, Apple notarization, and stapling of both `.app` and `.dmg`.
8. Repacks `Micropod.<version>.tgz` from the signed bundle (deduplicated `Micropod.app` + `bin/` symlinks), signs the top-level `release-manifest.json` covering both DMG and tarball, and verifies everything with `scripts/verify_release_payload.sh --developer-id`.
9. Publishes the GitHub Release and updates `landing/appcast.xml`.
10. In parallel, `sdk` verifies/builds/tests Go, TypeScript, and Swift SDKs, then `sdk-publish` uploads `micropod-sdk-<version>.tgz` and tags `sdk/go/v<version>`.

For staged qualification and feed-policy promotion, see [qualified-release-publication.md](qualified-release-publication.md).

## Self-update & Cuttlefish integration

- **Desktop app (`Micropod.app`)**: Sparkle reads `https://castlemilk.github.io/micropod/appcast.xml` and verifies `SUPublicEDKey`. Rootless HVF installs defer restarts only while desktop windows or HVF/sandbox workloads are active.
- **Standalone CLI / headless rigs**: `micropod update check`, `micropod update stage`, and `micropod update apply --disruptive` verify `release-manifest.json` + `.sig` against the embedded Ed25519 key, atomically swap host binaries (retaining a rollback snapshot), and stage/activate/roll back the HVF payload (`micropod rig hvf rollback`).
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
