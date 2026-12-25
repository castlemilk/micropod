package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Temporary paired driver for the parent's GET /volumes and the candidate.
func TestRyukTrials(t *testing.T) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("ryuk-env %s %s %s %d %d\n", runtime.Version(), unix.ByteSliceToString(u.Release[:]), runtime.GOARCH, runtime.NumCPU(), unix.Getpagesize())
	cpu := func() int64 {
		var usage unix.Rusage
		if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
			t.Fatal(err)
		}
		return usage.Utime.Nano() + usage.Stime.Nano()
	}
	for _, tc := range []struct{ n, batch int }{
		{1, 64}, {32, 24}, {256, 10},
	} {
		api := ryukVolumeFixture(t, tc.n)
		run := func(arm int) *httptest.ResponseRecorder {
			fn := api.serveOriginal
			if arm == 1 {
				fn = api.ServeHTTP
			}
			w := httptest.NewRecorder()
			fn(w, httptest.NewRequest(http.MethodGet, "/v1.47/volumes", nil))
			if w.Code != http.StatusOK {
				t.Fatal("unexpected response", w.Code)
			}
			return w
		}
		a, b := run(0), run(1)
		var resp struct{ Volumes []volumeInfo }
		if a.Code != 200 || b.Code != 200 || !bytes.Equal(a.Body.Bytes(), b.Body.Bytes()) ||
			json.Unmarshal(b.Body.Bytes(), &resp) != nil || len(resp.Volumes) != 1 || resp.Volumes[0].Name != "data-000" {
			t.Fatal("handler mismatch", tc.n)
		}
		var durations [2][]int64
		for arm := range 2 {
			durations[arm] = make([]int64, 0, 24*tc.batch)
			allocs := testing.AllocsPerRun(24, func() { run(arm) })
			fmt.Printf("ryuk-alloc %d %d %d %.0f %d\n", tc.n, 8, arm, allocs, a.Body.Len())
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
				fmt.Printf("ryuk-pair %d %d %d %d %d %d %d\n", tc.n, 8, round, arm, tc.batch, elapsed, used)
			}
		}
		for arm, ns := range durations {
			slices.Sort(ns)
			n := len(ns)
			fmt.Printf("ryuk-dist %d %d %d %d %d %d %d\n", tc.n, 8, arm, n, (ns[n/2-1]+ns[n/2])/2, ns[(95*n-1)/100], ns[(99*n-1)/100])
		}
		if tc.n == 256 {
			for arm := range 2 {
				profileList(t, arm, func() error {
					if w := run(arm); w.Code != 200 {
						return fmt.Errorf("status %d", w.Code)
					}
					return nil
				})
			}
		}
	}
}

func (s *dockerEngine) seesOriginalLocked(viewer string, v volumeInfo) bool {
	if viewer == "" || v.createdBy == viewer {
		return true
	}
	owner := s.containers[viewer]
	if owner == nil {
		return false
	}
	mounts, _ := owner.Config.mounts()
	return slices.ContainsFunc(mounts, func(m dockerMount) bool { return m.Type == "volume" && m.Source == v.Name && m.subpath() == "" })
}

func (s *dockerEngine) volumesOriginal(w http.ResponseWriter, r *http.Request, path string) error {
	if path == "" && r.Method == "GET" {
		filters, err := dockerFilters(r.URL.Query().Get("filters"), "label", "name", "driver", "dangling")
		if err != nil {
			return err
		}
		names := compileDockerNameFilter(filters["name"])
		viewer := viewerOf(r.Context())
		// Snapshot container references and read directory/volume metadata off s.mu
		// so disk I/O never stalls concurrent container starts or execs.
		var refs map[string]int
		if len(filters["dangling"]) > 0 {
			s.mu.RLock()
			refs = s.volumeRefsLocked("")
			s.mu.RUnlock()
		}
		volNames, err := allVolumeNames()
		if err != nil {
			return err
		}
		hasNameFilter := len(filters["name"]) > 0
		candidates := make([]volumeInfo, 0, len(volNames))
		for _, vname := range volNames {
			if hasNameFilter && !names.matches(vname) {
				continue
			}
			v, inspectErr := inspectVolumeDirEntry(vname)
			if inspectErr != nil {
				if os.IsNotExist(inspectErr) {
					forgetVolume(vname)
					continue
				}
				return inspectErr
			}
			candidates = append(candidates, v)
		}
		list := make([]volumeInfo, 0, len(candidates))
		s.mu.RLock()
		for _, v := range candidates {
			if !s.seesOriginalLocked(viewer, v) {
				continue
			}
			match := matchesLabels(v.Labels, filters["label"])
			for k, values := range filters {
				if k == "label" || len(values) == 0 {
					continue
				}
				ok := k == "name" && names.matches(v.Name)
				for _, value := range values {
					ok = ok || k == "driver" && v.Driver == value || k == "dangling" && truth(value) != (refs[v.Name] > 0)
				}
				match = match && ok
			}
			if match {
				list = append(list, v)
			}
		}
		s.mu.RUnlock()
		writeJSON(w, 200, map[string]any{"Volumes": list, "Warnings": []string{}})
		return nil
	}
	panic("unexpected trial path")
}

func (p *cleanupAPI) serveOriginal(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p.engine.metrics.reaper.requestsTotal.Add(1)
	rec := &statusRecorder{ResponseWriter: w}
	var errMsg string
	// A request on this socket comes from inside the Ryuk container: the
	// engine never treats it as the host's (cacheOrigin), and nothing it
	// could create would be more trusted than that container.
	r = r.WithContext(withCacheOrigin(r.Context(), cacheOrigin{creator: p.owner}))
	if p.family != "" {
		r = r.WithContext(withViewer(r.Context(), p.family))
	}
	err := p.handleOriginal(rec, r)
	dur := time.Since(start)
	if err != nil {
		code := 500
		var api apiError
		if errors.As(err, &api) {
			code = api.code
		}
		if code == 403 {
			p.engine.metrics.reaper.reapDenied.Add(1)
		}
		errMsg = err.Error()
		writeJSON(rec, code, map[string]string{"message": errMsg})
	}
	if r.Method == http.MethodDelete {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasPrefix(path, "v1.") {
			_, path, _ = strings.Cut(path, "/")
		}
		kind, _, _ := strings.Cut(path, "/")
		p.engine.metrics.reaper.recordDelete(kind, dur, err)
	}
	p.engine.metrics.api.recordHTTP("ryuk_reaper", r.Method, r.URL.Path, rec.status, start, dur, errMsg)
}
func (p *cleanupAPI) handleOriginal(w http.ResponseWriter, r *http.Request) error {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(path, "v1.") {
		v, rest, _ := strings.Cut(path, "/")
		minor, err := strconv.Atoi(strings.TrimPrefix(v, "v1."))
		if err != nil || minor < 44 || minor > 47 {
			return fail(400, "unsupported cleanup API version")
		}
		path = rest
	}
	if (path == "_ping" || path == "version") && (r.Method == "GET" || r.Method == "HEAD") {
		return p.engine.dispatch(w, r)
	}
	if r.Method == "GET" {
		switch path {
		case "containers/json", "volumes", "networks":
			filters, err := dockerFilters(r.URL.Query().Get("filters"), "label")
			if err != nil {
				return err
			}
			if filters == nil {
				filters = map[string][]string{}
			}
			filters["label"] = append(filters["label"], tcSession+"="+p.session, tcReap+"=true")
			b, err := json.Marshal(filters)
			if err != nil {
				return err
			}
			q := r.URL.Query()
			q.Set("filters", string(b))
			r.URL.RawQuery = q.Encode()
			switch path {
			case "volumes":
				return p.engine.volumesOriginal(w, r, "")
			case "networks":
				return p.engine.networks(w, r, "")
			default:
				return p.engine.list(w, r)
			}
		case "images/json":
			// Both built-in networks and all image layers are owned by the worker.
			writeJSON(w, 200, []any{})
			return nil
		}
	}
	if r.Method == "DELETE" {
		kind, key, _ := strings.Cut(path, "/")
		switch kind {
		case "containers":
			if len(key) != 64 || key == p.owner {
				return fail(404, "unknown session container")
			}
			if _, err := hex.DecodeString(key); err != nil {
				return fail(404, "unknown session container")
			}
			p.engine.mu.Lock()
			c := p.engine.containers[key]
			// Never the delegated socket's owner itself: that socket does
			// not remove it (refuseOwnerSelf), nor does a reaper made there.
			owned := c != nil && p.owns(c.Config.Labels) && seesContainer(p.family, c) && (p.family == "" || c.ID != p.family)
			p.engine.mu.Unlock()
			if !owned {
				return fail(404, "unknown session container")
			}
			return p.engine.containerLifecycle(w, r, c, "")
		case "networks":
			return p.engine.deleteNetworkCtx(r.Context(), w, key, func(n *workerNetwork) bool {
				return n.ID == key && p.owns(n.Labels) && (p.family == "" || n.CreatedBy == p.family)
			})
		case "volumes":
			if !dockerName.MatchString(key) {
				return fail(404, "unknown session volume")
			}
			if _, shared := sharedCachePath(key); shared {
				return fail(404, "unknown session volume")
			}
			p.engine.mu.Lock()
			v, err := inspectVolume(key)
			removal := p.engine.volumeRemovalLocked()
			if err == nil && p.owns(v.Labels) && (p.family == "" || v.createdBy == p.family) {
				err = removal.remove(key)
			} else if err == nil || errors.Is(err, os.ErrNotExist) {
				err = fail(404, "unknown session volume")
			}
			p.engine.mu.Unlock()
			// Durable before the answer, as DELETE /volumes/NAME is.
			if err := errors.Join(err, removal.commit(true), removal.dataErr()); err != nil {
				return err
			}
		default:
			return fail(403, "session cleanup operation unavailable")
		}
		w.WriteHeader(204)
		return nil
	}
	return fail(403, "session cleanup operation unavailable")
}
