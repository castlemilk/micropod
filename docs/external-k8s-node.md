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
