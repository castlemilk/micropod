package main

// A container's new anonymous volumes start with what its image has at their
// paths, as dockerd fills a new, empty volume: the files with their owners,
// modes, times, links and extended attributes, and the volume's own
// directory with the owner and mode of the image's. An image's VOLUMEs get
// such volumes (withImageVolumes), and so does a container's own -v PATH.
// kind's node runs with `--volume /var`, and its image's /var (the package
// database, the preloaded Kubernetes images in containerd's store) must be
// there: on an empty /var the node's entrypoint stops at its first
// `update-alternatives`; postgres keeps its data directory's owner. dockerd
// fills them once, at the create; the engine once too, at the container's
// first start, before its process runs. In between the volume is empty to
// anything that looks: another container that mounts it by name, and a
// `docker cp` to or from the path (and a copy into it then leaves it
// unfilled, since only an empty volume is filled). A named volume still
// starts empty (docs/docker-api-coverage.md).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// copyUpLocks serialises the copy-ups of one container: a second start of
// it waits, then finds the volumes filled. volumeCopyUpLocks serialises
// concurrent first-start copy-ups targeting the same empty named volume.
var (
	copyUpLocks       sync.Map // container ID -> *sync.Mutex
	volumeCopyUpLocks sync.Map // volume name -> *sync.Mutex
)

// copyUpFileSlots caps total concurrent file copies across all simultaneous
// volume copy-ups (e.g. a 3-node kind cluster starting 3 nodes at once) so
// ext4's block allocator and VirtioBlk stay saturated without thrashing.
var (
	copyUpSlotsOnce sync.Once
	copyUpFileSlots chan struct{}
)

// copyUpCacheKind classifies immutable image paths whose copy-up result can be
// applied without mounting the image snapshot or running containerd lease/view
// BoltDB commits (e.g. Postgres /var/lib/postgresql/data, Redis /data, or
// absent mount targets). Non-empty directories are never cached here.
type copyUpCacheKind uint8

const (
	copyUpKindAbsent copyUpCacheKind = iota + 1
	copyUpKindEmptyDir
)

type copyUpXattr struct {
	name  string
	value []byte
}

type copyUpMetaEntry struct {
	kind   copyUpCacheKind
	uid    uint32
	gid    uint32
	mode   uint32
	atim   unix.Timespec
	mtim   unix.Timespec
	xattrs []copyUpXattr
}

const maxCopyUpMetaCacheEntries = 1024

type copyUpMetaTable struct {
	dropGen uint64
	count   atomic.Int32
	entries sync.Map // string ("<image>\x00<platform>\x00<target>") -> *copyUpMetaEntry
}

// copyUpMetaCache memoizes immutable empty-directory and absent-path copy-up
// metadata keyed by content-addressed image digest, platform, and target path.
// Scoped to imageLock.dropGeneration() so any image drop cleanly resets it.
type copyUpMetaCache struct {
	table  atomic.Pointer[copyUpMetaTable]
	hits   atomic.Int64
	misses atomic.Int64
}

func copyUpCacheKey(image, platform, target string) string {
	return image + "\x00" + platform + "\x00" + target
}

func (c *copyUpMetaCache) get(dropGen uint64, image, platform, target string) (*copyUpMetaEntry, bool) {
	if c == nil || len(image) <= len("sha256:") || image[:len("sha256:")] != "sha256:" {
		return nil, false
	}
	t := c.table.Load()
	if t == nil || t.dropGen != dropGen {
		return nil, false
	}
	v, ok := t.entries.Load(copyUpCacheKey(image, platform, target))
	if !ok {
		return nil, false
	}
	c.hits.Add(1)
	return v.(*copyUpMetaEntry), true
}

func (c *copyUpMetaCache) put(dropGen uint64, image, platform, target string, entry *copyUpMetaEntry) {
	if c == nil || entry == nil || len(image) <= len("sha256:") || image[:len("sha256:")] != "sha256:" {
		return
	}
	var t *copyUpMetaTable
	for {
		cur := c.table.Load()
		if cur != nil && cur.dropGen == dropGen && cur.count.Load() < maxCopyUpMetaCacheEntries {
			t = cur
			break
		}
		next := &copyUpMetaTable{dropGen: dropGen}
		if c.table.CompareAndSwap(cur, next) {
			t = next
			break
		}
	}
	if _, existed := t.entries.Swap(copyUpCacheKey(image, platform, target), entry); !existed {
		t.count.Add(1)
	}
}

func (c *copyUpMetaCache) snapshot() map[string]int64 {
	if c == nil {
		return nil
	}
	return map[string]int64{
		"hits":   c.hits.Load(),
		"misses": c.misses.Load(),
	}
}

func applyCachedCopyUp(entry *copyUpMetaEntry, dst string) error {
	if entry == nil || entry.kind == copyUpKindAbsent {
		return nil
	}
	if err := copiedOwner(unix.Lchown(dst, int(entry.uid), int(entry.gid))); err != nil {
		return err
	}
	if err := os.Chmod(dst, os.FileMode(entry.mode&0o7777)|fileModeBits(entry.mode)); err != nil {
		return err
	}
	for _, xa := range entry.xattrs {
		_ = unix.Lsetxattr(dst, xa.name, xa.value, 0)
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, dst, []unix.Timespec{entry.atim, entry.mtim}, unix.AT_SYMLINK_NOFOLLOW)
}

func copyUpSlots() chan struct{} {
	copyUpSlotsOnce.Do(func() {
		n := min(max(runtime.GOMAXPROCS(0), 4), 8)
		copyUpFileSlots = make(chan struct{}, n)
	})
	return copyUpFileSlots
}

// copyUpVolumes fills each of container c's own anonymous volumes that is
// still empty with what c's image has at the volume's path, once: after
// that (c.VolumesFilled) it does nothing, so a volume c's own process
// emptied is not filled again at its next start, as dockerd fills a volume
// only at the create. A path the image does not have, or has as anything
// but a directory, leaves the volume empty, as dockerd does. A copy that
// fails leaves c unfilled, for its next start.
func (s *dockerEngine) copyUpVolumes(c *dockerContainer) (err error) {
	s.mu.Lock()
	spec, image, platform, filled := c.Config, c.ImageID, c.ImagePlatform, c.VolumesFilled
	s.mu.Unlock()
	if filled || image == "" {
		return nil
	}
	mounts, mErr := spec.mounts()
	if mErr != nil || len(mounts) == 0 {
		return nil
	}
	lock, _ := copyUpLocks.LoadOrStore(c.ID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	s.mu.Lock()
	filled = c.VolumesFilled // a start that held the lock first filled them
	s.mu.Unlock()
	if filled {
		return nil
	}
	type fill struct{ volume, target string }
	var fills []fill
	for _, m := range mounts {
		if m.Type != "volume" || m.ReadOnly || m.NoCopy || m.subpath() != "" || m.copiedFrom != "" {
			continue
		}
		if _, _, shared := legacyCacheVolume(m.Source); shared {
			continue
		}
		if _, shared := sharedCachePath(m.Source); shared {
			continue
		}
		// Anonymous volumes are copied up only for the container that created them;
		// named volumes are copied up whenever still empty (matching dockerd unless nocopy).
		if anonymousVolumeName(m.Source) && !slices.Contains(spec.AnonymousVolumes, m.Source) {
			continue
		}
		if entries, err := os.ReadDir(volumePath(m.Source)); err == nil && len(entries) == 0 {
			fills = append(fills, fill{m.Source, filepath.Clean(m.Target)})
		}
	}
	// The start that follows saves the record, and with it the mark.
	defer func() {
		if err == nil {
			s.mu.Lock()
			c.VolumesFilled = true
			s.mu.Unlock()
		}
	}()
	if len(fills) == 0 {
		return nil
	}
	if platform == "" {
		platform = "linux/arm64"
	}

	dropGen := s.imageLock.dropGeneration()
	type cachedFill struct {
		fill
		entry *copyUpMetaEntry
	}
	var cachedFills []cachedFill
	var uncachedFills []fill
	for _, f := range fills {
		if entry, ok := s.copyUpCache.get(dropGen, image, platform, f.target); ok {
			cachedFills = append(cachedFills, cachedFill{fill: f, entry: entry})
		} else {
			uncachedFills = append(uncachedFills, f)
		}
	}

	for _, cf := range cachedFills {
		vlock, _ := volumeCopyUpLocks.LoadOrStore(cf.volume, &sync.Mutex{})
		vlock.(*sync.Mutex).Lock()
		entries, rerr := os.ReadDir(volumePath(cf.volume))
		if rerr != nil || len(entries) > 0 {
			vlock.(*sync.Mutex).Unlock()
			continue
		}
		cerr := applyCachedCopyUp(cf.entry, volumePath(cf.volume))
		vlock.(*sync.Mutex).Unlock()
		if cerr != nil {
			return fmt.Errorf("volume copy-up of the image's %s: %w", cf.target, cerr)
		}
	}
	if len(uncachedFills) == 0 {
		return nil
	}
	s.copyUpCache.misses.Add(int64(len(uncachedFills)))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	rootFD, cleanup, err := s.openCopyUpRoot(ctx, c.ID, image, platform)
	if err != nil {
		return err
	}
	defer cleanup()

	for _, f := range uncachedFills {
		vlock, _ := volumeCopyUpLocks.LoadOrStore(f.volume, &sync.Mutex{})
		vlock.(*sync.Mutex).Lock()
		// Re-check emptiness under per-volume lock in case another container populated it first.
		entries, rerr := os.ReadDir(volumePath(f.volume))
		if rerr != nil || len(entries) > 0 {
			vlock.(*sync.Mutex).Unlock()
			continue
		}
		begin := time.Now()
		files, bytes, meta, cerr := copyImagePathFDWithMeta(rootFD, f.target, volumePath(f.volume))
		vlock.(*sync.Mutex).Unlock()
		if files > 0 {
			noteVolumeWritten(f.volume)
		}
		if cerr != nil {
			return fmt.Errorf("volume copy-up of the image's %s: %w", f.target, cerr)
		}
		if meta != nil && s.imageLock.dropGeneration() == dropGen {
			s.copyUpCache.put(dropGen, image, platform, f.target, meta)
		}
		if files > 0 {
			log.Printf("volume copy-up: container %.12s: the image's %s into volume %.12s: %d files, %d MiB in %s", c.ID, f.target, f.volume, files, bytes>>20, time.Since(begin).Round(time.Millisecond))
		}
	}
	return nil
}

// openCopyUpRoot mounts the container's image read-only and returns an open
// directory FD for its root. Prefers containerd's in-process snapshot view
// with a detached kernel overlay mount (no ctr subprocesses and no shared
// mount-namespace umount contention across concurrent node starts), falling
// back to `ctr images mount` when snapshots/leases aren't wired or the layout
// cannot be mounted directly.
func (s *dockerEngine) openCopyUpRoot(ctx context.Context, containerID, image, platform string) (int, func(), error) {
	if s.node.snapshots != nil && s.node.leases != nil && s.node.images != nil && fullContainerID.MatchString(containerID) {
		viewCtx := dockerRootFSContext(ctx)
		parent, snapshot, mounts, vErr, err := s.prepareImageView(viewCtx, "copy-up view of "+image, containerID, image)
		if err != nil {
			return -1, nil, err
		}
		if vErr == nil {
			rootFile, mErr := mountArchiveSnapshot(mounts, true)
			if mErr == nil {
				if parent != "" {
					if rErr := snapshot.remove(snapshot.leased(viewCtx)); rErr == nil {
						snapshot.pending = false
					}
				}
				cleanup := func() {
					_ = rootFile.Close()
					if cErr := snapshot.close(viewCtx); cErr != nil {
						log.Printf("volume copy-up: release snapshot %s: %v", snapshot.key, cErr)
					}
				}
				return int(rootFile.Fd()), cleanup, nil
			}
			_ = snapshot.close(viewCtx)
		}
	}

	if err := os.MkdirAll(probeRoot, 0o700); err != nil {
		return -1, nil, err
	}
	root, err := os.MkdirTemp(probeRoot, "v")
	if err != nil {
		return -1, nil, err
	}
	if _, err := runCtr(ctx, "images", "mount", "--platform", platform, image, root); err != nil {
		_ = os.Remove(root)
		return -1, nil, fmt.Errorf("volume copy-up: mount the image: %w", err)
	}
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		done, stop := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = runCtr(done, "images", "unmount", "--rm", root)
		stop()
		_ = os.Remove(root)
		return -1, nil, err
	}
	cleanup := func() {
		_ = unix.Close(fd)
		done, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if _, err := runCtr(done, "images", "unmount", "--rm", root); err != nil {
			log.Printf("volume copy-up: %v", err)
		}
		_ = os.Remove(root)
	}
	return fd, cleanup, nil
}

// copyImagePath copies the directory target of the root file system at
// root into the empty directory dst: every file, directory, symbolic link,
// device and pipe with its mode, owner, times and extended attributes, and
// hard links as links. target is resolved inside root (a symbolic link in
// the image never leads out of it), and nothing in the copy is followed.
func copyImagePath(root, target, dst string) (files int, size int64, err error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, err
	}
	defer unix.Close(rootFD)
	return copyImagePathFD(rootFD, target, dst)
}

type copyFileJob struct {
	src string
	dst string
	st  unix.Stat_t
}

type copyDirMeta struct {
	src string
	dst string
	st  unix.Stat_t
}

type copyHardLink struct {
	first string
	to    string
}

func copyImagePathFD(rootFD int, target, dst string) (files int, size int64, err error) {
	files, size, _, err = copyImagePathFDWithMeta(rootFD, target, dst)
	return files, size, err
}

func copyImagePathFDWithMeta(rootFD int, target, dst string) (files int, size int64, cached *copyUpMetaEntry, err error) {
	rel, err := filepath.Rel("/", filepath.Join("/", target))
	if err != nil {
		return 0, 0, nil, err
	}
	srcFD, err := unix.Openat2(rootFD, rel, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
	if errors.Is(err, unix.ENOENT) {
		return 0, 0, &copyUpMetaEntry{kind: copyUpKindAbsent}, nil
	}
	if err != nil {
		return 0, 0, nil, err
	}
	defer unix.Close(srcFD)
	var st unix.Stat_t
	if err := unix.Fstat(srcFD, &st); err != nil {
		return 0, 0, nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, 0, &copyUpMetaEntry{kind: copyUpKindAbsent}, nil
	}
	// The directory the descriptor holds: what WalkDir and Lstat see below
	// it is the image's, never a link followed.
	src := "/proc/self/fd/" + strconv.Itoa(srcFD) + "/."
	links := map[[2]uint64]string{}
	var jobs []copyFileJob
	var dirs []copyDirMeta
	var deferredLinks []copyHardLink

	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		r, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, r)
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if r != "." {
				if err := os.Mkdir(to, 0o700); err != nil {
					return err
				}
			}
			// Finalize ownership, permissions, xattrs and timestamps bottom-up
			// after children are written so read-only dirs still accept entries
			// and we avoid a second full WalkDir pass.
			dirs = append(dirs, copyDirMeta{src: p, dst: to, st: st})
			return nil
		case unix.S_IFREG:
			key := [2]uint64{st.Dev, st.Ino}
			if first, ok := links[key]; ok && st.Nlink > 1 {
				files++
				deferredLinks = append(deferredLinks, copyHardLink{first: first, to: to})
				return nil
			}
			files++
			jobs = append(jobs, copyFileJob{src: p, dst: to, st: st})
			if st.Nlink > 1 {
				links[key] = to
			}
			return nil
		case unix.S_IFLNK:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			files++
			if err := os.Symlink(link, to); err != nil {
				return err
			}
			if err := copiedOwner(unix.Lchown(to, int(st.Uid), int(st.Gid))); err != nil {
				return err
			}
			copyXattrs(p, to)
			return unix.UtimesNanoAt(unix.AT_FDCWD, to, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
		case unix.S_IFCHR, unix.S_IFBLK, unix.S_IFIFO:
			if err := unix.Mknod(to, st.Mode, int(st.Rdev)); err != nil {
				return err
			}
			files++
			if err := copiedOwner(unix.Lchown(to, int(st.Uid), int(st.Gid))); err != nil {
				return err
			}
			if err := os.Chmod(to, os.FileMode(st.Mode&0o7777)|fileModeBits(st.Mode)); err != nil {
				return err
			}
			copyXattrs(p, to)
			return unix.UtimesNanoAt(unix.AT_FDCWD, to, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
		default:
			return nil // a socket: dockerd's copy leaves it out too
		}
	})
	if err != nil {
		return files, size, nil, err
	}

	copiedBytes, err := copyRegularFilesParallel(jobs)
	size += copiedBytes
	if err != nil {
		return files, size, nil, err
	}

	for _, l := range deferredLinks {
		if err := os.Link(l.first, l.to); err != nil {
			return files, size, nil, err
		}
	}

	emptyDir := files == 0 && len(dirs) == 1 && len(jobs) == 0 && len(deferredLinks) == 0
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := copiedOwner(unix.Lchown(d.dst, int(d.st.Uid), int(d.st.Gid))); err != nil {
			return files, size, nil, err
		}
		if err := os.Chmod(d.dst, os.FileMode(d.st.Mode&0o7777)|fileModeBits(d.st.Mode)); err != nil {
			return files, size, nil, err
		}
		if emptyDir {
			xattrs := readXattrs(d.src)
			for _, xa := range xattrs {
				_ = unix.Lsetxattr(d.dst, xa.name, xa.value, 0)
			}
			cached = &copyUpMetaEntry{
				kind:   copyUpKindEmptyDir,
				uid:    d.st.Uid,
				gid:    d.st.Gid,
				mode:   d.st.Mode,
				atim:   d.st.Atim,
				mtim:   d.st.Mtim,
				xattrs: xattrs,
			}
		} else {
			copyXattrs(d.src, d.dst)
		}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, d.dst, []unix.Timespec{d.st.Atim, d.st.Mtim}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return files, size, nil, err
		}
	}
	return files, size, cached, nil
}

func copyRegularFilesParallel(jobs []copyFileJob) (int64, error) {
	if len(jobs) == 0 {
		return 0, nil
	}
	slots := copyUpSlots()
	if len(jobs) == 1 {
		slots <- struct{}{}
		defer func() { <-slots }()
		buf := make([]byte, 256<<10)
		return copyRegularFileJob(jobs[0], buf)
	}
	workers := min(cap(slots), len(jobs))
	var idx atomic.Int64
	var total atomic.Int64
	var failed atomic.Bool
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		failed.Store(true)
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for !failed.Load() {
				i := int(idx.Add(1) - 1)
				if i >= len(jobs) {
					return
				}
				slots <- struct{}{}
				n, err := copyRegularFileJob(jobs[i], buf)
				<-slots
				total.Add(n)
				if err != nil {
					recordErr(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	return total.Load(), firstErr
}

func copyRegularFileJob(j copyFileJob, buf []byte) (int64, error) {
	in, err := os.OpenFile(j.src, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(j.dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := copyFileBytes(out, in, j.st.Size, buf)
	if err != nil {
		_ = out.Close()
		return n, err
	}
	// Ownership first: chown clears setuid/setgid bits on Linux.
	if err := copiedOwner(unix.Fchown(int(out.Fd()), int(j.st.Uid), int(j.st.Gid))); err != nil {
		_ = out.Close()
		return n, err
	}
	if err := unix.Fchmod(int(out.Fd()), j.st.Mode&0o7777); err != nil {
		_ = out.Close()
		return n, err
	}
	copyXattrsFD(int(in.Fd()), int(out.Fd()))
	if err := out.Close(); err != nil {
		return n, err
	}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, j.dst, []unix.Timespec{j.st.Atim, j.st.Mtim}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return n, err
	}
	return n, nil
}

// copyFileBytes copies from in to out using kernel copy_file_range when
// available, falling back to io.CopyBuffer with a reusable large buffer.
func copyFileBytes(out, in *os.File, expected int64, buf []byte) (int64, error) {
	if expected == 0 {
		return 0, nil
	}
	inFD, outFD := int(in.Fd()), int(out.Fd())
	var written int64
	for {
		chunk := 1 << 24 // 16 MiB per syscall keeps signals/cancellation responsive
		if rem := expected - written; rem > 0 && rem < int64(chunk) {
			chunk = int(rem)
		}
		n, err := unix.CopyFileRange(inFD, nil, outFD, nil, chunk, 0)
		if n > 0 {
			written += int64(n)
			if expected > 0 && written >= expected {
				// Confirm EOF (in case expected was stale, keep looping if needed).
				n2, err2 := unix.CopyFileRange(inFD, nil, outFD, nil, 1, 0)
				if err2 == nil && n2 == 0 {
					return written, nil
				}
				if n2 > 0 {
					written += int64(n2)
					continue
				}
				if err2 != nil && !errors.Is(err2, unix.EINTR) {
					err = err2
				} else {
					continue
				}
			}
			if err == nil {
				continue
			}
		}
		if err == nil && n == 0 {
			return written, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if written == 0 && (errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP)) {
			return io.CopyBuffer(out, in, buf)
		}
		if written > 0 && (errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP)) {
			more, copyErr := io.CopyBuffer(out, in, buf)
			return written + more, copyErr
		}
		return written, err
	}
}

// copiedOwner is a copy's chown error, except where an engine in its own
// user namespace (MICROPOD_ENGINE_ROOTLESS: one uid maps, its own) cannot
// give a file the image's owner: the file then stays the engine's, which is
// the container's root there.
func copiedOwner(err error) error {
	if err != nil && privateRootless() && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM)) {
		return nil
	}
	return err
}

// fileModeBits are the setuid, setgid and sticky bits of a stat mode as
// os.FileMode spells them (os.Chmod reads them from there, not from the
// permission bits).
func fileModeBits(mode uint32) os.FileMode {
	var m os.FileMode
	if mode&unix.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

func readXattrs(from string) []copyUpXattr {
	size, err := unix.Llistxattr(from, nil)
	if err != nil || size <= 0 {
		return nil
	}
	buf := make([]byte, size)
	if size, err = unix.Llistxattr(from, buf); err != nil {
		return nil
	}
	var out []copyUpXattr
	for _, name := range splitXattrNames(buf[:size]) {
		n, err := unix.Lgetxattr(from, name, nil)
		if err != nil {
			continue
		}
		value := make([]byte, n)
		if n, err = unix.Lgetxattr(from, name, value); err != nil {
			continue
		}
		out = append(out, copyUpXattr{name: name, value: value[:n]})
	}
	return out
}

// copyXattrs copies from's extended attributes to to, as far as the file
// system takes them (file capabilities, ACLs, a nested overlay's own).
func copyXattrs(from, to string) {
	for _, xa := range readXattrs(from) {
		_ = unix.Lsetxattr(to, xa.name, xa.value, 0)
	}
}

func copyXattrsFD(fromFD, toFD int) {
	size, err := unix.Flistxattr(fromFD, nil)
	if err != nil || size <= 0 {
		return
	}
	buf := make([]byte, size)
	if size, err = unix.Flistxattr(fromFD, buf); err != nil {
		return
	}
	for _, name := range splitXattrNames(buf[:size]) {
		n, err := unix.Fgetxattr(fromFD, name, nil)
		if err != nil {
			continue
		}
		value := make([]byte, n)
		if n, err = unix.Fgetxattr(fromFD, name, value); err != nil {
			continue
		}
		_ = unix.Fsetxattr(toFD, name, value[:n], 0)
	}
}

func splitXattrNames(b []byte) []string {
	var names []string
	for len(b) > 0 {
		i := slices.Index(b, 0)
		if i < 0 {
			i = len(b)
		}
		if i > 0 {
			names = append(names, string(b[:i]))
		}
		if i == len(b) {
			break
		}
		b = b[i+1:]
	}
	return names
}
