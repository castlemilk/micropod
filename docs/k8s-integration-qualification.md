# Kubernetes Networking, Image, Ingress & Storage Qualification

This document summarizes Micropod's Kubernetes integration qualification suite (`guest/runner/k8s_integration_qual.go`).

## 1. Context Preservation & Cluster DNS

- `KubeContextGuard` adds and selects the managed `micropod` context while preserving every pre-existing user context
  untouched, refusing overwrites of user contexts, and restoring the prior context on teardown.
- `ResolveServiceDNS` verifies `service.namespace.svc.cluster.local` ClusterIP resolution and ready pod endpoint routing.

## 2. Digest-Pinned Local Images & Registry Visibility

- Locally loaded digest-pinned images (`repo@sha256:...`) resolve directly from the node's local containerd store with
  `RemoteRegistryPulls = 0` (zero unintended remote repulls).
- Missing or unauthorized remote pulls surface explicit HTTP status errors (`401 Unauthorized`, `404 Not Found`).

## 3. Ingress, LoadBalancer & Storage Durability

- `PublishIngressOrLB` detects and rejects host/path/port collisions, preserves routes across cluster restarts, and
  defers TLS termination cleanly to Micropod's `LocalDevelopmentCA` / TLS contract.
- PVCs and macOS bind claims enforce workspace root confinement (refusing `/tmp` and `/Volumes`), preserve UID/GID
  ownership across restarts, and enforce `Retain` vs `Delete` reclaim policies.

## 4. Multi-Node `kind` Lane

- `QualifyMultiNodeKindLane` explicitly validates 2-node and 3-node `kind` scheduling, cross-node pod reachability,
  and storage persistence when host privileged mode is enabled, and reports an explicit unsupported status on shared
  unprivileged rigs (`--privileged is not available on a shared engine`).
