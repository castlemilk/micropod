package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// A rename keeps the names rule a create has (createFor,
// builderOfAnotherSocket): a buildx builder's name is its own socket's, so a
// job's builder may take a name only another job's builder holds, while an
// ordinary container may not take a name any other job's container holds,
// a builder's included.
func TestRenameKeepsEachSocketsBuilderNames(t *testing.T) {
	s, owner, child, other, otherChild := delegatedFixture(t)
	for _, c := range []*dockerContainer{owner, child, other, otherChild} {
		c.Phase = "exited"
	}
	needRoot(t)
	if err := os.MkdirAll(child.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(child.dir()) })
	useEngineGate(t)
	const name = "buildx_buildkit_shorted-builder0"
	otherChild.Name, otherChild.StandIn = name, standInBuildkitd
	jobA := withViewer(context.Background(), owner.ID)
	rename := func(c *dockerContainer, to string) error {
		return s.renameContainer(httptest.NewRecorder(), httptest.NewRequest("POST", "/containers/x/rename?name="+to, nil).WithContext(jobA), c)
	}
	// An ordinary container of job A: job B's builder holds the name.
	if err := rename(child, name); apiCode(err) != http.StatusConflict || !strings.Contains(err.Error(), "another job's container") || strings.Contains(err.Error(), otherChild.ID) {
		t.Fatalf("job A's container renamed to job B's builder name: %v, want 409 naming nothing of job B", err)
	}
	// Job A's builder: the name is free to it on its own socket.
	child.StandIn = standInBuildkitd
	if err := rename(child, name); err != nil || child.Name != name {
		t.Fatalf("job A's builder renamed to the name job B's builder has: %v (name %q)", err, child.Name)
	}
	for _, by := range []struct {
		ctx  context.Context
		want *dockerContainer
	}{{jobA, child}, {withViewer(context.Background(), other.ID), otherChild}} {
		if got, err := s.lookupFor(by.ctx, name); err != nil || got != by.want {
			t.Errorf("%s on a job's socket after the rename: %v %v", name, got, err)
		}
	}
	// Within one socket a name is still taken once.
	child.Name = "buildx_buildkit_a0"
	sibling := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Name: name, Phase: "exited", CreatedBy: owner.ID, StandIn: standInBuildkitd,
		Config: dockerConfig{Image: "alpine"}}, changed: make(chan struct{})}
	s.containers[sibling.ID] = sibling
	if err := rename(child, name); apiCode(err) != http.StatusConflict || !strings.Contains(err.Error(), sibling.ID) {
		t.Fatalf("job A's builder renamed to its own other builder's name: %v, want 409 naming it", err)
	}
}
