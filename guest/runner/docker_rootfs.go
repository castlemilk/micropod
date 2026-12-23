package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const dockerRootFSSnapshotter = "overlayfs"
const dockerRootFSOwner = "io.micropod.docker.rootfs"
const snapshotGCRoot = "containerd.io/gc.root"
const scratchSnapshotReference = "containerd.io/gc.ref.snapshot." + dockerRootFSSnapshotter

// CRI CreateContainer annotation and container label honored by Micropod's
// patched containerd (0005-cri-existing-snapshot.patch) to attach an existing
// engine-owned writable snapshot directly without creating/deleting a
// throwaway scratch snapshot.
const criExistingSnapshotAnnotation = "io.micropod.cri.snapshot-key"
const criRetainedSnapshotLabel = "io.micropod.cri.snapshot-retained"

var fullContainerID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var bootIDPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

var errUnconfirmedRootFSAttach = errors.New("writable rootfs attachment was unconfirmed. Reboot the guest before cleanup")
var errUnconfirmedRootFSPrepare = errors.New("writable rootfs allocation is unconfirmed. Retry after the guest reboots")

// The initial intent is saved before Prepare. A missing ready layer must never
// be prepared again: it may have held data written by a previous process.
type dockerRootFS struct {
	Parent        string
	Ready         bool
	PrepareBootID string `json:",omitempty"`
	LegacyPrepare bool   `json:",omitempty"`
}

type dockerRootFSBinding struct {
	DockerID, JobID, PodID, ContainerID string
	BootID                              string `json:",omitempty"`
	AttachAcknowledged                  bool   `json:",omitempty"`
}

func (b dockerRootFSBinding) checkCleanupBoot(currentBoot string) error {
	if b.AttachAcknowledged {
		return nil
	}
	if !bootIDPattern.MatchString(b.BootID) || !bootIDPattern.MatchString(currentBoot) || b.BootID == currentBoot {
		return errUnconfirmedRootFSAttach
	}
	return nil
}

type dockerSnapshotClient interface {
	Stat(context.Context, *snapshots.StatSnapshotRequest, ...grpc.CallOption) (*snapshots.StatSnapshotResponse, error)
	Prepare(context.Context, *snapshots.PrepareSnapshotRequest, ...grpc.CallOption) (*snapshots.PrepareSnapshotResponse, error)
	Remove(context.Context, *snapshots.RemoveSnapshotRequest, ...grpc.CallOption) (*emptypb.Empty, error)
}

func dockerRootFSKey(id string) string { return "mp-rootfs-" + id }

func (r dockerRootFS) attestInfo(id string, res *snapshots.StatSnapshotResponse, err error) error {
	if err != nil {
		return err
	}
	key := dockerRootFSKey(id)
	info := res.GetInfo()
	if info.GetName() != key || info.GetKind() != snapshots.Kind_ACTIVE || info.GetParent() != r.Parent ||
		info.GetLabels()[dockerRootFSOwner] != id || info.GetLabels()[snapshotGCRoot] == "" {
		return errors.New("writable rootfs ownership or parent differs from its Docker record")
	}
	return nil
}

func (r dockerRootFS) attest(ctx context.Context, client dockerSnapshotClient, id string) error {
	if !fullContainerID.MatchString(id) {
		return errors.New("invalid writable rootfs owner")
	}
	res, err := client.Stat(ctx, &snapshots.StatSnapshotRequest{Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(id)})
	return r.attestInfo(id, res, err)
}

func (r dockerRootFS) fenceLegacyPrepare(bootID string, save func(dockerRootFS) error) error {
	if r.Ready {
		return nil
	}
	if !bootIDPattern.MatchString(bootID) {
		return errUnconfirmedRootFSPrepare
	}
	if r.PrepareBootID == "" {
		// Older callers could issue another Prepare after a lost reply.
		r.PrepareBootID = bootID
		r.LegacyPrepare = true
		if err := save(r); err != nil {
			return err
		}
	}
	if r.LegacyPrepare && r.PrepareBootID == bootID {
		return errUnconfirmedRootFSPrepare
	}
	return nil
}

func (r dockerRootFS) ensure(ctx context.Context, client dockerSnapshotClient, id, bootID string, first bool, save func(dockerRootFS) error) error {
	return r.ensureWithStat(ctx, client, id, bootID, first, save, nil, nil, false)
}

// ensureFreshDirect prepares a brand-new writable rootfs snapshot without a
// prior Stat(own) RPC when the container has never created a snapshot and the
// parent image layer is already verified. Returns (parentMissing=true, err) if
// containerd reports codes.NotFound so the caller can evict its parent cache
// and fall back cleanly.
func (r dockerRootFS) ensureFreshDirect(ctx context.Context, client dockerSnapshotClient, id, bootID string, save func(dockerRootFS) error) (parentMissing bool, err error) {
	if !fullContainerID.MatchString(id) {
		return false, errors.New("invalid writable rootfs owner")
	}
	if !bootIDPattern.MatchString(bootID) || r.PrepareBootID == bootID {
		return false, errUnconfirmedRootFSPrepare
	}
	r.PrepareBootID = bootID
	r.LegacyPrepare = false
	if err := save(r); err != nil {
		return false, fmt.Errorf("record writable rootfs allocation: %w", err)
	}
	_, err = client.Prepare(ctx, &snapshots.PrepareSnapshotRequest{
		Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(id), Parent: r.Parent,
		Labels: map[string]string{dockerRootFSOwner: id, snapshotGCRoot: time.Now().UTC().Format(time.RFC3339Nano)},
	})
	if err == nil {
		return false, nil
	}
	if status.Code(err) == codes.NotFound {
		return true, err
	}
	if status.Code(err) != codes.AlreadyExists {
		return false, fmt.Errorf("prepare writable rootfs: %w", err)
	}
	return false, r.attest(ctx, client, id)
}

func (r dockerRootFS) ensureWithStat(ctx context.Context, client dockerSnapshotClient, id, bootID string, first bool, save func(dockerRootFS) error, initialRes *snapshots.StatSnapshotResponse, initialErr error, hasInitial bool) error {
	if !first {
		if err := r.fenceLegacyPrepare(bootID, save); err != nil {
			return err
		}
	}
	var err error
	if hasInitial {
		if !fullContainerID.MatchString(id) {
			return errors.New("invalid writable rootfs owner")
		}
		err = r.attestInfo(id, initialRes, initialErr)
	} else {
		err = r.attest(ctx, client, id)
	}
	if status.Code(err) != codes.NotFound {
		return err
	}
	if r.Ready {
		return fmt.Errorf("recorded writable rootfs is missing: %w", err)
	}
	if !bootIDPattern.MatchString(bootID) || r.PrepareBootID == bootID {
		return errUnconfirmedRootFSPrepare
	}
	r.PrepareBootID = bootID
	r.LegacyPrepare = false
	if err := save(r); err != nil {
		return fmt.Errorf("record writable rootfs allocation: %w", err)
	}
	_, err = client.Prepare(ctx, &snapshots.PrepareSnapshotRequest{
		Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(id), Parent: r.Parent,
		Labels: map[string]string{dockerRootFSOwner: id, snapshotGCRoot: time.Now().UTC().Format(time.RFC3339Nano)},
	})
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("prepare writable rootfs: %w", err)
	}
	return r.attest(ctx, client, id)
}

func (r dockerRootFS) remove(ctx context.Context, client dockerSnapshotClient, id, bootID string, save func(dockerRootFS) error) error {
	_, err := r.removeWithCommit(ctx, client, id, bootID, save)
	return err
}

// removeWithCommit removes the writable rootfs snapshot and reports whether
// containerd actually committed a snapshot deletion in meta.db (fdatasync on
// the OS ext4 journal) versus finding the snapshot already absent.
func (r dockerRootFS) removeWithCommit(ctx context.Context, client dockerSnapshotClient, id, bootID string, save func(dockerRootFS) error) (committed bool, err error) {
	if err := r.fenceLegacyPrepare(bootID, save); err != nil {
		return false, err
	}
	if err := r.attest(ctx, client, id); status.Code(err) == codes.NotFound {
		if !r.Ready && r.PrepareBootID == bootID {
			return false, errUnconfirmedRootFSPrepare
		}
		return false, nil
	} else if err != nil {
		return false, err
	}
	_, err = client.Remove(ctx, &snapshots.RemoveSnapshotRequest{Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(id)})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
