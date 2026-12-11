package main

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
		if c.Phase != "exited" || c.Exit != dockerLostExit || c.Exits != 3 || c.RuntimeID != "" || !c.Finished.Equal(at) || c.Failure != "" {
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
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, c := range all {
		byName[c.Name] = c
		s.containers[c.ID] = c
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
		c.Phase = "running"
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
	s := &dockerEngine{containers: map[string]*dockerContainer{stopped.ID: stopped, started.ID: started, removed.ID: removed}}
	started.Phase = "running"
	removed.removed = true
	restart := func(c *dockerContainer) {
		// A stop answered before the restart took the lifecycle lock.
		s.mu.Lock()
		c.manualStop = true
		c.cancelRestartLocked()
		s.mu.Unlock()
		s.restartAtEngineStart(c)
	}
	s.restartInterrupted(context.Background(), []*dockerContainer{stopped, started, removed}, restart)
	if stopped.Phase != "exited" || stopped.RestartCount != 0 || stopped.restartPending != nil {
		t.Errorf("a container stopped meanwhile: phase %s, %d restarts, pending %v", stopped.Phase, stopped.RestartCount, stopped.restartPending != nil)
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
	s := &dockerEngine{containers: map[string]*dockerContainer{c.ID: c}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.restartInterrupted(ctx, []*dockerContainer{c}, func(*dockerContainer) { t.Error("restarted while the engine stops") })
	if c.restartPending != nil {
		t.Error("restart left pending")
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
