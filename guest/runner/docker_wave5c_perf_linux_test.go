package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave5CReadRoutesScaleUnderConcurrentRLock(t *testing.T) {
	origVolStore := volumeStore
	tmpVol := t.TempDir()
	volumeStore = tmpVol
	t.Cleanup(func() { volumeStore = origVolStore })
	for _, sub := range []string{"volumes", "volume-meta"} {
		if err := os.MkdirAll(filepath.Join(tmpVol, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(tmpVol, "volumes", "wave5c-vol"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpVol, "volume-meta", "wave5c-vol.json"), []byte(`{"created":"2026-12-24T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	netID := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	s := &dockerEngine{
		containers: map[string]*dockerContainer{
			"1111111111111111111111111111111111111111111111111111111111111111": {
				dockerRecord: dockerRecord{
					ID:      "1111111111111111111111111111111111111111111111111111111111111111",
					Name:    "wave5c-ctr",
					Phase:   "running",
					Created: time.Now().UTC(),
					Config:  dockerConfig{Image: "busybox:1.36.1"},
				},
			},
		},
		namedNetworks: map[string]*workerNetwork{
			netID: {
				ID:      netID,
				Name:    "wave5c-net",
				Driver:  "bridge",
				Subnet:  netip.MustParsePrefix("10.91.0.0/24"),
				Created: time.Now().UTC(),
			},
		},
	}

	// Hold s.mu.RLock() throughout every read route call: any handler that
	// still takes exclusive s.mu.Lock() would deadlock and fail the timeout.
	s.mu.RLock()
	defer s.mu.RUnlock()

	cases := []struct {
		name     string
		call     func(w http.ResponseWriter, r *http.Request) error
		method   string
		target   string
		wantCode int
	}{
		{
			name:     "containers summary",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.containersSummary(w, r) },
			method:   http.MethodGet,
			target:   "/micropod/containers/summary",
			wantCode: http.StatusOK,
		},
		{
			name:     "volumes list",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.volumes(w, r, "") },
			method:   http.MethodGet,
			target:   "/volumes",
			wantCode: http.StatusOK,
		},
		{
			name:     "volume inspect hit",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.volumes(w, r, "/wave5c-vol") },
			method:   http.MethodGet,
			target:   "/volumes/wave5c-vol",
			wantCode: http.StatusOK,
		},
		{
			name:     "volume inspect miss",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.volumes(w, r, "/missing-vol") },
			method:   http.MethodGet,
			target:   "/volumes/missing-vol",
			wantCode: http.StatusNotFound,
		},
		{
			name:     "networks list",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.networks(w, r, "") },
			method:   http.MethodGet,
			target:   "/networks",
			wantCode: http.StatusOK,
		},
		{
			name:     "network inspect builtin",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.networks(w, r, "/bridge") },
			method:   http.MethodGet,
			target:   "/networks/bridge",
			wantCode: http.StatusOK,
		},
		{
			name:     "network inspect custom",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.networks(w, r, "/wave5c-net") },
			method:   http.MethodGet,
			target:   "/networks/wave5c-net",
			wantCode: http.StatusOK,
		},
		{
			name:     "network inspect miss",
			call:     func(w http.ResponseWriter, r *http.Request) error { return s.networks(w, r, "/missing-net") },
			method:   http.MethodGet,
			target:   "/networks/missing-net",
			wantCode: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.target, nil)
			go func() {
				done <- tc.call(rec, req)
			}()
			select {
			case err := <-done:
				if tc.wantCode == http.StatusOK {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if rec.Code != http.StatusOK {
						t.Fatalf("status = %d, want 200", rec.Code)
					}
				} else {
					var ae apiError
					if err == nil {
						t.Fatalf("expected error status %d, got nil (code %d)", tc.wantCode, rec.Code)
					}
					if !asAPIError(err, &ae) || ae.code != tc.wantCode {
						t.Fatalf("err = %v, want apiError status %d", err, tc.wantCode)
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s deadlocked against concurrent s.mu.RLock()", tc.name)
			}
		})
	}
}

func asAPIError(err error, dst *apiError) bool {
	if ae, ok := err.(apiError); ok {
		*dst = ae
		return true
	}
	return false
}

func TestWave5CSystemDFSingleFlightCoalescesConcurrentPolls(t *testing.T) {
	useVolumeStore(t)
	if err := ensureVolume("sf-vol", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volumePath("sf-vol"), "data.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	oldWalk := volUsageWalkFn
	t.Cleanup(func() { volUsageWalkFn = oldWalk })
	var walks atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	volUsageWalkFn = func(dir string, workers int) int64 {
		if walks.Add(1) == 1 {
			close(started)
			<-release
		}
		return treeDiskBytesWorkers(dir, workers)
	}

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	const callers = 6
	var wg sync.WaitGroup
	errs := make([]error, callers)
	bodies := make([][]byte, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/system/df?type=volume", nil).WithContext(context.Background())
			errs[idx] = s.systemDiskUsage(rec, req)
			bodies[idx] = rec.Body.Bytes()
		}(i)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("volume walk never started")
	}
	// Let the remaining 5 goroutines join the in-flight dfSingleFlight call.
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := walks.Load(); got != 1 {
		t.Fatalf("concurrent GET /system/df?type=volume triggered %d walks, want 1", got)
	}
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		var rep dockerDiskUsage
		if err := json.Unmarshal(bodies[i], &rep); err != nil {
			t.Fatalf("caller %d invalid JSON: %v", i, err)
		}
		if len(rep.Volumes) != 1 || rep.Volumes[0].Name != "sf-vol" {
			t.Fatalf("caller %d unexpected volumes: %+v", i, rep.Volumes)
		}
	}
}
