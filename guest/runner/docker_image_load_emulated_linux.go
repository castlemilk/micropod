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
// false for any other archive, whose first answer stands.
func (s *dockerEngine) importEmulated(ctx context.Context, spool *loadSpool, rest io.Reader) (out string, handled bool, err error) {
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
	var tail toolTail
	if err := importForPlatform(ctx, emulatedPlatform, spool.f, &tail); err != nil {
		return string(tail), true, err
	}
	if err := (dockerBuildSolver{node: s.node}).finishEmulatedLoad(ctx, names, map[string]string{}); err != nil {
		return string(tail), true, err
	}
	return string(tail), true, nil
}

// importForPlatform imports an archive for platform.
func importForPlatform(ctx context.Context, platform string, body io.Reader, out io.Writer) error {
	cmd := imageCommand(ctx, "import", "--local", "--digests", "--skip-digest-for-named", "--platform", platform, "-")
	cmd.Stdin = body
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// archivePlatforms reads an image archive (docker save's format, with
// manifest.json, or an OCI layout's index.json) for the names it gives and
// whether it holds an image of the engine's platform or of the emulated one.
// Only its small JSON entries are read.
func archivePlatforms(f *os.File) (names []string, native, emulated bool, err error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false, false, err
	}
	files := map[string][]byte{}
	tr := tar.NewReader(bufio.NewReader(f))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, false, err
		}
		if h.Typeflag != tar.TypeReg || h.Size > 1<<20 {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, false, false, err
		}
		if len(b) > 0 && b[0] == '{' || len(b) > 0 && b[0] == '[' {
			files[path.Clean(strings.TrimPrefix(h.Name, "./"))] = b
		}
	}
	note := func(platform string) {
		switch platform {
		case enginePlatform:
			native = true
		case emulatedPlatform:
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
