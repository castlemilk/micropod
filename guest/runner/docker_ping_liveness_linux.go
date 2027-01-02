//go:build linux

package main

import (
	"context"
	"log"
	"net/http"
	"runtime"
	"time"
)

// engineLockStalledMessage is returned on HTTP 503 by /_ping when dockerEngine.mu
// cannot be read-locked within pingLockTimeout. HVFGuestWatchdog matches this
// phrase to classify the round as `.stalled` even while kernel MMIO continues.
const engineLockStalledMessage = "engine state lock stalled"

var (
	// pingLockTimeout is bounded below HVFGuestWatchdog's 5s ping timeout so
	// callers receive an explicit HTTP 503 instead of a raw read timeout, while
	// staying far above healthy sub-millisecond mu hold times. Swapped in tests.
	pingLockTimeout      = 3 * time.Second
	pingLockDumpInterval = 60 * time.Second
	pingLockStackDump    = func(reason string, stacks []byte) {
		log.Printf("%s; goroutine dump (%d bytes):\n%s", reason, len(stacks), stacks)
	}
)

// probeEngineLock verifies dockerEngine.mu is not wedged before /_ping answers
// 200 OK. In the uncontended fast path it performs a single TryRLock/RUnlock
// with zero allocations or goroutines. Under contention it shares a single
// RLock waiter across all concurrent /_ping callers so an engine deadlock never
// leaks goroutines, dumps stacks at most once per pingLockDumpInterval, and
// fails closed with HTTP 503.
func (s *dockerEngine) probeEngineLock(ctx context.Context) error {
	if s.mu.TryRLock() {
		s.mu.RUnlock()
		return nil
	}
	s.pingProbeMu.Lock()
	done := s.pingProbeDone
	if done == nil {
		done = make(chan struct{})
		s.pingProbeDone = done
		go func(ch chan struct{}) {
			s.mu.RLock()
			s.mu.RUnlock()
			s.pingProbeMu.Lock()
			if s.pingProbeDone == ch {
				s.pingProbeDone = nil
			}
			s.pingProbeMu.Unlock()
			close(ch)
		}(done)
	}
	s.pingProbeMu.Unlock()

	timer := time.NewTimer(pingLockTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fail(http.StatusServiceUnavailable, engineLockStalledMessage)
	case <-timer.C:
		s.dumpStacksIfDue("docker /_ping: " + engineLockStalledMessage)
		return fail(http.StatusServiceUnavailable, engineLockStalledMessage)
	}
}

func (s *dockerEngine) dumpStacksIfDue(reason string) {
	now := time.Now().Unix()
	prev := s.lastLockDumpUnix.Load()
	if prev > 0 && time.Duration(now-prev)*time.Second < pingLockDumpInterval {
		return
	}
	if !s.lastLockDumpUnix.CompareAndSwap(prev, now) {
		return
	}
	buf := make([]byte, 256<<10)
	n := runtime.Stack(buf, true)
	pingLockStackDump(reason, buf[:n])
}
