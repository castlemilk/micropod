package main

import (
	"archive/tar"
	"encoding/json"
	"fmt"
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

// archivePlatforms keeps only the entries an archive's names and platforms
// are in (docker save's older <id>.json configs among them), at most
// archiveMetadataLimit of them: JSON anywhere else in an archive is skipped
// unread, and an archive of more image metadata than that is not one the
// engine imports again.
func TestArchivePlatformsKeepsItsMetadataBounded(t *testing.T) {
	amdConfig := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	dockerManifest := func(config string) string {
		b, _ := json.Marshal([]map[string]any{{"Config": config, "RepoTags": []string{"bxb/app:amd64"}, "Layers": []string{}}})
		return string(b)
	}
	legacyConfig := digest.FromString(amdConfig).Encoded() + ".json"
	names, native, emulated, err := archivePlatforms(archiveFile(t, [][2]string{
		{"0123abcd/json", `{"id":"0123abcd"}`}, {"0123abcd/layer.tar", "layer"}, {legacyConfig, amdConfig}, {"manifest.json", dockerManifest(legacyConfig)},
	}))
	if err != nil || !slices.Equal(names, []string{"docker.io/bxb/app:amd64"}) || native || !emulated {
		t.Errorf("docker save's older format: names %v native %v emulated %v: %v", names, native, emulated, err)
	}

	configPath, _ := blobOf(amdConfig)
	image := [][2]string{{configPath, amdConfig}, {"manifest.json", dockerManifest(configPath)}}
	big := `{"x":"` + strings.Repeat("a", 1<<20-16) + `"}` // under the 1 MiB an entry is read at most
	var elsewhere, blobs [][2]string
	for i := range archiveMetadataLimit/len(big) + 2 {
		elsewhere = append(elsewhere, [2]string{fmt.Sprintf("extra/%d.json", i), big})
		blobs = append(blobs, [2]string{fmt.Sprintf("blobs/sha256/%064x", i), big})
	}
	names, native, emulated, err = archivePlatforms(archiveFile(t, append(slices.Clone(image), elsewhere...)))
	if err != nil || !slices.Equal(names, []string{"docker.io/bxb/app:amd64"}) || native || !emulated {
		t.Errorf("an image beside %d MiB of other JSON: names %v native %v emulated %v: %v", len(elsewhere), names, native, emulated, err)
	}
	if _, _, _, err := archivePlatforms(archiveFile(t, append(slices.Clone(image), blobs...))); err == nil || !strings.Contains(err.Error(), "image metadata") {
		t.Errorf("an image beside %d MiB of JSON blobs was read whole: %v", len(blobs), err)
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
