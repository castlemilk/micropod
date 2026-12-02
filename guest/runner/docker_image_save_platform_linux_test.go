package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// An archive ctr exported for linux/arm64 of a multi-platform image holds
// the index but only the arm64 manifest; kind load imports every platform
// the archive names, so the saved entry must be the manifest it holds.
func TestSaveNamesTheManifestTheArchiveHolds(t *testing.T) {
	blob := func(v any) ([]byte, godigest.Digest) {
		raw, _ := json.Marshal(v)
		sum := sha256.Sum256(raw)
		return raw, godigest.Digest("sha256:" + hex.EncodeToString(sum[:]))
	}
	manifest, manifestDigest := blob(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest})
	_, amd64Digest := blob("amd64")
	_, attestationDigest := blob("attestation")
	arm64 := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: manifestDigest, Size: int64(len(manifest)), Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}}
	partial, partialDigest := blob(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageManifest, Digest: amd64Digest, Size: 10, Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"}},
		arm64,
		{MediaType: ocispec.MediaTypeImageManifest, Digest: attestationDigest, Size: 10, Platform: &ocispec.Platform{OS: "unknown", Architecture: "unknown"}},
	}})
	whole, wholeDigest := blob(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{arm64}})
	names := map[string]string{annotationImageName: "docker.io/library/app:dev", annotationRefName: "dev"}
	top, _ := json.Marshal(ocispec.Index{Manifests: []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageIndex, Digest: partialDigest, Size: int64(len(partial)), Annotations: names},
		{MediaType: ocispec.MediaTypeImageIndex, Digest: wholeDigest, Size: int64(len(whole)), Annotations: map[string]string{annotationImageName: "docker.io/library/whole:1"}},
	}})

	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"blobs/sha256/" + manifestDigest.Encoded(), manifest},
		{"blobs/sha256/" + partialDigest.Encoded(), partial},
		{"blobs/sha256/" + wholeDigest.Encoded(), whole},
		{"index.json", top},
		{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o444, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(f.data)
	}
	tw.Close()

	var out bytes.Buffer
	w, finish := filteredArchive(&out, func(dst io.Writer, src io.Reader) error {
		return onePlatformArchive(dst, src, "linux/arm64")
	})
	if _, err := io.Copy(w, &in); err != nil {
		t.Fatal(err)
	}
	if err := finish(nil); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name], _ = io.ReadAll(tr)
	}
	if len(files) != 5 || !bytes.Equal(files["blobs/sha256/"+partialDigest.Encoded()], partial) {
		t.Fatalf("the blobs are not copied as they were: %d files", len(files))
	}
	var got ocispec.Index
	if err := json.Unmarshal(files["index.json"], &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Manifests) != 2 {
		t.Fatalf("index.json: %s", files["index.json"])
	}
	first := got.Manifests[0]
	if first.Digest != manifestDigest || first.MediaType != ocispec.MediaTypeImageManifest || first.Annotations[annotationImageName] != "docker.io/library/app:dev" || first.Annotations[annotationRefName] != "dev" {
		t.Errorf("the partial index's entry: %+v, want the arm64 manifest under the image's names", first)
	}
	if second := got.Manifests[1]; second.Digest != wholeDigest {
		t.Errorf("an index the archive holds whole was changed: %+v", second)
	}
}
