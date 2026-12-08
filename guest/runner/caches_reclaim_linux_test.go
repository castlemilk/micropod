package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fitrimCall is one FITRIM a test saw.
type fitrimCall struct {
	path          string
	start, length uint64
}

// useFitrim replaces FITRIM: each call discards per bytes (or fails with
// err), and is recorded; the reclaim's pace is the test's.
func useFitrim(t *testing.T, per uint64, err error) *[]fitrimCall {
	t.Helper()
	var mu sync.Mutex
	var calls []fitrimCall
	prev, prevRange, prevTrigger, prevGap, prevBudget := fitrimDisk, reclaimRange, reclaimTrigger, reclaimMinGap, reclaimBudget
	fitrimDisk = func(path string, start, length uint64) (uint64, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, fitrimCall{path, start, length})
		return per, err
	}
	prevReclaim := cacheReclaim
	cacheReclaim = &reclaimer{next: map[string]uint64{}}
	t.Cleanup(func() {
		fitrimDisk, reclaimRange, reclaimTrigger, reclaimMinGap, reclaimBudget = prev, prevRange, prevTrigger, prevGap, prevBudget
		cacheReclaim = prevReclaim
	})
	return &calls
}

// The janitor gives the Mac back what its passes freed: once they have freed
// reclaimTrigger, it trims the cache disk's free space after its pass (and
// says so in the pass's record), not again within reclaimMinGap, and a trim
// its budget cut short resumes where it stopped.
func TestJanitorReclaimsWhatItsPassesFreed(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{"maxAgeDays":1,"eviction":{"unitCapPct":0}}`)
	calls := useFitrim(t, 1<<20, nil)
	reclaimTrigger, reclaimRange = 4*mib, 8*mib

	// Too little freed yet (2 MiB, a unit past its age): no reclaim.
	r.unit("a", "npm", 2*mib, 50*time.Hour)
	r.unit("keep", "npm", 15*mib, time.Hour)
	r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	if len(*calls) != 0 {
		t.Fatalf("a reclaim after freeing 2 MiB: %+v", *calls)
	}
	// More: the pass's record says what the reclaim discarded.
	r.unit("b", "npm", 4*mib, 40*time.Hour)
	r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	if len(*calls) == 0 || (*calls)[0].path != cacheRoot || (*calls)[0].start != 0 {
		t.Fatalf("no reclaim of the cache disk after freeing 6 MiB: %+v", *calls)
	}
	st := r.eng.janitorState(r.eng.cachePolicy.get())
	if st.Last == nil || st.Last.ReclaimedBytes != uint64(len(*calls))<<20 || st.LastReclaim == nil || st.LastReclaim.Trigger != "janitor" || !st.LastReclaim.Disks[0].Complete {
		t.Fatalf("janitor state %+v, last reclaim %+v", st.Last, st.LastReclaim)
	}
	if m := r.eng.metrics.cache.snapshot(); m["cache_reclaims"] != uint64(1) {
		t.Fatalf("cache_reclaims %v", m["cache_reclaims"])
	}
	// Not again within the gap, however much more goes.
	n := len(*calls)
	cacheReclaim.noteFreed(1 << 30)
	r.eng.janitorReclaim(context.Background())
	if len(*calls) != n {
		t.Fatal("a second reclaim within reclaimMinGap")
	}
	// Past it, from the poll; a budget that ends after one range leaves the
	// next reclaim to resume at the second.
	reclaimMinGap, reclaimBudget = 0, 5*time.Millisecond
	recorder := fitrimDisk
	fitrimDisk = func(p string, start, length uint64) (uint64, error) {
		time.Sleep(10 * time.Millisecond)
		return recorder(p, start, length)
	}
	r.eng.janitorReclaim(context.Background())
	if len(*calls) != n+1 || cacheReclaim.resumeAt(cacheRoot) != reclaimRange {
		t.Fatalf("calls %+v, resume at %d", (*calls)[n:], cacheReclaim.resumeAt(cacheRoot))
	}
	// The unfinished trim is resumed without anything more freed.
	fitrimDisk = recorder
	reclaimBudget = time.Minute
	r.eng.janitorReclaim(context.Background())
	if (*calls)[n+1].start != reclaimRange || cacheReclaim.resumeAt(cacheRoot) != 0 {
		t.Fatalf("resumed at %d, then %d", (*calls)[n+1].start, cacheReclaim.resumeAt(cacheRoot))
	}
}

// POST /micropod/caches/reclaim: the cache disk, and the OS disk with
// system; one at a time; unknown keys refused; a filesystem without discard
// said so.
func TestReclaimRoute(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	calls := useFitrim(t, 3<<20, nil)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		_, err := cachePressureRoutes(r.eng, rr, httptest.NewRequest(http.MethodPost, "/micropod/caches/reclaim", strings.NewReader(body)), "POST", "micropod/caches/reclaim")
		if err != nil {
			rr.Code = 500
			if ae, ok := err.(apiError); ok {
				rr.Code = ae.code
			}
			rr.Body.WriteString(err.Error())
		}
		return rr
	}
	rr := post(`{"system":true}`)
	var res cacheReclaimResult
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || rr.Code != 200 {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if len(res.Disks) != 2 || res.Disks[0].Disk != "cache" || res.Disks[1].Disk != "system" || res.Disks[1].Path != engineRoot || res.DiscardedBytes == 0 {
		t.Fatalf("answer %+v (calls %+v)", res, *calls)
	}
	if st := r.eng.janitorState(r.eng.cachePolicy.get()); st.LastReclaim == nil || st.LastReclaim.Trigger != "request" {
		t.Fatalf("last reclaim %+v", st.LastReclaim)
	}
	if rr := post(`{"systems":true}`); rr.Code != 400 {
		t.Fatalf("unknown key: %d %s", rr.Code, rr.Body)
	}
	cacheReclaim.running.Lock()
	rr = post(`{}`)
	cacheReclaim.running.Unlock()
	if rr.Code != http.StatusConflict {
		t.Fatalf("while another runs: %d %s", rr.Code, rr.Body)
	}
	fitrimDisk = func(string, uint64, uint64) (uint64, error) { return 0, unix.EOPNOTSUPP }
	rr = post(``)
	res = cacheReclaimResult{}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || len(res.Disks) != 1 || !res.Disks[0].Unsupported {
		t.Fatalf("no discard: %d %s", rr.Code, rr.Body)
	}
	found := false
	for _, f := range cacheFeatures {
		found = found || f == "cache-reclaim"
	}
	if !found {
		t.Fatalf("features %v", cacheFeatures)
	}
}

// The real ioctl on the test's own filesystem: a range of it, as root. A
// filesystem or disk without discard skips.
func TestFitrimOnARealFilesystem(t *testing.T) {
	useFence(t, "boot-a")
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	n, err := fitrimDisk(cacheRoot, 0, 64<<20)
	if err == unix.EOPNOTSUPP || err == unix.ENOTTY {
		t.Skipf("no discard here: %v", err)
	}
	if err != nil {
		t.Fatalf("FITRIM: %v", err)
	}
	t.Logf("FITRIM of the first 64 MiB discarded %d bytes", n)
}
