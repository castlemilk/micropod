package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The sealed rig-wide Go build store ("L0 gobuild"). The engine's own seeder
// (caches_seed_linux.go) is its only writer: no container, label, alias
// volume, scope name or Docker API call has a path to it. Every Go build-cache
// view of every tier takes its current generations as its top lowers
// (openReaderView), above the project's own store.
//
//	sealed/                                      root 0700, beside scopes/ (never below it)
//	  gobuild/<key>/<series>/                    key: first 32 hex of the toolchain image ID
//	    current -> gen-000007                    replaced by rename(2) of current.tmp
//	    gen-000007/                              never modified once named: 00..ff/<64hex>-a|-d
//	                                             and nothing else (no trim.txt: Go's trim
//	                                             bookkeeping is the store's or the view's own);
//	                                             dirs 0777 and files 0666, root-owned (only
//	                                             ever reached as an overlay lower); every
//	                                             -a/-d dated 2100-01-01
//	    .gen-000008.tmp/                         a publish in progress
//	  .staging-<rand>/{upper,work,merged,lower,gomod,in,out}   one seed in progress
//	  .trash/                                    generations GC took, emptied after
//	  .meta/seed.lock                            LOCK_EX: one publish or GC at a time
//	  .meta/<key>/<series>/gen-000007.lock       LOCK_SH by every view and seed over it;
//	                                             LOCK_EX|LOCK_NB by GC
//	  .meta/<key>/<series>/gen-000007.json       its manifest
//	  .meta/<key>/<series>/next                  the next generation number
//	  .meta/<key>/state.json                     the toolchain and its batches
//	  .meta/<key>/batches/<id>.names             the entry names a batch added
//
// A key has two series: std (the standard library, one batch per build
// configuration) and mod (public third-party modules). They are separate
// lowers, every key's std above every key's mod, and a batch may only add
// names: a staged name that already exists, with other content, in a
// generation the batch was built over or in a std generation of any key (for
// a modules batch, in any current generation of any key) refuses the batch,
// so a modules batch never replaces or shadows a standard-library entry.

const (
	sealedSeriesStd = "std"
	sealedSeriesMod = "mod"
)

var (
	sealedKeyName   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	sealedGenName   = regexp.MustCompile(`^gen-[0-9]{6}$`)
	sealedEntryName = regexp.MustCompile(`^[0-9a-f]{64}-[ad]$`)
	sealedShardName = regexp.MustCompile(`^[0-9a-f]{2}$`)
)

// sealedEntryTime is the mtime every published entry gets. Go refreshes an
// entry's mtime only when it is at least an hour old and trims only entries
// over five days old (cmd/go/internal/cache), so a reader never copies up or
// whites out a sealed entry.
var sealedEntryTime = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// Limits a staged batch is held to (validateSealedStaging).
const (
	sealedMaxEntryBytes = 512 << 20
	// Go's action entry: "v1 <64 hex> <64 hex> <20 digits> <20 digits>\n".
	sealedActionEntrySize = 2 + 1 + 64 + 1 + 64 + 1 + 20 + 1 + 20 + 1
)

func sealedRoot() string { return filepath.Join(cacheRoot, "sealed") }

func sealedMetaDir(parts ...string) string {
	return filepath.Join(append([]string{sealedRoot(), ".meta"}, parts...)...)
}

// sealedKeyOf is the key of a toolchain image: the first 32 hex digits of its
// image ID (the config digest), "" for anything else.
func sealedKeyOf(imageID string) string {
	h := strings.TrimPrefix(imageID, "sha256:")
	if len(h) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(h); err != nil {
		return ""
	}
	return h[:32]
}

// ---- reading: the generations a view takes ----

// sealedGenPin is one view's or seed's hold on a published generation: its
// lock LOCK_SH, taken before the generation is opened and held until the
// view is gone, so GC never removes a generation under a mounted lower.
type sealedGenPin struct {
	key, series, gen string
	dir              *os.File
	lock             *os.File
}

func (p sealedGenPin) label() string {
	return "sealed:" + p.key[:12] + "/" + p.series + "@" + p.gen
}

func (p sealedGenPin) release() {
	if p.dir != nil {
		p.dir.Close()
	}
	if p.lock != nil {
		p.lock.Close()
	}
}

func releaseSealedPins(pins []sealedGenPin) {
	for _, p := range pins {
		p.release()
	}
}

// sealedPinWait bounds how long a pin waits for GC's LOCK_EX (held for two
// renames and two unlinks) before it resolves current again.
const sealedPinWait = 50 * time.Millisecond

// pinSealedCurrent resolves current of one series without following any
// symlink but current itself (whose target must name a generation), takes the
// generation's lock LOCK_SH and opens it. ok is false when the series has no
// current generation. A generation GC took between the resolve and the lock
// is resolved again, at most three times.
func pinSealedCurrent(key, series string) (sealedGenPin, bool, error) {
	if !sealedKeyName.MatchString(key) || (series != sealedSeriesStd && series != sealedSeriesMod) {
		return sealedGenPin{}, false, fmt.Errorf("invalid sealed series %q/%q", key, series)
	}
	seriesPath := filepath.Join(sealedRoot(), "gobuild", key, series)
	for attempt := 0; attempt < 3; attempt++ {
		dir, err := openDirNoFollowPath(seriesPath)
		if errors.Is(err, unix.ENOENT) {
			return sealedGenPin{}, false, nil
		} else if err != nil {
			return sealedGenPin{}, false, err
		}
		gen, err := readlinkAt(dir, "current")
		if errors.Is(err, unix.ENOENT) {
			dir.Close()
			return sealedGenPin{}, false, nil
		} else if err != nil {
			dir.Close()
			return sealedGenPin{}, false, err
		}
		if !sealedGenName.MatchString(gen) {
			dir.Close()
			return sealedGenPin{}, false, fmt.Errorf("sealed %s/%s: current names %q", key, series, gen)
		}
		lock, err := lockSealedGen(key, series, gen, false, sealedPinWait)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EWOULDBLOCK) {
			dir.Close()
			continue
		} else if err != nil {
			dir.Close()
			return sealedGenPin{}, false, err
		}
		genDir, err := openDirNoFollow(int(dir.Fd()), gen, filepath.Join(seriesPath, gen))
		dir.Close()
		if errors.Is(err, unix.ENOENT) {
			lock.Close()
			continue
		} else if err != nil {
			lock.Close()
			return sealedGenPin{}, false, err
		}
		return sealedGenPin{key: key, series: series, gen: gen, dir: genDir, lock: lock}, true, nil
	}
	return sealedGenPin{}, false, fmt.Errorf("sealed %s/%s: current kept moving", key, series)
}

// pinSealedLowers pins the current generation of every series of every key
// that has one: the lowers of a view, every key's std above every key's mod
// (keys sorted within each), so no modules generation of one toolchain sits
// above the standard library of another. A series that cannot be pinned is
// left out (logged): a view without it only misses.
func pinSealedLowers() []sealedGenPin {
	return pinSealedSeries(sealedKeysOnDisk(), sealedSeriesStd, sealedSeriesMod)
}

// pinSealedSeries pins the current generation of each series, in that
// order, of every key that has one.
func pinSealedSeries(keys []string, seriesOrder ...string) []sealedGenPin {
	var pins []sealedGenPin
	for _, series := range seriesOrder {
		for _, key := range keys {
			p, ok, err := pinSealedCurrent(key, series)
			if err != nil {
				log.Printf("sealed gobuild %s/%s: %v", key, series, err)
				continue
			}
			if ok {
				pins = append(pins, p)
			}
		}
	}
	return pins
}

// sealedKeysOnDisk lists the keys below sealed/gobuild, sorted.
func sealedKeysOnDisk() []string {
	entries, err := os.ReadDir(filepath.Join(sealedRoot(), "gobuild"))
	if err != nil {
		return nil
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() && sealedKeyName.MatchString(e.Name()) {
			keys = append(keys, e.Name())
		}
	}
	sort.Strings(keys)
	return keys
}

func openDirNoFollowPath(p string) (*os.File, error) {
	return openDirNoFollow(unix.AT_FDCWD, p, p)
}

func readlinkAt(dir *os.File, name string) (string, error) {
	buf := make([]byte, 64)
	n, err := unix.Readlinkat(int(dir.Fd()), name, buf)
	if err != nil {
		return "", err
	}
	if n >= len(buf) {
		return "", fmt.Errorf("%s/%s: link target too long", dir.Name(), name)
	}
	return string(buf[:n]), nil
}

// lockSealedGen takes a generation's lock without creating it (a view never
// creates anything below sealed/): LOCK_SH for a view or seed, retrying a
// busy lock every millisecond for up to wait; LOCK_EX|LOCK_NB for GC.
func lockSealedGen(key, series, gen string, exclusive bool, wait time.Duration) (*os.File, error) {
	p := sealedMetaDir(key, series, gen+".lock")
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	how := unix.LOCK_SH | unix.LOCK_NB
	if exclusive {
		how = unix.LOCK_EX | unix.LOCK_NB
	}
	deadline := time.Now().Add(wait)
	for {
		err = unix.Flock(int(f.Fd()), how)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			f.Close()
			return nil, err
		}
		time.Sleep(time.Millisecond)
	}
}

// ---- validation of a staged batch ----

// sealedStaged is what validation kept of a seed's upper directory.
type sealedStaged struct {
	// names: shard -> entry names to publish, each an -a whose -d exists
	// (staged or in a lower) or a -d such an -a names.
	names map[string][]string
	files uint64
	bytes uint64
	// dropped counts entries left out without refusing the batch: an
	// incomplete -a (a seed killed mid-write), an -a whose -d is nowhere, a
	// -d no staged -a names.
	dropped map[string]int
}

func (s *sealedStaged) drop(why string) {
	if s.dropped == nil {
		s.dropped = map[string]int{}
	}
	s.dropped[why]++
}

// errSealedRefused is a batch validation refused: something in the staged
// upper that no run of the toolchain explains (sealed invariant S8).
type errSealedRefused struct{ why string }

func (e errSealedRefused) Error() string { return "staged batch refused: " + e.why }

func refuse(format string, args ...any) error {
	return errSealedRefused{why: fmt.Sprintf(format, args...)}
}

// validateSealedStaging checks a seed's upper directory (unmounted) before
// anything of it is published. Allowed: the 256 shard directories, Go's
// trim.txt, README and testexpire.txt at the top (skipped), and in each shard
// regular files named <64 hex>-a|-d of that shard, with one link, no overlay
// xattr, at most sealedMaxEntryBytes. Anything else refuses the whole batch:
// a whiteout or other device, a symlink, a directory below a shard, a new
// file with overlay state (an xattr), any other name; a staged name that
// exists in a generation the batch was built over with other content than
// it has there (a batch may only add; the same entry written again is
// dropped); an -a whose action is not its name; a staged -d an -a names whose
// sha256 is not its name or whose size is not the -a's. Incomplete entries
// are dropped and counted, never published. shadow are generations the
// batch was not built over that sit above or beside its series in every
// view (other keys' std, and for a modules batch other keys' mod): a staged
// name one of them holds is refused or dropped as for lowers, but a -d there
// does not complete a staged -a (those generations go with their own key).
func validateSealedStaging(upper *os.File, lowers []*os.File, shadow ...*os.File) (sealedStaged, error) {
	out := sealedStaged{names: map[string][]string{}}
	top, err := readDirFd(upper)
	if err != nil {
		return out, err
	}
	type staged struct {
		shard, name string
		size        int64
	}
	var actions, outputs []staged
	present := map[string]int64{} // staged name -> size
	for _, name := range top {
		var st unix.Stat_t
		if err := unix.Fstatat(int(upper.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return out, err
		}
		switch {
		case st.Mode&unix.S_IFMT == unix.S_IFDIR && sealedShardName.MatchString(name):
		case st.Mode&unix.S_IFMT == unix.S_IFREG && (name == "trim.txt" || name == "README" || name == "testexpire.txt"):
			if err := checkNoOverlayXattrs(int(upper.Fd()), name); err != nil {
				return out, err
			}
			continue
		default:
			return out, refuse("unexpected %s at the top: %q", fileKind(st.Mode), name)
		}
		// A shard directory's own overlay state (the origin of a copied-up
		// directory, an opaque flag) is never published: the new
		// generation's directories are made fresh and only files move.
		shard, err := openDirNoFollow(int(upper.Fd()), name, filepath.Join(upper.Name(), name))
		if err != nil {
			return out, err
		}
		entries, err := readDirFd(shard)
		if err != nil {
			shard.Close()
			return out, err
		}
		for _, e := range entries {
			var est unix.Stat_t
			if err := unix.Fstatat(int(shard.Fd()), e, &est, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				shard.Close()
				return out, err
			}
			if est.Mode&unix.S_IFMT != unix.S_IFREG {
				shard.Close()
				return out, refuse("%s in shard %s: %q", fileKind(est.Mode), name, e)
			}
			if !sealedEntryName.MatchString(e) || e[:2] != name {
				shard.Close()
				return out, refuse("unexpected name %s/%s", name, e)
			}
			if est.Nlink != 1 {
				shard.Close()
				return out, refuse("%s/%s has %d links", name, e, est.Nlink)
			}
			if est.Size > sealedMaxEntryBytes {
				shard.Close()
				return out, refuse("%s/%s is %d bytes", name, e, est.Size)
			}
			var holder *os.File
			own := false
			for i, l := range append(append([]*os.File{}, lowers...), shadow...) {
				if _, ok := statInLower(l, name, e); ok {
					holder, own = l, i < len(lowers)
					break
				}
			}
			if holder != nil {
				// A name a generation the batch builds on (or one above it
				// in every view) already holds: Go wrote it again (it
				// re-puts the cached identity of the C compiler on every
				// build that runs it, measured). Anything but the same
				// entry would replace what every view reads, and refuses
				// the batch. The same entry again is dropped when the
				// batch's own key holds it; another toolchain's (outputs
				// are content-addressed, and a patch release compiles most
				// of the standard library to the same bytes: 773 of them
				// for go1.27.3 beside go1.27.4, measured) is kept, as the
				// batch's actions name it and that generation goes with
				// its own key.
				same, err := sameAsLower(shard, holder, name, e)
				if err != nil {
					shard.Close()
					return out, err
				}
				if !same {
					shard.Close()
					return out, refuse("%s/%s would replace an entry of a lower generation", name, e)
				}
				if own {
					out.drop("unchanged-rewrite")
					continue
				}
			}
			if err := checkNoOverlayXattrs(int(shard.Fd()), e); err != nil {
				shard.Close()
				return out, err
			}
			s := staged{name, e, est.Size}
			present[e] = est.Size
			if strings.HasSuffix(e, "-a") {
				actions = append(actions, s)
			} else {
				outputs = append(outputs, s)
			}
		}
		shard.Close()
	}
	keep := map[string]bool{}
	for _, a := range actions {
		b, err := readSmallAt(upper, a.shard+"/"+a.name, sealedActionEntrySize+1)
		if err != nil {
			return out, err
		}
		action, output, size, ok := parseActionEntry(b)
		if !ok {
			out.drop("incomplete-action")
			continue
		}
		if action+"-a" != a.name {
			return out, refuse("%s/%s names action %s", a.shard, a.name, action)
		}
		dname := output + "-d"
		if have, staged := present[dname]; staged {
			if have != size {
				return out, refuse("%s/%s names %s of %d bytes; it has %d", a.shard, a.name, dname, size, have)
			}
			sum, err := sha256At(upper, dname[:2]+"/"+dname)
			if err != nil {
				return out, err
			}
			if sum != output {
				return out, refuse("%s holds content of sha256 %s", dname, sum)
			}
			keep[dname] = true
		} else {
			found := false
			for _, l := range lowers {
				if lsize, ok := statInLower(l, dname[:2], dname); ok {
					if lsize != size {
						return out, refuse("%s/%s names %s of %d bytes; a lower has %d", a.shard, a.name, dname, size, lsize)
					}
					found = true
					break
				}
			}
			if !found {
				out.drop("action-without-output")
				continue
			}
		}
		keep[a.name] = true
	}
	for _, o := range outputs {
		if !keep[o.name] {
			out.drop("output-without-action")
		}
	}
	for _, list := range [][]staged{actions, outputs} {
		for _, s := range list {
			if keep[s.name] {
				out.names[s.shard] = append(out.names[s.shard], s.name)
				out.files++
				out.bytes += uint64(s.size)
			}
		}
	}
	return out, nil
}

// sameAsLower reports whether a staged entry says what the lower's entry of
// that name says: for an -a the same action, output and size (Go's time
// field aside), for a -d the same bytes.
func sameAsLower(shard, lower *os.File, shardName, name string) (bool, error) {
	staged, err := readSmallAt(shard, name, sealedActionEntrySize+1)
	if strings.HasSuffix(name, "-d") {
		sum, err := sha256At(shard, name)
		if err != nil {
			return false, err
		}
		lsize, _ := statInLower(lower, shardName, name)
		var st unix.Stat_t
		if err := unix.Fstatat(int(shard.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, err
		}
		return sum+"-d" == name && st.Size == lsize, nil
	}
	if err != nil {
		return false, err
	}
	low, err := readSmallAt(lower, shardName+"/"+name, sealedActionEntrySize+1)
	if err != nil {
		return false, err
	}
	a1, o1, n1, ok1 := parseActionEntry(staged)
	a2, o2, n2, ok2 := parseActionEntry(low)
	return ok1 && ok2 && a1 == a2 && o1 == o2 && n1 == n2, nil
}

func fileKind(mode uint32) string {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return "directory"
	case unix.S_IFLNK:
		return "symlink"
	case unix.S_IFCHR:
		return "character device (a whiteout?)"
	case unix.S_IFBLK:
		return "block device"
	case unix.S_IFIFO:
		return "fifo"
	case unix.S_IFSOCK:
		return "socket"
	case unix.S_IFREG:
		return "file"
	}
	return "entry"
}

// checkNoOverlayXattrs refuses an entry carrying any overlayfs xattr: a
// copy-up (origin, metacopy), an opaque or redirected directory, or any
// other overlay state a lower would honour.
func checkNoOverlayXattrs(dirfd int, name string) error {
	p := fmt.Sprintf("/proc/self/fd/%d/%s", dirfd, name)
	buf := make([]byte, 4096)
	n, err := unix.Llistxattr(p, buf)
	if errors.Is(err, unix.ERANGE) {
		return refuse("%s carries too many xattrs", name)
	}
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			return nil
		}
		return err
	}
	for _, x := range bytes.Split(buf[:n], []byte{0}) {
		if bytes.HasPrefix(x, []byte("trusted.overlay.")) || bytes.HasPrefix(x, []byte("user.overlay.")) {
			return refuse("%s carries %s", name, x)
		}
	}
	return nil
}

func readDirFd(dir *os.File) ([]string, error) {
	dup, err := unix.Dup(int(dir.Fd()))
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), dir.Name())
	defer f.Close()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

// statInLower reports whether a published generation holds shard/name and its
// size.
func statInLower(lower *os.File, shard, name string) (int64, bool) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(lower.Fd()), shard+"/"+name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, false
	}
	return st.Size, st.Mode&unix.S_IFMT == unix.S_IFREG
}

func openRegularAt(dir *os.File, rel string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), rel))
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		f.Close()
		return nil, refuse("%s is not a regular file", rel)
	}
	return f, nil
}

func readSmallAt(dir *os.File, rel string, limit int64) ([]byte, error) {
	f, err := openRegularAt(dir, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

func sha256At(dir *os.File, rel string) (string, error) {
	f, err := openRegularAt(dir, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// parseActionEntry reads one Go cache action entry exactly as Go writes it
// ("v1 %x %x %20d %20d\n"); ok is false for anything else.
func parseActionEntry(b []byte) (action, output string, size int64, ok bool) {
	if len(b) != sealedActionEntrySize || !bytes.HasPrefix(b, []byte("v1 ")) || b[len(b)-1] != '\n' {
		return "", "", 0, false
	}
	f := b[3 : len(b)-1]
	if f[64] != ' ' || f[129] != ' ' || f[150] != ' ' {
		return "", "", 0, false
	}
	action, output = string(f[:64]), string(f[65:129])
	if _, err := hex.DecodeString(action); err != nil || strings.ToLower(action) != action {
		return "", "", 0, false
	}
	if _, err := hex.DecodeString(output); err != nil || strings.ToLower(output) != output {
		return "", "", 0, false
	}
	n, err := strconv.ParseInt(strings.TrimLeft(string(f[130:150]), " "), 10, 64)
	if err != nil || n < 0 {
		return "", "", 0, false
	}
	if _, err := strconv.ParseInt(strings.TrimLeft(string(f[151:171]), " "), 10, 64); err != nil {
		return "", "", 0, false
	}
	return action, output, n, true
}

// ---- publishing ----

// sealedGenManifest is .meta/<key>/<series>/gen-N.json.
type sealedGenManifest struct {
	Key       string   `json:"key"`
	Series    string   `json:"series"`
	Gen       string   `json:"gen"`
	Published int64    `json:"published"`
	Files     uint64   `json:"files"`
	Bytes     uint64   `json:"bytes"`
	Batches   []string `json:"batches"`
}

// sealedPublish is one batch's publish into one series.
type sealedPublish struct {
	key, series string
	// staging: the unmounted upper validation kept from.
	upper  *os.File
	staged sealedStaged
	batch  string
	// evict: batches to leave out of the new generation (their names files
	// say which entries), with every -a whose -d that drops.
	evict []string
	// over: the generations of other series the -a entries may name -d
	// files in (a modules batch's -a can name a std -d).
	over []*os.File
}

// publishSealed builds the next generation of one series from its current
// generation (hardlinked: published generations are never written, so a
// shared inode is never changed), less the evicted batches, plus the staged
// entries (renamed in, root-owned, 0666, dated sealedEntryTime), and makes it
// current: syncfs, rename of the temporary generation, then of current.tmp
// over current, then fsync of the series directory. The caller holds
// seed.lock. It returns the new generation's name and manifest.
func publishSealed(p sealedPublish) (sealedGenManifest, error) {
	defer invalidateSealedUsage()
	var man sealedGenManifest
	seriesPath := filepath.Join(sealedRoot(), "gobuild", p.key, p.series)
	if err := os.MkdirAll(seriesPath, 0700); err != nil {
		return man, err
	}
	if err := os.MkdirAll(sealedMetaDir(p.key, p.series), 0700); err != nil {
		return man, err
	}
	if err := os.MkdirAll(sealedMetaDir(p.key, "batches"), 0700); err != nil {
		return man, err
	}
	series, err := openDirNoFollowPath(seriesPath)
	if err != nil {
		return man, err
	}
	defer series.Close()
	cur, _ := readlinkAt(series, "current")
	var curDir *os.File
	if sealedGenName.MatchString(cur) {
		if curDir, err = openDirNoFollow(int(series.Fd()), cur, filepath.Join(seriesPath, cur)); err != nil {
			return man, err
		}
		defer curDir.Close()
	}
	n, err := nextSealedGen(p.key, p.series, series)
	if err != nil {
		return man, err
	}
	gen := fmt.Sprintf("gen-%06d", n)
	tmpName := "." + gen + ".tmp"
	if err := os.RemoveAll(filepath.Join(seriesPath, tmpName)); err != nil {
		return man, err
	}
	if err := unix.Mkdirat(int(series.Fd()), tmpName, 0777); err != nil {
		return man, err
	}
	tmp, err := openDirNoFollow(int(series.Fd()), tmpName, filepath.Join(seriesPath, tmpName))
	if err != nil {
		return man, err
	}
	defer tmp.Close()
	failed := func(err error) (sealedGenManifest, error) {
		os.RemoveAll(filepath.Join(seriesPath, tmpName))
		return sealedGenManifest{}, err
	}
	if err := unix.Fchmod(int(tmp.Fd()), 0777); err != nil {
		return failed(err)
	}
	for i := 0; i < 256; i++ {
		shard := fmt.Sprintf("%02x", i)
		if err := unix.Mkdirat(int(tmp.Fd()), shard, 0777); err != nil {
			return failed(err)
		}
		if err := unix.Fchmodat(int(tmp.Fd()), shard, 0777, 0); err != nil {
			return failed(err)
		}
	}
	evicted := map[string]bool{}
	for _, id := range p.evict {
		names, err := readSealedBatchNames(p.key, id)
		if err != nil {
			log.Printf("sealed gobuild %s/%s: evict %s: %v", p.key, p.series, id, err)
			continue
		}
		for _, name := range names {
			evicted[name] = true
		}
	}
	var batches []string
	if curDir != nil {
		if old, err := readSealedManifest(p.key, p.series, cur); err == nil {
			for _, b := range old.Batches {
				if !contains(p.evict, b) {
					batches = append(batches, b)
				}
			}
		}
		for i := 0; i < 256; i++ {
			shard := fmt.Sprintf("%02x", i)
			names, err := readDirAt(curDir, shard)
			if err != nil {
				return failed(err)
			}
			for _, name := range names {
				if evicted[name] {
					continue
				}
				if err := unix.Linkat(int(curDir.Fd()), shard+"/"+name, int(tmp.Fd()), shard+"/"+name, 0); err != nil {
					return failed(fmt.Errorf("link %s/%s: %w", shard, name, err))
				}
			}
		}
		if len(evicted) > 0 {
			if err := dropDanglingActions(tmp, p.over); err != nil {
				return failed(err)
			}
		}
	}
	for shard, names := range p.staged.names {
		for _, name := range names {
			rel := shard + "/" + name
			if err := unix.Renameat2(int(p.upper.Fd()), rel, int(tmp.Fd()), rel, unix.RENAME_NOREPLACE); err != nil {
				return failed(fmt.Errorf("move %s: %w", rel, err))
			}
			if err := sealEntry(tmp, rel); err != nil {
				return failed(err)
			}
		}
	}
	if p.batch != "" && !contains(batches, p.batch) {
		batches = append(batches, p.batch)
	}
	// No trim.txt: a generation is a lower of every view, and one there
	// would shadow the project store's below it, so a trusted writer would
	// run Go's trim (a scan of every entry of every lower) on every container
	// once the generation is a day old. A reader's view has its own fresh
	// stamp in its upper; a writer's follows its store's.
	files, bytesUsed := countGen(tmp)
	man = sealedGenManifest{Key: p.key, Series: p.series, Gen: gen, Published: time.Now().Unix(), Files: files, Bytes: bytesUsed, Batches: batches}
	if p.batch != "" {
		if err := writeSealedBatchNames(p.key, p.batch, p.staged.names); err != nil {
			return failed(err)
		}
	}
	mb, _ := json.MarshalIndent(man, "", "  ")
	if err := writeFileAtomic(sealedMetaDir(p.key, p.series, gen+".json"), mb, 0600); err != nil {
		return failed(err)
	}
	lock, err := os.OpenFile(sealedMetaDir(p.key, p.series, gen+".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return failed(err)
	}
	lock.Close()
	if err := syncSealedFS(tmp); err != nil {
		return failed(err)
	}
	if err := unix.Renameat(int(series.Fd()), tmpName, int(series.Fd()), gen); err != nil {
		return failed(err)
	}
	_ = unix.Unlinkat(int(series.Fd()), "current.tmp", 0)
	if err := unix.Symlinkat(gen, int(series.Fd()), "current.tmp"); err != nil {
		return man, err
	}
	if err := unix.Renameat(int(series.Fd()), "current.tmp", int(series.Fd()), "current"); err != nil {
		return man, err
	}
	if err := series.Sync(); err != nil {
		return man, err
	}
	return man, nil
}

// syncSealedFS is syncfs(2) on the cache disk; a variable only so tests can
// see that a publish syncs before it renames.
var syncSealedFS = func(f *os.File) error { return unix.Syncfs(int(f.Fd())) }

// sealEntry gives a published entry its owner, mode and date.
func sealEntry(dir *os.File, rel string) error {
	f, err := openRegularAt(dir, rel)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Fchown(int(f.Fd()), 0, 0); err != nil {
		return err
	}
	if err := unix.Fchmod(int(f.Fd()), 0666); err != nil {
		return err
	}
	ts := []unix.Timespec{unix.NsecToTimespec(sealedEntryTime.UnixNano()), unix.NsecToTimespec(sealedEntryTime.UnixNano())}
	return unix.UtimesNanoAt(int(dir.Fd()), rel, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// dropDanglingActions unlinks every -a of a generation being built whose -d
// is in neither it nor one of over (an evicted batch's output another batch's
// -a also named).
func dropDanglingActions(gen *os.File, over []*os.File) error {
	for i := 0; i < 256; i++ {
		shard := fmt.Sprintf("%02x", i)
		names, err := readDirAt(gen, shard)
		if err != nil {
			return err
		}
		for _, name := range names {
			if !strings.HasSuffix(name, "-a") {
				continue
			}
			b, err := readSmallAt(gen, shard+"/"+name, sealedActionEntrySize+1)
			if err != nil {
				return err
			}
			_, output, _, ok := parseActionEntry(b)
			if ok {
				d := output + "-d"
				if _, found := statInLower(gen, d[:2], d); found {
					continue
				}
				for _, o := range over {
					if _, found := statInLower(o, d[:2], d); found {
						ok = false
						break
					}
				}
				if !ok {
					continue
				}
			}
			if err := unix.Unlinkat(int(gen.Fd()), shard+"/"+name, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func readDirAt(dir *os.File, name string) ([]string, error) {
	sub, err := openDirNoFollow(int(dir.Fd()), name, filepath.Join(dir.Name(), name))
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer sub.Close()
	return readDirFd(sub)
}

func countGen(gen *os.File) (files, used uint64) {
	for i := 0; i < 256; i++ {
		shard := fmt.Sprintf("%02x", i)
		names, _ := readDirAt(gen, shard)
		for _, name := range names {
			var st unix.Stat_t
			if unix.Fstatat(int(gen.Fd()), shard+"/"+name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
				files++
				used += uint64(st.Size)
			}
		}
	}
	return files, used
}

func writeFileAt(dir *os.File, name string, b []byte, mode uint32) error {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	_, err = f.Write(b)
	if err == nil {
		err = unix.Fchmod(fd, mode)
	}
	return errors.Join(err, f.Close())
}

// writeFileAtomic replaces path with b (temporary file, fsync, rename).
func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + "." + trashName("tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// nextSealedGen is one past every generation number the series has used:
// names are never reused, so a lock or manifest of a removed generation can
// never be taken for a new one's.
func nextSealedGen(key, series string, dir *os.File) (int, error) {
	n := 0
	if b, err := os.ReadFile(sealedMetaDir(key, series, "next")); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	names, err := readDirFd(dir)
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		g := strings.TrimSuffix(strings.TrimPrefix(name, "."), ".tmp")
		if sealedGenName.MatchString(g) {
			if v, _ := strconv.Atoi(g[4:]); v >= n {
				n = v + 1
			}
		}
	}
	if n == 0 {
		n = 1
	}
	if n > 999999 {
		return 0, errors.New("sealed generation numbers exhausted")
	}
	return n, writeFileAtomic(sealedMetaDir(key, series, "next"), []byte(strconv.Itoa(n+1)), 0600)
}

func readSealedManifest(key, series, gen string) (sealedGenManifest, error) {
	var m sealedGenManifest
	b, err := os.ReadFile(sealedMetaDir(key, series, gen+".json"))
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	if err == nil && (m.Key != key || m.Series != series || m.Gen != gen) {
		err = errors.New("manifest names another generation")
	}
	return m, err
}

func writeSealedBatchNames(key, batch string, names map[string][]string) error {
	var all []string
	for _, list := range names {
		all = append(all, list...)
	}
	sort.Strings(all)
	return writeFileAtomic(sealedMetaDir(key, "batches", batch+".names"), []byte(strings.Join(all, "\n")+"\n"), 0600)
}

func readSealedBatchNames(key, batch string) ([]string, error) {
	b, err := os.ReadFile(sealedMetaDir(key, "batches", batch+".names"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if sealedEntryName.MatchString(line) {
			out = append(out, line)
		}
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---- GC, start-up sweep, usage ----

// sealedHeld reports whether a view or seed holds the generation.
func sealedHeld(key, series, gen string) bool {
	lock, err := lockSealedGen(key, series, gen, true, 0)
	if err != nil {
		return errors.Is(err, unix.EWOULDBLOCK)
	}
	lock.Close()
	return false
}

// gcSealed removes every generation that is not current and that no view or
// seed holds (LOCK_EX|LOCK_NB on its lock while it is renamed into .trash and
// its lock and manifest go), and the series of every key retire names (a
// toolchain the policy no longer pins: its current link goes first, so no
// new view takes it, and its generations follow once unheld). The caller
// holds seed.lock. It returns the generations removed.
func gcSealed(retire map[string]bool) []string {
	var removed []string
	trash := filepath.Join(sealedRoot(), ".trash")
	_ = os.MkdirAll(trash, 0700)
	for _, key := range sealedKeysOnDisk() {
		left := 0
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			seriesPath := filepath.Join(sealedRoot(), "gobuild", key, series)
			dir, err := openDirNoFollowPath(seriesPath)
			if err != nil {
				continue
			}
			if retire[key] {
				_ = unix.Unlinkat(int(dir.Fd()), "current", 0)
			}
			cur, _ := readlinkAt(dir, "current")
			names, _ := readDirFd(dir)
			for _, name := range names {
				if !sealedGenName.MatchString(name) {
					continue
				}
				if name == cur {
					left++
					continue
				}
				lock, err := lockSealedGen(key, series, name, true, 0)
				if errors.Is(err, unix.EWOULDBLOCK) {
					left++
					continue
				}
				if err != nil && !errors.Is(err, unix.ENOENT) {
					left++
					continue
				}
				dest := filepath.Join(trash, key+"-"+series+"-"+trashName(name))
				if err := unix.Renameat(int(dir.Fd()), name, unix.AT_FDCWD, dest); err != nil {
					log.Printf("sealed gobuild %s/%s: gc %s: %v", key, series, name, err)
					left++
				} else {
					removed = append(removed, key[:12]+"/"+series+"@"+name)
					os.Remove(sealedMetaDir(key, series, name+".json"))
					os.Remove(sealedMetaDir(key, series, name+".lock"))
				}
				if lock != nil {
					lock.Close()
				}
			}
			dir.Close()
		}
		if retire[key] && left == 0 {
			if err := os.Rename(filepath.Join(sealedRoot(), "gobuild", key), filepath.Join(trash, key+"-"+trashName("key"))); err == nil {
				sealedStateMu.Lock()
				os.RemoveAll(sealedMetaDir(key))
				forgetSealedState(key)
				sealedStateMu.Unlock()
				removed = append(removed, key[:12])
			}
		}
	}
	if len(removed) > 0 {
		invalidateSealedUsage()
	}
	return removed
}

func emptySealedTrash() {
	entries, _ := os.ReadDir(filepath.Join(sealedRoot(), ".trash"))
	for _, e := range entries {
		_ = removeAllParallel(filepath.Join(sealedRoot(), ".trash", e.Name()))
	}
	if len(entries) > 0 {
		invalidateSealedUsage()
	}
}

// sweepSealedStore is the engine start's recovery of the sealed store, before
// any container or seed: a seed's staging directory and a half-built
// generation go (an unclean stop left them; nothing was published from
// them), and a series whose current link is missing its generation or
// manifest goes whole, so its batches are seeded again. A generation is
// renamed into place only after syncfs, so what is left is complete.
func sweepSealedStore() (removed []string) {
	root := sealedRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-") {
			p := filepath.Join(root, e.Name())
			unmountStagingViews(p)
			if err := os.RemoveAll(p); err == nil {
				removed = append(removed, e.Name())
			}
		}
	}
	for _, key := range sealedKeysOnDisk() {
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			seriesPath := filepath.Join(root, "gobuild", key, series)
			names, err := os.ReadDir(seriesPath)
			if err != nil {
				continue
			}
			for _, n := range names {
				if strings.HasPrefix(n.Name(), ".gen-") || n.Name() == "current.tmp" {
					os.RemoveAll(filepath.Join(seriesPath, n.Name()))
					removed = append(removed, key[:12]+"/"+series+"/"+n.Name())
				}
			}
			cur, err := os.Readlink(filepath.Join(seriesPath, "current"))
			if err != nil {
				continue
			}
			_, manErr := readSealedManifest(key, series, cur)
			st, statErr := os.Lstat(filepath.Join(seriesPath, cur))
			if !sealedGenName.MatchString(cur) || manErr != nil || statErr != nil || !st.IsDir() {
				log.Printf("sealed gobuild %s/%s: current %q has no complete generation; the series is seeded again", key, series, cur)
				os.RemoveAll(seriesPath)
				os.RemoveAll(sealedMetaDir(key, series))
				removed = append(removed, key[:12]+"/"+series)
				markSeriesUnpublished(key, series)
			}
		}
	}
	emptySealedTrash()
	if len(removed) > 0 {
		invalidateSealedUsage()
	}
	return removed
}

// unmountStagingViews detaches a staging directory's merged view, which a
// crashed engine may have left mounted (the start's own mount namespace is a
// fresh one after a reboot, but not after an engine restart).
func unmountStagingViews(staging string) {
	merged := filepath.Join(staging, "merged")
	if err := unmountCacheView(merged); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		log.Printf("sealed staging %s: unmount: %v", merged, err)
	}
}

// sealedUsage is what sealed/ takes on the cache disk, each inode once
// (generations share their entries by hardlink): current generations, held
// older ones, staging, metadata.
type sealedUsage struct {
	bytes, files uint64
	// held: bytes only generations that are not current hold.
	held uint64
}

type sealedDirStat struct {
	dev      uint64
	ino      uint64
	mtimSec  int64
	mtimNsec int64
	exists   bool
}

type sealedSeriesFP struct {
	key     string
	series  string
	current string
	stat    sealedDirStat
}

type sealedUsageFP struct {
	root    sealedDirStat
	gobuild sealedDirStat
	meta    sealedDirStat
	trash   sealedDirStat
	series  []sealedSeriesFP
}

func (a sealedUsageFP) equal(b sealedUsageFP) bool {
	if a.root != b.root || a.gobuild != b.gobuild || a.meta != b.meta || a.trash != b.trash || len(a.series) != len(b.series) {
		return false
	}
	for i := range a.series {
		if a.series[i] != b.series[i] {
			return false
		}
	}
	return true
}

func statSealedDir(path string) sealedDirStat {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil {
		return sealedDirStat{}
	}
	return sealedDirStat{
		dev:      uint64(st.Dev),
		ino:      st.Ino,
		mtimSec:  st.Mtim.Sec,
		mtimNsec: st.Mtim.Nsec,
		exists:   true,
	}
}

type sealedUsageCacheState struct {
	mu    sync.Mutex
	root  string
	gen   uint64
	fp    sealedUsageFP
	usage sealedUsage
	valid bool
}

var (
	sealedUsageGen   atomic.Uint64
	sealedUsageCache sealedUsageCacheState
)

// invalidateSealedUsage marks the memoized sealedUsage snapshot stale after
// any publish, GC, staging cleanup, or trash removal under sealedRoot().
func invalidateSealedUsage() {
	sealedUsageGen.Add(1)
}

func sealedUsageFingerprint(root string) (sealedUsageFP, bool) {
	var fp sealedUsageFP
	fp.root = statSealedDir(root)
	if !fp.root.exists {
		return fp, true
	}
	// If any active .staging-* directory exists under sealedRoot(), skip
	// caching so in-progress seed staging bytes are measured live.
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return fp, false
	}
	hasStaging := false
	bp := dirWalkBufPool.Get().(*[]byte)
	forEachDirent(fd, *bp, func(name, _ []byte, _ uint8) {
		if bytes.HasPrefix(name, []byte(".staging-")) {
			hasStaging = true
		}
	})
	dirWalkBufPool.Put(bp)
	_ = unix.Close(fd)
	if hasStaging {
		return fp, false
	}
	fp.gobuild = statSealedDir(filepath.Join(root, "gobuild"))
	fp.meta = statSealedDir(filepath.Join(root, ".meta"))
	fp.trash = statSealedDir(filepath.Join(root, ".trash"))
	for _, key := range sealedKeysOnDisk() {
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			seriesPath := filepath.Join(root, "gobuild", key, series)
			st := statSealedDir(seriesPath)
			cur, _ := os.Readlink(filepath.Join(seriesPath, "current"))
			fp.series = append(fp.series, sealedSeriesFP{key: key, series: series, current: cur, stat: st})
		}
	}
	return fp, true
}

func measureSealedUsage() sealedUsage {
	root := sealedRoot()
	gen := sealedUsageGen.Load()
	fp, cacheable := sealedUsageFingerprint(root)
	if cacheable {
		if !fp.root.exists {
			return sealedUsage{}
		}
		sealedUsageCache.mu.Lock()
		if sealedUsageCache.valid && sealedUsageCache.root == root && sealedUsageCache.gen == gen && sealedUsageCache.fp.equal(fp) {
			u := sealedUsageCache.usage
			sealedUsageCache.mu.Unlock()
			return u
		}
		sealedUsageCache.mu.Unlock()
	}
	u := measureSealedUsageCold(root)
	if cacheable && sealedUsageGen.Load() == gen {
		sealedUsageCache.mu.Lock()
		if sealedUsageGen.Load() == gen {
			sealedUsageCache.root = root
			sealedUsageCache.gen = gen
			sealedUsageCache.fp = fp
			sealedUsageCache.usage = u
			sealedUsageCache.valid = true
		}
		sealedUsageCache.mu.Unlock()
	}
	return u
}

func measureSealedUsageCold(root string) sealedUsage {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	var u sealedUsage
	type ino struct{ dev, ino uint64 }
	seen := map[ino]struct{}{}
	visitedCurrentDirs := map[ino]struct{}{}

	var bufs dirBufStack
	defer bufs.release()

	type overflowItem struct {
		path         string
		underGobuild bool
		isCurrent    bool
	}
	var (
		overflow []overflowItem
		segs     [maxDirWalkFDDepth][]byte
		baseDir  string
	)

	var walkFD func(fd int, fdDepth int, underGobuild, isCurrent bool)
	walkFD = func(fd int, fdDepth int, underGobuild, isCurrent bool) {
		defer unix.Close(fd)
		var st unix.Stat_t
		buf := bufs.at(fdDepth)
		forEachDirent(fd, buf, func(name, nameNul []byte, dType uint8) {
			if dType == unix.DT_LNK {
				return
			}
			if fstatatRaw(fd, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) != 0 {
				return
			}
			typ := st.Mode & unix.S_IFMT
			if typ == unix.S_IFLNK {
				return
			}
			if typ == unix.S_IFDIR {
				if !isCurrent {
					if _, skip := visitedCurrentDirs[ino{uint64(st.Dev), st.Ino}]; skip {
						return
					}
				}
				childGobuild := underGobuild || (!isCurrent && fdDepth == 0 && baseDir == root && bytes.Equal(name, []byte("gobuild")))
				if fdDepth+1 < maxDirWalkFDDepth {
					cfd, errno := openatRaw(fd, nameNul, dirFlags)
					if errno == 0 {
						segs[fdDepth] = name
						walkFD(cfd, fdDepth+1, childGobuild, isCurrent)
						return
					}
					if errno != unix.EMFILE && errno != unix.ENFILE {
						return
					}
				}
				overflow = append(overflow, overflowItem{
					path:         joinPathSegs(baseDir, segs[:fdDepth], name),
					underGobuild: childGobuild,
					isCurrent:    isCurrent,
				})
				return
			}
			k := ino{uint64(st.Dev), st.Ino}
			if _, dup := seen[k]; dup {
				return
			}
			seen[k] = struct{}{}
			u.files++
			b := uint64(st.Blocks) * 512
			u.bytes += b
			if !isCurrent && underGobuild {
				u.held += b
			}
		})
	}

	drainOverflow := func() {
		for len(overflow) > 0 {
			last := len(overflow) - 1
			item := overflow[last]
			overflow = overflow[:last]
			cfd, cerr := unix.Open(item.path, dirFlags, 0)
			if cerr != nil {
				continue
			}
			baseDir = item.path
			walkFD(cfd, 0, item.underGobuild, item.isCurrent)
		}
	}

	// Phase 1: walk current generations first so hardlinked inodes shared with
	// older generations count as current rather than held, and record each
	// current generation's dir inode so Phase 2 skips re-walking them.
	for _, key := range sealedKeysOnDisk() {
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			seriesPath := filepath.Join(root, "gobuild", key, series)
			cur, err := os.Readlink(filepath.Join(seriesPath, "current"))
			if err != nil || !sealedGenName.MatchString(cur) {
				continue
			}
			curPath := filepath.Join(seriesPath, cur)
			fd, err := unix.Open(curPath, dirFlags, 0)
			if err != nil {
				continue
			}
			var dirSt unix.Stat_t
			if unix.Fstat(fd, &dirSt) == nil {
				visitedCurrentDirs[ino{uint64(dirSt.Dev), dirSt.Ino}] = struct{}{}
			}
			baseDir = curPath
			walkFD(fd, 0, true, true)
			drainOverflow()
		}
	}

	// Phase 2: walk remaining entries under sealedRoot(), skipping current
	// generation trees already counted in Phase 1.
	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return u
	}
	baseDir = root
	walkFD(rootFD, 0, false, false)
	drainOverflow()
	return u
}

// ---- the toolchain's batches (state.json) ----

// sealedBatch is one batch's record: queued work done, published or failed.
type sealedBatch struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // std or modules
	Config string `json:"config"`
	Series string `json:"series"`
	// Scope asked for it (modules); "" for std.
	Scope         string   `json:"scope,omitempty"`
	RequireDigest string   `json:"requireDigest,omitempty"`
	Packages      []string `json:"packages,omitempty"`
	// Modules: the module versions (path@version) its packages belong to: a
	// reader whose go.mod requires one of them may read its entries, and its
	// exit stamps the batch as used (stampUse).
	Modules []string `json:"modules,omitempty"`
	// Over: the published modules batches of the key, in the generation this
	// one was seeded over, that hold packages of module versions its go.mod
	// requires: entries it found there were not compiled again, so it relies
	// on them, and evicting one of them evicts this one too (evictionsFor).
	Over          []string `json:"over,omitempty"`
	Status        string   `json:"status"` // published, failed, evicted
	Gen           string   `json:"gen,omitempty"`
	Files         uint64   `json:"files,omitempty"`
	Bytes         uint64   `json:"bytes,omitempty"`
	CPUSeconds    float64  `json:"cpuSeconds,omitempty"`
	FrozenSeconds float64  `json:"frozenSeconds,omitempty"`
	Published     int64    `json:"published,omitempty"`
	LastUsed      int64    `json:"lastUsed,omitempty"`
	// A failure: deterministic ones (validation refused, the input refused,
	// nothing compiled) are not tried again before FailedUntil; transient
	// ones (frozen out, the proxy, the disk, a kill) are retried with
	// backoff (Failures).
	Reason         string         `json:"reason,omitempty"`
	Deterministic  bool           `json:"deterministic,omitempty"`
	FailedUntil    int64          `json:"failedUntil,omitempty"`
	Failures       int            `json:"failures,omitempty"`
	FailedPackages []string       `json:"failedPackages,omitempty"`
	Dropped        map[string]int `json:"dropped,omitempty"`
	Errors         []string       `json:"errors,omitempty"`
}

type sealedKeyState struct {
	Ref     string                  `json:"ref"`
	ImageID string                  `json:"imageID"`
	Batches map[string]*sealedBatch `json:"batches"`
	// Indexes over Batches, rebuilt whenever the state is saved or read
	// from disk; never saved.
	byModule map[string][]string // module@version -> modules batches listing a package of it
	byDigest map[string][]string // go.mod digest -> modules batches made for it
}

// The batch records of every key are read from state.json once and kept in
// memory (by file, so a test's cache root is its own): a reader's exit looks
// in the indexes and never parses the file, and the file is written only
// when a record changes. sealedStateMu guards the records, their indexes
// and the files.
var (
	sealedStateMu sync.Mutex
	sealedStates  = map[string]*sealedKeyState{}
)

// Records of batches that are not published are kept for
// sealedStateRetention after they last mattered (an eviction, the end of a
// failure's hold), and at most sealedStateMaxUnpublished of them per key,
// the oldest going first: published records are what the store holds.
const (
	sealedStateRetention      = 7 * 24 * time.Hour
	sealedStateMaxUnpublished = 512
)

// loadSealedState is key's state, read from disk the first time. Call with
// sealedStateMu held; the batches it returns are the kept records
// themselves: a change to one is saved with saveSealedState.
func loadSealedState(key string) sealedKeyState {
	p := sealedMetaDir(key, "state.json")
	if st := sealedStates[p]; st != nil {
		return *st
	}
	st := &sealedKeyState{Batches: map[string]*sealedBatch{}}
	if b, err := os.ReadFile(p); err == nil {
		var disk sealedKeyState
		if json.Unmarshal(b, &disk) == nil && disk.Batches != nil {
			st = &disk
		}
	}
	for id, b := range st.Batches {
		if b == nil {
			delete(st.Batches, id)
		}
	}
	st.index()
	sealedStates[p] = st
	return *st
}

// saveSealedState records st as key's state and writes it to disk. Call
// with sealedStateMu held.
func saveSealedState(key string, st sealedKeyState) error {
	if st.Batches == nil {
		st.Batches = map[string]*sealedBatch{}
	}
	st.prune(time.Now())
	st.index()
	p := sealedMetaDir(key, "state.json")
	kept := st
	sealedStates[p] = &kept
	if err := os.MkdirAll(sealedMetaDir(key), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, b, 0600)
}

// forgetSealedState drops what is kept of key's state (its .meta went).
// Call with sealedStateMu held.
func forgetSealedState(key string) {
	delete(sealedStates, sealedMetaDir(key, "state.json"))
}

func (st *sealedKeyState) index() {
	st.byModule, st.byDigest = map[string][]string{}, map[string][]string{}
	for id, b := range st.Batches {
		if b.Kind != "modules" {
			continue
		}
		st.byDigest[b.RequireDigest] = append(st.byDigest[b.RequireDigest], id)
		if b.Status != "published" {
			continue
		}
		for _, m := range b.Modules {
			st.byModule[m] = append(st.byModule[m], id)
		}
	}
}

// prune drops the records of batches that are not published once
// sealedStateRetention has passed since they last mattered, and the oldest
// beyond sealedStateMaxUnpublished.
func (st *sealedKeyState) prune(now time.Time) {
	type old struct {
		id string
		at int64
	}
	var unpublished []old
	cutoff := now.Add(-sealedStateRetention).Unix()
	for id, b := range st.Batches {
		if b.Status == "published" {
			continue
		}
		at := max(b.FailedUntil, b.LastUsed, b.Published)
		if at < cutoff {
			delete(st.Batches, id)
			continue
		}
		unpublished = append(unpublished, old{id, at})
	}
	if len(unpublished) <= sealedStateMaxUnpublished {
		return
	}
	sort.Slice(unpublished, func(i, j int) bool {
		return unpublished[i].at < unpublished[j].at || unpublished[i].at == unpublished[j].at && unpublished[i].id < unpublished[j].id
	})
	for _, o := range unpublished[:len(unpublished)-sealedStateMaxUnpublished] {
		delete(st.Batches, o.id)
	}
}

// markSeriesUnpublished turns the published batches of a series that start-up
// removed back into work to do.
func markSeriesUnpublished(key, series string) {
	sealedStateMu.Lock()
	defer sealedStateMu.Unlock()
	st := loadSealedState(key)
	for id, b := range st.Batches {
		if b.Series == series && b.Status == "published" {
			delete(st.Batches, id)
		}
	}
	_ = saveSealedState(key, st)
}

// randomHex is n random bytes in hex.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sealedContentHash hashes every generation on disk: each entry's name,
// mode, owner, size, mtime and bytes, in order, and current's target.
func sealedContentHash() map[string]string {
	out := map[string]string{}
	for _, key := range sealedKeysOnDisk() {
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			seriesPath := filepath.Join(sealedRoot(), "gobuild", key, series)
			if cur, err := os.Readlink(filepath.Join(seriesPath, "current")); err == nil {
				out[key[:12]+"/"+series+"/current"] = cur
			}
			entries, _ := os.ReadDir(seriesPath)
			for _, e := range entries {
				if !sealedGenName.MatchString(e.Name()) {
					continue
				}
				h := sha256.New()
				root := filepath.Join(seriesPath, e.Name())
				_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
					if err != nil {
						fmt.Fprintf(h, "error %s\n", p)
						return nil
					}
					info, err := d.Info()
					if err != nil {
						return nil
					}
					rel, _ := filepath.Rel(root, p)
					st, _ := info.Sys().(*syscall.Stat_t)
					uid := uint32(0)
					if st != nil {
						uid = st.Uid
					}
					fmt.Fprintf(h, "%s %o %d %d %d\n", rel, info.Mode(), uid, info.Size(), info.ModTime().Unix())
					if info.Mode().IsRegular() {
						if f, err := os.Open(p); err == nil {
							io.Copy(h, f)
							f.Close()
						}
					}
					return nil
				})
				out[key[:12]+"/"+series+"/"+e.Name()] = hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	return out
}
