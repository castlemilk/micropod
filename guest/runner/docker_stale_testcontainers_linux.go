//go:build linux

package main

import (
	"context"
	"log"
	"time"
)

// Stale Testcontainers GC reaps abandoned ephemeral testcontainers left in
// `created`, `exited`, or `dead` state after a host-side test crashed before
// Ryuk connected or ran with TESTCONTAINERS_RYUK_DISABLED=true. It never
// touches running containers, non-testcontainers, active Ryuk sessions,
// sessions with any running sibling container, or containers owned by a
// still-present Cuttlefish job (whose family reaper cleans them on exit).
const (
	tcRootLabel                = "org.testcontainers"
	tcRyukLabel                = "org.testcontainers.ryuk"
	staleTestcontainerGrace    = 30 * time.Minute
	staleTestcontainerSweepGap = 5 * time.Minute
)

func (s *dockerEngine) staleTestcontainerCandidatesLocked(now time.Time) []*dockerContainer {
	if len(s.containers) == 0 {
		return nil
	}
	activeSessions := map[string]struct{}{}
	s.ryukSessionsMu.Lock()
	for sid, n := range s.ryukSessions {
		if n > 0 && sid != "" {
			activeSessions[sid] = struct{}{}
		}
	}
	s.ryukSessionsMu.Unlock()
	for _, c := range s.containers {
		if c.removed || c.stopped() {
			continue
		}
		if sid := c.Config.Labels[tcSession]; sid != "" {
			activeSessions[sid] = struct{}{}
		}
	}

	var stale []*dockerContainer
	for _, c := range s.containers {
		if c.removed || !c.stopped() {
			continue
		}
		switch c.Phase {
		case "created", "exited", "dead":
		default:
			continue
		}
		labels := c.Config.Labels
		if labels[tcRootLabel] != "true" || labels[tcRyukLabel] == "true" {
			continue
		}
		if c.CreatedBy != "" {
			if parent := s.containers[c.CreatedBy]; parent != nil && !parent.removed {
				continue
			}
		}
		if sid := labels[tcSession]; sid != "" {
			if _, active := activeSessions[sid]; active {
				continue
			}
		}
		ref := c.Created
		if c.Phase != "created" && !c.Finished.IsZero() {
			ref = c.Finished
		}
		if ref.IsZero() || now.Sub(ref) < staleTestcontainerGrace {
			continue
		}
		stale = append(stale, c)
	}
	return stale
}

func (s *dockerEngine) pruneStaleTestcontainers(ctx context.Context) int {
	now := osDiskGCNow()
	s.mu.RLock()
	candidates := s.staleTestcontainerCandidatesLocked(now)
	s.mu.RUnlock()
	if len(candidates) == 0 {
		return 0
	}
	removed := 0
	for _, c := range candidates {
		rmCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := s.remove(rmCtx, c, false)
		cancel()
		if err != nil {
			continue
		}
		removed++
	}
	if removed > 0 {
		s.metrics.reaper.containersReaped.Add(uint64(removed))
		log.Printf("stale testcontainer gc: removed %d orphaned testcontainer(s) older than %s", removed, staleTestcontainerGrace)
	}
	return removed
}
