package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	containers "github.com/containerd/containerd/api/services/containers/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestCopyUpMetaCacheSkipsMountForEmptyAndAbsentPaths(t *testing.T) {
	useVolumeStore(t)

	// Build a fake unpacked image root on disk with an empty dir, a populated
	// dir, a regular file, and an absent path.
	imgRoot := t.TempDir()
	emptyDir := filepath.Join(imgRoot, "var", "lib", "pgdata")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(emptyDir, 0o700|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	wantTime := time.Date(2025, 6, 15, 12, 30, 0, 0, time.UTC)
	if err := os.Chtimes(emptyDir, wantTime, wantTime); err != nil {
		t.Fatal(err)
	}
	populatedDir := filepath.Join(imgRoot, "var", "populated")
	if err := os.MkdirAll(populatedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(populatedDir, "seed.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileNotDir := filepath.Join(imgRoot, "etc", "single")
	if err := os.MkdirAll(filepath.Dir(fileNotDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileNotDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	rootFD, err := unix.Open(imgRoot, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rootFD)

	// 1. Empty directory produces copyUpKindEmptyDir metadata.
	dstEmpty := t.TempDir()
	files, bytes, metaEmpty, err := copyImagePathFDWithMeta(rootFD, "/var/lib/pgdata", dstEmpty)
	if err != nil || files != 0 || bytes != 0 || metaEmpty == nil || metaEmpty.kind != copyUpKindEmptyDir {
		t.Fatalf("empty dir: files=%d bytes=%d meta=%+v err=%v", files, bytes, metaEmpty, err)
	}

	// 2. Absent path and non-directory produce copyUpKindAbsent metadata.
	_, _, metaMissing, err := copyImagePathFDWithMeta(rootFD, "/does/not/exist", t.TempDir())
	if err != nil || metaMissing == nil || metaMissing.kind != copyUpKindAbsent {
		t.Fatalf("missing path: meta=%+v err=%v", metaMissing, err)
	}
	_, _, metaFile, err := copyImagePathFDWithMeta(rootFD, "/etc/single", t.TempDir())
	if err != nil || metaFile == nil || metaFile.kind != copyUpKindAbsent {
		t.Fatalf("file path: meta=%+v err=%v", metaFile, err)
	}

	// 3. Populated directory MUST NOT return cacheable metadata.
	files, _, metaPop, err := copyImagePathFDWithMeta(rootFD, "/var/populated", t.TempDir())
	if err != nil || files != 1 || metaPop != nil {
		t.Fatalf("populated dir: files=%d meta=%+v err=%v", files, metaPop, err)
	}

	// 4. Populate copyUpCache on an engine whose openCopyUpRoot would fail
	// (no snapshots/leases/ctr) and verify copyUpVolumes serves from cache
	// with exact directory mode and timestamps.
	imgID := "sha256:" + strings.Repeat("a", 64)
	s := &dockerEngine{}
	dropGen := s.imageLock.dropGeneration()
	s.copyUpCache.put(dropGen, imgID, "linux/arm64", "/var/lib/pgdata", metaEmpty)
	s.copyUpCache.put(dropGen, imgID, "linux/arm64", "/does/not/exist", metaMissing)

	vol1 := engineID()
	vol2 := engineID()
	for _, v := range []string{vol1, vol2} {
		if err := ensureVolumeBy(v, map[string]string{dockerAnonymousVolumeLabel: ""}, ""); err != nil {
			t.Fatal(err)
		}
	}
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:            engineID(),
		Phase:         "created",
		ImageID:       imgID,
		ImagePlatform: "linux/arm64",
		Config: dockerConfig{
			AnonymousVolumes: []string{vol1, vol2},
			HostConfig: dockerHost{Mounts: []dockerMount{
				{Type: "volume", Source: vol1, Target: "/var/lib/pgdata"},
				{Type: "volume", Source: vol2, Target: "/does/not/exist"},
			}},
		},
	}}
	t.Cleanup(func() { copyUpLocks.Delete(c.ID) })

	if err := s.copyUpVolumes(c); err != nil {
		t.Fatalf("cached copyUpVolumes unexpectedly failed (tried to mount image?): %v", err)
	}
	if !c.VolumesFilled {
		t.Fatal("c.VolumesFilled was not set after cached copy-up")
	}
	st, err := os.Stat(volumePath(vol1))
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode() & (os.ModePerm | os.ModeSticky); got != 0o700|os.ModeSticky {
		t.Fatalf("cached volume mode = %v, want %v", got, 0o700|os.ModeSticky)
	}
	if !st.ModTime().Equal(wantTime) {
		t.Fatalf("cached volume mtime = %v, want %v", st.ModTime(), wantTime)
	}
	snap := s.copyUpCache.snapshot()
	if snap["hits"] != 2 || snap["misses"] != 0 {
		t.Fatalf("copyUpCache metrics = %+v, want hits=2 misses=0", snap)
	}

	// 5. Dropping an image advances dropGeneration and invalidates the cache.
	release, err := s.imageLock.drop(t.Context(), "test drop", "")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, ok := s.copyUpCache.get(s.imageLock.dropGeneration(), imgID, "linux/arm64", "/var/lib/pgdata"); ok {
		t.Fatal("copyUpCache served stale entry after imageLock drop")
	}
}

type fusedRootFSContainers struct {
	containers.ContainersClient
	mu           sync.Mutex
	current      *containers.Container
	gets         int
	updates      int
	lastMask     []string
	lastSpec     []byte
	detachGate   chan struct{}
	detachHit    chan struct{}
	failDetach   bool
	detachErrors int
}

func (f *fusedRootFSContainers) Get(_ context.Context, _ *containers.GetContainerRequest, _ ...grpc.CallOption) (*containers.GetContainerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.current == nil {
		return nil, status.Error(codes.NotFound, "gone")
	}
	cp := proto.Clone(f.current).(*containers.Container)
	return &containers.GetContainerResponse{Container: cp}, nil
}

func (f *fusedRootFSContainers) Update(_ context.Context, r *containers.UpdateContainerRequest, _ ...grpc.CallOption) (*containers.UpdateContainerResponse, error) {
	f.mu.Lock()
	gate := f.detachGate
	hit := f.detachHit
	isDetach := r.Container.GetSnapshotKey() == f.current.GetID()
	f.mu.Unlock()

	if isDetach && hit != nil {
		select {
		case hit <- struct{}{}:
		default:
		}
	}
	if isDetach && gate != nil {
		<-gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if isDetach && f.failDetach {
		f.failDetach = false
		f.detachErrors++
		return nil, status.Error(codes.Unavailable, "transient detach error")
	}
	f.updates++
	f.lastMask = slices.Clone(r.GetUpdateMask().GetPaths())
	f.current.SnapshotKey = r.Container.GetSnapshotKey()
	if f.current.Labels == nil {
		f.current.Labels = map[string]string{}
	}
	for k, v := range r.Container.GetLabels() {
		f.current.Labels[k] = v
	}
	if r.Container.Spec != nil {
		f.current.Spec = r.Container.Spec
		f.lastSpec = slices.Clone(r.Container.Spec.Value)
	}
	return &containers.UpdateContainerResponse{Container: f.current}, nil
}

func TestBindDockerRootFSWithOCIFusesContainerUpdate(t *testing.T) {
	oldWrite := writeRecord
	t.Cleanup(func() { writeRecord = oldWrite })
	writeRecord = func(dockerRecord, string, bool) (bool, error) { return true, nil }

	dockerID := strings.Repeat("a", 64)
	criID := strings.Repeat("d", 64)
	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	parent := "sha256:" + strings.Repeat("e", 64)
	rawSpec := []byte(`{"ociVersion":"1.1.0","process":{"env":["KEEP=1","DROP=2"]}}`)

	client := &fusedRootFSContainers{
		current: &containers.Container{
			ID:          criID,
			Sandbox:     pod.pod,
			Snapshotter: dockerRootFSSnapshotter,
			SnapshotKey: criID,
			Labels:      map[string]string{owner: pod.id},
			Spec:        &anypb.Any{TypeUrl: dockerExecSpecType, Value: rawSpec},
		},
	}
	snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
		criID: {Name: criID, Kind: snapshots.Kind_ACTIVE, Parent: parent},
	}}
	s := &dockerEngine{node: node{containers: client, snapshots: snaps}}
	c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, Name: "fused", Phase: "starting"}, changed: make(chan struct{})}

	// 1. OCI mutation failure aborts before preparing rootfs or writing any binding.
	wantErr := errors.New("bad oci mutation")
	binding, err := s.bindDockerRootFSWithOCI(t.Context(), c, pod, criID, func(*containers.Container) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) || binding != nil || client.updates != 0 || c.RootFS != nil || c.RootFSBinding != nil {
		t.Fatalf("failed OCI mutation left side effects: binding=%+v err=%v updates=%d rootfs=%+v", binding, err, client.updates, c.RootFS)
	}

	// 2. Successful fused bind performs 1 Get and 1 atomic Update carrying spec + snapshotkey + scratch ref.
	client.gets = 0
	binding, err = s.bindDockerRootFSWithOCI(t.Context(), c, pod, criID, func(rec *containers.Container) error {
		return mutateDockerOCISpec(rec, pod.pod, criID, dockerConfig{}, "", nil, []string{"DROP"})
	})
	if err != nil {
		t.Fatalf("fused bindDockerRootFSWithOCI: %v", err)
	}
	if binding == nil || !binding.AttachAcknowledged {
		t.Fatalf("binding = %+v, want acknowledged", binding)
	}
	if client.gets != 1 || client.updates != 1 {
		t.Fatalf("containers RPCs: gets=%d updates=%d, want 1 and 1", client.gets, client.updates)
	}
	wantMask := []string{"spec", "snapshotkey", "labels." + scratchSnapshotReference}
	if !slices.Equal(client.lastMask, wantMask) {
		t.Fatalf("update mask = %v, want %v", client.lastMask, wantMask)
	}
	if client.current.GetSnapshotKey() != dockerRootFSKey(dockerID) {
		t.Fatalf("snapshotkey = %s, want %s", client.current.GetSnapshotKey(), dockerRootFSKey(dockerID))
	}
	if strings.Contains(string(client.lastSpec), "DROP=2") || !strings.Contains(string(client.lastSpec), "KEEP=1") {
		t.Fatalf("mutated spec = %s, want KEEP=1 without DROP=2", client.lastSpec)
	}
}

func TestClaimDockerNetworkPodRunsDiskSyncOffEngineLock(t *testing.T) {
	oldWrite := writeRecord
	t.Cleanup(func() { writeRecord = oldWrite })

	s := &dockerEngine{}
	var lockWasFree atomic.Bool
	var failWrite atomic.Bool
	writeRecord = func(dockerRecord, string, bool) (bool, error) {
		if s.mu.TryLock() {
			lockWasFree.Store(true)
			s.mu.Unlock()
		}
		if failWrite.Load() {
			return false, errors.New("disk full")
		}
		return true, nil
	}

	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:        strings.Repeat("a", 64),
		Name:      "net-claim",
		Phase:     "starting",
		NetworkID: strings.Repeat("f", 64),
	}}

	failWrite.Store(true)
	if err := s.claimDockerNetworkPod(c, pod); err == nil {
		t.Fatal("expected disk error")
	}
	if !lockWasFree.Load() {
		t.Fatal("s.mu was held during claimDockerNetworkPod disk sync")
	}
	if c.BridgeGeneration != nil {
		t.Fatalf("invisible failure mutated BridgeGeneration: %+v", c.BridgeGeneration)
	}

	failWrite.Store(false)
	lockWasFree.Store(false)
	if err := s.claimDockerNetworkPod(c, pod); err != nil {
		t.Fatalf("claimDockerNetworkPod: %v", err)
	}
	if !lockWasFree.Load() {
		t.Fatal("s.mu was held during successful claimDockerNetworkPod disk sync")
	}
	if c.BridgeGeneration == nil || c.BridgeGeneration.JobID != pod.id || c.BridgeGeneration.PodID != pod.pod {
		t.Fatalf("BridgeGeneration = %+v, want %+v", c.BridgeGeneration, pod)
	}
}

type countingPodStatusRuntime struct {
	cri.RuntimeServiceClient
	calls       atomic.Int32
	lastVerbose atomic.Bool
	podJob      string
}

func (r *countingPodStatusRuntime) PodSandboxStatus(_ context.Context, req *cri.PodSandboxStatusRequest, _ ...grpc.CallOption) (*cri.PodSandboxStatusResponse, error) {
	r.calls.Add(1)
	r.lastVerbose.Store(req.GetVerbose())
	infoBytes, _ := json.Marshal(map[string]int{"pid": 4242})
	return &cri.PodSandboxStatusResponse{
		Status: &cri.PodSandboxStatus{
			Id:             req.GetPodSandboxId(),
			RuntimeHandler: "crun",
			State:          cri.PodSandboxState_SANDBOX_READY,
			Metadata:       &cri.PodSandboxMetadata{Namespace: "micropod-ci", Uid: r.podJob},
			Labels:         map[string]string{owner: r.podJob},
			Network:        &cri.PodSandboxNetworkStatus{Ip: "10.88.0.42"},
		},
		Info: map[string]string{"info": string(infoBytes)},
	}, nil
}

func TestPodStatusCacheDeduplicatesCRICallsPerStart(t *testing.T) {
	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	rt := &countingPodStatusRuntime{podJob: pod.id}
	n := node{runtime: rt}

	// 1. With podStatusCache: attest + publish + verbose podNamespace share 1 RPC.
	ctx := withPodStatusCache(t.Context())
	if err := n.attest(ctx, pod, "crun"); err != nil {
		t.Fatalf("attest: %v", err)
	}
	resp1, err := n.cachedPodSandboxStatus(ctx, pod.pod, false)
	if err != nil || resp1.GetStatus().GetNetwork().GetIp() != "10.88.0.42" {
		t.Fatalf("cached non-verbose status: %+v %v", resp1, err)
	}
	resp2, err := n.cachedPodSandboxStatus(ctx, pod.pod, true)
	if err != nil || !strings.Contains(resp2.GetInfo()["info"], "4242") {
		t.Fatalf("cached verbose status: %+v %v", resp2, err)
	}
	if got := rt.calls.Load(); got != 1 {
		t.Fatalf("PodSandboxStatus calls = %d, want 1", got)
	}
	if !rt.lastVerbose.Load() {
		t.Fatal("cached PodSandboxStatus did not request Verbose: true")
	}

	// 2. Different pod ID does not reuse another pod's cached status.
	otherPod := strings.Repeat("e", 64)
	if _, err := n.cachedPodSandboxStatus(ctx, otherPod, true); err != nil {
		t.Fatal(err)
	}
	if got := rt.calls.Load(); got != 2 {
		t.Fatalf("PodSandboxStatus calls after second pod = %d, want 2", got)
	}

	// 3. Without podStatusCache, every call goes directly to CRI.
	if err := n.attest(t.Context(), pod, "crun"); err != nil {
		t.Fatal(err)
	}
	if got := rt.calls.Load(); got != 3 {
		t.Fatalf("uncached PodSandboxStatus calls = %d, want 3", got)
	}
}

type asyncDetachRuntime struct {
	cri.RuntimeServiceClient
	pod         ownedPod
	criID       string
	containers  *fusedRootFSContainers
	removedKeys []string
	mu          sync.Mutex
}

func (r *asyncDetachRuntime) PodSandboxStatus(_ context.Context, req *cri.PodSandboxStatusRequest, _ ...grpc.CallOption) (*cri.PodSandboxStatusResponse, error) {
	return &cri.PodSandboxStatusResponse{
		Status: &cri.PodSandboxStatus{
			Id:             r.pod.pod,
			RuntimeHandler: "crun",
			State:          cri.PodSandboxState_SANDBOX_READY,
			Metadata:       &cri.PodSandboxMetadata{Namespace: "micropod-ci", Uid: r.pod.id},
			Labels:         map[string]string{owner: r.pod.id},
		},
	}, nil
}

func (r *asyncDetachRuntime) CreateContainer(context.Context, *cri.CreateContainerRequest, ...grpc.CallOption) (*cri.CreateContainerResponse, error) {
	return &cri.CreateContainerResponse{ContainerId: r.criID}, nil
}

func (r *asyncDetachRuntime) StartContainer(context.Context, *cri.StartContainerRequest, ...grpc.CallOption) (*cri.StartContainerResponse, error) {
	return &cri.StartContainerResponse{}, nil
}

func (r *asyncDetachRuntime) ContainerStatus(context.Context, *cri.ContainerStatusRequest, ...grpc.CallOption) (*cri.ContainerStatusResponse, error) {
	return &cri.ContainerStatusResponse{
		Status: &cri.ContainerStatus{
			Id:         r.criID,
			State:      cri.ContainerState_CONTAINER_EXITED,
			ExitCode:   0,
			FinishedAt: time.Now().UnixNano(),
		},
	}, nil
}

func (r *asyncDetachRuntime) ListPodSandbox(context.Context, *cri.ListPodSandboxRequest, ...grpc.CallOption) (*cri.ListPodSandboxResponse, error) {
	return &cri.ListPodSandboxResponse{Items: []*cri.PodSandbox{{
		Id:       r.pod.pod,
		Metadata: &cri.PodSandboxMetadata{Namespace: "micropod-ci", Uid: r.pod.id},
		Labels:   map[string]string{owner: r.pod.id},
	}}}, nil
}

func (r *asyncDetachRuntime) StopPodSandbox(context.Context, *cri.StopPodSandboxRequest, ...grpc.CallOption) (*cri.StopPodSandboxResponse, error) {
	return &cri.StopPodSandboxResponse{}, nil
}

func (r *asyncDetachRuntime) RemovePodSandbox(context.Context, *cri.RemovePodSandboxRequest, ...grpc.CallOption) (*cri.RemovePodSandboxResponse, error) {
	r.containers.mu.Lock()
	key := r.containers.current.GetSnapshotKey()
	r.containers.current = nil
	r.containers.mu.Unlock()
	r.mu.Lock()
	r.removedKeys = append(r.removedKeys, key)
	r.mu.Unlock()
	return &cri.RemovePodSandboxResponse{}, nil
}

type stubImageService struct {
	cri.ImageServiceClient
	id string
}

func (s stubImageService) ImageStatus(context.Context, *cri.ImageStatusRequest, ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return &cri.ImageStatusResponse{Image: &cri.Image{Id: s.id}}, nil
}

func TestRunProcessDefersDetachRootFSAfterStartedAndJoinsBeforeRetire(t *testing.T) {
	oldReady := readyDir
	readyDir = t.TempDir()
	t.Cleanup(func() { readyDir = oldReady })

	boot, err := readGuestBootID()
	if err != nil {
		t.Fatal(err)
	}

	for _, failInitialDetach := range []bool{false, true} {
		name := "async_detach_succeeds"
		if failInitialDetach {
			name = "async_detach_fails_retire_retries"
		}
		t.Run(name, func(t *testing.T) {
			dockerID := strings.Repeat("a", 64)
			criID := strings.Repeat("d", 64)
			pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
			if err := os.WriteFile(filepath.Join(readyDir, pod.id+"."+pod.pod), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			detachGate := make(chan struct{})
			detachHit := make(chan struct{}, 2)
			ctrs := &fusedRootFSContainers{
				current: &containers.Container{
					ID:          criID,
					Sandbox:     pod.pod,
					Snapshotter: dockerRootFSSnapshotter,
					SnapshotKey: dockerRootFSKey(dockerID),
					Labels:      map[string]string{owner: pod.id},
				},
				detachGate: detachGate,
				detachHit:  detachHit,
				failDetach: failInitialDetach,
			}
			rt := &asyncDetachRuntime{pod: pod, criID: criID, containers: ctrs}
			imgID := "sha256:" + strings.Repeat("1", 64)
			n := node{runtime: rt, images: stubImageService{id: imgID}, containers: ctrs}

			startedFired := make(chan struct{})
			runDone := make(chan error, 1)
			go func() {
				_, err := n.runProcess(t.Context(), job{Trust: "trusted", Image: imgID}, "crun", processHooks{
					bindRootFS: func(context.Context, ownedPod, string) (*dockerRootFSBinding, error) {
						return &dockerRootFSBinding{
							DockerID:           dockerID,
							JobID:              pod.id,
							PodID:              pod.pod,
							ContainerID:        criID,
							BootID:             boot,
							AttachAcknowledged: true,
						}, nil
					},
					clearRootFS: func() error { return nil },
					started: func(string) {
						close(startedFired)
					},
				})
				runDone <- err
			}()

			// hooks.started MUST fire BEFORE detachGate is released!
			select {
			case <-startedFired:
			case <-time.After(3 * time.Second):
				t.Fatal("hooks.started blocked on detachDockerRootFS")
			}

			// Wait until background detach enters Update, and verify pod removal
			// has NOT happened yet while detach is still in flight.
			select {
			case <-detachHit:
			case <-time.After(3 * time.Second):
				t.Fatal("background detachDockerRootFS did not start after hooks.started")
			}
			rt.mu.Lock()
			removedBeforeGate := len(rt.removedKeys)
			rt.mu.Unlock()
			if removedBeforeGate != 0 {
				t.Fatalf("RemovePodSandbox ran before detach finished: %v", rt.removedKeys)
			}

			// Release detach; runProcess must finish and retire with scratch key restored.
			close(detachGate)
			select {
			case err := <-runDone:
				if err != nil {
					t.Fatalf("runProcess returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("runProcess did not complete after detach released")
			}

			rt.mu.Lock()
			gotKeys := slices.Clone(rt.removedKeys)
			rt.mu.Unlock()
			if !slices.Equal(gotKeys, []string{criID}) {
				t.Fatalf("RemovePodSandbox saw snapshot keys %v, want [%s]", gotKeys, criID)
			}
			ctrs.mu.Lock()
			updates, errs := ctrs.updates, ctrs.detachErrors
			ctrs.mu.Unlock()
			if updates != 1 {
				t.Fatalf("detach updates = %d, want 1", updates)
			}
			if failInitialDetach && errs != 1 {
				t.Fatalf("expected 1 initial detach failure retried by retireProcess, got %d", errs)
			}
		})
	}
}
