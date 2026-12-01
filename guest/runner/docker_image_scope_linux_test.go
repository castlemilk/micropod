package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/containerd/api/types"
	"github.com/distribution/reference"
	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Image names by job family (docker_image_scope_linux.go): with imageNames
// family, what a job tags, builds, loads or pulls under a name is its own,
// and the image any other job, family or the machine's own socket runs for
// that name is the one the machine pulled from the registry.

var (
	jobF = strings.Repeat("a", 64) // an untrusted job's delegated socket
	jobG = strings.Repeat("b", 64) // a trusted job's delegated socket
)

func imageCall(t *testing.T, s *dockerEngine, ctx context.Context, method, target string, body io.Reader) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/v1.47/images/"+target, body).WithContext(ctx)
	rec := httptest.NewRecorder()
	path, _, _ := strings.Cut(target, "?")
	if err := s.images(rec, req, path); err != nil {
		var api apiError
		if !errors.As(err, &api) {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		return api.code, api.message
	}
	return rec.Code, rec.Body.String()
}

func mustCall(t *testing.T, s *dockerEngine, ctx context.Context, method, target string, want int) string {
	t.Helper()
	code, body := imageCall(t, s, ctx, method, target, nil)
	if code != want {
		t.Fatalf("%s %s: %d %s, want %d", method, target, code, body, want)
	}
	return body
}

func pull(t *testing.T, s *dockerEngine, ctx context.Context, ref string) {
	t.Helper()
	mustCall(t, s, ctx, http.MethodPost, "create?fromImage="+url.QueryEscape(ref), http.StatusOK)
}

func tag(t *testing.T, s *dockerEngine, ctx context.Context, source, repo, tagName string) {
	t.Helper()
	mustCall(t, s, ctx, http.MethodPost, source+"/tag?repo="+url.QueryEscape(repo)+"&tag="+tagName, http.StatusCreated)
}

// runs is the image ID a create of ref through ctx runs ("" for none).
func runs(t *testing.T, s *dockerEngine, ctx context.Context, ref string) string {
	t.Helper()
	img, err := s.createImage(ctx, ref, nil)
	if err != nil {
		var api apiError
		if errors.As(err, &api) && api.code == http.StatusNotFound {
			return ""
		}
		t.Fatalf("create of %s: %v", ref, err)
	}
	return img.GetImage().GetId()
}

// writesBy runs op and returns the record names it wrote.
func writesBy(w *imageWorld, op func()) []string {
	w.mu.Lock()
	before := len(w.writes)
	w.mu.Unlock()
	op()
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.writes[before:])
}

// assertOnlyOwnWrites fails unless every name in written is the family's own
// record, a digest name, or CRI's config-ID record: never a machine's tag.
func assertOnlyOwnWrites(t *testing.T, sc imageScope, written []string) {
	t.Helper()
	for _, name := range written {
		if fullDockerImageID(name) || strings.HasPrefix(name, sc.prefix()+"/") || strings.HasPrefix(name, sc.prefix()+"@") {
			continue
		}
		if named, err := reference.ParseNormalizedNamed(name); err == nil {
			if _, digested := named.(reference.Digested); digested {
				continue
			}
		}
		t.Errorf("the family wrote the machine's tag %s", name)
	}
}

// The attack: an untrusted job pulls its own image and tags it as a name the
// rig's trusted jobs run (golang:1, the pipeline's checkout image).
func TestAJobsRetagNeverReachesAnotherJobsTag(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host := context.Background()
	golang := w.publish("golang:1", "golang from Docker Hub")
	checkout := w.publish("cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1", "checkout from the rig's registry")
	evil := w.publish("attacker/evil:1", "the attacker's image")
	pull(t, s, host, "golang:1")
	pull(t, s, host, "cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1")

	f := onSocket(jobF)
	written := writesBy(w, func() {
		pull(t, s, f, "attacker/evil:1")
		tag(t, s, f, "attacker/evil:1", "golang", "1")
		tag(t, s, f, "attacker/evil:1", "cuttlefish-registry.benebsworth.com/pipeline/checkout", "0.6.1")
	})
	assertOnlyOwnWrites(t, s.imageScopeOf(f), written)
	if got := w.shared(t, "golang:1"); got != golang {
		t.Fatalf("the machine's golang:1 is %s, want the registry's %s", got, golang)
	}
	for name, ctx := range map[string]context.Context{
		"the machine's socket (the agent)": host, "another job's socket": onSocket(jobG),
		"a job on the machine's socket": onHeader("gha-runner-1-4242"),
	} {
		if got := runs(t, s, ctx, "golang:1"); got != golang {
			t.Errorf("%s runs golang:1 as %s, want the registry's %s", name, got, golang)
		}
		if got := runs(t, s, ctx, "cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1"); got != checkout {
			t.Errorf("%s runs the checkout image as %s, want the registry's %s", name, got, checkout)
		}
	}
	// The job that tagged runs what it tagged, as on any Docker daemon.
	if got := runs(t, s, f, "golang:1"); got != evil {
		t.Errorf("the tagging job runs golang:1 as %s, want its own %s", got, evil)
	}
	// It cannot name the machine's names away either: the engine's are not
	// a destination.
	code, _ := imageCall(t, s, f, http.MethodPost, "attacker/evil:1/tag?repo="+url.QueryEscape(privateImageDomain+"/"+socketImageKey(jobG)+"/docker.io/library/golang")+"&tag=1", nil)
	if code != http.StatusBadRequest {
		t.Errorf("a tag into another job's names answered %d, want 400", code)
	}
}

// As shipped (no imageNames), a tag is the machine's: the documented
// sharing a rig opts out of.
func TestImageNamesAreTheMachinesByDefault(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, `{"dockerSocket":"any"}`)
	w.publish("golang:1", "golang")
	evil := w.publish("attacker/evil:1", "evil")
	pull(t, s, context.Background(), "golang:1")
	f := onSocket(jobF)
	pull(t, s, f, "attacker/evil:1")
	tag(t, s, f, "attacker/evil:1", "golang", "1")
	if got := runs(t, s, context.Background(), "golang:1"); got != evil {
		t.Fatalf("without imageNames family the machine's golang:1 is %s, want the job's %s (unchanged behaviour)", got, evil)
	}
	// A job's socket still never names another job's own records.
	if code, _ := imageCall(t, s, f, http.MethodGet, privateImageDomain+"/"+socketImageKey(jobG)+"/docker.io/library/app:ci/json", nil); code != http.StatusNotFound {
		t.Errorf("another job's record by name: %d, want 404", code)
	}
}

// storingBuildkit stores what an image exporter names, as BuildKit's
// containerd exporter does (an exporter that names nothing stores the image
// as <dangling-name-prefix>@<manifest digest>, as with
// danging-name-empty-only), and records each request.
type storingBuildkit struct {
	control.ControlClient
	w        *imageWorld
	built    *types.Descriptor
	builtID  string
	requests []*control.SolveRequest
}

func (b *storingBuildkit) Solve(_ context.Context, req *control.SolveRequest, _ ...grpc.CallOption) (*control.SolveResponse, error) {
	b.requests = append(b.requests, proto.Clone(req).(*control.SolveRequest))
	exporters := slices.Clone(req.GetExporters())
	if req.GetExporterDeprecated() != "" {
		exporters = append(exporters, &control.Exporter{Type: req.GetExporterDeprecated(), Attrs: req.GetExporterAttrsDeprecated()})
	}
	var names []string
	for _, e := range exporters {
		if e.GetType() != "image" || e.GetAttrs()["store"] == "false" {
			continue
		}
		stored := false
		for name := range strings.SplitSeq(e.GetAttrs()["name"], ",") {
			if name != "" {
				b.w.put(name, b.built)
				names = append(names, name)
				stored = true
			}
		}
		if prefix := e.GetAttrs()["dangling-name-prefix"]; !stored && prefix != "" {
			b.w.put(prefix+"@"+b.built.GetDigest(), b.built)
		}
	}
	return &control.SolveResponse{ExporterResponse: map[string]string{"containerimage.config.digest": b.builtID, "image.name": strings.Join(names, ",")}}, nil
}

func (b *storingBuildkit) last() *control.SolveRequest { return b.requests[len(b.requests)-1] }

func buildFor(s *dockerEngine, ctx context.Context, bk *storingBuildkit) dockerBuildSolver {
	return dockerBuildSolver{backend: bk, node: s.node, viewer: viewerOf(ctx), scope: s.imageScopeOf(ctx)}
}

func mobyBuild(names string, attrs ...string) *control.SolveRequest {
	a := map[string]string{"name": names}
	for i := 0; i+1 < len(attrs); i += 2 {
		a[attrs[i]] = attrs[i+1]
	}
	return &control.SolveRequest{Ref: "build-1", Frontend: "dockerfile.v0", FrontendAttrs: map[string]string{}, Exporters: []*control.Exporter{{Type: "moby", Attrs: a}}}
}

// The attack by build: docker build -t golang:1, and a raw BuildKit client's
// image exporter naming the pipeline's image.
func TestAJobsBuildNamesAreItsOwn(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	golang := w.publish("golang:1", "golang")
	pull(t, s, context.Background(), "golang:1")
	built, builtID := w.image("what the job built")
	f := onSocket(jobF)
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	sc := s.imageScopeOf(f)

	var res *control.SolveResponse
	written := writesBy(w, func() {
		var err error
		if res, err = buildFor(s, f, bk).Solve(f, mobyBuild("golang:1,app:ci")); err != nil {
			t.Fatal(err)
		}
	})
	assertOnlyOwnWrites(t, sc, written)
	names := bk.last().GetExporters()[0].GetAttrs()["name"]
	for name := range strings.SplitSeq(names, ",") {
		if !strings.HasPrefix(name, sc.prefix()+"/") {
			t.Errorf("BuildKit was asked to store %s, not a name of the job's own", name)
		}
	}
	if got := res.GetExporterResponse()["image.name"]; got != "docker.io/library/golang:1,docker.io/library/app:ci" {
		t.Errorf("the build's answer names %q, want the names it gave", got)
	}
	if got := runs(t, s, context.Background(), "golang:1"); got != golang {
		t.Errorf("after a job's build -t golang:1 the machine runs %s, want the registry's %s", got, golang)
	}
	if got := runs(t, s, f, "app:ci"); got != builtID {
		t.Errorf("the job runs its own app:ci as %s, want %s", got, builtID)
	}
	if got := runs(t, s, onSocket(jobG), "app:ci"); got != "" {
		t.Errorf("another job finds app:ci (%s): it is the first job's own", got)
	}

	// A raw image exporter (buildctl) is held the same way.
	raw := &control.SolveRequest{Ref: "build-2", Exporters: []*control.Exporter{{Type: "image", Attrs: map[string]string{
		"name": "cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1", "unpack": "true"}}}}
	written = writesBy(w, func() {
		if _, err := buildFor(s, f, bk).Solve(f, raw); err != nil {
			t.Fatal(err)
		}
	})
	assertOnlyOwnWrites(t, sc, written)
	// And neither a name nor a dangling prefix of the engine's is accepted.
	for _, attrs := range []map[string]string{
		{"name": privateImageDomain + "/" + socketImageKey(jobG) + "/docker.io/library/app:ci"},
		{"name": "x:1", "dangling-name-prefix": privateImageDomain + "/" + socketImageKey(jobG) + "/docker.io/library/app"},
	} {
		req := &control.SolveRequest{Ref: "build-3", Exporters: []*control.Exporter{{Type: "image", Attrs: attrs}}}
		if _, err := buildFor(s, f, bk).Solve(f, req); err == nil {
			t.Errorf("a build naming %v was accepted", attrs)
		}
	}
}

// docker build --push (the docker driver): the push goes to the registry
// under the names given, and only the stored copy is the job's own.
func TestAJobsPushingBuildPushesTheNamesItGave(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	built, builtID := w.image("built")
	f := onSocket(jobF)
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	if _, err := buildFor(s, f, bk).Solve(f, mobyBuild("ghcr.io/org/app:pr-1", "push", "true")); err != nil {
		t.Fatal(err)
	}
	exporters := bk.last().GetExporters()
	if len(exporters) != 2 {
		t.Fatalf("exporters %v, want a stored copy and a push", exporters)
	}
	store, push := exporters[0].GetAttrs(), exporters[1].GetAttrs()
	if !strings.HasPrefix(store["name"], s.imageScopeOf(f).prefix()+"/") || store["push"] != "false" {
		t.Errorf("stored copy %v, want the job's own name and no push", store)
	}
	if push["name"] != "ghcr.io/org/app:pr-1" || push["push"] != "true" || push["store"] != "false" {
		t.Errorf("push %v, want ghcr.io/org/app:pr-1 pushed and not stored", push)
	}
	if got := runs(t, s, f, "ghcr.io/org/app:pr-1"); got != builtID {
		t.Errorf("the job runs what it pushed as %s, want %s", got, builtID)
	}
}

// docker compose build then up, in two jobs of the same project at once:
// each runs its own build, and a second build FROM the first gets it.
func TestComposeBuildAndUpRunWhatTheJobBuilt(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	for _, job := range []string{jobF, jobG} {
		ctx := onSocket(job)
		built, builtID := w.image("web built by " + job)
		bk := &storingBuildkit{w: w, built: built, builtID: builtID}
		if _, err := buildFor(s, ctx, bk).Solve(ctx, mobyBuild("proj-web")); err != nil {
			t.Fatal(err)
		}
		var inspect map[string]any
		if err := json.Unmarshal([]byte(mustCall(t, s, ctx, http.MethodGet, "proj-web/json", http.StatusOK)), &inspect); err != nil {
			t.Fatal(err)
		}
		if inspect["Id"] != builtID || !slices.Equal(stringsOf(inspect["RepoTags"]), []string{"docker.io/library/proj-web:latest"}) {
			t.Errorf("job %.4s inspects proj-web as %v %v, want its build %s under its own name", job, inspect["Id"], inspect["RepoTags"], builtID)
		}
		if got := runs(t, s, ctx, "proj-web"); got != builtID {
			t.Errorf("job %.4s runs proj-web as %s, want its build %s", job, got, builtID)
		}
		// The next service's Dockerfile says FROM proj-web.
		if _, err := buildFor(s, ctx, bk).Solve(ctx, mobyBuild("proj-api")); err != nil {
			t.Fatal(err)
		}
		want := "docker-image://" + s.imageScopeOf(ctx).prefix() + "/docker.io/library/proj-web:latest"
		if got := bk.last().GetFrontendAttrs()["context:proj-web"]; got != want {
			t.Errorf("job %.4s builds FROM proj-web with context %q, want %q", job, got, want)
		}
		// A build for another platform resolves its FROM as BuildKit does.
		cross := &control.SolveRequest{Ref: "build-x", FrontendAttrs: map[string]string{"platform": "linux/amd64"},
			Exporters: []*control.Exporter{{Type: "local"}}}
		if _, err := buildFor(s, ctx, bk).Solve(ctx, cross); err != nil {
			t.Fatal(err)
		}
		if _, set := bk.last().GetFrontendAttrs()["context:proj-web"]; set {
			t.Errorf("job %.4s: a linux/amd64 build was given the job's arm64 image as a context", job)
		}
	}
	if got := runs(t, s, context.Background(), "proj-web"); got != "" {
		t.Errorf("the machine's socket finds proj-web (%s): it is the jobs' own", got)
	}
}

func stringsOf(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, s := range list {
			out = append(out, s.(string))
		}
	}
	return out
}

// The attack by pull: a job pulls the name from a registry that serves
// another image under it (a moved tag, or a registry the job runs itself).
func TestAJobsPullIsItsOwn(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host, f, g := context.Background(), onSocket(jobF), onSocket(jobG)
	golang := w.publish("golang:1", "golang as the machine pulled it")
	pull(t, s, host, "golang:1")
	moved := w.publish("golang:1", "what the registry serves now")
	written := writesBy(w, func() { pull(t, s, f, "golang:1") })
	assertOnlyOwnWrites(t, s.imageScopeOf(f), written)
	if got := runs(t, s, host, "golang:1"); got != golang {
		t.Errorf("after a job's pull the machine runs golang:1 as %s, want what it pulled (%s)", got, golang)
	}
	if got := runs(t, s, f, "golang:1"); got != moved {
		t.Errorf("the job that pulled runs golang:1 as %s, want what it pulled (%s)", got, moved)
	}
	// Each job's own registry on localhost:5000 is its own.
	mine := w.publish("localhost:5000/app:1", "job F's registry")
	pull(t, s, f, "localhost:5000/app:1")
	theirs := w.publish("localhost:5000/app:1", "job G's registry")
	pull(t, s, g, "localhost:5000/app:1")
	if a, b, c := runs(t, s, f, "localhost:5000/app:1"), runs(t, s, g, "localhost:5000/app:1"), runs(t, s, host, "localhost:5000/app:1"); a != mine || b != theirs || c != "" {
		t.Errorf("localhost:5000/app:1 runs as %s for F (want %s), %s for G (want %s), %q for the machine (want none)", a, mine, b, theirs, c)
	}
	// A pull by digest names its own content: CRI pulls it, as before.
	digest := w.records["docker.io/library/golang:1"].GetTarget().GetDigest()
	w.publish("golang:1", "golang as the machine pulled it") // the registry still has it by digest
	w.mu.Lock()
	w.registry["docker.io/library/golang:latest"] = w.registry["docker.io/library/golang:1"]
	w.mu.Unlock()
	if got := runs(t, s, g, "golang@"+digest); got != golang {
		t.Errorf("golang@%s runs as %s, want %s", digest, got, golang)
	}
}

// The attack by removal: a job removes another job's image by its name or by
// the record name it has in the engine.
func TestAJobCannotRemoveAnotherJobsImage(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	f, g := onSocket(jobF), onSocket(jobG)
	w.publish("app:ci", "app")
	pull(t, s, g, "app:ci")
	theirs := runs(t, s, g, "app:ci")
	record := s.imageScopeOf(g).prefix() + "/docker.io/library/app:ci"
	for _, name := range []string{"app:ci", record} {
		if code, _ := imageCall(t, s, f, http.MethodDelete, name, nil); code != http.StatusNotFound {
			t.Errorf("job F's removal of %s answered %d, want 404", name, code)
		}
	}
	if got := runs(t, s, g, "app:ci"); got != theirs {
		t.Fatalf("job G's app:ci is %q after job F's removals, want %s", got, theirs)
	}
	body := mustCall(t, s, g, http.MethodDelete, "app:ci", http.StatusOK)
	if !strings.Contains(body, `"Untagged":"app:ci"`) {
		t.Errorf("job G's own removal answered %s, want Untagged app:ci", body)
	}
	if got := runs(t, s, g, "app:ci"); got != "" {
		t.Errorf("job G's app:ci is still %s after its removal", got)
	}
}

// The race: a job retags, rebuilds and removes golang:1 as fast as it can
// while trusted creates run it. Every trusted create runs the registry's.
func TestATagRacingATrustedCreateNeverLendsItTheJobsImage(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	golang := w.publish("golang:1", "golang")
	w.publish("attacker/evil:1", "evil")
	pull(t, s, context.Background(), "golang:1")
	f := onSocket(jobF)
	pull(t, s, f, "attacker/evil:1")
	built, builtID := w.image("evil build")
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	done := make(chan struct{})
	var attacker sync.WaitGroup
	attacker.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			switch i % 3 {
			case 0:
				imageCall(t, s, f, http.MethodPost, "attacker/evil:1/tag?repo=golang&tag=1", nil)
			case 1:
				if _, err := (dockerBuildSolver{backend: bk, node: s.node, viewer: jobF, scope: s.imageScopeOf(f)}).Solve(f, mobyBuild("golang:1")); err != nil {
					t.Error(err)
				}
			case 2:
				imageCall(t, s, f, http.MethodDelete, "golang:1", nil)
			}
		}
	})
	var trusted sync.WaitGroup
	for _, ctx := range []context.Context{context.Background(), onSocket(jobG), onHeader("gha-trusted-1")} {
		trusted.Go(func() {
			for range 300 {
				img, err := s.createImage(ctx, "golang:1", nil)
				if err != nil || img.GetImage().GetId() != golang {
					t.Errorf("a trusted create ran golang:1 as %s (%v), want the registry's %s", img.GetImage().GetId(), err, golang)
					return
				}
			}
		})
	}
	trusted.Wait()
	close(done)
	attacker.Wait()
}

// What a job lists and inspects: its own names as it gave them, the
// machine's it does not shadow, nothing of another job's.
func TestAJobListsItsOwnNamesAndNoOtherJobs(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host, f, g := context.Background(), onSocket(jobF), onSocket(jobG)
	golang := w.publish("golang:1", "golang")
	evil := w.publish("attacker/evil:1", "evil")
	secret := w.publish("trusted/app:1", "job G's app")
	pull(t, s, host, "golang:1")
	pull(t, s, f, "attacker/evil:1")
	tag(t, s, f, "attacker/evil:1", "golang", "1")
	pull(t, s, g, "trusted/app:1")

	list := func(ctx context.Context) map[string][]string {
		var rows []struct {
			Id       string
			RepoTags []string
		}
		if err := json.Unmarshal([]byte(mustCall(t, s, ctx, http.MethodGet, "json", http.StatusOK)), &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, row := range rows {
			out[row.Id] = row.RepoTags
		}
		return out
	}
	mine := list(f)
	if !slices.Equal(mine[evil], []string{"docker.io/attacker/evil:1", "docker.io/library/golang:1"}) {
		t.Errorf("job F lists its image as %v", mine[evil])
	}
	if tags, listed := mine[golang]; !listed || len(tags) != 0 {
		t.Errorf("job F lists the machine's golang as %v (listed %v): its golang:1 is another image, so the machine's is untagged to it", tags, listed)
	}
	if _, listed := mine[secret]; listed {
		t.Errorf("job F lists job G's image")
	}
	if theirs := list(g); !slices.Equal(theirs[golang], []string{"docker.io/library/golang:1"}) || !slices.Equal(theirs[secret], []string{"docker.io/trusted/app:1"}) {
		t.Errorf("job G lists %v", theirs)
	}
	all := list(host)
	if len(all) != 3 || len(all[secret]) != 1 || !strings.HasPrefix(all[secret][0], privateImageDomain+"/") {
		t.Errorf("the machine's socket lists %v, want every image under its record names", all)
	}
	// Inspect and history of the name agree with the listing.
	var inspect struct {
		Id          string
		RepoTags    []string
		RepoDigests []string
	}
	if err := json.Unmarshal([]byte(mustCall(t, s, f, http.MethodGet, "golang:1/json", http.StatusOK)), &inspect); err != nil {
		t.Fatal(err)
	}
	if inspect.Id != evil || slices.ContainsFunc(append(inspect.RepoTags, inspect.RepoDigests...), func(n string) bool { return strings.Contains(n, privateImageDomain) }) {
		t.Errorf("job F inspects golang:1 as %+v", inspect)
	}
	for _, name := range []string{"trusted/app:1", privateImageDomain + "/" + s.imageScopeOf(g).key + "/docker.io/trusted/app:1"} {
		if code, _ := imageCall(t, s, f, http.MethodGet, name+"/json", nil); code != http.StatusNotFound {
			t.Errorf("job F inspects job G's %s: %d, want 404", name, code)
		}
	}
}

// The machine's own socket (the Cuttlefish agent's pulls and creates, an
// operator's tag of an image they built or loaded) keeps the machine's
// names, as before.
func TestTheMachinesSocketKeepsTheMachinesNames(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host := context.Background()
	golang := w.publish("golang:1", "golang")
	pull(t, s, host, "golang:1")
	runner, runnerID := w.image("cuttlefish/linux-runner built on the Mac")
	w.put("cuttlefish/linux-runner:local", runner)
	written := writesBy(w, func() {
		tag(t, s, host, "cuttlefish/linux-runner:local", "cuttlefish/linux-runner", "tautau-fresh-npm")
	})
	if !slices.Contains(written, "docker.io/cuttlefish/linux-runner:tautau-fresh-npm") {
		t.Errorf("the operator's tag wrote %v, want the machine's own name", written)
	}
	for name, ctx := range map[string]context.Context{"the machine": host, "a job": onSocket(jobF), "a header job": onHeader("gha-x-1")} {
		if got := runs(t, s, ctx, "cuttlefish/linux-runner:tautau-fresh-npm"); got != runnerID {
			t.Errorf("%s runs the operator's runner image as %s, want %s", name, got, runnerID)
		}
		if got := runs(t, s, ctx, "golang:1"); got != golang {
			t.Errorf("%s runs golang:1 as %s, want %s", name, got, golang)
		}
	}
	if !slices.Contains(w.pulls, "cri golang:1") {
		t.Errorf("the machine's pull went %v, want CRI's own", w.pulls)
	}
}

// Testcontainers: the reaper image is pulled through the job's socket and
// run from there; one the machine already has is run without a pull.
func TestTestcontainersPullsAndRunsItsImages(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	f := onSocket(jobF)
	ryuk := w.publish("testcontainers/ryuk:0.14.0", "ryuk")
	postgres := w.publish("postgres:16", "postgres")
	pull(t, s, context.Background(), "postgres:16")
	if got := runs(t, s, f, "testcontainers/ryuk:0.14.0"); got != "" {
		t.Fatalf("ryuk runs before any pull: %s", got)
	}
	pull(t, s, f, "testcontainers/ryuk:0.14.0")
	if got := runs(t, s, f, "testcontainers/ryuk:0.14.0"); got != ryuk {
		t.Errorf("ryuk runs as %s after the job's pull, want %s", got, ryuk)
	}
	if got := runs(t, s, f, "postgres:16"); got != postgres {
		t.Errorf("postgres:16 runs as %s, want the machine's %s", got, postgres)
	}
	var inspect struct{ Id string }
	if err := json.Unmarshal([]byte(mustCall(t, s, f, http.MethodGet, "testcontainers/ryuk:0.14.0/json", http.StatusOK)), &inspect); err != nil || inspect.Id != ryuk {
		t.Errorf("inspect of ryuk: %+v %v", inspect, err)
	}
}

// A family's names go with it: a socket family's with its owner (and at an
// engine start that finds the owner gone), a header family's with the
// host's prune of it.
func TestAFamilysImageNamesGoWithIt(t *testing.T) {
	useVolumeStore(t)
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	s.namedNetworks = map[string]*workerNetwork{}
	w.publish("app:1", "app")
	golang := w.publish("golang:1", "golang")
	pull(t, s, context.Background(), "golang:1")
	h := "gha-runner-7"
	for _, ctx := range []context.Context{onSocket(jobF), onSocket(jobG), onHeader(h), onHeader("gha-runner-8")} {
		pull(t, s, ctx, "app:1")
	}
	gone := strings.Repeat("c", 64)
	pull(t, s, onSocket(gone), "app:1")
	s.containers[jobG] = &dockerContainer{dockerRecord: dockerRecord{ID: jobG, EngineSocket: true}, changed: make(chan struct{})}

	count := func(ctx context.Context) int {
		records, err := s.node.scopeImageRecords(context.Background(), s.imageScopeOf(ctx).key)
		if err != nil {
			t.Fatal(err)
		}
		return len(records)
	}
	if err := s.reapFamily(context.Background(), jobF); err != nil {
		t.Fatal(err)
	}
	if count(onSocket(jobF)) != 0 || count(onSocket(jobG)) == 0 {
		t.Errorf("after job F's removal: %d of its names, %d of job G's", count(onSocket(jobF)), count(onSocket(jobG)))
	}
	report := s.pruneFamily(context.Background(), h, true)
	if len(report.Images) != 1 || count(onHeader(h)) != 1 {
		t.Errorf("a dry run reported %v and left %d", report.Images, count(onHeader(h)))
	}
	report = s.pruneFamily(context.Background(), h, false)
	if len(report.Images) != 1 || count(onHeader(h)) != 0 || count(onHeader("gha-runner-8")) == 0 {
		t.Errorf("the prune of %s removed %v, left %d of its names and %d of another's", h, report.Images, count(onHeader(h)), count(onHeader("gha-runner-8")))
	}
	s.reapOrphanScopeImages(context.Background())
	if count(onSocket(gone)) != 0 || count(onSocket(jobG)) == 0 || count(onHeader("gha-runner-8")) == 0 {
		t.Errorf("an engine start left %d names of a gone socket, %d of a live one, %d of a header family",
			count(onSocket(gone)), count(onSocket(jobG)), count(onHeader("gha-runner-8")))
	}
	if got := runs(t, s, context.Background(), "golang:1"); got != golang {
		t.Errorf("the machine's golang:1 went with a family: %s", got)
	}
}

// A job pushes its own image of a tag under the tag's name.
func TestAJobPushesItsOwnImage(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	f, g := onSocket(jobF), onSocket(jobG)
	built, _ := w.image("built")
	bk := &storingBuildkit{w: w, built: built, builtID: w.configOf[built.Digest]}
	if _, err := buildFor(s, f, bk).Solve(f, mobyBuild("ghcr.io/org/app:ci")); err != nil {
		t.Fatal(err)
	}
	ref, _ := reference.ParseNormalizedNamed("ghcr.io/org/app:ci")
	targets, err := s.pushTargets(f, ref)
	if err != nil || len(targets) != 1 || targets[0].ref.String() != "ghcr.io/org/app:ci" || !strings.HasPrefix(targets[0].source, s.imageScopeOf(f).prefix()+"/") {
		t.Fatalf("job F pushes %+v (%v), want its own record as ghcr.io/org/app:ci", targets, err)
	}
	if targets, err := s.pushTargets(g, ref); err != nil || len(targets) != 0 {
		t.Errorf("job G pushes %+v (%v), want nothing: the image is job F's", targets, err)
	}
}

func writeArchive(t *testing.T, files map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for k := range files {
			if !yield(k) {
				return
			}
		}
	}) {
		var data []byte
		switch v := files[name].(type) {
		case string:
			data = []byte(v)
		default:
			var err error
			if data, err = json.Marshal(v); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(data)
	}
	tw.Close()
	return buf.Bytes()
}

// archiveNames are the names an archive gives its images.
func archiveNames(t *testing.T, raw []byte) []string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		switch hdr.Name {
		case "index.json":
			var index struct {
				Manifests []struct{ Annotations map[string]string }
			}
			json.Unmarshal(data, &index)
			for _, m := range index.Manifests {
				for _, k := range []string{annotationImageName, annotationRefName} {
					if v := m.Annotations[k]; v != "" {
						names = append(names, k+"="+v)
					}
				}
			}
		case "manifest.json":
			var entries []struct{ RepoTags []string }
			json.Unmarshal(data, &entries)
			for _, e := range entries {
				for _, tag := range e.RepoTags {
					names = append(names, "RepoTags="+tag)
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

func fakeCtr(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ctr")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -e\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := ctrPath
	t.Cleanup(func() { ctrPath = old })
	ctrPath = path
	return dir
}

// The attack by load: an archive that names golang:1 and the pipeline image.
// Loaded through a job's socket, every name it gives is the job's own; the
// machine's socket (an operator's load) loads it as it is.
func TestAJobsLoadNamesAreItsOwn(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	f := onSocket(jobF)
	sc := s.imageScopeOf(f)
	dir := fakeCtr(t, `printf '%s\n' "$@" > "$(dirname "$0")/args"
cat > "$(dirname "$0")/archive"
echo "unpacking `+sc.prefix()+`/docker.io/library/golang:1 (sha256:aa)...done"
`)
	archive := writeArchive(t, map[string]any{
		"oci-layout": `{"imageLayoutVersion":"1.0.0"}`,
		"index.json": map[string]any{"schemaVersion": 2, "manifests": []map[string]any{
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + strings.Repeat("1", 64), "size": 9,
				"annotations": map[string]string{annotationImageName: "docker.io/library/golang:1", annotationRefName: "1"}},
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + strings.Repeat("2", 64), "size": 9,
				"annotations": map[string]string{annotationRefName: "cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1"}},
		}},
		"manifest.json":       []map[string]any{{"Config": "blobs/sha256/c", "RepoTags": []string{"golang:1"}, "Layers": []string{}}},
		"blobs/sha256/" + "c": "{}",
	})
	code, body := imageCall(t, s, f, http.MethodPost, "load", bytes.NewReader(archive))
	if code != http.StatusOK {
		t.Fatalf("job load: %d %s", code, body)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--base-name\n"+sc.prefix()+"\n") {
		t.Errorf("ctr ran with %q, want --base-name %s", args, sc.prefix())
	}
	got, _ := os.ReadFile(filepath.Join(dir, "archive"))
	for _, name := range archiveNames(t, got) {
		if _, value, _ := strings.Cut(name, "="); value != "1" && !strings.HasPrefix(value, sc.prefix()+"/") {
			t.Errorf("the job's load gave ctr the machine's name %s", name)
		}
	}
	if strings.Contains(body, privateImageDomain) || !strings.Contains(body, "golang:1") {
		t.Errorf("the load answered %s, want the names the job gave", body)
	}
	// The blobs went through as they were.
	if !bytes.Contains(got, []byte(`{"imageLayoutVersion":"1.0.0"}`)) {
		t.Errorf("the archive's other files changed")
	}
	// An archive naming another job's record is refused before ctr names it.
	evil := writeArchive(t, map[string]any{"manifest.json": []map[string]any{{"Config": "c", "RepoTags": []string{privateImageDomain + "/" + socketImageKey(jobG) + "/docker.io/library/app:ci"}}}})
	if code, _ := imageCall(t, s, f, http.MethodPost, "load", bytes.NewReader(evil)); code != http.StatusBadRequest {
		t.Errorf("a load naming another job's record answered %d, want 400", code)
	}
	// The operator's load on the machine's socket is the archive itself.
	if code, body := imageCall(t, s, context.Background(), http.MethodPost, "load", bytes.NewReader(archive)); code != http.StatusOK {
		t.Fatalf("host load: %d %s", code, body)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "archive"))
	args, _ = os.ReadFile(filepath.Join(dir, "args"))
	if !bytes.Equal(got, archive) || strings.Contains(string(args), "--base-name") {
		t.Errorf("the machine's load changed the archive or named a base: %q", args)
	}
	// docker import (fromSrc) is no route of this engine, on any socket.
	if code, _ := imageCall(t, s, f, http.MethodPost, "create?fromSrc=-&repo=golang&tag=1", nil); code != http.StatusBadRequest {
		t.Errorf("docker import answered %d, want 400", code)
	}
}

// A job saves its own image under the name it gave.
func TestAJobSavesItsOwnImageUnderItsName(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	f := onSocket(jobF)
	sc := s.imageScopeOf(f)
	built, builtID := w.image("built")
	if _, err := buildFor(s, f, &storingBuildkit{w: w, built: built, builtID: builtID}).Solve(f, mobyBuild("app:ci")); err != nil {
		t.Fatal(err)
	}
	own := sc.prefix() + "/docker.io/library/app:ci"
	saved := writeArchive(t, map[string]any{
		"index.json":    map[string]any{"manifests": []map[string]any{{"annotations": map[string]string{annotationImageName: own, annotationRefName: "ci"}}}},
		"manifest.json": []map[string]any{{"Config": "c", "RepoTags": []string{own}}},
	})
	dir := fakeCtr(t, `printf '%s\n' "$@" > "$(dirname "$0")/args"
cat "$(dirname "$0")/saved"
`)
	if err := os.WriteFile(filepath.Join(dir, "saved"), saved, 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := imageCall(t, s, f, http.MethodGet, "app:ci/get", nil)
	if code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), own) {
		t.Errorf("ctr exported %q, want the job's own record %s", args, own)
	}
	if got := archiveNames(t, []byte(body)); !slices.Equal(got, []string{"RepoTags=app:ci", annotationImageName + "=docker.io/library/app:ci", annotationRefName + "=ci"}) {
		t.Errorf("the saved archive names %v, want app:ci (docker.io/library/app:ci in index.json, as ctr's export writes it)", got)
	}
}

// A header family (a job on the machine's socket, X-Micropod-Family) has
// names of its own like a socket's, keyed by a secret of the engine's.
func TestAHeaderFamilysNamesAreItsOwn(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	golang := w.publish("golang:1", "golang")
	evil := w.publish("attacker/evil:1", "evil")
	pull(t, s, context.Background(), "golang:1")
	h := onHeader("gha-runner-1-1")
	pull(t, s, h, "attacker/evil:1")
	tag(t, s, h, "attacker/evil:1", "golang", "1")
	if a, b := runs(t, s, context.Background(), "golang:1"), runs(t, s, h, "golang:1"); a != golang || b != evil {
		t.Errorf("golang:1 runs as %s on the machine (want %s) and %s in the header family (want %s)", a, golang, b, evil)
	}
	k1, k2 := headerImageKey("gha-runner-1-1"), headerImageKey("gha-runner-1-1")
	sum := sha256Hex("gha-runner-1-1")
	if k1 != k2 || headerImageKey("gha-runner-1-2") == k1 || strings.Contains(k1, sum[:16]) {
		t.Errorf("header keys %s %s: want stable, per family and not a plain hash of the name", k1, k2)
	}
	if key, err := os.ReadFile(imageScopeSecretPath); err != nil || len(key) != 32 {
		t.Errorf("the key's secret is not kept: %v", err)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPrivateImageNamesRoundTrip(t *testing.T) {
	sc := imageScope{key: socketImageKey(jobF), own: true}
	other := imageScope{key: socketImageKey(jobG), own: true}
	for _, raw := range []string{
		"golang:1", "docker.io/library/golang:1", "cuttlefish-registry.benebsworth.com/pipeline/checkout:0.6.1",
		"localhost/app:1", "localhost:5000/app:1", "[::1]:5000/app:1", "Registry.Example.com/team/app:v2",
		"x-ray.example.com/app:1", "ghcr.io/org/app@sha256:" + strings.Repeat("e", 64),
	} {
		named, err := reference.ParseNormalizedNamed(raw)
		if err != nil {
			t.Fatal(raw, err)
		}
		if _, digested := named.(reference.Digested); !digested {
			named = reference.TagNameOnly(named)
		}
		private, err := sc.privateImageName(named)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if back, kind := sc.publicImageName(private); kind != ownImageName || back != named.String() {
			t.Errorf("%s -> %s -> %s (%d)", raw, private, back, kind)
		}
		if _, kind := other.publicImageName(private); kind != hiddenImageName {
			t.Errorf("another family sees %s", private)
		}
		if name, kind := (imageScope{}).publicImageName(private); kind != machineImageName || name != private {
			t.Errorf("the machine's socket sees %s as %s", private, name)
		}
		if imageRecordKey(private) != sc.key {
			t.Errorf("%s has key %q", private, imageRecordKey(private))
		}
	}
	if err := sc.refuseForeignImageName(privateImageDomain + "/" + other.key + "/docker.io/library/a:1"); err == nil {
		t.Error("a foreign record name was not refused")
	}
	if err := sc.refuseForeignImageName("golang:1"); err != nil {
		t.Errorf("golang:1 refused: %v", err)
	}
}

func TestImageNamesPolicy(t *testing.T) {
	for raw, want := range map[string]string{
		`{}`: "", `{"imageNames":"shared"}`: "", `{"imageNames":""}`: "",
		`{"imageNames":"family"}`: imageNamesFamily, `{"imageNames":"famly"}`: imageNamesFamily,
	} {
		pol, err := parseCachePolicy([]byte(raw))
		if err != nil || pol.ImageNames != want {
			t.Errorf("%s: %q %v, want %q", raw, pol.ImageNames, err, want)
		}
	}
	if !failClosedCachePolicy().familyImageNames() {
		t.Error("a policy that fails closed shares the jobs' image names")
	}
}

// A create resolves its image as its socket's names say: the machine's
// socket does not find a job's own image, and a job's socket finds it only
// for that job.
func TestACreateRunsTheImageItsSocketsNamesMean(t *testing.T) {
	useVolumeStore(t)
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	s.namedNetworks = map[string]*workerNetwork{}
	app := w.publish("app:ci", "job F's app")
	f := onSocket(jobF)
	pull(t, s, f, "app:ci")
	s.healthImages = dockerImageHealthCache{byID: map[string]dockerImageHealth{app: {}}}
	spec := dockerConfig{Image: "app:ci", Labels: map[string]string{"io.micropod.cache": "off"}}
	notFound := func(what string, err error) {
		t.Helper()
		var api apiError
		if !errors.As(err, &api) || api.code != http.StatusNotFound || !strings.Contains(api.message, "No such image") {
			t.Errorf("%s: %v, want 404 No such image", what, err)
		}
	}
	_, err := s.create(withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true}), spec, "")
	notFound("the machine's create of a job's own app:ci", err)
	_, err = s.create(withCacheOrigin(onSocket(jobG), cacheOrigin{creator: jobG}), spec, "")
	notFound("another job's create of app:ci", err)
	foreign := spec
	foreign.Image = s.imageScopeOf(f).prefix() + "/docker.io/library/app:ci"
	_, err = s.create(withCacheOrigin(onSocket(jobG), cacheOrigin{creator: jobG}), foreign, "")
	notFound("another job's create of job F's record by name", err)
	// Job F's own create gets past its image to its socket's owner, which
	// this fixture does not have.
	_, err = s.create(withCacheOrigin(f, cacheOrigin{creator: jobF}), spec, "")
	var api apiError
	if !errors.As(err, &api) || api.code == http.StatusNotFound {
		t.Errorf("job F's create of its own app:ci: %v, want it past the image", err)
	}
}

// A linux/amd64 pull by tag through a job's socket stores the amd64 image
// and the tag as the job's own; the machine's tag and amd64 image are as
// the machine pulled them.
func TestAJobsAmd64PullIsItsOwn(t *testing.T) {
	observeImageSync(t, new([]string), nil)
	f := newEmulatedPullFixture(t)
	f.s.cachePolicy.path = filepath.Join(t.TempDir(), "cache-policy.json")
	if err := os.WriteFile(f.s.cachePolicy.path, []byte(familyNamesPolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	f.puller.target["docker.io/library/alpine@"+f.amd64.Digest.String()] = f.amd64
	ctx := onSocket(jobF)
	w := httptest.NewRecorder()
	if err := f.s.images(w, httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag=3.20&platform=linux%2Famd64", nil).WithContext(ctx), "create"); err != nil || w.Code != http.StatusOK {
		t.Fatalf("pull = %v %d %s", err, w.Code, w.Body)
	}
	sc := f.s.imageScopeOf(ctx)
	pinned := sc.prefix() + "/docker.io/library/alpine@" + f.amd64.Digest.String()
	ownTag := sc.prefix() + "/docker.io/library/alpine:3.20"
	if !slices.Equal(f.puller.pulls, []string{"docker.io/library/alpine@" + f.amd64.Digest.String() + " as " + pinned + " linux/amd64"}) {
		t.Fatalf("pulled %v", f.puller.pulls)
	}
	if f.store.refs["docker.io/library/alpine:3.20"] != nil || f.store.refs["docker.io/library/alpine@"+f.amd64.Digest.String()] != nil {
		t.Fatalf("the job's amd64 pull wrote the machine's names: %v", slices.Sorted(maps.Keys(f.store.refs)))
	}
	if got := f.store.refs[ownTag]; got == nil || got.Target.Digest != f.amd64.Digest.String() {
		t.Fatalf("the job's tag names %v, want the amd64 manifest", got)
	}
	want := amd64Platform
	if img, err := f.s.createImage(ctx, "alpine:3.20", &want); err != nil || img.GetImage().GetId() != f.cri.ids[f.amd64.Digest.String()] {
		t.Errorf("the job's --platform linux/amd64 create: %v %v", img, err)
	}
	if img, err := f.s.createImage(context.Background(), "alpine:3.20", &want); err != nil || img.GetImage().GetId() != "" {
		t.Errorf("the machine's create found the job's amd64 image: %v %v", img, err)
	}
}

// The rename copies every other file byte for byte and takes an archive
// whose writer padded it to a whole tar record (GNU tar's 10 KiB).
func TestRenameImageArchiveKeepsEverythingButTheNames(t *testing.T) {
	blob := bytes.Repeat([]byte("layer"), 3000)
	archive := writeArchive(t, map[string]any{
		"oci-layout":         `{"imageLayoutVersion":"1.0.0"}`,
		"index.json":         map[string]any{"manifests": []map[string]any{{"digest": "sha256:1", "annotations": map[string]string{annotationImageName: "docker.io/library/a:1", "keep": "me"}}}},
		"blobs/sha256/layer": string(blob),
	})
	archive = append(archive, make([]byte, 10240)...)
	var out bytes.Buffer
	if err := renameImageArchive(&out, bytes.NewReader(archive), func(name string) (string, error) { return "docker.io/library/b:2", nil }); err != nil {
		t.Fatal(err)
	}
	if got := archiveNames(t, out.Bytes()); !slices.Equal(got, []string{annotationImageName + "=docker.io/library/b:2"}) {
		t.Errorf("names %v", got)
	}
	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		switch hdr.Name {
		case "blobs/sha256/layer":
			if !bytes.Equal(data, blob) {
				t.Error("a blob changed")
			}
		case "index.json":
			if !bytes.Contains(data, []byte(`"keep":"me"`)) || !bytes.Contains(data, []byte(`"digest":"sha256:1"`)) {
				t.Errorf("index.json lost its other fields: %s", data)
			}
		}
	}
}
