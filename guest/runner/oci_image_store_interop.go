package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ImageStoreEngine identifies the authoritative image-store owner for a runtime profile.
type ImageStoreEngine string

const (
	ImageStoreAppleOCI   ImageStoreEngine = "apple-oci"
	ImageStoreHVFDocker  ImageStoreEngine = "hvf-docker"
	ImageStoreKubernetes ImageStoreEngine = "k8s-containerd"
	ImageStoreNerdctl    ImageStoreEngine = "nerdctl"
)

// StoreNamespaceOwnership defines the authoritative store, namespace, and GC ownership boundary.
type StoreNamespaceOwnership struct {
	Engine              ImageStoreEngine `json:"engine"`
	Namespace           string           `json:"namespace"`
	RootDir             string           `json:"rootDir"`
	RefcountOwner       string           `json:"refcountOwner"`
	AllowPhysicalDedupe bool             `json:"allowPhysicalDedupe"`
	CrossNamespaceACL   string           `json:"crossNamespaceACL"` // "deny-implicit-sharing"
}

// DefaultImageStoreOwnershipMatrix returns Micropod's authoritative namespace & refcount ownership table.
func DefaultImageStoreOwnershipMatrix() []StoreNamespaceOwnership {
	return []StoreNamespaceOwnership{
		{Engine: ImageStoreAppleOCI, Namespace: "apple", RootDir: "~/Library/Application Support/com.apple.container", RefcountOwner: "apple-container-apiserver", AllowPhysicalDedupe: false, CrossNamespaceACL: "deny-implicit-sharing"},
		{Engine: ImageStoreHVFDocker, Namespace: "moby", RootDir: "/var/lib/containerd/io.containerd.content.v1.content", RefcountOwner: "micropod-hvf-containerd", AllowPhysicalDedupe: true, CrossNamespaceACL: "deny-implicit-sharing"},
		{Engine: ImageStoreKubernetes, Namespace: "k8s.io", RootDir: "/var/lib/containerd/io.containerd.content.v1.content", RefcountOwner: "micropod-k8s-cri", AllowPhysicalDedupe: true, CrossNamespaceACL: "deny-implicit-sharing"},
		{Engine: ImageStoreNerdctl, Namespace: "default", RootDir: "/var/lib/containerd/io.containerd.content.v1.content", RefcountOwner: "micropod-nerdctl-profile", AllowPhysicalDedupe: true, CrossNamespaceACL: "deny-implicit-sharing"},
	}
}

// OCIDescriptor represents a content-addressed OCI blob/manifest/attestation descriptor.
type OCIDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *OCIPlatform      `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// OCIPlatform identifies an image target OS and CPU architecture.
type OCIPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// OCIImageManifest represents an OCI image manifest with config, layers, and optional attestations.
type OCIImageManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        OCIDescriptor     `json:"config"`
	Layers        []OCIDescriptor   `json:"layers"`
	Attestations  []OCIDescriptor   `json:"attestations,omitempty"` // SBOM + provenance
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// OCIImageIndex models a multi-platform OCI image index referencing platform manifests & attestations.
type OCIImageIndex struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Manifests     []OCIDescriptor   `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// StoreAllocationMetrics separates logical, duplicate, unpack, clone, and reclaimed costs cleanly.
type StoreAllocationMetrics struct {
	LogicalBytes   int64 `json:"logicalBytes"`
	PhysicalBytes  int64 `json:"physicalBytes"`
	DuplicateBytes int64 `json:"duplicateBytes"`
	UnpackCostNs   int64 `json:"unpackCostNs"`
	CloneCostNs    int64 `json:"cloneCostNs"`
	ReclaimedBytes int64 `json:"reclaimedBytes"`
}

// MigrationCheckpoint records resumable migration progress without deleting the source store.
type MigrationCheckpoint struct {
	SourceEngine     ImageStoreEngine `json:"sourceEngine"`
	DestEngine       ImageStoreEngine `json:"destEngine"`
	ImageRef         string           `json:"imageRef"`
	ExpectedDigest   string           `json:"expectedDigest"`
	TransferredBlobs []string         `json:"transferredBlobs"`
	VerifiedComplete bool             `json:"verifiedComplete"`
	SourcePreserved  bool             `json:"sourcePreserved"`
}

// StageFaultMode injects publication faults to verify incomplete objects never publish.
type StageFaultMode string

const (
	StageFaultNone        StageFaultMode = ""
	StageFaultDiskFull    StageFaultMode = "disk-full"
	StageFaultCorruption  StageFaultMode = "corruption"
	StageFaultInterrupted StageFaultMode = "interrupted"
)

// OCIContentImageStore is a thread-safe content-addressed OCI image store supporting multi-platform
// indexes, SBOM/provenance preservation, OCI archive round-trips, lease-pinned GC, and migration.
type OCIContentImageStore struct {
	mu         sync.Mutex
	ownership  StoreNamespaceOwnership
	blobs      map[string][]byte          // sha256:... -> raw bytes
	blobOwners map[string]map[string]bool // digest -> set of namespace/provenance owners
	tags       map[string]string          // tag -> root manifest or index digest
	leases     map[string]map[string]bool // leaseID -> pinned root digests
	metrics    StoreAllocationMetrics
}

// NewOCIContentImageStore creates an isolated content-addressed OCI store for the given owner.
func NewOCIContentImageStore(ownership StoreNamespaceOwnership) *OCIContentImageStore {
	return &OCIContentImageStore{
		ownership:  ownership,
		blobs:      make(map[string][]byte),
		blobOwners: make(map[string]map[string]bool),
		tags:       make(map[string]string),
		leases:     make(map[string]map[string]bool),
	}
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// PutBlob stores a content blob after verifying expectedDigest (if provided) and provenance.
func (s *OCIContentImageStore) PutBlob(data []byte, expectedDigest string, provenanceOwner string) (OCIDescriptor, error) {
	actual := sha256Digest(data)
	if expectedDigest != "" && actual != expectedDigest {
		return OCIDescriptor{}, fmt.Errorf("digest mismatch: got %s, want %s", actual, expectedDigest)
	}
	if provenanceOwner == "" {
		provenanceOwner = s.ownership.Namespace
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics.LogicalBytes += int64(len(data))
	if _, exists := s.blobs[actual]; exists {
		if s.ownership.AllowPhysicalDedupe && s.blobOwners[actual][provenanceOwner] {
			s.metrics.DuplicateBytes += int64(len(data))
		} else {
			// Physical dedup remains subordinate to provenance/access control.
			s.metrics.PhysicalBytes += int64(len(data))
		}
		if s.blobOwners[actual] == nil {
			s.blobOwners[actual] = make(map[string]bool)
		}
		s.blobOwners[actual][provenanceOwner] = true
	} else {
		s.blobs[actual] = slices.Clone(data)
		s.blobOwners[actual] = map[string]bool{provenanceOwner: true}
		s.metrics.PhysicalBytes += int64(len(data))
	}
	return OCIDescriptor{
		MediaType: "application/octet-stream",
		Digest:    actual,
		Size:      int64(len(data)),
	}, nil
}

// GetBlob retrieves and re-verifies blob integrity by immutable digest.
func (s *OCIContentImageStore) GetBlob(digest string) ([]byte, error) {
	s.mu.Lock()
	raw, ok := s.blobs[digest]
	if ok {
		raw = slices.Clone(raw)
	}
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("blob %s not found", digest)
	}
	if got := sha256Digest(raw); got != digest {
		return nil, fmt.Errorf("corrupt blob %s: recomputed %s", digest, got)
	}
	return raw, nil
}

// PublishManifestAtomically stages config, layers, attestations, and manifest, refusing publication
// on any missing/corrupt blob or injected disk-full/interruption fault.
func (s *OCIContentImageStore) PublishManifestAtomically(
	tag string,
	manifest OCIImageManifest,
	blobs map[string][]byte,
	fault StageFaultMode,
) (OCIDescriptor, error) {
	start := time.Now()
	if fault == StageFaultDiskFull {
		return OCIDescriptor{}, errors.New("ENOSPC: disk full during staged image publication")
	}
	if fault == StageFaultInterrupted {
		return OCIDescriptor{}, errors.New("interrupted before atomic manifest commit")
	}

	required := []OCIDescriptor{manifest.Config}
	required = append(required, manifest.Layers...)
	required = append(required, manifest.Attestations...)

	// Verify every referenced blob BEFORE mutating the store (atomic publication barrier).
	for _, desc := range required {
		data, ok := blobs[desc.Digest]
		if !ok {
			if _, existingErr := s.GetBlob(desc.Digest); existingErr != nil {
				return OCIDescriptor{}, fmt.Errorf("missing referenced blob %s", desc.Digest)
			}
			continue
		}
		if fault == StageFaultCorruption {
			data = append(slices.Clone(data), 0xFF)
		}
		if got := sha256Digest(data); got != desc.Digest {
			return OCIDescriptor{}, fmt.Errorf("corrupt staged blob %s: actual %s", desc.Digest, got)
		}
	}

	// Commit verified blobs & manifest.
	for _, desc := range required {
		if data, ok := blobs[desc.Digest]; ok {
			if _, err := s.PutBlob(data, desc.Digest, s.ownership.Namespace); err != nil {
				return OCIDescriptor{}, err
			}
		}
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return OCIDescriptor{}, err
	}
	mDesc, err := s.PutBlob(manifestBytes, "", s.ownership.Namespace)
	if err != nil {
		return OCIDescriptor{}, err
	}
	mDesc.MediaType = manifest.MediaType

	s.mu.Lock()
	if tag != "" {
		s.tags[tag] = mDesc.Digest
	}
	s.metrics.UnpackCostNs += time.Since(start).Nanoseconds()
	s.mu.Unlock()
	return mDesc, nil
}

// PublishIndexAtomically publishes a multi-platform OCI index referencing verified manifests & attestations.
func (s *OCIContentImageStore) PublishIndexAtomically(tag string, index OCIImageIndex) (OCIDescriptor, error) {
	for _, m := range index.Manifests {
		if _, err := s.GetBlob(m.Digest); err != nil {
			return OCIDescriptor{}, fmt.Errorf("index references missing manifest %s: %w", m.Digest, err)
		}
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return OCIDescriptor{}, err
	}
	desc, err := s.PutBlob(raw, "", s.ownership.Namespace)
	if err != nil {
		return OCIDescriptor{}, err
	}
	desc.MediaType = index.MediaType

	s.mu.Lock()
	if tag != "" {
		s.tags[tag] = desc.Digest
	}
	s.mu.Unlock()
	return desc, nil
}

// ResolveByDigestAndPlatform resolves an immutable index or manifest digest to a concrete platform
// manifest and returns all preserved SBOM/provenance attestation descriptors.
// Stale tags are NEVER consulted when resolving by digest.
func (s *OCIContentImageStore) ResolveByDigestAndPlatform(
	rootDigest string,
	targetOS, targetArch string,
) (OCIImageManifest, OCIDescriptor, []OCIDescriptor, error) {
	raw, err := s.GetBlob(rootDigest)
	if err != nil {
		return OCIImageManifest{}, OCIDescriptor{}, nil, err
	}
	var idx OCIImageIndex
	if err := json.Unmarshal(raw, &idx); err == nil && len(idx.Manifests) > 0 {
		var matched *OCIDescriptor
		var indexAttestations []OCIDescriptor
		for i := range idx.Manifests {
			m := idx.Manifests[i]
			if m.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
				indexAttestations = append(indexAttestations, m)
				continue
			}
			if m.Platform != nil && m.Platform.OS == targetOS && m.Platform.Architecture == targetArch {
				cp := m
				matched = &cp
			}
		}
		if matched == nil {
			return OCIImageManifest{}, OCIDescriptor{}, nil, fmt.Errorf("no manifest matching %s/%s in index %s", targetOS, targetArch, rootDigest)
		}
		mRaw, err := s.GetBlob(matched.Digest)
		if err != nil {
			return OCIImageManifest{}, OCIDescriptor{}, nil, err
		}
		var man OCIImageManifest
		if err := json.Unmarshal(mRaw, &man); err != nil {
			return OCIImageManifest{}, OCIDescriptor{}, nil, err
		}
		allAtt := append(slices.Clone(man.Attestations), indexAttestations...)
		return man, *matched, allAtt, nil
	}

	var man OCIImageManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return OCIImageManifest{}, OCIDescriptor{}, nil, err
	}
	return man, OCIDescriptor{MediaType: man.MediaType, Digest: rootDigest, Size: int64(len(raw))}, slices.Clone(man.Attestations), nil
}

// ResolveTag returns the current digest for tag, failing if missing.
func (s *OCIContentImageStore) ResolveTag(tag string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.tags[tag]
	if !ok {
		return "", fmt.Errorf("tag %q not found", tag)
	}
	return d, nil
}

// DeleteTag removes a tag reference without deleting blobs pinned by leases or other tags.
func (s *OCIContentImageStore) DeleteTag(tag string) {
	s.mu.Lock()
	delete(s.tags, tag)
	s.mu.Unlock()
}

// PinLease pins a root digest (for snapshot preparation, active run, or build output) against GC.
func (s *OCIContentImageStore) PinLease(leaseID, rootDigest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leases[leaseID] == nil {
		s.leases[leaseID] = make(map[string]bool)
	}
	s.leases[leaseID][rootDigest] = true
}

// UnpinLease releases a GC lease.
func (s *OCIContentImageStore) UnpinLease(leaseID string) {
	s.mu.Lock()
	delete(s.leases, leaseID)
	s.mu.Unlock()
}

// PruneUnreferenced removes blobs not reachable from any live tag or active lease, returning
// how many blobs and bytes were reclaimed while strictly retaining all live parents and outputs.
func (s *OCIContentImageStore) PruneUnreferenced() (removedBlobs int, reclaimedBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	reachable := make(map[string]bool)
	var mark func(digest string)
	mark = func(digest string) {
		if reachable[digest] {
			return
		}
		raw, ok := s.blobs[digest]
		if !ok {
			return
		}
		reachable[digest] = true
		var idx OCIImageIndex
		if json.Unmarshal(raw, &idx) == nil && len(idx.Manifests) > 0 {
			for _, m := range idx.Manifests {
				mark(m.Digest)
			}
			return
		}
		var man OCIImageManifest
		if json.Unmarshal(raw, &man) == nil && man.Config.Digest != "" {
			mark(man.Config.Digest)
			for _, l := range man.Layers {
				mark(l.Digest)
			}
			for _, a := range man.Attestations {
				mark(a.Digest)
			}
		}
	}

	for _, d := range s.tags {
		mark(d)
	}
	for _, pinned := range s.leases {
		for d := range pinned {
			mark(d)
		}
	}

	for digest, data := range s.blobs {
		if !reachable[digest] {
			reclaimedBytes += int64(len(data))
			removedBlobs++
			delete(s.blobs, digest)
			delete(s.blobOwners, digest)
		}
	}
	s.metrics.ReclaimedBytes += reclaimedBytes
	s.metrics.PhysicalBytes -= reclaimedBytes
	if s.metrics.PhysicalBytes < 0 {
		s.metrics.PhysicalBytes = 0
	}
	return removedBlobs, reclaimedBytes
}

// ExportOCIArchive writes a compliant OCI image layout tarball (oci-layout, index.json, blobs/sha256/*)
// containing the full transitive closure of rootDigest including attestations.
func (s *OCIContentImageStore) ExportOCIArchive(rootDigest string, archivePath string) error {
	digests := s.collectReachableDigests(rootDigest)
	if len(digests) == 0 {
		return fmt.Errorf("root digest %s not found", rootDigest)
	}

	f, err := os.Create(archivePath)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	writeFile := func(name string, data []byte) error {
		hdr := &tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	if err := writeFile("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)); err != nil {
		tw.Close()
		f.Close()
		return err
	}
	rootRaw, err := s.GetBlob(rootDigest)
	if err != nil {
		tw.Close()
		f.Close()
		return err
	}
	topIndex := OCIImageIndex{
		SchemaVersion: 2,
		MediaType:     "application/vnd.oci.image.index.v1+json",
		Manifests:     []OCIDescriptor{{MediaType: "application/vnd.oci.image.index.v1+json", Digest: rootDigest, Size: int64(len(rootRaw))}},
	}
	idxBytes, _ := json.Marshal(topIndex)
	if err := writeFile("index.json", idxBytes); err != nil {
		tw.Close()
		f.Close()
		return err
	}
	for _, d := range digests {
		b, err := s.GetBlob(d)
		if err != nil {
			tw.Close()
			f.Close()
			return err
		}
		hexPart := strings.TrimPrefix(d, "sha256:")
		if err := writeFile(filepath.ToSlash(filepath.Join("blobs", "sha256", hexPart)), b); err != nil {
			tw.Close()
			f.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ImportOCIArchive validates oci-layout, index.json, and every blob digest before committing to store.
func (s *OCIContentImageStore) ImportOCIArchive(archivePath string, tag string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	tr := tar.NewReader(f)
	blobs := make(map[string][]byte)
	var indexBytes []byte
	hasLayout := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return "", err
		}
		switch {
		case hdr.Name == "oci-layout":
			hasLayout = true
		case hdr.Name == "index.json":
			indexBytes = data
		case strings.HasPrefix(hdr.Name, "blobs/sha256/"):
			expected := "sha256:" + strings.TrimPrefix(hdr.Name, "blobs/sha256/")
			if got := sha256Digest(data); got != expected {
				return "", fmt.Errorf("archive blob corrupt: %s != %s", got, expected)
			}
			blobs[expected] = data
		}
	}
	if !hasLayout || len(indexBytes) == 0 {
		return "", errors.New("invalid OCI archive: missing oci-layout or index.json")
	}
	var top OCIImageIndex
	if err := json.Unmarshal(indexBytes, &top); err != nil || len(top.Manifests) == 0 {
		return "", errors.New("invalid OCI archive index.json")
	}
	rootDigest := top.Manifests[0].Digest
	if _, ok := blobs[rootDigest]; !ok {
		return "", fmt.Errorf("archive missing root descriptor blob %s", rootDigest)
	}
	for d, b := range blobs {
		if _, err := s.PutBlob(b, d, s.ownership.Namespace); err != nil {
			return "", err
		}
	}
	if tag != "" {
		s.mu.Lock()
		s.tags[tag] = rootDigest
		s.mu.Unlock()
	}
	return rootDigest, nil
}

// MigrateImageResumable copies an image by immutable digest from src to dst with checksum
// verification and checkpoint resumption, strictly preserving src untouched!
func MigrateImageResumable(
	src, dst *OCIContentImageStore,
	tag string,
	rootDigest string,
	prevCheckpoint *MigrationCheckpoint,
	interruptAfterBlobs int,
) (MigrationCheckpoint, error) {
	start := time.Now()
	digests := src.collectReachableDigests(rootDigest)
	if len(digests) == 0 {
		return MigrationCheckpoint{}, fmt.Errorf("source store missing digest %s", rootDigest)
	}
	cp := MigrationCheckpoint{
		SourceEngine:    src.ownership.Engine,
		DestEngine:      dst.ownership.Engine,
		ImageRef:        tag,
		ExpectedDigest:  rootDigest,
		SourcePreserved: true,
	}
	already := make(map[string]bool)
	if prevCheckpoint != nil && prevCheckpoint.ExpectedDigest == rootDigest {
		for _, d := range prevCheckpoint.TransferredBlobs {
			already[d] = true
			cp.TransferredBlobs = append(cp.TransferredBlobs, d)
		}
	}

	copiedNow := 0
	for _, d := range digests {
		if already[d] {
			continue
		}
		if interruptAfterBlobs > 0 && copiedNow >= interruptAfterBlobs {
			return cp, errors.New("migration interrupted; resume from checkpoint")
		}
		b, err := src.GetBlob(d)
		if err != nil {
			return cp, err
		}
		if _, err := dst.PutBlob(b, d, dst.ownership.Namespace); err != nil {
			return cp, err
		}
		cp.TransferredBlobs = append(cp.TransferredBlobs, d)
		copiedNow++
	}

	// Verify destination has complete verified graph before tagging.
	for _, d := range digests {
		if _, err := dst.GetBlob(d); err != nil {
			return cp, fmt.Errorf("post-migration verification failed for %s: %w", d, err)
		}
	}
	dst.mu.Lock()
	if tag != "" {
		dst.tags[tag] = rootDigest
	}
	dst.metrics.CloneCostNs += time.Since(start).Nanoseconds()
	dst.mu.Unlock()

	cp.VerifiedComplete = true
	return cp, nil
}

// Metrics returns a snapshot of allocation, unpack, clone, and reclaim metrics.
func (s *OCIContentImageStore) Metrics() StoreAllocationMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metrics
}

func (s *OCIContentImageStore) collectReachableDigests(rootDigest string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool)
	var out []string
	var visit func(d string)
	visit = func(d string) {
		if seen[d] {
			return
		}
		raw, ok := s.blobs[d]
		if !ok {
			return
		}
		seen[d] = true
		out = append(out, d)
		var idx OCIImageIndex
		if json.Unmarshal(raw, &idx) == nil && len(idx.Manifests) > 0 {
			for _, m := range idx.Manifests {
				visit(m.Digest)
			}
			return
		}
		var man OCIImageManifest
		if json.Unmarshal(raw, &man) == nil && man.Config.Digest != "" {
			visit(man.Config.Digest)
			for _, l := range man.Layers {
				visit(l.Digest)
			}
			for _, a := range man.Attestations {
				visit(a.Digest)
			}
		}
	}
	visit(rootDigest)
	slices.Sort(out)
	return out
}

// Ensure bytes import stays useful for archive integrity mutation tests.
var _ = bytes.Equal
