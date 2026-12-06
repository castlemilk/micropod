package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
)

// registryFixture is a fake Micropod engine, Micropod's API's logins, and a
// configuration directory.
type registryFixture struct {
	t      *testing.T
	engine *fakeengine.Engine
	creds  *fakeengine.Credentials
	config string
	env    map[string]string
}

func newRegistryFixture(t *testing.T) *registryFixture {
	t.Helper()
	engine, err := fakeengine.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	creds, err := fakeengine.StartCredentials()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(creds.Close)
	home, config := t.TempDir(), t.TempDir()
	return &registryFixture{t: t, engine: engine, creds: creds, config: config, env: map[string]string{
		"HOME": home, "DOCKER_CONFIG": config, "DOCKER_HOST": engine.Host, "MICROPOD_API_SOCK": creds.Socket,
	}}
}

func (f *registryFixture) run(stdin string, args ...string) result {
	var out, errOut bytes.Buffer
	code := Main(context.Background(), append([]string{"docker"}, args...),
		Streams{In: strings.NewReader(stdin), Out: &out, Err: &errOut}, func(k string) string { return f.env[k] })
	return result{out.String(), errOut.String(), code}
}

// A login is kept in Micropod's store, never in config.json, and is what
// a later pull and push send.
func TestALoginIsKeptByMicropodNeverInConfigJSON(t *testing.T) {
	f := newRegistryFixture(t)
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example"); r.code != 0 ||
		r.out != "Login Succeeded\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.config, "config.json")); !os.IsNotExist(err) {
		data, _ := os.ReadFile(filepath.Join(f.config, "config.json"))
		t.Fatalf("login wrote config.json: %s", data)
	}
	if r := f.run("", "pull", "registry.example/team/app:1"); r.code != 0 {
		t.Fatalf("the login was not sent: %+v", r)
	}
	f.engine.Reset()
	if r := f.run("", "push", "registry.example/team/app:1"); r.code != 0 || !strings.Contains(r.out, "1: digest:") {
		t.Fatalf("%+v", r)
	}
	if reqs := f.engine.Requests(); len(reqs) != 1 || !strings.Contains(string(reqs[0].Auth), `"username":"ok-user"`) {
		t.Fatalf("push sent %+v", reqs)
	}
	// With Micropod's API unreachable, a login fails rather than fall back
	// to plaintext.
	f.env["MICROPOD_API_SOCK"] = filepath.Join(t.TempDir(), "gone.sock")
	r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin", "registry.example")
	if r.code != 1 || !strings.HasPrefix(r.err, "error saving credentials: Micropod's registry logins are unavailable: its API is not running at ") {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.config, "config.json")); !os.IsNotExist(err) {
		t.Fatal("a failed save wrote config.json")
	}
}

// A registry whose login docker keeps in a credential helper: nothing is
// run, and the registry's refusal says where the login is and how to give
// Micropod one.
func TestALoginInADockerHelperIsNamedNotRun(t *testing.T) {
	f := newRegistryFixture(t)
	if err := os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"credsStore":"osxkeychain"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.env["PATH"] = t.TempDir() // no docker-credential-osxkeychain to run, were it tried
	r := f.run("", "pull", "registry.example/team/app:1")
	want := "Error response from daemon: Head \"https://registry.example/v2/team/app/manifests/1\": unauthorized: " +
		"authentication required\nmicropod docker: " + filepath.Join(f.config, "config.json") + " keeps the login for " +
		"registry.example in docker-credential-osxkeychain, which Micropod's docker command does not run; " +
		"`docker login registry.example` stores one for Micropod\n"
	if r.code != 1 || r.err != want {
		t.Fatalf("%+v\nwant %q", r, want)
	}
	// A pull that needs no login says nothing about it.
	if r := f.run("", "pull", "busybox:1.36.1"); r.code != 0 || r.err != "" {
		t.Fatalf("%+v", r)
	}
}

// A Micropod engine does not search (501): the command asks the
// registry's search API itself, as dockerd would, with dockerd's filters.
func TestSearchAsksTheRegistryWhenTheEngineDoesNot(t *testing.T) {
	var asked []string
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		asked = append(asked, r.URL.RequestURI()+" token="+r.Header.Get("X-Docker-Token")+" auth="+user+":"+pass)
		_, _ = w.Write([]byte(`{"num_results":3,"query":"busybox","results":[
			{"name":"busybox","description":"Busybox base image.","star_count":3420,"is_official":true,"is_automated":false},
			{"name":"radial/busyboxplus","description":"Full-chain busybox","star_count":42,"is_official":false,"is_automated":true},
			{"name":"nobody/busybox","description":"","star_count":0,"is_official":false,"is_automated":false}]}`))
	}))
	defer registry.Close()
	old := searchIndexURL
	searchIndexURL = func(index string) string { return registry.URL + "/" + index + "/v1/" }
	defer func() { searchIndexURL = old }()

	f := newRegistryFixture(t)
	r := f.run("", "search", "--format", "{{.Name}} {{.StarCount}} {{.IsOfficial}}", "library/busybox")
	if r.code != 0 || r.out != "busybox 3420 [OK]\nradial/busyboxplus 42 \nnobody/busybox 0 \n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if r := f.run("", "search", "-f", "stars=5", "-f", "is-official=false", "--limit", "3", "busybox"); r.code != 0 ||
		!strings.Contains(r.out, "radial/busyboxplus") || strings.Contains(r.out, "nobody") || strings.Contains(r.out, "[OK]") {
		t.Fatalf("filters: %+v", r)
	}
	for args, want := range map[string]string{
		"--limit 101 busybox":        "Error response from daemon: limit 101 is outside the range of [1, 100]\n",
		"-f bogus=1 busybox":         "Error response from daemon: invalid filter 'bogus'\n",
		"-f is-official=x busybox":   "Error response from daemon: invalid filter 'is-official=[x]'\n",
		"https://registry.example/x": "Error response from daemon: invalid repository name: repository name (https://registry.example/x) should not have a scheme\n",
	} {
		if r := f.run("", append([]string{"search"}, strings.Fields(args)...)...); r.code != 1 || r.err != want {
			t.Errorf("search %s: %+v, want %q", args, r, want)
		}
	}
	if r := f.run("", "search", "registry.example/team/app"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := f.run("ok-pass\n", "login", "-u", "ok-user", "--password-stdin"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := f.run("", "search", "busybox"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	want := []string{
		"/docker.io/v1/search?q=busybox&n=25 token=true auth=:",
		"/docker.io/v1/search?q=busybox&n=3 token=true auth=:",
		"/registry.example/v1/search?q=team%2Fapp&n=25 token=true auth=:",
		"/docker.io/v1/search?q=busybox&n=25 token=true auth=ok-user:ok-pass",
	}
	if strings.Join(asked, "\n") != strings.Join(want, "\n") {
		t.Fatalf("asked the registry\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
}

func TestPlatformsAreReadAsContainerdReadsThem(t *testing.T) {
	for spec, want := range map[string]platform{
		"linux/amd64":    {OS: "linux", Architecture: "amd64"},
		"linux/x86_64":   {OS: "linux", Architecture: "amd64"},
		"Linux/AArch64":  {OS: "linux", Architecture: "arm64"},
		"linux/arm64/v8": {OS: "linux", Architecture: "arm64"},
		"linux/arm":      {OS: "linux", Architecture: "arm", Variant: "v7"},
		"linux/armhf":    {OS: "linux", Architecture: "arm", Variant: "v7"},
		"linux/arm/6":    {OS: "linux", Architecture: "arm", Variant: "v6"},
		"windows/amd64":  {OS: "windows", Architecture: "amd64"},
		"linux/riscv64":  {OS: "linux", Architecture: "riscv64"},
		"macos/arm64":    {OS: "darwin", Architecture: "arm64"},
		"linux/amd64/v3": {OS: "linux", Architecture: "amd64", Variant: "v3"},
	} {
		if got, err := parsePlatform(spec); err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", spec, got, err, want)
		}
	}
	for _, spec := range []string{"", "linux/", "linux/amd64/v3/x", "not a platform", "nothing"} {
		if got, err := parsePlatform(spec); err == nil {
			t.Errorf("%q: %+v, want an error", spec, got)
		}
	}
}
