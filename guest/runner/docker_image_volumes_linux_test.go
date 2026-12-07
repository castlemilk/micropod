package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// volumeTestImages answers every image status with one image whose verbose
// info declares VOLUMEs.
type volumeTestImages struct {
	cri.ImageServiceClient
	id, info string
}

func (f volumeTestImages) ImageStatus(_ context.Context, _ *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return &cri.ImageStatusResponse{Image: &cri.Image{Id: f.id}, Info: map[string]string{"info": f.info}}, nil
}

// Every container gets an anonymous volume at each of its image's VOLUME
// paths, as on dockerd, not only a privileged one; a path the request mounts
// something at (a bind, a volume, a tmpfs, its own -v PATH) is left as it
// is, and so is one at, inside or above a mount of the engine's own (a
// dependency cache: VOLUME /root/.m2 keeps the shared Maven cache).
func TestEveryContainerGetsItsImagesVolumes(t *testing.T) {
	info := `{"imageSpec":{"config":{"Volumes":{"/var/lib/docker":{},"/data":{},"relative":{},"/srv/":{}}}}}`
	vols := imageVolumes(info)
	if !slices.Equal(vols, []string{"/data", "/srv", "/var/lib/docker"}) {
		t.Fatalf("image volumes %v", vols)
	}
	for _, privileged := range []bool{false, true} {
		spec := dockerConfig{HostConfig: dockerHost{Privileged: privileged}}
		spec.withImageVolumes(vols, nil)
		if len(spec.AnonymousVolumes) != 3 || len(spec.HostConfig.Mounts) != 3 {
			t.Fatalf("privileged %v: %+v %v", privileged, spec.HostConfig.Mounts, spec.AnonymousVolumes)
		}
		for i, m := range spec.HostConfig.Mounts {
			if m.Type != "volume" || m.Source != spec.AnonymousVolumes[i] || !anonymousVolumeName(m.Source) || m.Target != vols[i] {
				t.Errorf("privileged %v: mount %+v", privileged, m)
			}
		}
		if _, ok := spec.Volumes["/data"]; !ok {
			t.Errorf("privileged %v: Volumes %v", privileged, spec.Volumes)
		}
	}

	paths := []string{"/bound", "/mounted", "/own", "/t", "/root/.m2", "/root/.m2/repository", "/root", "/micropod", "/srv"}
	spec := dockerConfig{HostConfig: dockerHost{Binds: []string{"/ws/d:/bound"}, Tmpfs: map[string]string{"/t": ""},
		Mounts: []dockerMount{{Type: "volume", Source: "named", Target: "/mounted"}}}, Volumes: map[string]struct{}{"/own": {}}}
	// What POST /containers/create does first (normalizeDockerMounts): the
	// request's own -v PATH becomes its anonymous volume.
	if err := spec.normalizeDockerMounts([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	ownAnonymous := slices.Clone(spec.AnonymousVolumes)
	plan := &cachePlan{Mounts: []cacheMount{{Kind: "maven", Target: "/root/.m2"}}}
	spec.withImageVolumes(paths, engineMountTargets(plan))
	var targets []string
	for _, m := range spec.HostConfig.Mounts {
		targets = append(targets, m.Target)
	}
	if !slices.Equal(targets, []string{"/mounted", "/own", "/srv"}) || len(spec.AnonymousVolumes) != len(ownAnonymous)+1 {
		t.Errorf("mounts at %v, anonymous volumes %v (the request's own %v)", targets, spec.AnonymousVolumes, ownAnonymous)
	}
}

// A create makes an anonymous volume for each image VOLUME no mount covers,
// labelled anonymous, its socket's own and (on the machine's socket) its
// request's family's; `rm` leaves it and `rm -v` (or an AutoRemove exit)
// removes it, as on dockerd.
func TestACreateMakesTheImagesVolumesAndOnlyRmVRemovesThem(t *testing.T) {
	f := anonymousVolumeFixture(t)
	imageID := healthConfigDigest([]byte("{}"))
	f.s.node.images = volumeTestImages{id: imageID,
		info: `{"imageSpec":{"config":{"Volumes":{"/data":{},"/srv":{},"/bound":{}}}}}`}
	spec := dockerConfig{Image: "postgres:17", Labels: map[string]string{"io.micropod.cache": "off"},
		HostConfig: dockerHost{Tmpfs: map[string]string{"/srv": ""}}}
	ctx := withRequestFamily(context.Background(), "job-7")
	c, err := f.s.create(ctx, spec, "db")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Config.AnonymousVolumes) != 2 {
		t.Fatalf("anonymous volumes %v (mounts %+v)", c.Config.AnonymousVolumes, c.Config.HostConfig.Mounts)
	}
	for _, name := range c.Config.AnonymousVolumes {
		v, err := inspectVolume(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := v.Labels[dockerAnonymousVolumeLabel]; !ok || v.Labels[familyLabel] != "job-7" || v.createdBy != "" {
			t.Errorf("volume %s: labels %v, created by %q", name, v.Labels, v.createdBy)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "f"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// `docker rm`: the volumes stay (dangling, for volume prune or the
	// engine's sweep).
	drop := func() {
		t.Helper()
		f.s.mu.Lock()
		delete(f.s.containers, c.ID)
		removal := f.s.volumeRemovalLocked()
		f.s.dropAnonymousVolumesLocked(c, removal)
		f.s.mu.Unlock()
		if err := removal.commit(false); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	for _, name := range c.Config.AnonymousVolumes {
		stillThere(t, "rm without -v", volumePath(name))
	}
	// `docker rm -v`: they go.
	c.dropVolumes = true
	drop()
	f.waitDeleted(t, 2)
	for _, name := range c.Config.AnonymousVolumes {
		if hasVolume(name) {
			t.Errorf("rm -v left %s", name)
		}
	}
}

// A container's new anonymous volume gets what its image has at the path
// with the image's owners and modes, the volume's own directory included,
// as dockerd copies it (dockerd 29.10.1: /data 1000:1001 0750, a.txt 0640,
// sub 0700, the link's owner); a path the image lacks leaves the volume as
// the engine made it.
func TestCopyUpKeepsTheImagesOwnersAndModes(t *testing.T) {
	needRoot(t)
	root, dst := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	data := filepath.Join(root, "data")
	must(os.MkdirAll(filepath.Join(data, "sub"), 0o755))
	must(os.WriteFile(filepath.Join(data, "a.txt"), []byte("hello\n"), 0o644))
	must(os.WriteFile(filepath.Join(data, "sub", "b.txt"), []byte("deep\n"), 0o644))
	must(os.Symlink("a.txt", filepath.Join(data, "link")))
	for _, p := range []string{data, filepath.Join(data, "a.txt"), filepath.Join(data, "sub"), filepath.Join(data, "sub", "b.txt")} {
		must(os.Chown(p, 1000, 1001))
	}
	must(unix.Lchown(filepath.Join(data, "link"), 1000, 1001))
	must(os.Chmod(data, 0o750))
	must(os.Chmod(filepath.Join(data, "a.txt"), 0o640))
	must(os.Chmod(filepath.Join(data, "sub"), 0o700))
	files, _, err := copyImagePath(root, "/data", dst)
	if err != nil || files != 3 {
		t.Fatalf("copy: %d files, %v", files, err)
	}
	for rel, want := range map[string][3]uint32{".": {1000, 1001, 0o750}, "a.txt": {1000, 1001, 0o640},
		"sub": {1000, 1001, 0o700}, "sub/b.txt": {1000, 1001, 0o644}} {
		var st unix.Stat_t
		must(unix.Lstat(filepath.Join(dst, rel), &st))
		if got := [3]uint32{st.Uid, st.Gid, st.Mode & 0o7777}; got != want {
			t.Errorf("%s: owner and mode %v, want %v", rel, got, want)
		}
	}
	var st unix.Stat_t
	must(unix.Lstat(filepath.Join(dst, "link"), &st))
	if l, _ := os.Readlink(filepath.Join(dst, "link")); l != "a.txt" || st.Uid != 1000 || st.Gid != 1001 {
		t.Errorf("link %q owned %d:%d", l, st.Uid, st.Gid)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "sub", "b.txt")); string(b) != "deep\n" {
		t.Errorf("b.txt %q", b)
	}
	empty := t.TempDir()
	must(os.Chmod(empty, 0o755))
	if files, _, err := copyImagePath(root, "/empty", empty); err != nil || files != 0 {
		t.Fatalf("a path the image lacks: %d files, %v", files, err)
	}
	if fi, err := os.Stat(empty); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the volume of a path the image lacks: %v %v", fi.Mode(), err)
	}
}

// sweepFixture makes, in a fresh volume store, an anonymous volume nothing
// references (dangling), one an exited container references (referenced,
// held by the container returned), a 64-hex volume without the anonymous
// label, and two named volumes (one carrying the anonymous label), each
// holding a file f; the engine reads policy as its cache policy ("" none).
func sweepFixture(t *testing.T, policy string) (s *dockerEngine, holder *dockerContainer, dangling, referenced string, kept []string, deleted chan string) {
	t.Helper()
	useVolumeStore(t)
	deleted = make(chan string, 8)
	deleteVolumeData = func(p string) error { deleted <- p; return os.RemoveAll(p) }
	t.Cleanup(func() { deleteVolumeData = removeAllParallel })
	anon := map[string]string{dockerAnonymousVolumeLabel: ""}
	dangling, referenced = engineID(), engineID()
	unlabelled := engineID()
	for name, labels := range map[string]map[string]string{dangling: anon, referenced: anon, unlabelled: nil, "cf-ws-run1": anon, "pgdata": nil} {
		if err := ensureVolumeBy(name, labels, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "f"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	holder = &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("c", 64), Phase: "exited",
		Config: dockerConfig{HostConfig: dockerHost{Mounts: []dockerMount{{Type: "volume", Source: referenced, Target: "/x"}}}}}}
	s = engineForPolicy(t, policy)
	s.containers[holder.ID] = holder
	return s, holder, dangling, referenced, []string{unlabelled, "cf-ws-run1", "pgdata"}, deleted
}

// By default the engine removes no volume of its own accord, as dockerd
// removes none: an anonymous volume nothing has referenced for days, one a
// container references, and named volumes all stay, and the report says
// the removal is off. A value of pruneAnonymousVolumesAfterSeconds the
// engine cannot read is off too.
func TestDanglingAnonymousVolumesStayByDefault(t *testing.T) {
	for _, policy := range []string{"", `{"mode":"auto"}`, `{"pruneAnonymousVolumesAfterSeconds":0}`,
		`{"pruneAnonymousVolumesAfterSeconds":"1h"}`, `{"pruneAnonymousVolumesAfterSeconds":60}`} {
		s, holder, dangling, referenced, kept, _ := sweepFixture(t, policy)
		t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
		for _, at := range []time.Duration{0, 2 * time.Hour, 48 * time.Hour} {
			if at == 2*time.Hour {
				// The container that held referenced is removed without -v.
				s.mu.Lock()
				delete(s.containers, holder.ID)
				s.mu.Unlock()
			}
			if got := s.sweepAnonymousVolumes(t0.Add(at)); len(got) != 0 {
				t.Fatalf("policy %s: the sweep removed %v at %s", policy, got, at)
			}
		}
		stillThere(t, "policy "+policy, volumePath(dangling), volumePath(referenced))
		for _, name := range kept {
			stillThere(t, "policy "+policy, volumePath(name))
		}
		if r := s.anonymousVolumeReport(t0.Add(48 * time.Hour)); r != (anonymousVolumeReport{}) {
			t.Errorf("policy %s: report %+v, want the removal off and nothing counted", policy, r)
		}
	}
}

// pruneAnonymousVolumesAfterSeconds is read as the host writes it; any
// other value is off, never the whole policy failing closed.
func TestPruneAnonymousVolumesPolicyParsing(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		`{}`: 0, `{"pruneAnonymousVolumesAfterSeconds":null}`: 0, `{"pruneAnonymousVolumesAfterSeconds":0}`: 0,
		`{"pruneAnonymousVolumesAfterSeconds":3600}`: time.Hour, `{"pruneAnonymousVolumesAfterSeconds":300}`: 5 * time.Minute,
		`{"pruneAnonymousVolumesAfterSeconds":31536000}`: 365 * 24 * time.Hour,
		`{"pruneAnonymousVolumesAfterSeconds":299}`:      0, `{"pruneAnonymousVolumesAfterSeconds":31536001}`: 0,
		`{"pruneAnonymousVolumesAfterSeconds":-3600}`: 0, `{"pruneAnonymousVolumesAfterSeconds":3600.5}`: 0,
		`{"pruneAnonymousVolumesAfterSeconds":"3600"}`: 0, `{"pruneAnonymousVolumesAfterSeconds":true}`: 0,
	} {
		pol, err := parseCachePolicy([]byte(raw))
		if err != nil || pol.anonymousVolumeGrace() != want || pol.untrustedByDefault() {
			t.Errorf("%s: grace %s (want %s), untrusted by default %v, %v", raw, pol.anonymousVolumeGrace(), want, pol.untrustedByDefault(), err)
		}
	}
	// Off leaves the policy's JSON, and so its digest, as it was.
	if b, _ := json.Marshal(defaultCachePolicy()); strings.Contains(string(b), "pruneAnonymous") {
		t.Errorf("the default policy names the setting: %s", b)
	}
}

// With pruneAnonymousVolumesAfterSeconds on, an anonymous volume no
// container references goes once it has been so for that long, found by
// the engine's sweep; one a container (running or not) references, a
// volume without the anonymous label and named volumes stay; a volume
// referenced again starts over, and so does every volume when the setting
// is turned off and on again.
func TestDanglingAnonymousVolumesGoAfterTheirGraceWhenOn(t *testing.T) {
	on := `{"pruneAnonymousVolumesAfterSeconds":3600}`
	s, holder, dangling, referenced, kept, deleted := sweepFixture(t, on)
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	sweep := func(at time.Duration) []string { return s.sweepAnonymousVolumes(t0.Add(at)) }
	if got := sweep(0); len(got) != 0 {
		t.Fatalf("the first sweep removed %v", got)
	}
	if r := s.anonymousVolumeReport(t0); r.Dangling != 1 || r.RemoveAfterSeconds != 3600 {
		t.Errorf("report %+v", r)
	}
	if got := sweep(30 * time.Minute); len(got) != 0 {
		t.Fatalf("a sweep within the grace removed %v", got)
	}
	// The container that held referenced is removed without its volumes.
	s.mu.Lock()
	delete(s.containers, holder.ID)
	s.mu.Unlock()
	if got := sweep(40 * time.Minute); len(got) != 0 {
		t.Fatalf("removed %v", got)
	}
	if got := sweep(61 * time.Minute); !slices.Equal(got, []string{dangling}) {
		t.Fatalf("after the grace the sweep removed %v, want %s alone", got, dangling)
	}
	<-deleted
	// referenced is used again before its grace ends: it starts over.
	s.mu.Lock()
	s.containers[holder.ID] = holder
	s.mu.Unlock()
	sweep(90 * time.Minute)
	s.mu.Lock()
	delete(s.containers, holder.ID)
	s.mu.Unlock()
	if got := sweep(101 * time.Minute); len(got) != 0 {
		t.Fatalf("a volume referenced again went at %v", got)
	}
	// Off for a while: nothing goes, and what the sweep noted is forgotten,
	// so on again starts every clock over.
	off := filepath.Join(t.TempDir(), "off.json")
	if err := os.WriteFile(off, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	onPath := s.cachePolicy.path
	s.cachePolicy = policyLoader{path: off}
	if got := sweep(170 * time.Minute); len(got) != 0 {
		t.Fatalf("with the setting off the sweep removed %v", got)
	}
	s.cachePolicy = policyLoader{path: onPath}
	if got := sweep(175 * time.Minute); len(got) != 0 {
		t.Fatalf("turned on again, the sweep removed %v at once", got)
	}
	if got := sweep(230 * time.Minute); len(got) != 0 {
		t.Fatalf("removed %v within the grace after the setting came back", got)
	}
	if got := sweep(236 * time.Minute); !slices.Equal(got, []string{referenced}) {
		t.Fatalf("removed %v, want %s", got, referenced)
	}
	<-deleted
	for _, name := range kept {
		stillThere(t, "the sweep", volumePath(name))
	}
	if r := s.anonymousVolumeReport(t0.Add(236 * time.Minute)); r.Removed != 2 || r.Dangling != 0 || r.RemoveAfterSeconds != 3600 {
		t.Errorf("report %+v", r)
	}
	// system df counts the anonymous volumes as any.
	if err := ensureVolumeBy(dangling, map[string]string{dockerAnonymousVolumeLabel: ""}, ""); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range s.volumeDiskUsage("") {
		found = found || row.Name == dangling
	}
	if !found {
		t.Error("system df does not list an anonymous volume")
	}
}

// An AutoRemove container an engine start removes (it had run, and its
// exit's removal never happened) takes its own anonymous volumes, as its
// exit would have and as dockerd's restore removes it with RemoveVolume;
// one another container mounts, and a named volume, stay.
func TestARecoveredAutoRemoveContainerTakesItsAnonymousVolumes(t *testing.T) {
	useVolumeStore(t)
	deleted := make(chan string, 8)
	deleteVolumeData = func(p string) error { deleted <- p; return os.RemoveAll(p) }
	t.Cleanup(func() { deleteVolumeData = removeAllParallel })
	anon := map[string]string{dockerAnonymousVolumeLabel: ""}
	own, shared := engineID(), engineID()
	for name, labels := range map[string]map[string]string{own: anon, shared: anon, "named": nil} {
		if err := ensureVolumeBy(name, labels, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "f"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gone := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Phase: "exited", Config: dockerConfig{
		AnonymousVolumes: []string{own, shared},
		HostConfig: dockerHost{AutoRemove: true, Mounts: []dockerMount{{Type: "volume", Source: own, Target: "/data"},
			{Type: "volume", Source: shared, Target: "/srv"}, {Type: "volume", Source: "named", Target: "/n"}}}}}}
	other := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Phase: "running",
		Config: dockerConfig{HostConfig: dockerHost{Mounts: []dockerMount{{Type: "volume", Source: shared, Target: "/srv"}}}}}}
	s := &dockerEngine{containers: map[string]*dockerContainer{other.ID: other}, autoRemovedAtRecovery: []*dockerContainer{gone}}
	s.dropRecoveredAutoRemoveVolumes()
	select {
	case <-deleted:
	case <-time.After(10 * time.Second):
		t.Fatal("the recovered AutoRemove container's anonymous volume was not deleted")
	}
	if hasVolume(own) {
		t.Errorf("%s outlived its AutoRemove container", own)
	}
	stillThere(t, "a recovered AutoRemove container", volumePath(shared), volumePath("named"))
	if s.autoRemovedAtRecovery != nil {
		t.Errorf("still to drop: %d", len(s.autoRemovedAtRecovery))
	}
}

// A container's anonymous volumes are filled from its image once, as
// dockerd fills them once at the create: a volume the container's own
// process emptied is not filled again at its next start.
func TestCopyUpFillsAContainersVolumesOnce(t *testing.T) {
	useVolumeStore(t)
	vol := engineID()
	if err := ensureVolumeBy(vol, map[string]string{dockerAnonymousVolumeLabel: ""}, ""); err != nil {
		t.Fatal(err)
	}
	// What its first start finds: the volume holds what the image had.
	if err := os.WriteFile(filepath.Join(volumePath(vol), "seed"), []byte("from the image"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An image nothing can mount: a copy-up that tried would fail.
	c := &dockerContainer{dockerRecord: dockerRecord{ID: engineID(), Phase: "created", ImageID: "sha256:" + strings.Repeat("0", 64),
		Config: dockerConfig{AnonymousVolumes: []string{vol}, HostConfig: dockerHost{Mounts: []dockerMount{{Type: "volume", Source: vol, Target: "/data"}}}}}}
	s := &dockerEngine{containers: map[string]*dockerContainer{c.ID: c}}
	t.Cleanup(func() { copyUpLocks.Delete(c.ID) })
	if err := s.copyUpVolumes(c); err != nil || !c.VolumesFilled {
		t.Fatalf("first start: filled %v, %v", c.VolumesFilled, err)
	}
	// The container's process empties its volume; it is then restarted.
	if err := os.Remove(filepath.Join(volumePath(vol), "seed")); err != nil {
		t.Fatal(err)
	}
	if err := s.copyUpVolumes(c); err != nil {
		t.Fatalf("a later start tried to fill the volume again: %v", err)
	}
	if entries, err := os.ReadDir(volumePath(vol)); err != nil || len(entries) != 0 {
		t.Errorf("the emptied volume after a restart: %v %v", entries, err)
	}
	// The mark is in the record a start saves.
	b, err := json.Marshal(c.dockerRecord)
	if err != nil {
		t.Fatal(err)
	}
	var back dockerRecord
	if err := json.Unmarshal(b, &back); err != nil || !back.VolumesFilled {
		t.Errorf("the record keeps VolumesFilled %v: %v", back.VolumesFilled, err)
	}
}

// A job's anonymous volumes go with its family: those a delegated socket's
// children made when their owner is removed (as every volume the socket
// created), and those made on the machine's socket for a family's request
// with POST /micropod/families/prune.
func TestAJobsAnonymousVolumesGoWithItsFamily(t *testing.T) {
	s, owner, child, _, _ := familyFixture(t)
	anon := map[string]string{dockerAnonymousVolumeLabel: ""}
	childVolume := engineID()
	if err := ensureVolumeBy(childVolume, anon, owner.ID); err != nil {
		t.Fatal(err)
	}
	child.Config.AnonymousVolumes = []string{childVolume}
	child.Config.HostConfig.Mounts = []dockerMount{{Type: "volume", Source: childVolume, Target: "/var/lib/postgresql/data"}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.remove(ctx, owner, true); err != nil {
		t.Fatal(err)
	}
	if hasVolume(childVolume) {
		t.Error("a delegated socket's child's anonymous volume outlived the owner")
	}

	labelled := engineID()
	if err := ensureVolumeBy(labelled, map[string]string{dockerAnonymousVolumeLabel: "", familyLabel: "job-9"}, ""); err != nil {
		t.Fatal(err)
	}
	report := s.pruneFamily(ctx, "job-9", false)
	if hasVolume(labelled) || !slices.Contains(report.Volumes, labelled) {
		t.Errorf("a family's anonymous volume after its prune: %+v", report)
	}
}
