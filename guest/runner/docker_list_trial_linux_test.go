package main

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Temporary A/B driver. The reference handler at the bottom is the
// unmodified parent implementation apart from the method name.
func TestListTrials(t *testing.T) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("ps-env %s %s %s %d %d\n", runtime.Version(), unix.ByteSliceToString(u.Release[:]), runtime.GOARCH, runtime.NumCPU(), unix.Getpagesize())
	cpu := func() int64 {
		var usage unix.Rusage
		if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
			t.Fatal(err)
		}
		return usage.Utime.Nano() + usage.Stime.Nano()
	}
	for _, tc := range []struct{ n, limit, batch int }{
		{1, 1, 128}, {32, 1, 64}, {32, 5, 48}, {256, 1, 24}, {256, 5, 24}, {256, 16, 24}, {256, 0, 8},
	} {
		s := listLimitEngine(tc.n)
		r := httptest.NewRequest(http.MethodGet, "/containers/json?all=1&limit="+strconv.Itoa(tc.limit), nil)
		run := func(arm int) *httptest.ResponseRecorder {
			fn := s.listOriginal
			if arm == 1 {
				fn = s.list
			}
			w := httptest.NewRecorder()
			if err := fn(w, r); err != nil {
				t.Fatal(err)
			}
			return w
		}
		a, b := run(0), run(1)
		if a.Code != 200 || b.Code != 200 || !bytes.Equal(a.Body.Bytes(), b.Body.Bytes()) {
			t.Fatal("handler mismatch", tc.n, tc.limit)
		}
		var durations [2][]int64
		for arm := range 2 {
			durations[arm] = make([]int64, 0, 24*tc.batch)
			allocs := testing.AllocsPerRun(24, func() { run(arm) })
			fmt.Printf("ps-alloc %d %d %d %.0f %d\n", tc.n, tc.limit, arm, allocs, a.Body.Len())
		}
		for round := range 24 {
			for j := range 2 {
				arm := (round + j) % 2
				begin := cpu()
				var elapsed int64
				for range tc.batch {
					start := time.Now()
					run(arm)
					ns := time.Since(start).Nanoseconds()
					durations[arm] = append(durations[arm], ns)
					elapsed += ns
				}
				used := cpu() - begin
				fmt.Printf("ps-pair %d %d %d %d %d %d %d\n", tc.n, tc.limit, round, arm, tc.batch, elapsed, used)
			}
		}
		for arm, ns := range durations {
			slices.Sort(ns)
			n := len(ns)
			fmt.Printf("ps-dist %d %d %d %d %d %d %d\n", tc.n, tc.limit, arm, n, (ns[n/2-1]+ns[n/2])/2, ns[(95*n-1)/100], ns[(99*n-1)/100])
		}
	}
	s := listLimitEngine(256)
	r := httptest.NewRequest(http.MethodGet, "/containers/json?limit=1", nil)
	for arm, fn := range []func(http.ResponseWriter, *http.Request) error{s.listOriginal, s.list} {
		profileList(t, arm, func() error { return fn(httptest.NewRecorder(), r) })
	}
}

func (s *dockerEngine) listOriginal(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	filters, err := dockerFilterValues(q.Get("filters"), []string{"name", "ancestor", "network"},
		[]string{"label", "name", "id", "status", "ancestor", "network", "exited", "health", "volume", "before", "since", "publish", "expose", "is-task"})
	if err != nil {
		return err
	}
	more, err := s.parseListFilters(r.Context(), filters)
	if err != nil {
		return err
	}
	ancestors, filterAncestor := filters["ancestor"]
	delete(filters, "ancestor")
	names := filters["name"]
	delete(filters, "name")
	networks, filterNetwork := filters["network"]
	delete(filters, "network")
	patterns := make([]*regexp.Regexp, 0, len(names))
	for _, value := range names {
		if pattern, err := regexp.Compile(value); err == nil {
			patterns = append(patterns, pattern)
		}
	}
	// `docker ps -n N` (`-l`: 1) lists the N newest, stopped ones too, as
	// dockerd's limit does; 0 or less is no limit.
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil {
			return fail(http.StatusBadRequest, "invalid limit "+strconv.Quote(raw))
		}
	}
	size := truth(q.Get("size"))
	layers := map[string]string{}
	all := truth(q.Get("all")) || limit > 0 || len(filters["status"]) != 0 || len(more.exited) != 0
	list := []dockerContainerListRow{}
	viewer := viewerOf(r.Context())
	s.mu.RLock()
	for _, c := range s.containers {
		if !all && c.stopped() || !seesContainer(viewer, c) {
			continue
		}
		if len(names) != 0 && !slices.ContainsFunc(patterns, func(pattern *regexp.Regexp) bool {
			return pattern.MatchString(c.Name) || pattern.MatchString("/"+c.Name)
		}) {
			continue
		}
		if filterNetwork && !s.matchesDockerNetwork(c, networks) {
			continue
		}
		if !more.matches(c) {
			continue
		}
		match := matchesLabels(c.Config.Labels, filters["label"])
		for k, values := range filters {
			if k == "label" || len(values) == 0 {
				continue
			}
			anyMatch := false
			for _, v := range values {
				anyMatch = anyMatch || (k == "id" && strings.HasPrefix(c.ID, v)) || (k == "status" && c.dockerStatus() == v)
			}
			match = match && anyMatch
		}
		if match {
			list = append(list, s.containerListRowLocked(c))
			if size {
				layers[c.ID] = c.writableLayer()
			}
		}
	}
	s.mu.RUnlock()
	if filterAncestor {
		ids := make(map[string]bool)
		for _, row := range list {
			ids[row.ImageID] = true
		}
		matching, err := s.matchContainerAncestorImages(r.Context(), ancestors, ids)
		if err != nil {
			return err
		}
		list = slices.DeleteFunc(list, func(row dockerContainerListRow) bool { return !matching[row.ImageID] })
	}
	slices.SortFunc(list, func(a, b dockerContainerListRow) int {
		if order := b.created.Compare(a.created); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	if size {
		s.containerListSizes(r.Context(), list, layers)
	}
	writeJSON(w, 200, list)
	return nil
}
