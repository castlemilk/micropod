package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseEphemeralServiceTmpfsPolicy(t *testing.T) {
	valid := map[string]uint64{
		`{}`:                                         0,
		`{"ephemeralServiceTmpfsBytes":null}`:        0,
		`{"ephemeralServiceTmpfsBytes":0}`:           0,
		`{"ephemeralServiceTmpfsBytes":268435456}`:   256 << 20,
		`{"ephemeralServiceTmpfsBytes":4294967296}`:  4 << 30,
		`{"ephemeralServiceTmpfsBytes":34359738368}`: 32 << 30,
	}
	for raw, want := range valid {
		pol, err := parseCachePolicy([]byte(raw))
		if err != nil {
			t.Fatalf("%s: unexpected error %v", raw, err)
		}
		if pol.EphemeralServiceTmpfsBytes != want {
			t.Fatalf("%s: got %d, want %d", raw, pol.EphemeralServiceTmpfsBytes, want)
		}
	}
	// Out-of-bounds or malformed values must read as 0 (ext4) without failing
	// the cache policy closed.
	for _, bad := range []string{
		`{"ephemeralServiceTmpfsBytes":1048576}`,
		`{"ephemeralServiceTmpfsBytes":68719476736}`,
		`{"ephemeralServiceTmpfsBytes":-1}`,
		`{"ephemeralServiceTmpfsBytes":"4g"}`,
		`{"ephemeralServiceTmpfsBytes":true}`,
	} {
		pol, err := parseCachePolicy([]byte(bad))
		if err != nil {
			t.Fatalf("%s: expected non-fatal parse, got %v", bad, err)
		}
		if pol.EphemeralServiceTmpfsBytes != 0 {
			t.Fatalf("%s: expected 0 fallback, got %d", bad, pol.EphemeralServiceTmpfsBytes)
		}
	}
}

func TestShouldUseServiceTmpfsSelection(t *testing.T) {
	polOff := defaultCachePolicy()
	polOn := defaultCachePolicy()
	polOn.EphemeralServiceTmpfsBytes = 4 << 30

	pgEp := []string{"docker-entrypoint.sh"}
	pgCmd := []string{"postgres"}

	// Off by default unless label opts in.
	if use, _ := shouldUseServiceTmpfs(polOff, dockerConfig{}, pgEp, pgCmd); use {
		t.Fatal("expected off by default when policy is 0")
	}
	if use, capB := shouldUseServiceTmpfs(polOff, dockerConfig{Labels: map[string]string{serviceTmpfsLabel: "on"}}, pgEp, pgCmd); !use || capB != defaultEphemeralServiceTmpfsBytes {
		t.Fatalf("explicit label opt-in = (%v, %d), want (true, %d)", use, capB, defaultEphemeralServiceTmpfsBytes)
	}

	// Policy on: enables postgres, flag-only postgres, redis, valkey, mongo, rabbitmq, clickhouse.
	for _, tc := range []struct {
		name string
		spec dockerConfig
		ep   []string
		cmd  []string
		want bool
	}{
		{"postgres default", dockerConfig{}, pgEp, pgCmd, true},
		{"postgres flag-only cmd", dockerConfig{Cmd: []string{"-c", "max_connections=200"}}, pgEp, pgCmd, true},
		{"postgres explicit shell", dockerConfig{Cmd: []string{"sh", "-c", "echo hi"}}, pgEp, pgCmd, false},
		{"postgres entrypoint shell", dockerConfig{Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "echo hi"}}, pgEp, pgCmd, false},
		{"redis", dockerConfig{}, []string{"docker-entrypoint.sh"}, []string{"redis-server"}, true},
		{"valkey", dockerConfig{}, nil, []string{"valkey-server"}, true},
		{"mongo", dockerConfig{}, []string{"docker-entrypoint.sh"}, []string{"mongod"}, true},
		{"rabbitmq", dockerConfig{}, []string{"docker-entrypoint.sh"}, []string{"rabbitmq-server"}, true},
		{"clickhouse", dockerConfig{}, []string{"/entrypoint.sh"}, []string{"clickhouse-server"}, true},
		{"mysql excluded (O_DIRECT)", dockerConfig{}, []string{"docker-entrypoint.sh"}, []string{"mysqld"}, false},
		{"mariadb excluded (O_DIRECT)", dockerConfig{}, []string{"docker-entrypoint.sh"}, []string{"mariadbd"}, false},
		{"minio excluded (O_DIRECT)", dockerConfig{}, []string{"/usr/bin/minio"}, nil, false},
		{"alpine shell excluded", dockerConfig{}, nil, []string{"/bin/sh"}, false},
		{"label opt-out", dockerConfig{Labels: map[string]string{serviceTmpfsLabel: "off"}}, pgEp, pgCmd, false},
		{"durable restart unless-stopped", dockerConfig{HostConfig: dockerHost{RestartPolicy: dockerRestartPolicy{Name: "unless-stopped"}}}, pgEp, pgCmd, false},
		{"durable restart always even with label on", dockerConfig{Labels: map[string]string{serviceTmpfsLabel: "on"}, HostConfig: dockerHost{RestartPolicy: dockerRestartPolicy{Name: "always"}}}, pgEp, pgCmd, false},
		{"explicit restart no allowed", dockerConfig{HostConfig: dockerHost{RestartPolicy: dockerRestartPolicy{Name: "no"}}}, pgEp, pgCmd, true},
	} {
		got, _ := shouldUseServiceTmpfs(polOn, tc.spec, tc.ep, tc.cmd)
		if got != tc.want {
			t.Errorf("%s: shouldUseServiceTmpfs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServiceTmpfsVolumeLifecycleAndHeadroomFallback(t *testing.T) {
	ext4Root := t.TempDir()
	tmpfsRoot := t.TempDir()
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(ext4Root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldVolStore, oldTmpfsStore := volumeStore, tmpfsVolumeStore
	oldMountFn, oldHeadroomFn, oldSyncDir := tmpfsVolumeMountFn, tmpfsVolumeHeadroomFn, syncRecordDir
	volumeStore, tmpfsVolumeStore = ext4Root, tmpfsRoot
	var mountCalls, syncCalls atomic.Int32
	tmpfsVolumeMountFn = func(dir string, capBytes uint64, remount bool) error {
		mountCalls.Add(1)
		return os.MkdirAll(dir, 0o755)
	}
	headroomOK := true
	tmpfsVolumeHeadroomFn = func() (bool, string) {
		if !headroomOK {
			return false, "simulated low memory"
		}
		return true, ""
	}
	syncRecordDir = func(string) error {
		syncCalls.Add(1)
		return nil
	}
	t.Cleanup(func() {
		volumeStore, tmpfsVolumeStore = oldVolStore, oldTmpfsStore
		tmpfsVolumeMountFn, tmpfsVolumeHeadroomFn, syncRecordDir = oldMountFn, oldHeadroomFn, oldSyncDir
		tmpfsVolumes.Range(func(k, _ any) bool {
			tmpfsVolumes.Delete(k)
			return true
		})
	})

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	tmpfsVol := engineID()
	spec := dockerConfig{AnonymousVolumes: []string{tmpfsVol}}

	// 1. Create on tmpfs pool: zero ext4 sync, tracked in tmpfsVolumes, visible in inspect + allVolumeNames.
	made, ext4Created, err := s.makeAnonymousVolumesWithBackingNoSyncLocked(context.Background(), spec, true, 4<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 1 || made[0] != tmpfsVol || ext4Created {
		t.Fatalf("got made=%v ext4Created=%v, want [%s] false", made, ext4Created, tmpfsVol)
	}
	if mountCalls.Load() != 1 {
		t.Fatalf("expected 1 pool mount call, got %d", mountCalls.Load())
	}
	if !isTmpfsVolume(tmpfsVol) {
		t.Fatal("expected volume tracked as tmpfs")
	}
	if !strings.HasPrefix(volumePath(tmpfsVol), tmpfsRoot) || !strings.HasPrefix(volumeDirRoot(tmpfsVol), tmpfsRoot) {
		t.Fatalf("tmpfs volume path=%s root=%s not under %s", volumePath(tmpfsVol), volumeDirRoot(tmpfsVol), tmpfsRoot)
	}
	info, err := inspectVolume(tmpfsVol)
	if err != nil {
		t.Fatal(err)
	}
	if info.Labels[dockerTmpfsBackingLabel] != dockerTmpfsBackingValue || info.Labels[dockerAnonymousVolumeLabel] != "" {
		t.Fatalf("unexpected tmpfs volume labels: %+v", info.Labels)
	}
	// Write a file inside the tmpfs volume.
	if err := os.WriteFile(filepath.Join(volumePath(tmpfsVol), "PG_VERSION"), []byte("17\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Headroom failure falls back seamlessly to ext4.
	headroomOK = false
	beforeFB := serviceTmpfsFallbacks.Load()
	ext4Vol := engineID()
	made2, ext4Created2, err := s.makeAnonymousVolumesWithBackingNoSyncLocked(context.Background(), dockerConfig{AnonymousVolumes: []string{ext4Vol}}, true, 4<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(made2) != 1 || !ext4Created2 || isTmpfsVolume(ext4Vol) {
		t.Fatalf("expected ext4 fallback: made=%v ext4Created=%v isTmpfs=%v", made2, ext4Created2, isTmpfsVolume(ext4Vol))
	}
	if serviceTmpfsFallbacks.Load() <= beforeFB {
		t.Fatal("expected serviceTmpfsFallbacks counter to increment")
	}
	if !strings.HasPrefix(volumePath(ext4Vol), ext4Root) {
		t.Fatalf("fallback volume path %s not under ext4 root %s", volumePath(ext4Vol), ext4Root)
	}

	// 3. allVolumeNames includes both tmpfs and ext4 volumes.
	all, err := allVolumeNames()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(all, tmpfsVol) || !slices.Contains(all, ext4Vol) {
		t.Fatalf("allVolumeNames %v missing %s or %s", all, tmpfsVol, ext4Vol)
	}

	// 4. Removing the tmpfs volume skips ext4 syncVolumeNames completely and deletes its data.
	syncCalls.Store(0)
	rem := s.volumeRemovalLocked()
	if err := rem.remove(tmpfsVol); err != nil {
		t.Fatal(err)
	}
	if err := rem.commit(true); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("removing tmpfs-only volume unexpectedly synced ext4 (%d calls)", syncCalls.Load())
	}
	if isTmpfsVolume(tmpfsVol) {
		t.Fatal("removed tmpfs volume still tracked")
	}
	if _, err := os.Stat(filepath.Join(tmpfsRoot, "volumes", tmpfsVol)); !os.IsNotExist(err) {
		t.Fatalf("removed tmpfs volume dir still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpfsRoot, "volume-meta", tmpfsVol+".json")); !os.IsNotExist(err) {
		t.Fatalf("removed tmpfs volume meta still exists: %v", err)
	}

	// Verify imageEntrypointAndCmd extracts OCI config Entrypoint & Cmd.
	rawInfo, _ := json.Marshal(map[string]any{
		"imageSpec": map[string]any{
			"config": map[string]any{
				"Entrypoint": []string{"docker-entrypoint.sh"},
				"Cmd":        []string{"postgres"},
			},
		},
	})
	ep, cmd := imageEntrypointAndCmd(string(rawInfo))
	if strings.Join(ep, ",") != "docker-entrypoint.sh" || strings.Join(cmd, ",") != "postgres" {
		t.Fatalf("imageEntrypointAndCmd = (%v, %v)", ep, cmd)
	}
}
