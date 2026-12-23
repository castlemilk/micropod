package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
)

func TestReaderGoModFindsContainerRootFSWorkspaceAndNestedModules(t *testing.T) {
	s := &dockerEngine{}
	oldHook := openRootFSUpperForHarvest
	t.Cleanup(func() { openRootFSUpperForHarvest = oldHook })

	t.Run("cuttle_workspace_in_container_rootfs_upper", func(t *testing.T) {
		upper := t.TempDir()
		if err := os.MkdirAll(filepath.Join(upper, "workspace"), 0755); err != nil {
			t.Fatal(err)
		}
		wantMod := "module github.com/skunkworq/uptime\n\ngo 1.27.5\n\nrequire github.com/google/uuid v1.6.0\n"
		if err := os.WriteFile(filepath.Join(upper, "workspace", "go.mod"), []byte(wantMod), 0644); err != nil {
			t.Fatal(err)
		}
		openRootFSUpperForHarvest = func(_ *dockerEngine, _ *dockerContainer) *os.File {
			f, err := os.Open(upper)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:     strings.Repeat("a", 64),
			RootFS: &dockerRootFS{Ready: true},
			Config: dockerConfig{
				Env: []string{"CUTTLE_WORKSPACE=/workspace"},
			},
		}}
		got, why := s.readerGoMod(c, nil)
		if why != "" || string(got) != wantMod {
			t.Fatalf("readerGoMod = (%q, %q), want (%q, \"\")", string(got), why, wantMod)
		}
	})

	t.Run("gha_runner_nested_repo_checkout_in_rootfs_upper", func(t *testing.T) {
		upper := t.TempDir()
		repoDir := filepath.Join(upper, "root", "actions-runner", "_work", "token-horizon", "token-horizon")
		if err := os.MkdirAll(repoDir, 0755); err != nil {
			t.Fatal(err)
		}
		wantMod := "module github.com/castlemilk/token-horizon\n\ngo 1.27.5\n\nrequire golang.org/x/sys v0.30.0\n"
		if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte(wantMod), 0644); err != nil {
			t.Fatal(err)
		}
		openRootFSUpperForHarvest = func(_ *dockerEngine, _ *dockerContainer) *os.File {
			f, err := os.Open(upper)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:     strings.Repeat("b", 64),
			RootFS: &dockerRootFS{Ready: true},
			Config: dockerConfig{},
		}}
		got, why := s.readerGoMod(c, nil)
		if why != "" || string(got) != wantMod {
			t.Fatalf("readerGoMod = (%q, %q), want (%q, \"\")", string(got), why, wantMod)
		}
	})

	t.Run("nested_depth2_submodule_prefers_go_mod_with_require", func(t *testing.T) {
		upper := t.TempDir()
		ws := filepath.Join(upper, "workspace")
		if err := os.MkdirAll(filepath.Join(ws, "guest", "runner"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "guest", "go.mod"), []byte("module example.com/wrapper\n\ngo 1.27.5\n"), 0644); err != nil {
			t.Fatal(err)
		}
		wantMod := "module example.com/runner\n\ngo 1.27.5\n\nrequire github.com/google/uuid v1.6.0\n"
		if err := os.WriteFile(filepath.Join(ws, "guest", "runner", "go.mod"), []byte(wantMod), 0644); err != nil {
			t.Fatal(err)
		}
		openRootFSUpperForHarvest = func(_ *dockerEngine, _ *dockerContainer) *os.File {
			f, err := os.Open(upper)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:     strings.Repeat("c", 64),
			RootFS: &dockerRootFS{Ready: true},
			Config: dockerConfig{Env: []string{"CUTTLE_WORKSPACE=/workspace"}},
		}}
		got, why := s.readerGoMod(c, nil)
		if why != "" || string(got) != wantMod {
			t.Fatalf("readerGoMod = (%q, %q), want (%q, \"\")", string(got), why, wantMod)
		}
	})

	t.Run("rootfs_upper_refuses_symlink_escape_and_gowork", func(t *testing.T) {
		secret := filepath.Join(t.TempDir(), "go.mod")
		_ = os.WriteFile(secret, []byte("module secret\nrequire foo v1.0.0\n"), 0644)
		upper := t.TempDir()
		ws := filepath.Join(upper, "workspace")
		if err := os.MkdirAll(ws, 0755); err != nil {
			t.Fatal(err)
		}
		_ = os.Symlink(secret, filepath.Join(ws, "go.mod"))
		openRootFSUpperForHarvest = func(_ *dockerEngine, _ *dockerContainer) *os.File {
			f, err := os.Open(upper)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:     strings.Repeat("d", 64),
			RootFS: &dockerRootFS{Ready: true},
			Config: dockerConfig{Env: []string{"CUTTLE_WORKSPACE=/workspace"}},
		}}
		if _, why := s.readerGoMod(c, nil); why != harvestNoGoMod {
			t.Fatalf("symlink escape got why=%q, want %q", why, harvestNoGoMod)
		}

		// Replace symlink with real go.mod + go.work -> must refuse go-work.
		_ = os.Remove(filepath.Join(ws, "go.mod"))
		_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module ok\nrequire foo v1.0.0\n"), 0644)
		_ = os.WriteFile(filepath.Join(ws, "go.work"), []byte("go 1.27.5\n"), 0644)
		if _, why := s.readerGoMod(c, nil); why != harvestRefused+"go-work" {
			t.Fatalf("go.work refusal got why=%q, want %q", why, harvestRefused+"go-work")
		}
	})
}

func TestReaderExitClassifiesZeroUpperNonGoContainerBelowThreshold(t *testing.T) {
	useSealed(t)
	s := engineForPolicy(t, `{"mode":"auto","sealedGo":{"mode":"modules","toolchains":["docker.io/library/golang@sha256:`+strings.Repeat("ab", 32)+`"]}}`)
	q := newSealedSeeder(s)
	q.keys[testKey] = sealedKeyInfo{ref: "golang@sha256:ab", imageID: "sha256:" + strings.Repeat("1", 64), goVersion: "go1.27.5"}

	zero := uint64(0)
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:      strings.Repeat("e", 64),
		ImageID: "sha256:" + strings.Repeat("9", 64), // non-Go runner image (e.g. gha-job running Node)
		Cache:   &cachePlan{Scope: "cf-node", GoImage: false},
	}}
	v := &goViewState{Lowers: []string{"sealed:std"}, UpperEntries: &zero}
	if got := q.readerExit(c, nil, v); got != harvestBelowThreshold {
		t.Fatalf("zero-entry non-Go container harvest = %q, want %q", got, harvestBelowThreshold)
	}
}

func TestRecommendationsNormalizeGoVersionsAndPreferPinnedDominant(t *testing.T) {
	store := &wave2AutoIndexStore{
		records: map[string]*images.Image{
			"docker.io/library/golang:1.27.4": {Name: "docker.io/library/golang:1.27.4"},
		},
	}
	s := engineForPolicy(t, `{"mode":"auto","sealedGo":{"mode":"modules","toolchains":["docker.io/library/golang@sha256:`+strings.Repeat("aa", 32)+`"]}}`)
	s.node.imageStore = store

	oldSeeder := sealedSeed
	t.Cleanup(func() { sealedSeed = oldSeeder })
	q := newSealedSeeder(s)
	q.keys["pinned1274"] = sealedKeyInfo{ref: "golang@sha256:aa", goVersion: "go1.27.4"}
	q.keys["pinned1275"] = sealedKeyInfo{ref: "golang@sha256:bb", goVersion: "go1.27.5"}
	// Simulate Gamma-64GB: unpinned go1.26.4 outnumbers pinned go1.27.5, and
	// golang:1.27.4 image overlaps with go1.27.4 toolchain.
	for i := 0; i < 7; i++ {
		q.metrics.unpinnedImage("sha256:unpinned", "go1.26.4")
	}
	q.metrics.recordMatchedUnpinned("go1.27.5")
	q.metrics.recordMatchedUnpinned("go1.27.5")
	q.metrics.recordMatchedUnpinned("go1.27.4")
	sealedSeed = q

	rep := s.buildRecommendations(context.Background(), time.Now())
	var goGrp *versionAlignmentGroup
	for i := range rep.VersionGroups {
		if rep.VersionGroups[i].Ecosystem == "go" {
			goGrp = &rep.VersionGroups[i]
			break
		}
	}
	if goGrp == nil {
		t.Fatalf("missing go version group: %+v", rep.VersionGroups)
	}
	// golang:1.27.4 and go1.27.4 must coalesce (3 versions total: go1.26.4, go1.27.5, go1.27.4).
	if len(goGrp.Versions) != 3 {
		t.Fatalf("go versions not coalesced: %+v", goGrp.Versions)
	}
	for _, v := range goGrp.Versions {
		if v.Version == "1.27.4" {
			t.Fatalf("unnormalized bare 1.27.4 remained alongside go1.27.4: %+v", goGrp.Versions)
		}
	}
	// Consolidation target must prefer pinned go1.27.5 over unpinned go1.26.4.
	if goGrp.DominantVersion != "go1.27.5" {
		t.Fatalf("dominant go version = %q, want pinned go1.27.5 (rows=%+v)", goGrp.DominantVersion, goGrp.Versions)
	}
}

func TestDefaultStandbyPoolTargetScalesWithCPUs(t *testing.T) {
	cases := map[int]int{
		2:  4,
		4:  4,
		8:  4,
		10: 5,
		12: 6,
		16: 8,
		32: 8,
	}
	for cpus, want := range cases {
		if got := defaultStandbyPoolTargetForCPUs(cpus); got != want {
			t.Errorf("defaultStandbyPoolTargetForCPUs(%d) = %d, want %d", cpus, got, want)
		}
	}
}
