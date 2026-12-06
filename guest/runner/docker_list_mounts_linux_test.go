package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// GET /containers/json lists each container's mounts, as dockerd's does
// and as its inspection shows them. docker compose decides from them that
// a container still has the named volume it should: with none listed, it
// recreated every such container on each `up` against a Micropod engine.
func TestTheContainerListShowsEachContainersMounts(t *testing.T) {
	useVolumeStore(t)
	id := strings.Repeat("c", 64)
	c := &dockerContainer{dockerRecord: dockerRecord{ID: id, Name: "proj-web-1", Phase: "running",
		Config: dockerConfig{Labels: map[string]string{"com.docker.compose.project": "proj"}}}}
	c.Config.HostConfig.Binds = []string{"proj_data:/data:rw", "/srv/site:/site:ro"}
	s := &dockerEngine{containers: map[string]*dockerContainer{id: c}}
	s.mu.Lock()
	row := s.containerListRowLocked(c)
	s.mu.Unlock()
	if len(row.Mounts) != 2 {
		t.Fatalf("the row lists mounts %v, want the container's two", row.Mounts)
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Mounts []struct {
			Type, Name, Source, Destination string
			RW                              bool
		}
	}
	if err := json.Unmarshal(data, &listed); err != nil {
		t.Fatal(err)
	}
	vol, bind := listed.Mounts[0], listed.Mounts[1]
	if vol.Type != "volume" || vol.Name != "proj_data" || vol.Destination != "/data" || !vol.RW {
		t.Errorf("the volume is listed as %+v", vol)
	}
	if bind.Type != "bind" || bind.Source != "/srv/site" || bind.Destination != "/site" || bind.RW {
		t.Errorf("the bind is listed as %+v", bind)
	}
	inspected, _ := json.Marshal(c.mountList())
	if listedJSON, _ := json.Marshal(row.Mounts); string(listedJSON) != string(inspected) {
		t.Errorf("the list shows %s, the inspection %s", listedJSON, inspected)
	}
}
