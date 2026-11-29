package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/api/types"
	ctrcontent "github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/local"
	ctrimages "github.com/containerd/containerd/images"
	ctrarchive "github.com/containerd/containerd/images/archive"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The holes a review of imageNames family found, each as the attack that
// used it.

// rawArchive is a tar of files in the order given, each exactly as written.
func rawArchive(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// containerdImportNames are the image names containerd's own importer gives
// what raw holds, as `ctr images import --local --base-name prefix` writes
// them: archive.ImportIndex, the index read as containerd's client reads it
// (decodeIndex), and each manifest named as its imageName does, a ref name
// through FilterRefPrefix(prefix).
func containerdImportNames(t *testing.T, raw []byte, prefix string) []string {
	t.Helper()
	ctx := context.Background()
	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	idx, err := ctrarchive.ImportIndex(ctx, store, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("containerd's import: %v", err)
	}
	data, err := ctrcontent.ReadBlob(ctx, store, idx)
	if err != nil {
		t.Fatal(err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	filter := ctrarchive.FilterRefPrefix(prefix)
	var names []string
	for _, m := range index.Manifests {
		name := m.Annotations[ctrimages.AnnotationImageName]
		if name == "" {
			if name = m.Annotations[ocispec.AnnotationRefName]; name != "" {
				name = filter(name)
			}
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// The attack by load, as containerd reads an archive: encoding/json matches
// a key to its field in any case, and the last of two that match wins. An
// archive whose names sit under such a key named the machine's golang:1
// through a job's socket.
func TestALoadNamesOnlyTheJobsOwnAsContainerdReadsTheArchive(t *testing.T) {
	sc := imageScope{key: socketImageKey(jobF), own: true}
	config := `{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	docker := func(manifest string) []byte {
		return rawArchive(t, [2]string{"c.json", config}, [2]string{"l.tar", "an uncompressed layer"}, [2]string{"manifest.json", manifest})
	}
	m := `"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("1", 64) + `","size":9`
	oci := func(index string) []byte {
		return rawArchive(t, [2]string{"oci-layout", `{"imageLayoutVersion":"1.0.0"}`}, [2]string{"index.json", index})
	}
	own := `"` + sc.prefix() + `/docker.io/library/app:1"`
	for name, raw := range map[string][]byte{
		"repotags":                 docker(`[{"Config":"c.json","repotags":["golang:1"],"Layers":["l.tar"]}]`),
		"REPOTAGS":                 docker(`[{"Config":"c.json","REPOTAGS":["golang:1"],"Layers":["l.tar"]}]`),
		"RepoTags then repoTags":   docker(`[{"Config":"c.json","RepoTags":["app:1"],"repoTags":["golang:1"],"Layers":["l.tar"]}]`),
		"Manifests":                oci(`{"schemaVersion":2,"Manifests":[{` + m + `,"annotations":{"io.containerd.image.name":"docker.io/library/golang:1"}}]}`),
		"Annotations":              oci(`{"schemaVersion":2,"manifests":[{` + m + `,"Annotations":{"io.containerd.image.name":"docker.io/library/golang:1"}}]}`),
		"annotations twice":        oci(`{"schemaVersion":2,"manifests":[{` + m + `,"annotations":{"org.opencontainers.image.ref.name":"1"},"annotations":{"io.containerd.image.name":"docker.io/library/golang:1"}}]}`),
		"manifests then Manifests": oci(`{"schemaVersion":2,"manifests":[{` + m + `,"annotations":{"io.containerd.image.name":` + own + `}}],"Manifests":[{` + m + `,"annotations":{"io.containerd.image.name":"docker.io/library/golang:1"}}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			// As it is, the archive names the machine's golang:1 to containerd.
			if got := containerdImportNames(t, raw, sc.prefix()); !slices.Contains(got, "docker.io/library/golang:1") {
				t.Fatalf("the attack archive names %v to containerd, want docker.io/library/golang:1 among them", got)
			}
			var renamed bytes.Buffer
			if err := renameImageArchive(&renamed, bytes.NewReader(raw), sc.loadName); err != nil {
				return // refused before ctr sees it: nothing is named
			}
			for _, got := range containerdImportNames(t, renamed.Bytes(), sc.prefix()) {
				if !strings.HasPrefix(got, sc.prefix()+"/") && !strings.HasPrefix(got, sc.prefix()+":") && !strings.HasPrefix(got, sc.prefix()+"@") {
					t.Errorf("after the job's rename containerd names %s, a name that is not the job's own", got)
				}
			}
		})
	}
}

// The second line: an importer that names the machine's image anyway (one
// that reads a name the rename did not see) has that name undone, and the
// load fails.
func TestALoadThatNamesTheMachinesImageAnywayIsUndone(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	golang := w.publish("golang:1", "golang")
	pull(t, s, context.Background(), "golang:1")
	evil := []byte(`{"schemaVersion":2,"note":"the job's image, as the importer stored it"}`)
	evilDesc := &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromBytes(evil).String(), Size: int64(len(evil))}
	w.mu.Lock()
	w.configOf[evilDesc.Digest] = "sha256:" + strings.Repeat("e", 64)
	w.mu.Unlock()
	old := runImageImport
	t.Cleanup(func() { runImageImport = old })
	runImageImport = func(_ context.Context, _ []string, stdin io.Reader, out io.Writer) error {
		if _, err := io.Copy(io.Discard, stdin); err != nil {
			return err
		}
		w.put("golang:1", evilDesc)
		w.put("brand-new:1", evilDesc)
		io.WriteString(out, "unpacking docker.io/library/golang:1 (sha256:ee)...done\n")
		return nil
	}
	archive := rawArchive(t,
		[2]string{"blobs/sha256/" + strings.TrimPrefix(evilDesc.Digest, "sha256:"), string(evil)},
		[2]string{"manifest.json", `[{"Config":"c.json","RepoTags":["app:1"],"Layers":[]}]`})
	code, body := imageCall(t, s, onSocket(jobF), http.MethodPost, "load", bytes.NewReader(archive))
	if code != http.StatusBadRequest {
		t.Errorf("the load answered %d %s, want 400", code, body)
	}
	if got := runs(t, s, context.Background(), "golang:1"); got != golang {
		t.Errorf("after the load the machine runs golang:1 as %s, want the registry's %s", got, golang)
	}
	if got := w.shared(t, "brand-new:1"); got != "" {
		t.Errorf("the load left the machine's brand-new:1 (%s)", got)
	}
}

// The attack by build, through BuildKit's session exporter: buildkitd asks
// the client's session for exporters and runs what it answers, which the
// engine never sees.
func TestABuildOnAJobsSocketTakesNoExportersFromItsSession(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	built, builtID := w.image("built")
	for name, ctx := range map[string]context.Context{"a job's socket": onSocket(jobF), "a header family": onHeader("gha-runner-1-9")} {
		bk := &storingBuildkit{w: w, built: built, builtID: builtID}
		_, err := buildFor(s, ctx, bk).Solve(ctx, &control.SolveRequest{Ref: "build-s", EnableSessionExporter: true})
		if status.Code(err) != codes.InvalidArgument || len(bk.requests) != 0 {
			t.Errorf("%s: a build with the session exporter: %v (%d sent to BuildKit), want InvalidArgument and nothing sent", name, err, len(bk.requests))
		}
	}
	// The machine's socket keeps it.
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	if _, err := buildFor(s, context.Background(), bk).Solve(context.Background(), &control.SolveRequest{Ref: "build-h", EnableSessionExporter: true}); err != nil || !bk.last().GetEnableSessionExporter() {
		t.Errorf("the machine's build with the session exporter: %v", err)
	}
	// An image exporter named "*" takes its names from the build's result.
	f := onSocket(jobF)
	star := &control.SolveRequest{Ref: "build-star", Exporters: []*control.Exporter{{Type: "image", Attrs: map[string]string{"name": "*"}}}}
	if _, err := buildFor(s, f, bk).Solve(f, star); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a build whose exporter takes its names from the result: %v, want InvalidArgument", err)
	}
}

// unknownFields are the numbers of the fields of m this engine's BuildKit
// API does not know.
func unknownFields(t *testing.T, m proto.Message) []protowire.Number {
	t.Helper()
	raw := m.ProtoReflect().GetUnknown()
	var nums []protowire.Number
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			t.Fatal("malformed unknown fields")
		}
		v := protowire.ConsumeFieldValue(num, typ, raw[n:])
		if v < 0 {
			t.Fatal("malformed unknown field")
		}
		nums = append(nums, num)
		raw = raw[n+v:]
	}
	return nums
}

// A later BuildKit field reaches buildkitd from a job's socket only when the
// engine knows what it does.
func TestABuildOnAJobsSocketSendsOnlyTheSolveFieldsTheEngineKnows(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	built, builtID := w.image("built")
	request := func() *control.SolveRequest {
		req := &control.SolveRequest{Ref: "build-u", Exporters: []*control.Exporter{{Type: "local"}}}
		var extra []byte
		extra = protowire.AppendVarint(protowire.AppendTag(extra, 16, protowire.VarintType), 2) // CompatibilityVersion
		extra = protowire.AppendVarint(protowire.AppendTag(extra, 17, protowire.VarintType), 1) // ProxyNetwork
		extra = protowire.AppendString(protowire.AppendTag(extra, 40, protowire.BytesType), "a later field")
		req.ProtoReflect().SetUnknown(extra)
		req.Exporters[0].ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 9, protowire.VarintType), 1))
		return req
	}
	f := onSocket(jobF)
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	if _, err := buildFor(s, f, bk).Solve(f, request()); err != nil {
		t.Fatal(err)
	}
	if got := unknownFields(t, bk.last()); !slices.Equal(got, []protowire.Number{16, 17}) {
		t.Errorf("a job's build sent BuildKit the fields %v it does not know, want only 16 and 17", got)
	}
	if got := unknownFields(t, bk.last().GetExporters()[0]); len(got) != 0 {
		t.Errorf("a job's exporter reached BuildKit with fields %v", got)
	}
	host := context.Background()
	if _, err := buildFor(s, host, bk).Solve(host, request()); err != nil {
		t.Fatal(err)
	}
	if got := unknownFields(t, bk.last()); !slices.Equal(got, []protowire.Number{16, 17, 40}) {
		t.Errorf("the machine's build sent %v, want every field it gave", got)
	}
}

// buildxSolve is a Solve as BuildKit's client (v0.13 on) sends it and the
// engine decodes it: the first exporter in the list and again in the
// deprecated pair, each with its own map.
func buildxSolve(t *testing.T, exporters ...*control.Exporter) *control.SolveRequest {
	t.Helper()
	sent := &control.SolveRequest{Ref: "build-bx", FrontendAttrs: map[string]string{}, Exporters: exporters}
	if len(exporters) > 0 {
		sent.ExporterDeprecated, sent.ExporterAttrsDeprecated = exporters[0].Type, exporters[0].Attrs
	}
	raw, err := proto.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got control.SolveRequest
	if err := proto.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

// docker buildx build --push (docker/build-push-action, push: true) on a
// job's socket, as Buildx sends it.
func TestAPushingBuildFromBuildxStoresTheJobsCopyAndPushesTheNamesItGave(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	built, builtID := w.image("built")
	f := onSocket(jobF)
	sc := s.imageScopeOf(f)
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	req := buildxSolve(t, &control.Exporter{Type: "moby", Attrs: map[string]string{"name": "ghcr.io/org/app:ci", "push": "true"}})
	if _, err := buildFor(s, f, bk).Solve(f, req); err != nil {
		t.Fatalf("buildx's pushing build: %v", err)
	}
	sent := bk.last()
	if sent.GetExporterDeprecated() != "" || len(sent.GetExporterAttrsDeprecated()) != 0 {
		t.Errorf("the deprecated exporter reached BuildKit beside the list: %q %v", sent.GetExporterDeprecated(), sent.GetExporterAttrsDeprecated())
	}
	exporters := sent.GetExporters()
	if len(exporters) != 2 {
		t.Fatalf("exporters %v, want the job's stored copy and the push", exporters)
	}
	store, push := exporters[0].GetAttrs(), exporters[1].GetAttrs()
	if store["name"] != sc.prefix()+"/ghcr.io/org/app:ci" || store["push"] != "false" {
		t.Errorf("stored copy %v, want the job's own name and no push", store)
	}
	if push["name"] != "ghcr.io/org/app:ci" || push["push"] != "true" || push["store"] != "false" {
		t.Errorf("push %v, want ghcr.io/org/app:ci pushed and not stored", push)
	}
	if got := runs(t, s, f, "ghcr.io/org/app:ci"); got != builtID {
		t.Errorf("the job runs what it built as %s, want %s", got, builtID)
	}
	// Every exporter the client listed reaches BuildKit.
	req = buildxSolve(t, &control.Exporter{Type: "moby", Attrs: map[string]string{"name": "app:ci"}}, &control.Exporter{Type: "local", Attrs: map[string]string{}})
	if _, err := buildFor(s, f, bk).Solve(f, req); err != nil {
		t.Fatal(err)
	}
	if got := bk.last().GetExporters(); len(got) != 2 || got[0].GetType() != "image" || got[0].GetAttrs()["name"] != sc.prefix()+"/docker.io/library/app:ci" || got[1].GetType() != "local" {
		t.Errorf("exporters %v, want the job's image and the local export", got)
	}
	// A client that sends only the deprecated pair is scoped the same way.
	old := &control.SolveRequest{Ref: "build-old", ExporterDeprecated: "moby", ExporterAttrsDeprecated: map[string]string{"name": "ghcr.io/org/app:old", "push": "true"}}
	if _, err := buildFor(s, f, bk).Solve(f, old); err != nil {
		t.Fatal(err)
	}
	if got := bk.last(); got.GetExporterDeprecated() != "" || len(got.GetExporters()) != 2 || got.GetExporters()[1].GetAttrs()["name"] != "ghcr.io/org/app:old" {
		t.Errorf("an older client's pushing build sent %v", got)
	}
}

// countingRegistry publishes one image whose descriptors are its bytes', and
// counts what is fetched from it.
type countingRegistry struct {
	root    ocispec.Descriptor
	blobs   map[digest.Digest][]byte
	fetches []string
}

func (r *countingRegistry) resolve(context.Context, string, *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	return r.root, func(_ context.Context, d ocispec.Descriptor) ([]byte, error) {
		r.fetches = append(r.fetches, d.Digest.String())
		if b, ok := r.blobs[d.Digest]; ok {
			return b, nil
		}
		return nil, status.Error(codes.NotFound, "registry: no such blob")
	}, nil
}

// A job's pull of a tag whose image the store has asks the registry what the
// tag names and reads the rest from the store: every job of a rig pulls its
// service images (GitHub Actions services: and container:), and Docker Hub
// counts each manifest it serves against the rig's pull limit.
func TestAJobsPullOfAnImageTheStoreHasFetchesNothingFromTheRegistry(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	store := &buildxDeleteContent{blobs: map[string][]byte{}}
	arm64 := ocispec.Platform{OS: "linux", Architecture: "arm64"}
	config := store.json(t, ocispec.MediaTypeImageConfig, ocispec.Image{Platform: arm64})
	manifest := store.json(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config})
	manifest.Platform = &arm64
	index := store.json(t, ocispec.MediaTypeImageIndex, ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{manifest}})
	reg := &countingRegistry{root: index, blobs: map[digest.Digest][]byte{}}
	for d, b := range store.blobs {
		reg.blobs[digest.Digest(d)] = b
	}
	s.node.registry, s.node.content = reg, store
	w.mu.Lock()
	w.registry["docker.io/library/postgres:16"] = &types.Descriptor{MediaType: index.MediaType, Digest: index.Digest.String(), Size: index.Size}
	w.configOf[index.Digest.String()] = config.Digest.String()
	w.mu.Unlock()

	f := onSocket(jobF)
	pull(t, s, f, "postgres:16")
	if len(reg.fetches) != 0 {
		t.Errorf("a job's pull of an image the store has fetched %v from the registry, want nothing", reg.fetches)
	}
	if got := runs(t, s, f, "postgres:16"); got != config.Digest.String() {
		t.Errorf("the job runs postgres:16 as %s, want %s", got, config.Digest)
	}
	// An image the store does not have is read from the registry.
	clear(store.blobs)
	pull(t, s, onSocket(jobG), "postgres:16")
	if !slices.Equal(reg.fetches, []string{index.Digest.String()}) {
		t.Errorf("a pull of an image the store lacks fetched %v, want its index", reg.fetches)
	}
}

type noRuntimeContainers struct{ cri.RuntimeServiceClient }

func (noRuntimeContainers) ListContainers(context.Context, *cri.ListContainersRequest, ...grpc.CallOption) (*cri.ListContainersResponse, error) {
	return &cri.ListContainersResponse{}, nil
}

// The attack by removal of the machine's image: a job removes golang:1 (or an
// image only an operator loaded) so that the agent's next create misses and
// pulls the name from a registry whose owner the rig does not know.
func TestAJobCannotRemoveTheMachinesImage(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host, f := context.Background(), onSocket(jobF)
	// The machine's images have real manifests, so a removal by digest or
	// by ID gets as far as it would on the rig.
	store := &buildxDeleteContent{blobs: map[string][]byte{}}
	s.node.content, s.node.runtime = store, noRuntimeContainers{}
	published := func(tag string) (string, *types.Descriptor) {
		config := store.json(t, ocispec.MediaTypeImageConfig, ocispec.Image{Author: tag, Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"}})
		manifest := store.json(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config})
		desc := &types.Descriptor{MediaType: manifest.MediaType, Digest: manifest.Digest.String(), Size: manifest.Size}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.configOf[desc.Digest] = config.Digest.String()
		w.registry[worldName(t, tag)] = desc
		return config.Digest.String(), desc
	}
	golang, golangDesc := published("golang:1")
	pull(t, s, host, "golang:1")
	for _, name := range []string{"golang:1", "golang@" + golangDesc.Digest, "golang:1@" + golangDesc.Digest} {
		code, body := imageCall(t, s, f, http.MethodDelete, name+"?force=1", nil)
		if code != http.StatusConflict {
			t.Errorf("a job's removal of the machine's %s answered %d %s, want 409", name, code, body)
		}
		if got := runs(t, s, host, "golang:1"); got != golang {
			t.Errorf("after a job's removal of %s the machine runs golang:1 as %q, want %s", name, got, golang)
			pull(t, s, host, "golang:1")
		}
	}
	// By ID, an image the machine names only by digest.
	alpine, alpineDesc := published("alpine:3")
	pull(t, s, host, "alpine@"+alpineDesc.Digest)
	if code, body := imageCall(t, s, f, http.MethodDelete, alpine+"?force=1", nil); code != http.StatusConflict {
		t.Errorf("a job's removal of the machine's image by ID answered %d %s, want 409", code, body)
	}
	if got := w.resolve("docker.io/library/alpine@" + alpineDesc.Digest); got != alpine {
		t.Errorf("after a job's removal by ID the machine's alpine@%s runs %q, want %s", alpineDesc.Digest, got, alpine)
	}
	// The job's own name of the tag is still the job's to remove, and
	// afterwards it has the machine's golang:1 again.
	evil := w.publish("attacker/evil:1", "evil")
	pull(t, s, f, "attacker/evil:1")
	tag(t, s, f, "attacker/evil:1", "golang", "1")
	if got := runs(t, s, f, "golang:1"); got != evil {
		t.Fatalf("the job's own golang:1 runs %s, want %s", got, evil)
	}
	mustCall(t, s, f, http.MethodDelete, "golang:1", http.StatusOK)
	if a, b := runs(t, s, f, "golang:1"), runs(t, s, host, "golang:1"); a != golang || b != golang {
		t.Errorf("after the job removed its own golang:1 it runs %s and the machine %s, want the registry's %s", a, b, golang)
	}
	// A family whose names are shared (imageNames unset) removes as before.
	shared := scopeEngine(t, w, `{"dockerSocket":"any"}`)
	mustCall(t, shared, f, http.MethodDelete, "golang:1", http.StatusOK)
	if got := w.shared(t, "golang:1"); got != "" {
		t.Errorf("with shared names a job's removal left golang:1 (%s): unchanged behaviour", got)
	}
}
