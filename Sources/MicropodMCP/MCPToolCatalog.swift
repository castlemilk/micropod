import Foundation

/// Every tool the server offers, with its parameters: the source of both
/// `tools/list` and the argument checks a call passes before it runs.
enum MCPToolCatalog {
    static func tool(named name: String) -> MCPTool? { byName[name] }

    private static let byName = Dictionary(uniqueKeysWithValues: tools.map { ($0.name, $0) })

    private static let containerID = MCPParameter.string("id", "Container id or name.", required: true)

    /// `sandbox_run`'s options, which `sandbox_checkpoint_create` shares.
    private static let sandboxOptions: [MCPParameter] = [
        .string("image", "Image to boot (default alpine)."),
        .string("from", "A checkpoint to boot from instead of an image."),
        .integer("cpus", "Virtual CPUs.", in: 1...64),
        .integer("memory", "Memory in MiB.", in: 64...1_048_576),
        .duration("timeout", "Kill the guest after this long (seconds, or e.g. 10m); it then exits 124."),
        .string("workdir", "Working directory in the guest."),
        .list(
            "mounts",
            "host:/guest mounts (guest writes are discarded; host:/guest:rw needs allow_host_writes)."),
        .boolean("allow_net", "Give the guest network access (offline by default)."),
        .boolean("allow_host_writes", "Let :rw mounts write through to the host."),
        .list("allow_hosts", "Hosts the guest may reach; restricts egress to them."),
        .list(
            "secrets",
            "NAME=HOST_ENV@host: the guest sees a placeholder, the host proxy injects the real value on HTTPS to host."
        ),
        .list("env", "KEY=VAL environment entries."),
        .list("expose_host", "Host loopback ports the guest reaches as host.micropod.internal:PORT."),
        .list("ports", "host:guest ports to publish."),
    ]

    /// `k8s_enable` and `k8s_up`'s cluster settings.
    private static let k8sOptions: [MCPParameter] = [
        .string("image", "k3s image."),
        .string("memory", "Cluster VM memory, e.g. 4G."),
        .number("cpus", "Cluster VM CPUs."),
        .boolean("metallb", "Install MetalLB."),
        .boolean("ingress", "Install the ingress controller."),
        .string("lb_pool", "MetalLB address pool, a.b.c.d-e.f.g.h."),
        .string("name", "Cluster name."),
    ]

    static let tools: [MCPTool] = [
        MCPTool(
            name: "runtime_manage",
            description:
                "Manage Apple's dedicated runtime through Micropod's approved helper. Reports durable progress; disruptive actions require idle workloads and qualified rig coordination.",
            parameters: [
                .choice(
                    "action", ["install", "repair", "start", "stop", "restart", "operation", "cancel", "recover"],
                    "What to do.", required: true, noun: "runtime action")
            ],
            annotations: .destructive()),
        MCPTool(
            name: "status",
            description:
                "The Apple runtime's state (running or stopped) and its CLI and apiserver versions. For the shared "
                + "HVF machine use machine_status; for the whole rig, rig_health.",
            annotations: .readOnly()),
        MCPTool(
            name: "runtime_status",
            description:
                "Apple container dependency state, detected CLI version and setup/recovery action. Read-only; native readiness is unconfirmed without the native API probe.",
            annotations: .readOnly()),
        MCPTool(
            name: "list_containers", description: "List all containers (id, state, image, IP) as tab-separated lines.",
            annotations: .readOnly()),
        MCPTool(
            name: "start", description: "Start a container.", parameters: [containerID],
            annotations: .mutating(idempotent: true)),
        MCPTool(
            name: "stop", description: "Stop a container.", parameters: [containerID],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "restart", description: "Restart a container (stop then start).", parameters: [containerID],
            annotations: .destructive()),
        MCPTool(
            name: "kill", description: "Kill a container.", parameters: [containerID],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "delete", description: "Force-delete a container.", parameters: [containerID],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "run",
            description: "Run a container (detached).",
            parameters: [
                .string("image", "Image reference.", required: true),
                .string("name", "Container name."),
                .string("memory", "Memory limit, e.g. 512M."),
                .string(
                    "command",
                    "Run by /bin/sh -c instead of the image's default command — e.g. `sleep infinity` keeps a sandbox up for exec."
                ),
                .string(
                    "runtime",
                    "apple | docker | sandbox | ci | hvf; ci is this account's persistent Linux CI worker "
                        + "(`micropod ci start`), hvf is the shared Linux machine, started on first run once "
                        + "set up with `micropod setup`."),
            ],
            annotations: .mutating(openWorld: true)),
        MCPTool(
            name: "runtimes",
            description:
                "Execution engines micropod can drive (apple VMs, docker, sandbox micro-VMs, the CI worker, "
                + "the shared hvf machine): availability, enabled, default, capabilities. Needs the Micropod API daemon.",
            annotations: .readOnly()),
        MCPTool(
            name: "runtime_set_default",
            description: "Set the default engine for new containers.",
            parameters: [.string("name", "apple | docker | sandbox | ci | hvf.", required: true)],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "runtime_update",
            description: "Enable/disable an engine or change its endpoint.",
            parameters: [
                .string("name", "Engine name.", required: true),
                .boolean("enabled", "Enable or disable the engine."),
                .string("endpoint", "Docker only: unix:///path or tcp://host:port."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "exec",
            description: "Run a command in a running container.",
            parameters: [containerID, .string("command", "Shell command, run by /bin/sh -c.", required: true)],
            annotations: .destructive(openWorld: true)),
        MCPTool(
            name: "logs",
            description: "The last log lines of a container.",
            parameters: [containerID, .integer("lines", "How many lines (default 100).", in: 1...10_000)],
            annotations: .readOnly()),
        MCPTool(
            name: "stats", description: "Resource usage for all running containers (memory/CPU/net).",
            annotations: .readOnly()),
        MCPTool(
            name: "inspect", description: "Pretty-printed container inspect JSON.", parameters: [containerID],
            annotations: .readOnly()),
        MCPTool(
            name: "list_machines",
            description: "List container machines — persistent VMs (e.g. keep-alive CI): id, state, IP, CPUs, memory.",
            annotations: .readOnly()),
        MCPTool(
            name: "metrics_history",
            description: """
                Resource usage over time, as recorded by the Micropod app (10 s points for 3 h, 1 min for 48 h, \
                15 min for 30 days): per metric the peak, average and latest value plus a sparkline.
                """,
            parameters: [
                .string("id", "Container id or machine name; empty for all containers."),
                .choice(
                    "kind", ["system", "container", "machine"], "What id names (default container when id is set)."),
                .string("range", "e.g. 15m, 1h, 24h, 7d (default 1h)."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "machine_stats",
            description: """
                Resource usage for running machines (CPU % of one core, memory, net, block I/O, pids) from \
                each machine's backing container — never execs in the guest.
                """,
            parameters: [.string("id", "Machine name (default all running).")],
            annotations: .readOnly()),
        MCPTool(
            name: "machine_logs",
            description: "Tail a machine's stdio log.",
            parameters: [
                .string("id", "Machine name.", required: true),
                .integer("lines", "How many lines (default 100).", in: 1...100_000),
                .boolean("boot", "The vminitd/kernel boot log instead."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "sandbox_run",
            description: """
                Run a command in a fresh, disposable micro-VM (rootfs discarded on exit) and return its output \
                and exit code. Offline unless allow_net.
                """,
            parameters: [.string("command", "Shell command, run by /bin/sh -c.", required: true)] + sandboxOptions,
            annotations: .mutating(openWorld: true)),
        MCPTool(
            name: "sandbox_checkpoints", description: "List sandbox checkpoints (saved disks to boot from).",
            annotations: .readOnly()),
        MCPTool(
            name: "sandbox_checkpoint_create",
            description:
                "Run a setup command in a sandbox and keep its disk as a named checkpoint (only if it exits 0).",
            parameters: [
                .string("name", "Checkpoint name.", required: true),
                .string("command", "Setup command, run by /bin/sh -c.", required: true),
            ] + sandboxOptions,
            annotations: .mutating(openWorld: true)),
        MCPTool(
            name: "sandbox_checkpoint_delete",
            description: "Delete a sandbox checkpoint.",
            parameters: [.string("name", "Checkpoint name.", required: true)],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "list_images",
            description:
                "List local images (name, size, id). Images on other enabled engines (docker, the hvf machine) "
                + "follow, tagged [runtime], when the Micropod API daemon runs.",
            annotations: .readOnly()),
        MCPTool(
            name: "list_volumes",
            description:
                "List volumes (name, size, driver). Volumes on other enabled engines follow, tagged [runtime], "
                + "when the Micropod API daemon runs.",
            annotations: .readOnly()),
        MCPTool(
            name: "volume_policy",
            description: "Show the shared volume-mount policy (clone mode, golden volumes, sync/cache modes).",
            annotations: .readOnly()),
        MCPTool(
            name: "volume_policy_set",
            description: "Update the volume-mount policy. Only provided fields change.",
            parameters: [
                .choice("mode", ["labels", "goldens", "all"], "Which volumes are cloned per container."),
                .list("goldens", "Golden volume names."),
                .boolean("jobsOnly", "Clone only for CI job containers."),
                .choice("sync", ["full", "fsync", "nosync", "default"], "Volume sync mode."),
                .choice("cache", ["on", "off", "auto"], "Volume cache mode."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "list_networks", description: "List networks (name, mode, subnet).",
            annotations: .readOnly()),
        MCPTool(
            name: "pull",
            description: "Pull an image.",
            parameters: [
                .string("reference", "Image reference.", required: true),
                .string(
                    "runtime",
                    "apple | docker | ci | hvf; a non-apple runtime pulls through the Micropod API daemon."),
            ],
            annotations: .mutating(idempotent: true, openWorld: true)),
        MCPTool(
            name: "push", description: "Push an image.",
            parameters: [.string("reference", "Image reference.", required: true)],
            annotations: .mutating(openWorld: true)),
        MCPTool(
            name: "df", description: "Disk usage: containers/images/volumes sizes + reclaimable bytes.",
            annotations: .readOnly()),
        MCPTool(
            name: "compose_up",
            description: "Parse + run a docker-compose.yml.",
            parameters: [
                .string("path", "Path to the compose file.", required: true),
                .list("profiles", "Profiles to enable."),
            ],
            annotations: .mutating(idempotent: true, openWorld: true)),
        MCPTool(
            name: "compose_down",
            description: "Tear down a compose stack by its compose name.",
            parameters: [.string("name", "Compose project name.", required: true)],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "compose_ps",
            description: "List containers belonging to a compose stack.",
            parameters: [.string("name", "Compose project name.", required: true)],
            annotations: .readOnly()),
        MCPTool(
            name: "share_mount",
            description: "Expose a host directory as a synchronized file share.",
            parameters: [
                .string("src", "Host directory.", required: true),
                .boolean("readonly", "Read-only share."),
                .boolean("ro", "Alias of readonly."),
                .boolean("shared", "A live shared view instead of a copy."),
            ],
            annotations: .mutating()),
        MCPTool(
            name: "share_unmount", description: "Remove a shared view.",
            parameters: [.string("id", "Share id.", required: true)],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "share_list", description: "List active synchronized file shares.",
            annotations: .readOnly()),
        MCPTool(
            name: "share_sync", description: "Flush a shared view's writes back to its source.",
            parameters: [.string("id", "Share id.", required: true)],
            annotations: .mutating(idempotent: true)),
        MCPTool(
            name: "share_gc", description: "Remove unreferenced chunks from the shared cache.",
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "build_cache_stats",
            description: "Content-addressed build contexts: entries, bytes, shared bytes, cap.",
            parameters: [.string("path", "Cache root (default the standard one).")],
            annotations: .readOnly()),
        MCPTool(
            name: "update_check",
            description:
                "Ask the Micropod app's updater (Sparkle) to check for a newer version now. Needs the app running.",
            annotations: .readOnly(openWorld: true)),
        MCPTool(
            name: "update_status",
            description:
                "The Micropod app's last-known update state (checking, upToDate, updateAvailable, readyToInstall, "
                + "installing, error). Needs the app running. The HVF payload's state is update_hvf_status.",
            annotations: .readOnly()),
        MCPTool(
            name: "update_apply",
            description:
                "Install the update the Micropod app downloaded (the guarded Sparkle path): the app quits, Sparkle "
                + "replaces it and the app relaunches. Needs the app running. It neither restarts launchd-owned "
                + "services nor activates a new HVF payload (update_hvf_apply). A rig whose update policy is "
                + "disruptive takes releases with `micropod update apply --disruptive` (a Cuttlefish rig: "
                + "`cuttle micropod upgrade`), which no tool runs.",
            annotations: .destructive()),
        MCPTool(
            name: "k8s_status",
            description: "Kubernetes engine state: enabled, cluster VM state, node Ready, kubeconfig path.",
            annotations: .readOnly()),
        MCPTool(
            name: "k8s_enable", description: "Enable the lightweight Kubernetes engine (opt-in).",
            parameters: k8sOptions,
            annotations: .mutating(idempotent: true)),
        MCPTool(
            name: "k8s_disable", description: "Disable the Kubernetes engine (a running cluster is left up).",
            annotations: .mutating(idempotent: true)),
        MCPTool(
            name: "k8s_up",
            description: """
                Create or resume the k3s cluster VM and wait for Ready. Streams progress; \
                writes ~/.micropod/k8s/kubeconfig.
                """,
            parameters: k8sOptions,
            annotations: .mutating(idempotent: true, openWorld: true)),
        MCPTool(
            name: "k8s_down", description: "Remove the cluster VM and its state.",
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "k8s_kubeconfig", description: "Return the host kubeconfig contents for the cluster.",
            annotations: .readOnly()),
        MCPTool(
            name: "k8s_load_image",
            description: """
                Push an image into the cluster's containerd via the host puller — bypasses the \
                guest's slow NAT registry path. Give `ref` or `path`.
                """,
            parameters: [
                .string("ref", "Registry ref; uses the local image store first, pulls on miss."),
                .string("path", "Local image-save tarball (no registry at all)."),
            ],
            annotations: .mutating(idempotent: true, openWorld: true)),
        MCPTool(
            name: "k8s_images", description: "List image refs present in the cluster's containerd (k8s.io namespace).",
            annotations: .readOnly()),
        MCPTool(
            name: "cache_status",
            description:
                "Live HVF guest dependency cache inventory: total/L0/L1 usage, per-unit sizes, lock state, budget & eviction counts.",
            annotations: .readOnly()),
        MCPTool(
            name: "cache_explain",
            description: """
                Explain which caches attached or skipped (and why) for a container, or, for id scope/unit (such \
                as myproject/gobuild), why that cache unit is or is not evictable now: in use, live trim and its \
                holders, dirty, protected, its cap and age.
                """,
            parameters: [
                MCPParameter.string("id", "Container id or name, or scope/unit for a cache unit.", required: true)
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "cache_pressure",
            description: """
                The cache disk's pressure: ok, warn (free space under the low-water target, or the stores over the \
                ceiling) or critical (under the floor; the janitor already runs on its own), with what a pass \
                could free now and what is pinned and why (in-use, in-use-recent, recent, dirty, protected); stuck says \
                nothing reclaimable covers what is needed. Cheap: the disk is read now, the stores as last measured.
                """,
            parameters: [.boolean("measure", "Measure every store now (a walk) rather than use the last measurement.")],
            annotations: .readOnly()),
        MCPTool(
            name: "cache_dedupe",
            description: "Sample cross-scope Go build-cache duplication to quantify reclaimable bytes.",
            parameters: [.integer("buckets", "Buckets to sample (default 16).", in: 1...256)],
            annotations: .readOnly()),
        MCPTool(
            name: "cache_prune",
            description: """
                Lock-safe bounded LRU / partial Go-build cache eviction (never touches in-use stores). \
                A dry run that reports what would be freed unless apply is true; an apply that names no \
                scope, tool, max_bytes or older_than_secs evicts every idle unit and also needs all: true.
                """,
            parameters: [
                .boolean("apply", "Evict for real (default false: a dry run)."),
                .boolean("dry_run", "Report only (the default); contradicts apply: true."),
                .boolean("all", "Confirm an apply with no selector: evict every idle unit in every scope."),
                .string("scope", "Only this cache scope."),
                .string("tool", "Only this tool's caches (e.g. go, gobuild, npm)."),
                .size("max_bytes", "Evict least recently used units until the total is at most this size."),
                .duration("older_than_secs", "Evict units idle for longer than this (seconds, or e.g. 14d)."),
                .boolean("partial_go_build", "Evict old Go build-cache files instead of whole units."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "cache_trim",
            description: """
                One pass to a target, as the janitor runs it: the cache disk's free space (target_free_bytes) or \
                the stores' total (max_bytes), units over their cap first, then least recently used, never past \
                the target. Narrow it with scope, tool or unit. A dry run unless apply is true. In-use caches are \
                never evicted, and with live trim off (the default; it is experimental) never trimmed: it goes \
                when its containers release it. Needs an engine that names the cache-trim feature.
                """,
            parameters: [
                .boolean("apply", "Free for real (default false: a dry run)."),
                .size("target_free_bytes", "Free the cache disk up to this much free space."),
                .size("max_bytes", "Bring the stores' total down to this size."),
                .string("scope", "Only this cache scope."),
                .string("tool", "Only this tool's caches (e.g. go, gobuild, npm)."),
                .string("unit", "Only this unit (gobuild, pip.u1000), of scope or of every scope."),
                .boolean("live", "false keeps in-use units whole (a request can never turn live trim on)."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "cache_reclaim",
            description: """
                Give the Mac back the space the caches freed: FITRIM of the cache disk's filesystem (and the OS \
                disk's with system), so the machine's sparse disk images drop the blocks the guest holds free. Safe: \
                only blocks the filesystem reports free are discarded, and no cache is evicted. Runs for at most \
                its budget; a disk it does not finish is resumed by the next reclaim. Only over the owner's API \
                socket. The janitor runs bounded FITRIM automatically by default (pass kernel argument \
                mp.cache_reclaim=off to opt out). Needs an engine that names the cache-reclaim feature.
                """,
            parameters: [
                .boolean("system", "Also the OS disk (what images, containers and their writes freed there)."),
                .duration(
                    "budget_seconds",
                    "How long it may run (seconds, or e.g. 90s); the default and the most is the janitor's pass "
                        + "budget."),
                .size(
                    "min_extent_bytes",
                    "Minimum free extent length to discard (default 1 MiB to avoid APFS extent-lock storms on tiny "
                        + "4 KiB holes; set e.g. 4k for an offline deep trim)."),
            ],
            annotations: .mutating(idempotent: true)),
        MCPTool(
            name: "cache_recommendations",
            description: """
                Zero-walk live acceleration recommendations and version alignment analysis from the HVF guest engine: \
                returns the 0-100 acceleration score, active accelerators (sealed Go stdlib/modules, shared L0, \
                service tmpfs, local digest fast-path, reuse-aware volume tracking, parallel virtio-blk), prioritized \
                actionable recommendations with evidence and CLI commands, and runtime/service version fragmentation \
                across Go, Node.js, Python, Rust, PostgreSQL, Redis, Valkey, Alpine, Debian, and Ubuntu images.
                """,
            parameters: [
                .choice(
                    "category", ["toolchains", "caches", "storage", "runtime"],
                    "Filter recommendations to one category."),
                .choice("impact", ["high", "medium", "low"], "Filter recommendations to one impact level."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "volume_stale",
            description: """
                Reuse-aware unreferenced named volume analysis on the HVF machine: separates abandoned non-cache \
                volumes untouched for at least unused_for (default 72h) from reusable dependency/tool cache volumes \
                (cuttle.kind=cache, io.micropod.cache.*, micropod-ci-scoped-*) so operators and agents can inspect \
                reclaimable bytes without risking hot caches.
                """,
            parameters: [
                .string(
                    "unused_for",
                    "Minimum idle age before a volume counts as stale, e.g. 72h or 168h (default 72h)."),
                .boolean("measure", "Walk volumes missing a cached size hint to report exact bytes (default false)."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "volume_prune_stale",
            description: """
                Safely prune abandoned unreferenced named volumes untouched for at least unused_for (default 72h) \
                while preserving reusable cache volumes by default. Always a dry run reporting candidates and bytes \
                unless apply is true. Real deletion requires the owner's private API socket.
                """,
            parameters: [
                .boolean("apply", "Prune for real (default false: a dry run)."),
                .boolean("dry_run", "Report only (the default); contradicts apply: true."),
                .string(
                    "unused_for",
                    "Minimum idle age before a volume is eligible, e.g. 72h or 168h (default 72h)."),
                .boolean("keep_caches", "Preserve reusable cache volumes (default true)."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "cache_policy",
            description:
                "Show the active HVF machine dependency cache policy (defaultTrust, dockerSocket, imageNames, sharedL0, goProxy, npmRegistry, tools, budget).",
            annotations: .readOnly()),
        MCPTool(
            name: "cache_policy_set",
            description:
                "Update HVF cache policy live. Only the settings given change; a call naming none writes nothing.",
            parameters: [
                .choice("mode", ["auto", "off"], "Attach caches to every container (auto) or none (off)."),
                .boolean(
                    "go_trimpath",
                    "Inject -trimpath into GOFLAGS so cross-project and cross-checkout Go builds share compiled "
                        + "cache entries."),
                .boolean("shared_l0", "Share the gomod, npm and pnpm stores across scopes (fleet L0)."),
                .choice(
                    "default_trust", ["trusted", "untrusted"],
                    "Trust tier of containers naming none: untrusted ones only read the shared caches. Accepted only "
                        + "over the owner's API socket."),
                .boolean(
                    "proxy_untrusted",
                    "Also give untrusted containers go_proxy and npm_registry. Accepted only over the owner's API "
                        + "socket."),
                .choice(
                    "docker_socket", ["trusted", "any"],
                    "Who may bind /var/run/docker.sock: trusted containers only, or any (shared-engine rig). "
                        + "Accepted only over the owner's API socket."),
                .choice(
                    "default_limits", ["job", "none"],
                    "What a container naming no limit gets: job (1 CPU, 1 GiB, 512 processes) or none (no CPU "
                        + "quota, the machine's memory). Accepted only over the owner's API socket."),
                .choice(
                    "image_names", ["shared", "family"],
                    "Whose image names a job's tag, build, load and pull write: shared (the machine's one set, which "
                        + "every job and the Mac's owner run by tag) or family (each job family's own). Accepted only "
                        + "over the owner's API socket."),
                .string(
                    "go_proxy",
                    "GOPROXY for containers, e.g. http://10.42.0.1:7677/go|direct; off or \"\" clears it. Accepted "
                        + "only over the owner's API socket."),
                .string(
                    "npm_registry",
                    "npm registry URL for containers; off or \"\" clears it. Accepted only over the owner's API "
                        + "socket."),
                .string(
                    "default_scope",
                    "Scope for containers naming none; none attaches only to containers naming one. Accepted only "
                        + "over the owner's API socket."),
                .size("max_bytes", "Janitor byte ceiling, e.g. 50g; 0 clears it."),
                .integer("max_age_days", "Janitor idle-age cap in days; 0 clears it.", in: 0...36_500),
                .size("min_free_bytes", "The floor: below this much free the janitor starts on its own; 0 clears it."),
                .size(
                    "ephemeral_service_tmpfs_bytes",
                    "Shared tmpfs pool size for anonymous ephemeral service volumes (PostgreSQL, Redis, MySQL, etc.; "
                        + "256 MiB to 32 GiB, e.g. 12g); 0 disables it."),
                .choice(
                    "sealed_go_mode", ["off", "std", "modules"],
                    "Sealed rig-wide Go build store mode (off, std, or modules). Accepted only over the owner's API "
                        + "socket."),
                .list(
                    "sealed_go_toolchains",
                    "Replace pinned sealed-Go toolchain digest references (repository@sha256:..., at most 4; none "
                        + "clears). Accepted only over the owner's API socket."),
                .list(
                    "sealed_go_add",
                    "Append digest-pinned Go toolchain references to sealedGo.toolchains without removing existing "
                        + "pins. Accepted only over the owner's API socket."),
                .list(
                    "sealed_go_rm",
                    "Remove digest-pinned Go toolchain references from sealedGo.toolchains. Accepted only over the "
                        + "owner's API socket."),
                .list(
                    "sealed_go_configs",
                    "Sealed-Go build configurations (cgo1, cgo0, notrimpath, race; default restores defaults). "
                        + "Accepted only over the owner's API socket."),
                .string("unit_cap", "The most one unit may hold: a share such as 50% of the budget, a size, or off."),
                .integer("low_water_pct", "A pass over the ceiling trims the stores to this share of it.", in: 50...99),
                .size("target_free_bytes", "What a pass started below the floor frees up to; 0 is automatic."),
                .boolean(
                    "live_trim",
                    "Experimental: let in-use Go build caches give up entries unused for the idle age (off by "
                        + "default; only units held by writers bound to the store, never through copy-on-write views, "
                        + "as on a rig with the sealed Go store). Accepted only over the owner's API socket."),
                .duration(
                    "live_trim_idle_seconds",
                    "How long an entry must be unused for a trim (6h to 7d; 24h). Accepted only over the owner's "
                        + "API socket."),
                .duration(
                    "cap_idle_seconds",
                    "How long a unit that cannot be trimmed entry by entry must be unused before its cap evicts it "
                        + "(1h to 30d; 6h)."),
                .duration("interval_seconds", "How often the janitor runs a pass on its own (30s to 24h)."),
                .duration("pass_budget_seconds", "How long one janitor pass may run (5s to 1h)."),
                .list(
                    "protected_scopes",
                    "Scopes (or name* prefixes) no pass evicts or trims; none clears them. Accepted only over the "
                        + "owner's API socket."),
                .list("scope_caps", "Per-scope caps as SCOPE=SIZE (SCOPE=off removes one)."),
                .list("scope_priorities", "Per-scope priorities as SCOPE=N, -100 to 100; lower goes first."),
                .list("tool_caps", "Per-kind unit caps as KIND=SIZE (KIND=off removes one)."),
                .list(
                    "tool_live_trim",
                    "Live trim per kind as KIND=on|off|default (only gobuild can be on). Accepted only over the "
                        + "owner's API socket."),
                .list(
                    "eviction_defaults",
                    "Eviction settings to restore to their defaults, by these argument names (e.g. unit_cap)."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "runtime_mode",
            description:
                "Show or switch Micropod execution mode: 'container' (fast shared HVF microVM) vs 'sandbox' (isolated 1-microVM-per-workload).",
            parameters: [.choice("mode", ["container", "sandbox"], "Switch to this mode (omit to show).")],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "rig_health",
            description:
                "Combined rootless rig health: active mode, HVF machine status, cache disk & policy, staged payload updates, and local depproxy health.",
            annotations: .readOnly()),
        MCPTool(
            name: "update_hvf_status",
            description:
                "Show active vs staged versioned HVF VMM/kernel/initrd/tools payload status and rollback history.",
            annotations: .readOnly()),
        MCPTool(
            name: "update_hvf_rollback",
            description:
                "Return the HVF machine to its last known-good payload (probed after the restart). A successful "
                + "apply makes its payload known-good, so after one this changes nothing: "
                + "`micropod update hvf rollback --previous` reverts an apply. Deferred, as a tool error, while "
                + "containers run or idleness cannot be confirmed, unless force is true.",
            parameters: [
                .boolean("force", "Restart onto known-good even while containers run (interrupts them).")
            ],
            annotations: .destructive()),
        MCPTool(
            name: "sandbox_status",
            description: "Show standalone sandbox VM readiness (cached vminitd/kernel without Apple container CLI).",
            annotations: .readOnly()),
        MCPTool(
            name: "cache_ls",
            description:
                "List the HVF guest's cache units (scope, kind, layer, bytes, files, lock and dirty state), optionally "
                + "only one scope, layer or tool.",
            parameters: [
                .string("scope", "Only this cache scope."),
                .choice("layer", ["L0", "L1"], "Only this layer: L0 (fleet-shareable stores) or L1 (build caches)."),
                .string("tool", "Only this tool's units: a kind (gomod, npm, ...) or go for gomod and gobuild."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "machine_status",
            description:
                "The shared HVF machine as every process sees it: installed assets, supervisor, phase, VMM pid, "
                + "restarts, last exit and whether its last stop was asked for. Never boots it.",
            annotations: .readOnly()),
        MCPTool(
            name: "engine_stats",
            description:
                "The HVF machine engine's resource series (RigService stats calls): per container its identity "
                + "(family, owner, trust, cache scope, limits, state, exit code, OOM), latest sample and, with since, "
                + "a sparkline series of CPU (cores), memory, pressure, IO and disk; families summed; the machine. "
                + "Sampled every 5 s by the engine, kept 1 h at full resolution and 24 h at 1 min; a stopped "
                + "container is kept 30 min. Fields are named as in docs/shared-engine-rig.md \"Resource series\"; "
                + "NaN is a value the engine does not have.",
            parameters: [
                .choice(
                    "view", ["containers", "container", "families", "machine"],
                    "What to read (default containers, or container when id is set)."),
                .string("id", "Container ID, name or unique ID prefix (view container)."),
                .duration(
                    "since", "Series window back from the latest sample, e.g. 10m (containers: none by default)."),
                .duration("step", "Bucket width, e.g. 30s (default the sampler's resolution)."),
                .list("fields", "Series columns, e.g. cpu_cores, mem_working_set_bytes (default all)."),
                .choice("state", ["running", "exited", "all"], "Only running or stopped containers (default all)."),
                .string("family", "Only this family's containers."),
                .choice("labels", ["default", "all", "none"], "Which labels each container carries."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "machine_control",
            description:
                "Start (waits until the guest answers), stop (on request: nothing restarts it on demand) or restart "
                + "the shared HVF machine; returns its status afterwards. Stop and restart are deferred, as a tool "
                + "error, while containers run or idleness cannot be confirmed, unless force is true.",
            parameters: [
                .choice("action", ["start", "stop", "restart"], "What to do.", required: true, noun: "machine action"),
                .boolean("force", "Stop or restart even while containers run (interrupts them)."),
            ],
            annotations: .destructive()),
        MCPTool(
            name: "rig_drain",
            description:
                "Query, request, or release a standalone drain on the shared HVF rig (/v1/rig/drain). Draining is "
                + "opt-in and decoupled from upgrades so callers can drain gracefully when desired or hard-replace "
                + "directly without blocking.",
            parameters: [
                .choice(
                    "action", ["status", "drain", "release"], "Drain action (default status).",
                    noun: "drain action"),
                .string("reason", "drain: human-readable reason recorded on the drain state."),
                .string("operation_id", "drain: optional caller correlation identifier."),
                .integer(
                    "timeout_seconds", "drain: wait up to N seconds for running workloads to finish.", in: 0...86_400),
                .boolean("stop_containers", "drain: stop remaining running containers once timeout_seconds elapses."),
                .integer("ttl_seconds", "drain: optional auto-expiry in seconds.", in: 0...86_400),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "machine_volumes",
            description:
                "List extra macOS host Virtio-FS shares (with live mounted/pending-restart status and counters) "
                + "and per-project / per-GitHub-runner volume grants configured on the shared HVF machine.",
            annotations: .readOnly()),
        MCPTool(
            name: "machine_volume_share",
            description:
                "Add, update, or remove an extra macOS host directory Virtio-FS share on the shared HVF machine "
                + "(default-deny isolation). Adding a new share while the machine runs requires one restart so "
                + "micropod-vmm attaches the device; removing revokes container access immediately.",
            parameters: [
                .choice(
                    "action", ["add", "remove"], "Add/update or remove a host share.", required: true,
                    noun: "share action"),
                .string("name", "Share name ([a-z0-9][a-z0-9_-]{0,31}).", required: true),
                .string("host_path", "add: canonical macOS host directory path (e.g. /Volumes/gamma-systems-1)."),
                .string("guest_path", "add: mount path inside the Linux VM (defaults to host_path)."),
                .boolean("read_only", "add: mount read-only inside the guest (MS_RDONLY)."),
                .choice("default_access", ["deny", "ro", "rw"], "add: access when no grant matches (default deny)."),
                .boolean(
                    "required", "add: fail VM boot if host_path is missing (default false skips unplugged drives)."),
                .boolean("force", "remove: also revoke any volume grants referencing this share."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "machine_volume_grant",
            description:
                "Grant or update per-project or per-GitHub-runner volume access or automatic mounts on the shared "
                + "HVF machine (host share subpath or named Docker volume). Hot-reloads live within ~2 s without "
                + "restarting the VM.",
            parameters: [
                .string("id", "Unique grant identifier ([A-Za-z0-9][A-Za-z0-9_.-]{0,63}).", required: true),
                .string(
                    "source",
                    "share:<name>[/sub], volume:<name>[/sub], or an absolute host path inside a configured share.",
                    required: true),
                .string("target", "Container mount path (required when auto_mount is true)."),
                .boolean("auto_mount", "Automatically mount this volume into matching containers at create."),
                .boolean("read_only", "Force read-only for every matched container."),
                .boolean(
                    "untrusted_read_only",
                    "Downgrade untrusted containers (e.g. untrusted PR runners) to read-only (default true)."),
                .choice("trust", ["any", "trusted"], "Minimum trust tier required (default any)."),
                .list(
                    "runners",
                    "GitHub runner / repository patterns (e.g. owner/repo), case-insensitive; match the labels "
                        + "io.micropod.runner, io.micropod.github.repository, github.repository and Cuttlefish's "
                        + "cuttle.owner (its whole value or its last path segment; '/' also matches '_')."),
                .list(
                    "projects",
                    "Project patterns, case-insensitive; match the label io.micropod.project, or a cache scope that "
                        + "equals the pattern or is cf-<pattern>-*."),
                .list(
                    "scopes",
                    "Glob patterns matched against the container's cache scope (io.micropod.cache.scope, else the "
                        + "cache policy's default scope)."),
                .list("labels", "KEY=PATTERN container label selectors (all must match)."),
                .list("names", "Glob patterns matched against the container name."),
                .list("env", "KEY=VALUE environment variables injected when auto_mount attaches this grant."),
            ],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "machine_volume_revoke",
            description:
                "Revoke a per-project / per-GitHub-runner volume grant on the shared HVF machine. Hot-reloads "
                + "live within ~2 s without restarting the VM.",
            parameters: [.string("id", "Grant identifier to revoke.", required: true)],
            annotations: .destructive(idempotent: true)),
        MCPTool(
            name: "machine_volume_explain",
            description:
                "Preview which per-project / per-GitHub-runner volume grants, resolved sources, effective ro/rw "
                + "modes and injected env vars a container will receive.",
            parameters: [
                .string("runner", "GitHub runner / repository name (e.g. dorja-labs/sfh-next)."),
                .string("project", "Project name."),
                .string("scope", "Cache scope (e.g. cf-sfh-next-02d5540b2b74)."),
                .list("labels", "KEY=VALUE container labels (e.g. cuttle.owner=...)."),
                .string("name", "Container name."),
                .choice("trust", ["untrusted", "trusted"], "Trust tier to simulate (default untrusted)."),
            ],
            annotations: .readOnly()),
        MCPTool(
            name: "update_hvf_apply",
            description:
                "Activate the staged HVF payload: restart the machine onto it, probe it, and return to known-good if "
                + "it fails. A no-op with nothing staged; deferred, as a tool error, while containers run or "
                + "idleness cannot be confirmed, unless force is true.",
            parameters: [.boolean("force", "Restart even while containers run (interrupts them).")],
            annotations: .destructive()),
        MCPTool(
            name: "sandbox_exec",
            description:
                "Run a command in a running sandbox (a runtime: sandbox container) and return its exit code and output.",
            parameters: [
                .string("id", "Sandbox container id.", required: true),
                .string("command", "Shell command, run by /bin/sh -c.", required: true),
                .string("workdir", "Working directory in the guest."),
                .list("env", "KEY=VAL environment entries."),
                .duration("timeout", "Kill the process after this long (seconds, or e.g. 10m); it then exits 124."),
            ],
            annotations: .mutating(openWorld: true)),
        MCPTool(
            name: "sandbox_files",
            description:
                "Read, write or list files in a running sandbox, through micropod's guest helper (no shell needed).",
            parameters: [
                .string("id", "Sandbox container id.", required: true),
                .choice("action", ["read", "write", "list"], "What to do.", required: true, noun: "file action"),
                .string("path", "Absolute path in the guest.", required: true),
                .string("content", "write: the text to write."),
                .boolean("append", "write: append instead of replacing."),
            ],
            annotations: .destructive()),
        MCPTool(
            name: "sandbox_checkpoint",
            description:
                "Sandbox checkpoints in one tool: create (run a setup command in a fresh sandbox and keep its disk "
                + "under name if it exits 0), list, or delete.",
            parameters: [
                .choice(
                    "action", ["create", "list", "delete"], "What to do.", required: true, noun: "checkpoint action"),
                .string("name", "Checkpoint name (create, delete)."),
                .string("command", "create: setup command, run by /bin/sh -c."),
            ] + sandboxOptions,
            annotations: .destructive(openWorld: true)),
        MCPTool(
            name: "telemetry_health",
            description:
                "Health verdict (healthy, degraded or unhealthy) with its warnings, engine, workloads and cache "
                + "totals, from the Linux CI worker when one is set up, else the shared HVF machine. A tool error "
                + "when neither answers.",
            annotations: .readOnly()),
        MCPTool(
            name: "telemetry_issues",
            description:
                "Recent request issues (slow or failed guest API calls) and warnings, from the CI worker when one "
                + "is set up, else the shared HVF machine.",
            annotations: .readOnly()),
        MCPTool(
            name: "telemetry_traces",
            description:
                "Traces as OTLP/JSON (resourceSpans from the VMM and the guest), from the CI worker when one is set "
                + "up, else the shared HVF machine.",
            annotations: .readOnly()),
    ]
}
