# A shared-engine rig

One hvf machine can run every job of a CI rig: Cuttlefish attempts, the containers of GitHub Actions jobs, and what those jobs build and start themselves. This page is the runbook for a rig that opts into that. Nothing here is on by default; a machine that sets none of it behaves as before.

## What the opt-in is

Two settings in the machine's policy (`machine.json` `cache`, where `defaultTrust` lives). Only the machine's owner changes them: the `micropod` CLI, or `SetCachePolicy` / `PUT /v1/caches/policy` on the owner's private API socket (`~/.micropod/api.sock`). The same call over loopback TCP is refused with `permission_denied`, and nothing is written.

```
micropod machine cache policy --docker-socket any --default-limits none
micropod machine cache policy            # shows both, and what each relaxes
micropod machine status                  # the `caches:` line names both
```

The supervisor logs the same line at every start (`logs/supervisor.log`), and a running machine applies a change at once, without a restart.

### `dockerSocket: any` (default `trusted`)

As shipped, only a trusted container may bind `/var/run/docker.sock`. With `any`, a container of any tier that binds it gets the same socket a trusted one gets: a socket of its own, on which it sees and acts on only itself and what it created there (its family: containers, networks, volumes), binds only paths inside its own binds, and reaches none of the engine's own routes (`/micropod/*` is refused). What this relaxes, plainly:

- Jobs share one kernel. There is no VM between two jobs, only namespaces and cgroups.
- Jobs share one image store. A job can pull, build, tag and remove images, and another job that runs an image by tag gets whatever the tag points at then. Refer to images by digest where that matters.
- Jobs share one BuildKit and its layer cache. A build step whose inputs are identical to another job's reuses that job's layer.

What it does not relax:

- An untrusted container, and everything it creates on its socket, still only reads the shared dependency caches, through the same copy-on-write views. A child that labels itself trusted is untrusted. A poisoned cache would break every project's builds, so no setting here lets untrusted code write one. The views are volatile overlays (their writes are never synced, as they go with the container); the store is their lower layer and is never written through them, so that changes nothing about who can write a store ([containerd-group-commit.md](containerd-group-commit.md) §4).
- Builds on an untrusted container's socket keep their `RUN --mount=type=cache` directories in a namespace apart from the trusted builds', for the same reason. This covers Dockerfile builds; a client that sends BuildKit its own LLB names its cache mounts itself.
- The machine's own directory stays masked in every bind, and the cache crash fence is unchanged.

A container made on such a socket that binds `docker.sock` in turn (a GitHub Actions runner does this for every `container:` job) is given its creator's socket, shared: the same family, never a family of its own. What it creates there is held to its own tier and cache scope and, like every member of the family, to the family owner's binds and limits. Under `dockerSocket: trusted` it is refused, as before.

### `defaultLimits: none` (default `job`)

As shipped, a container that names no limit gets one CPU, 1 GiB and 512 processes. With `none` it gets no CPU quota, the machine's memory and 65536 processes, which is what a Docker daemon gives and what a GitHub Actions runner, a compose file or Testcontainers assume (none of them names a limit). A limit a create names is always kept, and a container made on a delegated socket still gets at most its family owner's limits. The values are written into the container at create, so `docker inspect` shows them and a later policy change leaves running containers alone.

With no per-container ceiling, what protects the machine is admission: send it work by its capacity report, below.

## Admission: the capacity report

`RigService/GetMachineCapacity` (Connect, gRPC, `GET /v1/rig/capacity`, `micropod machine capacity [--json]`) answers in one request to the guest engine, from the engine's own counters and a once-a-second sample of the kernel's. No subprocess runs and nothing is listed; on a 16-CPU machine the guest route answers in about 0.2 ms (p95 0.3 ms), a new connection each time. It never boots a machine: `unavailable` while the machine does not serve.

It reports:

- capacity: CPUs, memory, `pid_max`, the container ceiling (1024), the per-family container cap (256), the relay connection cap;
- usage: busy CPUs over the last second, load, tasks, memory used and available, swap, open files, conntrack entries;
- containers: running, starting, created, exited; the CPU and memory limits of the running ones, summed; how many have no CPU limit; and the same by family;
- engine: creates and starts in flight, start latency p50 and p95 over the last 256 starts;
- pressure: the guest kernel's PSI (`some` and `full`, avg10/60/300) for CPU, memory and IO (the machine boots with `psi=1`);
- disks: free space on the OS disk and the cache disk;
- host: the Mac's memory pressure level (normal, warning, critical), available memory and load;
- headroom: how many more typical containers the machine can take now.

### The headroom formula

The unit is one typical container: what the running ones use on average now (busy CPUs / running, used memory / running), held to 0.25–2 CPUs and 256 MiB–4 GiB; 0.5 CPU and 512 MiB when nothing runs.

```
by_cpu        = (cpus × 0.90 − busy CPUs) / unit CPU
by_memory     = (memory available − max(5 % of memory, 1 GiB)) / unit memory
by_tasks      = (pid_max × 0.80 − tasks) / 64
by_containers = 1024 − containers running or starting
containers    = max(0, the smallest of the four)        → limited_by names it
```

and `containers` is 0, with `under_pressure` and the reasons, when any of these holds:

| signal | threshold |
| --- | --- |
| memory PSI | `some` avg10 ≥ 10, or `full` avg10 ≥ 2 |
| CPU PSI | `some` avg10 ≥ 80 |
| IO PSI | `full` avg10 ≥ 25 |
| memory available | below the reserve (5 % of memory, at least 1 GiB) |
| OS disk or cache disk | less than max(5 %, 2 GiB) free |
| start latency | p95 ≥ 10 s |
| the Mac | memory pressure warning or critical |

CPU and memory are counted on what is used, not on the limits containers were given. A limit is a ceiling and CI containers idle most of their time, so counting limits would leave most of the machine empty; the pressure terms are what catches a machine whose promised memory is being used after all. A scheduler should therefore ramp: admit up to the headroom, look again a second later, and stop while `under_pressure` is true.

### When the engine does not answer

The machine's host socket (`~/.micropod/hvf/run/docker.sock`) is the VMM's own listener, a byte relay to the guest engine. Measured on a throwaway machine by polling `GET /_ping` every 0.2 s through a boot and a stop:

| state | what a client sees |
| --- | --- |
| no VMM (before start, after a stop) | no socket file (`ENOENT`) |
| a VMM that crashed | the socket file with nothing accepting (`ECONNREFUSED`) |
| VMM up, engine not listening (boot, engine stopping) | the connection is accepted and closed without a byte, 16–20 ms later (curl: "Empty reply from server") |
| VMM up, guest kernel not answering | the connection is closed after 5 s (the relay's handshake timeout) |

The relay carries BuildKit's gRPC as well, so it never writes an HTTP status of its own. A scheduler should treat a refused, missing, reset or closed-without-an-answer connection as a machine that is down, and a timeout as one that is slow.

### Which projects' caches are empty

`GET /micropod/caches` reports `metrics.cache_skip` (skips by reason since boot) and, beside it, `metrics.cache_skip_by_scope`: `{scope: {reason: count}}`, the same skips by the scope of the store left out (a tool's own store scope, such as `global` for an L0 store, or the plan's). A skip with no scope, such as a legacy alias volume's, is only in the total. A scope whose untrusted readers keep counting `no-store-to-read` has no store at all: only a trusted run writes one. At most 1024 scopes are named; later ones count under `(other)`.

## Families: whose containers are whose

A family is the unit the report counts by and cleanup works on.

- A container the host gives a Docker socket owns a family: itself and everything created on that socket. It is counted under the owner's `io.micropod.family` label, or its name. When the owner is removed, the engine stops and removes the rest: containers, then the networks and volumes they made. A runner that dies mid-job leaves nothing once its container is removed, and an engine start reaps any family whose owner is gone. A Linux GitHub Actions runner that runs in a container, and a Cuttlefish attempt with a Docker socket, are both this kind.
- A job that runs as a process on the Mac has no owner container. Give what it creates the label `io.micropod.family=<name>`, or send the `X-Micropod-Family: <name>` request header and the engine stamps the label on every container, network and volume the request creates. The docker CLI, compose and buildx send the `HttpHeaders` of the client's `config.json` on every request, so a per-job `DOCKER_CONFIG` attributes everything a job's docker commands make:

  ```
  mkdir -p "$RUNNER_TEMP/docker" && printf '{"HttpHeaders":{"X-Micropod-Family":"%s"}}' "gha-$GITHUB_RUN_ID-$GITHUB_JOB" > "$RUNNER_TEMP/docker/config.json"
  export DOCKER_CONFIG="$RUNNER_TEMP/docker"
  ```

  A client that builds its own HTTP requests (the Testcontainers libraries) does not read that file; Testcontainers reaps its own session through its reaper, which the engine supports. At the end of the job, or when the runner is found dead:

  ```
  curl --unix-socket ~/.micropod/hvf/run/docker.sock -X POST 'http://d/micropod/families/prune?family=<name>'
  ```

  It stops and removes the host-made containers carrying exactly that label (32 at a time), then the label's networks and volumes that nothing uses, and answers with what it removed, any errors, and whether anything remains. `&dry-run=1` only lists. It never takes an unlabelled object, another family's, or a container made on a delegated socket.

The label attributes and cleans up; it grants nothing. The header is read only on the machine's own socket.

Docker's own prunes (`docker system prune`, `docker container|image|volume|builder prune`) are scoped the same way. On a delegated socket they take only what that family created; on the machine's socket with `X-Micropod-Family`, only that family's host-made containers, networks and volumes. Images and the build cache belong to no family, so those two requests remove nothing from them and report 0. A plain request on the machine's socket, with no header, prunes only host-made objects, never a delegated socket's, but its image and build-cache prunes are machine-wide, as on any Docker daemon: `docker system prune -af` from a host job that sends no header removes every image no container uses, and every job then pulls again. A host-side Docker proxy for CI jobs should send the header on every request.

## A GitHub Actions runner on the machine

A runner that runs as a container on the machine, with `-v /var/run/docker.sock:/var/run/docker.sock`, drives `container:` jobs and `services:` through its family socket with the stock docker CLI. `scripts/gates/scale/runner-job.sh` runs the runner's command sequence for one job, command for command, and a step that uses the socket (run, build with the default builder and `cache-to`/`cache-from` `type=local` and inline, compose with health checks, `docker wait`, the Testcontainers reaper). Two things the runner's container must be given, as with any Docker daemon a runner container shares:

- its work directory (`_work`) and its `externals` directory as binds from the machine's workspace share, at the same path inside the runner container. The runner hands the job container binds of those paths, and a bind source is a path on the machine. A child may bind only paths inside its family owner's binds, so a work directory that lives in the runner container's own filesystem is refused (HTTP 403).
- `dockerSocket: any` when the runner container is untrusted, and for any `container:` job, because the runner binds the socket into the job container.

A runner that runs as a macOS process uses the machine's own socket (`DOCKER_HOST`); the runner itself supports `container:` jobs only on Linux, so on such a runner only the docker commands of its steps reach the machine. Attribute them with a per-job `DOCKER_CONFIG` as above.

`cache-to`/`cache-from` `type=gha` and `type=registry` are BuildKit's own and reach their service from the machine, not from the job's network. They are not exercised by the gate; see "Builds" below.

## Builds: buildx builders, the classic builder, privileged containers

No job gets a privileged container, an added capability, a device or a weaker security profile: every job's containers share the machine's kernel. A create that asks for one is refused with HTTP 400 naming the Docker option (`--privileged is not available: ...`, `--cap-add NET_ADMIN ...`, `--security-opt seccomp=unconfined ...`, `--device /dev/kvm ...`, `--gpus ...`). `--security-opt no-new-privileges` and `--cap-add` of a capability every container already has (CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETGID, SETUID) are accepted: alone they change nothing, and after `--cap-drop ALL` (compose's `cap_drop: [ALL]` with `cap_add: [CHOWN, SETGID, SETUID]`) the container keeps exactly those, as on Docker. Two privileged containers that CI tooling asks for are served instead, unprivileged (guest/runner `docker_standin_linux.go`):

- **A buildx docker-container builder** (`docker/setup-buildx-action` with its defaults, `docker buildx create --driver docker-container`): buildx creates `buildx_buildkit_<node>` from moby/buildkit, privileged, and talks to it by exec (`buildctl debug workers`, then `buildctl dial-stdio`). The engine creates that container offline (`NetworkMode none`), with no mount, no capability and no dependency cache, running its own idle launcher instead of buildkitd, labelled `io.micropod.stand-in=buildkitd`. It answers the builder's `buildctl dial-stdio` with the machine's buildkitd, through the same proxy as the socket's `/grpc`: a build there is the caller's (its own builds only, its family's cache-mount namespace, its image names), as with the default builder. `buildctl debug workers` and `buildkitd --version` answer for the machine's buildkitd; any other exec runs in the container. inspect, start, stop, logs, `docker cp`, `buildx inspect --bootstrap`, `buildx ls`, `buildx stop` and `buildx rm` work as on Docker, and the builder goes with its family. A builder's name is its job's, as with an engine for each job: two jobs at once whose workflow names its builder (setup-buildx-action's `name` with `cleanup: false`, as shorted's build-images does) each get a `buildx_buildkit_<name>0` of their own, and each socket finds only its own by that name: the host's socket finds its own builder by the name, and a job's by its ID, so a buildx on the Mac with the same builder name makes and removes its own. Any other container's name is still the machine's. What the create asked of its own buildkitd does not apply: its flags (setup-buildx-action's `--allow-insecure-entitlement security.insecure --allow-insecure-entitlement network.host`), `network=host`, a config file. The machine's buildkitd grants no insecure entitlement, so `--allow security.insecure` or `--allow network.host` fails in buildkitd, as with a builder started without those flags. An image such a builder exports (`--push`, `--output type=image`) stays in the builder (`store=false`), as a builder container's own buildkitd keeps it; `--load` puts it in Docker's store through `docker load`.
- **tonistiigi/binfmt** (`docker/setup-qemu-action`, or a script that runs it) registers QEMU in the kernel's binfmt_misc, which is the machine's. The engine answers what binfmt prints (`--version`; the status JSON setup-qemu-action reads, whose `supported` is the machine's platforms) and registers nothing: `--install` of a platform the machine runs (`amd64`, `arm64`, `all`) succeeds, `--install riscv64` (any platform the machine cannot run) fails naming it, and `--uninstall` leaves the machine's emulators in place.

A Docker client without buildx, or with `DOCKER_BUILDKIT=0`, and compose's classic build send `POST /build` with the context as a tar. BuildKit builds it as the caller's build through the same proxy (`docker_build_classic_linux.go`): the body reaches buildkitd through the build's session as the Dockerfile frontend's remote context, `X-Registry-Config` answers its registry credentials, the tags are named and loaded as a buildx `--load` of the default builder loads them, and BuildKit's progress comes back as the classic JSON stream, ending with the image ID and `Successfully built`/`Successfully tagged` (`-q`: the ID alone). `--network host`, `--squash`, `--output` and the old session-based classic build (`version=2`) are refused, naming what to use.

`docker load` of an archive that holds only linux/amd64 images (`docker save` of an emulated image, a docker-container builder's `--platform linux/amd64 --load`) is imported for linux/amd64 and made runnable, as an emulated build's load is (`docker_image_load_emulated_linux.go`); before, ctr's linux/arm64 import filtered it out.

What BuildKit reaches is the machine's, not the job's network. The engine refuses every connection the machine itself starts into a container network (`docker_host_output_linux.go`), buildkitd's included, so a push, a `type=registry` cache or a `FROM` cannot name a job's own registry container by its container address (`no route to host`); a registry reached as one outside the machine is (a remote one, or a container's published port at the VMM's host gateway `10.42.0.1` where `allowHostPorts` lists it). A `localhost:5000` registry with `driver-opts: network=host`, Docker's usual local-registry example, does not work either: BuildKit's localhost is the machine's. `type=gha` reaches the rig's runtime services at `ACTIONS_CACHE_URL` (the v1 protocol, unless `ACTIONS_CACHE_SERVICE_V2` is set); BuildKit requires the runtime token's `ac` claim, which Cuttlefish's runtime services issue from the same branch.

A process on the Mac that creates a docker-container builder on the machine's own socket is attributed only when its requests carry `X-Micropod-Family`. The builder container that buildx v0.38.1 created from the Mac's CLI with a per-job `DOCKER_CONFIG` carried no family label; Cuttlefish's gha-docker proxy sets the header on every request, so a runner behind it is attributed.

### linux/amd64 jobs

A job pinned to `linux/amd64`, which is how the control plane sends GitHub-compatibility Linux jobs, runs through x86-64 emulation when the payload's tool bundle ships `runner/emulators/qemu-x86_64` ([amd64-emulation.md](amd64-emulation.md)). `docker pull --platform linux/amd64` and `docker create --platform linux/amd64` then work for the job image, and its steps' own `docker` commands with no platform still get linux/arm64 images. The engine's `/version` lists `platform-linux-amd64` among `MicropodCapabilities` while emulation is on. A scheduler can gate a job kind that asks for linux/amd64 (Cuttlefish's `docker-in-vm`) on that capability. Expect such a job's CPU-bound steps to take 5 to 15 times as long as on the job's linux/arm64 form. `micropod machine install --amd64 off` turns emulation off at the next boot, and the capability goes with it.

## Limits that scale with the machine

The guest raises these at boot, since each one stops containers well before CPU or memory does:

| limit | before | now |
| --- | --- | --- |
| open files, the engine | 4096 (starts failed with "too many open files" at about 155 live containers) | 1048576 |
| open files, containerd and every container | 1024 soft, 4096 hard | 1048576, as a Docker daemon gives |
| `kernel.pid_max` | 32768 tasks in all | 4194304 |
| inotify instances per user | 512 (one per shim, plus every watcher in every container) | 8192 |
| inotify watches | kernel default | at least 1048576 |
| `vm.max_map_count` | 65530 (Elasticsearch and OpenSearch need 262144) | 262144 |
| neighbour table (`gc_thresh3`) | 1024 | 8192 |
| containers per delegated socket | 64 | 256 |
| gateway relay connections | 128 a port, 128 a family, 512 in all | 512 a port, 512 a family, 4096 in all |

## When the guest hangs: the watchdog

On 28 Nov the rig's guest hung for 10 min 13 s: every vCPU spun in `Hv::Vcpu::run` (about 1575 % CPU on the Mac), the VMM counted 0 MMIO exits and 0 disk, network and virtio-fs requests over 3 s, the console was silent and `_ping` went unanswered. The machine stayed `running` until a person stopped it. The supervisor now watches for that signature.

### The rule

Once the machine is ready, the supervisor runs a round every 10 s on a fixed cadence (a slow round skips to the next slot; rounds never pile up). A round reads the VMM's `/healthz` on `run/vmm-telemetry.sock`, asks the guest engine for `_ping` with a 5 s timeout, and, only when that fails, reads `/healthz` again.

| round | what it saw | what follows |
| --- | --- | --- |
| `ok` | `_ping` answered | nothing |
| `dead` | no answer for at least 2.5 s (half the ping's timeout), and none of `mmio_exits`, `blk_read_ops`, `blk_write_ops`, `net_tx_packets`, `net_rx_packets`, `fs_requests` moved between the two readings, both from the VMM this supervisor launched and in state `running` | counts toward a restart |
| `silent` | no answer, and the counters moved: a busy or starved engine | reported only |
| `blind` | no answer, and a reading is missing, unreadable or from another pid (a telemetry socket left by a killed VMM, another `--telemetry-socket` in `extraArguments`), or the ping failed before 2.5 s (no `run/docker.sock`, a refused connect), so it may never have reached the guest | reported only |
| `paused` | the VMM process is stopped (SIGSTOP, a debugger) | reported only |

Six `dead` rounds in a row, covering 60 s, are a hang. Any other round, or more than 30 s between two rounds (the Mac slept), starts the count again. Every guest device request reaches the VMM as an MMIO access, and a live guest takes the ping's own vsock connection with one, so a guest that is alive but slow shows activity around a ping it does not answer. `silent`, `blind` and `paused` never restart the machine, however long they last.

In mode `restart`, at a hang the supervisor saves `/metrics` and the last 20 kB of `logs/console.log` in `logs/hang-<UTC>/` (owner-only, the newest 5 kept; at most 3 s), asks `_ping` once more, and if the guest is still silent sends the VMM one SIGTERM, records `guest watchdog: no _ping and no guest activity for N s` as the last exit, and relaunches it as after any unexpected exit. An answer on that last ping cancels the restart. At most 4 watchdog restarts in any hour; past that a hang is only reported and the VMM is left running. The count lives in the supervisor's memory: `machine restart` or an update switchover starts it at 0.

### Modes

machine.json, every key optional:

```json
"watchdog": {"mode": "report", "intervalSeconds": 10, "hungAfterSeconds": 60, "maxRestartsPerHour": 4}
```

| mode | does |
| --- | --- |
| `off` | no rounds |
| `report` (the default) | rounds, records and evidence; a hang is recorded as `would-restart`. Never signals the VMM and never runs a profiler |
| `restart` | as `report`, and a hang is restarted |

What it records: in `logs/supervisor.log`, the first failed round, one line a minute while rounds fail, each decision with the failed rounds by class and the counters' change, and what followed; in `logs/incidents.log`, one JSON line per decision (`restart`, `would-restart`, `recovered-before-restart`, `suppressed` at the cap); in `run/state.json`, `health` (`ok`, `unresponsive`, `hung`, `frozen`) and since when, the mode and the watchdog's restarts. `micropod machine status` prints them as one line:

```
watchdog:   report; guest ok since 2026-11-29T03:20:11Z; 0 watchdog restarts
```

### Switching it off on a running machine

The supervisor reads machine.json again whenever the file changes, so a new mode takes effect within one round, with no restart:

```
f=~/.micropod/hvf/machine.json
jq '.watchdog.mode = "off"' "$f" > "$f.new" && mv "$f.new" "$f"
```

A machine.json that does not load keeps the last good mode (logged once), and, as for any key, keeps the next `machine start` from starting. `MICROPOD_HVF_WATCHDOG=off|report|restart` in the supervisor's environment pins the mode for that supervisor's life, whatever the file says (throwaway machines, tests); it needs a new supervisor to change. Set the mode to `off` or `report` before attaching lldb, `sample` or xctrace to the VMM: the 28 Nov hang began 0-2 s after xctrace attached.

### Expected recovery

On the 28 Nov timeline, in mode `restart`:

| step | time |
| --- | --- |
| the first `dead` round ends | 5-15 s after the hang (it starts within 10 s; its `_ping` takes 5 s) |
| the sixth | 55-65 s |
| evidence | at most 3 s (milliseconds when `/metrics` answers) |
| the last `_ping` | 5 s |
| the VMM asks the hung guest to power off, then exits | 10.27 s (its `--shutdown-timeout` of 10 s, measured on 28 Nov) |
| relaunch backoff, then boot to ready | 1 s, then about 0.8 s |

Plan on 85-100 s from the hang to `ready`, the figure that also leaves 10 s for a profiler sample in the evidence step; without one the sum is 72-85 s. The Cuttlefish agent's docker gate re-probes every 30 s, so leasing resumes 1.5-2 minutes after the hang, against 10 min 13 s on 28 Nov. Work in flight is lost either way: on 28 Nov all 7 running attempts were reported failed about 33 s into the hang, before any threshold.

### Before `restart` is set on a rig

Three gates, in order:

1. On a throwaway idle machine, with the guest engine stopped (SIGSTOP from a privileged `--pid=host` container), at least 30 rounds in a row classify `silent`, with activity above 0, and none `dead`. The rule's claim that a live guest always shows activity around a ping was read from the VMM's vsock code, not measured. The VMM does not trap WFI (0 WFI exits in every sample), so an idle guest can sit in `hv_vcpu_run` with no exits: the counters alone cannot tell it from a dead one, and the ping, which an idle guest answers, has to.
2. Several days of `report` on the rig, through CI bursts, with no `would-restart` line in `logs/incidents.log`.
3. One watchdog restart on a throwaway machine while a local Cuttlefish agent runs a build against it, to see how the attempts it kills count toward the agent's infrastructure breaker (5 failures in 10 minutes, 15 minutes of cooldown) before that happens on the rig.

Then `"watchdog": {"mode": "restart"}` in `~/.micropod/hvf/machine.json` turns it on; a supervisor that has the watchdog needs no restart for it. Activating the payload or CLI build that brings the watchdog is one machine restart.

## Measured

`scripts/gates/scale.sh --engine-from-tree` on a throwaway machine of 16 vCPUs and 48 GiB (OS disk flush `fsync`, as the rig), on an M-series Mac with 128 GB:

| workload | result |
| --- | --- |
| 32 `docker run --rm` at once | 0.9 s wall, p95 0.86 s |
| 64 at once | 1.4 s wall, p95 1.4 s |
| 128 / 256 at once | 2.7 s / 5.9 s wall, none failed |
| 200 alive at once | all 200 run; starts p50 0.28 s, p95 0.35 s over 16 streams |
| 500 / 1000 alive at once | all run; one more `docker run` beside 1000 takes 0.7 s; about 7 MiB of the machine's memory per idle container |
| 16 `docker build` at once | 1.9 s wall |
| compose, 20 services with health checks | up `--wait` 3.8 s |
| 500 short runs over 16 streams | 53 a second, p95 0.40 s |

Start throughput tops out near 50 a second with the guest about 20 % busy: the remaining cost is serial work inside containerd and the kernel for each pod (its metadata commits to disk, network namespace, cgroup and mounts), not the engine (0.5 s of engine CPU for 500 runs, no time waiting on its start slots). Cache views and the bridge network together are about 10 % of it.

### Sizing a rig

On a 128 GB Mac that also runs macOS jobs and GitHub runner processes: 16 vCPUs and 48 GiB for the machine. Let the scheduler's concurrency follow `headroom.containers` rather than a fixed slot count. An idle machine of that size reports a headroom of 28 (by CPU, at the 0.5-CPU unit), and the figure moves with what the running containers really use. If the scheduler needs a fixed ceiling to advertise, 32 is a sound one for this size; the engine itself has run 1000 idle containers, so the ceiling is the scheduler's choice.
