package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Giving freed space back to the Mac. The machine's disks are sparse files on
// the Mac, and a block the guest frees stays allocated there until the guest
// discards it: the VMM's virtio-blk device offers discard on every writable
// disk (vmm-virtio VIRTIO_BLK_F_DISCARD) and punches each discarded range out
// of the file (fcntl F_PUNCHHOLE, whole 4 KiB blocks only, so never more than
// the guest asked). The guest mounts its filesystems without online discard,
// so only FITRIM discards, and ext4 discards nothing but blocks it holds free.
// Guest init trims every disk while the machine is idle (mp.idle_trim), which
// a busy CI rig rarely is: after a prune that freed 60 GiB, a rig's cache disk
// file stayed 88.6 GiB allocated with 28 GiB in use, and its console showed no
// completed idle-trim pass for that boot. So an owner can ask for one (POST
// /micropod/caches/reclaim: micropod cache reclaim), of the OS disk too, and,
// opted in with the kernel argument mp.cache_reclaim=auto (machine.json
// kernelArguments), the janitor trims the cache disk itself once passes have
// freed reclaimTrigger bytes: at most every reclaimMinGap, for at most
// reclaimBudget, on a goroutine of its own outside every lock, in the idle
// I/O class, never while the disk is under its floor (a pressure pass then
// comes first). It is off by default: the VMM's one block worker punches each
// discard synchronously (up to 16 x 32 MiB a request) and the guest's I/O
// class does not order how the device serves requests, so what a reclaim
// does to other I/O's p99 latency on a busy rig is to be measured before it
// is on by default.

// The janitor's reclaim (tests shorten them).
var (
	// reclaimTrigger is how much the passes since the last reclaim must have
	// freed before the janitor runs one.
	reclaimTrigger uint64 = 1 << 30
	// reclaimMinGap is the least time between two reclaims the janitor
	// starts.
	reclaimMinGap = 10 * time.Minute
	// reclaimBudget bounds one reclaim of the janitor's: a disk not done by
	// then is resumed where it stopped next time.
	reclaimBudget = 30 * time.Second
	// reclaimRange is how much of a filesystem one FITRIM covers: a pass
	// checks its time and its context between ranges, and the device's one
	// worker serves other I/O between them.
	reclaimRange uint64 = 256 << 20
	// reclaimMinExtent is the default FITRIM minlen for both janitor and live
	// requested reclaims: free extents smaller than 1 MiB are left so FITRIM
	// avoids emitting tens of thousands of tiny 4 KiB F_PUNCHHOLE syscalls
	// that contend on APFS extent-tree locks and stall concurrent host fsync().
	// Callers may override via POST /micropod/caches/reclaim {"minExtentBytes"}.
	reclaimMinExtent uint64 = 1 << 20
	// reclaimYieldIOFullPct pauses background auto-FITRIM when guest IO full
	// stall avg10 reaches this percentage, avoiding disk contention with builds.
	reclaimYieldIOFullPct = 5.0
	// reclaimYieldCPUFrac pauses background auto-FITRIM when guest CPU busy
	// fraction reaches this threshold.
	reclaimYieldCPUFrac = 0.5
	// reclaimBusyPause is the cooperative pause inserted between non-empty
	// FITRIM ranges on an explicitly requested reclaim while the guest is busy
	// (reclaimShouldYield), giving concurrent host fsync() calls clean APFS
	// extent-tree windows without slowing down idle reclaims.
	reclaimBusyPause = 15 * time.Millisecond
	// reclaimShouldYield reports whether background FITRIM should pause and
	// resume on a later pass (tests may replace it).
	reclaimShouldYield = defaultReclaimShouldYield
)

func defaultReclaimShouldYield(s *dockerEngine) bool {
	if s == nil {
		return false
	}
	k := s.capacity.latest()
	if p, ok := k.psi["io"]; ok && p.Full.Avg10 >= reclaimYieldIOFullPct {
		return true
	}
	if k.cpus > 0 && k.cpuBusyFraction >= reclaimYieldCPUFrac {
		return true
	}
	return false
}

// cacheReclaimAuto is whether the janitor automatically runs bounded FITRIM
// after freeing reclaimTrigger bytes. Enabled by default now that VirtioBlk
// uses 4 parallel I/O queues (BLK_DEFAULT_QUEUES = 4) and bounded 1 MiB minlen
// extents; pass mp.cache_reclaim=off on the kernel cmdline to opt out.
var cacheReclaimAuto = func() bool {
	raw, _ := os.ReadFile("/proc/cmdline")
	return cmdlineReclaimAuto(string(raw))
}()

func cmdlineReclaimAuto(cmdline string) bool {
	for _, f := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(f, "mp.cache_reclaim="); ok {
			return v != "off" && v != "0" && v != "false"
		}
	}
	return true
}

// fitrimDisk discards the free extents of at least minlen bytes in [start,
// start+length) of the filesystem mounted at path and returns the bytes
// discarded (tests replace it).
var fitrimDisk = func(path string, start, length, minlen uint64) (uint64, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	// struct fstrim_range: start, len, minlen; FITRIM is _IOWR('X', 121, it).
	r := struct{ start, len, minlen uint64 }{start, length, minlen}
	const fitrim = 0xc0185879
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fitrim, uintptr(unsafe.Pointer(&r))); errno != 0 {
		return 0, errno
	}
	return r.len, nil
}

// diskReclaim is one disk's reclaim: what FITRIM discarded (ext4's count of
// the free bytes it sent down in groups not trimmed since it was mounted or
// last freed into; the Mac frees up to that, in whole 4 KiB blocks), and
// whether it got through the whole filesystem.
type diskReclaim struct {
	Disk           string `json:"disk"` // "cache" or "system"
	Path           string `json:"path"`
	DiscardedBytes uint64 `json:"discardedBytes"`
	Ranges         int    `json:"ranges"`
	DurationMs     int64  `json:"durationMs"`
	// Complete: every range was trimmed; otherwise the next reclaim resumes
	// at the first one left (its time budget or its requester ended it).
	Complete bool   `json:"complete"`
	Error    string `json:"error,omitempty"`
	// Unsupported: the filesystem or its disk takes no discards.
	Unsupported bool `json:"unsupported,omitempty"`
}

// reclaimer runs reclaims one at a time and remembers where an unfinished one
// of each disk stopped.
type reclaimer struct {
	running sync.Mutex // held by the reclaim under way
	// runMutex, when set, shares a single VM-wide FITRIM mutex (e.g. so
	// janitorOSDiskReclaim and POST /micropod/caches/reclaim never run
	// overlapping FITRIM ioctls on the same disk).
	runMutex func() *sync.Mutex
	mu       sync.Mutex
	next     map[string]uint64 // path -> first byte an unfinished pass left
	last     time.Time         // the janitor's last reclaim
	// since is what passes freed since the janitor's last reclaim.
	since atomic.Uint64
}

func (r *reclaimer) activeMutex() *sync.Mutex {
	if r.runMutex != nil {
		return r.runMutex()
	}
	return &r.running
}

var cacheReclaim = &reclaimer{next: map[string]uint64{}}

// noteFreed counts what a pass freed toward the janitor's next reclaim.
func (r *reclaimer) noteFreed(bytes uint64) { r.since.Add(bytes) }

// due is whether the janitor should reclaim now: passes freed reclaimTrigger
// since its last reclaim, or that one stopped before the end of the cache
// disk, and reclaimMinGap has passed.
func (r *reclaimer) due(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, unfinished := r.next[cacheRoot]
	return (r.since.Load() >= reclaimTrigger || unfinished) && (r.last.IsZero() || now.Sub(r.last) >= reclaimMinGap)
}

// errReclaimRunning: another reclaim is under way.
var errReclaimRunning = errors.New("a reclaim is running")

// reclaim trims each named filesystem in turn, range by range, from where an
// unfinished pass of it stopped, until done, budget runs out or ctx ends. It
// holds no lock of the stores and runs in the idle I/O class (its discards
// wait for every other request to the disk). janitor marks the janitor's own
// run (it restarts the count of what passes freed).
func (r *reclaimer) reclaim(ctx context.Context, disks []diskReclaim, budget time.Duration, janitor bool) ([]diskReclaim, error) {
	return r.reclaimWithMinExtent(ctx, disks, budget, janitor, reclaimMinExtent, nil)
}

func (r *reclaimer) reclaimWithYield(ctx context.Context, disks []diskReclaim, budget time.Duration, janitor bool, shouldYield func() bool) ([]diskReclaim, error) {
	return r.reclaimWithMinExtent(ctx, disks, budget, janitor, reclaimMinExtent, shouldYield)
}

func (r *reclaimer) reclaimWithMinExtent(ctx context.Context, disks []diskReclaim, budget time.Duration, janitor bool, minlen uint64, shouldYield func() bool) ([]diskReclaim, error) {
	return r.reclaimWithOptions(ctx, disks, budget, janitor, minlen, shouldYield, nil)
}

func (r *reclaimer) reclaimWithOptions(ctx context.Context, disks []diskReclaim, budget time.Duration, janitor bool, minlen uint64, shouldYield func() bool, busyPause func() time.Duration) ([]diskReclaim, error) {
	lock := r.activeMutex()
	if !lock.TryLock() {
		return nil, errReclaimRunning
	}
	defer lock.Unlock()
	if janitor {
		r.mu.Lock()
		r.since.Store(0)
		r.last = time.Now()
		r.mu.Unlock()
	}
	deadline := time.Now().Add(budget)
	out := make([]diskReclaim, len(disks))
	withIdleIO(func() {
		for i, d := range disks {
			out[i] = r.trimDisk(ctx, d, deadline, minlen, shouldYield, busyPause)
		}
	})
	return out, nil
}

func (r *reclaimer) resumeAt(path string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next[path]
}

func (r *reclaimer) stoppedAt(path string, pos uint64, done bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if done {
		delete(r.next, path)
	} else {
		r.next[path] = pos
	}
}

func (r *reclaimer) trimDisk(ctx context.Context, d diskReclaim, deadline time.Time, minlen uint64, shouldYield func() bool, busyPause func() time.Duration) (out diskReclaim) {
	began := time.Now()
	defer func() { out.DurationMs = time.Since(began).Milliseconds() }()
	total, _, ok := statfsBytes(d.Path)
	if !ok {
		d.Error = "cannot read the filesystem's size"
		return d
	}
	pos := r.resumeAt(d.Path)
	if pos >= total {
		pos = 0
	}
	for {
		if ctx.Err() != nil || !time.Now().Before(deadline) || (shouldYield != nil && shouldYield()) {
			r.stoppedAt(d.Path, pos, false)
			return d
		}
		length := reclaimRange
		last := total-pos <= length
		if last {
			// The last range runs to the end of the filesystem (statfs counts
			// data blocks only; ext4 ends a range at its last block).
			length = math.MaxUint64 - pos
		}
		n, err := fitrimDisk(d.Path, pos, length, minlen)
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EROFS) {
			d.Unsupported, d.Error = true, fmt.Sprintf("the filesystem takes no discards (%v)", err)
			return d
		}
		if err != nil {
			d.Error = err.Error()
			r.stoppedAt(d.Path, pos, false)
			return d
		}
		d.DiscardedBytes += n
		d.Ranges++
		if last {
			r.stoppedAt(d.Path, 0, true)
			d.Complete = true
			return d
		}
		pos += reclaimRange
		if n > 0 && busyPause != nil {
			if pause := busyPause(); pause > 0 {
				rem := time.Until(deadline)
				if rem <= 0 {
					r.stoppedAt(d.Path, pos, false)
					return d
				}
				if pause > rem {
					pause = rem
				}
				timer := time.NewTimer(pause)
				select {
				case <-ctx.Done():
					timer.Stop()
					r.stoppedAt(d.Path, pos, false)
					return d
				case <-timer.C:
				}
			}
		}
	}
}

// janitorReclaim starts the janitor's reclaim of the cache disk, on a
// goroutine of its own, when it is opted in (cacheReclaimAuto), passes have
// freed reclaimTrigger since its last one (or that one stopped short),
// reclaimMinGap has passed and the disk is not under its floor; done, if
// given, gets what it discarded. It never waits: a pressure pass is never
// held behind a reclaim.
func (s *dockerEngine) janitorReclaim(ctx context.Context, done func(uint64)) {
	if !cacheReclaimAuto || !cacheReclaim.due(time.Now()) || cacheDiskUnavailable() != "" || cacheDiskLow(s.cachePolicy.get()) || reclaimShouldYield(s) {
		return
	}
	janitorReclaims.Add(1)
	go func() {
		defer janitorReclaims.Done()
		res, err := cacheReclaim.reclaimWithYield(ctx, []diskReclaim{{Disk: "cache", Path: cacheRoot}}, reclaimBudget, true, func() bool {
			return reclaimShouldYield(s)
		})
		if err != nil {
			return // another reclaim runs, and covers this
		}
		n := s.recordReclaim("janitor", res)
		if done != nil {
			done(n)
		}
	}()
}

// osDiskReclaim tracks cumulative bytes freed on the OS disk (engineRoot) by
// image/container/volume/build removals and prunes so bounded async FITRIM
// punches sparse holes back to APFS once >= 64 MiB is freed or periodically
// when disk.ext4 has ample free ext4 space.
var osDiskReclaim = &reclaimer{
	next:     map[string]uint64{},
	runMutex: func() *sync.Mutex { return &cacheReclaim.running },
}

const osDiskReclaimTrigger uint64 = 64 << 20

var (
	// osDiskReclaimPath is the OS-disk mount point trimmed by
	// janitorOSDiskReclaim (swapped in tests).
	osDiskReclaimPath = engineRoot
	// osDiskReclaimPeriodicGap bounds how often the janitor runs a periodic
	// OS-disk FITRIM when free ext4 space is >= osDiskReclaimMinFree even if
	// no single bulk prune crossed osDiskReclaimTrigger.
	osDiskReclaimPeriodicGap = 30 * time.Minute
	osDiskReclaimMinFree     = uint64(2 << 30)
)

// noteOSDiskFreed records bytes reclaimed on engineRoot (disk.ext4) and
// schedules a non-blocking, idle-priority bounded FITRIM (1 MiB minlen) once
// cumulative reclaimed bytes reach osDiskReclaimTrigger.
func (s *dockerEngine) noteOSDiskFreed(freed uint64) {
	if !cacheReclaimAuto || freed == 0 {
		return
	}
	osDiskReclaim.noteFreed(freed)
	s.janitorOSDiskReclaim(context.Background())
}

// janitorOSDiskReclaim starts a non-blocking, idle-priority bounded FITRIM of
// disk.ext4 (engineRoot) when deletions/prunes freed >= osDiskReclaimTrigger,
// a prior pass paused mid-disk, or osDiskReclaimPeriodicGap elapsed with >=
// osDiskReclaimMinFree free space on engineRoot. Yields when the guest is busy
// and resumes cleanly on the next janitor tick.
func (s *dockerEngine) janitorOSDiskReclaim(ctx context.Context) {
	if !cacheReclaimAuto || reclaimShouldYield(s) {
		return
	}
	path := osDiskReclaimPath
	now := time.Now()
	osDiskReclaim.mu.Lock()
	_, unfinished := osDiskReclaim.next[path]
	last := osDiskReclaim.last
	since := osDiskReclaim.since.Load()
	due := since >= osDiskReclaimTrigger || unfinished
	if !due && last.IsZero() {
		// Seed the periodic timer on first idle observation so periodic
		// sweeps wait osDiskReclaimPeriodicGap after boot, while explicit
		// deletions (>= osDiskReclaimTrigger) still trigger immediately.
		osDiskReclaim.last = now
		osDiskReclaim.mu.Unlock()
		return
	}
	osDiskReclaim.mu.Unlock()
	if !last.IsZero() && now.Sub(last) < reclaimMinGap {
		return
	}
	if !due && now.Sub(last) >= osDiskReclaimPeriodicGap {
		if _, free, ok := statfsBytes(path); ok && free >= osDiskReclaimMinFree {
			due = true
		}
	}
	if !due {
		return
	}
	janitorReclaims.Add(1)
	go func() {
		defer janitorReclaims.Done()
		runCtx, cancel := context.WithTimeout(ctx, reclaimBudget)
		defer cancel()
		res, err := osDiskReclaim.reclaimWithYield(runCtx, []diskReclaim{{Disk: "os", Path: path}}, reclaimBudget, true, func() bool {
			return reclaimShouldYield(s)
		})
		if err != nil {
			return
		}
		s.recordReclaim("janitor-os", res)
	}()
}

// janitorReclaims counts the janitor's reclaims under way (tests wait).
var janitorReclaims sync.WaitGroup

// recordReclaim logs a reclaim and keeps it as the janitor's latest
// (janitor.lastReclaim in GET /micropod/caches) and in the metrics.
func (s *dockerEngine) recordReclaim(trigger string, res []diskReclaim) uint64 {
	rec := cacheReclaimRecord{Unix: time.Now().Unix(), Trigger: trigger, Disks: res}
	for _, d := range res {
		rec.DiscardedBytes += d.DiscardedBytes
		if d.Error != "" {
			log.Printf("cache reclaim (%s) %s: %s", trigger, d.Path, d.Error)
		}
	}
	log.Printf("cache reclaim (%s): discarded %d bytes for the Mac to free", trigger, rec.DiscardedBytes)
	s.metrics.cache.recordReclaim(rec)
	return rec.DiscardedBytes
}

// cacheReclaimRecord is one reclaim, as janitor.lastReclaim says it.
type cacheReclaimRecord struct {
	Unix           int64         `json:"unix"`
	Trigger        string        `json:"trigger"` // janitor or request
	DiscardedBytes uint64        `json:"discardedBytes"`
	Disks          []diskReclaim `json:"disks"`
}

// recordReclaim keeps the latest reclaim and counts every one
// (cache_reclaims, cache_reclaimed_bytes).
func (m *cacheMetrics) recordReclaim(r cacheReclaimRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reclaims++
	m.reclaimedBytes += r.DiscardedBytes
	m.lastReclaim = &r
}

func (m *cacheMetrics) latestReclaim() *cacheReclaimRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastReclaim == nil {
		return nil
	}
	r := *m.lastReclaim
	return &r
}

// cacheReclaimRequest is POST /micropod/caches/reclaim's body: system also
// trims the OS disk; budgetSeconds bounds it (default and most: the policy's
// pass budget); minExtentBytes optionally overrides the default 1 MiB minimum
// free extent length.
type cacheReclaimRequest struct {
	System         bool    `json:"system,omitempty"`
	BudgetSeconds  int64   `json:"budgetSeconds,omitempty"`
	MinExtentBytes *uint64 `json:"minExtentBytes,omitempty"`
}

// cacheReclaimResult is its answer.
type cacheReclaimResult struct {
	DiscardedBytes uint64        `json:"discardedBytes"`
	Disks          []diskReclaim `json:"disks"`
}

// handleCacheReclaim serves POST /micropod/caches/reclaim: one reclaim, now,
// of the cache disk (and the OS disk with system), one at a time (409 while
// another runs), ended by its budget or its requester.
func (s *dockerEngine) handleCacheReclaim(w http.ResponseWriter, r *http.Request) error {
	var req cacheReclaimRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			return fail(400, "a reclaim takes {\"system\": bool, \"budgetSeconds\": n, \"minExtentBytes\": n}: "+err.Error())
		}
	}
	budget := s.cachePolicy.get().eviction().passBudget()
	if req.BudgetSeconds < 0 {
		return fail(400, "budgetSeconds must be positive")
	}
	if b := time.Duration(req.BudgetSeconds) * time.Second; b > 0 && b < budget {
		budget = b
	}
	var disks []diskReclaim
	if cacheDiskUnavailable() == "" {
		disks = append(disks, diskReclaim{Disk: "cache", Path: cacheRoot})
	}
	if req.System {
		disks = append(disks, diskReclaim{Disk: "system", Path: engineRoot})
	}
	if len(disks) == 0 {
		return fail(http.StatusServiceUnavailable, "no cache disk this boot (`system: true` reclaims the OS disk)")
	}
	minlen := reclaimMinExtent
	if req.MinExtentBytes != nil {
		minlen = *req.MinExtentBytes
	}
	busyPause := func() time.Duration {
		if reclaimShouldYield(s) {
			return reclaimBusyPause
		}
		return 0
	}
	res, err := cacheReclaim.reclaimWithOptions(r.Context(), disks, budget, false, minlen, nil, busyPause)
	if err != nil {
		return fail(http.StatusConflict, err.Error()+"; try again when it ends")
	}
	s.recordReclaim("request", res)
	out := cacheReclaimResult{Disks: res}
	for _, d := range res {
		out.DiscardedBytes += d.DiscardedBytes
	}
	writeJSON(w, 200, out)
	return nil
}
