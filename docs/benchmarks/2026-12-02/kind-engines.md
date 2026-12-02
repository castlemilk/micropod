# kind and docker-in-docker on four Docker engines on Gamma

kind v0.32.0 clusters and `docker:28-dind` ran on Micropod, OrbStack 2.2.5, Docker Desktop 4.101.0 and Colima 0.10.3, each engine sized 8 vCPU and 16 GiB, on one Mac that kept running its CI rig. Eleven interleaved rounds timed kind from the Mac and from inside a CI job; nineteen timed docker-in-docker. Every one of the 252 timed samples succeeded. A one-node cluster created from the Mac had its node Ready in a median 25.2 s on Micropod, 25.8 s on Docker Desktop, 26.7 s on Colima and 29.9 s on OrbStack. Micropod created, readied and deleted clusters faster than OrbStack in 9 to 11 of 11 rounds, from the Mac and from a job. Against Docker Desktop and Colima most differences were under a second and changed sign from round to round; Micropod was slower than both at `kind delete cluster` and slower than Docker Desktop at joining two worker nodes; with one idle cluster its VM used more host CPU than OrbStack's and Colima's (17 % of a core against 11 % and 13 %; Docker Desktop's 19 %). Micropod is the only one of the four that refuses privileged containers until its owner allows them, and the only one where a second job on the same engine could neither list nor remove the first job's kind cluster. [Every sample and engine fact](kind-engines.json) · [Harness](../../../scripts/bench_kind_engines.sh) · [Logs and receipts](kind-engines-receipts.tar.gz)



## Results

Each cell is the median, then the minimum and maximum, then the number of samples. "Paired" counts the rounds in which Micropod's sample was the faster of the two (the two samples of a round are minutes apart, not simultaneous) and gives the median of the per-round differences, Micropod minus the other engine.

### A. One node, from the Mac

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| `kind create cluster` returns | 8.3 s (6.8–24.2, n=11) | 11.6 s (8.2–117.9, n=11) | 9.9 s (7.9–24.6, n=11) | 9.5 s (7.7–24.6, n=11) |
| node Ready, from the start of create | 25.2 s (23.0–40.6, n=11) | 29.9 s (24.2–143.6, n=11) | 25.8 s (23.5–40.5, n=11) | 26.7 s (23.6–37.4, n=11) |
| of which after create returned | 16.3 s (15.7–18.0, n=11) | 17.2 s (15.6–25.7, n=11) | 15.9 s (14.2–17.0, n=11) | 16.9 s (12.8–17.7, n=11) |
| 1-replica Deployment Available | 0.7 s (0.6–1.1, n=11) | 1.0 s (0.7–5.3, n=11) | 0.7 s (0.6–1.4, n=11) | 0.7 s (0.7–1.1, n=11) |
| `kind delete cluster` | 0.7 s (0.4–1.4, n=11) | 1.4 s (0.7–8.1, n=11) | 0.5 s (0.4–1.3, n=11) | 0.6 s (0.5–1.0, n=11) |

Fastest of the four at `kind create cluster`, per round: Micropod 8, OrbStack 0, Docker Desktop 1, Colima 2 (of 11 rounds).

Paired with each other engine (rounds Micropod was faster in; median per-round difference, Micropod minus the other):

| | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: |
| `kind create cluster` | 10 of 11, −4.49 s | 9 of 11, −0.82 s | 9 of 11, −0.72 s |
| node Ready | 11 of 11, −4.62 s | 4 of 11, +0.05 s | 6 of 11, −0.56 s |
| Ready after create returned | 8 of 11, −0.55 s | 2 of 11, +0.45 s | 7 of 11, −0.10 s |
| 1-replica Deployment | 7 of 11, −0.31 s | 7 of 11, −0.01 s | 6 of 11, −0.01 s |
| `kind delete cluster` | 10 of 11, −0.59 s | 3 of 11, +0.15 s | 4 of 11, +0.06 s |

### B. Three nodes and 30 replicas, from the Mac

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| `kind create cluster` returns | 18.8 s (14.1–24.4, n=11) | 22.5 s (15.7–35.4, n=11) | 19.9 s (14.6–34.2, n=11) | 20.2 s (14.8–35.0, n=11) |
| 3 nodes Ready, from the start of create | 31.6 s (26.6–37.1, n=11) | 35.4 s (28.5–51.1, n=11) | 31.5 s (26.2–48.7, n=11) | 32.5 s (27.5–51.9, n=11) |
| of which after create returned | 12.6 s (11.5–13.0, n=11) | 12.9 s (12.6–15.8, n=11) | 12.5 s (11.4–14.5, n=11) | 12.6 s (11.9–16.8, n=11) |
| 30-replica Deployment Available | 1.6 s (1.2–4.5, n=11) | 1.9 s (1.5–7.7, n=11) | 1.3 s (1.3–4.4, n=11) | 1.6 s (1.2–3.6, n=11) |
| `kind delete cluster` | 1.8 s (1.0–3.3, n=11) | 2.6 s (1.8–12.3, n=11) | 1.5 s (1.3–3.0, n=11) | 1.1 s (0.8–2.5, n=11) |

Fastest of the four at `kind create cluster`, per round: Micropod 7, OrbStack 0, Docker Desktop 3, Colima 1 (of 11 rounds).

Paired with each other engine (rounds Micropod was faster in; median per-round difference, Micropod minus the other):

| | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: |
| `kind create cluster` | 9 of 11, −3.08 s | 7 of 11, −1.18 s | 8 of 11, −0.73 s |
| 3 nodes Ready | 10 of 11, −3.84 s | 6 of 11, −0.35 s | 8 of 11, −0.97 s |
| Ready after create returned | 10 of 11, −0.78 s | 5 of 11, +0.07 s | 5 of 11, +0.00 s |
| 30-replica Deployment | 9 of 11, −0.65 s | 5 of 11, +0.23 s | 5 of 11, +0.00 s |
| `kind delete cluster` | 10 of 11, −1.54 s | 5 of 11, +0.10 s | 3 of 11, +0.32 s |

### C. `kind load docker-image` into B's three nodes

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| 212 MiB image (110 MB saved) | 4.0 s (2.6–10.7, n=11) | 3.8 s (2.8–14.7, n=11) | 4.3 s (3.8–20.4, n=11) | 4.4 s (3.1–12.9, n=11) |

Fastest of the four at `kind load`, per round: Micropod 5, OrbStack 3, Docker Desktop 0, Colima 3 (of 11 rounds).

Paired with each other engine (rounds Micropod was faster in; median per-round difference, Micropod minus the other):

| | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: |
| `kind load docker-image` | 8 of 11, −0.49 s | 8 of 11, −0.63 s | 5 of 11, +0.26 s |

### D. docker:28-dind, from the Mac

Rounds 1 to 19 (eight more than the kind scenarios).

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| `docker run` until nested `docker info` answers | 1.1 s (0.6–2.6, n=19) | 1.1 s (0.8–13.1, n=19) | 1.2 s (0.7–2.6, n=19) | 1.4 s (0.8–2.6, n=19) |
| nested `docker load` of the alpine tar | 0.1 s (0.1–0.4, n=19) | 0.1 s (0.1–0.4, n=19) | 0.1 s (0.1–0.3, n=19) | 0.1 s (0.1–0.7, n=19) |
| nested `docker run --rm` | 0.2 s (0.1–0.4, n=19) | 0.2 s (0.2–1.5, n=19) | 0.2 s (0.1–0.5, n=19) | 0.2 s (0.2–0.7, n=19) |
| total | 1.4 s (0.9–3.4, n=19) | 1.4 s (1.1–15.1, n=19) | 1.6 s (1.0–3.2, n=19) | 1.7 s (1.1–4.0, n=19) |
| `docker rm -f -v` | 0.1 s (0.0–0.1, n=19) | 0.1 s (0.1–2.8, n=19) | 0.1 s (0.1–0.2, n=19) | 0.1 s (0.1–0.2, n=19) |

Fastest of the four at the nested daemon's readiness, per round: Micropod 7, OrbStack 3, Docker Desktop 6, Colima 3 (of 19 rounds).

Paired with each other engine (rounds Micropod was faster in; median per-round difference, Micropod minus the other):

| | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: |
| nested daemon ready | 11 of 19, −0.06 s | 12 of 19, −0.15 s | 12 of 19, −0.12 s |
| total | 11 of 19, −0.05 s | 13 of 19, −0.17 s | 14 of 19, −0.20 s |

### E. kind inside a CI job

Times taken inside the job. Micropod's extra-steps row is zero because it needs none.

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| `kind create cluster` in the job | 7.6 s (7.0–12.2, n=11) | 9.4 s (8.2–19.6, n=11) | 8.0 s (6.5–17.3, n=11) | 7.6 s (6.9–14.1, n=11) |
| extra steps (`network connect`, `export kubeconfig --internal`) | 0.0 s (0.0–0.0, n=11) | 0.1 s (0.1–0.2, n=11) | 0.1 s (0.1–0.1, n=11) | 0.1 s (0.1–0.1, n=11) |
| node Ready seen from the job, from the start of create | 24.5 s (22.8–28.1, n=11) | 26.4 s (24.5–34.4, n=11) | 24.8 s (21.9–33.6, n=11) | 24.4 s (23.7–29.4, n=11) |
| pod Running after Ready | 0.6 s (0.6–1.5, n=11) | 0.7 s (0.6–2.4, n=11) | 0.6 s (0.6–1.1, n=11) | 0.6 s (0.6–0.7, n=11) |
| create to pod Running | 25.2 s (23.4–28.8, n=11) | 27.8 s (25.1–35.1, n=11) | 25.4 s (22.5–34.2, n=11) | 25.0 s (24.3–30.1, n=11) |

Fastest of the four at node Ready, per round: Micropod 4, OrbStack 1, Docker Desktop 3, Colima 3 (of 11 rounds).

Paired with each other engine (rounds Micropod was faster in; median per-round difference, Micropod minus the other):

| | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: |
| `kind create cluster` | 10 of 11, −1.70 s | 7 of 11, −0.34 s | 7 of 11, −0.32 s |
| node Ready | 9 of 11, −1.98 s | 6 of 11, −0.10 s | 8 of 11, −0.91 s |
| create to pod Running | 9 of 11, −1.99 s | 6 of 11, −0.07 s | 8 of 11, −0.85 s |

### `kind create cluster`, step by step

kind prints a line as each step finishes; the harness timestamped them. Median seconds per step, rounds 2 to 11 (round 1 ran before this was added, so n=10).

| A step | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| Ensuring node image | 0.4 s | 0.5 s | 0.6 s | 0.5 s |
| Preparing nodes | 0.9 s | 2.0 s | 1.6 s | 1.4 s |
| Writing configuration | 0.1 s | 0.2 s | 0.2 s | 0.2 s |
| Starting control-plane | 6.1 s | 8.1 s | 6.4 s | 6.5 s |
| Installing CNI | 0.2 s | 0.2 s | 0.2 s | 0.2 s |
| Installing StorageClass | 0.2 s | 0.2 s | 0.2 s | 0.2 s |

| B step | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| Ensuring node image | 0.5 s | 0.6 s | 0.6 s | 0.5 s |
| Preparing nodes | 1.2 s | 3.2 s | 1.8 s | 2.0 s |
| Writing configuration | 0.2 s | 0.3 s | 0.3 s | 0.3 s |
| Starting control-plane | 6.4 s | 7.8 s | 5.9 s | 6.3 s |
| Installing CNI | 0.2 s | 0.3 s | 0.3 s | 0.3 s |
| Installing StorageClass | 0.2 s | 0.2 s | 0.2 s | 0.2 s |
| Joining worker nodes | 10.7 s | 10.7 s | 8.6 s | 10.7 s |

## Neighbour isolation

Once per engine, a first job (on Micropod a trusted one) ran `kind create cluster` through its socket, and a second, ordinary job was started beside it with the engine's socket bound the same way. From inside the second job:

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | --- | --- | --- | --- |
| containers `docker ps -a` lists | 1 (its own), neither of the first job's | 4, both of the first job's (and an unrelated stopped container already on OrbStack) | 3, both of the first job's | 3, both of the first job's |
| `docker run --rm --privileged alpine` | refused, exit 125: `--privileged is not available on a shared engine: every job's containers share this machine's kernel, …` | ran, `CapEff: 000001ffffffffff` | ran, `CapEff: 000001ffffffffff` | ran, `CapEff: 000001ffffffffff` |
| `docker rm -f kbf-control-plane` (the first job's node, a cluster made for this) | `Error response from daemon: no such container: kbf-control-plane`; the node stayed up | removed it; the first job's cluster was gone | removed it | removed it |

On OrbStack, Docker Desktop and Colima, every container that holds the socket is in effect root on the engine: it lists, stops and removes every other job's containers and can start privileged ones of its own. That is how those engines are meant to be used on a developer's Mac, and is the reason they are not shared between CI jobs.

## Idle cost (best effort)

Host CPU time and resident memory of each engine's own macOS processes, read with `ps` at the start and end of each window and every 10 s: Micropod's `micropod-vmm` and its `micropod machine serve` supervisor; OrbStack's `OrbStack Helper vmgr`; Docker Desktop's processes under `Docker.app` and its Virtualization.framework VM process; Colima's Lima host agent, network daemon, ssh multiplexer and its Virtualization.framework VM process. CPU is the CPU time used in the window over the window's length (100 % is one core). Memory is the resident size of those processes at the end of the window; for a VM that includes the guest memory it has touched and not handed back.

| | Micropod | OrbStack | Docker Desktop | Colima |
| --- | ---: | ---: | ---: | ---: |
| no container of ours, one 60 s window, all four at once: CPU | 1.3 % | 0.9 % | 1.0 % | 0.8 % |
| the same: memory | 4.4 GiB | 2.2 GiB | 11.1 GiB | 9.6 GiB |
| one idle 1-node cluster, from 30 s after Ready, 4 windows of 90 s: CPU | 16.9 % (16.5–17.4) | 10.9 % (10.5–11.4) | 19.4 % (18.4–21.5) | 12.9 % (9.6–17.0) |
| the same: memory | 4.2 GiB (4.1–4.7) | 3.1 GiB (3.0–3.3) | 6.1 GiB (6.1–6.4) | 4.8 GiB (4.4–4.9) |

- The no-container window came straight after rounds 1 to 11 and F, so its memory is what each VM kept from them, not a fresh engine's. Docker Desktop's second no-container window, after Resource Saver had stopped its VM and started a new one, read 0.9 % and 6.0 GiB.
- Each engine's cluster windows come from two clusters: one window of a first cluster, three consecutive windows of a second (each engine in turn, the others idle). Docker Desktop's first cluster window is not counted: Resource Saver had replaced its VM process just before, and the harness was still reading the old one (it was fixed and measured again).
- The 1-minute load average during these windows was between 2.4 and 8.4, lower than during the rounds.
- Inferred, not measured: most of the 10 to 20 % of a core is the idle control plane itself (etcd, the API server, the kubelet and controllers polling); the spread between engines is how much host CPU each VM spends running the same guest work.



## Where Micropod was slower

- **`kind delete cluster`**: one node 0.7 s against 0.5 s on Docker Desktop and 0.6 s on Colima (Micropod the faster in 3 and 4 of 11 rounds); three nodes 1.8 s against 1.5 s and 1.1 s (5 and 3 of 11).
- **Joining two workers** (kind's "Joining worker nodes" step): a median 10.7 s on Micropod, OrbStack and Colima against 8.6 s on Docker Desktop. Docker Desktop's three-node `kind create cluster` was faster than Micropod's in 4 of 11 rounds; Micropod's node Ready time matched it (31.6 s and 31.5 s).
- **One-node Ready from the Mac against Docker Desktop**: Micropod's `kind create cluster` returned sooner in 9 of 11 rounds, but its node was Ready first in only 4 of 11 (medians 25.2 s and 25.8 s, per-round median difference +0.05 s): from create returning to the node Ready took Micropod longer in 9 of 11 (16.3 s against 15.9 s).
- **The 30-replica Deployment** against Docker Desktop: 1.6 s against 1.3 s (5 of 11).
- **kind load** against Colima: 4.0 s against 4.4 s by median, but Colima was the faster in 6 of 11 rounds (per-round median difference +0.26 s for Micropod).
- **Idle cost**, above: with one idle cluster Micropod's VM used 16.9 % of a core against OrbStack's 10.9 % and Colima's 12.9 % (Docker Desktop's 19.4 %), and held more memory than OrbStack's (4.2 GiB against 3.1 GiB).
- **Setup**: Micropod needs `privilegedContainers` set (and `dockerSocket: any` and the trusted tier for a job); kind cannot make an IPv6 or dual-stack cluster on it.

## What the numbers support

Measured: every time in the tables, the neighbour results, the processes and their CPU time and resident memory. Inferred, not measured: why an engine was faster at a step, and what the idle CPU is spent on.

- The consistent results: Micropod ahead of OrbStack in kind create, Ready, delete and the in-job path (9 to 11 of 11 rounds; about 2 to 5 s per cluster to Ready); OrbStack slower than the other three in "Preparing nodes" (the node containers' create and start) and "Starting control-plane" (kubeadm in the node).
- Weaker but consistent: Micropod's one-node `kind create cluster` returned before Docker Desktop's and Colima's in 9 of 11 rounds (by a median 0.8 and 0.7 s), but its node was not Ready before Docker Desktop's (4 of 11); the create time alone overstates the lead.
- Too close to rank, and not worth publishing as a ranking: Micropod, Docker Desktop and Colima for node Ready, the Deployments, kind load and the whole in-job path (differences of 0.1 to 1 s, minima and maxima overlapping, the winner changing round to round); every docker-in-docker time (1.1 to 1.4 s medians, measured by polling `docker exec … docker info` every 0.25 s, so the resolution is about 0.3 s).
- The load during the rounds was mostly between 5 and 20 (median 9.4). Round 1, at loads of 11 to 53, holds every engine's slowest one-node create, so on a busier Mac every time here would be longer; the rotation spreads that over the engines, it does not remove it.
- The idle figures are two clusters per engine and four 90 s windows, one engine at a time; they show the order of magnitude, not a capacity planning number.

## Events during the run

- **The rig restarted.** From 07:25:09 to 07:26:41 UTC the Mac's own Micropod machine (its CI rig, not the machine under test) was stopped and started again: a Cuttlefish verification flow on this Mac had installed Micropod 0.14.2 into `/Applications` at 07:24:34 and run `micropod setup --autostart`. Round 7's B and C samples on Docker Desktop and Colima and its four D samples ran in those 92 s, without the rig's CI load.
- **Docker Desktop's Resource Saver.** Five minutes without a container (during G, while the other engines had their clusters) and Docker Desktop stopped its VM, then started a new one for its own G cluster. That G window is marked invalid in the JSON and was measured again.
- **OrbStack's own container.** OrbStack held one stopped container (`cf-attempt-…`) before the run; it was left alone and is the extra container F lists there.
- **An image name, restored.** OrbStack already held `alpine` 3.20 by digest alone; pulling `alpine:3.20` put that tag on it. Taking the tag off afterwards also removed the digest reference and with it the image, which was pulled back by the same digest, so OrbStack's image list again matches the one recorded before. The harness now does this itself.

Every one of these is in the JSON's `notes`.

## Restored

After the last sample: the throwaway Micropod machine stopped and its root under `/tmp` removed, nothing left listening on its ports; OrbStack set back to `cpu 4`, `memory_mib 4096` and restarted, `orbctl config show` identical to the copy taken before; Docker Desktop quit (it was still running 120 s after the quit request, so the harness sent its processes SIGTERM) and `settings-store.json` restored byte for byte; the Colima profile deleted; the containers, images, networks and volumes the run added to OrbStack and Docker Desktop removed, their lists matching the ones taken before except the default `bridge` network's ID, which each engine regenerates when its VM restarts. The docker context stayed `micropod` throughout; nothing moved it. The harness never started, stopped or wrote the Mac's own Micropod machine (its rig); that machine did restart once during the run, for a reason outside the benchmark (above).
