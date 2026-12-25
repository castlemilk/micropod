package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Existing file-level fixtures start from a raw request. As in create,
// invalid targets must leave nothing to probe.
func (s *dockerEngine) mountedConfigSets(spec dockerConfig, paths []string, match func([]byte) bool, roots *childProbeRoots) bool {
	mounts, _ := spec.mounts()
	return s.probeConfigFiles(mounts, paths, match, roots)
}

// Use real workspace opens with warm image facts and a local proxy stub.
// No store is mounted, populated or shared between containers.
func cacheProbeFixture(t testing.TB, binds int) (*dockerEngine, context.Context, dockerConfig, string) {
	t.Helper()
	ws := t.TempDir()
	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policy, []byte(`{"npmRegistry":"http://10.42.0.1:7677/npm","goProxy":"http://10.42.0.1:7677/go"}`), 0600); err != nil {
		t.Fatal(err)
	}
	old := dependencyProxies
	dependencyProxies = &proxyHealth{probe: func(string) bool { return true }}
	t.Cleanup(func() { dependencyProxies = old })
	s := &dockerEngine{workspace: ws, cachePolicy: policyLoader{path: policy}}
	facts := nodeGoFacts()
	facts.Version, facts.ImageID = factsVersion, "sha256:"+strings.Repeat("cd", 32)
	s.imageFacts.putMem(facts)
	spec := dockerConfig{Image: "node:20", WorkingDir: "/app/pkg"}
	if err := os.Mkdir(filepath.Join(ws, "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if binds > 0 {
		spec.HostConfig.Binds = []string{ws + ":/app:ro"}
		for i := 1; i < binds; i++ {
			spec.HostConfig.Binds = append(spec.HostConfig.Binds, fmt.Sprintf("%s:/data/%d:ro", ws, i))
		}
	}
	ctx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})
	return s, ctx, spec, facts.ImageID
}

func TestCreateProbeMountsAreRequestLocal(t *testing.T) {
	s, ctx, spec, id := cacheProbeFixture(t, 1)
	check := func(want string) {
		t.Helper()
		p, _, err := s.cacheDecisionFor(ctx, spec, id, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Proxy["npm"]; got != want {
			t.Fatalf("npm proxy decision %q, want %q", got, want)
		}
	}
	check(proxyInjected)
	if err := os.WriteFile(filepath.Join(s.workspace, "pkg", ".npmrc"), []byte("registry=https://project.example/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(proxySkipNpmrc)
	// A sibling prefix cannot hide the file. A deeper mount can, in
	// either order, and changing the next request must expose it again.
	spec.HostConfig.Tmpfs = map[string]string{"/app/p": ""}
	check(proxySkipNpmrc)
	spec.HostConfig.Tmpfs = map[string]string{"/app/pkg": ""}
	check(proxyInjected)
	spec.HostConfig.Tmpfs = nil
	empty := filepath.Join(s.workspace, "empty")
	if err := os.Mkdir(empty, 0755); err != nil {
		t.Fatal(err)
	}
	spec.HostConfig.Mounts = []dockerMount{{Type: "bind", Source: empty, Target: "/app/pkg"}}
	check(proxyInjected)
	spec.HostConfig.Mounts = nil
	check(proxySkipNpmrc)
}

func BenchmarkCreateCacheDecision(b *testing.B) {
	for _, n := range []int{0, 1, 8, 64} {
		b.Run(fmt.Sprintf("binds=%d", n), func(b *testing.B) {
			s, ctx, spec, id := cacheProbeFixture(b, n)
			if _, _, err := s.cacheDecisionFor(ctx, spec, id, ""); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := s.cacheDecisionFor(ctx, spec, id, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
