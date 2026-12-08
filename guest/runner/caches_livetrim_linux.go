package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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
//     copy whose data went would read as EIO once its dentry is dropped;
//   - a store bound read-only (a reader without overlayfs, a read-only alias
//     volume) gets no refresh at all, and a holder in another process (a
//     standalone scheduler job) cannot be seen: either keeps the whole store
//     out of live trim.
//
// So a live trim needs every LOCK_SH holder of the unit's lock (/proc/locks)
// to be one this engine recorded as a direct writer or a view
// (noteTrimHolder), none of them read-only. The remaining race is Go touching
// an entry in the microseconds between the trim's last look and its unlink,
// the same race Go's own trim runs against other go commands, on entries an
// idle age older.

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
}

// trimHolders is every holder this engine recorded of a live-trimmable unit,
// by scope/unit and the holder's unit lock (released with the lock: drop).
var trimHolders = struct {
	sync.Mutex
	m map[string]map[*os.File]trimHolder
}{m: map[string]map[*os.File]trimHolder{}}

// noteTrimHolder records how a start that holds a unit through lock reaches
// its store, for a kind live trim may touch.
func noteTrimHolder(scope, unit string, lock *os.File, h trimHolder) {
	if lock == nil {
		return
	}
	kind, _, ok := parseCacheUnit(unit)
	if !ok || !liveTrimRule(kind).ok {
		return
	}
	trimHolders.Lock()
	defer trimHolders.Unlock()
	key := scope + "/" + unit
	if trimHolders.m[key] == nil {
		trimHolders.m[key] = map[*os.File]trimHolder{}
	}
	trimHolders.m[key][lock] = h
}

// forgetTrimHolder drops what noteTrimHolder recorded for lock.
func forgetTrimHolder(scope, unit string, lock *os.File) {
	if lock == nil {
		return
	}
	trimHolders.Lock()
	defer trimHolders.Unlock()
	key := scope + "/" + unit
	delete(trimHolders.m[key], lock)
	if len(trimHolders.m[key]) == 0 {
		delete(trimHolders.m, key)
	}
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
	return out
}

// noteViewHolder records a start's hold of a gobuild-like store from its view:
// a writer bound to the store, a copy-on-write view (its upper) or a read-only
// bind.
func (a *cacheAttachment) noteViewHolder(scope string, st cacheStoreRef, pin cachePin, view cacheUnitView) {
	h := trimHolder{mode: trimHolderDirect}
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
}

// liveTrimUnderViews lets a live trim run while copy-on-write views of the
// store are mounted. It is off until the view race is closed and proven on a
// real overlay: a view mounted mid-pass can copy up an entry's metadata only
// (metacopy) whose data the trim then removes, and reading that entry through
// the view fails (EIO) for as long as the view lives. The follow-up that
// closes the race lifts it.
var liveTrimUnderViews = false

// liveTrimHolders reads who holds a unit (tests replace it).
var liveTrimHolders = func(scope, unit string) ([]flockHolder, error) {
	return flockHoldersOf(unitLockPath(scope, unit))
}

// liveTrimGateFor decides whether an in-use unit may be live-trimmed under
// pol now.
func liveTrimGateFor(pol cachePolicy, scope, unit string) liveTrimGate {
	kind, _, ok := parseCacheUnit(unit)
	if !ok {
		return liveTrimGate{Why: "not a cache unit"}
	}
	if ok, why := pol.eviction().liveTrimFor(kind); !ok {
		return liveTrimGate{Why: why}
	}
	if p, why := pol.eviction().protected(scope); p {
		return liveTrimGate{Why: "protected (" + why + ")"}
	}
	var g liveTrimGate
	holders, err := liveTrimHolders(scope, unit)
	if err != nil {
		g.Why = "cannot read who holds it: " + err.Error()
		return g
	}
	self := os.Getpid()
	for _, h := range holders {
		if h.write {
			g.Why = "a janitor, recovery or probe holds it exclusively this moment"
			return g
		}
		g.Holders++
		if h.pid != self {
			g.Foreign++
		}
	}
	for _, h := range recordedTrimHolders(scope, unit) {
		switch h.mode {
		case trimHolderDirect:
			g.Direct++
		case trimHolderView:
			g.Views++
			if h.upper != "" {
				g.uppers = append(g.uppers, h.upper)
			}
		case trimHolderReadOnly:
			g.ReadOnly++
		}
	}
	switch {
	case g.Foreign > 0:
		g.Why = fmt.Sprintf("%d holder(s) in another process (a scheduler job), whose use of entries the engine cannot see", g.Foreign)
	case g.Views > 0 && !liveTrimUnderViews:
		g.Why = fmt.Sprintf("%d copy-on-write view(s) of the store are mounted, and trimming a store under live views is not yet race-free (a view mounted mid-pass could keep an entry's metadata whose data the trim removed)", g.Views)
	case g.ReadOnly > 0:
		g.Why = fmt.Sprintf("%d container(s) read it bound read-only, where Go cannot record what it uses", g.ReadOnly)
	case g.Holders > g.Direct+g.Views:
		g.Why = fmt.Sprintf("%d of its %d holder(s) are not ones the engine tracks (a legacy alias volume or docker cp)", g.Holders-g.Direct-g.Views, g.Holders)
	default:
		g.OK = true
	}
	return g
}

// holdersOf says who holds an in-use unit: the containers the engine
// recorded, by how they see the store, and holders in other processes.
func holdersOf(scope, unit string) string {
	var direct, views, readOnly, foreign int
	for _, h := range recordedTrimHolders(scope, unit) {
		switch h.mode {
		case trimHolderDirect:
			direct++
		case trimHolderView:
			views++
		case trimHolderReadOnly:
			readOnly++
		}
	}
	if hs, err := liveTrimHolders(scope, unit); err == nil {
		self := os.Getpid()
		for _, h := range hs {
			if h.pid != self {
				foreign++
			}
		}
	}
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
	return holdersOf(scope, unit) + "; it stays whole until they release it (on a CI rig, idle runners that keep it mounted can be recycled); " + notTrimmed
}

// liveTrimCandidate is one cold Go build-cache entry.
type liveTrimCandidate struct {
	shard, name string
	mtime       int64
	bytes       uint64
	dir         bool
}

// liveTrimBatch is how many entries a live trim removes before it yields
// janitorBatchYield to other IO.
const liveTrimBatch = 1024

// liveTrimGoBuild removes, oldest first, the entries (<hex>-a and <hex>-d, as
// Go's own trim) of the Go build cache store at dir whose mtime is before
// cutoff and that no view in uppers has copied up, until it freed target
// bytes (0: every such entry) or ctx ends. Every path is opened without
// following symlinks below the store, and every entry is looked at again just
// before it goes. A dry run removes nothing and says what would go.
func liveTrimGoBuild(ctx context.Context, dir string, uppers []string, cutoff time.Time, target uint64, dryRun bool) (freedBytes, freedFiles uint64, err error) {
	store, err := openDirNoFollowPath(dir)
	if err != nil {
		return 0, 0, err
	}
	defer store.Close()
	var ups []*os.File
	for _, u := range uppers {
		if f, err := openDirNoFollowPath(u); err == nil {
			ups = append(ups, f)
		}
	}
	defer closeMounts(ups)
	shards := map[string]*os.File{}
	defer func() {
		for _, f := range shards {
			f.Close()
		}
	}()
	var cands []liveTrimCandidate
	for b := 0; b < 256 && ctx.Err() == nil; b++ {
		name := fmt.Sprintf("%02x", b)
		shard, err := openDirNoFollow(int(store.Fd()), name, filepath.Join(dir, name))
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
			if !mt.Before(cutoff) {
				continue
			}
			c := liveTrimCandidate{shard: name, name: e, mtime: mt.UnixNano()}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
				c.bytes = uint64(st.Blocks) * 512
			case unix.S_IFDIR: // an executable entry (a directory of Go's)
				c.dir = true
				c.bytes, _, _, _ = walkDirUsage(filepath.Join(dir, name, e))
			default:
				continue
			}
			cands = append(cands, c)
			found = true
		}
		if found {
			shards[name] = shard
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
	inView := func(c liveTrimCandidate) bool {
		for _, up := range ups {
			var st unix.Stat_t
			if unix.Fstatat(int(up.Fd()), c.shard+"/"+c.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			if st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == 0 {
				continue // a whiteout: the view itself let it go
			}
			return true
		}
		return false
	}
	batch := 0
	for _, c := range cands {
		if (target > 0 && freedBytes >= target) || ctx.Err() != nil {
			break
		}
		if inView(c) {
			continue
		}
		shard := shards[c.shard]
		if !dryRun {
			// Used since the scan (Go refreshed it) or replaced: it stays.
			var st unix.Stat_t
			if unix.Fstatat(int(shard.Fd()), c.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || !time.Unix(st.Mtim.Unix()).Before(cutoff) {
				continue
			}
			if isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR; isDir != c.dir || (!isDir && st.Mode&unix.S_IFMT != unix.S_IFREG) {
				continue
			}
			if inView(c) {
				continue
			}
			var rmErr error
			if c.dir {
				rmErr = removeTreeAt(int(shard.Fd()), c.name)
			} else {
				rmErr = unix.Unlinkat(int(shard.Fd()), c.name, 0)
			}
			if rmErr != nil {
				continue
			}
			batch++
			if batch >= liveTrimBatch {
				batch = 0
				time.Sleep(janitorBatchYield)
			}
		}
		freedBytes += c.bytes
		freedFiles++
	}
	return freedBytes, freedFiles, nil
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
