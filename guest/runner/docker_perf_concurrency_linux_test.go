package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
)

// Holding imageMu.RLock (e.g. an in-flight pull or push) must not block
// removeScopeImages for a job family with zero private image records, nor
// queue a writer that starves concurrent GET /images/{id}/json probes.
func TestRemoveScopeImagesEmptyScopeNeverAcquiresWriteLock(t *testing.T) {
	catalog := &imageListTestCatalog{t: t, rows: map[string]*images.Image{}}
	s := &dockerEngine{node: node{imageStore: catalog}}

	s.imageMu.RLock()
	defer s.imageMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	removed, err := s.removeScopeImages(ctx, socketImageKey("empty-family"), false)
	if err != nil {
		t.Fatalf("removeScopeImages(empty): %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %v, want empty", removed)
	}

	// Verify another reader can still acquire imageMu.RLock immediately.
	if !s.imageMu.TryRLock() {
		t.Fatal("imageMu.TryRLock failed after empty removeScopeImages")
	}
	s.imageMu.RUnlock()
}

// POST /volumes/create, DELETE /volumes/{id}, and POST /volumes/prune must
// release the global engine lock s.mu before calling syncVolumeNames (fsync)
// or walking/deleting volume data so concurrent engine requests never stall.
func TestVolumeOpsReleaseEngineLockBeforeSyncAndDiscard(t *testing.T) {
	oldStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldStore })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	var syncCalls, discardCalls atomic.Int32
	oldSync, oldDel := syncRecordDir, deleteVolumeData
	t.Cleanup(func() { syncRecordDir, deleteVolumeData = oldSync, oldDel })
	syncRecordDir = func(dir string) error {
		syncCalls.Add(1)
		if !s.mu.TryLock() {
			t.Errorf("s.mu was still held during syncRecordDir(%s)", dir)
			return nil
		}
		s.mu.Unlock()
		return nil
	}
	deleteVolumeData = func(p string) error {
		discardCalls.Add(1)
		if !s.mu.TryLock() {
			t.Errorf("s.mu was still held during deleteVolumeData(%s)", p)
			return nil
		}
		s.mu.Unlock()
		return removeAllParallel(p)
	}

	// 1. POST /volumes/create
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/volumes/create", strings.NewReader(`{"Name":"perf-v1"}`))
	if err := s.volumes(rec, req, "/create"); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create volume: err=%v code=%d body=%s", err, rec.Code, rec.Body)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("create syncCalls = %d, want 2", syncCalls.Load())
	}

	// 2. DELETE /volumes/perf-v1
	syncCalls.Store(0)
	rec = httptest.NewRecorder()
	if err := s.volumes(rec, httptest.NewRequest(http.MethodDelete, "/volumes/perf-v1", nil), "/perf-v1"); err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("delete volume: err=%v code=%d", err, rec.Code)
	}
	if syncCalls.Load() != 2 || discardCalls.Load() != 1 {
		t.Fatalf("delete syncCalls=%d discardCalls=%d, want 2 and 1", syncCalls.Load(), discardCalls.Load())
	}

	// 3. POST /volumes/prune with two volumes batches syncVolumeNames once outside s.mu.
	for _, name := range []string{"prune-a", "prune-b"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/volumes/create", strings.NewReader(`{"Name":"`+name+`"}`))
		if err := s.volumes(rec, req, "/create"); err != nil || rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %v %d", name, err, rec.Code)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "blob"), make([]byte, 8192), 0644); err != nil {
			t.Fatal(err)
		}
	}
	syncCalls.Store(0)
	discardCalls.Store(0)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, `/volumes/prune?filters={"all":{"true":true}}`, nil)
	if err := s.volumes(rec, req, "/prune"); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("prune volumes: err=%v code=%d body=%s", err, rec.Code, rec.Body)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("prune syncCalls = %d, want 2 (one batched syncVolumeNames for both volumes)", syncCalls.Load())
	}
	if discardCalls.Load() != 2 {
		t.Fatalf("prune discardCalls = %d, want 2", discardCalls.Load())
	}
}

func TestRemoveAllParallelReadOnlyDirsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("intact"), 0644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "tree")
	for i := 0; i < 16; i++ {
		sub := filepath.Join(target, "pkg", string(rune('a'+i)), "nested")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 8; j++ {
			f := filepath.Join(sub, "file-"+string(rune('0'+j)))
			if err := os.WriteFile(f, []byte("hello"), 0444); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Symlink to outside directory must NOT be followed.
	if err := os.Symlink(outside, filepath.Join(target, "link-out")); err != nil {
		t.Fatal(err)
	}
	// Make a Go-module-cache style 0555 directory containing a 0444 file.
	roDir := filepath.Join(target, "pkg", "a", "nested")
	if err := os.Chmod(roDir, 0555); err != nil {
		t.Fatal(err)
	}

	if err := removeAllParallel(target); err != nil {
		t.Fatalf("removeAllParallel: %v", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("target still exists after removeAllParallel: %v", err)
	}
	b, err := os.ReadFile(sentinel)
	if err != nil || string(b) != "intact" {
		t.Fatalf("symlink target was modified or deleted: %q (%v)", b, err)
	}
}

func TestTreeDiskBytesHardLinksAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside.bin")
	if err := os.WriteFile(outside, make([]byte, 128<<10), 0644); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "vol")
	for _, sub := range []string{"a/b", "c/d/e"} {
		if err := os.MkdirAll(filepath.Join(tree, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	f1 := filepath.Join(tree, "a/b/one.bin")
	if err := os.WriteFile(f1, make([]byte, 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	// Hard link to f1 must be counted only once.
	if err := os.Link(f1, filepath.Join(tree, "c/d/e/one-hardlink.bin")); err != nil {
		t.Fatal(err)
	}
	// Symlink to large outside file must be ignored.
	if err := os.Symlink(outside, filepath.Join(tree, "c/symlink.bin")); err != nil {
		t.Fatal(err)
	}
	gotParallel := treeDiskBytesWorkers(tree, 8)
	gotSingle := treeDiskBytesWorkers(tree, 1)
	if gotParallel != gotSingle || gotParallel <= 0 {
		t.Fatalf("treeDiskBytesWorkers(8)=%d vs (1)=%d", gotParallel, gotSingle)
	}
	// Should NOT include the 128 KiB outside file (or double-count the 64 KiB hardlink).
	if gotParallel >= 128<<10 {
		t.Fatalf("treeDiskBytes=%d looks like it double-counted hardlink or followed symlink", gotParallel)
	}
}
