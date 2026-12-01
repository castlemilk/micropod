package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Where the sealed Go store meets the rig line's other work: a job's child
// whose workspace is a directory of its job's volume (job-binds-ports'
// owner-view binds), a job's child that binds a path of its job's bind, and
// the stand-ins buildx-builders serves.

// startHeldAsStarts is what a start of c holds of its mounts: each opened as
// prepareStart opens them (openMountsWith, with the creator's hold for a
// child of a delegated socket) and mapped by target (mountFiles).
func startHeldAsStarts(t *testing.T, s *dockerEngine, c *dockerContainer, roots map[string]string, creator *creatorHold) *heldBinds {
	t.Helper()
	files, mounts, _, err := s.openMountsWith(c.Config, cacheVolumeRules{}, false, mountSockets{bindRoots: roots, creator: creator}, t.TempDir())
	if err != nil {
		t.Fatalf("the start's mounts: %v", err)
	}
	t.Cleanup(func() { closeMounts(files) })
	return &heldBinds{byTarget: mountFiles(files, mounts)}
}

// A job's child that builds in a directory of its job's workspace volume:
// its -v /workspace/_work/repo:/src is that volume's mount at the subpath
// (ownerViewBinds), its start binds the directory from a descriptor of it,
// and the harvest reads the project's go.mod through that descriptor: the
// child's, not the go.mod at the volume's root, and not one a rename put at
// the path since.
func TestSealedHarvestReadsAChildsGoModInItsJobsVolumeDirectory(t *testing.T) {
	needRoot(t)
	useVolumeStore(t)
	vol := filepath.Join(volumeStore, "volumes", "cf-ws-run1")
	repo := filepath.Join(vol, "_work", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(vol, "go.mod"), []byte("module example.com/root\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/child\n"), 0o644)
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "job", Phase: "running", EngineSocket: true}, changed: make(chan struct{})}
	owner.Config.HostConfig.Mounts = []dockerMount{{Type: "volume", Source: "cf-ws-run1", Target: "/workspace"}}
	spec := dockerConfig{Image: "golang:1", WorkingDir: "/src", HostConfig: dockerHost{Binds: []string{"/workspace/_work/repo:/src"}}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	mounts, err := spec.mounts()
	if err != nil || len(mounts) != 1 || mounts[0].Type != "volume" || mounts[0].subpath() != "_work/repo" {
		t.Fatalf("the child's workspace mount %+v (%v), want cf-ws-run1 at _work/repo", mounts, err)
	}
	s := &dockerEngine{workspace: t.TempDir(), containers: map[string]*dockerContainer{owner.ID: owner}}
	child := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), CreatedBy: owner.ID, Config: spec}}
	held := startHeldAsStarts(t, s, child, nil, nil)
	// The directory is moved and another project's put at its path before
	// the exit: the read follows what the start bound.
	if err := os.Rename(repo, repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(repo, 0o755)
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/other\n"), 0o644)
	if b, why := s.readerGoMod(child, held); why != "" || string(b) != "module example.com/child\n" {
		t.Fatalf("the harvest read %q (%s), want the child's own go.mod", b, why)
	}
	// With the working directory outside the mount it still finds it at the
	// mount's root, which is the directory, not the volume's.
	child.Config.WorkingDir = "/"
	if b, why := s.readerGoMod(child, held); why != "" || string(b) != "module example.com/child\n" {
		t.Fatalf("from the mount's root the harvest read %q (%s)", b, why)
	}
}

// A job's child that binds a path of its job's own bind (-v /work/src:/src
// where the job binds the workspace at /work): its start binds the directory
// below the job's bind (BindRoots, held by the job's running start), and the
// harvest reads the go.mod there through that descriptor.
func TestSealedHarvestReadsAChildsGoModBelowItsJobsBind(t *testing.T) {
	needRoot(t)
	useVolumeStore(t)
	ws := t.TempDir()
	src := filepath.Join(ws, "job", "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "go.mod"), []byte("module example.com/src\n"), 0o644)
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "job", Phase: "running", EngineSocket: true,
		Config: dockerConfig{Image: "golang:1", HostConfig: dockerHost{Binds: []string{filepath.Join(ws, "job") + ":/work"}}}}, changed: make(chan struct{})}
	s := &dockerEngine{workspace: ws, containers: map[string]*dockerContainer{owner.ID: owner}}
	files, mounts, _, err := s.openMountsWith(owner.Config, cacheVolumeRules{}, false, mountSockets{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeMounts(files)
	owner.binds = &heldBinds{byTarget: mountFiles(files, mounts)}
	spec := dockerConfig{Image: "golang:1", WorkingDir: "/src", HostConfig: dockerHost{Binds: []string{"/work/src:/src"}}}
	if err := ownerViewBinds(owner, &spec); err != nil {
		t.Fatal(err)
	}
	roots, err := delegatedBinds(owner, &spec)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	creator, err := s.creatorHoldLocked(owner.ID, owner.ID, roots)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	child := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), CreatedBy: owner.ID, Config: spec, BindRoots: roots}}
	held := startHeldAsStarts(t, s, child, child.delegatedBindRoots(), creator)
	if b, why := s.readerGoMod(child, held); why != "" || string(b) != "module example.com/src\n" {
		t.Fatalf("the harvest read %q (%s), want the child's go.mod", b, why)
	}
}

// A builder or binfmt stand-in runs no Go: its create carries no dependency
// cache (standInCreate), so it gets no Go build-cache view, no sealed
// generation pinned and no harvest, whatever the policy.
func TestSealedStandInsGetNoGoView(t *testing.T) {
	for _, create := range []struct{ name, body string }{
		{"buildx_buildkit_builder0", buildxBuilderCreate("buildx_buildkit_builder0")},
		{"", `{"Image":"tonistiigi/binfmt","Cmd":["--install","all"],"HostConfig":{"Privileged":true,"AutoRemove":true}}`},
	} {
		body, kind := standInCreate(create.name, []byte(create.body))
		if kind == "" {
			t.Fatalf("%q: not served as a stand-in", create.name)
		}
		spec, err := parseDockerConfig(body)
		if err != nil {
			t.Fatal(err)
		}
		pol := defaultCachePolicy()
		pol.SealedGo = &sealedGoPolicy{Mode: sealedModeStd, Toolchains: []string{"docker.io/library/golang@sha256:" + strings.Repeat("ab", 32)}}
		plan := decide(t, pol, spec, testFacts(golangEnv, nil))
		if plan.attached() || plan.Reason != planLabelOff || plan.Tools["gobuild"].Mode != "" {
			t.Errorf("%s stand-in: plan %+v, want no cache at all (label off)", kind, plan)
		}
		a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
		if a.goView != nil || len(a.sealedPins) != 0 || len(a.mounts) != 0 {
			t.Errorf("%s stand-in: a Go view %+v, %d sealed pins, %d mounts", kind, a.goView, len(a.sealedPins), len(a.mounts))
		}
		a.close()
	}
}
