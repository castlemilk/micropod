package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// renameFixture is startFixture's container, created, beside a second one.
func renameFixture(t *testing.T) (*dockerEngine, *dockerContainer, *dockerContainer) {
	t.Helper()
	s, c := startFixture(t, '5', "created")
	other := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("6", 64), Name: "taken", Phase: "exited",
		Config: dockerConfig{Image: "alpine:3.23"}}, changed: make(chan struct{})}
	s.containers[other.ID] = other
	return s, c, other
}

func renameEvents(s *dockerEngine) []dockerEvent {
	cursor, _ := s.events.subscribe("", true, false)
	defer s.events.unsubscribe("")
	var out []dockerEvent
	for {
		e, ok, _ := s.events.read(&cursor)
		if !ok {
			return out
		}
		if e.Action == "rename" {
			out = append(out, e)
		}
	}
}

// compose recreates a service under a temporary name and renames it into
// place; the API answers 204 and the record, inspect, lookup by name and the
// event stream all carry the new name.
func TestRenameContainerAsComposeRecreates(t *testing.T) {
	s, c, _ := renameFixture(t)
	useEngineGate(t)
	tmp := c.ID[:12] + "_sfh-ci-1-e2e-full-db-1"
	c.Name = tmp
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/v1.47/containers/"+tmp+"/rename?name=sfh-ci-1-e2e-full-db-1", nil))
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("rename answered %d %q, want 204 and no body", rec.Code, rec.Body)
	}
	if got, err := s.lookup("sfh-ci-1-e2e-full-db-1"); err != nil || got != c {
		t.Fatalf("the new name does not find the container: %v", err)
	}
	if _, err := s.lookup(tmp); apiCode(err) != http.StatusNotFound {
		t.Fatalf("the old name still finds a container: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(c.dir(), "state"))
	var saved dockerRecord
	if err != nil || json.Unmarshal(b, &saved) != nil || saved.Name != "sfh-ci-1-e2e-full-db-1" {
		t.Fatalf("the saved record has name %q (%v), want the new one", saved.Name, err)
	}
	s.mu.Lock()
	inspected := s.inspectDockerContainer(c)
	s.mu.Unlock()
	if inspected["Name"] != "/sfh-ci-1-e2e-full-db-1" {
		t.Fatalf("inspect names the container %v", inspected["Name"])
	}
	events := renameEvents(s)
	if len(events) != 1 || events[0].Actor.Attributes["oldName"] != "/"+tmp || events[0].Actor.Attributes["name"] != "sfh-ci-1-e2e-full-db-1" {
		t.Fatalf("rename events %+v, want one with oldName /%s", events, tmp)
	}
}

// The refusals dockerd gives, with its status codes and words.
func TestRenameContainerRefusals(t *testing.T) {
	s, c, other := renameFixture(t)
	for _, tc := range []struct {
		name, query string
		code        int
		want        string
	}{
		{"empty", "", 400, "Neither old nor new names may be empty"},
		{"slash only", "name=/", 400, "Neither old nor new names may be empty"},
		{"invalid", "name=" + "bad%20name", 400, "Invalid container name (bad name)"},
		{"same", "name=/" + c.Name, 400, "Renaming a container with the same name as its current name"},
		{"taken", "name=taken", 409, `The container name "/taken" is already in use by container "` + other.ID + `"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.renameContainer(httptest.NewRecorder(), httptest.NewRequest("POST", "/containers/x/rename?"+tc.query, nil), c)
			if apiCode(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %d %v, want %d %q", apiCode(err), err, tc.code, tc.want)
			}
		})
	}
	if c.Name != "start-5" || len(renameEvents(s)) != 0 {
		t.Fatalf("a refused rename changed the name to %q or published an event", c.Name)
	}
	s.mu.Lock()
	c.removed = true
	s.mu.Unlock()
	err := s.renameContainer(httptest.NewRecorder(), httptest.NewRequest("POST", "/containers/x/rename?name=later", nil), c)
	if apiCode(err) != http.StatusConflict {
		t.Fatalf("renaming a removed container: %v", err)
	}
}

// Through a delegated socket a job renames only its own family's
// containers, and a name another job's container holds is a conflict that
// names nothing of that job.
func TestRenameContainerThroughDelegatedSocket(t *testing.T) {
	s, owner, child, other, otherChild := delegatedFixture(t)
	for _, c := range []*dockerContainer{owner, child, other, otherChild} {
		c.Phase = "exited"
	}
	needRoot(t)
	for _, c := range []*dockerContainer{child} {
		if err := os.MkdirAll(c.dir(), 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(c.dir()) })
	}
	useEngineGate(t)
	ctx := withViewer(context.Background(), owner.ID)
	do := func(key, name string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		delegatedAPI{s}.ServeHTTP(rec, httptest.NewRequest("POST", "/containers/"+key+"/rename?name="+name, nil).WithContext(ctx))
		return rec
	}
	if rec := do(otherChild.Name, "mine-now"); rec.Code != http.StatusNotFound || otherChild.Name != "job-b-postgres" {
		t.Fatalf("renamed another job's container: %d %s", rec.Code, rec.Body)
	}
	rec := do(child.Name, otherChild.Name)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "another job's container") || strings.Contains(rec.Body.String(), otherChild.ID) {
		t.Fatalf("a name another job holds: %d %s", rec.Code, rec.Body)
	}
	if rec := do(child.Name, "job-a-db"); rec.Code != http.StatusNoContent || child.Name != "job-a-db" {
		t.Fatalf("renaming its own child: %d %s", rec.Code, rec.Body)
	}
}

// A running container answers to its new name on its network at once, and
// no longer to its old one.
func TestRenameRunningContainerMovesItsNetworkNames(t *testing.T) {
	s, c, _ := renameFixture(t)
	n := &workerNetwork{Name: "app_default", ID: strings.Repeat("7", 64), Driver: "bridge", Subnet: netip.MustParsePrefix("10.90.7.0/24")}
	s.namedNetworks[n.ID] = n
	s.mu.Lock()
	c.NetworkID, c.IP, c.Phase = n.ID, "10.90.7.5", "running"
	c.Config.Aliases = []string{"db"}
	s.publishDockerBridgeNames(c, true)
	s.mu.Unlock()
	if !n.services.contains("start-5") || !n.services.contains("db") {
		t.Fatal("the fixture's names were not published")
	}
	if err := s.renameContainer(httptest.NewRecorder(), httptest.NewRequest("POST", "/containers/x/rename?name=Renamed-DB", nil), c); err != nil {
		t.Fatal(err)
	}
	if n.services.contains("start-5") || !n.services.contains("renamed-db") || !n.services.contains("db") {
		t.Fatalf("after the rename the network answers %v", n.services.records)
	}
	// Its exit withdraws the names it has now.
	s.mu.Lock()
	s.publishDockerBridgeNames(c, false)
	s.mu.Unlock()
	if len(n.services.records) != 0 {
		t.Fatalf("names left after the exit: %v", n.services.records)
	}
}
