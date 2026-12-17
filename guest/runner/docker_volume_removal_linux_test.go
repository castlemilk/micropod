package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// volumeSteps logs, in order, each sync of the volume store's two
// directories, with the names each holds then, and each deletion of a
// removed volume's data.
type volumeSteps struct {
	mu    sync.Mutex
	steps []string
	// deleted receives each deletion once it is done, while it has room.
	deleted chan string
}

func (v *volumeSteps) add(step string) {
	v.mu.Lock()
	v.steps = append(v.steps, step)
	v.mu.Unlock()
}

func (v *volumeSteps) get() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.steps)
}

func observeVolumeRemoval(t *testing.T) *volumeSteps {
	t.Helper()
	v := &volumeSteps{deleted: make(chan string, 16)}
	oldSync, oldDelete := syncRecordDir, deleteVolumeData
	t.Cleanup(func() { syncRecordDir, deleteVolumeData = oldSync, oldDelete })
	syncRecordDir = func(dir string) error {
		if filepath.Dir(dir) != volumeStore {
			return oldSync(dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		v.add("sync " + filepath.Base(dir) + " [" + strings.Join(names, " ") + "]")
		return nil
	}
	deleteVolumeData = func(p string) error {
		v.add("delete")
		err := os.RemoveAll(p)
		select {
		case v.deleted <- p:
		default: // nobody counts these
		}
		return err
	}
	return v
}

// useStateRoot points the containers' records at a fresh directory.
func useStateRoot(t *testing.T) {
	t.Helper()
	old := dockerStateRoot
	dockerStateRoot = t.TempDir()
	t.Cleanup(func() { dockerStateRoot = old })
	for _, d := range []string{"containers", "retired"} {
		if err := os.MkdirAll(filepath.Join(dockerStateRoot, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// autoRemoveContainer is an exited AutoRemove container of s whose own
// anonymous volume is name, its record in a fresh state directory.
func autoRemoveContainer(t *testing.T, s *dockerEngine, name string) *dockerContainer {
	t.Helper()
	useStateRoot(t)
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Name: "rm", Phase: "exited",
		Config: dockerConfig{AnonymousVolumes: []string{name}, HostConfig: dockerHost{AutoRemove: true,
			Mounts: []dockerMount{{Type: "volume", Source: name, Target: "/data"}}}}},
		changed: make(chan struct{})}
	if err := os.Mkdir(c.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.containers[c.ID] = c
	s.mu.Unlock()
	return c
}

// answeredOnceDurable checks that an answer that a container is removed,
// sent on answered with the steps seen then, waits for finalize, the
// removal's own (as the exit that removed the container runs it after its
// lock), and comes after the volume store's syncs.
func answeredOnceDurable(t *testing.T, answered <-chan []string, finalize func() error) {
	t.Helper()
	select {
	case got := <-answered:
		t.Fatalf("answered before the removal was on the disk: %q", got)
	case <-time.After(200 * time.Millisecond):
	}
	if err := finalize(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-answered:
		if len(got) < 2 || got[0] != "sync volume-meta []" || got[1] != "sync volumes []" {
			t.Fatalf("answered after %q, want the volume store synced first", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer once the removal was on the disk")
	}
}

// Every removal of a volume is on the disk before it is answered: both
// directories of the volume store are synced once the volume's name is gone
// from them, before the removal answers (or reports it gone) and before its
// data is deleted. A guest crash after the answer then never brings the
// volume back with its data, as it did after `rm -v`, compose down -v, a
// testcontainers reaper's removal or a family's reaping or prune.
func TestEveryVolumeRemovalIsDurableBeforeItsAnswer(t *testing.T) {
	owner := strings.Repeat("a", 64)
	const session = "0123456789abcdef0123"
	anonymous := map[string]string{dockerAnonymousVolumeLabel: ""}
	ctx := context.Background()
	for _, tc := range []struct {
		site, policy, name string
		labels             map[string]string
		createdBy          string
		// background: the data is deleted after the answer.
		background bool
		remove     func(t *testing.T, s *dockerEngine, name string, steps *volumeSteps)
	}{
		{site: "volume rm", name: "data", background: true, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			rec := httptest.NewRecorder()
			if err := s.volumes(rec, httptest.NewRequest("DELETE", "/volumes/"+name, nil), "/"+name); err != nil || rec.Code != http.StatusNoContent {
				t.Fatalf("%v %d", err, rec.Code)
			}
		}},
		{site: "volume prune", name: "data", remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			rec := httptest.NewRecorder()
			if err := s.volumes(rec, httptest.NewRequest("POST", `/volumes/prune?filters={"all":["true"]}`, nil), "/prune"); err != nil || !strings.Contains(rec.Body.String(), name) {
				t.Fatalf("%v %s", err, rec.Body)
			}
		}},
		{site: "rm -v", name: engineID(), labels: anonymous, background: true, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			useStateRoot(t)
			c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Name: "db", Phase: "exited",
				Config: dockerConfig{AnonymousVolumes: []string{name}, HostConfig: dockerHost{Mounts: []dockerMount{{Type: "volume", Source: name, Target: "/data"}}}}},
				dropVolumes: true, changed: make(chan struct{})}
			if err := os.Mkdir(c.dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			s.containers[c.ID] = c
			if err := s.remove(ctx, c, false); err != nil {
				t.Fatal(err)
			}
		}},
		{site: "wait for removal (docker run --rm)", name: engineID(), labels: anonymous, background: true, remove: func(t *testing.T, s *dockerEngine, name string, steps *volumeSteps) {
			c := autoRemoveContainer(t, s, name)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/containers/"+c.ID+"/wait?condition=removed", nil)
			answered := make(chan []string, 1)
			go func() {
				_ = s.wait(rec, req, c)
				answered <- steps.get()
			}()
			s.mu.Lock()
			finalize, err := s.retireContainerLocked(c) // as its exit removes it
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			answeredOnceDurable(t, answered, finalize)
		}},
		{site: "rm of a container its exit removed", name: engineID(), labels: anonymous, background: true, remove: func(t *testing.T, s *dockerEngine, name string, steps *volumeSteps) {
			c := autoRemoveContainer(t, s, name)
			s.mu.Lock()
			finalize, err := s.retireContainerLocked(c)
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			answered := make(chan []string, 1)
			go func() {
				if err := s.remove(ctx, c, false); err != nil {
					t.Error(err)
				}
				answered <- steps.get()
			}()
			answeredOnceDurable(t, answered, finalize)
		}},
		{site: "testcontainers reaper", name: "tc-data", labels: map[string]string{tcSession: session, tcReap: "true"}, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			rec := httptest.NewRecorder()
			(&cleanupAPI{engine: s, session: session, owner: strings.Repeat("1", 64)}).ServeHTTP(rec, httptest.NewRequest("DELETE", "/volumes/"+name, nil))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		}},
		{site: "family reap", name: "app_pgdata", createdBy: owner, background: true, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			if err := s.reapFamily(ctx, owner); err != nil {
				t.Fatal(err)
			}
		}},
		{site: "family prune", name: "job_data", labels: map[string]string{familyLabel: "job-1"}, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			if r := s.pruneFamily(ctx, "job-1", false); !slices.Equal(r.Volumes, []string{name}) || len(r.Errors) != 0 {
				t.Fatalf("report %+v", r)
			}
		}},
		{site: "anonymous sweep", policy: `{"pruneAnonymousVolumesAfterSeconds":300}`, name: engineID(), labels: anonymous, remove: func(t *testing.T, s *dockerEngine, name string, _ *volumeSteps) {
			t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			s.sweepAnonymousVolumes(t0)
			if got := s.sweepAnonymousVolumes(t0.Add(10 * time.Minute)); !slices.Equal(got, []string{name}) {
				t.Fatalf("swept %v", got)
			}
		}},
	} {
		t.Run(tc.site, func(t *testing.T) {
			useVolumeStore(t)
			if err := ensureVolumeBy(tc.name, tc.labels, tc.createdBy); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(volumePath(tc.name), "f"), []byte("data"), 0o644); err != nil {
				t.Fatal(err)
			}
			s := engineForPolicy(t, tc.policy)
			steps := observeVolumeRemoval(t)
			tc.remove(t, s, tc.name, steps)
			want := []string{"sync volume-meta []", "sync volumes []", "delete"}
			got := steps.get()
			if !tc.background && !slices.Equal(got, want) || tc.background && (len(got) < 2 || !slices.Equal(got[:2], want[:2])) {
				t.Fatalf("when answered: %q, want the volume store synced without the volume (then its data deleted): %q", got, want)
			}
			if tc.background {
				select {
				case <-steps.deleted:
				case <-time.After(10 * time.Second):
					t.Fatal("the removed volume's data was not deleted")
				}
				if got := steps.get(); !slices.Equal(got, want) {
					t.Fatalf("steps %q, want %q", got, want)
				}
			}
			if hasVolume(tc.name) {
				t.Fatal("the volume is still there")
			}
		})
	}
}

// Whether a container uses a volume has one answer: a legacy alias volume
// (micropod-ci-scoped-<scope>-<kind>) that a container's attached cache plan
// binds is in use for volume rm and prune, counted by system df (it showed
// RefCount 0 for a volume volume rm refused as in use), not dangling in the
// volume list, and matched by the container list's volume filter, as a
// volume a container mounts is; a container counts once however many times
// it mounts a volume.
func TestOneAnswerToWhetherAVolumeIsInUse(t *testing.T) {
	useVolumeStore(t)
	s := engineForPolicy(t, "")
	projGomod, projNpm, otherGomod := "micropod-ci-scoped-proj-gomod", "micropod-ci-scoped-proj-npm", "micropod-ci-scoped-other-gomod"
	for _, name := range []string{projGomod, projNpm, otherGomod, "mounted", "idle"} {
		if err := ensureVolume(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The /micropod/cache bind exposes every kind of its scope.
	cached := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "cached", Phase: "exited",
		Cache:  &cachePlan{Scope: "proj", Mounts: []cacheMount{{Target: cacheMountRoot}}},
		Config: dockerConfig{HostConfig: dockerHost{Binds: []string{"mounted:/a", "mounted:/b"}}}}}
	// A tool's own bind is its kind alone; a shim binds no store.
	tool := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Name: "tool", Phase: "running",
		Cache: &cachePlan{Scope: "other", Mounts: []cacheMount{{Kind: "npm", Target: "/root/.npm"}, {Kind: "gomod", Target: "/go/pkg/mod", Shim: true}}}}}
	s.containers[cached.ID], s.containers[tool.ID] = cached, tool

	s.mu.Lock()
	refs := s.volumeRefsLocked("")
	s.mu.Unlock()
	for name, want := range map[string]int{projGomod: 1, projNpm: 1, "micropod-ci-scoped-other-npm": 1, otherGomod: 0, "mounted": 1, "idle": 0} {
		if refs[name] != want {
			t.Errorf("%s: %d references, want %d", name, refs[name], want)
		}
	}

	rec := httptest.NewRecorder()
	err := s.volumes(rec, httptest.NewRequest("DELETE", "/volumes/"+projGomod, nil), "/"+projGomod)
	var api apiError
	if !errors.As(err, &api) || api.code != http.StatusConflict {
		t.Fatalf("volume rm of an alias a cache plan binds: %v, want 409", err)
	}
	df := map[string]int64{}
	for _, row := range s.volumeDiskUsage("") {
		df[row.Name] = row.UsageData.RefCount
	}
	if df[projGomod] != 1 || df[projNpm] != 1 || df["mounted"] != 1 || df["idle"] != 0 || df[otherGomod] != 0 {
		t.Errorf("system df reference counts %v", df)
	}
	rec = httptest.NewRecorder()
	if err := s.volumes(rec, httptest.NewRequest("GET", `/volumes?filters={"dangling":["true"]}`, nil), ""); err != nil {
		t.Fatal(err)
	}
	var list struct{ Volumes []volumeInfo }
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	var dangling []string
	for _, v := range list.Volumes {
		dangling = append(dangling, v.Name)
	}
	slices.Sort(dangling)
	if !slices.Equal(dangling, []string{"idle", otherGomod}) {
		t.Errorf("dangling volumes %v", dangling)
	}
	for _, tc := range []struct {
		volume       string
		cached, tool bool
	}{{projNpm, true, false}, {"micropod-ci-scoped-other-npm", false, true}, {otherGomod, false, false}, {"mounted", true, false}, {"/b", true, false}} {
		f := dockerListFilters{volume: []string{tc.volume}}
		if f.matches(cached) != tc.cached || f.matches(tool) != tc.tool {
			t.Errorf("volume=%s: matches cached %v, tool %v; want %v, %v", tc.volume, f.matches(cached), f.matches(tool), tc.cached, tc.tool)
		}
	}
	rec = httptest.NewRecorder()
	if err := s.volumes(rec, httptest.NewRequest("POST", `/volumes/prune?filters={"all":["true"]}`, nil), "/prune"); err != nil {
		t.Fatal(err)
	}
	var pruned struct{ VolumesDeleted []string }
	if err := json.Unmarshal(rec.Body.Bytes(), &pruned); err != nil {
		t.Fatal(err)
	}
	slices.Sort(pruned.VolumesDeleted)
	if !slices.Equal(pruned.VolumesDeleted, []string{"idle", otherGomod}) {
		t.Errorf("prune removed %v", pruned.VolumesDeleted)
	}
}

// createFromBody creates a container as POST /containers/create does with
// body (docker_http_linux.go), on the machine's socket.
func (f anonymousVolumes) createFromBody(t *testing.T, name, body string) (*dockerContainer, error) {
	t.Helper()
	spec, err := parseDockerConfig([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return f.s.create(context.Background(), spec, name)
}

// rm marks c to go with its volumes (-v) or not, and removes it.
func (f anonymousVolumes) rm(t *testing.T, c *dockerContainer, volumes bool) {
	t.Helper()
	f.s.mu.Lock()
	c.dropVolumes = volumes
	f.s.mu.Unlock()
	if err := f.s.remove(context.Background(), c, false); err != nil {
		t.Fatal(err)
	}
}

// A container that mounts another's anonymous volume through --volumes-from
// takes it with it on `rm -v`, as dockerd does (the copied mount names no
// volume, so removeMountPoints removes it), once nothing else uses it: `docker
// create -v /data --name d`, `docker run --volumes-from d --name w`, `docker
// rm d`, `docker rm -v w` leaves no volume. Through a chain of
// --volumes-from too; a named volume it gets so stays, and the record of
// what it inherited is the engine's, not in inspect.
func TestRmVTakesTheAnonymousVolumesVolumesFromGave(t *testing.T) {
	f := anonymousVolumeFixture(t)
	useStateRoot(t)
	f.s.node.images = volumeTestImages{id: healthConfigDigest([]byte("{}")), info: `{}`}
	const cacheOff = `"Labels":{"io.micropod.cache":"off"}`
	d, err := f.createFromBody(t, "d", `{"Image":"busybox",`+cacheOff+`,"Volumes":{"/data":{}},"HostConfig":{"Binds":["shared-named:/n"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Config.AnonymousVolumes) != 1 {
		t.Fatalf("d's anonymous volumes %v", d.Config.AnonymousVolumes)
	}
	data := d.Config.AnonymousVolumes[0]
	if err := os.WriteFile(filepath.Join(volumePath(data), "f"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	from := func(name, source string) *dockerContainer {
		t.Helper()
		c, err := f.createFromBody(t, name, `{"Image":"busybox",`+cacheOff+`,"HostConfig":{"VolumesFrom":["`+source+`"]}}`)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.Config.InheritedVolumes, []string{data}) || len(c.Config.AnonymousVolumes) != 0 {
			t.Fatalf("%s inherited %v (own %v), want %s alone", name, c.Config.InheritedVolumes, c.Config.AnonymousVolumes, data)
		}
		return c
	}
	w1, w2 := from("w1", "d"), from("w2", "d")
	chained := from("chained", "w1")

	b, err := json.Marshal(w1.inspect())
	if err != nil || strings.Contains(string(b), "InheritedVolumes") {
		t.Errorf("inspect shows the engine's record: %s (%v)", b, err)
	}
	b, err = json.Marshal(w1.dockerRecord)
	var back dockerRecord
	if err == nil {
		err = json.Unmarshal(b, &back)
	}
	if err != nil || !slices.Equal(back.Config.InheritedVolumes, []string{data}) {
		t.Errorf("the saved record lost what w1 inherited: %v (%v)", back.Config.InheritedVolumes, err)
	}

	// While another container uses it, it stays.
	f.rm(t, w1, true)
	f.rm(t, chained, true)
	f.rm(t, d, false)
	stillThere(t, "rm -v while w2 uses it, and rm of d", volumePath(data))
	f.rm(t, w2, true)
	f.waitDeleted(t, 1)
	if hasVolume(data) {
		t.Errorf("rm -v w2 left %s, which it had from d", data)
	}
	if !hasVolume("shared-named") {
		t.Error("rm -v took a named volume --volumes-from gave")
	}
}

// A record an older engine wrote names no inherited volumes: it loads, and
// its `rm -v` takes its own anonymous volumes alone, as before.
func TestAnOlderRecordInheritedNoVolumes(t *testing.T) {
	f := anonymousVolumeFixture(t)
	own, mounted := engineID(), engineID()
	for _, name := range []string{own, mounted} {
		if err := ensureVolumeBy(name, map[string]string{dockerAnonymousVolumeLabel: ""}, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "f"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var r dockerRecord
	old := `{"ID":"` + strings.Repeat("e", 64) + `","Phase":"exited","Config":{"Image":"busybox","MicropodAnonymousVolumes":["` + own + `"],` +
		`"HostConfig":{"Mounts":[{"Type":"volume","Source":"` + own + `","Target":"/a"},{"Type":"volume","Source":"` + mounted + `","Target":"/b"}]}}}`
	if err := json.Unmarshal([]byte(old), &r); err != nil || r.Config.InheritedVolumes != nil {
		t.Fatalf("an older record: %+v (%v)", r.Config, err)
	}
	c := &dockerContainer{dockerRecord: r, dropVolumes: true, changed: make(chan struct{})}
	f.s.mu.Lock()
	removal := f.s.volumeRemovalLocked()
	f.s.dropAnonymousVolumesLocked(c, removal)
	f.s.mu.Unlock()
	if err := removal.commit(false); err != nil {
		t.Fatal(err)
	}
	f.waitDeleted(t, 1)
	if hasVolume(own) {
		t.Error("its own anonymous volume is left")
	}
	stillThere(t, "rm -v of an older record", volumePath(mounted))
}

// racingImages runs before once, at the first image status a create asks
// for: after the create read its --volumes-from containers, before it takes
// the engine's lock.
type racingImages struct {
	volumeTestImages
	once   *sync.Once
	before func()
}

func (f racingImages) ImageStatus(ctx context.Context, r *cri.ImageStatusRequest, opts ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	f.once.Do(f.before)
	return f.volumeTestImages.ImageStatus(ctx, r, opts...)
}

// A create whose --volumes-from container is removed with its volumes (`rm
// -v`) after the create read it is refused, naming that container, rather
// than mounting the removed anonymous volume made again: empty, without the
// anonymous label, so that nothing would ever remove it.
func TestVolumesFromRefusesAnAnonymousVolumeRemovedMeanwhile(t *testing.T) {
	f := anonymousVolumeFixture(t)
	useStateRoot(t)
	images := volumeTestImages{id: healthConfigDigest([]byte("{}")), info: `{}`}
	f.s.node.images = images
	const cacheOff = `"Labels":{"io.micropod.cache":"off"}`
	d, err := f.createFromBody(t, "d", `{"Image":"busybox",`+cacheOff+`,"Volumes":{"/data":{}}}`)
	if err != nil {
		t.Fatal(err)
	}
	data := d.Config.AnonymousVolumes[0]
	f.s.node.images = racingImages{volumeTestImages: images, once: &sync.Once{}, before: func() { f.rm(t, d, true) }}
	_, err = f.createFromBody(t, "w", `{"Image":"busybox",`+cacheOff+`,"HostConfig":{"VolumesFrom":["d"]}}`)
	var api apiError
	if !errors.As(err, &api) || api.code != http.StatusNotFound || !strings.Contains(api.message, "--volumes-from d") || !strings.Contains(api.message, data) {
		t.Fatalf("a create whose --volumes-from volume went meanwhile: %v, want 404 naming d and %s", err, data)
	}
	f.waitDeleted(t, 1)
	if hasVolume(data) {
		t.Errorf("the create made %s again", data)
	}
	if _, err := f.s.lookup("w"); err == nil {
		t.Error("the refused create left a container")
	}
}

// A volume prune filters without the engine's lock, then takes it a chunk of
// volumes at a time, counting references and inspecting each volume again
// in every hold: a volume a container comes to mount after the filtering
// stays, in the first chunk as in a later one, and one removed meanwhile is
// not reported. Its removals still reach the disk with one sync, before it
// answers.
func TestVolumePruneTakesTheLockAChunkAtATime(t *testing.T) {
	useVolumeStore(t)
	s := engineForPolicy(t, "")
	var names []string
	for i := range volumePruneChunk + 6 {
		name := fmt.Sprintf("v%03d", i)
		if err := ensureVolume(name, nil); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	early, late, gone := names[10], names[volumePruneChunk+1], names[volumePruneChunk+2]
	holds := 0
	old := beforeVolumePruneHold
	t.Cleanup(func() { beforeVolumePruneHold = old })
	beforeVolumePruneHold = func() {
		holds++
		if holds > 1 {
			return
		}
		if !s.mu.TryLock() {
			t.Error("the prune filtered under the engine's lock")
			return
		}
		user := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("c", 64), Name: "user", Phase: "running",
			Config: dockerConfig{HostConfig: dockerHost{Binds: []string{early + ":/a", late + ":/b"}}}}}
		s.containers[user.ID] = user
		s.mu.Unlock()
		if err := errors.Join(os.Remove(volumeMeta(gone)), os.Remove(volumePath(gone))); err != nil {
			t.Error(err)
		}
	}
	steps := observeVolumeRemoval(t)
	rec := httptest.NewRecorder()
	if err := s.volumes(rec, httptest.NewRequest("POST", `/volumes/prune?filters={"all":["true"]}`, nil), "/prune"); err != nil {
		t.Fatal(err)
	}
	var pruned struct{ VolumesDeleted []string }
	if err := json.Unmarshal(rec.Body.Bytes(), &pruned); err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == early || n == late || n == gone })
	if !slices.Equal(pruned.VolumesDeleted, want) {
		t.Errorf("pruned %d volumes %v, want all but %s, %s (used since the filtering) and %s (gone)", len(pruned.VolumesDeleted), pruned.VolumesDeleted, early, late, gone)
	}
	if holds != 2 || !hasVolume(early) || !hasVolume(late) {
		t.Errorf("%d holds of the lock, want 2; %s kept %v, %s kept %v", holds, early, hasVolume(early), late, hasVolume(late))
	}
	syncs := 0
	for _, step := range steps.get() {
		if strings.HasPrefix(step, "sync ") {
			syncs++
		}
	}
	if syncs != 2 {
		t.Errorf("%d directory syncs, want one syncVolumeNames (2) for the whole prune: %q", syncs, steps.get())
	}
}
