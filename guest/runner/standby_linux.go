// A standby pod holds only a pause process and private namespaces. The scheduler
// may prepare these during idle time. Removing a ready entry consumes it once.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const (
	primeWorkers                   = 6
	minStandbyPoolTarget           = 4
	maxAutoStandbyPoolTarget       = 8
	maxStandbyPoolTarget           = 16
	standbyReplenishBusyFrac       = 0.85
	standbyLowWaterBusyFrac        = 0.95
	standbyLowWaterTarget          = 2
	standbyReplenishDebounce       = 100 * time.Millisecond
	standbyReplenishEmptyRetryWait = 250 * time.Millisecond
	standbyReplenishRetryWait      = time.Second
	standbyReplenishPoll           = 10 * time.Second
)

func defaultStandbyPoolTargetForCPUs(cpus int) int {
	return min(max(cpus/2, minStandbyPoolTarget), maxAutoStandbyPoolTarget)
}

var (
	defaultStandbyPoolTarget = defaultStandbyPoolTargetForCPUs(runtime.NumCPU())
	readyDir                 = "/run/micropod-oci/standby"
	standbyPoolTarget        = parseStandbyTarget(os.Getenv("MICROPOD_STANDBY_PODS"))
	standbyWake              = make(chan struct{}, 1)
)

func parseStandbyTarget(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultStandbyPoolTarget
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Printf("ignoring MICROPOD_STANDBY_PODS=%q (0 to %d); using default %d", raw, maxStandbyPoolTarget, defaultStandbyPoolTarget)
		return defaultStandbyPoolTarget
	}
	if n > maxStandbyPoolTarget {
		return maxStandbyPoolTarget
	}
	return n
}

func notifyStandbyConsumed() {
	select {
	case standbyWake <- struct{}{}:
	default:
	}
}

type ownedPod struct{ id, pod string }

func (n node) cleanup(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := n.remove(ctx, id); err != nil {
		return fmt.Errorf("cleanup of job %s: %w", id, err)
	}
	return nil
}

func (n node) attest(ctx context.Context, p ownedPod, handler string) error {
	resp, err := n.cachedPodSandboxStatus(ctx, p.pod, false)
	if err != nil {
		return err
	}
	st := resp.GetStatus()
	if st.GetId() != p.pod || st.GetRuntimeHandler() != handler || st.GetState() != cri.PodSandboxState_SANDBOX_READY ||
		st.GetLabels()[owner] != p.id || st.GetMetadata().GetUid() != p.id || st.GetMetadata().GetNamespace() != "micropod-ci" {
		return errors.New("pod ownership, readiness or runtime differs from scheduler policy")
	}
	return nil
}

func (n node) newPod(ctx context.Context, handler string) (p ownedPod, err error) {
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return p, err
	}
	p.id = hex.EncodeToString(nonce[:])
	dir := filepath.Join(dataRoot, "jobs", p.id)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return p, err
	}
	// Record ownership before making any CRI calls, including calls that can lose their reply.
	defer func() {
		if err != nil {
			err = errors.Join(err, n.cleanup(p.id))
		}
	}()
	if err = syscall.Mount("tmpfs", dir, "tmpfs", syscall.MS_NODEV|syscall.MS_NOSUID|syscall.MS_NOEXEC, "size=8m,mode=0700"); err != nil {
		return p, err
	}
	result, err := n.runPodSandbox(ctx, &cri.RunPodSandboxRequest{Config: sandboxConfig(p.id, dir, handler), RuntimeHandler: handler})
	if err != nil {
		return p, fmt.Errorf("start %s pod: %w", handler, err)
	}
	p.pod = result.PodSandboxId
	return p, n.attest(ctx, p, handler)
}

// sandboxConfig is a new pod's configuration. A crun pod's pause rootfs goes
// with the pod, so it asks for a volatile layer (rootfs_volatile_linux.go),
// and its sandbox for CPU shares above CRI's minimum
// (sandbox_shares_linux.go); an untrusted Kata job's pod carries no
// annotation at all.
func sandboxConfig(id, dir, handler string) *cri.PodSandboxConfig {
	pod := podConfig(id, dir)
	if handler == "crun" {
		pod.Annotations = withVolatileRootFS(pod.Annotations)
		pod.Annotations = withSandboxCPUShares(pod.Annotations, startBoostWindow > 0)
	}
	return pod
}

// runPodSandbox names the engine's sandbox lease (runtime_lease_linux.go),
// and goes again without it if CRI finds no such lease.
func (n node) runPodSandbox(ctx context.Context, request *cri.RunPodSandboxRequest) (result *cri.RunPodSandboxResponse, err error) {
	ctx, span := lifecycleStep(ctx, "cri.RunPodSandbox")
	defer func() { endStep(span, err) }()
	result, err = n.runtime.RunPodSandbox(n.sandboxLeaseContext(ctx), request)
	if missingRuntimeLease(err) {
		return n.runtime.RunPodSandbox(ctx, request)
	}
	return result, err
}

func readyPods() ([]os.DirEntry, error) {
	entries, err := os.ReadDir(readyDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}
func (n node) acquire(ctx context.Context, handler string) (ownedPod, bool, error) {
	if handler == "crun" {
		entries, err := readyPods()
		if err != nil {
			return ownedPod{}, false, err
		}
		for _, ent := range entries {
			id, pod, ok := strings.Cut(ent.Name(), ".")
			if !ok || !jobID.MatchString(id) || len(pod) != 64 {
				continue
			}
			if err := os.Remove(filepath.Join(readyDir, ent.Name())); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return ownedPod{}, false, err
			}
			p := ownedPod{id, pod}
			if err := n.attest(ctx, p, handler); err == nil {
				notifyStandbyConsumed()
				return p, true, nil
			}
			if err := n.cleanup(id); err != nil {
				return ownedPod{}, false, err
			}
			if ctx.Err() != nil {
				return ownedPod{}, false, ctx.Err()
			}
		}
	}
	p, err := n.newPod(ctx, handler)
	return p, false, err
}

func (n node) prime(ctx context.Context, target int) (int, error) {
	if target < 1 || target > 32 {
		return 0, errors.New("expected 1 through 32 single-use trusted pods")
	}
	if err := os.MkdirAll(readyDir, 0700); err != nil {
		return 0, err
	}
	lock, err := os.Open(readyDir)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 0, fmt.Errorf("another preparation is active: %w", err)
	}
	entries, err := readyPods()
	if err != nil {
		return 0, err
	}
	needed := max(0, target-len(entries))
	work := make(chan struct{}, needed)
	for range needed {
		work <- struct{}{}
	}
	close(work)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	var created atomic.Int32
	var first sync.Once
	var failure error
	for range min(primeWorkers, needed) {
		workers.Go(func() {
			for range work {
				if ctx.Err() != nil {
					return
				}
				if err := n.prepareOne(ctx); err != nil {
					first.Do(func() { failure = err; cancel() })
					return
				}
				created.Add(1)
			}
		})
	}
	workers.Wait()
	return int(created.Load()), errors.Join(failure, ctx.Err())
}

func (n node) prepareOne(ctx context.Context) error {
	p, err := n.newPod(ctx, "crun")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(readyDir, p.id+"."+p.pod), nil, 0600); err != nil {
		return errors.Join(err, n.cleanup(p.id))
	}
	return nil
}

// drainStandby removes and retires any remaining unused standby pods during an
// orderly engine shutdown so clean stops leave no idle pause pods behind.
func (n node) drainStandby(ctx context.Context) {
	lock, err := os.Open(readyDir)
	if err != nil {
		return
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return
	}
	entries, err := readyPods()
	if err != nil {
		return
	}
	for _, ent := range entries {
		id, pod, ok := strings.Cut(ent.Name(), ".")
		_ = os.Remove(filepath.Join(readyDir, ent.Name()))
		if !ok || !jobID.MatchString(id) || len(pod) != 64 {
			continue
		}
		if err := n.remove(ctx, id); err != nil {
			log.Printf("standby drain %s: %v", id, err)
		}
	}
}

// standbyPoolCanPrime reports whether the machine has headroom to prewarm
// standby crun pods without competing with an active start burst or heavy CPU load.
func (s *dockerEngine) standbyPoolCanPrime() bool {
	s.mu.Lock()
	stopping := s.machineStopping
	s.mu.Unlock()
	if stopping {
		return false
	}
	if s.capacity.creating.Load() > 0 || s.capacity.starting.Load() > 0 {
		return false
	}
	k := s.capacity.latest()
	if k.cpus > 0 && k.cpuBusyFraction >= standbyReplenishBusyFrac {
		return false
	}
	return true
}

// standbyPoolTargetForLoad returns how many standby pods the pool may prime
// given the current ready count and machine load: full target when headroom
// passes standbyPoolCanPrime, or an emergency low-water floor (up to 2 pods)
// when the pool is completely empty and load is below saturation so continuous
// CI bursts do not starve standby replenishment to zero.
func (s *dockerEngine) standbyPoolTargetForLoad(ready, target int) int {
	if ready >= target {
		return 0
	}
	if s.standbyPoolCanPrime() {
		return target
	}
	if ready > 0 {
		return 0
	}
	s.mu.Lock()
	stopping := s.machineStopping
	s.mu.Unlock()
	if stopping {
		return 0
	}
	k := s.capacity.latest()
	cpus := k.cpus
	if cpus <= 0 {
		cpus = runtime.NumCPU()
	}
	if k.cpus > 0 && k.cpuBusyFraction >= standbyLowWaterBusyFrac {
		return 0
	}
	activeStarts := s.capacity.creating.Load() + s.capacity.starting.Load()
	if activeStarts >= int64(max(4, cpus/4)) {
		return 0
	}
	return min(standbyLowWaterTarget, target)
}

// runStandbyPodPool maintains a small pool of prewarmed crun pause pods in
// readyDir so container starts skip RunPodSandbox (~40 ms/start). Replenishes
// lazily after consumption and drains unused pods when ctx ends.
func (s *dockerEngine) runStandbyPodPool(ctx context.Context, target int) {
	if target <= 0 {
		return
	}
	refill := func() (done bool, empty bool) {
		entries, err := readyPods()
		if err != nil {
			return true, false
		}
		ready := len(entries)
		if ready >= target {
			return true, false
		}
		goal := s.standbyPoolTargetForLoad(ready, target)
		if goal <= ready {
			return false, ready == 0
		}
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = s.node.prime(pctx, goal)
		cancel()
		if err != nil && ctx.Err() == nil && !strings.Contains(err.Error(), "another preparation is active") {
			log.Printf("standby pod pool: %v", err)
		}
		return goal >= target, ready == 0
	}

	// Brief initial delay so startup recovery/socket readiness completes first.
	timer := time.NewTimer(standbyReplenishDebounce)
	defer timer.Stop()
	timerArmed := true
	ticker := time.NewTicker(standbyReplenishPoll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			s.node.drainStandby(drainCtx)
			cancel()
			return
		case <-standbyWake:
			// Coalescing timer (NOT resetting debounce): arm once so sustained
			// bursts of container starts cannot indefinitely starve refill.
			if !timerArmed {
				timer.Reset(standbyReplenishDebounce)
				timerArmed = true
			}
		case <-timer.C:
			timerArmed = false
			if done, empty := refill(); !done {
				wait := standbyReplenishRetryWait
				if empty {
					wait = standbyReplenishEmptyRetryWait
				}
				timer.Reset(wait)
				timerArmed = true
			}
		case <-ticker.C:
			refill()
		}
	}
}
