package main

import (
	"archive/tar"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// docker load of an archive of linux/amd64 images.
//
// ctr imports a load's archive for linux/arm64, and an archive that holds no
// linux/arm64 image is filtered out whole ("image might be filtered out"):
// a `docker save` of an emulated image, and what buildx's docker-container
// driver loads after `--platform linux/amd64 --load` (its docker exporter's
// tar). While the machine emulates linux/amd64, the load's bytes are kept
// (loadSpool) as ctr reads them; when the archive is filtered out and holds
// linux/amd64 images and none of the engine's own platform, it is imported
// again for linux/amd64 and made runnable as an emulated build's load is
// (finishEmulatedLoad). Any other load is imported as it was.

// imageLoadSpoolDir holds the loads being kept (a variable for tests).
var imageLoadSpoolDir = filepath.Join(engineRoot, "load")

// loadSpool keeps a load's bytes. A write to it never fails the import: a
// spool that could not keep everything is not used.
type loadSpool struct {
	f   *os.File
	err error
}

// newLoadSpool is a spool, or nil when none can be made (the load is then
// imported for linux/arm64 alone, as before). Spools an engine that stopped
// mid-load left are removed.
func newLoadSpool() *loadSpool {
	if err := os.MkdirAll(imageLoadSpoolDir, 0o700); err != nil {
		return nil
	}
	if stale, err := filepath.Glob(filepath.Join(imageLoadSpoolDir, "load-*")); err == nil {
		for _, name := range stale {
			if st, err := os.Stat(name); err == nil && time.Since(st.ModTime()) > 6*time.Hour {
				_ = os.Remove(name)
			}
		}
	}
	f, err := os.CreateTemp(imageLoadSpoolDir, "load-")
	if err != nil {
		return nil
	}
	return &loadSpool{f: f}
}

func (s *loadSpool) Write(p []byte) (int, error) {
	if s.err == nil {
		_, s.err = s.f.Write(p)
	}
	return len(p), nil
}

func (s *loadSpool) close() {
	s.f.Close()
	_ = os.Remove(s.f.Name())
}

// filteredOutLoad reports whether ctr's import found no image of the
// platform it imported for.
func filteredOutLoad(out string) bool {
	return strings.Contains(out, "image might be filtered out")
}

// importEmulated imports again, for linux/amd64, a load whose linux/arm64
// import was filtered out, when its archive holds linux/amd64 images and
// none of linux/arm64: rest is what ctr left unread of the body. handled is
// false for any other archive, whose first answer stands. importFor is the
// load's own import (importImages: a family's through its rename), and the
// names made runnable are the ones that import wrote: a family's own for
// each name the archive gives, when its names are its own.
func (s *dockerEngine) importEmulated(ctx context.Context, sc imageScope, spool *loadSpool, rest io.Reader, importFor func(platform string, archive io.Reader) (string, error)) (out string, handled bool, err error) {
	if _, err := io.Copy(spool, rest); err != nil {
		return "", true, fmt.Errorf("read the image archive: %w", err)
	}
	if spool.err != nil {
		return "", false, nil
	}
	names, native, emulated, err := archivePlatforms(spool.f)
	if err != nil || native || !emulated {
		return "", false, nil
	}
	if _, err := spool.f.Seek(0, io.SeekStart); err != nil {
		return "", true, err
	}
	tail, err := importFor(emulatedPlatform, spool.f)
	if err != nil {
		return tail, true, err
	}
	if sc.own {
		own := make([]string, 0, len(names))
		for _, name := range names {
			if record, err := sc.loadName(name); err == nil && record != "" {
				own = append(own, record)
			}
		}
		names = own
	}
	if err := (dockerBuildSolver{node: s.node}).finishEmulatedLoad(ctx, names, map[string]string{}); err != nil {
		return tail, true, err
	}
	return tail, true, nil
}

// importForPlatform imports archive for platform, its output in out: through
// the family's rename (renameImageArchiveDigests, which records in loaded what
// the archive's images can be stored as) when its names are its own, so ctr
// reads only names the rename wrote. renameErr is the rename's own error (an
// archive it refused); ctr stopping early is none.
func importForPlatform(ctx context.Context, sc imageScope, platform string, archive io.Reader, loaded map[string]bool) (out string, renameErr, err error) {
	args := []string{"import", "--local", "--digests", "--skip-digest-for-named", "--platform", platform}
	var tail toolTail
	if !sc.own {
		err = runImageImport(ctx, args, archive, &tail)
		return string(tail), nil, err
	}
	args = append(args, "--base-name", sc.prefix())
	reader, writer := io.Pipe()
	renamed := make(chan error, 1)
	go func() {
		err := renameImageArchiveDigests(writer, archive, sc.loadName, loaded)
		writer.CloseWithError(err)
		renamed <- err
	}()
	err = runImageImport(ctx, args, reader, &tail)
	// ctr may stop reading early: let the rename finish either way.
	reader.CloseWithError(io.ErrClosedPipe)
	if renameErr = <-renamed; errors.Is(renameErr, io.ErrClosedPipe) {
		renameErr = nil
	}
	return string(tail), renameErr, err
}

// archiveMetadataLimit is how much of an archive's JSON archivePlatforms
// keeps at most. An image archive's own is kilobytes, a few MiB for one of
// many images with their attestations; an archive with more is not one this
// engine imports again (the job's load fails as it did).
const archiveMetadataLimit = 32 << 20

// imageMetadataEntry reports whether an archive entry is one archivePlatforms
// may need: manifest.json and index.json, a blob of an OCI layout (a
// manifest, an index, a config), or a config of docker save's older format
// (<id>.json beside manifest.json).
func imageMetadataEntry(name string) bool {
	return name == "manifest.json" || name == "index.json" || strings.HasPrefix(name, "blobs/") ||
		!strings.Contains(name, "/") && strings.HasSuffix(name, ".json")
}

// archivePlatforms reads an image archive (docker save's format, with
// manifest.json, or an OCI layout's index.json) for the names it gives and
// whether it holds an image of the engine's platform or of the emulated one.
// Only the small JSON entries where those are (imageMetadataEntry) are read,
// at most archiveMetadataLimit of them.
func archivePlatforms(f *os.File) (names []string, native, emulated bool, err error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false, false, err
	}
	files := map[string][]byte{}
	kept := int64(0)
	tr := tar.NewReader(bufio.NewReader(f))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, false, err
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if h.Typeflag != tar.TypeReg || h.Size > 1<<20 || !imageMetadataEntry(name) {
			continue
		}
		// A layer's first byte is not JSON's: it is skipped unread.
		var first [1]byte
		if n, _ := io.ReadFull(tr, first[:]); n == 0 || first[0] != '{' && first[0] != '[' {
			continue
		}
		if kept += h.Size; kept > archiveMetadataLimit {
			return nil, false, false, fmt.Errorf("an image archive with over %d MiB of image metadata", archiveMetadataLimit>>20)
		}
		rest, err := io.ReadAll(tr)
		if err != nil {
			return nil, false, false, err
		}
		files[name] = append(first[:], rest...)
	}
	note := func(platform string) {
		switch {
		case platform == enginePlatform:
			native = true
		case platform == emulatedPlatform:
			emulated = true
		}
	}
	configPlatform := func(name string) string {
		var config struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		}
		if json.Unmarshal(files[name], &config) != nil {
			return ""
		}
		return config.OS + "/" + config.Architecture
	}
	addName := func(name string) {
		if named, err := reference.ParseNormalizedNamed(name); err == nil {
			names = append(names, reference.TagNameOnly(named).String())
		}
	}
	var entries []struct {
		Config   string
		RepoTags []string
	}
	if json.Unmarshal(files["manifest.json"], &entries) == nil && len(entries) > 0 {
		for _, e := range entries {
			note(configPlatform(path.Clean(e.Config)))
			for _, tag := range e.RepoTags {
				addName(tag)
			}
		}
		return names, native, emulated, nil
	}
	blob := func(d ocispec.Descriptor) string {
		return path.Join("blobs", d.Digest.Algorithm().String(), d.Digest.Encoded())
	}
	var walk func(d ocispec.Descriptor, depth int)
	walk = func(d ocispec.Descriptor, depth int) {
		if depth > 4 || d.Digest.Validate() != nil {
			return
		}
		raw := files[blob(d)]
		var m struct {
			MediaType string               `json:"mediaType"`
			Manifests []ocispec.Descriptor `json:"manifests"`
			Config    ocispec.Descriptor   `json:"config"`
		}
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		if len(m.Manifests) > 0 {
			for _, child := range m.Manifests {
				walk(child, depth+1)
			}
			return
		}
		if m.Config.Digest.Validate() == nil {
			note(configPlatform(blob(m.Config)))
		}
	}
	var index ocispec.Index
	if err := json.Unmarshal(files["index.json"], &index); err != nil {
		return nil, false, false, errors.New("an image archive with neither manifest.json nor index.json")
	}
	for _, d := range index.Manifests {
		if name := d.Annotations["io.containerd.image.name"]; name != "" {
			addName(name)
		} else if name := d.Annotations[ocispec.AnnotationRefName]; name != "" && strings.ContainsAny(name, "/:") {
			addName(name)
		}
		walk(d, 0)
	}
	return names, native, emulated, nil
}
