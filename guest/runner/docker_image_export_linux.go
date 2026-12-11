package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/proxy"
	containerdimages "github.com/containerd/containerd/images"
	"github.com/containerd/containerd/images/archive"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This mirrors Moby's orphan lease expiry. The save follows the HTTP
// request lifetime without imposing a maximum transfer duration.
const dockerImageExportLeaseLifetime = 8 * time.Hour

// containerdContentBlobsRoot is containerd's local immutable blob directory.
// Reading leased blobs directly from ext4/page cache avoids 32 KiB gRPC chunk
// copies through containerd on `docker save`, `kind load`, and in-guest image
// injection; any miss falls back transparently to containerd's gRPC Content API.
var containerdContentBlobsRoot = "/var/lib/containerd/io.containerd.content.v1.content/blobs"

type localContentProvider struct {
	blobsRoot string
	fallback  content.Provider
}

type localBlobReaderAt struct {
	*os.File
	size int64
}

func (r *localBlobReaderAt) Size() int64 { return r.size }

func (p localContentProvider) ReaderAt(ctx context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	if p.blobsRoot != "" && desc.Digest.Validate() == nil {
		blobPath := filepath.Join(p.blobsRoot, desc.Digest.Algorithm().String(), desc.Digest.Encoded())
		if f, err := os.Open(blobPath); err == nil {
			if st, err := f.Stat(); err == nil && st.Mode().IsRegular() && (desc.Size <= 0 || st.Size() == desc.Size) {
				return &localBlobReaderAt{File: f, size: st.Size()}, nil
			}
			_ = f.Close()
		}
	}
	return p.fallback.ReaderAt(ctx, desc)
}

func (s *dockerEngine) exportContentProvider() content.Provider {
	return localContentProvider{
		blobsRoot: containerdContentBlobsRoot,
		fallback:  struct{ content.Provider }{proxy.NewContentStore(s.node.content)},
	}
}

func (s *dockerEngine) exportDigestImages(w http.ResponseWriter, r *http.Request, refs []string, sc imageScope) error {
	if s.node.content == nil || s.node.leases == nil {
		return fail(http.StatusServiceUnavailable, "containerd image export is unavailable")
	}
	ctx := r.Context()
	storeCtx := imageMetadataContext(ctx)
	leaseID := "mp-image-export-" + engineID()
	leaseCtx, stop := context.WithTimeout(storeCtx, 5*time.Second)
	_, err := s.node.leases.Create(leaseCtx, &leases.CreateRequest{ID: leaseID, Labels: map[string]string{
		"containerd.io/gc.expire": time.Now().UTC().Add(dockerImageExportLeaseLifetime).Format(time.RFC3339),
	}})
	stop()
	if err != nil {
		return fmt.Errorf("create image export lease: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(storeCtx), 5*time.Second)
		defer cancel()
		if _, err := s.node.leases.Delete(cleanupCtx, &leases.DeleteRequest{ID: leaseID}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("containerd image export lease cleanup failed (%s)", status.Code(err))
		}
	}()

	options, err := s.imageExportOptions(ctx, refs, leaseID)
	if err != nil {
		return err
	}
	response := &dockerImageExportWriter{ResponseWriter: w}
	options = append(options,
		archive.WithPlatform(platforms.Ordered(
			ocispec.Platform{OS: "linux", Architecture: "arm64"},
			ocispec.Platform{OS: "linux", Architecture: "amd64"},
		)),
		archive.WithSkipNonDistributableBlobs())
	// The archive library skips roots on Info errors when copying source
	// labels. Pass only the read interface so missing content fails the save.
	store := s.exportContentProvider()
	bufOut := bufio.NewWriterSize(response, 256<<10)
	var out io.Writer = bufOut
	finish := func(cause error) error {
		if cause != nil {
			return cause
		}
		return bufOut.Flush()
	}
	if sc.family() {
		rawOut, rawFinish := renamedArchive(bufOut, sc.saveName)
		out = rawOut
		finish = func(cause error) error {
			if err := rawFinish(cause); err != nil {
				return err
			}
			return bufOut.Flush()
		}
	}
	if err := finish(archive.Export(storeCtx, store, out, options...)); err != nil {
		if response.started {
			panic(http.ErrAbortHandler)
		}
		return fmt.Errorf("export Docker image archive: %w", err)
	}
	return nil
}

// Select and lease immutable roots before this engine can move or remove
// their names. Containerd tracks the child blobs from each leased root.
func (s *dockerEngine) imageExportOptions(ctx context.Context, refs []string, leaseID string) ([]archive.ExportOpt, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	storeCtx := imageMetadataContext(ctx)
	release, err := s.useImages(ctx, "export")
	if err != nil {
		return nil, err
	}
	defer release()

	options := make([]archive.ExportOpt, 0, len(refs))
	leased := make(map[string]bool)
	for _, raw := range refs {
		record, exportName, err := s.node.imageExportRecord(ctx, raw)
		if err != nil {
			return nil, err
		}
		target := record.GetTarget()
		desc := ocispec.Descriptor{
			Digest: digest.Digest(target.GetDigest()), Size: target.GetSize(), MediaType: target.GetMediaType(),
			Annotations: maps.Clone(target.GetAnnotations()),
		}
		if desc.Digest.Validate() != nil || desc.Size <= 0 ||
			(!containerdimages.IsManifestType(desc.MediaType) && !containerdimages.IsIndexType(desc.MediaType)) {
			return nil, fail(http.StatusConflict, "image export target is not a valid manifest or index")
		}
		// Resolve a multi-platform index directly to its locally held single-platform
		// manifest (preferring linux/arm64, falling back to linux/amd64) so the saved
		// index.json names only the manifest the archive holds (matching dockerd and
		// avoiding any post-hoc tar rewrite pass).
		if containerdimages.IsIndexType(desc.MediaType) {
			if single, ok := s.resolveSinglePlatformManifest(storeCtx, desc); ok {
				desc = single
			}
		}
		if !leased[desc.Digest.String()] {
			info, err := s.node.content.Info(storeCtx, &contentapi.InfoRequest{Digest: desc.Digest.String()})
			if err != nil {
				return nil, fmt.Errorf("read image export target: %w", err)
			}
			if info.GetInfo().GetDigest() != desc.Digest.String() || info.GetInfo().GetSize() != desc.Size {
				return nil, fail(http.StatusConflict, "image export content does not match its descriptor")
			}
			_, err = s.node.leases.AddResource(storeCtx, &leases.AddResourceRequest{ID: leaseID, Resource: &leases.Resource{
				Type: "content", ID: desc.Digest.String(),
			}})
			if err != nil {
				return nil, fmt.Errorf("lease image export target: %w", err)
			}
			leased[desc.Digest.String()] = true
		}
		if exportName == "" {
			// An explicit digest exports the image bytes without assigning a tag.
			delete(desc.Annotations, containerdimages.AnnotationImageName)
			delete(desc.Annotations, ocispec.AnnotationRefName)
			options = append(options, archive.WithManifest(desc))
		} else {
			options = append(options, archive.WithManifest(desc, exportName))
		}
	}
	return options, nil
}

// resolveSinglePlatformManifest resolves an image index to a locally present
// single-platform manifest (linux/arm64 preferred, then linux/amd64) so
// `archive.Export` emits a self-contained single-platform archive directly.
func (s *dockerEngine) resolveSinglePlatformManifest(ctx context.Context, indexDesc ocispec.Descriptor) (ocispec.Descriptor, bool) {
	if indexDesc.Size <= 0 || indexDesc.Size > registryManifestLimit {
		return ocispec.Descriptor{}, false
	}
	ra, err := s.exportContentProvider().ReaderAt(ctx, indexDesc)
	if err != nil {
		return ocispec.Descriptor{}, false
	}
	raw := make([]byte, indexDesc.Size)
	_, readErr := ra.ReadAt(raw, 0)
	_ = ra.Close()
	if readErr != nil && readErr != io.EOF {
		return ocispec.Descriptor{}, false
	}
	var idx ocispec.Index
	if json.Unmarshal(raw, &idx) != nil || len(idx.Manifests) == 0 {
		return ocispec.Descriptor{}, false
	}
	for _, wantArch := range []string{"arm64", "amd64"} {
		for _, m := range idx.Manifests {
			if !containerdimages.IsManifestType(m.MediaType) || m.Platform == nil {
				continue
			}
			if m.Platform.OS != "linux" || m.Platform.Architecture != wantArch {
				continue
			}
			if _, err := s.node.content.Info(ctx, &contentapi.InfoRequest{Digest: m.Digest.String()}); err == nil {
				resolved := m
				resolved.Annotations = maps.Clone(indexDesc.Annotations)
				return resolved, true
			}
		}
	}
	return ocispec.Descriptor{}, false
}

func (n node) imageExportRecord(ctx context.Context, raw string) (*images.Image, string, error) {
	if possibleImageID.MatchString(raw) {
		storeCtx := imageMetadataContext(ctx)
		// A short bare hex string is a tag first, as dockerImageStatus reads it.
		if tag := bareHexImageTag(raw); tag != nil {
			result, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: tag.String()})
			if err == nil && result.GetImage().GetName() == tag.String() {
				return result.GetImage(), tag.String(), nil
			}
			if err != nil && status.Code(err) != codes.NotFound {
				return nil, "", fmt.Errorf("read local image for export: %w", err)
			}
		}
		// An image ID, a prefix of one, or a manifest or index digest
		// (buildx's --iidfile): the image's config-ID record, exported under
		// no name, as Docker's save of an ID gives an archive with no
		// RepoTags. A family's ID was resolved among the images it may see
		// (resolveImageRef) before this.
		record, err := n.findDockerImageID(storeCtx, raw)
		if err == nil && record == nil && fullDockerImageID("sha256:"+strings.TrimPrefix(raw, "sha256:")) {
			record, err = n.dockerConfigRecordForTarget(storeCtx, "sha256:"+strings.TrimPrefix(raw, "sha256:"))
		}
		if err == nil && record == nil {
			err = fail(http.StatusNotFound, "No such image: "+raw)
		}
		return record, "", err
	}
	ref, err := reference.ParseNormalizedNamed(raw)
	if err == nil {
		if canonical, ok := ref.(reference.Canonical); ok {
			record, err := n.dockerDigestTarget(ctx, canonical)
			if err == nil && record == nil {
				err = fail(http.StatusNotFound, "No such image: "+reference.FamiliarString(ref))
			}
			return record, "", err
		}
	}
	name, err := imageName(raw)
	if err != nil {
		return nil, "", fail(http.StatusBadRequest, err.Error())
	}
	result, err := n.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		return nil, "", fail(http.StatusNotFound, "No such image: "+raw)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read local image for export: %w", err)
	}
	if result.GetImage().GetName() != name {
		return nil, "", fail(http.StatusConflict, "image export reference changed")
	}
	return result.GetImage(), name, nil
}

type dockerImageExportWriter struct {
	http.ResponseWriter
	started bool
}

func (w *dockerImageExportWriter) Write(p []byte) (int, error) {
	if !w.started {
		w.Header().Set("Content-Type", "application/x-tar")
		w.started = true
	}
	return w.ResponseWriter.Write(p)
}
