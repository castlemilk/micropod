package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/api/types"
)

// unpackRecorder records what finishEmulatedLoad unpacks, and stops it there
// with errUnpackRecorded (the test world has no content store to go on with).
type unpackRecorder struct{ targets []string }

var errUnpackRecorded = errors.New("unpack recorded")

func (u *unpackRecorder) unpack(_ context.Context, target *types.Descriptor) error {
	u.targets = append(u.targets, target.GetDigest())
	return errUnpackRecorded
}

// A job family's docker load of an archive of linux/amd64 images alone,
// while the machine emulates linux/amd64 (imageNames family): the second
// import, for linux/amd64, goes through the family's rename as the first did
// (ctr reads only the family's names, under --base-name), and what it makes
// runnable is the family's own record of the archive's name. The machine's
// names are left as they were.
func TestAFamilysEmulatedLoadIsRenamedAndFinishedUnderItsOwnNames(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	withEmulation(t, qemuEmulation)
	oldSpool := imageLoadSpoolDir
	imageLoadSpoolDir = filepath.Join(t.TempDir(), "load")
	t.Cleanup(func() { imageLoadSpoolDir = oldSpool })
	unpacker := &unpackRecorder{}
	s.node.unpacker = unpacker
	golang := w.publish("golang:1", "golang")
	pull(t, s, context.Background(), "golang:1")

	f := onSocket(jobF)
	sc := s.imageScopeOf(f)
	own, err := sc.loadName("app:amd64")
	if err != nil || !strings.HasPrefix(own, sc.prefix()+"/") {
		t.Fatalf("the family's name for app:amd64: %q %v", own, err)
	}
	amd64, _ := w.image("app for linux/amd64")
	type ctrRun struct {
		platform, baseName string
		names              []string
	}
	var ran []ctrRun
	old := runImageImport
	t.Cleanup(func() { runImageImport = old })
	runImageImport = func(_ context.Context, args []string, stdin io.Reader, out io.Writer) error {
		archive, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		run := ctrRun{names: archiveNames(t, archive)}
		if i := slices.Index(args, "--platform"); i >= 0 && i+1 < len(args) {
			run.platform = args[i+1]
		}
		if i := slices.Index(args, "--base-name"); i >= 0 && i+1 < len(args) {
			run.baseName = args[i+1]
		}
		ran = append(ran, run)
		if run.platform == enginePlatform {
			io.WriteString(out, "ctr: image might be filtered out\n")
			return errors.New("exit status 1")
		}
		w.put(own, amd64)
		io.WriteString(out, "unpacking "+own+" (sha256:aa)...done\n")
		return nil
	}
	archive := writeArchive(t, map[string]any{
		"manifest.json": []map[string]any{{"Config": "c.json", "RepoTags": []string{"app:amd64"}, "Layers": []string{}}},
		"c.json":        map[string]string{"os": "linux", "architecture": "amd64"},
	})
	code, body := imageCall(t, s, f, http.MethodPost, "load", bytes.NewReader(archive))
	if len(ran) != 2 || ran[0].platform != enginePlatform || ran[1].platform != emulatedPlatform {
		t.Fatalf("ctr ran %+v, want linux/arm64 and then linux/amd64", ran)
	}
	for _, run := range ran {
		if run.baseName != sc.prefix() || len(run.names) == 0 {
			t.Errorf("ctr's %s import ran with base name %q and names %q, want %s and the family's names", run.platform, run.baseName, run.names, sc.prefix())
		}
		for _, name := range run.names {
			if _, value, _ := strings.Cut(name, "="); !strings.HasPrefix(value, sc.prefix()+"/") {
				t.Errorf("ctr's %s import read the machine's name %s", run.platform, name)
			}
		}
	}
	if !slices.Equal(unpacker.targets, []string{amd64.Digest}) {
		t.Errorf("unpacked %v, want the family's record of app:amd64 (%s)", unpacker.targets, amd64.Digest)
	}
	if code == http.StatusOK || !strings.Contains(body, errUnpackRecorded.Error()) {
		t.Errorf("the load answered %d %s, want the unpack's answer", code, body)
	}
	if got := w.shared(t, "app:amd64"); got != "" {
		t.Errorf("the load wrote the machine's app:amd64 (%s)", got)
	}
	if got := runs(t, s, context.Background(), "golang:1"); got != golang {
		t.Errorf("after the load the machine runs golang:1 as %s, want the registry's %s", got, golang)
	}
}
