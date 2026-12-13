package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeMetricsSource struct {
	mu           sync.Mutex
	nodeObs      RawNodeObservation
	containerObs map[string]RawCgroupObservation // key: owner/podUID/containerName
	readCalls    atomic.Int64
	nodeCalls    atomic.Int64
}

func newFakeMetricsSource() *fakeMetricsSource {
	return &fakeMetricsSource{
		containerObs: make(map[string]RawCgroupObservation),
	}
}

func (s *fakeMetricsSource) ReadNode(_ context.Context) (RawNodeObservation, error) {
	s.nodeCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeObs, nil
}

func (s *fakeMetricsSource) ReadContainer(_ context.Context, target PodContainerTarget) (RawCgroupObservation, error) {
	s.readCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	obs, ok := s.containerObs[fmt.Sprintf("%s/%s/%s", target.Owner, target.PodUID, target.ContainerName)]
	if !ok {
		return RawCgroupObservation{Unavailable: true}, nil
	}
	return obs, nil
}

func u64Ptr(v uint64) *uint64 { return &v }

func TestPodMetricsSharedSamplerFanoutNoExtraScansAndSlowReaderIsolation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pods    int
		readers int
	}{
		{name: "1pod_1reader", pods: 1, readers: 1},
		{name: "1pod_16readers", pods: 1, readers: 16},
		{name: "12pods_1reader", pods: 12, readers: 1},
		{name: "12pods_16readers", pods: 12, readers: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := newFakeMetricsSource()
			baseTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
			var clockMu sync.Mutex
			curTime := baseTime

			hub, err := NewPodMetricsHub("node-arm64-1", "boot-1", src)
			if err != nil {
				t.Fatalf("NewPodMetricsHub: %v", err)
			}
			hub.now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			}

			for i := 0; i < tc.pods; i++ {
				uid := fmt.Sprintf("uid-%02d", i)
				target := PodContainerTarget{
					Owner:         "owner-a",
					Namespace:     "default",
					PodName:       fmt.Sprintf("pod-%02d", i),
					PodUID:        uid,
					ContainerName: "app",
					ContainerID:   fmt.Sprintf("cid-%02d", i),
					Attempt:       1,
					SandboxID:     fmt.Sprintf("sb-%02d", i),
				}
				hub.RegisterTarget(target)
				src.containerObs[fmt.Sprintf("owner-a/%s/app", uid)] = RawCgroupObservation{
					CPUNanoseconds:       u64Ptr(uint64(1_000_000_000 * (i + 1))),
					WorkingSetBytes:      u64Ptr(uint64(32<<20 + i*1024)),
					SandboxOverheadBytes: u64Ptr(4 << 20),
					ObservedAt:           baseTime,
				}
			}
			src.nodeObs = RawNodeObservation{
				CPUNanoseconds:  u64Ptr(50_000_000_000),
				WorkingSetBytes: u64Ptr(512 << 20),
				ObservedAt:      baseTime,
			}

			// Attach N readers; keep reader 0 unread when readers > 1 to verify slow-reader isolation.
			subs := make([]*PodMetricsSubscriber, tc.readers)
			for i := 0; i < tc.readers; i++ {
				subs[i] = hub.Subscribe("owner-a", 2)
				defer subs[i].Close()
			}

			const cycles = 5
			var sampleAges []time.Duration
			for step := 0; step < cycles; step++ {
				clockMu.Lock()
				curTime = baseTime.Add(time.Duration(step) * time.Second)
				ts := curTime
				clockMu.Unlock()

				src.mu.Lock()
				src.nodeObs.CPUNanoseconds = u64Ptr(50_000_000_000 + uint64(step)*500_000_000)
				src.nodeObs.ObservedAt = ts
				for i := 0; i < tc.pods; i++ {
					key := fmt.Sprintf("owner-a/uid-%02d/app", i)
					obs := src.containerObs[key]
					obs.CPUNanoseconds = u64Ptr(uint64(1_000_000_000*(i+1)) + uint64(step)*100_000_000)
					obs.ObservedAt = ts
					src.containerObs[key] = obs
				}
				src.mu.Unlock()

				if err := hub.SampleOnce(context.Background()); err != nil {
					t.Fatalf("SampleOnce step %d: %v", step, err)
				}

				startReader := 0
				if tc.readers > 1 {
					startReader = 1 // Keep reader 0 deliberately stalled!
				}
				for r := startReader; r < tc.readers; r++ {
					select {
					case batch := <-subs[r].C():
						if len(batch.Containers) != tc.pods {
							t.Fatalf("reader %d got %d containers, want %d", r, len(batch.Containers), tc.pods)
						}
						if batch.BytesPerUpdate <= 0 {
							t.Fatalf("expected positive BytesPerUpdate")
						}
						sampleAges = append(sampleAges, batch.GeneratedAt.Sub(batch.Node.SourceTime))
					case <-time.After(time.Second):
						t.Fatalf("reader %d timed out waiting for batch", r)
					}
				}
			}

			// Extra readers MUST NOT multiply cgroup scans!
			wantContainerScans := int64(cycles * tc.pods)
			if got := src.readCalls.Load(); got != wantContainerScans {
				t.Fatalf("cgroup scan amplification detected: got %d container reads, want %d (readers=%d)", got, wantContainerScans, tc.readers)
			}
			if got := src.nodeCalls.Load(); got != cycles {
				t.Fatalf("got %d node scans, want %d", got, cycles)
			}
			if tc.readers > 1 && hub.DroppedDeliveries() == 0 {
				t.Fatalf("expected stalled reader 0 to trigger non-blocking drops")
			}
			slices.Sort(sampleAges)
			if len(sampleAges) > 0 && sampleAges[len(sampleAges)-1] > time.Second {
				t.Fatalf("unexpectedly high sample age: %v", sampleAges[len(sampleAges)-1])
			}
		})
	}
}

func TestPodMetricsCgroupV2DeltasIdleUnavailableStalePartialAndAttemptIsolation(t *testing.T) {
	// 1. Verify cgroup v2 parser matches Linux working-set formula (memory.current - inactive_file).
	cpuNS, ws := ParseCgroupV2Usage(
		"usage_usec 2500000\nuser_usec 2000000\nsystem_usec 500000\n",
		"104857600\n",
		"anon 60000000\ninactive_file 20971520\nactive_file 10000000\n",
	)
	if cpuNS == nil || *cpuNS != 2_500_000_000 {
		t.Fatalf("unexpected cpuNS: %v", cpuNS)
	}
	if ws == nil || *ws != (104857600-20971520) {
		t.Fatalf("unexpected workingSet: %v", ws)
	}

	src := newFakeMetricsSource()
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := t0

	hub, err := NewPodMetricsHub("node-1", "boot-1", src)
	if err != nil {
		t.Fatalf("NewPodMetricsHub: %v", err)
	}
	hub.now = func() time.Time { return now }
	hub.staleThreshold = 10 * time.Second

	src.nodeObs = RawNodeObservation{
		CPUNanoseconds:  u64Ptr(10_000_000_000),
		WorkingSetBytes: u64Ptr(256 << 20),
		ObservedAt:      t0,
	}

	// Register 4 containers testing: active load, idle, unavailable, and partial observations.
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-1", ContainerName: "busy", ContainerID: "same-cid", Attempt: 1, SandboxID: "sb-1"})
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-1", ContainerName: "idle", ContainerID: "cid-idle", Attempt: 1, SandboxID: "sb-1"})
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-1", ContainerName: "missing", ContainerID: "cid-miss", Attempt: 1, SandboxID: "sb-1"})
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-1", ContainerName: "partial", ContainerID: "cid-part", Attempt: 1, SandboxID: "sb-1"})

	src.containerObs["o1/uid-1/busy"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(1_000_000_000), WorkingSetBytes: u64Ptr(64 << 20), SandboxOverheadBytes: u64Ptr(5 << 20), ObservedAt: t0}
	src.containerObs["o1/uid-1/idle"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(500_000_000), WorkingSetBytes: u64Ptr(16 << 20), ObservedAt: t0}
	src.containerObs["o1/uid-1/missing"] = RawCgroupObservation{Unavailable: true, ObservedAt: t0}
	src.containerObs["o1/uid-1/partial"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(200_000_000), WorkingSetBytes: nil, Partial: true, ObservedAt: t0}

	_ = hub.SampleOnce(context.Background())

	// Second sample 2 seconds later: busy consumed 1.0 core-second (0.5 cores), idle consumed 0 (Idle=true).
	now = t0.Add(2 * time.Second)
	src.nodeObs.CPUNanoseconds = u64Ptr(11_000_000_000)
	src.nodeObs.ObservedAt = now
	src.containerObs["o1/uid-1/busy"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(2_000_000_000), WorkingSetBytes: u64Ptr(64 << 20), SandboxOverheadBytes: u64Ptr(5 << 20), ObservedAt: now}
	src.containerObs["o1/uid-1/idle"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(500_000_000), WorkingSetBytes: u64Ptr(16 << 20), ObservedAt: now}
	src.containerObs["o1/uid-1/partial"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(400_000_000), WorkingSetBytes: nil, Partial: true, ObservedAt: now}

	_ = hub.SampleOnce(context.Background())
	batch, ok := hub.LatestBatch("o1")
	if !ok {
		t.Fatalf("missing batch for o1")
	}
	byName := make(map[string]PodContainerMetricSample)
	for _, c := range batch.Containers {
		byName[c.ContainerName] = c
	}

	if busy := byName["busy"]; busy.CPUCores == nil || *busy.CPUCores < 0.49 || *busy.CPUCores > 0.51 || busy.Availability != MetricsAvailable {
		t.Fatalf("expected ~0.5 cores for busy, got %+v", busy)
	}
	if idle := byName["idle"]; idle.CPUCores == nil || *idle.CPUCores != 0 || !idle.Idle || idle.Availability != MetricsAvailable {
		t.Fatalf("expected valid idle=true with 0 cores, got %+v", idle)
	}
	if miss := byName["missing"]; miss.Availability != MetricsUnavailable || miss.CPUNanoseconds != nil || miss.WorkingSetBytes != nil || miss.CPUCores != nil {
		t.Fatalf("unavailable observation must stay nil (never 0), got %+v", miss)
	}
	if part := byName["partial"]; part.Availability != MetricsPartial || part.WorkingSetBytes != nil || part.CPUNanoseconds == nil {
		t.Fatalf("partial observation must preserve nil memory and partial availability, got %+v", part)
	}

	// Stale detection when clock advances past staleThreshold without a fresh sample.
	now = now.Add(30 * time.Second)
	staleBatch, _ := hub.LatestBatch("o1")
	if staleBatch.Node.Availability != MetricsStale {
		t.Fatalf("expected node stale availability, got %s", staleBatch.Node.Availability)
	}

	// Attempt isolation 1: restart with the EXACT SAME ContainerID ("same-cid") at Attempt 2.
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-1", ContainerName: "busy", ContainerID: "same-cid", Attempt: 2, SandboxID: "sb-1"})
	now = now.Add(1 * time.Second)
	src.containerObs["o1/uid-1/busy"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(50_000_000), WorkingSetBytes: u64Ptr(32 << 20), ObservedAt: now}
	_ = hub.SampleOnce(context.Background())
	b2, _ := hub.LatestBatch("o1")
	for _, c := range b2.Containers {
		if c.ContainerName == "busy" {
			if c.Attempt != 2 || c.CPUCores != nil {
				t.Fatalf("attempt 2 must never derive CPU rate from attempt 1, got %+v", c)
			}
		}
	}

	// Attempt isolation 2: node restart (new BootID) invalidates prior baselines completely.
	hub.SetBootID("boot-2")
	now = now.Add(2 * time.Second)
	src.nodeObs.ObservedAt = now
	src.containerObs["o1/uid-1/busy"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(100_000_000), WorkingSetBytes: u64Ptr(32 << 20), ObservedAt: now}
	_ = hub.SampleOnce(context.Background())
	bBoot2, _ := hub.LatestBatch("o1")
	if bBoot2.BootID != "boot-2" || bBoot2.Node.CPUCores != nil {
		t.Fatalf("node reboot must reset CPU rate baseline, got %+v", bBoot2.Node)
	}

	// Attempt isolation 3: delete and recreate Pod with SAME name "web" under new UID "uid-2".
	hub.RemovePod("o1", "uid-1")
	hub.RegisterTarget(PodContainerTarget{Owner: "o1", Namespace: "ns", PodName: "web", PodUID: "uid-2", ContainerName: "busy", ContainerID: "same-cid", Attempt: 1, SandboxID: "sb-2"})
	now = now.Add(2 * time.Second)
	src.containerObs["o1/uid-2/busy"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(20_000_000), WorkingSetBytes: u64Ptr(24 << 20), ObservedAt: now}
	_ = hub.SampleOnce(context.Background())
	bUID2, _ := hub.LatestBatch("o1")
	if len(bUID2.Containers) != 1 || bUID2.Containers[0].PodUID != "uid-2" || bUID2.Containers[0].CPUCores != nil {
		t.Fatalf("recreated Pod uid-2 must not inherit uid-1 samples, got %+v", bUID2.Containers)
	}
}

func TestPodMetricsPrometheusResourceScrapeAndTopAdapter(t *testing.T) {
	src := newFakeMetricsSource()
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := t0

	hub, err := NewPodMetricsHub("node-prom", "boot-p1", src)
	if err != nil {
		t.Fatalf("NewPodMetricsHub: %v", err)
	}
	hub.now = func() time.Time { return now }

	hub.RegisterTarget(PodContainerTarget{Owner: "paprika", Namespace: "prod", PodName: "api-0", PodUID: "uid-api", ContainerName: "api", ContainerID: "c-api", Attempt: 1, SandboxID: "sb-api"})
	hub.RegisterTarget(PodContainerTarget{Owner: "paprika", Namespace: "prod", PodName: "api-0", PodUID: "uid-api", ContainerName: "unavail", ContainerID: "c-u", Attempt: 1, SandboxID: "sb-api"})

	src.nodeObs = RawNodeObservation{CPUNanoseconds: u64Ptr(4_000_000_000), WorkingSetBytes: u64Ptr(1024 << 20), ObservedAt: t0}
	src.containerObs["paprika/uid-api/api"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(1_000_000_000), WorkingSetBytes: u64Ptr(128 << 20), SandboxOverheadBytes: u64Ptr(8 << 20), ObservedAt: t0}
	src.containerObs["paprika/uid-api/unavail"] = RawCgroupObservation{Unavailable: true, ObservedAt: t0}
	_ = hub.SampleOnce(context.Background())

	now = t0.Add(time.Second)
	src.nodeObs = RawNodeObservation{CPUNanoseconds: u64Ptr(4_500_000_000), WorkingSetBytes: u64Ptr(1024 << 20), ObservedAt: now}
	src.containerObs["paprika/uid-api/api"] = RawCgroupObservation{CPUNanoseconds: u64Ptr(1_250_000_000), WorkingSetBytes: u64Ptr(128 << 20), SandboxOverheadBytes: u64Ptr(8 << 20), ObservedAt: now}
	_ = hub.SampleOnce(context.Background())

	srv := httptest.NewServer(newPodMetricsHTTPHandler(hub))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics/resource?owner=paprika")
	if err != nil {
		t.Fatalf("scrape /metrics/resource: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	text := string(raw)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, text)
	}
	for _, want := range []string{
		"node_cpu_usage_seconds_total 4.500000000",
		"node_memory_working_set_bytes 1073741824",
		`container_cpu_usage_seconds_total{container="api",namespace="prod",pod="api-0",uid="uid-api",attempt="1"} 1.250000000`,
		`container_memory_working_set_bytes{container="api",namespace="prod",pod="api-0",uid="uid-api",attempt="1"} 134217728`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Prometheus scrape missing %q:\n%s", want, text)
		}
	}
	// Unavailable container MUST NOT be emitted as fake 0.
	if strings.Contains(text, `container="unavail"`) {
		t.Fatalf("unavailable container must be omitted from Prometheus scrape:\n%s", text)
	}

	batch, _ := hub.LatestBatch("paprika")
	if batch.Node.TotalSandboxOverheadBytes != 8<<20 {
		t.Fatalf("expected 8 MiB sandbox overhead, got %d", batch.Node.TotalSandboxOverheadBytes)
	}
	rows := FormatTopPodContainers(batch)
	var apiRow *TopPodContainerRow
	for i := range rows {
		if rows[i].ContainerName == "api" {
			apiRow = &rows[i]
		}
	}
	if apiRow == nil || apiRow.CPUMillicores == nil || *apiRow.CPUMillicores != 250 || apiRow.MemoryMiB == nil || *apiRow.MemoryMiB != 128 {
		t.Fatalf("unexpected kubectl top adapter row: %+v", apiRow)
	}
}
