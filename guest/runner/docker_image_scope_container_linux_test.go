package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A container whose image only its family's pull put on the machine (imageNames
// family; the machine's socket never pulled it): every lookup of the
// container's image by its ID finds it, as for an image the machine pulled.
// setup-buildx-action's bootstrap is the case the rig met: buildx pulls
// moby/buildkit through the job's socket, creates the builder and copies its
// buildkitd.toml in before the start (PUT /containers/{id}/archive), which
// resolves the image's snapshot parent by the container's image ID.
func TestAContainersImageOnlyItsFamilyPulledIsFoundByItsID(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host, f := context.Background(), onSocket(jobF)
	buildkit := w.publish("moby/buildkit:v0.25.2", "buildkit")
	pull(t, s, f, "moby/buildkit:v0.25.2")
	if got := runs(t, s, host, "moby/buildkit:v0.25.2"); got != "" {
		t.Fatalf("the machine runs the job's pull as %s, want no image under the machine's name", got)
	}
	created, err := s.createImage(f, "moby/buildkit:v0.25.2", nil)
	if err != nil || created.GetImage().GetId() != buildkit {
		t.Fatalf("the job's create runs %v (%v), want %s", created.GetImage(), err, buildkit)
	}
	id := created.GetImage().GetId()
	s.containers["c1"] = &dockerContainer{dockerRecord: dockerRecord{ID: "c1", Name: "buildx_buildkit_builder0", ImageID: id, CreatedBy: jobF, StandIn: standInBuildkitd}}

	// docker cp into the created container and docker export of it.
	if parent, err := s.node.archiveImageParent(f, id); err != nil || parent == "" {
		t.Errorf("the archive of the created container finds the image's snapshot parent %q, %v; want it found", parent, err)
	}
	// docker image inspect of the container's image (its Image field), on the
	// job's socket and the machine's.
	for name, ctx := range map[string]context.Context{"the job's": f, "the machine's": host} {
		var inspect struct{ Id string }
		code, body := imageCall(t, s, ctx, http.MethodGet, id+"/json", nil)
		if code != http.StatusOK || json.Unmarshal([]byte(body), &inspect) != nil || inspect.Id != id {
			t.Errorf("inspect by the container's image ID on %s socket: %d %s", name, code, body)
		}
	}
	// A run by the ID the build or the inspect printed.
	if got := runs(t, s, f, id); got != buildkit {
		t.Errorf("a create by the image ID runs %q, want %s", got, buildkit)
	}
	// The job removes its own tag while the container holds the image: refused
	// as Docker refuses it, and with --force only the tag goes; the container
	// keeps its image.
	if code, body := imageCall(t, s, f, http.MethodDelete, "moby/buildkit:v0.25.2", nil); code != http.StatusConflict || body != "conflict: unable to delete moby/buildkit:v0.25.2 (must be forced) - container c1 is using its referenced image "+strings.TrimPrefix(id, "sha256:")[:12] {
		t.Errorf("rmi of the held image: %d %s, want 409 naming the container that holds it", code, body)
	}
	if code, body := imageCall(t, s, f, http.MethodDelete, "moby/buildkit:v0.25.2?force=1", nil); code != http.StatusOK {
		t.Errorf("rmi --force of the job's own tag: %d %s, want 200", code, body)
	}
	if parent, err := s.node.archiveImageParent(f, id); err != nil || parent == "" {
		t.Errorf("after rmi --force of the tag the container's image is %q, %v; want it kept", parent, err)
	}
}
