package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Open the pause process's namespace before it can be reused. Never modify the
// worker network namespace, even if CRI returns an unexpected process.
func (n node) podNetwork(ctx context.Context, id string) (*os.File, error) {
	return n.podNamespace(ctx, id, "net")
}

type podStatusCacheKey struct{}

// podStatusCache memoizes PodSandboxStatus(Verbose: true) responses per pod ID
// for the lifetime of a single container start so attest, publish,
// configurePodNetwork, direct.attach, openDockerBridgeSandbox and
// setPodHostname share one CRI RPC instead of issuing up to five identical
// round-trips. Every podNamespace call still verifies /proc/<pid>/cgroup and
// namespace identity on each open.
type podStatusCache struct {
	mu      sync.Mutex
	entries map[string]*cri.PodSandboxStatusResponse
}

func withPodStatusCache(ctx context.Context) context.Context {
	if ctx.Value(podStatusCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, podStatusCacheKey{}, &podStatusCache{})
}

func (n node) cachedPodSandboxStatus(ctx context.Context, id string, verbose bool) (*cri.PodSandboxStatusResponse, error) {
	cache, _ := ctx.Value(podStatusCacheKey{}).(*podStatusCache)
	if cache == nil {
		return n.runtime.PodSandboxStatus(ctx, &cri.PodSandboxStatusRequest{PodSandboxId: id, Verbose: verbose})
	}
	cache.mu.Lock()
	resp := cache.entries[id]
	cache.mu.Unlock()
	if resp != nil && (!verbose || resp.GetInfo()["info"] != "") {
		return resp, nil
	}
	// Request Verbose: true once so both network status and pause PID are cached.
	r, err := n.runtime.PodSandboxStatus(ctx, &cri.PodSandboxStatusRequest{PodSandboxId: id, Verbose: true})
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	if cache.entries == nil {
		cache.entries = map[string]*cri.PodSandboxStatusResponse{id: r}
	} else {
		cache.entries[id] = r
	}
	cache.mu.Unlock()
	return r, nil
}

// podNamespace opens the pod's namespace kind (net, uts) through its pause
// process, refusing one that is the engine's own.
func (n node) podNamespace(ctx context.Context, id, kind string) (*os.File, error) {
	r, err := n.cachedPodSandboxStatus(ctx, id, true)
	if err != nil {
		return nil, err
	}
	st := r.GetStatus()
	if st.GetId() != id || st.GetMetadata().GetNamespace() != "micropod-ci" || st.GetMetadata().GetUid() != st.GetLabels()[owner] || !jobID.MatchString(st.GetLabels()[owner]) || st.GetRuntimeHandler() != "crun" {
		return nil, errors.New("network setup requires an owned crun pod")
	}
	var info struct{ Pid int }
	if json.Unmarshal([]byte(r.Info["info"]), &info) != nil || info.Pid <= 1 {
		return nil, errors.New("missing pod namespace")
	}
	process, err := os.Open(fmt.Sprintf("/proc/%d", info.Pid))
	if err != nil {
		return nil, err
	}
	defer process.Close()
	pinned := filepath.Join("/proc/self/fd", strconv.Itoa(int(process.Fd())))
	membership, err := os.ReadFile(filepath.Join(pinned, "cgroup"))
	if err != nil {
		return nil, err
	}
	cgroup, ok := strings.CutPrefix(strings.TrimSpace(string(membership)), "0::")
	if !ok || !filepath.IsAbs(cgroup) || filepath.Clean(cgroup) != cgroup || filepath.Base(cgroup) != id {
		return nil, errors.New("pause process no longer belongs to the requested pod")
	}
	f, err := os.Open(filepath.Join(pinned, "ns", kind))
	if err != nil {
		return nil, err
	}
	ours, err := os.Stat(filepath.Join("/proc/self/ns", kind))
	if err == nil {
		var theirs os.FileInfo
		theirs, err = f.Stat()
		if err == nil && os.SameFile(ours, theirs) {
			err = errors.New("pod is in the worker namespace")
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Prepared pods already have a network namespace. Apply all validated netns
// sysctls in a single nsenter + sysctl call before the container starts.
func (n node) setPodSysctls(ctx context.Context, podID string, sysctls map[string]string) error {
	if len(sysctls) == 0 {
		return nil
	}
	ns, err := n.podNetwork(ctx, podID)
	if err != nil {
		return err
	}
	defer ns.Close()
	args := make([]string, 0, 5+len(sysctls))
	args = append(args, "--net=/proc/self/fd/3", "--", "sysctl", "-qw")
	for k, v := range sysctls {
		args = append(args, k+"="+v)
	}
	cmd := exec.CommandContext(ctx, "nsenter", args...)
	cmd.ExtraFiles = []*os.File{ns}
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("set pod sysctls: %w: %.1024s", err, output)
	}
	return nil
}

func configurePodNetwork(ctx context.Context, n node, id string, network *workerNetwork, ip string) (string, error) {
	ns, err := n.podNetwork(ctx, id)
	if err != nil {
		return "", err
	}
	defer ns.Close()
	pod, err := netlink.NewHandleAt(netns.NsHandle(ns.Fd()), unix.NETLINK_ROUTE)
	if err != nil {
		return "", err
	}
	defer pod.Close()
	link, err := pod.LinkByName("eth0")
	if err != nil {
		return "", err
	}
	if network != nil && network.Driver == "bridge" {
		return network.moveBridgeEndpoint(pod, link, ip)
	}
	if err := pod.LinkDel(link); err != nil {
		return "", err
	}
	if network == nil {
		return "", nil
	} // Preserve only loopback for offline jobs.
	return "", network.attach(pod, int(ns.Fd()), id, ip)
}
