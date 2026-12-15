package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fitrimCall is one FITRIM a test saw.
type fitrimCall struct {
	path                  string
	start, length, minlen uint64
}

// useFitrim replaces FITRIM: each call discards per bytes (or fails with
// err), and is recorded; the reclaim's pace is the test's.
func useFitrim(t *testing.T, per uint64, err error) *[]fitrimCall {
	t.Helper()
	var mu sync.Mutex
	var calls []fitrimCall
	prev, prevRange, prevTrigger, prevGap, prevBudget, prevAuto := fitrimDisk, reclaimRange, reclaimTrigger, reclaimMinGap, reclaimBudget, cacheReclaimAuto
	fitrimDisk = func(path string, start, length, minlen uint64) (uint64, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, fitrimCall{path, start, length, minlen})
		return per, err
	}
	prevReclaim := cacheReclaim
	cacheReclaim = &reclaimer{next: map[string]uint64{}}
	t.Cleanup(func() {
		cacheReclaim.running.Lock() // a reclaim's goroutine has ended
		cacheReclaim.running.Unlock()
		fitrimDisk, reclaimRange, reclaimTrigger, reclaimMinGap, reclaimBudget, cacheReclaimAuto = prev, prevRange, prevTrigger, prevGap, prevBudget, prevAuto
		cacheReclaim = prevReclaim
	})
	return &calls
}

// The janitor's reclaim is enabled by default (multi-queue virtio-blk) and can
// be opted out with mp.cache_reclaim=off.
func TestJanitorReclaimIsOptIn(t *testing.T) {
	for cmdline, want := range map[string]bool{
		"console=hvc0 mp.cache_reclaim=auto quiet": true,
		"console=hvc0 mp.cache_reclaim=off":        false,
		"console=hvc0 mp.cache_reclaim=0":          false,
		"console=hvc0":                             true,
		"mp.cache_reclaim=on":                      true,
	} {
		if got := cmdlineReclaimAuto(cmdline); got != want {
			t.Errorf("%q: %v (want %v)", cmdline, got, want)
		}
	}
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	calls := useFitrim(t, 1<<20, nil)
	cacheReclaimAuto = false
	cacheReclaim.noteFreed(1 << 40)
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) != 0 {
		t.Fatalf("a reclaim when opted out: %+v", *calls)
	}
}

// The janitor gives the Mac back what its passes freed, opted in: once they
// have freed reclaimTrigger, it trims the cache disk's free space after its
// pass, on its own goroutine (the pass's record says what it discarded once
// it is done), not again within reclaimMinGap, and a trim its budget cut
// short resumes where it stopped.
func TestJanitorReclaimsWhatItsPassesFreed(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{"maxAgeDays":1,"eviction":{"unitCapPct":0}}`)
	calls := useFitrim(t, 1<<20, nil)
	cacheReclaimAuto = true
	reclaimTrigger, reclaimRange = 4*mib, 8*mib

	// Too little freed yet (2 MiB, a unit past its age): no reclaim.
	r.unit("a", "npm", 2*mib, 50*time.Hour)
	r.unit("keep", "npm", 15*mib, time.Hour)
	r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	janitorReclaims.Wait()
	if len(*calls) != 0 {
		t.Fatalf("a reclaim after freeing 2 MiB: %+v", *calls)
	}
	// More: the pass's record says what the reclaim discarded.
	r.unit("b", "npm", 4*mib, 40*time.Hour)
	r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	janitorReclaims.Wait()
	if len(*calls) == 0 || (*calls)[0].path != cacheRoot || (*calls)[0].start != 0 || (*calls)[0].minlen != reclaimMinExtent {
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
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) != n {
		t.Fatal("a second reclaim within reclaimMinGap")
	}
	// Past it; a budget that ends after one range leaves the next reclaim
	// to resume at the second.
	reclaimMinGap, reclaimBudget = 0, 5*time.Millisecond
	recorder := fitrimDisk
	fitrimDisk = func(p string, start, length, minlen uint64) (uint64, error) {
		time.Sleep(10 * time.Millisecond)
		return recorder(p, start, length, minlen)
	}
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) != n+1 || cacheReclaim.resumeAt(cacheRoot) != reclaimRange {
		t.Fatalf("calls %+v, resume at %d", (*calls)[n:], cacheReclaim.resumeAt(cacheRoot))
	}
	// The unfinished trim is resumed without anything more freed.
	fitrimDisk = recorder
	reclaimBudget = time.Minute
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if (*calls)[n+1].start != reclaimRange || cacheReclaim.resumeAt(cacheRoot) != 0 {
		t.Fatalf("resumed at %d, then %d", (*calls)[n+1].start, cacheReclaim.resumeAt(cacheRoot))
	}
}

func TestJanitorReclaimYieldsUnderIOPressure(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{"eviction":{"unitCapPct":0}}`)
	calls := useFitrim(t, 1<<20, nil)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	prevYield := reclaimShouldYield
	t.Cleanup(func() { reclaimShouldYield = prevYield })

	cacheReclaimAuto = true
	reclaimTrigger, reclaimRange, reclaimMinGap, reclaimBudget = 1, 8*mib, 0, time.Minute
	cacheReclaim.noteFreed(1 << 20)

	// Already busy: does not start and does not consume reclaimMinGap.
	busy := true
	reclaimShouldYield = func(*dockerEngine) bool { return busy }
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) != 0 {
		t.Fatalf("reclaim started under IO pressure: %+v", *calls)
	}

	// Starts idle, then turns busy after the first 8 MiB range -> pauses cleanly and saves cursor.
	busy = false
	recorder := fitrimDisk
	fitrimDisk = func(p string, start, length, minlen uint64) (uint64, error) {
		n, err := recorder(p, start, length, minlen)
		busy = true
		return n, err
	}
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) != 1 || cacheReclaim.resumeAt(cacheRoot) != reclaimRange {
		t.Fatalf("expected 1 range before yielding, got calls=%+v resumeAt=%d", *calls, cacheReclaim.resumeAt(cacheRoot))
	}

	// Pressure clears: resumes at reclaimRange and completes the disk.
	busy = false
	fitrimDisk = recorder
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
	if len(*calls) < 2 || (*calls)[1].start != reclaimRange || cacheReclaim.resumeAt(cacheRoot) != 0 {
		t.Fatalf("expected resume from %d to complete, got calls=%+v resumeAt=%d", reclaimRange, *calls, cacheReclaim.resumeAt(cacheRoot))
	}
}

// A reclaim never holds a pressure pass back: while one is under way the
// janitor's pass still runs and frees space; and none starts while the disk
// is under its floor.
func TestAPressurePassRunsWhileAReclaimDoes(t *testing.T) {
	r := newLiveRig(t, 64*mib, 8*mib, `{"eviction":{"unitCapPct":0}}`)
	useFitrim(t, 0, nil)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	cacheReclaimAuto = true
	reclaimTrigger = 1
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	fitrimDisk = func(string, uint64, uint64, uint64) (uint64, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return 0, nil
	}
	cacheReclaim.noteFreed(1)
	r.eng.janitorReclaim(context.Background(), nil)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the reclaim did not start")
	}
	// The disk falls under its floor: a pressure pass runs meanwhile.
	r.unit("filler", "npm", 60*mib, 30*time.Hour)
	done := make(chan janitorOutcome, 1)
	go func() { done <- r.eng.runCacheJanitorPass(context.Background(), janitorTriggerPressure) }()
	select {
	case out := <-done:
		if !out.ran || out.units == 0 {
			t.Fatalf("pressure pass %+v", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pressure pass waited for the reclaim")
	}
	close(release)
	janitorReclaims.Wait()
	// Under the floor no reclaim starts.
	r.unit("filler2", "npm", 60*mib, time.Minute)
	if !cacheDiskLow(r.eng.cachePolicy.get()) {
		t.Fatal("the disk is not under its floor")
	}
	fitrimDisk = func(string, uint64, uint64, uint64) (uint64, error) {
		t.Error("a reclaim under the floor")
		return 0, nil
	}
	reclaimMinGap = 0
	cacheReclaim.noteFreed(1 << 30)
	r.eng.janitorReclaim(context.Background(), nil)
	janitorReclaims.Wait()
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
	fitrimDisk = func(string, uint64, uint64, uint64) (uint64, error) { return 0, unix.EOPNOTSUPP }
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

// The real ioctl, as root, on an ext4 filesystem the test makes and
// loop-mounts: a loop device passes discards to its file (punching holes),
// so FITRIM is supported wherever the test can run, whatever the disk under
// the test's temporary directory takes. Freshly mounted, ext4 has trimmed
// nothing yet, so the range's free space is all discarded. It skips without
// root, mkfs.ext4 or a loop mount, except where MICROPOD_REQUIRE_OVERLAY is
// set (CI's guest-go job), where it fails instead.
func TestFitrimOnARealFilesystem(t *testing.T) {
	unavailable := func(format string, args ...any) {
		t.Helper()
		if os.Getenv("MICROPOD_REQUIRE_OVERLAY") != "" {
			t.Fatalf("MICROPOD_REQUIRE_OVERLAY is set, but "+format, args...)
		}
		t.Skipf(format, args...)
	}
	if os.Geteuid() != 0 {
		unavailable("not root")
	}
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		unavailable("no mkfs.ext4: %v", err)
	}
	dir := t.TempDir()
	image, mnt := filepath.Join(dir, "fs.img"), filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(image)
	if err == nil {
		err = errors.Join(f.Truncate(64<<20), f.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkfs, "-q", "-F", image).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	if out, err := exec.Command("mount", "-o", "loop", image, mnt).CombinedOutput(); err != nil {
		unavailable("no loop mount: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
			t.Errorf("umount: %v: %s", err, out)
		}
	})
	n, err := fitrimDisk(mnt, 0, 64<<20, 0)
	if err != nil {
		t.Fatalf("FITRIM: %v", err)
	}
	if n == 0 {
		t.Fatal("FITRIM of a freshly mounted filesystem's first 64 MiB discarded nothing")
	}
	t.Logf("FITRIM of the first 64 MiB discarded %d bytes", n)
}

func TestJanitorOSDiskReclaimAfterYieldAndPeriodic(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	calls := useFitrim(t, 1<<20, nil)
	prevOS := osDiskReclaim
	prevYield := reclaimShouldYield
	prevRoot := osDiskReclaimPath
	prevPeriodic := osDiskReclaimPeriodicGap
	prevMinFree := osDiskReclaimMinFree
	osDiskReclaim = &reclaimer{next: map[string]uint64{}}
	osDiskReclaimPath = t.TempDir()
	cacheReclaimAuto = true
	reclaimMinGap = 0
	t.Cleanup(func() {
		janitorReclaims.Wait()
		osDiskReclaim = prevOS
		reclaimShouldYield = prevYield
		osDiskReclaimPath = prevRoot
		osDiskReclaimPeriodicGap = prevPeriodic
		osDiskReclaimMinFree = prevMinFree
	})

	// 1. Busy rig yields during noteOSDiskFreed, then janitorOSDiskReclaim
	//    picks up the queued OS-disk reclaim once idle!
	busy := true
	reclaimShouldYield = func(*dockerEngine) bool { return busy }
	r.eng.noteOSDiskFreed(osDiskReclaimTrigger)
	janitorReclaims.Wait()
	if len(*calls) != 0 {
		t.Fatalf("expected yield while busy, got %+v", *calls)
	}

	busy = false
	r.eng.janitorOSDiskReclaim(context.Background())
	janitorReclaims.Wait()
	if len(*calls) == 0 || (*calls)[0].path != osDiskReclaimPath {
		t.Fatalf("expected janitorOSDiskReclaim to trim osDiskReclaimPath %q, got %+v", osDiskReclaimPath, *calls)
	}
	afterDeletes := len(*calls)

	// 2. Periodic sweep fires once osDiskReclaimPeriodicGap elapses even with
	//    since == 0 when engineRoot has >= osDiskReclaimMinFree free space.
	osDiskReclaimPeriodicGap = 10 * time.Millisecond
	osDiskReclaimMinFree = 1
	osDiskReclaim.mu.Lock()
	osDiskReclaim.last = time.Now().Add(-time.Second)
	osDiskReclaim.mu.Unlock()
	r.eng.janitorOSDiskReclaim(context.Background())
	janitorReclaims.Wait()
	if len(*calls) <= afterDeletes {
		t.Fatalf("expected periodic OS disk reclaim, calls remained %d", len(*calls))
	}
}
