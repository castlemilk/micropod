package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"
)

func listLimitEngine(n int) *dockerEngine {
	s := &dockerEngine{containers: make(map[string]*dockerContainer, n)}
	for i := range n {
		id := fmt.Sprintf("%064x", i+1)
		cfg := dockerConfig{
			Image:      "worker:local",
			Cmd:        []string{"go", "test", "./..."},
			Labels:     map[string]string{"shard": strconv.Itoa(i % 2)},
			HostConfig: dockerHost{Binds: []string{"/src/job:/workspace:ro", "/data/job:/data:rw"}},
		}
		// Tied timestamps within one second exercise both sort keys.
		c := &dockerContainer{dockerRecord: dockerRecord{
			ID:      id,
			Name:    fmt.Sprintf("job-%d", i),
			Phase:   "created",
			Created: time.Unix(100, int64(i/3)),
			Config:  cfg,
		}}
		s.containers[id] = c
	}
	return s
}

func TestLimitedListMatchesFullListPrefix(t *testing.T) {
	s := listLimitEngine(53)
	for _, filter := range []string{"", `{"label":["shard=1"]}`, `{"name":["^job-2"]}`, `{"status":["running"]}`} {
		request := func(limit int) []json.RawMessage {
			t.Helper()
			q := url.Values{"all": {"1"}, "limit": {strconv.Itoa(limit)}, "filters": {filter}}
			r := httptest.NewRequest(http.MethodGet, "/containers/json?"+q.Encode(), nil)
			w := httptest.NewRecorder()
			if err := s.list(w, r); err != nil {
				t.Fatal(err)
			}
			var rows []json.RawMessage
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil || rows == nil {
				t.Fatalf("expected a JSON array, got %d %s", w.Code, w.Body)
			}
			return rows
		}
		all := request(0)
		for _, limit := range []int{1, 2, 5, 16, 17, 1000000000} {
			want := all[:min(len(all), limit)]
			got := request(limit)
			if !slices.EqualFunc(got, want, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
				t.Fatalf("filter %q, limit %d: rows differ from full list prefix", filter, limit)
			}
		}
	}
}

func TestLimitedListFiltersBeforeSelecting(t *testing.T) {
	s, owner, child, other, foreign := delegatedFixture(t)
	owner.Created = time.Unix(100, 2)
	child.Created = owner.Created
	other.Created = time.Unix(100, 3)
	foreign.Created = time.Unix(100, 4)
	check := func(want string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/containers/json?limit=1", nil)
		r = r.WithContext(withViewer(r.Context(), owner.ID))
		w := httptest.NewRecorder()
		if err := s.list(w, r); err != nil {
			t.Fatal(err)
		}
		var rows []dockerContainerListRow
		if json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("want only %s, got %s", want, w.Body)
		}
	}
	check(owner.ID) // Older than both foreign containers, wins the ID tie.
	child.Phase = "exited"
	child.Created = time.Unix(100, 3)
	check(child.ID)
}

// BenchmarkContainerListLimit measures the in-memory HTTP handler including
// response encoding. Reuse the request and catalog, but not the response.
// Profile a single case with -bench 'BenchmarkContainerListLimit/rows=256$/limit=1$'
// and -cpuprofile or -memprofile on an isolated Linux guest.
func BenchmarkContainerListLimit(b *testing.B) {
	for _, n := range []int{1, 32, 256} {
		s := listLimitEngine(n)
		for _, limit := range []int{1, 5, 16, 0} {
			b.Run(fmt.Sprintf("rows=%d/limit=%d", n, limit), func(b *testing.B) {
				r := httptest.NewRequest(http.MethodGet, "/containers/json?all=1&limit="+strconv.Itoa(limit), nil)
				b.ReportAllocs()
				for b.Loop() {
					w := httptest.NewRecorder()
					if err := s.list(w, r); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
