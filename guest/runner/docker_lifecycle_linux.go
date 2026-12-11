package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultDockerStopTimeout = 10

type dockerWaitStatus struct {
	exit        int32
	failure     string
	readersDone <-chan struct{}
	log         dockerLogWatermark
}

type dockerExitReceipt struct {
	epoch  uint64
	done   chan struct{}
	result dockerWaitStatus
}

// These helpers run under the engine's state lock. Existing waiters share a
// receipt for their generation. Completing it releases the container's reference.
func (c *dockerContainer) pendingExitReceipt() *dockerExitReceipt {
	if c.exitReceipt == nil {
		c.exitReceipt = &dockerExitReceipt{epoch: c.Exits, done: make(chan struct{})}
	}
	return c.exitReceipt
}

func (c *dockerContainer) waitStatus() dockerWaitStatus {
	return dockerWaitStatus{exit: c.Exit, failure: c.Failure, readersDone: c.readersDone, log: c.logWatermark()}
}

func (c *dockerContainer) completeExitReceipt() {
	if pending := c.exitReceipt; pending != nil && (c.Exits != pending.epoch || c.removed || c.Phase == "dead") {
		pending.result = c.waitStatus()
		close(pending.done)
		c.exitReceipt = nil
	}
}

// noExitComing is, for a waiter that saw c busy and whose exit receipt is
// still pending, that c will not exit before it runs again: c is not busy. A
// start that fails after its claim gives c back the phase it had, created or
// exited, without an exit (giveBackLocked).
func (c *dockerContainer) noExitComing() bool { return !c.busy() }

// awaitExit waits for receipt, the exit of the run c is in, or ctx. With
// idle (a waiter that took the receipt because c was busy: a not-running
// wait) it also answers, with the exit c has, once no exit is coming
// (noExitComing). The receipt may be one another waiter took before that
// start (`docker start -a`, a next-exit wait); it stays pending for that
// waiter.
func (s *dockerEngine) awaitExit(ctx context.Context, c *dockerContainer, receipt *dockerExitReceipt, idle bool) (dockerWaitStatus, bool) {
	for {
		s.mu.Lock()
		select {
		case <-receipt.done:
			s.mu.Unlock()
			return receipt.result, true
		default:
		}
		if idle && c.noExitComing() {
			result := c.waitStatus()
			s.mu.Unlock()
			return result, true
		}
		changed := c.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return dockerWaitStatus{}, false
		case <-receipt.done:
			return receipt.result, true
		case <-changed:
		}
	}
}

func dockerRestartTimeout(q url.Values) (int64, error) {
	timeout := int64(defaultDockerStopTimeout)
	if raw := q.Get("t"); raw != "" {
		var err error
		timeout, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || timeout > 65535 {
			return 0, fail(400, "restart timeout must be an integer of at most 65535 seconds")
		}
		if timeout < 0 {
			return 0, fail(501, "unlimited restart grace is unavailable")
		}
	}
	switch strings.ToUpper(q.Get("signal")) {
	case "":
		return timeout, nil
	case "SIGKILL", "KILL", "9":
		return 0, nil
	default:
		return 0, fail(501, "restart signal overrides support SIGKILL only")
	}
}

// dockerStopTimeout is the grace of a stop (10 s) or of a SIGKILL kill
// (none) unless t names one. A negative t waits for the exit and never
// kills, as dockerd's stop does.
func dockerStopTimeout(op string, q url.Values) (int64, error) {
	timeout := int64(defaultDockerStopTimeout)
	if op == "kill" {
		timeout = 0
	}
	if raw := q.Get("t"); raw != "" {
		t, err := strconv.ParseInt(raw, 10, 64)
		switch {
		case err != nil || t > math.MaxUint16:
			return 0, fail(400, "invalid stop timeout")
		case t < 0:
			timeout = math.MaxInt32 // as dockerDefaultStopTimeout's -1
		default:
			timeout = t
		}
	}
	return timeout, nil
}

// dockerStopRequestSignal is the signal a stop's `signal` names (API 1.42,
// `docker stop --signal`); 0 when it names none.
func dockerStopRequestSignal(raw string) (unix.Signal, error) {
	if raw == "" {
		return 0, nil
	}
	if sig, ok := linuxSignal(raw); ok {
		return sig, nil
	}
	return 0, fail(400, fmt.Sprintf("invalid stop signal %q", raw))
}

// idle is c.stopped, under s.mu.
func (s *dockerEngine) idle(c *dockerContainer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.stopped()
}

func errNotRunning(c *dockerContainer) error {
	return fail(http.StatusConflict, "container "+c.ID+" is not running")
}

func dockerPID1Signal(raw string) (unix.Signal, error) {
	if raw == "" {
		return unix.SIGKILL, nil
	}
	if sig, ok := linuxSignal(raw); ok {
		return sig, nil
	}
	return 0, fail(400, "invalid container signal")
}

func (s *dockerEngine) signalPID1(ctx context.Context, c *dockerContainer, signal unix.Signal) error {
	if s.node.execTasks == nil {
		return fail(503, "containerd task service is unavailable")
	}
	ctx, cancel := context.WithTimeout(dockerExecContext(ctx), 10*time.Second)
	defer cancel()
	s.mu.Lock()
	if c.Phase != "running" || c.RuntimeID == "" {
		s.mu.Unlock()
		return errNotRunning(c)
	}
	// Hold exit publication until the runtime acknowledges this generation's
	// signal, just as the synchronous SIGKILL path does.
	if c.killEventDone != nil {
		s.mu.Unlock()
		return fail(409, "container signal delivery is already in progress")
	}
	id := c.RuntimeID
	done := make(chan struct{})
	c.killEventDone = done
	s.mu.Unlock()
	_, err := s.node.execTasks.Kill(ctx, &tasks.KillRequest{ContainerID: id, Signal: uint32(signal)})
	s.mu.Lock()
	if err == nil {
		s.containerEvent(c, "kill", map[string]string{"signal": strconv.Itoa(int(signal))})
	}
	c.killEventDone = nil
	close(done)
	s.mu.Unlock()
	if status.Code(err) == codes.NotFound || status.Code(err) == codes.FailedPrecondition {
		return errNotRunning(c)
	}
	return err
}

// Acquire between lookup and mutation. The exit observer uses s.mu alone so it
// can signal stop completion while this request owns the lifecycle.
func (s *dockerEngine) lockContainerLifecycle(ctx context.Context, c *dockerContainer) (func(), error) {
	s.mu.Lock()
	if c.Config.HostConfig.AutoRemove && !s.namedNetworks[c.NetworkID].secondaryBridge() {
		s.mu.Unlock()
		return nil, nil // Disposable containers keep their existing fast path.
	}
	if c.lifecycle == nil {
		c.lifecycle = make(chan struct{}, 1)
	}
	lifecycle := c.lifecycle
	s.mu.Unlock()

	select {
	case lifecycle <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-lifecycle }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	s.mu.Lock()
	removed := c.removed
	s.mu.Unlock()
	if removed {
		release()
		return nil, fail(404, "container removed")
	}
	return release, nil
}

func (s *dockerEngine) containerLifecycle(w http.ResponseWriter, r *http.Request, c *dockerContainer, op string) error {
	ctx := r.Context()
	q := r.URL.Query()
	var mutate func() error
	switch op {
	case "start":
		mutate = func() error {
			s.mu.Lock()
			c.manualStop = false
			c.cancelRestartLocked()
			s.mu.Unlock()
			return s.startWithContext(ctx, c, false, viewerOf(ctx))
		}
	case "kill":
		signal, err := dockerPID1Signal(q.Get("signal"))
		if err != nil {
			return err
		}
		if signal != unix.SIGKILL {
			if q.Has("t") {
				return fail(400, "timeout applies only to container stop")
			}
			mutate = func() error {
				if s.killRestarting(c, signal) {
					return nil
				}
				// Thaw a paused container for termination signals so PID 1 can
				// actually receive and act on SIGTERM/SIGINT/SIGHUP/SIGQUIT.
				if signal == unix.SIGTERM || signal == unix.SIGINT || signal == unix.SIGHUP || signal == unix.SIGQUIT {
					s.thawForStop(ctx, c)
				}
				return s.signalPID1(ctx, c, signal)
			}
			break
		}
		timeout, err := dockerStopTimeout(op, q)
		if err != nil {
			return err
		}
		mutate = func() error {
			// As dockerd, whatever the signal: nothing runs to kill.
			if s.idle(c) {
				return errNotRunning(c)
			}
			return s.stop(ctx, c, timeout, op)
		}
	case "stop":
		timeout, err := dockerStopTimeout(op, q)
		if err != nil {
			return err
		}
		signal, err := dockerStopRequestSignal(q.Get("signal"))
		if err != nil {
			return err
		}
		timeout = c.dockerDefaultStopTimeout(q, timeout)
		mutate = func() error {
			// dockerd's 304: clients take it as stopped.
			if s.idle(c) {
				return fail(http.StatusNotModified, "container is already stopped")
			}
			return s.stopWith(ctx, c, timeout, op, signal)
		}
	case "restart":
		timeout, err := dockerRestartTimeout(q)
		if err != nil {
			return err
		}
		if q.Get("signal") == "" {
			timeout = c.dockerDefaultStopTimeout(q, timeout)
		}
		mutate = func() error { return s.restart(ctx, c, timeout) }
	case "":
		dropVolumes := truth(q.Get("v"))
		mutate = func() error {
			if dropVolumes {
				s.mu.Lock()
				c.dropVolumes = true
				s.mu.Unlock()
			}
			return s.remove(ctx, c, truth(q.Get("force")))
		}
	default:
		return fail(501, "unsupported container operation: "+op)
	}
	release, err := s.lockContainerLifecycle(ctx, c)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	if err := mutate(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *dockerEngine) restartable(c *dockerContainer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case c.removed || c.Phase == "removing":
		return fail(404, "container removed")
	case c.Phase == "dead":
		return fail(409, "container cannot restart from its failed runtime state: "+c.Failure)
	}
	return nil
}

// restart stops c and starts it again. An AutoRemove c is kept at the exits
// that come while a restart of it is under way and removed at the next, as
// dockerd does (monitor.go, HasBeenManuallyRestarted); its writable layer is
// the runtime's scratch, so the new run starts from the image's files.
func (s *dockerEngine) restart(ctx context.Context, c *dockerContainer, timeout int64) error {
	if err := s.restartable(c); err != nil {
		return err
	}
	if c.Config.HostConfig.AutoRemove {
		s.mu.Lock()
		c.restarts++
		s.mu.Unlock()
		defer s.endAutoRemoveRestart(ctx, c)
	}
	// Complete an accepted restart after client disconnect. Allow the requested
	// grace and a separate minute for CRI teardown (worker cleanup allows 45s).
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(timeout)*time.Second+time.Minute)
	err := s.stop(stopCtx, c, timeout, "stop")
	cancel()
	if err != nil {
		return fmt.Errorf("stop container before restart: %w", err)
	}
	if err := s.restartable(c); err != nil {
		return err
	}
	s.mu.Lock()
	c.manualStop = false
	s.mu.Unlock()
	return s.startWithContext(ctx, c, true, viewerOf(ctx))
}

// endAutoRemoveRestart ends a restart of an AutoRemove c, however it went.
// The last restart under way to end removes c unless it runs or is gone: an
// exit kept for a restart that then failed (its stop erred, the exit left c
// dead), a start whose command never ran (its give-back is such an exit), or
// the new run's own exit would otherwise leave c until the engine restarts.
// dockerd removes such a container too. A start that failed before it ran
// was already removed by startWithContext's handler, as any failed start of
// an AutoRemove container is: c is gone, and this does nothing.
func (s *dockerEngine) endAutoRemoveRestart(ctx context.Context, c *dockerContainer) {
	s.mu.Lock()
	c.restarts--
	leftOver := c.restarts == 0 && !c.busy() && !c.removed
	s.mu.Unlock()
	if !leftOver {
		return
	}
	// Not with the request: a client that went away still gets c removed.
	if err := s.remove(context.WithoutCancel(ctx), c, false); err != nil {
		log.Printf("remove Docker container %s after its restart: %v", c.ID, err)
	}
}
