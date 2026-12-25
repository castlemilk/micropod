package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use the actual capability socket with a private socket directory and
// temporary volume store. No host Docker socket or registry is involved.
func TestRyukSocketIsolation(t *testing.T) {
	useVolumeStore(t)
	s, owner, child, other, _ := delegatedFixture(t)
	const session = "testcontainers-session-a"
	const sibling = "testcontainers-session-b"
	child.Config.Image = "testcontainers/ryuk:0.13.0"
	child.Config.HostConfig.Binds = []string{"/fixture/docker.sock:/var/run/docker.sock"}
	child.Config.Labels = map[string]string{
		tcSession: session, "org.testcontainers.ryuk": "true", "org.testcontainers.reaper": "true",
	}
	parent := t.TempDir()
	path, closeSocket, err := s.openCleanupSocketAt(child, parent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSocket)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("cleanup socket mode = %v", info.Mode())
	}
	reaper := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
	t.Cleanup(reaper.CloseIdleConnections)
	job := delegatedClient(t, s, owner.ID)
	t.Cleanup(job.CloseIdleConnections)
	create := func(name, sid, reap string) {
		t.Helper()
		body := fmt.Sprintf(`{"Name":%q,"Labels":{%q:%q,%q:%q}}`, name, tcSession, sid, tcReap, reap)
		resp, err := job.Post("http://docker/v1.47/volumes/create", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: %d %s", name, resp.StatusCode, b)
		}
	}
	var owned []string
	for i := range 8 {
		name := fmt.Sprintf("ryuk-data-%d", i)
		create(name, session, "true")
		owned = append(owned, name)
	}
	create("ryuk-sibling", sibling, "true")
	create("ryuk-retained", session, "false")
	if err := ensureVolumeBy("ryuk-foreign", map[string]string{tcSession: session, tcReap: "true"}, other.ID); err != nil {
		t.Fatal(err)
	}
	list := func(want []string) {
		t.Helper()
		var response struct{ Volumes []volumeInfo }
		if code := getJSON(t, reaper, "/v1.47/volumes", &response); code != http.StatusOK || response.Volumes == nil {
			t.Fatalf("list: %d %+v", code, response)
		}
		var got []string
		for _, v := range response.Volumes {
			got = append(got, v.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("reaper saw %v, want %v", got, want)
		}
	}
	remove := func(name string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodDelete, "http://docker/v1.47/volumes/"+name+"?force=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := reaper.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("delete %s: %d %s, want %d", name, resp.StatusCode, b, want)
		}
	}
	list(owned)
	for _, name := range []string{"ryuk-foreign", "ryuk-sibling", "ryuk-retained"} {
		remove(name, http.StatusNotFound)
		if !hasVolume(name) {
			t.Fatalf("denied delete removed %s", name)
		}
	}
	for _, name := range owned {
		remove(name, http.StatusNoContent)
		if code := getJSON(t, job, "/v1.47/volumes/"+name, nil); code != http.StatusNotFound {
			t.Fatalf("inspect after cleanup: %s returned %d", name, code)
		}
	}
	remove(owned[0], http.StatusNotFound)
	list(nil)
	closeSocket()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup socket still accessible: %v", err)
	}
	snap := s.metrics.reaper.snapshot()
	if snap["volumes_reaped"] != uint64(len(owned)) || snap["sessions_closed"] != uint64(1) || snap["active_sessions"] != int64(0) {
		t.Fatalf("cleanup metrics: %+v", snap)
	}
}
