package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/url"
	"sync"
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
// restarts and is kept with the record. An engine start, as dockerd's
// restore, starts again the containers that ran when the engine's machine
// stopped and whose policy restarts them after that exit (restartInterrupted);
// a container that had stopped before then stays stopped, whatever its policy.
//
// The machine's stop: from the moment the engine learns of it (its SIGTERM,
// beginMachineStop) an exit is the machine's doing, not the container's
// (containerd going away, guest init's SIGTERM and SIGKILL to every
// process), whether or not the engine still records it before the machine
// is gone. Such an exit is recorded as interrupted (exited 255, Interrupted
// on the record), no policy restarts anything during the stop, and a restart
// a policy had pending is left on the record too, so the next engine start
// finds every one of them (recoverInterruption). A stop or kill asked for
// before the exit wins: that container stays stopped.

const (
	dockerRestartFirst = 100 * time.Millisecond
	dockerRestartMax   = time.Minute
	dockerRestartReset = 10 * time.Second
)

// dockerLostExit is the exit code of a run whose machine stopped under it
// before the engine recorded its exit: dockerd's for a container whose task
// containerd no longer has when the daemon restores it (daemon.restore).
// Never 0: how the process ended is unknown, and it must not read as success.
const dockerLostExit = 255

// legacyInterruptedFailure is what engines before this one recorded, with
// phase dead and exit -1, for a run their machine's stop interrupted.
const legacyInterruptedFailure = "worker restarted before it recorded the process exit"

// restartsAfter reports whether the policy starts a container again after
// an exit nobody asked for with code exit, once it has restarted it count
// times: always and unless-stopped do, on-failure[:N] when exit is not 0
// (and count is below N).
func (p dockerRestartPolicy) restartsAfter(exit int32, count int) bool {
	switch p.Name {
	case "always", "unless-stopped":
		return true
	case "on-failure":
		return exit != 0 && (p.MaximumRetryCount == 0 || count < p.MaximumRetryCount)
	}
	return false
}

// label is the policy as `docker run --restart` names it: always,
// on-failure:3.
func (p dockerRestartPolicy) label() string {
	if p.Name == "on-failure" && p.MaximumRetryCount > 0 {
		return fmt.Sprintf("%s:%d", p.Name, p.MaximumRetryCount)
	}
	return p.Name
}

// scheduleRestartLocked decides, at c's exit with exit, whether its policy
// starts it again, and if so when. Call with s.mu held, once the exit is
// recorded.
func (s *dockerEngine) scheduleRestartLocked(c *dockerContainer, exit int32) {
	p := c.Config.HostConfig.RestartPolicy
	ran := c.Finished.Sub(c.Started)
	if ran >= dockerRestartReset {
		c.restartDelay = 0
	}
	if s.machineStopping || c.removed || c.Phase != "exited" || c.manualStop || c.Config.HostConfig.AutoRemove || c.restartPending != nil || !p.restartsAfter(exit, c.RestartCount) {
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

// markInterrupted records, at an engine start, that c's run ended with the
// machine that ran it (recover found it starting or running, with no exit
// recorded): c is exited with dockerLostExit, as dockerd restores a
// container whose task is gone, and not dead (dockerd's state for a
// container whose removal failed), so it can be started, restarted and
// removed as any stopped container. at is when the engine found it.
func (c *dockerContainer) markInterrupted(at time.Time) {
	c.Phase = "exited"
	c.RuntimeID = ""
	c.Exit = dockerLostExit
	c.Exits++
	c.Finished = at
	c.Interrupted = true
}

// recoverInterruption is recover's reading of c's record for the machine's
// last stop: a run it finds starting or running ended with the machine
// (markInterrupted); a record that says Interrupted (exitByMachineStopLocked,
// beginMachineStop) was the machine's as it stands; a dead record an earlier
// engine left for its machine's stop is rewritten (recoverLegacyInterrupted),
// and no restart follows it. The interrupted ones join
// interruptedAtRecovery. A record an earlier engine wrote for an exit during
// its machine's stop says nothing of that stop: it stays a plain exit.
// Reports whether c's record changed and is to be saved.
func (s *dockerEngine) recoverInterruption(c *dockerContainer, at time.Time) bool {
	changed := false
	if c.busy() {
		c.markInterrupted(at)
		changed = true
	} else if c.recoverLegacyInterrupted() {
		changed = true
	}
	if c.Interrupted {
		s.interruptedAtRecovery = append(s.interruptedAtRecovery, c)
	}
	return changed
}

// beginMachineStop records that the machine's stop has begun. From now on
// an exit is the machine's doing (exitByMachineStopLocked), no restart
// policy starts a container (scheduleRestartLocked, startByPolicy), and a
// restart a policy had pending, in its backoff or about to run for this
// engine's start (restartInterrupted), is left to the next engine start, on
// the container's record. Idempotent.
func (s *dockerEngine) beginMachineStop() {
	s.mu.Lock()
	if s.machineStopping {
		s.mu.Unlock()
		return
	}
	s.machineStopping = true
	var toSave []*dockerContainer
	for _, c := range s.containers {
		if c.restartPending == nil || c.removed {
			continue
		}
		c.cancelRestartLocked()
		log.Printf("machine stop: Docker container %s (%.12s) was to start again by its restart policy %s; the next engine start does", c.Name, c.ID, c.Config.HostConfig.RestartPolicy.label())
		c.Interrupted = true
		toSave = append(toSave, c)
	}
	s.mu.Unlock()
	for _, c := range toSave {
		if err := s.saveContainerRecord(c); err != nil {
			log.Printf("save Docker container %s for the next engine start: %v", c.ID, err)
		}
	}
}

// exitByMachineStopLocked turns c's exit, just recorded as c's own, into
// the machine's once its stop has begun (beginMachineStop): exited with
// dockerLostExit (the process may have ended 0 on the machine's SIGTERM, and
// must not read as success) and Interrupted, so that the next engine start
// decides by c's policy, while no restart follows now. A stop or kill of c
// asked for before the exit leaves the exit as it was: it wins, and c stays
// stopped. Reports whether it changed the exit. Call with s.mu held.
func (s *dockerEngine) exitByMachineStopLocked(c *dockerContainer) bool {
	if !s.machineStopping || c.manualStop {
		return false
	}
	c.Phase = "exited"
	c.Exit = dockerLostExit
	c.Failure = ""
	c.Interrupted = true
	return true
}

// dropRestartDueLocked forgets that the next engine start is to decide
// whether c starts again (Interrupted) for a stopped c: a stop or kill asked
// for keeps c stopped, as on dockerd an unless-stopped container a client
// stopped stays down, and an engine start that decided not to start c does
// not ask again at the next. Call with s.mu held; returns true when c's
// record changed and the caller should persist it off s.mu via
// saveContainerRecord.
func (s *dockerEngine) dropRestartDueLocked(c *dockerContainer) bool {
	if !c.Interrupted || c.removed || c.busy() {
		return false
	}
	c.Interrupted = false
	return true
}

// recoverLegacyInterrupted gives a record an earlier engine marked dead
// only because its machine stopped under the run (legacyInterruptedFailure)
// the state this engine gives such a run (markInterrupted), and reports
// whether it changed it. That run ended at an earlier stop, so no restart
// follows.
func (c *dockerContainer) recoverLegacyInterrupted() bool {
	if c.Phase != "dead" || c.Failure != legacyInterruptedFailure {
		return false
	}
	c.Phase = "exited"
	c.Exit = dockerLostExit
	c.Failure = ""
	return true
}

// restartInterrupted starts again, once at an engine start, the containers
// recover found interrupted (markInterrupted) whose restart policy restarts
// them after that exit, as dockerd's restore does: always and
// unless-stopped, and on-failure within its retries (dockerLostExit is a
// failure). It runs once the engine's socket is open, so the engine's
// readiness waits for none of these starts, and each is the policy's own
// restart (restart; restartAtEngineStart in the engine): one that fails is logged
// there, leaves its container exited and holds up no other. Containers the
// host's socket created go first; one a container's delegated socket created
// (its family, docker_family_linux.go) goes once those are done, and only if
// its owner then runs: a family whose owner stays stopped belongs to a job
// the machine's stop ended. Networks, volumes and published ports were
// recovered before the socket opened. It logs one line for each container:
// that it is started again, or why not.
func (s *dockerEngine) restartInterrupted(ctx context.Context, interrupted []*dockerContainer, restart func(*dockerContainer)) {
	var hosts, families []*dockerContainer
	for _, c := range interrupted {
		if c.CreatedBy == "" {
			hosts = append(hosts, c)
		} else {
			families = append(families, c)
		}
	}
	s.restartInterruptedWave(ctx, hosts, restart)
	s.restartInterruptedWave(ctx, families, restart)
}

// restartInterruptedWave starts the restarts of wave together and waits for
// them to end.
func (s *dockerEngine) restartInterruptedWave(ctx context.Context, wave []*dockerContainer, restart func(*dockerContainer)) {
	var restarts sync.WaitGroup
	defer restarts.Wait()
	for _, c := range wave {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if s.machineStopping {
			// The machine stops again: what is left here stays Interrupted
			// on its record, for the next engine start.
			s.mu.Unlock()
			return
		}
		why := s.notRestartedAtStartLocked(c)
		saveDropped := false
		if why == "" {
			// Pending from now: ps shows it restarting, and a stop, kill,
			// start or removal meanwhile cancels the restart.
			c.restartPending = heldRestart()
		} else {
			// Decided: the next engine start does not ask again.
			saveDropped = s.dropRestartDueLocked(c)
		}
		name, id, policy := c.Name, c.ID, c.Config.HostConfig.RestartPolicy.label()
		s.mu.Unlock()
		if saveDropped {
			if err := s.saveContainerRecord(c); err != nil {
				log.Printf("save Docker container %s: %v", id, err)
			}
		}
		if why != "" {
			log.Printf("engine start: Docker container %s (%.12s) ran when the machine stopped; not starting it again: %s", name, id, why)
			continue
		}
		log.Printf("engine start: Docker container %s (%.12s) ran when the machine stopped; starting it again (restart policy %s)", name, id, policy)
		restarts.Add(1)
		go func() {
			defer restarts.Done()
			restart(c)
		}()
	}
}

// notRestartedAtStartLocked is why the engine's start does not start c, an
// interrupted container, again; "" when it does. Call with s.mu held.
func (s *dockerEngine) notRestartedAtStartLocked(c *dockerContainer) string {
	p := c.Config.HostConfig.RestartPolicy
	switch {
	case c.removed:
		return "it was removed"
	case !c.stopped():
		return "it was started"
	case p.none():
		return "it has no restart policy"
	case !p.restartsAfter(c.Exit, c.RestartCount):
		return fmt.Sprintf("restart policy %s has made its %d restarts", p.label(), p.MaximumRetryCount)
	case c.CreatedBy != "":
		if owner := s.containers[c.CreatedBy]; owner == nil || owner.Phase != "running" {
			return fmt.Sprintf("the container whose Docker socket created it (%.12s) does not run", c.CreatedBy)
		}
	}
	return ""
}

// heldRestart is the pending restart of a restart the engine starts at once
// itself rather than at a timer's end: dropping it (cancelRestartLocked)
// cancels the restart, as it cancels one a timer holds, and startByPolicy
// then does nothing.
func heldRestart() *time.Timer {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

// cancelRestartLocked drops a pending restart: c was asked to stop, start
// or go. Call with s.mu held.
func (c *dockerContainer) cancelRestartLocked() {
	if c.restartPending != nil {
		c.restartPending.Stop()
		c.restartPending = nil
	}
}

func (s *dockerEngine) restartByPolicy(c *dockerContainer) { s.startByPolicy(c, true) }

// restartAtEngineStart is restartInterrupted's restart of c. Unlike an
// exit's, it is not counted in RestartCount: dockerd's restore does not
// count the starts it makes either, and on-failure:N's N stay for c's own
// failures, not its machine's stops.
func (s *dockerEngine) restartAtEngineStart(c *dockerContainer) { s.startByPolicy(c, false) }

// startByPolicy starts c by its restart policy, unless the restart pending
// was cancelled meanwhile (cancelRestartLocked); counted: the start counts
// in RestartCount.
func (s *dockerEngine) startByPolicy(c *dockerContainer, counted bool) {
	s.mu.Lock()
	if c.restartPending == nil || c.removed || c.busy() || c.manualStop {
		c.restartPending = nil
		s.mu.Unlock()
		return
	}
	c.restartPending = nil
	if s.machineStopping {
		c.Interrupted = true
		s.mu.Unlock()
		if err := s.saveContainerRecord(c); err != nil {
			log.Printf("save Docker container %s for the next engine start: %v", c.ID, err)
		}
		return
	}
	if counted {
		c.RestartCount++
	}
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
	// The machine's stop began meanwhile: no start now, one at the next
	// engine start.
	deferred := !stopped && s.machineStopping
	if deferred {
		c.Interrupted = true
	}
	s.mu.Unlock()
	if deferred {
		if err := s.saveContainerRecord(c); err != nil {
			log.Printf("save Docker container %s for the next engine start: %v", c.ID, err)
		}
	}
	if stopped || deferred {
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
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	s.mu.Lock()
	if c.removed || c.busy() || c.Exits != exits {
		s.mu.Unlock()
		return
	}
	// A start the machine's stop cut short is due again at the next engine
	// start.
	due := s.machineStopping && !c.manualStop
	if c.Exit == exit && !due {
		s.mu.Unlock()
		return
	}
	c.Exit = exit
	if due {
		c.Interrupted = true
	}
	if !c.Config.HostConfig.AutoRemove {
		snap, dir := c.dockerRecord.cloneForSave(), c.dir()
		s.mu.Unlock()
		if err := snap.saveIn(dir); err != nil {
			log.Printf("save Docker container %s after its restart failed: %v", c.ID, err)
		}
		s.mu.Lock()
	}
	c.signal()
	s.mu.Unlock()
}

// killRestarting answers a kill with signal (not SIGKILL) of c while its
// restart policy is about to start it again, as dockerd's killWithSignal
// does: no process runs to take the signal, and the restart is cancelled
// (ExitOnNext) unless c has a stop signal of its own that the kill does not
// send. False when no restart is pending: the kill signals a running c.
func (s *dockerEngine) killRestarting(c *dockerContainer, signal unix.Signal) bool {
	s.mu.Lock()
	if c.busy() || c.restartPending == nil {
		s.mu.Unlock()
		return false
	}
	saveDropped := false
	if c.Config.StopSignal == "" || c.stopSignal() == signal {
		c.manualStop = true
		c.cancelRestartLocked()
		saveDropped = s.dropRestartDueLocked(c)
	}
	s.mu.Unlock()
	if saveDropped {
		if err := s.saveContainerRecord(c); err != nil {
			log.Printf("save Docker container %s: %v", c.ID, err)
		}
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
		s.mu.RLock()
		done := c.taskEnded || c.Exits != exits || !c.busy()
		changed := c.changed
		s.mu.RUnlock()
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
