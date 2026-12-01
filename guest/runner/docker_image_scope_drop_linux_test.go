package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// The second half of the prefix walk: once the trusted job was gone, the
// image it alone had pulled stayed as <none>:<none>, listed to every job and
// run by its ID. When a family's last name for an image goes (its rmi, the
// reap of its socket's owner, the host's prune of a header family, an engine
// start's sweep of a removed socket's names), so does the image's config-ID
// record, unless another name or a container still holds the image.
func TestAnImageOnlyAFamilyNamedGoesWithItsLastName(t *testing.T) {
	useVolumeStore(t)
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	s.node.runtime = noRuntimeContainers{}
	s.namedNetworks = map[string]*workerNetwork{}
	host, f, g := context.Background(), onSocket(jobF), onSocket(jobG)
	kept := func(id string) bool { return w.resolve(id) == id }
	listedAnywhere := func(id string) bool {
		for _, ctx := range []context.Context{host, f, g} {
			if _, listed := listedIDs(t, s, ctx)[id]; listed {
				return true
			}
		}
		return false
	}

	// rmi of the family's last name: Docker's answer, untagged and deleted.
	busybox := w.publish("busybox:1.35.0", "busybox")
	pull(t, s, g, "busybox:1.35.0")
	body := mustCall(t, s, g, http.MethodDelete, "busybox:1.35.0", http.StatusOK)
	if !strings.Contains(body, `"Untagged":"busybox:1.35.0"`) || !strings.Contains(body, `"Deleted":"`+busybox+`"`) {
		t.Errorf("job G's rmi of its last name answered %s, want Untagged busybox:1.35.0 and Deleted %s", body, busybox)
	}
	if kept(busybox) || listedAnywhere(busybox) {
		t.Errorf("job G's image outlived its last name (config-ID record kept %v)", kept(busybox))
	}

	// Another family's name keeps it until that one goes too.
	app := w.publish("app:1", "app")
	pull(t, s, g, "app:1")
	pull(t, s, f, "app:1")
	if body := mustCall(t, s, g, http.MethodDelete, "app:1", http.StatusOK); strings.Contains(body, "Deleted") || !kept(app) {
		t.Errorf("job G's rmi of app:1, which job F names too, answered %s (kept %v)", body, kept(app))
	}
	if got := runs(t, s, f, "app:1"); got != app {
		t.Errorf("job F's app:1 runs %q after job G's rmi, want %s", got, app)
	}
	if body := mustCall(t, s, f, http.MethodDelete, "app:1", http.StatusOK); !strings.Contains(body, `"Deleted":"`+app+`"`) || kept(app) {
		t.Errorf("job F's rmi of the last name of app:1 answered %s (kept %v)", body, kept(app))
	}

	// The machine's name keeps it: a family's own tag of the machine's image.
	golang := w.publish("golang:1", "golang")
	pull(t, s, host, "golang:1")
	tag(t, s, g, "golang:1", "mine", "1")
	if body := mustCall(t, s, g, http.MethodDelete, "mine:1", http.StatusOK); strings.Contains(body, "Deleted") || !kept(golang) {
		t.Errorf("job G's rmi of its own tag of the machine's golang answered %s (kept %v)", body, kept(golang))
	}
	if got := runs(t, s, host, golang); got != golang {
		t.Errorf("the machine runs its golang by ID as %q, want %s", got, golang)
	}

	// A container that holds it keeps it (rmi --force untags only).
	tool := w.publish("tool:1", "tool")
	pull(t, s, g, "tool:1")
	s.containers["gc"] = &dockerContainer{dockerRecord: dockerRecord{ID: "gc", ImageID: tool, CreatedBy: jobG, Phase: "exited"}}
	if body := mustCall(t, s, g, http.MethodDelete, "tool:1?force=1", http.StatusOK); strings.Contains(body, "Deleted") || !kept(tool) {
		t.Errorf("job G's rmi --force of an image its container holds answered %s (kept %v)", body, kept(tool))
	}
	if code, id := inspectID(t, s, g, tool); code != http.StatusOK || id != tool {
		t.Errorf("job G inspects its container's image by ID: %d %s", code, id)
	}
	delete(s.containers, "gc")

	// The family goes: its socket's owner is removed.
	x := w.publish("x:1", "x")
	pull(t, s, g, "x:1")
	if err := s.reapFamily(host, jobG); err != nil {
		t.Fatal(err)
	}
	if kept(x) || listedAnywhere(x) {
		t.Errorf("job G's image outlived the reap of its family (config-ID record kept %v)", kept(x))
	}

	// A header family's prune: a dry run keeps it.
	y := w.publish("y:1", "y")
	pull(t, s, onHeader("gha-runner-7"), "y:1")
	s.pruneFamily(host, "gha-runner-7", true)
	if !kept(y) {
		t.Errorf("a dry run of the prune of gha-runner-7 removed its image")
	}
	s.pruneFamily(host, "gha-runner-7", false)
	if kept(y) || listedAnywhere(y) {
		t.Errorf("gha-runner-7's image outlived its prune (config-ID record kept %v)", kept(y))
	}

	// An engine start's sweep of a removed socket's names.
	gone := strings.Repeat("c", 64)
	z := w.publish("z:1", "z")
	pull(t, s, onSocket(gone), "z:1")
	s.reapOrphanScopeImages(host)
	if kept(z) {
		t.Errorf("a removed socket's image outlived an engine start's sweep of its names")
	}

	// A removed socket whose child is still there: the start's reap of that
	// family takes the names once the child is gone, so the image goes with
	// them; the sweep, run while the child holds the image, leaves both.
	held := strings.Repeat("d", 64)
	v := w.publish("v:1", "v")
	pull(t, s, onSocket(held), "v:1")
	s.containers["child"] = &dockerContainer{dockerRecord: dockerRecord{ID: "child", ImageID: v, CreatedBy: held, Phase: "exited"}}
	s.reapOrphanScopeImages(host)
	if records, err := s.node.scopeImageRecords(host, socketImageKey(held)); err != nil || len(records) == 0 || !kept(v) {
		t.Errorf("the sweep took the names (%d, %v) or the image (kept %v) of a family whose child still holds it", len(records), err, kept(v))
	}
	delete(s.containers, "child")
	if err := s.reapFamily(host, held); err != nil {
		t.Fatal(err)
	}
	if kept(v) {
		t.Errorf("the reap of a removed socket's family left the image only it named")
	}
}
