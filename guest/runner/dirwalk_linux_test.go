package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestZeroAllocDirWalkMatchesExpectedSizesAndHardlinks(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "aa", "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(root, "aa", "deadbeef-a")
	f2 := filepath.Join(sub, "payload.bin")
	link := filepath.Join(sub, "hardlink.bin")
	sym := filepath.Join(root, "sym")
	data := make([]byte, 8192)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(f1, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, data[:4096], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(f2, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f1, sym); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(f1, old, old); err != nil {
		t.Fatal(err)
	}

	gotTree := treeDiskBytesWorkers(root, 4)
	if gotTree <= 0 {
		t.Fatalf("treeDiskBytesWorkers = %d, want > 0", gotTree)
	}
	// Hard link must be counted only once: removing the link keeps disk usage equal.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	afterUnlink := treeDiskBytesWorkers(root, 4)
	if gotTree != afterUnlink {
		t.Fatalf("hardlink double-counted: before=%d after=%d", gotTree, afterUnlink)
	}

	// Verify walkDirUsageCold counts files, logical bytes, disk bytes, and cold bytes.
	diskBytes, logicalBytes, files, lastWritten, cold := walkDirUsageCold(root, time.Now().Add(-time.Hour), nil)
	if files != 2 {
		t.Fatalf("walkDirUsageCold files = %d, want 2", files)
	}
	if logicalBytes != 8192+4096 {
		t.Fatalf("walkDirUsageCold logicalBytes = %d, want %d", logicalBytes, 8192+4096)
	}
	if int64(diskBytes) != afterUnlink {
		t.Fatalf("walkDirUsageCold diskBytes = %d, want %d", diskBytes, afterUnlink)
	}
	if lastWritten == 0 {
		t.Fatalf("walkDirUsageCold lastWritten = 0, want > 0")
	}
	if cold == 0 || cold >= diskBytes {
		t.Fatalf("walkDirUsageCold cold = %d (disk=%d), want only old -a entry counted", cold, diskBytes)
	}
	// When viewed reports deadbeef-a as copied up, cold must drop to 0.
	_, _, _, _, coldViewed := walkDirUsageCold(root, time.Now().Add(-time.Hour), func(shard, name string) bool {
		return shard == "aa" && name == "deadbeef-a"
	})
	if coldViewed != 0 {
		t.Fatalf("walkDirUsageCold with viewed entry = %d, want 0", coldViewed)
	}
}

func TestIsClientCanceledDistinguishesClientVsServerCancel(t *testing.T) {
	liveCtx := context.Background()
	if isClientCanceled(liveCtx, context.Canceled) {
		t.Fatal("server-side context.Canceled with live request context must not be classified as client canceled")
	}
	if isClientCanceled(liveCtx, status.Error(grpccodes.DeadlineExceeded, "containerd timeout")) {
		t.Fatal("server-side gRPC DeadlineExceeded with live request context must not be classified as client canceled")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if !isClientCanceled(canceledCtx, context.Canceled) {
		t.Fatal("canceled request context + context.Canceled should be classified as client canceled")
	}
	if !isClientCanceled(canceledCtx, status.Error(grpccodes.Canceled, "rpc error: code = Canceled")) {
		t.Fatal("canceled request context + gRPC Canceled should be classified as client canceled")
	}
}

func TestIdleCacheUnitStatCacheHitsAndInvalidates(t *testing.T) {
	useCacheRoot(t)
	unitDir := filepath.Join(cacheRoot, "scopes", "default", "npm")
	metaDir := filepath.Join(cacheRoot, ".meta", "default")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "blob.tgz"), make([]byte, 16384), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := touchUsed("default", "npm"); err != nil {
		t.Fatal(err)
	}
	usedPath := filepath.Join(metaDir, "npm.used")
	eng := &dockerEngine{}
	eng.invalidateCacheInspect()

	// Populate via direct inspectCaches(true), then verify lookupIdleCacheUnitStat hits.
	snap1 := eng.inspectCaches(true)
	if len(snap1.Units) != 1 || snap1.Units[0].Files != 1 || snap1.Units[0].Bytes == 0 {
		t.Fatalf("unexpected snap1: %+v", snap1.Units)
	}
	b, _, files, _, ok := lookupIdleCacheUnitStat(unitDir, usedPath, time.Now())
	if !ok || files != 1 || b != snap1.Units[0].Bytes {
		t.Fatalf("expected idle cache unit hit, got ok=%v files=%d bytes=%d", ok, files, b)
	}

	// touchUsed invalidates that specific unit immediately.
	if err := touchUsed("default", "npm"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, ok := lookupIdleCacheUnitStat(unitDir, usedPath, time.Now()); ok {
		t.Fatal("expected idle cache unit miss after touchUsed")
	}

	// Re-populate via inspectCachesShared and verify invalidateCacheInspect clears it.
	eng.inspectCachesShared(true, true)
	if _, _, _, _, ok := lookupIdleCacheUnitStat(unitDir, usedPath, time.Now()); !ok {
		t.Fatal("expected idle cache unit populated by inspectCachesShared")
	}
	eng.invalidateCacheInspect()
	if _, _, _, _, ok := lookupIdleCacheUnitStat(unitDir, usedPath, time.Now()); ok {
		t.Fatal("expected idle cache unit miss after invalidateCacheInspect")
	}
}

func TestDeepDirWalkAndRemoveAllParallelOverflow(t *testing.T) {
	root := t.TempDir()
	// Build a 60-level nested directory tree exceeding maxDirWalkFDDepth (48)
	// plus a flat directory with 1,200 regular files and 0000/0555 subdirs.
	deep := root
	for i := 0; i < maxDirWalkFDDepth+12; i++ {
		deep = filepath.Join(deep, fmt.Sprintf("d%02d", i))
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 4096)
	if err := os.WriteFile(filepath.Join(deep, "leaf.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	flat := filepath.Join(root, "flat")
	if err := os.MkdirAll(flat, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1200; i++ {
		if err := os.WriteFile(filepath.Join(flat, fmt.Sprintf("f-%04d", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	gotBytes1 := treeDiskBytesWorkers(root, 1)
	gotBytes4 := treeDiskBytesWorkers(root, 4)
	if gotBytes1 <= 0 || gotBytes1 != gotBytes4 {
		t.Fatalf("treeDiskBytesWorkers mismatch on deep+flat tree: w1=%d w4=%d", gotBytes1, gotBytes4)
	}
	diskB, _, files, _, _ := walkDirUsageCold(root, time.Time{}, nil)
	if files != 1201 || diskB == 0 {
		t.Fatalf("walkDirUsageCold on deep+flat tree: files=%d diskB=%d, want 1201 and >0", files, diskB)
	}

	// Add an unreadable (0000) directory with a nested file and a 0555 read-only dir.
	locked := filepath.Join(root, "locked", "inner")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "secret"), []byte("1"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(locked), 0o555); err != nil {
		t.Fatal(err)
	}

	if err := removeAllParallel(root); err != nil {
		t.Fatalf("removeAllParallel(deep+flat+locked): %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root still exists after removeAllParallel: %v", err)
	}

	// Single regular file, symlink, and non-existent path edge cases.
	tmp := t.TempDir()
	single := filepath.Join(tmp, "one.txt")
	if err := os.WriteFile(single, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeAllParallel(single); err != nil {
		t.Fatalf("removeAllParallel(single file): %v", err)
	}
	if _, err := os.Lstat(single); !os.IsNotExist(err) {
		t.Fatalf("single file still exists: %v", err)
	}
	if err := removeAllParallel(filepath.Join(tmp, "does-not-exist")); err != nil {
		t.Fatalf("removeAllParallel(non-existent): %v", err)
	}
}
