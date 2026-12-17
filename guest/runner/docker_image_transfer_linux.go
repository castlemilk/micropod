package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/distribution/reference"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultCtrPath = "/opt/micropod-oci/runner/bin/ctr"

// ctrPath is the bundle's ctr (a variable only so tests can stand one in).
var ctrPath = defaultCtrPath

// These infrequent, streaming image operations use the same namespace and
// snapshotter as CRI and BuildKit. Image bytes never enter the agent heap.
func imageCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, ctrPath, append([]string{"--namespace", "k8s.io", "images"}, args...)...)
}

type toolTail []byte

func (b *toolTail) Write(p []byte) (int, error) {
	n := len(p)
	const max = 8192
	if n >= max {
		*b = append((*b)[:0], p[n-max:]...)
	} else {
		*b = append(*b, p...)
		if len(*b) > max {
			*b = (*b)[len(*b)-max:]
		}
	}
	return n, nil
}

// Resolve Docker's implicit registry, library namespace and latest tag. ctr
// requires canonical references; invalid flags or whitespace are never arguments.
func imageName(s string) (string, error) {
	if s == "" || s[0] == '-' || strings.ContainsAny(s, " \t\r\n\x00") {
		return "", errors.New("invalid image reference")
	}
	head, _, slash := strings.Cut(s, "/")
	if !slash {
		s = "docker.io/library/" + s
	} else if !strings.ContainsAny(head, ".:") && head != "localhost" {
		s = "docker.io/" + s
	}
	if !strings.ContainsAny(s[strings.LastIndexByte(s, '/')+1:], ":@") {
		s += ":latest"
	}
	return s, nil
}

// runImageImport runs ctr's import with args of the archive on stdin, its
// output to out (a variable for tests).
var runImageImport = func(ctx context.Context, args []string, stdin io.Reader, out io.Writer) error {
	cmd := imageCommand(ctx, append(args, "-")...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, out
	return cmd.Run()
}

// importImages serves docker load. A job family whose names are its own
// (docker_image_scope_linux.go) loads under its own names: every name the
// archive gives is renamed on the way in (renameImageArchive), and the
// importer keeps only names under the family's prefix, so an image the
// archive leaves unnamed, or names by a bare tag, is the family's too.
//
// Behind the rename, the load checks what the importer wrote: a name of the
// machine's that the load gave an image of the archive is put back as it was
// (undoMachineNamesOfLoad), and the load fails. A name the rename did not see
// (a new place an importer reads names from) cannot then become the
// machine's beyond the moment the load runs.
//
// An archive of linux/amd64 images alone is imported again for linux/amd64
// (docker_image_load_emulated_linux.go): its bytes are kept as they are read,
// before the rename, and the second import goes through the same rename, and
// the same check, as the first.
func (s *dockerEngine) importImages(w http.ResponseWriter, r *http.Request, sc imageScope) error {
	// The body is an image archive of any size (a kind node image is over a
	// gigabyte): the server's 30-second read limit is for request headers
	// and small bodies, not this one.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	ctx := r.Context()
	release, err := s.transferImages(ctx, "load")
	if err != nil {
		return err
	}
	releaseImage := sync.OnceFunc(release)
	defer releaseImage()
	var body io.Reader = r.Body
	var spool *loadSpool
	if currentEmulation().available() {
		if spool = newLoadSpool(); spool != nil {
			defer spool.close()
			body = io.TeeReader(r.Body, spool)
		}
	}
	var machine map[string]*images.Image
	loaded := map[string]bool{}
	if sc.own {
		var err error
		if machine, err = s.node.machineImageNames(ctx); err != nil {
			return err
		}
	}
	// A rename's own error (an archive it refused) is the load's answer.
	var refused error
	importFor := func(platform string, archive io.Reader) (string, error) {
		text, renameErr, err := importForPlatform(ctx, sc, platform, archive, loaded)
		if renameErr != nil && refused == nil {
			refused = renameErr
		}
		return text, err
	}
	text, err := importFor(enginePlatform, body)
	if err != nil && refused == nil && spool != nil && filteredOutLoad(text) {
		if again, handled, againErr := s.importEmulated(ctx, sc, spool, r.Body, importFor); handled {
			text, err = again, againErr
		}
	}
	if sc.own {
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		undone, undoErr := s.undoMachineNamesOfLoad(check, machine, loaded)
		cancel()
		if undoErr != nil {
			return fmt.Errorf("check the names this job's load wrote: %w", undoErr)
		}
		if len(undone) > 0 {
			return fail(http.StatusBadRequest, "image archive: the importer wrote names of the machine's ("+strings.Join(undone, ", ")+
				"), which a job's load never writes; they are as they were, and the load failed")
		}
	}
	if refused != nil {
		return refused
	}
	if err != nil {
		return fail(400, fmt.Sprintf("image import: %s: %v", sc.publicText(text), err))
	}
	// Check whether every imported image's blobs and unpacked snapshots already
	// predate the last OS-disk sync before releasing the image lock. When all
	// imported layers were already durable on disk (repeated docker load or
	// buildx --load), skip the multi-second full-filesystem syncfs.
	importedRefs := importedRefsFromCtrOutput(text)
	alreadyDurable := false
	if len(importedRefs) > 0 {
		if durableBefore := imageSync.DurableBefore(); durableBefore > 0 {
			alreadyDurable = true
			for _, ref := range importedRefs {
				if !s.node.pulledImageAlreadyDurable(ctx, ref, "", durableBefore) {
					alreadyDurable = false
					break
				}
			}
		}
	}
	releaseImage()
	// ctr unpacked what it imported: on the disk before the load answers
	// (image_durability_linux.go).
	if !alreadyDurable {
		if err := imageSync.Sync(); err != nil {
			return err
		}
	} else {
		imageSyncsSkipped.Add(1)
	}
	writeJSON(w, 200, map[string]string{"stream": sc.publicText(text)})
	return nil
}

// importedRefsFromCtrOutput parses the canonical image names from `ctr images
// import` stdout (`unpacking <ref> (<digest>)...done`). Returns nil when no
// recognized unpacking lines appear so callers conservatively run syncfs.
func importedRefsFromCtrOutput(text string) []string {
	var refs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "unpacking ")
		if !ok {
			continue
		}
		ref, _, _ := strings.Cut(rest, " ")
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}

// machineImageNames are the records under the machine's names, by name: every
// record but a family's (micropod.invalid) and CRI's config-ID records, which
// CRI writes for every image it indexes, a family's own included.
func (n node) machineImageNames(ctx context.Context) (map[string]*images.Image, error) {
	listed, err := n.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list image records: %w", err)
	}
	out := make(map[string]*images.Image, len(listed.GetImages()))
	for _, record := range listed.GetImages() {
		if name := record.GetName(); imageRecordKey(name) == "" && !fullDockerImageID(name) {
			out[name] = record
		}
	}
	return out, nil
}

// undoMachineNamesOfLoad puts back each name of the machine's that a family's
// load wrote: one that is new or names another image than before (before)
// and now names an image of the archive (loadedImage). A new name is removed,
// a changed one names its image again. Each removal names the image the load
// gave it, so a write by the machine's own socket meanwhile stays; one that
// stored the same image as the archive at the same moment is put back too.
func (s *dockerEngine) undoMachineNamesOfLoad(ctx context.Context, before map[string]*images.Image, loaded map[string]bool) ([]string, error) {
	after, err := s.node.machineImageNames(ctx)
	if err != nil {
		return nil, err
	}
	storeCtx := imageMetadataContext(ctx)
	var undone []string
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(after)) {
		target := after[name].GetTarget()
		prev := before[name]
		if prev != nil && prev.GetTarget().GetDigest() == target.GetDigest() || !s.node.loadedImage(ctx, target, loaded) {
			continue
		}
		log.Printf("image names: a job family's load wrote the machine's %s (%s); putting it back", name, target.GetDigest())
		if _, err := s.node.imageStore.Delete(storeCtx, &images.DeleteImageRequest{Name: name, Target: target}); err != nil && status.Code(err) != codes.NotFound {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
			continue
		}
		if prev != nil {
			restored := &images.Image{Name: name, Target: prev.GetTarget(), Labels: prev.GetLabels()}
			if _, err := s.node.imageStore.Create(storeCtx, &images.CreateImageRequest{Image: restored}); err != nil && status.Code(err) != codes.AlreadyExists {
				errs = append(errs, fmt.Errorf("put back %s: %w", name, err))
				continue
			}
		}
		familiar := name
		if named, err := reference.ParseNormalizedNamed(name); err == nil {
			familiar = reference.FamiliarString(named)
		}
		undone = append(undone, familiar)
	}
	return undone, errors.Join(errs...)
}

// loadedImage reports whether target is an image of the archive a load read
// (renameImageArchiveDigests): a manifest or index of it, or a manifest the
// importer made (Docker's format) whose config is the archive's.
func (n node) loadedImage(ctx context.Context, target *types.Descriptor, loaded map[string]bool) bool {
	if loaded[target.GetDigest()] {
		return true
	}
	if n.content == nil || !isManifestDescriptor(target.GetMediaType()) {
		return false
	}
	config, err := n.manifestConfigID(imageMetadataContext(ctx), target)
	return err == nil && loaded[config]
}

// renamedArchive is a writer whose bytes, an image archive, reach dst with
// their names renamed (renameImageArchive); wait closes it and returns the
// rename's error once every byte is out.
func renamedArchive(dst io.Writer, rename func(string) (string, error)) (io.Writer, func(error) error) {
	return filteredArchive(dst, func(dst io.Writer, src io.Reader) error {
		return renameImageArchive(dst, src, rename)
	})
}

func (s *dockerEngine) exportImages(w http.ResponseWriter, r *http.Request, refs []string) error {
	if len(refs) == 0 {
		return fail(400, "an image name is required")
	}
	// A family saves its own image of a tag it has one of, under the name
	// it knows (renamedArchive with saveName).
	sc := s.imageScopeOf(r.Context())
	if sc.family() {
		resolved := make([]string, len(refs))
		for i, ref := range refs {
			name, _, err := s.resolveImageRef(r.Context(), ref)
			if err != nil {
				return err
			}
			resolved[i] = name
		}
		refs = resolved
	}
	// Prefer in-process direct blob export (zero ctr subprocess fork, zero
	// containerd gRPC chunking, zero double-tar re-encoding) whenever content
	// and lease clients are available and tests have not swapped ctrPath.
	if (s.node.content != nil && s.node.leases != nil && s.node.imageStore != nil && ctrPath == defaultCtrPath) ||
		slices.ContainsFunc(refs, func(raw string) bool {
			ref, err := reference.ParseNormalizedNamed(raw)
			_, canonical := ref.(reference.Canonical)
			return err == nil && canonical || possibleImageID.MatchString(raw)
		}) {
		return s.exportDigestImages(w, r, refs, sc)
	}
	args := []string{"export", "--local", "--platform", "linux/arm64", "-"}
	for _, ref := range refs {
		name, err := imageName(ref)
		if err != nil {
			return fail(400, err.Error())
		}
		args = append(args, name)
	}
	cmd := imageCommand(r.Context(), args...)
	var diag toolTail
	cmd.Stderr = &diag
	p, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	var first [512]byte
	n, err := io.ReadFull(p, first[:])
	if err != nil {
		p.Close()
		_ = cmd.Wait()
		return fail(404, "image export: "+sc.publicText(string(diag)))
	}
	w.Header().Set("Content-Type", "application/x-tar")
	var out io.Writer = w
	finish := func(cause error) error { return cause }
	if sc.family() {
		out, finish = renamedArchive(w, sc.saveName)
	}
	// Each image's entry names the manifest the archive holds
	// (onePlatformArchive), and then the family's names.
	renamed, finishRename := out, finish
	out, finish = filteredArchive(renamed, func(dst io.Writer, src io.Reader) error {
		return onePlatformArchive(dst, src, "linux/arm64")
	})
	finishOne := finish
	finish = func(cause error) error { return finishRename(finishOne(cause)) }
	_, err = out.Write(first[:n])
	if err == nil {
		_, err = io.Copy(out, p)
	}
	p.Close()
	err = finish(err)
	if wait := cmd.Wait(); wait != nil || err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}
