package main

// A privileged container's new anonymous volumes start with what its image
// has at their paths, as dockerd fills a new, empty volume at its first
// mount. kind's node runs with `--volume /var`, and its image's /var (the
// package database, the preloaded Kubernetes images in containerd's store)
// must be there: on an empty /var the node's entrypoint stops at its first
// `update-alternatives`. Other containers' anonymous volumes still start
// empty (docs/docker-api-coverage.md).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// copyUpLocks serialises the copy-ups of one container: a second start of
// it waits, then finds the volumes filled.
var copyUpLocks sync.Map // container ID -> *sync.Mutex

// copyUpVolumes fills each of privileged container c's own anonymous volumes
// that is still empty with what c's image has at the volume's path. A path
// the image does not have, or has as anything but a directory, leaves the
// volume empty, as dockerd does.
func (s *dockerEngine) copyUpVolumes(c *dockerContainer) error {
	s.mu.Lock()
	spec, image, platform := c.Config, c.ImageID, c.ImagePlatform
	s.mu.Unlock()
	if !spec.HostConfig.Privileged || len(spec.AnonymousVolumes) == 0 || image == "" {
		return nil
	}
	lock, _ := copyUpLocks.LoadOrStore(c.ID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	type fill struct{ volume, target string }
	var fills []fill
	for _, m := range spec.HostConfig.Mounts {
		if m.Type != "volume" || !slices.Contains(spec.AnonymousVolumes, m.Source) || !anonymousVolumeName(m.Source) {
			continue
		}
		if entries, err := os.ReadDir(volumePath(m.Source)); err == nil && len(entries) == 0 {
			fills = append(fills, fill{m.Source, filepath.Clean(m.Target)})
		}
	}
	if len(fills) == 0 {
		return nil
	}
	if platform == "" {
		platform = "linux/arm64"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := os.MkdirAll(probeRoot, 0o700); err != nil {
		return err
	}
	root, err := os.MkdirTemp(probeRoot, "v")
	if err != nil {
		return err
	}
	defer func() {
		done, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if _, err := runCtr(done, "images", "unmount", "--rm", root); err != nil {
			log.Printf("volume copy-up: %v", err)
		}
		os.Remove(root)
	}()
	if _, err := runCtr(ctx, "images", "mount", "--platform", platform, image, root); err != nil {
		return fmt.Errorf("volume copy-up: mount the image: %w", err)
	}
	for _, f := range fills {
		begin := time.Now()
		files, bytes, err := copyImagePath(root, f.target, volumePath(f.volume))
		if err != nil {
			return fmt.Errorf("volume copy-up of the image's %s: %w", f.target, err)
		}
		if files > 0 {
			log.Printf("volume copy-up: container %.12s: the image's %s into volume %.12s: %d files, %d MiB in %s", c.ID, f.target, f.volume, files, bytes>>20, time.Since(begin).Round(time.Millisecond))
		}
	}
	return nil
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
	rel, err := filepath.Rel("/", filepath.Join("/", target))
	if err != nil {
		return 0, 0, err
	}
	srcFD, err := unix.Openat2(rootFD, rel, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
	if errors.Is(err, unix.ENOENT) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer unix.Close(srcFD)
	var st unix.Stat_t
	if err := unix.Fstat(srcFD, &st); err != nil {
		return 0, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, 0, nil
	}
	// The directory the descriptor holds: what WalkDir and Lstat see below
	// it is the image's, never a link followed.
	src := "/proc/self/fd/" + strconv.Itoa(srcFD) + "/."
	links := map[[2]uint64]string{}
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
		mode := os.FileMode(st.Mode & 0o7777)
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if r != "." {
				if err := os.Mkdir(to, 0o700); err != nil {
					return err
				}
			}
		case unix.S_IFREG:
			key := [2]uint64{st.Dev, st.Ino}
			if first, ok := links[key]; ok && st.Nlink > 1 {
				files++
				return os.Link(first, to)
			}
			n, err := copyRegularFile(p, to)
			if err != nil {
				return err
			}
			files++
			size += n
			if st.Nlink > 1 {
				links[key] = to
			}
		case unix.S_IFLNK:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			files++
			if err := os.Symlink(link, to); err != nil {
				return err
			}
			if err := unix.Lchown(to, int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
			copyXattrs(p, to)
			return unix.UtimesNanoAt(unix.AT_FDCWD, to, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
		case unix.S_IFCHR, unix.S_IFBLK, unix.S_IFIFO:
			if err := unix.Mknod(to, st.Mode, int(st.Rdev)); err != nil {
				return err
			}
			files++
		default:
			return nil // a socket: dockerd's copy leaves it out too
		}
		if err := unix.Lchown(to, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
		if err := os.Chmod(to, mode|fileModeBits(st.Mode)); err != nil {
			return err
		}
		copyXattrs(p, to)
		return unix.UtimesNanoAt(unix.AT_FDCWD, to, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return files, size, err
	}
	// Directory times again: copying their entries moved them.
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || !d.IsDir() {
			return walkErr
		}
		r, _ := filepath.Rel(src, p)
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(dst, r), []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
	})
	return files, size, err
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

// copyRegularFile copies from's content into a new file at to.
func copyRegularFile(from, to string) (int64, error) {
	in, err := os.OpenFile(from, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	return n, errors.Join(err, out.Close())
}

// copyXattrs copies from's extended attributes to to, as far as the file
// system takes them (file capabilities, ACLs, a nested overlay's own).
func copyXattrs(from, to string) {
	size, err := unix.Llistxattr(from, nil)
	if err != nil || size <= 0 {
		return
	}
	buf := make([]byte, size)
	if size, err = unix.Llistxattr(from, buf); err != nil {
		return
	}
	for _, name := range splitXattrNames(buf[:size]) {
		n, err := unix.Lgetxattr(from, name, nil)
		if err != nil {
			continue
		}
		value := make([]byte, n)
		if n, err = unix.Lgetxattr(from, name, value); err != nil {
			continue
		}
		_ = unix.Lsetxattr(to, name, value[:n], 0)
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
