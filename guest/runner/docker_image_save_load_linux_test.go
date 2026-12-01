package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/api/types"
	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ctrExportArchive is the archive `ctr images export` writes for one image
// record named name (containerd's archive.Export, as the machine's socket's
// docker save runs it): the full name and its tag in index.json, and the
// familiar name in Docker's manifest.json.
func ctrExportArchive(t *testing.T, name string, manifest *types.Descriptor) []byte {
	t.Helper()
	named, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		t.Fatal(err)
	}
	tagged, _ := named.(reference.Tagged)
	return writeArchive(t, map[string]any{
		"oci-layout": `{"imageLayoutVersion":"1.0.0"}`,
		"index.json": map[string]any{"schemaVersion": 2, "manifests": []map[string]any{{
			"mediaType": ocispec.MediaTypeImageManifest, "digest": manifest.GetDigest(), "size": manifest.GetSize(),
			"annotations": map[string]string{annotationImageName: named.String(), annotationRefName: tagged.Tag()}}}},
		"manifest.json": []map[string]any{{"Config": "blobs/sha256/" + strings.Repeat("c", 64), "RepoTags": []string{reference.FamiliarString(named)}, "Layers": []string{}}},
	})
}

// A job's docker save | docker load through its own socket gives the image
// back under the name it saved, with imageNames unset (the shipped default)
// and with family: the save names the image as ctr's export names it for the
// machine's socket (the full name in index.json, which containerd's importer
// takes as it is), and the load gives the importer that name (shared) or the
// job's own record of it (family). The docker-api gate's img.load.tag and
// img.save.pipe rows are this sequence on a family socket.
func TestAFamilysSaveLoadsBackUnderTheNameItSaved(t *testing.T) {
	for _, policy := range []string{`{"dockerSocket":"any"}`, familyNamesPolicy} {
		t.Run(policy, func(t *testing.T) {
			w := newImageWorld(t)
			s := scopeEngine(t, w, policy)
			f := onSocket(jobF)
			sc := s.imageScopeOf(f)
			app, appID := w.image("app")
			if _, err := buildFor(s, f, &storingBuildkit{w: w, built: app, builtID: appID}).Solve(f, mobyBuild("app:ci")); err != nil {
				t.Fatal(err)
			}
			record := "docker.io/library/app:ci"
			if sc.own {
				record = sc.prefix() + "/" + record
			}
			if got := runs(t, s, f, "app:ci"); got != appID {
				t.Fatalf("the job's app:ci runs %q, want its build %s", got, appID)
			}
			dir := fakeCtr(t, `dir=$(dirname "$0")
case "$4" in
export) printf '%s\n' "$@" > "$dir/export-args"; cat "$dir/saved" ;;
import) printf '%s\n' "$@" > "$dir/import-args"; cat > "$dir/imported"; echo "unpacking done" ;;
esac
`)
			if err := os.WriteFile(filepath.Join(dir, "saved"), ctrExportArchive(t, record, app), 0o644); err != nil {
				t.Fatal(err)
			}
			code, saved := imageCall(t, s, f, http.MethodGet, "app:ci/get", nil)
			if code != http.StatusOK {
				t.Fatalf("save: %d %s", code, saved)
			}
			if args, _ := os.ReadFile(filepath.Join(dir, "export-args")); !strings.Contains(string(args), "\n"+record+"\n") {
				t.Errorf("ctr exported %q, want %s", args, record)
			}
			// The archive names the image as the machine's socket's save of
			// docker.io/library/app:ci names it.
			if got, want := archiveNames(t, []byte(saved)), archiveNames(t, ctrExportArchive(t, "docker.io/library/app:ci", app)); !slices.Equal(got, want) {
				t.Errorf("the job's save names %v, want %v (what ctr's export writes for the name the job saved)", got, want)
			}
			if code, body := imageCall(t, s, f, http.MethodPost, "load", bytes.NewReader([]byte(saved))); code != http.StatusOK {
				t.Fatalf("load: %d %s", code, body)
			}
			imported, err := os.ReadFile(filepath.Join(dir, "imported"))
			if err != nil {
				t.Fatal(err)
			}
			prefix := ""
			if args, _ := os.ReadFile(filepath.Join(dir, "import-args")); strings.Contains(string(args), "--base-name\n") {
				prefix = sc.prefix()
			}
			if got := containerdImportNames(t, imported, prefix); !slices.Equal(got, []string{record}) {
				t.Errorf("containerd's importer names the loaded image %v, want [%s]: the name the job saved, as its socket names it", got, record)
			}
		})
	}
}
