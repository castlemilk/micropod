package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"

	"github.com/distribution/reference"
)

// ctrPath is the bundle's ctr (a variable only so tests can stand one in).
var ctrPath = "/opt/micropod-oci/runner/bin/ctr"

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

// importImages serves docker load. A job family whose names are its own
// (docker_image_scope_linux.go) loads under its own names: every name the
// archive gives is renamed on the way in (renameImageArchive), and the
// importer keeps only names under the family's prefix, so an image the
// archive leaves unnamed, or names by a bare tag, is the family's too.
func importImages(w http.ResponseWriter, r *http.Request, sc imageScope) error {
	args := []string{"import", "--local", "--digests", "--skip-digest-for-named", "--platform", "linux/arm64"}
	var body io.Reader = r.Body
	var renamed chan error
	var archive *io.PipeReader
	if sc.own {
		args = append(args, "--base-name", sc.prefix())
		reader, writer := io.Pipe()
		archive, body, renamed = reader, reader, make(chan error, 1)
		go func() {
			err := renameImageArchive(writer, r.Body, sc.loadName)
			writer.CloseWithError(err)
			renamed <- err
		}()
	}
	cmd := imageCommand(r.Context(), append(args, "-")...)
	var out toolTail
	cmd.Stdin = body
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if archive != nil {
		// ctr may stop reading early: let the rename finish either way.
		archive.CloseWithError(io.ErrClosedPipe)
		if renameErr := <-renamed; renameErr != nil && !errors.Is(renameErr, io.ErrClosedPipe) {
			return renameErr
		}
	}
	if err != nil {
		return fail(400, fmt.Sprintf("image import: %s: %v", sc.publicText(string(out)), err))
	}
	// ctr unpacked what it imported: on the disk before the load answers
	// (image_durability_linux.go).
	if err := imageSync.Sync(); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]string{"stream": sc.publicText(string(out))})
	return nil
}

// renamedArchive is a writer whose bytes, an image archive, reach dst with
// their names renamed (renameImageArchive); wait closes it and returns the
// rename's error once every byte is out.
func renamedArchive(dst io.Writer, rename func(string) (string, error)) (io.Writer, func(error) error) {
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := renameImageArchive(dst, reader, rename)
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
	if slices.ContainsFunc(refs, func(raw string) bool {
		ref, err := reference.ParseNormalizedNamed(raw)
		_, canonical := ref.(reference.Canonical)
		return err == nil && canonical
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
