#!/usr/bin/env python3
"""Regenerate the GitHub Pages API documentation under landing/api/.

Sources of truth:
  - proto/micropod/v1/*.proto + vendored SandboxContext → OpenAPI via
    buf + protoc-gen-connect-openapi, and a self-contained proto
    reference via the pseudomuto-doc remote plugin (buf.gen.docs.yaml).
  - Sources/MicropodAPI/APIHandlers.swift → REST route table (the route
    cases are declarative; parsed here so docs can't drift).
  - .build/debug/MicropodMCP → tools/list over stdio JSON-RPC. If the
    binary is absent the committed mcp-tools.json is left in place, so
    docs can be regenerated on machines without the Swift toolchain.

Usage: scripts/gen-api-docs.py   (run from the repo root)
"""

import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
OUT = ROOT / "landing" / "api"
HANDLERS = ROOT / "Sources" / "MicropodAPI" / "APIHandlers.swift"
MCP_BIN = ROOT / ".build" / "debug" / "MicropodMCP"

# Human descriptions for each REST route. Keyed by (method, path).
REST_DESCRIPTIONS = {
    ("GET", "/v1/health"): "Liveness probe.",
    ("GET", "/v1/usage"): "Disk usage report (containers, images, volumes).",
    ("GET", "/v1/ci/health"): "CI worker engine and workload health report.",
    ("GET", "/v1/ci/metrics"): "CI worker Prometheus or OTLP (?format=otlp) metrics.",
    ("GET", "/v1/ci/traces"): "Recent CI worker traces as OTLP JSON.",
    ("GET", "/v1/ci/tracing"): "Current live CI tracing status.",
    ("POST", "/v1/ci/tracing/enable"): "Enable live CI worker tracing.",
    ("POST", "/v1/ci/tracing/disable"): "Disable live CI worker tracing.",
    ("GET", "/v1/caches"): "Inspect 15-ecosystem persistent cache usage, health, and stats (?stats=0 to skip).",
    ("GET", "/v1/caches/dedupe"): "Content deduplication bucket summary (?buckets=16).",
    ("POST", "/v1/caches/prune"): "Prune persistent caches down to a target size budget.",
    ("GET", "/v1/caches/policy"): "Read the active shared cache retention and trust policy (imageNames as machine.json says, imageNamesApplied as the running guest applies it).",
    ("PUT", "/v1/caches/policy"): "Update the shared cache retention and trust policy (fields that change trust or dependency sources on the owner API socket only).",
    ("GET", "/v1/caches/explain/{arg}"): "Explain exact cache mounts and trust mode injected into a container.",
    ("POST", "/v1/caches/trim"): "One pass to a target (targetFreeBytes: free bytes on the cache disk; maxBytes: bytes the stores use), narrowed by scope, tool or unit; never past the target; a dry run unless dryRun is false.",
    ("POST", "/v1/caches/reclaim"): "Give the Mac back the space the caches freed: FITRIM of the cache disk ({system: true} also the OS disk) within budgetSeconds (default and most: the janitor's pass budget); only blocks the filesystem reports free are discarded.",
    ("GET", "/v1/caches/pressure"): "The cache disk's pressure (ok, warn, critical), what a pass could free now and what is pinned and why (?measure=1 measures the stores now).",
    ("GET", "/v1/caches/explain"): "Why one cache unit is or is not evictable now (?scope=S&unit=U): in use, live trim and its holders, dirty, protected, cap and age.",
    ("GET", "/v1/caches/recommendations"): "Zero-walk live acceleration score, active accelerators, prioritized tuning recommendations, and toolchain/service version fragmentation analysis (?category=...&impact=...).",
    ("GET", "/v1/rig/mode"): "Inspect current rig default mode (container or sandbox) and available modes.",
    ("PUT", "/v1/rig/mode"): "Switch rig default mode ({mode: container|sandbox}).",
    ("GET", "/v1/rig/hvf/update"): "Inspect active, staged, and previous HVF runtime payload generations.",
    ("POST", "/v1/rig/hvf/update/rollback"): "Roll back HVF payload to the previous verified generation ({force: true} to restart immediately).",
    ("POST", "/v1/rig/hvf/link-socket"): "Link /var/run/docker.sock to the shared HVF Docker socket ({force: true}).",
    ("GET", "/v1/rig/capacity"): "Live HVF guest CPU, memory, and container capacity (0.2 ms RPC).",
    ("GET", "/v1/rig/stats/{arg}"): "HVF machine resource series (/v1/rig/stats/containers, /containers/{id}, /families, /machine).",
    ("GET", "/v1/rig/health"): "Aggregated rig readiness, engine health, and dependency status.",
    ("GET", "/v1/rig/resources"): "Inspect HVF machine sizing (vCPUs, memory, OS/cache disks, cache budget) and host bounds.",
    ("PUT", "/v1/rig/resources"): "Resize the HVF machine within host bounds (dry_run, revert_pending, restart).",
    ("GET", "/v1/rig/volumes"): "List extra HVF host Virtio-FS shares (with live mount status and counters) and per-project / per-runner volume grants.",
    ("PUT", "/v1/rig/volumes/shares"): "Add or update an extra macOS host directory Virtio-FS share (owner API socket only).",
    ("DELETE", "/v1/rig/volumes/shares/{arg}"): "Remove an extra host Virtio-FS share (?force=true to revoke dependent grants; owner API socket only).",
    ("PUT", "/v1/rig/volumes/grants"): "Grant or update a per-project / per-GitHub-runner volume mount (hot-reloads live; owner API socket only).",
    ("DELETE", "/v1/rig/volumes/grants/{arg}"): "Revoke a per-project / per-GitHub-runner volume grant live (owner API socket only).",
    ("POST", "/v1/rig/volumes/explain"): "Preview matching volume grants, resolved sources, effective ro/rw modes, and injected env for a container.",
    ("GET", "/v1/rig/drain"): "Query whether this rig is currently draining and how many active workloads remain.",
    ("POST", "/v1/rig/drain"): "Mark this rig as draining (opt-in API; optionally waits for workloads or stops remaining containers).",
    ("DELETE", "/v1/rig/drain"): "Release the rig drain flag so schedulers may resume admitting work.",
    ("GET", "/v1/rig/profile"): "The rig profile (image names, required host ports, host reach, Docker socket policy): per setting desired, configured, applied, changed and restart needed.",
    ("POST", "/v1/rig/profile"): "Apply a rig profile idempotently (host ports add-only; restart_if_needed, if_idle by the machine's drain status; owner API socket only).",
    ("GET", "/v1/system"): "Runtime status, versions, backend.",
    ("GET", "/v1/system/runtime"): "Current managed runtime lifecycle operation status.",
    ("POST", "/v1/system/runtime/{arg}"): "Run a managed runtime operation (install, repair, start, stop, restart, cancel, recover).",
    ("GET", "/v1/system/dependency"): "Inspect installed runtime dependency health and provenance.",
    ("POST", "/v1/system/update"): "Check for runtime updates via the app control socket.",
    ("POST", "/v1/system/update/apply"): "Apply a pending runtime update.",
    ("GET", "/v1/system/update"): "Check for available runtime updates.",
    ("GET", "/v1/containers"): "List all containers.",
    ("POST", "/v1/containers"): "Run a container (create + start).",
    ("POST", "/v1/containers/create"): "Create a container without starting it.",
    ("POST", "/v1/containers/{id}/start"): "Start a stopped container.",
    ("POST", "/v1/containers/{id}/stop"): "Stop a running container.",
    ("POST", "/v1/containers/{id}/restart"): "Restart a container.",
    ("POST", "/v1/containers/{id}/kill"): "Force-kill a container.",
    ("DELETE", "/v1/containers/{id}"): "Delete a container (?force=true).",
    ("GET", "/v1/containers/{id}"): "Inspect a container.",
    ("GET", "/v1/containers/{id}/logs"): "Stream logs as SSE (?tail=N&boot=true).",
    ("GET", "/v1/containers/{id}/vsock/{port}"): "Raw duplex stream to a guest vsock port (native backend).",
    ("GET", "/v1/images"): "List local images.",
    ("POST", "/v1/images/pull"): "Pull an image; streams progress as SSE.",
    ("DELETE", "/v1/images/{ref}"): "Delete an image.",
    ("GET", "/v1/volumes"): "List volumes.",
    ("GET", "/v1/volumes/stale"): "Reuse-aware unreferenced named volume analysis separating abandoned stale volumes from reusable caches (?unused_for=72h&measure=1).",
    ("POST", "/v1/volumes/prune"): "Safely prune abandoned unreferenced non-cache named volumes while preserving reusable caches by default (dry run unless apply is true).",
    ("POST", "/v1/volumes"): "Create a named volume.",
    ("DELETE", "/v1/volumes/{name}"): "Delete a volume.",
    ("GET", "/v1/config/volumes"): "Read the shared volume-mount policy.",
    ("PUT", "/v1/config/volumes"): "Replace the volume-mount policy (partial bodies merge onto defaults).",
    ("GET", "/v1/networks"): "List networks.",
    ("POST", "/v1/networks"): "Create a network.",
    ("DELETE", "/v1/networks/{name}"): "Delete a network.",
    ("GET", "/v1/stats"): "Resource usage snapshot for running containers.",
    ("GET", "/v1/runtimes"): "Execution engines (apple, docker, sandbox): availability, enabled, default, capabilities.",
    ("PUT", "/v1/runtimes/default"): "Set the default engine for new containers ({name}).",
    ("PATCH", "/v1/runtimes/{name}"): "Enable/disable an engine or change its endpoint ({enabled, endpoint}).",
    ("POST", "/v1/compose/up"): "docker-compose up from a compose file.",
    ("POST", "/v1/compose/down"): "docker-compose down.",
    ("GET", "/v1/machines"): "List container machines (persistent VMs).",
    ("GET", "/v1/machines/stats"): "Guest resource usage for every running machine.",
    ("GET", "/v1/machines/{id}/stats"): "Guest resource usage for one running machine.",
    ("GET", "/v1/machines/{id}/logs"): "Machine stdio/boot log (?tail=N&boot=true; &follow=true streams SSE).",
    ("GET", "/v1/k8s"): "Kubernetes engine + cluster status (opt-in feature).",
    ("GET", "/v1/k8s/config"): "Read the persisted k8s engine config.",
    ("POST", "/v1/k8s/config"): "Persist k8s engine config; {enabled:true} turns the feature on.",
    ("POST", "/v1/k8s/up"): "Create or resume the k3s cluster VM; returns progress lines + status.",
    ("POST", "/v1/k8s/down"): "Remove the cluster VM and its state.",
    ("GET", "/v1/k8s/kubeconfig"): "Host kubeconfig for the cluster (path + contents).",
    ("GET", "/v1/k8s/images"): "Image refs in the cluster's containerd (k8s.io namespace).",
    ("POST", "/v1/k8s/images"): "Push an image into the cluster via the host puller — {ref} (local store first, pulls on miss) or {archive: base64 tar}.",
    ("POST", "/v1/exec"): "Run a command in a container; returns exit code + output.",
}

# First path parameter per resource (segments[2] in the handler).
PARAM_NAMES = {
    "containers": "id", "images": "ref", "volumes": "name",
    "networks": "name", "config": "section", "runtimes": "name",
}
# Deeper params, keyed by (resource, segment index).
PARAM_OVERRIDES = {("containers", 4): "port"}

# Non-case routes handled before the switch in handleInner.
EXTRA_ROUTES = [
    {"method": "GET", "path": "/health",
     "description": "Liveness probe."},
    {"method": "GET", "path": "/metrics",
     "description": "Prometheus metrics (text format)."},
]

CASE_RE = re.compile(r'case \("(\w+)", \.(\w+)\)')
EXACT_SEGMENTS_RE = re.compile(r'segments == \[([^\]]+)\]')
LITERAL_RE = re.compile(r'segments\[(\d+)\] == "([^"]+)"')
SET_RE = re.compile(r'\[([^\]]+)\]\.contains\(segments\[(\d+)\]\)')
COUNT_RE = re.compile(r'segments\.count (?:==|>=) (\d+)')


def extract_rest_routes():
    """Parse the declarative route cases out of APIHandlers.swift.

    Case clauses may wrap (`case (...) \n where ...:`), so lines are
    joined until the clause terminates with a colon.
    """
    routes = []
    lines = HANDLERS.read_text().splitlines()
    i = 0
    while i < len(lines):
        line = lines[i]
        m = CASE_RE.search(line)
        if not m:
            i += 1
            continue
        clause = line
        while not clause.rstrip().endswith(":") and i + 1 < len(lines):
            i += 1
            clause += " " + lines[i].strip()
        i += 1

        resource, method = m.group(1), m.group(2).upper()
        cond = clause[m.end():]
        exact_matches = EXACT_SEGMENTS_RE.findall(cond)
        if exact_matches:
            paths = []
            for raw_list in exact_matches:
                segs = [s.strip().strip('"') for s in raw_list.split(",") if s.strip()]
                if segs and segs[0] == "v1":
                    paths.append(segs[1:])
        else:
            count_m = COUNT_RE.search(cond)
            depth = int(count_m.group(1)) if count_m else 1
            literals = {int(idx): v for idx, v in LITERAL_RE.findall(cond)}
            sets = {int(idx): [s.strip().strip('"') for s in vals.split(",")]
                    for vals, idx in SET_RE.findall(cond)}

            # segments[0] = "v1", segments[1] = resource, tails start at 2.
            # A `["a","b"].contains(segments[i])` set fans out into one row
            # per literal.
            paths = [[resource]]
            for idx in range(2, depth):
                if idx in literals:
                    tail = [literals[idx]]
                elif idx in sets:
                    tail = sets[idx]
                else:
                    name = PARAM_OVERRIDES.get((resource, idx)) \
                        or (PARAM_NAMES.get(resource, "id") if idx == 2 else "arg")
                    tail = ["{" + name + "}"]
                paths = [p + [t] for p in paths for t in tail]
        for p in paths:
            path = "/v1/" + "/".join(p)
            desc = REST_DESCRIPTIONS.get((method, path))
            if desc is None:
                print(f"warning: no description for {method} {path}",
                      file=sys.stderr)
            routes.append({"method": method, "path": path,
                           "description": desc or ""})
    return EXTRA_ROUTES + routes


def dump_mcp_tools(version):
    """Spawn the MCP binary and capture tools/list as a versioned catalog."""
    if not MCP_BIN.exists():
        print("note: MicropodMCP binary not built; keeping committed mcp-tools.json")
        return False
    rpc = [
        {"jsonrpc": "2.0", "id": 1, "method": "initialize",
         "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                    "clientInfo": {"name": "gen-api-docs", "version": "1"}}},
        {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
    ]
    proc = subprocess.run(
        [str(MCP_BIN)], input="\n".join(json.dumps(m) for m in rpc),
        capture_output=True, text=True, timeout=15)
    protocol_version = "2025-03-26"
    server_version = version
    tools = None
    for line in proc.stdout.splitlines():
        try:
            msg = json.loads(line)
        except json.JSONDecodeError:
            continue
        if msg.get("id") == 1 and "result" in msg:
            protocol_version = msg["result"].get("protocolVersion", protocol_version)
            sv = msg["result"].get("serverInfo", {}).get("version")
            if sv and sv != "dev":
                server_version = sv
        if msg.get("id") == 2 and "result" in msg:
            tools = msg["result"]["tools"]
    if tools is None:
        print("error: tools/list returned no result", file=sys.stderr)
        return False
    tools.sort(key=lambda t: t["name"])
    read_only = sum(1 for t in tools if t.get("annotations", {}).get("readOnlyHint") is True)
    destructive = sum(1 for t in tools if t.get("annotations", {}).get("destructiveHint") is True)
    payload = {
        "schemaVersion": "1.0",
        "micropodVersion": server_version or version or "0.0.0",
        "protocolVersion": protocol_version,
        "toolCount": len(tools),
        "readOnlyToolCount": read_only,
        "destructiveToolCount": destructive,
        "tools": tools,
    }
    # sort_keys: the server's JSON object key order varies run to run.
    (OUT / "mcp-tools.json").write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n")
    print(f"mcp-tools.json: {len(tools)} tools ({read_only} read-only, {destructive} destructive)")
    return True


def build_combined_rest_openapi(routes, version):
    """Build landing/api/openapi.json (OpenAPI 3.1.0) covering all REST routes
    plus references to the 12 Connect/gRPC service specs."""
    paths = {}
    for route in routes:
        path = route["path"]
        method = route["method"].lower()
        desc = route["description"] or f"{route['method']} {path}"
        params = [
            {
                "name": name,
                "in": "path",
                "required": True,
                "schema": {"type": "string"},
            }
            for name in re.findall(r"\{([^}]+)\}", path)
        ]
        parts = [p for p in path.strip("/").split("/") if p and not p.startswith("{")]
        tag = parts[1] if len(parts) >= 2 and parts[0] == "v1" else (parts[0] if parts else "system")
        op = {
            "summary": desc,
            "tags": [tag],
            "responses": {
                "200": {
                    "description": "Success",
                    "content": {
                        "application/json": {"schema": {"type": "object"}},
                    },
                }
            },
        }
        if params:
            op["parameters"] = params
        if method in ("post", "put", "patch"):
            op["requestBody"] = {
                "required": False,
                "content": {
                    "application/json": {"schema": {"type": "object"}},
                },
            }
        paths.setdefault(path, {})[method] = op

    connect_specs = sorted(
        f"./micropod/v1/{spec.name}"
        for spec in OUT.glob("micropod/v1/*.openapi.json")
    )
    doc = {
        "openapi": "3.1.0",
        "info": {
            "title": "Micropod Local REST API",
            "version": version or "0.0.0",
            "description": (
                "Local HTTP/JSON REST endpoints exposed by micropod-api over "
                "~/.micropod/api.sock and http://127.0.0.1:45454. Connect/gRPC "
                "protobuf services are published alongside under ./micropod/v1/*.openapi.json."
            ),
            "contact": {
                "name": "Micropod",
                "url": "https://github.com/castlemilk/micropod",
            },
            "license": {
                "name": "MIT",
                "url": "https://github.com/castlemilk/micropod/blob/master/LICENSE",
            },
        },
        "servers": [
            {"url": "http://127.0.0.1:45454", "description": "Local Micropod daemon (TCP loopback)"},
        ],
        "externalDocs": {
            "description": "Interactive API explorer",
            "url": "https://castlemilk.github.io/micropod/api/",
        },
        "x-connect-openapi-specs": connect_specs,
        "paths": paths,
    }
    (OUT / "openapi.json").write_text(json.dumps(doc, indent=2) + "\n")
    print(f"openapi.json: {len(paths)} paths ({len(routes)} operations)")


def git_version():
    """Latest tag minus the leading v — the spec's info.version."""
    tag = subprocess.run(
        ["git", "describe", "--tags", "--abbrev=0", "--match", "v*"],
        cwd=ROOT, capture_output=True, text=True).stdout.strip()
    return tag.lstrip("v") or None


def enrich_openapi(version):
    """Fill in document metadata the proto annotations don't carry.

    The plugin emits a bare `info` (package title + service comment); we add
    title/version/contact/license, the local-daemon server URL, and a link back
    to the explorer — same effect as gnostic's (document) option without a
    gnostic dependency leaking into the generated SDKs.
    """
    for spec in OUT.glob("micropod/v1/*.openapi.json"):
        doc = json.loads(spec.read_text())
        info = doc.setdefault("info", {})
        # Service-bearing specs are titled by the service tag on their paths;
        # message-only files stay "… types" reference docs.
        tags = {
            tag
            for path in doc.get("paths", {}).values()
            for op in path.values()
            if isinstance(op, dict)
            for tag in op.get("tags", [])
        }
        service = sorted(tags)[0] if tags else None
        info["title"] = (f"Micropod API · {service.split('.')[-1]}"
                         if service else
                         f"micropod.v1 — {spec.stem.removesuffix('.openapi')} types")
        if version:
            info["version"] = version
        info["contact"] = {"name": "Micropod",
                           "url": "https://github.com/castlemilk/micropod"}
        info["license"] = {"name": "MIT",
                           "url": "https://github.com/castlemilk/micropod/blob/master/LICENSE"}
        doc["servers"] = [{"url": "http://localhost:45454",
                           "description": "Local Micropod daemon"}]
        doc["externalDocs"] = {
            "description": "API explorer",
            "url": "https://castlemilk.github.io/micropod/api/"}
        spec.write_text(json.dumps(doc, indent=2) + "\n")


PROTO_STYLE = """<style id="site-look">
      body { box-sizing: border-box; width: auto; max-width: 76rem; margin: 0 auto; padding: 0 24px 6em; background: #f7f7f5; color: #0b0c0e; font-family: "Mona Sans", system-ui, sans-serif; line-height: 1.55; }
      body::before { content: "micropod"; display: block; margin: 0 calc(50% - 50vw) 48px; padding: 18px calc(50vw - 50%); background: #08090a; color: #f2f3f1; font-weight: 560; font-stretch: 112%; font-size: 19px; letter-spacing: -0.03em; }
      html { overflow-x: clip; }
      h1, h2, h3 { border: 0; font-weight: 560; font-stretch: 112%; letter-spacing: -0.03em; line-height: 1.12; overflow-wrap: anywhere; }
      h1 { font-size: 3rem; } h2 { margin: 2.4em 0 0.8em; padding-top: 0.8em; border-top: 1px solid #b7babb; font-size: 1.9rem; } h3 { font-size: 1.3rem; }
      a { color: inherit; text-decoration: underline; text-underline-offset: 0.16em; }
      code, pre, td:first-child, td:nth-child(2) { font-family: "JetBrains Mono", ui-monospace, monospace; }
      table { display: block; overflow-x: auto; font-size: 0.875rem; }
      thead { background: none; } tbody tr:nth-child(even) { background: none; }
      td { padding: 10px 16px 10px 0; border: 0; border-bottom: 1px solid #dadbd8; vertical-align: top; } td p { text-indent: 0; }
      .badge { background: #0b0c0e; color: #f7f7f5; border-radius: 0; }
      :focus-visible { outline: 2px solid #1263d2; outline-offset: 2px; }
    </style>
  </head>"""
PROTO_FONTS = ("https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@400;500"
               "&amp;family=Mona+Sans:wdth,wght@75..125,300..800&amp;display=swap")


def style_proto_reference() -> None:
    """Give protoc-gen-doc's page the site's type and colours."""
    page = OUT / "proto-reference.html"
    html = page.read_text()
    if 'id="site-look"' in html:
        return
    html = re.sub(r"https://fonts\.googleapis\.com/css\?family=Ubuntu[^\"]*", PROTO_FONTS, html, count=1)
    page.write_text(html.replace("</head>", PROTO_STYLE, 1))


def main():
    OUT.mkdir(parents=True, exist_ok=True)
    version = git_version()

    # 1. Protobuf-derived artifacts (openapi.json + proto-reference.html).
    if "--skip-buf" not in sys.argv:
        buf = subprocess.run(
            ["buf", "generate", "--template", "buf.gen.docs.yaml"],
            cwd=ROOT, capture_output=True, text=True)
        if buf.returncode != 0:
            print(buf.stderr, file=sys.stderr)
            sys.exit("buf generate failed")
        print("openapi + proto-reference regenerated")
        enrich_openapi(version)
        style_proto_reference()

    # 2. REST routes extracted from the handler's route table + combined OpenAPI 3.1 spec.
    routes = extract_rest_routes()
    (OUT / "rest-routes.json").write_text(json.dumps(routes, indent=2) + "\n")
    print(f"rest-routes.json: {len(routes)} routes")
    build_combined_rest_openapi(routes, version)

    # 3. MCP tool manifest from the live binary.
    dump_mcp_tools(version)


if __name__ == "__main__":
    main()
