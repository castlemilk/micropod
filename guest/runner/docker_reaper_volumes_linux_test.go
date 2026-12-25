package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestRyukVolumeListScope(t *testing.T) {
	useVolumeStore(t)
	s, owner, child, other, _ := delegatedFixture(t)
	const session = "testcontainers-session-owned"
	api := &cleanupAPI{engine: s, session: session, family: owner.ID, owner: child.ID}
	owner.Config.HostConfig.Binds = []string{"shared:/shared:ro"}
	owner.Config.HostConfig.Mounts = []dockerMount{{
		Type: "volume", Source: "partial", Target: "/part", VolumeOptions: &dockerVolumeOptions{Subpath: "part"},
	}}
	for _, v := range []struct{ name, creator, sid, reap, role string }{
		{"foreign", other.ID, session, "true", "db"},
		{"mine", owner.ID, session, "true", "db"},
		{"other-role", owner.ID, session, "true", "app"},
		{"other-session", owner.ID, "testcontainers-session-other", "true", "db"},
		{"partial", "", session, "true", "db"},
		{"retained", owner.ID, session, "false", "db"},
		{"shared", "", session, "true", "db"},
	} {
		if err := ensureVolumeBy(v.name, map[string]string{tcSession: v.sid, tcReap: v.reap, "role": v.role}, v.creator); err != nil {
			t.Fatal(err)
		}
	}
	check := func(filter string, want ...string) {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1.47/volumes?filters="+url.QueryEscape(filter), nil))
		var resp struct{ Volumes []volumeInfo }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Volumes == nil {
			t.Fatalf("list %q: %d %s", filter, w.Code, w.Body)
		}
		var got []string
		for _, v := range resp.Volumes {
			got = append(got, v.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("list %q: got %v, want %v", filter, got, want)
		}
	}
	check("", "mine", "other-role", "shared")
	check(`{"label":{"role=db":true}}`, "mine", "shared")
	check(`{"label":["org.testcontainers.sessionId=testcontainers-session-other"]}`)
	check(`{"label":["org.testcontainers.reap=false"]}`)
	// A host volume can be visible through a full mount without being
	// removable. A matching label alone must never grant deletion.
	for _, name := range []string{"foreign", "other-session", "partial", "retained", "shared"} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1.47/volumes/"+name, nil))
		if w.Code != http.StatusNotFound || !hasVolume(name) {
			t.Fatalf("delete %s: %d %s", name, w.Code, w.Body)
		}
	}
	// The next request must observe a changed mount set.
	owner.Config.HostConfig.Binds = nil
	check("", "mine", "other-role")
}

func ryukVolumeFixture(t testing.TB, n int) *cleanupAPI {
	t.Helper()
	useVolumeStore(t)
	family, foreign := strings.Repeat("a", 64), strings.Repeat("b", 64)
	job := &dockerContainer{dockerRecord: dockerRecord{ID: family, Phase: "running"}}
	for i := range 8 {
		job.Config.HostConfig.Binds = append(job.Config.HostConfig.Binds, fmt.Sprintf("cache-%d:/cache/%d", i, i))
	}
	s := &dockerEngine{containers: map[string]*dockerContainer{family: job}}
	api := &cleanupAPI{engine: s, family: family, owner: strings.Repeat("c", 64), session: "testcontainers-session-owned"}
	for i := range n {
		creator, session := foreign, "testcontainers-session-other"
		if i == 0 {
			creator, session = family, api.session
		}
		if err := ensureVolumeBy(fmt.Sprintf("data-%03d", i), map[string]string{tcSession: session, tcReap: "true"}, creator); err != nil {
			t.Fatal(err)
		}
	}
	return api
}

// Run in an isolated Linux guest with -bench=BenchmarkRyukVolumeList
// -benchmem -cpuprofile=cpu.out -memprofile=mem.out. Include request
// creation and response encoding, exclude volume creation and first read.
func BenchmarkRyukVolumeList(b *testing.B) {
	for _, n := range []int{1, 32, 256} {
		b.Run(fmt.Sprintf("volumes=%d", n), func(b *testing.B) {
			api := ryukVolumeFixture(b, n)
			run := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1.47/volumes", nil))
				if w.Code != http.StatusOK {
					b.Fatal(w.Code, w.Body)
				}
				return w
			}
			var resp struct{ Volumes []volumeInfo }
			if err := json.Unmarshal(run().Body.Bytes(), &resp); err != nil || len(resp.Volumes) != 1 || resp.Volumes[0].Name != "data-000" {
				b.Fatalf("unexpected warm list: %v %v", resp.Volumes, err)
			}
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
		})
	}
}
