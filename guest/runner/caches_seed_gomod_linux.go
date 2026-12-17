package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

// What a modules batch is made from: a reader's go.mod (data the engine reads
// itself, at most 64 KiB, never code) and the import paths of the third-party
// packages the reader compiled (read from its own upper). Neither is ever
// handed to a shell: the helper in the seed pod passes them to the go command
// as arguments after "--".

const seedGoModLimit = 64 << 10

type modRequire struct {
	Path     string `json:"path"`
	Version  string `json:"version"`
	Indirect bool   `json:"indirect,omitempty"`
}

// harvestGoMod is a reader's go.mod as a seed uses it.
type harvestGoMod struct {
	goDirective string
	requires    []modRequire
	// digest names the go directive and requirements (sealedBatch.RequireDigest).
	digest string
}

var goDirectiveVersion = regexp.MustCompile(`^1\.[0-9]{1,3}(\.[0-9]{1,3})?$`)

// parseHarvestGoMod parses a go.mod with the go command's own parser
// (golang.org/x/mod/modfile) and accepts it only as plain data a seed can
// use: no replace or exclude (a replace can point at local code), at most
// seedMaxRequires requirements each a valid module path at a canonical
// semantic version (module.Check: never a flag, a space or a relative
// path), and a go directive the pinned toolchain can build (goVersion, its
// `go env GOVERSION`, "" when not known yet). The reason it refuses is
// harvestRefused plus a word.
func parseHarvestGoMod(b []byte, goVersion string) (harvestGoMod, string) {
	var out harvestGoMod
	if len(b) == 0 || len(b) > seedGoModLimit {
		return out, harvestRefused + "size"
	}
	// Parse, not ParseLax: ParseLax drops replace and exclude (it is for a
	// dependency's go.mod), which are exactly what must refuse this one.
	f, err := modfile.Parse("go.mod", b, nil)
	if err != nil {
		return out, harvestRefused + "parse"
	}
	if len(f.Replace) > 0 {
		return out, harvestRefused + "replace"
	}
	if len(f.Exclude) > 0 {
		return out, harvestRefused + "exclude"
	}
	if f.Go == nil || !goDirectiveVersion.MatchString(f.Go.Version) {
		return out, harvestRefused + "go-directive"
	}
	if goVersion != "" && goVersionNewer(f.Go.Version, strings.TrimPrefix(goVersion, "go")) {
		return out, harvestRefused + "go-newer-than-toolchain"
	}
	if len(f.Require) > seedMaxRequires {
		return out, harvestRefused + "requires"
	}
	seen := map[string]bool{}
	for _, r := range f.Require {
		p, v := r.Mod.Path, r.Mod.Version
		if err := module.Check(p, v); err != nil || semver.Canonical(v) != v && !strings.HasSuffix(v, "+incompatible") {
			return out, harvestRefused + "require"
		}
		if strings.HasPrefix(p, "-") || seen[p] {
			return out, harvestRefused + "require"
		}
		seen[p] = true
		out.requires = append(out.requires, modRequire{Path: p, Version: v, Indirect: r.Indirect})
	}
	sort.Slice(out.requires, func(i, j int) bool { return out.requires[i].Path < out.requires[j].Path })
	out.goDirective = f.Go.Version
	h := sha256.New()
	fmt.Fprintf(h, "go %s\n", out.goDirective)
	for _, r := range out.requires {
		fmt.Fprintf(h, "%s %s\n", r.Path, r.Version)
	}
	out.digest = hex.EncodeToString(h.Sum(nil))[:24]
	return out, ""
}

// goVersionNewer reports whether Go version a (1.N or 1.N.P) is newer than b.
func goVersionNewer(a, b string) bool {
	parse := func(v string) [3]int {
		var out [3]int
		for i, part := range strings.SplitN(v, ".", 3) {
			n := 0
			for _, c := range part {
				if c < '0' || c > '9' {
					break
				}
				n = n*10 + int(c-'0')
			}
			out[i] = n
		}
		return out
	}
	x, y := parse(a), parse(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// readerGoMod finds the go.mod of the project a reader built, among the
// container's own binds and named volumes only: the working directory, then
// each mount's root, then one directory below each mount's root, the first
// found. A mount is read through the descriptor its start bound it from
// (held: the inode the container saw, below its creator's bind for a child
// of a delegated socket), never by resolving its source path again, so
// nothing renamed or replaced since can point the read at another
// project's files. Each candidate is opened below that descriptor without
// following any symlink (openat2 RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) and
// without blocking on a FIFO (O_NONBLOCK, then fstat: a regular file of at
// most 64 KiB). A go.work beside it refuses it (harvestRefused+"go-work"),
// as does GOWORK in the reader's environment. Without held descriptors
// nothing is read.
func (s *dockerEngine) readerGoMod(c *dockerContainer, held *heldBinds) ([]byte, string) {
	env := append(append([]string{}, c.ImageEnv...), c.Config.Env...)
	if v, ok := envLookup(env, "GOWORK", false); ok && strings.TrimSpace(v) != "" && strings.TrimSpace(v) != "off" {
		return nil, harvestRefused + "go-work"
	}
	mounts, err := c.Config.mounts()
	if err != nil || held == nil {
		return nil, harvestNoGoMod
	}
	type root struct {
		target string
		open   func() (*os.File, error)
	}
	var roots []root
	for _, m := range mounts {
		m := m
		if !filepath.IsAbs(m.Target) || m.tmpfs != nil {
			continue
		}
		switch {
		case m.Type == "bind" && !dockerSocketMount(m):
		case m.Type == "volume" && dockerName.MatchString(m.Source):
			if _, _, cache := legacyCacheVolume(m.Source); cache {
				continue
			}
		default:
			continue
		}
		f := held.byTarget[m.Target]
		if f == nil {
			continue
		}
		roots = append(roots, root{filepath.Clean(m.Target), func() (*os.File, error) {
			fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				return nil, err
			}
			return os.NewFile(uintptr(fd), m.Target), nil
		}})
	}
	sort.SliceStable(roots, func(i, j int) bool { return len(roots[i].target) > len(roots[j].target) })
	try := func(r root, rel string) ([]byte, string, bool) {
		dir, err := r.open()
		if err != nil {
			return nil, "", false
		}
		defer dir.Close()
		b, err := readBeneath(dir, path.Join(rel, "go.mod"), seedGoModLimit)
		if err != nil {
			return nil, "", false
		}
		if _, err := statBeneath(dir, path.Join(rel, "go.work")); err == nil {
			return nil, harvestRefused + "go-work", true
		}
		return b, "", true
	}
	wd := c.Config.WorkingDir
	if filepath.IsAbs(wd) {
		wd = filepath.Clean(wd)
		for _, r := range roots {
			if wd == r.target || strings.HasPrefix(wd, r.target+"/") {
				rel := strings.TrimPrefix(strings.TrimPrefix(wd, r.target), "/")
				if rel == "" {
					rel = "."
				}
				if b, why, ok := try(r, rel); ok {
					return b, why
				}
				break
			}
		}
	}
	for _, r := range roots {
		if b, why, ok := try(r, "."); ok {
			return b, why
		}
	}
	for _, r := range roots {
		dir, err := r.open()
		if err != nil {
			continue
		}
		names := listBeneath(dir, 64)
		dir.Close()
		for _, n := range names {
			if b, why, ok := try(r, n); ok {
				return b, why
			}
		}
	}
	return nil, harvestNoGoMod
}

// openBeneath opens rel below dir without following any symlink and without
// leaving dir, never blocking (O_NONBLOCK) and never with write access.
func openBeneath(dir *os.File, rel string, flags uint64) (*os.File, error) {
	if path.IsAbs(rel) || strings.HasPrefix(path.Clean(rel), "..") {
		return nil, errors.New("not below the mount")
	}
	flags |= unix.O_NOFOLLOW | unix.O_CLOEXEC
	if flags&unix.O_PATH == 0 {
		// openat2 refuses O_PATH with any flag but these.
		flags |= unix.O_NONBLOCK
	}
	fd, err := unix.Openat2(int(dir.Fd()), path.Clean(rel), &unix.OpenHow{
		Flags:   flags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}

func readBeneath(dir *os.File, rel string, limit int64) ([]byte, error) {
	f, err := openBeneath(dir, rel, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("not a regular file")
	}
	if st.Size > limit {
		return nil, errors.New("too large")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("too large")
	}
	return b, err
}

func statBeneath(dir *os.File, rel string) (unix.Stat_t, error) {
	var st unix.Stat_t
	f, err := openBeneath(dir, rel, unix.O_PATH)
	if err != nil {
		return st, err
	}
	defer f.Close()
	return st, unix.Fstat(int(f.Fd()), &st)
}

// listBeneath lists at most limit directory names directly below dir.
func listBeneath(dir *os.File, limit int) []string {
	f, err := openBeneath(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil
	}
	defer f.Close()
	names, _ := f.Readdirnames(256)
	sort.Strings(names)
	var out []string
	for _, n := range names {
		if len(out) >= limit {
			break
		}
		if n == "" || n[0] == '.' {
			continue
		}
		if st, err := statBeneath(dir, n); err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			out = append(out, n)
		}
	}
	return out
}

// seedPackagesFromUpper recovers the import paths of the third-party
// packages a reader compiled itself from the compile outputs it left in its
// upper: a package archive built with -trimpath names each of its source
// files as <module>@<version>/<dir>/<file>.go, so every such name of a module
// the go.mod requires, at that version, gives the package <module>/<dir>.
// Only regular files that start as a Go archive ("!<arch>\n") are read, each
// up to 64 MiB and all of them up to budget bytes. The list is a hint only:
// the seed compiles nothing but what `go list` resolves from checksum-verified
// module source for those paths, so a path a hostile reader planted costs a
// little seed time and nothing else.
const (
	// seedScanChunkSize streams Go archive (-d) files in 64 KiB chunks instead
	// of allocating a 64 MiB buffer per reader exit.
	seedScanChunkSize = 64 << 10
	// seedScanOverlap keeps enough trailing bytes across chunk boundaries that
	// no "<module>@<version>/<path>.go" match (bounded to 512B lookbehind +
	// 512B lookahead in scanModuleFiles) can ever be split across chunks.
	seedScanOverlap = 2048
)

var seedScanBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, seedScanOverlap+seedScanChunkSize)
		return &b
	},
}

// scanArchiveStream scans an open Go build archive file for module package
// paths using a pooled sliding window, advancing budget by bytes read.
func scanArchiveStream(f *os.File, fileSize int64, budget *int64, byVersion map[string][]string, found map[string]bool) {
	bp := seedScanBufPool.Get().(*[]byte)
	defer seedScanBufPool.Put(bp)
	buf := *bp
	limit := min(fileSize, *budget)
	if limit < 8 {
		return
	}
	var hdr [8]byte
	n, err := io.ReadFull(f, hdr[:])
	*budget -= int64(n)
	if err != nil || n < 8 || !bytes.Equal(hdr[:], []byte("!<arch>\n")) {
		return
	}
	rem := limit - int64(n)
	carry := 0
	for rem > 0 {
		want := min(int64(len(buf)-carry), rem)
		m, rerr := f.Read(buf[carry : carry+int(want)])
		if m > 0 {
			*budget -= int64(m)
			rem -= int64(m)
			total := carry + m
			scanModuleFiles(buf[:total], byVersion, found)
			if total > seedScanOverlap {
				copy(buf[:seedScanOverlap], buf[total-seedScanOverlap:total])
				carry = seedScanOverlap
			} else {
				carry = total
			}
		}
		if rerr != nil {
			break
		}
	}
}

// seedPackagesFromUpper scans the <hex>-d archives in a reader's upper
// directory for required module packages. When abortOverBudget is true, it
// returns (nil, false) as soon as the total archive size exceeds budget,
// avoiding a separate size-summing pass over all 256 shards.
func seedPackagesFromUpperBounded(upper string, requires []modRequire, budget int64, abortOverBudget bool) ([]string, bool) {
	byVersion := map[string][]string{} // version -> module paths
	for _, r := range requires {
		byVersion[r.Version] = append(byVersion[r.Version], r.Path)
	}
	for v := range byVersion {
		sort.Slice(byVersion[v], func(i, j int) bool { return len(byVersion[v][i]) > len(byVersion[v][j]) })
	}
	found := map[string]bool{}
	top, err := openDirNoFollowPath(upper)
	if err != nil {
		return nil, !abortOverBudget
	}
	defer top.Close()
	shards, _ := readDirFd(top)
	var seenBytes int64
	limit := budget
	for _, shard := range shards {
		if !sealedShardName.MatchString(shard) || (!abortOverBudget && budget <= 0) {
			continue
		}
		dir, err := openDirNoFollow(int(top.Fd()), shard, filepath.Join(upper, shard))
		if err != nil {
			continue
		}
		names, _ := readDirFd(dir)
		for _, n := range names {
			if !strings.HasSuffix(n, "-d") || (!abortOverBudget && budget <= 0) {
				continue
			}
			fd, err := unix.Openat(int(dir.Fd()), n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
				unix.Close(fd)
				continue
			}
			if abortOverBudget {
				seenBytes += st.Size
				if seenBytes > limit {
					unix.Close(fd)
					dir.Close()
					return nil, false
				}
			}
			if st.Size < 8 {
				unix.Close(fd)
				continue
			}
			f := os.NewFile(uintptr(fd), n)
			scanArchiveStream(f, st.Size, &budget, byVersion, found)
			f.Close()
		}
		dir.Close()
	}
	out := make([]string, 0, len(found))
	for p := range found {
		if module.CheckImportPath(p) == nil {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, true
}

func seedPackagesFromUpper(upper string, requires []modRequire, budget int64) []string {
	pkgs, _ := seedPackagesFromUpperBounded(upper, requires, budget, false)
	return pkgs
}

// seedFirstLookBytes bounds the look a reader's exit takes at its upper.
const seedFirstLookBytes = 8 << 20

// seedPackagesFirstLook is seedPackagesFromUpper within seedFirstLookBytes in
// a single shard pass; complete is false when the upper holds more archive
// bytes than that.
func seedPackagesFirstLook(upper string, requires []modRequire) ([]string, bool) {
	if upper == "" {
		return nil, false
	}
	return seedPackagesFromUpperBounded(upper, requires, seedFirstLookBytes, true)
}

// archiveTailHasRace reports whether the trailing Go object ABI flags in a
// Go archive ("!<arch>\n") indicate compilation with -race (e.g. "\x00-race "
// or "\x00-race\x00" in the compiler's goobj ABI trailer).
func archiveTailHasRace(tail []byte) bool {
	return bytes.Contains(tail, []byte("\x00-race ")) ||
		bytes.Contains(tail, []byte("\x00-race\x00")) ||
		bytes.Contains(tail, []byte(" -race ")) ||
		bytes.Contains(tail, []byte(" -race\x00"))
}

// upperHasRaceArchives samples up to 8 Go package archives ("!<arch>\n") in
// upper, reading only the 8-byte magic header and the last 256 bytes of each
// file via Pread to detect builds compiled with -race (such as `go test -race`
// invoked inside a CI script where -race is not in container Env or Cmd).
func upperHasRaceArchives(upper string) bool {
	if upper == "" {
		return false
	}
	top, err := openDirNoFollowPath(upper)
	if err != nil {
		return false
	}
	defer top.Close()
	shards, _ := readDirFd(top)
	const maxSampleArchives = 8
	var hdr [8]byte
	var tail [256]byte
	sampled := 0
	for _, shard := range shards {
		if sampled >= maxSampleArchives {
			break
		}
		if !sealedShardName.MatchString(shard) {
			continue
		}
		dir, err := openDirNoFollow(int(top.Fd()), shard, filepath.Join(upper, shard))
		if err != nil {
			continue
		}
		names, _ := readDirFd(dir)
		for _, n := range names {
			if sampled >= maxSampleArchives {
				break
			}
			if !strings.HasSuffix(n, "-d") {
				continue
			}
			fd, err := unix.Openat(int(dir.Fd()), n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 64 {
				unix.Close(fd)
				continue
			}
			hn, herr := unix.Pread(fd, hdr[:], 0)
			if herr != nil || hn < 8 || !bytes.Equal(hdr[:], []byte("!<arch>\n")) {
				unix.Close(fd)
				continue
			}
			sampled++
			off := st.Size - int64(len(tail))
			if off < 8 {
				off = 8
			}
			tn, terr := unix.Pread(fd, tail[:], off)
			unix.Close(fd)
			if terr == nil && tn > 0 && archiveTailHasRace(tail[:tn]) {
				dir.Close()
				return true
			}
		}
		dir.Close()
	}
	return false
}

var goArchiveVersionPattern = regexp.MustCompile(`^go1\.[0-9]+(?:\.[0-9]+)?(?:rc[0-9]+|beta[0-9]+)?$`)

// archiveHeaderGoVersion extracts the Go compiler version (e.g. "go1.27.4")
// from the header of a native Linux Go package archive ("!<arch>\n" followed
// by a "go object linux <arch> <goVersion>" line). Emulated architectures
// never match so cross-arch builds cannot be misrouted to a native toolchain.
func archiveHeaderGoVersion(head []byte, wantArch string) string {
	if !bytes.HasPrefix(head, []byte("!<arch>\n")) {
		return ""
	}
	needle := []byte("go object linux " + wantArch + " ")
	idx := bytes.Index(head, needle)
	if idx < 0 {
		return ""
	}
	rest := head[idx+len(needle):]
	end := bytes.IndexAny(rest, " \t\r\n\x00")
	if end >= 0 {
		rest = rest[:end]
	}
	ver := string(rest)
	if !goArchiveVersionPattern.MatchString(ver) {
		return ""
	}
	return ver
}

// upperGoArchiveVersion samples up to 8 Go package archives in upper via
// O_NOFOLLOW + Pread (256 bytes each) and returns the first native Go compiler
// version string found (e.g. "go1.27.4"), or "" if none is present.
func upperGoArchiveVersion(upper string) string {
	if upper == "" {
		return ""
	}
	top, err := openDirNoFollowPath(upper)
	if err != nil {
		return ""
	}
	defer top.Close()
	shards, _ := readDirFd(top)
	const (
		maxSampleArchives = 8
		maxInspectFiles   = 256
	)
	var head [256]byte
	sampled := 0
	inspected := 0
	for _, shard := range shards {
		if sampled >= maxSampleArchives || inspected >= maxInspectFiles {
			break
		}
		if !sealedShardName.MatchString(shard) {
			continue
		}
		dir, err := openDirNoFollow(int(top.Fd()), shard, filepath.Join(upper, shard))
		if err != nil {
			continue
		}
		names, _ := readDirFd(dir)
		for _, n := range names {
			if sampled >= maxSampleArchives || inspected >= maxInspectFiles {
				break
			}
			if !strings.HasSuffix(n, "-d") {
				continue
			}
			inspected++
			fd, err := unix.Openat(int(dir.Fd()), n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 64 {
				unix.Close(fd)
				continue
			}
			hn, herr := unix.Pread(fd, head[:], 0)
			unix.Close(fd)
			if herr != nil || hn < 8 || !bytes.HasPrefix(head[:hn], []byte("!<arch>\n")) {
				continue
			}
			sampled++
			if ver := archiveHeaderGoVersion(head[:hn], runtime.GOARCH); ver != "" {
				dir.Close()
				return ver
			}
		}
		dir.Close()
	}
	return ""
}

// filepathWalkArchives calls each with the size of every <hex>-d file of an
// upper's shards, until each returns false.
func filepathWalkArchives(upper string, each func(size int64) bool) error {
	top, err := openDirNoFollowPath(upper)
	if err != nil {
		return err
	}
	defer top.Close()
	shards, _ := readDirFd(top)
	for _, shard := range shards {
		if !sealedShardName.MatchString(shard) {
			continue
		}
		dir, err := openDirNoFollow(int(top.Fd()), shard, filepath.Join(upper, shard))
		if err != nil {
			continue
		}
		names, _ := readDirFd(dir)
		for _, n := range names {
			if !strings.HasSuffix(n, "-d") {
				continue
			}
			var st unix.Stat_t
			if unix.Fstatat(int(dir.Fd()), n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
				continue
			}
			if !each(st.Size) {
				dir.Close()
				return nil
			}
		}
		dir.Close()
	}
	return nil
}

func pathByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/+!", c) >= 0
}

func versionByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '+'
}

// scanModuleFiles adds to found the package of every "<module>@<version>/..."
// name in b whose module (the longest required path the name ends with) is
// required at that version.
func scanModuleFiles(b []byte, byVersion map[string][]string, found map[string]bool) {
	for i := 0; ; {
		k := bytes.Index(b[i:], []byte("@v"))
		if k < 0 {
			return
		}
		at := i + k
		i = at + 2
		end := at + 1
		for end < len(b) && versionByte(b[end]) {
			end++
		}
		if end >= len(b) || b[end] != '/' {
			continue
		}
		mods := byVersion[string(b[at+1:end])]
		if len(mods) == 0 {
			continue
		}
		start := at
		for start > 0 && pathByte(b[start-1]) && at-start < 512 {
			start--
		}
		run := string(b[start:at])
		mod := ""
		for _, m := range mods {
			if strings.HasSuffix(run, m) {
				mod = m
				break
			}
		}
		if mod == "" {
			continue
		}
		rest := end + 1
		stop := rest
		for stop < len(b) && pathByte(b[stop]) && stop-rest < 512 {
			stop++
		}
		// The compiler's string tables run names together without a
		// separator ("…/uuid@v1.6.0/dce.gobuiltinbyte…", measured), so the
		// file name is the shortest prefix that ends in ".go".
		run2 := b[rest:stop]
		dot := bytes.Index(run2, []byte(".go"))
		if dot < 0 {
			continue
		}
		file := string(run2[:dot+3])
		dir := path.Dir(file)
		pkg := mod
		if dir != "." {
			pkg = mod + "/" + dir
		}
		found[pkg] = true
	}
}
