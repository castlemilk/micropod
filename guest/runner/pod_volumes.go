package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Pod-owned emptyDir and atomic versioned projected-volume updates (#274).
//
// Supported volume types: "emptyDir" (Disk or Memory media) and "projected"
// (read-only ConfigMap/Secret projections resolved and authorized by the external
// control plane). CSI provisioning and persistent-disk attachment have separate ownership.
//
// Atomic projection & open-file / subPath contract (matching Kubernetes kubelet):
//   - Each projection version is materialized into a fresh `..v<N>-<nonce>` directory,
//     fsynced, and activated via atomic `os.Rename("..data_tmp", "..data")` symlink swap.
//   - Readers opening `<vol>/<key>` see a complete coherent version at all times; an
//     interrupted update leaves the previous `..data` target intact.
//   - An open file descriptor held across an update continues reading the previous
//     version's inode until closed and reopened.
//   - A `subPath` mount pins the resolved target file at mount time and does NOT receive
//     dynamic updates (`UpdatesPropagate: false`), matching Kubernetes `subPath` semantics.
//   - Secret/ConfigMap payload values are NEVER written to diagnostics, receipts, or
//     persisted volume metadata.

var (
	ErrUnsupportedVolumeType   = errors.New("unsupported pod volume type")
	ErrReadOnlyVolume          = errors.New("volume mount is read-only")
	ErrVolumeSizeLimitExceeded = errors.New("emptyDir size limit exceeded")
	ErrUIDGIDPolicyViolation   = errors.New("volume UID/GID violates node policy")
	ErrVolumeNotFound          = errors.New("pod volume not found")
)

type PodVolumeType string

const (
	PodVolumeEmptyDir  PodVolumeType = "emptyDir"
	PodVolumeProjected PodVolumeType = "projected"
)

func SupportedPodVolumeTypes() []string {
	return []string{string(PodVolumeEmptyDir), string(PodVolumeProjected)}
}

type EmptyDirMedium string

const (
	EmptyDirMediumDisk   EmptyDirMedium = "Disk"
	EmptyDirMediumMemory EmptyDirMedium = "Memory"
)

type PodVolumeUIDGIDPolicy struct {
	AllowRoot bool
	MinUID    uint32
	MaxUID    uint32
	MinGID    uint32
	MaxGID    uint32
}

func DefaultPodVolumeUIDGIDPolicy() PodVolumeUIDGIDPolicy {
	return PodVolumeUIDGIDPolicy{
		AllowRoot: true,
		MinUID:    0,
		MaxUID:    65534,
		MinGID:    0,
		MaxGID:    65534,
	}
}

func (p PodVolumeUIDGIDPolicy) Validate(uid, gid uint32) error {
	if !p.AllowRoot && (uid == 0 || gid == 0) {
		return fmt.Errorf("%w: root UID/GID (0) disallowed by node policy", ErrUIDGIDPolicyViolation)
	}
	if uid < p.MinUID || uid > p.MaxUID || gid < p.MinGID || gid > p.MaxGID {
		return fmt.Errorf("%w: uid=%d gid=%d outside allowed bounds", ErrUIDGIDPolicyViolation, uid, gid)
	}
	return nil
}

type EmptyDirSpec struct {
	Owner          string         `json:"owner"`
	PodUID         string         `json:"podUID"`
	PodName        string         `json:"podName"`
	VolumeName     string         `json:"volumeName"`
	Medium         EmptyDirMedium `json:"medium"`
	SizeLimitBytes int64          `json:"sizeLimitBytes"`
	UID            uint32         `json:"uid"`
	GID            uint32         `json:"gid"`
	DirMode        fs.FileMode    `json:"dirMode"`
}

type ProjectedFileItem struct {
	Path    string      // Relative path inside the projected volume (no "..")
	Content []byte      // Never persisted in metadata, receipts, or diagnostics!
	Mode    fs.FileMode // Defaults to 0o444 (or 0o400 for secrets)
}

type ProjectedVolumeSpec struct {
	Owner       string      `json:"owner"`
	PodUID      string      `json:"podUID"`
	PodName     string      `json:"podName"`
	VolumeName  string      `json:"volumeName"`
	SourceKind  string      `json:"sourceKind"` // "ConfigMap" or "Secret"
	UID         uint32      `json:"uid"`
	GID         uint32      `json:"gid"`
	DefaultMode fs.FileMode `json:"defaultMode"`
}

// PodVolumeMountBinding represents one container's authorized mount of a Pod volume.
type PodVolumeMountBinding struct {
	Owner            string         `json:"owner"`
	PodUID           string         `json:"podUID"`
	ContainerName    string         `json:"containerName"`
	VolumeName       string         `json:"volumeName"`
	VolumeType       PodVolumeType  `json:"volumeType"`
	Medium           EmptyDirMedium `json:"medium,omitempty"`
	HostPath         string         `json:"hostPath"`
	SubPath          string         `json:"subPath,omitempty"`
	ReadOnly         bool           `json:"readOnly"`
	UpdatesPropagate bool           `json:"updatesPropagate"`
	UID              uint32         `json:"uid"`
	GID              uint32         `json:"gid"`
}

// ProjectedPublishReceipt records non-secret version metadata after an atomic projection update.
type ProjectedPublishReceipt struct {
	Owner        string            `json:"owner"`
	PodUID       string            `json:"podUID"`
	VolumeName   string            `json:"volumeName"`
	Version      uint64            `json:"version"`
	KeyDigests   map[string]string `json:"keyDigests"` // path -> sha256 hex (never raw content)
	KeyModes     map[string]uint32 `json:"keyModes"`
	TotalBytes   int64             `json:"totalBytes"`
	PublishedAt  time.Time         `json:"publishedAt"`
	LastGoodPath string            `json:"lastGoodPath"`
}

type VolumeCleanupReceipt struct {
	Owner           string   `json:"owner"`
	PodUID          string   `json:"podUID"`
	VerifiedClean   bool     `json:"verifiedClean"`
	RemovedVolumes  []string `json:"removedVolumes,omitempty"`
	RemainingMounts []string `json:"remainingMounts,omitempty"`
	Error           string   `json:"error,omitempty"`
}

type EphemeralUsageReport struct {
	DiskBytes   int64 `json:"diskBytes"`
	MemoryBytes int64 `json:"memoryBytes"`
	TotalBytes  int64 `json:"totalBytes"`
}

// PodVolumeUnmounter abstracts OS mount teardown so lost unmount responses can be retried cleanly.
type PodVolumeUnmounter interface {
	Unmount(ctx context.Context, path string) error
}

type noopPodVolumeUnmounter struct{}

func (noopPodVolumeUnmounter) Unmount(context.Context, string) error { return nil }

type persistedPodVolume struct {
	Owner          string            `json:"owner"`
	PodUID         string            `json:"podUID"`
	PodName        string            `json:"podName"`
	VolumeName     string            `json:"volumeName"`
	Type           PodVolumeType     `json:"type"`
	Medium         EmptyDirMedium    `json:"medium,omitempty"`
	SourceKind     string            `json:"sourceKind,omitempty"`
	SizeLimitBytes int64             `json:"sizeLimitBytes,omitempty"`
	UID            uint32            `json:"uid"`
	GID            uint32            `json:"gid"`
	Mode           uint32            `json:"mode"`
	HostPath       string            `json:"hostPath"`
	Version        uint64            `json:"version,omitempty"`
	ActiveVersion  string            `json:"activeVersion,omitempty"`
	KeyDigests     map[string]string `json:"keyDigests,omitempty"` // digests only; zero secret payloads!
	Mounted        bool              `json:"mounted"`
}

type podVolumeDiskState struct {
	Schema  int                            `json:"schema"`
	Volumes map[string]*persistedPodVolume `json:"volumes"` // key: owner/podUID/volumeName
}

// PodVolumeManager manages Pod-owned emptyDir and atomic projected volumes with
// owner/PodUID isolation, size limits, file-mode/UID/GID policy, and restart-safe cleanup.
type PodVolumeManager struct {
	baseDir   string
	statePath string
	policy    PodVolumeUIDGIDPolicy
	unmounter PodVolumeUnmounter
	now       func() time.Time

	mu      sync.Mutex
	volumes map[string]*persistedPodVolume
}

func NewPodVolumeManager(baseDir string, policy PodVolumeUIDGIDPolicy, unmounter PodVolumeUnmounter) (*PodVolumeManager, error) {
	if strings.TrimSpace(baseDir) == "" {
		return nil, errors.New("baseDir is required")
	}
	if unmounter == nil {
		unmounter = noopPodVolumeUnmounter{}
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create volume baseDir: %w", err)
	}
	m := &PodVolumeManager{
		baseDir:   baseDir,
		statePath: filepath.Join(baseDir, "pod-volumes-meta.json"),
		policy:    policy,
		unmounter: unmounter,
		now:       func() time.Time { return time.Now().UTC() },
		volumes:   make(map[string]*persistedPodVolume),
	}
	if err := m.loadStateLocked(); err != nil {
		return nil, err
	}
	return m, nil
}

func podVolumeKey(owner, podUID, volumeName string) string {
	return owner + "/" + podUID + "/" + volumeName
}

func validateVolumeComponent(val, label string) error {
	if strings.TrimSpace(val) == "" || strings.Contains(val, "/") || strings.Contains(val, "..") || strings.ContainsRune(val, 0) {
		return fmt.Errorf("invalid %s %q", label, val)
	}
	return nil
}

func validateSafeRelPath(rel string) (string, error) {
	if strings.TrimSpace(rel) == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe relative path %q", rel)
	}
	return clean, nil
}

// ValidateVolumeType verifies that requestedType is explicitly supported by this node runner.
func ValidateVolumeType(requestedType string) error {
	switch PodVolumeType(requestedType) {
	case PodVolumeEmptyDir, PodVolumeProjected:
		return nil
	default:
		return fmt.Errorf("%w: %q (supported: %s)", ErrUnsupportedVolumeType, requestedType, strings.Join(SupportedPodVolumeTypes(), ", "))
	}
}

// CreateEmptyDir provisions a Pod-owned emptyDir scoped strictly to (Owner, PodUID, VolumeName).
func (m *PodVolumeManager) CreateEmptyDir(spec EmptyDirSpec) (string, error) {
	if err := validateVolumeComponent(spec.Owner, "owner"); err != nil {
		return "", err
	}
	if err := validateVolumeComponent(spec.PodUID, "podUID"); err != nil {
		return "", err
	}
	if err := validateVolumeComponent(spec.VolumeName, "volumeName"); err != nil {
		return "", err
	}
	if err := m.policy.Validate(spec.UID, spec.GID); err != nil {
		return "", err
	}
	if spec.Medium == "" {
		spec.Medium = EmptyDirMediumDisk
	}
	if spec.Medium != EmptyDirMediumDisk && spec.Medium != EmptyDirMediumMemory {
		return "", fmt.Errorf("unsupported emptyDir medium %q (expected Disk or Memory)", spec.Medium)
	}
	if spec.DirMode == 0 {
		spec.DirMode = 0o750
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	key := podVolumeKey(spec.Owner, spec.PodUID, spec.VolumeName)
	if existing, ok := m.volumes[key]; ok {
		return existing.HostPath, nil
	}
	mediumDir := strings.ToLower(string(spec.Medium))
	volDir := filepath.Join(m.baseDir, "owners", spec.Owner, "pods", spec.PodUID, "emptydir-"+mediumDir, spec.VolumeName)
	if err := os.MkdirAll(volDir, spec.DirMode); err != nil {
		return "", err
	}
	_ = os.Chmod(volDir, spec.DirMode)

	m.volumes[key] = &persistedPodVolume{
		Owner:          spec.Owner,
		PodUID:         spec.PodUID,
		PodName:        spec.PodName,
		VolumeName:     spec.VolumeName,
		Type:           PodVolumeEmptyDir,
		Medium:         spec.Medium,
		SizeLimitBytes: spec.SizeLimitBytes,
		UID:            spec.UID,
		GID:            spec.GID,
		Mode:           uint32(spec.DirMode & 0o777),
		HostPath:       volDir,
		Mounted:        true,
	}
	if err := m.persistStateLocked(); err != nil {
		return "", err
	}
	return volDir, nil
}

// CreateProjectedVolume initializes a Pod-owned read-only projected volume directory.
func (m *PodVolumeManager) CreateProjectedVolume(spec ProjectedVolumeSpec) (string, error) {
	if err := validateVolumeComponent(spec.Owner, "owner"); err != nil {
		return "", err
	}
	if err := validateVolumeComponent(spec.PodUID, "podUID"); err != nil {
		return "", err
	}
	if err := validateVolumeComponent(spec.VolumeName, "volumeName"); err != nil {
		return "", err
	}
	if err := m.policy.Validate(spec.UID, spec.GID); err != nil {
		return "", err
	}
	if spec.DefaultMode == 0 {
		if strings.EqualFold(spec.SourceKind, "Secret") {
			spec.DefaultMode = 0o400
		} else {
			spec.DefaultMode = 0o444
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	key := podVolumeKey(spec.Owner, spec.PodUID, spec.VolumeName)
	if existing, ok := m.volumes[key]; ok {
		return existing.HostPath, nil
	}
	volDir := filepath.Join(m.baseDir, "owners", spec.Owner, "pods", spec.PodUID, "projected", spec.VolumeName)
	if err := os.MkdirAll(volDir, 0o750); err != nil {
		return "", err
	}
	m.volumes[key] = &persistedPodVolume{
		Owner:      spec.Owner,
		PodUID:     spec.PodUID,
		PodName:    spec.PodName,
		VolumeName: spec.VolumeName,
		Type:       PodVolumeProjected,
		Medium:     EmptyDirMediumMemory,
		SourceKind: spec.SourceKind,
		UID:        spec.UID,
		GID:        spec.GID,
		Mode:       uint32(spec.DefaultMode & 0o777),
		HostPath:   volDir,
		Mounted:    true,
	}
	if err := m.persistStateLocked(); err != nil {
		return "", err
	}
	return volDir, nil
}

// PublishProjectedVersion atomically publishes a complete ConfigMap or Secret projection
// using Kubernetes' `..data` symlink-swap protocol. An interrupted update (beforeSwap error)
// cleans up its staging directory and leaves the previous version intact.
func (m *PodVolumeManager) PublishProjectedVersion(
	owner, podUID, volumeName string,
	items []ProjectedFileItem,
	beforeSwap func() error,
) (ProjectedPublishReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	vol, ok := m.volumes[podVolumeKey(owner, podUID, volumeName)]
	if !ok {
		return ProjectedPublishReceipt{}, ErrVolumeNotFound
	}
	if vol.Owner != owner {
		return ProjectedPublishReceipt{}, ErrUnauthorizedOwner
	}
	if vol.Type != PodVolumeProjected {
		return ProjectedPublishReceipt{}, fmt.Errorf("volume %q is %s, not projected", volumeName, vol.Type)
	}

	nextVersion := vol.Version + 1
	verName := fmt.Sprintf("..v%d-%d", nextVersion, m.now().UnixNano())
	verDir := filepath.Join(vol.HostPath, verName)
	if err := os.MkdirAll(verDir, 0o750); err != nil {
		return ProjectedPublishReceipt{}, err
	}

	digests := make(map[string]string, len(items))
	modes := make(map[string]uint32, len(items))
	var totalBytes int64
	topEntries := make([]string, 0, len(items))

	cleanupStaging := func() {
		_ = os.RemoveAll(verDir)
		_ = os.Remove(filepath.Join(vol.HostPath, "..data_tmp"))
	}

	for _, item := range items {
		rel, err := validateSafeRelPath(item.Path)
		if err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		mode := item.Mode
		if mode == 0 {
			mode = fs.FileMode(vol.Mode)
		}
		mode &= 0o777
		if mode == 0 {
			mode = 0o400
		}

		dst := filepath.Join(verDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		if _, err := f.Write(item.Content); err != nil {
			_ = f.Close()
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		if err := f.Close(); err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		if err := os.Chmod(dst, mode); err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		sum := sha256.Sum256(item.Content)
		digests[rel] = hex.EncodeToString(sum[:])
		modes[rel] = uint32(mode)
		totalBytes += int64(len(item.Content))

		firstComp := strings.Split(rel, string(filepath.Separator))[0]
		if !slices.Contains(topEntries, firstComp) {
			topEntries = append(topEntries, firstComp)
		}
	}

	// Create any missing top-level symlinks (<vol>/<entry> -> ..data/<entry>) without
	// disturbing existing symlinks already pointing to ..data/<entry>.
	for _, entry := range topEntries {
		linkPath := filepath.Join(vol.HostPath, entry)
		wantTarget := filepath.Join("..data", entry)
		if existingTarget, err := os.Readlink(linkPath); err == nil && existingTarget == wantTarget {
			continue
		}
		tmpLink := filepath.Join(vol.HostPath, "."+entry+".linktmp")
		_ = os.Remove(tmpLink)
		if err := os.Symlink(wantTarget, tmpLink); err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
		if err := os.Rename(tmpLink, linkPath); err != nil {
			_ = os.Remove(tmpLink)
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
	}

	if beforeSwap != nil {
		if err := beforeSwap(); err != nil {
			cleanupStaging()
			return ProjectedPublishReceipt{}, err
		}
	}

	// Atomic `..data` symlink swap: readers never observe a half-published version!
	tmpDataLink := filepath.Join(vol.HostPath, "..data_tmp")
	dataLink := filepath.Join(vol.HostPath, "..data")
	_ = os.Remove(tmpDataLink)
	if err := os.Symlink(verName, tmpDataLink); err != nil {
		cleanupStaging()
		return ProjectedPublishReceipt{}, err
	}
	if err := os.Rename(tmpDataLink, dataLink); err != nil {
		cleanupStaging()
		return ProjectedPublishReceipt{}, err
	}

	// Remove stale top-level symlinks that are no longer in this projection version.
	if dirEntries, err := os.ReadDir(vol.HostPath); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, "..") || strings.HasPrefix(name, ".") {
				continue
			}
			if !slices.Contains(topEntries, name) {
				_ = os.Remove(filepath.Join(vol.HostPath, name))
			}
		}
	}

	prevVer := vol.ActiveVersion
	vol.Version = nextVersion
	vol.ActiveVersion = verName
	vol.KeyDigests = digests
	if err := m.persistStateLocked(); err != nil {
		return ProjectedPublishReceipt{}, err
	}
	// Remove obsolete version directories older than prevVer (retaining prevVer across the
	// immediate swap window prevents ENOENT for readers mid-traversal on ..data, and all
	// directories are removed on Pod deletion).
	if dirEntries, err := os.ReadDir(vol.HostPath); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, "..v") && name != verName && name != prevVer {
				_ = os.RemoveAll(filepath.Join(vol.HostPath, name))
			}
		}
	}

	return ProjectedPublishReceipt{
		Owner:        owner,
		PodUID:       podUID,
		VolumeName:   volumeName,
		Version:      nextVersion,
		KeyDigests:   digests,
		KeyModes:     modes,
		TotalBytes:   totalBytes,
		PublishedAt:  m.now(),
		LastGoodPath: verDir,
	}, nil
}

// BindForContainer authorizes and returns a container mount binding with independent RO/RW
// settings and explicit `subPath` propagation semantics.
func (m *PodVolumeManager) BindForContainer(
	owner, podUID, containerName, volumeName string,
	readOnly bool,
	subPath string,
) (PodVolumeMountBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	vol, ok := m.volumes[podVolumeKey(owner, podUID, volumeName)]
	if !ok {
		// Check whether volume exists under a different owner for clear auth error.
		for _, v := range m.volumes {
			if v.PodUID == podUID && v.VolumeName == volumeName && v.Owner != owner {
				return PodVolumeMountBinding{}, ErrUnauthorizedOwner
			}
		}
		return PodVolumeMountBinding{}, ErrVolumeNotFound
	}
	if vol.Owner != owner {
		return PodVolumeMountBinding{}, ErrUnauthorizedOwner
	}

	effectiveRO := readOnly || vol.Type == PodVolumeProjected
	hostPath := vol.HostPath
	updatesPropagate := vol.Type == PodVolumeProjected

	if subPath != "" {
		cleanSub, err := validateSafeRelPath(subPath)
		if err != nil {
			return PodVolumeMountBinding{}, err
		}
		// Match Kubernetes subPath contract: pin resolved path at mount time; dynamic updates do NOT propagate!
		candidate := filepath.Join(vol.HostPath, cleanSub)
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			hostPath = resolved
		} else {
			hostPath = candidate
		}
		updatesPropagate = false
	}

	return PodVolumeMountBinding{
		Owner:            owner,
		PodUID:           podUID,
		ContainerName:    containerName,
		VolumeName:       volumeName,
		VolumeType:       vol.Type,
		Medium:           vol.Medium,
		HostPath:         hostPath,
		SubPath:          subPath,
		ReadOnly:         effectiveRO,
		UpdatesPropagate: updatesPropagate,
		UID:              vol.UID,
		GID:              vol.GID,
	}, nil
}

// WriteEmptyDirFile writes to an emptyDir via a container binding, enforcing ReadOnly,
// SizeLimitBytes, safe relative paths, and requested POSIX file mode.
func (m *PodVolumeManager) WriteEmptyDirFile(
	binding PodVolumeMountBinding,
	relPath string,
	data []byte,
	mode fs.FileMode,
) error {
	if binding.ReadOnly {
		return fmt.Errorf("%w: container %q mounted %q read-only", ErrReadOnlyVolume, binding.ContainerName, binding.VolumeName)
	}
	if binding.VolumeType != PodVolumeEmptyDir {
		return fmt.Errorf("%w: %s volumes are read-only", ErrReadOnlyVolume, binding.VolumeType)
	}
	cleanRel, err := validateSafeRelPath(relPath)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	vol, ok := m.volumes[podVolumeKey(binding.Owner, binding.PodUID, binding.VolumeName)]
	if !ok {
		return ErrVolumeNotFound
	}
	if vol.Owner != binding.Owner {
		return ErrUnauthorizedOwner
	}

	dst := filepath.Join(vol.HostPath, cleanRel)
	if vol.SizeLimitBytes > 0 {
		currentBytes := directorySizeBytes(vol.HostPath)
		var existingFileBytes int64
		if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() {
			existingFileBytes = info.Size()
		}
		if currentBytes-existingFileBytes+int64(len(data)) > vol.SizeLimitBytes {
			return fmt.Errorf("%w: volume %q limit %d bytes", ErrVolumeSizeLimitExceeded, vol.VolumeName, vol.SizeLimitBytes)
		}
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o640
	}
	if err := os.WriteFile(dst, data, mode&0o777); err != nil {
		return err
	}
	return os.Chmod(dst, mode&0o777)
}

// EphemeralUsage computes live Disk and Memory ephemeral byte usage for owner (or all owners if "").
func (m *PodVolumeManager) EphemeralUsage(owner string) EphemeralUsageReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rep EphemeralUsageReport
	for _, vol := range m.volumes {
		if owner != "" && vol.Owner != owner {
			continue
		}
		sz := directorySizeBytes(vol.HostPath)
		if vol.Medium == EmptyDirMediumMemory {
			rep.MemoryBytes += sz
		} else {
			rep.DiskBytes += sz
		}
	}
	rep.TotalBytes = rep.DiskBytes + rep.MemoryBytes
	return rep
}

// DeletePodVolumes unmounts and removes all volumes belonging to (owner, podUID).
// Safe to retry after a lost unmount response or worker restart; reports VerifiedClean=true
// ONLY when every mount and directory is confirmed gone.
func (m *PodVolumeManager) DeletePodVolumes(ctx context.Context, owner, podUID string) VolumeCleanupReceipt {
	m.mu.Lock()
	defer m.mu.Unlock()

	var targets []*persistedPodVolume
	for _, vol := range m.volumes {
		if vol.Owner == owner && vol.PodUID == podUID {
			targets = append(targets, vol)
		}
	}
	slices.SortFunc(targets, func(a, b *persistedPodVolume) int {
		return strings.Compare(a.VolumeName, b.VolumeName)
	})

	receipt := VolumeCleanupReceipt{
		Owner:  owner,
		PodUID: podUID,
	}
	var firstErr error
	for _, vol := range targets {
		if vol.Mounted {
			if err := m.unmounter.Unmount(ctx, vol.HostPath); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				receipt.RemainingMounts = append(receipt.RemainingMounts, vol.HostPath)
				continue
			}
			vol.Mounted = false
		}
		if err := os.RemoveAll(vol.HostPath); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			receipt.RemainingMounts = append(receipt.RemainingMounts, vol.HostPath)
			continue
		}
		delete(m.volumes, podVolumeKey(vol.Owner, vol.PodUID, vol.VolumeName))
		receipt.RemovedVolumes = append(receipt.RemovedVolumes, vol.VolumeName)
	}
	_ = m.persistStateLocked()

	if len(receipt.RemainingMounts) == 0 && firstErr == nil {
		// Clean empty pod parent dir cleanly.
		_ = os.RemoveAll(filepath.Join(m.baseDir, "owners", owner, "pods", podUID))
		receipt.VerifiedClean = true
	} else if firstErr != nil {
		receipt.Error = firstErr.Error()
	}
	return receipt
}

func directorySizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func (m *PodVolumeManager) loadStateLocked() error {
	raw, err := os.ReadFile(m.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var disk podVolumeDiskState
	if err := json.Unmarshal(raw, &disk); err != nil {
		return err
	}
	if disk.Volumes != nil {
		m.volumes = disk.Volumes
	}
	return nil
}

func (m *PodVolumeManager) persistStateLocked() error {
	disk := podVolumeDiskState{
		Schema:  1,
		Volumes: m.volumes,
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath)
}
