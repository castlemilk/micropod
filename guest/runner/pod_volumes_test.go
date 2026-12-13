package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

type flakyUnmounter struct {
	mu       sync.Mutex
	failOnce map[string]bool
	calls    int
}

func (u *flakyUnmounter) Unmount(_ context.Context, path string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	if u.failOnce[path] {
		delete(u.failOnce, path)
		return errors.New("lost unmount reply from guest mount helper")
	}
	return nil
}

func TestPodEmptyDirDiskMemorySizeLimitDistinctRORWRestartAndDelete(t *testing.T) {
	if got := strings.Join(SupportedPodVolumeTypes(), ","); got != "emptyDir,projected" {
		t.Fatalf("unexpected supported volume types: %s", got)
	}
	if err := ValidateVolumeType("csi"); !errors.Is(err, ErrUnsupportedVolumeType) {
		t.Fatalf("expected ErrUnsupportedVolumeType for csi, got %v", err)
	}

	baseDir := t.TempDir()
	mgr, err := NewPodVolumeManager(baseDir, DefaultPodVolumeUIDGIDPolicy(), nil)
	if err != nil {
		t.Fatalf("NewPodVolumeManager: %v", err)
	}

	// Qualify Disk and Memory media separately with size limits.
	diskPath, err := mgr.CreateEmptyDir(EmptyDirSpec{
		Owner: "owner-a", PodUID: "uid-1", PodName: "app", VolumeName: "scratch-disk",
		Medium: EmptyDirMediumDisk, SizeLimitBytes: 128, UID: 1000, GID: 1000, DirMode: 0o750,
	})
	if err != nil {
		t.Fatalf("CreateEmptyDir Disk: %v", err)
	}
	memPath, err := mgr.CreateEmptyDir(EmptyDirSpec{
		Owner: "owner-a", PodUID: "uid-1", PodName: "app", VolumeName: "scratch-mem",
		Medium: EmptyDirMediumMemory, SizeLimitBytes: 256, UID: 1000, GID: 1000, DirMode: 0o750,
	})
	if err != nil {
		t.Fatalf("CreateEmptyDir Memory: %v", err)
	}

	// Init container writes to Disk and Memory emptyDir volumes.
	initDisk, err := mgr.BindForContainer("owner-a", "uid-1", "init-seed", "scratch-disk", false, "")
	if err != nil {
		t.Fatalf("BindForContainer init-seed: %v", err)
	}
	initMem, err := mgr.BindForContainer("owner-a", "uid-1", "init-seed", "scratch-mem", false, "")
	if err != nil {
		t.Fatalf("BindForContainer init-mem: %v", err)
	}
	if err := mgr.WriteEmptyDirFile(initDisk, "seed.txt", []byte("from-init-container"), 0o640); err != nil {
		t.Fatalf("init write disk: %v", err)
	}
	if err := mgr.WriteEmptyDirFile(initMem, "shm.bin", []byte("memory-backed-data"), 0o600); err != nil {
		t.Fatalf("init write mem: %v", err)
	}

	// Exceeding SizeLimitBytes is refused.
	if err := mgr.WriteEmptyDirFile(initDisk, "oversize.bin", make([]byte, 200), 0o640); !errors.Is(err, ErrVolumeSizeLimitExceeded) {
		t.Fatalf("expected ErrVolumeSizeLimitExceeded, got %v", err)
	}

	// Two application containers mount the same emptyDir with distinct RO and RW settings.
	appRO, err := mgr.BindForContainer("owner-a", "uid-1", "reader", "scratch-disk", true, "")
	if err != nil {
		t.Fatalf("bind reader RO: %v", err)
	}
	appRW, err := mgr.BindForContainer("owner-a", "uid-1", "writer", "scratch-disk", false, "")
	if err != nil {
		t.Fatalf("bind writer RW: %v", err)
	}
	if !appRO.ReadOnly || appRW.ReadOnly {
		t.Fatalf("RO/RW settings mismatch: ro=%+v rw=%+v", appRO, appRW)
	}
	// RO container cannot write, but can read init data.
	if err := mgr.WriteEmptyDirFile(appRO, "illegal.txt", []byte("nope"), 0o640); !errors.Is(err, ErrReadOnlyVolume) {
		t.Fatalf("expected ErrReadOnlyVolume on RO mount, got %v", err)
	}
	gotSeed, err := os.ReadFile(filepath.Join(appRO.HostPath, "seed.txt"))
	if err != nil || string(gotSeed) != "from-init-container" {
		t.Fatalf("RO app container could not read init data: %q err=%v", string(gotSeed), err)
	}
	// RW container writes additional data, surviving an application-container restart (re-bind!).
	if err := mgr.WriteEmptyDirFile(appRW, "state.txt", []byte("persisted-across-restart"), 0o640); err != nil {
		t.Fatalf("RW app write: %v", err)
	}
	afterRestartBind, err := mgr.BindForContainer("owner-a", "uid-1", "writer", "scratch-disk", false, "")
	if err != nil {
		t.Fatalf("rebind after restart: %v", err)
	}
	gotAfterRestart, err := os.ReadFile(filepath.Join(afterRestartBind.HostPath, "state.txt"))
	if err != nil || string(gotAfterRestart) != "persisted-across-restart" {
		t.Fatalf("emptyDir data lost across container restart: %q err=%v", string(gotAfterRestart), err)
	}

	// Ephemeral usage reports Disk and Memory separately for node capacity accounting.
	usage := mgr.EphemeralUsage("owner-a")
	if usage.DiskBytes <= 0 || usage.MemoryBytes <= 0 || usage.TotalBytes != usage.DiskBytes+usage.MemoryBytes {
		t.Fatalf("unexpected ephemeral usage report: %+v", usage)
	}

	// Confirmed Pod deletion removes both Disk and Memory emptyDir paths cleanly.
	cleanup := mgr.DeletePodVolumes(context.Background(), "owner-a", "uid-1")
	if !cleanup.VerifiedClean || len(cleanup.RemovedVolumes) != 2 {
		t.Fatalf("expected verified clean removal of 2 emptyDir volumes, got %+v", cleanup)
	}
	if _, err := os.Stat(diskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disk emptyDir path still exists after Pod delete")
	}
	if _, err := os.Stat(memPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory emptyDir path still exists after Pod delete")
	}
}

func TestPodProjectedAtomicUpdateInterruptedRollbackOpenFDSubPathAndSecretRedaction(t *testing.T) {
	baseDir := t.TempDir()
	mgr, err := NewPodVolumeManager(baseDir, DefaultPodVolumeUIDGIDPolicy(), nil)
	if err != nil {
		t.Fatalf("NewPodVolumeManager: %v", err)
	}

	volDir, err := mgr.CreateProjectedVolume(ProjectedVolumeSpec{
		Owner: "owner-a", PodUID: "uid-proj", PodName: "api", VolumeName: "creds",
		SourceKind: "Secret", UID: 1000, GID: 1000, DefaultMode: 0o400,
	})
	if err != nil {
		t.Fatalf("CreateProjectedVolume: %v", err)
	}

	secretV1 := "TOP-SECRET-TOKEN-V1-DO-NOT-LOG"
	secretV2 := "TOP-SECRET-TOKEN-V2-DO-NOT-LOG"

	rec1, err := mgr.PublishProjectedVersion("owner-a", "uid-proj", "creds", []ProjectedFileItem{
		{Path: "token", Content: []byte(secretV1), Mode: 0o400},
		{Path: "config.yaml", Content: []byte("version: 1\n"), Mode: 0o440},
	}, nil)
	if err != nil {
		t.Fatalf("PublishProjectedVersion v1: %v", err)
	}
	if rec1.Version != 1 {
		t.Fatalf("expected version 1, got %d", rec1.Version)
	}

	// Verify file modes are respected strictly (0400 on Secret token, 0440 on config.yaml).
	tokInfo, err := os.Stat(filepath.Join(volDir, "token"))
	if err != nil || tokInfo.Mode().Perm() != 0o400 {
		t.Fatalf("expected token mode 0400, got %o err=%v", tokInfo.Mode().Perm(), err)
	}

	// Open an FD to v1 AND create a subPath binding before updating to v2.
	openFD, err := os.Open(filepath.Join(volDir, "token"))
	if err != nil {
		t.Fatalf("open v1 FD: %v", err)
	}
	defer openFD.Close()

	wholeBind, err := mgr.BindForContainer("owner-a", "uid-proj", "app", "creds", true, "")
	if err != nil || !wholeBind.UpdatesPropagate {
		t.Fatalf("whole projected volume should propagate updates: %+v err=%v", wholeBind, err)
	}
	subPathBind, err := mgr.BindForContainer("owner-a", "uid-proj", "app", "creds", true, "token")
	if err != nil || subPathBind.UpdatesPropagate {
		t.Fatalf("subPath bind must report UpdatesPropagate=false: %+v err=%v", subPathBind, err)
	}

	// 1. Interrupted update retains the last good projection (v1) completely intact!
	if _, err := mgr.PublishProjectedVersion("owner-a", "uid-proj", "creds", []ProjectedFileItem{
		{Path: "token", Content: []byte("PARTIAL-BROKEN"), Mode: 0o400},
	}, func() error {
		return errors.New("simulated crash before atomic ..data swap")
	}); err == nil {
		t.Fatalf("expected simulated interruption error")
	}
	stillV1, err := os.ReadFile(filepath.Join(volDir, "token"))
	if err != nil || string(stillV1) != secretV1 {
		t.Fatalf("interrupted update corrupted v1 projection: got %q err=%v", string(stillV1), err)
	}

	// 2. Concurrent readers during atomic v2 update always see a coherent version (either full v1 or full v2).
	var wg sync.WaitGroup
	readErrCh := make(chan error, 1)
	stopReaders := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					raw, err := os.ReadFile(filepath.Join(volDir, "token"))
					if err != nil {
						// Darwin APFS namei can transiently return EINVAL when reading through
						// a symlink vnode replaced concurrently by rename(2); Linux VFS must never error.
						if runtime.GOOS == "darwin" && errors.Is(err, syscall.EINVAL) {
							continue
						}
						select {
						case readErrCh <- err:
						default:
						}
						return
					}
					if string(raw) != secretV1 && string(raw) != secretV2 {
						select {
						case readErrCh <- errors.New("torn projection read: " + string(raw)):
						default:
						}
						return
					}
				}
			}
		}()
	}

	rec2, err := mgr.PublishProjectedVersion("owner-a", "uid-proj", "creds", []ProjectedFileItem{
		{Path: "token", Content: []byte(secretV2), Mode: 0o400},
		{Path: "config.yaml", Content: []byte("version: 2\n"), Mode: 0o440},
	}, nil)
	close(stopReaders)
	wg.Wait()
	if err != nil {
		t.Fatalf("PublishProjectedVersion v2: %v", err)
	}
	select {
	case rErr := <-readErrCh:
		t.Fatalf("concurrent reader observed error/torn read: %v", rErr)
	default:
	}

	// New opens see v2 atomically; already-open FD continues reading its original v1 inode.
	nowV2, _ := os.ReadFile(filepath.Join(volDir, "token"))
	if string(nowV2) != secretV2 {
		t.Fatalf("expected v2 after atomic swap, got %q", string(nowV2))
	}
	openFDData, _ := io.ReadAll(openFD)
	if string(openFDData) != secretV1 {
		t.Fatalf("open FD should retain original v1 inode until reopened, got %q", string(openFDData))
	}

	// Secret payload values MUST NEVER appear in receipts or persisted workload metadata!
	receiptJSON, _ := json.Marshal(rec2)
	metaRaw, _ := os.ReadFile(filepath.Join(baseDir, "pod-volumes-meta.json"))
	for _, secret := range []string{secretV1, secretV2} {
		if strings.Contains(string(receiptJSON), secret) {
			t.Fatalf("secret payload leaked into publish receipt JSON")
		}
		if strings.Contains(string(metaRaw), secret) {
			t.Fatalf("secret payload leaked into persisted pod-volumes-meta.json")
		}
	}
}

func TestPodVolumePolicyCrossOwnerIsolationAndLostUnmountRetryAfterRestart(t *testing.T) {
	baseDir := t.TempDir()
	strictPolicy := PodVolumeUIDGIDPolicy{AllowRoot: false, MinUID: 1000, MaxUID: 60000, MinGID: 1000, MaxGID: 60000}
	unmounter := &flakyUnmounter{failOnce: make(map[string]bool)}

	mgr, err := NewPodVolumeManager(baseDir, strictPolicy, unmounter)
	if err != nil {
		t.Fatalf("NewPodVolumeManager: %v", err)
	}

	// UID/GID policy refuses disallowed root UID 0.
	if _, err := mgr.CreateEmptyDir(EmptyDirSpec{
		Owner: "owner-a", PodUID: "uid-root", PodName: "web", VolumeName: "work", UID: 0, GID: 0,
	}); !errors.Is(err, ErrUIDGIDPolicyViolation) {
		t.Fatalf("expected ErrUIDGIDPolicyViolation for UID 0, got %v", err)
	}

	// Two owners with IDENTICALLY named Pods ("web") and volumes ("work") stay strictly isolated.
	pathA, err := mgr.CreateEmptyDir(EmptyDirSpec{
		Owner: "owner-a", PodUID: "uid-a", PodName: "web", VolumeName: "work", UID: 1000, GID: 1000,
	})
	if err != nil {
		t.Fatalf("create owner-a volume: %v", err)
	}
	pathB, err := mgr.CreateEmptyDir(EmptyDirSpec{
		Owner: "owner-b", PodUID: "uid-b", PodName: "web", VolumeName: "work", UID: 1000, GID: 1000,
	})
	if err != nil {
		t.Fatalf("create owner-b volume: %v", err)
	}
	if pathA == pathB {
		t.Fatalf("distinct owners with identical Pod/volume names must not share path")
	}
	bindA, _ := mgr.BindForContainer("owner-a", "uid-a", "app", "work", false, "")
	_ = mgr.WriteEmptyDirFile(bindA, "secret.txt", []byte("owner-a-only"), 0o600)

	// Cross-owner bind attempt is strictly refused.
	if _, err := mgr.BindForContainer("owner-b", "uid-a", "app", "work", true, ""); !errors.Is(err, ErrUnauthorizedOwner) {
		t.Fatalf("expected ErrUnauthorizedOwner when owner-b tries to attach owner-a volume, got %v", err)
	}

	// Simulate lost unmount response on owner-a's volume, followed by worker restart and cleanup retry!
	unmounter.failOnce[pathA] = true
	res1 := mgr.DeletePodVolumes(context.Background(), "owner-a", "uid-a")
	if res1.VerifiedClean || len(res1.RemainingMounts) != 1 || res1.RemainingMounts[0] != pathA {
		t.Fatalf("expected unverified cleanup naming remaining mount %q, got %+v", pathA, res1)
	}

	// Worker restarts from persisted metadata and retries cleanup -> verified clean, owner-b untouched!
	restarted, err := NewPodVolumeManager(baseDir, strictPolicy, unmounter)
	if err != nil {
		t.Fatalf("restart PodVolumeManager: %v", err)
	}
	res2 := restarted.DeletePodVolumes(context.Background(), "owner-a", "uid-a")
	if !res2.VerifiedClean || len(res2.RemainingMounts) != 0 {
		t.Fatalf("expected verified clean cleanup after retry, got %+v", res2)
	}
	if _, err := os.Stat(pathB); err != nil {
		t.Fatalf("owner-b volume was disrupted during owner-a cleanup: %v", err)
	}
}
