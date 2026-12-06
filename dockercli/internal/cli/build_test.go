package cli

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildOutputsAreBuildxs(t *testing.T) {
	var stdout bytes.Buffer
	for _, tc := range []struct {
		o    buildOptions
		want string
		err  string
	}{
		{o: buildOptions{}, want: "moby map[]"},
		{o: buildOptions{tags: []string{"a:1", "b"}}, want: "moby map[name:a:1,b]"},
		{o: buildOptions{load: true, tags: []string{"a"}}, want: "moby map[name:a]"},
		{o: buildOptions{push: true, tags: []string{"r.example/a:1"}}, want: "moby map[name:r.example/a:1 push:true]"},
		{o: buildOptions{push: true}, err: "tag is needed when pushing to registry"},
		{o: buildOptions{outputs: []string{"out"}}, want: "local map[] out"},
		{o: buildOptions{outputs: []string{"type=local,dest=d"}}, want: "local map[] d"},
		{o: buildOptions{outputs: []string{"type=local"}}, err: "dest is required for local output"},
		{o: buildOptions{outputs: []string{"type=registry"}, tags: []string{"a"}}, want: "moby map[name:a push:true]"},
		{o: buildOptions{outputs: []string{"type=image,name=x,push=true"}}, want: "moby map[name:x push:true]"},
		{o: buildOptions{outputs: []string{"type=docker"}, tags: []string{"a"}}, want: "moby map[name:a]"},
		{o: buildOptions{outputs: []string{"type=cacheonly"}}, want: ""},
		{o: buildOptions{outputs: []string{"type=nope"}}, err: `invalid output type "nope"`},
	} {
		exports, err := exportsOf(tc.o, &stdout)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%+v: %v, want %q", tc.o, err, tc.err)
			}
			continue
		}
		var got []string
		for _, e := range exports {
			s := e.Type + " " + strings.TrimPrefix(strings.ReplaceAll(fmtMap(e.Attrs), "\n", ""), "")
			if e.Dir != "" {
				s += " " + e.Dir
			}
			got = append(got, s)
		}
		if strings.Join(got, ";") != tc.want || err != nil {
			t.Errorf("%+v: %v %v, want %q", tc.o, got, err, tc.want)
		}
	}
}

func fmtMap(m map[string]string) string {
	if m == nil {
		m = map[string]string{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, k+":"+m[k])
	}
	return "map[" + strings.Join(parts, " ") + "]"
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func TestBuildCachesSecretsAndAttestations(t *testing.T) {
	caches, err := cachesOf([]string{"user/app:cache", "type=local,src=dir", "type=gha,scope=x"}, "ref")
	if err != nil || len(caches) != 3 || caches[0].Type != "registry" || caches[0].Attrs["ref"] != "user/app:cache" ||
		caches[1].Type != "local" || caches[1].Attrs["src"] != "dir" || caches[2].Attrs["scope"] != "x" {
		t.Fatalf("%+v %v", caches, err)
	}
	t.Setenv("MPD_TOKEN", "x")
	secrets, err := secretsOf([]string{"id=a,src=/f", "id=b,env=MPD_TOKEN", "id=MPD_TOKEN", "src=/path/key"})
	if err != nil || secrets[0].File != "/f" || secrets[1].Env != "MPD_TOKEN" || secrets[2].Env != "MPD_TOKEN" ||
		secrets[3].ID != "key" || secrets[3].File != "/path/key" {
		t.Fatalf("%+v %v", secrets, err)
	}
	c := &CLI{getenv: func(string) string { return "" }}
	got, err := c.attestationsOf(buildOptions{}, true)
	if err != nil || got["provenance"] != "mode=min,inline-only=true" {
		t.Fatalf("default: %v %v", got, err)
	}
	got, _ = c.attestationsOf(buildOptions{provenance: "false", sbom: "true"}, true)
	if _, ok := got["provenance"]; ok || got["sbom"] != "" || len(got) != 1 {
		t.Fatalf("--provenance=false --sbom=true: %v", got)
	}
	got, _ = c.attestationsOf(buildOptions{attest: []string{"type=sbom,generator=img"}}, true)
	if got["sbom"] != "generator=img" {
		t.Fatalf("--attest: %v", got)
	}
	if got, err := c.attestationsOf(buildOptions{}, false); err != nil || len(got) != 0 {
		t.Fatalf("an engine without attestations, by default: %v %v", got, err)
	}
	if _, err := c.attestationsOf(buildOptions{sbom: "true"}, false); err == nil || !strings.HasPrefix(err.Error(), "Attestation is not supported for the docker driver.") {
		t.Fatalf("--sbom on an engine without attestations: %v", err)
	}
	c.getenv = func(k string) string { return map[string]string{"BUILDX_NO_DEFAULT_ATTESTATIONS": "1"}[k] }
	if got, _ := c.attestationsOf(buildOptions{}, true); len(got) != 0 {
		t.Fatalf("BUILDX_NO_DEFAULT_ATTESTATIONS: %v", got)
	}
}

func TestBuildContexts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("secret\n# comment\n*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &CLI{getenv: func(string) string { return "" }, streams: Streams{In: strings.NewReader("")}}
	bc, err := c.prepareContext(dir, "")
	if err != nil || bc.dir != dir || bc.dockerfileDir != dir || bc.name != "Dockerfile" ||
		strings.Join(bc.excludes, ",") != "secret,*.log" {
		t.Fatalf("%+v %v", bc, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile.dockerignore"), []byte("only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if bc, _ := c.prepareContext(dir, filepath.Join(dir, "Dockerfile")); strings.Join(bc.excludes, ",") != "only" {
		t.Fatalf("a Dockerfile's own ignore file: %v", bc.excludes)
	}
	if _, err := c.prepareContext(filepath.Join(dir, "nope"), ""); err == nil ||
		err.Error() != `unable to prepare context: path "`+filepath.Join(dir, "nope")+`" not found` {
		t.Fatalf("%v", err)
	}
	if bc, _ := c.prepareContext("https://github.com/x/y.git#main", "sub/Dockerfile"); bc.remote == "" || bc.name != "sub/Dockerfile" {
		t.Fatalf("remote: %+v", bc)
	}
	// stdin: a Dockerfile, or a tar context.
	c.streams.In = strings.NewReader("FROM busybox\n")
	bc, err = c.prepareContext("-", "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(bc.dockerfileDir, bc.name))
	if string(data) != "FROM busybox\n" || bc.dir == "" {
		t.Fatalf("stdin Dockerfile: %+v %q", bc, data)
	}
	bc.cleanup()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	_ = tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: 13})
	_, _ = tw.Write([]byte("FROM scratch\n"))
	_ = tw.Close()
	c.streams.In = bytes.NewReader(archive.Bytes())
	bc, err = c.prepareContext("-", "")
	if err != nil {
		t.Fatal(err)
	}
	defer bc.cleanup()
	if data, _ := os.ReadFile(filepath.Join(bc.dir, "Dockerfile")); string(data) != "FROM scratch\n" {
		t.Fatalf("stdin tar: %q", data)
	}
	c.streams.In = strings.NewReader("FROM x\n")
	if _, err := c.prepareContext("-", "-"); err == nil {
		t.Fatal("stdin for both context and Dockerfile is refused")
	}
}
