package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestParseStandbyTarget(t *testing.T) {
	for raw, want := range map[string]int{
		"":    defaultStandbyPoolTarget,
		"0":   0,
		"6":   6,
		"99":  maxStandbyPoolTarget,
		"-1":  defaultStandbyPoolTarget,
		"bad": defaultStandbyPoolTarget,
	} {
		if got := parseStandbyTarget(raw); got != want {
			t.Errorf("parseStandbyTarget(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestStandbyPoolCanPrimeRespectsHeadroom(t *testing.T) {
	s := &dockerEngine{}
	if !s.standbyPoolCanPrime() {
		t.Fatal("idle engine should allow standby priming")
	}
	s.capacity.starting.Add(1)
	if s.standbyPoolCanPrime() {
		t.Fatal("active container start should pause standby priming")
	}
	s.capacity.starting.Add(-1)

	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.90}
	s.capacity.mu.Unlock()
	if s.standbyPoolCanPrime() {
		t.Fatal("high CPU load should pause standby priming")
	}

	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.25}
	s.capacity.mu.Unlock()
	if !s.standbyPoolCanPrime() {
		t.Fatal("moderate CPU load should allow standby priming")
	}

	s.mu.Lock()
	s.machineStopping = true
	s.mu.Unlock()
	if s.standbyPoolCanPrime() {
		t.Fatal("stopping engine must not prime standby pods")
	}
}

func TestDrainStandbyRemovesEntriesAndPods(t *testing.T) {
	oldReady := readyDir
	readyDir = filepath.Join(t.TempDir(), "standby")
	t.Cleanup(func() { readyDir = oldReady })
	if err := os.MkdirAll(readyDir, 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	podID := strings.Repeat("b", 64)
	if err := os.WriteFile(filepath.Join(readyDir, id+"."+podID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	rt := &orphanPodRuntime{pods: []*cri.PodSandbox{scheduledPod(id, podID, id, "micropod-ci")}}
	n := node{runtime: rt}
	n.drainStandby(context.Background())

	entries, err := readyPods()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("standby entries left after drain: %d", len(entries))
	}
	if len(rt.removed) != 1 || rt.removed[0] != podID {
		t.Fatalf("removed pods = %v, want [%s]", rt.removed, podID)
	}
}
