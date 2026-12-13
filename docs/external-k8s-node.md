# External Kubernetes Workload Node Contract (`guest/runner`)

When an external Kubernetes control plane (such as Paprika) schedules Pods onto a Linux Micropod node, Micropod executes the assigned Pods locally and reports exact observed state, resource samples, probes, streams, and cleanup receipts. The standalone in-VM k3s cluster (`micropod k8s`) has a separate lifecycle ([docs/kubernetes.md](./kubernetes.md)).

---

## 1. CRI v1 Evaluation & Micropod Extensions (#269)

Kubernetes CRI v1 (`RunPodSandbox`, `CreateContainer`, `StartContainer`, `StopContainer`, `RemoveContainer`, `StopPodSandbox`, `RemovePodSandbox`, `PodSandboxStatus`, `ContainerStatus`) natively scopes:

- Sandboxes by `PodSandboxMetadata{Name, Uid, Namespace, Attempt}`
- Containers by `ContainerMetadata{Name, Attempt}`

To support multi-owner nodes, replay safety across lost replies, and crash/reboot evidence without silent false positives, `PodReconciler` ([guest/runner/pod_sandbox.go](../guest/runner/pod_sandbox.go)) adds the following explicit Micropod contract fields on top of CRI v1:

| Extension | Purpose |
| --- | --- |
| `owner` | Tenant/control-plane owner identity. Every reconcile, inspect, restart, stream, volume, and delete operation is strictly authorized against `(owner, podUID)` so one owner can never inspect, disrupt, or delete another owner's Pods. |
| `desiredGeneration` + `specDigest` | Monotonic replay/conflict fence per `podUID`. Identical replays converge idempotently on one sandbox; lower generations return `ErrStaleDesiredState` (`409`); conflicting specs at the same generation return `ErrConflictingSpec` (`409`). |
| `bootID` | Current node/worker boot identity persisted alongside Pod status so reboot recovery distinguishes a live surviving task (`recovered: true`) from a fresh start or a vanished task. |
| `outcomeUnknown` | Explicit unknown-outcome bit when a container task disappears across a reboot or lost reply without exit evidence — Micropod never fabricates `exitCode: 0`. |
| `restartOwner: "external"` | Marks Pods as controlled by the external node agent so Micropod's guest Docker restart manager (`docker_restart_linux.go`) never races the external controller to restart containers. |

### Pod Lifecycle Guarantees

- **Strict UID scoping**: Pods are keyed by `(owner, podUID)`, never by `(namespace, name)`. Deleting `uid-1` after a Pod with the same name is recreated as `uid-2` never touches `uid-2`.
- **Ordered init containers**: `initContainers` execute sequentially in declared order before any application container starts. A non-zero exit or error marks the Pod `Failed` and prevents application container startup.
- **Shared Pod network namespace & sibling isolation**: Application containers share one sandbox, Pod IP, and Pod loopback. Restarting one application container (`POST /micropod/pods/{uid}/containers/{name}/restart`) increments only that container's `attempt` and leaves healthy siblings running untouched.
- **Idempotent teardown**: `DELETE /micropod/pods/{uid}` may be called repeatedly (including after partial setup) and reclaims only the sandbox, containers, and network resources belonging to that `(owner, podUID)`.

---

## 2. Attempt-Scoped Resource Metrics (#270)

`PodMetricsHub` ([guest/runner/pod_metrics.go](../guest/runner/pod_metrics.go)) reuses one shared cgroup v2 sampler across all readers so additional subscribers never add cgroup scans and slow/reconnecting readers never stall lifecycle reconciliation:

- **Identity**: every sample is keyed strictly by `(owner, podUID, containerName, attempt, bootID)`. Restarting with the same `containerID`, rebooting the node (`SetBootID`), or recreating a Pod under the same name never attributes a previous attempt's counters to a new attempt.
- **Memory accounting**: follows Kubernetes cgroup v2 working-set semantics (`memory.current - inactive_file`). Per-container samples exclude Pod sandbox pause overhead (reported separately as `sandboxOverheadBytes`), while node samples include aggregate sandbox overhead.
- **Honest observations**: missing/unavailable readings remain `nil` (never coerced to `0`) and are omitted from `/metrics/resource` Prometheus scrapes; `availability` explicitly distinguishes `"ok"`, `"unavailable"`, `"stale"`, and `"partial"`.

---

## 3. Startup, Readiness & Liveness Probes (#271)

`PodProbeManager` ([guest/runner/pod_probes.go](../guest/runner/pod_probes.go)) executes probes directly against the workload network context without an in-image shell or `wget`:

- **Supported actions**: `httpGet`, `tcpSocket`, and `exec` (explicitly advertised via `SupportedProbeActions()`; unsupported actions return `ErrUnsupportedProbeAction`).
- **Lifecycle semantics**: `startup` strictly gates `readiness` and `liveness`; `readiness` failure clears `Ready` without restarting; sustained `liveness` or `startup` failure emits at most one attempt-scoped `ProbeRestartDecision` (`policyOwner: "external"`).
- **Controller separation**: externally managed Pods disable Micropod's guest Docker restart manager (`ExternalPodGuestRestartPolicy = "no"`) so two controllers never race.
- **Cancellation & attempt fencing**: stopping or replacing an attempt immediately cancels in-flight probes and discards delayed outcomes from old attempts.

---

## 4. Allocatable Capacity, Drain & Workload-Identity Streams (#272, #273)

- **Allocatable capacity & drain** ([guest/runner/pod_capacity_drain.go](../guest/runner/pod_capacity_drain.go)): reports CPU (millicores), memory (bytes), ephemeral storage (bytes), and PIDs with units and source timestamps, separating pressure signals from stale telemetry and enforcement actions. Cordoning closes new Pod admission for an owner while enumerating exact blocking Pods/resources. Draining enforces one shared grace deadline across preStop hooks and `SIGTERM` before `SIGKILL`, persists durable drain tombstones preventing replay/restart resurrection, preserves explicit `outcomeUnknown` for safe retry, and sets `reclaimable: true` only after confirming zero owned tasks, mounts, and network refs while preserving protected images/volumes and neighbor owners.
- **Identity-routed logs, exec & port-forward** ([guest/runner/pod_streams.go](../guest/runner/pod_streams.go)): routes current/previous-attempt logs, duplicate-free `AfterSequence` follows, noninteractive `exec`, and half-close TCP `port-forward` strictly by `(owner, podUID, containerName, attempt)`. Bounded log retention returns `ErrLogHistoryExpired` when history rotates out; deleting and recreating a Pod under the same name terminates open streams against the original `podUID`; audit logs record scoped access without logging command input or secret values.

---

## 5. Pod-Owned `emptyDir` & Atomic Projected Volumes (#274)

`PodVolumeManager` ([guest/runner/pod_volumes.go](../guest/runner/pod_volumes.go)) advertises supported volume types (`["emptyDir", "projected"]`), reports Disk and Memory ephemeral usage separately into node capacity accounting, and enforces owner/UID path isolation and UID/GID/file-mode policies:

- **`emptyDir`**: supports `Disk` and `Memory` media separately with `sizeLimitBytes`, allows init containers to populate volumes mounted with distinct `readOnly`/`readWrite` permissions across app containers, survives container restarts, and removes volume directories on confirmed Pod deletion.
- **Atomic projected volumes (`ConfigMap` / `Secret`)**: stages each version in a fresh `..v<N>-<nonce>` directory with exact file modes (`0400`/`0440`/`0444`), fsyncs files, and activates via atomic `..data_tmp -> ..data` symlink rename. An interrupted update preserves the last good version. Open file descriptors retain their original inode until reopened, and `subPath` mounts pin the target path at mount time (`updatesPropagate: false`), matching Kubernetes kubelet behavior.
- **Zero payload leakage & restart-safe cleanup**: Secret/ConfigMap payload values are never stored in receipts, diagnostics, or persisted `pod-volumes-meta.json`. Lost unmount responses leave volumes tracked and identify exact remaining mounts so retries (including after worker restarts) converge on `verifiedClean: true`.
