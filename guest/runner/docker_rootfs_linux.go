package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	containers "github.com/containerd/containerd/api/services/containers/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func (r *dockerRecord) retainsRootFS() bool {
	return !r.Config.HostConfig.AutoRemove && !r.Config.HostConfig.ReadonlyRootfs
}

// usesPreparedRootFS reports whether a start binds a prepared containerd
// writable snapshot instead of CRI's disposable scratch layer: always for
// retained containers, and also for an --rm (AutoRemove) container that
// received a pre-start `docker cp` (e.g. `docker compose run --rm` configs).
func (r *dockerRecord) usesPreparedRootFS() bool {
	return r.retainsRootFS() || (!r.Config.HostConfig.ReadonlyRootfs && r.RootFS != nil)
}

func dockerRootFSContext(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "containerd-namespace", dockerRuntimeNamespace)
}

func loadDockerRecord(directory, id string) (*dockerContainer, error) {
	b, err := os.ReadFile(filepath.Join(directory, id, "state"))
	if err != nil {
		return nil, err
	}
	c := &dockerContainer{changed: make(chan struct{})}
	if err := json.Unmarshal(b, &c.dockerRecord); err != nil {
		return nil, err
	}
	if c.ID != id || !fullContainerID.MatchString(id) || !dockerName.MatchString(c.Name) {
		return nil, errors.New("invalid Docker ownership record")
	}
	if root := c.RootFS; root != nil {
		knownIntent := bootIDPattern.MatchString(root.PrepareBootID)
		if c.Config.HostConfig.ReadonlyRootfs || (root.PrepareBootID != "" && (!knownIntent || root.Ready)) || (root.LegacyPrepare && !knownIntent) {
			return nil, errors.New("invalid writable rootfs record")
		}
	}
	if b := c.RootFSBinding; b != nil && (c.RootFS == nil || !c.RootFS.Ready || b.DockerID != id || !b.valid()) {
		return nil, errors.New("invalid Docker rootfs attachment record")
	}
	if bridge := c.BridgeGeneration; bridge != nil && (!bridge.valid() || c.NetworkID == "" ||
		(c.RootFSBinding != nil && (bridge.JobID != c.RootFSBinding.JobID || bridge.PodID != c.RootFSBinding.PodID))) {
		return nil, errors.New("invalid Docker bridge generation record")
	}
	return c, nil
}

func (b dockerRootFSBinding) valid() bool {
	return fullContainerID.MatchString(b.DockerID) && fullContainerID.MatchString(b.PodID) &&
		fullContainerID.MatchString(b.ContainerID) && jobID.MatchString(b.JobID) &&
		(bootIDPattern.MatchString(b.BootID) || (b.BootID == "" && !b.AttachAcknowledged))
}

var (
	guestBootIDMu sync.Mutex
	guestBootID   string
)

func readGuestBootID() (string, error) {
	guestBootIDMu.Lock()
	if guestBootID != "" {
		id := guestBootID
		guestBootIDMu.Unlock()
		return id, nil
	}
	guestBootIDMu.Unlock()

	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read guest boot ID: %w", err)
	}
	id := strings.TrimSpace(string(raw))
	if !bootIDPattern.MatchString(id) {
		return "", errors.New("invalid guest boot ID")
	}
	guestBootIDMu.Lock()
	guestBootID = id
	guestBootIDMu.Unlock()
	return id, nil
}

func (n node) rootFSContainer(ctx context.Context, b dockerRootFSBinding) (*containers.Container, error) {
	if !b.valid() {
		return nil, errors.New("invalid rootfs attachment identity")
	}
	response, err := n.containers.Get(ctx, &containers.GetContainerRequest{ID: b.ContainerID})
	if err != nil {
		return nil, err
	}
	c := response.GetContainer()
	if c.GetID() != b.ContainerID || c.GetSandbox() != b.PodID || c.GetLabels()[owner] != b.JobID ||
		c.GetSnapshotter() != dockerRootFSSnapshotter {
		return nil, errors.New("CRI container does not match the owned rootfs attachment")
	}
	return c, nil
}

func (n node) setSnapshotKey(ctx context.Context, id, key string) error {
	return n.setSnapshotKeyWithSpec(ctx, id, key, false, nil)
}

func (n node) setSnapshotKeyWithSpec(ctx context.Context, id, key string, includeSpec bool, runtime *containers.Container) error {
	// Retain the disposable layer until the CRI container is removed, even
	// while its primary snapshot reference points at the durable layer.
	container := &containers.Container{ID: id, SnapshotKey: key, Labels: map[string]string{scratchSnapshotReference: id}}
	// Containerd's metadata service names this field "snapshotkey".
	paths := []string{"snapshotkey", "labels." + scratchSnapshotReference}
	if includeSpec && runtime != nil {
		container.Spec = runtime.Spec
		paths = []string{"spec", "snapshotkey", "labels." + scratchSnapshotReference}
	}
	res, err := n.containers.Update(ctx, &containers.UpdateContainerRequest{
		Container:  container,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
	})
	if err != nil {
		return err
	}
	if updated := res.GetContainer(); updated.GetID() != id || updated.GetSnapshotKey() != key || updated.GetLabels()[scratchSnapshotReference] != id {
		return errors.New("containerd returned an unexpected rootfs attachment")
	}
	return nil
}

func (s *dockerEngine) bindDockerRootFS(ctx context.Context, c *dockerContainer, pod ownedPod, id string) (*dockerRootFSBinding, error) {
	return s.bindDockerRootFSWithOCI(ctx, c, pod, id, nil)
}

// bindDockerRootFSWithOCI binds c's durable writable rootfs snapshot onto the
// newly created CRI container id. When mutateOCI is non-nil, OCI spec edits
// are applied in memory onto the fetched container record and committed in the
// same atomic containers.Update as the snapshot key, eliminating a redundant
// containers.Get RPC and a full bbolt meta.db commit (2 fdatasyncs).
func (s *dockerEngine) bindDockerRootFSWithOCI(ctx context.Context, c *dockerContainer, pod ownedPod, id string, mutateOCI func(*containers.Container) error) (*dockerRootFSBinding, error) {
	ctx = dockerRootFSContext(ctx)
	bootID, err := readGuestBootID()
	if err != nil {
		return nil, err
	}
	binding := &dockerRootFSBinding{DockerID: c.ID, JobID: pod.id, PodID: pod.pod, ContainerID: id, BootID: bootID}
	if !binding.valid() {
		return nil, fmt.Errorf("read CRI rootfs identity: %w", errors.New("invalid rootfs attachment identity"))
	}
	// Overlap the read-only CRI container lookup and scratch snapshot Stat RPCs.
	type snapRes struct {
		res *snapshots.StatSnapshotResponse
		err error
	}
	snapCh := make(chan snapRes, 1)
	go func() {
		r, serr := s.node.snapshots.Stat(ctx, &snapshots.StatSnapshotRequest{Snapshotter: dockerRootFSSnapshotter, Key: id})
		snapCh <- snapRes{res: r, err: serr}
	}()
	runtime, err := s.node.rootFSContainer(ctx, *binding)
	sr := <-snapCh
	if err != nil {
		return nil, fmt.Errorf("read CRI rootfs identity: %w", err)
	}
	if runtime.GetSnapshotKey() != id {
		return nil, errors.New("CRI container has an unexpected scratch snapshot")
	}
	if sr.err != nil {
		return nil, fmt.Errorf("read CRI scratch snapshot: %w", sr.err)
	}
	scratch := sr.res.GetInfo()
	if scratch.GetName() != id || scratch.GetKind() != snapshots.Kind_ACTIVE || scratch.GetLabels()[dockerRootFSOwner] != "" {
		return nil, errors.New("CRI scratch snapshot differs from the expected active layer")
	}
	if mutateOCI != nil {
		// Apply OCI spec edits before allocating or saving any rootfs binding so
		// spec configuration failures abort cleanly without leaving a binding.
		if err := mutateOCI(runtime); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	root := dockerRootFS{Parent: scratch.GetParent()}
	first := c.RootFS == nil
	if !first {
		root = *c.RootFS
	}
	s.mu.Unlock()
	if root.Parent != scratch.GetParent() {
		return nil, errors.New("image parent changed for the recorded writable rootfs")
	}
	savePrepare := func(pending dockerRootFS) error {
		c.saveMu.Lock()
		defer c.saveMu.Unlock()
		s.mu.Lock()
		previous := c.RootFS
		c.RootFS = &pending
		snap, dir := c.dockerRecord.cloneForSave(), c.dir()
		s.mu.Unlock()
		if err := snap.saveIn(dir); err != nil {
			s.mu.Lock()
			c.RootFS = previous
			s.mu.Unlock()
			return err
		}
		return nil
	}
	if err := root.ensure(ctx, s.node.snapshots, c.ID, bootID, first, savePrepare); err != nil {
		return nil, err
	}

	// Save the ready layer and the cleanup plan in one durable write before
	// containerd can attach the layer to a task or remove it during cleanup.
	// It also puts the start's intent (Phase) on the disk before the task runs.
	c.saveMu.Lock()
	s.mu.Lock()
	previousRoot, previousBinding := c.RootFS, c.RootFSBinding
	c.RootFS = &dockerRootFS{Parent: root.Parent, Ready: true}
	c.RootFSBinding = binding
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	err = snap.saveIn(dir)
	if err != nil {
		s.mu.Lock()
		c.RootFS = previousRoot
		c.RootFSBinding = previousBinding
		s.mu.Unlock()
	}
	c.saveMu.Unlock()
	if err != nil {
		// Nothing has asked containerd to attach the layer: the CRI container
		// still names its own scratch snapshot, so the run's ordinary cleanup
		// removes its pod as for any failed start. Returning the binding here
		// fenced that cleanup as an unconfirmed attach ("Reboot the guest
		// before cleanup"), and the pod, its shim and its scratch layer stayed
		// until the next boot: a start on a full OS disk (ENOSPC on this
		// save) leaked one each time.
		return nil, fmt.Errorf("record writable rootfs attachment: %w", err)
	}
	if err := s.node.setSnapshotKeyWithSpec(ctx, id, dockerRootFSKey(c.ID), mutateOCI != nil, runtime); err != nil {
		return binding, fmt.Errorf("attach writable rootfs: %w", err)
	}
	// Containerd commits the update before replying. Save that acknowledgement
	// before starting the task or allowing cleanup on this boot. It need not
	// survive a crash: on any later boot the binding's boot ID is not the
	// running one, which permits the cleanup by itself (checkCleanupBoot).
	acknowledged := *binding
	acknowledged.AttachAcknowledged = true
	c.saveMu.Lock()
	s.mu.Lock()
	prevAck := c.RootFSBinding
	c.RootFSBinding = &acknowledged
	ackSnap, ackDir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	_, err = writeRecord(ackSnap, ackDir, false)
	if err != nil {
		s.mu.Lock()
		c.RootFSBinding = prevAck
		s.mu.Unlock()
	}
	c.saveMu.Unlock()
	if err != nil {
		return binding, fmt.Errorf("record writable rootfs attachment acknowledgement: %w", err)
	}
	return &acknowledged, nil
}

// directRetainedRootFSStatus reports the engine's detected support for
// containerd's io.micropod.cri.snapshot-key fast path.
func (s *dockerEngine) directRetainedRootFSStatus() string {
	switch s.directRetainedRootFS.Load() {
	case 1:
		return "supported"
	case -1:
		return "legacy"
	default:
		return "unprobed"
	}
}

// rootFSParentCache memoizes immutable committed parent snapshot chain IDs
// verified present in containerd's overlayfs snapshotter, scoped to
// imageLock.dropGeneration() so any image drop immediately invalidates it.
// Avoids 2 BoltDB-contending snapshots.Stat RPCs on every warm container start.
type rootFSParentCache struct {
	mu    sync.RWMutex
	gen   uint64
	known map[string]struct{}
}

const maxRootFSParentCache = 2048

func (c *rootFSParentCache) has(parent string, dropGen uint64) bool {
	if c == nil || parent == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.gen != dropGen {
		return false
	}
	_, ok := c.known[parent]
	return ok
}

func (c *rootFSParentCache) add(parent string, dropGen uint64) {
	if c == nil || parent == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != dropGen || c.known == nil || len(c.known) >= maxRootFSParentCache {
		c.gen = dropGen
		c.known = map[string]struct{}{}
	}
	c.known[parent] = struct{}{}
}

func (c *rootFSParentCache) delete(parent string) {
	if c == nil || parent == "" {
		return
	}
	c.mu.Lock()
	delete(c.known, parent)
	c.mu.Unlock()
}

// canElideRootFSPrepareCommit reports whether prepareDirectDockerRootFS can
// safely rely on cri.CreateContainer's immediately-following containerd
// meta.db fdatasync to make RootFS.Ready=true and Phase="starting" durable on
// the same full-journal ext4 device (overridable in tests).
var canElideRootFSPrepareCommit = func(dir string) bool {
	return usingDefaultWriteRecord() && sameJournaledExt4Device(dir, containerdMetaDir)
}

// canElideRootFSRetireCommit reports whether container retirement can piggyback
// its OS-disk jbd2 directory commit onto reclaimDockerRootFS's immediately-
// following snapshots.Remove meta.db fdatasync (overridable in tests).
var canElideRootFSRetireCommit = func(dir string) bool {
	return usingDefaultSync(syncRecordDir, syncDir) && sameJournaledExt4Device(dir, containerdMetaDir)
}

// prepareDirectDockerRootFS prepares (or attests) c's durable writable
// snapshot BEFORE cri.CreateContainer so patched containerd can attach it
// directly via io.micropod.cri.snapshot-key without allocating or removing a
// throwaway CRI scratch snapshot. Returns (key, true, nil) when ready for
// direct attachment, ("", false, nil) to fall back cleanly to legacy
// bindDockerRootFS (e.g. unpatched containerd or lazily-unpacked image).
func (s *dockerEngine) prepareDirectDockerRootFS(ctx context.Context, c *dockerContainer) (string, bool, error) {
	if s.directRetainedRootFS.Load() < 0 || s.node.snapshots == nil {
		return "", false, nil
	}
	ctx = dockerRootFSContext(ctx)

	s.mu.Lock()
	var root dockerRootFS
	first := c.RootFS == nil
	if !first {
		root = *c.RootFS
	}
	imageID := c.ImageID
	s.mu.Unlock()

	var (
		initialStatRes *snapshots.StatSnapshotResponse
		initialStatErr error
		hasInitialStat bool
		cachedParent   bool
	)
	dropGen := s.imageLock.dropGeneration()
	if first {
		var parent string
		if cfg, ok := s.imageConfigFor(ctx, imageID); ok {
			if len(cfg.chains) > 0 {
				parent = cfg.chains[len(cfg.chains)-1]
			}
		} else {
			p, err := s.node.archiveImageParent(ctx, imageID)
			if err != nil {
				return "", false, nil
			}
			parent = p
		}
		if parent != "" {
			if s.verifiedRootFSParents.has(parent, dropGen) {
				cachedParent = true
			} else {
				// Overlap verifying the unpacked parent image snapshot and
				// checking whether mp-rootfs-<id> already exists in one RTT.
				type statRes struct {
					res *snapshots.StatSnapshotResponse
					err error
				}
				ownCh := make(chan statRes, 1)
				go func() {
					r, serr := s.node.snapshots.Stat(ctx, &snapshots.StatSnapshotRequest{
						Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(c.ID),
					})
					ownCh <- statRes{res: r, err: serr}
				}()
				_, parentErr := s.node.snapshots.Stat(ctx, &snapshots.StatSnapshotRequest{
					Snapshotter: dockerRootFSSnapshotter, Key: parent,
				})
				own := <-ownCh
				if parentErr != nil {
					return "", false, nil
				}
				s.verifiedRootFSParents.add(parent, dropGen)
				initialStatRes, initialStatErr, hasInitialStat = own.res, own.err, true
			}
		}
		root = dockerRootFS{Parent: parent}
	}

	bootID, err := readGuestBootID()
	if err != nil {
		return "", false, err
	}
	elideCommit := s.directRetainedRootFS.Load() == 1 && canElideRootFSPrepareCommit(c.dir())
	savePrepare := func(pending dockerRootFS) error {
		c.saveMu.Lock()
		defer c.saveMu.Unlock()
		s.mu.Lock()
		previous := c.RootFS
		c.RootFS = &pending
		snap, dir := c.dockerRecord.cloneForSave(), c.dir()
		s.mu.Unlock()
		var saveErr error
		if elideCommit {
			// On full-journal ext4 (fast_commit disabled) shared with
			// containerd's meta.db, write PrepareBootID atomically without an
			// extra dir fsync: the immediately-following snapshots.Prepare
			// bbolt fdatasync forces a full jbd2 commit strictly before the
			// snapshot can exist durably in containerd.
			_, saveErr = writeRecord(snap, dir, false)
		} else {
			saveErr = snap.saveIn(dir)
		}
		if saveErr != nil {
			s.mu.Lock()
			c.RootFS = previous
			s.mu.Unlock()
			return saveErr
		}
		if elideCommit {
			s.rootfsPrepareCommitsElided.Add(1)
		}
		return nil
	}
	if cachedParent {
		parentMissing, err := root.ensureFreshDirect(ctx, s.node.snapshots, c.ID, bootID, savePrepare)
		if parentMissing {
			// Parent snapshot vanished despite dropGen check: evict cache entry,
			// reset tentative RootFS record, and fall back to legacy CRI unpack.
			s.verifiedRootFSParents.delete(root.Parent)
			c.saveMu.Lock()
			s.mu.Lock()
			c.RootFS = nil
			snap, dir := c.dockerRecord.cloneForSave(), c.dir()
			s.mu.Unlock()
			_, _ = writeRecord(snap, dir, !elideCommit)
			c.saveMu.Unlock()
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
	} else {
		if err := root.ensureWithStat(ctx, s.node.snapshots, c.ID, bootID, first, savePrepare, initialStatRes, initialStatErr, hasInitialStat); err != nil {
			return "", false, err
		}
	}

	// Persist RootFS.Ready=true and Phase="starting" before
	// cri.CreateContainer / cri.StartContainer. When direct retained attach is
	// confirmed and containerd's meta.db shares the same full-journal ext4
	// device (fast_commit disabled), write the whole record atomically without
	// an extra dir fsync: cri.CreateContainer's immediately-following meta.db
	// fdatasync forces a full jbd2 commit strictly before cri.StartContainer
	// can execute any container code.
	c.saveMu.Lock()
	s.mu.Lock()
	previousRoot := c.RootFS
	c.RootFS = &dockerRootFS{Parent: root.Parent, Ready: true}
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	if elideCommit {
		_, err = writeRecord(snap, dir, false)
	} else {
		err = snap.saveIn(dir)
	}
	if err != nil {
		s.mu.Lock()
		c.RootFS = previousRoot
		s.mu.Unlock()
	}
	c.saveMu.Unlock()
	if err != nil {
		return "", false, fmt.Errorf("record writable rootfs: %w", err)
	}
	if elideCommit {
		s.rootfsPrepareCommitsElided.Add(1)
	}
	return dockerRootFSKey(c.ID), true, nil
}

// verifyDirectRetainedRootFS runs once per boot (while directRetainedRootFS == 0)
// to confirm whether containerd honored io.micropod.cri.snapshot-key and marked
// the CRI container with io.micropod.cri.snapshot-retained=true. If supported,
// it caches directRetainedRootFS=1 and applies any pending OCI spec edit in one
// Update; if unpatched containerd ignored the annotation, it caches -1 and
// seamlessly completes the legacy bindDockerRootFSWithOCI swap.
func (s *dockerEngine) verifyDirectRetainedRootFS(ctx context.Context, c *dockerContainer, pod ownedPod, id string, mutateOCI func(*containers.Container) error) (*dockerRootFSBinding, error) {
	nsCtx := dockerRootFSContext(ctx)
	bootID, err := readGuestBootID()
	if err != nil {
		return nil, err
	}
	binding := dockerRootFSBinding{DockerID: c.ID, JobID: pod.id, PodID: pod.pod, ContainerID: id, BootID: bootID}
	runtime, err := s.node.rootFSContainer(nsCtx, binding)
	if err != nil {
		return nil, fmt.Errorf("read CRI rootfs identity: %w", err)
	}
	if runtime.GetSnapshotKey() == dockerRootFSKey(c.ID) && runtime.GetLabels()[criRetainedSnapshotLabel] == "true" {
		s.directRetainedRootFS.Store(1)
		s.directRetainedStarts.Add(1)
		if mutateOCI != nil {
			if err := mutateOCI(runtime); err != nil {
				return nil, err
			}
			if _, err := s.node.containers.Update(nsCtx, &containers.UpdateContainerRequest{
				Container:  &containers.Container{ID: id, Spec: runtime.Spec},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"spec"}},
			}); err != nil {
				return nil, fmt.Errorf("install owned OCI spec: %w", err)
			}
		}
		return nil, nil
	}
	// Unpatched containerd ignored io.micropod.cri.snapshot-key and created a
	// scratch snapshot: switch to legacy bind/detach for this boot.
	s.directRetainedRootFS.Store(-1)
	return s.bindDockerRootFSWithOCI(ctx, c, pod, id, mutateOCI)
}

// recordDirectRetireFence records an acknowledged RootFSBinding if a direct
// retained container's pod cleanup failed transiently, fencing any second
// start or offline docker cp until docker rm or reboot cleans the pod up.
func (s *dockerEngine) recordDirectRetireFence(c *dockerContainer, pod ownedPod, criID string) {
	if criID == "" {
		return
	}
	bootID, err := readGuestBootID()
	if err != nil {
		return
	}
	fence := &dockerRootFSBinding{
		DockerID:           c.ID,
		JobID:              pod.id,
		PodID:              pod.pod,
		ContainerID:        criID,
		BootID:             bootID,
		AttachAcknowledged: true,
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	s.mu.Lock()
	prev := c.RootFSBinding
	c.RootFSBinding = fence
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	if err := snap.saveIn(dir); err != nil {
		s.mu.Lock()
		c.RootFSBinding = prev
		s.mu.Unlock()
	}
}

// CRI uses the live key both when it builds the task's mount request and
// when it removes a container. Restore the scratch key without disturbing the
// already mounted rootfs. The durable binding still fences another writer.
func (n node) detachDockerRootFS(ctx context.Context, b dockerRootFSBinding) error {
	ctx = dockerRootFSContext(ctx)
	runtime, err := n.rootFSContainer(ctx, b)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	switch runtime.GetSnapshotKey() {
	case b.ContainerID:
		return nil
	case dockerRootFSKey(b.DockerID):
		if runtime.GetLabels()[criRetainedSnapshotLabel] == "true" {
			return nil
		}
		return n.setSnapshotKey(ctx, b.ContainerID, b.ContainerID)
	default:
		return errors.New("refusing to change an unrelated CRI snapshot key")
	}
}

func (n node) verifyRootFSCleanup(ctx context.Context, b dockerRootFSBinding) error {
	_, err := n.containers.Get(dockerRootFSContext(ctx), &containers.GetContainerRequest{ID: b.ContainerID})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("CRI container remains after rootfs cleanup")
}

// saveRootFSBinding records binding as c's attachment: durably, or only
// whole (saveVisible) where a later durable save or the boot fence covers it.
func saveRootFSBinding(c *dockerContainer, binding *dockerRootFSBinding, durable bool) error {
	previous := c.RootFSBinding
	c.RootFSBinding = binding
	save := c.saveVisible
	if durable {
		save = c.save
	}
	if err := save(); err != nil {
		c.RootFSBinding = previous
		return err
	}
	return nil
}

func (n node) recoverDockerRootFSBinding(ctx context.Context, c *dockerContainer) error {
	b := c.RootFSBinding
	if b == nil {
		return nil
	}
	if b.BootID == "" {
		var err error
		b, err = n.recoverLegacyRootFSBinding(ctx, c, *b)
		if err != nil {
			return err
		}
	}
	if err := n.cleanupDockerRootFSBinding(ctx, *b, true); err != nil {
		return err
	}
	return saveRootFSBinding(c, nil, true)
}

func (n node) recoverLegacyRootFSBinding(ctx context.Context, c *dockerContainer, b dockerRootFSBinding) (*dockerRootFSBinding, error) {
	bootID, err := readGuestBootID()
	if err != nil {
		return nil, err
	}
	b.BootID = bootID
	runtime, err := n.rootFSContainer(dockerRootFSContext(ctx), b)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	// A missing container can't receive an update. The durable key or the
	// scratch reference proves that the legacy attachment already committed.
	if status.Code(err) == codes.NotFound || runtime.GetSnapshotKey() == dockerRootFSKey(b.DockerID) ||
		(runtime.GetSnapshotKey() == b.ContainerID && runtime.GetLabels()[scratchSnapshotReference] == b.ContainerID) {
		b.AttachAcknowledged = true
		return &b, nil
	}
	if runtime.GetSnapshotKey() != b.ContainerID {
		return nil, errors.New("refusing to change an unrelated CRI snapshot key")
	}
	if err := saveRootFSBinding(c, &b, true); err != nil {
		return nil, err
	}
	return nil, errUnconfirmedRootFSAttach
}

func (n node) cleanupDockerRootFSBinding(ctx context.Context, b dockerRootFSBinding, needsDetach bool) error {
	// A lost attach reply can leave a containerd Bolt write in flight. An
	// earlier scratch-key read cannot fence that write from CRI removal.
	if !b.AttachAcknowledged {
		bootID, err := readGuestBootID()
		if err != nil {
			return err
		}
		if err := b.checkCleanupBoot(bootID); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if needsDetach {
		if err := n.detachDockerRootFS(ctx, b); err != nil {
			return fmt.Errorf("detach writable rootfs before removing its pod: %w", err)
		}
	}
	if err := n.remove(ctx, b.JobID); err != nil {
		return err
	}
	return n.verifyRootFSCleanup(ctx, b)
}

// The job reaper runs before the Docker socket opens. Detach retained snapshots
// before it removes CRI pods, including a pod whose job directory was lost.
func (n node) recoverDockerRootFSBindings(ctx context.Context) error {
	dir := filepath.Join(engineRoot, "containers")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !fullContainerID.MatchString(entry.Name()) {
			continue
		}
		c, err := loadDockerRecord(dir, entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := n.recoverDockerRootFSBinding(ctx, c); err != nil {
			return fmt.Errorf("recover Docker container %s: %w", c.ID, err)
		}
	}
	return nil
}

func (s *dockerEngine) reclaimDockerRootFS(ctx context.Context, c *dockerContainer, retired string) error {
	_, err := s.reclaimDockerRootFSWithCommit(ctx, c, retired, nil)
	return err
}

func (s *dockerEngine) reclaimDockerRootFSWithCommit(ctx context.Context, c *dockerContainer, retired string, onCommit func(committed bool) error) (bool, error) {
	return s.reclaimDockerRootFSInternal(ctx, c, retired, onCommit, false)
}

func (s *dockerEngine) reclaimDockerRootFSWithCommitAsyncRetired(ctx context.Context, c *dockerContainer, retired string, onCommit func(committed bool) error) (bool, error) {
	return s.reclaimDockerRootFSInternal(ctx, c, retired, onCommit, true)
}

func (s *dockerEngine) reclaimDockerRootFSInternal(ctx context.Context, c *dockerContainer, retired string, onCommit func(committed bool) error, asyncRetired bool) (bool, error) {
	if c.RootFSBinding != nil {
		if onCommit != nil {
			_ = onCommit(false)
		}
		return false, errors.New("cannot reclaim an attached writable rootfs")
	}
	committed := false
	if root := c.RootFS; root != nil {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		var bootID string
		if !root.Ready {
			var err error
			bootID, err = readGuestBootID()
			if err != nil {
				if onCommit != nil {
					_ = onCommit(false)
				}
				return false, err
			}
		}
		savePrepare := func(pending dockerRootFS) error {
			record := c.dockerRecord
			record.RootFS = &pending
			return record.saveIn(retired)
		}
		var err error
		committed, err = root.removeWithCommit(dockerRootFSContext(ctx), s.node.snapshots, c.ID, bootID, savePrepare)
		if err != nil {
			if onCommit != nil {
				_ = onCommit(false)
			}
			return false, fmt.Errorf("remove writable rootfs: %w", err)
		}
	}
	if onCommit != nil {
		if err := onCommit(committed); err != nil {
			return committed, err
		}
	}
	if asyncRetired {
		// Containerd snapshot removal and onCommit durability have already
		// completed; unlink the isolated retired/ state and log directory off
		// the HTTP DELETE response path (boot recovery sweeps any leftover).
		go func() {
			_ = removeAllParallel(retired)
		}()
		return committed, nil
	}
	return committed, removeAllParallel(retired)
}
