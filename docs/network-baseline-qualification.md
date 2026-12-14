# Network & Resolver Baseline Qualification

This document specifies Micropod's network and resolver baseline qualification matrix, transition recovery contracts,
ambiguous-teardown quarantine rules, and packet-path replacement gate (`guest/runner/network_baseline_qual.go`).

## 1. Engine & Mode Capability Matrix

| Engine | Mode | TCP | UDP | DNS | IPv4 | IPv6 | Direct IP | Host-Only | Cross-Container Isolation |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `hvf` | `bridge-nat` | Yes | Yes | Yes | Yes | No (explicit) | No | Yes | No |
| `hvf` | `host-only` | No | No | Yes | Yes | No | No | Yes | No |
| `hvf` | `isolated-internal` | No | No | Yes | Yes | No | No | No | Yes |
| `apple-vmnet` | `vmnet-shared` | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes |

## 2. Dynamic Host Network & Resolver Transitions

- **VPN & split-DNS (`ApplySplitDNSTransition`)**: routes matching corporate suffixes to VPN nameservers while keeping
  `*.micropod.test` bound to the local responder and flushing stale negative DNS cache entries.
- **Sleep/wake & restart (`HandleSleepWake`, `RecoverAfterRestart`)**: flushes stale negative resolver cache, bumps
  resolver generation, and preserves quarantined teardown state.
- **MTU updates (`UpdateHostMTU`)**: clamps effective guest MTU cleanly to `[1280, 1500]` for VPN tunnels.
- **Host subnet collision avoidance & ambiguous teardown quarantine**: `AllocateSubnet` skips all active host/VPN
  CIDRs AND refuses to reuse any subnet marked `MarkTeardownAmbiguous` until `ConfirmTeardownReconciled` verifies
  kernel cleanup.

## 3. Benchmark Integrity & Packet-Path Gate

`NetworkBenchmarkReceipt` retains raw failures and environment metadata (engine, mode, kernel, MTU). Any proposal to
replace the existing virtio-net/vmnet packet path must pass `EvaluatePacketPathProposal` against a matched baseline
with zero added failures and a profiled gain above threshold.
