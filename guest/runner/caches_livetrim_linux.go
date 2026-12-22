package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Live trim: taking the cold entries of a Go build-cache store while
// containers hold it (cacheLiveTrimRules says which kinds allow it).
//
// A store a container uses is held LOCK_SH for the container's life, so the
// janitor's LOCK_EX never succeeds on it and, before this, a unit that idle CI
// runners kept mounted around the clock was never trimmed at all. What makes
// an entry safe to remove under a running go command is that nobody used it
// for longer than the idle age (eviction.liveTrimIdleSeconds): Go refreshes
// the mtime of every entry it uses (at most hourly) and reads a missing entry
// as a miss. That holds where the store itself is what Go sees:
//
//   - a trusted writer bound to the store refreshes the store's own mtimes;
//   - a copy-on-write view (an untrusted reader's, or a trusted writer's over
//     the sealed Go store) refreshes them in its own upper directory, where
//     Go's touch copies the entry up (metadata only, with the shipped
//     kernel's metacopy): the store's mtime stays old. Such an entry is left
//     while any view of the store has it in its upper, since a metadata-only
//     copy whose data went reads as EIO ("metacopy with no lower data
//     found") once its dentry is dropped, for the rest of the view's life;
//   - a store bound read-only (a reader without overlayfs, a read-only alias
//     volume) gets no refresh at all, and a holder in another process (a
//     standalone scheduler job) cannot be seen: either keeps the whole store
//     out of live trim.
//
// So a live trim needs every LOCK_SH holder of the unit's lock (/proc/locks)
// to be one this engine recorded as a direct writer, none of them read-only,
// none in another process. A unit held through a copy-on-write view stays
// whole (liveTrimUnderViews, off): it goes when its holders are recycled.
// Who holds a unit changes while a trim runs, so the removal is guarded
// (liveTrimGoBuild):
//
//   - a holder is recorded before its view is mounted, and every shared lock
//     taken, holder recorded or holder dropped moves the unit's generation
//     (trimHolders.gen): the trim compares it before every entry and runs
//     its gate again when it moved, waiting a moment for a start between its
//     lock and its view; it reads /proc/locks again every
//     liveTrimLocksEvery entries for holders in other processes, which move
//     no generation; and it stops, putting back what it took out, when the
//     gate no longer passes;
//   - an entry is never unlinked from the store where it is: it is renamed
//     into a quarantine directory on the same filesystem (a go command
//     looking it up then misses, as for any trimmed entry), the gate is run
//     again, and only then is it unlinked, or renamed back when a writer
//     refreshed it meanwhile. Engine start puts back what a crash left there.
//
// The view path (a view's upper checked before and after, the dentry-cache
// drop) is groundwork behind the switch: it does not close every window (a
// dentry held by an open file, mapping, executable or cwd survives the drop,
// and a later touch through it copies up an unlinked inode, which the
// one-shot orphan check cannot see), and docs/shared-engine-rig.md lists what
// would have to be true before it is enabled.

// trimHolderMode is how a holder of a live-trimmable unit reaches its store.
type trimHolderMode int

const (
	trimHolderDirect   trimHolderMode = iota // a writer bound to the store: Go refreshes the store's mtimes
	trimHolderView                           // a copy-on-write view: Go refreshes mtimes in its upper
	trimHolderReadOnly                       // bound read-only: nothing is refreshed
)

type trimHolder struct {
	mode  trimHolderMode
	upper string // a view's upper directory
	who   string // the container the hold is for (short ID), for reports
}

// trimHolders is every holder this engine recorded of a live-trimmable unit,
// by scope/unit and the holder's unit lock (released with the lock: drop),
// and each unit's generation: it moves whenever a shared lock of the unit is
// taken in this process (unitLock), a holder is recorded or changes, or one
// is dropped, so a live trim knows to look at its holders again.
var trimHolders = struct {
	sync.Mutex
	m   map[string]map[*os.File]trimHolder
	gen map[string]uint64
}{m: map[string]map[*os.File]trimHolder{}, gen: map[string]uint64{}}

// liveTrimmable is whether live trim may ever touch unit's kind: only those
// units' holders are recorded and counted.
func liveTrimmable(unit string) bool {
	kind, _, ok := parseCacheUnit(unit)
	return ok && liveTrimRule(kind).ok
}

// noteTrimHolder records how a start that holds a unit through lock reaches
// its store, for a kind live trim may touch. A view is recorded, with its
// upper, before it is mounted (openWriterView, openReaderView), and again
// with what the start ended up with (noteViewHolder).
func noteTrimHolder(scope, unit string, lock *os.File, h trimHolder) {
	if lock == nil || !liveTrimmable(unit) {
		return
	}
	trimHolders.Lock()
	defer trimHolders.Unlock()
	key := scope + "/" + unit
	if trimHolders.m[key] == nil {
		trimHolders.m[key] = map[*os.File]trimHolder{}
	}
	if old, ok := trimHolders.m[key][lock]; ok && old == h {
		return
	}
	trimHolders.m[key][lock] = h
	trimHolders.gen[key]++
}

// forgetTrimHolder drops what noteTrimHolder recorded for lock.
func forgetTrimHolder(scope, unit string, lock *os.File) {
	if lock == nil {
		return
	}
	trimHolders.Lock()
	defer trimHolders.Unlock()
	key := scope + "/" + unit
	if _, ok := trimHolders.m[key][lock]; !ok {
		return
	}
	delete(trimHolders.m[key], lock)
	if len(trimHolders.m[key]) == 0 {
		delete(trimHolders.m, key)
	}
	trimHolders.gen[key]++
}

// noteUnitShared moves a live-trimmable unit's generation when this process
// takes its lock LOCK_SH (unitLock): a holder a running trim does not know
// yet, which it must wait for or stop at.
func noteUnitShared(scope, unit string) {
	if !liveTrimmable(unit) {
		return
	}
	trimHolders.Lock()
	trimHolders.gen[scope+"/"+unit]++
	trimHolders.Unlock()
}

// trimHoldersGen is a unit's generation now.
func trimHoldersGen(scope, unit string) uint64 {
	trimHolders.Lock()
	defer trimHolders.Unlock()
	return trimHolders.gen[scope+"/"+unit]
}

// recordedTrimHolders lists the holders recorded for a unit whose lock is
// still open.
func recordedTrimHolders(scope, unit string) []trimHolder {
	trimHolders.Lock()
	defer trimHolders.Unlock()
	var out []trimHolder
	for lock, h := range trimHolders.m[scope+"/"+unit] {
		if lock.Fd() == ^uintptr(0) { // closed without drop
			continue
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].who+out[i].upper < out[j].who+out[j].upper })
	return out
}

// shimContainer is the container whose shim directory (containers/<id>/shim)
// a start makes its views in, as a short ID; "" without one.
func shimContainer(shimRoot string) string {
	if shimRoot == "" {
		return ""
	}
	return shortID(filepath.Base(filepath.Dir(shimRoot)))
}

// noteViewHolder records a start's hold of a gobuild-like store from its view:
// a writer bound to the store, a copy-on-write view (its upper) or a read-only
// bind.
func (a *cacheAttachment) noteViewHolder(scope string, st cacheStoreRef, pin cachePin, view cacheUnitView, shimRoot string) {
	h := trimHolder{mode: trimHolderDirect, who: shimContainer(shimRoot)}
	switch {
	case view.cow, !view.reader && a.goView != nil && a.goView.Writer && a.goView.upper != "":
		h.mode = trimHolderView
		if a.goView != nil {
			h.upper = a.goView.upper
		}
	case view.reader:
		h.mode = trimHolderReadOnly
	}
	noteTrimHolder(scope, st.Unit, pin.lock, h)
}

// procLocksPath is the kernel's table of file locks.
var procLocksPath = "/proc/locks"

// flockHolder is one granted flock on a file: its process and whether it is
// exclusive.
type flockHolder struct {
	pid   int
	write bool
}

// flockHoldersOf lists the granted flocks on the file at path from
// /proc/locks ("1: FLOCK  ADVISORY  READ  1234 fe:10:5678 0 EOF"; a waiter's
// line starts with "->" after its number and is not a holder).
func flockHoldersOf(path string) ([]flockHolder, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return nil, err
	}
	f, err := os.Open(procLocksPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseProcLocks(f, unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)), st.Ino)
}

func parseProcLocks(f io.Reader, major, minor uint32, ino uint64) ([]flockHolder, error) {
	want := fmt.Sprintf("%02x:%02x:%d", major, minor, ino)
	var out []flockHolder
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || fields[1] == "->" || fields[1] != "FLOCK" {
			continue
		}
		if fields[5] != want {
			continue
		}
		pid, err := strconv.Atoi(fields[4])
		if err != nil {
			continue
		}
		out = append(out, flockHolder{pid: pid, write: fields[3] == "WRITE"})
	}
	return out, sc.Err()
}

// liveTrimGate is whether a unit in use may be live-trimmed now, why not, and
// the uppers of the views of it whose entries a trim leaves.
type liveTrimGate struct {
	OK  bool   `json:"ok"`
	Why string `json:"why,omitempty"`
	// Holders counts the LOCK_SH holders of the unit, Views and Direct those
	// recorded as copy-on-write views and writers bound to the store,
	// ReadOnly those bound read-only and Foreign those of another process.
	Holders  int `json:"holders"`
	Direct   int `json:"direct,omitempty"`
	Views    int `json:"views,omitempty"`
	ReadOnly int `json:"readOnly,omitempty"`
	Foreign  int `json:"foreign,omitempty"`
	uppers   []string
	// gen is the unit's generation (trimHolders.gen) read before its holders
	// were; untracked: the only thing keeping it shut is holders the engine
	// has not recorded yet (a start between its lock and its view).
	gen       uint64
	untracked bool
}

// liveTrimUnderViews lets a live trim run while copy-on-write views of the
// store are mounted. It stays off, and nothing outside the engine's own tests
// turns it on: live trim applies to units held by writers bound to the store
// only, and a unit held through views is released by recycling its holders.
// The view path below (holders recorded before their mount, the generation,
// the quarantine and its settle) is groundwork that also guards the
// direct-writer path; docs/shared-engine-rig.md lists what would have to be
// true before it is enabled.
var liveTrimUnderViews = false

// liveTrimHolders reads who holds a unit (tests replace it).
var liveTrimHolders = func(scope, unit string) ([]flockHolder, error) {
	return flockHoldersOf(unitLockPath(scope, unit))
}

// unitHolders is who holds a unit this moment: its lock's LOCK_SH holders
// (/proc/locks), those in another process, and the holders this engine
// recorded (trimHolders: the kinds live trim may touch), by how each reaches
// the store. The live-trim gate (explain's liveTrim.gate), the in-use report
// (holdersOf) and the pressure answer's pinned holders all read it, so none
// of them says otherwise than another.
type unitHolders struct {
	// err: the lock table could not be read (total and foreign unknown);
	// exclusive: a janitor, recovery or probe holds the lock LOCK_EX now.
	err       error
	exclusive bool
	// total counts the LOCK_SH holders and foreign those in another
	// process; direct, views and readOnly the recorded holders by mode.
	total, foreign          int
	direct, views, readOnly int
	recorded                []trimHolder
}

// readUnitHolders reads who holds scope/unit now: the lock table, then what
// this engine recorded.
func readUnitHolders(scope, unit string) unitHolders {
	var u unitHolders
	locks, err := liveTrimHolders(scope, unit)
	u.err = err
	self := os.Getpid()
	for _, l := range locks {
		if l.write {
			u.exclusive = true
			continue
		}
		u.total++
		if l.pid != self {
			u.foreign++
		}
	}
	u.recorded = recordedTrimHolders(scope, unit)
	for _, h := range u.recorded {
		switch h.mode {
		case trimHolderDirect:
			u.direct++
		case trimHolderView:
			u.views++
		case trimHolderReadOnly:
			u.readOnly++
		}
	}
	return u
}

// liveTrimGateFor decides whether an in-use unit may be live-trimmed under
// pol now.
func liveTrimGateFor(pol cachePolicy, scope, unit string) liveTrimGate {
	if g, refused := liveTrimRefused(pol, scope, unit); refused {
		return g
	}
	// The generation first: whatever changes after it is read moves it.
	g := liveTrimGate{gen: trimHoldersGen(scope, unit)}
	return g.decide(readUnitHolders(scope, unit))
}

// liveTrimGateWith is liveTrimGateFor with the unit's holders already read
// (no generation: for a report, not a trim).
func liveTrimGateWith(pol cachePolicy, scope, unit string, held unitHolders) liveTrimGate {
	if g, refused := liveTrimRefused(pol, scope, unit); refused {
		return g
	}
	return liveTrimGate{}.decide(held)
}

// liveTrimRefused is the gate of a unit the policy keeps out of live trim
// whoever holds it: not a unit, its kind or the policy says no, protected.
func liveTrimRefused(pol cachePolicy, scope, unit string) (liveTrimGate, bool) {
	kind, _, ok := parseCacheUnit(unit)
	if !ok {
		return liveTrimGate{Why: "not a cache unit"}, true
	}
	if ok, why := pol.eviction().liveTrimFor(kind); !ok {
		return liveTrimGate{Why: why}, true
	}
	if p, why := pol.eviction().protected(scope); p {
		return liveTrimGate{Why: "protected (" + why + ")"}, true
	}
	return liveTrimGate{}, false
}

// decide fills the gate from held: its counts, the views' uppers, and
// whether they let a live trim in.
func (g liveTrimGate) decide(held unitHolders) liveTrimGate {
	g.Holders, g.Foreign = held.total, held.foreign
	g.Direct, g.Views, g.ReadOnly = held.direct, held.views, held.readOnly
	for _, h := range held.recorded {
		if h.mode == trimHolderView && h.upper != "" {
			g.uppers = append(g.uppers, h.upper)
		}
	}
	switch {
	case held.err != nil:
		g.Why = "cannot read who holds it: " + held.err.Error()
	case held.exclusive:
		g.Why = "a janitor, recovery or probe holds it exclusively this moment"
	case g.Foreign > 0:
		g.Why = fmt.Sprintf("%d holder(s) in another process (a scheduler job), whose use of entries the engine cannot see", g.Foreign)
	case g.Views > 0 && !liveTrimUnderViews:
		g.Why = fmt.Sprintf("%d copy-on-write view(s) of the store are mounted: live trim applies only to units held by writers bound to the store, and a unit held through views goes when its holders are recycled", g.Views)
	case g.ReadOnly > 0:
		g.Why = fmt.Sprintf("%d container(s) read it bound read-only, where Go cannot record what it uses", g.ReadOnly)
	case g.Holders > g.Direct+g.Views:
		g.Why = fmt.Sprintf("%d of its %d holder(s) are not ones the engine tracks (a legacy alias volume or docker cp)", g.Holders-g.Direct-g.Views, g.Holders)
		g.untracked = true
	default:
		g.OK = true
	}
	return g
}

// holdersOf says who holds an in-use unit: the containers the engine
// recorded, by how they see the store, and holders in other processes.
func holdersOf(scope, unit string) string {
	return holdersSentence(readUnitHolders(scope, unit))
}

// holdersSentence is holdersOf for holders already read.
func holdersSentence(hs unitHolders) string {
	direct, views, readOnly, foreign := hs.direct, hs.views, hs.readOnly, hs.foreign
	var parts []string
	if direct > 0 {
		parts = append(parts, fmt.Sprintf("%d bound to the store", direct))
	}
	if views > 0 {
		parts = append(parts, fmt.Sprintf("%d through copy-on-write views", views))
	}
	if readOnly > 0 {
		parts = append(parts, fmt.Sprintf("%d bound read-only", readOnly))
	}
	held := "containers hold it"
	if n := direct + views + readOnly; n > 0 {
		held = fmt.Sprintf("%d container(s) hold it (%s)", n, strings.Join(parts, ", "))
	}
	if foreign > 0 {
		held += fmt.Sprintf(", and %d holder(s) in another process (a scheduler job)", foreign)
	}
	return held
}

// inUseWhy is the report on an in-use unit a pass keeps whole: who holds it,
// what lets it go, and why it is not trimmed while held.
func inUseWhy(scope, unit, notTrimmed string) string {
	return inUseWhyOf(readUnitHolders(scope, unit), notTrimmed)
}

// inUseWhyOf is inUseWhy for holders already read.
func inUseWhyOf(held unitHolders, notTrimmed string) string {
	return holdersSentence(held) + "; it stays whole until they release it (on a CI rig, idle runners that keep it mounted can be recycled); " + notTrimmed
}

// liveTrimCandidate is one cold Go build-cache entry.
type liveTrimCandidate struct {
	shard, name string
	mtime       int64
	bytes       uint64
	dir         bool
}

// The live trim's pace (tests shorten them).
var (
	// liveTrimBatch is how many entries a live trim takes out of the store
	// (into quarantine) before it settles them and yields janitorBatchYield
	// to other IO: one dentry-cache drop per batch.
	liveTrimBatch = 4096
	// liveTrimHolderWait is how long a trim waits, when the unit's holders
	// changed, for a holder the engine has not recorded yet (a start between
	// its lock and its view) before it stops; liveTrimHolderPoll how often
	// it looks.
	liveTrimHolderWait = 2 * time.Second
	liveTrimHolderPoll = 20 * time.Millisecond
	// liveTrimLocksEvery is how many entries a trim takes out between two
	// readings of /proc/locks: a holder in another process (a scheduler job)
	// moves no generation, and is seen only there.
	liveTrimLocksEvery = 64
)

// liveTrimSafeRemoval is the quarantine, the dentry-cache drop and the
// re-checks around every removal (liveTrim.settle). Only a test turns it off,
// to show what it guards against: then every entry is unlinked right after
// its last look, as before.
var liveTrimSafeRemoval = true

// liveTrimBeforeTake, when set (tests), is called with each entry the trim is
// about to look at, before the generation check that precedes taking it out
// of the store.
var liveTrimBeforeTake func(name string)

// liveTrimBeforeRemoval, when set (tests), is called with the names of the
// entries a trim is about to remove: in quarantine, before the settle; or,
// with liveTrimSafeRemoval off, after the last look at one entry and before
// its unlink.
var liveTrimBeforeRemoval func(names []string)

var (
	dropDentryCachesMu   sync.Mutex
	dropCachesPath       = "/proc/sys/vm/drop_caches"
	vfsCachePressurePath = "/proc/sys/vm/vfs_cache_pressure"
)

// dropDentryCaches drops the kernel's unused dentries and inodes
// (vm.drop_caches=2, no page cache): every view's dentry of a quarantined
// entry goes, so a later lookup misses instead of copying up what is about to
// be unlinked.
//
// Linux's super_cache_count() scales each superblock's freeable dentry/inode
// count by vm.vfs_cache_pressure/100 via integer division. Under Micropod's
// default vm.vfs_cache_pressure=50, an overlayfs superblock holding a single
// unused dentry reports (1*50)/100 == 0 and drop_caches=2 skips it completely.
// Temporarily raising vfs_cache_pressure to 100 and running two passes (the
// second reclaims lower dentries unpinned by the first pass when freed <= 10)
// guarantees every unused overlayfs dentry is evicted, then restores the prior
// sysctl value. A variable so tests can count or replace it.
var dropDentryCaches = func() error {
	dropDentryCachesMu.Lock()
	defer dropDentryCachesMu.Unlock()

	var restorePressure []byte
	if raw, err := os.ReadFile(vfsCachePressurePath); err == nil {
		if v, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && v < 100 {
			if os.WriteFile(vfsCachePressurePath, []byte("100\n"), 0644) == nil {
				restorePressure = raw
			}
		}
	}
	if len(restorePressure) > 0 {
		defer func() { _ = os.WriteFile(vfsCachePressurePath, restorePressure, 0644) }()
	}

	for range 2 {
		f, err := os.OpenFile(dropCachesPath, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, werr := f.WriteString("2\n")
		if err := errors.Join(werr, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// liveTrimQuarantineDir holds what live trims are about to remove, one
// directory per pass: on the stores' filesystem, out of every container's
// reach. The engine's start empties it (sweepLiveTrimQuarantine).
func liveTrimQuarantineDir() string { return filepath.Join(cacheRoot, ".livetrim") }

// sweepLiveTrimQuarantine puts back what a live trim interrupted by a crash
// or a stop left in quarantine (engine start, before any container): each
// pass directory is <scope>.<unit>.<random>, and each entry goes back into
// its shard (the first two characters of its name) of that unit's store,
// never over an entry of that name. What cannot go back (its store or shard
// gone, the name taken, a name that is not an entry's) is removed. It
// returns how many entries went back and how many were removed.
func sweepLiveTrimQuarantine() (restored, removed int) {
	dir := liveTrimQuarantineDir()
	passes, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	for _, p := range passes {
		path := filepath.Join(dir, p.Name())
		entries, _ := os.ReadDir(path)
		q, qerr := openDirNoFollowPath(path)
		var store *os.File
		if scope, rest, ok := strings.Cut(p.Name(), "."); ok && qerr == nil && scopeName.MatchString(scope) {
			if i := strings.LastIndex(rest, "."); i > 0 {
				if kind, uid, ok := parseCacheUnit(rest[:i]); ok {
					store, _ = openDirNoFollowPath(filepath.Join(cacheRoot, "scopes", scope, cacheStoreSub(kind, uid)))
				}
			}
		}
		for _, e := range entries {
			name := e.Name()
			if store != nil && sealedEntryName.MatchString(name) {
				if shard, err := openDirNoFollow(int(store.Fd()), name[:2], filepath.Join(store.Name(), name[:2])); err == nil {
					err = unix.Renameat2(int(q.Fd()), name, int(shard.Fd()), name, unix.RENAME_NOREPLACE)
					shard.Close()
					if err == nil {
						restored++
						continue
					}
				}
			}
			removed++
		}
		if store != nil {
			store.Close()
		}
		if q != nil {
			q.Close()
		}
		os.RemoveAll(path)
	}
	return restored, removed
}

// liveTrimJob is one live trim of one unit's Go build cache store.
type liveTrimJob struct {
	scope, unit string
	dir         string // the store
	pol         cachePolicy
	gate        liveTrimGate // the gate that let it in
	cutoff      time.Time    // entries last used before it go
	target      uint64       // bytes to free (0: every such entry)
	dryRun      bool
}

// liveTrimOutcome is what a live trim did.
type liveTrimOutcome struct {
	freedBytes, freedFiles uint64
	// restored: entries put back from quarantine because a view copied them
	// up or a writer refreshed them while they were there.
	restored uint64
	// orphans: entries a view copied up after they were gone (or that could
	// not be put back): that view reads them as EIO once its dentry goes.
	orphans uint64
	// stopped says why the trim ended before its target because its holders
	// changed (everything then in quarantine went back).
	stopped string
	// drops counts the dentry-cache drops.
	drops int
}

// liveTrim is one live trim under way.
type liveTrim struct {
	ctx    context.Context
	job    liveTrimJob
	store  *os.File
	shards map[string]*os.File
	q      *os.File // this pass's quarantine directory
	gen    uint64
	ups    map[string]*os.File // the views' uppers, by path
	views  bool                // a view held the unit at some point of the trim
	out    liveTrimOutcome
}

// liveTrimGoBuild removes, oldest first, the entries (<hex>-a and <hex>-d, as
// Go's own trim) of the Go build cache store at job.dir whose mtime is before
// job.cutoff and that no view has copied up, until it freed job.target bytes
// (0: every such entry) or ctx ends. Every path is opened without following
// symlinks below the store; every entry is looked at again just before it is
// taken out, and taken out by a rename into quarantine, from where it is
// unlinked only once the batch has settled (liveTrim.settle). A dry run
// removes nothing and says what would go.
func liveTrimGoBuild(ctx context.Context, job liveTrimJob) (liveTrimOutcome, error) {
	lt := &liveTrim{ctx: ctx, job: job, shards: map[string]*os.File{}, ups: map[string]*os.File{}}
	store, err := openDirNoFollowPath(job.dir)
	if err != nil {
		return lt.out, err
	}
	lt.store = store
	defer store.Close()
	defer func() {
		for _, f := range lt.shards {
			f.Close()
		}
		for _, f := range lt.ups {
			f.Close()
		}
	}()
	lt.adopt(job.gate)
	cands := lt.scan()
	if job.dryRun {
		for _, c := range cands {
			if job.target > 0 && lt.out.freedBytes >= job.target {
				break
			}
			if lt.inView(c) {
				continue
			}
			lt.out.freedBytes += c.bytes
			lt.out.freedFiles++
		}
		return lt.out, nil
	}
	if !liveTrimSafeRemoval {
		lt.removeUnguarded(cands)
		return lt.out, nil
	}
	if err := os.MkdirAll(liveTrimQuarantineDir(), 0700); err != nil {
		return lt.out, err
	}
	qPath := filepath.Join(liveTrimQuarantineDir(), job.scope+"."+job.unit+"."+randomHex(6))
	if err := os.Mkdir(qPath, 0700); err != nil {
		return lt.out, err
	}
	q, err := openDirNoFollowPath(qPath)
	if err != nil {
		os.RemoveAll(qPath)
		return lt.out, err
	}
	lt.q = q
	defer func() {
		q.Close()
		os.RemoveAll(qPath)
	}()
	next, looked := 0, 0
	for next < len(cands) && lt.out.stopped == "" && ctx.Err() == nil && !lt.reached() {
		var batch []liveTrimCandidate
		var batchBytes uint64
		for next < len(cands) && len(batch) < liveTrimBatch && ctx.Err() == nil &&
			(job.target == 0 || lt.out.freedBytes+batchBytes < job.target) {
			c := cands[next]
			if liveTrimBeforeTake != nil {
				liveTrimBeforeTake(c.name)
			}
			if trimHoldersGen(job.scope, job.unit) != lt.gen && !lt.regate() {
				break
			}
			if looked++; looked%liveTrimLocksEvery == 0 {
				if g := liveTrimGateFor(job.pol, job.scope, job.unit); g.OK {
					lt.adopt(g)
				} else if !lt.regate() {
					break
				}
			}
			next++
			if !lt.stillCold(c) || lt.inView(c) {
				continue
			}
			err := unix.Renameat(int(lt.shards[c.shard].Fd()), c.name, int(q.Fd()), c.name)
			if errors.Is(err, unix.EXDEV) {
				lt.out.stopped = "its quarantine is not on the store's filesystem"
				break
			}
			if err != nil {
				continue
			}
			batch = append(batch, c)
			batchBytes += c.bytes
		}
		if lt.out.stopped != "" {
			lt.restore(batch)
			break
		}
		lt.settle(batch)
		if next < len(cands) {
			time.Sleep(janitorBatchYield)
		}
	}
	return lt.out, nil
}

func (lt *liveTrim) reached() bool {
	return lt.job.target > 0 && lt.out.freedBytes >= lt.job.target
}

// scan lists the store's cold entries, oldest first, and keeps the shards
// that have one open.
func (lt *liveTrim) scan() []liveTrimCandidate {
	var cands []liveTrimCandidate
	for b := 0; b < 256 && lt.ctx.Err() == nil; b++ {
		name := fmt.Sprintf("%02x", b)
		shard, err := openDirNoFollow(int(lt.store.Fd()), name, filepath.Join(lt.job.dir, name))
		if err != nil {
			continue
		}
		names, _ := readDirFd(shard)
		found := false
		for _, e := range names {
			if !strings.HasSuffix(e, "-a") && !strings.HasSuffix(e, "-d") {
				continue
			}
			var st unix.Stat_t
			if unix.Fstatat(int(shard.Fd()), e, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			mt := time.Unix(st.Mtim.Unix())
			if !mt.Before(lt.job.cutoff) {
				continue
			}
			c := liveTrimCandidate{shard: name, name: e, mtime: mt.UnixNano()}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
				c.bytes = uint64(st.Blocks) * 512
			case unix.S_IFDIR: // an executable entry (a directory of Go's)
				c.dir = true
				c.bytes, _, _, _ = walkDirUsage(filepath.Join(lt.job.dir, name, e))
			default:
				continue
			}
			cands = append(cands, c)
			found = true
		}
		if found {
			lt.shards[name] = shard
		} else {
			shard.Close()
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].mtime != cands[j].mtime {
			return cands[i].mtime < cands[j].mtime
		}
		return cands[i].shard+cands[i].name < cands[j].shard+cands[j].name
	})
	return cands
}

// adopt takes the holders a gate found: its generation, and its views'
// uppers (a view that is gone needs no looking at).
func (lt *liveTrim) adopt(g liveTrimGate) {
	lt.gen = g.gen
	lt.views = lt.views || g.Views > 0
	keep := map[string]*os.File{}
	for _, u := range g.uppers {
		if f, ok := lt.ups[u]; ok {
			keep[u] = f
			delete(lt.ups, u)
		} else if f, err := openDirNoFollowPath(u); err == nil {
			keep[u] = f
		}
	}
	for _, f := range lt.ups {
		f.Close()
	}
	lt.ups = keep
}

// regate runs the gate again after the unit's holders changed. A holder the
// engine has not recorded yet (a start between its lock and its view) is
// waited for, up to liveTrimHolderWait; anything else the gate refuses ends
// the trim, which says why.
func (lt *liveTrim) regate() bool {
	deadline := time.Now().Add(liveTrimHolderWait)
	for {
		g := liveTrimGateFor(lt.job.pol, lt.job.scope, lt.job.unit)
		if g.OK {
			lt.adopt(g)
			return true
		}
		if !g.untracked || !time.Now().Before(deadline) {
			lt.out.stopped = "its holders changed during the trim: " + g.Why
			return false
		}
		time.Sleep(liveTrimHolderPoll)
	}
}

// stillCold looks at an entry again in the store: still older than the
// cutoff (Go refreshes what it uses) and still what the scan found.
func (lt *liveTrim) stillCold(c liveTrimCandidate) bool {
	var st unix.Stat_t
	if unix.Fstatat(int(lt.shards[c.shard].Fd()), c.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	return coldEntry(st, c.dir, lt.job.cutoff)
}

// coldEntry: st is the kind of entry the scan found (a file, or a directory)
// and last used before cutoff.
func coldEntry(st unix.Stat_t, dir bool, cutoff time.Time) bool {
	if !time.Unix(st.Mtim.Unix()).Before(cutoff) {
		return false
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	return isDir == dir && (isDir || st.Mode&unix.S_IFMT == unix.S_IFREG)
}

// inView is whether any view's upper holds the entry.
func (lt *liveTrim) inView(c liveTrimCandidate) bool {
	for _, up := range lt.ups {
		if uppersHold([]*os.File{up}, c.shard, c.name) {
			return true
		}
	}
	return false
}

// settle ends a batch in quarantine: it runs the gate again, drops the
// dentry cache when a view held the unit (no view keeps a dentry of a
// quarantined entry, so a later lookup misses rather than copying up what is
// about to go), puts back every entry a view copied up or a writer refreshed
// in the meantime, unlinks the rest, and then looks at the uppers once more
// for an entry a view copied up after all (an orphan: counted and logged).
func (lt *liveTrim) settle(batch []liveTrimCandidate) {
	if len(batch) == 0 {
		return
	}
	if liveTrimBeforeRemoval != nil {
		names := make([]string, len(batch))
		for i, c := range batch {
			names[i] = c.name
		}
		liveTrimBeforeRemoval(names)
	}
	// Who holds the unit now, read afresh (a holder in another process moves
	// no generation): a view recorded from here on was mounted after every
	// entry of the batch left the store, so it can only miss them.
	g := liveTrimGateFor(lt.job.pol, lt.job.scope, lt.job.unit)
	if g.OK {
		lt.adopt(g)
	} else if !lt.regate() {
		lt.restore(batch)
		return
	}
	// A view that held the unit at any point of the trim (even one that
	// came after a pass that began with writers alone) may keep a dentry of
	// an entry from before it left the store.
	if lt.views {
		if err := dropDentryCaches(); err != nil {
			lt.out.stopped = "cannot drop the dentry cache: " + err.Error()
			lt.restore(batch)
			return
		}
		lt.out.drops++
	}
	var gone []liveTrimCandidate
	for _, c := range batch {
		var st unix.Stat_t
		refreshed := unix.Fstatat(int(lt.q.Fd()), c.name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && !coldEntry(st, c.dir, lt.job.cutoff)
		if refreshed || lt.inView(c) {
			lt.restore([]liveTrimCandidate{c})
			continue
		}
		var err error
		if c.dir {
			err = removeTreeAt(int(lt.q.Fd()), c.name)
		} else {
			err = unix.Unlinkat(int(lt.q.Fd()), c.name, 0)
		}
		if err != nil {
			log.Printf("cache live trim %s/%s: remove %s: %v", lt.job.scope, lt.job.unit, c.name, err)
			continue
		}
		gone = append(gone, c)
		lt.out.freedBytes += c.bytes
		lt.out.freedFiles++
	}
	var orphans []string
	for _, c := range gone {
		if lt.inView(c) {
			orphans = append(orphans, c.shard+"/"+c.name)
		}
	}
	if len(orphans) > 0 {
		lt.out.orphans += uint64(len(orphans))
		log.Printf("cache live trim %s/%s: a view copied up %d entr(ies) as they were removed (%s); that view reads them as EIO (dmesg: metacopy with no lower data found) until it exits",
			lt.job.scope, lt.job.unit, len(orphans), strings.Join(orphans[:min(len(orphans), 4)], ", "))
	}
}

// restore puts entries back from quarantine where they were. An entry whose
// name a writer meanwhile filled again (Go's put after a miss) stays the new
// one, and the quarantined one goes.
func (lt *liveTrim) restore(batch []liveTrimCandidate) {
	for _, c := range batch {
		err := unix.Renameat2(int(lt.q.Fd()), c.name, int(lt.shards[c.shard].Fd()), c.name, unix.RENAME_NOREPLACE)
		switch {
		case err == nil:
			lt.out.restored++
		case errors.Is(err, unix.EEXIST):
			if c.dir {
				_ = removeTreeAt(int(lt.q.Fd()), c.name)
			} else {
				_ = unix.Unlinkat(int(lt.q.Fd()), c.name, 0)
			}
		default:
			lt.out.orphans++
			log.Printf("cache live trim %s/%s: put %s back: %v", lt.job.scope, lt.job.unit, c.name, err)
		}
	}
}

// removeUnguarded is the removal without quarantine (liveTrimSafeRemoval
// off, tests only): each entry is looked at once more and unlinked.
func (lt *liveTrim) removeUnguarded(cands []liveTrimCandidate) {
	for _, c := range cands {
		if lt.reached() || lt.ctx.Err() != nil {
			break
		}
		if !lt.stillCold(c) || lt.inView(c) {
			continue
		}
		if liveTrimBeforeRemoval != nil {
			liveTrimBeforeRemoval([]string{c.name})
		}
		shard := lt.shards[c.shard]
		var err error
		if c.dir {
			err = removeTreeAt(int(shard.Fd()), c.name)
		} else {
			err = unix.Unlinkat(int(shard.Fd()), c.name, 0)
		}
		if err == nil {
			lt.out.freedBytes += c.bytes
			lt.out.freedFiles++
		}
	}
}

// removeTreeAt removes name below dirfd and everything in it, never following
// a symlink.
func removeTreeAt(dirfd int, name string) error {
	err := unix.Unlinkat(dirfd, name, 0)
	if err == nil || !(errors.Is(err, unix.EISDIR) || errors.Is(err, unix.EPERM)) {
		return err
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(fd), name)
	names, _ := d.Readdirnames(-1)
	for _, n := range names {
		if err := removeTreeAt(int(d.Fd()), n); err != nil && !errors.Is(err, unix.ENOENT) {
			d.Close()
			return err
		}
	}
	d.Close()
	return unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR)
}

// coldGoBuildBytes is what of a Go build cache store at dir has not been used
// since cutoff (entries as liveTrimGoBuild counts them): what a live trim
// could take from it.
func coldGoBuildBytes(dir string, cutoff time.Time) uint64 {
	store, err := openDirNoFollowPath(dir)
	if err != nil {
		return 0
	}
	defer store.Close()
	var cold uint64
	for b := 0; b < 256; b++ {
		name := fmt.Sprintf("%02x", b)
		shard, err := openDirNoFollow(int(store.Fd()), name, filepath.Join(dir, name))
		if err != nil {
			continue
		}
		names, _ := readDirFd(shard)
		for _, e := range names {
			if !strings.HasSuffix(e, "-a") && !strings.HasSuffix(e, "-d") {
				continue
			}
			var st unix.Stat_t
			if unix.Fstatat(int(shard.Fd()), e, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || !time.Unix(st.Mtim.Unix()).Before(cutoff) {
				continue
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
				cold += uint64(st.Blocks) * 512
			case unix.S_IFDIR:
				b, _, _, _ := walkDirUsage(filepath.Join(dir, name, e))
				cold += b
			}
		}
		shard.Close()
	}
	return cold
}

// viewUpper is one view's upper on the cache disk and what it holds.
type viewUpper struct {
	who   string
	bytes uint64
}

// measureUnit walks a unit's store (its bytes, files, last write and, when
// cutoff is set, its cold bytes) and the uppers of the views recorded for
// it: an entry a view has copied up is not cold (a live trim leaves it), and
// the bytes of the uppers on the cache disk (trusted writers' new entries
// over the sealed store, which reach the store when each exits) are
// ViewUpperBytes, by holder.
func measureUnit(u *cacheUnitUsage, cutoff time.Time) {
	var ups []*os.File
	u.ViewUpperBytes, u.viewUppers = 0, nil
	if u.InUse {
		for _, h := range recordedTrimHolders(u.Scope, u.Unit) {
			if h.mode != trimHolderView || h.upper == "" {
				continue
			}
			f, err := openDirNoFollowPath(h.upper)
			if err != nil {
				continue
			}
			ups = append(ups, f)
			if strings.HasPrefix(h.upper, cacheRoot+"/") {
				b, _, _, _ := walkDirUsage(h.upper)
				u.ViewUpperBytes += b
				u.viewUppers = append(u.viewUppers, viewUpper{who: h.who, bytes: b})
			}
		}
	}
	defer closeMounts(ups)
	var viewed func(shard, name string) bool
	if len(ups) > 0 {
		viewed = func(shard, name string) bool { return uppersHold(ups, shard, name) }
	}
	u.Bytes, u.LogicalBytes, u.Files, u.LastWrittenUnix, u.ColdBytes = walkDirUsageCold(filepath.Join(cacheRoot, u.Path), cutoff, viewed)
}

// uppersHold is whether any of the views' uppers holds shard/name (a
// whiteout, the view letting it go itself, does not count).
func uppersHold(ups []*os.File, shard, name string) bool {
	for _, up := range ups {
		var st unix.Stat_t
		if unix.Fstatat(int(up.Fd()), shard+"/"+name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			continue
		}
		if st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == 0 {
			continue
		}
		return true
	}
	return false
}
