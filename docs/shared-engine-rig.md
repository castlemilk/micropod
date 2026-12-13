# A shared-engine rig

One hvf machine can run every job of a CI rig: Cuttlefish attempts, the containers of GitHub Actions jobs, and what those jobs build and start themselves. This page is the runbook for a rig that opts into that. Nothing here is on by default; a machine that sets none of it behaves as before.

## What the opt-in is

Settings in the machine's policy (`machine.json` `cache`, where `defaultTrust` lives). Only the machine's owner changes them: the `micropod` CLI, or `SetCachePolicy` / `PUT /v1/caches/policy` on the owner's private API socket (`~/.micropod/api.sock`). The same call over loopback TCP is refused with `permission_denied`, and nothing is written. That holds for every field that changes a container's trust tier or where its dependencies come from: `dockerSocket`, `defaultLimits`, `imageNames`, `defaultTrust`, `proxyUntrusted`, `goProxy`, `npmRegistry`, `allowedScopes` and `defaultScope`. Loopback TCP still changes `mode`, `tools`, the budgets, `sharedL0` (whose stores the tools verify by content hash on every read), `goTrimpath` and `pnpmLegacyEnv`.

```
micropod machine cache policy --docker-socket any --default-limits none --image-names family
micropod machine cache policy            # shows all three, and what each relaxes or keeps apart
micropod machine status                  # the `caches:` line names them
```

The supervisor logs the same line at every start (`logs/supervisor.log`), and a running machine applies a change at once, without a restart.

Cuttlefish's shared-engine mode also wants the GitHub Actions runtime port (7678) open to containers and the Mac's own addresses refused. Those are machine settings, not policy, and apply at the next machine start: [below](#the-macs-own-services).

```
micropod machine host-ports allow 7678   # machine.json allowHostPorts; says "restart pending" while the running machine differs
micropod machine host-reach refuse       # machine.json hostReach (refuse is also the default)
micropod machine restart                 # applies both; it stops every running container, so only while nothing runs
micropod machine status --json | jq '{imageNames: .cachePolicy.imageNames, hostPorts, hostReach}'
```

### `dockerSocket: any` (default `trusted`)

As shipped, only a trusted container may bind `/var/run/docker.sock`. With `any`, a container of any tier that binds it gets the same socket a trusted one gets: a socket of its own, on which it sees and acts on only itself and what it created there (its family: containers, networks, volumes), binds only paths of its own mounts, publishes ports on its own loopback ([below](#what-a-jobs-containers-bind-and-publish)), and reaches none of the engine's own routes (`/micropod/*` is refused, but for its own family's [resource series](#resource-series-per-container-and-machine-stats)). What this relaxes, plainly:

- Jobs share one kernel. There is no VM between two jobs, only namespaces and cgroups.
- Jobs share one image store. As shipped, a job can pull, build, tag and remove images, and another job that runs an image by tag gets whatever the tag points at then. [`imageNames: family`](#imagenames-family-default-shared) gives each job family names of its own, so a tag one job writes is never what another job runs.
- Jobs share one BuildKit and its layer cache. A build step whose inputs are identical to another job's reuses that job's layer.

What it does not relax:

- An untrusted container, and everything it creates on its socket, still only reads the shared dependency caches, through the same copy-on-write views. A child that labels itself trusted is untrusted. A poisoned cache would break every project's builds, so no setting here lets untrusted code write one. The views are volatile overlays (their writes are never synced, as they go with the container); the store is their lower layer and is never written through them, so that changes nothing about who can write a store ([containerd-group-commit.md](containerd-group-commit.md) §4).
- Builds on an untrusted container's socket keep their `RUN --mount=type=cache` directories in a namespace apart from the trusted builds', for the same reason. This covers Dockerfile builds; a client that sends BuildKit its own LLB names its cache mounts itself.
- The machine's own directory stays masked in every bind, and the cache crash fence is unchanged.

A container made on such a socket that binds `docker.sock` in turn (a GitHub Actions runner does this for every `container:` job) is given its creator's socket, shared: the same family, never a family of its own. What it creates there is held to its own tier and cache scope and, like every member of the family, to the family owner's binds and limits. Under `dockerSocket: trusted` it is refused, as before.

### `defaultLimits: none` (default `job`)

As shipped, a container that names no limit gets one CPU, 1 GiB and 512 processes. With `none` it gets no CPU quota, the machine's memory and 65536 processes, which is what a Docker daemon gives and what a GitHub Actions runner, a compose file or Testcontainers assume (none of them names a limit). A limit a create names is always kept, and a container made on a delegated socket still gets at most its family owner's limits. The values are written into the container at create, so `docker inspect` shows them and a later policy change leaves running containers alone.

With no per-container ceiling, what protects the machine is admission: send it work by its capacity report, below. A container that does have a memory limit and thrashes at it is killed after a minute ([below](#a-container-that-thrashes-at-its-memory-limit)).

### `imageNames: family` (default `shared`)

The image store has one set of names. As shipped, a `docker tag`, `docker build -t`, `docker load` or `docker pull` on any socket changes what that name means for every job. On a rig that gives untrusted jobs a socket, an untrusted job can put its own image under `golang:1` or under a pipeline image (`cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1`), and the next trusted job that runs that tag runs it, with its secrets and a writable cache. The Cuttlefish agent creates by tag and pulls only a tag the machine does not have (`RUNNER_DOCKER_PULL` unset, as on the rig), so it would not replace such a tag either: on the rig, 45 pulls of a missing image in 2689 attempts from 18 to 29 Nov, and no refresh pull.

With `imageNames: family`, a job family's names are its own:

- A request's family is its delegated socket's (a Cuttlefish attempt, a GitHub Actions runner container and its `container:` jobs), or on the machine's socket its `X-Micropod-Family` header's (a macOS runner's job, through `cuttle rig gha-docker`). A request on the machine's socket with no header (the agent, Micropod's API, an operator) has the machine's names.
- What a family writes under a tag is a record of its own: the same name under `micropod.invalid/<family key>/`, a registry name nothing serves. That holds for `docker tag`, a build's names (the default builder's `moby` exporter and a raw `image` exporter), `docker load` (every name the archive gives, read from `index.json` and `manifest.json` into the same types and with the same JSON decoding as containerd's importer, so a name under `repotags`, `Manifests` or `Annotations` is renamed like any other; what the archive leaves unnamed is under the family's prefix too; and should the importer still write a name of the machine's, the load puts that name back as it was and fails with 400) and `docker pull` (the tag is resolved at its registry and what it names is pulled by that digest straight into the family's record, by containerd's transfer service as a linux/amd64 pull already was; a linux/amd64 pull by tag stores its image under the family's names too). The image a family pulled gets its config-ID record (`sha256:<id>`) from CRI, as a build's or a load's does, so everything that finds a container's image by its ID works for it as for an image the machine pulled: `docker cp` into a created container (buildx's bootstrap copies `buildkitd.toml` into its builder before the start; Testcontainers copies files in before its start), `docker export`, `docker image inspect` of a container's `Image`, a run, tag, save or `rmi` by ID, and `rmi`'s refusal of an image a container holds. An ID is no way into another family's images: it resolves only for a family that may list the image (below). A build with no `-t` is stored under BuildKit's dangling name (`moby-dangling@<digest>`), and that name is the family's own too. A family never writes a tag of the machine's, so those are only what the machine's own socket pulled, loaded, built or tagged.
- A family's tag resolves to its own record when it has one, else to the machine's: for `create` and `run`, `inspect`, `history`, `tag`, `push`, `save`, `rmi` and `ps --filter ancestor`. Another family's records are not there: not listed, not resolved by any name, not removed. A family that names one by its `micropod.invalid` name is answered as for a missing image (404), and such a name is refused as a destination (400).
- A digest names its own content, so it resolves as before for every family, and a pull by digest stores the machine's `repo@digest` record, as before: anyone who names that digest gets those bytes.
- An image ID, or a prefix of one, resolves only among the images the family may list: those a name of its own or of the machine's names, and those a container of its own holds (on a delegated socket the containers it sees, for a header family the containers the host created with its label). An image only another family names, or one nothing names, is a missing image to it (404) by its full ID and by every prefix, and a prefix it shares with such an image is not ambiguous (409) to it. This holds for everything that takes an ID: `create` and `run`, `inspect`, `history`, `tag`, `save`, `rmi` and `ps --filter ancestor`. Before, every family's ID lookup searched every image CRI had a config-ID record for, so a family could read another family's full ID by asking for prefixes (404 for none, 200 for one, 409 for several; 32 requests on the throwaway machine), then run, tag and read the image, one the other family had pulled with its own registry credentials included.
- A family's `docker save` names each image as the machine's socket's save does: in full in `index.json` (`io.containerd.image.name: docker.io/library/app:1`, which containerd's importer takes as it is) and familiar in `manifest.json` (`app:1`). An image of the family's own is saved under the name it gave, and another family's names are left out. So `docker save app:1 | docker load` through a family socket gives `app:1` back, with `imageNames` unset (the load imports the names as they are, as on the machine's socket) and with `family` (the load renames them into the family's own). On any socket, `docker save <image id>` saves the image under no name, as Docker's does (`manifest.json` with no `RepoTags`, no name in `index.json`); before, it failed on every socket (`ctr: image "docker.io/library/sha256:<id>": not found`).
- `docker images` in a family lists its own records under the names it gave, the machine's names it has not shadowed with its own, and the images its own containers hold. It lists no image only other families name, and none that nothing names (an untagged image of the machine's, or one whose names went with another family). The machine's socket lists every record under its real name.
- A family cannot remove the machine's images: `docker rmi` of a tag of the machine's, of the machine's image by digest, or by ID while the machine names it answers 409 and removes nothing. (A removal would have the agent's next create miss the name and pull it from its registry, whoever owns that repository; for an image only an operator loaded, that is a registry the rig never chose.) It removes the names it gave, after which its tag resolves to the machine's again. When the name it removes was the image's last and no container holds the image, the image goes too, and the answer is Docker's for an image's last tag (`Untagged`, then `Deleted: sha256:<id>`).
- A family's build that pushes (`--push` with the default builder, or `docker buildx build --push` as `docker/build-push-action` runs it, which sends its exporter both in the list and in the deprecated field) runs two exporters: one pushes under the names the build gave and stores nothing, one stores the family's copy. The request's own exporters are all a family's build runs: BuildKit's session exporter (`EnableSessionExporter`, which has buildkitd ask the client's session for exporters the engine never sees; only Docker Build Cloud's driver sets it) is refused, and of the request fields the engine's BuildKit API does not know, only the two buildkitd v0.34 reads that name no image (`CompatibilityVersion`, `ProxyNetwork`) reach buildkitd. A native build of the family gets each tag the family has as a named context (`context:<name>=docker-image://<own record>`, unless the build names that context), so `FROM app:ci` after the family built `app:ci` is its own. BuildKit looks any other FROM up at the registry and, only when that fails, by name in the store, where the family's records have other names. A build for another platform gets no such contexts.
- A family's names go with it: when a delegated socket's owner is removed (and at an engine start that finds the owner gone), and with `POST /micropod/families/prune?family=<name>` for a header family, whose report lists them under `images`. An image those names were the last to name goes with them (its config-ID record, and its layers at the next collection) unless another name or a container holds it, so it does not stay behind as an untagged image on the disk. What a family pulled without registry credentials is the exception for its bytes, not its names: below. At an engine start, the names of a removed socket whose children are still there go with the reap of that family, after its children. A header family's key is derived with a secret the engine keeps in `/var/lib/micropod/engine/image-scope.key`, so no other family can name its records.

So the image a job runs for a tag is the one its registry publishes, as the machine's socket pulled it, or one its own family put there, never one another job, family or tier put in the store. Workflows refer to images by tag as before, and images still reach other jobs through a registry.

What a workflow sees change: a job no longer runs an image another job built, loaded, tagged or pulled on the machine (two jobs at once that each build `app:ci` now each run their own; before, one could run the other's). A job's own `docker pull` of a tag still asks the registry what the tag names (a HEAD, which Docker Hub does not count as a pull); the index, manifest, config and layers the store already has are read from the store, so a pull of an image the machine has fetches nothing from the registry. A tag the store does not have costs what any first pull costs: on Docker Hub without credentials, 100 manifest fetches per 6 hours for the machine's address; a create of a tag the job never pulled runs the machine's, as before.

Each job pulls its service images under its own names, so before, the image went with the job and the next job downloaded it again, manifest fetch included (on the rig on 30 Nov 2026, twelve family pulls of the same two digests: `testcontainers/ryuk:0.14.0` in 4.2-4.6 s and `moby/buildkit:buildx-stable-1` in 8.3-8.8 s each). Now what a family pulled anonymously (no `X-Registry-Auth` credentials) stays on the disk for 24 hours after its last pull, under a containerd lease of the engine's own (`mp-pulled-<root digest>`, `docker_image_retain_linux.go`) that holds the index, the manifest, the config, the layers and the unpacked layer snapshots, and names nothing: no family lists, resolves or runs the image by it, and a later pull asks the registry what the tag names with its own credentials as before, so only the two lookups (HEAD) reach the registry and the bytes of that digest come from the store. What it keeps is what anyone may pull from that registry without credentials; an image pulled with a job's credentials goes with the job as before. It keeps the newest 32 such images and at most 4 GiB of the disk they take, blobs and unpacked layers together (an older one goes first; one image larger than that is not kept). It keeps none while the OS disk has less free space than twice the reserve under which `/micropod/capacity` refuses starts (twice 5 % of the disk, at least twice 2 GiB): a pull then keeps nothing and releases what is held, and the engine checks every 30 s and collects what it released, so what it keeps never costs a job its start. `GET /system/df` on the machine's socket counts what only it holds in `LayersSize` (so the Cuttlefish HVF groom's budget sees it; a job's report does not), and a machine-wide `docker image prune -a` on the machine's socket releases what its filters take (a kept image carries no labels, and `until` dates it by its last pull) and counts its space, unpacked layers included, as reclaimed. A build's progress says `naming to micropod.invalid/<key>/…`; its result (`image.name`, the Buildx metadata file) carries the names the job gave.

What it does not cover:

- BuildKit's layer cache is still the machine's. A step's cache key covers its inputs, not what a `RUN` reads from a secret mount, an SSH agent or the network, so an untrusted job can store a layer that a trusted build with the same inputs reuses. That is another mechanism than names, and it is open. The `RUN --mount=type=cache` directories are already apart by tier.
- A process that reaches the machine's socket directly without the header has the machine's names: anything that runs as the rig's macOS user can, a macOS runner's job included. The header attributes; it is no boundary.
- A tag of the machine's is as fresh as the machine's last pull of it: a tag the registry moved is picked up when the agent pulls it again (after its image prune).
- A pull by digest is the machine's: an image a family pulled as `repo@sha256:…`, with its own registry credentials or not, is a machine's name, so every job lists it and runs it by that digest or by its ID. Pull private images by tag on a family's socket.

The key lives in machine.json `cache`. `micropod machine cache policy --image-names family` sets it (or `SetCachePolicy` / `PUT /v1/caches/policy` with `imageNames` on the owner's private API socket; over loopback TCP the field is refused with `permission_denied`), and a running machine's guest reads it within 2 s:

```
micropod machine cache policy --image-names family                   # "applied (…/run/guest-config/cache-policy.json)"
jq .imageNames ~/.micropod/hvf/run/guest-config/cache-policy.json    # "family"
```

`--image-names shared` turns it off, and says what that exposes as a warning (in the API's reply too, under `warnings`). Records a family wrote while it was on stay until the family goes, and nothing resolves them meanwhile. An engine without this change ignores the key. A policy file the guest cannot parse fails closed, which includes `imageNames: family`. The CLI, the API and the MCP tool take only `shared` or `family`; machine.json is read as the guest reads it, since Micropod 0.14.6 and earlier passed the key through as one they did not know: absent, `null` or `""` is shared, and any other value, a string or not, is family, which the supervisor log and `machine cache policy` name as a warning and the next `machine cache policy` change writes out as `family`.

`GET /v1/caches/policy` (and `GetCachePolicy`) has two keys for this. `imageNames` is what machine.json says. `imageNamesApplied` is what the running machine's guest applies, read from the policy file the guest reads (`run/guest-config/cache-policy.json`; a missing or unreadable one fails closed in the guest, so it is `family`); it is absent while no machine runs. The two differ only until the guest's copy is rendered again, as after a hand edit of machine.json: any `machine cache policy` change renders it, and every API and CLI change renders it before it saves machine.json and puts it back if the save fails. `micropod machine status --json` has `imageNamesApplied` too.

Turning the key on leaves the machine's tags as they are, and until then any job could write them: the store keeps no record of who did. Once it is on, pull every tag the machine has again from the machine's own socket, so that each names what its registry publishes now. The docker CLI sends the operator's registry credentials:

```
sock=unix://$HOME/.micropod/hvf/run/docker.sock
DOCKER_HOST=$sock docker images --format '{{.Repository}}:{{.Tag}} {{.ID}}' | grep -v '<none>' | sort > /tmp/machine-tags.before
for t in $(cut -d' ' -f1 /tmp/machine-tags.before); do DOCKER_HOST=$sock docker pull -q "$t" || echo "NOT PULLED: $t"; done
DOCKER_HOST=$sock docker images --format '{{.Repository}}:{{.Tag}} {{.ID}}' | grep -v '<none>' | sort | diff /tmp/machine-tags.before - && echo "every tag already named its registry's image"
```

A line `diff` prints is a tag that named another image than its registry's: look at what ran it. A tag that prints `NOT PULLED` is in no registry the machine reaches: load it again from its source, or remove it (`docker rmi`). Nothing needs undoing: a pull only makes a tag name its registry's image.

### `privilegedContainers: host | trusted` (default `off`)

As shipped, no socket creates a privileged container. This key lets the machine's owner allow them, for kind and docker-in-docker ([how-to below](#kind-and-docker-in-docker-in-a-job)):

```
micropod machine cache policy --privileged host      # the machine's own socket
micropod machine cache policy --privileged trusted   # and a trusted job's own socket
micropod machine cache policy --privileged off       # none (the default)
```

machine.json keeps it as a string, `cache.privilegedContainers`: `"off"`, `"host"` or `"trusted"`, or no key (off). Only the CLI and machine.json set it; `SetCachePolicy` and `PUT /v1/caches/policy` refuse the field. A running machine applies a change within 2 s. The guest reads anything else (another string, `true`) as a policy it cannot parse, and fails the whole policy closed: no privileged container, every container untrusted.

Who may create one:

| Setting | The machine's socket (the Mac's CLI, the agent, an operator) | A trusted job's own socket | An untrusted or read-only job's socket |
| --- | --- | --- | --- |
| `off`, or no key | refused | refused | refused |
| `host` | allowed | refused | refused |
| `trusted` | allowed | allowed | refused |

A job's socket is trusted when the container that holds it is of the trusted tier (`io.micropod.cache.trust=trusted`, or no label under `defaultTrust: trusted`). A child on that socket that binds `docker.sock` in turn shares its creator's socket, so it gets the same answer; a child that labels itself trusted is not. The machine's private rootless engine never allows one. One function decides for every route that can ask (create, `exec --privileged`, and the capability below), and a container that was created privileged starts, restarts and is recovered as it was created, whatever the setting is later.

`MicropodCapabilities` in `GET /version` and `GET /info` lists `privileged-containers` exactly when the socket asked would take a privileged create, so a scheduler can send kind or dind jobs only where they run, and a job can check before it starts.

What it relaxes, plainly: a privileged container is root on the machine's kernel, which every job shares. It has every capability and no seccomp filter, can mount file systems, load BPF programs, change the kernel settings no namespace covers, read the kernel log and create device nodes (the device cgroup allows all devices, so `mknod` of the machine's disk works even though the machine's devices are not in its `/dev`). It can therefore read and change every other job's containers, the caches and the engine's own state. `trusted` trusts every trusted job with the whole machine and every job on it; `host` trusts only what reaches the machine's socket, which is the Mac's own user already. Allow it on a rig whose trusted jobs you would give the machine itself.

What a privileged container gets, as Docker gives it:

- Every capability, seccomp unconfined, no masked or read-only `/proc` paths, writable `/sys` and cgroup file system, and a cgroup namespace of its own (cgroup v2; `--cgroupns=private` is what it always gets, and kind's nodes run systemd as PID 1 in it). `docker exec --privileged` gives an exec process every capability.
- `/dev/kmsg`, `/dev/fuse` and `/dev/net/tun`, and no other device of the machine (containerd's `privileged_without_host_devices`). `--device` adds a device by path.
- Writable `/etc/hosts`, `/etc/hostname` and `/etc/resolv.conf`: its own copies (a kind node rewrites its resolver at boot).
- Its image's `VOLUME`s as anonymous volumes on the machine's disk, as every container gets them (docker:dind's `/var/lib/docker` needs a real file system under its overlay storage), each new anonymous volume filled at its first start with what the image has at that path, as Docker copies it (kind's `--volume /var` must hold the node image's `/var`: 988 files, 370 MiB, copied in 0.4 to 2.4 s before the node starts).
- `-v /lib/modules:/lib/modules:ro`, which kind sends, binds the machine's module directory. The kernel loads no modules (`CONFIG_MODULES` is off) and has what kind and dind need built in, so the directory is empty.
- `--cap-add`, `--security-opt seccomp=unconfined|apparmor=unconfined|label=disable|systempaths=unconfined`, `--device` without `--privileged`, on the same sockets.
- No CPU quota, the machine's memory and 65536 processes when the create names no limit, under either `defaultLimits`. On a job's socket the job's own limits still cap it.
- Published ports through the machine's NAT (MP-PUB-IN), so a kind node's own NodePort and hostPort NAT stay the node's.

What no setting gives: `--pid`, `--ipc`, `--uts`, `--userns` or `--network` host or another container's, `--cgroupns=host`, `--device-cgroup-rule`, `--gpus`, a negative `--oom-score-adj`, bind propagation other than private, a seccomp profile file, an AppArmor profile other than `unconfined`, and IPv6 networks. A network create with `--ipv6` is answered on every socket with Docker's own words for a daemon without IPv6 (`Cannot read IPv6 setup for bridge ...`); kind then creates its network IPv4 only, as on such a dockerd, and `docker network inspect` shows `EnableIPv6: false`.

What stays as it was: a buildx docker-container builder and tonistiigi/binfmt, which ask for `--privileged`, are still the [unprivileged stand-ins](#builds-buildx-builders-the-classic-builder-privileged-containers). A job's privileged children are its family like any other: its socket sees only them, binds only its own mounts, publishes on its own loopback, and they go when the job's container is removed.

The kernel settings no namespace covers are the machine's: kubelet sets some at every start. The engine records them before the first privileged container starts (once per boot, in `/run/micropod-oci/sysctl-baseline.json`) and, when the last privileged container is gone, writes back every one that changed and logs one line (`no privileged container runs: restored the kernel settings they changed: fs.file-max 9223372036854775807->1642092, ..., kernel.panic 10->-1, ...`). Until then every job sees what the privileged container set. What kind and dind changed on the throwaway machine is listed in the [how-to](#kind-and-docker-in-docker-in-a-job).

## The rig profile

A CI coordinator keeps four settings on a rig. It used to set them with three
commands and read their text. `micropod machine profile` sets and reports all
of them in one call:

| setting | values | what it sets | applies |
|---|---|---|---|
| `imageNames` | `shared`, `family` | the cache policy's image names (`machine cache policy --image-names`) | at once |
| `requiredHostPorts` | TCP ports | machine.json `allowHostPorts` (`machine host-ports allow`); **only added**, never removed | at the next start |
| `hostReach` | `refuse`, `allow` | machine.json `hostReach` (`machine host-reach`) | at the next start |
| `dockerSocket` | `trusted`, `any` | the cache policy's Docker socket policy (`--docker-socket`) | at once |

```
micropod machine profile show --json
micropod machine profile apply --profile rig.json --restart-if-needed --if-idle --json
echo '{"imageNames":"family","requiredHostPorts":[8080],"hostReach":"refuse","dockerSocket":"any",
       "allowLoosen":["requiredHostPorts","dockerSocket"]}' \
  | micropod machine profile apply --profile - --json
```

The document's keys are these four settings, `allowLoosen`, and an optional `"schemaVersion": 1`. A key the schema does not know, a value no setting takes, or a port outside 1–65535 is refused before anything is written (a port is never clamped: 70000 is not 65535). The flags `--image-names`, `--require-host-ports P,…`, `--host-reach`, `--docker-socket` and `--allow-loosen S,…` set the same values, over the document.

Apply sets each named setting as its own command sets it, in one machine.json write under its writer lock, and only where it differs. Applying a profile again writes nothing. A setting the profile leaves out is left as it is.

A change that loosens what containers reach is made only when the profile names its setting in `allowLoosen`:

- `requiredHostPorts`: a port machine.json does not allow yet, the ports a rig's jobs need among them;
- `hostReach`: to `allow`;
- `dockerSocket`: to `any`.

Without it, apply is refused (`failedPrecondition`), naming each change that would loosen and the setting to name, and nothing is written. Each loosening made is logged, with who asked, to `<hvf root>/logs/machine-profile.log`, and listed in the answer's `loosened`. A port already allowed needs no opt-in.

A tightening (`hostReach` to `refuse`, `dockerSocket` to `trusted`) needs no opt-in either. Each one is logged and listed in `tightened`. `dockerSocket` from `any` to `trusted` applies at once: jobs on the shared engine that use the family-scoped Docker API lose it mid-job. On a running machine it is therefore made only while nothing runs:

- without `--if-idle`, the engine is asked what runs. A busy machine, or one that does not answer, defers it: `dockerSocket.deferred` says why, `changed` is false, and nothing is written for it. An idle machine has it made at once; a job admitted in the instant between the check and the write sees the change;
- with `--if-idle`, it goes through the drain described below. Admission is closed, the engine is asked, it is made or deferred, and the drain is released.

`--if-idle` no longer needs `--restart-if-needed`.

The answer is RigService's `MachineProfile` (`schemaVersion` 1). For each setting it gives:

- `desired`: what the profile asked;
- `configured`: what machine.json holds;
- `applied`: what the running machine does: for `imageNames` and `dockerSocket` as the running engine reports the policy it applies (`/micropod/caches`), for `hostReach` as its VMM's supervisor recorded it;
- `appliedKnown`: whether the running machine said; while it is stopped, or its engine does not answer, `applied` is absent and `appliedKnown` false;
- `changed`: whether this call wrote it;
- `restartNeeded`: whether the running machine waits for a restart to do it;
- `applies`: one line saying when it applies.

`requiredHostPorts` also gives `added`, and `appliedKnown` says whether the running VMM recorded the ports it opened. At the top level the answer gives `changed`, `restartNeeded`, `loosened` and `warnings`, which say what an added port or `dockerSocket: any` exposes.

Host ports and host reach apply at the next start. `--restart-if-needed` restarts a running machine whose change waits for one. With `--if-idle` it restarts through the machine's drain, so nothing admitted between the check and the restart is killed:

1. it drains the machine (`drain.json`, as `micropod machine drain` does), only when no drain is in place. The check and the write are one step under the drain's lock (`drain.lock`), which every set, release and expiry of `drain.json` takes, so a coordinator's drain (an upgrade's) is never replaced;
2. it asks the engine what runs: containers, live reaper sessions, image pulls, loads and creates in flight or waiting on the image lock, and builds solving through the Docker socket. Any of these, or an engine that does not answer, defers the restart, and `restart.deferred` says why (`could not tell what runs: …` for no answer);
3. it restarts the machine;
4. it releases the drain it set, and only that one: compare-and-delete under the same lock, so a drain another caller set meanwhile stays.

A Docker socket tightening and a restart in the same call share one drain. While a drain is in place, `micropod status` shows it on its `drain:` line (reason, operation, expiry; `drain` with `--json`).

Without `--if-idle` the restart stops whatever runs.

The Connect API serves the same calls:

- `GetMachineProfile` and `GET /v1/rig/profile`;
- `ApplyMachineProfile` and `POST /v1/rig/profile`, with body `{"profile": {..., "allowLoosen": [...]}, "restartIfNeeded": true, "ifIdle": true}`.

Both are accepted only on the owner's private socket `~/.micropod/api.sock`: the profile says which host ports, host reach and Docker socket policy this Mac gives its containers, and applying it can widen them. Loopback TCP is refused with 403 (`permission_denied`).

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

Beside them (since 1 Dec 2026, additive; the keys above keep their shape):

- `metrics.cache_skip_by_scope_kind`: `{scope: {kind: {reason: count}}}`, the same skips by scope and by tool kind. A plan-level skip, which names no tool (`policy-off`, `label-off`, `no-scope`…), counts under kind `*`.
- `metrics.cache_attach_by_scope`: `{scope: {kind: {access: count}}}`, each start's attaches by the store's scope, its kind and how the start reached it: `read-write` (the store itself, a trusted writer), `copy-on-write` (a reader's overlay view, or an exclusive kind another container writes) or `read-only`. Counted at every start, where `cache_attach` counts the create-time decision by tool.
- `units[].lastWrittenUnix`: the newest modification time of a file or directory in the store, from the walk that measures it (absent with `stats=0` or for an empty store), where `lastUsedUnix` is when a container last attached.
- `GET /micropod/metrics` `started_unix`: when this engine started (Unix seconds). Every counter there and in `/micropod/caches` counts from then.

Both maps name at most 1024 scopes; later ones count under `(other)`.

### When the cache disk fills: the janitor

The janitor keeps the shared stores within the policy's budget (`maxBytes`) and age (`maxAgeDays`), and the cache disk out of the range where starts are refused. The battle gate (`scripts/gates/battle.sh`, runs `full-ae1af142` and `diskfull-ae1af142`) filled the cache disk with one trusted writer's 28.4 GiB module store: the janitor ran every 5 minutes and one pass evicted at most 50 units least recently used first, so it spent its cap on other projects' stores (38 of the 50 empty), freed 2.1 GiB from 9 scopes, kept the filler and left the disk over its budget and below its reserve. Since 1 Dec 2026:

| | |
| --- | --- |
| when a pass runs | every 5 minutes; within 2 s of the cache disk falling below its reserve (one `statfs` every 2 s); when the engine's own write to the disk fails with `ENOSPC`; and when a unit a pass found held is let go (its container exits, or the crash fence clears its mark after the sync). At most one pass every 10 s for any but the timer; after a pass under pressure that freed nothing, the 2 s check alone waits 2 minutes, a release does not. |
| the reserve | `max(5 %, 2 GiB)` of the cache disk, the free space under which `/micropod/capacity` refuses starts, or the policy's `minFreeBytes` when that is more. |
| the target under pressure | the reserve again above it, at most a tenth of the disk more (32 GiB disk: below 2 GiB free, frees to 4 GiB; 94 GiB: below 4.7, to 9.4). Measured on the disk, so every byte there counts: the scopes' stores, the sealed Go store, writers' Go views and the trash. |
| a round | at most 50 units that hold bytes; empty units do not count and are dropped as they come. A pass goes on round after round while a round stopped at that cap and the target is not met. |
| victims | age first (units unused for `maxAgeDays`, least recently used first). Then, when the pass must free space, the scopes over their share give it up first, each down to its share (`quota`); then any scope's (`budget`, or `pressure`). Under pressure the victims are the units that free the most for how long ago they were used (bytes × (time since last use + 10 min); a scope a running container uses counts as used now), and units that hold nothing are skipped; otherwise least recently used first. A unit in use or marked by the crash fence is never touched; a Go build cache is trimmed oldest entries first rather than evicted whole (except for its age). |
| the share | `cache.scopeQuotaBytes` in `machine.json` (passed to the guest as a key the host does not know), else half the stores' budget (`maxBytes`, else the cache disk less its reserve). While a scope over its share holds its excess (a running container, a crash-fence mark, entries too recent to trim), the scopes within their share keep their stores: one project cannot take the disk while the others are emptied. Half, because a runaway writer is then cut to half the budget before any other project loses a store, while the largest project on the rig (under 1 GiB of 28 GiB in the captured `Tests/MicropodAppTests/Fixtures/Rig/caches.json`) is far within it. The share applies only when a pass must free space; with room on the disk and the stores within `maxBytes` a project may hold more. |
| the other holders | retained pulls give the OS disk back under twice its reserve, now checked every 2 s (was 30 s); a sealed Go seed must leave the cache disk its reserve plus 3 GiB to start and is stopped at the reserve, so a seed never makes the janitor evict a project's store. The sealed store has its own budget (`sealedGo.maxBytes`) and is never evicted by the janitor; a shortfall names its bytes. |

What it reports (additive):

- `GET /micropod/caches` `evictions.recent[]`: the latest 256 units evicted or trimmed, oldest first: `{unix, scope, unit, bytes, files, reason, partial}` with `reason` `age`, `budget`, `pressure`, `quota` (the janitor's) or `prune` (`POST /micropod/caches/prune`, `DELETE /micropod/caches`), and `partial: true` for a Go build-cache trim. `evictions.byReason`: `{reason: {units, files, bytes}}` since the engine started.
- `evictions.shortfall`, while the latest janitor pass could not meet its target: `{unix, trigger, needBytes, shortBytes, freeBytes, reserveBytes, targetFreeBytes, shareBytes, storesBytes, sealedBytes, otherBytes, held: [{scope, inUseBytes, dirtyBytes, overShareBytes, protectedBytes, units}]}`, the largest holders first. Gone once a pass meets its target. The engine logs it once (again when who holds it changes, or 10 minutes later); from the battle gate's quick run (receipt `quick-96a1b089`), the filler's writer still running: `cache janitor (pressure): could not free 4.2 GiB of the 4.2 GiB it needed (cache disk 0 MiB free, reserve 2.0 GiB, target 4.0 GiB); bt-fill holds 14.5 GiB over its share 13.6 GiB, 28.1 GiB in use (gomod); kept 3.3 GiB of 11 scopes within their share while another holds its excess; scope stores 31.4 GiB, sealed Go store 0 MiB, other 66 MiB`; 12 s later, 5 s after the writer exited, `cache janitor (release) freed 30180122624 bytes (1 units; …)` and `cache janitor: the shortfall is over`.
- `GET /micropod/metrics`: `cache_evictions_by_reason` (`{reason: {units, files, bytes}}`), `cache_janitor_passes` (`{timer|pressure|enospc|release: count}`), `cache_janitor_shortfalls`. The older `cache_evictions`, `cache_evicted_*` and `cache_last_sweep_unix` are unchanged.
- `POST /micropod/caches/prune` answers `actions[].reason` and, where they apply, `pressure`, `scopeShareBytes`, `needBytes`, `shortBytes`, `held` and `capReached`. A requester's prune with `maxBytes` chooses its victims as the janitor does (the share, and under pressure by size and recency); one that names only a scope or a tool evicts all of it, as before.

Not covered: a cache disk out of inodes with bytes free (the target is in bytes); the sealed store above its own budget is the seeder's to trim.

### Units in use, caps and the pressure signal

A production rig's cache disk (94 GiB, a 28 GiB ceiling, a 6 GiB floor) filled in December 2026 because one Go build cache that idle CI runner containers kept mounted around the clock grew to 64.6 GiB: every pass skipped it as in use, a trim of an idle Go cache stopped at 10,000 files a pass, and the CI agent's admission gate (which reads the cache disk's free space) refused work for two hours. Since then:

| | |
| --- | --- |
| caps | no unit above `eviction.unitCapPct` (50) % of the budget (`maxBytes`, else the cache disk less its floor), or `unitCapBytes`; a per-kind cap (`eviction.tools.<kind>.capBytes`) and a per-scope cap (`eviction.scopes.<scope>.capBytes`). A unit over its cap is taken to `lowWaterPct` (90) % of it, the furthest over first (`cap`). An idle Go build cache loses only entries unused for the idle age (24 h), so a hot set larger than its cap is never thrashed; another idle kind is evicted whole only when the pass must free space, or once unused for `eviction.capIdleSeconds` (6 h), so a store used between ephemeral jobs is not wiped and rebuilt every pass. A unit the cap cannot take is reported, pinned as `recent`. |
| live trim (experimental, off) | **Experimental and off by default, and only for units held by writers bound to the store.** With `eviction.liveTrim` on (owner only), a Go build cache in use gives up the entries nobody used within the idle age (`eviction.liveTrimIdleSeconds`, 24 h; at least 6 h). Go's cache contract (`cmd/go/internal/cache/cache.go`) is that an output `Get` returned exists until the go command ends and that Go's own trim leaves anything used in the last day; Go refreshes an entry's mtime at most once an hour, so an entry hit at T0 has an mtime of T0-1h or later and may be opened later through the action's built file, and a go command is safe only if it ends within the idle age less that hour. Only where every holder of the unit (its `LOCK_SH` holders in `/proc/locks`) is one the engine recorded as a writer bound to the store. A copy-on-write view (every holder on a rig with the sealed Go store), a read-only bind, a holder in another process or one the engine did not record keeps the whole unit out: such a unit goes when its holders are recycled ([below](#live-trim-and-copy-on-write-views)). Only `gobuild` is live-trimmable: every other store is read in place by the install or build that uses it (`gomod`, `npm`, `pnpm`, `yarn`, `pip`, `uv`, `cargo`, `maven`, `gradle`, `bun`), runs from it (`corepack`, `playwright`), or is indexed in memory by its own server (`sccache`). With live trim off, an in-use Go cache over its cap is pinned (`in-use`), and every report says who holds it and that it goes when they release it. A request can only make a pass more conservative: `live: false` keeps in-use units whole; nothing in a request turns live trim on. |
| watermarks | below the floor (`minFreeBytes`, at least 5 % of the disk and 2 GiB) the janitor starts on its own within 2 s and frees up to `eviction.targetFreeBytes` (default: the floor again, at most a tenth of the disk, above it); over the ceiling it trims the stores to `lowWaterPct` of it. |
| a pass | runs to its target, in batches, until `eviction.passBudgetSeconds` (120) runs out, then reports what it left and why (`stoppedBy`). The timer is `eviction.intervalSeconds` (300), read again after every pass, and stretched up to 8x after passes that freed nothing (back to 1x when a pass frees something, the interval changes or the disk's use moves by 1 GiB). One walk of the stores per pass; a machine without a budget is walked only when the last walk found a unit over its cap, an hour has passed or the disk grew by 1 GiB. The janitor's thread is in the idle I/O class (`ioprio_set`), which mq-deadline, the default scheduler of a one-queue virtio-blk disk, honours from Linux 5.14 (the journal's writes for removals are jbd2's). A requester that goes away ends the pass before its next unit or batch; what it did is recorded (`stoppedBy: canceled`). |
| protected and priority | `eviction.protectedScopes` (owner only): never evicted or trimmed, and never holding the other scopes back under the share rule. `eviction.scopes.<scope>.priority` (-100 to 100, 0): when a pass must free space, a lower-priority scope goes first. |

Also reported: `janitor` in `GET /micropod/caches` (`intervalSeconds`, `passBudgetSeconds`, `nextRunUnix`, `running`, `last`, and the latest 32 passes, requested ones included, in `recent`: `{unix, trigger, durationMs, targetFreeBytes, targetStoresBytes, freedBytes, freedFiles, liveTrimmedBytes, units, skipped, shortBytes, stoppedBy, freeAfterBytes}`); per unit `coldBytes`, `capBytes`, `overCapBytes`, `protected`, `liveTrim`; `live: true` and the `cap` reason in `evictions.recent`; metrics `cache_live_trims`, `cache_live_trimmed_files`, `cache_live_trimmed_bytes` and the guards' `cache_live_trim_restored`, `cache_live_trim_orphans`, `cache_live_trim_stopped`, `cache_live_trim_drops` ([below](#live-trim-and-copy-on-write-views)); per unit `viewUpperBytes` (what writers' views hold outside the store, also in `totals`); and why one unit is or is not evictable now: `GET /micropod/caches/explain?scope=S&unit=U` (`GET /v1/caches/explain?scope=S&unit=U`, Connect `ExplainCacheUnit`, MCP `cache_explain` with `id: scope/unit`, `micropod cache explain scope/unit`).

#### What is pinned and why

| `reason` (pressure `pinned[]`, prune `pin`) | what it means | what lets it go |
| --- | --- | --- |
| `in-use` | a container holds the unit, and it is not trimmed while held: not a Go build cache, live trim off (the default), copy-on-write views of the store mounted, a holder the engine cannot see refresh entries (read-only bind, another process, an alias volume), or a live trim that stopped because its holders changed; `why` names the holders | its containers release it: on a CI rig, recycle idle runners that keep it mounted |
| `in-use-recent` | a Go build cache in use with live trim on: these bytes are entries used within the idle age | they age past it |
| `recent` | idle and over its cap, but its entries (Go build cache) or the unit (other kinds, and a Go build cache released within the idle age) were used too recently for the cap | the idle age or `capIdleSeconds` passes, or a pass that must free space takes it |
| `view-upper` | new entries in a trusted writer's view over the sealed Go store, in its upper on the cache disk: they reach the store only when that container exits; `why` names it | the container exits |
| `dirty` | the crash fence marked it: a writer's data is not known to be on disk | the fence's sync after its writers exit |
| `protected` | its scope is in `eviction.protectedScopes` | the owner unprotects it |

#### The cache disk is nearly full: what the engine does by itself, and what to tune

By itself, with no configuration: within 2 s of free space falling under the floor a pass starts; it takes every unit over its cap toward 90 % of it (by the rules above), then the least recently used idle units, until the disk is back at its low-water target or the pass's time budget runs out; the next pass (2 s later under pressure, at most one every 10 s) goes on. A held unit is never evicted; with live trim off (the default in this release) a held Go build cache keeps everything, so a disk filled by one is reported `stuck`. `micropod cache status` shows `PRESSURE`, what the last pass freed and when the next runs, and the units over their cap.

What to tune, each with `micropod cache policy` (or `PUT /v1/caches/policy` `eviction`, Connect `SetCachePolicy.eviction`, MCP `cache_policy_set`; applies within seconds, without a restart):

| symptom | knob |
| --- | --- |
| a held Go build cache fills the disk (`stuck`, pinned `in-use`) | release it: recycle the idle runners that keep it mounted (the pinned item's `why` names its holders), and a cap that fits it, `--tool-cap gobuild=20g`, which trims it toward the cap once it is idle (entries unused for the idle age). Not live trim: it is experimental and never applies under the sealed store's views |
| one project's store dominates the disk | `--tool-cap KIND=SIZE`, `--unit-cap 25%`, or `--scope-cap SCOPE=SIZE` |
| a cap evicts stores that ephemeral jobs reuse | `--cap-idle 24h` |
| a CI agent's gate trips before the janitor acts | `--min-free-bytes` at or above the gate's own threshold, `--target-free` well above it |
| passes stop at their budget on a large store | `--janitor-budget 5m` |
| a release scope must never lose its caches | `--protect-scopes release-*` (owner only; its bytes then count as pinned) |
| one scope should give up space before the others | `--scope-priority sandbox=-10` |

`micropod cache policy` lists every knob with its value and whether it is the default or set in machine.json; `default` restores one (`--unit-cap default`). Over the API, `liveTrim`, `liveTrimIdleSeconds`, `protectedScopes` and a tool's `liveTrim` change only on the owner's private socket (`~/.micropod/api.sock`), never over loopback TCP; an unknown key is refused by name.

#### Live trim and copy-on-write views

Live trim applies only to units held by writers bound to the store. A unit held through copy-on-write views (every holder of a Go build cache on a rig with the sealed Go store) stays whole while held and is released by recycling its holders: a CI agent does that when the pressure answer is `stuck` with units pinned `in-use`, whose `why` names the containers. Once released, the janitor's idle-time trim takes it toward its cap under the unit's exclusive lock, where no live overlay has the store as a lower layer.

Where live trim does run, a pass is guarded: holders are recorded before their view is mounted and every change of holders moves the unit's generation, which the trim compares before every entry; it reads `/proc/locks` again every 64 entries for holders in other processes; entries leave the store by rename into a quarantine directory (`.livetrim/` on the cache disk) and are unlinked only after the gate has run again, or put back; engine start puts back what a crash left there. Metrics `cache_live_trim_restored`, `cache_live_trim_stopped` (and, for the view path, `cache_live_trim_orphans`, `cache_live_trim_drops`) count what the guards did.

Also, with live trim off: a reader's view copies the mtimes of what it used into the store at its exit; cold bytes leave out entries any view copied up; what writers' views hold in their uppers on the cache disk is measured (`viewUpperBytes`) and pinned as `view-upper`; an idle Go build cache's entries count as unused for the idle age only once the unit has been released that long; and every idle age leaves out the time the Mac slept (forward steps of the guest's wall clock, logged as "the wall clock stepped forward").

**Where the incident's bytes were.** The 64.6 GiB were in the store itself: the janitor's shortfall lines that day read "scope stores 91.8 GiB, sealed Go store 1.2 GiB, other 224 MiB", and writers' views' uppers count in "other".

**Design note: what would have to be true before live trim runs under views.** The engine has the view path behind an internal switch that nothing outside its tests turns on, and a test on a real overlay (`TestLiveTrimUnderARealViewNeverLeavesAMetacopyWithoutData`, in CI's `guest-go` with the switch on) guards it. A view that copies an entry up metadata-only (Go refreshing its mtime) reads that path as EIO ("metacopy with no lower data found") for the rest of its life once the store's file is gone. Before the switch could be enabled:

1. The settle must check every view's upper and put entries back *before* it drops the dentry cache, then drop, then check again; today it drops first, which leaves an EIO window across the settle loop.
2. Dropping the dentry cache frees only unused dentries: one held by an open file, a mapping, a running executable or a cwd survives, and a touch through it at any later time copies up the already-unlinked inode, a lasting EIO the one-shot orphan check never counts. The targeted fix is to look each quarantined entry up through each view's own mount and either put it back or unlink it through that view (a whiteout), which also removes the machine-wide drop.
3. Each `drop_caches` write of `2` logs a kernel line (`6` does not), and its cost is `drop_slab` over every memory cgroup and filesystem, once per batch, with no bound on batches per pass.
4. The overlay test runs on the CI runner's kernel, not the shipped guest kernel: it must pass inside the guest first. And the clock-step handling assumes the guest's monotonic clock pauses while the Mac sleeps, which is unverified: a real sleep must show the "wall clock stepped forward" line.

#### Giving freed space back to the Mac

The machine's disks are sparse files on the Mac, and a block the guest frees stays allocated there until the guest discards it. After a prune that freed 60 GiB, a rig's cache disk file stayed 88.6 GiB allocated with 28 GiB in use. The pieces:

- **The device.** The VMM's virtio-blk offers discard on every writable disk (`VIRTIO_BLK_F_DISCARD`; `max_discard_sectors` 65,536, i.e. 32 MiB per segment, 16 segments, 4 KiB alignment) and punches each discarded range out of the image file (`fcntl(F_PUNCHHOLE)`), rounded inward to whole 4 KiB blocks, so it never frees more than the guest asked. A read-only disk is not offered discard and refuses one. It does not offer write-zeroes. The guest kernel takes those limits as the disks' `discard_max_bytes` (32 MiB) and `discard_granularity` (4 KiB).
- **The filesystems.** `/` and the cache disk are mounted without online `discard`, so nothing is discarded when a file is deleted: only `FITRIM` (fstrim) discards, and ext4 sends down only blocks it holds free.
- **Guest init's idle trim** (`mp.idle_trim`, every 10 minutes) trims each filesystem 1 GiB at a time, and only while the machine is idle (under one CPU busy and under 10 % I/O stall over a second). A busy CI rig rarely is: on the rig above, no idle-trim pass completed in the boot during which the prune freed the 60 GiB.
- **On request:** `micropod cache reclaim [--system] [--budget 2m] [--json]` (owner only over the API: `POST /v1/caches/reclaim`, Connect `ReclaimCacheDisks`, MCP `cache_reclaim`; engine `POST /micropod/caches/reclaim` `{"system": bool, "budgetSeconds": n}`, feature `cache-reclaim`, refused on a delegated socket) trims the cache disk now, and the OS disk with `--system`; 256 MiB per FITRIM, every free block; one at a time (409 while another runs), within the policy's pass budget, resuming where an unfinished one stopped.
- **By itself (enabled by default; opt out with `mp.cache_reclaim=off`).** Now that `micropod-vmm`'s VirtioBlk uses 4 parallel I/O queues (`BLK_DEFAULT_QUEUES = 4`) and bounded 1 MiB `minlen` extents, automatic reclaim runs by default: once passes (the janitor's or requested ones) have freed 1 GiB since its last reclaim, or that one stopped short, the janitor trims the cache disk on a goroutine of its own (a pressure pass is never held behind it), at most every 10 minutes and for at most 30 s, outside every lock, in the idle I/O class, never while the disk is under its floor, leaving free extents under 1 MiB (FITRIM `minlen`). Pass kernel argument `mp.cache_reclaim=off` (or `0` / `false`) in `machine.json` `kernelArguments` to opt out. The pass that started it gets its `reclaimedBytes` when it ends; the latest reclaim is `janitor.lastReclaim` (`{unix, trigger, discardedBytes, disks}`); `cache_reclaims` and `cache_reclaimed_bytes` count them in `GET /micropod/metrics`.
- **The device's checks.** A discard segment past the disk's end, or whose sector arithmetic overflows, fails the request with an I/O error and nothing of it is punched; a punch never overflows on a guest-chosen offset.

`discardedBytes` is what ext4 sent down: the free bytes of every block group it had not trimmed since it was mounted or since blocks were freed in it. The Mac frees up to that (whole 4 KiB blocks); `du` of the disk image shows the result.

##### Discard and host-space reclamation across backends

| Backend / Disk | Guest Discard Mechanism | Host Block Reclamation | Notes & APFS Clone Accounting |
| --- | --- | --- | --- |
| HVF machine OS & cache disks (`disk.ext4`, `caches.ext4`) | `FITRIM` (automatic janitor reclaim + `micropod cache reclaim` + idle trim) | `VIRTIO_BLK_F_DISCARD` → APFS `fcntl(F_PUNCHHOLE)` (4 KiB aligned) | Deleting files inside ext4 does not shrink the host file until `FITRIM` runs. `discardedBytes` reports ext4 blocks sent to the device; APFS releases whole 4 KiB blocks. |
| APFS CoW-cloned disks (persistent VM clones, named volume clones) | `FITRIM` / `F_PUNCHHOLE` on writable clone | Only **private** (unshared) 4 KiB extents shrink physical host usage immediately | Shared extents remain physically allocated on APFS until every surviving clone discards or deletes them; punching a clone never corrupts its base/sibling. |
| Read-only disks / golden templates | `VIRTIO_BLK_F_DISCARD` not advertised | Refused (`VIRTIO_BLK_S_IOERR`) | Immutable source disks cannot be punched. |
| Isolated sandboxes (`micropod sandbox run`) | Ephemeral APFS clone unlinked on exit | Whole-file unlink frees all private extents immediately | No long-lived sparse growth; checkpoints keep only their committed disk image. |
| Apple Containers runtime | Managed by Apple's `container` / `Virtualization.framework` | Outside Micropod's VirtioBlk device | Reclaim via Apple runtime garbage collection; Micropod does not report `F_PUNCHHOLE` bytes for Apple-managed disks. |

#### Contract for CI agents

A CI agent that admits work by the cache disk reads its pressure and, to make room for a job, asks for one pass to a target. Both are on the engine's own Docker socket (`~/.micropod/hvf/run/docker.sock`, as `micropod machine docker-endpoint` prints it) and on the Micropod API (`~/.micropod/api.sock`, or loopback TCP `:45454`; neither call is owner-only); a per-job (delegated) Docker socket refuses every `/micropod/…` route (403), these included.

| | engine socket | API |
| --- | --- | --- |
| feature list | `GET /micropod/caches?stats=0` `features`, and `features` in the pressure answer | `GET /v1/caches` `features`, Connect `GetCacheStatus.features`, MCP `cache_status` |
| pressure | `GET /micropod/caches/pressure` | `GET /v1/caches/pressure`, Connect `GetCachePressure`, MCP `cache_pressure` |
| trim to a target | `POST /micropod/caches/trim` | `POST /v1/caches/trim`, Connect `TrimCaches`, MCP `cache_trim` |

**Feature list.** An engine that serves these routes names them; check before calling, never infer from a version:

```json
{"features": ["cache-pressure", "cache-trim", "unit-explain", "eviction-policy", "live-trim", "cache-reclaim", "pinned-holders"]}
```

The list names what the engine can do, not what it has on: `cache-pressure`: the pressure read exists. `pinned-holders`: each pinned unit in use says who holds it (`holders`, `containers`, below); read those, never the `why` sentence, which is for people. `live-trim`: the engine can live-trim units held by writers bound to the store (whether it does is `liveTrim`, below). `cache-trim`: the trim route exists; an engine without it answers `POST /micropod/caches/trim` with 501 (an API without it: 404, Connect `unimplemented`), never as a prune. The host's API checks the engine's list itself and refuses a trim the engine cannot take (`failed_precondition`, nothing sent).

**Pressure.** `GET /micropod/caches/pressure` (add `?measure=1` to walk the stores first; at most one walk every 30 s, one at a time; otherwise the last measurement):

```json
{
  "state": "critical",
  "reason": "1.2 GiB free, under the 6.0 GiB floor; only 26.4 GiB can be freed now (64.3 GiB pinned)",
  "totalBytes": 101361000000, "freeBytes": 1288490188,
  "criticalFreeBytes": 6442450944, "warnFreeBytes": 12884901888,
  "storesBytes": 97388000000, "ceilingBytes": 30064771072,
  "reclaimableBytes": 28346000000, "pinnedBytes": 69042000000,
  "pinnedByReason": {"in-use": 69042000000},
  "pinned": [{"scope": "runner", "unit": "gobuild", "bytes": 69042000000, "reason": "in-use",
              "why": "3 container(s) hold it (3 through copy-on-write views), and 1 holder(s) in another process (a scheduler job); it stays whole until they release it (on a CI rig, idle runners that keep it mounted can be recycled); live trim is off (eviction.liveTrim: experimental and off by default; it applies only to units held by writers bound to the store, never through copy-on-write views)",
              "holders": {"total": 4, "containers": 3, "views": 3, "direct": 0, "readOnly": 0, "foreign": 1},
              "containers": [{"id": "3f9c2a7b1d04", "name": "gha-runner-1-job", "createdUnix": 1795990000, "owner": "gha-runner-1"},
                             {"id": "8e41b6c0a2f5", "name": "gha-runner-2-job", "createdUnix": 1795993600, "owner": "gha-runner-2"},
                             {"id": "c07d5e9f3b18", "name": "build", "createdUnix": 1795997200}]}],
  "needBytes": 70329706035, "stuck": true, "measuredUnix": 1796000000,
  "features": ["cache-pressure", "cache-trim", "unit-explain", "eviction-policy", "live-trim", "cache-reclaim", "pinned-holders"],
  "liveTrim": "off"
}
```

| field | unit | meaning |
| --- | --- | --- |
| `state` | | `ok`; `warn`: `freeBytes` under `warnFreeBytes`, or `storesBytes` over `ceilingBytes`; `critical`: `freeBytes` under `criticalFreeBytes` (the janitor is already at work) |
| `reason` | text | why the state, and what can be freed; absent when `ok` with nothing to say |
| `totalBytes`, `freeBytes` | bytes | the cache disk's filesystem now: size, and space available (statfs `f_bavail`), read on every call |
| `criticalFreeBytes` | bytes | the floor: `minFreeBytes`, at least 5 % of the disk and 2 GiB |
| `warnFreeBytes` | bytes | the low-water target a pass under pressure frees up to |
| `storesBytes` | bytes | what the scopes' stores hold, as last measured |
| `ceilingBytes` | bytes | the policy's `maxBytes`; absent: none |
| `reclaimableBytes` | bytes | what a pass could free now: idle units neither protected nor marked, plus, with live trim on, the cold entries of in-use Go build caches writers hold bound to the store |
| `pinnedBytes`, `pinnedByReason` | bytes | the rest of the stores, by reason (table above); `pinned[]` the largest 50 units with `scope`, `unit`, `bytes`, `reason`, `why` (for people), and for a unit in use `holders`, `containers` and `moreContainers` (below) |
| `pinned[].holders` | counts | who holds a unit in use (feature `pinned-holders`; absent when nothing holds it, and from engines before it), as `GET /micropod/caches/explain`'s `liveTrim.gate` counts them, from the same read: `total`, its lock's shared holders; `foreign`, those in another process (a scheduler job); `containers`, the holding containers the engine recorded, and of those `direct` (writers bound to the store), `views` (copy-on-write views) and `readOnly` (bound read-only). The engine records containers for the Go build cache (`gobuild`), the kind live trim may touch; for another kind `containers` is 0 and `total` still counts every holder |
| `pinned[].containers`, `pinned[].moreContainers` | | the holding containers the engine knows, oldest first, at most 16: `id` (short), `name`, `createdUnix`, and `owner`, the family it counts under as `GET /micropod/capacity` names it (absent for the host's own); `moreContainers` counts those past 16. Only the machine's own socket and the API serve the pressure: a job's socket is refused every `/micropod/…` route |
| `needBytes` | bytes | what must go for the state to be `ok` (to `warnFreeBytes`, or the stores to 90 % of the ceiling); absent when `ok` |
| `stuck` | bool | `state` is not `ok` and `reclaimableBytes` cannot cover `needBytes`: what is pinned must go first |
| `measuredUnix` | Unix seconds | when the stores were last measured (`storesBytes`, `reclaimableBytes`, pinned); the disk's numbers are always now |
| `features` | | what the engine can do (above) |
| `liveTrim` | `"on"` or `"off"` | the policy's live-trim setting (also in `GET /micropod/caches`, `GET /v1/caches`, Connect `GetCacheStatus.live_trim`, `micropod cache status`). Even `on`, a unit held through copy-on-write views stays whole |

`critical` with `stuck: false` is a disk full of cache the janitor is taking back: admit, or wait a pass. `stuck: true` is a disk full of what nothing may take now.

**Trim to a target.** `POST /micropod/caches/trim`, a JSON object with exactly these keys (any other is refused by name, 400):

```json
{"dryRun": false, "targetFreeBytes": 12884901888}
```

| key | meaning |
| --- | --- |
| `targetFreeBytes` | free bytes on the cache disk (as `freeBytes`) to reach: the pass frees what reaching it takes |
| `maxBytes` | bytes used by the scopes' stores (as `storesBytes`) to come down to; give either or both, at least one |
| `scope`, `tool`, `unit` | narrow the units the pass may take (`unit`: `gobuild` or `pip.u1000`) |
| `live` | `false` keeps in-use units whole; `true` changes nothing |
| `dryRun` | absent or `true`: report what would go, take nothing |
| `reason` | recorded with the pass |

The answer (the same object as a prune's):

```json
{
  "dryRun": false, "reason": "trim",
  "beforeBytes": 97388000000, "afterBytes": 85776000000,
  "freedBytes": 11612000000, "freedFiles": 412, "evictedUnits": 3,
  "needBytes": 11596411700, "targetFreeBytes": 12884901888, "targetReached": true,
  "skippedInUse": 1, "skippedDirty": 0,
  "skipped": {"in-use": {"units": 1, "files": 0, "bytes": 69042000000}},
  "actions": [
    {"scope": "p03", "unit": "gomod", "action": "evicted", "files": 58, "bytes": 2560000000, "reason": "prune"},
    {"scope": "runner", "unit": "gobuild", "action": "skipped-in-use", "bytes": 69042000000, "pin": "in-use",
     "why": "3 container(s) hold it (3 through copy-on-write views); it stays whole until they release it (…); live trim is off (…)"}
  ]
}
```

`beforeBytes`/`afterBytes`: the stores before and after; `freedBytes`/`freedFiles`: what went (`liveTrimmedBytes`/`liveTrimmedFiles`, when present, is the part live trim took from units in use); `targetReached`: nothing the pass set out to free is left (`shortBytes`, present when not, is what is); `stoppedBy`, when present: `time-budget` (the pass budget ran out; the janitor carries on) or `canceled` (the requester went away); `skipped` and each skipped action's `pin`/`why`: what stayed and why (`skippedProtected` counts protected units); `held`, when the target was not reached: who holds what the pass could not free. Keys may be added; none of these is renamed or removed (a test pins them on both sockets).

A prune (`POST /micropod/caches/prune`) refuses the trim's keys, in its body or as `?unit=`, `?target_free_bytes=` or `?live=`, with 400: it never reads them as a wider prune.

Guarantees: a trim stops as soon as its target is met; a Go build cache is trimmed entry by entry up to the bytes still needed, so the only overshoot is the last unit of another kind evicted whole (such a store cannot be cut in part). A trim never evicts a unit a container holds, and with live trim off it removes nothing from one. Units over their cap go first, then the least recently used.

Timeouts: pressure, 10 s; 120 s with `?measure=1` and for the first read after the engine starts (both walk the stores); a trim, the pass budget (`eviction.passBudgetSeconds`, 120 s by default, at most 3600) plus 30 s: the engine answers when the pass ends, with what it did.

## Resource series: per-container and machine stats

The engine samples every container's cgroup and its own kernel every 5 s and keeps the result, so a client draws CPU, memory and disk per container and for the whole machine, as sparklines, from one request instead of polling `docker stats` for each container. Nothing is asked of containerd or of the containers to answer: every answer comes from the engine's own store (`guest/runner/stats_*.go`). Schema `micropod.stats.v1`: within it a field is only ever added, never renamed, removed or given another unit; every answer carries `schema`, and the host's decoder refuses another major version rather than misread it.

### Where to read it

| surface | how |
| --- | --- |
| the engine, on the machine's socket (`~/.micropod/hvf/run/docker.sock`) | `GET /micropod/stats/containers`, `/micropod/stats/containers/{id}`, `/micropod/stats/families`, `/micropod/stats/machine` (any `/v1.NN` prefix) |
| the engine, on a job's delegated socket | the same, scoped to the job's family; `/micropod/stats/machine` is refused ([below](#scoping)) |
| the host API (Connect, gRPC and REST on `:45454` and `~/.micropod/api.sock`) | `RigService/ListEngineContainerStats`, `GetEngineContainerStats`, `ListEngineFamilyStats`, `GetEngineMachineStats` (`proto/micropod/v1/stats.proto`); REST `GET /v1/rig/stats/containers`, `/v1/rig/stats/containers/{id}`, `/v1/rig/stats/families`, `/v1/rig/stats/machine` |
| Go (Cuttlefish) | `micropodv1connect.RigServiceClient` from `sdk/go/gen` |
| the Micropod app (Rig tab, menu bar) | the engine's socket: `/micropod/stats/containers?since=600&step=15&fields=…&machine_fields=…` every 10 s while the panel or the Rig tab shows, then with `after=` its grid's last bucket; one container's series (`/containers/{id}`, 10 min, 1 h or 24 h) while its detail pane shows. An engine without the routes (501) is asked again every 5 minutes and `docker stats` is sampled meanwhile |
| MCP | `engine_stats` (`view`: containers, container, families, machine) |
| CLI | `micropod machine top [<container>] [--families \| --machine] [--since 10m] [--step 30s] [--watch] [--json]` (`machine stats <name>` stays Apple's machines') |

The host API is a pass-through: each call is one guest request, and the guest's JSON decodes into the proto messages as it is (their field names are the engine's JSON keys). It never boots the machine: `unavailable` while the machine does not serve, while its engine predates the routes (HTTP 501 from the guest), or while the sampler is off; `not_found` for a container the engine has no stats for; `invalid_argument` for a query the engine refuses.

### Cadence and retention

| what | value | setting (machine.json `cache.stats`) |
| --- | --- | --- |
| a sample of every running container and of the machine | every 5 s, on multiples of 5 s of the guest's clock | `intervalSeconds` 1 to 60 |
| full resolution | the last hour (720 samples at 5 s) | |
| one point a minute | the last 24 hours (1440 points) | |
| a container's writable layer and its volumes' size | each at most once a minute, and never again sooner than 50 times what its last measurement took | `diskIntervalSeconds` 10 to 3600; 0 turns sizes off |
| a container that stopped running (exited, or removed) | its series is kept 30 minutes after it stopped, 512 such series at most (the oldest stop goes first) | `retainExitedMinutes` 1 to 1440 |
| all series together | at most 32 MiB | `maxMemoryMiB` 4 to 1024 |
| everything | on | `mode`: `on`, `off` |

Each minute point holds that minute's samples: the mean of a rate or a share, the max of memory, pids, sizes and the kernel's avg10 shares, the min of free space and available memory, the sum of event counts (each field's own rule is in the tables below). A request's buckets aggregate the same way. A bucket takes minute points only for the minutes before the one holding the oldest full-resolution sample, so the minute a container started (or the ring was cut in) is counted once.

Retention, precisely:

- A container is listed while the engine has it (created, running, exited), and once removed while its series is kept. After that a stopped container still in the engine is listed with its identity and exit, `latest` null and every bucket null; a removed one is gone.
- A restart (by its policy or `docker restart`) continues the container's series. The buckets while it was down are null, and the first sample after the start has no rates (its new cgroup's counters start again).
- A container that ran for less than one interval may have no sample at all: it is listed with its state, exit code and OOM flag, `latest` null.
- At the memory budget, the series of containers that no longer run go first (the oldest stop first), then the running series with the most points give up their oldest quarter, minute points first. A container never loses its latest sample. `sampler.evicted_points` counts what went.
- The series live in the engine's memory: a machine restart or a payload apply starts them empty.

### Scoping

| socket | sees |
| --- | --- |
| the machine's own socket, no family named | every container, the families, the machine and the sampler |
| the machine's socket with `X-Micropod-Family: <name>` or `?family=<name>` | that family's containers and family row (both given and different: 403); the machine and the sampler too. The header attributes, it is no boundary, as everywhere on that socket |
| a job's delegated socket | only its own family (the containers `docker ps` there shows, removed ones included), never the machine's figures or the sampler (`/micropod/stats/machine` answers 403, the list has no `machine` or `sampler`); another family's container is 404 by ID, name and prefix. Every other `/micropod/*` route stays refused there |
| the host API | as the machine's own socket |

### The query

Every route takes the same parameters; the host API's `EngineStatsQuery` has a field for each (seconds as integers).

| parameter | meaning | default |
| --- | --- | --- |
| `since` | the series window, back from the latest sample: a Go duration (`10m`, `90s`, `2h`) or seconds; more than 0 and at most `24h` | the list: no series at all; the other routes: `10m` |
| `after` | Unix ms: buckets from the one holding `after + 1` on, for a client that polls and appends. It replaces its buckets from the answer's `start_unix_ms` on (the first may have grown) | |
| `step` | bucket width, a duration or seconds | the resolution the window needs: the interval within the last hour, 1 minute beyond it. Always rounded up to a whole number of that resolution, and widened so a series has at most 720 buckets |
| `fields` | series columns, comma-separated, by the sample field names below (the machine route: the machine's) | every column |
| `machine_fields` | the list's machine columns | every column |
| `state` | `running`, `exited` (exited, dead or removed) or `all` | `all` |
| `family` | only that family | every family the socket sees |
| `labels` | `default` (keys starting `io.micropod.`, `cuttle.`, `cuttlefish.`, `com.docker.compose.project`, `com.docker.compose.service`, `org.testcontainers`; values cut to 256 bytes), `all` or `none` | `default` |

An unknown field name, parameter value, or a window past 24 h is HTTP 400 naming the problem; an ambiguous ID prefix 409; no such container 404; a sampler that is off (or not running yet) 503; any other method than GET or HEAD 405.

Every series of one answer is on the same grid: bucket `i` covers `[start_unix_ms + i*step_ms, start_unix_ms + (i+1)*step_ms)`, `start_unix_ms` is a multiple of `step_ms`, and the last bucket holds the latest sample (`sampled_unix_ms`). So families' series add up bucket for bucket, and two answers with the same step line up.

### The answers

Every answer starts with `schema` (`"micropod.stats.v1"`), `sampled_unix_ms` (the latest sample, Unix ms) and `interval_seconds`.

| route | then |
| --- | --- |
| `/containers` | `containers` (newest created first), `families` (the most running first), and on the machine's socket `machine` and `sampler` |
| `/containers/{id}` | `container`. `{id}` is a full ID, a name (one still in the engine first, else the latest to stop) or a unique ID prefix of at least 4 |
| `/families` | `families` |
| `/machine` | `machine`, `sampler` |

A container:

| field | |
| --- | --- |
| `id`, `name`, `image`, `image_id` | as `docker inspect` has them |
| `family` | the family it counts under, as in the [capacity report](#admission-the-capacity-report): a delegated socket's owner and what it created, named by the owner's `io.micropod.family` label or its name; or the host's containers with the same `io.micropod.family` (`X-Micropod-Family`); `""` for the host's own, unattributed |
| `owner_id` | the container whose delegated socket created it; `""` when the host did |
| `trust`, `cache_scope` | its tier (`trusted`, `untrusted`, `readonly`) and dependency-cache scope; `""` without a cache plan |
| `stand_in` | `buildkitd` or `binfmt` for a [stand-in](#builds-buildx-builders-the-classic-builder-privileged-containers); absent otherwise |
| `labels` | per `labels`; absent when none |
| `limits` | `cpus` (CPU quota in CPUs, 0 for none), `memory_bytes`, `pids`: what the engine gave it |
| `state` | `created`, `running`, `paused`, `restarting`, `exited`, `dead`, or `removed` |
| `created_unix_ms`, `started_unix_ms`, `finished_unix_ms` | 0 for never; `finished` is the latest exit |
| `exit_code`, `oom_killed`, `restarts` | the latest exit, whether the kernel's OOM killer (or the [memory-pressure rule](#a-container-that-thrashes-at-its-memory-limit)) ended it, starts by its restart policy |
| `latest` | the newest sample, the last one for a container that stopped; null before the first and once its series went |
| `series` | with a window: `start_unix_ms`, `step_ms`, `count`, then one array of `count` values per column |
| `pressure_guard` | what the [memory-pressure rule](#a-container-that-thrashes-at-its-memory-limit) makes of it ([below](#the-memory-pressure-rules-state)); null for a container the rule never read (one that never ran, or a kernel without PSI) |

A container sample (`latest`, and the series columns but the four latest-only fields). Rates are over the interval before `t_unix_ms`; gauges are the value at it; counts are since the sample before. `null` is a value the sample does not have.

| field | unit | from (the container's cgroup v2) | bucket | null when |
| --- | --- | --- | --- | --- |
| `t_unix_ms` | Unix ms | | | |
| `cpu_cores` | CPU-seconds per second (1 = one CPU busy) | `cpu.stat` `usage_usec` | mean | the first sample of a start |
| `cpu_throttled_cores` | throttled CPU-seconds per second, summed over CPUs | `cpu.stat` `throttled_usec` | mean | the first sample |
| `mem_bytes` | bytes: anonymous memory and page cache | `memory.current` | max | |
| `mem_working_set_bytes` | bytes: `memory.current` less `inactive_file`, what `docker stats` calls usage | `memory.current`, `memory.stat` | max | |
| `mem_pressure_some_pct`, `mem_pressure_full_pct` | share of the time between two reads of `memory.pressure` (about the interval), 0 to 100, in which some (all) of its tasks waited on memory | `memory.pressure` totals, as the memory-pressure rule read them (below) | mean | the first sample |
| `cpu_pressure_some_pct`, `io_pressure_some_pct` | the same for CPU and IO | `cpu.pressure`, `io.pressure` | mean | the first sample |
| `io_read_bps`, `io_write_bps` | bytes per second to and from block devices | `io.stat` | mean | always on the shipped guest: its cgroups do not enable the io controller (guest init and `start.sh` enable cpu, memory, pids and cpuset). The machine's disk IO is in the machine sample |
| `pids` | processes and threads | `pids.current` | max | |
| `rootfs_bytes` | bytes on disk of its writable layer | the snapshotter's usage, as `docker system df` | max | not measured yet, or sizes off |
| `volumes_bytes` | bytes on disk of the named volumes it mounts, shared dependency caches left out | a walk of each volume, as `docker system df -v` | max | not measured yet, or sizes off |
| `mem_peak_bytes` | latest only: the most since this start | `memory.peak` | | |
| `mem_max_bytes` | latest only: its memory limit | `memory.max` | | no limit (`max`) |
| `oom_kills` | latest only: processes the OOM killer ended in this start | `memory.events` `oom_kill` | | |
| `disk_unix_ms` | latest only: when the sizes were measured | | | |
| `mem_pressure_some_avg10`, `mem_pressure_full_avg10` | the kernel's own running share of the last ~10 s, 0 to 100, in which some (all) of its tasks waited on memory: `full` is what the memory-pressure rule judges | `memory.pressure` `avg10`, as the rule read it | max | the file could not be read |
| `mem_events_max` | count: charges that met `memory.max` since the sample before (a container at its limit) | `memory.events` `max` | sum | the first sample of a start; a counter that went back |
| `mem_events_oom` | count: times the limit was hit and reclaim failed | `memory.events` `oom` | sum | as above |
| `mem_events_oom_kill` | count: processes the OOM killer ended | `memory.events` `oom_kill` | sum | as above |

`memory.pressure` and `memory.events` are the memory-pressure rule's reads: it reads both files of every running container every 2 s (`memory.events` only for the stats; on its own it reads it only for a container over its threshold), and the sampler takes its latest read instead of opening them again. It opens them itself only when the rule has no read of that container from the last 5 s that is newer than the one its previous sample used: a container the rule does not follow, a kernel without PSI, or a sampler `intervalSeconds` under the rule's 2 s (every other sample there). A share is then over the time between the rule's two reads, the later of which may be up to 2 s before the sample's `t_unix_ms`.

#### The memory-pressure rule's state

A container's `pressure_guard`:

| field | |
| --- | --- |
| `state` | `cool` (followed, not thrashing); `hot` (`full` avg10 at or over the threshold while at its own limit: a run is being counted); `would_kill` (a run reached its verdict under `action: report`; held until the run eases); `killed` (the rule killed it: exit 137, `oom_killed` true, the reason in `State.Error`); `kill_failed` (the kill was refused; the run is not judged again until it eases); `off` (not judged: the action is `off`, or the container is paused) |
| `hot_since_unix_ms` | when the current hot run began (of a container that stopped, its last); 0 outside one |
| `hot_seconds` | the run's observed length (a gap of more than 10 s between two reads counts 10 s), to 0.1 s |
| `peak_full_avg10` | the run's highest `full` avg10 |
| `reason` | `would_kill`, `killed`, `kill_failed`: the kill's reason (`killed: sustained memory pressure at its 8 GiB limit (…)`), as the container's stderr and `State.Error` have it |
| `updated_unix_ms` | the rule's read the state is from |

A container that stopped keeps the state of the rule's last read while it ran, except that `killed` is given whenever the rule's kill ended its latest start, and a `killed` whose exit was not that kill (it exited another way first) reads `hot`. A start in a new runtime container (a restart) begins with no state until the rule's first read of it.

A family: `name`, `containers` (how many the answer lists), `running`, `latest` (the running members' latest samples summed; null with none running) and with a window `series` (every listed member's buckets summed: a bucket where no member had a value is null). Every column is summed, the shares and avg10 shares too: a family's share is not a share of anything (read its members' for that); its event counts are the family's events.

The machine: `cpus`, `memory_bytes`, `os_disk_total_bytes`, `cache_disk_total_bytes` (0 without a cache disk), `latest`, with a window `series`, and `pressure_guard`: the memory-pressure rule's policy in force (`action`, `full_avg10`, `seconds`), the running containers it follows (`watched`) and of them hot now (`hot`), and since the engine started `kills_total`, `kill_failures_total`, `reports_total` (verdicts under `report`), `runs_total` (hot runs begun) and `eased_total` (runs that eased before a verdict), as `/micropod/metrics` counts them. Its sample:

| field | unit | from | bucket |
| --- | --- | --- | --- |
| `cpu_cores` | busy CPUs over the interval | `/proc/stat` | mean |
| `mem_used_bytes`, `mem_available_bytes` | bytes | `/proc/meminfo` (`MemTotal - MemAvailable`, `MemAvailable`) | max, min |
| `cpu_pressure_some_pct`, `mem_pressure_some_pct`, `mem_pressure_full_pct`, `io_pressure_some_pct`, `io_pressure_full_pct` | share of the interval, 0 to 100 | `/proc/pressure/*` totals | mean |
| `os_disk_free_bytes`, `cache_disk_free_bytes` | bytes (`cache_*` null without a cache disk) | `statfs` | min |
| `os_disk_read_bps`, `os_disk_write_bps`, `cache_disk_read_bps`, `cache_disk_write_bps` | bytes per second, whoever caused them | `/proc/diskstats` | mean |
| `containers_running` | containers sampled in the pass | | max |
| `containers_cpu_cores`, `containers_mem_bytes`, `containers_mem_working_set_bytes`, `containers_io_read_bps`, `containers_io_write_bps`, `containers_pids` | the containers' samples of the same pass, summed: 0 with none running, null when none of them has the value (`containers_io_*` on the shipped guest) | | mean for rates, max for the rest |
| `load1` | | `/proc/loadavg` | mean |

The sampler: its policy (`interval_seconds`, `disk_interval_seconds`, `retain_exited_seconds`, `max_memory_bytes`), what it holds (`memory_bytes`, `series`, `points`, `evicted_points`), and what it costs (`passes`, `containers_sampled`, `last_pass_unix_ms`; of the latest pass `last_pass_ms`, `last_pass_cpu_ms` and `last_pass_lock_ms`, how long it held the engine's lock; `cpu_seconds_total`; `disk_passes`, `last_disk_pass_ms`, `disk_cpu_seconds_total` for the sizes).

Through the host API the same fields arrive in the proto messages: a null value is an unset `optional` field (`hasCpuCores` false in Swift), a null bucket is NaN, and the REST and Connect JSON spell field names in lowerCamelCase, NaN as `"NaN"` and 64-bit integers as strings, as proto3 JSON does. The MCP tool and `machine top --json` keep the engine's snake_case names.

### One request for every container's latest sample and a 10-minute sparkline

On the machine's socket, a client that draws a row per container with three sparklines asks once:

```
curl -s --unix-socket ~/.micropod/hvf/run/docker.sock \
  'http://d/micropod/stats/containers?since=10m&step=30s&fields=cpu_cores,mem_working_set_bytes,volumes_bytes&machine_fields=cpu_cores,mem_used_bytes'
```

The answer below is a throwaway machine's (6 vCPUs, the engine of this change), with one Cuttlefish-like job family: an attempt container with a 4-CPU, 2 GiB limit and a workspace volume, busy on one CPU, holding 48 MiB of shared memory and with a 96 MiB file in its volume; a service container; and a step that ran 12 s at one CPU and exited 0. The third container (`cf-run-4242-postgres`, idle) is left out here; nothing else is edited. The attempt's `mem_bytes` (154 MB) is mostly its volume file's page cache; `mem_working_set_bytes` (52 MB) is what it holds. The family's last `cpu_cores` bucket adds the step's CPU to the attempt's. The machine's buckets before the engine started are null.

```json
{
  "schema": "micropod.stats.v1",
  "sampled_unix_ms": 1796038700001,
  "interval_seconds": 5,
  "containers": [
    {
      "id": "c6ee664575f6136677f8bf0d0f49cf3f01c4970295be9f01ec9748fa8d51b46a",
      "name": "cf-run-4242-migrate",
      "image": "alpine:3.20",
      "image_id": "sha256:ab3fe4defd29ba6231229a4d41440ac8bde8218e85870e53876277faa24b35c4",
      "family": "cf-run-4242",
      "owner_id": "",
      "trust": "untrusted",
      "cache_scope": "default",
      "labels": {
        "io.micropod.family": "cf-run-4242"
      },
      "limits": {
        "cpus": 0,
        "memory_bytes": 8397287424,
        "pids": 65536
      },
      "state": "exited",
      "created_unix_ms": 1796038685347,
      "started_unix_ms": 1796038685410,
      "finished_unix_ms": 1796038697442,
      "exit_code": 0,
      "oom_killed": false,
      "restarts": 0,
      "latest": {
        "t_unix_ms": 1796038695000,
        "cpu_cores": 1,
        "cpu_throttled_cores": 0,
        "mem_bytes": 1064960,
        "mem_working_set_bytes": 1064960,
        "mem_pressure_some_pct": 0,
        "mem_pressure_full_pct": 0,
        "cpu_pressure_some_pct": 0,
        "io_pressure_some_pct": 0,
        "io_read_bps": null,
        "io_write_bps": null,
        "pids": 3,
        "rootfs_bytes": 8192,
        "volumes_bytes": 0,
        "mem_peak_bytes": 5459968,
        "mem_max_bytes": 8397287424,
        "oom_kills": 0,
        "disk_unix_ms": 1796038691430
      },
      "series": {
        "start_unix_ms": 1796038080000,
        "step_ms": 30000,
        "count": 21,
        "cpu_cores": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 1],
        "mem_working_set_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 1101824],
        "volumes_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 0]
      }
    },
    {
      "id": "3cf2b81eed66099cc944545dafc7cc0c3ea8564d4d361b21cfc8dcb189000f69",
      "name": "cf-attempt-4242",
      "image": "alpine:3.20",
      "image_id": "sha256:ab3fe4defd29ba6231229a4d41440ac8bde8218e85870e53876277faa24b35c4",
      "family": "cf-run-4242",
      "owner_id": "",
      "trust": "untrusted",
      "cache_scope": "default",
      "labels": {
        "cuttle.kind": "attempt",
        "cuttle.owner": "agent-desktop",
        "cuttle.run_id": "4242",
        "io.micropod.family": "cf-run-4242"
      },
      "limits": {
        "cpus": 4,
        "memory_bytes": 2147483648,
        "pids": 65536
      },
      "state": "running",
      "created_unix_ms": 1796038601638,
      "started_unix_ms": 1796038601781,
      "finished_unix_ms": 0,
      "exit_code": 0,
      "oom_killed": false,
      "restarts": 0,
      "latest": {
        "t_unix_ms": 1796038700001,
        "cpu_cores": 1,
        "cpu_throttled_cores": 0,
        "mem_bytes": 153554944,
        "mem_working_set_bytes": 52412416,
        "mem_pressure_some_pct": 0,
        "mem_pressure_full_pct": 0,
        "cpu_pressure_some_pct": 0,
        "io_pressure_some_pct": 0,
        "io_read_bps": null,
        "io_write_bps": null,
        "pids": 2,
        "rootfs_bytes": 12288,
        "volumes_bytes": 100667392,
        "mem_peak_bytes": 155426816,
        "mem_max_bytes": 2147483648,
        "oom_kills": 0,
        "disk_unix_ms": 1796038671431
      },
      "series": {
        "start_unix_ms": 1796038080000,
        "step_ms": 30000,
        "count": 21,
        "cpu_cores": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 0.997, 0.997, 0.999, 1, 1],
        "mem_working_set_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 53112832, 53112832, 53104640, 53104640, 53104640],
        "volumes_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 100667392, 100667392, 100667392, 100667392, 100667392]
      }
    }
  ],
  "families": [
    {
      "name": "cf-run-4242",
      "containers": 3,
      "running": 2,
      "latest": {
        "t_unix_ms": 1796038700001,
        "cpu_cores": 1,
        "cpu_throttled_cores": 0,
        "mem_bytes": 153886720,
        "mem_working_set_bytes": 52744192,
        "mem_pressure_some_pct": 0,
        "mem_pressure_full_pct": 0,
        "cpu_pressure_some_pct": 0,
        "io_pressure_some_pct": 0,
        "io_read_bps": null,
        "io_write_bps": null,
        "pids": 3,
        "rootfs_bytes": 20480,
        "volumes_bytes": 100667392
      },
      "series": {
        "start_unix_ms": 1796038080000,
        "step_ms": 30000,
        "count": 21,
        "cpu_cores": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 0.997, 0.997, 0.999, 1, 2],
        "mem_working_set_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 53690368, 53690368, 53682176, 53682176, 54784000],
        "volumes_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 100667392, 100667392, 100667392, 100667392, 100667392]
      }
    }
  ],
  "machine": {
    "cpus": 6,
    "memory_bytes": 8397287424,
    "os_disk_total_bytes": 33818648576,
    "cache_disk_total_bytes": 8453079040,
    "latest": {
      "t_unix_ms": 1796038700001,
      "cpu_cores": 1.624,
      "mem_used_bytes": 243048448,
      "mem_available_bytes": 8154238976,
      "cpu_pressure_some_pct": 0.01,
      "mem_pressure_some_pct": 0,
      "mem_pressure_full_pct": 0,
      "io_pressure_some_pct": 0.05,
      "io_pressure_full_pct": 0.05,
      "os_disk_free_bytes": 23367290880,
      "cache_disk_free_bytes": 8436260864,
      "containers_running": 2,
      "containers_cpu_cores": 1,
      "containers_mem_bytes": 153886720,
      "containers_mem_working_set_bytes": 52744192,
      "containers_io_read_bps": null,
      "containers_io_write_bps": null,
      "containers_pids": 3,
      "load1": 1.02,
      "os_disk_read_bps": 7372,
      "os_disk_write_bps": 182650,
      "cache_disk_read_bps": 0,
      "cache_disk_write_bps": 0
    },
    "series": {
      "start_unix_ms": 1796038080000,
      "step_ms": 30000,
      "count": 21,
      "cpu_cores": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 1.019, 1.019, 1.008, 1.004, 1.5],
      "mem_used_bytes": [null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, 259170304, 259170304, 251023360, 239415296, 249798656]
    }
  },
  "sampler": {
    "interval_seconds": 5,
    "disk_interval_seconds": 60,
    "retain_exited_seconds": 1800,
    "max_memory_bytes": 33554432,
    "memory_bytes": 13038,
    "series": 3,
    "points": 69,
    "passes": 20,
    "containers_sampled": 2,
    "last_pass_unix_ms": 1796038700001,
    "last_pass_ms": 0.152,
    "last_pass_cpu_ms": 0.149,
    "last_pass_lock_ms": 0.011,
    "cpu_seconds_total": 0.003035621,
    "disk_passes": 3,
    "last_disk_pass_ms": 0.37,
    "disk_cpu_seconds_total": 0.000529292,
    "evicted_points": 0
  }
}
```

The memory-pressure rule's fields, measured on a throwaway machine (4 vCPUs, 8 GiB, this engine) on 30 Nov 2026. Two containers at a 512 MiB limit each held 440 MiB in `/dev/shm` while 12 readers cycled through 160 MiB of files in their writable layer: reclaim at the limit always found a file page to take, and every reader refaulted it. Their own `full` avg10 held at 13-18 %, so the rule was set to `{"fullAvg10": 10, "seconds": 60}` (its floor; the default 50 % is for the livelock above). The first ran under `action: kill` and was killed 60 s into its run; the second under `action: report`. Asked with `?since=5m&step=30s&fields=mem_pressure_full_avg10,mem_events_max,mem_events_oom_kill&labels=none&state=all`, trimmed to these two (and the other fields of `latest` left out):

```json
{
  "containers": [
    {
      "name": "cf-run-5102-build-3",
      "state": "running",
      "exit_code": 0,
      "oom_killed": false,
      "latest": {
        "t_unix_ms": 1796043055000,
        "mem_working_set_bytes": 498761728,
        "mem_max_bytes": 536870912,
        "mem_pressure_some_avg10": 16.31,
        "mem_pressure_full_avg10": 15.37,
        "mem_events_max": 115336,
        "mem_events_oom": 0,
        "mem_events_oom_kill": 0
      },
      "series": {
        "start_unix_ms": 1796042730000,
        "step_ms": 30000,
        "count": 11,
        "mem_pressure_full_avg10": [15.84, 16.61, 17.4, 17.2, 17.5, 16.68, 16.03, 17.31, 16.63, 16.45, 15.58],
        "mem_events_max": [653087, 657059, 672212, 653107, 625355, 657887, 765788, 672840, 633338, 569806, 628947],
        "mem_events_oom_kill": [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
      },
      "pressure_guard": {
        "state": "would_kill",
        "hot_since_unix_ms": 1796042698962,
        "hot_seconds": 356,
        "peak_full_avg10": 18.49,
        "reason": "killed: sustained memory pressure at its 512 MiB limit (memory stall full avg10 10 % or more for 60 s; last 14.9 %, 511.98 MiB in use)",
        "updated_unix_ms": 1796043054966
      }
    },
    {
      "name": "cf-run-5102-build",
      "state": "exited",
      "exit_code": 137,
      "oom_killed": true,
      "latest": {
        "t_unix_ms": 1796042670001,
        "mem_working_set_bytes": 502796288,
        "mem_max_bytes": 536870912,
        "mem_pressure_some_avg10": 14.73,
        "mem_pressure_full_avg10": 13.5,
        "mem_events_max": 96334,
        "mem_events_oom": 0,
        "mem_events_oom_kill": 0
      },
      "pressure_guard": {
        "state": "killed",
        "hot_since_unix_ms": 1796042610966,
        "hot_seconds": 58,
        "peak_full_avg10": 15.81,
        "reason": "killed: sustained memory pressure at its 512 MiB limit (memory stall full avg10 10 % or more for 60 s; last 12.6 %, 511.88 MiB in use)",
        "updated_unix_ms": 1796042668963
      }
    }
  ],
  "machine": {
    "pressure_guard": {
      "action": "report",
      "full_avg10": 10,
      "seconds": 60,
      "watched": 47,
      "hot": 1,
      "kills_total": 1,
      "kill_failures_total": 0,
      "reports_total": 1,
      "runs_total": 3,
      "eased_total": 1
    }
  }
}
```

`mem_events_max` is about 21 000 a second at the limit (a bucket sums 6 samples); the killed container's series is null in this window (it stopped before it). Two things the figures do not say: a stopped container's `hot_seconds` is of the sampler's last read while it ran, up to one interval before the kill (58 here against the rule's 60, which the reason states); and a container the kernel OOM-killed in its last interval keeps `oom_kills` and `mem_events_oom_kill` 0 in `latest` (its cgroup went with it; a third container here, whose `tail /dev/zero` the kernel OOM-killed at its 128 MiB limit between two samples, reads `oom_killed: true` and both 0). `oom_killed` is the flag to read.

Its size grows with the containers, the columns and the window, never past 720 buckets a series: with 100 running containers on the same machine this request was 143 KB and took 0.8 ms; with every column 262 KB (1.4 ms); with no window (the latest samples only) 96 KB (0.7 ms); an hour of every column at 5 s, 5.1 MB (18.6 ms). A client that polls keeps the grid and asks with `after=<its last bucket's start>` and the same `step`, so each answer is a bucket or two per series. A UI that refreshes faster than the interval gains nothing: the store changes once per interval (`sampled_unix_ms`).

### Settings

```
f=~/.micropod/hvf/machine.json
jq '.cache.stats = {"intervalSeconds": 5, "diskIntervalSeconds": 60, "retainExitedMinutes": 30, "maxMemoryMiB": 32}' "$f" > "$f.new" && mv "$f.new" "$f"
micropod machine cache policy --docker-socket any     # re-renders run/guest-config/cache-policy.json; the engine reads it within 2 s
curl -s --unix-socket ~/.micropod/hvf/run/docker.sock 'http://d/micropod/stats/machine?since=10s' | jq .sampler
```

(`--docker-socket any` on the rig, as for the [sealed store](#turning-it-on): pass the machine's own value.) Every key is optional; one of the wrong type or out of range keeps its default and is logged (`cache policy: stats.…: the stats sampler keeps that setting's default`), never failing the rest of the cache policy. `{"mode": "off"}` stops sampling and drops what is held; every route then answers 503. A new interval applies from the next sample; the full-resolution ring of a series already held is resized to an hour at the new interval (the minute points stay). An engine without this change ignores the key.

### What it costs

Measured on a throwaway 6-vCPU, 8 GiB machine (the payload of a9a2bb8d, the rig's policy) on 30 Nov 2026, before the sampler took `memory.pressure` and `memory.events` from the memory-pressure rule and gained five columns: a pass now opens two files fewer a container while the rule's reads are fresh, and the rule opens `memory.events` of every container every 2 s while the sampler runs (one file more a container every 2 s); the figures below were not measured again on a machine:

| what | figure |
| --- | --- |
| one pass over 100 running containers, every 5 s | 2.28 ms median (3.50 max), of which 2.27 ms CPU (`last_pass_ms`, `last_pass_cpu_ms`, over 24 passes): about 23 µs a container, 0.05 % of one CPU |
| the engine lock a pass holds (the copy of a few fields per container) | 0.035 ms median, 0.053 ms max (`last_pass_lock_ms`): what a start or stop can wait for the sampler |
| the engine process in all, 100 idle containers, 180 s windows (`/micropod/metrics?host=1`) | 0.156 % and 0.139 % of one CPU with the sampler, 0.050 % with `stats.mode: off`: the sampler, its size walks and its garbage cost about 0.1 % of one CPU |
| sizes, 100 containers' layers and volumes | 12 to 36 ms a minute (`last_disk_pass_ms`) |
| memory | 80 bytes a container point (an 8-byte time and 18 four-byte values), 96 a machine point: at most 58 KB a container for the hour and 115 KB for the day, about 10 KB for a 10-minute job; 100 containers for an hour about 5.8 MB. The rings grow as they fill, up to those sizes; `sampler.memory_bytes` counts what is allocated. The default 32 MiB holds a full day of about 190 containers before the budget trims |
| a pass in the unit benchmark (`BenchmarkStatsPass100`, 100 containers' cgroup files on the test container's disk) | 1.17 ms, 28 KB and 1119 allocations. Measured again on 30 Nov 2026 in a 4-vCPU sandbox micro-VM, median of 5: a9a2bb8d 0.99 ms, 31 KB, 1120 allocations; with the five new columns, reading every file itself, 1.07 ms, 36 KB, 1121; with the rule's reads fresh (`BenchmarkStatsPass100WithTheRulesReads`, the rule's own round not counted) 0.88 ms, 30 KB, 920 |

Checked against each container's own cgroup files, read from inside it over the same minute: a container running two busy loops read 2.0007 cores against its `cpu.stat`'s 1.9990; one holding 500 MiB of `/dev/shm` 524,357,632 bytes of working set against its `memory.current` of 525,012,992; a writer of 8 MiB with `oflag=direct` every half second gave a mean `os_disk_write_bps` of 16.46 MB/s against the guest's `/proc/diskstats` 16.35 MB/s; its writable layer read 268,451,840 bytes for a 268,435,456-byte file, and its volume 402,653,184 bytes against `du`'s 402,657,280. A container that exited 3 kept its state, exit code and series after `docker rm` (`state: removed`); one OOM-killed within its first second was listed with `exit_code` 137 and `oom_killed` true, and no sample.

Not covered: per-container block IO bytes (the io controller, above); network bytes (`docker stats` still has them); GPU or other devices. The series do not survive an engine restart.

## The sealed Go build store

A project with no trusted writer has no Go build store, so every one of its Go steps compiles cold: the standard library and every third-party package, about 35 CPU-seconds a reader on the gate's fixture. The sealed store is a Go build cache the engine fills itself and every Go build-cache view of every container reads, of any project and tier, under the project's own store. Nothing a job does writes it: not a label, not a Docker API call, not a trusted writer.

What it holds, per pinned toolchain image (by digest):

- `std`: the standard library, one batch per build configuration (`cgo1`, `cgo0`, `notrimpath`, opt-in `race`), compiled from nothing but the toolchain. About 31 CPU-s and 158 MB for the first configuration, much less for each after (the second shares most entries).
- `mod`: the public third-party packages readers compiled themselves, from module source the rig's dependency proxy holds and the checksum database verifies. A batch is made from a reader that missed: at its exit the engine reads its `go.mod` (through the descriptors its start bound its mounts from, never by resolving a path again; data, 64 KiB at most, `replace` and `exclude` refused) and recovers the import paths of the third-party packages it compiled from its own private upper; the seed then compiles exactly those packages' closure. On the gate's fixture that is 125 packages, 10 CPU-s and 75 MB, after which a new project's reader compiles only its own 3 packages.

Measured on a throwaway 8-vCPU machine ([performance.md](performance.md#sealed-go-build-store-and-reader-views-2026-11-29)): a fresh project's untrusted reader went from 357 compiles, 28-30 CPU-s and 4.9-5.3 s to 3 compiles, 0.7-0.9 CPU-s and 0.35-0.43 s; 32 such readers at once from 148-163 s to 3.8-5.3 s.

### Turning it on

In `machine.json` `cache` (the host renders it into the guest's policy; a running machine applies it within 2 s):

```json
"sealedGo": {
  "mode": "std",
  "toolchains": ["docker.io/library/golang@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666"]
}
```

then re-render it by setting a flag to the value the machine already has. On the rig, whose policy is `docker socket: any`, that is:

```
micropod machine cache policy --docker-socket any                     # prints "applied (…/run/guest-config/cache-policy.json)"
jq .sealedGo.mode ~/.micropod/hvf/run/guest-config/cache-policy.json  # "std": the host rendered it
micropod cache status | grep -E '^(POLICY|SEALED GO):'                # "sealed Go store std" once the guest read it (2 s)
```

With no flag, `micropod machine cache policy` only shows the policy and renders nothing: the guest keeps the policy it had, `sealedGo` absent included. Its `docker socket:` line names the value to pass back; on a machine whose policy is `trusted`, pass `--docker-socket trusted` instead, since `any` would change it. Every other key is optional: `configs` (default `cgo1`, `cgo0`, `notrimpath`), `maxBytes` (8 GiB, counted apart from the scopes' `maxBytes`), `scopeQuotaBytes` (2 GiB a requesting scope), `seedCPUs` (4, or half the machine's CPUs if fewer), `seedIdleBusyCPUs` (4), `seedFreezeBusyCPUs` (8), `seedsPerHour` (6), `seedsPerScopeHour` (2). A value the guest does not know fails the whole policy closed, as for the other host-owned keys. A toolchain must be named by its digest: `docker image inspect golang:1 --format '{{index .RepoDigests 0}}'` on the machine's socket gives it. The host checks each reference by the guest's own grammar (lowercase repository path; `golang@sha256:…` and `docker.io/library/golang@sha256:…` are one toolchain, named twice if both are listed), so a policy the host accepts never fails closed in the guest; `guest/runner/testdata/sealed_toolchain_refs.json` is the table both are tested against. The seeder takes a pinned toolchain only when the machine's record of that reference points at the digest itself and the image CRI runs for it is the one that digest's own content names (an index's linux/arm64 manifest's config): a job's `docker load` under `imageNames` shared can write a record of any name, `golang@sha256:<pin>` included, pointing at its own image, and such a record is refused (`sealed gobuild: toolchain …: the image record … points at …`), so nothing is seeded from it. With `sealedGo` not `off`, the seeder then pulls the reference by digest again, which has CRI write the record back at the digest's own content, and checks it again, so a job's load costs the key one pass (logged `…; pulled it again by digest, and it is the pinned toolchain`). If that pull fails (the registry unreachable), the key stays refused, and the next pass, 5 s later, tries again; with `sealedGo.mode: off` nothing is pulled. Under `imageNames: family` a job's names never reach the machine's records at all; the pinned image is always the machine's own record of the digest, never a family's.

Switching it off: `mode: off` with the toolchains still listed stops seeding and takes the store out of every new view, and keeps the store. A policy the guest did not read from the host's file (a missing or invalid `cache-policy.json`, a share that did not mount, a value this engine does not know, all of which fail closed) never removes anything. A policy read from the file that pins no toolchain (the `sealedGo` section removed) removes the store only after a key has gone unpinned for 24 hours; one that pins other toolchains, every one of them resolved, removes the keys it no longer names at the next collection.

Rollout order: ship with `sealedGo` absent; run the gate; set `mode: std` and run Cuttlefish's Phase A gate with `--require-sealed std`; once the depproxy has the cache-only mode below and `proxyUntrusted` is on, set `mode: modules` and run the gate with `--require-sealed modules`. Each switch is the re-render above, checked the same way. `mode: modules` without either runs as `std`, and `GET /micropod/caches` says why (`sealed.modulesWhyNot`: `no-go-proxy`, `proxy-untrusted-off`; a harvest says `depproxy-no-cache-only`).

`"goViewTrimStamp": false` turns off the other change to Go views: each one's private upper gets a fresh `trim.txt`, so Go does not scan an aged store and white out its old entries in every view (on by default, with or without the sealed store).

### What the dependency proxy must do for `mode: modules`

The seed pod has loopback only; the engine relays its GOPROXY requests to the dependency proxy, nothing else, and only `GET`s of the GOPROXY protocol and the checksum database, and only to the proxy's cache-only path. The policy's `goProxy` must end in `/go` (`http://10.42.0.1:7677/go`, or `…/t/<token>/go`): the seed's `/go/<request>` goes to `<root>/cache-only/go/<request>`, where `<root>` is `goProxy` without its final `/go`. This is Cuttlefish depproxy's cache-only mode (`internal/runner/depproxy/cacheonly.go`):

- `GET <root>/cache-only/healthz` answers 200 with `X-Cuttle-Depproxy-Cache-Only: go`. The engine asks it before each modules batch (the answer is kept 5 minutes); an older proxy answers 401 or 404, and the batch waits (`harvest=depproxy-no-cache-only`).
- `GET <root>/cache-only/go/<module request>` answers from the proxy's store (200) or 404 with that header, and never asks an upstream: a separate path cannot reach one even if a header were dropped on the way. Any other answer to a module request (a 404 without the header, a 401, a 5xx) is a miss and marks the proxy as not serving the mode.
- `GET <root>/cache-only/go/sumdb/sum.golang.org/…` is the checksum database as under `/go/sumdb/` (`supported`, `latest`, tiles), counted apart from the jobs' traffic. A `lookup` is relayed only for a module version the relay served from the store in that seed.

The proxy's store fills from the jobs' own module fetches through `/go/`, so readers must use it from their first run. With `proxyUntrusted` on, an untrusted reader gets `GOPROXY=<goProxy>|direct` (and npm's registry) whether or not the shared module store exists yet: a start that has no module store to read (a fresh cache disk, where only a trusted job writes one) leaves out the store and its `GOMODCACHE`, never the proxy its create decided. Before, the proxy went with the store, so on a fresh cache disk every untrusted reader fetched from proxy.golang.org until a trusted job had made the store, the depproxy held none of it, and modules seeds failed with `proxy: holds none`. A proxy that does not answer at the start is still left out, as for any container.

So a seed never sends a module path anywhere that a job of the rig had not already fetched publicly through the proxy, and a module a job fetched privately (GOPRIVATE set in its script) is not in the store: its packages drop out of the batch and the rest is seeded. The depproxy's `/stats` counts the seeder's requests as `go_cache_only_hits`, `go_cache_only_misses`, `go_cache_only_sumdb_requests` and `go_cache_only_sumdb_upstream`, none of them in the jobs' `upstream_requests`.

### What runs, and when

The engine is the seeder. A seed is a pod it creates itself (in the scheduler's job namespace, never in the Docker API's table): the pinned image by image ID, uid 64000, a read-only root filesystem, no capability, no new privileges, the runtime's default seccomp, `cpu.weight` 1 and a CPU quota, 4 GiB, 4096 processes, loopback only. It runs `go list`, `go test -c -o /dev/null` and `go vet` (never a test, `go generate`, `-toolexec` or a shell), with every package path after `--`. Third-party packages with cgo, SWIG or assembly that includes a file by an absolute path or through `..` are left out, with everything that imports them.

It starts only after 30 s in which the machine's other work keeps fewer than `seedIdleBusyCPUs` busy, CPU pressure (PSI `some` avg10) is under 20 and no container is being created or started; while it runs it is frozen (`cgroup.freeze`) as soon as the others reach `seedFreezeBusyCPUs`, pressure rises or a start begins, and thawed after 10 s of quiet. A seed runs beside the seeder's loop, so the keys, collection and retirement keep up with the policy while it runs; a seed whose toolchain the policy stops pinning, or whose mode is switched off, is stopped within 100 ms, frozen or not (`killed=unpinned|off`), and the policy is read again under the publish lock, so nothing of it is published. Limits per batch: 600 CPU-s, 60 min of unfrozen time, 6 h in all, 1 GiB downloaded, 2 GiB written (what the seed's own staging directory holds, not what the cache disk lost meanwhile), the cache disk's reserve free (`max(5 %, 2 GiB)`, or `minFreeBytes` when that is more: the free space under which the janitor evicts the projects' stores; before 1 Dec, `minFreeBytes` plus 2 GiB), and a batch starts only with that reserve plus 3 GiB free. Before its pod starts, a batch is checked against the budget with an estimate (its own last size, else the key's bytes per package times its packages, within `scopeQuotaBytes`); one that could not be published after every eviction the budget allows, or while the modules generation an eviction would leave is still held by a running view, waits 10 minutes (`sealed seed deferred …`), with no pod and no failure counted. A batch stopped at a limit publishes what it built and is tried again later; one refused by validation, or whose input is refused, is not tried again for 24 h; a transient failure (frozen out, the proxy, the disk, the pod) is retried with backoff from 5 min to 6 h. Std batches go first; modules batches round-robin by the scope that asked, at most `seedsPerScopeHour` a scope and `seedsPerHour` in all.

Which modules batches go when the store is full: least recently used first. A reader's exit stamps every published batch that holds a package of a module version its `go.mod` requires, whichever `go.mod` the batch was made for, so a project's first batch goes on counting as used after a dependency bump made a second, smaller one. A batch records the batches it was seeded over that hold its modules' versions; evicting one evicts those built over it too, so no published batch is left relying on entries that are gone. Of two used as recently, the later one goes first. The batch records live in memory (`.meta/<key>/state.json` is read once and written on change, never at a reader's exit); records of batches that are no longer published go 7 days after they last mattered, at most 512 a key.

Before anything is published the engine checks the seed's upper: nothing but `<64 hex>-a|-d` files in their shards (no whiteout, device, symlink, directory, second link or overlay state), each `-a` well formed and naming its own action, each new `-d` hashing to its name, and no name with other content that a generation the batch was built on holds, or that any toolchain's std generation holds (for a modules batch, any toolchain's current generation). A batch only adds; every view has every toolchain's std above every toolchain's mod, so a modules batch cannot replace or shadow a standard-library entry of its own toolchain or another's. Then a new generation is built from the old by hardlink, the entries are moved in root-owned, 0666 and dated 2100-01-01 (Go then never refreshes or trims them in a view), synced, and `current` is renamed onto it. A generation holds those entries and nothing else: no `trim.txt`, so a trusted writer's view (whose upper has no stamp) follows its own store's `trim.txt` below the generations, and Go trims a writer's store once a day as before. A view holds the generations it mounted until its container exits; old ones go when nothing holds them.

### What to watch

- `docker inspect` of a container: `MicropodCache.tools.gobuild.view`: `lowers` (`sealed:<key>/<series>@<gen>`, then `scope:<scope>`), or `sealedReason` (`off`, `no-generation`, `no-overlay`, `no-view`); after its exit `upperEntries` (what it compiled or copied up itself), `upperBytes`, `whiteouts` and `harvest`.
- The engine log, one line a view at exit: `gobuild view exit container=… scope=… lowers=… trim_stamp=… upper_entries=… upper_bytes=… whiteouts=… harvest=…`; and `sealed harvest …`, `sealed seed published|failed|deferred …`, `sealed gobuild …: published gen-…`, `sealed gobuild: removed …`.
- `GET /micropod/caches`: `sealed` (mode, keys, each series' current generation, files, bytes and held generations, the batches with their reason, the queue, bytes used and held, and the guest kernel's overlay defaults). `micropod cache status` prints it as `SEALED GO:` lines.
- `GET /micropod/metrics`: `cache_sealed_views_total` (by lowers: `sealed+scope`, `sealed`, `scope`, `none`), `cache_sealed_view_upper_entries_total`, `cache_sealed_view_upper_bytes_total`, `cache_sealed_view_whiteouts_total`, `cache_sealed_seed_total` (`kind/outcome/reason`), `cache_sealed_seed_cpu_seconds_total`, `cache_sealed_seed_frozen_seconds_total`, `cache_sealed_harvest_total`, `cache_sealed_readers_unpinned_toolchain` (readers of a Go image no key pins: `golang:1` moved), `cache_sealed_queue_depth`, `cache_sealed_evictions_total`.
- `GET /micropod/caches/sealed/hash`: a content hash of every generation, to compare before and after anything.
- `POST /micropod/caches/sealed/retry`: every failed batch is due again (after the cause is fixed). Like every engine route, refused on a container's socket.

### Changing the toolchain

Pin the new digest beside the old one; its std batches seed at the next idle window, and readers of it get its generations from then on. Running views keep the generations they mounted. Then drop the old one: its `current` links go at the next collection (after a seed, or every 5 minutes), so no new view takes it, and its generations follow once no view holds them. A reader of an image no key pins still mounts every current generation: a different Go version simply misses (Go's action IDs name the compiler), and nothing is seeded for it. Every container whose plan has the Go build cache gets the generations, whether or not its image has a `go` command on its PATH: a GitHub Actions job that installs Go with `setup-go` into a runner image reads them too, and builds from them what its Go shares with a pinned toolchain (measured in [performance.md](performance.md#sealed-go-build-store-and-reader-views-2026-11-29)). Such a reader is never harvested: v1 seeds only for readers of pinned images. A container that runs no Go pays one overlay mount for its view.

## Families: whose containers are whose

A family is the unit the report counts by and cleanup works on.

- A container the host gives a Docker socket owns a family: itself and everything created on that socket. It is counted under the owner's `io.micropod.family` label, or its name. When the owner is removed, the engine stops and removes the rest: containers, then the networks and volumes they made. The owner's removal is answered once those are gone. The image names the family wrote as its own (`imageNames: family`) go after the answer: no other job sees them, and their removal waits for the pulls in flight on the machine. A runner that dies mid-job leaves nothing once its container is removed, and an engine start reaps any family whose owner is gone. A Linux GitHub Actions runner that runs in a container, and a Cuttlefish attempt with a Docker socket, are both this kind.
- A job that runs as a process on the Mac has no owner container. Give what it creates the label `io.micropod.family=<name>`, or send the `X-Micropod-Family: <name>` request header and the engine stamps the label on every container, network and volume the request creates. The docker CLI, compose and buildx send the `HttpHeaders` of the client's `config.json` on every request, so a per-job `DOCKER_CONFIG` attributes everything a job's docker commands make:

  ```
  mkdir -p "$RUNNER_TEMP/docker" && printf '{"HttpHeaders":{"X-Micropod-Family":"%s"}}' "gha-$GITHUB_RUN_ID-$GITHUB_JOB" > "$RUNNER_TEMP/docker/config.json"
  export DOCKER_CONFIG="$RUNNER_TEMP/docker"
  ```

  A client that builds its own HTTP requests (the Testcontainers libraries) does not read that file; Testcontainers reaps its own session through its reaper, which the engine supports. At the end of the job, or when the runner is found dead:

  ```
  curl --unix-socket ~/.micropod/hvf/run/docker.sock -X POST 'http://d/micropod/families/prune?family=<name>'
  ```

  It stops and removes the host-made containers carrying exactly that label (32 at a time), then the label's networks and volumes that nothing uses, then the image names the family wrote as its own (`imageNames: family`), and answers with what it removed (`containers`, `networks`, `volumes`, `images`), any errors, and whether anything remains. `&dry-run=1` only lists. It never takes an unlabelled object, another family's, or a container made on a delegated socket.

The label attributes and cleans up; it grants nothing. The header is read only on the machine's own socket.

### Anonymous volumes

Every image's `VOLUME`s get anonymous volumes, as on Docker (postgres, mysql, redis, docker:dind declare them), so what a job's container writes there is on the machine's disk, not in the container's layer. A family's go with it (both kinds above), as do a container's own on `docker rm -v`, `compose down -v` and a `--rm` container's exit (also when the engine restarted before it could remove that container). A container removed without its volumes (`docker rm`, the API's DELETE without `v=1`) leaves its anonymous volumes, as Docker does, and by default the engine keeps them until `docker volume prune`, as Docker does: whoever removes a container without `-v` finds its data still there.

Nobody runs `docker volume prune` on a rig, so such volumes add up there. The machine's owner can have the engine remove them:

```
micropod machine cache policy --prune-anonymous-volumes on     # after 1h unreferenced
micropod machine cache policy --prune-anonymous-volumes 6h     # or any period from 5m to 365d
micropod machine cache policy --prune-anonymous-volumes off    # keep them, as Docker (the default)
```

machine.json keeps it as `cache.pruneAnonymousVolumesAfterSeconds` (no key: off). Only the CLI and machine.json set it; `SetCachePolicy` and `PUT /v1/caches/policy` refuse the field. A running machine applies a change within 2 s, and the guest reads a value it cannot use (out of range, not a whole number) as off. With it on, the engine looks every 5 minutes and removes an anonymous volume (named as one, 64 hex digits, and labelled `com.docker.volume.anonymous`) once no container, running or not, has referenced it for the whole period; never a named volume. The period is counted from when the engine first found the volume unreferenced while the setting was on: a volume referenced again starts over, and an engine start or turning the setting on starts every count over, so nothing goes sooner than the period after that.

`GET /micropod/volumes/anonymous` and `micropod machine status` (`volumes:`) say whether the removal is on and, while it is, how many are unreferenced now, the oldest, and how many the engine removed; `GET /micropod/metrics` has the same under `anonymous_volumes`, and `docker system df` and `docker volume ls -f dangling=true` show them either way.

### The owner on its own socket

A family socket lists its owner (`docker ps`; a step that finds its own container with `docker ps -aq --no-trunc --filter id=$(hostname)` gets it) and lets the owner inspect, exec into, copy to and from, attach to and wait for itself. It does not stop, kill (with any signal), restart, pause, update, rename or remove it. Each of those is a 409:

```
Error response from daemon: cannot remove container 3f2a9c1e7b44: it is the container this Docker socket belongs to (docker info: io.micropod.owner=3f2a9c1e7b44…); a container's own socket does not stop, kill, restart, pause, update, rename or remove it
```

dockerd has no such rule: a job that holds the host's socket removes its own container with `docker rm -f $(docker ps -aq)`, and the job ends there. The Docker CLI sends one request per container, so `docker rm -f $(docker ps -aq)`, `docker ps -aq | xargs docker rm -f`, `docker stop $(docker ps -q)`, `docker kill $(docker ps -q)` and `docker compose down` still stop or remove everything else the job made, and fail only for the owner: one error line, exit status 1. A step under `set -e` then fails. To tidy up without the error, leave the owner out:

```
owner=$(docker info --format '{{range .Labels}}{{println .}}{{end}}' | sed -n 's/^io\.micropod\.owner=//p')
docker ps -aq --no-trunc | grep -vx "$owner" | xargs -r docker rm -f
```

`docker container prune` and `docker system prune` never took the owner: it is running, and the prune skips it anyway. A Testcontainers reaper made on the socket does not remove it either. `docker update` is refused too: the owner's limits are the ones the host gave it, and what it creates gets at most those. The host's socket stops, changes and removes the owner as before, and the owner's removal still takes its family with it.

`GET /info` on a family socket carries `io.micropod.owner=<the owner's full container ID>`, so a job does not have to read its hostname as an ID prefix (a container started with `--hostname`, or a compose `hostname:`, has none). The machine's own socket carries no such label.

Docker's own prunes (`docker system prune`, `docker container|image|volume|builder prune`) are scoped the same way. On a delegated socket they take only what that family created; on the machine's socket with `X-Micropod-Family`, only that family's host-made containers, networks and volumes. Images and the build cache belong to no family, so those two requests remove nothing from them and report 0; under `imageNames: family` a family's own image names go with the family instead. A plain request on the machine's socket, with no header, prunes only host-made objects, never a delegated socket's, but its image and build-cache prunes are machine-wide, as on any Docker daemon: `docker system prune -af` from a host job that sends no header removes every image no container uses, and every job then pulls again. A host-side Docker proxy for CI jobs should send the header on every request.

## What a job's containers bind and publish

A container made on a family socket binds and publishes as it would on the job's own engine, for the paths and ports that are the job's.

**Binds.** A bind source is a path as the family owner sees it. A path in one of the owner's mounts (a bind or a named volume) binds what the owner has there, below it, read-only where the owner's mount is. A Cuttlefish attempt's workspace is the volume `cf-ws-<run>` at `/workspace`, so `docker run -v "$PWD/sub:/data"`, `--mount type=bind`, compose's relative binds and a container action's `-v /workspace/_work:/github/workspace` bind the job's own files, both ways. The child gets a mount of that volume at the path (`docker inspect` shows `Type: volume`, the volume's name and the path below its root). A missing `-v` source is made in the owner's volume, as Docker makes one; a missing `--mount` source is refused. A path is also accepted by its spelling in the workspace share inside one of the owner's bind sources, as before.

Nothing else is: not `/` or any other path of the owner's own root filesystem, not its tmpfs, not a cache volume (mount the volume itself), not another job's volume by name or by its path on the machine, not the machine's own paths (HTTP 403). A source is cleaned first (`/workspace/../etc` is `/etc`, refused), and the path below the owner's volume resolves beneath that volume at the create and again at every start and `docker cp`, through no link out of it: a symlink in the workspace to `/etc`, or to `../cf-ws-<other run>`, is refused. The owner's own mounts below a bound directory are mounted at the same place in the child, as Docker's recursive bind shows them. A container on a shared family socket (a runner's `container:` job) is held to the family owner's mounts, not its own. `GET /info` on a family socket carries `io.micropod.binds=owner-mounts`, so a client that binds its own files (cf-steps) can keep them in its mounts.

**Published ports.** Under `dockerSocket: any`, the shared-engine rig's policy, a port a family's container publishes is the family owner's: the engine listens at `127.0.0.1:<port>` (and `[::1]` where the owner has it) in the owner's network namespace and relays each connection to the container from the engine's namespace, so the owner reaches it at `localhost:<port>` whatever network the container is on (a GitHub Actions job's `services:` on its own network). The engine already serves a container's embedded DNS the same way. A loopback address is reachable only inside its namespace, so two jobs can each publish 5432, and no other job, no CI pod and nothing on the Mac can connect to it; the port is not published on the Mac. `docker port` shows `127.0.0.1:<port>`. A port already taken in the owner's namespace is refused as Docker refuses an allocated one (HTTP 500 "port is already allocated"). `GET /info` carries `io.micropod.ports=owner-loopback`.

The port is also relayed at the container networks' gateways, where a client in a container dials a sibling's mapped port (Testcontainers and its reaper): the default network's (`10.88.0.1`, the `bridge` gateway Testcontainers reads), the container's own network's, and, as dockerd's port is at every address of its host, the gateways of the networks the job's container is on (its default route, which a client falls back to) and of the networks the family created, one it creates after the port included (testcontainers-go's lookup of a running reaper, in the second process of a test session, creates a `reaper_default` network on the socket and dials its gateway). There it serves the family alone, or a container that shares a network with the target other than the default one, which every container is on. The gateways are the machine's, so a fixed port there is the first family's to take it. A second job that publishes the same fixed port has it on its own loopback, and its create answers with a warning (`docker run` and compose print it) that the gateway's port is another job's; a client of the second job that dials the gateway for it is refused there, never handed the first job's service. A container the machine's own socket made keeps the machine's rule at the gateway (a container on its network, the default one included); when it holds the port there, the warning says so, and the job's client that dials the gateway reaches that container. A port the engine picks (`-p 5432`, `-P`, Testcontainers) is free at the owner's loopback and every gateway, so it is reachable at both.

Under `dockerSocket: trusted`, the default, only a trusted container has a family socket (a devcontainer that runs `docker compose up`), and its containers' ports are the machine's, on the Mac's `127.0.0.1` and at the gateways, as Docker Desktop publishes them; `GET /info` does not carry the ports label.

A DNAT rule in the owner's namespace was the other way to put the port on its loopback. It needs `route_localnet` there, which also opens the owner's loopback services to its network, and the translated packets would cross from the owner's network into the container's, which the rules that keep networks apart drop.

Not held apart yet: the default network is one network. A container that names no network, a job's or a family's, reaches the others' addresses on it, as on a Docker host (the gateway relay no longer adds to that for a family's port). Until families are held apart on it, a service that must stay a job's own goes on a network of the job's (compose makes one per project; a GitHub Actions job's `services:` are on a per-job network).

## kind and docker-in-docker in a job

Both need [`privilegedContainers`](#privilegedcontainers-host--trusted-default-off): `host` for kind driven from the Mac, `trusted` for a job that runs them through its own socket (which also needs `dockerSocket: any`). Check first: the socket's `GET /version` (`curl -s --unix-socket /var/run/docker.sock http://d/version`; the docker CLI drops the field) lists `privileged-containers` in `MicropodCapabilities` exactly when a privileged create would be taken there.

### kind from the Mac

```
micropod machine cache policy --privileged host
export DOCKER_HOST=unix://$HOME/.micropod/docker.sock
kind create cluster
kubectl get nodes                      # kind's kubeconfig names 127.0.0.1:<port> on the Mac
kind load docker-image app:dev         # then imagePullPolicy: Never
kind delete cluster
```

kind's node runs as on Docker: `--privileged`, systemd as PID 1 in a cgroup namespace of its own, `--volume /var` filled from the image, `/lib/modules` bound read-only, its API server published on `127.0.0.1`. kind asks for an IPv6 network first; the engine answers as a dockerd without IPv6, and kind makes its `kind` network IPv4 only. `kind delete cluster` leaves no container and no volume; the `kind` network stays, as on Docker (`docker network rm kind`).

### kind in a job

The job's container is of the trusted tier and holds its own socket:

```
micropod machine cache policy --docker-socket any --privileged trusted
docker run --label io.micropod.cache.trust=trusted -v /var/run/docker.sock:/var/run/docker.sock <job image> ...
```

In the job, with the stock `docker`, `kind` and `kubectl`:

```
kind create cluster --config cluster.yaml   # one node, or a control plane and workers
kubectl wait --for=condition=Ready nodes --all
docker buildx build --load -t app:ci .
kind load docker-image app:ci
kind delete cluster
```

The nodes are the job's children: its socket sees and removes only them, and they go when the job's container is removed. The API server's port is published on the job's own loopback, so the kubeconfig kind writes (`https://127.0.0.1:<port>`) works in the job as it is. No other job reaches the nodes or that port.

### docker-in-docker

GitLab's `services: [docker:dind]` pattern: a privileged `docker:dind` beside the job, on the job's network, with the job's `docker` pointed at it.

```
docker run -d --privileged --name docker --network <the job's network> -e DOCKER_TLS_CERTDIR=/certs docker:28-dind
docker cp docker:/certs/client ./certs            # once it logs "API listen on [::]:2376"
export DOCKER_HOST=tcp://docker:2376 DOCKER_TLS_VERIFY=1 DOCKER_CERT_PATH=$PWD/certs
docker run --rm alpine echo hi                    # the nested daemon pulls, builds and runs
docker run -d -p 8080:80 nginx; wget -qO- http://docker:8080/
```

The nested daemon's `/var/lib/docker` is an anonymous volume on the machine's disk (the image's `VOLUME`), so its storage is overlay2 on a real file system, with cgroup v2. A port it publishes is on the dind container's address, reached from the job by the container's name. Remove the dind container with `docker rm -f -v` (or let the job's removal take it) to drop that volume.

### Measured

`scripts/gates/nested.sh --engine-from-tree` on a throwaway machine of 8 vCPUs and 16 GiB, kind v0.32.0 with `kindest/node:v1.36.1`, docker:28-dind, two runs on 2 Dec on a Mac that was also running its CI rig (load average near 60 during the second); receipts in `~/.micropod/gates/nested/<UTC>/`, with `timings.tsv`:

| workload | first run | second run |
| --- | --- | --- |
| kind from the Mac, 1 node: `kind create cluster` returns / every node Ready | 13.8 s / 30.2 s | 62.0 s / 73.3 s |
| kind in a job, 2 nodes | 28.9 s / 43.0 s | 32.1 s / 57.8 s |
| kind in a job, 1 node, beside a running dind | 22.0 s / 40.6 s | 17.3 s / 35.4 s |
| a node's `/var` filled from its image at its first start (988 files, 370 MiB) | | 0.5 to 2.4 s |
| `kind load docker-image` of a small image, then a pod with `imagePullPolicy: Never` | | 1.3 s from the Mac, 3.7 s in the job |
| docker:28-dind, `docker run` to its TLS API answering | 2.8 s | 6.0 s |
| the job removed: its nodes and dind gone, no network or volume left | 1.3 s | 5.3 s |
| an untrusted job's own `docker run` beside them | 1.8 s | 0.3 s |

Every check passed in the second run (61): the refusals with the policy unset (and kind failing on them), kind from the Mac and in a job (a pod pulled by the node, Service DNS across two nodes, kubectl, kind load), dind (nested run, build and published port), an untrusted job that sees, reaches and may do none of it, and, after each cluster and after the job, no process, mount, populated cgroup, network namespace or kernel setting left over.

Kernel settings no namespace covers, changed while kind ran, and written back when the last privileged container went (the engine's one line, after each cluster in both runs): `fs.file-max` 1642092 to 9223372036854775807 and `fs.nr_open` 1048576 to 1073741816 (the node's systemd), `kernel.panic` -1 to 10, `kernel.panic_on_oops` 0 to 1 and `vm.overcommit_memory` 0 to 1 (its kubelet). While a kind node runs, an oops anywhere on the machine panics it and every job on it goes with the reboot. docker:dind changed none. Every other difference after them was the per-interface `net.ipv4.conf.*` and `net.ipv6.conf.*` settings of the bridges and veths their networks added, which go with the interfaces.

### What does not work

- IPv6 and dual-stack clusters (kind's `networking.ipFamily: ipv6` or `dual`): the engine makes no IPv6 network.
- Anything that loads a kernel module: the kernel has none to load (`CONFIG_MODULES` is off). What kind's nodes (kube-proxy, kindnetd, CoreDNS) and dind (overlay2, its bridge and NAT for a published port) used in the gate is built in.
- `--network host`, `--pid host`, `--cgroupns=host` and the other host namespaces, under every setting.
- kind's `extraMounts` of a path, like any bind, only from the job's own mounts on a job's socket.

## A GitHub Actions runner on the machine

A runner that runs as a container on the machine, with `-v /var/run/docker.sock:/var/run/docker.sock`, drives `container:` jobs and `services:` through its family socket with the stock docker CLI. `scripts/gates/scale/runner-job.sh` runs the runner's command sequence for one job, command for command, and a step that uses the socket (run, build with the default builder and `cache-to`/`cache-from` `type=local` and inline, compose with health checks, `docker wait`, the Testcontainers reaper). Two things the runner's container must be given, as with any Docker daemon a runner container shares:

- its work directory (`_work`), its `externals` directory and its tool cache in mounts of its own (binds from the machine's workspace share, or volumes), at the paths the runner uses. The runner hands the job container binds of those paths, and a child may bind only paths in its family owner's mounts ([above](#what-a-jobs-containers-bind-and-publish)), so one that lives in the runner container's own filesystem (the image's `externals`, a `_work` that is no volume) is refused (HTTP 403).
- `dockerSocket: any` when the runner container is untrusted, and for any `container:` job, because the runner binds the socket into the job container.

A runner that runs as a macOS process uses the machine's own socket (`DOCKER_HOST`); the runner itself supports `container:` jobs only on Linux, so on such a runner only the docker commands of its steps reach the machine. Attribute them with a per-job `DOCKER_CONFIG` as above.

What the engine answers for each Docker CLI, compose and Testcontainers operation, measured against dockerd, and what it refuses on a shared kernel with the reason, is in [docker-api-coverage.md](docker-api-coverage.md); `scripts/gates/docker-api.sh` measures it again on a throwaway machine.

`cache-to`/`cache-from` `type=gha` and `type=registry` are BuildKit's own and reach their service from the machine, not from the job's network. They are not exercised by the gate; see "Builds" below.

## Builds: buildx builders, the classic builder, privileged containers

Unless the machine's owner allows them for a socket ([`privilegedContainers`](#privilegedcontainers-host--trusted-default-off)), no job gets a privileged container, an added capability, a device or a weaker security profile: every job's containers share the machine's kernel. A create that asks for one is refused with HTTP 400 naming the Docker option and its value (`--privileged is not available on a shared engine: ...`, `--cap-add NET_ADMIN is not available on a shared engine ...`, `--security-opt seccomp=unconfined ...`, `--device /dev/kvm ...`, `--gpus ...`), and each refusal ends with how the owner allows it (`micropod machine cache policy --privileged host`, or `trusted` for a trusted job's own socket). `--gpus` stays refused under every setting. `--security-opt no-new-privileges` and `--cap-add` of a capability every container already has (CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETGID, SETUID) are accepted: alone they change nothing, and after `--cap-drop ALL` (compose's `cap_drop: [ALL]` with `cap_add: [CHOWN, SETGID, SETUID]`) the container keeps exactly those, as on Docker. Two privileged containers that CI tooling asks for are served instead, unprivileged, under every setting (guest/runner `docker_standin_linux.go`):

- **A buildx docker-container builder** (`docker/setup-buildx-action` with its defaults, `docker buildx create --driver docker-container`): buildx creates `buildx_buildkit_<node>` from moby/buildkit, privileged, and talks to it by exec (`buildctl debug workers`, then `buildctl dial-stdio`). The engine creates that container offline (`NetworkMode none`), with no mount, no capability and no dependency cache, running its own idle launcher instead of buildkitd, labelled `io.micropod.stand-in=buildkitd`. It answers the builder's `buildctl dial-stdio` with the machine's buildkitd, through the same proxy as the socket's `/grpc`: a build there is the caller's (its own builds only, its family's cache-mount namespace, its image names), as with the default builder. `buildctl debug workers` and `buildkitd --version` answer for the machine's buildkitd; any other exec runs in the container. inspect, start, stop, logs, `docker cp`, `buildx inspect --bootstrap`, `buildx ls`, `buildx stop` and `buildx rm` work as on Docker, and the builder goes with its family. A builder's name is its job's, as with an engine for each job: two jobs at once whose workflow names its builder (setup-buildx-action's `name` with `cleanup: false`, as shorted's build-images does) each get a `buildx_buildkit_<name>0` of their own, and each socket finds only its own by that name: the host's socket finds its own builder by the name, and a job's by its ID, so a buildx on the Mac with the same builder name makes and removes its own. Any other container's name is still the machine's. What the create asked of its own buildkitd does not apply: its flags (setup-buildx-action's `--allow-insecure-entitlement security.insecure --allow-insecure-entitlement network.host`), `network=host`, a config file. The machine's buildkitd grants no insecure entitlement, so `--allow security.insecure` or `--allow network.host` fails in buildkitd, as with a builder started without those flags. An image such a builder exports (`--push`, `--output type=image`) stays in the builder (`store=false`), as a builder container's own buildkitd keeps it; `--load` puts it in Docker's store through `docker load`.
- **tonistiigi/binfmt** (`docker/setup-qemu-action`, or a script that runs it) registers QEMU in the kernel's binfmt_misc, which is the machine's. The engine answers what binfmt prints (`--version`; the status JSON setup-qemu-action reads, whose `supported` is the machine's platforms) and registers nothing: `--install` of a platform the machine runs (`amd64`, `arm64`, `all`) succeeds, `--install riscv64` (any platform the machine cannot run) fails naming it, and `--uninstall` leaves the machine's emulators in place.

A Docker client without buildx, or with `DOCKER_BUILDKIT=0`, and compose's classic build send `POST /build` with the context as a tar. BuildKit builds it as the caller's build through the same proxy (`docker_build_classic_linux.go`): the body reaches buildkitd through the build's session as the Dockerfile frontend's remote context, `X-Registry-Config` answers its registry credentials, the tags are named and loaded as a buildx `--load` of the default builder loads them, and BuildKit's progress comes back as the classic JSON stream, ending with the image ID and `Successfully built`/`Successfully tagged` (`-q`: the ID alone). `--network host`, `--squash`, `--output` and the old session-based classic build (`version=2`) are refused, naming what to use.

`docker load` of an archive that holds only linux/amd64 images (`docker save` of an emulated image, a docker-container builder's `--platform linux/amd64 --load`) is imported for linux/amd64 and made runnable, as an emulated build's load is (`docker_image_load_emulated_linux.go`); before, ctr's linux/arm64 import filtered it out. Under `imageNames: family` the second import goes through the family's rename and the machine-name check as the first does, and what it makes runnable is the family's own record of each name the archive gives.

What BuildKit reaches is the machine's, not the job's network. The engine refuses every connection the machine itself starts into a container network (`docker_host_output_linux.go`), buildkitd's included, so a push, a `type=registry` cache or a `FROM` cannot name a job's own registry container by its container address (`no route to host`); a registry reached as one outside the machine is (a remote one, or the published port of a container made on the machine's own socket, or under `dockerSocket: trusted`, at the VMM's host gateway `10.42.0.1` where `allowHostPorts` lists it). A job's own registry container is not reachable that way under `dockerSocket: any`: a job's child publishes on its job's loopback and at the guest gateways for its family only, never on the Mac, so `docker run -d -p 5000:5000 registry:2` followed by `docker buildx build --push -t <any address>:5000/app` from the job reaches it by no address (the end-to-end proof saw `127.0.0.1:15000` refused, `10.88.0.1:15000` EOF, `10.42.0.1:15000` refused and the container's own address `no route to host`). Push such a build to a registry outside the machine, or `--load` it and use the image from the job's own store. A `localhost:5000` registry with `driver-opts: network=host`, Docker's usual local-registry example, does not work either: BuildKit's localhost is the machine's. `type=gha` reaches the rig's runtime services at `ACTIONS_CACHE_URL` (the v1 protocol, unless `ACTIONS_CACHE_SERVICE_V2` is set); BuildKit requires the runtime token's `ac` claim, which Cuttlefish's runtime services issue from the same branch.

A process on the Mac that creates a docker-container builder on the machine's own socket is attributed only when its requests carry `X-Micropod-Family`. The builder container that buildx v0.38.1 created from the Mac's CLI with a per-job `DOCKER_CONFIG` carried no family label; Cuttlefish's gha-docker proxy sets the header on every request, so a runner behind it is attributed.

### linux/amd64 jobs

A job pinned to `linux/amd64`, which is how the control plane sends GitHub-compatibility Linux jobs, runs through x86-64 emulation when the payload's tool bundle ships `runner/emulators/qemu-x86_64` ([amd64-emulation.md](amd64-emulation.md)). `docker pull --platform linux/amd64` and `docker create --platform linux/amd64` then work for the job image, and its steps' own `docker` commands with no platform still get linux/arm64 images. The engine's `/version` lists `platform-linux-amd64` among `MicropodCapabilities` while emulation is on. A scheduler can gate a job kind that asks for linux/amd64 (Cuttlefish's `docker-in-vm`) on that capability. Expect such a job's CPU-bound steps to take 5 to 15 times as long as on the job's linux/arm64 form. `micropod machine install --amd64 off` turns emulation off at the next boot, and the capability goes with it.

## The Mac's own services

A container's outbound connections leave the machine through micropod-vmm's own sockets on the Mac, so whatever a container connects to, the Mac connects to as a local client, from the Mac's own address on whichever interface the route leaves by. micropod-vmm therefore refuses guest TCP, UDP and ICMP to:

- every address of the Mac's interfaces (en0, bridges such as bridge100, a VPN's utun, aliases on lo0) and their broadcast addresses, as well as loopback, link-local and multicast, as before;
- every network only the Mac reaches: a destination whose route leaves the Mac by an interface other than the one the IPv4 default route leaves by. That is a vmnet bridge with other VMs on it (a Micropod VZ sandbox running another job, OrbStack, Docker Desktop or Apple `container` guests), a VPN tunnel (a tailnet's 100.64.0.0/10, a corporate range), or a second network interface. The vmnet guard does not cover these: its pf rules filter what comes in from VMs, and this is the Mac's own outbound traffic. No firewall on the LAN can sit on a bridge or a tunnel either.

A TCP connect gets a reset (`curl: (7)`) before any SYN leaves the Mac, and a datagram or a ping is dropped before it is sent. What stays reachable is the default route's LAN and, through it, the internet. The one way to the Mac itself is the host gateway `10.42.0.1` (`host.micropod.internal`), which forwards DNS and each port in `allowHostPorts` (and the cache policy's depproxy port) to the Mac's loopback, and refuses every other port.

- **How the route is judged**: by the kernel's own route lookup. Before a TCP connect the VMM connects a UDP socket to the destination (which sends nothing) and reads the source address the kernel chose. A source on an interface other than the LAN's means another network. A UDP or ICMP flow is judged the same way on its own socket before its first datagram. A destination's verdict is kept until the next re-read or routing message: the first connection to a new destination costs about 13 µs more in the VMM, and a later one costs nothing measurable.
- **When the Mac's addresses or routes change** (a laptop moves networks, a VPN comes up, a VM bridge appears, an address is added after boot): the VMM reads them again on every routing-socket address, interface or (non-host) route message, and every 5 s. A source address it does not know yet makes it read them at once. A connection whose source address the kernel chose equal to its destination (which it does for every local address) is refused, so an address added since the last read is refused too.
- **A full-tunnel VPN or an exit node** carries the default route itself. The internet through it stays reachable; its private and shared (CGNAT) destinations, which are the tunnel's peers, are refused, and so is the physical LAN, which is then another interface.
- **DNS names** resolve in the guest and are refused by address: `192.168.0.66.nip.io` is refused like `192.168.0.66`.
- **IPv6** is not forwarded at all: the guest has no IPv6 route out, so the Mac's IPv6 addresses (and every other) are unreachable.
- **Other hosts on the default route's LAN stay reachable**, on purpose: jobs reach LAN registries, caches and package mirrors. This is not the vmnet guard's policy for a Cuttlefish VM on a vmnet bridge, which blocks the private ranges too. A rig that must keep jobs off that LAN needs a firewall on the LAN side; a LAN behind a second interface is refused.
- **The Mac's public address reached back through the LAN router** (NAT hairpin) cannot be told apart from another host: a service the router forwards to the Mac is reachable from a container exactly as from the internet.
- **DNS upstream**: the gateway's port 53 goes to the Mac's resolver (`/etc/resolv.conf`), whatever address that is, a VPN's resolver too.

`micropod machine host-ports allow <port>…` and `deny <port>…` change `allowHostPorts`: a port below 1024 and Micropod's own control ports (45454, 45455) are refused, and every container in the machine, of any trust tier, reaches an allowed port as a local client of whatever listens there. `micropod machine host-reach allow` (machine.json `hostReach: "allow"`) turns the refusal off (micropod-vmm `--host-reach allow`), for a development machine whose containers must reach a service on the Mac by its LAN address; prefer `allowHostPorts`. `micropod machine host-reach refuse` writes the default out. Both settings apply when the supervisor next launches the VMM: each command says whether a restart is pending (`restartPending` in `--json`) and never restarts the machine. No API route writes either one. A payload whose micropod-vmm predates the refusal reaches the Mac whatever `hostReach` says. `machine status` says which on its `host reach:` line, and the supervisor logs it at each start (a warning when the Mac is reachable).

Refusals are counted on the VMM's telemetry socket, `micropod_vmm_egress_refused_total{target="host_address"}` (the Mac's addresses), `{target="host_network"}` (a network only the Mac reaches) and `{target="gateway_port"}` (the gateway on a port it does not forward):

```
curl -s --unix-socket ~/.micropod/hvf/run/vmm-telemetry.sock http://t/metrics | grep egress_refused
grep 'egress: refused' ~/.micropod/hvf/logs/console.log    # at most one line per 10 s, with the count since the last
```

Cuttlefish's GitHub runner pool and a shared-engine Cuttlefish rig both run a canary before running pull-request code here: a listener on a random port on every Mac interface, and a container that tries it at every one of the Mac's addresses. It passes only when every address refuses. It does not probe other VMs on a bridge, because a free address there answers like a refusal or a timeout depending on the Mac's ARP state. A VMM that passes it refuses those networks too: both refusals come with the same `--host-reach refuse`.

Measured on throwaway machines (4 vCPU) on Gamma, 29 Nov 2026:

- With the payload 1adfee9e VMM, a container fetched a page from a listener at en0 192.168.0.66 and bridge100 192.168.139.3 and through `192.168.0.66.nip.io`. It connected to `cf-runner-machine` on :5560, ControlCenter on :5000 and a node server on :3000, delivered UDP to both addresses and got ping replies from them. With a VMM that refuses the Mac's addresses only, all of those were refused. A peer Micropod VZ sandbox on its own vmnet bridge (bridge101) still served the container a page, received its UDP datagram and answered its ping, from the Mac's bridge101 address.
- With this VMM all of that was refused, the bridge having come up after the VMM started (`host_network` 4: TCP, UDP, ICMP, and a free bridge100 address). The gateway's allowed ports, the depproxy (`10.42.0.1:7677/healthz`), port 7678, DNS, HTTPS to the internet by name and by address, and the LAN router (HTTP, TCP 53, ping) worked as before. `hostReach: "allow"` reached the Mac and the peer again.
- Cost: about 10 ns a connection for the address list and 0.2 µs for the source-address check. A guest SYN's whole path in the VMM took 41.7 µs to a new destination (the route probe's connect(2) is about 13 µs), 29.0 µs to a destination whose verdict is kept, and 29.1 µs allowing (medians of 10 batches of 400; the last two ranges overlap).

## Sizing the machine

`micropod machine resources` (RigService `GetMachineResources`, `GET /v1/rig/resources`) shows the machine's vCPUs,
memory, OS disk, cache disk and the engine cache's budget. For each it gives what the machine runs with, what the next
start gets, what is in use and the bounds this Mac allows. `micropod machine resize` (`SetMachineResources`,
`PUT /v1/rig/resources`) changes them. The app's Rig tab and a desktop's Settings have a slider for each under Engine
resources. In the rig-monitor build the app only asks: the API checks the change and writes it.

| resource | what changes | when it applies | bounds |
| --- | --- | --- | --- |
| vCPUs | machine.json `cpus` | at the next restart | 1 to the Mac's cores |
| memory | machine.json `memoryMiB` | at the next restart | 2 GiB to the Mac's memory less a quarter of it (at least 8 GiB) kept for macOS |
| OS disk, cache disk | grown offline before the next boot (`machine disk grow`'s maintenance boot) | at the next restart or start | from its size now (never shrunk) up to what the volume can spare: its free space, less 5% of the volume (at least 16 GiB) kept free and less what the sparse disks may still write; both disks share that room |
| cache budget, max age, free-space floor | machine.json `cache.maxBytes`, `maxAgeDays`, `minFreeBytes` | at once (the guest re-reads its policy) | budget 1 GiB to the disk that holds the stores, age 1 to 365 days, floor up to half that disk; 0 turns each off |

```
$ micropod machine resize --cpus 12 --memory 64g --cache-disk 128g --cache-budget 32g --dry-run
would change: vCPUs 16 → 12 at the next restart
would change: memory 48 GiB → 64 GiB at the next restart
would change: cache disk 96 GiB → 128 GiB at the next restart, grown offline before the boot
would change: cache budget 28 GiB → 32 GiB now
```

The API checks every value before it writes anything; one bad value writes nothing and names each problem. vCPUs and memory
cannot change while the machine runs: micropod-vmm creates its vCPUs at boot, and its balloon device only returns pages
the guest reports free to macOS, so there is no target to resize. The supervisor reads machine.json when it starts. A VMM it
relaunches after a crash keeps the size the supervisor started with. A larger disk is recorded in `<root>/resources.json`
and grown before a start through Micropod launches the supervisor: `machine start|restart`, ControlMachine, the app's
Apply and restart engine… and on-demand starts. A start by launchd at login leaves it waiting. A grow that fails leaves
the disk as it was, is dropped and is reported as the last outcome. A grow that cannot start yet (the payload has no
`e2fsprogs`, an update or install runs) waits for the next start.

`--restart` (`restart: true`) applies what waits now, as `machine restart` does. While containers run it is deferred, the
change stays saved, and `--force` stops them. The app's Apply and restart engine… goes through the restart confirmation,
which names every running container. On a stopped machine, `--restart` grows the disks without booting it.

The change keeps the way back. machine.json before it is kept as `machine.json.previous`, and resources.json keeps the
size that last booted until a boot with the new size answers. If that first boot fails (the VMM exits, or the engine never
answers), the supervisor writes the previous vCPUs and memory back to machine.json and boots with them. It records why,
with the command that asks again:

```
last:     2026-12-02T01:00:00Z FAILED: the first boot with 24 vCPU and 120 GiB failed (micropod-vmm exited with status 2), so the machine went back to 16 vCPU and 48 GiB. To try again: `micropod machine resize --cpus 24 --memory 122880m`
```

`micropod machine resize --revert` drops what waits: vCPUs and memory go back to what runs, and no disk grows. This
fallback needs a supervisor built with it. Until the CLI the LaunchAgent runs is updated, a new size that does not boot
leaves the machine failed: `micropod machine resize --revert` (or `cp machine.json.previous machine.json`) and a start
recover it.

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
| tracked connections (`nf_conntrack_max`) | 65536 on a guest of 4 GiB or less, 262144 above (the perf profile set 327680) | at least 327680: 16384 published connections at once, and each closed one stays 120 s in TIME_WAIT |
| containers per delegated socket | 64 | 256 |
| gateway relay connections | 128 a port, 128 a family, 512 in all | 512 a port, 512 a family, 4096 in all |
| connections to published ports on the Mac's loopback at once | 4096 for every published port together, and a connection whose guest stopped acknowledging held its place for good | 16384 in all, 4096 a port; one whose guest stops answering is reset after 10 s ([below](#published-ports-under-load)) |
| exec records | 4096 on the engine, refused while that many ended less than 5 minutes ago | 16384 on the engine, 4096 a job, 1024 a container, none refused while one has ended ([below](#exec-records)) |
| `docker events` streams open at once | 64 on the engine | 16 a job and 256 for all jobs, and 64 for the machine's own requests outside the jobs' (320 on the engine) ([below](#event-streams-and-build-refs)) |
| builds running or ended in the last minute | 256 a delegated socket; a header family and the machine's own requests unbounded | 256 a job (a delegated socket or a header family) and 8192 for all jobs, and 2048 for the machine's own requests outside the jobs' (10240 on the engine) |
| execs created and not started | bounded only by the exec records | 64 a job created more than 2 s ago, 512 in all (the machine's own requests: 256 and 2048) |

### Published ports under load

A connection to a published port on the Mac's loopback is accepted by micropod-vmm, which carries it into the machine as a TCP flow of its own: each flow holds a place in the VMM's flow table, whose index is also the flow's source port toward the guest. Until 8 Dec 2026 the table held 4096 flows for every published port of every container together, and a flow whose guest had stopped acknowledging what it sent (its connection gone, and nothing answering for it) was retransmitted every 200 ms for good and never gave its place back. One job's tests, opening hundreds of connections a second through one published port, filled it, and from then every new connection to every published port, other jobs' and new containers' included, was accepted and closed at once ("connection reset by peer"), with nothing counted or logged. Removing the job's containers made the guest answer those flows with a reset, which freed them.

Now:

- the table holds 16384 flows, and one host port at most 4096 (what the whole table held before): a busy port is the one refused at its share, and other ports keep theirs;
- a flow that has owed the guest bytes or a FIN for 10 s, and has heard nothing from it for as long, is reset on both sides and freed (`retransmit_giveup`). Its clock starts when it begins to owe, so a pooled connection idle for an hour that then sends a query is judged from the query. The guest's kernel acknowledges what it receives within its delayed-ACK time whatever its application does, and the flow retransmits every 200 ms, so a live guest answers about fifty times in that time. A flow is judged only while the guest is heard: it sent a frame, on any flow, within the last 2 s and since the flow began owing (a guest starved of CPU as a whole is slow, not gone, and its answer to this very flow may be the next thing it sends); never while the machine is paused for a snapshot; and time in which the VMM itself did not run (a debugger, SIGSTOP, App Nap) does not count: every flow's clocks move forward by it, so the silence already observed still counts and repeated freezes cannot put a dead flow off for good;
- a flow held back by a zero window (the guest's application not reading) owes nothing and is kept. The VMM sends no window probes: such a flow that never closes holds its place until the guest's window opens or either side closes, bounded by its port's share;
- a handshake the guest never accepts is given up after 3 s as before (`syn_timeout`), and now also resets the guest at every address its SYN went to; an ACK of nothing the flow sent (a connection the guest still holds on that source port) is answered with a reset, as RFC 9293 says, so the next SYN opens;
- a place is reused least recently freed first, and one whose flow ended without a clean close waits 60 s before its source port is used again, unless no other is free; while it waits it still counts toward its port's share, so a port that ends its connections uncleanly spends its own share, not the places every other port reuses. A port's counts (what it "holds" in the log line, `top_ports`, `micropod_vmm_published_port_flows`) include its quarantined places;
- a refused connection is reset at once (`SO_LINGER` 0), so a client reads a refusal, never an empty answer, and is counted (`no_slot`: the table full; `port_share`: its port at its share). A log line in the machine's log says so at most every 10 s: `[micropod-vmm] published: refused N connection(s), the latest to 127.0.0.1:<port>: the flow table is full (<n> of 16384 flows in use; 127.0.0.1:<p> holds <k>, …)`.

Where to read it: micropod-vmm's telemetry (`~/.micropod/hvf/run/vmm-telemetry.sock`): Prometheus `micropod_vmm_published_flows{state}`, `micropod_vmm_published_flows_max{scope="table"|"port"|"high_water"}`, `micropod_vmm_published_port_flows{port}` (the ports holding the most), `micropod_vmm_published_refused_total{reason="no_slot"|"port_share"|"syn_timeout"|"retransmit_giveup"}`, `micropod_vmm_open_fds{scope="open"|"limit"}`, and the same in `/healthz`; the engine's `GET /micropod/metrics` as `published_flows` (`in_use`, `max`, `port_share`, `high_water`, by state, `top_ports`, `refused` by reason, `refusal_top_port`); and `micropod telemetry health`, which turns degraded for 10 minutes after a refusal with `published ports refused N connection(s) since the machine started, the latest M min ago: the flow table was full (…); top port <p> held <n>` (`/healthz` `published_last_refusal_unix_secs`, Prometheus `micropod_vmm_published_last_refusal_timestamp_seconds`); older refusals stay in the counters only. The engine asks the VMM for these at most once a second, for at most 250 ms, and, once a VMM without them has said so, not again for 10 minutes.

### Exec records

Every `docker exec` leaves a record that `docker exec inspect` (and every client, for the exit code) reads. Until 8 Dec 2026 the engine kept at most 4096, freed only those that had ended more than 5 minutes before, and refused every other create with `exec record limit reached`: a job whose Testcontainers wait strategies polled 8 Postgres containers with one exec after another met it, and then so did every other job on the engine, until records aged out. A record of an exec that was never started, or whose container had exited, was never freed while its container lived.

Now:

- a container's removal frees its records, and its exit ends its execs (one still running reads exit 137, until containerd reports its own);
- an exec never started is freed 5 minutes after its create, an ended one 5 minutes after its end while there is room. Unlike dockerd, which keeps an exec that was never started for as long as its container lives, an exec created and not started goes after 5 minutes, or after 30 s when its table is full. An exec whose container exits while it runs reads exit 137 until its relay records the exit containerd reports, which is a moment later;
- each record counts in three tables: its container's (1024 records), its job's (4096 records and 16 MiB of commands and environment; a job is a delegated socket's owner or an `X-Micropod-Family`, and requests on the machine's socket with neither share one) and the engine's (16384 records, 64 MiB). A create that finds one full first frees that table's oldest ended records, however young, then its execs created more than 30 s ago and never started, down to 7/8 of the limit. It is refused (409) only when what is left is all running or just created, with a message naming the table: `this container has 1024 unfinished execs, …`, `this job's containers hold 4096 of the engine's 5120 exec records, …`, `the engine holds 16384 exec records, …`. One job can fill its own share and no more.
- the engine's own table is freed owner by owner, the owner holding the most records first. An owner holding more than 1/16 of the table (1024) gives any record but a running one, however young. An owner within that gives only execs that ended at least 10 s ago and never-started ones created more than 30 s ago, so a job within its share keeps the exec that has just ended and is about to be inspected; when nothing else can go, the create is refused with the engine's limit (`the engine holds 16384 exec records, as many as it may, and none it may take yet: …`).
- a job holds at most 64 execs created more than 2 s ago and not started, the machine's own requests 256: `docker exec`, `docker compose exec` (which runs the docker CLI's exec) and Testcontainers' `Exec` start an exec one round trip after creating it, one at a time, so only a client that abandons its creates (an error between the create and the start leaves one) gets near the limit. One created less than 2 s ago is on its way to its start (pollers waiting for the engine while containers start can have hundreds so) and counts only toward a backstop of 512 a job (2048 for the machine's own requests). At either limit the owner's never-started execs created more than 30 s ago go first; otherwise the create is refused: `this job has 64 execs created more than 2 s ago and not started, and one job may have 64; …`, or `this job has 512 execs created and not yet started, the most one job may have at once`.

A record of a typical exec is about 570 bytes (16384 of them about 9 MiB); a create's body can make one hold up to about 1.4 MiB, which is what the byte limits bound. `GET /micropod/metrics` reports the table as `exec_records`: `records`, `bytes`, `unstarted`, `running`, `finished`, `owners`, `containers`, the limits, `refused` by the limit met (`container`, `owner`, `owner_bytes`, `owner_unstarted`, `owner_unstarted_young`, `engine`, `engine_bytes`) and `dropped` by why (`evicted_finished`, `evicted_unstarted`, `expired_finished`, `expired_unstarted`, `container_removed`), counted since the engine started.

### Event streams and build refs

`docker events` streams (compose, Testcontainers and other watchers hold one open) are bounded for each owner as exec records are: 16 open at once for a job and 256 for all jobs together. Requests on the machine's socket that name no family have 64 of their own (what the whole engine allowed before) outside the jobs', so jobs that fill theirs never refuse the Mac's own tools; the engine serves 320 at most. A refusal names the limit: `too many active Docker event streams: this job has 16 open, the most one job may have`, or `…: jobs hold 256 open, the most the engine serves them`. `GET /micropod/metrics` reports them as `event_streams`: `open`, `jobs_open`, `owners`, the limits and `refused` by the limit met (`owner`, `jobs`).

The engine remembers whose each build solved through its socket is, while it runs and for a minute after, so that only that job can follow it. Each job, a delegated socket's owner or a header family, may have 256 such builds, and all jobs together 8192; the machine's own requests have 2048 outside the jobs' (10240 on the engine). A build past one is refused (`ResourceExhausted`) with the limit named: `this job has 256 builds running or ended in the last minute, the most one job may have; …`, or `jobs hold 8192 builds …`. Before, only a delegated socket was counted, and the engine had no bound.

### Image pulls, removals and creates

Every job's creates, image inspects, pulls, loads, pushes, tags and image removals share one lock on the engine's image names. It has three kinds of holder:

- A use reads an image: a create (from the lookup of its image until the container is the engine's), an inspect, `docker cp`'s view of an image, a push's or an export's selection of what it sends. Uses take milliseconds.
- A transfer writes names while it fetches and unpacks what they name: a pull, a load. A large image over a slow link holds it for minutes.
- A drop removes names: `docker rmi`, a tag that moves a name, an image prune, and the image names of a family whose owner went. A drop holds the lock alone.

Uses and transfers share the lock. A drop waits for the transfers in flight without stopping anything else: every job's creates, inspects and pulls go on. Only once no transfer runs does it stop new ones and wait for the uses in flight, which are short, and then it runs. When a drop is done, the creates, inspects and pulls that waited for it go before the next drop stops anything, so a burst of drops (one job's parallel `docker rmi` or `docker tag`) holds another job's create up for one of them at most. Before this, a family's names waiting for another job's four-minute pull stopped every create and inspect on the machine for the rest of that pull.

Pulls that overlap without a gap would keep a drop out for ever. A drop that has waited 5 minutes stops new transfers, never uses, until it has run. One that has still not run after 10 minutes gives up. `docker rmi`, `docker tag` and an image prune then answer 503 `images are being pulled on this machine: "rmi …" waited 10m0s for them and gave up; try again`, and a family's image names are tried again later. That is the trade: under pulls that never pause, an image removal can fail and be retried. In exchange, no drop holds every job's new pulls back for more than 5 minutes (from its fifth minute to its tenth).

A wait of 2 s or more is logged in the engine's console log while it lasts, again every 30 s, and once more when the lock is taken:

```
image lock: "create alpine:3.23" (job 0123456789ab) has waited 2s to read the image store, behind drop "rmi postgres:16" (machine) waiting 2.1s for the uses to end; use "archive of container 89abcdef0123" (machine) held 6.3s
```

`GET /micropod/metrics` reports the lock as `image_lock`: `uses` and `transfers` holding it now, the `drop` under way (`waiting_for_transfers`, `draining_uses`, `held`), `transfers_gated`, `waiting`, the `holders` (oldest first, with `kind`, `op`, `owner`, `held_ms` or `waiting_ms`), `waits_total`, `slow_waits_total`, `wait_usec_total` and `max_wait_usec`, and `kinds` (`use`, `transfer`, `drop`) with each kind's counts (`acquired`, `waited`, `slow`, `abandoned`, `gave_up`, `wait_usec_total`, `max_wait_usec`) and its latest slow wait. `last_slow_wait` is the latest use or transfer, a job's create, inspect or pull, that waited 2 s or more, with what held the lock then (`held_by`). `micropod telemetry health` turns degraded while such a wait lasts and for 10 minutes after it ends, and names it. A drop's own wait holds up no one else, so it is counted but does not degrade the health. `micropod telemetry metrics` exports `micropod_runtime_image_lock_holders`, `_waiting`, `_waits_total`, `_slow_waits_total` and `_wait_microseconds_total`.

## A container that thrashes at its memory limit

On 30 Nov 2026 (17:00-19:00 AEDT) a Cuttlefish attempt (gosec for uptime, `golang:1`, an 8 GiB limit, no CPU limit) sat at 7.95 of its 8 GiB on 12 CPUs for two hours, until the agent's 2 h attempt timeout killed it (137, `oom_killed: false`). The kernel never OOM-killed anything that boot (no `Memory cgroup out of memory` line in `logs/console.log`, which records every such kill), and the VMM read 680 GB from the OS disk in the boot's 3.6 h, against 0.1-1.2 GB an hour on the other long boots. From 17:08 it was the only attempt in flight, so the machine's memory PSI the agent's admission read was, in effect, its stall: admission refused work as `critical` ("guest memory pressure (PSI)") from 17:01 for most of the two hours.

That is the cgroup v2 reclaim livelock. At `memory.max` the kernel reclaims the container's file pages before it considers the OOM killer, and calls the OOM killer only when reclaim frees nothing. A container whose anonymous memory fills its limit (the machine has no swap, so that memory stays) and whose file working set (its programs' text, the sources and export data it reads) no longer fits beside it always has a file page to reclaim, and faults it back in a moment later, with readahead. Reclaim always makes progress, so no OOM kill comes, and every task of the container waits on memory most of the time.

### The rule

The engine reads every running container's `memory.pressure` every 2 s (and, while the [stats sampler](#resource-series-per-container-and-machine-stats) runs, its `memory.events`, which the sampler reuses rather than reading the two files again). A container whose stall "full" avg10 (the share of the last ~10 s in which all of its runnable tasks waited on memory) is 50 % or more while it is at its own limit (its `memory.events` `max` count rose since the last sample, or it uses 95 % of `memory.max` or more), for 60 s in a row, is killed:

- the engine writes `micropod: killed: sustained memory pressure at its 8 GiB limit (memory stall full avg10 50 % or more for 60 s; last 90.0 %, 7.95 GiB in use)` to the container's stderr, which `docker logs`, an attached client and the job's log show;
- it kills the container's cgroup (`cgroup.kill`: every process of the container at once, `docker exec` sessions and a nested runtime's included);
- inspect reports `State.OOMKilled: true`, `ExitCode: 137` and the same reason in `State.Error`; the container's events are `oom`, then `die` with exit code 137; its restart policy applies as after any OOM kill. `docker wait` answers 137 with no `Error` (the docker CLI would turn one into exit 125).

What is never judged: a container under its limit whose tasks stall because the machine is short of memory (that is admission's), a container with no limit (`memory.max` is `max`), a paused one, and pressure that eases: a single sample under 50 % or off the limit starts the count again. The count is of observed time (at most 10 s for one gap between samples), so a Mac that slept does not turn two hot samples into a kill.

The kernel's own OOM kill is unchanged: it kills the one largest process, as Docker's does (no `memory.oom.group`). That keeps a service container (Postgres restarts a killed backend) and a job that reports a killed step. It also lets a tool swallow a killed child: gosec over `guest/runner` at a 700 MiB limit had its `compile` children OOM-killed, exited 0 and wrote a report of 2847 lines against 3967 at 6 GiB, with `OOMKilled: true` on the container. A CI agent should fail an attempt whose container reports `OOMKilled`, whatever its exit code.

### Settings

`machine.json` `cache.memoryPressure`, every key optional:

```json
"memoryPressure": {"action": "kill", "fullAvg10": 50, "seconds": 60}
```

| key | values | default |
| --- | --- | --- |
| `action` | `kill`; `report` (log and count, never kill); `off` | `kill` |
| `fullAvg10` | 10 to 100 (percent) | 50 |
| `seconds` | 10 to 3600 | 60 |

The host passes the key to the guest as one it does not know; any `machine cache policy` edit renders it, and a running engine reads it within 2 s and applies it to running containers too:

```
f=~/.micropod/hvf/machine.json
jq '.cache.memoryPressure = {"action": "report"}' "$f" > "$f.new" && mv "$f.new" "$f"
micropod machine cache policy --docker-socket any                       # re-renders run/guest-config/cache-policy.json
jq .memoryPressure ~/.micropod/hvf/run/guest-config/cache-policy.json
curl -s --unix-socket ~/.micropod/hvf/run/docker.sock http://d/micropod/metrics | jq 'with_entries(select(.key | startswith("memory_pressure")))'
```

A value out of range, of the wrong type, or a key it does not know keeps the defaults (logged as `cache policy: …: the memory-pressure rule keeps its defaults`), not the whole cache policy failing closed. An engine without this change ignores the key.

### What to watch

- The engine log (`logs/console.log`): `memory pressure: container=<id> name=<name> at its limit: limit=… used=… full_avg10=…; action=kill after 60 s of this` when a run begins, `… eased: full_avg10=…` when one ends without a verdict, and `… killed: sustained memory pressure …; peak_avg10=…` (or `would be killed …` under `report`).
- `GET /micropod/metrics`: `memory_pressure_kills_total`, `memory_pressure_kill_failures_total`, `memory_pressure_reports_total`, `memory_pressure_runs_total` (hot runs begun), `memory_pressure_eased_total`, the gauges `memory_pressure_watched` and `memory_pressure_hot`, and the policy in force (`memory_pressure_action`, `_full_avg10`, `_seconds`).
- The [resource series](#resource-series-per-container-and-machine-stats): each container's `pressure_guard` (`cool`, `hot` with when its run began and its peak, `would_kill`, `killed` with the reason, `kill_failed`, `off`; [its fields](#the-memory-pressure-rules-state)), its `mem_pressure_full_avg10` (what the rule judges) and `mem_events_max` (a container at its limit) series, and the machine's `pressure_guard` (the policy and the counts above). `micropod machine top` marks a container that is `hot 24 s`, `would kill`, `pressure-killed` or `kill failed`, and `machine top <container>` prints the run and the reason.

### Measured

On a throwaway machine of 8 vCPUs and 8 GiB, a container limited to 512 MiB holding 460 MiB of anonymous memory and reading a 56 MiB mmapped file set at random with 16 threads, beside a neighbour that does a fixed unit of work (write, drop and read 4 MiB, hash it, touch 16 MiB) every 100 ms:

| | master-15dd7e58 | this engine |
| --- | --- | --- |
| the thrashing container | ran on for the whole 3 min: `oom` and `oom_kill` 0, its full avg10 56-64 % (the machine's 57-61 %), 1.75 CPU-s a second, 94 % of it system time, 80 000 major faults a second | its run began 20 s after its start (avg10 50.2), killed 62 s later: exit 137, `OOMKilled: true`, the reason in `State.Error` and in its log |
| the VMM's reads from the OS disk | | 32.2 GB in those 83 s, then none |
| the neighbour, p50 / p95 per 10 s | 3.1 / 3.3 ms before; 3.3-4.0 / 4.1-9.6 ms during (max 52 ms) | 3.3 / 3.9 ms before; 3.3-4.2 / 5.7-14.1 ms during (max 104 ms); 3.1-3.4 / 3.8-4.8 ms after the kill |
| `docker run --rm alpine true` | 0.11-0.25 s | 0.15-0.39 s during, 0.08-0.21 s after |

Inside the guest the neighbour slows but is not starved (equal CPU weights share the CPUs); what took the rig out on 30 Nov was the machine-wide PSI the admission reads and the Mac's load from the VMM's spinning vCPUs and disk reads, both of which the kill ends.

A cold `go build -a -o /dev/null std cmd` (`golang:1.27.2`) at three limits:

| limit | outcome | peak full avg10 | the rule |
| --- | --- | --- | --- |
| 2.5 GiB | built in 29 s, at its limit (7989 `max` events) | 0.7 % | nothing |
| 2 GiB | the kernel OOM-killed 2 compiles; the build failed in 37 s | 40.8 % | nothing |
| 1.5 GiB | 44 s at its limit at 53-93 %, then the kernel OOM-killed a compile; failed in 78 s | 92.8 % | a run began, and eased when the kill freed memory |

A synthetic container that held 300 MiB and took 150 MiB more for 4 s, beside a 64 MiB set of mapped files it read constantly, was OOM-killed by the kernel at its first spike (448 MiB anonymous and 64 MiB of file pages at the kill), with the cgroup's full avg10 at 0: the kernel does kill when every file page it could take is in use, and the rule had nothing to judge.

`{"action": "report", "seconds": 20}`, set in the throwaway's machine.json and rendered with the installed CLI's `machine cache policy --docker-socket any`, was in the guest's metrics 3 s later; the reproducer logged `would be killed …` 22 s into its run and kept running. Removing the key put `kill` and 60 s back.

So a real build that is short of memory does stall near 90 % for tens of seconds before the kernel decides; 60 s is the window that leaves those to the kernel. Lower `seconds` only with that in mind.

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

## Rolling the payload back

`micropod update hvf apply` boots the staged payload, probes it, and makes it both current and known-good. After a successful apply, `micropod update hvf rollback` (return to known-good) is therefore already where it would go: it prints `noop: already on known-good …` and changes nothing. The revert of an applied payload is

```
micropod update hvf rollback --previous --force
```

which stages the payload before the current one again and activates it through the same probe as `apply` (one machine restart, about 3 s on a throwaway machine). Without `--force` it defers with exit 75 while any container runs, as `apply` does. A deferred `rollback --previous` has already staged the previous payload, and it stays staged: `micropod update hvf status` shows it as `Staged:` with `Update pending: yes`, and the next `micropod update hvf apply` boots it (once no container runs, or at once with `--force`), whoever runs that `apply` and for whatever reason. To apply another payload after that, stage it again first. Plain `rollback` is for a payload that is current but not known-good: an apply that failed half way, or one the probe never passed.

What an older engine does with this one's records. The previous rig engine (`master-1adfee9e`) reads every container record leniently, so it starts all of them, and ignores what it does not know:

- `VolumeOptions.Subpath`: a job's child that bound a directory of its job's workspace volume mounts the whole volume.
- `HostConfig.CapAdd`: a `--cap-drop ALL --cap-add CHOWN` container gets no capability at all.
- `StandIn`: a buildx builder stand-in is an ordinary container, which runs the image's real buildkitd, unprivileged; its builds fail with EPERM.
- the container's hostname (back to `mp-<id>`) and `/etc/hosts`; a job's child's published port moves back to the Mac; anonymous-volume records, `output.times`, `CacheGoView`.
- image names per family: the records under `micropod.invalid` stay as names nothing resolves, so a job sees none of its own images (the machine's socket lists them under those names).
- the policy's `imageNames`, `sealedGo` and `goViewTrimStamp` keys; image facts are probed once more per image after each switch (facts version 4 against 5).
- the memory-pressure rule and the policy's `memoryPressure` key: a container that thrashes at its limit runs until something else stops it, as before. A container this engine killed keeps `OOMKilled: true` and exit 137, but its `State.Error` is empty (`PressureKill` is not read).
- the sealed Go store: it never reads `sealed/`, `.views/` or the harvest directory on the cache disk. They stay there, up to `sealedGo.maxBytes` (8 GiB by default, which the scopes' `maxBytes` does not count, though the old engine's free-space checks see it), and the next engine's start-up sweep takes them back as they are.

Rolling forward again does not bring those fields back. Whatever record the old engine started or changed, it wrote again without them, so on the new engine a child the old one started still mounts the whole volume, a container still lacks the capability it asked for, and a builder record still runs buildkitd until `docker buildx rm` and a new `docker buildx create` (or its family's prune). Records the old engine never saved keep everything. A container that has to have them back is removed and created again on the new engine (a Cuttlefish attempt's containers go with the attempt, so new jobs get new ones); find the others with `docker ps -a --filter label=io.micropod.stand-in=buildkitd` for builders, and `docker inspect` of a job's children (`Mounts[].Source` naming the whole volume, `HostConfig.CapAdd` empty) for the rest.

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

## Per-project and per-GitHub-runner volumes

Beyond the primary workspace share (`--workspace`, `$HOME` by default), the shared HVF machine can expose additional macOS host directories (for example external drives under `/Volumes/gamma-systems-1` or `/Volumes/gamma-systems-2`) via Virtio-FS and grant access or automatic mounts per GitHub Actions runner, Cuttlefish project, cache scope, or container label — manageable via CLI (`micropod machine volume …`), Connect/gRPC/REST (`RigService` / `/v1/rig/volumes`), and MCP (`machine_volumes`, `machine_volume_share`, `machine_volume_grant`, `machine_volume_revoke`, `machine_volume_explain`).

See [docs/project-runner-volumes.md](project-runner-volumes.md) for the complete architecture, security model, API/MCP reference, and Cuttlefish runner playbook.

### Architecture & isolation

- **Host shares (`machine.json` `shares[]`)**: Each share is passed to `micropod-vmm` as `--share mp-vol-<name>:<hostPath>` and mounted inside the guest at `guestPath` (defaulting to `hostPath` so `-v /Volumes/…:/data` spellings match host paths) with `nosuid,nodev` (plus `ro` if configured read-only). Non-`required` missing host paths (such as an unplugged external volume) are skipped cleanly at boot instead of blocking startup.
- **Default-deny isolation**: Unlike the primary workspace share, extra shares default to `defaultAccess: "deny"`. Containers on the host Docker socket only gain access to an extra share when a matching grant in `machine.json` `volumes.grants[]` authorizes their identity (`runners`, `projects`, `scopes`, `labels`, `names`, and `trust`).
- **Hot-reloaded grants (`volumes-policy.json`)**: Grants are rendered to `<root>/run/guest-config/volumes-policy.json` and hot-reloaded by the guest engine within ~2 s without restarting the VM. Adding a new Virtio-FS host share requires one `micropod machine restart` so `micropod-vmm` attaches the device; adding, editing, or revoking grants (including named Docker volumes `volume:<name>[/<subpath>]`) takes effect live.
- **Untrusted downgrade & symlink confinement**: Grants default to `untrustedReadOnly: true`, so untrusted containers (such as untrusted PR runners) are automatically downgraded to read-only even when a grant allows writes for trusted jobs. Every bind into an extra share is opened strictly beneath its authorized grant root (`RESOLVE_BENEATH`), blocking symlink escapes to sibling projects, and delegated child containers created through a runner's Docker socket inherit only the runner's authorized subpaths and read-only constraints.

### CLI examples

```sh
# 1. Attach an external host volume (defaultAccess=deny; restart machine once to attach Virtio-FS device)
micropod machine volume share add gamma-1 /Volumes/gamma-systems-1

# 2. Auto-mount a project-specific subpath into one GitHub Actions runner pool
#    (--runner matches io.micropod.runner, github.repository, and cuttle.owner's dorja-labs_sfh-next dir)
micropod machine volume grant sfh-datasets \
  --source share:gamma-1/sfh-next \
  --target /datasets \
  --auto-mount \
  --runner dorja-labs/sfh-next \
  --env SFH_DATASETS_DIR=/datasets

# 3. Auto-mount a persistent guest Docker volume subpath for a specific project (no VM restart needed)
micropod machine volume grant cf-artifacts \
  --source volume:ci-artifacts/cuttlefish \
  --target /artifacts \
  --auto-mount \
  --project cuttlefish

# 4. Inspect live mount status + counters, or preview what a runner will receive
micropod machine volume ls
micropod machine volume explain --runner dorja-labs/sfh-next --trust untrusted
micropod machine volume explain --runner dorja-labs/sfh-next --trust trusted
```

Containers can opt out of auto-mounted volume grants with `--label io.micropod.volumes=off`, and any container that explicitly binds the same target path overrides the auto-mount cleanly.
