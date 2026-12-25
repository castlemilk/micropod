package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// A start's Go build-cache view and the sealed store (caches_sealed_linux.go):
// which generations it takes as lowers, the trim stamp, and what the view
// left at the container's exit.

// Why a Go build-cache view has no sealed lowers (goViewState.SealedReason).
const (
	sealedOff          = "off"           // cache.sealedGo is off
	sealedNoGeneration = "no-generation" // nothing published yet
	sealedNoOverlay    = "no-overlay"    // the view could not be mounted
	sealedNoView       = "no-view"       // this start makes no views (a scheduler job)
)

// goViewState is a start's Go build-cache view: inspect's
// MicropodCache.tools.gobuild.view, with what its upper held at exit.
type goViewState struct {
	// Lowers, top first: "sealed:<key>/<series>@<gen>" and "scope:<scope>".
	Lowers []string `json:"lowers,omitempty"`
	// SealedReason says why Lowers names no sealed generation.
	SealedReason string `json:"sealedReason,omitempty"`
	TrimStamp    bool   `json:"trimStamp,omitempty"`
	// Writer: a trusted writer's view, whose new entries went into its store.
	Writer bool `json:"writer,omitempty"`
	// At exit: the <64 hex>-a|-d files in the upper (what the start compiled,
	// or copied up, itself), the bytes the upper took, its whiteouts.
	UpperEntries *uint64 `json:"upperEntries,omitempty"`
	UpperBytes   *uint64 `json:"upperBytes,omitempty"`
	Whiteouts    *uint64 `json:"whiteouts,omitempty"`
	// Moved: a writer's entries moved into its store.
	Moved *uint64 `json:"moved,omitempty"`
	// UsedCopied: entries a reader's view copied up metadata-only (Go
	// marking them used) whose mtime its exit gave the store's entry
	// (copyViewUseTimes).
	UsedCopied *uint64 `json:"usedCopied,omitempty"`
	// Harvest: what the sealed store's seeder made of this reader's exit
	// (caches_seed_linux.go).
	Harvest string `json:"harvest,omitempty"`

	merged, upper string
	// writerUpper: a writer view's upper on the cache disk (its parent is
	// the view's directory there); store: the writer's store.
	writerUpper string
	store       *os.File
	// readerStore: a reader view's store (its lower), for copyViewUseTimes.
	readerStore *os.File
}

func (a *cacheAttachment) goViewReason(why string) {
	if a.goView == nil {
		a.goView = &goViewState{}
	}
	if a.goView.SealedReason == "" && len(a.goView.Lowers) == 0 {
		a.goView.SealedReason = why
	}
}

func (a *cacheAttachment) goViewMounted(lowers []string, stamp bool, merged, upper string) {
	v := &goViewState{Lowers: lowers, TrimStamp: stamp, merged: merged, upper: upper}
	if a.goView != nil && !strings.HasPrefix(strings.Join(lowers, ","), "sealed:") {
		v.SealedReason = a.goView.SealedReason
	}
	a.goView = v
}

// sealedLowers pins the sealed generations a Go build-cache view takes: all
// current ones, when the policy turns the store on and the start makes
// views. Every container whose plan has the Go build cache gets them, with
// or without a project store and whether or not its image has a go command
// on its PATH: a job that installs Go as it runs (actions/setup-go in a
// GitHub Actions runner image) builds as much from them as its Go shares
// with a pinned toolchain. The cost to a container that runs no Go is one
// overlay mount over the generations.
func (a *cacheAttachment) sealedLowers(plan *cachePlan, shimRoot string) []sealedGenPin {
	switch {
	case !plan.views.sealed:
		a.goViewReason(sealedOff)
		return nil
	case shimRoot == "":
		a.goViewReason(sealedNoView)
		return nil
	}
	pins := pinSealedLowers()
	if len(pins) == 0 {
		a.goViewReason(sealedNoGeneration)
	}
	return pins
}

// openWriterView gives a trusted writer of a Go build cache a view whose
// lowers are the sealed generations and its own store, and whose upper is a
// directory of its own on the cache disk: it reads what the seeder compiled,
// and its own writes go to its store at its exit (closeGoView), where it
// holds the store pinned and marked as before. ok is false when there is no
// sealed generation (or no overlay): the store is then bound as before.
//
// lock is the start's hold of the unit: the view is recorded with its upper
// under it before it is mounted (noteTrimHolder), so a live trim of the store
// knows the upper before anything can be copied up into it.
func (a *cacheAttachment) openWriterView(plan *cachePlan, store *os.File, storeScope string, st cacheStoreRef, shimRoot string, lock *os.File) (cacheUnitView, bool) {
	sealed := a.sealedLowers(plan, shimRoot)
	if len(sealed) == 0 {
		return cacheUnitView{}, false
	}
	viewDir := filepath.Join(cacheRoot, ".views", randomHex(12))
	if err := os.MkdirAll(viewDir, 0700); err != nil {
		releaseSealedPins(sealed)
		log.Printf("cache store %s/%s: writer view: %v", storeScope, st.Unit, err)
		noteCacheWriteError(err)
		return cacheUnitView{}, false
	}
	upper, work := filepath.Join(viewDir, "upper"), filepath.Join(viewDir, "work")
	var lowers, labels []string
	for _, p := range sealed {
		lowers = append(lowers, dockerMountFDPath(p.dir))
		labels = append(labels, p.label())
	}
	lowers = append(lowers, dockerMountFDPath(store))
	labels = append(labels, "scope:"+storeScope)
	err := os.Mkdir(upper, 0777)
	if err == nil {
		err = errors.Join(os.Chmod(upper, 0777), os.Mkdir(work, 0700))
	}
	if err == nil {
		// New entries take the store's 0666/0777 for every uid, as entries
		// made in the store itself do (cacheACL).
		err = unix.Setxattr(upper, aclDefaultXattr, cacheACL, 0)
	}
	var merged string
	if err == nil {
		noteTrimHolder(storeScope, st.Unit, lock, trimHolder{mode: trimHolderView, upper: upper, who: shimContainer(shimRoot)})
		merged, err = cacheOverlayMount(lowers, filepath.Join(shimRoot, "cow-"+storeScope+"-"+st.Unit), cacheViewOptions{upperDir: upper, workDir: work})
	}
	var root *os.File
	if err == nil {
		if root, err = openDirNoFollow(unix.AT_FDCWD, merged, merged); err != nil {
			removeCacheOverlay(merged)
		}
	}
	if err != nil {
		os.RemoveAll(viewDir)
		releaseSealedPins(sealed)
		a.goView = &goViewState{SealedReason: sealedNoOverlay}
		log.Printf("cache store %s/%s: writer view: %v", storeScope, st.Unit, err)
		noteCacheWriteError(err)
		return cacheUnitView{}, false
	}
	dup, err := unix.Dup(int(store.Fd()))
	if err != nil {
		root.Close()
		removeCacheOverlay(merged)
		os.RemoveAll(viewDir)
		releaseSealedPins(sealed)
		return cacheUnitView{}, false
	}
	a.overlays = append(a.overlays, merged)
	a.viewFiles = append(a.viewFiles, root)
	a.files = append(a.files, root)
	a.sealedPins = append(a.sealedPins, sealed...)
	a.goView = &goViewState{Lowers: labels, Writer: true, merged: merged, upper: upper, writerUpper: upper, store: os.NewFile(uintptr(dup), store.Name())}
	return cacheUnitView{base: root}, true
}

// closeGoView ends this start's Go build-cache view after its container
// exited, before release removes it: it takes the view out of the mount table
// and closes what was opened in it, counts what the upper holds, and then
// either moves a trusted writer's new entries into its store (still held and
// marked) or hands a reader's view to exit (the sealed store's harvest, which
// may take the upper away). It returns the view's record, nil for a start
// without a Go build-cache view.
func (a *cacheAttachment) closeGoView(exit func(*goViewState) string) *goViewState {
	v := a.goView
	if v == nil {
		return nil
	}
	if v.merged != "" {
		closeMounts(a.viewFiles)
		a.viewFiles = nil
		if err := unmountCacheView(v.merged); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			log.Printf("cache view %s: unmount: %v", v.merged, err)
		}
		entries, used, whiteouts, anyUpper := countGoUpperWalk(v.upper)
		v.UpperEntries, v.UpperBytes, v.Whiteouts = &entries, &used, &whiteouts
		switch {
		case v.Writer && v.store != nil:
			var moved uint64
			if anyUpper {
				var lowers []*os.File
				for _, p := range a.sealedPins {
					lowers = append(lowers, p.dir)
				}
				var err error
				moved, err = harvestWriterUpper(v.upper, v.store, lowers)
				if err != nil {
					log.Printf("cache view %s: move into the store: %v", v.merged, err)
				}
			}
			v.Moved = &moved
		default:
			// What the reader used, for the store's idle ages, before the
			// exit hook may take the upper away and before release lets go
			// of the store (and the live trim's record of this view).
			if v.readerStore != nil {
				var n uint64
				if entries > 0 {
					n = copyViewUseTimes(v.upper, v.readerStore)
				}
				v.UsedCopied = &n
			}
			if exit != nil {
				v.Harvest = exit(v)
			}
		}
	}
	out := *v
	out.store, out.readerStore = nil, nil
	return &out
}

// copyViewUseTimes gives a reader view's store what the view used: every
// <64 hex>-a|-d entry its upper holds as a metadata-only copy (Go marking it
// used, which reaches only the view) gives the store's entry of that name
// its mtime, when newer, and never later than now. Nothing is created and no
// data is touched; the store's shards are opened without following
// symlinks. It stops after goUpperCountLimit entries and returns how many
// mtimes it copied.
func copyViewUseTimes(upper string, store *os.File) uint64 {
	up, err := openDirNoFollowPath(upper)
	if err != nil {
		return 0
	}
	defer up.Close()
	// Keep only the (at most 256) shard names, not every file left by a
	// reader at the root. Copy them before returning the dirent buffer.
	var shards []string
	rootBuf := dirWalkBufPool.Get().(*[]byte)
	forEachDirent(int(up.Fd()), *rootBuf, func(name, _ []byte, typ uint8) {
		if (typ == unix.DT_DIR || typ == unix.DT_UNKNOWN) && isSealedShardBytes(name) {
			shards = append(shards, string(name))
		}
	})
	dirWalkBufPool.Put(rootBuf)
	if len(shards) == 0 {
		return 0
	}
	sort.Strings(shards)
	now := time.Now()
	var copied atomic.Uint64
	var seen atomic.Int64
	processShard := func(name string) {
		if seen.Load() >= goUpperCountLimit {
			return
		}
		shard, err := openDirNoFollow(int(up.Fd()), name, filepath.Join(upper, name))
		if err != nil {
			return
		}
		defer shard.Close()
		// Reader exit only updates the store, so the upper can be streamed
		// without collecting and sorting the shard before processing it.
		fd := int(shard.Fd())
		buf := dirWalkBufPool.Get().(*[]byte)
		defer dirWalkBufPool.Put(buf)
		var dst *os.File
		defer func() {
			if dst != nil {
				dst.Close()
			}
		}()
		var localCopied uint64
		done := false
		forEachDirent(fd, *buf, func(e, eNul []byte, typ uint8) {
			if done || seen.Add(1) > goUpperCountLimit {
				done = true
				return
			}
			if (typ != unix.DT_REG && typ != unix.DT_UNKNOWN) || !isSealedEntryBytes(e) || string(e[:2]) != name {
				return
			}
			// Full copies were already statted for accounting. Only a
			// metadata-only copy can supply a time for the store.
			if !isMetacopy(fd, string(e)) {
				return
			}
			var est unix.Stat_t
			if fstatatRaw(fd, eNul, &est, unix.AT_SYMLINK_NOFOLLOW) != 0 || est.Mode&unix.S_IFMT != unix.S_IFREG {
				return
			}
			if dst == nil {
				if dst, err = openDirNoFollow(int(store.Fd()), name, filepath.Join(store.Name(), name)); err != nil {
					done = true
					return
				}
			}
			var sst unix.Stat_t
			if fstatatRaw(int(dst.Fd()), eNul, &sst, unix.AT_SYMLINK_NOFOLLOW) != 0 || sst.Mode&unix.S_IFMT != unix.S_IFREG {
				return
			}
			mt := time.Unix(est.Mtim.Unix())
			if mt.After(now) {
				mt = now
			}
			if !mt.After(time.Unix(sst.Mtim.Unix())) {
				return
			}
			ts := unix.NsecToTimespec(mt.UnixNano())
			if unix.UtimesNanoAt(int(dst.Fd()), string(e), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW) == nil {
				localCopied++
			}
		})
		if localCopied > 0 {
			copied.Add(localCopied)
		}
	}
	workers := min(dfConcurrency, len(shards))
	if workers <= 1 {
		for _, name := range shards {
			processShard(name)
		}
	} else {
		jobs := make(chan string, len(shards))
		for _, name := range shards {
			jobs <- name
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for name := range jobs {
					processShard(name)
				}
			}()
		}
		wg.Wait()
	}
	return copied.Load()
}

func isLowerHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

func isSealedShardBytes(b []byte) bool {
	return len(b) == 2 && isLowerHexByte(b[0]) && isLowerHexByte(b[1])
}

func isSealedShardString(s string) bool {
	return len(s) == 2 && isLowerHexByte(s[0]) && isLowerHexByte(s[1])
}

func isSealedEntryBytes(b []byte) bool {
	if len(b) != 66 || b[64] != '-' || (b[65] != 'a' && b[65] != 'd') {
		return false
	}
	for i := 0; i < 64; i++ {
		if !isLowerHexByte(b[i]) {
			return false
		}
	}
	return true
}

func isSealedEntryString(s string) bool {
	if len(s) != 66 || s[64] != '-' || (s[65] != 'a' && s[65] != 'd') {
		return false
	}
	for i := 0; i < 64; i++ {
		if !isLowerHexByte(s[i]) {
			return false
		}
	}
	return true
}

// countGoUpper counts a Go build-cache view's upper: entry files, the bytes
// every regular file takes, whiteouts. It stops after goUpperCountLimit
// files.
func countGoUpper(upper string) (entries, used, whiteouts uint64) {
	entries, used, whiteouts, _ = countGoUpperWalk(upper)
	return entries, used, whiteouts
}

// countGoUpperWalk walks a Go build-cache view's upper using raw getdents64
// and fstatatRaw with pooled buffers (zero per-entry heap allocations) and
// also reports whether any directory entry existed in upper at all.
func countGoUpperWalk(upper string) (entries, used, whiteouts uint64, anyEntry bool) {
	topFD, err := unix.Open(upper, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, 0, false
	}
	defer unix.Close(topFD)
	var bufs dirBufStack
	defer bufs.release()
	seen := 0
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	account := func(dirFD int, name, nameNul []byte) {
		seen++
		var st unix.Stat_t
		if fstatatRaw(dirFD, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) != 0 {
			return
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			used += uint64(st.Blocks) * 512
			if isSealedEntryBytes(name) {
				entries++
			}
		case unix.S_IFCHR:
			if st.Rdev == 0 {
				whiteouts++
			}
		}
	}
	forEachDirent(topFD, bufs.at(0), func(name, nameNul []byte, dType uint8) {
		anyEntry = true
		if seen >= goUpperCountLimit {
			return
		}
		if !isSealedShardBytes(name) {
			account(topFD, name, nameNul)
			return
		}
		if dType != unix.DT_DIR && dType != unix.DT_UNKNOWN {
			account(topFD, name, nameNul)
			return
		}
		shardFD, errno := openatRaw(topFD, nameNul, dirFlags)
		if errno != 0 {
			account(topFD, name, nameNul)
			return
		}
		forEachDirent(shardFD, bufs.at(1), func(e, eNul []byte, _ uint8) {
			if seen >= goUpperCountLimit {
				return
			}
			account(shardFD, e, eNul)
		})
		_ = unix.Close(shardFD)
	})
	return entries, used, whiteouts, anyEntry
}

const goUpperCountLimit = 1 << 20

// harvestWriterUpper moves what a trusted writer's view wrote into its store:
// each new <64 hex>-a|-d entry of a shard and Go's trim.txt and
// testexpire.txt, renamed in (the upper is on the store's filesystem) at 0666
// without any overlay xattr; an entry a sealed generation already holds is
// left out (the sealed lower shadows it for every view anyway, and the store
// would only hold a duplicate). A metadata-only copy-up (Go refreshing an
// entry's mtime) gives the store's entry that mtime instead of replacing it
// with the empty stub; a whiteout (Go's trim) removes the store's entry.
// Nothing else of the upper is looked at. It returns how many entries moved.
func harvestWriterUpper(upper string, store *os.File, sealed []*os.File) (uint64, error) {
	up, err := openDirNoFollowPath(upper)
	if err != nil {
		return 0, err
	}
	defer up.Close()
	names, err := readDirFd(up)
	if err != nil {
		return 0, err
	}
	var moved atomic.Uint64
	var errMu sync.Mutex
	var errs []error
	addErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		errs = append(errs, e)
		errMu.Unlock()
	}
	move := func(from *os.File, to *os.File, name string, st unix.Stat_t) bool {
		if isMetacopy(int(from.Fd()), name) {
			// Go marking a store entry used; never later than now.
			mt := st.Mtim
			if now := unix.NsecToTimespec(time.Now().UnixNano()); mt.Nano() > now.Nano() {
				mt = now
			}
			_ = unix.UtimesNanoAt(int(to.Fd()), name, []unix.Timespec{mt, mt}, unix.AT_SYMLINK_NOFOLLOW)
			return false
		}
		if err := stripOverlayXattrs(int(from.Fd()), name); err != nil {
			addErr(err)
			return false
		}
		if err := unix.Renameat(int(from.Fd()), name, int(to.Fd()), name); err != nil {
			addErr(fmt.Errorf("move %s: %w", name, err))
			return false
		}
		_ = unix.Fchmodat(int(to.Fd()), name, 0666, 0)
		return true
	}

	shards := make([]string, 0, len(names))
	for _, name := range names {
		var st unix.Stat_t
		if unix.Fstatat(int(up.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			continue
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG && (name == "trim.txt" || name == "testexpire.txt") {
			if move(up, store, name, st) {
				moved.Add(1)
			}
			continue
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR && isSealedShardString(name) {
			shards = append(shards, name)
		}
	}

	processShard := func(name string) {
		shard, err := openDirNoFollow(int(up.Fd()), name, filepath.Join(upper, name))
		if err != nil {
			return
		}
		defer shard.Close()
		entries, _ := readDirFd(shard)
		if len(entries) == 0 {
			return
		}
		// Pre-open each sealed lower's shard directory once per shard so
		// membership checks are single-component Fstatat calls with 0 allocs.
		var lowerShards []*os.File
		if len(sealed) > 0 {
			lowerShards = make([]*os.File, 0, len(sealed))
			for _, d := range sealed {
				if ls, lerr := openDirNoFollow(int(d.Fd()), name, filepath.Join(d.Name(), name)); lerr == nil {
					lowerShards = append(lowerShards, ls)
				}
			}
			defer func() {
				for _, ls := range lowerShards {
					ls.Close()
				}
			}()
		}
		inSealedShard := func(entry string) bool {
			for _, ls := range lowerShards {
				var lst unix.Stat_t
				if unix.Fstatat(int(ls.Fd()), entry, &lst, unix.AT_SYMLINK_NOFOLLOW) == nil && lst.Mode&unix.S_IFMT == unix.S_IFREG {
					return true
				}
			}
			return false
		}
		var dst *os.File
		defer func() {
			if dst != nil {
				dst.Close()
			}
		}()
		var localMoved uint64
		for _, e := range entries {
			if !isSealedEntryString(e) || e[:2] != name {
				continue
			}
			var est unix.Stat_t
			if unix.Fstatat(int(shard.Fd()), e, &est, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			if dst == nil {
				if dst, err = ensureDirAt(store, name, 0777, true, nil); err != nil {
					addErr(err)
					break
				}
			}
			switch {
			case est.Mode&unix.S_IFMT == unix.S_IFCHR && est.Rdev == 0:
				if !inSealedShard(e) {
					_ = unix.Unlinkat(int(dst.Fd()), e, 0)
				}
			case est.Mode&unix.S_IFMT == unix.S_IFREG && !inSealedShard(e):
				if move(shard, dst, e, est) {
					localMoved++
				}
			}
		}
		if localMoved > 0 {
			moved.Add(localMoved)
		}
	}

	workers := min(dfConcurrency, len(shards))
	if workers <= 1 {
		for _, name := range shards {
			processShard(name)
		}
	} else {
		jobs := make(chan string, len(shards))
		for _, name := range shards {
			jobs <- name
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for name := range jobs {
					processShard(name)
				}
			}()
		}
		wg.Wait()
	}
	return moved.Load(), errors.Join(errs...)
}

var xattrListBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 4096)
		return &b
	},
}

func procFDEntryPath(dirfd int, name string) string {
	var stack [128]byte
	b := append(stack[:0], "/proc/self/fd/"...)
	b = strconv.AppendInt(b, int64(dirfd), 10)
	b = append(b, '/')
	b = append(b, name...)
	return string(b)
}

func isMetacopy(dirfd int, name string) bool {
	_, err := unix.Lgetxattr(procFDEntryPath(dirfd, name), "trusted.overlay.metacopy", nil)
	return err == nil || errors.Is(err, unix.ERANGE)
}

func stripOverlayXattrs(dirfd int, name string) error {
	p := procFDEntryPath(dirfd, name)
	bufPtr := xattrListBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer xattrListBufPool.Put(bufPtr)
	n, err := unix.Llistxattr(p, buf)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			return nil
		}
		return err
	}
	for _, x := range bytes.Split(buf[:n], []byte{0}) {
		if bytes.HasPrefix(x, []byte("trusted.overlay.")) || bytes.HasPrefix(x, []byte("user.overlay.")) {
			if err := unix.Lremovexattr(p, string(x)); err != nil && !errors.Is(err, unix.ENODATA) {
				return err
			}
		}
	}
	return nil
}

// sweepWriterViews removes what a crash left of trusted writers' view
// directories on the cache disk (engine start, before any container: none is
// in use). Their stores were marked dirty while they ran, so the crash fence
// has already dealt with what they wrote.
func sweepWriterViews() {
	dir := filepath.Join(cacheRoot, ".views")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}
