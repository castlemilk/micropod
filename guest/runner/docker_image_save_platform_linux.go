package main

import (
	"archive/tar"
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// `docker save` exports one platform (ctr images export --platform). For an
// image whose target is a multi-platform index, ctr writes the whole index
// blob but only that platform's manifest and content, so the archive names
// manifests it does not hold. An import of every platform the archive names
// (kind load docker-image runs `ctr images import --all-platforms`) then
// stops at the first one: "content digest ...: not found". dockerd's save
// names the platform's own manifest, and so does this: index.json's entry
// for such an image becomes the manifest the archive holds, under the same
// names.

// filteredArchive is a writer whose bytes, an image archive, reach dst
// through filter; wait closes it and returns the filter's error once every
// byte is out.
func filteredArchive(dst io.Writer, filter func(dst io.Writer, src io.Reader) error) (io.Writer, func(error) error) {
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := filter(dst, reader)
		reader.CloseWithError(err)
		done <- err
	}()
	return writer, func(cause error) error {
		writer.CloseWithError(cause)
		err := <-done
		if cause != nil {
			return cause
		}
		return err
	}
}

// onePlatformArchive copies the archive ctr exported for platform
// ("linux/arm64") from src to dst, with index.json naming, for each image
// whose index the archive does not hold every manifest of, the index's
// manifest for platform. ctr writes the blobs before index.json (its
// records are sorted by name), so each index is known when index.json comes;
// an index.json before them is copied as it is.
func onePlatformArchive(dst io.Writer, src io.Reader, platform string) error {
	goos, arch, _ := strings.Cut(platform, "/")
	tr := tar.NewReader(src)
	bw := bufio.NewWriterSize(dst, 256<<10)
	tw := tar.NewWriter(bw)
	copyBufPtr := archiveCopyBufPool.Get().(*[]byte)
	defer archiveCopyBufPool.Put(copyBufPtr)
	copyBuf := *copyBufPtr
	present := map[string]bool{}
	indexes := map[string]ocispec.Index{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if _, err := io.CopyBuffer(io.Discard, src, copyBuf); err != nil {
				return err
			}
			if err := tw.Close(); err != nil {
				return err
			}
			return bw.Flush()
		}
		if err != nil {
			return fmt.Errorf("read the exported image archive: %w", err)
		}
		//nolint:staticcheck // TypeRegA: an older tar may still carry it
		regular := hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA
		name := path.Clean(hdr.Name)
		if regular && name == "index.json" && hdr.Size <= imageArchiveIndexLimit {
			raw, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			raw = onePlatformIndexJSON(raw, present, indexes, goos, arch)
			copied := *hdr
			copied.Size = int64(len(raw))
			if err := tw.WriteHeader(&copied); err != nil {
				return err
			}
			if _, err := tw.Write(raw); err != nil {
				return err
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		parts := strings.Split(name, "/")
		if !regular || len(parts) != 3 || parts[0] != "blobs" {
			if _, err := io.CopyBuffer(tw, tr, copyBuf); err != nil {
				return err
			}
			continue
		}
		digest := parts[1] + ":" + parts[2]
		present[digest] = true
		if hdr.Size > registryManifestLimit {
			if _, err := io.CopyBuffer(tw, tr, copyBuf); err != nil {
				return err
			}
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if _, err := tw.Write(raw); err != nil {
			return err
		}
		var index ocispec.Index
		if len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &index) == nil && len(index.Manifests) > 0 {
			indexes[digest] = index
		}
	}
}

// onePlatformIndexJSON is index.json with each entry whose index (in
// indexes) names a manifest that is not present replaced by the index's
// manifest for goos/arch that is, keeping the entry's annotations (the
// image's names). An entry with no such manifest, and an index.json that is
// no image index, stay as they are: the import answers for them.
func onePlatformIndexJSON(raw []byte, present map[string]bool, indexes map[string]ocispec.Index, goos, arch string) []byte {
	var top ocispec.Index
	if err := json.Unmarshal(raw, &top); err != nil {
		return raw
	}
	changed := false
	for i, entry := range top.Manifests {
		index, ok := indexes[entry.Digest.String()]
		if !ok {
			continue
		}
		whole := true
		var own *ocispec.Descriptor
		for j, m := range index.Manifests {
			if !present[m.Digest.String()] {
				whole = false
				continue
			}
			if own == nil && isManifestDescriptor(m.MediaType) && m.Platform != nil && m.Platform.OS == goos && m.Platform.Architecture == arch {
				own = &index.Manifests[j]
			}
		}
		if whole || own == nil {
			continue
		}
		replaced := *own
		replaced.Annotations = entry.Annotations
		top.Manifests[i] = replaced
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(top)
	if err != nil {
		return raw
	}
	return out
}
