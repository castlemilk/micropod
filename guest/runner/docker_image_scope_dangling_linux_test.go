package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// docker build with no -t (docker build -q . | xargs docker run, a
// Dockerfile action's build): BuildKit stores the image under its dangling
// name, moby-dangling@<digest>. That is a name of the machine's, so every
// family listed the build and found it by its ID, whatever its layers hold.
// With imageNames family the build's dangling name is the family's own, as
// its tags are: the family lists and runs its build by its ID, no other
// family does, and the image goes with the family.
func TestAJobsUntaggedBuildIsItsOwn(t *testing.T) {
	useVolumeStore(t)
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	s.node.runtime = noRuntimeContainers{}
	s.namedNetworks = map[string]*workerNetwork{}
	host, f, g := context.Background(), onSocket(jobF), onSocket(jobG)
	built, builtID := w.image("job G's untagged build, a secret in a layer")
	bk := &storingBuildkit{w: w, built: built, builtID: builtID}
	sc := s.imageScopeOf(g)
	written := writesBy(w, func() {
		if _, err := buildFor(s, g, bk).Solve(g, mobyBuild("")); err != nil {
			t.Fatal(err)
		}
	})
	assertOnlyOwnWrites(t, sc, written)
	if prefix := bk.last().GetExporters()[0].GetAttrs()["dangling-name-prefix"]; !strings.HasPrefix(prefix, sc.prefix()+"/") {
		t.Errorf("BuildKit was asked to store the untagged build as %s@<digest>, not under the job's own names", prefix)
	}
	if code, id := inspectID(t, s, g, builtID); code != http.StatusOK || id != builtID {
		t.Errorf("job G inspects its own untagged build by ID: %d %s", code, id)
	}
	if got := runs(t, s, g, strings.TrimPrefix(builtID, "sha256:")[:12]); got != builtID {
		t.Errorf("job G runs its untagged build by a short ID as %q, want %s", got, builtID)
	}
	if _, listed := listedIDs(t, s, g)[builtID]; !listed {
		t.Errorf("job G does not list its untagged build")
	}
	if code, _ := inspectID(t, s, f, builtID); code != http.StatusNotFound {
		t.Errorf("job F inspects job G's untagged build by ID: %d, want 404", code)
	}
	if _, listed := listedIDs(t, s, f)[builtID]; listed {
		t.Errorf("job F lists job G's untagged build")
	}
	if code, id := inspectID(t, s, host, builtID); code != http.StatusOK || id != builtID {
		t.Errorf("the machine's socket inspects job G's untagged build: %d %s", code, id)
	}
	if err := s.reapFamily(host, jobG); err != nil {
		t.Fatal(err)
	}
	if w.resolve(builtID) != "" {
		t.Errorf("job G's untagged build outlived its family")
	}

	// With imageNames shared a family's names are the machine's, its
	// dangling name too, as before.
	shared := scopeEngine(t, w, `{"dockerSocket":"any"}`)
	bk.requests = nil
	if _, err := buildFor(shared, f, bk).Solve(f, mobyBuild("")); err != nil {
		t.Fatal(err)
	}
	if prefix := bk.last().GetExporters()[0].GetAttrs()["dangling-name-prefix"]; prefix != "moby-dangling" {
		t.Errorf("with shared names the untagged build's dangling name is %s@<digest>, want moby-dangling", prefix)
	}
}
