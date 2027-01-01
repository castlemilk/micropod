//go:build linux

package main

import (
	"testing"
	"time"
)

func TestWave7BSealedDefaultCPUScaling(t *testing.T) {
	cases := []struct {
		cpus       int
		wantIdle   int
		wantFreeze int
	}{
		{cpus: 4, wantIdle: 4, wantFreeze: 8},
		{cpus: 8, wantIdle: 4, wantFreeze: 8},
		{cpus: 10, wantIdle: 5, wantFreeze: 8},
		{cpus: 16, wantIdle: 8, wantFreeze: 12},
		{cpus: 20, wantIdle: 10, wantFreeze: 15},
	}
	for _, tc := range cases {
		if got := sealedDefaultIdleBusyCPUsFor(tc.cpus); got != tc.wantIdle {
			t.Errorf("sealedDefaultIdleBusyCPUsFor(%d) = %d, want %d", tc.cpus, got, tc.wantIdle)
		}
		if got := sealedDefaultFreezeBusyCPUsFor(tc.cpus); got != tc.wantFreeze {
			t.Errorf("sealedDefaultFreezeBusyCPUsFor(%d) = %d, want %d", tc.cpus, got, tc.wantFreeze)
		}
	}

	// Explicit policy overrides must still take precedence over dynamic defaults.
	pol := cachePolicy{
		SealedGo: &sealedGoPolicy{
			Mode:               sealedModeModules,
			SeedIdleBusyCPUs:   2,
			SeedFreezeBusyCPUs: 3,
		},
	}
	set := pol.sealed()
	if set.idleBusyCPUs != 2 || set.freezeBusyCPUs != 3 {
		t.Fatalf("explicit policy overrides lost: idle=%d freeze=%d, want 2/3", set.idleBusyCPUs, set.freezeBusyCPUs)
	}
}

func TestWave7BReadyToStartSurvivesTransientCreateAndGatesLaunch(t *testing.T) {
	s := &dockerEngine{}
	// 20-vCPU rig with 6 busy vCPUs (30% busy, 14 idle vCPUs) and low PSI.
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{
		at:              time.Now(),
		cpus:            20,
		cpuBusyFraction: 0.30,
	}
	s.capacity.mu.Unlock()
	q := newSealedSeeder(s)
	set := sealedSettings{
		idleBusyCPUs:   sealedDefaultIdleBusyCPUsFor(20),   // 10
		freezeBusyCPUs: sealedDefaultFreezeBusyCPUsFor(20), // 15
	}

	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	var idleSince time.Time

	// T+0s: starts accumulating quiet window.
	if q.readyToStart(set, t0, &idleSince) {
		t.Fatal("should not launch before seedIdleWindow elapses")
	}
	if !idleSince.Equal(t0) {
		t.Fatalf("idleSince = %v, want %v", idleSince, t0)
	}

	// T+20s: a transient container create runs while CPU remains quiet.
	// It must NOT reset idleSince back to zero.
	s.capacity.creating.Store(1)
	if q.readyToStart(set, t0.Add(20*time.Second), &idleSince) {
		t.Fatal("should not launch before seedIdleWindow elapses")
	}
	if !idleSince.Equal(t0) {
		t.Fatalf("transient container create wiped idleSince: got %v, want %v", idleSince, t0)
	}

	// T+30s: window elapsed, but a container start is in flight -> defer launch
	// without wiping idleSince.
	s.capacity.creating.Store(0)
	s.capacity.starting.Store(1)
	if q.readyToStart(set, t0.Add(seedIdleWindow), &idleSince) {
		t.Fatal("must not launch while container start is in flight")
	}
	if !idleSince.Equal(t0) {
		t.Fatalf("in-flight start wiped idleSince: got %v, want %v", idleSince, t0)
	}

	// T+31s: start completes -> launches immediately and clears idleSince.
	s.capacity.starting.Store(0)
	if !q.readyToStart(set, t0.Add(seedIdleWindow+time.Second), &idleSince) {
		t.Fatal("expected readyToStart=true once start finished after full quiet window")
	}
	if !idleSince.IsZero() {
		t.Fatalf("idleSince should reset after launch, got %v", idleSince)
	}

	// High CPU utilization must still reset idleSince immediately.
	_ = q.readyToStart(set, t0.Add(40*time.Second), &idleSince)
	if idleSince.IsZero() {
		t.Fatal("expected idleSince to be set")
	}
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{
		at:              time.Now(),
		cpus:            20,
		cpuBusyFraction: 0.60, // 12 busy >= 10 idleBusyCPUs
	}
	s.capacity.mu.Unlock()
	if q.readyToStart(set, t0.Add(50*time.Second), &idleSince) {
		t.Fatal("must not launch when busy CPUs >= idleBusyCPUs")
	}
	if !idleSince.IsZero() {
		t.Fatalf("high CPU busy must reset idleSince, got %v", idleSince)
	}
}
