"""Shared pieces of the battle gate (scripts/gates/battle.sh): the throwaway
machine's sockets, the receipt's checks and metrics, snapshots of what the
engine and the VMM report, the Mac's load guard, the guest agent, and proof
that a pid is this root's own VMM before it is ever signalled.

Nothing here knows the rig: every path comes from the throwaway root the
driver is given, and battle.sh refuses a root outside /tmp.
"""
import http.client
import json
import os
import re
import socket
import subprocess
import threading
import time

API = "/v1.47"


class Gate:
    def __init__(self, root, receipt, run, workspace):
        self.root = root
        self.receipt = receipt
        self.run = run
        self.ws = workspace
        self.sock = os.path.join(root, "run", "docker.sock")
        self.tel = os.path.join(root, "run", "vmm-telemetry.sock")
        self.state_path = os.path.join(root, "run", "state.json")
        self.checks_path = os.path.join(receipt, "checks.tsv")
        self.metrics_path = os.path.join(receipt, "metrics.tsv")
        self.evid = os.path.join(receipt, "evidence")
        os.makedirs(self.evid, exist_ok=True)
        self.counters = {}
        self.lock = threading.Lock()
        self.max_load = float(os.environ.get("GATE_MAX_LOAD", "40"))
        self.load_log = []  # (t, load1, scenario) whenever the guard looked

    # ----------------------------------------------------------------- receipt
    def log(self, msg):
        print(time.strftime("%H:%M:%S") + " battle: " + msg, flush=True)

    def check(self, section, label, got, want, ok, evidence=""):
        with self.lock:
            n = self.counters[section] = self.counters.get(section, 0) + 1
            cid = "%s-%02d" % (section, n)
            line = "\t".join(str(x).replace("\t", " ").replace("\n", " ")[:900] for x in
                             (cid, section, "pass" if ok else "fail", label, got, want, evidence))
            with open(self.checks_path, "a") as f:
                f.write(line + "\n")
        print(("  ok   " if ok else "  FAIL ") + cid + " " + label + ("" if ok else " (got '%s', want %s)" % (str(got)[:400], want)), flush=True)
        return bool(ok)

    def metric(self, section, name, value, unit=""):
        if isinstance(value, float):
            value = round(value, 4)
        with self.lock, open(self.metrics_path, "a") as f:
            f.write("%s\t%s\t%s\t%s\n" % (section, name, value, unit))

    def save(self, name, obj):
        p = os.path.join(self.evid, name)
        with open(p, "w") as f:
            if isinstance(obj, (dict, list)):
                json.dump(obj, f, indent=1, default=str)
            else:
                f.write(str(obj))
        return "evidence/" + name

    # ------------------------------------------------------------------- HTTP
    def call(self, method, path, body=None, headers=None, timeout=120, family=None, sock=None):
        """One request on the machine's socket: (status, bytes). A path that
        starts with /micropod or /_ping is the engine's own, else a Docker API
        route under /v1.47."""
        c = _Unix(sock or self.sock, timeout)
        h = dict(headers or {})
        if family:
            h["X-Micropod-Family"] = family
        data = None
        if body is not None:
            data = body if isinstance(body, bytes) else json.dumps(body).encode()
            h.setdefault("Content-Type", "application/json")
        p = path if path.startswith(("/micropod", "/_ping", "/v1.")) else API + path
        try:
            c.request(method, p, body=data, headers=h)
            r = c.getresponse()
            return r.status, r.read()
        finally:
            c.close()

    def jcall(self, method, path, body=None, want=(200,), **kw):
        st, p = self.call(method, path, body, **kw)
        if st not in want:
            raise ApiError(method, path, st, p)
        return json.loads(p) if p else None

    def ping(self, timeout=3):
        try:
            st, p = self.call("GET", "/_ping", timeout=timeout)
            return st == 200 and p.strip() == b"OK"
        except OSError:
            return False

    def metrics(self):
        return self.jcall("GET", "/micropod/metrics?host=1", timeout=20)

    def capacity(self):
        return self.jcall("GET", "/micropod/capacity", timeout=20)

    def caches(self):
        return self.jcall("GET", "/micropod/caches", timeout=60)

    def telemetry(self):
        """The VMM's Prometheus text, as {"name{labels}": value}."""
        c = _Unix(self.tel, 5)
        try:
            c.request("GET", "/metrics")
            r = c.getresponse()
            text = r.read().decode(errors="replace")
        finally:
            c.close()
        out = {}
        for line in text.splitlines():
            if not line or line.startswith("#"):
                continue
            k, _, v = line.rpartition(" ")
            try:
                out[k] = float(v)
            except ValueError:
                pass
        return out

    def state(self):
        try:
            with open(self.state_path) as f:
                return json.load(f)
        except (OSError, ValueError):
            return {}

    # ------------------------------------------------------------- the VMM pid
    def my_vmm(self):
        """This root's VMM pid, proven by its command line (its binary in the
        root, its disk in the root); None for anything else."""
        pid = self.state().get("vmmPID")
        if not isinstance(pid, int):
            return None
        cmd = subprocess.run(["ps", "-o", "command=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        roots = {self.root, os.path.realpath(self.root)}
        if any(re.match(re.escape(r) + r"(/versions/[^/ ]+)?/micropod-vmm ", cmd) and ("--disk " + r + "/") in cmd for r in roots):
            return pid
        return None

    def vmm_rss(self, pid):
        out = subprocess.run(["ps", "-o", "rss=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        return int(out) * 1024 if out.isdigit() else None

    def wait_engine(self, old_pid=None, budget=300):
        """Wait for a relaunched (or the same) VMM's engine to answer _ping;
        seconds it took, or None."""
        t0 = time.time()
        while time.time() - t0 < budget:
            pid = self.state().get("vmmPID")
            if (old_pid is None or pid not in (None, old_pid)) and self.ping(2):
                return time.time() - t0
            time.sleep(0.1)
        return None

    # ------------------------------------------------------------ the guest
    def guest(self, script, timeout=120):
        """Run a shell script as root in the guest through the throwaway's
        agent (battle/guest-agent.sh); its output, or None without an agent."""
        q = os.path.join(self.ws, ".battle-agent")
        if not os.path.exists(os.path.join(q, "agent.log")):
            return None
        rid = "g%d%06d" % (time.time() * 1000, threading.get_ident() % 1000000)
        with open(os.path.join(q, rid + ".tmp"), "w") as f:
            f.write(script + "\n")
        os.rename(os.path.join(q, rid + ".tmp"), os.path.join(q, rid + ".req"))
        end = time.time() + timeout
        while time.time() < end:
            if os.path.exists(os.path.join(q, rid + ".done")):
                try:
                    with open(os.path.join(q, rid + ".out"), errors="replace") as f:
                        out = f.read()
                finally:
                    for ext in (".done", ".out"):
                        try:
                            os.unlink(os.path.join(q, rid + ext))
                        except OSError:
                            pass
                return out
            time.sleep(0.1)
        return None

    def guest_facts(self):
        out = self.guest(
            "C=/opt/micropod-oci/runner/bin/ctr\n"
            "echo snapshots=$($C -n k8s.io snapshots ls 2>/dev/null | tail -n +2 | wc -l)\n"
            "echo snapshots_moby=$($C -n moby snapshots ls 2>/dev/null | tail -n +2 | wc -l)\n"
            "echo leases=$($C -n k8s.io leases ls 2>/dev/null | tail -n +2 | wc -l)\n"
            "echo mounts=$(wc -l < /proc/mounts)\n"
            "echo overlay_mounts=$(grep -c ' overlay ' /proc/mounts)\n"
            "echo shims=$(pgrep -c -f containerd-shim)\n"
            "echo oom_lines=$(dmesg 2>/dev/null | grep -c 'Memory cgroup out of memory')\n"
            "echo ext4_errors=$(dmesg 2>/dev/null | grep -ciE 'EXT4-fs error|I/O error|journal.*abort')\n"
            "e=$(pgrep -f 'runner/bin/job engine' | head -1)\n"
            "echo engine_fd_sockets=$(ls -l /proc/$e/fd 2>/dev/null | grep -c 'socket:')\n"
            "echo engine_fd_files=$(ls -l /proc/$e/fd 2>/dev/null | grep -vc 'socket:')\n"
            "echo tcp_established_443=$(awk '$4==\"01\" && $3 ~ /:01BB$/' /proc/net/tcp /proc/net/tcp6 2>/dev/null | wc -l)\n", 60)
        if out is None:
            return None
        facts = {}
        for line in out.splitlines():
            k, _, v = line.partition("=")
            if v.strip().lstrip("-").isdigit():
                facts[k] = int(v.strip())
        return facts

    # ----------------------------------------------------------- snapshots
    def snapshot(self, tag):
        """What the engine and the VMM report now, saved as evidence."""
        snap = {"t": time.time(), "tag": tag, "mac_load1": mac_load()}
        for name, fn in (("metrics", self.metrics), ("capacity", self.capacity), ("caches", self.caches), ("telemetry", self.telemetry)):
            try:
                snap[name] = fn()
            except Exception as e:  # noqa: BLE001 - a missing reading is evidence too
                snap[name] = {"_error": "%s: %s" % (type(e).__name__, e)}
        try:
            snap["system_df"] = self.jcall("GET", "/system/df", timeout=60)
            snap["system_df"] = {k: (len(v) if isinstance(v, list) else v) for k, v in snap["system_df"].items()}
        except Exception as e:  # noqa: BLE001
            snap["system_df"] = {"_error": str(e)}
        st = self.state()
        snap["state"] = {k: st.get(k) for k in ("vmmPID", "restartCount", "phase", "readyAt", "lastExit", "watchdogRestarts", "loadedPayloadPath")}
        pid = self.my_vmm()
        snap["vmm_rss_bytes"] = self.vmm_rss(pid) if pid else None
        snap["guest"] = self.guest_facts()
        self.save("snap-%s.json" % tag, snap)
        return snap

    # --------------------------------------------------------------- leaks
    def leftovers(self, label):
        """Containers, networks and volumes carrying label (k=v), and the
        families the capacity report still counts whose name starts with
        bt-<run>."""
        flt = json.dumps({"label": [label]})
        q = "filters=" + _q(flt)
        cs = self.jcall("GET", "/containers/json?all=1&" + q)
        ns = self.jcall("GET", "/networks?" + q)
        vs = (self.jcall("GET", "/volumes?" + q) or {}).get("Volumes") or []
        fams = [f.get("name") for f in (self.capacity()["containers"].get("families") or []) if str(f.get("name", "")).startswith("bt-" + self.run)]
        return {"containers": [c["Names"][0] if c.get("Names") else c["Id"][:12] for c in cs],
                "networks": [n["Name"] for n in ns], "volumes": [v["Name"] for v in vs], "families": fams}

    # ------------------------------------------------------------- the Mac
    def guard_load(self, scenario, budget=1800):
        """Pause while the Mac's 1-minute load is above GATE_MAX_LOAD; False
        when it stayed above it for budget seconds."""
        t0 = time.time()
        warned = False
        while True:
            load = mac_load()
            self.load_log.append((time.time(), load, scenario))
            if load is None or load <= self.max_load:
                return True
            if not warned:
                self.log("the Mac's 1-minute load is %.1f (> %.0f): pausing %s" % (load, self.max_load, scenario))
                warned = True
            if time.time() - t0 > budget:
                return False
            time.sleep(15)


class ApiError(RuntimeError):
    def __init__(self, method, path, status, body):
        super().__init__("%s %s: HTTP %d %s" % (method, path, status, body[:400].decode(errors="replace") if isinstance(body, bytes) else body))
        self.status = status
        self.body = body


class _Unix(http.client.HTTPConnection):
    def __init__(self, path, timeout):
        super().__init__("d", timeout=timeout)
        self.unix_path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.unix_path)


def _q(s):
    import urllib.parse
    return urllib.parse.quote(s, safe="")


def mac_load():
    try:
        out = subprocess.run(["sysctl", "-n", "vm.loadavg"], capture_output=True, text=True, timeout=5).stdout
        return float(out.split()[1])
    except Exception:  # noqa: BLE001
        return None


def pct(values, p):
    v = sorted(x for x in values if x is not None)
    if not v:
        return None
    return v[min(len(v) - 1, int(round(p / 100.0 * (len(v) - 1))))]


def frames(raw):
    """Docker's multiplexed log stream to text."""
    out, i = b"", 0
    if raw[:1] in (b"\x00", b"\x01", b"\x02") and len(raw) >= 8:
        while i + 8 <= len(raw):
            n = int.from_bytes(raw[i + 4:i + 8], "big")
            out += raw[i + 8:i + 8 + n]
            i += 8 + n
        return out.decode(errors="replace")
    return raw.decode(errors="replace")


def delta(after, before, key):
    try:
        return after[key] - before[key]
    except (KeyError, TypeError):
        return None


def pg(snap, group, field):
    """A process group's field from a snapshot's host metrics (engine,
    containerd, shims)."""
    try:
        return snap["metrics"]["host"]["process_groups"].get(group, {}).get(field, 0)
    except (KeyError, TypeError, AttributeError):
        return None
