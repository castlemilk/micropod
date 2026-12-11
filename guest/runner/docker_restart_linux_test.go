package main

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The decision a restart policy makes after an exit nobody asked for is the
// same at an exit and at an engine start: always and unless-stopped
// restart, on-failure only after a failure and within its retries, and the
// exit a machine's stop leaves (255) is a failure.
func TestRestartPolicyRestartsAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		max   int
		exit  int32
		count int
		want  bool
	}{
		{"", 0, dockerLostExit, 0, false},
		{"no", 0, dockerLostExit, 0, false},
		{"always", 0, 0, 7, true},
		{"unless-stopped", 0, dockerLostExit, 0, true},
		{"on-failure", 0, 0, 0, false},
		{"on-failure", 0, dockerLostExit, 40, true},
		{"on-failure", 3, dockerLostExit, 2, true},
		{"on-failure", 3, dockerLostExit, 3, false},
	} {
		p := dockerRestartPolicy{tc.name, tc.max}
		if got := p.restartsAfter(tc.exit, tc.count); got != tc.want {
			t.Errorf("%s after exit %d and %d restarts: %v, want %v", p.label(), tc.exit, tc.count, got, tc.want)
		}
	}
	if got := (dockerRestartPolicy{"on-failure", 3}).label(); got != "on-failure:3" {
		t.Errorf("label %q", got)
	}
}

// A container that ran when the machine stopped is, at the next engine
// start, exited with 255 as dockerd reports a container whose task it lost,
// not dead (dockerd's state for a removal that failed): it lists as Exited
// (255), and starts, restarts and removes as any stopped container. Its
// exit is never 0.
func TestRecoveryMarksAnInterruptedRunExited(t *testing.T) {
	for _, phase := range []string{"starting", "running"} {
		c := restartTestContainer("a", "unless-stopped", 0)
		c.Phase, c.RuntimeID, c.Exits = phase, "runtime", 2
		at := time.Now().UTC()
		c.markInterrupted(at)
		if c.Phase != "exited" || c.Exit != dockerLostExit || c.Exits != 3 || c.RuntimeID != "" || !c.Finished.Equal(at) || c.Failure != "" || !c.Interrupted {
			t.Fatalf("%s: recovered as %+v", phase, c.dockerRecord)
		}
		if got := c.dockerListStatus(at.Add(3 * time.Minute)); got != "Exited (255) 3 minutes ago" {
			t.Errorf("%s: ps status %q", phase, got)
		}
		state := c.inspect()["State"].(map[string]any)
		if state["Status"] != "exited" || state["Dead"] != false || state["ExitCode"] != int32(dockerLostExit) || state["Error"] != "" {
			t.Errorf("%s: inspect State %v", phase, state)
		}
		s := &dockerEngine{containers: map[string]*dockerContainer{c.ID: c}}
		if err := s.restartable(c); err != nil {
			t.Errorf("%s: docker restart refused: %v", phase, err)
		}
	}
}

// A record an earlier engine marked dead only because its machine stopped
// under the run reads as that run's exit (255) now, and can be restarted;
// any other dead record (a removal that failed) stays dead.
func TestRecoveryRewritesALegacyInterruptedRecord(t *testing.T) {
	c := restartTestContainer("a", "always", 0)
	c.Phase, c.Exit, c.Failure = "dead", -1, legacyInterruptedFailure
	if !c.recoverLegacyInterrupted() {
		t.Fatal("legacy interrupted record not rewritten")
	}
	if c.Phase != "exited" || c.Exit != dockerLostExit || c.Failure != "" {
		t.Fatalf("rewritten as %+v", c.dockerRecord)
	}
	if c.recoverLegacyInterrupted() {
		t.Error("an exited record rewritten again")
	}
	failed := restartTestContainer("b", "always", 0)
	failed.Phase, failed.Exit, failed.Failure = "dead", -1, "remove: device or resource busy"
	if failed.recoverLegacyInterrupted() || failed.Phase != "dead" {
		t.Errorf("a failed removal's dead record rewritten: %+v", failed.dockerRecord)
	}
}

// At an engine start, every container the machine's stop interrupted whose
// restart policy restarts it after that exit is started again, each by its
// policy's own restart and while ps shows it restarting; one without a
// policy, or whose on-failure retries are spent, stays exited. Containers a
// delegated socket created go after the host's, and only when their owner
// then runs. A restart that fails holds up no other, and each container
// gets one log line saying what happened and why.
func TestEngineStartRestartsInterruptedContainersByPolicy(t *testing.T) {
	logs := captureLog(t)
	ownerUp := restartTestContainer("owner-up", "unless-stopped", 0)
	ownerUp.EngineSocket = true
	ownerDown := restartTestContainer("owner-down", "", 0)
	ownerDown.EngineSocket = true
	all := []*dockerContainer{
		restartTestContainer("always", "always", 0),
		restartTestContainer("unless-stopped", "unless-stopped", 0),
		restartTestContainer("on-failure", "on-failure", 0),
		restartTestContainer("on-failure-left", "on-failure", 3),
		restartTestContainer("on-failure-spent", "on-failure", 2),
		restartTestContainer("no-policy", "", 0),
		restartTestContainer("fails", "always", 0),
		restartTestContainer("child-of-up", "always", 0),
		restartTestContainer("child-of-down", "always", 0),
		restartTestContainer("child-of-gone", "always", 0),
		ownerUp,
		ownerDown,
	}
	byName := map[string]*dockerContainer{}
	s := restartTestEngine(t, all...)
	for _, c := range all {
		byName[c.Name] = c
	}
	byName["on-failure-left"].RestartCount = 2
	byName["on-failure-spent"].RestartCount = 2
	byName["child-of-up"].CreatedBy = ownerUp.ID
	byName["child-of-down"].CreatedBy = ownerDown.ID
	byName["child-of-gone"].CreatedBy = restartTestID("gone")
	// Interrupted family members come first in the list: the order recover
	// finds them in is no order to start them in.
	interrupted := slices.Clone(all)
	slices.Reverse(interrupted)

	var mu sync.Mutex
	var order []string
	restart := func(c *dockerContainer) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if c.restartPending == nil || c.dockerStatus() != "restarting" {
			t.Errorf("%s restarted without a pending restart (status %q)", c.Name, c.dockerStatus())
		}
		c.restartPending = nil
		mu.Lock()
		order = append(order, c.Name)
		mu.Unlock()
		if c.Name == "fails" {
			return // its start failed: it stays exited
		}
		c.Phase, c.Interrupted = "running", false // as its start intent records
	}
	s.restartInterrupted(context.Background(), interrupted, restart)

	want := []string{"always", "child-of-up", "fails", "on-failure", "on-failure-left", "owner-up", "unless-stopped"}
	got := slices.Sorted(slices.Values(order))
	if !slices.Equal(got, want) {
		t.Fatalf("restarted %v, want %v", got, want)
	}
	if i := slices.Index(order, "child-of-up"); i != len(order)-1 {
		t.Errorf("the family member restarted before its owner's wave ended: %v", order)
	}
	for _, name := range []string{"on-failure-spent", "no-policy", "child-of-down", "child-of-gone", "owner-down", "fails"} {
		if c := byName[name]; c.Phase != "exited" || c.restartPending != nil {
			t.Errorf("%s: phase %s, pending %v; want it left exited", name, c.Phase, c.restartPending != nil)
		}
	}
	// Decided at this start: the next does not ask again. A start that
	// failed is asked again.
	for _, name := range []string{"on-failure-spent", "no-policy", "child-of-down", "child-of-gone", "owner-down"} {
		if onDisk(t, byName[name]).Interrupted {
			t.Errorf("%s: still interrupted on its record after this start decided", name)
		}
	}
	if !onDisk(t, byName["fails"]).Interrupted {
		t.Error("a restart that failed is no longer due at the next start")
	}
	lines := map[string]string{}
	for _, line := range strings.Split(logs.String(), "\n") {
		if _, rest, ok := strings.Cut(line, "engine start: Docker container "); ok {
			name, _, _ := strings.Cut(rest, " ")
			if lines[name] != "" {
				t.Errorf("%s logged twice: %q and %q", name, lines[name], rest)
			}
			lines[name] = rest
		}
	}
	for name, reason := range map[string]string{
		"always":           "starting it again (restart policy always)",
		"on-failure-left":  "starting it again (restart policy on-failure:3)",
		"child-of-up":      "starting it again (restart policy always)",
		"no-policy":        "not starting it again: it has no restart policy",
		"owner-down":       "not starting it again: it has no restart policy",
		"on-failure-spent": "not starting it again: restart policy on-failure:2 has made its 2 restarts",
		"child-of-down":    "not starting it again: the container whose Docker socket created it (" + ownerDown.ID[:12] + ") does not run",
		"child-of-gone":    "not starting it again: the container whose Docker socket created it (" + restartTestID("gone")[:12] + ") does not run",
	} {
		if !strings.Contains(lines[name], reason) || !strings.Contains(lines[name], byName[name].ID[:12]) {
			t.Errorf("%s logged %q, want %q", name, lines[name], reason)
		}
	}
	if len(lines) != len(all) {
		t.Errorf("%d log lines for %d containers: %v", len(lines), len(all), lines)
	}
}

// A container started, stopped or removed after the engine opened its
// socket and before its restart ran keeps what it was asked for: the
// restart the engine start held for it is cancelled as a pending one is.
func TestEngineStartRestartYieldsToARequestMeanwhile(t *testing.T) {
	logs := captureLog(t)
	stopped := restartTestContainer("stopped", "always", 0)
	started := restartTestContainer("started", "always", 0)
	removed := restartTestContainer("removed", "always", 0)
	s := restartTestEngine(t, stopped, started, removed)
	started.Phase = "running"
	removed.removed = true
	restart := func(c *dockerContainer) {
		// A stop answered before the restart took the lifecycle lock.
		if err := s.stopWith(context.Background(), c, 10, "stop", 0); err != nil {
			t.Error(err)
		}
		s.restartAtEngineStart(c)
	}
	s.restartInterrupted(context.Background(), []*dockerContainer{stopped, started, removed}, restart)
	if stopped.Phase != "exited" || stopped.RestartCount != 0 || stopped.restartPending != nil {
		t.Errorf("a container stopped meanwhile: phase %s, %d restarts, pending %v", stopped.Phase, stopped.RestartCount, stopped.restartPending != nil)
	}
	if onDisk(t, stopped).Interrupted {
		t.Error("a container stopped meanwhile would start again at the next engine start")
	}
	for _, want := range []string{"started (" + started.ID[:12] + ") ran when the machine stopped; not starting it again: it was started",
		"removed (" + removed.ID[:12] + ") ran when the machine stopped; not starting it again: it was removed"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %q lacks %q", logs.String(), want)
		}
	}
}

// An engine stopping before the start's restarts begin starts none.
func TestEngineStartRestartsNothingOnceStopping(t *testing.T) {
	c := restartTestContainer("a", "always", 0)
	s := restartTestEngine(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.restartInterrupted(ctx, []*dockerContainer{c}, func(*dockerContainer) { t.Error("restarted while the engine stops") })
	if c.restartPending != nil {
		t.Error("restart left pending")
	}
	// The machine's stop begun under it leaves what it has not started to
	// the next engine start.
	s.beginMachineStop()
	s.restartInterrupted(context.Background(), []*dockerContainer{c}, func(*dockerContainer) { t.Error("restarted while the machine stops") })
	if c.restartPending != nil || !c.Interrupted {
		t.Errorf("pending %v, interrupted %v; want it due at the next start", c.restartPending != nil, c.Interrupted)
	}
}

// restartTestID is a full container ID made of name.
func restartTestID(name string) string {
	return strings.Repeat("0", 64-len(name)*2) + hex.EncodeToString([]byte(name))
}

// restartTestContainer is a container recover found interrupted.
func restartTestContainer(name, policy string, max int) *dockerContainer {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: restartTestID(name), Name: name, Phase: "running"}, changed: make(chan struct{})}
	c.Config.HostConfig.RestartPolicy = dockerRestartPolicy{policy, max}
	c.markInterrupted(time.Now().UTC())
	return c
}

// restartTestEngine is an engine holding cs, their records saved as they
// stand, in a directory of the test's own.
func restartTestEngine(t *testing.T, cs ...*dockerContainer) *dockerEngine {
	t.Helper()
	old := dockerStateRoot
	dockerStateRoot = t.TempDir()
	t.Cleanup(func() { dockerStateRoot = old })
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, c := range cs {
		if err := os.MkdirAll(c.dir(), 0700); err != nil {
			t.Fatal(err)
		}
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		s.containers[c.ID] = c
	}
	return s
}

// onDisk is c's record as saved.
func onDisk(t *testing.T, c *dockerContainer) *dockerContainer {
	t.Helper()
	r, err := loadDockerRecord(filepath.Join(dockerStateRoot, "containers"), c.ID)
	if err != nil {
		t.Fatalf("load %s: %v", c.Name, err)
	}
	return r
}

// runningTestContainer is a container that runs, started by the host's
// socket, its start intent saved.
func runningTestContainer(t *testing.T, name, policy string, max int) *dockerContainer {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: restartTestID(name), Name: name, Phase: "running", Exits: 1}, changed: make(chan struct{})}
	c.Config.HostConfig.RestartPolicy = dockerRestartPolicy{policy, max}
	c.Started = time.Now().Add(-time.Minute).UTC()
	return c
}

// exitOf is the run goroutine's exit, as startWithContext records it: the
// exit, the record saved, then the policy's restart, if any.
func exitOf(t *testing.T, s *dockerEngine, c *dockerContainer, code int32, runErr error) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordExitLocked(c, result{ExitCode: code, ExitKnown: runErr == nil}, runErr)
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	if runErr == nil {
		s.scheduleRestartLocked(c, c.Exit)
	}
}

// nextStart is the next engine start of the machine: it reads cs's records
// (recover), and restarts by their policies the ones the stop interrupted
// (restartInterrupted), each start recording what its start intent would.
// It answers the names it restarted, in order.
func nextStart(t *testing.T, cs ...*dockerContainer) (*dockerEngine, []string) {
	t.Helper()
	next := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, c := range cs {
		r := onDisk(t, c)
		if next.recoverInterruption(r, time.Now().UTC()) {
			if err := r.save(); err != nil {
				t.Fatal(err)
			}
		}
		next.containers[r.ID] = r
	}
	var mu sync.Mutex
	var restarted []string
	next.restartInterrupted(context.Background(), next.interruptedAtRecovery, func(c *dockerContainer) {
		next.mu.Lock()
		defer next.mu.Unlock()
		c.restartPending = nil
		c.Phase, c.Interrupted = "running", false
		mu.Lock()
		restarted = append(restarted, c.Name)
		mu.Unlock()
	})
	return next, restarted
}

// 2026-12-11, engine 0.22.1: a rig upgrade stopped the machine gracefully
// and the engine recorded one container's exit during the poweroff, as a
// plain exit, so its unless-stopped policy never started it again. An exit
// the engine sees once the machine's stop began is the machine's, however
// the process ended (0 on the SIGTERM guest init sends every process, or a
// wait containerd's shutdown cut off): exited 255, never a success, no
// restart during the stop, and the next engine start starts it again by its
// policy. A family member still waits for its owner.
func TestAnExitOnceTheMachineStopsIsTheMachinesAndRestartsAtTheNextStart(t *testing.T) {
	captureLog(t)
	owner := runningTestContainer(t, "owner", "unless-stopped", 0)
	owner.EngineSocket = true
	child := runningTestContainer(t, "child", "always", 0)
	child.CreatedBy = owner.ID
	cs := []*dockerContainer{
		runningTestContainer(t, "always", "always", 0),
		runningTestContainer(t, "unless-stopped", "unless-stopped", 0),
		runningTestContainer(t, "on-failure", "on-failure", 0),
		runningTestContainer(t, "on-failure-left", "on-failure", 3),
		runningTestContainer(t, "on-failure-spent", "on-failure", 2),
		runningTestContainer(t, "no-policy", "", 0),
		runningTestContainer(t, "cut-off", "unless-stopped", 0),
		child, owner,
	}
	s := restartTestEngine(t, cs...)
	byName := map[string]*dockerContainer{}
	for _, c := range cs {
		byName[c.Name] = c
	}
	byName["on-failure-left"].RestartCount = 2
	byName["on-failure-spent"].RestartCount = 2
	s.beginMachineStop()
	for _, c := range cs {
		var runErr error
		if c.Name == "cut-off" {
			runErr = errors.New("failed to get task exit status: rpc error: code = Unavailable desc = shutdown")
		}
		exitOf(t, s, c, 0, runErr)
	}
	for _, c := range cs {
		r := onDisk(t, c)
		if c.restartPending != nil || r.Phase != "exited" || r.Exit != dockerLostExit || !r.Interrupted || r.Failure != "" {
			t.Errorf("%s: pending %v, recorded %s exit %d interrupted %v failure %q; want exited 255, interrupted, nothing pending",
				c.Name, c.restartPending != nil, r.Phase, r.Exit, r.Interrupted, r.Failure)
		}
	}
	next, restarted := nextStart(t, cs...)
	want := []string{"always", "child", "cut-off", "on-failure", "on-failure-left", "owner", "unless-stopped"}
	if got := slices.Sorted(slices.Values(restarted)); !slices.Equal(got, want) {
		t.Fatalf("the next start restarted %v, want %v", got, want)
	}
	if restarted[len(restarted)-1] != "child" {
		t.Errorf("the family member started before its owner's wave: %v", restarted)
	}
	for _, name := range []string{"no-policy", "on-failure-spent"} {
		if r := next.containers[byName[name].ID]; r.Phase != "exited" || r.Interrupted {
			t.Errorf("%s: %s, interrupted %v; want it left exited, decided", name, r.Phase, r.Interrupted)
		}
	}
}

// An exit the engine recorded before the machine's stop began is the
// container's own: it keeps its code, and its policy decides as at any exit.
// One its policy does not restart (on-failure after exit 0, no policy) is not
// started at the next engine start; one it was to restart, its restart
// pending in its backoff when the stop began, is left to the next start, as
// is a restart that comes due during the stop.
func TestAnExitBeforeTheMachineStopsIsTheContainersOwn(t *testing.T) {
	logs := captureLog(t)
	clean := runningTestContainer(t, "clean", "on-failure", 0)
	none := runningTestContainer(t, "none", "", 0)
	backoff := runningTestContainer(t, "backoff", "always", 0)
	failing := runningTestContainer(t, "failing", "on-failure", 3)
	failing.RestartCount = 1
	for _, c := range []*dockerContainer{backoff, failing} {
		// Deep in their backoff (a short run keeps it): the restart the exit
		// schedules is a minute away, and the machine's stop comes first.
		c.Started, c.restartDelay = time.Now().UTC(), 30*time.Second
	}
	s := restartTestEngine(t, clean, none, backoff, failing)
	exitOf(t, s, clean, 0, nil)
	exitOf(t, s, none, 3, nil)
	exitOf(t, s, backoff, 1, nil)
	exitOf(t, s, failing, 1, nil)
	if clean.restartPending != nil || none.restartPending != nil || backoff.restartPending == nil || failing.restartPending == nil {
		t.Fatal("the policies decided otherwise at the exits")
	}
	s.beginMachineStop()
	for _, c := range []*dockerContainer{clean, none, backoff, failing} {
		r := onDisk(t, c)
		if c.restartPending != nil {
			t.Errorf("%s: a restart pending once the machine stops", c.Name)
		}
		if want := c == backoff || c == failing; r.Interrupted != want || r.Exit == dockerLostExit {
			t.Errorf("%s: recorded exit %d, interrupted %v; want its own exit, interrupted %v", c.Name, r.Exit, r.Interrupted, want)
		}
	}
	if !strings.Contains(logs.String(), "machine stop: Docker container backoff ("+backoff.ID[:12]+") was to start again by its restart policy always; the next engine start does") {
		t.Errorf("no line for the restart left to the next start: %q", logs.String())
	}
	if _, restarted := nextStart(t, clean, none, backoff, failing); !slices.Equal(slices.Sorted(slices.Values(restarted)), []string{"backoff", "failing"}) {
		t.Errorf("the next start restarted %v, want backoff and failing", restarted)
	}

	// A restart that comes due once the stop began starts nothing.
	due := restartTestContainer("due", "unless-stopped", 0)
	due.Interrupted = false
	s = restartTestEngine(t, due)
	s.beginMachineStop()
	due.restartPending = heldRestart()
	s.restartByPolicy(due)
	if due.Phase != "exited" || due.RestartCount != 0 || !onDisk(t, due).Interrupted {
		t.Errorf("a restart due during the stop: %s, %d restarts, interrupted %v; want it left to the next start", due.Phase, due.RestartCount, onDisk(t, due).Interrupted)
	}
	// So is a restart the stop made fail: due again at the next start.
	failed := restartTestContainer("failed", "always", 0)
	failed.Interrupted = false
	s = restartTestEngine(t, failed)
	exits, exit := failed.Exits, failed.Exit
	failed.Exit = -1 // the failed start's own exit (recordStartFailure)
	s.beginMachineStop()
	s.restartFailed(failed, exits, exit)
	if r := onDisk(t, failed); !r.Interrupted || r.Exit != exit {
		t.Errorf("a restart the stop failed: exit %d, interrupted %v; want exit %d, due at the next start", r.Exit, r.Interrupted, exit)
	}
}

// A stop or kill asked for wins over the machine's stop: the container stays
// stopped, whether its exit came before the machine's stop began or during
// it, and a stop or kill of one whose restart the next start was to make
// drops that restart.
func TestAStopAskedForWinsOverTheMachinesStop(t *testing.T) {
	captureLog(t)
	before := runningTestContainer(t, "before", "unless-stopped", 0)
	racing := runningTestContainer(t, "racing", "always", 0)
	s := restartTestEngine(t, before, racing)
	s.mu.Lock()
	before.manualStop = true
	s.mu.Unlock()
	exitOf(t, s, before, 143, nil)
	s.mu.Lock()
	racing.manualStop = true // its stop was asked for; its exit comes during the machine's stop
	s.mu.Unlock()
	s.beginMachineStop()
	exitOf(t, s, racing, 137, nil)
	for c, code := range map[*dockerContainer]int32{before: 143, racing: 137} {
		if r := onDisk(t, c); r.Interrupted || r.Exit != code || c.restartPending != nil {
			t.Errorf("%s: exit %d, interrupted %v, pending %v; want its stop's exit %d and no restart", c.Name, r.Exit, r.Interrupted, c.restartPending != nil, code)
		}
	}
	if _, restarted := nextStart(t, before, racing); len(restarted) > 0 {
		t.Errorf("the next start restarted %v, which were stopped", restarted)
	}

	// Killed while its restart for the next start was pending (an engine
	// start's held restart): it stays down at the start after that too.
	killed := restartTestContainer("killed", "unless-stopped", 0)
	s = restartTestEngine(t, killed)
	killed.restartPending = heldRestart()
	if !s.killRestarting(killed, unix.SIGTERM) || killed.restartPending != nil || onDisk(t, killed).Interrupted {
		t.Errorf("a kill of a container whose restart was pending: pending %v, interrupted %v", killed.restartPending != nil, onDisk(t, killed).Interrupted)
	}
}

// The next engine start reads each record for the machine's stop: a run
// still starting or running ended with the machine; a record that says so
// was the machine's; a plain exit is the container's own, also one an engine
// before this one recorded during its machine's stop (nothing on its record
// tells it apart); a dead record an earlier engine left for its machine's
// stop is rewritten as exited, with no restart.
func TestRecoveryReadsTheMachinesStopFromTheRecord(t *testing.T) {
	busy := runningTestContainer(t, "busy", "always", 0)
	busy.Phase = "starting"
	marked := restartTestContainer("marked", "always", 0)
	plain := restartTestContainer("plain", "always", 0)
	plain.Interrupted = false
	legacy := restartTestContainer("legacy", "always", 0)
	legacy.Phase, legacy.Exit, legacy.Failure, legacy.Interrupted = "dead", -1, legacyInterruptedFailure, false
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for c, changed := range map[*dockerContainer]bool{busy: true, marked: false, plain: false, legacy: true} {
		if got := s.recoverInterruption(c, time.Now().UTC()); got != changed {
			t.Errorf("%s: changed %v, want %v", c.Name, got, changed)
		}
	}
	got := []string{}
	for _, c := range s.interruptedAtRecovery {
		got = append(got, c.Name)
	}
	if slices.Sort(got); !slices.Equal(got, []string{"busy", "marked"}) {
		t.Errorf("interrupted at recovery: %v, want busy and marked", got)
	}
	if busy.Phase != "exited" || busy.Exit != dockerLostExit || legacy.Phase != "exited" || legacy.Interrupted {
		t.Errorf("busy %s %d, legacy %s interrupted %v", busy.Phase, busy.Exit, legacy.Phase, legacy.Interrupted)
	}
}
