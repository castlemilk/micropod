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

// A bind --volumes-from copies is the source container's as its record holds
// it, the host's spelling, and stays that bind: the owner-view rule (a child's
// bind source is a path as its creator sees it, ownerViewBinds) is for the
// binds a create names itself. The owner binds /srv/ws/job at /work and
// mounts volume data at /srv; child A's -v /work/x:/x is the bind
// /srv/ws/job/x:/x, and child B, --volumes-from A, gets that same directory,
// not volume data's ws/job/x (nor a refusal when the owner has a tmpfs at
// /srv).
func TestVolumesFromCopiesABindAsItsSourceHasIt(t *testing.T) {
	for _, ownerSrv := range []dockerMount{{Type: "volume", Source: "data", Target: "/srv"}, {Type: "tmpfs", Target: "/srv"}} {
		owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "job", Phase: "running", EngineSocket: true}, changed: make(chan struct{})}
		owner.Config.HostConfig.Binds = []string{"/srv/ws/job:/work"}
		if ownerSrv.Type == "tmpfs" {
			owner.Config.HostConfig.Tmpfs = map[string]string{"/srv": ""}
		} else {
			owner.Config.HostConfig.Mounts = []dockerMount{ownerSrv}
		}
		childA := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Name: "a", Phase: "exited", CreatedBy: owner.ID}, changed: make(chan struct{})}
		childA.Config.HostConfig.Binds = []string{"/srv/ws/job/x:/x"}
		s := &dockerEngine{containers: map[string]*dockerContainer{owner.ID: owner, childA.ID: childA}}
		spec := dockerConfig{Image: "alpine"}
		spec.HostConfig.VolumesFrom = []string{"a"}
		if err := s.resolveVolumesFrom(withViewer(context.Background(), owner.ID), &spec); err != nil {
			t.Fatalf("owner %s at /srv: --volumes-from a: %v", ownerSrv.Type, err)
		}
		if err := ownerViewBinds(owner, &spec); err != nil {
			t.Errorf("owner %s at /srv: child B's create is refused: %v", ownerSrv.Type, err)
			continue
		}
		mounts, err := spec.mounts()
		if err != nil {
			t.Fatal(err)
		}
		if len(mounts) != 1 || mounts[0].Type != "bind" || mounts[0].Source != "/srv/ws/job/x" || mounts[0].Target != "/x" || mounts[0].subpath() != "" {
			t.Errorf("owner %s at /srv: child B mounts %+v, want child A's bind /srv/ws/job/x at /x", ownerSrv.Type, mounts)
		}
	}
}
