//go:build linux

package main

import (
	"testing"
	"time"
)

func TestWave7DStaleTestcontainerCandidatesSelection(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-(staleTestcontainerGrace + 5*time.Minute))
	freshTime := now.Add(-10 * time.Minute)

	s := &dockerEngine{
		containers: map[string]*dockerContainer{},
		ryukSessions: map[string]int{
			"sess-active-ryuk": 1,
		},
	}

	add := func(id, phase, createdBy string, created, finished time.Time, labels map[string]string) {
		s.containers[id] = &dockerContainer{
			dockerRecord: dockerRecord{
				ID:        id,
				Name:      id,
				Phase:     phase,
				Created:   created,
				Finished:  finished,
				CreatedBy: createdBy,
				Config:    dockerConfig{Labels: labels},
			},
			changed: make(chan struct{}),
		}
	}

	// 1. Stale exited testcontainer without Ryuk -> MUST be reaped.
	add("stale-exited-tc", "exited", "", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
		tcSession:   "sess-abandoned-1",
	})
	// 2. Stale created testcontainer (abandoned before start) -> MUST be reaped.
	add("stale-created-tc", "created", "", oldTime, time.Time{}, map[string]string{
		tcRootLabel: "true",
		tcReap:      "true",
		tcSession:   "sess-abandoned-2",
	})
	// 3. Stale exited testcontainer whose parent job is already gone -> MUST be reaped.
	add("stale-orphan-parent-tc", "exited", "missing-parent", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
	})

	// 4. Fresh exited testcontainer (<30m) -> KEEP.
	add("fresh-exited-tc", "exited", "", oldTime, freshTime, map[string]string{
		tcRootLabel: "true",
		tcSession:   "sess-fresh",
	})
	// 5. Stale exited testcontainer with active Ryuk socket -> KEEP.
	add("active-ryuk-tc", "exited", "", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
		tcSession:   "sess-active-ryuk",
	})
	// 6. Stale exited testcontainer with a running sibling in the same session -> KEEP.
	add("running-sibling-tc", "running", "", oldTime, time.Time{}, map[string]string{
		tcRootLabel: "true",
		tcSession:   "sess-with-sibling",
	})
	add("exited-sibling-tc", "exited", "", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
		tcSession:   "sess-with-sibling",
	})
	// 7. Stale exited testcontainer owned by a still-running Cuttlefish job -> KEEP.
	add("live-parent-job", "running", "", oldTime, time.Time{}, map[string]string{
		"cuttle.kind": "attempt",
	})
	add("child-of-live-job", "exited", "live-parent-job", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
	})
	// 8. Non-testcontainer stopped app container -> KEEP.
	add("user-app-stopped", "exited", "", oldTime, oldTime, map[string]string{
		"app": "my-service",
	})
	// 9. Ryuk container itself -> KEEP.
	add("ryuk-itself", "exited", "", oldTime, oldTime, map[string]string{
		tcRootLabel: "true",
		tcRyukLabel: "true",
	})

	got := map[string]bool{}
	for _, c := range s.staleTestcontainerCandidatesLocked(now) {
		got[c.ID] = true
	}

	want := []string{"stale-exited-tc", "stale-created-tc", "stale-orphan-parent-tc"}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want exactly %v", got, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("missing expected stale candidate %q in %v", id, got)
		}
	}
}

func TestWave7DOpenCleanupSocketDoesNotDeadlockUnderEngineMu(t *testing.T) {
	useEngineGate(t)

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	c := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:     "ryuk-container-id",
			Config: ryukSpec(),
		},
	}

	// openCleanupSocket is called by start() while s.mu is held. It must not
	// re-enter s.mu (which deadlocked the entire Docker API on the first Ryuk start).
	done := make(chan struct{})
	var (
		sockPath    string
		closeSocket func()
		err         error
	)
	go func() {
		defer close(done)
		s.mu.Lock()
		defer s.mu.Unlock()
		sockPath, closeSocket, err = s.openCleanupSocket(c)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("openCleanupSocket deadlocked while s.mu was held")
	}
	if err != nil || sockPath == "" {
		t.Fatalf("openCleanupSocket = (%q, %v), want socket path and nil err", sockPath, err)
	}

	sid := ryukSpec().Labels[tcSession]
	s.ryukSessionsMu.Lock()
	gotActive := s.ryukSessions[sid]
	s.ryukSessionsMu.Unlock()
	if gotActive != 1 {
		t.Fatalf("ryukSessions[%q] = %d, want 1", sid, gotActive)
	}

	// Closing must also work cleanly whether or not s.mu is held.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		s.mu.Lock()
		defer s.mu.Unlock()
		closeSocket()
	}()
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("closeSocket deadlocked while s.mu was held")
	}

	s.ryukSessionsMu.Lock()
	gotAfter := s.ryukSessions[sid]
	s.ryukSessionsMu.Unlock()
	if gotAfter != 0 {
		t.Fatalf("ryukSessions[%q] after close = %d, want 0", sid, gotAfter)
	}
}
