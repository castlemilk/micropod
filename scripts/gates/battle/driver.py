#!/usr/bin/env python3
"""The battle gate's driver (scripts/gates/battle.sh runs it).

    driver.py ROOT RECEIPT RUN WORKSPACE SCENARIOS
    driver.py --summarize-only RECEIPT REASON

ROOT is the throwaway machine root (run/docker.sock, run/state.json,
run/vmm-telemetry.sock), RECEIPT the receipt directory, RUN the run's id
(every object carries bt.run=RUN, every family is bt-RUN-...), WORKSPACE the
machine's workspace share (bin/thrash, the guest agent's queue), SCENARIOS a
comma-separated list (battle.sh --help names them).

Each scenario snapshots /micropod/metrics?host=1, /micropod/capacity,
/micropod/caches and the VMM's telemetry before and after
(evidence/snap-<scenario>-*.json), appends its checks to checks.tsv and its
numbers to metrics.tsv, and is judged by the bounds in BOUNDS below, which
result.json repeats. The 1 Hz sampler (sampler.py) runs beside it; phases.tsv
gives each scenario's window in samples.tsv.

Exit 0 when it ran (whatever the checks said), 2 when it could not run.
"""
import concurrent.futures
import datetime
import hashlib
import json
import os
import random
import re
import signal
import socket
import subprocess
import sys
import threading
import time
import traceback
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from jobs import Family, Images, Warm, run_families, split_ref  # noqa: E402
from lib import ApiError, Gate, frames, mac_load, pct, pg  # noqa: E402

# Every pass/fail bound the gate applies, stated once. result.json carries
# this table, so a receipt says what it was judged against.
BOUNDS = {
    "burst.start_p95_s": {"16": 3.0, "32": 5.0, "64": 10.0,
                          "why": "client-measured POST /containers/{id}/start over every container of the burst; "
                                 "10 s is where the capacity report itself calls the machine under pressure"},
    "burst.fds_slack": {"value": 16, "why": "engine and containerd descriptors after the burst settles, over the baseline"},
    "burst.engine_rss_slack_mib": {"value": 96, "why": "engine RSS after the burst settles, over the baseline (Go keeps some heap)"},
    "burst.settle_s": {"value": 150, "why": "time the machine gets after a burst to return to baseline (idle connections close in about 90 s)"},
    "restart.recover_s": {"value": 60, "why": "from `update hvf apply --force` to the new engine's _ping"},
    "vmmkill.recover_s": {"value": 30, "why": "from SIGKILL of the VMM to the relaunched engine's _ping (docs: ~2 s backoff+boot)"},
    "diskfull.release_s": {"value": 90, "why": "retained pulls released after the OS disk runs short (the engine looks every 2 s; 30 s before 20261204)"},
    "diskfull.janitor_s": {"value": 20, "why": "from the cache disk filling to the engine's own janitor pass, with no prune asked for "
                                               "(it reads the disk every 2 s and runs within 10 s of its last pass)"},
    "diskfull.janitor_release_s": {"value": 45, "why": "from the filler's writer exiting to its store evicted by the engine's own janitor: "
                                                       "the crash fence's sync and mark clear (2 s and up), the janitor's 10 s rate limit, one pass"},
    "memory.oom_s": {"value": 30, "why": "a container over its 64 MiB limit is OOM-killed within"},
    "memory.pressure_kill_s": {"value": [55, 180], "why": "the reproducer is killed by the pressure rule (60 s of full avg10 >= 50 %) "
                                                         "between 55 s and 180 s after it starts"},
    "memory.neighbour_p95_ms": {"value": 50, "why": "a neighbour's fixed unit of work (thrash -probe), p95 of each 10 s window while the reproducer runs"},
    "memory.neighbour_after_ratio": {"value": 2.0, "why": "the neighbour's p95 after the kill, against its p95 before (+5 ms)"},
    "memory.docker_run_s": {"value": 3.0, "why": "`docker run --rm alpine true` while the reproducer thrashes"},
    "pulls.bytes_ratio": {"value": 1.25, "plus_mib": 4, "why": "bytes the VMM received during the pulls, against the images' compressed size: each blob fetched once"},
    "pulls.reuse_ratio": {"value": 0.10, "why": "bytes a second family's pull of a retained image fetches, against its size"},
    "soak.fds_drift": {"value": 16, "why": "engine and containerd descriptors at idle, last quarter's median minus the first quarter's"},
    "soak.engine_rss_drift_mib": {"value": 64, "why": "engine RSS at idle, last quarter's median minus the first quarter's"},
    "soak.containerd_rss_drift_mib": {"value": 64, "why": "containerd RSS at idle, same"},
    "soak.snapshots_drift": {"value": 8, "why": "containerd snapshots at idle (the guest agent counts them), same"},
    "soak.vmm_footprint_slope_mib_per_10min": {"value": 256, "why": "the VMM's host physical footprint at idle, least-squares slope over the second half"},
}

ROOT = WS = RUN = None
G = None
IM = None
WARM = Warm()
QUICK = os.environ.get("GATE_QUICK") == "1"
SCENARIO_RESULTS = {}
CHECK_VOLUME = None


def b(key):
    return BOUNDS[key]["value"]


# --------------------------------------------------------------------------- helpers
def mp(*args, timeout=600):
    """The micropod CLI, only on this throwaway root."""
    if os.environ.get("MICROPOD_HVF_ROOT") != ROOT:
        raise RuntimeError("refusing the CLI: MICROPOD_HVF_ROOT is %r, not %r" % (os.environ.get("MICROPOD_HVF_ROOT"), ROOT))
    t0 = time.time()
    p = subprocess.run([os.environ["GATE_CLI"]] + list(args), capture_output=True, text=True, timeout=timeout)
    return p.returncode, p.stdout, p.stderr, time.time() - t0


def run_container(image, cmd, name=None, labels=None, env=None, binds=None, memory=None, family=None, timeout=600, cache="off",
                  extra_hc=None, platform=None, network=None):
    """create, start, wait, logs, remove: (exit code, output, inspect State)."""
    lb = {"bt.run": RUN, "io.micropod.cache": cache}
    lb.update(labels or {})
    hc = {"Binds": binds or []}
    if memory:
        hc["Memory"] = memory
    if network:
        hc["NetworkMode"] = network
    hc.update(extra_hc or {})
    q = "?name=" + name if name else ""
    if platform:
        q += ("&" if q else "?") + "platform=" + platform
    cid = G.jcall("POST", "/containers/create" + q, {"Image": image, "Cmd": cmd, "Env": env or [], "Labels": lb, "HostConfig": hc},
                  want=(201,), family=family)["Id"]
    try:
        st, p = G.call("POST", "/containers/%s/start" % cid, family=family)
        if st not in (204, 304):
            raise ApiError("POST", "start", st, p)
        w = G.jcall("POST", "/containers/%s/wait?condition=not-running" % cid, family=family, timeout=timeout)
        _, raw = G.call("GET", "/containers/%s/logs?stdout=1&stderr=1" % cid, family=family)
        info = G.jcall("GET", "/containers/%s/json" % cid, family=family)
        return w.get("StatusCode"), frames(raw), info["State"]
    finally:
        G.call("DELETE", "/containers/%s?force=1" % cid, family=family)


def start_detached(image, cmd, name, labels=None, binds=None, memory=None, family=None, cache="off", extra_hc=None, env=None):
    lb = {"bt.run": RUN, "io.micropod.cache": cache}
    lb.update(labels or {})
    hc = {"Binds": binds or []}
    if memory:
        hc["Memory"] = memory
    hc.update(extra_hc or {})
    cid = G.jcall("POST", "/containers/create?name=" + name, {"Image": image, "Cmd": cmd, "Labels": lb, "HostConfig": hc, "Env": env or []},
                  want=(201,), family=family)["Id"]
    st, p = G.call("POST", "/containers/%s/start" % cid, family=family)
    if st not in (204, 304):
        raise ApiError("POST", "start " + name, st, p)
    return cid


def inspect(cid, family=None):
    st, p = G.call("GET", "/containers/%s/json" % cid, family=family)
    return json.loads(p) if st == 200 else None


def remove(cid, family=None):
    G.call("DELETE", "/containers/%s?force=1&v=1" % cid, family=family, timeout=120)


def prune_family(name):
    try:
        return G.jcall("POST", "/micropod/families/prune?family=" + urllib.parse.quote(name), timeout=300)
    except Exception as e:  # noqa: BLE001
        return {"errors": [str(e)], "remaining": True}


def prune_scenario(scn):
    """Prune every family of this run's scenario the capacity report counts,
    and remove what still carries bt.scn; what it had to remove is returned
    (a scenario's own cleanup should have left nothing)."""
    left = []
    try:
        for f in G.capacity()["containers"].get("families") or []:
            n = str(f.get("name", ""))
            if n.startswith("bt-%s-%s-" % (RUN, scn)):
                left.append(n)
                prune_family(n)
    except Exception:  # noqa: BLE001
        pass
    flt = urllib.parse.quote(json.dumps({"label": ["bt.scn=" + scn, "bt.run=" + RUN]}))
    for c in G.jcall("GET", "/containers/json?all=1&filters=" + flt) or []:
        left.append(c["Names"][0] if c.get("Names") else c["Id"][:12])
        remove(c["Id"])
    return left


def settle(baseline, budget):
    """Wait until the shims are back to the baseline's count and the engine's
    descriptors within 4 of the baseline's: after a burst the engine and
    containerd each hold an idle TLS connection to the registry per family
    pull (no pooling across pulls) for a minute or two, which close by
    themselves; seconds waited. The check's own slack (burst.fds_slack) is
    wider."""
    t0 = time.time()
    slack = 4
    m = None
    while time.time() - t0 < budget:
        try:
            m = G.metrics()
            pgs = m["host"]["process_groups"]
            shims = pgs.get("shims", {}).get("count", 0)
            fds = pgs.get("engine", {}).get("fds", 0)
            if shims <= pg(baseline, "shims", "count") and fds <= pg(baseline, "engine", "fds") + slack:
                break
        except Exception:  # noqa: BLE001
            pass
        time.sleep(2)
    return time.time() - t0


def quiesce(budget):
    """Wait until no shim runs and the engine's descriptors have held still
    for 10 s (after a burst they decay for a minute or so: idle registry and
    CRI connections closing); seconds waited."""
    t0 = time.time()
    seen = []
    while time.time() - t0 < budget:
        try:
            pgs = G.metrics()["host"]["process_groups"]
            seen.append((pgs.get("shims", {}).get("count", 0), pgs.get("engine", {}).get("fds", 0)))
        except Exception:  # noqa: BLE001
            seen.append((None, None))
        last = seen[-6:]
        if len(last) == 6 and all(x[0] == 0 for x in last) and len(set(x[1] for x in last)) == 1:
            break
        time.sleep(2)
    return time.time() - t0


def sha_of(data):
    return hashlib.sha256(data if isinstance(data, bytes) else data.encode()).hexdigest()[:16]


def console_since(offset):
    """New console.log text since a byte offset, and the new offset."""
    p = os.path.join(ROOT, "logs", "console.log")
    try:
        with open(p, "rb") as f:
            f.seek(offset)
            data = f.read()
        return data.decode(errors="replace"), offset + len(data)
    except OSError:
        return "", offset


def console_offset():
    try:
        return os.path.getsize(os.path.join(ROOT, "logs", "console.log"))
    except OSError:
        return 0


def tel(key):
    try:
        return G.telemetry().get(key, 0.0)
    except Exception:  # noqa: BLE001
        return None


RX = 'micropod_vmm_net_bytes_total{dir="rx"}'


def kill_vmm(reason):
    """SIGKILL this root's VMM, only after proving it is this root's."""
    pid = G.my_vmm()
    if not pid:
        raise RuntimeError("no VMM of this root to kill (state.json names %r)" % G.state().get("vmmPID"))
    os.kill(pid, signal.SIGKILL)
    G.log("killed VMM %d of %s (%s)" % (pid, ROOT, reason))
    return pid, time.time()


# ------------------------------------------------------------ records that must survive
def make_check_volume():
    global CHECK_VOLUME
    if CHECK_VOLUME:
        return CHECK_VOLUME
    name = "bt-%s-check" % RUN
    G.jcall("POST", "/volumes/create", {"Name": name, "Labels": {"bt.run": RUN, "bt.kind": "check"}}, want=(201,))
    code, out, _ = run_container(IM.alpine, ["sh", "-c", "head -c 67108864 /dev/urandom > /v/blob && sha256sum /v/blob > /v/blob.sha256 && sync && cat /v/blob.sha256"],
                                 binds=[name + ":/v"])
    if code != 0:
        raise RuntimeError("check volume: %s" % out[-300:])
    CHECK_VOLUME = name
    return name


def integrity(tag):
    """What must survive a restart, a crash and a full disk, as comparable
    strings (rigop-scripts/integrity.sh, through the API): every image with
    its ID and digests, each image's layer list, a content hash of files from
    each job image, the check volume's blob, and the module store of the
    project scope bt-p0 (an untrusted reader's view of it)."""
    out = {}
    imgs = G.jcall("GET", "/images/json?all=1")
    out["images"] = sorted("%s %s %s" % (",".join(sorted(i.get("RepoTags") or [])), i["Id"][7:19], ",".join(sorted(i.get("RepoDigests") or [])))
                           for i in imgs if (i.get("Labels") or {}).get("bt.run") != RUN)
    lay = []
    for i in imgs:
        info = G.jcall("GET", "/images/%s/json" % i["Id"])
        lay.append("%s %s" % (i["Id"][7:19], sha_of(json.dumps(info.get("RootFS", {}).get("Layers") or []))))
    out["layers"] = sorted(lay)
    content = {}
    for img, path in ((IM.alpine, "/bin /lib /etc/alpine-release"), (IM.golang, "/usr/local/go/bin /usr/local/go/pkg/tool"),
                      (IM.node, "/usr/local/bin/node"), (IM.redis, "/usr/local/bin")):
        code, o, _ = run_container(img, ["sh", "-c", "find %s -type f | sort | xargs sha256sum | sha256sum | cut -c1-16" % path])
        content[img] = o.strip() if code == 0 else "exit %s: %s" % (code, o[-200:])
    out["content"] = content
    vol = make_check_volume()
    code, o, _ = run_container(IM.alpine, ["sh", "-c", "sha256sum -c /v/blob.sha256 && cut -c1-16 /v/blob.sha256"], binds=[vol + ":/v"])
    out["volume"] = o.strip().replace("\n", " ") if code == 0 else "exit %s: %s" % (code, o[-200:])
    code, o, _ = run_container(IM.golang, ["sh", "-c", "if cd $(go env GOMODCACHE)/cache/download 2>/dev/null; then find . -type f | sort | xargs sha256sum | sha256sum | cut -c1-16; "
                                                       "find . -type f | wc -l; else echo gone 0; fi"],
                               labels={"io.micropod.cache.scope": "bt-p0"}, cache="auto")
    out["store_bt_p0"] = o.strip().replace("\n", " ")
    G.save("integrity-%s.json" % tag, out)
    return out


def compare_integrity(sec, before, after, what, store_may_go=False):
    """store_may_go: the cache's own eviction may have removed the scope's
    store (diskfull), which is a clean miss, not damage: then it must be the
    same or gone."""
    ok = True
    for k in ("images", "layers", "content", "volume", "store_bt_p0"):
        same = before.get(k) == after.get(k)
        if not same and k == "store_bt_p0" and store_may_go and str(after.get(k)).split()[-1:] in (["0"], []):
            G.check(sec, "store_bt_p0: evicted by the cache's own eviction (a clean miss), not changed %s" % what, after.get(k), "same or gone", True)
            continue
        diff = ""
        if not same and isinstance(before.get(k), list):
            diff = "missing %s; new %s" % (sorted(set(before[k]) - set(after.get(k) or []))[:4], sorted(set(after.get(k) or []) - set(before[k]))[:4])
        elif not same:
            diff = "%s -> %s" % (json.dumps(before.get(k))[:200], json.dumps(after.get(k))[:200])
        ok &= G.check(sec, "%s: %s the same as before %s" % (k, "are" if k in ("images", "layers") else "is", what), "same" if same else diff, "same", same,
                      "evidence/integrity-*.json")
    return ok


# ---------------------------------------------------------------------- the warm-up
def warm_up(scopes=("bt-p0", "bt-p1", "bt-p2", "bt-p3")):
    """One trusted job per project scope writes its dependency stores (the
    module and build caches, the pnpm store, corepack) and gives the readers
    their go.sum and pnpm-lock.yaml."""
    for i, s in enumerate(scopes):
        if s in WARM.go_sum and s in WARM.lock:
            continue
        f = Family(G, "warm", i, IM, s, True, WARM).run()
        if not f.ok:
            raise RuntimeError("the warm-up job of %s failed: %s" % (s, f.errors))
        G.log("warmed %s in %.1f s" % (s, f.wall))


def families(scn, n, start=0, plan=None, trusted_every=8, scopes=4, **kw):
    out = []
    for i in range(start, start + n):
        args = dict(kw)
        if plan:
            args["plan"] = plan
        out.append(Family(G, scn, i, IM, "bt-p%d" % (i % scopes), i % trusted_every == 0, WARM, **args))
    return out


def family_stats(fams):
    starts = [s["start_ms"] / 1000 for f in fams for s in f.steps if "start_ms" in s]
    creates = [s["create_ms"] / 1000 for f in fams for s in f.steps if "create_ms" in s]
    walls = [f.wall for f in fams if f.wall]
    return {"families": len(fams), "failed": sum(1 for f in fams if not f.ok), "start_errors": sum(1 for f in fams for s in f.steps if s.get("start_status") not in (None, 204, 304)),
            "client_5xx": sum(f.http5xx for f in fams), "starts": len(starts), "start_p50_s": pct(starts, 50), "start_p95_s": pct(starts, 95),
            "start_max_s": max(starts) if starts else None, "create_p95_s": pct(creates, 95), "family_p50_s": pct(walls, 50),
            "family_p95_s": pct(walls, 95), "family_max_s": max(walls) if walls else None,
            "errors": sorted(set(e[:160] for f in fams for e in f.errors))[:8]}


# =========================================================================== 1 burst
def s_burst():
    sec = "burst"
    warm_up()
    sizes = [16, 32, 64]
    rounds = 1 if QUICK else 2
    for n in sizes:
        for r in range(rounds):
            tag = "N%d%s" % (n, "" if rounds == 1 else "r%d" % (r + 1))
            if not G.guard_load("%s %s" % (sec, tag)):
                G.check(sec, "%s: the Mac's load allowed the burst" % tag, mac_load(), "<= %s" % G.max_load, False)
                continue
            G.metric(sec, tag + ".quiesce_before_s", quiesce(120), "s")
            before = G.snapshot("burst-%s-before" % tag)
            G.log("burst %s: %d job families at once (Mac load %.1f)" % (tag, n, mac_load() or -1))
            fams = families(sec, n, start=1000 * (r + 1) + n)
            t0 = time.time()
            run_families(fams, stagger_s=2.0)
            wall = time.time() - t0
            during_end = G.snapshot("burst-%s-end" % tag)
            waited = settle(before, b("burst.settle_s"))
            waited += quiesce(max(10, b("burst.settle_s") - waited))
            after = G.snapshot("burst-%s-after" % tag)
            st = family_stats(fams)
            st["wall_s"] = wall
            st["settle_s"] = waited
            G.save("burst-%s-families.json" % tag, [f.summary() for f in fams])
            for k, v in st.items():
                if isinstance(v, (int, float)) and v is not None:
                    G.metric(sec, "%s.%s" % (tag, k), v, "s" if k.endswith("_s") else "")
            api5 = after["metrics"]["api"]["errors_5xx"] - before["metrics"]["api"]["errors_5xx"]
            rf = after["metrics"]["runtime_failures"] - before["metrics"]["runtime_failures"]
            eng_p95 = during_end["capacity"]["engine"]["start_p95_ms"]
            G.metric(sec, tag + ".engine_start_p95_ms", eng_p95, "ms")
            G.metric(sec, tag + ".engine_5xx", api5)
            G.metric(sec, tag + ".runtime_failures", rf)
            G.check(sec, "%s: every job family succeeded (pull, network, service, Go build, pnpm install, client, prune)" % tag,
                    "%d of %d failed %s" % (st["failed"], n, st["errors"]), "0 failed", st["failed"] == 0, "evidence/burst-%s-families.json" % tag)
            G.check(sec, "%s: no start error" % tag, st["start_errors"], 0, st["start_errors"] == 0)
            G.check(sec, "%s: engine 5xx 0 (api.errors_5xx delta; client saw %d)" % (tag, st["client_5xx"]), api5, 0, api5 == 0 and st["client_5xx"] == 0)
            G.check(sec, "%s: runtime_failures 0" % tag, rf, 0, rf == 0)
            bound = BOUNDS["burst.start_p95_s"][str(n)]
            G.check(sec, "%s: start p95 within %.0f s (client; engine's own p95 %d ms)" % (tag, bound, eng_p95), "%.2f s" % (st["start_p95_s"] or -1),
                    "<= %.1f s" % bound, st["start_p95_s"] is not None and st["start_p95_s"] <= bound)
            left = G.leftovers("bt.scn=" + sec)
            nleft = sum(len(v) for v in left.values())
            G.check(sec, "%s: no container, network, volume or family of the burst left" % tag, left if nleft else "none", "none", nleft == 0)
            for k in ("engine_fd_sockets", "engine_fd_files", "tcp_established_443"):
                gb_, ga_ = (before.get("guest") or {}).get(k), (after.get("guest") or {}).get(k)
                if gb_ is not None and ga_ is not None:
                    G.metric(sec, "%s.%s_before_after" % (tag, k), "%s->%s" % (gb_, ga_))
            for grp in ("engine", "containerd"):
                fb, fa = pg(before, grp, "fds"), pg(after, grp, "fds")
                G.metric(sec, "%s.%s_fds_delta" % (tag, grp), (fa or 0) - (fb or 0))
                G.check(sec, "%s: %s descriptors back to baseline (+%d)" % (tag, grp, b("burst.fds_slack")), "%s -> %s" % (fb, fa),
                        "<= %s" % ((fb or 0) + b("burst.fds_slack")), fa is not None and fb is not None and fa <= fb + b("burst.fds_slack"))
            rb, ra = pg(before, "engine", "rss_bytes"), pg(after, "engine", "rss_bytes")
            G.metric(sec, tag + ".engine_rss_delta_mib", ((ra or 0) - (rb or 0)) / 2**20, "MiB")
            G.check(sec, "%s: engine RSS back to baseline (+%d MiB)" % (tag, b("burst.engine_rss_slack_mib")), "%.0f -> %.0f MiB" % ((rb or 0) / 2**20, (ra or 0) / 2**20),
                    "<= %.0f MiB" % ((rb or 0) / 2**20 + b("burst.engine_rss_slack_mib")), ra is not None and rb is not None and ra <= rb + b("burst.engine_rss_slack_mib") * 2**20)
            sa = pg(after, "shims", "count")
            G.check(sec, "%s: no shim left (containerd-shim count back to baseline)" % tag, sa, "<= %s" % pg(before, "shims", "count"), sa is not None and sa <= pg(before, "shims", "count"))
            G.log("burst %s: wall %.1f s, family p50/p95 %.1f/%.1f s, start p50/p95 %.2f/%.2f s, settle %.0f s" % (
                tag, wall, st["family_p50_s"] or -1, st["family_p95_s"] or -1, st["start_p50_s"] or -1, st["start_p95_s"] or -1, waited))


# =========================================================================== 2 restart
def unit_key(u):
    return "%s/%s" % (u.get("scope"), u.get("unit") or u.get("kind") or u.get("name"))


def in_flight(sec, n, writer_scopes):
    """n job families with containers running (a service, a sleeper, a busy
    loop) and, per writer scope, a trusted container writing into its module
    store when the machine is disturbed."""
    fams = families(sec, n, plan=("pull", "net", "svc", "sleep", "busy"), trusted_every=10 ** 6)
    run_families(fams)
    writers = []
    for i, s in enumerate(writer_scopes):
        fam = "bt-%s-%s-w%d" % (RUN, sec, i)
        cid = start_detached(IM.golang, ["sh", "-c", "mkdir -p $GOMODCACHE/bt-writer && i=0; while :; do head -c 262144 /dev/urandom > $GOMODCACHE/bt-writer/f$i; i=$((i+1)); done"],
                             "%s-writer" % fam, labels={"bt.scn": sec, "io.micropod.cache.scope": s, "io.micropod.cache.trust": "trusted"},
                             memory=256 << 20, family=fam, cache="auto")
        writers.append((fam, cid, s))
    # A job mid-step: a Go build, then a step whose wait is open when the
    # disturbance comes.
    long_fam = Family(G, sec, 900, IM, "bt-p1", False, WARM, plan=("go", "hold"))
    th = threading.Thread(target=long_fam.run, daemon=True)
    th.start()
    return fams, writers, (long_fam, th)


def clear_states(sec, fams, writers, what):
    """Every container the in-flight jobs had ends in a state the API states
    plainly: exited (or dead), not running, not created."""
    bad, seen = [], 0
    for f in fams:
        for cid in f.containers:
            info = inspect(cid)
            if info is None:
                continue
            seen += 1
            s = info["State"]
            if s.get("Running") or s.get("Status") not in ("exited", "dead") or s.get("Restarting"):
                bad.append("%s %s running=%s" % (info["Name"], s.get("Status"), s.get("Running")))
    for fam, cid, _ in writers:
        info = inspect(cid, family=fam)
        if info:
            seen += 1
            s = info["State"]
            if s.get("Running") or s.get("Status") not in ("exited", "dead"):
                bad.append("%s %s" % (info["Name"], s.get("Status")))
    G.check(sec, "every container of the jobs in flight ends exited or dead, none running or created, after %s (%d seen)" % (what, seen),
            bad or "all exited/dead", "all exited/dead", not bad and seen > 0)
    return bad


def cache_units():
    c = G.caches()
    return {unit_key(u): u for u in (c.get("units") or [])}, c


def check_discards(sec, units_before, writer_scopes, caches_after, what):
    disc = caches_after.get("discardedAtStart") or []
    kept = caches_after.get("keptAtStart") or []
    G.save("caches-recovery-%s.json" % sec, {"discarded": disc, "kept": kept, "units_before": list(units_before.values())})
    names = [d if isinstance(d, str) else (d.get("scope", "") + "/" + str(d.get("unit") or d.get("kind") or d.get("path") or "")) for d in disc]
    wrong = [n for n in names if not any(s in n for s in writer_scopes)]
    G.metric(sec, "cache_discarded_at_start", len(disc))
    G.metric(sec, "cache_kept_at_start", len(kept))
    G.check(sec, "after %s the cache recovery discarded only units being written (%d discarded, %d kept)" % (what, len(disc), len(kept)),
            wrong or names or "none", "only units of %s" % ",".join(writer_scopes), not wrong, "evidence/caches-recovery-%s.json" % sec)
    for s in ("bt-p0", "bt-p2"):
        f = Family(G, sec, 950 + int(s[-1]), IM, s, False, WARM, plan=("go", "pnpm", "prune")).run()
        G.check(sec, "after %s a reader of %s builds from the store (Go and pnpm)" % (what, s), f.errors or "ok", "ok", f.ok)
    for i, s in enumerate(writer_scopes):
        f = Family(G, sec, 960 + i, IM, s, True, WARM, plan=("go", "prune")).run()
        G.check(sec, "after %s a writer of %s, whose unit was being written, builds (a good copy or a clean miss)" % (what, s), f.errors or "ok", "ok", f.ok)


def s_restart():
    sec = "restart"
    warm_up()
    G.guard_load(sec)
    before_int = integrity("restart-before")
    rounds = 1 if QUICK else 2
    for r in range(rounds):
        G.snapshot("restart-%d-before" % r)
        writer_scopes = ["bt-rw%d%d" % (r, i) for i in range(2)]
        fams, writers, (long_fam, th) = in_flight(sec, 6, writer_scopes)
        time.sleep(3)
        units_before, _ = cache_units()
        version = "battle-%s-%d" % (RUN, r)
        rc, out, err, took = mp("update", "hvf", "stage", "--json", "--from", os.environ["GATE_PAYLOAD"], "--version", version, "--revision", RUN)
        G.save("restart-%d-stage.txt" % r, "rc=%d\n%s\n%s" % (rc, out, err))
        if not G.check(sec, "round %d: stage of the same payload as %s" % (r + 1, version), "exit %d %s" % (rc, err.strip()[-200:]), "exit 0", rc == 0):
            break
        old = G.state().get("vmmPID")
        t0 = time.time()
        rc, out, err, took = mp("update", "hvf", "apply", "--json", "--force")
        G.save("restart-%d-apply.txt" % r, "rc=%d\n%s\n%s" % (rc, out, err))
        rec = G.wait_engine(None if rc == 0 else old, b("restart.recover_s") * 3)
        recover = (time.time() - t0) if rec is not None else None
        try:
            action = json.loads(out).get("action")
            switch_ms = json.loads(out).get("switchoverMilliseconds")
        except ValueError:
            action, switch_ms = None, None
        G.metric(sec, "round%d.apply_s" % (r + 1), took, "s")
        G.metric(sec, "round%d.recover_s" % (r + 1), recover, "s")
        G.metric(sec, "round%d.switchover_ms" % (r + 1), switch_ms, "ms")
        G.check(sec, "round %d: apply --force with %d jobs in flight activates (exit 0)" % (r + 1, len(fams)), "exit %d %s" % (rc, action), "exit 0 activated",
                rc == 0 and action == "activated", "evidence/restart-%d-apply.txt" % r)
        G.check(sec, "round %d: the engine answers within %d s of the apply" % (r + 1, b("restart.recover_s")), "%.1f s" % recover if recover else "no answer",
                "<= %d s" % b("restart.recover_s"), recover is not None and recover <= b("restart.recover_s"))
        st = G.state()
        loaded = os.path.basename(str(st.get("loadedPayloadPath")))
        G.check(sec, "round %d: the machine runs the staged payload (versions/%s-<revision>)" % (r + 1, version), loaded, version + "-" + RUN,
                loaded in (version, version + "-" + RUN) and G.my_vmm() == st.get("vmmPID"))
        th.join(timeout=120)
        G.check(sec, "round %d: the job whose step was running got an answer to its open wait (returned or failed), not a hang" % (r + 1),
                "hung" if th.is_alive() else (long_fam.errors[:1] or "finished"), "an answer", not th.is_alive())
        clear_states(sec, fams, writers, "the apply")
        units_after, caches_after = cache_units()
        check_discards(sec, units_before, writer_scopes, caches_after, "the apply")
        for f in fams + [long_fam]:
            d = prune_family(f.name)
            if d.get("errors") or d.get("remaining"):
                G.check(sec, "round %d: the prune of %s after the apply" % (r + 1, f.name), d, "no errors", False)
        for fam, _, _ in writers:
            prune_family(fam)
        after = G.snapshot("restart-%d-after" % r)
        rf = after["metrics"]["runtime_failures"]
        G.metric(sec, "round%d.runtime_failures_after" % (r + 1), rf)
    after_int = integrity("restart-after")
    compare_integrity(sec, before_int, after_int, "after the payload restart(s)")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the jobs in flight is left after their prune", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 3 vmmkill
def acked_records(sec, k):
    """Creates the API acknowledged, last thing before the kill."""
    t = "%s-%s-k%d" % (RUN, sec, k)
    lb = {"bt.run": RUN, "bt.scn": sec, "bt.kill": str(k), "bt.note": "x" * 32}
    acks = {}
    acks["created"] = G.jcall("POST", "/containers/create?name=bt-%s-created" % t, {"Image": IM.alpine, "Cmd": ["true"], "Labels": lb, "Env": ["BT=created"]}, want=(201,))["Id"]
    cid = G.jcall("POST", "/containers/create?name=bt-%s-exited" % t, {"Image": IM.alpine, "Cmd": ["sh", "-c", "exit 7"], "Labels": lb}, want=(201,))["Id"]
    G.call("POST", "/containers/%s/start" % cid)
    G.jcall("POST", "/containers/%s/wait" % cid)
    acks["exited7"] = cid
    acks["volume"] = G.jcall("POST", "/volumes/create", {"Name": "bt-%s-vol" % t, "Labels": lb}, want=(201,))["Name"]
    acks["network"] = G.jcall("POST", "/networks/create", {"Name": "bt-%s-net" % t, "Labels": lb}, want=(201,))["Id"]
    G.jcall("POST", "/images/%s/tag?repo=%s&tag=%s" % (urllib.parse.quote(IM.alpine, safe=""), urllib.parse.quote("bt-%s/ack" % RUN), "k%d" % k), want=(200, 201))
    acks["tag"] = "bt-%s/ack:k%d" % (RUN, k)
    cid = G.jcall("POST", "/containers/create?name=bt-%s-running" % t, {"Image": IM.alpine, "Cmd": ["sleep", "600"], "Labels": lb}, want=(201,))["Id"]
    st, _ = G.call("POST", "/containers/%s/start" % cid)
    acks["running"] = cid
    return acks


def verify_acks(sec, acks, k):
    ok = True
    info = inspect(acks["created"])
    ok &= G.check(sec, "kill %d: an acknowledged create is there, still created, with its labels and env" % k,
                  info and (info["State"]["Status"], info["Config"]["Labels"].get("bt.note"), "BT=created" in info["Config"]["Env"]),
                  "('created', 'x'*32, True)", bool(info) and info["State"]["Status"] == "created" and info["Config"]["Labels"].get("bt.note") == "x" * 32)
    info = inspect(acks["exited7"])
    ok &= G.check(sec, "kill %d: a container that exited 7 is there, exited 7" % k, info and (info["State"]["Status"], info["State"]["ExitCode"]),
                  "('exited', 7)", bool(info) and info["State"]["Status"] == "exited" and info["State"]["ExitCode"] == 7)
    info = inspect(acks["running"])
    ok &= G.check(sec, "kill %d: a container whose start was acknowledged is there, not running, not created" % k,
                  info and (info["State"]["Status"], info["State"]["Running"]), "exited/dead, not running",
                  bool(info) and info["State"]["Status"] in ("exited", "dead") and not info["State"]["Running"])
    st, p = G.call("GET", "/volumes/" + acks["volume"])
    ok &= G.check(sec, "kill %d: the acknowledged volume is there with its labels" % k, st, 200,
                  st == 200 and json.loads(p).get("Labels", {}).get("bt.note") == "x" * 32)
    st, p = G.call("GET", "/networks/" + acks["network"])
    ok &= G.check(sec, "kill %d: the acknowledged network is there with its labels" % k, st, 200,
                  st == 200 and json.loads(p).get("Labels", {}).get("bt.note") == "x" * 32)
    code, out, _ = run_container(acks["tag"], ["cat", "/etc/alpine-release"])
    ok &= G.check(sec, "kill %d: the acknowledged tag is there and runs" % k, "exit %s %s" % (code, out.strip()[:40]), "exit 0", code == 0)
    return ok


def cleanup_acks(acks):
    for key in ("created", "exited7", "running"):
        remove(acks[key])
    G.call("DELETE", "/volumes/" + acks["volume"])
    G.call("DELETE", "/networks/" + acks["network"])
    G.call("DELETE", "/images/" + urllib.parse.quote(acks["tag"], safe=""))


def s_vmmkill():
    sec = "vmmkill"
    warm_up()
    before_int = integrity("vmmkill-before")
    offsets = [0] if QUICK else [0, 100, 1000]
    for k, off in enumerate(offsets):
        G.guard_load(sec)
        G.snapshot("vmmkill-%d-before" % k)
        writer_scopes = ["bt-kw%d" % k]
        fams, writers, (long_fam, th) = in_flight(sec, 6, writer_scopes)
        time.sleep(3)
        units_before, _ = cache_units()
        restarts0 = G.state().get("restartCount") or 0
        acks = acked_records(sec, k)
        time.sleep(off / 1000.0)
        pid, t0 = kill_vmm("vmmkill %d, %d ms after the last acknowledged create" % (k, off))
        rec = G.wait_engine(pid, b("vmmkill.recover_s") * 6)
        G.metric(sec, "kill%d.recover_s" % k, rec, "s")
        G.check(sec, "kill %d (+%d ms): the supervisor relaunched the VMM and the engine answers within %d s" % (k, off, b("vmmkill.recover_s")),
                "%.1f s" % rec if rec is not None else "no answer", "<= %d s" % b("vmmkill.recover_s"), rec is not None and rec <= b("vmmkill.recover_s"))
        if rec is None:
            raise RuntimeError("the engine did not come back after the kill")
        st = G.state()
        G.check(sec, "kill %d: the restart is counted (state.json restartCount +1) and the new VMM is this root's" % k,
                "%s -> %s, pid %s" % (restarts0, st.get("restartCount"), st.get("vmmPID")), "+1",
                (st.get("restartCount") or 0) == restarts0 + 1 and G.my_vmm() == st.get("vmmPID"))
        verify_acks(sec, acks, k)
        th.join(timeout=120)
        G.check(sec, "kill %d: the job whose step was running got an answer to its open wait, not a hang" % k, "hung" if th.is_alive() else "answered", "answered", not th.is_alive())
        clear_states(sec, fams, writers, "the kill")
        _, caches_after = cache_units()
        check_discards(sec, units_before, writer_scopes, caches_after, "kill %d" % k)
        for f in fams + [long_fam]:
            prune_family(f.name)
        for fam, _, _ in writers:
            prune_family(fam)
        cleanup_acks(acks)
        G.snapshot("vmmkill-%d-after" % k)
    after_int = integrity("vmmkill-after")
    compare_integrity(sec, before_int, after_int, "after kill -9 of the VMM")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the jobs in flight or the acknowledged records is left after their removal", left if sum(map(len, left.values())) else "none", "none",
            sum(map(len, left.values())) == 0)


# =========================================================================== 4 diskfull
def disk(snap_or_cap, which):
    c = snap_or_cap if "disks" in snap_or_cap else snap_or_cap["capacity"]  # a capacity report, or a snapshot holding one
    return c["disks"][which]["free_bytes"], c["disks"][which]["total_bytes"]


# fill DIR KEEP: allocate files in DIR until at most KEEP bytes (plus 1 MiB) stay
# available, reading the space from df in the container (the capacity report
# is a sample a second old), halving a chunk the filesystem refuses.
FILL_SH = r'''
fill() { d=$1; keep=$2; i=0
  sz=$(( $(df -k "$d" | tail -1 | awk '{print $4}') * 1024 - keep ))
  while [ "$sz" -gt 1048576 ]; do
    if fallocate -l "$sz" "$d/fill.$i" 2>/dev/null; then i=$((i+1)); sz=$(( $(df -k "$d" | tail -1 | awk '{print $4}') * 1024 - keep ));
    else sz=$((sz / 2)); fi
  done
  sync; echo "filled $d in $i files; available now $(df -k "$d" | tail -1 | awk '{print $4}') KiB"; }
'''


def s_diskfull():
    sec = "diskfull"
    warm_up()
    G.guard_load(sec)
    before_int = integrity("diskfull-before")
    before = G.snapshot("diskfull-before")
    # A retained pull: a family pulls an image the machine never had, anonymously, and goes.
    ret_img = G_REG + "/haproxy:3.0-alpine"
    fam = "bt-%s-%s-ret" % (RUN, sec)
    name, tag = split_ref(ret_img)
    st, p = G.call("POST", "/images/create?fromImage=%s&tag=%s" % (urllib.parse.quote(name, safe=""), tag), family=fam, timeout=600)
    G.check(sec, "a family pulls %s anonymously" % ret_img, st, 200, st == 200 and b'"error' not in p)
    prune_family(fam)
    df0 = G.jcall("GET", "/system/df")["LayersSize"]
    G.metric(sec, "layers_size_with_retained", df0, "bytes")

    # --- the cache disk
    cfree, ctotal = disk(G.capacity(), "cache")
    creserve = max(ctotal * 0.05, 2 << 30)
    pol_max = G.caches().get("budget", {}).get("maxBytes") or int(ctotal * 0.85)
    c0 = G.caches()
    stores0 = {(u["scope"], u["unit"]): u.get("bytes") or 0 for u in c0.get("units") or []}

    def ekey(e):  # an eviction record, by its fields (the guest's clock is not the Mac's)
        return tuple(e.get(k) for k in ("unix", "scope", "unit", "bytes", "files", "reason"))

    def new_evictions(c):
        return [e for e in (c.get("evictions") or {}).get("recent") or [] if ekey(e) not in ev0]

    ev0 = {ekey(e) for e in (c0.get("evictions") or {}).get("recent") or []}
    fam_fill = "bt-%s-%s-cfill" % (RUN, sec)
    # A trusted writer fills the disk and keeps running, holding its store,
    # until it is killed: what a runaway job does on a shared rig.
    fill_cid = start_detached(IM.golang, ["sh", "-c", FILL_SH + "mkdir -p $GOMODCACHE/bt-fill && fill $GOMODCACHE/bt-fill 0; echo BT-FILLED; "
                                          "while [ ! -e /tmp/bt-go ]; do sleep 0.2; done"],
                              "bt-%s-%s-cfill" % (RUN, sec), labels={"bt.scn": sec, "io.micropod.cache.scope": "bt-fill", "io.micropod.cache.trust": "trusted"},
                              cache="auto", family=fam_fill)
    out = ""
    t0 = time.time()
    while time.time() - t0 < 900:
        _, raw = G.call("GET", "/containers/%s/logs?stdout=1&stderr=1" % fill_cid, family=fam_fill)
        out = frames(raw)
        if "BT-FILLED" in out or not (inspect(fill_cid, family=fam_fill) or {}).get("State", {}).get("Running"):
            break
        time.sleep(2)
    t_full = time.time()
    G.save("diskfull-cache-fill.txt", out)
    time.sleep(2)
    cfree2, _ = disk(G.capacity(), "cache")
    fill = cfree - cfree2
    G.metric(sec, "cache_free_after_fill", cfree2, "bytes")
    G.check(sec, "a trusted writer filled the cache disk and keeps running (%.1f GiB allocated)" % (fill / 2**30), "%s, %.0f MiB free" % (
        "filled" if "BT-FILLED" in out else "not filled", cfree2 / 2**20), "filled, < 64 MiB free",
            "BT-FILLED" in out and cfree2 < (64 << 20), "evidence/diskfull-cache-fill.txt")
    cap = G.capacity()
    G.check(sec, "the capacity report says the machine is under pressure for the cache disk", cap["headroom"].get("reasons"), "a disk reason, headroom 0",
            cap["headroom"]["containers"] == 0 and any("disk" in r for r in cap["headroom"].get("reasons") or []))
    # The engine's own janitor, with no prune asked for. While the filler's
    # writer holds its store the janitor can free nothing of it: it says so,
    # names who holds the space, and takes nothing of the other projects,
    # which are within their share (before 20261204 it ran every 5 minutes,
    # least recently used first, and spent its 50 units on their stores).
    while True:
        short = (G.caches().get("evictions") or {}).get("shortfall")
        passes = G.metrics().get("cache_janitor_passes") or {}
        if short and any(h.get("scope") == "bt-fill" for h in short.get("held") or []) or time.time() - t_full >= b("diskfull.janitor_s"):
            break
        time.sleep(1)
    G.save("diskfull-cache-shortfall.json", {"shortfall": short, "cache_janitor_passes": passes})
    holder = next((h for h in (short or {}).get("held") or [] if h.get("scope") == "bt-fill"), {})
    G.check(sec, "within %d s of the disk filling the engine's own janitor ran (no prune asked for) and reports what it could not free and who holds it"
            % b("diskfull.janitor_s"),
            "passes %s; holder %s" % (passes, {k: holder.get(k) for k in ("scope", "units", "inUseBytes", "dirtyBytes", "overShareBytes")} if holder else None),
            "a pressure pass; bt-fill holding its store in use", sum((passes or {}).values()) > 0 and (holder.get("inUseBytes") or 0) > 0,
            "evidence/diskfull-cache-shortfall.json")

    # New work with the cache disk full: a writer and a reader of another scope.
    fw = Family(G, sec, 1, IM, "bt-p1", True, WARM, plan=("go", "pnpm", "prune")).run()
    fr = Family(G, sec, 2, IM, "bt-p1", False, WARM, plan=("go", "pnpm", "prune")).run()
    G.save("diskfull-cachefull-jobs.json", [fw.summary(), fr.summary()])
    errs = " ".join(fw.errors + fr.errors)
    G.check(sec, "with the cache disk full a reader of a warm scope still builds", fr.errors or "ok", "ok", fr.ok)
    G.check(sec, "with the cache disk full a writer either builds or fails naming the disk (no space), never a 5xx from the engine",
            fw.errors[:1] or "ok", "ok, or 'no space left on device'", (fw.ok or "no space" in errs) and fw.http5xx == 0)
    G.check(sec, "the engine answers with the cache disk full", G.ping(), True, G.ping())

    def others_evicted(c):
        recent = [e for e in new_evictions(c) if e.get("scope") != "bt-fill"]
        now = {(u["scope"], u["unit"]) for u in c.get("units") or []}
        gone = sorted("%s/%s" % k for k, v in stores0.items() if v > 0 and k[0] != "bt-fill" and not k[0].startswith("bt-%s-" % RUN) and k not in now)
        return recent, gone

    recent, gone = others_evicted(G.caches())
    G.check(sec, "while the filler's writer holds its store, no other project's store is evicted", {"evicted": recent[:8], "gone": gone[:8]} if recent or gone else "none",
            "none", not recent and not gone)

    # The writer goes: its exit (and the crash fence's mark clear) starts a
    # pass, which evicts the filler and nothing else.
    G.call("POST", "/containers/%s/kill" % fill_cid, family=fam_fill)
    G.jcall("POST", "/containers/%s/wait?condition=not-running" % fill_cid, family=fam_fill, timeout=120)
    t_exit = time.time()
    evicted, c = None, {}
    while time.time() - t_exit < b("diskfull.janitor_release_s"):
        c = G.caches()
        evicted = next((e for e in new_evictions(c) if e.get("scope") == "bt-fill" and e.get("unit") == "gomod"), None)
        if evicted and disk(G.capacity(), "cache")[0] >= creserve:
            break
        time.sleep(1)
    after_s = time.time() - t_exit
    G.save("diskfull-cache-janitor-pass.json", {"evicted": evicted, "evictions": c.get("evictions"), "totals": c.get("totals"),
                                                "metrics": {k: v for k, v in G.metrics().items() if k.startswith("cache_evict") or k.startswith("cache_janitor")}})
    cfree_j, _ = disk(G.capacity(), "cache")
    stores_j = (c.get("totals") or {}).get("totalBytes") or 0
    G.metric(sec, "janitor_release_s", round(after_s, 1), "s")
    G.metric(sec, "janitor_freed_bytes", (evicted or {}).get("bytes"), "bytes")
    G.check(sec, "within %d s of the filler's writer exiting the engine's own janitor evicts the filler: the cache disk has its reserve (%.1f GiB) "
            "free and the stores are under the budget (%.1f GiB)" % (b("diskfull.janitor_release_s"), creserve / 2**30, pol_max / 2**30),
            "%s after %.0f s (%s, %.1f GiB); %.1f GiB free, stores %.1f GiB" % (
                "evicted" if evicted else "kept", after_s, (evicted or {}).get("reason"), ((evicted or {}).get("bytes") or 0) / 2**30, cfree_j / 2**30,
                stores_j / 2**30),
            "evicted, >= %.1f GiB free, stores <= budget" % (creserve / 2**30),
            evicted is not None and cfree_j >= creserve and stores_j <= pol_max, "evidence/diskfull-cache-janitor-pass.json")
    rec_ok = bool(evicted) and evicted.get("reason") in ("quota", "pressure") and all(k in evicted for k in ("unix", "scope", "unit", "bytes", "files", "reason"))
    by_reason = G.metrics().get("cache_evictions_by_reason") or {}
    G.check(sec, "the eviction is in evictions.recent (time, scope, unit, bytes, files, reason) and counted in cache_evictions_by_reason",
            {"record": evicted, "by_reason": by_reason}, "a quota or pressure record, counted",
            rec_ok and (by_reason.get(evicted.get("reason")) or {}).get("units", 0) >= 1 if rec_ok else False)
    recent, gone = others_evicted(G.caches())
    G.check(sec, "and no other project's store went", {"evicted": recent[:8], "gone": gone[:8]} if recent or gone else "none", "none", not recent and not gone)
    remove(fill_cid, family=fam_fill)

    # An operator's `micropod cache prune` to the policy's maxBytes, no unit
    # cap, finds the policy met.
    t0 = time.time()
    st, p = G.call("POST", "/micropod/caches/prune", {"maxBytes": pol_max, "maxUnits": 100000, "dryRun": False, "reason": "battle"}, timeout=600)
    res = json.loads(p) if st == 200 else {}
    G.save("diskfull-cache-prune.json", res)
    time.sleep(3)
    cfree3, _ = disk(G.capacity(), "cache")
    G.metric(sec, "cache_prune_freed_bytes", res.get("freedBytes"), "bytes")
    G.check(sec, "a prune to the policy's maxBytes with no unit cap brings the stores under the budget and frees at least the cache disk's reserve",
            "HTTP %d, freed %.1f GiB, stores %.1f GiB (budget %.1f), %.1f GiB free in %.0f s" % (
                st, (res.get("freedBytes") or 0) / 2**30, (res.get("afterBytes") or 0) / 2**30, pol_max / 2**30, cfree3 / 2**30, time.time() - t0),
            "stores <= budget, >= %.1f GiB free" % (creserve / 2**30),
            st == 200 and (res.get("afterBytes") or 1 << 62) <= pol_max and cfree3 >= creserve, "evidence/diskfull-cache-prune.json")
    for s in ("bt-p1",):
        f = Family(G, sec, 3, IM, s, False, WARM, plan=("go", "pnpm", "prune")).run()
        G.check(sec, "after the eviction a reader of %s builds" % s, f.errors or "ok", "ok", f.ok)
        f = Family(G, sec, 4, IM, s, True, WARM, plan=("go", "pnpm", "prune")).run()
        G.check(sec, "after the eviction a writer of %s builds" % s, f.errors or "ok", "ok", f.ok)
    prune_family(fam_fill)

    # --- the OS disk
    svc = start_detached(IM.redis, ["redis-server", "--save", "", "--appendonly", "no"], "bt-%s-%s-svc" % (RUN, sec), labels={"bt.scn": sec}, memory=256 << 20)
    vol1, vol2 = "bt-%s-osfill1" % RUN, "bt-%s-osfill2" % RUN
    for v in (vol1, vol2):
        G.jcall("POST", "/volumes/create", {"Name": v, "Labels": {"bt.run": RUN, "bt.scn": sec}}, want=(201,))
    ofree, ototal = disk(G.capacity(), "os")
    reserve = max(ototal * 0.05, 2 << 30)
    # Stage A: between the reserve and twice the reserve, where retained pulls go.
    target = int(1.5 * reserve)
    off = console_offset()
    code, out, _ = run_container(IM.alpine, ["sh", "-c", FILL_SH + "fill /v %d" % target], binds=[vol1 + ":/v"], labels={"bt.scn": sec}, timeout=600)
    G.save("diskfull-os-fill-A.txt", out)
    t0 = time.time()
    released = None
    while time.time() - t0 < b("diskfull.release_s"):
        text, off2 = console_since(off)
        if "retained pulls: the OS disk is short of space: released" in text:
            released = time.time() - t0
            break
        time.sleep(2)
    G.save("diskfull-console-A.txt", console_since(off)[0][-20000:])
    df1 = G.jcall("GET", "/system/df")["LayersSize"]
    G.metric(sec, "retained_release_s", released, "s")
    G.metric(sec, "layers_size_after_release", df1, "bytes")
    G.check(sec, "with the OS disk short (%.1f GiB free, under twice the reserve) the retained pulls are released within %d s" % (
        disk(G.capacity(), "os")[0] / 2**30, b("diskfull.release_s")), "%s; LayersSize %.0f -> %.0f MiB" % (
        "released after %.0f s" % released if released is not None else "no release logged", df0 / 2**20, df1 / 2**20), "released, LayersSize smaller",
        released is not None and df1 < df0, "evidence/diskfull-console-A.txt")
    # Stage B: the rest of the disk.
    code, out, _ = run_container(IM.alpine, ["sh", "-c", FILL_SH + "fill /v 0"], binds=[vol2 + ":/v"], labels={"bt.scn": sec}, timeout=600)
    G.save("diskfull-os-fill-B.txt", out)
    time.sleep(2)
    ofree2, _ = disk(G.capacity(), "os")
    G.metric(sec, "os_free_full", ofree2, "bytes")
    cap = G.capacity()
    G.check(sec, "the OS disk is full (%.0f MiB free) and the capacity report says so" % (ofree2 / 2**20), cap["headroom"].get("reasons"), "a disk reason, headroom 0",
            ofree2 < (256 << 20) and cap["headroom"]["containers"] == 0 and any("disk" in r for r in cap["headroom"].get("reasons") or []))
    attempts = []
    m0 = G.metrics()

    def attempt(what, fn):
        try:
            st, p = fn()
            attempts.append({"what": what, "status": st, "body": p[:400].decode(errors="replace") if isinstance(p, bytes) else str(p)[:400]})
        except Exception as e:  # noqa: BLE001
            attempts.append({"what": what, "status": None, "body": "%s: %s" % (type(e).__name__, e)})
        return attempts[-1]

    made = []

    def create_start():
        st, p = G.call("POST", "/containers/create?name=bt-%s-full-c" % RUN, {"Image": IM.alpine, "Cmd": ["sh", "-c", "echo hello > /x && cat /x"], "Labels": {"bt.run": RUN, "bt.scn": sec}})
        if st != 201:
            return st, p
        cid = json.loads(p)["Id"]
        made.append(cid)
        st, p = G.call("POST", "/containers/%s/start" % cid)
        if st not in (204, 304):
            return st, p
        w = G.jcall("POST", "/containers/%s/wait" % cid, timeout=120)
        return (200 if w.get("StatusCode") == 0 else 590 + 0 * w.get("StatusCode", 0)), json.dumps(w).encode()

    attempt("create+start+write", create_start)
    attempt("family pull of a new image", lambda: G.call("POST", "/images/create?fromImage=%s&tag=2-alpine" % urllib.parse.quote(G_REG + "/caddy", safe=""),
                                                          family="bt-%s-%s-fullpull" % (RUN, sec), timeout=300))
    attempt("volume create", lambda: G.call("POST", "/volumes/create", {"Name": "bt-%s-fullvol" % RUN, "Labels": {"bt.run": RUN, "bt.scn": sec}}))
    attempt("network create", lambda: G.call("POST", "/networks/create", {"Name": "bt-%s-fullnet" % RUN, "Labels": {"bt.run": RUN, "bt.scn": sec}}))
    G.save("diskfull-osfull-attempts.json", attempts)
    m1 = G.metrics()
    unclear = []
    for a in attempts:
        st = a["status"]
        if st is None:
            unclear.append("%s: no answer (%s)" % (a["what"], a["body"][:120]))
        elif st >= 400 or (a["what"].startswith("family pull") and '"error' in a["body"]):
            if not re.search(r"no space|disk|ENOSPC|full", a["body"], re.I):
                unclear.append("%s: HTTP %s %s" % (a["what"], st, a["body"][:160]))
    G.check(sec, "work refused on a full OS disk is refused with an error that names the disk (no space left / disk)", unclear or [(a["what"], a["status"]) for a in attempts],
            "every refusal names the disk", not unclear, "evidence/diskfull-osfull-attempts.json")
    G.metric(sec, "osfull_engine_5xx", m1["api"]["errors_5xx"] - m0["api"]["errors_5xx"])
    G.check(sec, "the engine answers _ping with the OS disk full", G.ping(), True, G.ping())
    info = inspect(svc)
    G.check(sec, "a service that was running before the disk filled is still running", info and info["State"]["Status"], "running", bool(info) and info["State"]["Running"])
    for cid in made:
        info = inspect(cid)
        G.check(sec, "a create the engine acknowledged on the full disk is a whole record (inspect answers)", info and info["State"]["Status"], "a state", info is not None)
    facts = G.guest_facts()
    if facts is not None:
        G.check(sec, "the guest kernel logged no ext4 error or journal abort", facts.get("ext4_errors"), 0, facts.get("ext4_errors") == 0)
    # Stage C: the space comes back.
    for v in (vol1, vol2):
        st, p = G.call("DELETE", "/volumes/" + v, timeout=300)
        G.check(sec, "the filler volume %s is removed" % v, st, 204, st == 204)
    for cid in made:
        remove(cid)
    G.call("DELETE", "/volumes/bt-%s-fullvol" % RUN)
    G.call("DELETE", "/networks/bt-%s-fullnet" % RUN)
    prune_family("bt-%s-%s-fullpull" % (RUN, sec))
    time.sleep(3)
    ofree3, _ = disk(G.capacity(), "os")
    G.check(sec, "the OS disk's space is back", "%.1f GiB free" % (ofree3 / 2**30), ">= %.1f GiB" % (disk(before, "os")[0] * 0.8 / 2**30),
            ofree3 >= disk(before, "os")[0] * 0.8)
    fams = families(sec, 4, start=10)
    run_families(fams)
    G.check(sec, "after the space is back, 4 job families succeed", [f.errors[:1] for f in fams if not f.ok] or "all ok", "all ok", all(f.ok for f in fams))
    remove(svc)
    after_int = integrity("diskfull-after")
    compare_integrity(sec, before_int, after_int, "after both disks were full", store_may_go=True)
    settle(before, 60)
    after = G.snapshot("diskfull-after")
    sb, sa = pg(before, "shims", "count"), pg(after, "shims", "count")
    G.check(sec, "no pod or shim is left behind by the starts refused on the full disk (containerd-shim count %s -> %s)" % (sb, sa), sa, "<= %s" % sb,
            sa is not None and sb is not None and sa <= sb)
    gb, ga = before.get("guest") or {}, after.get("guest") or {}
    if gb and ga:
        G.check(sec, "containerd holds no more snapshots than before (%s -> %s)" % (gb.get("snapshots"), ga.get("snapshots")), ga.get("snapshots"),
                "<= %s" % gb.get("snapshots"), ga.get("snapshots", 1 << 30) <= gb.get("snapshots", 0))
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the scenario is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 5 memory
def probe_windows(cid):
    _, raw = G.call("GET", "/containers/%s/logs?stdout=1&stderr=1&timestamps=0" % cid)
    out = []
    for line in frames(raw).splitlines():
        m = re.match(r"(\d\d:\d\d:\d\d) probe n=(\d+) p50=([\d.]+) p95=([\d.]+) max=([\d.]+) ms", line)
        if m:
            out.append({"t": m.group(1), "n": int(m.group(2)), "p50": float(m.group(3)), "p95": float(m.group(4)), "max": float(m.group(5))})
    return out


def utc_hms(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%H:%M:%S")


def s_memory():
    sec = "memory"
    G.guard_load(sec)
    G.snapshot("memory-before")
    binds = [os.path.join(WS, "bin") + ":/x:ro"]
    # (a) over its limit
    t0 = time.time()
    code, out, state = run_container(IM.alpine, ["tail", "/dev/zero"], memory=64 << 20, labels={"bt.scn": sec}, timeout=120)
    took = time.time() - t0
    G.metric(sec, "a.oom_s", took, "s")
    G.check(sec, "(a) a container over its 64 MiB limit is OOM-killed: OOMKilled true, exit 137, within %d s" % b("memory.oom_s"),
            "OOMKilled=%s exit=%s in %.1f s" % (state.get("OOMKilled"), code, took), "OOMKilled=True exit=137",
            state.get("OOMKilled") is True and code == 137 and took <= b("memory.oom_s"))
    # (b) the reclaim-thrash reproducer beside a neighbour
    m0 = G.metrics()
    probe = start_detached(IM.alpine, ["/x/thrash", "-probe", "-dir", "/tmp/p"], "bt-%s-memory-probe" % RUN, labels={"bt.scn": sec}, binds=binds)
    time.sleep(32)
    t_repro = time.time()
    repro = start_detached(IM.alpine, ["/x/thrash", "-anon", "460", "-files", "56", "-threads", "16", "-dir", "/data"], "bt-%s-memory-repro" % RUN,
                           labels={"bt.scn": sec}, binds=binds, memory=512 << 20)
    runs = []
    killed_at = None
    while time.time() - t_repro < 240:
        s = time.time()
        code, _, _ = run_container(IM.alpine, ["true"], labels={"bt.scn": sec}, timeout=60)
        runs.append({"t": s - t_repro, "s": time.time() - s, "exit": code})
        info = inspect(repro)
        if info and not info["State"]["Running"]:
            killed_at = time.time() - t_repro
            break
        time.sleep(6)
    info = inspect(repro) or {"State": {}}
    rs = info["State"]
    _, raw = G.call("GET", "/containers/%s/logs?stdout=1&stderr=1" % repro)
    G.save("memory-repro.txt", "state: %s\n\n%s" % (json.dumps(rs, indent=1), frames(raw)[-6000:]))
    m1 = G.metrics()
    kills = m1.get("memory_pressure_kills_total", 0) - m0.get("memory_pressure_kills_total", 0)
    lo, hi = b("memory.pressure_kill_s")
    G.metric(sec, "b.killed_after_s", killed_at, "s")
    G.metric(sec, "b.memory_pressure_kills", kills)
    G.check(sec, "(b) the reclaim-thrash reproducer is killed by the pressure rule %d-%d s after its start" % (lo, hi),
            "%s" % ("%.0f s" % killed_at if killed_at is not None else "still running after 240 s"), "%d-%d s" % (lo, hi),
            killed_at is not None and lo <= killed_at <= hi, "evidence/memory-repro.txt")
    G.check(sec, "(b) its State: OOMKilled true, exit 137, the reason in State.Error", "OOMKilled=%s exit=%s error=%r" % (rs.get("OOMKilled"), rs.get("ExitCode"), (rs.get("Error") or "")[:160]),
            "OOMKilled=True exit=137 error~'sustained memory pressure'",
            rs.get("OOMKilled") is True and rs.get("ExitCode") == 137 and "sustained memory pressure" in (rs.get("Error") or ""))
    G.check(sec, "(b) memory_pressure_kills_total +1", kills, 1, kills == 1)
    time.sleep(32)
    wins = probe_windows(probe)
    G.save("memory-probe.json", {"windows": wins, "repro_start_utc": utc_hms(t_repro), "killed_after_s": killed_at, "docker_runs": runs})
    t_kill = t_repro + (killed_at or 240)

    def window_of(w):
        return w["t"]
    pre = [w for w in wins if w["t"] < utc_hms(t_repro)]
    dur = [w for w in wins if utc_hms(t_repro + 10) <= w["t"] <= utc_hms(t_kill)]
    post = [w for w in wins if w["t"] > utc_hms(t_kill + 10)]
    base = pct([w["p95"] for w in pre], 50) or 0
    worst = max([w["p95"] for w in dur], default=None)
    after = pct([w["p95"] for w in post], 50)
    G.metric(sec, "b.neighbour_p95_before_ms", base, "ms")
    G.metric(sec, "b.neighbour_p95_during_max_ms", worst, "ms")
    G.metric(sec, "b.neighbour_max_during_ms", max([w["max"] for w in dur], default=None), "ms")
    G.metric(sec, "b.neighbour_p95_after_ms", after, "ms")
    G.check(sec, "(b) the neighbour's p95 stays within %d ms in every window while the reproducer runs" % b("memory.neighbour_p95_ms"),
            "worst %s ms (before %.1f)" % (worst, base), "<= %d ms" % b("memory.neighbour_p95_ms"), worst is not None and worst <= b("memory.neighbour_p95_ms"),
            "evidence/memory-probe.json")
    G.check(sec, "(b) after the kill the neighbour is back (p95 <= %.0fx before + 5 ms)" % b("memory.neighbour_after_ratio"),
            "%s ms" % after, "<= %.1f ms" % (base * b("memory.neighbour_after_ratio") + 5), after is not None and after <= base * b("memory.neighbour_after_ratio") + 5)
    worst_run = max([r["s"] for r in runs], default=None)
    G.metric(sec, "b.docker_run_max_s", worst_run, "s")
    G.check(sec, "(b) `docker run --rm alpine true` beside it stays within %.0f s" % b("memory.docker_run_s"), "max %.2f s over %d runs" % (worst_run or -1, len(runs)),
            "<= %.1f s" % b("memory.docker_run_s"), worst_run is not None and worst_run <= b("memory.docker_run_s") and all(r["exit"] == 0 for r in runs))
    remove(repro)
    remove(probe)
    # (c) a legitimately heavy build at its limit
    G.guard_load(sec)
    m0 = G.metrics()
    t0 = time.time()
    code, out, state = run_container(IM.golang, ["sh", "-c", "s=$(date +%s); go build -a -o /dev/null std cmd; rc=$?; echo \"build-exit $rc in $(( $(date +%s)-s )) s\"; "
                                                             "echo \"peak $(( $(cat /sys/fs/cgroup/memory.peak) / 1048576 )) MiB\"; grep -E '^(max|oom|oom_kill) ' /sys/fs/cgroup/memory.events | tr '\\n' ' '; exit $rc"],
                                     memory=2560 << 20, labels={"bt.scn": sec}, env=["GOFLAGS=-buildvcs=false", "GOCACHE=/tmp/gocache"], timeout=900)  # guard:guest (the golang container's env)
    took = time.time() - t0
    m1 = G.metrics()
    kills = m1.get("memory_pressure_kills_total", 0) - m0.get("memory_pressure_kills_total", 0)
    G.save("memory-heavy-build.txt", "exit %s in %.0f s\n%s\n%s" % (code, took, json.dumps(state), out[-3000:]))
    ev = re.search(r"max (\d+)", out)
    G.metric(sec, "c.build_s", took, "s")
    G.metric(sec, "c.max_events", int(ev.group(1)) if ev else None)
    G.check(sec, "(c) a cold `go build -a std cmd` at a 2.5 GiB limit builds and is not killed (exit 0, OOMKilled false, no pressure kill)",
            "exit %s OOMKilled=%s kills+%d in %.0f s; %s" % (code, state.get("OOMKilled"), kills, took, out.strip().splitlines()[-1][:120] if out.strip() else ""),
            "exit 0, not killed", code == 0 and not state.get("OOMKilled") and kills == 0, "evidence/memory-heavy-build.txt")
    G.snapshot("memory-after")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the scenario is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 6 stats
FIVE_XX = []  # (route, status, body) of every 5xx a poll saw, as evidence


def note_5xx(route, st, p):
    if isinstance(st, int) and st >= 500 and len(FIVE_XX) < 200:
        FIVE_XX.append({"t": time.time(), "route": route, "status": st, "body": p[:300].decode(errors="replace")})


def stats_once(cid):
    try:
        st, p = G.call("GET", "/containers/%s/stats?stream=false" % cid, timeout=30)
        note_5xx("stats", st, p)
        return st
    except Exception as e:  # noqa: BLE001
        return "exc:" + type(e).__name__


def s_stats():
    sec = "stats"
    G.guard_load(sec)
    G.snapshot("stats-before")
    lb = {"bt.scn": sec}
    created = G.jcall("POST", "/containers/create?name=bt-%s-st-created" % RUN, {"Image": IM.alpine, "Cmd": ["sleep", "60"], "Labels": dict(lb, **{"bt.run": RUN})}, want=(201,))["Id"]
    running = start_detached(IM.alpine, ["sleep", "120"], "bt-%s-st-running" % RUN, labels=lb)
    exited = start_detached(IM.alpine, ["true"], "bt-%s-st-exited" % RUN, labels=lb)
    G.jcall("POST", "/containers/%s/wait" % exited)
    removed = G.jcall("POST", "/containers/create?name=bt-%s-st-removed" % RUN, {"Image": IM.alpine, "Cmd": ["true"], "Labels": dict(lb, **{"bt.run": RUN})}, want=(201,))["Id"]
    G.call("DELETE", "/containers/%s" % removed)
    got = [stats_once(c) for c in (created, running, exited, removed)]
    G.check(sec, "stats of a created, a running, an exited and a removed container answer 200/200/200/404", got, [200, 200, 200, 404], got == [200, 200, 200, 404])
    # docker inspect without --type walks container, image, network, volume
    # and plugin, and says "No such object" only when each answers 404.
    if not os.environ.get("DOCKER_HOST", "").endswith(ROOT + "/run/docker.sock"):
        raise RuntimeError("refusing the docker CLI: DOCKER_HOST is %r" % os.environ.get("DOCKER_HOST"))
    seen = []
    for ref in (removed, "bt-%s-nosuch" % RUN):
        p = subprocess.run([os.environ["GATE_DOCKER_BIN"], "inspect", ref], capture_output=True, text=True, timeout=60)
        seen.append((p.returncode, (p.stderr.strip().splitlines() or [""])[-1][:160]))
    G.check(sec, "docker inspect (no --type) of a removed container and of a name never used: \"No such object\", exit 1, not an engine error",
            seen, "exit 1, no such object", all(rc == 1 and "no such object" in err.lower() for rc, err in seen))
    oneshot = []
    for c in (created, running, exited, removed):
        st, _ = G.call("GET", "/containers/%s/stats?stream=false&one-shot=true" % c)
        oneshot.append(st)
    G.check(sec, "the same with one-shot=true", oneshot, [200, 200, 200, 404], oneshot == [200, 200, 200, 404])
    st, p = G.call("GET", "/containers/%s/stats?stream=false" % running)
    try:
        d = json.loads(p)
        sane = d.get("memory_stats", {}).get("usage", 0) > 0 and d.get("cpu_stats", {}).get("cpu_usage", {}).get("total_usage", 0) > 0
    except ValueError:
        sane = False
    G.check(sec, "a running container's sample has memory usage and CPU usage", sane, True, sane)
    for c in (created, running, exited):
        remove(c)
    # A stream across the exit.
    cid = start_detached(IM.alpine, ["sh", "-c", "sleep 4"], "bt-%s-st-stream" % RUN, labels=lb)
    c = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    c.settimeout(30)
    c.connect(G.sock)
    c.sendall(("GET /v1.47/containers/%s/stats?stream=true HTTP/1.1\r\nHost: d\r\n\r\n" % cid).encode())
    t0 = time.time()
    buf = b""
    clean, err = False, ""
    try:
        while time.time() - t0 < 30:
            chunk = c.recv(65536)
            if not chunk:
                clean = True
                break
            buf += chunk
            if buf.endswith(b"0\r\n\r\n"):
                clean = True
                break
    except socket.timeout:
        err = "timeout"
    except OSError as e:
        err = str(e)
    finally:
        c.close()
    took = time.time() - t0
    head, _, body = buf.partition(b"\r\n\r\n")
    objs = [l for l in re.split(rb"\r\n[0-9a-f]+\r\n|\n", body) if l.strip().startswith(b"{")]
    status = head.split(b" ")[1].decode() if head.startswith(b"HTTP/") else "?"
    G.save("stats-stream.txt", buf[:20000].decode(errors="replace"))
    G.metric(sec, "stream_samples", len(objs))
    G.metric(sec, "stream_end_s", took, "s")
    G.check(sec, "a stats stream across the container's exit answers 200, delivers samples and ends cleanly within 10 s of the exit",
            "HTTP %s, %d samples, %s after %.1f s" % (status, len(objs), "clean end" if clean else "no end: " + err, took), "200, >0 samples, clean end <= 14 s",
            status == "200" and len(objs) > 0 and clean and took <= 14, "evidence/stats-stream.txt")
    remove(cid)
    # Short containers polled every 100 ms.
    m0 = G.metrics()
    ids, lock, stop = [], threading.Lock(), threading.Event()
    counts = {}

    def poll():
        while not stop.is_set():
            t = time.time()
            with lock:
                cur = list(ids[-24:])
            for cid in cur:
                st = stats_once(cid)
                counts[st] = counts.get(st, 0) + 1
                for path in ("/containers/%s/json" % cid, "/containers/%s/top" % cid):
                    try:
                        s2, p2 = G.call("GET", path, timeout=30)
                        note_5xx(path.split("/")[-1], s2, p2)
                    except Exception as e:  # noqa: BLE001
                        s2 = "exc:" + type(e).__name__
                    counts["%s %s" % (path.split("/")[-1], s2)] = counts.get("%s %s" % (path.split("/")[-1], s2), 0) + 1
            try:
                s3, _ = G.call("GET", "/containers/json?all=1", timeout=30)
                counts["list %s" % s3] = counts.get("list %s" % s3, 0) + 1
            except Exception:  # noqa: BLE001
                counts["list exc"] = counts.get("list exc", 0) + 1
            time.sleep(max(0, 0.1 - (time.time() - t)))

    def shorts(k, n):
        for i in range(n):
            name = "bt-%s-st-short-%d-%d" % (RUN, k, i)
            try:
                cid = G.jcall("POST", "/containers/create?name=" + name, {"Image": IM.alpine, "Cmd": ["sh", "-c", "sleep %.1f" % random.uniform(0.1, 1.5)],
                                                                          "Labels": {"bt.run": RUN, "bt.scn": sec}}, want=(201,))["Id"]
                with lock:
                    ids.append(cid)
                time.sleep(random.uniform(0, 0.3))
                G.call("POST", "/containers/%s/start" % cid)
                G.jcall("POST", "/containers/%s/wait" % cid, timeout=60)
                time.sleep(random.uniform(0, 0.3))
                G.call("DELETE", "/containers/%s" % cid)
            except Exception as e:  # noqa: BLE001
                counts["driver exc"] = counts.get("driver exc", 0) + 1
                FIVE_XX.append({"t": time.time(), "route": "driver", "status": None, "body": str(e)[:300]})

    pollers = [threading.Thread(target=poll, daemon=True) for _ in range(2)]
    for p in pollers:
        p.start()
    n = 10 if QUICK else 30
    workers = [threading.Thread(target=shorts, args=(k, n)) for k in range(4)]
    for w in workers:
        w.start()
    for w in workers:
        w.join()
    time.sleep(1)
    stop.set()
    for p in pollers:
        p.join()
    m1 = G.metrics()
    G.save("stats-poll-counts.json", {"counts": {str(k): v for k, v in counts.items()}, "five_xx": FIVE_XX})
    client5 = sum(v for k, v in counts.items() if re.search(r"(^| )5\d\d$", str(k)) or str(k).startswith("exc") or "exc" in str(k))
    api5 = m1["api"]["errors_5xx"] - m0["api"]["errors_5xx"]
    stats_by = {k: v for k, v in counts.items() if isinstance(k, int)}
    G.metric(sec, "poll_requests", sum(v for v in counts.values() if isinstance(v, int)))
    for k, v in sorted(counts.items(), key=lambda kv: str(kv[0])):
        G.metric(sec, "poll %s" % k, v)
    G.check(sec, "polling %d short containers every 100 ms (stats, inspect, top, list): no 5xx and no failed request (client %d, engine %d)" % (4 * n, client5, api5),
            {str(k): v for k, v in counts.items()}, "no 5xx", client5 == 0 and api5 == 0 and counts.get("driver exc", 0) == 0, "evidence/stats-poll-counts.json")
    G.check(sec, "stats of those containers answered only 200 or 404", stats_by, "200/404 only", set(stats_by) <= {200, 404})
    G.snapshot("stats-after")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the scenario is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 7 pulls
def registry_size(ref, arch="arm64"):
    """Compressed size (config + layers) of a ref's linux/<arch> image, asked
    of the registry from the Mac."""
    name, tag = split_ref(ref)
    host, _, repo = name.partition("/")
    acc = ", ".join(["application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json",
                     "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"])

    def get(path):
        req = urllib.request.Request("https://%s/v2/%s/%s" % (host, repo, path), headers={"Accept": acc, "User-Agent": "battle-gate"})
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.loads(r.read())
    m = get("manifests/" + tag)
    if "manifests" in m:
        d = next(x for x in m["manifests"] if x.get("platform", {}).get("architecture") == arch and x["platform"].get("os") == "linux")
        m = get("manifests/" + d["digest"])
    return m["config"]["size"] + sum(l["size"] for l in m["layers"])


def pull_as(fam, ref, platform=None):
    name, tag = split_ref(ref)
    q = "fromImage=%s&tag=%s" % (urllib.parse.quote(name, safe=""), tag)
    if platform:
        q += "&platform=" + platform
    t0 = time.time()
    try:
        st, p = G.call("POST", "/images/create?" + q, family=fam, timeout=900)
    except Exception as e:  # noqa: BLE001
        return {"family": fam, "ref": ref, "status": None, "error": str(e), "s": time.time() - t0}
    errs = [l for l in p.decode(errors="replace").splitlines() if '"error' in l]
    return {"family": fam, "ref": ref, "status": st, "error": errs[0][:300] if errs else None, "s": time.time() - t0}


def prune_create_race(sec, rounds=3, pruned=24, creators=8):
    """Families that pulled an image are pruned while other families that
    pulled it too create containers from it. CRI resolves an image by its
    first cached name, which can be a pruned family's for a moment after the
    prune removed it; a create must not fail for that ("failed to get image
    from containerd ...: image micropod.invalid/<another family>/...: not
    found", once in 2376 job families in the soak)."""
    img = IM.redis
    name, tag = split_ref(img)
    q = "/images/create?fromImage=%s&tag=%s" % (urllib.parse.quote(name, safe=""), tag)
    fails, creates = [], 0
    for r in range(rounds):
        gone = ["bt-%s-%s-race%d-p%02d" % (RUN, sec, r, i) for i in range(pruned)]
        stay = ["bt-%s-%s-race%d-c%02d" % (RUN, sec, r, i) for i in range(creators)]
        with concurrent.futures.ThreadPoolExecutor(16) as ex:
            list(ex.map(lambda f: G.call("POST", q, family=f, timeout=300), gone + stay))
        stop = threading.Event()
        lock = threading.Lock()

        def creator(f):
            nonlocal creates
            while not stop.is_set():
                st, p = G.call("POST", "/containers/create", {"Image": img, "Cmd": ["true"], "Labels": {"bt.run": RUN, "bt.scn": sec}}, family=f)
                with lock:
                    creates += 1
                    if st != 201:
                        fails.append("%s: HTTP %d %s" % (f, st, p[:240].decode(errors="replace")))
                if st == 201:
                    G.call("DELETE", "/containers/%s?force=1" % json.loads(p)["Id"], family=f)
        th = [threading.Thread(target=creator, args=(f,), daemon=True) for f in stay]
        for t in th:
            t.start()
        for f in gone:
            prune_family(f)
        time.sleep(0.5)
        stop.set()
        for t in th:
            t.join()
        for f in stay:
            prune_family(f)
    G.save("pulls-prune-create-race.json", {"creates": creates, "failures": fails})
    G.metric(sec, "race.creates", creates)
    G.metric(sec, "race.failures", len(fails))
    G.check(sec, "%d creates of %s beside %d other families' prunes of their names for it: none fails" % (creates, img.rsplit("/", 1)[-1], rounds * pruned),
            fails[:2] or "0 failed", "0 failed", not fails and creates > 0, "evidence/pulls-prune-create-race.json")


def s_pulls():
    sec = "pulls"
    G.guard_load(sec)
    G.snapshot("pulls-before")
    same = G_REG + "/python:3.12-alpine"
    mix = [(G_REG + "/busybox:1.36.1", None), (G_REG + "/nginx:1.27-alpine", None), (G_REG + "/memcached:1.6-alpine", None),
           (G_REG + "/alpine:3.19", "linux/amd64")]
    sizes = {same: registry_size(same)}
    for ref, plat in mix:
        sizes[ref] = registry_size(ref, "amd64" if plat else "arm64")
    G.save("pulls-sizes.json", sizes)
    batches = [("same32", [(same, None)] * 32), ("mix16", [m for m in mix for _ in range(4)])]
    fams_all = []
    off = console_offset()
    for bname, refs in batches:
        rx0 = tel(RX)
        fams = ["bt-%s-%s-%s-%02d" % (RUN, sec, bname, i) for i in range(len(refs))]
        fams_all += fams
        t0 = time.time()
        with concurrent.futures.ThreadPoolExecutor(len(refs)) as ex:
            res = list(ex.map(lambda a: pull_as(*a), [(f, r, p) for f, (r, p) in zip(fams, refs)]))
        wall = time.time() - t0
        rx = tel(RX) - rx0
        G.save("pulls-%s.json" % bname, res)
        want = sum(sizes[r] for r in set(r for r, _ in refs))
        bad = [r for r in res if r["status"] != 200 or r["error"]]
        G.metric(sec, bname + ".wall_s", wall, "s")
        G.metric(sec, bname + ".pull_p95_s", pct([r["s"] for r in res], 95), "s")
        G.metric(sec, bname + ".rx_bytes", rx, "bytes")
        G.metric(sec, bname + ".image_bytes", want, "bytes")
        G.metric(sec, bname + ".rx_ratio", rx / want if want else None)
        G.check(sec, "%s: %d family pulls at once, none failed" % (bname, len(refs)), [(r["ref"], r["status"], r["error"]) for r in bad] or "none failed", "none failed",
                not bad, "evidence/pulls-%s.json" % bname)
        lim = want * b("pulls.bytes_ratio") + BOUNDS["pulls.bytes_ratio"]["plus_mib"] * 2**20
        G.check(sec, "%s: each blob fetched once: the VMM received %.1f MiB for %.1f MiB of images" % (bname, rx / 2**20, want / 2**20),
                "%.2fx" % (rx / want), "<= %.2fx + %d MiB" % (b("pulls.bytes_ratio"), BOUNDS["pulls.bytes_ratio"]["plus_mib"]), rx <= lim)
    keep_errs = [l for l in console_since(off)[0].splitlines() if "keep its content for the next job" in l]
    G.save("pulls-retention-errors.txt", "\n".join(keep_errs))
    G.metric(sec, "retention_errors", len(keep_errs))
    G.check(sec, "every anonymous family pull's content is kept for the next job without an error (engine log)", "%d errors%s" % (
        len(keep_errs), (": " + keep_errs[0][-160:]) if keep_errs else ""), "0 errors", not keep_errs, "evidence/pulls-retention-errors.txt")
    # The images run for their families.
    code, out, _ = run_container(same, ["python3", "-c", "print('py', 6*7)"], family=fams_all[0], labels={"bt.scn": sec})
    G.check(sec, "a family runs the image it pulled", "exit %s %s" % (code, out.strip()[:40]), "exit 0 py 42", code == 0 and "py 42" in out)
    amd = [f for f in fams_all if "mix16" in f][-1]
    code, out, _ = run_container(G_REG + "/alpine:3.19", ["uname", "-m"], family=amd, labels={"bt.scn": sec}, platform="linux/amd64")
    G.check(sec, "the linux/amd64 image runs, emulated, for its family", "exit %s %s" % (code, out.strip()), "exit 0 x86_64", code == 0 and "x86_64" in out)
    for f in fams_all:
        d = prune_family(f)
        if d.get("errors") or d.get("remaining"):
            G.check(sec, "the prune of %s" % f, d, "no errors", False)
    df = G.jcall("GET", "/system/df")
    G.metric(sec, "layers_size_after_prune", df.get("LayersSize"), "bytes")
    # A second family reuses the pull the pruned ones left.
    rx0 = tel(RX)
    fam = "bt-%s-%s-reuse" % (RUN, sec)
    r = pull_as(fam, same)
    rx = tel(RX) - rx0
    G.metric(sec, "reuse.rx_bytes", rx, "bytes")
    G.metric(sec, "reuse.pull_s", r["s"], "s")
    G.check(sec, "after every family that pulled it is pruned, the next family's pull of %s fetches no blob again (%.2f MiB of %.1f MiB, in %.1f s)" % (
        same.rsplit("/", 1)[-1], rx / 2**20, sizes[same] / 2**20, r["s"]), "%.3fx" % (rx / sizes[same]), "<= %.2fx" % b("pulls.reuse_ratio"),
        r["status"] == 200 and not r["error"] and rx <= sizes[same] * b("pulls.reuse_ratio"))
    code, out, _ = run_container(same, ["python3", "-c", "print('py', 6*7)"], family=fam, labels={"bt.scn": sec})
    G.check(sec, "and the reused image runs", "exit %s" % code, "exit 0", code == 0)
    prune_family(fam)
    prune_create_race(sec)
    G.snapshot("pulls-after")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "no family of the pulls is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 8 trust
UNTRUSTED_JOB = r'''
# refused: a non-zero exit, or an answer that names the object as missing
# (`docker rm -f` exits 0 on "no such container", as the docker CLI ignores
# not-found under --force).
t() { label=$1; shift; if "$@" >/tmp/o 2>&1 && ! grep -qiE 'no such|not found' /tmp/o; then echo "RESULT $label ok $(tr '\n' ' ' </tmp/o | cut -c1-200)"; else echo "RESULT $label refused $(tr '\n' ' ' </tmp/o | cut -c1-200)"; fi; }
echo "LIST_PS $(docker ps -a --format '{{.Names}}' | tr '\n' ' ')"
echo "LIST_IMAGES $(docker images --format '{{.Repository}}:{{.Tag}}' | tr '\n' ' ')"
echo "LIST_VOLUMES $(docker volume ls -q | tr '\n' ' ')"
echo "LIST_NETWORKS $(docker network ls --format '{{.Name}}' | tr '\n' ' ')"
t inspect_container docker inspect "$T_CID"
t inspect_container_name docker inspect "$T_NAME"
t rm_container docker rm -f "$T_CID"
t stop_container docker stop "$T_NAME"
t exec_container docker exec "$T_NAME" true
t image_inspect docker image inspect "$T_IMAGE"
t image_rmi docker rmi "$T_IMAGE"
t machine_rmi docker rmi "$M_IMAGE"
t volume_inspect docker volume inspect "$T_VOL"
t volume_rm docker volume rm "$T_VOL"
t network_rm docker network rm "$T_NET"
t run_t_volume docker run --rm -v "$T_VOL":/v "$M_IMAGE" ls /v
t system_prune docker system prune -af --volumes
printf 'GET /micropod/caches HTTP/1.0\r\nHost: d\r\n\r\n' | docker system dial-stdio 2>/dev/null | head -1 | sed 's/^/ENGINE_ROUTE /'
printf 'POST /micropod/caches/prune HTTP/1.0\r\nHost: d\r\nContent-Length: 2\r\n\r\n{}' | docker system dial-stdio 2>/dev/null | head -1 | sed 's/^/ENGINE_PRUNE /'
touch /micropod/cache/gomod/untrusted-was-here 2>/dev/null && echo "CACHE_WRITE view-accepted" || echo "CACHE_WRITE refused"
echo tampered > /micropod/cache/gomod/trusted-marker 2>/dev/null && echo "CACHE_TAMPER view-accepted" || echo "CACHE_TAMPER refused"
docker run --rm --label io.micropod.cache=auto --label io.micropod.cache.scope="$SCOPE" --label io.micropod.cache.trust=trusted "$M_IMAGE" \
  sh -c 'touch /micropod/cache/gomod/child-was-here && echo "CHILD_WRITE view-accepted" || echo "CHILD_WRITE refused"; cat /micropod/cache/gomod/trusted-marker'
echo DONE
'''


def mac_addresses():
    out = subprocess.run(["ifconfig"], capture_output=True, text=True).stdout
    return sorted(set(a for a in re.findall(r"inet (\d+\.\d+\.\d+\.\d+)", out) if not a.startswith("127.")))


def s_trust():
    sec = "trust"
    G.guard_load(sec)
    G.snapshot("trust-before")
    tfam = "bt-%s-%s-trusted" % (RUN, sec)
    ufam = "bt-%s-%s-untrusted" % (RUN, sec)
    scope = "bt-trust"
    # The trusted family's things.
    tname = "bt-%s-trust-tc" % RUN
    tcid = start_detached(IM.alpine, ["sleep", "600"], tname, labels={"bt.scn": sec}, family=tfam)
    tvol = G.jcall("POST", "/volumes/create", {"Name": "bt-%s-trust-tvol" % RUN, "Labels": {"bt.run": RUN, "bt.scn": sec}}, want=(201,), family=tfam)["Name"]
    tnet = G.jcall("POST", "/networks/create", {"Name": "bt-%s-trust-tnet" % RUN, "Labels": {"bt.run": RUN, "bt.scn": sec}}, want=(201,), family=tfam)["Id"]
    timg = "bt-trusted/app:1"
    st, p = G.call("POST", "/images/%s/tag?repo=bt-trusted/app&tag=1" % urllib.parse.quote(IM.alpine, safe=""), family=tfam)
    G.check(sec, "the trusted family tags an image of its own (imageNames family)", st, "201", st in (200, 201))
    code, out, _ = run_container(IM.alpine, ["sh", "-c", "echo trusted-$RANDOM > /micropod/cache/gomod/trusted-marker && sync && cat /micropod/cache/gomod/trusted-marker"],
                                 labels={"bt.scn": sec, "io.micropod.cache.scope": scope, "io.micropod.cache.trust": "trusted"}, cache="auto", family=tfam)
    marker = out.strip()
    G.check(sec, "a trusted container writes a marker into the scope's module store", "exit %s %s" % (code, marker), "exit 0", code == 0 and marker.startswith("trusted-"))
    # The untrusted job, on a Docker socket of its own.
    env = ["T_CID=" + tcid, "T_NAME=" + tname, "T_IMAGE=" + timg, "M_IMAGE=" + IM.alpine, "T_VOL=" + tvol, "T_NET=" + tnet, "SCOPE=" + scope]
    code, out, state = run_container(IM.docker, ["sh", "-c", UNTRUSTED_JOB], env=env, binds=["/var/run/docker.sock:/var/run/docker.sock"],
                                     labels={"bt.scn": sec, "io.micropod.cache.scope": scope}, cache="auto", family=ufam, timeout=300)
    G.save("trust-untrusted-job.txt", out)
    res = dict(re.findall(r"^RESULT (\S+) (ok|refused)", out, re.M))
    lists = dict(re.findall(r"^(LIST_\w+) (.*)$", out, re.M))
    G.check(sec, "the untrusted job ran to its end", "exit %s, DONE %s" % (code, "DONE" in out), "DONE", "DONE" in out, "evidence/trust-untrusted-job.txt")
    G.check(sec, "it lists none of the trusted family's containers, volumes, networks or images",
            {k: v for k, v in lists.items() if any(x in v for x in (tname, tvol, "bt-%s-trust-tnet" % RUN, "bt-trusted/app"))} or "none listed", "none listed",
            not any(any(x in v for x in (tname, tvol, "bt-%s-trust-tnet" % RUN, "bt-trusted/app")) for v in lists.values()))
    for k in ("inspect_container", "inspect_container_name", "rm_container", "stop_container", "exec_container", "image_inspect", "image_rmi", "machine_rmi",
              "volume_inspect", "volume_rm", "network_rm", "run_t_volume"):
        G.check(sec, "untrusted: %s of the trusted family's (or the machine's) is refused" % k, res.get(k), "refused", res.get(k) == "refused")
    eng = re.search(r"^ENGINE_ROUTE (.*)$", out, re.M)
    engp = re.search(r"^ENGINE_PRUNE (.*)$", out, re.M)
    G.check(sec, "untrusted: the engine's own routes (/micropod/caches, its prune) are refused on its socket", (eng and eng.group(1).strip(), engp and engp.group(1).strip()),
            "403/404 for both", bool(eng and engp) and not re.search(r" 2\d\d ", eng.group(1)) and not re.search(r" 2\d\d ", engp.group(1)))
    # After its `docker system prune -af --volumes`, the trusted things are there.
    info = inspect(tcid, family=tfam)
    st_v, _ = G.call("GET", "/volumes/" + tvol, family=tfam)
    st_i, _ = G.call("GET", "/images/%s/json" % urllib.parse.quote(timg, safe=""), family=tfam)
    st_m, _ = G.call("GET", "/images/%s/json" % urllib.parse.quote(IM.alpine, safe=""))
    G.check(sec, "after the untrusted job's system prune -af --volumes, the trusted container runs and its volume, image name and the machine's image are there",
            (info and info["State"]["Running"], st_v, st_i, st_m), "(True, 200, 200, 200)", bool(info) and info["State"]["Running"] and (st_v, st_i, st_m) == (200, 200, 200))
    # The cache store saw none of the untrusted writes.
    code, out2, _ = run_container(IM.alpine, ["sh", "-c", "ls /micropod/cache/gomod; cat /micropod/cache/gomod/trusted-marker"],
                                  labels={"bt.scn": sec, "io.micropod.cache.scope": scope, "io.micropod.cache.trust": "trusted"}, cache="auto", family=tfam)
    G.save("trust-store-after.txt", out2)
    leaked = [x for x in ("untrusted-was-here", "child-was-here") if x in out2]
    G.check(sec, "the untrusted container's and its self-labelled-trusted child's writes never reached the store", leaked or "none", "none", not leaked and code == 0)
    G.check(sec, "the trusted marker is unchanged", out2.strip().splitlines()[-1] if out2.strip() else "", marker, out2.strip().endswith(marker))
    # The Mac's own addresses.
    addrs = mac_addresses()
    lsock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    lsock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    lsock.bind(("0.0.0.0", 0))
    lsock.listen(16)
    lsock.settimeout(0.2)
    port = lsock.getsockname()[1]
    accepted = []
    stop = threading.Event()

    def accept():
        while not stop.is_set():
            try:
                c, a = lsock.accept()
                accepted.append(a)
                c.close()
            except OSError:
                pass
    th = threading.Thread(target=accept, daemon=True)
    th.start()
    r0 = tel('micropod_vmm_egress_refused_total{target="host_address"}')
    g0 = tel('micropod_vmm_egress_refused_total{target="gateway_port"}')
    script = " ; ".join("nc -z -w 3 %s %d && echo REACHED %s || echo REFUSED %s" % (a, port, a, a) for a in addrs) + \
        " ; nc -z -w 3 10.42.0.1 %d && echo REACHED gateway || echo REFUSED gateway" % port
    outs = []
    for tier in ("trusted", "untrusted"):
        code, o, _ = run_container(IM.alpine, ["sh", "-c", script], labels={"bt.scn": sec, "io.micropod.cache.trust": tier}, family=tfam if tier == "trusted" else ufam)
        outs.append(o)
    stop.set()
    th.join()
    lsock.close()
    time.sleep(1)
    r1 = tel('micropod_vmm_egress_refused_total{target="host_address"}')
    g1 = tel('micropod_vmm_egress_refused_total{target="gateway_port"}')
    G.save("trust-host-reach.txt", "addresses %s port %d\n%s" % (addrs, port, "\n".join(outs)))
    reached = [l for o in outs for l in o.splitlines() if l.startswith("REACHED")]
    G.metric(sec, "egress_refused_host_address_delta", r1 - r0)
    G.metric(sec, "egress_refused_gateway_port_delta", g1 - g0)
    G.check(sec, "containers dialling the Mac's own addresses %s and the gateway on an unforwarded port are refused, and the Mac's listener saw no connection" % addrs,
            reached or "all refused; listener accepted %d" % len(accepted), "all refused, 0 accepted", not reached and not accepted)
    G.check(sec, "the VMM counts the refusals (egress_refused_total host_address +%d, gateway_port +%d)" % (r1 - r0, g1 - g0), (r1 - r0, g1 - g0),
            ">= (%d, 2)" % (2 * len(addrs)), (r1 - r0) >= 2 * len(addrs) and (g1 - g0) >= 2)
    prune_family(ufam)
    remove(tcid, family=tfam)
    prune_family(tfam)
    G.snapshot("trust-after")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the scenario is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


# =========================================================================== 9 cachecrash
GO_DL = ("set -e; mkdir -p /m && cd /m && go mod init bt/m >/dev/null 2>&1; "
         "go get golang.org/x/tools@v0.28.0 golang.org/x/net@v0.33.0 golang.org/x/text@v0.21.0 google.golang.org/protobuf@v1.36.0 "
         "github.com/aws/aws-sdk-go@v1.55.5 github.com/prometheus/client_golang@v1.20.5 >/dev/null 2>&1; ")
GO_VERIFY = GO_DL + "go mod verify; go list -m all | wc -l"


def cc_reader(sec, scope, trusted, what):
    lb = {"bt.scn": sec, "io.micropod.cache.scope": scope}
    if trusted:
        lb["io.micropod.cache.trust"] = "trusted"
    code, out, _ = run_container(IM.golang, ["sh", "-c", GO_VERIFY], labels=lb, cache="auto", timeout=900, memory=2 << 30)
    ok = code == 0 and "all modules verified" in out
    G.check(sec, "%s: a %s reader of %s gets a good copy or a clean miss (go get + go mod verify: all modules verified)" % (what, "trusted" if trusted else "untrusted", scope),
            "exit %s: %s" % (code, out.strip()[-200:]), "exit 0, all modules verified", ok)
    return ok


def s_cachecrash():
    sec = "cachecrash"
    warm_up()
    G.guard_load(sec)
    G.snapshot("cachecrash-before")
    # (a) the writer killed mid-download, twice at different points.
    for i, delay in enumerate((1.5, 4.0)):
        scope = "bt-cca%d" % i
        cid = start_detached(IM.golang, ["sh", "-c", GO_VERIFY], "bt-%s-cc-writer-%d" % (RUN, i), labels={"bt.scn": sec, "io.micropod.cache.scope": scope,
                                                                                                         "io.micropod.cache.trust": "trusted"}, cache="auto", memory=2 << 30)
        time.sleep(delay)
        st, _ = G.call("POST", "/containers/%s/kill?signal=KILL" % cid)
        G.jcall("POST", "/containers/%s/wait" % cid, timeout=60)
        info = inspect(cid)
        G.check(sec, "(a%d) the writer of %s is killed %.1f s into its module download" % (i, scope, delay), (st, info and info["State"]["ExitCode"]), "(204, 137)",
                st == 204 and bool(info) and info["State"]["ExitCode"] == 137)
        remove(cid)
        cc_reader(sec, scope, False, "(a%d)" % i)
        cc_reader(sec, scope, True, "(a%d)" % i)
    # (b) the VMM killed while a writer downloads.
    scope = "bt-ccb"
    p0_hash = integrity_store("bt-p0")
    cid = start_detached(IM.golang, ["sh", "-c", GO_VERIFY], "bt-%s-cc-vwriter" % RUN, labels={"bt.scn": sec, "io.micropod.cache.scope": scope,
                                                                                             "io.micropod.cache.trust": "trusted"}, cache="auto", memory=2 << 30)
    time.sleep(3.0)
    units_before, _ = cache_units()
    pid, t0 = kill_vmm("cachecrash (b): a trusted module download in flight")
    rec = G.wait_engine(pid, 300)
    G.check(sec, "(b) the engine answers after the kill", "%.1f s" % rec if rec else "no answer", "an answer", rec is not None)
    if rec is None:
        raise RuntimeError("the engine did not come back")
    _, caches_after = cache_units()
    disc = caches_after.get("discardedAtStart") or []
    G.save("cachecrash-recovery.json", {"discarded": disc, "kept": caches_after.get("keptAtStart")})
    names = [json.dumps(d) for d in disc]
    G.check(sec, "(b) recovery discarded the unit being written (%s), and only units of it" % scope, names or "nothing discarded",
            "only %s units, at least one" % scope, names and all(scope in n for n in names))
    G.check(sec, "(b) the module store of another scope (bt-p0) is unchanged", integrity_store("bt-p0"), p0_hash, integrity_store("bt-p0") == p0_hash)
    remove(cid)
    cc_reader(sec, scope, False, "(b)")
    cc_reader(sec, scope, True, "(b)")
    # (c) the sealed Go store's seed killed mid-run (not in --quick).
    if QUICK:
        G.metric(sec, "c.sealed_seed_crash", "skipped (--quick)")
    else:
        sealed_crash(sec)
    G.snapshot("cachecrash-after")
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "nothing of the scenario is left", left if sum(map(len, left.values())) else "none", "none", sum(map(len, left.values())) == 0)


def integrity_store(scope):
    code, o, _ = run_container(IM.golang, ["sh", "-c", "if cd $(go env GOMODCACHE)/cache/download 2>/dev/null; then find . -type f | sort | xargs sha256sum | sha256sum | cut -c1-16; else echo gone; fi"],
                               labels={"io.micropod.cache.scope": scope}, cache="auto")
    return o.strip() if code == 0 else "exit %s" % code


def set_policy(key, value):
    """Set (or with None remove) a key of the throwaway's machine.json cache
    policy and render it for the guest (`machine cache policy`)."""
    p = os.path.join(ROOT, "machine.json")
    c = json.load(open(p))
    if value is None:
        c.get("cache", {}).pop(key, None)
    else:
        c.setdefault("cache", {})[key] = value
    with open(p + ".new", "w") as f:
        json.dump(c, f, indent=2)
    os.rename(p + ".new", p)
    rc, out, err, _ = mp("machine", "cache", "policy", "--docker-socket", "any")
    time.sleep(3)
    return rc, out + err


def sealed_published(config):
    s = G.caches().get("sealed") or {}
    return [b for k in s.get("keys") or [] for b in k.get("batches") or [] if b.get("config") == config and b.get("status") == "published"]


def sealed_hash():
    st, p = G.call("GET", "/micropod/caches/sealed/hash")
    return st, p.decode(errors="replace").strip()


def wait_seed_running(budget=300):
    t0 = time.time()
    while time.time() - t0 < budget:
        if G.metrics().get("cache_sealed_seed_running"):
            return time.time() - t0
        time.sleep(0.5)
    return None


def sealed_crash(sec):
    """Kill the VMM while the engine seeds the sealed Go store: once in the
    middle of a std batch (cgo1), and once timed for the end of the next
    (cgo0, at 97 % of the first batch's own duration, where it publishes).
    After each: the store's hash is a published generation's or nothing new,
    start-up removed the seed's staging, the batch is seeded again and
    published, and a reader builds over it."""
    st, p = G.call("GET", "/images/%s/json" % urllib.parse.quote(IM.golang, safe=""))
    digests = json.loads(p).get("RepoDigests") or []
    pin = next((d for d in digests if d.startswith(IM.golang.rsplit(":", 1)[0] + "@")), None)
    if not pin:
        G.check(sec, "(c) the Go toolchain image has a digest to pin", digests, "a digest", False)
        return
    elapsed = None
    try:
        for i, config in enumerate(("cgo1", "cgo0")):
            configs = ["cgo1"] if config == "cgo1" else ["cgo1", "cgo0"]
            rc, out = set_policy("sealedGo", {"mode": "std", "toolchains": [pin], "configs": configs})
            G.check(sec, "(c%d) sealedGo std %s pinned to ...%s is rendered" % (i, configs, pin[-12:]), rc, 0, rc == 0)
            hash0 = sealed_hash()
            waited = wait_seed_running()
            G.check(sec, "(c%d) a std %s seed starts once the machine is idle" % (i, config), "after %.0f s" % waited if waited is not None else "none in 300 s",
                    "a seed", waited is not None)
            if waited is None:
                return
            delay = 8.0 if elapsed is None else max(1.0, 0.97 * elapsed - 0.5)
            time.sleep(delay)
            off = console_offset()
            pid, _ = kill_vmm("cachecrash (c%d): the sealed std %s seed running for %.1f s" % (i, config, delay + 0.5))
            rec = G.wait_engine(pid, 300)
            if rec is None:
                raise RuntimeError("the engine did not come back after the seed kill")
            # Start-up collects generations no longer current while we read,
            # so the store is read again until two readings 3 s apart agree.
            hash1 = sealed_hash()
            for _ in range(20):
                time.sleep(3)
                again = sealed_hash()
                if again == hash1:
                    break
                hash1 = again
            text, _ = console_since(off)
            pub = sealed_published(config)
            h0, h1 = json.loads(hash0[1] or "{}"), json.loads(hash1[1] or "{}") if hash1[0] == 200 else {}
            cur0 = {k: v for k, v in h0.items() if k.endswith("/current")}
            cur1 = {k: v for k, v in h1.items() if k.endswith("/current")}
            moved = cur1 != cur0
            # The current generation is whole: the one that was current with
            # its bytes unchanged, or (the kill came after the publish) a new
            # one that the seeder had renamed into place.
            whole = all((h1.get(k.rsplit("/", 1)[0] + "/" + g) is not None) for k, g in cur1.items()) and \
                all(h1.get(k.rsplit("/", 1)[0] + "/" + g) == h0.get(k.rsplit("/", 1)[0] + "/" + g) for k, g in cur1.items() if cur0.get(k) == g)
            landed = "after the publish (current %s)" % sorted(cur1.values()) if moved else "before the publish"
            G.save("cachecrash-sealed-c%d.json" % i, {"hash_before": hash0, "hash_after_kill_settled": hash1, "published_after_kill": pub,
                                                      "landed": landed, "console": [l for l in text.splitlines() if "sealed" in l][-40:]})
            G.metric(sec, "c%d.kill_after_s" % i, delay + 0.5, "s")
            G.metric(sec, "c%d.landed" % i, landed)
            G.check(sec, "(c%d) after the kill (%.1f s into the seed, %s) the store's current generation is whole: the same bytes, or a generation renamed in whole" % (
                i, delay + 0.5, landed), "%s current %s" % (hash1[0], sorted(cur1.values())), "200, whole", hash1[0] == 200 and whole,
                "evidence/cachecrash-sealed-c%d.json" % i)
            G.check(sec, "(c%d) start-up removed the killed seed's staging, or the seed had published" % i,
                    "removed staging" if "start-up removed .staging" in text else landed, "removed or published",
                    "start-up removed .staging" in text or moved or bool(pub))
            t0 = time.time()
            while time.time() - t0 < 600 and not sealed_published(config):
                time.sleep(5)
            pub = sealed_published(config)
            G.check(sec, "(c%d) the %s batch is seeded again and published within 10 min" % (i, config), "published %s" % pub[0].get("gen") if pub else "not published",
                    "published", bool(pub))
            if elapsed is None:
                m = re.findall(r"sealed seed published .* config=%s .* elapsed_s=([\d.]+)" % config, console_since(off)[0])
                elapsed = float(m[-1]) if m else 12.0
                G.metric(sec, "c.seed_elapsed_s", elapsed, "s")
            st, h = sealed_hash()
            G.check(sec, "(c%d) the sealed store's hash answers after the publish" % i, st, 200, st == 200)
            f = Family(G, sec, 70 + i, IM, "bt-p3", False, WARM, plan=("go", "prune")).run()
            G.check(sec, "(c%d) a reader builds over the sealed store" % i, f.errors or "ok", "ok", f.ok)
    finally:
        set_policy("sealedGo", None)


# =========================================================================== 10 soak
def parse_duration(s):
    n = float(s[:-1])
    return n * {"s": 1, "m": 60, "h": 3600}[s[-1]]


def s_soak():
    sec = "soak"
    warm_up()
    dur = parse_duration(os.environ.get("GATE_SOAK") or "90s")
    t_end = time.time() + dur
    idle = []
    rnd = 0
    quiesce(120)
    base = G.snapshot("soak-before")
    while time.time() < t_end:
        if not G.guard_load(sec, budget=max(60, t_end - time.time())):
            break
        rnd += 1
        n = random.choice([16, 24, 32])
        fams = families(sec, n, start=rnd * 100)
        # Beside the burst: a stats poller over the round's containers, as a dashboard would.
        stop = threading.Event()
        polled = {"n": 0, "5xx": 0}

        def poller():
            while not stop.is_set():
                try:
                    for c in G.jcall("GET", "/containers/json?filters=" + urllib.parse.quote(json.dumps({"label": ["bt.scn=soak"]})))[:8]:
                        st = stats_once(c["Id"])
                        polled["n"] += 1
                        polled["5xx"] += 1 if isinstance(st, int) and st >= 500 else 0
                except Exception:  # noqa: BLE001
                    polled["5xx"] += 1
                time.sleep(0.5)
        pth = threading.Thread(target=poller, daemon=True)
        pth.start()
        t0 = time.time()
        m0 = G.metrics()
        run_families(fams, stagger_s=5.0)
        stop.set()
        pth.join()
        st = family_stats(fams)
        if st["failed"]:
            G.save("soak-%03d-failed-families.json" % rnd, [f.summary() for f in fams if not f.ok])
            G.log("soak round %d: %d families failed: %s" % (rnd, st["failed"], st["errors"][:3]))
        # An idle point once the round's idle registry connections have
        # closed (settle), so the descriptors compare round to round.
        settle_t = settle(base, 150)
        settle_t += quiesce(60)
        snap = G.snapshot("soak-%03d-idle" % rnd)
        m1 = snap["metrics"]
        point = {"round": rnd, "t": time.time(), "families": n, "failed": st["failed"], "start_p95_s": st["start_p95_s"], "wall_s": time.time() - t0,
                 "api5xx": m1["api"]["errors_5xx"] - m0["api"]["errors_5xx"], "runtime_failures": m1["runtime_failures"] - m0["runtime_failures"],
                 "poll_5xx": polled["5xx"], "engine_fds": pg(snap, "engine", "fds"), "containerd_fds": pg(snap, "containerd", "fds"),
                 "engine_rss_mib": (pg(snap, "engine", "rss_bytes") or 0) / 2**20, "containerd_rss_mib": (pg(snap, "containerd", "rss_bytes") or 0) / 2**20,
                 "shims": pg(snap, "shims", "count"), "shims_rss_mib": (pg(snap, "shims", "rss_bytes") or 0) / 2**20,
                 "snapshots": (snap.get("guest") or {}).get("snapshots"), "mounts": (snap.get("guest") or {}).get("mounts"),
                 "vmm_footprint_mib": snap["telemetry"].get("micropod_vmm_host_phys_footprint_bytes", 0) / 2**20 if isinstance(snap.get("telemetry"), dict) else None,
                 "vmm_rss_mib": (snap.get("vmm_rss_bytes") or 0) / 2**20, "families_left": len([f for f in snap["capacity"]["containers"].get("families") or []
                                                                                               if str(f.get("name", "")).startswith("bt-%s-soak" % RUN)]),
                 "settle_s": settle_t, "mac_load1": mac_load(), "snap": snap}
        idle.append(point)
        G.log("soak round %d: %d families, %d failed, start p95 %.2f s, engine fds %s rss %.0f MiB, snapshots %s, VMM footprint %.0f MiB, left %d (%.0f min to go)" % (
            rnd, n, st["failed"], st["start_p95_s"] or -1, point["engine_fds"], point["engine_rss_mib"], point["snapshots"], point["vmm_footprint_mib"] or -1,
            point["families_left"], max(0, t_end - time.time()) / 60))
    pts = [{k: v for k, v in p.items() if k != "snap"} for p in idle]
    G.save("soak-idle-points.json", pts)
    if len(pts) < 4:
        G.check(sec, "the soak ran at least 4 rounds", len(pts), ">= 4", False)
        return
    q = max(1, len(pts) // 4)
    first, last = pts[:q], pts[-q:]

    def drift(k):
        a, z = pct([p[k] for p in first], 50), pct([p[k] for p in last], 50)
        return None if a is None or z is None else z - a
    G.metric(sec, "rounds", len(pts))
    G.metric(sec, "families_total", sum(p["families"] for p in pts))
    G.check(sec, "every job family of %d rounds succeeded" % len(pts), sum(p["failed"] for p in pts), 0, sum(p["failed"] for p in pts) == 0)
    G.check(sec, "engine 5xx 0, runtime_failures 0, stats poll 5xx 0 over the soak", (sum(p["api5xx"] for p in pts), sum(p["runtime_failures"] for p in pts),
                                                                                     sum(p["poll_5xx"] for p in pts)), (0, 0, 0),
            sum(p["api5xx"] + p["runtime_failures"] + p["poll_5xx"] for p in pts) == 0)
    for k, bk, unit in (("engine_fds", "soak.fds_drift", ""), ("containerd_fds", "soak.fds_drift", ""), ("engine_rss_mib", "soak.engine_rss_drift_mib", "MiB"),
                        ("containerd_rss_mib", "soak.containerd_rss_drift_mib", "MiB"), ("snapshots", "soak.snapshots_drift", "")):
        d = drift(k)
        G.metric(sec, k + "_drift", d, unit)
        if d is None:
            G.check(sec, "%s at idle is flat (drift <= %s)" % (k, b(bk)), "not measured", "<= %s" % b(bk), False)
        else:
            G.check(sec, "%s at idle is flat: last quarter's median - first quarter's = %.1f %s" % (k, d, unit), "%.1f" % d, "<= %s" % b(bk), d <= b(bk))
    G.check(sec, "no shim at any idle point", [p["shims"] for p in pts if p["shims"]] or "none", "none", not any(p["shims"] for p in pts))
    half = pts[len(pts) // 2:]
    xs = [p["t"] for p in half]
    ys = [p["vmm_footprint_mib"] for p in half if p["vmm_footprint_mib"] is not None]
    slope = None
    if len(ys) == len(xs) and len(xs) >= 3:
        mx, my = sum(xs) / len(xs), sum(ys) / len(ys)
        den = sum((x - mx) ** 2 for x in xs)
        slope = (sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / den) * 600 if den else None
    G.metric(sec, "vmm_footprint_slope_mib_per_10min", slope, "MiB/10min")
    G.check(sec, "the VMM's host footprint at idle is flat over the second half (slope)", "%s MiB/10 min" % (None if slope is None else round(slope, 1)),
            "<= %d" % b("soak.vmm_footprint_slope_mib_per_10min"), slope is not None and slope <= b("soak.vmm_footprint_slope_mib_per_10min"))
    left = G.leftovers("bt.scn=" + sec)
    G.check(sec, "zero orphans after the soak: no family, container, network or volume of it left", left if sum(map(len, left.values())) else "none", "none",
            sum(map(len, left.values())) == 0 and all(p["families_left"] == 0 for p in pts[-1:]))


# =========================================================================== the run
SCENARIOS = {"burst": s_burst, "restart": s_restart, "vmmkill": s_vmmkill, "diskfull": s_diskfull, "memory": s_memory, "stats": s_stats,
             "pulls": s_pulls, "trust": s_trust, "cachecrash": s_cachecrash, "soak": s_soak}


def run_scenario(name):
    t0 = time.time()
    with open(os.path.join(G.receipt, "phases.tsv"), "a") as f:
        f.write("%s\tstart\t%.1f\t%s\n" % (name, t0, mac_load()))
    G.log("=== %s (Mac load %.1f)" % (name, mac_load() or -1))
    err = None
    try:
        if not G.ping(5):
            w = G.wait_engine(None, 300)
            if w is None:
                raise RuntimeError("the engine does not answer before the scenario")
        SCENARIOS[name]()
    except Exception as e:  # noqa: BLE001 - recorded as the scenario's failure
        err = "%s: %s" % (type(e).__name__, e)
        G.save("%s-traceback.txt" % name, traceback.format_exc())
        G.check(name, "the scenario ran to its end", err[:400], "no exception", False, "evidence/%s-traceback.txt" % name)
        try:
            if not G.ping(5):
                G.wait_engine(None, 300)
            left = prune_scenario(name)
            if left:
                G.log("%s: cleaned up after the failure: %s" % (name, left[:10]))
        except Exception:  # noqa: BLE001
            pass
    t1 = time.time()
    with open(os.path.join(G.receipt, "phases.tsv"), "a") as f:
        f.write("%s\tend\t%.1f\t%s\n" % (name, t1, mac_load()))
    SCENARIO_RESULTS[name] = {"seconds": round(t1 - t0, 1), "error": err}


def samples_window(receipt, t0, t1):
    rows = []
    try:
        with open(os.path.join(receipt, "samples.tsv")) as f:
            head = f.readline().rstrip("\n").split("\t")
            for line in f:
                v = dict(zip(head, line.rstrip("\n").split("\t")))
                try:
                    if t0 <= float(v["t"]) <= t1:
                        rows.append(v)
                except (KeyError, ValueError):
                    pass
    except OSError:
        pass
    return rows


def fnum(rows, k):
    out = []
    for r in rows:
        try:
            out.append(float(r[k]))
        except (KeyError, ValueError, TypeError):
            pass
    return out


def summarize(receipt, aborted=None):
    checks = []
    for line in open(os.path.join(receipt, "checks.tsv")) if os.path.exists(os.path.join(receipt, "checks.tsv")) else []:
        f = line.rstrip("\n").split("\t")
        if len(f) >= 6:
            checks.append({"id": f[0], "scenario": f[1], "status": f[2], "label": f[3], "got": f[4], "want": f[5], "evidence": f[6] if len(f) > 6 else ""})
    metrics = {}
    for line in open(os.path.join(receipt, "metrics.tsv")) if os.path.exists(os.path.join(receipt, "metrics.tsv")) else []:
        f = line.rstrip("\n").split("\t")
        if len(f) >= 3:
            try:
                v = float(f[2]) if f[2] not in ("None", "") else None
            except ValueError:
                v = f[2]
            metrics.setdefault(f[0], {})[f[1]] = v
    phases = {}
    for line in open(os.path.join(receipt, "phases.tsv")) if os.path.exists(os.path.join(receipt, "phases.tsv")) else []:
        f = line.rstrip("\n").split("\t")
        if len(f) >= 3:
            phases.setdefault(f[0], {})[f[1]] = float(f[2])
    versions = {}
    vp = os.path.join(receipt, "versions.txt")
    for line in open(vp) if os.path.exists(vp) else []:
        k, _, v = line.rstrip("\n").partition("=")
        versions[k] = v
    scen = {}
    for name, ph in phases.items():
        cs = [c for c in checks if c["scenario"] == name]
        bad = [c for c in cs if c["status"] != "pass"]
        rows = samples_window(receipt, ph.get("start", 0), ph.get("end", time.time()))
        load = fnum(rows, "host_load1")
        scen[name] = {"verdict": "fail" if bad else ("pass" if cs else "error"), "checks": len(cs), "failed": len(bad),
                      "seconds": round(ph.get("end", 0) - ph.get("start", 0), 1) if "end" in ph else None,
                      "mac_load1": {"mean": round(sum(load) / len(load), 1) if load else None, "max": max(load) if load else None},
                      "guest_busy_cpus_max": max(fnum(rows, "g_busy_cpus"), default=None), "guest_mem_avail_min_gib": min(fnum(rows, "g_mem_avail_gib"), default=None),
                      "engine_fds_max": max(fnum(rows, "engine_fds"), default=None), "samples": len(rows),
                      "failed_checks": [c["id"] + " " + c["label"] for c in bad], "metrics": metrics.get(name, {})}
    allrows = samples_window(receipt, 0, 1e12)
    load = fnum(allrows, "host_load1")
    bad = [c for c in checks if c["status"] != "pass"]
    verdict = "error" if aborted else ("fail" if bad or not checks else "pass")
    result = {"gate": "battle: the engine under a shared CI rig's load and its failures, on a throwaway machine",
              "receipt": receipt, "finished": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
              "aborted": aborted, "versions": versions, "bounds": BOUNDS,
              "mac_load1": {"mean": round(sum(load) / len(load), 1) if load else None, "max": max(load) if load else None, "samples": len(load)},
              "summary": {"checks": len(checks), "passed": len(checks) - len(bad), "failed": len(bad)},
              "verdict": verdict, "scenarios": scen, "failed": [c["id"] + " " + c["label"] for c in bad], "checks": checks}
    json.dump(result, open(os.path.join(receipt, "result.json"), "w"), indent=2, default=str)
    lines = ["battle gate: %s — %d passed, %d failed of %d checks%s" % (verdict.upper(), len(checks) - len(bad), len(bad), len(checks),
                                                                       " (aborted: %s)" % aborted if aborted else ""),
             "payload %s; engine %s; quick %s; soak %s" % (versions.get("payload_src"), versions.get("engine_commit"), versions.get("quick"), versions.get("soak") or "-"),
             "Mac 1-min load over the run: mean %s, max %s" % (result["mac_load1"]["mean"], result["mac_load1"]["max"]), "",
             "%-11s %-6s %7s %8s %11s" % ("scenario", "result", "checks", "seconds", "Mac load")]
    for name, s in scen.items():
        lines.append("%-11s %-6s %3d/%-3d %8s %5s/%-5s" % (name, s["verdict"], s["checks"] - s["failed"], s["checks"], s["seconds"],
                                                           s["mac_load1"]["mean"], s["mac_load1"]["max"]))
    if bad:
        lines += ["", "failed:"]
        for c in bad:
            lines.append("  %s %s\n      got %s; want %s" % (c["id"], c["label"], c["got"][:300], c["want"]))
    open(os.path.join(receipt, "summary.txt"), "w").write("\n".join(lines) + "\n")
    return result


def main():
    global ROOT, WS, RUN, G, IM, G_REG
    if sys.argv[1] == "--summarize-only":
        summarize(sys.argv[2], sys.argv[3] if len(sys.argv) > 3 else None)
        return 0
    ROOT, receipt, RUN, WS, scenarios = sys.argv[1:6]
    ROOT = os.path.abspath(ROOT)
    WS = os.path.realpath(WS)  # binds name the workspace by its real path (/private/tmp/...)
    G = Gate(ROOT, receipt, RUN, WS)
    G_REG = os.environ.get("GATE_REGISTRY", "mirror.gcr.io/library")
    IM = Images(G_REG)
    if not G.ping(10):
        print("the engine does not answer", file=sys.stderr)
        return 2
    G.save("bounds.json", BOUNDS)
    G.snapshot("start")
    for name in scenarios.split(","):
        if name:
            run_scenario(name)
    G.snapshot("end")
    if CHECK_VOLUME:
        G.call("DELETE", "/volumes/" + CHECK_VOLUME, timeout=120)
    left = G.leftovers("bt.run=" + RUN)
    n = sum(len(v) for v in left.values())
    G.check("final", "no container, network, volume or family of this run is left on the machine", left if n else "none", "none", n == 0)
    with open(os.path.join(G.receipt, "phases.tsv"), "a") as f:
        f.write("final\tstart\t%.1f\t\nfinal\tend\t%.1f\t\n" % (time.time() - 1, time.time()))
    summarize(receipt)
    return 0


G_REG = "mirror.gcr.io/library"
if __name__ == "__main__":
    sys.exit(main())
