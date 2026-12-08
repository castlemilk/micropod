package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A pinned unit in use says who holds it in fields a program reads
// (pinned-holders): the counts explain's liveTrim.gate gives, from the same
// read, and the holding containers the engine knows.

// holdGoBuild holds scope's Go build cache as a container does (its lock,
// LOCK_SH, and its record for live trim), for container c, how mode says;
// the hold ends with the test.
func holdGoBuild(t *testing.T, scope string, c *dockerContainer, mode trimHolderMode) {
	t.Helper()
	lock, err := unitLock(scope, "gobuild", false)
	if err != nil {
		t.Fatal(err)
	}
	h := trimHolder{mode: mode, who: shortID(c.ID)}
	if mode == trimHolderView {
		h.upper = t.TempDir()
	}
	noteTrimHolder(scope, "gobuild", lock, h)
	t.Cleanup(func() {
		forgetTrimHolder(scope, "gobuild", lock)
		lock.Close()
	})
}

func holderContainer(eng *dockerEngine, n int, name, family string, created time.Time) *dockerContainer {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: fmt.Sprintf("c0ffee%06x%052d", n, 0), Name: name, Phase: "running",
		Created: created, Config: dockerConfig{Image: "golang:1"}}}
	if family != "" {
		c.Config.Labels = map[string]string{familyLabel: family}
	}
	eng.containers[c.ID] = c
	return c
}

func pinnedOf(t *testing.T, p *cachePressure, scope, unit string) cachePinned {
	t.Helper()
	if p == nil {
		t.Fatal("no pressure")
	}
	for _, pin := range p.Pinned {
		if pin.Scope == scope && pin.Unit == unit && pin.Holders != nil {
			return pin
		}
	}
	t.Fatalf("%s/%s is not pinned with holders: %+v", scope, unit, p.Pinned)
	return cachePinned{}
}

// Two writers bound to the store, a view, a read-only bind and a holder in
// another process: the pinned item counts them as explain's gate does, names
// the four containers oldest first with their families, and its why says the
// same.
func TestPinnedUnitsSayWhoHoldsThemAsExplainDoes(t *testing.T) {
	r := newLiveRig(t, 100*mib, 5*mib, `{"eviction":{"liveTrim":true}}`)
	r.eng.containers = map[string]*dockerContainer{}
	r.entry("gb", 1, mib, time.Hour)
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	writerA := holderContainer(r.eng, 1, "job-a-build", "job-a", base.Add(2*time.Minute))
	writerB := holderContainer(r.eng, 2, "host-build", "", base)
	viewer := holderContainer(r.eng, 3, "job-a-test", "job-a", base.Add(3*time.Minute))
	reader := holderContainer(r.eng, 4, "job-c-lint", "job-c", base.Add(time.Minute))
	holdGoBuild(t, "gb", writerA, trimHolderDirect)
	holdGoBuild(t, "gb", writerB, trimHolderDirect)
	holdGoBuild(t, "gb", viewer, trimHolderView)
	holdGoBuild(t, "gb", reader, trimHolderReadOnly)
	orig := liveTrimHolders
	t.Cleanup(func() { liveTrimHolders = orig })
	liveTrimHolders = func(scope, unit string) ([]flockHolder, error) {
		hs, err := orig(scope, unit)
		return append(hs, flockHolder{pid: os.Getpid() + 100000}), err // a scheduler job's
	}

	pin := pinnedOf(t, r.eng.inspectCaches(true).Pressure, "gb", "gobuild")
	want := cacheHolders{Total: 5, Containers: 4, Views: 1, Direct: 2, ReadOnly: 1, Foreign: 1}
	if *pin.Holders != want {
		t.Fatalf("holders %+v, want %+v", *pin.Holders, want)
	}
	ex, err := r.eng.explainCacheUnit("gb", "gobuild")
	if err != nil || ex.LiveTrim.Gate == nil {
		t.Fatalf("explain: %+v %v", ex, err)
	}
	if g := ex.LiveTrim.Gate; g.Holders != pin.Holders.Total || g.Direct != pin.Holders.Direct || g.Views != pin.Holders.Views ||
		g.ReadOnly != pin.Holders.ReadOnly || g.Foreign != pin.Holders.Foreign || g.Direct+g.Views+g.ReadOnly != pin.Holders.Containers {
		t.Fatalf("explain's gate %+v and the pinned holders %+v disagree", *g, *pin.Holders)
	}
	wantContainers := []cacheHolderContainer{
		{ID: shortID(writerB.ID), Name: "host-build", CreatedUnix: base.Unix()},
		{ID: shortID(reader.ID), Name: "job-c-lint", CreatedUnix: base.Add(time.Minute).Unix(), Owner: "job-c"},
		{ID: shortID(writerA.ID), Name: "job-a-build", CreatedUnix: base.Add(2 * time.Minute).Unix(), Owner: "job-a"},
		{ID: shortID(viewer.ID), Name: "job-a-test", CreatedUnix: base.Add(3 * time.Minute).Unix(), Owner: "job-a"},
	}
	if !reflect.DeepEqual(pin.Containers, wantContainers) || pin.MoreContainers != 0 {
		t.Fatalf("containers %+v more %d, want %+v", pin.Containers, pin.MoreContainers, wantContainers)
	}
	// The why, for a person, is as it was.
	if !strings.Contains(pin.Why, "4 container(s) hold it (2 bound to the store, 1 through copy-on-write views, 1 bound read-only), "+
		"and 1 holder(s) in another process") {
		t.Fatalf("why %q", pin.Why)
	}

	// On the machine's socket the answer names the families; a job's socket
	// is refused the route, and the answer as one would read it names none.
	rr, err := cacheRoute(t, r.eng, "GET", "/micropod/caches/pressure", "")
	if err != nil {
		t.Fatal(err)
	}
	var answer cachePressure
	if err := json.Unmarshal(rr.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if got := pinnedOf(t, &answer, "gb", "gobuild"); !reflect.DeepEqual(got.Containers, wantContainers) || !slicesContain(answer.Features, "pinned-holders") {
		t.Fatalf("the machine's answer: %+v features %v", got, answer.Features)
	}
	job := httptest.NewRecorder()
	delegatedAPI{r.eng}.ServeHTTP(job, httptest.NewRequest(http.MethodGet, "/v1.47/micropod/caches/pressure", nil).
		WithContext(withViewer(t.Context(), writerA.ID)))
	if job.Code != http.StatusForbidden {
		t.Fatalf("a job's socket: %d %s", job.Code, job.Body)
	}
	for _, c := range pinnedOf(t, func() *cachePressure { p := answer.forViewer(writerA.ID); return &p }(), "gb", "gobuild").Containers {
		if c.Owner != "" {
			t.Fatalf("a job's view of the answer names a family: %+v", c)
		}
	}
	if pinnedOf(t, &answer, "gb", "gobuild").Containers[1].Owner != "job-c" {
		t.Fatal("stripping a job's view changed the machine's answer")
	}
}

func slicesContain(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// The containers named are at most pinnedContainersMax, oldest first, and
// moreContainers counts the rest; the counts count them all.
func TestPinnedHolderContainersAreCapped(t *testing.T) {
	r := newLiveRig(t, 100*mib, 5*mib, `{}`)
	r.eng.containers = map[string]*dockerContainer{}
	r.entry("many", 1, mib, time.Hour)
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := range pinnedContainersMax + 4 {
		holdGoBuild(t, "many", holderContainer(r.eng, i, fmt.Sprintf("runner-%02d", i), "ci", base.Add(time.Duration(i)*time.Minute)), trimHolderDirect)
	}
	pin := pinnedOf(t, r.eng.inspectCaches(true).Pressure, "many", "gobuild")
	if len(pin.Containers) != pinnedContainersMax || pin.MoreContainers != 4 || pin.Holders.Containers != pinnedContainersMax+4 ||
		pin.Holders.Direct != pinnedContainersMax+4 || pin.Holders.Total != pinnedContainersMax+4 {
		t.Fatalf("%d named, %d more, holders %+v", len(pin.Containers), pin.MoreContainers, *pin.Holders)
	}
	for i, c := range pin.Containers {
		if c.Name != fmt.Sprintf("runner-%02d", i) {
			t.Fatalf("container %d is %s: not oldest first", i, c.Name)
		}
	}
}

// A unit not in use has no holders, and a client that knows only the first
// fields reads a pinned item with the new ones as it read one without.
func TestAnOldClientReadsPinnedItemsAsBefore(t *testing.T) {
	item := cachePinned{Scope: "s", Unit: "gobuild", Bytes: 7, Reason: pinInUse, Why: "w",
		Holders:    &cacheHolders{Total: 2, Containers: 1, Direct: 1, Foreign: 1},
		Containers: []cacheHolderContainer{{ID: "0123456789ab", Name: "runner", CreatedUnix: 1, Owner: "ci"}}, MoreContainers: 3}
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Scope, Unit, Reason, Why string
		Bytes                    uint64
	}
	if err := json.Unmarshal(b, &old); err != nil || old.Scope != "s" || old.Unit != "gobuild" || old.Bytes != 7 ||
		old.Reason != pinInUse || old.Why != "w" {
		t.Fatalf("an old client read %+v from %s: %v", old, b, err)
	}
	units := []cacheUnitUsage{{Scope: "mark", Unit: "pip.u0", Kind: "pip", Bytes: mib, Dirty: true}}
	r := newLiveRig(t, 100*mib, 5*mib, `{}`)
	p := computeCachePressure(r.eng.cachePolicy.get(), units, mib, 100*mib, 50*mib, true, nil)
	if len(p.Pinned) != 1 || p.Pinned[0].Holders != nil || p.Pinned[0].Containers != nil {
		t.Fatalf("a unit nobody holds: %+v", p.Pinned)
	}
}
