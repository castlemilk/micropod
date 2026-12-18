package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	containers "github.com/containerd/containerd/api/services/containers/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/anypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDirectRetainedRootFSPrepareVerifyAndFallback(t *testing.T) {
	oldWrite := writeRecord
	t.Cleanup(func() { writeRecord = oldWrite })
	var saves []observedSave
	writeRecord = func(r dockerRecord, _ string, durable bool) (bool, error) {
		if r.RootFS != nil {
			cp := *r.RootFS
			r.RootFS = &cp
		}
		if r.RootFSBinding != nil {
			cp := *r.RootFSBinding
			r.RootFSBinding = &cp
		}
		saves = append(saves, observedSave{durable: durable, record: r})
		return true, nil
	}

	dockerID := strings.Repeat("a", 64)
	criID := strings.Repeat("d", 64)
	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	imgID := "sha256:" + strings.Repeat("1", 64)
	parent := "sha256:" + strings.Repeat("e", 64)

	t.Run("patched_containerd_probe_and_oci_update", func(t *testing.T) {
		saves = nil
		snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
			parent: {Name: parent, Kind: snapshots.Kind_COMMITTED},
		}}
		rawSpec := []byte(`{"ociVersion":"1.1.0","process":{"env":["KEEP=1","DROP=2"]}}`)
		ctrs := &fusedRootFSContainers{
			current: &containers.Container{
				ID:          criID,
				Sandbox:     pod.pod,
				Snapshotter: dockerRootFSSnapshotter,
				SnapshotKey: dockerRootFSKey(dockerID),
				Labels: map[string]string{
					owner:                    pod.id,
					criRetainedSnapshotLabel: "true",
				},
				Spec: &anypb.Any{TypeUrl: dockerExecSpecType, Value: rawSpec},
			},
		}
		s := &dockerEngine{node: node{containers: ctrs, snapshots: snaps}}
		s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})
		c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, ImageID: imgID, Name: "direct", Phase: "starting"}, changed: make(chan struct{})}

		key, ok, err := s.prepareDirectDockerRootFS(t.Context(), c)
		if err != nil || !ok || key != dockerRootFSKey(dockerID) {
			t.Fatalf("prepareDirectDockerRootFS = (%q, %v, %v)", key, ok, err)
		}
		if c.RootFS == nil || !c.RootFS.Ready || c.RootFS.Parent != parent {
			t.Fatalf("c.RootFS = %+v, want ready with parent %s", c.RootFS, parent)
		}
		// Must have durably saved PrepareBootID before Prepare, then Ready=true + Phase=starting.
		if len(saves) != 2 || !saves[0].durable || saves[0].record.RootFS.Ready || !saves[1].durable || !saves[1].record.RootFS.Ready || saves[1].record.Phase != "starting" {
			t.Fatalf("prepare saves = %+v, want durable prepare-intent then durable ready", saves)
		}

		binding, err := s.verifyDirectRetainedRootFS(t.Context(), c, pod, criID, func(rec *containers.Container) error {
			return mutateDockerOCISpec(rec, pod.pod, criID, dockerConfig{}, "", nil, []string{"DROP"})
		})
		if err != nil || binding != nil {
			t.Fatalf("verifyDirectRetainedRootFS = (%+v, %v), want (nil, nil)", binding, err)
		}
		if got := s.directRetainedRootFSStatus(); got != "supported" {
			t.Fatalf("directRetainedRootFSStatus = %q, want supported", got)
		}
		if s.directRetainedStarts.Load() != 1 {
			t.Fatalf("directRetainedStarts = %d, want 1", s.directRetainedStarts.Load())
		}
		if ctrs.gets != 1 || ctrs.updates != 1 || !slices.Equal(ctrs.lastMask, []string{"spec"}) {
			t.Fatalf("containers RPCs: gets=%d updates=%d mask=%v, want 1/1/[spec]", ctrs.gets, ctrs.updates, ctrs.lastMask)
		}
		if strings.Contains(string(ctrs.lastSpec), "DROP=2") {
			t.Fatalf("mutated spec still has DROP=2: %s", ctrs.lastSpec)
		}
	})

	t.Run("unpatched_containerd_falls_back_to_legacy_bind", func(t *testing.T) {
		saves = nil
		snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
			parent: {Name: parent, Kind: snapshots.Kind_COMMITTED},
			criID:  {Name: criID, Kind: snapshots.Kind_ACTIVE, Parent: parent},
		}}
		ctrs := &fusedRootFSContainers{
			current: &containers.Container{
				ID:          criID,
				Sandbox:     pod.pod,
				Snapshotter: dockerRootFSSnapshotter,
				SnapshotKey: criID, // unpatched containerd ignored annotation & created scratch
				Labels:      map[string]string{owner: pod.id},
			},
		}
		s := &dockerEngine{node: node{containers: ctrs, snapshots: snaps}}
		s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})
		c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, ImageID: imgID, Name: "legacy", Phase: "starting"}, changed: make(chan struct{})}

		key, ok, err := s.prepareDirectDockerRootFS(t.Context(), c)
		if err != nil || !ok || key != dockerRootFSKey(dockerID) {
			t.Fatalf("prepareDirectDockerRootFS = (%q, %v, %v)", key, ok, err)
		}
		binding, err := s.verifyDirectRetainedRootFS(t.Context(), c, pod, criID, nil)
		if err != nil || binding == nil || !binding.AttachAcknowledged {
			t.Fatalf("fallback verifyDirectRetainedRootFS = (%+v, %v), want acknowledged legacy binding", binding, err)
		}
		if got := s.directRetainedRootFSStatus(); got != "legacy" {
			t.Fatalf("directRetainedRootFSStatus = %q, want legacy", got)
		}
		if ctrs.current.GetSnapshotKey() != dockerRootFSKey(dockerID) {
			t.Fatalf("fallback did not attach durable snapshot key: %s", ctrs.current.GetSnapshotKey())
		}
		// Subsequent starts skip prepareDirectDockerRootFS immediately.
		if key2, ok2, err2 := s.prepareDirectDockerRootFS(t.Context(), c); err2 != nil || ok2 || key2 != "" {
			t.Fatalf("legacy mode did not bypass prepareDirectDockerRootFS: (%q, %v, %v)", key2, ok2, err2)
		}
	})

	t.Run("unpacked_on_demand_image_falls_back_cleanly", func(t *testing.T) {
		saves = nil
		// Parent snapshot is missing (not unpacked yet): must fall back BEFORE touching c.RootFS.
		snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{}}
		s := &dockerEngine{node: node{snapshots: snaps}}
		s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})
		c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, ImageID: imgID, Name: "lazy", Phase: "starting"}, changed: make(chan struct{})}

		key, ok, err := s.prepareDirectDockerRootFS(t.Context(), c)
		if err != nil || ok || key != "" || c.RootFS != nil || len(saves) != 0 {
			t.Fatalf("unpacked-on-demand fallback mutated state: key=%q ok=%v err=%v rootfs=%+v saves=%d", key, ok, err, c.RootFS, len(saves))
		}
	})

	t.Run("retire_failure_records_acknowledged_binding_fence", func(t *testing.T) {
		saves = nil
		s := &dockerEngine{}
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:     dockerID,
			Name:   "fenced",
			Phase:  "running",
			RootFS: &dockerRootFS{Parent: parent, Ready: true},
		}, changed: make(chan struct{})}
		failErr := errors.New("containerd unavailable")
		n := node{runtime: failingPodListRuntime{err: failErr}}
		var fenced bool
		err := n.retireProcess(t.Context(), pod, processHooks{
			directRetireFailed: func(p ownedPod, id string) {
				fenced = true
				s.recordDirectRetireFence(c, p, id)
			},
		}, nil, false, criID)
		if !errors.Is(err, failErr) || !fenced {
			t.Fatalf("retireProcess err=%v fenced=%v", err, fenced)
		}
		if c.RootFSBinding == nil || !c.RootFSBinding.AttachAcknowledged || c.RootFSBinding.ContainerID != criID {
			t.Fatalf("direct retire fence binding = %+v, want acknowledged binding for %s", c.RootFSBinding, criID)
		}
		// Recovery detach on a fenced direct-retained container is a clean no-op
		// (0 container updates; containerd already skips WithSnapshotCleanup).
		ctrs := &fusedRootFSContainers{
			current: &containers.Container{
				ID:          criID,
				Sandbox:     pod.pod,
				Snapshotter: dockerRootFSSnapshotter,
				SnapshotKey: dockerRootFSKey(dockerID),
				Labels:      map[string]string{owner: pod.id, criRetainedSnapshotLabel: "true"},
			},
		}
		if err := (node{containers: ctrs}).detachDockerRootFS(t.Context(), *c.RootFSBinding); err != nil {
			t.Fatalf("detachDockerRootFS on retained container: %v", err)
		}
		if ctrs.updates != 0 || ctrs.current.SnapshotKey != dockerRootFSKey(dockerID) {
			t.Fatalf("retained detach mutated container: updates=%d key=%q", ctrs.updates, ctrs.current.SnapshotKey)
		}
	})
}

type failingPodListRuntime struct {
	cri.RuntimeServiceClient
	err error
}

func (f failingPodListRuntime) ListPodSandbox(context.Context, *cri.ListPodSandboxRequest, ...grpc.CallOption) (*cri.ListPodSandboxResponse, error) {
	return nil, f.err
}
