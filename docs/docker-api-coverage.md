# Docker API coverage of the guest engine

What the Micropod guest engine answers for the Docker CLI, compose and the Testcontainers libraries, measured against what dockerd answers: what works as on dockerd, what it refuses on purpose (each refusal names its reason), and where it works but differs. It covers the machine's own socket (`~/.micropod/hvf/run/docker.sock`, what a macOS runner's steps use) and a family socket (the one a container gets for `-v /var/run/docker.sock`, what a Linux runner's job container and a Cuttlefish attempt use); both answer the same except where a row says so.

## The gate

`scripts/gates/docker-api.sh --engine-from-tree` boots a throwaway machine (6 vCPUs, 12 GiB by default; the rig's policy: default trust untrusted, `dockerSocket: any`, `defaultLimits: none`) and runs:

- `scripts/gates/docker-api/sweep.sh` (POSIX sh, about 270 checks) with the Mac's docker CLI and compose on the machine's socket, and again inside a `docker:28-cli` container on its family socket;
- `scripts/gates/docker-api/tc-go` (testcontainers-go 0.44) on both sockets, and `tc-node` (testcontainers-node 11.7, installed from npm) on a family socket: Ryuk, wait strategies (log, port, exec, health, HTTP), a mapped port dialled, a log consumer, files copied in and out, exec; and, with the raw API, create bodies that name volumes (one of the job's own, the same through a path, and on a family socket another job's) as their anonymous ones, which a failed create and `rm -v` must both leave;
- and records the API errors the engine itself counted (`engine-errors.json`).

Each sweep check is `pass` (dockerd's answer), `refused` (a named refusal this engine gives on purpose), `noted` (recorded only: published ports, binds and registries belong to other work) or `fail`. The gate fails on any `fail`. `sweep.sh OUT_DIR` also runs alone against any `DOCKER_HOST`. The receipt goes to `~/.micropod/gates/docker-api/<UTC time>/` unless `--receipt-dir` names another.

Measured 29 Nov 2026 on a throwaway machine (engine from branch `claude/docker-api-routes`, Docker CLI 29.7.2 with compose 5.7.1 on the Mac, docker:28-cli with compose 2.40.3 in the family container): every sweep check passed or was refused by name on both sockets, and testcontainers-go and testcontainers-node passed every flow. Before these changes the same sweep failed 87 checks on the machine's socket and 84 on a family socket, and every Testcontainers container that copies a file in failed to start.

## Containers

| operation | | notes |
| --- | --- | --- |
| `run`, `create`, `start`, `stop`, `kill` (any signal), `restart`, `rm` (`-f`, `-v`), `wait` | supported | |
| `rename` | supported | Since 29 Nov. Compose renames on every recreate. A name another job's container holds is a 409 that names nothing of that job; a buildx builder's name is its own socket's, as at create. A running container answers to its new name on its networks at once. |
| `pause`, `unpause` | supported | The cgroup freezer, through containerd. `exec` into a paused container is a 409, as on dockerd; a stop or kill thaws it first. |
| `exec` (`-i`, `-t`, `-u`, `-w`, `-e`, `-d`) | supported | `-u` takes names from the image's passwd and group files. |
| `exec --privileged` | refused | A privileged process has every capability of the kernel every job shares. |
| `attach`, `start -a`, `run -a stdout` | supported | |
| attach over WebSocket | refused (501) | Use `POST /containers/{id}/attach`. |
| `cp` in and out, `-a`, `-` (tar streams), into and out of a stopped container | supported | Uploads may be gzip- or bzip2-compressed (Testcontainers sends gzip) and may name entries by absolute path (compose's configs and secrets); xz and zstd are refused by name. |
| `cp` out of `/etc/hosts`, `/etc/hostname`, `/etc/resolv.conf` | supported, differs | Since 30 Nov (before, refused 403). The files the container sees: a running container's are read in its own mount namespace; a stopped one's hostname and hosts are the ones its last start wrote, as dockerd keeps them. Differs: before its first start they are 404 (dockerd reads the image's own file then), and a stopped container's `resolv.conf` is 404 unless its create named `--dns`, `--dns-search` or `--dns-option` (otherwise it was its network's or its pod's, which went with its start). |
| `cp` into `/etc/hosts`, `/etc/hostname`, `/etc/resolv.conf`; `cp` of `/proc`, `/sys`, `/dev` | refused (403) | The runtime supplies them, the three files again at every start. |
| `cp` into or out of a container made with `--rm` before it runs | refused (501) | Its filesystem is the runtime's scratch, made at its start. Copy once it runs, or create it without `--rm`. This is why `docker compose run --rm` of a service with `configs:` or `secrets:` fails. |
| `logs` (`-f`, `--tail`, `--since`, `--until`, `-t`, `--details`) | supported | Since 29 Nov. dockerd's semantics: the tail counts lines over both streams and is taken before the times; since and until are inclusive; a followed request ends at until. Differs: a line's time is when the engine wrote its output chunk, to the millisecond; a log an older engine wrote has the container's creation time for every line. |
| `--log-driver` other than json-file, `--log-opt` | refused | Logs are kept until the container is removed. |
| `inspect` (`-s`, `--type`), `ps` (`-a`, `-q`, `-n`, `-l`, `-s`, `--format`) | supported | `inspect` of a name the engine does not hold, without `--type`, ends as on dockerd, `error: no such object: <name>` (Docker CLI 29.7) and exit 1, on both sockets since 1 Dec: the CLI asks for a container, image, network, volume and plugin of the name, and goes on only past a 404, and the plugin lookup now answers 404 (`plugin "x" not found`; the engine runs no plugins, `GET /plugins` is `[]`). Before, it answered 501 and the CLI stopped with "operation is unavailable on the Micropod native engine". |
| `ps --filter` label, name, id, status, ancestor, network, exited, health, volume, before, since, publish, expose, is-task | supported | exited to is-task since 29 Nov. `is-task=true` matches nothing (no swarm). |
| `top` | supported | Without arguments, as `ps -ef`, from the container's cgroup. With ps arguments, the machine's `ps`, its rows held to the container's processes. |
| `stats` (`--no-stream`, `--format`) | supported | |
| `diff` | supported | From the container's writable layer. Differs: `/.dockerenv` is left out (dockerd keeps it in its init layer). A running `--rm` container's layer is the runtime's scratch: refused (501). |
| `export` | supported | The root filesystem as `docker cp` reads it (a stopped container's kept layer included), entries relative to it; no volumes or binds, no `/proc`, `/sys` or `/dev` contents. |
| `update` (`--memory`, `--cpus`, `--cpu-quota/-period`, `--cpu-shares`, `--cpuset-cpus`, `--pids-limit`, `--restart`) | supported | A running container's cgroup takes them at once. A child of a family socket gets at most its owner's limits. `--memory-swap` and `--memory-reservation` are accepted with no effect (the guest has no swap). Others (block IO weights) are refused by name. |
| `commit` | refused (501) | Not available: build the image with `docker build`. |
| `port` | supported | Where the port is reachable is the published-ports work. |

## Create options

| option | | notes |
| --- | --- | --- |
| `--name`, `-e`, `--env-file`, `-w`, `--entrypoint`, `--user` (ids and names), `--label`, `-t`, `-i`, `--read-only`, `--memory`, `--cpus`, `--pids-limit`, `--cpuset-cpus`, `--cpu-shares`, `--ulimit`, `--tmpfs`, `--mount type=tmpfs` (size, mode), `--cap-drop ALL`, `--health-*`, `--pull`, `--platform linux/amd64` (emulated) | supported | `-e NAME` with NAME unset in the client sets nothing, as dockerd. Fields that are no Docker option are ignored, as dockerd ignores them (testcontainers-node sends `name` in the body). So are the fields the engine keeps in a container's record (`MicropodAnonymousVolumes`, `MicropodAliases`): only the engine sets them. |
| `--hostname`, `--domainname` | supported | Since 29 Nov. The default hostname is the first 12 digits of the ID, as dockerd's. It is in `/etc/hostname`, the UTS namespace and `/etc/hosts`. |
| `--add-host` (`host-gateway` too), `--link` | supported | Written into the container's own `/etc/hosts` at each start. `host-gateway` is the container network's gateway, where the engine relays published ports, never the Mac. A link to a stopped container is a 409, as on dockerd. |
| `--dns`, `--dns-search`, `--dns-option` | supported, differs | Search and options as given. On the default network the servers are the container's resolvers; on a user-defined network the engine's resolver stays (dockerd's embedded DNS stays at 127.0.0.11 too), and the engine resolves other names through the machine's resolvers, not the servers named. |
| `--restart` no, always, unless-stopped, on-failure[:N] | supported, differs | Since 29 Nov. dockerd's backoff (100 ms doubling to a minute, reset after 10 s of running); `RestartCount` in inspect; a stop, kill, removal or family cleanup is never followed by a restart. Differs: an engine start (a machine start) does not start the containers whose policy is always, and a kill with a signal other than SIGKILL does not count as a stop. |
| `--stop-signal`, `--stop-timeout` (compose `stop_signal`, `stop_grace_period`) | supported | A stop sends the container's signal, waits its timeout, then kills. |
| `--init` | supported | The engine's own binary at `/sbin/docker-init` (as dockerd binds tini there) is PID 1: it forwards signals, reaps orphans and exits as the command does. |
| `--shm-size` | supported | `/dev/shm` of that size, charged to the container; 64 MiB by default, as dockerd's. |
| `--group-add` | supported, differs | By GID only; a group name is refused by name (the engine does not read the image's group file for it). |
| `--oom-score-adj` | supported for 0 to 1000 | A negative score is refused: it would make the kernel kill another job's processes first. |
| `-v NAME:/path`, `--mount type=volume`, `--volumes-from` | supported | `--volumes-from` since 29 Nov, among the containers the socket sees; a source's mount of a volume's directory (a job's child's bind of a workspace path) stays that directory. Differs: a new volume starts empty; the engine does not copy the image's files at the mount path into it. |
| `-v /path` (anonymous), `VOLUME` lists in `Config.Volumes`, a volume mount with no source | supported, differs | Since 29 Nov (before, `-v /path` was silently dropped). Named with 64 hex digits and labelled `com.docker.volume.anonymous`, removed by `rm -v`, `compose down -v` and an AutoRemove exit. Each is new and its socket's own; a removal takes only those its container's create made (and a failed create only those it made itself), never another job's volume or a path outside the volume store. Differs: they start empty, and an image's own `VOLUME` paths get no volume (writes stay in the container's layer). |
| `-v /host/path`, `--mount type=bind` | other work | A child of a family socket binds only inside its owner's binds (403); mapping them is the bind-mapping work. |
| `-p`, `-P` | other work | Reachability from the Mac and from the job's localhost is the published-ports work. |
| `--network NAME`, `--network none`, `--network-alias`, `--ip` (compose `ipv4_address`) | supported | `--ip` since 29 Nov: an address in use is a 409, one outside the network a 400; on the default network it is refused as on dockerd. |
| `--network host` | refused | The machine's network namespace, and every port on it, is shared by every job. |
| `--network container:NAME`, `--ipc`, `--uts`, `--userns`, `--cgroupns` host or another container's | refused | Each would join a namespace another job or the machine owns. |
| `--privileged`, `--cap-add`, `--device`, `--device-cgroup-rule`, `--security-opt`, `--cgroup-parent`, `--oom-kill-disable`, real-time CPU options, `--gpus` | refused | Each by name, with the reason: they act on the kernel or devices every job shares. Accepted: `--cap-add` of a capability every container has (CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETGID, SETUID; kept after `--cap-drop ALL`) and `--security-opt no-new-privileges`. A buildx docker-container builder and tonistiigi/binfmt, which ask for `--privileged`, are served unprivileged ([shared-engine-rig.md](shared-engine-rig.md#builds-buildx-builders-the-classic-builder-privileged-containers)). |
| `--sysctl` | refused except `net.ipv4.tcp_limit_output_bytes` | |
| `--runtime`, `--isolation`, `--storage-opt`, `--volume-driver`, `--mac-address`, kernel memory | refused | Not available on this engine, by name. |
| capabilities | differs | A container gets CHOWN, DAC_OVERRIDE, FOWNER, FSETID, SETGID and SETUID (dockerd adds KILL, MKNOD, NET_RAW, NET_BIND_SERVICE, SETPCAP, SETFCAP, SYS_CHROOT, AUDIT_WRITE). Ports below 1024 bind and `ping` works without them. |

## Networks, volumes, images, system

| operation | | notes |
| --- | --- | --- |
| `network create` (`--label`, `--subnet`, `--gateway`, `--internal`, `--attachable`), `inspect`, `ls --filter`, `rm`, `prune --filter label` | supported | `rm` of a network in use is a 409. |
| `network connect` (`--alias`, `--ip`), `disconnect` | supported between user-defined networks | A container on the default bridge cannot join another network on this engine: refused (501) by name. Create it on a network of your own and connect that one. |
| `volume create` (`--label`), `inspect`, `ls --filter`, `rm`, `prune` (`-a`, `--filter label`) | supported | As dockerd 23 and later, `prune` without `-a` keeps named volumes. `rm` works on a full OS disk (since 1 Dec: before, a removal on a disk filled before any other removal of the boot answered 500 `mkdir …/volume-trash: no space left on device`, and the space never came back). |
| `volume create --opt` | refused | Volumes are local directories. |
| `pull`, `tag`, `save`, `load`, `history`, `image inspect`, `image ls --filter` (dangling, reference, before, since, label), `image prune`, `build` (BuildKit, and the classic `POST /build`) | supported | `image ls --filter reference=` lists only the matching names (since 29 Nov). |
| image names in inspect and ls | differs | `RepoTags` are full names (`docker.io/library/alpine:3.20`), where dockerd gives familiar ones (`alpine:3.20`). |
| `image rm -f ID` of an image that has names | refused (409) | Other jobs' tags may name it: remove it by name. |
| `push` | not proven | Registries are other work. The sweep's push of a pulled image retagged for a local registry fails with "the local tag or required image content was not found", as a push of a multi-platform image pulled for one platform does with dockerd's containerd image store; a push of a built image was not measured. |
| `system df` (`-v`), `info`, `version`, `events` (`--since`, `--until`, `--filter`), `system prune` (`--filter label`) | supported | `info` lists `SecurityOptions` (seccomp, no-new-privileges, cgroupns) and, since 30 Nov, `SystemTime`: the guest's clock, the one event times are stamped with. `events --since` takes seconds (`1796038700.123456789`, as the Docker CLI sends it) or an RFC 3339 time. A `system prune --filter label=` keeps the build cache (no record has a label; dockerd accepts the filter and ignores it). Prunes are family-scoped ([shared-engine-rig.md](shared-engine-rig.md)). |

## Compose and Testcontainers

| flow | | notes |
| --- | --- | --- |
| `compose config`, `pull --ignore-buildable`, `build`, `up -d --wait`, `ps` (`--format json`, `--status`), `logs` (`--tail`, `-t`, `--since`, `--no-log-prefix`), `exec -T`, `cp`, `top`, `wait`, `restart`, `stop`, `start`, `up --force-recreate`, `--profile`, `down -v --remove-orphans` | supported | |
| healthchecks, `depends_on` (`service_healthy`, `service_completed_successfully`), `env_file`, `configs` (inline content), `secrets` (from the environment), `restart`, `init`, `shm_size`, `hostname`, `extra_hosts`, `stop_grace_period`, `stop_signal`, `tmpfs`, anonymous volumes, `ulimits`, `group_add` | supported | |
| `up` in the foreground: attached logs, `exited with code N`, `--abort-on-container-exit`, `--exit-code-from`, Ctrl-C | supported | Since 30 Nov. Compose 5 reads the daemon's clock from `info.SystemTime` and subscribes to the project's container events from it (`since`, `type=container`, `label=com.docker.compose.project=…`), counting each container out by its `die` event's `exitCode`; before, `/info` had no `SystemTime` and every foreground `up` failed with "the daemon reports no system time" (`up -d` did not read it). |
| `secrets` and `configs` from a file | other work | Compose binds the file: the bind-mapping work. |
| `compose run --rm` of a service with `configs` or `secrets` | refused (501) | The `cp` before start of an AutoRemove container, above. `compose run` without `--rm`, or a service without them, works. |
| testcontainers-go 0.44 and testcontainers-node 11.7 | supported | Ryuk, wait strategies (log, port, exec, health, HTTP), mapped ports, log consumers, files copied in and out, exec, on the machine's socket and on a family socket. |
