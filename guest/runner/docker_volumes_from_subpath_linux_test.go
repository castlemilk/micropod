package main

import (
	"context"
	"strings"
	"testing"
)

// --volumes-from a container that mounts a directory of a volume (a job's
// child whose bind of a workspace path became that volume's mount at the
// path, ownerViewBinds) gives the new container that directory, as the
// source has it, never the whole volume: the subpath the engine set on the
// source is copied with the mount, and :ro and :rw still apply to it.
func TestVolumesFromKeepsAVolumeDirectoryMount(t *testing.T) {
	source := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Name: "child", Phase: "running"}, changed: make(chan struct{})}
	source.Config.HostConfig.Mounts = []dockerMount{
		{Type: "volume", Source: "cf-ws-run1", Target: "/app", VolumeOptions: &dockerVolumeOptions{Subpath: "_work/repo/sub"}},
		{Type: "volume", Source: "cache", Target: "/cache", ReadOnly: true},
	}
	s := &dockerEngine{containers: map[string]*dockerContainer{source.ID: source}}
	for _, tc := range []struct {
		from           string
		appRO, cacheRO bool
	}{{"child", false, true}, {"child:ro", true, true}, {"child:rw", false, false}} {
		spec := dockerConfig{Image: "alpine"}
		spec.HostConfig.VolumesFrom = []string{tc.from}
		if err := s.resolveVolumesFrom(context.Background(), &spec); err != nil {
			t.Fatalf("%s: %v", tc.from, err)
		}
		got := map[string]dockerMount{}
		for _, m := range spec.HostConfig.Mounts {
			got[m.Target] = m
		}
		app, cache := got["/app"], got["/cache"]
		if app.Type != "volume" || app.Source != "cf-ws-run1" || app.subpath() != "_work/repo/sub" || app.ReadOnly != tc.appRO {
			t.Errorf("%s: /app is %+v (subpath %q), want cf-ws-run1/_work/repo/sub ro=%v", tc.from, app, app.subpath(), tc.appRO)
			continue
		}
		if cache.Source != "cache" || cache.subpath() != "" || cache.ReadOnly != tc.cacheRO {
			t.Errorf("%s: /cache is %+v, want the whole volume ro=%v", tc.from, cache, tc.cacheRO)
		}
		if _, err := spec.mounts(); err != nil {
			t.Errorf("%s: the copied mounts do not validate: %v", tc.from, err)
		}
		// The copy is the new container's own: changing it leaves the source's.
		app.VolumeOptions.Subpath = "elsewhere"
		if source.Config.HostConfig.Mounts[0].subpath() != "_work/repo/sub" {
			t.Fatalf("%s: the source's subpath changed with the copy", tc.from)
		}
	}
}
