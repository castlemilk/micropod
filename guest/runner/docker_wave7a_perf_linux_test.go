//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave7AActiveVolumeMtimeDriftUsesStaleWhileRevalidate(t *testing.T) {
	f := newDFFixture(t)
	useVolumeStore(t)
	if err := ensureVolume("active-swr-vol", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volumePath("active-swr-vol"), "a.bin"), make([]byte, 32<<10), 0644); err != nil {
		t.Fatal(err)
	}
	cid := strings.Repeat("c", 64)
	f.engine.containers[cid] = &dockerContainer{dockerRecord: dockerRecord{
		ID: cid, Name: "active-writer", ImageID: f.base, Phase: "running",
		Config: dockerConfig{Image: "base:1", HostConfig: dockerHost{Binds: []string{"active-swr-vol:/workspace"}}},
	}}

	oldWalk := volUsageWalkFn
	t.Cleanup(func() { volUsageWalkFn = oldWalk })
	var walks atomic.Int32
	walkDone := make(chan struct{}, 8)
	volUsageWalkFn = func(dir string, workers int) int64 {
		walks.Add(1)
		sz := treeDiskBytesWorkers(dir, workers)
		select {
		case walkDone <- struct{}{}:
		default:
		}
		return sz
	}

	// 1. Cold walk populates active volume cache.
	vols1 := f.engine.volumeDiskUsage("")
	<-walkDone
	if len(vols1) != 1 || walks.Load() != 1 {
		t.Fatalf("cold pass: len=%d walks=%d, want 1 and 1", len(vols1), walks.Load())
	}

	// 2. Simulate running container writing a new file in the volume root
	//    (mutates root dir mtime without bumping modGen). Next poll must return
	//    stale size immediately and refresh asynchronously in the background.
	if err := os.WriteFile(filepath.Join(volumePath("active-swr-vol"), "b.bin"), make([]byte, 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(volumePath("active-swr-vol"), future, future); err != nil {
		t.Fatal(err)
	}

	vols2 := f.engine.volumeDiskUsage("")
	if len(vols2) != 1 || vols2[0].UsageData.Size != vols1[0].UsageData.Size {
		t.Fatalf("stale-while-revalidate pass returned %d, want cached %d", vols2[0].UsageData.Size, vols1[0].UsageData.Size)
	}
	select {
	case <-walkDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async volume refresh after mtime drift")
	}

	// 3. Explicit noteVolumeWritten still invalidates synchronously.
	if err := os.WriteFile(filepath.Join(volumePath("active-swr-vol"), "c.bin"), make([]byte, 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	noteVolumeWritten("active-swr-vol")
	vols3 := f.engine.volumeDiskUsage("")
	if len(vols3) != 1 || vols3[0].UsageData.Size <= vols1[0].UsageData.Size {
		t.Fatalf("post-noteVolumeWritten size did not grow synchronously: %d -> %d", vols1[0].UsageData.Size, vols3[0].UsageData.Size)
	}
}

func TestWave7ARWLayerExtendedStaleWindow(t *testing.T) {
	f := newDFFixture(t)
	upper := t.TempDir()
	if err := os.WriteFile(filepath.Join(upper, "a.bin"), make([]byte, 32<<10), 0644); err != nil {
		t.Fatal(err)
	}
	cid := strings.Repeat("b", 64)
	layerKey := dockerRootFSKey(cid)
	snapClient := &dfMountSnapshots{uppers: map[string]string{layerKey: upper}}
	f.engine.node.snapshots = snapClient

	oldWalk := rwLayerWalkFn
	t.Cleanup(func() { rwLayerWalkFn = oldWalk })
	var walks atomic.Int32
	walkDone := make(chan struct{}, 8)
	rwLayerWalkFn = func(dir string, workers int) int64 {
		walks.Add(1)
		sz := treeDiskBytesWorkers(dir, workers)
		select {
		case walkDone <- struct{}{}:
		default:
		}
		return sz
	}

	layers := map[string]string{cid: layerKey}
	rows1 := []dockerContainerListRow{{ID: cid, ImageID: f.base}}
	f.engine.containerListSizes(context.Background(), rows1, layers)
	<-walkDone
	if walks.Load() != 1 {
		t.Fatalf("cold pass walks = %d, want 1", walks.Load())
	}

	// Age entry to 2 minutes (between old 60s limit and new 3m stale TTL):
	// must serve stale size immediately and refresh asynchronously.
	raw, ok := f.engine.rwLayerSizes.entries.Load(layerKey)
	if !ok {
		t.Fatal("missing rwLayerSizes entry")
	}
	entry := *raw.(*rwLayerSizeEntry)
	entry.measuredAt = time.Now().Add(-2 * time.Minute)
	f.engine.rwLayerSizes.entries.Store(layerKey, &entry)

	rows2 := []dockerContainerListRow{{ID: cid, ImageID: f.base}}
	f.engine.containerListSizes(context.Background(), rows2, layers)
	if rows2[0].SizeRw != rows1[0].SizeRw {
		t.Fatalf("extended stale pass returned %d, want cached %d", rows2[0].SizeRw, rows1[0].SizeRw)
	}
	select {
	case <-walkDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async rw-layer refresh at 2m age")
	}
}

func TestWave7AReclaimAsyncRetiredCompletesCommitAndRemovesDir(t *testing.T) {
	retired := filepath.Join(t.TempDir(), "retired-container")
	if err := os.MkdirAll(filepath.Join(retired, "shim"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retired, "output.log"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &dockerEngine{}
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("f", 64)}}
	commitCalled := false
	committed, err := s.reclaimDockerRootFSWithCommitAsyncRetired(context.Background(), c, retired, func(b bool) error {
		commitCalled = true
		return nil
	})
	if err != nil || committed || !commitCalled {
		t.Fatalf("reclaimDockerRootFSWithCommitAsyncRetired = (%v, %v), commitCalled=%v", committed, err, commitCalled)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(retired); os.IsNotExist(statErr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("retired directory %s was not removed asynchronously", retired)
}
