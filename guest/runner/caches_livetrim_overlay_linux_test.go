package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Live trim under real overlayfs views (caches_livetrim_linux.go): what a go
// command in a view sees when the trim takes an entry it uses. These need
// root, a kernel whose overlayfs has metacopy, index, redirect_dir and xino
// (the guest's defaults, given here as options) and the right to drop the
// dentry cache. They skip without, except where MICROPOD_REQUIRE_OVERLAY is
// set (CI's guest-go job), where a missing feature fails them.

// guestOverlayFeatures are the guest kernel's overlay defaults
// (/sys/module/overlay/parameters: metacopy=Y, index=Y, redirect_dir=Y,
// xino_auto=Y), as options for a host kernel with other defaults.
const guestOverlayFeatures = "metacopy=on,index=on,redirect_dir=on,xino=auto"

// requireGuestOverlay makes the test's views real overlays with the guest's
// features, mounted as the engine mounts them (volatile), and checks the
// dentry cache can be dropped.
func requireGuestOverlay(t *testing.T) {
	t.Helper()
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
	base := t.TempDir()
	for _, d := range []string{"l", "u", "w", "m"} {
		if err := os.Mkdir(filepath.Join(base, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,%s,volatile", filepath.Join(base, "l"), filepath.Join(base, "u"), filepath.Join(base, "w"), guestOverlayFeatures)
	if err := unix.Mount("overlay", filepath.Join(base, "m"), "overlay", 0, opts); err != nil {
		unavailable("no overlayfs with %s here: %v", guestOverlayFeatures, err)
	}
	unix.Unmount(filepath.Join(base, "m"), unix.MNT_DETACH)
	f, err := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0)
	if err != nil {
		unavailable("cannot drop the dentry cache: %v", err)
	}
	f.Close()
	prev := cacheViewFeatureOptions
	cacheViewFeatureOptions = guestOverlayFeatures
	t.Cleanup(func() { cacheViewFeatureOptions = prev })
	// The view path is off in the engine; these tests guard it.
	useLiveTrimUnderViews(t)
}

// overlayCase is one view kind over a store with three old entries.
type overlayCase struct {
	name string
	// open makes the view as a container's start does, and returns its
	// merged directory.
	open func(t *testing.T, r *liveRig, scope string) (cacheAttachment, string)
}

var overlayCases = []overlayCase{
	{"reader", func(t *testing.T, r *liveRig, scope string) (cacheAttachment, string) {
		plan := untrustedGoPlan(t, scope)
		a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "c0ffee0reader", "shim"))
		return a, viewMerged(t, a)
	}},
	{"writer", func(t *testing.T, r *liveRig, scope string) (cacheAttachment, string) {
		// A trusted writer's view: the sealed store's generation above its
		// own store, its upper on the cache disk.
		if err := os.MkdirAll(sealedMetaDir(), 0700); err != nil {
			t.Fatal(err)
		}
		publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
		plan := goPlan(t, scope)
		plan.views = cacheViewSettings{sealed: true, trimStamp: true}
		a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "c0ffee0writer", "shim"))
		if a.goView == nil || !a.goView.Writer {
			t.Fatalf("no writer view: %+v", a.goView)
		}
		return a, viewMerged(t, a)
	}},
}

func viewMerged(t *testing.T, a cacheAttachment) string {
	t.Helper()
	if a.goView == nil || a.goView.merged == "" {
		t.Fatalf("no Go build-cache view: %+v %v", a.goView, a.skipped)
	}
	return a.goView.merged
}

// readThrough opens the entry at rel in the view and reads it, as Go's link
// does.
func readThrough(merged, rel string) error {
	b, err := os.ReadFile(filepath.Join(merged, rel))
	if err == nil && len(b) == 0 {
		return errors.New("empty")
	}
	return err
}

// A view copies an entry up (Go refreshing its mtime: a metadata-only copy)
// while a live trim takes it, and looks up another before the trim and
// touches it after. With the guards, the first is put back and reads as
// before, the second is a miss (ENOENT), and nothing reads as EIO once the
// dentries are gone. Without them (the negative control: unlink right after
// the last look, no dentry drop) both read as EIO for the rest of the view's
// life: what the guards prevent.
func TestLiveTrimUnderARealViewNeverLeavesAMetacopyWithoutData(t *testing.T) {
	for _, vc := range overlayCases {
		for _, guarded := range []bool{true, false} {
			name := vc.name + "/guarded"
			if !guarded {
				name = vc.name + "/unguarded"
			}
			t.Run(name, func(t *testing.T) {
				r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
				requireGuestOverlay(t)
				dropDentryCaches = realDropDentryCaches
				prevSafe := liveTrimSafeRemoval
				liveTrimSafeRemoval = guarded
				t.Cleanup(func() { liveTrimSafeRemoval = prevSafe })

				scope := "ov" + vc.name
				copied := r.entry(scope, 1, 8192, 30*time.Hour)  // copied up during the trim
				touched := r.entry(scope, 2, 8192, 30*time.Hour) // looked up before, touched after
				cold := r.entry(scope, 3, 8192, 30*time.Hour)    // nobody's
				if err := touchUsed(scope, "gobuild"); err != nil {
					t.Fatal(err)
				}
				rel := func(p string) string { return filepath.Join(filepath.Base(filepath.Dir(p)), filepath.Base(p)) }
				a, merged := vc.open(t, r, scope)
				t.Cleanup(func() { a.close() })
				if g := liveTrimGateFor(r.eng.cachePolicy.get(), scope, "gobuild"); !g.OK || g.Views != 1 {
					t.Fatalf("gate with the view: %+v", g)
				}

				// A go command has the first entry open (its dentry pinned)
				// and has looked the second up (its dentry cached).
				pinned, err := os.Open(filepath.Join(merged, rel(copied)))
				if err != nil {
					t.Fatal(err)
				}
				defer pinned.Close()
				if _, err := os.Stat(filepath.Join(merged, rel(touched))); err != nil {
					t.Fatal(err)
				}
				// While the trim takes the first, Go marks it used.
				var touchErr error
				liveTrimBeforeRemoval = func(names []string) {
					for _, n := range names {
						if n == filepath.Base(copied) {
							now := time.Now()
							touchErr = os.Chtimes(filepath.Join(merged, rel(copied)), now, now)
						}
					}
				}
				t.Cleanup(func() { liveTrimBeforeRemoval = nil })

				res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
				if err != nil {
					t.Fatal(err)
				}
				liveTrimBeforeRemoval = nil
				if touchErr != nil {
					t.Fatalf("Go's touch of an entry it holds open during the trim: %v", touchErr)
				}
				if isMeta := isMetacopy(int(mustOpen(t, filepath.Join(a.goView.upper, filepath.Base(filepath.Dir(copied)))).Fd()), filepath.Base(copied)); !isMeta {
					t.Fatalf("the touch made no metadata-only copy-up in the view's upper")
				}
				// Afterwards Go marks the second used (its dentry from before).
				now := time.Now()
				touchAfter := os.Chtimes(filepath.Join(merged, rel(touched)), now, now)
				pinned.Close()
				if err := realDropDentryCaches(); err != nil {
					t.Fatal(err)
				}
				copiedRead := readThrough(merged, rel(copied))
				touchedRead := readThrough(merged, rel(touched))
				coldRead := readThrough(merged, rel(cold))
				t.Logf("%s: actions %+v; touch after the trim: %v; reads: copied %v, touched %v, cold %v", name, res.Actions, touchAfter, copiedRead, touchedRead, coldRead)

				if !guarded {
					// The negative control: the bug the guards prevent.
					if !errors.Is(copiedRead, unix.EIO) {
						t.Errorf("unguarded: the entry copied up as it went reads %v, want EIO (metacopy with no lower data)", copiedRead)
					}
					if touchAfter != nil || !errors.Is(touchedRead, unix.EIO) {
						t.Errorf("unguarded: a touch through a dentry from before the trim: %v, then reads %v; want it to copy up and read EIO", touchAfter, touchedRead)
					}
					return
				}
				if copiedRead != nil || !exists(copied) {
					t.Errorf("the entry the view copied up during the trim reads %v (kept in the store: %v), want it put back and readable", copiedRead, exists(copied))
				}
				if !errors.Is(touchAfter, unix.ENOENT) || !errors.Is(touchedRead, unix.ENOENT) || exists(touched) {
					t.Errorf("the entry looked up before the trim: touch %v, read %v, want a miss (ENOENT) and gone from the store", touchAfter, touchedRead)
				}
				if !errors.Is(coldRead, unix.ENOENT) || exists(cold) {
					t.Errorf("the cold entry: read %v, in the store %v; want it gone", coldRead, exists(cold))
				}
				m := r.eng.metrics.cache.snapshot()
				if m["cache_live_trim_restored"] != uint64(1) || m["cache_live_trim_orphans"] != uint64(0) || m["cache_live_trim_drops"] == uint64(0) {
					t.Errorf("guards' counters: restored %v orphans %v drops %v", m["cache_live_trim_restored"], m["cache_live_trim_orphans"], m["cache_live_trim_drops"])
				}
				if entries, _ := os.ReadDir(liveTrimQuarantineDir()); len(entries) != 0 {
					t.Errorf("the quarantine holds %d pass(es) after the trim", len(entries))
				}
			})
		}
	}
}

// realDropDentryCaches is the engine's own drop, which newLiveRig replaces.
var realDropDentryCaches = dropDentryCaches

func mustOpen(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := openDirNoFollowPath(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// A reader's view that exits gives the store the mtimes of what it copied up
// (Go's touch), so "unused for the idle age" holds for entries only readers
// use; never newer than now, and nothing else of the store changes.
func TestReaderViewExitCopiesItsUseIntoTheStore(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	requireGuestOverlay(t)
	used := r.entry("rx", 1, 4096, 30*time.Hour)
	unused := r.entry("rx", 2, 4096, 30*time.Hour)
	if err := touchUsed("rx", "gobuild"); err != nil {
		t.Fatal(err)
	}
	plan := untrustedGoPlan(t, "rx")
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "c0ffee0reader", "shim"))
	merged := viewMerged(t, a)
	rel := filepath.Join(filepath.Base(filepath.Dir(used)), filepath.Base(used))
	now := time.Now()
	if err := os.Chtimes(filepath.Join(merged, rel), now, now); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(used); time.Since(st.ModTime()) < 29*time.Hour {
		t.Fatalf("the touch reached the store through the view")
	}
	v := a.closeGoView(nil)
	a.close()
	if v == nil || v.UsedCopied == nil || *v.UsedCopied != 1 {
		t.Fatalf("closed view %+v", v)
	}
	if st, _ := os.Stat(used); time.Since(st.ModTime()) > time.Minute || st.ModTime().After(time.Now()) {
		t.Fatalf("the store's entry the reader used has mtime %s", st.ModTime())
	}
	if st, _ := os.Stat(unused); time.Since(st.ModTime()) < 29*time.Hour {
		t.Fatalf("an entry the reader did not use was touched: %s", st.ModTime())
	}
	if b, err := os.ReadFile(used); err != nil || len(b) != 4096 {
		t.Fatalf("the store's entry: %d bytes, %v", len(b), err)
	}
	if strings.Contains(fmt.Sprint(v.Harvest), "error") {
		t.Fatalf("harvest %q", v.Harvest)
	}
}
