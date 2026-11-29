package main

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// docker save of an image ID (the ID a build printed, or an image only a
// digest names): it failed on every socket ('image export: ctr: image
// "docker.io/library/sha256:<id>": not found'), since ctr's export reads its
// arguments as names. As Docker's save by ID, the archive holds the image
// under no name: one manifest in index.json with no name annotation, and a
// manifest.json entry with no RepoTags, so docker load gives it back by its
// ID. A full ID, a bare one, a prefix and a short bare ID all save it; a
// short bare string that names a tag saves the tag.
func TestDockerImageSaveByIDExportsTheImageUnnamed(t *testing.T) {
	f := imageIDDeletionFixture(t)
	content := &imageExportFixtureContent{metadata: &f.store.fakeImageMetadata, blobs: make(map[string][]byte)}
	leases := &imageExportFixtureLease{metadata: &f.store.fakeImageMetadata}
	f.node.content = content
	f.node.leases = leases
	config := content.add(ocispec.MediaTypeImageConfig, []byte(`{"architecture":"arm64","os":"linux","rootfs":{"type":"layers"}}`))
	layer := content.add(ocispec.MediaTypeImageLayer, make([]byte, 512))
	manifestData, err := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ocispec.MediaTypeImageManifest, "config": config, "layers": []ocispec.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	manifest := content.add(ocispec.MediaTypeImageManifest, manifestData)
	id := config.Digest.String()
	f.store.refs[id] = &images.Image{Name: id, Target: imageBlobDescriptor(manifest), Labels: map[string]string{criManagedImage: "managed"}}
	f.store.refs["docker.io/team/app:1"] = &images.Image{Name: "docker.io/team/app:1", Target: imageBlobDescriptor(manifest), Labels: map[string]string{criManagedImage: "managed"}}

	save := func(path string) (int, map[string][]byte, string) {
		t.Helper()
		w := httptest.NewRecorder()
		f.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			return w.Code, nil, w.Body.String()
		}
		entries := map[string][]byte{}
		reader := tar.NewReader(w.Body)
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if header.Typeflag == tar.TypeReg {
				data, _ := io.ReadAll(reader)
				entries[header.Name] = data
			}
		}
		return w.Code, entries, ""
	}
	hexID := strings.TrimPrefix(id, "sha256:")
	for _, ref := range []string{id, hexID, "sha256:" + hexID[:12], hexID[:12]} {
		code, entries, body := save("/v1.47/images/" + ref + "/get")
		if code != http.StatusOK {
			t.Errorf("save of %s answered %d %s, want the image", ref, code, body)
			continue
		}
		var index ocispec.Index
		var compatibility []struct {
			Config   string
			RepoTags []string
		}
		if json.Unmarshal(entries["index.json"], &index) != nil || len(index.Manifests) != 1 || index.Manifests[0].Digest != manifest.Digest ||
			index.Manifests[0].Annotations["io.containerd.image.name"] != "" || index.Manifests[0].Annotations[ocispec.AnnotationRefName] != "" {
			t.Errorf("save of %s wrote index.json %s, want the manifest under no name", ref, entries["index.json"])
		}
		if json.Unmarshal(entries["manifest.json"], &compatibility) != nil || len(compatibility) != 1 || len(compatibility[0].RepoTags) != 0 ||
			compatibility[0].Config != "blobs/sha256/"+config.Digest.Encoded() {
			t.Errorf("save of %s wrote manifest.json %s, want one entry with no RepoTags", ref, entries["manifest.json"])
		}
		for _, blob := range []ocispec.Descriptor{manifest, config, layer} {
			if data := entries["blobs/sha256/"+blob.Digest.Encoded()]; digest.FromBytes(data) != blob.Digest {
				t.Errorf("save of %s lacks blob %s", ref, blob.Digest)
			}
		}
	}
	// Several at once (docker save <id> app:1): the tag keeps its name.
	code, entries, body := save("/v1.47/images/get?" + url.Values{"names": {hexID[:12], "team/app:1"}}.Encode())
	if code != http.StatusOK || !strings.Contains(string(entries["manifest.json"]), `"team/app:1"`) {
		t.Errorf("save of an ID and a tag answered %d %s, manifest.json %s", code, body, entries["manifest.json"])
	}
	// A short bare string that is a tag saves the tag.
	f.store.refs["docker.io/library/"+hexID[:12]+":latest"] = &images.Image{Name: "docker.io/library/" + hexID[:12] + ":latest", Target: imageBlobDescriptor(manifest), Labels: map[string]string{criManagedImage: "managed"}}
	if code, entries, body := save("/v1.47/images/" + hexID[:12] + "/get"); code != http.StatusOK || !strings.Contains(string(entries["manifest.json"]), `"`+hexID[:12]+`:latest"`) {
		t.Errorf("save of the tag %s answered %d %s, manifest.json %s", hexID[:12], code, body, entries["manifest.json"])
	}
	// An ID the machine does not have.
	if code, _, body := save("/v1.47/images/sha256:" + strings.Repeat("0", 64) + "/get"); code != http.StatusNotFound {
		t.Errorf("save of a missing ID answered %d %s, want 404", code, body)
	}
}
