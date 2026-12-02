#!/usr/bin/env python3
"""Measurements for scripts/bench_kind_engines.sh (run by it, with -I).

  driver.py facts                       engines.json: versions, docker info, digests
  driver.py measure --engines LIST --scenarios LIST --rounds N
  driver.py summary                     summary.json and a table from samples.jsonl

Reads the receipt directory from BENCH_R, each engine's socket from
state/<engine>.json. Every timed sample is one line of samples.jsonl with the
host's 1-minute load average before and after it; F and G go to once.jsonl.
"""
import datetime
import json
import os
import re
import statistics
import subprocess
import sys
import threading
import time

R = os.environ["BENCH_R"]
NODE_IMAGE = os.environ["BENCH_NODE_IMAGE"]
M = os.environ.get("BENCH_M", "")
BASE = os.environ.get("BENCH_BASE", "")
STATE = os.path.join(R, "state")
LOGS = os.path.join(R, "logs")
KUBE = os.path.join(R, "kube")
os.makedirs(KUBE, exist_ok=True)
JOB_IMAGE = "kindbench-job:1"
LOAD_IMAGE = "kindbench-load:1"
PRIV_LABEL = "io.micropod.cache.trust=trusted"
TIMED = ["A", "B", "C", "D", "E"]


def now_iso():
    return datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")


def load1():
    out = subprocess.run(["sysctl", "-n", "vm.loadavg"], capture_output=True, text=True).stdout
    return float(out.split()[1])


def memfree():
    out = subprocess.run(["sysctl", "-n", "kern.memorystatus_level"], capture_output=True, text=True).stdout
    try:
        return int(out.strip())
    except ValueError:
        return None


class Engine:
    def __init__(self, name):
        self.name = name
        self.state = json.load(open(os.path.join(STATE, name + ".json")))
        self.sock = self.state["socket"]
        self.micropod = name == "micropod"
        self.env = dict(os.environ)
        self.env["DOCKER_HOST"] = "unix://" + self.sock
        self.env["KUBECONFIG"] = os.path.join(KUBE, name + ".yaml")


class Log:
    def __init__(self, path):
        self.f = open(path, "a")

    def w(self, s):
        self.f.write(s.rstrip("\n") + "\n")
        self.f.flush()


def run(eng, args, log, timeout=600, stdin=None, env_extra=None):
    """Run args with the engine's environment; returns (rc, stdout, stderr, seconds)."""
    env = dict(eng.env)
    if env_extra:
        env.update(env_extra)
    t0 = time.monotonic()
    try:
        p = subprocess.run(args, env=env, capture_output=True, text=True, timeout=timeout, stdin=stdin)
        rc, out, err = p.returncode, p.stdout, p.stderr
    except subprocess.TimeoutExpired as e:
        rc, out, err = 124, (e.stdout or b"").decode() if isinstance(e.stdout, bytes) else (e.stdout or ""), "timeout after %ss" % timeout
    dt = time.monotonic() - t0
    if log:
        log.w("$ %s  -> rc %s in %.2fs" % (" ".join(args), rc, dt))
        tail = (out[-3000:] + ("\n[stderr] " + err[-3000:] if err.strip() else "")).strip()
        if tail:
            log.w("  " + tail.replace("\n", "\n  "))
    return rc, out, err, dt


def dk(eng, args, log, **kw):
    return run(eng, ["docker"] + args, log, **kw)


def kc(eng, args, log, kubeconfig, **kw):
    return run(eng, ["kubectl"] + args, log, env_extra={"KUBECONFIG": kubeconfig}, **kw)


class Fail(Exception):
    pass


def verbatim(out, err):
    s = (err.strip() or out.strip())
    return s[-1500:]


# ---- the context guard --------------------------------------------------------------
def context_guard(where):
    try:
        before = open(os.path.join(STATE, "context-before")).read().strip()
        now = json.load(open(os.path.expanduser("~/.docker/config.json"))).get("currentContext", "")
    except Exception:
        return None
    if before and now != before:
        with open(os.path.join(STATE, "context-moves"), "a") as f:
            f.write("%s %s moved the context to %s\n" % (now_iso(), where, now))
        env = dict(os.environ)
        env.pop("DOCKER_CONFIG", None)
        env.pop("DOCKER_HOST", None)
        subprocess.run(["docker", "context", "use", before], env=env, capture_output=True)
        return now
    return None


# ---- Micropod policy ------------------------------------------------------------------
def micropod_policy(eng, value, log):
    if not eng.micropod:
        return
    root = os.environ.get("MICROPOD_HVF_ROOT", "")
    if not (root.startswith("/tmp/") or root.startswith("/private/tmp/")):
        raise Fail("refusing to run micropod with MICROPOD_HVF_ROOT=%r (not the throwaway)" % root)
    try:
        current = json.load(open(os.path.join(root, "machine.json"))).get("cache", {}).get("privilegedContainers")
    except Exception:
        current = None
    if current == value:
        return
    rc, out, err, _ = run(eng, [M, "machine", "cache", "policy", "--privileged", value], log, timeout=60)
    if rc != 0:
        raise Fail("machine cache policy --privileged %s: %s" % (value, verbatim(out, err)))
    time.sleep(2.5)  # "A running machine applies a change within 2 s"


# ---- snapshots and scrubbing ------------------------------------------------------------
def snapshot(eng):
    def ids(args):
        rc, out, _, _ = dk(eng, args, None, timeout=60)
        return sorted(set(out.split())) if rc == 0 else None
    return {"containers": ids(["ps", "-aq", "--no-trunc"]), "networks": ids(["network", "ls", "-q", "--no-trunc"]),
            "volumes": ids(["volume", "ls", "-q"])}


def leftovers(eng, base):
    snap = snapshot(eng)
    out = {}
    for k in ("containers", "networks", "volumes"):
        if base.get(k) is None or snap.get(k) is None:
            out[k] = "unknown"
            continue
        new = sorted(set(snap[k]) - set(base[k]))
        if new:
            out[k] = new
    return out


def describe_networks(eng, ids):
    names = []
    for i in ids:
        rc, out, _, _ = dk(eng, ["network", "inspect", "-f", "{{.Name}}", i], None, timeout=30)
        names.append(out.strip() if rc == 0 else i[:12])
    return names


def scrub(eng, log, base=None):
    """Remove everything of ours on the engine: kind clusters, kb* containers, our networks, new volumes."""
    rc, out, _, _ = run(eng, ["kind", "get", "clusters"], log, timeout=60)
    for c in out.split():
        if c.startswith("kb"):
            run(eng, ["kind", "delete", "cluster", "--name", c], log, timeout=300)
    rc, out, _, _ = dk(eng, ["ps", "-a", "--format", "{{.Names}}"], log, timeout=60)
    ours = [n for n in out.split() if n.startswith("kb")]
    if ours:
        dk(eng, ["rm", "-f", "-v"] + ours, log, timeout=300)
    for net in ("kind", "kbjobnet", "kbfnet2"):
        dk(eng, ["network", "rm", net], None, timeout=60)
    if base and base.get("volumes") is not None:
        snap = snapshot(eng)
        new = sorted(set(snap["volumes"] or []) - set(base["volumes"]))
        if new:
            dk(eng, ["volume", "rm", "-f"] + new, log, timeout=120)


# ---- the node image's pause image (already in every node) --------------------------------
def pause_image():
    p = os.path.join(STATE, "pause-image")
    if os.path.exists(p):
        return open(p).read().strip()
    return None


# ---- kind helpers --------------------------------------------------------------------
def kind_config(name, workers):
    path = os.path.join(KUBE, "%s-%d.yaml" % (name, workers))
    with open(path, "w") as f:
        f.write("kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n")
        for _ in range(workers):
            f.write("- role: worker\n")
    return path


def wait_ready(eng, kcfg, n, log, timeout=300):
    """Poll every 0.25 s until n nodes report Ready; returns monotonic time or raises."""
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        rc, out, err, _ = kc(eng, ["get", "nodes", "-o", 'jsonpath={range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\\n"}{end}'],
                             None, kcfg, timeout=30)
        if rc == 0 and out.split().count("True") == n:
            return time.monotonic()
        last = verbatim(out, err)
        time.sleep(0.25)
    kc(eng, ["get", "nodes", "-o", "wide"], log, kcfg, timeout=30)
    raise Fail("nodes not Ready in %ss: %s" % (timeout, last))


DEPLOY = """apiVersion: apps/v1
kind: Deployment
metadata:
  name: kbpause
spec:
  replicas: %d
  selector:
    matchLabels: {app: kbpause}
  template:
    metadata:
      labels: {app: kbpause}
    spec:
      terminationGracePeriodSeconds: 0
      containers:
      - name: pause
        image: %s
        imagePullPolicy: Never
"""


def deploy(eng, kcfg, replicas, log, timeout=300):
    img = pause_image()
    if not img:
        raise Fail("no pause image recorded")
    t0 = time.monotonic()
    p = subprocess.run(["kubectl", "apply", "-f", "-"], input=DEPLOY % (replicas, img), text=True, capture_output=True,
                       env=dict(eng.env, KUBECONFIG=kcfg), timeout=120)
    log.w("$ kubectl apply (Deployment kbpause, %d replicas of %s) -> rc %d: %s" % (replicas, img, p.returncode, (p.stdout + p.stderr).strip()))
    if p.returncode != 0:
        raise Fail("kubectl apply: %s" % verbatim(p.stdout, p.stderr))
    deadline = t0 + timeout
    while time.monotonic() < deadline:
        rc, out, _, _ = kc(eng, ["get", "deployment", "kbpause", "-o", "jsonpath={.status.availableReplicas}"], None, kcfg, timeout=30)
        if rc == 0 and out.strip() == str(replicas):
            return time.monotonic() - t0
        time.sleep(0.25)
    kc(eng, ["get", "pods", "-o", "wide"], log, kcfg, timeout=30)
    kc(eng, ["describe", "deployment", "kbpause"], log, kcfg, timeout=30)
    raise Fail("Deployment of %d not Available in %ss (available: %s)" % (replicas, timeout, out.strip()))


STEP = re.compile(r"✓ (.+?)\s*\S*\s*$")


def run_kind_create(eng, args, log, timeout):
    """kind create cluster with each line of its progress timed: (rc, out, err, seconds, {step: seconds at its tick})."""
    t0 = time.monotonic()
    p = subprocess.Popen(args, env=eng.env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    lines, steps = [], {}
    killer = threading.Timer(timeout, p.kill)
    killer.start()
    try:
        for line in p.stdout:
            dt = time.monotonic() - t0
            lines.append("[%6.2f] %s" % (dt, line.rstrip()))
            mm = STEP.search(line)
            if mm:
                steps[mm.group(1).strip()] = round(dt, 2)
            if dt > timeout:
                p.kill()
        rc = p.wait(timeout=max(1, timeout - (time.monotonic() - t0)))
    except subprocess.TimeoutExpired:
        p.kill()
        rc = 124
    killer.cancel()
    dt = time.monotonic() - t0
    out = "\n".join(lines)
    log.w("$ %s  -> rc %s in %.2fs" % (" ".join(args), rc, dt))
    log.w("  " + out[-4000:].replace("\n", "\n  "))
    return rc, out, "", dt, steps


def kind_create(eng, name, workers, log, m, notes=None):
    kcfg = os.path.join(KUBE, "%s-%s.kubeconfig" % (eng.name, name))
    if os.path.exists(kcfg):
        os.remove(kcfg)
    cfg = kind_config(name, workers)
    t0 = time.monotonic()
    rc, out, err, dt, steps = run_kind_create(eng, ["kind", "create", "cluster", "--name", name, "--image", NODE_IMAGE, "--config", cfg,
                                                    "--kubeconfig", kcfg, "--retain"], log, timeout=900)
    if notes is not None:
        notes["kind_steps"] = steps
    if rc != 0:
        m["create_s"] = round(dt, 2)
        rc2, o2, _, _ = dk(eng, ["ps", "-a", "--filter", "label=io.x-k8s.kind.cluster=" + name, "--format", "{{.Names}} {{.Status}}"], log)
        for n in o2.split("\n"):
            if n.strip():
                dk(eng, ["logs", "--tail", "60", n.split()[0]], log, timeout=60)
        raise Fail("kind create cluster exit %d: %s" % (rc, verbatim(out, err)))
    t1 = time.monotonic()
    m["create_s"] = round(t1 - t0, 2)
    t2 = wait_ready(eng, kcfg, workers + 1, log)
    m["ready_s"] = round(t2 - t0, 2)
    m["ready_after_create_s"] = round(t2 - t1, 2)
    return kcfg


def kind_delete(eng, name, kcfg, log, m):
    rc, out, err, dt = run(eng, ["kind", "delete", "cluster", "--name", name, "--kubeconfig", kcfg], log, timeout=300)
    m["delete_s"] = round(dt, 2)
    if rc != 0:
        raise Fail("kind delete cluster exit %d: %s" % (rc, verbatim(out, err)))
    rc, out, _, _ = dk(eng, ["ps", "-aq", "--filter", "label=io.x-k8s.kind.cluster=" + name], log)
    if out.strip():
        raise Fail("kind delete left containers: %s" % out.split())


def kind_network_facts(eng, log):
    rc, out, _, _ = dk(eng, ["network", "inspect", "kind", "-f", "{{.EnableIPv6}} {{range .IPAM.Config}}{{.Subnet}} {{end}}"], log, timeout=30)
    return out.strip() if rc == 0 else None


# ---- scenarios --------------------------------------------------------------------------
def scen_A(eng, log, m, notes):
    micropod_policy(eng, "host", log)
    kcfg = kind_create(eng, "kba", 0, log, m, notes)
    notes["kind_network"] = kind_network_facts(eng, log)
    m["deploy1_s"] = round(deploy(eng, kcfg, 1, log), 2)
    kind_delete(eng, "kba", kcfg, log, m)


def scen_BC(eng, log, m, notes, want_c):
    micropod_policy(eng, "host", log)
    kcfg = kind_create(eng, "kbb", 2, log, m, notes)
    m["deploy30_s"] = round(deploy(eng, kcfg, 30, log), 2)
    if want_c:
        mc = {}
        rc, out, err, dt = run(eng, ["kind", "load", "docker-image", LOAD_IMAGE, "--name", "kbb"], log, timeout=900)
        if rc != 0:
            notes["C_error"] = "kind load docker-image exit %d: %s" % (rc, verbatim(out, err))
        else:
            mc["load_s"] = round(dt, 2)
            have = 0
            for node in ("kbb-control-plane", "kbb-worker", "kbb-worker2"):
                rc, out, _, _ = dk(eng, ["exec", node, "crictl", "images", "-o", "json"], None, timeout=60)
                if rc == 0 and "kindbench-load" in out:
                    have += 1
            notes["C_nodes_with_image"] = have
            if have != 3:
                notes["C_error"] = "the image reached %d of 3 nodes" % have
        notes["C_metrics"] = mc
    kind_delete(eng, "kbb", kcfg, log, m)


def scen_D(eng, log, m, notes):
    micropod_policy(eng, "host", log)
    tar = os.path.join(STATE, "alpine-3.20.tar")
    t0 = time.monotonic()
    rc, out, err, _ = dk(eng, ["run", "-d", "--privileged", "--name", "kbd", "-e", "DOCKER_TLS_CERTDIR=/certs", "docker:28-dind"], log, timeout=120)
    if rc != 0:
        raise Fail("docker run --privileged docker:28-dind: %s" % verbatim(out, err))
    deadline = t0 + 180
    while True:
        rc, out, err, _ = dk(eng, ["exec", "kbd", "docker", "info", "--format", "{{.ServerVersion}}"], None, timeout=30)
        if rc == 0 and out.strip():
            break
        if time.monotonic() > deadline:
            dk(eng, ["logs", "--tail", "40", "kbd"], log)
            raise Fail("the nested daemon did not answer docker info in 180 s: %s" % verbatim(out, err))
        time.sleep(0.25)
    t1 = time.monotonic()
    m["ready_s"] = round(t1 - t0, 2)
    with open(tar, "rb") as f:
        rc, out, err, dt = run(eng, ["docker", "exec", "-i", "kbd", "docker", "load"], log, timeout=300, stdin=f)
    if rc != 0:
        raise Fail("nested docker load: %s" % verbatim(out, err))
    m["load_s"] = round(dt, 2)
    rc, out, err, dt = dk(eng, ["exec", "kbd", "docker", "run", "--rm", "--pull", "never", "alpine:3.20", "echo", "kindbench-nested"], log, timeout=300)
    if rc != 0 or "kindbench-nested" not in out:
        raise Fail("nested docker run: %s" % verbatim(out, err))
    m["run_s"] = round(dt, 2)
    m["total_s"] = round(time.monotonic() - t0, 2)
    rc, out, _, _ = dk(eng, ["exec", "kbd", "docker", "info", "--format", "{{.Driver}} cgroup-v{{.CgroupVersion}} {{.CgroupDriver}} {{.KernelVersion}}"], log)
    notes["nested_info"] = out.strip()
    rc, out, err, dt = dk(eng, ["rm", "-f", "-v", "kbd"], log, timeout=120)
    m["rm_s"] = round(dt, 2)


def parse_kv(s):
    d = {}
    for tok in s.split():
        k, sep, v = tok.partition("=")
        if sep:
            d[k] = v
    return d


def start_job(eng, name, network, trusted, log, subnet):
    rc, out, err, _ = dk(eng, ["network", "create", "--subnet", subnet, network], log, timeout=60)
    if rc != 0 and "already exists" not in err:
        raise Fail("network create %s: %s" % (network, verbatim(out, err)))
    args = ["run", "-d", "--name", name]
    if trusted and eng.micropod:
        args += ["--label", PRIV_LABEL]
    args += ["--network", network, "-v", "/var/run/docker.sock:/var/run/docker.sock", JOB_IMAGE, "sleep", "3600"]
    rc, out, err, _ = dk(eng, args, log, timeout=120)
    if rc != 0:
        raise Fail("the job container did not start: %s" % verbatim(out, err))
    if trusted and eng.micropod:
        deadline = time.monotonic() + 30
        while True:
            rc, out, _, _ = dk(eng, ["exec", name, "curl", "-s", "--unix-socket", "/var/run/docker.sock", "http://d/version"], None, timeout=30)
            if '"privileged-containers"' in out:
                break
            if time.monotonic() > deadline:
                raise Fail("the trusted job's socket does not report privileged-containers: %s" % out[-400:])
            time.sleep(0.5)


def scen_E(eng, log, m, notes):
    micropod_policy(eng, "trusted", log)
    mode = "loopback" if eng.micropod else "internal"
    notes["mode"] = mode
    start_job(eng, "kbjob", "kbjobnet", True, log, "10.91.251.0/24")
    rc, out, err, dt = dk(eng, ["exec", "kbjob", "sh", "/bench/job-kind.sh", "create", "kbe", mode, NODE_IMAGE, pause_image()], log, timeout=900)
    kv = parse_kv(out)
    m["outer_s"] = round(dt, 2)
    if rc != 0 or "error" in kv:
        raise Fail("in the job: %s; %s" % (out.strip()[-400:], err.strip()[-1200:]))
    for k in ("create", "workaround", "ready", "pod", "total"):
        m[k + "_s"] = round(int(kv[k + "_ms"]) / 1000.0, 2)
    notes["server"] = kv.get("server")
    rc, out, err, dt = dk(eng, ["exec", "kbjob", "sh", "/bench/job-kind.sh", "delete", "kbe"], log, timeout=300)
    kv = parse_kv(out)
    if "delete_ms" in kv:
        m["delete_s"] = round(int(kv["delete_ms"]) / 1000.0, 2)
    t0 = time.monotonic()
    dk(eng, ["rm", "-f", "-v", "kbjob"], log, timeout=300)
    m["job_rm_s"] = round(time.monotonic() - t0, 2)
    if not eng.micropod:
        dk(eng, ["network", "rm", "kind"], log, timeout=60)
    dk(eng, ["network", "rm", "kbjobnet"], log, timeout=60)


def scen_F(eng, log):
    """Neighbour isolation, once: not a timing."""
    res = {"engine": eng.name, "scenario": "F", "started": now_iso()}
    micropod_policy(eng, "trusted", log)
    try:
        start_job(eng, "kbfjob1", "kbjobnet", True, log, "10.91.251.0/24")
        rc, out, err, dt = dk(eng, ["exec", "kbfjob1", "kind", "create", "cluster", "--name", "kbf", "--image", NODE_IMAGE], log, timeout=900)
        res["first_job_kind_create_rc"] = rc
        if rc != 0:
            res["error"] = "kind create in the first job: %s" % verbatim(out, err)
            return res
        start_job(eng, "kbfjob2", "kbfnet2", False, log, "10.91.252.0/24")
        rc, out, err, dt = dk(eng, ["exec", "kbfjob2", "sh", "/bench/neighbour.sh", "kbf-control-plane", "kbfjob1", "kbf-control-plane"], log, timeout=300)
        lines = {}
        for line in out.splitlines():
            k, _, v = line.partition("=")
            lines.setdefault(k, []).append(v)
        res["neighbour"] = {k: (v[0] if len(v) == 1 else v) for k, v in lines.items()}
        rc, out, _, _ = dk(eng, ["ps", "-a", "--filter", "name=^kbf-control-plane$", "--format", "{{.Status}}"], log)
        res["node_after_neighbour_rm"] = out.strip() or "gone"
        rc, out, _, _ = dk(eng, ["exec", "kbfjob1", "docker", "ps", "-a", "--format", "{{.Names}}"], log)
        res["first_job_sees"] = out.split()
    finally:
        dk(eng, ["rm", "-f", "-v", "kbfjob2"], log, timeout=120)
        dk(eng, ["exec", "kbfjob1", "kind", "delete", "cluster", "--name", "kbf"], log, timeout=300)
        dk(eng, ["rm", "-f", "-v", "kbfjob1"], log, timeout=300)
    return res


# ---- G: idle cost -------------------------------------------------------------------------
def cputime(s):
    s = s.strip()
    days = 0
    if "-" in s:
        d, s = s.split("-", 1)
        days = int(d)
    parts = [float(x) for x in s.split(":")]
    secs = 0.0
    for p in parts:
        secs = secs * 60 + p
    return days * 86400 + secs


def engine_procs(eng):
    """[(pid, label)] of the host processes that make up the engine."""
    st = eng.state
    out = subprocess.run(["ps", "-axo", "pid=,command="], capture_output=True, text=True).stdout
    me = os.getpid()
    procs = []
    vz = set(int(x) for x in (st.get("vz_pids") or "").split() if x.strip())
    if eng.name == "desktop":
        # Docker Desktop stops its VM after five minutes without a container
        # (Resource Saver) and starts a new one, a new Virtualization.framework
        # process, on the next request: its VM is every such process that was
        # not there before it started and is not Colima's.
        now = set(int(x) for x in subprocess.run(["pgrep", "-f", "com.apple.Virtualization.VirtualMachine"], capture_output=True,
                                                 text=True).stdout.split())
        before = set()
        for f in ("desktop-vz-before",):
            p = os.path.join(STATE, f)
            if os.path.exists(p):
                before |= set(int(x) for x in open(p).read().split())
        others = set()
        p = os.path.join(STATE, "colima.json")
        if os.path.exists(p):
            others = set(int(x) for x in (json.load(open(p)).get("vz_pids") or "").split())
        vz = now - before - others
    for line in out.splitlines():
        pid_s, _, cmd = line.strip().partition(" ")
        pid = int(pid_s)
        exe = cmd.split(" ")[0]
        if pid == me or "driver.py" in cmd or exe in ("ps", "/bin/ps") or "grep" in exe or exe.endswith(("/zsh", "/bash", "/sh")) or exe in ("zsh", "bash", "sh", "-zsh"):
            continue
        if eng.name == "micropod" and BASE and (BASE in cmd or "/private" + BASE in cmd or (M and cmd.startswith(M + " machine serve"))):
            # the throwaway's micropod-vmm (its paths are under BASE) and its
            # supervisor (`micropod machine serve` of GATE_MICROPOD, not the rig's)
            procs.append((pid, cmd[:120]))
        elif eng.name == "orbstack" and "OrbStack Helper" in cmd:
            procs.append((pid, cmd[:120]))
        elif eng.name == "desktop" and "/Applications/Docker.app/Contents/" in cmd:
            procs.append((pid, cmd[:120]))
        elif eng.name == "colima" and "/.colima/" in cmd and ("kindbench" in cmd or "/_networks/" in cmd):
            # limactl hostagent and the ssh mux of the profile, and lima's
            # user-v2 network process (shared by colima profiles; there is one)
            procs.append((pid, cmd[:120]))
        elif pid in vz:
            procs.append((pid, cmd[:120]))
    return procs


def proc_sample(pids):
    if not pids:
        return {}
    out = subprocess.run(["ps", "-o", "pid=,time=,rss="] + sum([["-p", str(p)] for p in pids], []), capture_output=True, text=True).stdout
    d = {}
    for line in out.splitlines():
        f = line.split()
        if len(f) == 3:
            d[int(f[0])] = (cputime(f[1]), int(f[2]))
    return d


def idle_window(engs, seconds, label):
    procs = {e.name: engine_procs(e) for e in engs}
    allp = sorted({p for ps in procs.values() for p, _ in ps})
    s0 = proc_sample(allp)
    t0 = time.monotonic()
    rss_series = {e.name: [] for e in engs}
    loads = []
    while time.monotonic() - t0 < seconds:
        time.sleep(10)
        s = proc_sample(allp)
        loads.append(load1())
        for e in engs:
            rss_series[e.name].append(sum(s.get(p, (0, 0))[1] for p, _ in procs[e.name]))
    s1 = proc_sample(allp)
    dt = time.monotonic() - t0
    res = {}
    for e in engs:
        cpu = sum(s1.get(p, (0, 0))[0] - s0.get(p, (0, 0))[0] for p, _ in procs[e.name])
        per = []
        for p, cmd in procs[e.name]:
            per.append({"pid": p, "command": cmd, "cpu_pct": round(100 * (s1.get(p, (0, 0))[0] - s0.get(p, (0, 0))[0]) / dt, 1),
                        "rss_mib_end": round(s1.get(p, (0, 0))[1] / 1024, 1)})
        res[e.name] = {"window": label, "seconds": round(dt, 1), "cpu_pct_mean": round(100 * cpu / dt, 1),
                       "rss_mib_mean": round(statistics.mean(rss_series[e.name]) / 1024, 1) if rss_series[e.name] else None,
                       "rss_mib_max": round(max(rss_series[e.name]) / 1024, 1) if rss_series[e.name] else None,
                       "processes": per, "load1": loads}
    return res


def scen_G(engs, log, windows=1, baseline=True):
    """Idle cost: a 60 s window with no container of ours on any engine (all engines at once), then per engine,
    one at a time, a 1-node cluster from the Mac left idle: WINDOWS consecutive 90 s windows from 30 s after Ready."""
    results = []
    for e in engs:
        scrub(e, log)
    if baseline:
        base = idle_window(engs, 60, "engine idle, no container of ours, all engines measured at once")
        for e in engs:
            results.append(dict(base[e.name], engine=e.name, scenario="G", started=now_iso()))
    for e in engs:
        m = {}
        try:
            micropod_policy(e, "host", log)
            kcfg = kind_create(e, "kbg", 0, log, m)
            time.sleep(30)
            for i in range(windows):
                res = {"engine": e.name, "scenario": "G", "started": now_iso(), "window_index": i + 1}
                w = idle_window([e], 90, "one idle 1-node kind cluster, %d s after Ready" % (30 + 90 * i))
                res.update(w[e.name])
                results.append(res)
            kind_delete(e, "kbg", kcfg, log, m)
        except Exception as x:  # noqa: BLE001
            results.append({"engine": e.name, "scenario": "G", "started": now_iso(), "error": str(x)})
        scrub(e, log)
    return results


# ---- measure ------------------------------------------------------------------------------
def guard_memory(log):
    waited = 0
    level = memfree()
    while level is not None and level < 15 and waited < 600:
        log.w("host memory free %s%% < 15%%: waiting" % level)
        time.sleep(10)
        waited += 10
        level = memfree()
    return level, waited


def measure(engines, scenarios, rounds):
    engs = [Engine(n) for n in engines]
    bases = {}
    for e in engs:
        lg = Log(os.path.join(LOGS, "scrub-%s.log" % e.name))
        scrub(e, lg)
        bases[e.name] = snapshot(e)
        json.dump(bases[e.name], open(os.path.join(STATE, "%s-baseline.json" % e.name), "w"), indent=1)
    if not pause_image():
        raise SystemExit("no pause image recorded (run facts)")
    samples = open(os.path.join(R, "samples.jsonl"), "a")
    once = open(os.path.join(R, "once.jsonl"), "a")
    timed = [s for s in ["A", "B", "D", "E"] if s in scenarios or (s == "B" and "C" in scenarios)]
    start_round = 1
    if os.path.exists(os.path.join(STATE, "rounds-done")):
        start_round = int(open(os.path.join(STATE, "rounds-done")).read().strip() or 0) + 1
    failures = 0
    for r in range(start_round, start_round + rounds):
        print("%s round %d" % (time.strftime("%H:%M:%S"), r), flush=True)
        for si, s in enumerate(timed):
            k = (r + si) % len(engs)
            order = engs[k:] + engs[:k]
            for pos, e in enumerate(order):
                lg = Log(os.path.join(LOGS, "r%02d-%s-%s.log" % (r, s, e.name)))
                moved = context_guard("before r%d %s %s" % (r, s, e.name))
                level, waited = guard_memory(lg)
                rec = {"round": r, "scenario": s if s != "B" else "B", "engine": e.name, "position": pos, "started": now_iso(),
                       "load1_start": load1(), "memfree_pct_start": level, "memory_wait_s": waited}
                if moved:
                    rec["context_moved_to"] = moved
                m, notes = {}, {}
                t0 = time.monotonic()
                try:
                    if s == "A":
                        scen_A(e, lg, m, notes)
                    elif s == "B":
                        scen_BC(e, lg, m, notes, "C" in scenarios)
                    elif s == "D":
                        scen_D(e, lg, m, notes)
                    elif s == "E":
                        scen_E(e, lg, m, notes)
                    rec["ok"] = True
                except Exception as x:  # noqa: BLE001
                    rec["ok"] = False
                    rec["error"] = str(x)
                    failures += 1
                    lg.w("FAILED: %s" % x)
                rec["wall_s"] = round(time.monotonic() - t0, 1)
                rec["load1_end"] = load1()
                rec["metrics"] = m
                left = leftovers(e, bases[e.name])
                if left.get("networks") and left["networks"] != "unknown":
                    left["network_names"] = describe_networks(e, left["networks"])
                rec["left_after"] = left
                rec["notes"] = notes
                scrub(e, lg, bases[e.name])
                still = leftovers(e, bases[e.name])
                if any(v for v in still.values()):
                    rec["left_after_scrub"] = still
                c_metrics = notes.pop("C_metrics", None)
                c_err = notes.pop("C_error", None)
                c_nodes = notes.pop("C_nodes_with_image", None)
                samples.write(json.dumps(rec) + "\n")
                samples.flush()
                if s == "B" and "C" in scenarios:
                    crec = {"round": r, "scenario": "C", "engine": e.name, "position": pos, "started": rec["started"],
                            "load1_start": rec["load1_start"], "load1_end": rec["load1_end"], "memfree_pct_start": level,
                            "ok": bool(c_metrics) and not c_err, "metrics": c_metrics or {}, "notes": {"nodes_with_image": c_nodes}}
                    if c_err or not rec["ok"] and not c_metrics:
                        crec["error"] = c_err or ("B failed before the load: %s" % rec.get("error"))
                    samples.write(json.dumps(crec) + "\n")
                    samples.flush()
                print("  %s %-8s %-2s %s %s" % (time.strftime("%H:%M:%S"), e.name, s, "ok" if rec["ok"] else "FAIL", json.dumps(m) if rec["ok"] else rec["error"][:300]), flush=True)
        open(os.path.join(STATE, "rounds-done"), "w").write(str(r))
    if "F" in scenarios:
        for e in engs:
            lg = Log(os.path.join(LOGS, "F-%s.log" % e.name))
            try:
                res = scen_F(e, lg)
            except Exception as x:  # noqa: BLE001
                res = {"engine": e.name, "scenario": "F", "error": str(x)}
            scrub(e, lg, bases[e.name])
            once.write(json.dumps(res) + "\n")
            once.flush()
            print("  F %s %s" % (e.name, json.dumps(res)[:600]), flush=True)
    if "G" in scenarios:
        lg = Log(os.path.join(LOGS, "G.log"))
        for res in scen_G(engs, lg, windows=int(os.environ.get("BENCH_G_WINDOWS", "1")), baseline=os.environ.get("BENCH_G_BASELINE", "1") != "0"):
            once.write(json.dumps(res) + "\n")
            once.flush()
            print("  G %s %s" % (res["engine"], json.dumps({k: res.get(k) for k in ("window", "cpu_pct_mean", "rss_mib_mean", "rss_mib_max", "error")})), flush=True)
    for e in engs:
        scrub(e, Log(os.path.join(LOGS, "scrub-%s.log" % e.name)), bases[e.name])
    return 1 if failures else 0


# ---- facts ---------------------------------------------------------------------------------
def facts():
    ready = [l.strip() for l in open(os.path.join(STATE, "ready")) if l.strip()] if os.path.exists(os.path.join(STATE, "ready")) else []
    out = {"collected": now_iso(), "host": {}, "engines": {}}
    def sh(args):
        return subprocess.run(args, capture_output=True, text=True).stdout.strip()
    out["host"] = {"model": sh(["sysctl", "-n", "hw.model"]), "cpu": sh(["sysctl", "-n", "machdep.cpu.brand_string"]),
                   "ncpu": int(sh(["sysctl", "-n", "hw.ncpu"])), "memory_bytes": int(sh(["sysctl", "-n", "hw.memsize"])),
                   "macos": sh(["sw_vers", "-productVersion"]) + " (" + sh(["sw_vers", "-buildVersion"]) + ")",
                   "kind": sh(["kind", "version"]), "kubectl": sh(["kubectl", "version", "--client", "-o", "json"]),
                   "docker_cli": sh(["docker", "version", "--format", "{{.Client.Version}}"]), "load1": load1(), "memfree_pct": memfree()}
    for n in ready:
        e = Engine(n)
        d = {"socket": e.sock}
        rc, o, _, _ = dk(e, ["version", "--format", "{{json .}}"], None)
        try:
            v = json.loads(o)
            d["server_version"] = v.get("Server", {}).get("Version")
            d["api_version"] = v.get("Server", {}).get("ApiVersion")
            d["server_components"] = [{"name": c.get("Name"), "version": c.get("Version")} for c in v.get("Server", {}).get("Components") or []]
        except Exception:
            d["version_raw"] = o[-2000:]
        rc, o, _, _ = dk(e, ["info", "--format", "{{json .}}"], None)
        try:
            i = json.loads(o)
            d["info"] = {k: i.get(k) for k in ("NCPU", "MemTotal", "KernelVersion", "OperatingSystem", "OSType", "Architecture", "Driver",
                                                "DriverStatus", "CgroupVersion", "CgroupDriver", "ServerVersion", "Name", "SecurityOptions",
                                                "DockerRootDir", "Runtimes", "DefaultRuntime")}
            d["info"]["MemTotalGiB"] = round(i.get("MemTotal", 0) / 2**30, 2)
        except Exception:
            d["info_raw"] = o[-2000:]
        digests = {}
        for img in ("alpine:3.20", "docker:28-cli", "docker:28-dind", "python:3.13-slim", NODE_IMAGE, JOB_IMAGE, LOAD_IMAGE):
            rc, o, _, _ = dk(e, ["image", "inspect", img, "--format", "{{json .RepoDigests}} {{.Id}} {{.Size}}"], None)
            digests[img] = o.strip()
        d["images"] = digests
        if e.micropod:
            try:
                d["micropod_version"] = json.load(open(os.path.join(STATE, "micropod-version.json")))
            except Exception:
                pass
        out["engines"][n] = d
    # The node image's pause image: already in every node.
    if ready and not pause_image():
        e = Engine(ready[0])
        rc, o, _, _ = dk(e, ["run", "--rm", "--entrypoint", "cat", NODE_IMAGE, "/etc/containerd/config.toml"], None)
        mm = re.search(r'(registry\.k8s\.io/pause:[0-9.]+)', o)
        if mm:
            open(os.path.join(STATE, "pause-image"), "w").write(mm.group(1))
    out["pause_image"] = pause_image()
    for f in ("tools.sha256", "load-blob.sha256", "alpine-3.20.tar.sha256", "skipped", "context-moves"):
        p = os.path.join(STATE, f)
        if os.path.exists(p):
            out[f] = open(p).read().strip()
    json.dump(out, open(os.path.join(R, "engines.json"), "w"), indent=2)
    print(json.dumps({n: {"version": d.get("server_version"), "ncpu": d.get("info", {}).get("NCPU"), "mem_gib": d.get("info", {}).get("MemTotalGiB"),
                          "kernel": d.get("info", {}).get("KernelVersion"), "driver": d.get("info", {}).get("Driver"),
                          "cgroup": d.get("info", {}).get("CgroupVersion")} for n, d in out["engines"].items()}, indent=1))
    print("pause image:", out["pause_image"])


# ---- summary -------------------------------------------------------------------------------
def summary():
    path = os.path.join(R, "samples.jsonl")
    if not os.path.exists(path):
        return
    recs = [json.loads(l) for l in open(path) if l.strip()]
    table = {}
    for rec in recs:
        key = rec["scenario"]
        for metric, v in (rec.get("metrics") or {}).items():
            if not rec.get("ok") and rec["scenario"] != "C":
                continue
            table.setdefault(key, {}).setdefault(metric, {}).setdefault(rec["engine"], []).append(v)
    out = {}
    for s, metrics in sorted(table.items()):
        for metric, per in metrics.items():
            for eng, vals in per.items():
                out.setdefault(s, {}).setdefault(metric, {})[eng] = {"n": len(vals), "median": round(statistics.median(vals), 2),
                                                                      "min": min(vals), "max": max(vals)}
    fails = {}
    for rec in recs:
        if not rec.get("ok"):
            fails.setdefault(rec["scenario"], {}).setdefault(rec["engine"], []).append({"round": rec["round"], "error": rec.get("error")})
    json.dump({"medians": out, "failures": fails, "samples": len(recs)}, open(os.path.join(R, "summary.json"), "w"), indent=2)
    for s, metrics in out.items():
        print("== %s" % s)
        for metric, per in metrics.items():
            print("  %-22s %s" % (metric, "  ".join("%s %.1f [%.1f-%.1f] n=%d" % (e, v["median"], v["min"], v["max"], v["n"]) for e, v in per.items())))
    for s, per in fails.items():
        for e, l in per.items():
            print("FAIL %s %s: %d (%s)" % (s, e, len(l), (l[0]["error"] or "")[:200]))


def report(path):
    """One JSON of the whole receipt: facts, configuration, every raw sample, F and G, medians."""
    summary()
    def j(name, default=None):
        p = os.path.join(R, name)
        return json.load(open(p)) if os.path.exists(p) else default
    def lines(name):
        p = os.path.join(R, name)
        return [json.loads(l) for l in open(p) if l.strip()] if os.path.exists(p) else []
    def text(name):
        p = os.path.join(STATE, name)
        return open(p).read().strip() if os.path.exists(p) else None
    out = {"facts": j("engines.json", {}),
           "config": {"node_image": NODE_IMAGE, "pause_image": pause_image(), "job_image": JOB_IMAGE, "load_image": LOAD_IMAGE,
                      "orbstack_config_before": text("orbstack-config-before.txt"), "orbstack_config_after": text("orbstack-config-after.txt"),
                      "micropod_machine_json": j("state/micropod-machine.json"), "context_moves": text("context-moves"),
                      "skipped": text("skipped"), "rounds_done": text("rounds-done")},
           "medians": j("summary.json", {}).get("medians"), "failures": j("summary.json", {}).get("failures"),
           "samples": lines("samples.jsonl"), "once": lines("once.jsonl"),
           # Hand-written notes on events during the run (notes.jsonl in the receipt), if any.
           "notes": lines("notes.jsonl")}
    doc = json.dumps(out, indent=1, ensure_ascii=False)
    # Shorter, machine-independent paths: the receipt as <receipt>, the home directory as ~.
    for real, short in ((os.path.realpath(R), "<receipt>"), (R, "<receipt>"), (os.path.expanduser("~"), "~")):
        doc = doc.replace(json.dumps(real)[1:-1], short)
    with open(path, "w") as f:
        f.write(doc + "\n")


def main():
    cmd = sys.argv[1]
    if cmd == "facts":
        facts()
    elif cmd == "summary":
        summary()
    elif cmd == "report":
        report(sys.argv[2])
    elif cmd == "measure":
        a = sys.argv[2:]
        opts = dict(zip(a[::2], a[1::2]))
        rc = measure(opts["--engines"].split(","), opts["--scenarios"].split(","), int(opts["--rounds"]))
        summary()
        sys.exit(rc)
    else:
        raise SystemExit("unknown command " + cmd)


if __name__ == "__main__":
    main()
