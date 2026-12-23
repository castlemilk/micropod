package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDockerPID1ConfigureCRI(t *testing.T) {
	launcher, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("image_config_spec_decodes_entrypoint_cmd_env", func(t *testing.T) {
		raw := `{"imageSpec":{"config":{"Labels":{"a":"b"},"Entrypoint":["docker-entrypoint.sh"],"Cmd":["postgres"],"Env":["PATH=/bin","TERM=vt100"]},"rootfs":{"type":"layers","diff_ids":["sha256:` + strings.Repeat("1", 64) + `"]}}}`
		var spec dockerImageConfigSpec
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			t.Fatal(err)
		}
		cfg := spec.config()
		if !cfg.hasConfig || !slices.Equal(cfg.entrypoint, []string{"docker-entrypoint.sh"}) ||
			!slices.Equal(cfg.cmd, []string{"postgres"}) || !slices.Equal(cfg.env, []string{"PATH=/bin", "TERM=vt100"}) {
			t.Fatalf("decoded dockerImageConfig = %+v", cfg)
		}
	})

	img := dockerImageConfig{
		hasConfig:  true,
		entrypoint: []string{"docker-entrypoint.sh"},
		cmd:        []string{"postgres"},
		env:        []string{"PATH=/usr/bin"},
	}

	t.Run("default_image_entrypoint_and_cmd", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-101"}
		cfg := &cri.ContainerConfig{}
		if !p.configureCRI(cfg, img) {
			t.Fatal("configureCRI returned false")
		}
		target := "/dev/.micropod-pid1-101"
		if !slices.Equal(cfg.Command, []string{target + "/launch"}) {
			t.Fatalf("Command = %v", cfg.Command)
		}
		wantArgs := []string{dockerPID1Command, target + "/io", "output", "docker-entrypoint.sh", "postgres"}
		if !slices.Equal(cfg.Args, wantArgs) {
			t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
		}
		if len(cfg.Mounts) != 2 || cfg.Mounts[0].ContainerPath != target || cfg.Mounts[0].HostPath != p.dir || !cfg.Mounts[0].Readonly ||
			cfg.Mounts[1].ContainerPath != target+"/launch" || cfg.Mounts[1].HostPath != launcher || !cfg.Mounts[1].Readonly {
			t.Fatalf("Mounts = %+v", cfg.Mounts)
		}
	})

	t.Run("user_args_inherit_image_entrypoint", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-102", openStdin: true}
		cfg := &cri.ContainerConfig{Args: []string{"-c", "max_connections=200"}}
		if !p.configureCRI(cfg, img) {
			t.Fatal("configureCRI returned false")
		}
		wantArgs := []string{dockerPID1Command, "/dev/.micropod-pid1-102/io", "pipes", "docker-entrypoint.sh", "-c", "max_connections=200"}
		if !slices.Equal(cfg.Args, wantArgs) {
			t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
		}
	})

	t.Run("user_entrypoint_clears_image_cmd", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-103"}
		cfg := &cri.ContainerConfig{Command: []string{"/bin/sh"}}
		if !p.configureCRI(cfg, img) {
			t.Fatal("configureCRI returned false")
		}
		wantArgs := []string{dockerPID1Command, "/dev/.micropod-pid1-103/io", "output", "/bin/sh"}
		if !slices.Equal(cfg.Args, wantArgs) {
			t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
		}
	})

	t.Run("tty_adds_term_only_when_absent_from_request_and_image", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-104", tty: true}
		cfg := &cri.ContainerConfig{Command: []string{"/bin/sh"}}
		if !p.configureCRI(cfg, img) {
			t.Fatal("configureCRI returned false")
		}
		if len(cfg.Envs) != 1 || cfg.Envs[0].Key != "TERM" || cfg.Envs[0].Value != "xterm" {
			t.Fatalf("Envs = %+v, want TERM=xterm", cfg.Envs)
		}
		// Image already defines TERM: must not override it with TERM=xterm.
		imgWithTerm := img
		imgWithTerm.env = []string{"TERM=vt100"}
		cfg2 := &cri.ContainerConfig{Command: []string{"/bin/sh"}}
		if !p.configureCRI(cfg2, imgWithTerm) {
			t.Fatal("configureCRI returned false with image TERM")
		}
		if len(cfg2.Envs) != 0 {
			t.Fatalf("Envs = %+v, want empty when image sets TERM", cfg2.Envs)
		}
	})

	t.Run("standin_command_does_not_require_image_config", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-105", command: []string{"stand-in", "idle"}}
		cfg := &cri.ContainerConfig{}
		if !p.configureCRI(cfg, dockerImageConfig{}) {
			t.Fatal("configureCRI returned false for stand-in")
		}
		target := "/dev/.micropod-pid1-105"
		wantArgs := []string{dockerPID1Command, target + "/io", "output", target + "/launch", "stand-in", "idle"}
		if !slices.Equal(cfg.Args, wantArgs) {
			t.Fatalf("Args = %v, want %v", cfg.Args, wantArgs)
		}
	})

	t.Run("collision_and_missing_config_fall_back_without_mutating", func(t *testing.T) {
		p := &dockerPID1{dir: "/run/micropod/pid1-106"}
		cfg := &cri.ContainerConfig{
			Command: []string{"/bin/sh"},
			Mounts:  []*cri.Mount{{ContainerPath: "/dev/.micropod-pid1-106/extra", HostPath: "/tmp"}},
		}
		if p.configureCRI(cfg, img) {
			t.Fatal("configureCRI accepted colliding mount")
		}
		if !slices.Equal(cfg.Command, []string{"/bin/sh"}) || len(cfg.Mounts) != 1 {
			t.Fatalf("failed configureCRI mutated cfg: %+v", cfg)
		}
		cfgNoImg := &cri.ContainerConfig{}
		if p.configureCRI(cfgNoImg, dockerImageConfig{}) {
			t.Fatal("configureCRI accepted missing image config without Command")
		}
		pTTY := &dockerPID1{dir: "/run/micropod/pid1-107", tty: true}
		if pTTY.configureCRI(&cri.ContainerConfig{Command: []string{"/bin/sh"}}, dockerImageConfig{}) {
			t.Fatal("configureCRI accepted TTY without image config env")
		}
	})
}

type countingStatSnapshots struct {
	keyedRootFSSnapshots
	statCalls atomic.Int32
}

func (c *countingStatSnapshots) Stat(ctx context.Context, r *snapshots.StatSnapshotRequest, opts ...grpc.CallOption) (*snapshots.StatSnapshotResponse, error) {
	c.statCalls.Add(1)
	return c.keyedRootFSSnapshots.Stat(ctx, r, opts...)
}

func TestPrepareDirectDockerRootFSElidesSecondSyncAndSkipsPostPrepareStat(t *testing.T) {
	oldWrite := writeRecord
	oldElide := canElideRootFSPrepareCommit
	t.Cleanup(func() {
		writeRecord = oldWrite
		canElideRootFSPrepareCommit = oldElide
	})

	var saves []observedSave
	writeRecord = func(r dockerRecord, _ string, durable bool) (bool, error) {
		if r.RootFS != nil {
			cp := *r.RootFS
			r.RootFS = &cp
		}
		saves = append(saves, observedSave{durable: durable, record: r})
		return true, nil
	}

	dockerID := strings.Repeat("e", 64)
	imgID := "sha256:" + strings.Repeat("2", 64)
	parent := "sha256:" + strings.Repeat("f", 64)

	t.Run("confirmed_direct_elides_ready_sync_and_skips_post_prepare_stat", func(t *testing.T) {
		saves = nil
		canElideRootFSPrepareCommit = func(string) bool { return true }
		snaps := &countingStatSnapshots{
			keyedRootFSSnapshots: keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
				parent: {Name: parent, Kind: snapshots.Kind_COMMITTED},
			}},
		}
		s := &dockerEngine{node: node{snapshots: snaps}}
		s.directRetainedRootFS.Store(1)
		s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})
		c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, ImageID: imgID, Name: "fast", Phase: "starting"}, changed: make(chan struct{})}

		key, ok, err := s.prepareDirectDockerRootFS(t.Context(), c)
		if err != nil || !ok || key != dockerRootFSKey(dockerID) {
			t.Fatalf("prepareDirectDockerRootFS = (%q, %v, %v)", key, ok, err)
		}
		// Expect both PrepareBootID (piggybacked on snapshots.Prepare meta.db commit)
		// and Ready=true (piggybacked on cri.CreateContainer meta.db commit) to elide
		// standalone dir fsyncs on full-journal ext4 when direct attach is confirmed.
		if len(saves) != 2 || saves[0].durable || saves[0].record.RootFS.Ready || saves[1].durable || !saves[1].record.RootFS.Ready {
			t.Fatalf("saves = %+v, want [non-durable prepare, non-durable ready]", saves)
		}
		if s.rootfsPrepareCommitsElided.Load() != 2 {
			t.Fatalf("rootfsPrepareCommitsElided = %d, want 2", s.rootfsPrepareCommitsElided.Load())
		}
		// Exactly 2 Stat calls (parent + pre-Prepare check overlapped), 0 post-Prepare Stat.
		if got := snaps.statCalls.Load(); got != 2 {
			t.Fatalf("statCalls = %d, want 2 (overlapped parent + own, no post-Prepare Stat)", got)
		}
	})

	t.Run("unprobed_boot_keeps_ready_save_durable", func(t *testing.T) {
		saves = nil
		canElideRootFSPrepareCommit = func(string) bool { return true }
		snaps := &countingStatSnapshots{
			keyedRootFSSnapshots: keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
				parent: {Name: parent, Kind: snapshots.Kind_COMMITTED},
			}},
		}
		s := &dockerEngine{node: node{snapshots: snaps}}
		s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})
		c := &dockerContainer{dockerRecord: dockerRecord{ID: dockerID, ImageID: imgID, Name: "unprobed", Phase: "starting"}, changed: make(chan struct{})}

		if _, ok, err := s.prepareDirectDockerRootFS(t.Context(), c); err != nil || !ok {
			t.Fatalf("prepareDirectDockerRootFS = (%v, %v)", ok, err)
		}
		if len(saves) != 2 || !saves[0].durable || !saves[1].durable {
			t.Fatalf("unprobed saves = %+v, want both durable", saves)
		}
		if s.rootfsPrepareCommitsElided.Load() != 0 {
			t.Fatalf("rootfsPrepareCommitsElided = %d, want 0", s.rootfsPrepareCommitsElided.Load())
		}
	})

	t.Run("sameJournaledExt4Device_is_false_on_non_ext4_tempdir", func(t *testing.T) {
		dir := t.TempDir()
		if sameJournaledExt4Device(dir, filepath.Join(dir, "missing")) {
			t.Fatal("sameJournaledExt4Device returned true for missing path")
		}
	})

	t.Run("ext4_fast_commit_superblock_detection", func(t *testing.T) {
		makeSB := func(magic uint16, compat uint32) []byte {
			sb := make([]byte, 1024)
			binary.LittleEndian.PutUint16(sb[0x38:], magic)
			binary.LittleEndian.PutUint32(sb[0x5C:], compat)
			return sb
		}
		if ext4SuperblockHasFastCommit(makeSB(ext4SuperMagic, 0x020c)) {
			t.Fatal("standard disk.ext4 compat 0x020c falsely flagged as fast_commit")
		}
		if ext4SuperblockHasFastCommit(makeSB(ext4SuperMagic, 0x022c)) {
			t.Fatal("dir_index caches.ext4 compat 0x022c falsely flagged as fast_commit")
		}
		if !ext4SuperblockHasFastCommit(makeSB(ext4SuperMagic, 0x060c)) {
			t.Fatal("fast_commit compat 0x060c not detected")
		}
		if ext4SuperblockHasFastCommit(makeSB(0x1234, 0x060c)) {
			t.Fatal("non-ext4 magic falsely flagged as fast_commit")
		}
		if ext4SuperblockHasFastCommit(make([]byte, 32)) {
			t.Fatal("short buffer falsely flagged as fast_commit")
		}

		// Verify file-offset reading at 1024 bytes.
		img := filepath.Join(t.TempDir(), "fake-ext4.img")
		raw := make([]byte, 4096)
		copy(raw[ext4SuperblockOffset:], makeSB(ext4SuperMagic, 0x020c))
		if err := os.WriteFile(img, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if deviceHasExt4FastCommit(img) {
			t.Fatal("deviceHasExt4FastCommit returned true for 0x020c image")
		}
		copy(raw[ext4SuperblockOffset:], makeSB(ext4SuperMagic, 0x060c))
		if err := os.WriteFile(img, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if !deviceHasExt4FastCommit(img) {
			t.Fatal("deviceHasExt4FastCommit returned false for 0x060c image")
		}
	})
}

type panicOnImageStatus struct {
	cri.ImageServiceClient
}

func (panicOnImageStatus) ImageStatus(context.Context, *cri.ImageStatusRequest, ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return nil, status.Error(codes.Internal, "ImageStatus must not be called when resolvedImage is set")
}

func TestRunProcessResolvedImageAndSkipCreated(t *testing.T) {
	oldReady := readyDir
	readyDir = t.TempDir()
	t.Cleanup(func() { readyDir = oldReady })

	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	if err := os.WriteFile(filepath.Join(readyDir, pod.id+"."+pod.pod), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	criID := strings.Repeat("2", 64)
	rt := &asyncDetachRuntime{pod: pod, criID: criID, containers: &fusedRootFSContainers{}}
	imgID := "sha256:" + strings.Repeat("a", 64)
	n := node{runtime: rt, images: panicOnImageStatus{}}
	var createdCalled atomic.Bool
	inlined := false
	res, err := n.runProcess(t.Context(), job{Trust: "trusted", Image: imgID, Command: []string{"true"}}, "crun", processHooks{
		resolvedImage: imgID,
		configure: func(context.Context, ownedPod, *cri.ContainerConfig) error {
			inlined = true
			return nil
		},
		skipCreated: func() bool { return inlined },
		created: func(context.Context, string, string) error {
			createdCalled.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runProcess: %v", err)
	}
	if !res.Hit || res.Image != imgID {
		t.Fatalf("res = %+v, want Hit=true and resolved image %s", res, imgID)
	}
	if createdCalled.Load() {
		t.Fatal("hooks.created ran despite skipCreated returning true")
	}
}
