"""Job families for the battle gate: what one CI job does to the engine, sent
as a macOS runner's job sends it (the machine's socket with the job's
X-Micropod-Family header, as `cuttle rig gha-docker` does), so the engine
stamps the family on everything the job makes and its prune at the end of the
job removes exactly that.

A job, in order (each container labelled bt.run / bt.scn / bt.fam):

  pull     docker pull of an image the machine has (under imageNames family:
           the registry is asked what the tag names, the bytes come from the
           store)
  net      the job's own network
  svc      a service container on it (redis, as a job's `services:`)
  go       a Go build with the dependency caches of its project's scope (a
           trusted family writes the stores, an untrusted one reads them)
  pnpm     a pnpm install with the caches, from a lockfile
  client   a client container that reaches the service by its alias
  prune    POST /micropod/families/prune?family=<job>, as at the end of a job

and, for the scenarios that disturb the machine with jobs in flight, sleep
and busy (detached containers that keep running) and hold (a step whose
POST /wait is open).

Every number the driver judges comes from here: client-side create and start
latency, exit codes, HTTP statuses (5xx counted), the family's wall time.
"""
import json
import random
import threading
import time
import urllib.parse

from lib import ApiError, frames

GO_MAIN = r'''package main

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

const job = "%s"

func main() {
	g, _ := errgroup.WithContext(context.Background())
	n := make([]int, 8)
	for i := range n {
		g.Go(func() error { n[i] = len(uuid.NewString()); return nil })
	}
	_ = g.Wait()
	fmt.Println("ok", job, n[0])
}
'''
GO_MOD = "module bt/app\n\ngo 1.25\n\nrequire (\n\tgithub.com/google/uuid v1.6.0\n\tgolang.org/x/sync v0.10.0\n)\n"
PKG_JSON = json.dumps({"name": "bt-app", "version": "1.0.0", "private": True, "packageManager": "pnpm@9.15.9",
                       "dependencies": {"is-number": "7.0.0", "left-pad": "1.3.0", "ms": "2.1.3"}})

# A trusted warm-up job runs these with tidy/no lockfile and prints what the
# readers then get as files: go.sum and pnpm-lock.yaml.
GO_SCRIPT = r'''set -e
mkdir -p /src && cd /src
printf '%s' "$BT_GO_MOD" > go.mod
printf '%s' "$BT_GO_MAIN" > main.go
if [ -n "$BT_GO_SUM" ]; then printf '%s' "$BT_GO_SUM" | base64 -d > go.sum; else go mod tidy; echo "@@GOSUM@@"; base64 go.sum | tr -d '\n'; echo; echo "@@END@@"; fi
go build -o /tmp/app . && /tmp/app
'''
PNPM_SCRIPT = r'''set -e
export COREPACK_ENABLE_DOWNLOAD_PROMPT=0 CI=1
mkdir -p /app && cd /app
printf '%s' "$BT_PKG" > package.json
corepack enable
if [ -n "$BT_LOCK" ]; then printf '%s' "$BT_LOCK" | base64 -d > pnpm-lock.yaml; pnpm install --frozen-lockfile --prefer-offline --reporter=append-only; else pnpm install --reporter=append-only; echo "@@LOCK@@"; base64 pnpm-lock.yaml | tr -d '\n'; echo; echo "@@END@@"; fi
node -e 'console.log("ok", require("is-number")(7), require("left-pad")("x", 3), require("ms")("2h"))'
'''
SVC_CLIENT = 'for i in $(seq 1 100); do redis-cli -h svc ping 2>/dev/null | grep -q PONG && echo PONG && exit 0; sleep 0.2; done; exit 1'


class Images:
    def __init__(self, registry="mirror.gcr.io/library"):
        r = registry.rstrip("/")
        self.alpine = r + "/alpine:3.20"
        self.golang = r + "/golang:1.25-alpine"
        self.node = r + "/node:22-alpine"
        self.redis = r + "/redis:7-alpine"
        self.docker = r + "/docker:27-cli"

    def all(self):
        return [self.alpine, self.golang, self.node, self.redis, self.docker]


class Warm:
    """What the trusted warm-up job of each project scope printed."""

    def __init__(self):
        self.go_sum = {}
        self.lock = {}


def split_ref(ref):
    name, _, tag = ref.rpartition(":")
    if "/" in tag or not name:
        return ref, "latest"
    return name, tag


class Family:
    """One job. run() never raises: what went wrong is in .errors."""

    def __init__(self, gate, scn, idx, images, scope, trusted, warm, plan=("pull", "net", "svc", "go", "pnpm", "client", "prune"),
                 limits=True, wait_budget=900, pull_image=None, extra_labels=None):
        self.g = gate
        self.scn = scn
        self.name = "bt-%s-%s-%03d" % (gate.run, scn, idx)
        self.images = images
        self.scope = scope
        self.trusted = trusted
        self.warm = warm
        self.plan = plan
        self.limits = limits
        self.wait_budget = wait_budget
        self.pull_image = pull_image
        self.extra = extra_labels or {}
        self.errors = []
        self.steps = []
        self.http5xx = 0
        self.statuses = {}
        self.containers = []
        self.wall = None
        self.ok = None
        self.stop = threading.Event()
        self.current = None

    # -------------------------------------------------------------- HTTP
    def call(self, method, path, body=None, timeout=300):
        st, p = self.g.call(method, path, body, family=self.name, timeout=timeout)
        self.statuses[st] = self.statuses.get(st, 0) + 1
        if st >= 500:
            self.http5xx += 1
        return st, p

    def jcall(self, method, path, body=None, want=(200,), timeout=300):
        st, p = self.call(method, path, body, timeout)
        if st not in want:
            raise ApiError(method, path, st, p)
        return json.loads(p) if p else None

    def labels(self, step):
        lb = {"bt.run": self.g.run, "bt.scn": self.scn, "bt.fam": self.name, "bt.step": step}
        lb.update(self.extra)
        return lb

    # ---------------------------------------------------------- one container
    def container(self, step, image, cmd, env=None, caches=False, memory=1 << 30, cpus=2.0, network=None, alias=None,
                  detach=False, expect_exit=0):
        rec = {"step": step, "image": image}
        self.steps.append(rec)
        labels = self.labels(step)
        if caches:
            labels.update({"io.micropod.cache": "auto", "io.micropod.cache.scope": self.scope})
            if self.trusted:
                labels["io.micropod.cache.trust"] = "trusted"
        hc = {}
        if self.limits and memory:
            hc["Memory"] = memory
        if self.limits and cpus:
            hc["NanoCpus"] = int(cpus * 1e9)
        body = {"Image": image, "Cmd": cmd, "Env": env or [], "Labels": labels, "HostConfig": hc}
        if network:
            hc["NetworkMode"] = network
            if alias:
                body["NetworkingConfig"] = {"EndpointsConfig": {network: {"Aliases": [alias]}}}
        t0 = time.perf_counter()
        cid = self.jcall("POST", "/containers/create?name=%s-%s" % (self.name, step), body, want=(201,))["Id"]
        rec["create_ms"] = (time.perf_counter() - t0) * 1000
        rec["id"] = cid
        self.containers.append(cid)
        self.current = cid
        t1 = time.perf_counter()
        st, p = self.call("POST", "/containers/%s/start" % cid)
        rec["start_ms"] = (time.perf_counter() - t1) * 1000
        rec["start_status"] = st
        if st not in (204, 304):
            raise ApiError("POST", "/containers/%s/start" % step, st, p)
        if detach:
            return cid
        t2 = time.perf_counter()
        w = self.jcall("POST", "/containers/%s/wait?condition=not-running" % cid, timeout=self.wait_budget)
        rec["run_s"] = time.perf_counter() - t2
        rec["exit"] = w.get("StatusCode")
        st, raw = self.call("GET", "/containers/%s/logs?stdout=1&stderr=1&tail=200" % cid, timeout=60)
        rec["log"] = frames(raw) if st == 200 else ""
        if rec["exit"] != expect_exit:
            raise RuntimeError("%s exited %s: %s" % (step, rec["exit"], rec["log"][-600:]))
        st, p = self.call("DELETE", "/containers/%s?force=1" % cid, timeout=120)
        if st not in (204, 404):
            raise ApiError("DELETE", "/containers/%s" % step, st, p)
        self.current = None
        return cid

    # ------------------------------------------------------------------ steps
    def pull(self):
        ref = self.pull_image or random.choice([self.images.alpine, self.images.redis, self.images.golang, self.images.node])
        name, tag = split_ref(ref)
        t0 = time.perf_counter()
        st, p = self.call("POST", "/images/create?fromImage=%s&tag=%s" % (urllib.parse.quote(name, safe=""), tag), timeout=600)
        rec = {"step": "pull", "image": ref, "status": st, "pull_ms": (time.perf_counter() - t0) * 1000}
        self.steps.append(rec)
        errs = [l for l in p.decode(errors="replace").splitlines() if '"error' in l]
        if st != 200 or errs:
            raise RuntimeError("pull %s: HTTP %d %s" % (ref, st, (errs or [p[:300].decode(errors="replace")])[0][:300]))

    def go(self):
        env = ["BT_GO_MOD=" + GO_MOD, "BT_GO_MAIN=" + GO_MAIN % self.name]
        if self.warm and self.scope in self.warm.go_sum:
            env.append("BT_GO_SUM=" + self.warm.go_sum[self.scope])
        self.container("go", self.images.golang, ["sh", "-c", GO_SCRIPT], env, caches=True)
        log = self.steps[-1].get("log", "")
        if "@@GOSUM@@" in log and self.warm is not None:
            self.warm.go_sum[self.scope] = log.split("@@GOSUM@@", 1)[1].split("@@END@@", 1)[0].strip()

    def pnpm(self):
        env = ["BT_PKG=" + PKG_JSON]
        if self.warm and self.scope in self.warm.lock:
            env.append("BT_LOCK=" + self.warm.lock[self.scope])
        self.container("pnpm", self.images.node, ["sh", "-c", PNPM_SCRIPT], env, caches=True)
        log = self.steps[-1].get("log", "")
        if "@@LOCK@@" in log and self.warm is not None:
            self.warm.lock[self.scope] = log.split("@@LOCK@@", 1)[1].split("@@END@@", 1)[0].strip()

    def run(self):
        t0 = time.perf_counter()
        net = self.name + "-net"
        try:
            for step in self.plan:
                if self.stop.is_set():
                    break
                if step == "pull":
                    self.pull()
                elif step == "net":
                    self.jcall("POST", "/networks/create", {"Name": net, "Labels": self.labels("net"), "CheckDuplicate": True}, want=(201,))
                elif step == "svc":
                    self.container("svc", self.images.redis, ["redis-server", "--save", "", "--appendonly", "no"], memory=256 << 20,
                                   cpus=0.5, network=net, alias="svc", detach=True)
                elif step == "go":
                    self.go()
                elif step == "pnpm":
                    self.pnpm()
                elif step == "client":
                    self.container("client", self.images.redis, ["sh", "-c", SVC_CLIENT], memory=128 << 20, cpus=0.5, network=net)
                elif step == "sleep":
                    self.container("sleep", self.images.alpine, ["sh", "-c", "sleep 600"], memory=64 << 20, cpus=0.25, detach=True)
                elif step == "hold":
                    # A step whose wait is open (a long test run): the client
                    # holds POST /wait until the container exits.
                    self.container("hold", self.images.alpine, ["sleep", "300"], memory=64 << 20, cpus=0.25)
                elif step == "busy":
                    # A step that keeps running (a long build), for scenarios
                    # that disturb the machine with jobs in flight.
                    self.container("busy", self.images.alpine, ["sh", "-c", "i=0; while :; do i=$((i+1)); echo $i > /tmp/n; done"],
                                   memory=128 << 20, cpus=0.5, detach=True)
                elif step == "prune":
                    self.prune()
            self.ok = not self.errors
        except Exception as e:  # noqa: BLE001 - a job's failure is a result
            self.errors.append("%s: %s" % (type(e).__name__, str(e)[:600]))
            self.ok = False
            if "prune" in self.plan and not self.stop.is_set():
                try:
                    self.prune()
                except Exception as e2:  # noqa: BLE001
                    self.errors.append("prune after failure: %s" % e2)
        self.wall = time.perf_counter() - t0
        return self

    def prune(self):
        t0 = time.perf_counter()
        d = self.jcall("POST", "/micropod/families/prune?family=" + urllib.parse.quote(self.name), timeout=300)
        self.steps.append({"step": "prune", "prune_ms": (time.perf_counter() - t0) * 1000, "removed": {k: len(d.get(k) or []) for k in ("containers", "networks", "volumes", "images")},
                           "errors": d.get("errors"), "remaining": d.get("remaining")})
        if d.get("errors") or d.get("remaining"):
            raise RuntimeError("prune of %s: errors %s remaining %s" % (self.name, d.get("errors"), d.get("remaining")))
        return d

    def summary(self):
        return {"family": self.name, "ok": self.ok, "trusted": self.trusted, "scope": self.scope, "wall_s": self.wall,
                "errors": self.errors, "http5xx": self.http5xx, "statuses": self.statuses,
                "steps": [{k: v for k, v in s.items() if k != "log"} for s in self.steps]}


def run_families(families, stagger_s=0.0):
    """Start every family at once (each its own thread, a small random stagger
    within stagger_s as jobs arriving together have), wait for all."""
    th = []
    for f in families:
        def go(f=f):
            if stagger_s:
                time.sleep(random.uniform(0, stagger_s))
            f.run()
        t = threading.Thread(target=go, daemon=True)
        t.start()
        th.append(t)
    for t in th:
        t.join()
    return families
