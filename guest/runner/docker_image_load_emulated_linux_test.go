package main

import (
	"archive/tar"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// archiveFile writes files as a tar (in order) and opens it.
func archiveFile(t *testing.T, files [][2]string) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "load.tar"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	tw := tar.NewWriter(f)
	for _, file := range files {
		if err := tw.WriteHeader(&tar.Header{Name: file[0], Mode: 0o644, Size: int64(len(file[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return f
}

func blobOf(content string) (string, digest.Digest) {
	d := digest.FromString(content)
	return "blobs/sha256/" + d.Encoded(), d
}

// What buildx's docker exporter loads after --platform linux/amd64 --load
// (blobs, then index.json and manifest.json, as BuildKit writes them), a
// multi-platform OCI layout, and docker save's own format are read for their
// names and platforms.
func TestArchivePlatforms(t *testing.T) {
	amdConfig := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	armConfig := `{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	amdConfigPath, amdConfigDigest := blobOf(amdConfig)
	armConfigPath, armConfigDigest := blobOf(armConfig)
	manifest := func(config digest.Digest) string {
		b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ocispec.MediaTypeImageManifest,
			"config": map[string]any{"mediaType": ocispec.MediaTypeImageConfig, "digest": config, "size": 10}, "layers": []any{}})
		return string(b)
	}
	amdManifest, armManifest := manifest(amdConfigDigest), manifest(armConfigDigest)
	amdManifestPath, amdManifestDigest := blobOf(amdManifest)
	armManifestPath, armManifestDigest := blobOf(armManifest)
	index := func(name string, entries ...digest.Digest) string {
		var manifests []map[string]any
		for _, d := range entries {
			manifests = append(manifests, map[string]any{"mediaType": ocispec.MediaTypeImageManifest, "digest": d, "size": 10})
		}
		b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": manifests})
		if name == "" {
			return string(b)
		}
		top, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []map[string]any{{
			"mediaType": ocispec.MediaTypeImageManifest, "digest": entries[0], "size": 10,
			"annotations": map[string]string{"io.containerd.image.name": name, ocispec.AnnotationRefName: "amd64"}}}})
		return string(top)
	}
	dockerManifest := func(config, tag string) string {
		b, _ := json.Marshal([]map[string]any{{"Config": config, "RepoTags": []string{tag}, "Layers": []string{}}})
		return string(b)
	}
	for _, test := range []struct {
		name             string
		files            [][2]string
		names            []string
		native, emulated bool
	}{
		{"buildx docker exporter, linux/amd64", [][2]string{
			{amdConfigPath, amdConfig}, {amdManifestPath, amdManifest}, {"oci-layout", `{"imageLayoutVersion":"1.0.0"}`},
			{"index.json", index("docker.io/bxb/app:amd64", amdManifestDigest)}, {"manifest.json", dockerManifest(amdConfigPath, "bxb/app:amd64")},
		}, []string{"docker.io/bxb/app:amd64"}, false, true},
		{"OCI layout, linux/amd64 alone", [][2]string{
			{amdConfigPath, amdConfig}, {amdManifestPath, amdManifest},
			{"index.json", index("example.test/tool", amdManifestDigest)},
		}, []string{"example.test/tool:latest"}, false, true},
		{"docker save, linux/arm64", [][2]string{
			{armConfigPath, armConfig}, {"manifest.json", dockerManifest(armConfigPath, "alpine:3.20")},
		}, []string{"docker.io/library/alpine:3.20"}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			names, native, emulated, err := archivePlatforms(archiveFile(t, test.files))
			if err != nil || !slices.Equal(names, test.names) || native != test.native || emulated != test.emulated {
				t.Errorf("names %v native %v emulated %v: %v", names, native, emulated, err)
			}
		})
	}
	// A multi-platform OCI index holds a native image: it imports as it is.
	both := index("", armManifestDigest, amdManifestDigest)
	bothPath, bothDigest := blobOf(both)
	top, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []map[string]any{{"mediaType": ocispec.MediaTypeImageIndex,
		"digest": bothDigest, "size": 10, "annotations": map[string]string{"io.containerd.image.name": "docker.io/bxb/app:multi"}}}})
	_, native, emulated, err := archivePlatforms(archiveFile(t, [][2]string{{amdConfigPath, amdConfig}, {armConfigPath, armConfig},
		{amdManifestPath, amdManifest}, {armManifestPath, armManifest}, {bothPath, both}, {"index.json", string(top)}}))
	if err != nil || !native || !emulated {
		t.Errorf("a multi-platform archive: native %v emulated %v: %v", native, emulated, err)
	}
	if _, _, _, err := archivePlatforms(archiveFile(t, [][2]string{{"layer.tar", "not json"}})); err == nil || !strings.Contains(err.Error(), "neither") {
		t.Errorf("an archive of no image: %v", err)
	}
	if !filteredOutLoad("ctr: image might be filtered out\n") || filteredOutLoad("ctr: unexpected EOF") {
		t.Error("filteredOutLoad")
	}
}

// A spool keeps every byte, and a write to it never fails the import.
func TestLoadSpoolKeepsTheLoad(t *testing.T) {
	old := imageLoadSpoolDir
	imageLoadSpoolDir = filepath.Join(t.TempDir(), "load")
	t.Cleanup(func() { imageLoadSpoolDir = old })
	s := newLoadSpool()
	if s == nil {
		t.Fatal("no spool")
	}
	if n, err := s.Write([]byte("archive")); n != 7 || err != nil {
		t.Fatal(n, err)
	}
	name := s.f.Name()
	s.f.Close()
	if n, err := s.Write([]byte("more")); n != 4 || err != nil || s.err == nil {
		t.Errorf("a failed spool write: n=%d err=%v recorded=%v", n, err, s.err)
	}
	s.close()
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Errorf("the spool is still there: %v", err)
	}
}
