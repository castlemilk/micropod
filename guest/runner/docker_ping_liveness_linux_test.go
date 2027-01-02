//go:build linux

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPingProbesEngineLockAndDumpsStacksOnStall(t *testing.T) {
	oldTimeout := pingLockTimeout
	oldInterval := pingLockDumpInterval
	oldDump := pingLockStackDump
	pingLockTimeout = 60 * time.Millisecond
	pingLockDumpInterval = time.Minute
	var dumps atomic.Int32
	pingLockStackDump = func(_ string, stacks []byte) {
		if len(stacks) > 0 {
			dumps.Add(1)
		}
	}
	t.Cleanup(func() {
		pingLockTimeout = oldTimeout
		pingLockDumpInterval = oldInterval
		pingLockStackDump = oldDump
	})

	s := &dockerEngine{containers: map[string]*dockerContainer{}}

	// 1. Healthy uncontended /_ping returns 200 OK.
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_ping", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
		t.Fatalf("healthy /_ping = %d %q, want 200 OK", rec.Code, rec.Body.String())
	}

	// 2. Brief write lock (< pingLockTimeout) succeeds once released.
	s.mu.Lock()
	go func() {
		time.Sleep(15 * time.Millisecond)
		s.mu.Unlock()
	}()
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/_ping", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("briefly contended /_ping = %d %q, want 200", rec2.Code, rec2.Body.String())
	}

	// 3. Wedged s.mu: multiple concurrent /_ping callers all fail with HTTP 503
	//    and engineLockStalledMessage, and stack dump fires at most once.
	s.mu.Lock()
	var wg sync.WaitGroup
	codes := make([]int, 4)
	bodies := make([]string, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRecorder()
			s.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/_ping", nil))
			codes[idx] = r.Code
			bodies[idx] = r.Body.String()
		}(i)
	}
	wg.Wait()
	for i := range 4 {
		if codes[i] != http.StatusServiceUnavailable || !strings.Contains(bodies[i], engineLockStalledMessage) {
			t.Fatalf("stalled /_ping[%d] = %d %q, want 503 %q", i, codes[i], bodies[i], engineLockStalledMessage)
		}
	}
	if got := dumps.Load(); got != 1 {
		t.Fatalf("stack dumps during stall = %d, want 1 (rate-limited)", got)
	}

	// 4. Releasing s.mu immediately restores 200 OK.
	s.mu.Unlock()
	rec3 := httptest.NewRecorder()
	s.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/_ping", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("recovered /_ping = %d %q, want 200", rec3.Code, rec3.Body.String())
	}
}
