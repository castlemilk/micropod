// Package archive is `docker cp`'s local side: a path as a tar stream
// (named as the engine expects), entries renamed on the way through, and
// a stream extracted into a directory without leaving it. Its path rules
// are docker's: a trailing "/" or "/." says "a directory", "dir/." means
// the directory's contents.
package archive

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Errors, as docker words them.
var (
	ErrNotDirectory  = errors.New("not a directory")
	ErrDirNotExists  = errors.New("no such directory")
	ErrCannotCopyDir = errors.New("cannot copy directory")
)

// Info is one side of a copy.
type Info struct {
	Path       string
	Exists     bool
	IsDir      bool
	RebaseName string
}

func hasTrailingSeparator(p string) bool { return len(p) > 0 && p[len(p)-1] == filepath.Separator }
func specifiesCurrentDir(p string) bool  { return filepath.Base(p) == "." }

// AssertsDirectory is a path that says it names a directory.
func AssertsDirectory(p string) bool { return hasTrailingSeparator(p) || specifiesCurrentDir(p) }

// PreserveTrailing puts back a trailing "/" or "/." that cleaning dropped.
func PreserveTrailing(cleaned, original string) string {
	if !specifiesCurrentDir(cleaned) && specifiesCurrentDir(original) {
		if !hasTrailingSeparator(cleaned) {
			cleaned += string(filepath.Separator)
		}
		cleaned += "."
	}
	if !hasTrailingSeparator(cleaned) && hasTrailingSeparator(original) {
		cleaned += string(filepath.Separator)
	}
	return cleaned
}

// Split is a path's directory and last entry; "dir/." is ("dir", ".").
func Split(p string) (dir, base string) {
	cleaned := filepath.Clean(filepath.FromSlash(p))
	if specifiesCurrentDir(p) {
		cleaned += string(os.PathSeparator) + "."
	}
	return filepath.Dir(cleaned), filepath.Base(cleaned)
}

// RebaseName is the name a followed link's target is copied under: the
// link's own name.
func RebaseName(p, resolved string) (string, string) {
	var name string
	if specifiesCurrentDir(p) && !specifiesCurrentDir(resolved) {
		resolved += string(filepath.Separator) + "."
	}
	if hasTrailingSeparator(p) && !hasTrailingSeparator(resolved) {
		resolved += string(filepath.Separator)
	}
	if filepath.Base(p) != filepath.Base(resolved) {
		name = filepath.Base(p)
	}
	return resolved, name
}

// SourceInfo is a local source: its directory's links resolved (and the
// path's own with followLink).
func SourceInfo(p string, followLink bool) (Info, error) {
	var resolved, rebase string
	if followLink {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			return Info{}, err
		}
		resolved, rebase = RebaseName(p, r)
	} else {
		dir, base := filepath.Split(p)
		rdir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return Info{}, err
		}
		resolved = rdir + string(filepath.Separator) + base
		if hasTrailingSeparator(p) && filepath.Base(p) != filepath.Base(resolved) {
			rebase = filepath.Base(p)
		}
	}
	st, err := os.Lstat(resolved)
	if err != nil {
		return Info{}, err
	}
	return Info{Path: resolved, Exists: true, IsDir: st.IsDir(), RebaseName: rebase}, nil
}

// DestinationInfo is a local destination, links followed (ten at most);
// one that does not exist needs a directory to be made in.
func DestinationInfo(p string) (Info, error) {
	original := p
	st, err := os.Lstat(p)
	if err == nil && st.Mode()&os.ModeSymlink == 0 {
		return Info{Path: p, Exists: true, IsDir: st.IsDir()}, nil
	}
	for n := 0; err == nil && st.Mode()&os.ModeSymlink != 0; n++ {
		if n > 10 {
			return Info{}, errors.New("too many symlinks in " + original)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return Info{}, err
		}
		if !filepath.IsAbs(target) {
			parent, _ := Split(p)
			target = filepath.Join(parent, target)
		}
		p = target
		st, err = os.Lstat(p)
	}
	if err != nil {
		if !os.IsNotExist(err) {
			return Info{}, err
		}
		parent, _ := Split(p)
		pst, err := os.Stat(parent)
		if err != nil {
			return Info{}, err
		}
		if !pst.IsDir() {
			return Info{}, ErrNotDirectory
		}
		return Info{Path: p}, nil
	}
	return Info{Path: p, Exists: true, IsDir: st.IsDir()}, nil
}

// Prepare is where a source's tar stream goes in the destination: the
// directory to extract into and the stream, its entries renamed to the
// destination's name when the source lands as that name.
func Prepare(src io.Reader, srcInfo, dstInfo Info) (string, io.ReadCloser, error) {
	dstDir, dstBase := Split(dstInfo.Path)
	_, srcBase := Split(srcInfo.Path)
	if srcInfo.RebaseName != "" {
		srcBase = srcInfo.RebaseName
	}
	switch {
	case dstInfo.Exists && dstInfo.IsDir:
		return dstInfo.Path, io.NopCloser(src), nil
	case dstInfo.Exists && srcInfo.IsDir:
		return "", nil, ErrCannotCopyDir
	case !dstInfo.Exists && !srcInfo.IsDir && AssertsDirectory(dstInfo.Path):
		return "", nil, ErrDirNotExists
	}
	return dstDir, Rebase(src, srcBase, dstBase), nil
}

func renamer(oldBase, newBase string) func(string) string {
	oldBase = strings.TrimRight(filepath.ToSlash(oldBase), "/")
	newBase = strings.TrimRight(filepath.ToSlash(newBase), "/")
	if oldBase == "" {
		return func(name string) string {
			name = strings.TrimLeft(name, "/")
			if newBase == "" {
				return name
			}
			return newBase + "/" + name
		}
	}
	return func(name string) string {
		suffix, ok := strings.CutPrefix(name, oldBase)
		if !ok || suffix != "" && !strings.HasPrefix(suffix, "/") {
			return name
		}
		return newBase + suffix
	}
}

// Rebase renames a tar stream's entries under oldBase to newBase.
func Rebase(src io.Reader, oldBase, newBase string) io.ReadCloser {
	rename := renamer(oldBase, newBase)
	r, w := io.Pipe()
	go func() {
		in := tar.NewReader(src)
		out := tar.NewWriter(w)
		for {
			hdr, err := in.Next()
			if errors.Is(err, io.EOF) {
				_ = out.Close()
				_ = w.Close()
				return
			}
			if err != nil {
				_ = w.CloseWithError(err)
				return
			}
			hdr.Format = tar.FormatPAX
			hdr.Name = rename(hdr.Name)
			if hdr.Typeflag == tar.TypeLink {
				hdr.Linkname = rename(hdr.Linkname)
			}
			if err := out.WriteHeader(hdr); err != nil {
				_ = w.CloseWithError(err)
				return
			}
			if _, err := io.Copy(out, in); err != nil {
				_ = w.CloseWithError(err)
				return
			}
		}
	}()
	return r
}

// Tar is a local path as the engine wants it: entries named from the
// path's last element (renamed to rebase when given), directories walked.
func Tar(info Info) (io.ReadCloser, error) {
	if _, err := os.Lstat(info.Path); err != nil {
		return nil, err
	}
	dir, base := Split(info.Path)
	r, w := io.Pipe()
	go func() {
		tw := tar.NewWriter(w)
		seen := map[uint64]string{}
		root := filepath.Join(dir, base)
		err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			if base == "." && rel != "." {
				rel = "." + string(filepath.Separator) + rel
			}
			if info.RebaseName != "" {
				repl := info.RebaseName
				if repl == string(filepath.Separator) {
					repl = ""
				}
				rel = strings.Replace(rel, base, repl, 1)
			}
			return addFile(tw, p, filepath.ToSlash(rel), fi, seen)
		})
		if err == nil {
			err = tw.Close()
		}
		_ = w.CloseWithError(err)
	}()
	return r, nil
}

func addFile(tw *tar.Writer, p, name string, fi os.FileInfo, seen map[uint64]string) error {
	var link string
	if fi.Mode()&os.ModeSymlink != 0 {
		var err error
		if link, err = os.Readlink(p); err != nil {
			return err
		}
	}
	hdr, err := tar.FileInfoHeader(fi, link)
	if err != nil {
		return err
	}
	hdr.Uname, hdr.Gname = "", ""
	hdr.Format = tar.FormatPAX
	hdr.ModTime = hdr.ModTime.Truncate(time.Second)
	hdr.AccessTime, hdr.ChangeTime = time.Time{}, time.Time{}
	if fi.IsDir() && !strings.HasSuffix(name, "/") {
		name += "/"
	}
	hdr.Name = name
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && !fi.IsDir() && st.Nlink > 1 {
		if old, ok := seen[uint64(st.Ino)]; ok {
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeLink, old, 0
		} else {
			seen[uint64(st.Ino)] = hdr.Name
		}
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeReg && hdr.Size > 0 {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := io.Copy(tw, f); err != nil {
			return err
		}
	}
	return nil
}

// Untar extracts a stream into dir: no entry leaves dir, a directory is
// never replaced by a file nor a file by a directory, ownership is not
// changed, and setuid and setgid bits are not kept. Every entry is made
// relative to its parent directory's descriptor, reached from dir one
// component at a time without following a symbolic link (O_NOFOLLOW): a
// link the archive made, or one already under dir, is never written
// through, so an entry `x -> /Users/me` followed by `x/.zshrc` is refused
// rather than written to /Users/me. A file is created anew (O_EXCL), never
// opened through a link; a hard link must name an entry inside dir,
// reached the same way.
func Untar(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	dir = filepath.Clean(dir)
	root, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(root)
	type dirTime struct {
		parts []string
		t     time.Time
	}
	var dirs []dirTime
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if name == "." && hdr.Typeflag == tar.TypeDir {
			continue
		}
		p := filepath.Join(dir, name)
		if !inside(dir, p) || p == dir {
			return fmt.Errorf("invalid tar entry %q: it leaves the destination", hdr.Name)
		}
		if err := extract(root, dir, p, hdr, tr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir {
			dirs = append(dirs, dirTime{components(dir, p), hdr.ModTime})
		}
	}
	for _, d := range dirs {
		parent, err := openParent(root, d.parts[:len(d.parts)-1], false, "")
		if err != nil {
			continue
		}
		ts := []unix.Timespec{unix.NsecToTimespec(d.t.UnixNano()), unix.NsecToTimespec(d.t.UnixNano())}
		_ = unix.UtimesNanoAt(parent, d.parts[len(d.parts)-1], ts, unix.AT_SYMLINK_NOFOLLOW)
		unix.Close(parent)
	}
	return nil
}

// components is p's path below dir, one name each.
func components(dir, p string) []string {
	rel, _ := filepath.Rel(dir, p)
	return strings.Split(rel, string(filepath.Separator))
}

// extract makes one entry at p (inside dir, whose descriptor is root).
func extract(root int, dir, p string, hdr *tar.Header, content io.Reader) error {
	parts := components(dir, p)
	base := parts[len(parts)-1]
	parent, err := openParent(root, parts[:len(parts)-1], true, hdr.Name)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	exists := unix.Fstatat(parent, base, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
	isDir := exists && st.Mode&unix.S_IFMT == unix.S_IFDIR
	switch {
	case isDir && hdr.Typeflag != tar.TypeDir:
		return fmt.Errorf("cannot overwrite directory %q with non-directory %q", p, dir)
	case exists && !isDir && hdr.Typeflag == tar.TypeDir:
		return fmt.Errorf("cannot overwrite non-directory %q with directory %q", p, dir)
	case exists && !isDir:
		if err := unix.Unlinkat(parent, base, 0); err != nil {
			return &os.PathError{Op: "unlink", Path: p, Err: err}
		}
	}
	mode := hdr.FileInfo().Mode()
	// Permission bits, and a directory's sticky bit; never setuid or
	// setgid (docker cp keeps them; a container's setuid file is not one
	// on the Mac).
	perm := uint32(mode.Perm())
	if hdr.Typeflag == tar.TypeDir && mode&os.ModeSticky != 0 {
		perm |= unix.S_ISVTX
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		if !isDir {
			if err := unix.Mkdirat(parent, base, perm&0o777); err != nil {
				return &os.PathError{Op: "mkdir", Path: p, Err: err}
			}
		}
	case tar.TypeReg, tar.TypeRegA:
		fd, err := unix.Openat(parent, base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm&0o777)
		if err != nil {
			return &os.PathError{Op: "create", Path: p, Err: err}
		}
		f := os.NewFile(uintptr(fd), p)
		if _, err := io.Copy(f, content); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Chmod(os.FileMode(perm)); err != nil {
			_ = f.Close()
			return err
		}
		_ = unix.Futimes(fd, []unix.Timeval{unix.NsecToTimeval(hdr.ModTime.UnixNano()), unix.NsecToTimeval(hdr.ModTime.UnixNano())})
		return f.Close()
	case tar.TypeSymlink:
		target := filepath.Join(filepath.Dir(p), hdr.Linkname)
		if filepath.IsAbs(hdr.Linkname) {
			target = filepath.Join(dir, hdr.Linkname)
		}
		if !inside(dir, target) {
			return fmt.Errorf("invalid symlink %q -> %q: it leaves the destination", p, hdr.Linkname)
		}
		if err := unix.Symlinkat(hdr.Linkname, parent, base); err != nil {
			return &os.PathError{Op: "symlink", Path: p, Err: err}
		}
		return nil
	case tar.TypeLink:
		target := filepath.Join(dir, filepath.Clean(filepath.FromSlash(hdr.Linkname)))
		if !inside(dir, target) || target == dir {
			return fmt.Errorf("invalid hardlink %q -> %q: it leaves the destination", p, hdr.Linkname)
		}
		tparts := components(dir, target)
		tparent, err := openParent(root, tparts[:len(tparts)-1], false, hdr.Name)
		if err != nil {
			return err
		}
		defer unix.Close(tparent)
		// Flags 0: a link to the entry itself, never through a symlink it
		// may be.
		if err := unix.Linkat(tparent, tparts[len(tparts)-1], parent, base, 0); err != nil {
			return &os.PathError{Op: "link", Path: p, Err: err}
		}
		return nil
	default:
		// Devices, FIFOs, global headers and the like are not made on the
		// Mac.
		return nil
	}
	if err := unix.Fchmodat(parent, base, perm, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "chmod", Path: p, Err: err}
	}
	return nil
}

// openParent opens the directory that parts name below root, one
// component at a time and never through a symbolic link; with create, a
// missing component is made (0755). entry names the archive entry an error
// is about.
func openParent(root int, parts []string, create bool, entry string) (int, error) {
	fd, err := unix.Openat(root, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	for i, part := range parts {
		next, err := unix.Openat(fd, part, flags, 0)
		if err == unix.ENOENT && create {
			if err := unix.Mkdirat(fd, part, 0o755); err != nil && err != unix.EEXIST {
				unix.Close(fd)
				return -1, &os.PathError{Op: "mkdir", Path: filepath.Join(parts[:i+1]...), Err: err}
			}
			next, err = unix.Openat(fd, part, flags, 0)
		}
		if err != nil {
			var st unix.Stat_t
			symlink := unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
			unix.Close(fd)
			switch {
			case symlink:
				return -1, fmt.Errorf("invalid tar entry %q: %s is a symbolic link, which cp does not write through",
					entry, filepath.Join(parts[:i+1]...))
			case err == unix.ENOTDIR:
				return -1, fmt.Errorf("invalid tar entry %q: %s is not a directory", entry, filepath.Join(parts[:i+1]...))
			}
			return -1, &os.PathError{Op: "open", Path: filepath.Join(parts[:i+1]...), Err: err}
		}
		unix.Close(fd)
		fd = next
	}
	return fd, nil
}

func inside(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// CopyTo extracts a container's tar stream at a local destination, as
// docker's cp does.
func CopyTo(content io.Reader, srcInfo Info, dst string) error {
	dstInfo, err := DestinationInfo(dst)
	if err != nil {
		return err
	}
	dir, stream, err := Prepare(content, srcInfo, dstInfo)
	if err != nil {
		return err
	}
	defer stream.Close()
	return Untar(stream, dir)
}
