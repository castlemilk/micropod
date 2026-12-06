package conformance

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/build/fakebuildkit"
	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// compose build asks the engine's BuildKit for each service's image as
// docker compose's build asks buildx for it: the service's context and
// Dockerfile, its args, target and labels, docker compose's own labels
// (project, service, version), and the image named <project>-<service>
// with its build tags. (docker compose builds through the buildx plugin,
// so the oracle cannot run against the fake engine: the image and its
// labels are compared live, on a Micropod engine.)
func TestComposeBuildAsksBuildKitForTheServicesImage(t *testing.T) {
	fake, err := fakeengine.StartWith(false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	bk, err := fakebuildkit.New()
	if err != nil {
		t.Fatal(err)
	}
	fake.BuildKit = bk
	home := t.TempDir()
	dir := filepath.Join(home, "demo")
	writeFile(t, filepath.Join(dir, "app", "Dockerfile.dev"), "FROM busybox:1.36.1\nARG A\nRUN echo $A\n")
	writeFile(t, filepath.Join(dir, "app", "main.txt"), "x\n")
	writeFile(t, filepath.Join(dir, "compose.yaml"), `services:
  app:
    build:
      context: app
      dockerfile: Dockerfile.dev
      target: final
      args:
        A: "1"
      labels:
        com.example.x: "y"
      tags: ["example.com/app:dev"]
  web:
    image: busybox:1.36.1
`)
	env := map[string]string{"HOME": home, "DOCKER_CONFIG": filepath.Join(home, ".docker"), "DOCKER_HOST": fake.Host,
		"PATH": "/usr/bin:/bin", "BUILDX_NO_DEFAULT_ATTESTATIONS": "1"}
	cli.Environ = func() []string {
		var list []string
		for k, v := range env {
			list = append(list, k+"="+v)
		}
		return list
	}
	defer func() { cli.Environ = os.Environ }()
	var out, errOut bytes.Buffer
	code := cli.Main(context.Background(), []string{"docker", "compose", "--project-directory", dir, "build"},
		cli.Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	if code != 0 {
		t.Fatalf("compose build: %d\n%s\n%s", code, out.String(), errOut.String())
	}
	solves := bk.Solves()
	if len(solves) != 1 {
		t.Fatalf("%d builds, want 1 (web has no build)", len(solves))
	}
	attrs := solves[0].FrontendAttrs
	for k, want := range map[string]string{
		"filename": "Dockerfile.dev", "target": "final", "build-arg:A": "1", "label:com.example.x": "y",
		"label:com.docker.compose.project": "demo", "label:com.docker.compose.service": "app",
		"label:com.docker.compose.version": "5.8.1",
	} {
		if attrs[k] != want {
			t.Errorf("frontend attribute %s = %q, want %q (all: %v)", k, attrs[k], want, attrs)
		}
	}
	if got := solves[0].Files["context"]; len(got) != 2 {
		t.Errorf("the context sent %v, want the app directory's two files", got)
	}
	if !strings.Contains(errOut.String(), " Image demo-app Building") || !strings.Contains(errOut.String(), " Image demo-app Built") {
		t.Errorf("progress: %s", errOut.String())
	}
}

// The real-world build stack (compose-real-build's) builds as docker
// compose asks buildx to: the api service's Dockerfile, target, args,
// labels and file secret; the inline service's dockerfile_inline as the
// one Dockerfile its build is sent.
func TestComposeBuildsTheRealWorldBuildStack(t *testing.T) {
	fake, err := fakeengine.StartWith(false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	bk, err := fakebuildkit.New()
	if err != nil {
		t.Fatal(err)
	}
	bk.SecretIDs = []string{"npm_token"}
	fake.SetBuildKit(bk)
	home := t.TempDir()
	for name, content := range buildStack {
		writeFile(t, filepath.Join(home, name), content)
	}
	env := map[string]string{"HOME": home, "DOCKER_CONFIG": filepath.Join(home, ".docker"), "DOCKER_HOST": fake.Host,
		"PATH": "/usr/bin:/bin", "BUILDX_NO_DEFAULT_ATTESTATIONS": "1"}
	cli.Environ = func() []string {
		var list []string
		for k, v := range env {
			list = append(list, k+"="+v)
		}
		return list
	}
	defer func() { cli.Environ = os.Environ }()
	var out, errOut bytes.Buffer
	code := cli.Main(context.Background(), []string{"docker", "compose", "--project-directory", filepath.Join(home, "builds"), "build"},
		cli.Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	if code != 0 {
		t.Fatalf("compose build: %d\n%s\n%s", code, out.String(), errOut.String())
	}
	solves := map[string]fakebuildkit.Solve{}
	for _, s := range bk.Solves() {
		solves[s.FrontendAttrs["label:com.docker.compose.service"]] = s
	}
	if len(solves) != 2 {
		t.Fatalf("builds of %v, want api and inline (docs has no build)", solves)
	}
	api := solves["api"]
	for k, want := range map[string]string{
		"filename": "Dockerfile.prod", "target": "runtime", "build-arg:VERSION": "1.0.0",
		"label:com.example.built-by": "compose", "label:com.docker.compose.project": "builds",
	} {
		if api.FrontendAttrs[k] != want {
			t.Errorf("api: frontend attribute %s = %q, want %q", k, api.FrontendAttrs[k], want)
		}
	}
	if got := api.Secrets["npm_token"]; got != "tok\n" {
		t.Errorf("api: secret npm_token = %q, want the file's", got)
	}
	inline := solves["inline"]
	if got := inline.Files["dockerfile"]; len(got) != 1 || got[0] != "Dockerfile" {
		t.Errorf("inline: the dockerfile mount sent %v, want the inline Dockerfile alone", got)
	}
	for _, image := range []string{"example.com/builds/api:1.0.0", "builds-inline"} {
		if !strings.Contains(errOut.String(), " Image "+image+" Built") {
			t.Errorf("progress has no %s Built:\n%s", image, errOut.String())
		}
	}
}
