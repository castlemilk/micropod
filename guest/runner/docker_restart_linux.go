package main

import (
	"context"
	"log"
	"math"
	"net/url"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"golang.org/x/sys/unix"
)

// A container's restart policy, as dockerd's restart manager applies it: on
// an exit nobody asked for, `always` and `unless-stopped` start the
// container again, `on-failure[:N]` does when it exited non-zero (at most N
// times), after a backoff that starts at 100 ms, doubles on each restart up
// to a minute, and starts again once a run lasted 10 s. A stop, kill or
// removal (by its client, its family's cleanup or a prune) is asked for, and
// no restart follows it; a start clears that. RestartCount counts the
// restarts and is kept with the record. Unlike dockerd, an engine start does
// not start the containers whose policy is always: the machine starting
// again ends the jobs that ran them.

const (
	dockerRestartFirst = 100 * time.Millisecond
	dockerRestartMax   = time.Minute
	dockerRestartReset = 10 * time.Second
)

// scheduleRestartLocked decides, at c's exit with exit, whether its policy
// starts it again, and if so when. Call with s.mu held, once the exit is
// recorded.
func (s *dockerEngine) scheduleRestartLocked(c *dockerContainer, exit int32) {
	p := c.Config.HostConfig.RestartPolicy
	ran := c.Finished.Sub(c.Started)
	if ran >= dockerRestartReset {
		c.restartDelay = 0
	}
	if p.none() || c.removed || c.Phase != "exited" || c.manualStop || c.Config.HostConfig.AutoRemove || c.restartPending != nil {
		return
	}
	if p.Name == "on-failure" && (exit == 0 || p.MaximumRetryCount > 0 && c.RestartCount >= p.MaximumRetryCount) {
		return
	}
	switch {
	case c.restartDelay == 0:
		c.restartDelay = dockerRestartFirst
	case c.restartDelay < dockerRestartMax:
		c.restartDelay = min(2*c.restartDelay, dockerRestartMax)
	}
	c.restartPending = time.AfterFunc(c.restartDelay, func() { s.restartByPolicy(c) })
}

// cancelRestartLocked drops a pending restart: c was asked to stop, start
// or go. Call with s.mu held.
func (c *dockerContainer) cancelRestartLocked() {
	if c.restartPending != nil {
		c.restartPending.Stop()
		c.restartPending = nil
	}
}

func (s *dockerEngine) restartByPolicy(c *dockerContainer) {
	s.mu.Lock()
	if c.restartPending == nil || c.removed || c.busy() || c.manualStop {
		c.restartPending = nil
		s.mu.Unlock()
		return
	}
	c.restartPending = nil
	c.RestartCount++
	// As the container's own socket would: its family's owner, if any.
	viewer := c.CreatedBy
	// The exit that asked for this restart.
	exits, exit := c.Exits, c.Exit
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	release, err := s.lockContainerLifecycle(ctx, c)
	if err != nil {
		return
	}
	if release != nil {
		defer release()
	}
	s.mu.Lock()
	stopped := c.manualStop || c.removed || c.busy()
	s.mu.Unlock()
	if stopped {
		return
	}
	if err := s.start(c, false, viewer); err != nil {
		log.Printf("restart policy %s of Docker container %s: %v", c.Config.HostConfig.RestartPolicy.Name, c.ID, err)
		s.restartFailed(c, exits, exit)
	}
}

// restartFailed ends c's restarts by its policy after a start that failed,
// as dockerd's restart manager does (daemon/monitor.go): c is stopped with
// the exit that asked for the restart (exit, the exits-th), and State.Error
// keeps the start's failure, which gave c an exit code of its own
// (recordStartFailure).
func (s *dockerEngine) restartFailed(c *dockerContainer, exits uint64, exit int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.removed || c.busy() || c.Exits != exits || c.Exit == exit {
		return
	}
	c.Exit = exit
	if !c.Config.HostConfig.AutoRemove {
		if err := c.save(); err != nil {
			log.Printf("save Docker container %s after its restart failed: %v", c.ID, err)
		}
	}
	c.signal()
}

// killRestarting answers a kill with signal (not SIGKILL) of c while its
// restart policy is about to start it again, as dockerd's killWithSignal
// does: no process runs to take the signal, and the restart is cancelled
// (ExitOnNext) unless c has a stop signal of its own that the kill does not
// send. False when no restart is pending: the kill signals a running c.
func (s *dockerEngine) killRestarting(c *dockerContainer, signal unix.Signal) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.busy() || c.restartPending == nil {
		return false
	}
	if c.Config.StopSignal == "" || c.stopSignal() == signal {
		c.manualStop = true
		c.cancelRestartLocked()
	}
	return true
}

// dockerDefaultStopTimeout is how long a stop of c that names no time waits
// before it kills c: its StopTimeout (-1 for as long as it takes), else 10 s.
func (c *dockerContainer) dockerDefaultStopTimeout(q url.Values, timeout int64) int64 {
	if q.Has("t") || c.Config.StopTimeout == nil {
		return timeout
	}
	if *c.Config.StopTimeout < 0 {
		return math.MaxInt32
	}
	return int64(*c.Config.StopTimeout)
}

// stopSignal is the signal a stop of c sends first: its StopSignal, or 0
// for the image's (which CRI sends).
func (c *dockerContainer) stopSignal() unix.Signal {
	if c.Config.StopSignal == "" {
		return 0
	}
	sig, _ := dockerStopSignal(c.Config.StopSignal)
	return sig
}

// stopWithSignal sends c's own stop signal to its process and waits up to
// timeout seconds for the exit; false when c still runs then, and the stop
// goes on to kill it.
func (s *dockerEngine) stopWithSignal(ctx context.Context, c *dockerContainer, id string, sig unix.Signal, timeout int64) bool {
	if s.node.execTasks == nil {
		return false
	}
	s.mu.Lock()
	exits := c.Exits
	s.mu.Unlock()
	signalCtx, cancel := context.WithTimeout(dockerExecContext(ctx), 10*time.Second)
	_, err := s.node.execTasks.Kill(signalCtx, &tasks.KillRequest{ContainerID: id, Signal: uint32(sig)})
	cancel()
	if err != nil {
		return false
	}
	deadline := time.NewTimer(time.Duration(timeout) * time.Second)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		done := c.Exits != exits || !c.busy()
		changed := c.changed
		s.mu.Unlock()
		if done {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-changed:
		}
	}
}
