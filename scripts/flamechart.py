#!/usr/bin/env python3
"""Micropod Flamechart & Differential Profiling Pipeline.

Converts macOS `/usr/bin/sample` call trees (Rust `micropod-vmm`, Swift host
processes) and Go `pprof` profiles (`job` guest runner, `containerd`) into:
  - Brendan Gregg folded stacks (`.folded`)
  - Compact pruned Flamechart JSON trees (for web/MDX interactive components)
  - Standalone interactive HTML/SVG flamecharts (with search, zoom, hover tip)
  - Before-vs-after differential flamecharts & top hot-frame delta reports

Zero third-party dependencies (Python 3 stdlib + macOS `sample` / `go tool pprof`).
"""

from __future__ import annotations

import argparse
from collections import Counter, defaultdict
from dataclasses import dataclass, field
import html
import json
from pathlib import Path
import re
import socket
import subprocess
import sys
import tempfile
from typing import Iterable


# ---- macOS `/usr/bin/sample` parser ----

SAMPLE_LINE_RE = re.compile(r"^([ +!:|]+)(\d+)\s+(.+)$")
THREAD_NAME_RE = re.compile(r"Thread_\d+\s*(.*)")
IN_BINARY_RE = re.compile(
    r"\s+\(in\s+([^)]+)\)(?:\s+\+\s+[^\[]+)?(?:\s+\[[^\]]+\])?(?:\s+\S+:\d+)?$"
)
ADDR_TAIL_RE = re.compile(r"\s+\[[^\]]+\](?:\s+\S+:\d+)?$")
OFFSET_TAIL_RE = re.compile(r"\s+\+\s+[0-9a-fA-Fx,.\s]+$")
RUST_HASH_RE = re.compile(r"::h[0-9a-f]{16}$")

IDLE_LEAF_MARKERS = (
    "__psynch_cvwait",
    "kevent",
    "mach_msg2_trap",
    "mach_msg_trap",
    "__semwait_signal",
    "__select",
    "poll",
    "__workq_kernreturn",
    "swtch_pri",
    "hv_vcpu_run",
)


def demangle_rust_symbol(sym: str) -> str:
    """Best-effort lightweight readable demangler for Rust v0 (`_R...`) symbols."""
    if not (sym.startswith("_R") or sym.startswith("__R")):
        return sym
    # Strip crate disambiguators (Cs<base62>_), backrefs (B<base62>_), and
    # path disambiguators (s<base62>_) so digits inside them aren't misread as lengths.
    raw = sym.lstrip("_")
    raw = re.sub(
        r"(?:Cs[0-9A-Za-z]+_|(?<=N[tvc])B[0-9A-Za-z]+_|(?<=E)B[0-9A-Za-z]+_|(?<=R)B[0-9A-Za-z]+_|(?<=M)s[0-9A-Za-z]*_|(?<=_[0-9])s[0-9A-Za-z]*_|s[0-9]+_)",
        " ",
        raw,
    )
    # Extract length-prefixed identifiers from Rust v0 mangling: <len><ident>
    parts: list[str] = []
    i = 0
    n = len(raw)
    while i < n:
        if raw[i].isdigit():
            j = i
            while j < n and raw[j].isdigit():
                j += 1
            length = int(raw[i:j])
            if 1 <= length <= 80 and j + length <= n:
                seg = raw[j : j + length]
                if re.match(r"^[A-Za-z_][A-Za-z0-9_]*$", seg):
                    parts.append(seg)
                    i = j + length
                    continue
            i = j
        else:
            i += 1
    # Drop boilerplate std/core/alloc wrappers so crate::type::fn reads cleanly
    cleaned = [
        p
        for p in parts
        if p
        not in (
            "std",
            "core",
            "alloc",
            "sys",
            "ops",
            "function",
            "FnOnce",
            "Result",
            "String",
            "sync",
            "poison",
            "pal",
            "unix",
            "thread",
            "lifecycle",
            "backtrace",
        )
    ]
    if not cleaned:
        return sym
    for drop_prefix in ("___rust_begin_short_backtrace", "spawn_unchecked", "call_once", "vtable"):
        if drop_prefix in cleaned and len(cleaned) > 2:
            cleaned = [c for c in cleaned if c != drop_prefix]
    return "::".join(cleaned[-4:])


def clean_sample_frame(raw: str, keep_binary: bool = False) -> str:
    s = raw.strip()
    m = THREAD_NAME_RE.match(s)
    if m:
        rest = m.group(1).strip()
        if ":" in rest:
            # e.g. "DispatchQueue_1: com.apple.main-thread (serial)" or "vmm-net-tx-0"
            rest = rest.split(":", 1)[1].strip()
        rest = re.sub(r"\s*\((serial|concurrent)\)$", "", rest).strip()
        return f"thread:{rest or 'unnamed'}"

    binary = ""
    bm = IN_BINARY_RE.search(s)
    if bm:
        binary = bm.group(1).strip()
        s = s[: bm.start()].strip()
    else:
        s = ADDR_TAIL_RE.sub("", s).strip()
        s = OFFSET_TAIL_RE.sub("", s).strip()

    s = RUST_HASH_RE.sub("", s)
    if "  load address " in s:
        s = s.split("  load address ", 1)[0].strip()
    s = demangle_rust_symbol(s)
    if keep_binary and binary and binary not in ("micropod-vmm", "micropod-vmm-prof"):
        return f"{s} ({binary})"
    return s or "<unknown>"


@dataclass
class _SampleNode:
    depth: int
    count: int
    label: str
    children: list["_SampleNode"] = field(default_factory=list)


def parse_macos_sample(
    text: str,
    *,
    drop_idle: bool = False,
    thread_filter: str | None = None,
    keep_binary: bool = False,
) -> dict[str, int]:
    """Parse macOS `/usr/bin/sample` text into folded stack counts."""
    lines = text.splitlines()
    in_graph = False
    roots: list[_SampleNode] = []
    stack: list[_SampleNode] = []

    for line in lines:
        if not in_graph:
            if line.strip() == "Call graph:":
                in_graph = True
            continue
        if not line.strip() or line.startswith("Total number in stack"):
            if roots:
                break
            continue
        m = SAMPLE_LINE_RE.match(line)
        if not m:
            continue
        prefix, count_s, raw_label = m.groups()
        depth = len(prefix)
        count = int(count_s)
        label = clean_sample_frame(raw_label, keep_binary=keep_binary)
        node = _SampleNode(depth=depth, count=count, label=label)
        while stack and stack[-1].depth >= depth:
            stack.pop()
        if stack:
            stack[-1].children.append(node)
        else:
            roots.append(node)
        stack.append(node)

    folded: Counter[str] = Counter()

    def walk(node: _SampleNode, path: list[str]) -> None:
        cur = path + [node.label]
        child_sum = sum(c.count for c in node.children)
        self_count = node.count - child_sum
        if self_count > 0:
            if thread_filter and not any(thread_filter.lower() in f.lower() for f in cur[:2]):
                pass
            elif drop_idle and (
                any(marker in node.label for marker in IDLE_LEAF_MARKERS)
                or "_pthread_join" in cur
            ):
                pass
            else:
                folded[";".join(cur)] += self_count
        for child in node.children:
            walk(child, cur)

    for r in roots:
        walk(r, [])

    return dict(folded)


# ---- Go `pprof` parser via `go tool pprof -raw` ----


def parse_go_pprof_raw(raw_text: str, value_index: int = -1) -> dict[str, int]:
    """Parse `go tool pprof -raw` output into folded stack counts."""
    locations: dict[str, list[str]] = {}
    samples: list[tuple[list[str], list[int]]] = []
    section = ""

    for line in raw_text.splitlines():
        s = line.strip()
        if not s:
            continue
        if s.startswith("Samples:"):
            section = "samples"
            continue
        if s.startswith("Locations"):
            section = "locations"
            continue
        if s.startswith("Mappings"):
            section = "mappings"
            continue
        if section == "samples":
            # Format: "<v0> <v1> ...: <loc1> <loc2> ..."
            if ":" not in s or s.startswith("samples/count") or s.startswith("cpu/") or s.startswith("alloc_") or s.startswith("inuse_"):
                continue
            lhs, rhs = s.split(":", 1)
            try:
                vals = [int(x) for x in lhs.split()]
            except ValueError:
                continue
            loc_ids = rhs.split()
            if vals and loc_ids:
                samples.append((loc_ids, vals))
        elif section == "locations":
            # Format: "<id>: <addr> [M=<n>] <func> <file>:<line> s=0"
            m = re.match(r"^(\d+):\s+0x[0-9a-fA-F]+\s+(.*)$", s)
            if m:
                loc_id = m.group(1)
                tokens = [t for t in m.group(2).split() if not t.startswith("M=") and not t.startswith("s=")]
                fn = tokens[0] if tokens else "<unknown>"
                locations.setdefault(loc_id, []).append(fn)
            elif s and not s[0].isdigit() and locations:
                # Continuation line for inlined frames in same location
                last_id = next(reversed(locations))
                tokens = [t for t in s.split() if not t.startswith("M=") and not t.startswith("s=")]
                if tokens:
                    locations[last_id].append(tokens[0])

    folded: Counter[str] = Counter()
    for loc_ids, vals in samples:
        idx = value_index if value_index >= 0 else len(vals) - 1
        weight = vals[min(idx, len(vals) - 1)]
        if weight <= 0:
            continue
        # pprof stacks are leaf-first; reverse to root-first for flamegraphs
        frames: list[str] = []
        for lid in reversed(loc_ids):
            fns = locations.get(lid, [f"loc_{lid}"])
            for fn in reversed(fns):
                frames.append(fn)
        if frames:
            folded[";".join(frames)] += weight
    return dict(folded)


def load_pprof_file(path: Path, sample_index: str | None = None) -> dict[str, int]:
    cmd = ["go", "tool", "pprof", "-raw"]
    if sample_index:
        cmd.append(f"-sample_index={sample_index}")
    cmd.append(str(path))
    res = subprocess.run(cmd, check=True, capture_output=True, text=True)
    return parse_go_pprof_raw(res.stdout)


# ---- Folded stack I/O, tree construction & diffing ----


def write_folded(folded: dict[str, int], path: Path) -> None:
    lines = [f"{k} {v}\n" for k, v in sorted(folded.items(), key=lambda kv: (-kv[1], kv[0])) if v > 0]
    path.write_text("".join(lines), encoding="utf-8")


def read_folded(path: Path) -> dict[str, int]:
    out: Counter[str] = Counter()
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.rsplit(" ", 1)
        if len(parts) == 2 and parts[1].isdigit():
            out[parts[0]] += int(parts[1])
    return dict(out)


def classify_frame(name: str) -> str:
    low = name.lower()
    if any(k in low for k in ("vmm_net", "egress", "tcp", "tx_", "rx_", "writev", "kevent", "socket")):
        return "net"
    if any(k in low for k in ("virtiofs", "fuse", "fsevents", "cached_dir", "open_files", "fd_path")):
        return "fs"
    if any(k in low for k in ("blk", "pwrite", "pread", "fsync", "disk", "ext4", "fitrim")):
        return "blk"
    if any(k in low for k in ("hv_vcpu", "vcpu", "mmio", "gic", "irq", "balloon")):
        return "hvf"
    if any(k in low for k in ("cache", "evict", "depproxy", "gomod", "gobuild", "prune", "walk")):
        return "cache"
    if any(k in low for k in ("runtime.", "gc", "malloc", "alloc", "pthread", "lock", "mutex")):
        return "runtime"
    return "other"


def build_flame_tree(
    folded: dict[str, int],
    *,
    root_name: str = "all",
    min_pct: float = 0.4,
    max_depth: int = 24,
) -> dict:
    """Build a compact JSON flamechart tree suitable for interactive rendering."""
    total = sum(folded.values())
    if total <= 0:
        return {"name": root_name, "value": 0, "self": 0, "cat": "other", "children": []}

    root: dict = {"name": root_name, "value": 0, "self": 0, "cat": "other", "_kids": {}}
    for stack_str, weight in folded.items():
        if weight <= 0:
            continue
        frames = stack_str.split(";")[:max_depth]
        root["value"] += weight
        cur = root
        for i, frame in enumerate(frames):
            kids = cur["_kids"]
            nxt = kids.get(frame)
            if nxt is None:
                nxt = {"name": frame, "value": 0, "self": 0, "cat": classify_frame(frame), "_kids": {}}
                kids[frame] = nxt
            nxt["value"] += weight
            if i == len(frames) - 1:
                nxt["self"] += weight
            cur = nxt

    min_val = max(1, int(total * (min_pct / 100.0)))

    def finalize(node: dict) -> dict:
        kids_raw = list(node["_kids"].values())
        kids_raw.sort(key=lambda c: (-c["value"], c["name"]))
        children = []
        other_val = 0
        for k in kids_raw:
            if k["value"] < min_val:
                other_val += k["value"]
            else:
                children.append(finalize(k))
        if other_val >= min_val:
            children.append({
                "name": "(other frames)",
                "value": other_val,
                "self": other_val,
                "cat": "other",
                "children": [],
            })
        return {
            "name": node["name"],
            "value": node["value"],
            "self": node["self"],
            "cat": node["cat"],
            "children": children,
        }

    return finalize(root)


def summarize_folded(folded: dict[str, int], top_n: int = 20) -> dict:
    total = sum(folded.values())
    self_by_fn: Counter[str] = Counter()
    incl_by_fn: Counter[str] = Counter()
    by_cat: Counter[str] = Counter()

    for stack_str, w in folded.items():
        frames = stack_str.split(";")
        leaf = frames[-1]
        self_by_fn[leaf] += w
        by_cat[classify_frame(leaf)] += w
        for fn in set(frames):
            incl_by_fn[fn] += w

    def fmt(counter: Counter[str]) -> list[dict]:
        return [
            {"frame": fn, "samples": cnt, "pct": round(100.0 * cnt / max(1, total), 2), "cat": classify_frame(fn)}
            for fn, cnt in counter.most_common(top_n)
        ]

    return {
        "total_samples": total,
        "categories": {k: {"samples": v, "pct": round(100.0 * v / max(1, total), 2)} for k, v in by_cat.most_common()},
        "top_self": fmt(self_by_fn),
        "top_inclusive": fmt(incl_by_fn),
    }


def diff_folded(before: dict[str, int], after: dict[str, int], top_n: int = 20) -> dict:
    b_tot = max(1, sum(before.values()))
    a_tot = max(1, sum(after.values()))
    b_self: Counter[str] = Counter()
    a_self: Counter[str] = Counter()
    for s, w in before.items():
        b_self[s.split(";")[-1]] += w
    for s, w in after.items():
        a_self[s.split(";")[-1]] += w

    deltas = []
    for fn in set(b_self) | set(a_self):
        bv = b_self.get(fn, 0)
        av = a_self.get(fn, 0)
        bp = 100.0 * bv / b_tot
        ap = 100.0 * av / a_tot
        deltas.append({
            "frame": fn,
            "before_samples": bv,
            "after_samples": av,
            "delta_samples": av - bv,
            "before_pct": round(bp, 2),
            "after_pct": round(ap, 2),
            "delta_pct": round(ap - bp, 2),
            "cat": classify_frame(fn),
        })
    deltas.sort(key=lambda d: abs(d["delta_samples"]), reverse=True)
    return {
        "before_total": sum(before.values()),
        "after_total": sum(after.values()),
        "delta_total_pct": round(100.0 * (sum(after.values()) - sum(before.values())) / b_tot, 1),
        "top_deltas": deltas[:top_n],
    }


# ---- Standalone Interactive HTML/SVG Flamechart Renderer ----

CAT_COLORS = {
    "net": "#2563eb",
    "fs": "#0d9488",
    "blk": "#d97706",
    "hvf": "#7c3aed",
    "cache": "#059669",
    "runtime": "#64748b",
    "other": "#475569",
}


def render_html_flamechart(tree: dict, title: str, subtitle: str = "", unit: str = "samples") -> str:
    data_json = json.dumps(tree, separators=(",", ":"))
    return f"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>{html.escape(title)}</title>
<style>
  body {{ font-family: -apple-system, BlinkMacSystemFont, "IBM Plex Sans", sans-serif; margin: 0; padding: 20px; background: #0d1117; color: #e6edf3; }}
  h1 {{ font-size: 18px; margin: 0 0 4px; font-weight: 600; }}
  .sub {{ font-size: 13px; color: #8b949e; margin-bottom: 14px; }}
  .bar {{ display: flex; gap: 10px; align-items: center; margin-bottom: 12px; flex-wrap: wrap; }}
  input {{ background: #161b22; color: #e6edf3; border: 1px solid #30363d; border-radius: 6px; padding: 6px 10px; font-size: 13px; width: 260px; }}
  button {{ background: #21262d; color: #e6edf3; border: 1px solid #30363d; border-radius: 6px; padding: 6px 12px; font-size: 13px; cursor: pointer; }}
  button:hover {{ background: #30363d; }}
  .legend {{ display: flex; gap: 10px; font-size: 12px; color: #8b949e; margin-left: auto; }}
  .leg {{ display: inline-flex; align-items: center; gap: 5px; }}
  .sw {{ width: 10px; height: 10px; border-radius: 2px; display: inline-block; }}
  #stage {{ width: 100%; overflow-x: auto; border: 1px solid #30363d; border-radius: 8px; background: #161b22; padding: 10px; box-sizing: border-box; }}
  svg {{ display: block; width: 100%; }}
  rect.frame {{ stroke: #0d1117; stroke-width: 0.75; cursor: pointer; rx: 2; }}
  rect.frame:hover {{ filter: brightness(1.18); }}
  rect.dim {{ opacity: 0.22; }}
  text.lbl {{ font-family: ui-monospace, "JetBrains Mono", monospace; font-size: 11px; fill: #f8fafc; pointer-events: none; }}
  #status {{ margin-top: 10px; font-family: ui-monospace, monospace; font-size: 12px; color: #c9d1d9; min-height: 20px; }}
</style>
</head>
<body>
<h1>{html.escape(title)}</h1>
<div class="sub">{html.escape(subtitle)}</div>
<div class="bar">
  <input id="q" placeholder="Filter frames (e.g. egress, virtiofs, writev)..." />
  <button id="reset">Reset Zoom</button>
  <div class="legend">
    <span class="leg"><i class="sw" style="background:#2563eb"></i>net</span>
    <span class="leg"><i class="sw" style="background:#0d9488"></i>fs</span>
    <span class="leg"><i class="sw" style="background:#d97706"></i>blk</span>
    <span class="leg"><i class="sw" style="background:#7c3aed"></i>hvf</span>
    <span class="leg"><i class="sw" style="background:#059669"></i>cache</span>
    <span class="leg"><i class="sw" style="background:#64748b"></i>runtime</span>
  </div>
</div>
<div id="stage"><svg id="svg"></svg></div>
<div id="status">Hover a frame to inspect; click to zoom.</div>
<script>
const ROOT = {data_json};
const UNIT = {json.dumps(unit)};
const COLORS = {json.dumps(CAT_COLORS)};
const ROW_H = 22, W = 1120;
let focus = ROOT, query = "";

function maxDepth(n, d=0) {{
  let m = d;
  for (const c of (n.children || [])) m = Math.max(m, maxDepth(c, d+1));
  return m;
}}
function render() {{
  const svg = document.getElementById("svg");
  const depth = maxDepth(focus) + 1;
  const H = depth * ROW_H + 8;
  svg.setAttribute("viewBox", `0 0 ${{W}} ${{H}}`);
  svg.setAttribute("height", H);
  svg.innerHTML = "";
  const total = Math.max(1, focus.value);
  const rootTotal = Math.max(1, ROOT.value);

  function draw(node, x, w, lvl) {{
    if (w < 1.2) return;
    const y = H - (lvl + 1) * ROW_H - 4;
    const g = document.createElementNS("http://www.w3.org/2000/svg", "g");
    const r = document.createElementNS("http://www.w3.org/2000/svg", "rect");
    const match = !query || node.name.toLowerCase().includes(query);
    r.setAttribute("x", x.toFixed(1));
    r.setAttribute("y", y);
    r.setAttribute("width", Math.max(1, w - 0.8).toFixed(1));
    r.setAttribute("height", ROW_H - 2);
    r.setAttribute("fill", COLORS[node.cat] || COLORS.other);
    r.setAttribute("class", match ? "frame" : "frame dim");
    r.addEventListener("mouseenter", () => {{
      const pct = (100 * node.value / rootTotal).toFixed(2);
      const spct = (100 * node.self / rootTotal).toFixed(2);
      document.getElementById("status").textContent =
        `${{node.name}} — ${{node.value}} ${{UNIT}} (${{pct}}% total, ${{spct}}% self)`;
    }});
    r.addEventListener("click", () => {{ focus = node; render(); }});
    g.appendChild(r);
    if (w > 46) {{
      const t = document.createElementNS("http://www.w3.org/2000/svg", "text");
      t.setAttribute("x", (x + 4).toFixed(1));
      t.setAttribute("y", y + 14);
      t.setAttribute("class", "lbl");
      const maxChars = Math.floor((w - 8) / 6.7);
      const txt = node.name.length > maxChars ? node.name.slice(0, Math.max(1, maxChars - 1)) + "…" : node.name;
      t.textContent = txt;
      g.appendChild(t);
    }}
    svg.appendChild(g);
    let cx = x;
    for (const c of (node.children || [])) {{
      const cw = (c.value / total) * w;
      draw(c, cx, cw, lvl + 1);
      cx += cw;
    }}
  }}
  draw(focus, 0, W, 0);
}}
document.getElementById("q").addEventListener("input", e => {{ query = e.target.value.trim().toLowerCase(); render(); }});
document.getElementById("reset").addEventListener("click", () => {{ focus = ROOT; render(); }});
render();
</script>
</body>
</html>
"""


# ---- Live Capture Helpers ----


def capture_unix_http(sock_path: str, path: str, timeout: float = 30.0) -> bytes:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(timeout)
    s.connect(sock_path)
    req = f"GET {path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
    s.sendall(req.encode())
    chunks = []
    while True:
        b = s.recv(65536)
        if not b:
            break
        chunks.append(b)
    s.close()
    raw = b"".join(chunks)
    sep = raw.find(b"\r\n\r\n")
    if sep < 0:
        raise RuntimeError("malformed HTTP response from Unix socket")
    hdr = raw[:sep].decode("utf-8", errors="replace")
    if " 200 " not in hdr.splitlines()[0]:
        raise RuntimeError(f"HTTP error: {hdr.splitlines()[0]}")
    body = raw[sep + 4 :]
    if "transfer-encoding: chunked" in hdr.lower():
        out = bytearray()
        i = 0
        while i < len(body):
            end = body.find(b"\r\n", i)
            if end < 0:
                break
            sz = int(body[i:end].split(b";", 1)[0].strip(), 16)
            i = end + 2
            if sz == 0:
                break
            out.extend(body[i : i + sz])
            i += sz + 2
        return bytes(out)
    return body


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="Micropod flamechart & differential profiler")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_sample = sub.add_parser("from-sample", help="Convert macOS `sample` output to folded/JSON/HTML")
    p_sample.add_argument("input", type=Path)
    p_sample.add_argument("--drop-idle", action="store_true")
    p_sample.add_argument("--thread", default=None)
    p_sample.add_argument("--folded-out", type=Path)
    p_sample.add_argument("--json-out", type=Path)
    p_sample.add_argument("--html-out", type=Path)
    p_sample.add_argument("--title", default="Micropod VMM CPU Flamechart")

    p_cap = sub.add_parser("capture-vmm", help="Sample a live macOS PID or named `micropod vm` with /usr/bin/sample")
    p_cap.add_argument("--pid", type=int, default=None)
    p_cap.add_argument("--vm", default=None, help="Sample a running `micropod vm` by name (reads ~/.micropod/vms/<name>/run/vmm.pid)")
    p_cap.add_argument("--seconds", type=int, default=5)
    p_cap.add_argument("--interval-ms", type=int, default=1)
    p_cap.add_argument("--drop-idle", action="store_true")
    p_cap.add_argument("--thread", default=None)
    p_cap.add_argument("--folded-out", type=Path)
    p_cap.add_argument("--json-out", type=Path)
    p_cap.add_argument("--html-out", type=Path)
    p_cap.add_argument("--title", default="Micropod VMM Live CPU Flamechart")

    p_pprof = sub.add_parser("capture-pprof", help="Capture guest runner/containerd pprof over docker.sock")
    p_pprof.add_argument("--socket", default=str(Path.home() / ".micropod/hvf/run/docker.sock"))
    p_pprof.add_argument("--target", choices=("runner", "containerd"), default="runner")
    p_pprof.add_argument("--kind", choices=("profile", "heap", "allocs", "goroutine", "mutex", "block"), default="profile")
    p_pprof.add_argument("--seconds", type=int, default=5)
    p_pprof.add_argument("--folded-out", type=Path)
    p_pprof.add_argument("--json-out", type=Path)
    p_pprof.add_argument("--html-out", type=Path)
    p_pprof.add_argument("--title", default="Micropod Guest pprof Flamechart")

    p_diff = sub.add_parser("diff", help="Compare before.folded vs after.folded")
    p_diff.add_argument("before", type=Path)
    p_diff.add_argument("after", type=Path)
    p_diff.add_argument("--top", type=int, default=20)

    args = ap.parse_args(argv)

    def emit_outputs(folded: dict[str, int], title: str, unit: str = "samples") -> None:
        summary = summarize_folded(folded)
        tree = build_flame_tree(folded, root_name=title)
        if getattr(args, "folded_out", None):
            write_folded(folded, args.folded_out)
        if getattr(args, "json_out", None):
            args.json_out.write_text(json.dumps({"summary": summary, "tree": tree}, indent=2), encoding="utf-8")
        if getattr(args, "html_out", None):
            args.html_out.write_text(
                render_html_flamechart(tree, title, subtitle=f"Total: {summary['total_samples']} {unit}", unit=unit),
                encoding="utf-8",
            )
        print(json.dumps(summary, indent=2))

    if args.cmd == "from-sample":
        folded = parse_macos_sample(
            args.input.read_text(encoding="utf-8", errors="replace"),
            drop_idle=args.drop_idle,
            thread_filter=args.thread,
        )
        emit_outputs(folded, args.title)
    elif args.cmd == "capture-vmm":
        pid = args.pid
        if pid is None:
            if args.vm:
                pid_path = Path.home() / ".micropod" / "vms" / args.vm / "run" / "vmm.pid"
                if not pid_path.exists():
                    raise SystemExit(f"vm '{args.vm}' is not running (missing {pid_path})")
                pid = int(pid_path.read_text(encoding="utf-8").strip())
            else:
                state_path = Path.home() / ".micropod" / "hvf" / "run" / "state.json"
                if not state_path.exists():
                    raise SystemExit("pass --pid <PID> or --vm <NAME> (no running HVF machine found)")
                pid = int(json.loads(state_path.read_text(encoding="utf-8"))["vmmPID"])
        res = subprocess.run(
            ["/usr/bin/sample", str(pid), str(args.seconds), str(args.interval_ms)],
            check=True,
            capture_output=True,
            text=True,
        )
        folded = parse_macos_sample(res.stdout, drop_idle=args.drop_idle, thread_filter=args.thread)
        emit_outputs(folded, args.title)
    elif args.cmd == "capture-pprof":
        prefix = "/v1.45/micropod/debug/pprof" if args.target == "runner" else "/v1.45/micropod/debug/containerd/pprof"
        q = f"?seconds={args.seconds}" if args.kind == "profile" else ""
        data = capture_unix_http(args.socket, f"{prefix}/{args.kind}{q}", timeout=args.seconds + 20.0)
        with tempfile.NamedTemporaryFile(suffix=".pb.gz", delete=True) as tf:
            tf.write(data)
            tf.flush()
            folded = load_pprof_file(Path(tf.name))
        unit = "ns" if args.kind == "profile" else "bytes"
        emit_outputs(folded, args.title, unit=unit)
    elif args.cmd == "diff":
        b = read_folded(args.before)
        a = read_folded(args.after)
        print(json.dumps(diff_folded(b, a, top_n=args.top), indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
