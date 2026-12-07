package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/distribution/reference"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/cassette"
)

// `docker buildx imagetools inspect` against recorded registry content
// (testdata/imagetools/registry.json), read through a fake Micropod engine's
// registry reads, compared with what buildx v0.39.1 printed for the same
// bytes (testdata/imagetools/oracle.json).

type imagetoolsFixture struct {
	Manifests []struct {
		Ref       string `json:"ref"`
		MediaType string `json:"mediaType"`
		Text      string `json:"text"`
	} `json:"manifests"`
	Blobs []struct {
		Repository string `json:"repository"`
		Text       string `json:"text"`
	} `json:"blobs"`
}

type imagetoolsStep struct {
	Args   []string `json:"args"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
	Code   int      `json:"code"`
	// Why says why stderr differs from buildx's.
	Why string `json:"why,omitempty"`
}

func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func readTestdata(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "imagetools", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

// imagetoolsRegistry is the recorded content, as the fake engine's
// registry reads find it.
func imagetoolsRegistry(t *testing.T) (*fakeengine.Registry, imagetoolsFixture) {
	t.Helper()
	var fx imagetoolsFixture
	readTestdata(t, "registry.json", &fx)
	reg := &fakeengine.Registry{Manifests: map[string]fakeengine.RegistryObject{}, Blobs: map[string][]byte{},
		Private: map[string]bool{}}
	for _, m := range fx.Manifests {
		named, err := reference.ParseNormalizedNamed(m.Ref)
		if err != nil {
			t.Fatal(err)
		}
		obj := fakeengine.RegistryObject{MediaType: m.MediaType, Data: []byte(m.Text)}
		reg.Manifests[reference.TagNameOnly(named).String()] = obj
		reg.Manifests[named.Name()+"@"+sha256Of(m.Text)] = obj
	}
	for _, b := range fx.Blobs {
		reg.Blobs[b.Repository+"@"+sha256Of(b.Text)] = []byte(b.Text)
	}
	return reg, fx
}

// sortAnnotations sorts each block of an index entry's annotations, which
// buildx prints in a map's order.
func sortAnnotations(s string) string {
	lines := strings.Split(s, "\n")
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && strings.HasPrefix(lines[j], "    ") {
			j++
		}
		sort.Strings(lines[i:j])
		i = j + 1
	}
	return strings.Join(lines, "\n")
}

func TestImagetoolsInspectPrintsWhatBuildxPrints(t *testing.T) {
	f := newRegistryFixture(t)
	reg, fx := imagetoolsRegistry(t)
	f.engine.SetRegistry(reg)
	var oracle struct {
		Steps []imagetoolsStep `json:"steps"`
	}
	readTestdata(t, "oracle.json", &oracle)
	if len(oracle.Steps) < 30 {
		t.Fatalf("%d recorded steps", len(oracle.Steps))
	}
	raw := map[string]string{}
	for _, m := range fx.Manifests {
		raw[m.Ref] = m.Text
	}
	for _, st := range oracle.Steps {
		r := f.run("", st.Args...)
		if r.code != st.Code || sortAnnotations(r.out) != sortAnnotations(st.Stdout) {
			t.Errorf("%v:\ngot:    code %d\n%s\nbuildx: code %d\n%s", st.Args, r.code, r.out, st.Code, st.Stdout)
		}
		if st.Why == "" && r.err != st.Stderr {
			t.Errorf("%v: stderr %q, buildx's %q", st.Args, r.err, st.Stderr)
		}
		// --raw is the registry's bytes, whose digest the callers take.
		if len(st.Args) == 5 && st.Args[3] == "--raw" {
			want, ok := raw[st.Args[4]]
			if ok && r.out != want {
				t.Errorf("%v: not the registry's bytes", st.Args)
			}
			if r.out != st.Stdout {
				t.Errorf("%v: not byte for byte buildx's", st.Args)
			}
		}
	}
}

// What a step asks the engine: the root alone unless the template reads
// the images, a Docker Hub short name as docker normalizes it, and a child
// by its digest in the same repository.
func TestImagetoolsInspectReadsOnlyWhatItPrints(t *testing.T) {
	f := newRegistryFixture(t)
	reg, _ := imagetoolsRegistry(t)
	reg.Manifests["docker.io/library/alpine:latest"] = reg.Manifests["registry.example/team/tool:2.1"]
	f.engine.SetRegistry(reg)
	reads := func(args ...string) []string {
		t.Helper()
		f.engine.Reset()
		if r := f.run("", append([]string{"buildx", "imagetools", "inspect"}, args...)...); r.code != 0 {
			t.Fatalf("%v: %+v", args, r)
		}
		var out []string
		for _, req := range f.engine.Requests() {
			if strings.HasPrefix(req.Path, "/micropod/registry/") {
				q, _ := url.ParseQuery(req.Query)
				out = append(out, strings.TrimPrefix(req.Path, "/micropod/registry/")+" "+q.Get("ref"))
			}
		}
		return out
	}
	app := "registry.example/team/app:1"
	for _, args := range [][]string{{"--raw", app}, {app}, {"--format", "{{.Manifest.Digest}}", app},
		{"--format", "{{json .Manifest}}", app}} {
		if got := reads(args...); len(got) != 1 || got[0] != "manifest "+app {
			t.Errorf("%v read %v", args, got)
		}
	}
	got := reads("--format", "{{json .Image}}", app)
	if len(got) != 7 || got[0] != "manifest "+app {
		t.Errorf("the images read %v: the index, its 4 manifests and 2 configs", got)
	}
	for _, g := range got[1:] {
		if !strings.Contains(g, " registry.example/team/app@sha256:") {
			t.Errorf("a child read by %s, not by digest in the repository", g)
		}
	}
	if got := reads("alpine"); len(got) != 1 || got[0] != "manifest docker.io/library/alpine:latest" {
		t.Errorf("alpine read %v", got)
	}
	r := f.run("", "buildx", "imagetools", "inspect", "alpine")
	if !strings.HasPrefix(r.out, "Name:      docker.io/library/alpine:latest\n") {
		t.Errorf("%+v", r)
	}
}

// A template that reads the images prints nothing when one cannot be read
// (buildx reads them before it prints); one that reads only the index is
// not held up by it.
func TestImagetoolsInspectPrintsNothingOfAnImageItCannotRead(t *testing.T) {
	f := newRegistryFixture(t)
	reg, _ := imagetoolsRegistry(t)
	for key, data := range reg.Blobs {
		if strings.Contains(string(data), `"architecture":"arm64","config":{"Env"`) {
			delete(reg.Blobs, key)
		}
	}
	f.engine.SetRegistry(reg)
	app := "registry.example/team/app:1"
	r := f.run("", "buildx", "imagetools", "inspect", "--format", "first {{.Manifest.Digest}} then {{json .Image}}", app)
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "ERROR: template: :1:") ||
		!strings.Contains(r.err, ": not found") {
		t.Fatalf("%+v", r)
	}
	if r := f.run("", "buildx", "imagetools", "inspect", "--format", "{{.Manifest.Digest}}", app); r.code != 0 ||
		!strings.HasPrefix(r.out, "sha256:") {
		t.Fatalf("%+v", r)
	}
}

// registryPut adds a manifest or index to the fake registry under repo,
// by tag when one is given and by digest, and returns its descriptor JSON.
func registryPut(reg *fakeengine.Registry, repo, tag, mediaType, text, extra string) string {
	obj := fakeengine.RegistryObject{MediaType: mediaType, Data: []byte(text)}
	reg.Manifests[repo+"@"+sha256Of(text)] = obj
	if tag != "" {
		reg.Manifests[repo+":"+tag] = obj
	}
	return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d%s}`, mediaType, sha256Of(text), len(text), extra)
}

func emptyRegistry() *fakeengine.Registry {
	return &fakeengine.Registry{Manifests: map[string]fakeengine.RegistryObject{}, Blobs: map[string][]byte{},
		Private: map[string]bool{}}
}

const (
	ociIndex    = "application/vnd.oci.image.index.v1+json"
	ociManifest = "application/vnd.oci.image.manifest.v1+json"
)

// An index that lists many copies of an index that lists many copies of a
// manifest costs a read of each, not of their product; past a bound on
// reads, or on how deep indexes nest, the command says so.
func TestImagetoolsInspectReadsEachManifestOnce(t *testing.T) {
	f := newRegistryFixture(t)
	reg := emptyRegistry()
	repo := "registry.example/team/copies"
	config := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	reg.Blobs[repo+"@"+sha256Of(config)] = []byte(config)
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`,
		ociManifest, sha256Of(config), len(config))
	entry := registryPut(reg, repo, "", ociManifest, manifest, `,"platform":{"architecture":"amd64","os":"linux"}`)
	inner := `{"schemaVersion":2,"mediaType":"` + ociIndex + `","manifests":[` + strings.TrimSuffix(strings.Repeat(entry+",", 50), ",") + `]}`
	child := registryPut(reg, repo, "", ociIndex, inner, "")
	registryPut(reg, repo, "1", ociIndex, `{"schemaVersion":2,"mediaType":"`+ociIndex+`","manifests":[`+
		strings.TrimSuffix(strings.Repeat(child+",", 50), ",")+`]}`, "")
	f.engine.SetRegistry(reg)
	r := f.run("", "buildx", "imagetools", "inspect", "--format", "{{.Image.Architecture}}", repo+":1")
	if r.code != 0 || r.out != "amd64" {
		t.Fatalf("%+v", r)
	}
	reads := 0
	for _, req := range f.engine.Requests() {
		if strings.HasPrefix(req.Path, "/micropod/registry/") {
			reads++
		}
	}
	if reads != 4 {
		t.Fatalf("%d reads: the root, the inner index, the manifest and its config", reads)
	}

	// More distinct manifests than a command reads.
	old := maxImageReads
	maxImageReads = 5
	t.Cleanup(func() { maxImageReads = old })
	var many []string
	for i := 0; i < 6; i++ {
		m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[],"annotations":{"n":"%d"}}`,
			ociManifest, sha256Of(config), len(config), i)
		many = append(many, registryPut(reg, repo, "", ociManifest, m, fmt.Sprintf(`,"platform":{"architecture":"arm","variant":"v%d","os":"linux"}`, i)))
	}
	registryPut(reg, repo, "many", ociIndex, `{"schemaVersion":2,"mediaType":"`+ociIndex+`","manifests":[`+strings.Join(many, ",")+`]}`, "")
	r = f.run("", "buildx", "imagetools", "inspect", "--format", "{{json .Image}}", repo+":many")
	if r.code != 1 || r.out != "" || !strings.Contains(r.err, "the image reaches more than 5 manifests and blobs") {
		t.Fatalf("%+v", r)
	}
	maxImageReads = old

	// Indexes nested deeper than the command reads.
	next := entry
	for i := 0; i < 9; i++ {
		next = registryPut(reg, repo, "", ociIndex, fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[%s],"annotations":{"level":"%d"}}`,
			ociIndex, next, i), "")
	}
	var top struct{ Digest string }
	if err := json.Unmarshal([]byte(next), &top); err != nil {
		t.Fatal(err)
	}
	r = f.run("", "buildx", "imagetools", "inspect", "--format", "{{json .Image}}", repo+"@"+top.Digest)
	if r.code != 1 || !strings.Contains(r.err, "the image nests indexes more than 8 deep") {
		t.Fatalf("%+v", r)
	}
}

// An attestation larger than the engine reads is an error that names the
// bound, never an empty .Provenance or .SBOM.
func TestImagetoolsInspectNamesAnAttestationTooLargeToRead(t *testing.T) {
	f := newRegistryFixture(t)
	reg := emptyRegistry()
	repo := "registry.example/team/attested"
	config := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	reg.Blobs[repo+"@"+sha256Of(config)] = []byte(config)
	configDesc := fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d}`, sha256Of(config), len(config))
	image := registryPut(reg, repo, "", ociManifest, `{"schemaVersion":2,"mediaType":"`+ociManifest+`","config":`+configDesc+`,"layers":[]}`,
		`,"platform":{"architecture":"amd64","os":"linux"}`)
	var imageDesc struct{ Digest string }
	if err := json.Unmarshal([]byte(image), &imageDesc); err != nil {
		t.Fatal(err)
	}
	huge := 5 << 20
	attestation := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":%s,"layers":[`+
		`{"mediaType":"application/vnd.in-toto+json","digest":"sha256:%s","size":%d,"annotations":{"in-toto.io/predicate-type":"https://slsa.dev/provenance/v0.2"}},`+
		`{"mediaType":"application/vnd.in-toto+json","digest":"sha256:%s","size":%d,"annotations":{"in-toto.io/predicate-type":"https://spdx.dev/Document"}}]}`,
		ociManifest, configDesc, strings.Repeat("a", 64), huge, strings.Repeat("b", 64), huge)
	att := registryPut(reg, repo, "", ociManifest, attestation, fmt.Sprintf(`,"annotations":{"vnd.docker.reference.digest":%q,`+
		`"vnd.docker.reference.type":"attestation-manifest"},"platform":{"architecture":"unknown","os":"unknown"}`, imageDesc.Digest))
	registryPut(reg, repo, "1", ociIndex, `{"schemaVersion":2,"mediaType":"`+ociIndex+`","manifests":[`+image+","+att+`]}`, "")
	f.engine.SetRegistry(reg)
	for _, field := range []string{".Provenance", ".SBOM"} {
		r := f.run("", "buildx", "imagetools", "inspect", "--format", "{{json "+field+"}}", repo+":1")
		if r.code != 1 || r.out != "" || !strings.Contains(r.err, fmt.Sprintf("is %d bytes; the engine reads registry blobs of 1 to 4194304 bytes", huge)) {
			t.Fatalf("%s: %+v", field, r)
		}
	}
}

// A private repository: without a login the registry's refusal, in its
// words; with Micropod's stored login (sent only to this Mac's verified
// engine) the image; an engine that is not verified gets no stored login.
func TestImagetoolsInspectOfAPrivateRepositorySendsThePullsLogin(t *testing.T) {
	f := newRegistryFixture(t)
	reg, _ := imagetoolsRegistry(t)
	index := reg.Manifests["registry.example/team/app:1"]
	reg.Manifests["registry.example/team/private:1"] = index
	reg.Private["registry.example/team/private"] = true
	f.engine.SetRegistry(reg)
	args := []string{"buildx", "imagetools", "inspect", "--format", "{{.Manifest.Digest}}", "registry.example/team/private:1"}
	r := f.run("", args...)
	if r.code != 1 || r.out != "" || r.err != "ERROR: failed to authorize: failed to fetch anonymous token: unexpected "+
		"status from GET request to https://registry.example/token?scope=repository%3Ateam%2Fprivate%3Apull&service="+
		"registry.example: 401 Unauthorized\n" {
		t.Fatalf("without a login: %+v", r)
	}
	// A login docker keeps in a helper is named, as for a pull.
	config := filepath.Join(f.config, "config.json")
	if err := os.WriteFile(config, []byte(`{"credsStore":"osxkeychain"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r = f.run("", args...)
	if r.code != 1 || !strings.HasSuffix(r.err, "401 Unauthorized\nmicropod docker: "+config+" keeps the login for "+
		"registry.example in docker-credential-osxkeychain, which Micropod's docker command does not run; "+
		"`docker login registry.example` stores one for Micropod\n") {
		t.Fatalf("with docker's login in a helper: %+v", r)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 0 {
		t.Fatalf("login: %+v", r)
	}
	f.engine.Reset()
	r = f.run("", args...)
	if r.code != 0 || r.out != sha256Of(string(index.Data)) || r.err != "" {
		t.Fatalf("with a login: %+v", r)
	}
	var sent bool
	for _, req := range f.engine.Requests() {
		if req.Path == "/micropod/registry/manifest" {
			sent = strings.Contains(string(req.Auth), `"username":"ok-user"`)
		}
	}
	if !sent {
		t.Fatalf("the read did not carry the stored login: %+v", f.engine.Requests())
	}
	// An engine elsewhere (another fake, answering as Micropod's engine on
	// its own socket): not this Mac's, so the stored login stays home.
	elsewhere, err := fakeengine.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere.Close()
	elsewhere.SetRegistry(reg)
	f.env["DOCKER_HOST"] = elsewhere.Host
	r = f.run("", args...)
	if r.code != 1 || !strings.Contains(r.err, "Micropod's login for registry.example is not sent to "+elsewhere.Host) ||
		!strings.Contains(r.err, "401 Unauthorized") {
		t.Fatalf("on an engine elsewhere: %+v", r)
	}
	for _, req := range elsewhere.Requests() {
		if len(req.Auth) > 0 && strings.Contains(string(req.Auth), "ok-pass") {
			t.Fatalf("the stored login reached an engine elsewhere: %s", req.Auth)
		}
	}
}

// An engine without the registry reads (one from before them answers 501)
// is named, with what to do.
func TestImagetoolsInspectOnAnEngineWithoutRegistryReads(t *testing.T) {
	f := newFixture(t, "")
	c, err := cassette.Load(filepath.Join("..", "..", "testdata", "cassettes", "micropod-engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	c.Interactions = append(c.Interactions, cassette.Interaction{Method: "GET", Path: "/micropod/registry/manifest",
		Query: "ref=docker.io%2Flibrary%2Falpine%3A3.20", Status: 501,
		Body: json.RawMessage(`{"message":"operation is unavailable on the Micropod native engine"}`)})
	s, err := cassette.Start(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	r := f.run(map[string]string{"DOCKER_HOST": s.Host}, "buildx", "imagetools", "inspect", "--raw", "alpine:3.20")
	want := "ERROR: micropod docker: `docker buildx imagetools` reads registries through the Micropod engine, and the " +
		"engine at " + s.Host + " does not serve those reads (GET /micropod/registry/manifest): update Micropod, or " +
		"address the Micropod engine (`docker context use micropod`, or unset DOCKER_HOST)\n"
	if r.code != 1 || r.out != "" || r.err != want {
		t.Fatalf("%+v\nwant %q", r, want)
	}
	for _, p := range s.Problems() {
		t.Error(p)
	}
}

// create is not served: it says so, with the one way to make a
// multi-platform image; the group prints its usage; and the served list
// names inspect.
func TestImagetoolsCreateIsRefusedAndTheGroupIsListed(t *testing.T) {
	f := newFixture(t, "")
	r := f.run(nil, "buildx", "imagetools", "create", "-t", "registry.example/team/app:2", "registry.example/team/app:1")
	if r.code != 1 || r.out != "" || !strings.HasPrefix(r.err, "micropod docker: `docker buildx imagetools create` is "+
		"not supported yet: ") || !strings.Contains(r.err, "`docker buildx build --platform linux/amd64,linux/arm64 --push -t NAME .`") {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "buildx", "imagetools")
	if r.code != 0 || !strings.Contains(r.err, "Usage:  docker buildx imagetools") ||
		!strings.Contains(r.err, "inspect     Show details of an image in the registry") {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "--micropod-serves")
	var served []string
	if err := json.Unmarshal([]byte(r.out), &served); err != nil || !strings.Contains(r.out, `"buildx imagetools inspect"`) {
		t.Fatalf("%+v %v", r, err)
	}
	r = f.run(nil, "buildx", "imagetools", "inspect", "--raw", "--format", "{{json .}}", "alpine")
	if r.code != 1 || r.err != "ERROR: format and raw cannot be used together\n" {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "buildx", "imagetools", "inspect", "oci-layout:///tmp/layout")
	if r.code != 1 || !strings.Contains(r.err, "an OCI layout (oci-layout://) is not served yet") {
		t.Fatalf("%+v", r)
	}
}

// TestRecordImagetoolsOracle records oracle.json's outputs again: buildx
// (the binary conformance/fetch-buildx-oracle.sh pins) run standalone for
// each step against registry.json served by a local registry (plain HTTP,
// as containerd allows for 127.0.0.1), the host renamed registry.example.
//
//	MICROPOD_BUILDX_ORACLE=<dir>/cli-plugins/docker-buildx go test ./internal/cli -run TestRecordImagetoolsOracle
func TestRecordImagetoolsOracle(t *testing.T) {
	bin := os.Getenv("MICROPOD_BUILDX_ORACLE")
	if bin == "" {
		t.Skip("MICROPOD_BUILDX_ORACLE names no buildx to record")
	}
	reg, _ := imagetoolsRegistry(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v2/")
		var data []byte
		mediaType := "application/octet-stream"
		if name, ref, ok := strings.Cut(path, "/manifests/"); ok {
			sep := ":"
			if strings.HasPrefix(ref, "sha256:") {
				sep = "@"
			}
			obj, found := reg.Manifests["registry.example/"+name+sep+ref]
			data, mediaType, ok = obj.Data, obj.MediaType, found
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		} else if name, d, ok := strings.Cut(path, "/blobs/"); ok {
			if data, ok = reg.Blobs["registry.example/"+name+"@"+d]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		} else if path != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if path == "" {
			return
		}
		w.Header()["Content-Type"] = []string{mediaType}
		w.Header().Set("Docker-Content-Digest", sha256Of(string(data)))
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	file := filepath.Join("..", "..", "testdata", "imagetools", "oracle.json")
	var oracle struct {
		Name  string           `json:"name"`
		Steps []imagetoolsStep `json:"steps"`
	}
	readTestdata(t, "oracle.json", &oracle)
	config := t.TempDir()
	for i, st := range oracle.Steps {
		args := make([]string, 0, len(st.Args)-1)
		for _, a := range st.Args[1:] {
			args = append(args, strings.ReplaceAll(a, "registry.example", host))
		}
		cmd := exec.Command(bin, args...)
		cmd.Env = []string{"HOME=" + config, "DOCKER_CONFIG=" + config, "BUILDX_CONFIG=" + filepath.Join(config, "buildx"),
			"DOCKER_HOST=unix://" + filepath.Join(config, "none.sock"), "PATH=/usr/bin:/bin"}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		code := 0
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatal(err)
			}
			code = exit.ExitCode()
		}
		oracle.Steps[i].Stdout = strings.ReplaceAll(out.String(), host, "registry.example")
		oracle.Steps[i].Stderr = strings.ReplaceAll(errOut.String(), host, "registry.example")
		oracle.Steps[i].Code = code
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(oracle); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
