# Per-Project and Per-GitHub-Runner Volumes

Micropod's shared HVF Linux machine mounts a single primary workspace share (`--workspace`, defaulting to `$HOME`). Many real CI rigs also keep large datasets, model weights, build artifacts, or project-scoped scratch storage on additional macOS host volumes (such as external drives under `/Volumes/gamma-systems-1` or `/Volumes/gamma-systems-2`) or persistent guest Docker volumes that must only be visible to specific projects or GitHub Actions runner pools.

Per-project and per-runner volumes let you attach extra host directories over Virtio-FS and grant scoped, default-deny access or automatic mounts across **CLI**, **Connect / gRPC / REST API**, and **MCP**.

---

## Architecture

```mermaid
flowchart LR
    subgraph Host["macOS Host"]
        CLI["CLI: micropod machine volume …"]
        MCP["MCP: machine_volumes / share / grant / revoke / explain"]
        API["MicropodAPI (RigService + /v1/rig/volumes)\nOwner Unix Socket (~/.micropod/api.sock)"]
        CFG["machine.json\nshares[] + volumes.grants[]"]
        POL["run/guest-config/volumes-policy.json\n(atomic hot-reload)"]
        VMM["micropod-vmm\n--share mp-vol-<name>:<hostPath>"]
        CLI --> CFG
        MCP --> API
        API --> CFG
        CFG --> POL
        CFG -. "on VM start/restart" .-> VMM
    end

    subgraph Guest["HVF Linux VM"]
        INIT["vmm/guest-init\nmounts mp-vol-* (nosuid,nodev[,ro])\nwrites /run/micropod/mounted-shares.json"]
        ENG["guest/runner\nhot-reloads volumes-policy.json (~2s)\nGET /micropod/volumes/policy"]
        R1["GHA Runner: dorja-labs/sfh-next\nauto-mount /datasets (ro if untrusted, rw if trusted)"]
        C1["Delegated child container\n-v /datasets/sub:/work (inherits ro & subpath)"]
        R2["GHA Runner: skunkworq/cuttlefish\n403 Denied on sfh-next share"]
        VMM --> INIT
        POL --> INIT
        POL -. "hot-reload (~2s)" .-> ENG
        INIT --> ENG
        ENG --> R1
        R1 --> C1
        ENG -. "403 Forbidden" .-> R2
    end
```

### Two layers, different lifecycles

| Layer | Config location | What it controls | Takes effect |
| --- | --- | --- | --- |
| **Host Virtio-FS shares** (`shares[]`) | `machine.json` + `--share mp-vol-<name>:<hostPath>` | Which macOS directories exist as Virtio-FS devices inside the VM | **Next `micropod machine restart`** when adding a new share (policy edits & access revocations apply immediately) |
| **Volume grants** (`volumes.grants[]`) | `machine.json` → `run/guest-config/volumes-policy.json` | Which containers (by runner, project, scope, label, name, trust) can bind or auto-mount a share subpath or named Docker volume, plus `ro`/`rw` and env vars | **Live within ~2 s (zero VM restart)** |

---

## Security model and isolation guarantees

Extra volumes are designed for multi-tenant CI rigs where untrusted pull-request runners and trusted main-branch jobs share one HVF machine:

1. **Default-deny on extra shares**: Every host share defaults to `defaultAccess: "deny"`. Attaching `/Volumes/gamma-systems-1` to the VM exposes **nothing** to any container until an explicit grant authorizes it.
2. **Untrusted read-only downgrade (`untrustedReadOnly: true`)**: By default, grants automatically downgrade untrusted containers (for example untrusted PR runners with `io.micropod.cache.trust=untrusted` or under `defaultTrust: untrusted`) to **read-only**, and refuse explicit `-v …:rw` binds with HTTP `403 Forbidden`, while trusted runs of the same project can still write. Set `--no-untrusted-ro` / `untrustedReadOnly: false` only when untrusted writes are explicitly intended.
3. **Kernel-enforced subpath & symlink confinement (`RESOLVE_BENEATH`)**: Every bind into an extra share is opened relative to its narrowest authorized grant root (e.g. `/Volumes/gamma-systems-1/sfh-next`) using `openat2(RESOLVE_BENEATH | RESOLVE_NO_MAGICLINKS)`. Symlinks inside a project's directory pointing to `../other-project` fail with `EXDEV`.
4. **Delegated child container confinement**: When a GitHub Actions runner container with `/var/run/docker.sock` spawns a job `container:` or `services:` child container:
   - Auto-mounted shares and named volumes on the runner are visible to `ownerViewBinds`, so `-v /datasets/sub:/work` works seamlessly inside workflows.
   - Child containers inherit the runner's `ro` flag and subpath boundary. A runner granted `volume:ci-artifacts/sfh-next` can bind `/artifacts/sub` into children, but children are refused (`403`) if they try to mount the whole `ci-artifacts` volume directly or any other project's share.
5. **Fail-closed policy reload**: If `volumes-policy.json` is malformed or the host config share fails to mount, the guest engine fails closed (zero grants, all extra shares denied) rather than opening access.
6. **Owner-socket-only API mutations**: Modifying host shares or volume grants via Connect, gRPC, or REST is accepted **only** on the owner's private `0600` Unix API socket (`~/.micropod/api.sock`, used by `MicropodMCP` and local owner clients). Loopback TCP requests receive `403 permission_denied`, preventing any process or container with `--allow-host-port` from exposing new host directories.
7. **Reserved path & machine directory protection**: Host shares cannot overlap the HVF machine directory (`~/.micropod/hvf`) or mount over reserved Linux paths (`/etc`, `/proc`, `/run`, `/var/lib`, etc.) or hide the primary workspace.
8. **Guest mount hardening**: Shares are passed to `micropod-vmm` without `:ro` so host-side writes remain fresh without stale FUSE caching; read-only shares are enforced in the guest kernel with `MS_RDONLY`, and all extra shares mount with `MS_NOSUID | MS_NODEV`.

---

## Container identity matching

A grant matches a container when **every non-empty selector** on `match` succeeds (selectors across fields AND together; patterns within a repeated list OR together) and `trust` is satisfied (`any` or `trusted`). Wildcards support `*` and `?`.

| Selector | What it matches | Case sensitivity | Example |
| --- | --- | --- | --- |
| `runners` | The labels `io.micropod.runner`, `io.micropod.github.repository`, `github.repository`, and Cuttlefish's `cuttle.owner`, both its whole value and its last path segment. A `/` in the pattern also matches `_`, so `dorja-labs/sfh-next` matches `.../gha-runner-pool/dorja-labs_sfh-next` | Case-insensitive | `["dorja-labs/sfh-next", "skunkworq/*"]` |
| `projects` | The label `io.micropod.project`, or the container's cache scope (below) when it equals `<project>` or matches `cf-<project>-*` | Case-insensitive | `["sfh-next", "cuttlefish"]` |
| `scopes` | The container's cache scope: the label `io.micropod.cache.scope` (or `com.micropod.cache.scope`), else `MICROPOD_CACHE_SCOPE` in its environment (not under an untrusted default), else the cache policy's default scope (`default` as shipped) | Exact glob | `["cf-sfh-next-*"]` |
| `labels` | Container labels (`KEY=PATTERN`; every key must exist and match) | Exact glob | `{"cuttle.kind": "attempt"}` |
| `names` | Container name | Exact glob | `["gha-runner-*"]` |
| `trust` | Resolved trust tier (`any` allows both trusted and untrusted; `trusted` requires trusted) | Exact | `"any"` / `"trusted"` |

### Container opt-out and overrides

- **Opt out of auto-mounts**: Add `--label io.micropod.volumes=off` to a container to suppress all automatic volume grants (explicit authorized `-v` binds still work).
- **Override a target path**: If a container explicitly mounts its own volume or bind at `/datasets`, any auto-mount grant targeting `/datasets` is skipped without failing container creation.
- **Inspect applied grants**: `docker inspect <container>` includes `"MicropodVolumes": ["sfh-datasets", …]` showing every grant applied at container creation.

---

## CLI reference

```sh
micropod machine volume ls [--json]

micropod machine volume share add <name> <host-path> \
  [--guest-path <path>] [--ro] [--default-access deny|ro|rw] [--required] [--json]
micropod machine volume share rm <name> [--force] [--json]
micropod machine volume share ls [--json]

micropod machine volume grant <id> \
  --source <share:<name>[/sub]|volume:<name>[/sub]|/host/path> \
  [--target <container-path>] [--auto-mount] \
  [--ro | --rw] [--untrusted-ro | --no-untrusted-ro] [--trust any|trusted] \
  [--runner <pat>]... [--project <pat>]... [--scope <pat>]... \
  [--label <k=pat>]... [--name <pat>]... \
  [--env <KEY=VALUE>]... [--json]

micropod machine volume revoke <id> [--json]

micropod machine volume explain \
  [--runner <repo>] [--project <proj>] [--scope <scope>] \
  [--label <k=v>]... [--name <container>] [--trust trusted|untrusted] [--json]
```

### Example: Cuttlefish + GitHub Actions runners on external macOS drives

```sh
# 1. Attach external volumes (defaultAccess=deny; missing non-required drives skip cleanly at boot)
micropod machine volume share add gamma-1 /Volumes/gamma-systems-1
micropod machine volume share add gamma-2 /Volumes/gamma-systems-2

# Restart the HVF machine once so micropod-vmm attaches mp-vol-gamma-1 and mp-vol-gamma-2
micropod machine restart

# 2. Auto-mount a subpath for the dorja-labs/sfh-next GitHub Actions runner pool
#    Passing a host path inside a configured share automatically normalizes to share:gamma-1/sfh-next
micropod machine volume grant sfh-datasets \
  --source /Volumes/gamma-systems-1/sfh-next \
  --target /datasets \
  --auto-mount \
  --runner dorja-labs/sfh-next \
  --env SFH_DATASETS_DIR=/datasets

# 3. Auto-mount a persistent guest Docker volume subpath for Cuttlefish builds (no VM restart needed)
micropod machine volume grant cf-artifacts \
  --source volume:ci-artifacts/cuttlefish \
  --target /artifacts \
  --auto-mount \
  --project cuttlefish \
  --env ARTIFACTS_DIR=/artifacts

# 4. Preview what untrusted vs trusted runs receive
micropod machine volume explain --runner dorja-labs/sfh-next --trust untrusted
micropod machine volume explain --runner dorja-labs/sfh-next --trust trusted

# 5. Inspect live mount status (mounted vs pending-restart) and enforcement counters
micropod machine volume ls
```

### Worked example: a project whose data lives on an external drive

A project `acme-ml` keeps its datasets on `/Volumes/Data/acme-ml`. `/Volumes` is outside the machine's workspace
(`$HOME`), so a plain `-v /Volumes/Data/acme-ml:/data` is refused (`bind source is outside the configured workspace`).
Attach the drive and grant the project its directory:

```sh
# 1. Attach the drive. Default-deny: no container can use it yet.
micropod machine volume share add data /Volumes/Data
#    note: run `micropod machine restart` once so micropod-vmm attaches Virtio-FS device 'mp-vol-data'
micropod machine restart          # once, when no containers run (on a shared rig: the owner's call)
micropod machine volume ls        # the share is mounted

# 2. Grant the project its directory, mounted at /data in each of its containers.
#    A host path inside a share is stored as share:data/acme-ml. No restart.
micropod machine volume grant acme-ml-data \
  --source /Volumes/Data/acme-ml --target /data --auto-mount \
  --project acme-ml --env DATA_DIR=/data

# 3. See what a container gets. Untrusted containers get it read-only.
micropod machine volume explain --project acme-ml --trust trusted
micropod machine volume explain --project acme-ml --trust untrusted

# 4. Label the project's containers.
docker run --rm -l io.micropod.project=acme-ml alpine ls /data
docker run --rm -l io.micropod.project=acme-ml -v /Volumes/Data/acme-ml/raw:/raw:ro alpine ls /raw
```

In a compose file, set the label on each service (`labels: { io.micropod.project: acme-ml }`). Containers that
Cuttlefish runs for a Cuttlefish project of the same name match through their cache scope (`cf-acme-ml-*`) without a
label. A container labelled
`io.micropod.volumes=off` gets no automatic mount.

### Network (SMB) mounts

Micropod does not check which filesystem a share is on, so `share add` accepts a directory on an SMB mount. It works
within these limits:

- macOS must have it mounted before the machine starts. A share whose path is missing at boot stays `pending-restart`,
  or fails the boot when it is `--required`.
- micropod-vmm opens the share's directory once, when the machine starts. If the network drops, file operations wait on
  or fail with macOS's SMB client, and a remount is not seen until the machine restarts.
- Every read and write goes through macOS's SMB client to the server. Speed, file locking and permissions are the
  server's, not a local disk's.

Keep build caches, databases and anything that relies on locks or `fsync` on a local disk. Use an SMB share for data
that jobs mostly read.

---

## Connect, gRPC, and REST API reference

All six operations live on **`micropod.v1.RigService`** (`proto/micropod/v1/rig.proto`), served over Connect (`POST /api/micropod.v1.RigService/<Method>`), native HTTP/2 gRPC, and REST twins under `/v1/rig/volumes`. Typed clients are generated for Go (`sdk/go`), TypeScript (`sdk/ts`), and Swift (`sdk/swift`).

| Connect / gRPC RPC (`micropod.v1.RigService`) | REST twin | Owner socket required? | Purpose |
| --- | --- | --- | --- |
| `GetMachineVolumes` | `GET /v1/rig/volumes` | No (read-only) | Configured shares, live guest mount state (`mounted`/`pending-restart`/`stopped`), grants, and live counters |
| `UpsertMachineVolumeShare` | `PUT /v1/rig/volumes/shares` | **Yes** (`~/.micropod/api.sock`) | Add or update a host Virtio-FS share in `machine.json` and hot-render `volumes-policy.json` |
| `RemoveMachineVolumeShare` | `DELETE /v1/rig/volumes/shares/{name}?force=true` | **Yes** (`~/.micropod/api.sock`) | Remove a host share (refuses dependent grants with `409 failed_precondition` unless `force=true`) |
| `UpsertMachineVolumeGrant` | `PUT /v1/rig/volumes/grants` | **Yes** (`~/.micropod/api.sock`) | Grant or update a per-project / per-runner volume mount (hot-reloads within ~2 s) |
| `RevokeMachineVolumeGrant` | `DELETE /v1/rig/volumes/grants/{id}` | **Yes** (`~/.micropod/api.sock`) | Revoke a grant live within ~2 s |
| `ExplainMachineVolumes` | `POST /v1/rig/volumes/explain` | No (read-only) | Simulate matching grants, resolved paths, effective `ro`/`rw`, and injected `env` |

### `curl` examples (owner Unix socket)

```sh
API_SOCK="$HOME/.micropod/api.sock"

# List configured shares, live mount status, grants, and counters (Connect)
curl -sf --unix-socket "$API_SOCK" \
  -H 'Content-Type: application/json' \
  -d '{}' \
  http://localhost/api/micropod.v1.RigService/GetMachineVolumes

# Add a host Virtio-FS share (REST twin)
curl -sf --unix-socket "$API_SOCK" -X PUT \
  -H 'Content-Type: application/json' \
  -d '{
    "name": "gamma-1",
    "hostPath": "/Volumes/gamma-systems-1",
    "defaultAccess": "deny"
  }' \
  http://localhost/v1/rig/volumes/shares

# Grant an auto-mounted subpath to a GitHub runner pool (Connect; hot-reloads live)
curl -sf --unix-socket "$API_SOCK" \
  -H 'Content-Type: application/json' \
  -d '{
    "id": "sfh-datasets",
    "source": "share:gamma-1/sfh-next",
    "target": "/datasets",
    "autoMount": true,
    "untrustedReadOnly": true,
    "trust": "any",
    "match": { "runners": ["dorja-labs/sfh-next"] },
    "env": { "SFH_DATASETS_DIR": "/datasets" }
  }' \
  http://localhost/api/micropod.v1.RigService/UpsertMachineVolumeGrant

# Explain what an untrusted runner will receive (REST twin)
curl -sf --unix-socket "$API_SOCK" -X POST \
  -H 'Content-Type: application/json' \
  -d '{ "runner": "dorja-labs/sfh-next", "trusted": false }' \
  http://localhost/v1/rig/volumes/explain

# Revoke a grant live (REST twin)
curl -sf --unix-socket "$API_SOCK" -X DELETE \
  http://localhost/v1/rig/volumes/grants/sfh-datasets
```

### Go SDK example

```go
client, err := micropod.NewClient() // prefers ~/.micropod/api.sock (owner socket) automatically
if err != nil {
    return err
}
untrustedRO := true
target := "/datasets"
res, err := client.UpsertMachineVolumeGrant(ctx, connect.NewRequest(&micropodv1.UpsertMachineVolumeGrantRequest{
    Id:                "sfh-datasets",
    Source:            "share:gamma-1/sfh-next",
    Target:            &target,
    AutoMount:         true,
    UntrustedReadOnly: &untrustedRO,
    Trust:             "any",
    Match: &micropodv1.MachineVolumeMatcher{
        Runners: []string{"dorja-labs/sfh-next"},
    },
    Env: map[string]string{"SFH_DATASETS_DIR": "/datasets"},
}))
```

---

## MCP tool reference

`MicropodMCP` connects to the API daemon over the owner's private Unix socket (`~/.micropod/api.sock`) using binary Connect and exposes five dedicated tools:

| Tool | Purpose | Key arguments |
| --- | --- | --- |
| `machine_volumes` | List host shares, live mount statuses (`mounted` / `pending-restart` / `stopped`), grants, and counters | *(none)* |
| `machine_volume_share` | Add/update or remove a host Virtio-FS share | `action` (`"add"` \| `"remove"`, required), `name` (required), `host_path` (required for `add`), `guest_path`, `read_only`, `default_access` (`"deny"` \| `"ro"` \| `"rw"`), `required`, `force` (for `remove`) |
| `machine_volume_grant` | Create or update a per-project / per-runner volume grant (hot-reloads live) | `id` (required), `source` (required), `target`, `auto_mount`, `read_only`, `untrusted_read_only` (default `true`), `trust` (`"any"` \| `"trusted"`), `runners`, `projects`, `scopes`, `labels` (`["k=pat"]`), `names`, `env` (`["K=V"]`) |
| `machine_volume_revoke` | Revoke a volume grant live (no VM restart) | `id` (required) |
| `machine_volume_explain` | Preview grants, resolved paths, effective `ro`/`rw`, and env for a container | `runner`, `project`, `scope`, `labels` (`["k=v"]`), `name`, `trust` (`"untrusted"` \| `"trusted"`) |

### Example MCP tool calls

```json
{
  "name": "machine_volume_share",
  "arguments": {
    "action": "add",
    "name": "gamma-1",
    "host_path": "/Volumes/gamma-systems-1",
    "default_access": "deny"
  }
}
```

```json
{
  "name": "machine_volume_grant",
  "arguments": {
    "id": "sfh-datasets",
    "source": "/Volumes/gamma-systems-1/sfh-next",
    "target": "/datasets",
    "auto_mount": true,
    "runners": ["dorja-labs/sfh-next"],
    "env": ["SFH_DATASETS_DIR=/datasets"]
  }
}
```

```json
{
  "name": "machine_volume_explain",
  "arguments": {
    "runner": "dorja-labs/sfh-next",
    "trust": "untrusted"
  }
}
```

---

## Operational notes & troubleshooting

- **Unplugged external volumes**: Non-`required` shares whose host directory does not exist at boot are skipped cleanly by `HVFVMMCommand` and `vmm/guest-init` (`status: "pending-restart"`). Auto-mount grants pointing at an unmounted share are skipped (`counters.skippedUnmounted++`) rather than crashing containers. Set `required: true` if a missing drive must block VM startup.
- **Share shows `pending-restart`**: A new Virtio-FS device was added to `machine.json` while the VM was already running (or the host path did not exist at the last boot). Run `micropod machine restart` (or `machine_control` `{action: "restart"}` over MCP) once the machine is idle.
- **Guest engine introspection**: On the host Docker socket (`~/.micropod/hvf/run/docker.sock`), `GET /micropod/volumes/policy` returns the guest's exact view (mounted shares, active grants, `failedClosed`, and counters). Delegated container sockets receive HTTP `403`.
- **Backwards-compatible `machine.json`**: Machines without `shares` or `volumes` keep identical behavior to earlier releases, and older initrds without `extra_shares.go` are handled by a startup self-mount fallback inside `guest/runner`.
