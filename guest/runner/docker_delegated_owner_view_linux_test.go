package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ownerViewOwner is a job as Cuttlefish runs one on the shared engine: its
// workspace a named volume at /workspace, its exchange directory a bind of
// the Mac workspace, its secrets a read-only bind, a read-only volume of
// fixtures, a scratch tmpfs, and the delegated docker.sock.
func ownerViewOwner(t *testing.T, ws string) *dockerContainer {
	t.Helper()
	for _, d := range []string{"work/a1", "secrets", "host-ro"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []string{"cf-ws-run1", "fixtures", "cf-ws-run2"} {
		if err := ensureVolume(v, nil); err != nil {
			t.Fatal(err)
		}
	}
	return &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "job", Phase: "running", EngineSocket: true,
		Config: dockerConfig{Image: "gha-job", HostConfig: dockerHost{
			Binds: []string{"cf-ws-run1:/workspace", ws + "/work/a1:/tmp/cuttle-work", ws + "/secrets:/run/secrets:ro",
				"fixtures:/workspace/fixtures:ro", "/var/run/docker.sock:/var/run/docker.sock"},
			Tmpfs: map[string]string{"/workspace/tmp": ""}}}}, changed: make(chan struct{})}
}

func volumeDir(name string, sub ...string) string {
	return filepath.Join(append([]string{volumeStore, "volumes", name}, sub...)...)
}

// A child's bind of a path in its owner's workspace volume, named as the job
// sees it ($PWD/sub), mounts that volume at the path: the same storage, read
// and write both ways, a missing -v source made as Docker makes it.
func TestOwnerViewBindOfTheWorkspaceVolumeMountsThatVolume(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	if err := os.MkdirAll(volumeDir("cf-ws-run1", "_work", "repo", "repo", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{
		Binds:  []string{"/workspace/_work/repo/repo/sub:/data", "/workspace/_work/repo/repo/new/dir:/made", "/workspace/_work/repo/repo/x/../sub:/clean:ro"},
		Mounts: []dockerMount{{Type: "bind", Source: "/workspace/_work", Target: "/__w"}},
	}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.HostConfig.Binds) != 0 {
		t.Fatalf("binds left as binds: %v", spec.HostConfig.Binds)
	}
	got := map[string]dockerMount{}
	for _, m := range spec.HostConfig.Mounts {
		got[m.Target] = m
	}
	for target, want := range map[string]struct {
		sub string
		ro  bool
	}{"/data": {"_work/repo/repo/sub", false}, "/made": {"_work/repo/repo/new/dir", false}, "/clean": {"_work/repo/repo/sub", true}, "/__w": {"_work", false}} {
		m := got[target]
		if m.Type != "volume" || m.Source != "cf-ws-run1" || m.subpath() != want.sub || m.ReadOnly != want.ro {
			t.Errorf("%s: %+v (subpath %q), want cf-ws-run1/%s ro=%v", target, m, m.subpath(), want.sub, want.ro)
		}
	}
	// -v makes a missing source; the owner's mounts below the path are
	// where they are in the owner: /__w/../fixtures is not below _work.
	if st, err := os.Stat(volumeDir("cf-ws-run1", "_work/repo/repo/new/dir")); err != nil || !st.IsDir() {
		t.Fatalf("missing -v source not made: %v", err)
	}
	if _, ok := got["/__w/fixtures"]; ok {
		t.Fatal("an owner mount not below the bound path was mounted in the child")
	}
	// What the start opens is the volume's own directory there: a file the
	// child writes is the job's, and the job's is the child's.
	s := &dockerEngine{workspace: ws}
	files, mounts, _, err := s.openMountsWith(spec, cacheVolumeRules{}, false, mountSockets{bindRoots: map[string]string{}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeMounts(files)
	for _, m := range mounts {
		if m.ContainerPath != "/data" {
			continue
		}
		if err := os.WriteFile(filepath.Join(m.HostPath, "from-child"), []byte("child"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(volumeDir("cf-ws-run1", "_work/repo/repo/sub/from-child")); err != nil || string(b) != "child" {
		t.Fatalf("the child's write is not in the job's workspace: %q %v", b, err)
	}
}

// Read-only stays read-only: a path in a volume or bind the owner mounts
// read-only is read-only in the child, and no missing source is made there.
// A bind of a path in the owner's bind, as the owner sees it, binds the
// bind's source below it, and the host-spelling rule then holds it.
func TestOwnerViewKeepsTheOwnersReadOnlyAndBindSources(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	if err := os.MkdirAll(volumeDir("fixtures", "set1"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{
		"/workspace/fixtures/set1:/f", "/workspace/fixtures/missing:/m", "/run/secrets:/s", "/tmp/cuttle-work:/cw"}}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	if want := []string{ws + "/secrets:/s:ro", ws + "/work/a1:/cw"}; !slices.Equal(spec.HostConfig.Binds, want) {
		t.Fatalf("binds %v, want %v", spec.HostConfig.Binds, want)
	}
	for _, m := range spec.HostConfig.Mounts {
		if m.Source != "fixtures" || !m.ReadOnly {
			t.Errorf("%+v: a path in a read-only volume of the owner's must be read-only", m)
		}
	}
	if _, err := os.Stat(volumeDir("fixtures", "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing source was made in a volume the owner has read-only: %v", err)
	}
	roots, err := delegatedBinds(owner, &spec)
	if err != nil || roots["/s"] != ws+"/secrets" || roots["/cw"] != ws+"/work/a1" {
		t.Fatalf("roots %v %v", roots, err)
	}
}

// A child binding the owner's parent directory gets the owner's mounts below
// it at the same place, read-only where the owner's are, as Docker's
// recursive bind shows them; one the child mounts itself stays its own.
func TestOwnerViewMountsTheOwnersNestedMounts(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{"/workspace:/w"}}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	got := map[string]dockerMount{}
	for _, m := range spec.HostConfig.Mounts {
		got[m.Target] = m
	}
	if m := got["/w"]; m.Type != "volume" || m.Source != "cf-ws-run1" || m.subpath() != "" {
		t.Fatalf("/w: %+v", m)
	}
	if m := got["/w/fixtures"]; m.Type != "volume" || m.Source != "fixtures" || !m.ReadOnly {
		t.Fatalf("/w/fixtures: %+v", m)
	}
	if _, ok := got["/w/tmp"]; ok {
		t.Fatal("the owner's tmpfs was mounted in the child")
	}
	own := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{"/workspace:/w", "scratch:/w/fixtures"}}}
	if err := ownerViewBinds(owner, &own); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(own.HostConfig.Binds, []string{"scratch:/w/fixtures"}) || len(own.HostConfig.Mounts) != 1 {
		t.Fatalf("binds %v mounts %+v: the child's own mount at a nested target is its own", own.HostConfig.Binds, own.HostConfig.Mounts)
	}
}

// Nothing outside the owner's own mounts: /, the owner's root filesystem,
// another job's volume by its path, a path that climbs out with "..", the
// owner's tmpfs and the machine's own paths are refused; docker.sock stays
// the family socket's (engineSocketGrant), not a path.
func TestOwnerViewRefusesWhatIsNotTheOwnersMounts(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	for _, b := range []string{"/:/host", "/etc:/e", "/workspace/../etc:/e", "/workspace/_work/../../var/lib/micropod/engine/volumes/cf-ws-run2:/x",
		volumeDir("cf-ws-run2") + ":/x", "/var/lib/micropod/engine/volumes/cf-ws-run2:/x", "/workspace/tmp/x:/t", "/usr/bin:/b:ro", "/run:/r"} {
		spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{b}}}
		err := ownerViewBinds(owner, &spec)
		if err == nil {
			_, err = delegatedBinds(owner, &spec)
		}
		var api apiError
		if !errors.As(err, &api) || api.code != 403 {
			t.Errorf("%s: %v (now %v %+v), want 403", b, err, spec.HostConfig.Binds, spec.HostConfig.Mounts)
		}
	}
	sock := dockerConfig{Image: "docker:cli", HostConfig: dockerHost{Binds: []string{"/var/run/docker.sock:/var/run/docker.sock"}}}
	if err := ownerViewBinds(owner, &sock); err != nil || !slices.Equal(sock.HostConfig.Binds, []string{"/var/run/docker.sock:/var/run/docker.sock"}) || len(sock.HostConfig.Mounts) != 0 {
		t.Fatalf("docker.sock: %v %v %+v", err, sock.HostConfig.Binds, sock.HostConfig.Mounts)
	}
	if roots, err := delegatedBinds(owner, &sock); err != nil || len(roots) != 0 {
		t.Fatalf("docker.sock is not a path bind: %v %v", roots, err)
	}
	// The owner's socket at another path is not storage either.
	other := dockerConfig{Image: "docker:cli", HostConfig: dockerHost{Binds: []string{"/var/run/docker.sock:/tmp/d.sock"}}}
	err := ownerViewBinds(owner, &other)
	if err == nil {
		_, err = delegatedBinds(owner, &other)
	}
	var api apiError
	if !errors.As(err, &api) || api.code != 403 {
		t.Fatalf("docker.sock at another path: %v, want 403", err)
	}
}

// A symlink the job plants in its workspace leads nowhere out of the volume:
// not to /etc, not to another job's volume beside it, at create and again at
// start, though it was a directory at create. One that stays inside the
// workspace resolves inside it.
func TestOwnerViewSymlinksStayInsideTheVolume(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	for _, d := range []string{"cf-ws-run1/real", "cf-ws-run1/swap", "cf-ws-run2/secret"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, "volumes", d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{"etc": "/etc", "other": "../cf-ws-run2/secret", "up": "../../..", "inside": "real"}
	for name, to := range links {
		if err := os.Symlink(to, volumeDir("cf-ws-run1", name)); err != nil {
			t.Fatal(err)
		}
	}
	s := &dockerEngine{workspace: ws}
	open := func(b string, create bool) error {
		spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{b}}}
		if err := ownerViewBinds(owner, &spec); err != nil {
			return err
		}
		files, _, _, err := s.openMountsWith(spec, cacheVolumeRules{}, create, mountSockets{bindRoots: map[string]string{}}, t.TempDir())
		closeMounts(files)
		return err
	}
	for _, b := range []string{"/workspace/etc:/e", "/workspace/etc/passwd:/p", "/workspace/other:/o", "/workspace/up:/u", "/workspace/other/new:/n", "/workspace/etc/new:/n"} {
		for _, create := range []bool{true, false} {
			if err := open(b, create); err == nil {
				t.Errorf("%s (create %v) followed a symlink out of the job's volume", b, create)
			}
		}
	}
	if _, err := os.Stat(volumeDir("cf-ws-run2", "secret", "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing source was made through a symlink into another volume: %v", err)
	}
	if err := open("/workspace/inside:/i", false); err != nil {
		t.Fatalf("a symlink within the volume: %v", err)
	}
	// Made a directory at create, a symlink out at start: the start refuses.
	spec := dockerConfig{Image: "alpine", HostConfig: dockerHost{Binds: []string{"/workspace/swap:/s"}}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(volumeDir("cf-ws-run1", "swap")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../cf-ws-run2/secret", volumeDir("cf-ws-run1", "swap")); err != nil {
		t.Fatal(err)
	}
	if files, _, _, err := s.openMountsWith(spec, cacheVolumeRules{}, false, mountSockets{bindRoots: map[string]string{}}, t.TempDir()); err == nil {
		closeMounts(files)
		t.Fatal("a start followed a symlink swapped in after create")
	}
}

// A request cannot name a subpath of its own, and a stored one is checked.
func TestVolumeSubpathIsTheEnginesOnly(t *testing.T) {
	for _, body := range []string{
		`{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"volume","Source":"cf-ws-run2","Target":"/x","VolumeOptions":{"Subpath":"secret"}}]}}`,
		`{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"bind","Source":"/w","Target":"/x","VolumeOptions":{"Subpath":"secret"}}]}}`,
	} {
		if _, err := parseDockerConfig([]byte(body)); err == nil {
			t.Errorf("%s: a client-named subpath was accepted", body)
		}
	}
	spec, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"volume","Source":"v","Target":"/x","VolumeOptions":{"NoCopy":true}}]}}`))
	if err != nil || spec.HostConfig.Mounts[0].VolumeOptions != nil {
		t.Fatalf("NoCopy: %+v %v", spec.HostConfig.Mounts, err)
	}
	for _, sub := range []string{"../x", "/abs", "a/../../b", "a//b", "micropod"} {
		c := dockerConfig{HostConfig: dockerHost{Mounts: []dockerMount{{Type: "volume", Source: "v", Target: "/x", VolumeOptions: &dockerVolumeOptions{Subpath: sub}}}}}
		if sub == "micropod" {
			c.HostConfig.Mounts[0].Source = "micropod-ci-scoped-default-gomod"
		}
		if _, err := c.mounts(); err == nil {
			t.Errorf("subpath %q of %s accepted", sub, c.HostConfig.Mounts[0].Source)
		}
	}
}

// The whole create through the job's socket: the child's bind of its
// workspace path is accepted (a 403 before), held to the owner's volume, and
// a child of that child (through the family socket) is held to the job's
// mounts, not its parent's.
func TestDelegatedCreateBindsTheJobsWorkspace(t *testing.T) {
	useVolumeStore(t)
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	if err := os.MkdirAll(volumeDir("cf-ws-run1", "_work", "repo"), 0755); err != nil {
		t.Fatal(err)
	}
	imageID := healthConfigDigest([]byte("{}"))
	s := &dockerEngine{
		node:         node{images: dockerHealthTestImages{id: imageID}, imageStore: dockerHealthTestImageStore{}},
		containers:   map[string]*dockerContainer{owner.ID: owner},
		healthImages: dockerImageHealthCache{byID: map[string]dockerImageHealth{imageID: {}}},
		cachePolicy:  policyLoader{path: filepath.Join(t.TempDir(), "absent.json")},
		workspace:    ws,
	}
	if err := os.MkdirAll(filepath.Join(engineRoot, "containers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for id := range s.containers {
			if id != owner.ID {
				os.RemoveAll(filepath.Join(engineRoot, "containers", id))
			}
		}
	})
	ctx := withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: owner.ID}), owner.ID)
	spec := dockerConfig{Image: "alpine:3.23", Labels: map[string]string{"io.micropod.cache": "off"},
		HostConfig: dockerHost{Binds: []string{"/workspace/_work/repo:/src"}}}
	c, err := s.create(ctx, spec, "")
	if err != nil {
		t.Fatalf("create binding the job's workspace path: %v", err)
	}
	mounts, _ := c.Config.mounts()
	if len(mounts) != 1 || mounts[0].Type != "volume" || mounts[0].Source != "cf-ws-run1" || mounts[0].subpath() != "_work/repo" {
		t.Fatalf("child mounts %+v", mounts)
	}
	// Its own volume, mounted at /data in it, is no path for a grandchild.
	grand := dockerConfig{Image: "alpine:3.23", Labels: map[string]string{"io.micropod.cache": "off"},
		HostConfig: dockerHost{Binds: []string{"/src/x:/y"}}}
	_, err = s.create(withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: c.ID}), owner.ID), grand, "")
	var api apiError
	if !errors.As(err, &api) || api.code != 403 {
		t.Fatalf("a grandchild bound its parent's path: %v, want 403", err)
	}
}

// GET /info on a container's socket says where its binds resolve and, on a
// shared-engine rig (dockerSocket: any), that its ports listen on its own
// loopback; the machine's own socket says neither. Under the default
// policy a child's ports are the machine's (portsOnOwnerLoopback).
func TestDelegatedInfoSaysWhereBindsAndPortsAre(t *testing.T) {
	s, owner, child, _, _ := delegatedFixture(t)
	for _, policy := range []string{"", `{"dockerSocket":"trusted"}`, `{"dockerSocket":"any"}`} {
		s.cachePolicy = policyLoader{path: engineForPolicy(t, policy).cachePolicy.path}
		rig := strings.Contains(policy, "any")
		var info struct{ Labels []string }
		if code := getJSON(t, delegatedClient(t, s, owner.ID), "/info", &info); code != 200 ||
			!slices.Contains(info.Labels, delegatedBindsLabel) || slices.Contains(info.Labels, delegatedPortsLabel) != rig {
			t.Fatalf("policy %q: delegated /info: %d %v", policy, code, info.Labels)
		}
		if s.portsOnOwnerLoopback(child) != rig || s.portsOnOwnerLoopback(owner) {
			t.Fatalf("policy %q: the child's ports on its job's loopback %v, the host-created owner's %v", policy, s.portsOnOwnerLoopback(child), s.portsOnOwnerLoopback(owner))
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/info", nil))
	if strings.Contains(rec.Body.String(), "io.micropod.binds") || strings.Contains(rec.Body.String(), "io.micropod.ports") {
		t.Fatalf("the machine's socket says its binds are a container's: %s", rec.Body)
	}
}

// The config probes a create runs (a project's .npmrc registry, a bound go
// env GOPROXY) read a child's binds as its create holds them: a bind of a
// path in the job's workspace volume is that volume's directory there, so a
// checkout's own registry is the child's and the policy's npm proxy does not
// override it, as it does not on the host's socket. Below the directory
// only: a .npmrc at the volume's root, or one a symlink in the checkout
// points at there, is no file the child sees, and the proxy stays.
func TestOwnerViewConfigProbesReadTheJobsCheckout(t *testing.T) {
	useVolumeStore(t)
	oldVolumes, oldFacts, oldProxies := configVolumesDir, imageFactsDir, dependencyProxies
	configVolumesDir, imageFactsDir = filepath.Join(volumeStore, "volumes"), t.TempDir()
	dependencyProxies = &proxyHealth{probe: func(string) bool { return true }}
	t.Cleanup(func() { configVolumesDir, imageFactsDir, dependencyProxies = oldVolumes, oldFacts, oldProxies })
	ws := t.TempDir()
	owner := ownerViewOwner(t, ws)
	for name, body := range map[string]string{
		"_work/repo/repo/.npmrc":   "registry=https://npm.project.example/\n",
		"_work/repo/repo/ci/goenv": "GOPROXY=https://goproxy.project.example\n",
		".npmrc":                   "registry=https://npm.volume-root.example/\n",
	} {
		p := volumeDir("cf-ws-run1", name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(volumeDir("cf-ws-run1", "_work/other/other"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(volumeDir("cf-ws-run1", "_work/linked/linked"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../.npmrc", volumeDir("cf-ws-run1", "_work/linked/linked/.npmrc")); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(t.TempDir(), "cache-policy.json")
	if err := os.WriteFile(policy, []byte(`{"npmRegistry":"http://10.42.0.1:7677/npm","goProxy":"http://10.42.0.1:7677/go"}`), 0644); err != nil {
		t.Fatal(err)
	}
	facts := nodeGoFacts()
	facts.Version, facts.ImageID = factsVersion, "sha256:"+strings.Repeat("ab", 32)
	if err := writeCachedFacts(facts); err != nil {
		t.Fatal(err)
	}
	s := &dockerEngine{workspace: ws, containers: map[string]*dockerContainer{owner.ID: owner}, cachePolicy: policyLoader{path: policy}}
	ctx := withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: owner.ID}), owner.ID)
	decide := func(binds ...string) cachePlan {
		t.Helper()
		spec := dockerConfig{Image: "node:20", WorkingDir: "/app", HostConfig: dockerHost{Binds: binds}}
		plan, _, err := s.cacheDecisionFor(ctx, spec, facts.ImageID, "")
		if err != nil {
			t.Fatal(err)
		}
		return *plan
	}
	// docker run -v "$PWD:/app" -w /app node:20 npm ci, in the checkout.
	p := decide("/workspace/_work/repo/repo:/app", "/workspace/_work/repo/repo/ci/goenv:/root/.config/go/env:ro")
	if v, set := envOf(p, "npm_config_registry"); set || p.Proxy["npm"] != proxySkipNpmrc {
		t.Errorf("the checkout's own .npmrc registry: npm %q (npm_config_registry %q), want %s", p.Proxy["npm"], v, proxySkipNpmrc)
	}
	if v, set := envOf(p, "GOPROXY"); set || p.Proxy["gomod"] != proxySkipGoEnv {
		t.Errorf("the bound go env file's GOPROXY: gomod %q (GOPROXY %q), want %s", p.Proxy["gomod"], v, proxySkipGoEnv)
	}
	// A checkout with no .npmrc of its own: the volume's root is not in the
	// child, nor is what a symlink in the checkout points at there.
	for _, dir := range []string{"other/other", "linked/linked"} {
		p := decide("/workspace/_work/" + dir + ":/app")
		if v, _ := envOf(p, "npm_config_registry"); v != "http://10.42.0.1:7677/npm" || p.Proxy["npm"] != proxyInjected {
			t.Errorf("%s: npm %q (npm_config_registry %q), want the policy's proxy: the probe read a file the child does not see", dir, p.Proxy["npm"], v)
		}
	}
	// The probe made nothing: a missing -v source is the create's to make.
	decide("/workspace/_work/repo/repo/not/yet:/app")
	if _, err := os.Stat(volumeDir("cf-ws-run1", "_work/repo/repo/not")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a config probe made a missing bind source: %v", err)
	}
}
