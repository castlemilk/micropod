#!/usr/bin/env python3
"""The battle gate's 1 Hz sampler (rigop-scripts/sampler.py, pointed at a
throwaway root): guest capacity and engine metrics over the machine's socket,
the VMM's own telemetry and resident size, and the Mac's load and memory
pressure. TSV to stdout, one row a second, `t` in Unix seconds.

    sampler.py ROOT
"""
import http.client
import json
import os
import socket
import subprocess
import sys
import time

ROOT = sys.argv[1]
SOCK = os.path.join(ROOT, "run", "docker.sock")
TEL = os.path.join(ROOT, "run", "vmm-telemetry.sock")


class U(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("d", timeout=5)
        self.p = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(5)
        self.sock.connect(self.p)


def get(path, sock=SOCK):
    c = U(sock)
    try:
        c.request("GET", path)
        r = c.getresponse()
        body = r.read()
        return json.loads(body) if sock == SOCK else body.decode(errors="replace")
    finally:
        c.close()


def vmm_pid():
    try:
        pid = json.load(open(os.path.join(ROOT, "run", "state.json"))).get("vmmPID")
        return pid if isinstance(pid, int) else None
    except (OSError, ValueError):
        return None


cols = ("t host_load1 host_mem_level host_free_pct g_load1 g_busy_cpus g_mem_avail_gib g_psi_cpu10 g_psi_mem10 g_psi_memfull10 "
        "g_psi_io10 running starting total families headroom limited_by under_pressure start_p50 start_p95 open_files procs "
        "engine_fds engine_rss_mib containerd_fds containerd_rss_mib shims_n shims_rss_mib os_free_gib cache_free_gib conntrack "
        "api_requests api_5xx runtime_failures mp_kills vmm_pid vmm_rss_mib vmm_footprint_mib vmm_blk_read_mib vmm_net_rx_mib "
        "egress_refused_host").split()
print("\t".join(cols), flush=True)
prev = None
while True:
    t = time.time()
    row = {"t": "%.1f" % t}
    try:
        o = subprocess.run(["sysctl", "-n", "vm.loadavg", "kern.memorystatus_vm_pressure_level", "kern.memorystatus_level"],
                           capture_output=True, text=True, timeout=3).stdout.split("\n")
        row["host_load1"] = o[0].split()[1]
        row["host_mem_level"] = o[1].strip()
        row["host_free_pct"] = o[2].strip()
    except Exception:  # noqa: BLE001
        pass
    try:
        c = get("/micropod/capacity")
        m = get("/micropod/metrics?host=1")
        h = m.get("host", {})
        pg = h.get("process_groups", {})
        u = c.get("usage", {})
        p = c["pressure"]
        k = c["containers"]
        e = c["engine"]
        hr = c["headroom"]
        busy = h.get("cpu_busy_usec", 0)
        row.update(
            g_load1=u.get("load1", ""), g_busy_cpus=("%.2f" % ((busy - prev[0]) / 1e6 / (t - prev[1])) if prev else ""),
            g_mem_avail_gib="%.2f" % (h.get("memory_available_bytes", 0) / 2**30), g_psi_cpu10=p["cpu"]["some"]["avg10"],
            g_psi_mem10=p["memory"]["some"]["avg10"], g_psi_memfull10=p["memory"]["full"]["avg10"], g_psi_io10=p["io"]["some"]["avg10"],
            running=k["running"], starting=k["starting"], total=k["total"], families=len(k.get("families") or []),
            headroom=hr["containers"], limited_by=hr.get("limited_by", ""),
            under_pressure=",".join(hr.get("reasons") or []) or hr.get("under_pressure"),
            start_p50=e["start_p50_ms"], start_p95=e["start_p95_ms"], open_files=h.get("open_files", ""), procs=h.get("processes", ""),
            engine_fds=pg.get("engine", {}).get("fds", ""), engine_rss_mib="%.0f" % (pg.get("engine", {}).get("rss_bytes", 0) / 2**20),
            containerd_fds=pg.get("containerd", {}).get("fds", ""),
            containerd_rss_mib="%.0f" % (pg.get("containerd", {}).get("rss_bytes", 0) / 2**20),
            shims_n=pg.get("shims", {}).get("count", 0), shims_rss_mib="%.0f" % (pg.get("shims", {}).get("rss_bytes", 0) / 2**20),
            os_free_gib="%.2f" % (c["disks"]["os"]["free_bytes"] / 2**30), cache_free_gib="%.2f" % (c["disks"]["cache"]["free_bytes"] / 2**30),
            conntrack=h.get("conntrack_entries", ""), api_requests=m.get("api", {}).get("requests_total", ""),
            api_5xx=m.get("api", {}).get("errors_5xx", ""), runtime_failures=m.get("runtime_failures", ""),
            mp_kills=m.get("memory_pressure_kills_total", ""))
        prev = (busy, t)
    except Exception as ex:  # noqa: BLE001 - an engine that does not answer is a sample too
        row["limited_by"] = "ERR:%s" % type(ex).__name__
    pid = vmm_pid()
    if pid:
        row["vmm_pid"] = pid
        rss = subprocess.run(["ps", "-o", "rss=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        if rss.isdigit():
            row["vmm_rss_mib"] = "%.0f" % (int(rss) / 1024)
    try:
        tel = {}
        for line in get("/metrics", TEL).splitlines():
            if line and not line.startswith("#"):
                k, _, v = line.rpartition(" ")
                tel[k] = v
        row["vmm_footprint_mib"] = "%.0f" % (float(tel.get("micropod_vmm_host_phys_footprint_bytes", 0)) / 2**20)
        row["vmm_blk_read_mib"] = "%.0f" % (float(tel.get('micropod_vmm_blk_bytes_total{op="read"}', 0)) / 2**20)
        row["vmm_net_rx_mib"] = "%.1f" % (float(tel.get('micropod_vmm_net_bytes_total{dir="rx"}', 0)) / 2**20)
        row["egress_refused_host"] = tel.get('micropod_vmm_egress_refused_total{target="host_address"}', "")
    except Exception:  # noqa: BLE001
        pass
    print("\t".join(str(row.get(x, "")) for x in cols), flush=True)
    time.sleep(max(0, 1 - (time.time() - t)))
