package build

import (
	"context"
	"io"
	gofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tonistiigi/fsutil"
)

// What a build sends is what the engine's BuildKit asks of the session's
// file sync, and BuildKit asks for what the frontend asks for. buildx sends
// its local directories whole and leaves the choice to the frontend: the
// Dockerfile frontend asks only for the Dockerfile and its ignore file, and
// applies .dockerignore itself. A Dockerfile may name its own frontend
// (# syntax=), and that frontend can ask for anything in a directory the
// client offers. So micropod-docker offers no more than the Dockerfile
// frontend reads.

// contextMount is a local build context: dir without what its ignore
// patterns exclude. The Dockerfile frontend applies the same patterns when
// it reads the context; applied here too, an excluded file (.env, .git, a
// key) never leaves the Mac, whichever frontend asks.
func contextMount(dir string, excludes []string) (fsutil.FS, error) {
	fs, err := fsutil.NewFS(dir)
	if err != nil {
		return nil, err
	}
	if len(excludes) == 0 {
		return fs, nil
	}
	return fsutil.NewFilterFS(fs, &fsutil.FilterOpt{ExcludePatterns: excludes})
}

// dockerfileMount is the build's "dockerfile" local: of dir, only the files
// the Dockerfile frontend reads from it (moby/buildkit v0.26.3,
// frontend/dockerui/config.go): name, name.dockerignore, and dockerfile when
// name is Dockerfile (moby/moby#10858), with any symlink among them followed
// inside dir. The frontend reads .dockerignore from the context, never from
// here. With -f ~/Dockerfile, buildx offers the whole home directory.
func dockerfileMount(dir, name string) (fsutil.FS, error) {
	fs, err := fsutil.NewFS(dir)
	if err != nil {
		return nil, err
	}
	names := []string{name, name + ".dockerignore"}
	if path.Base(name) == "Dockerfile" {
		names = append(names, path.Join(path.Dir(name), "dockerfile"))
	}
	return onlyPaths(fs, names)
}

// onlyPaths is fs showing only names (and, for a symlink among them, what
// it leads to inside fs), and the directories that hold them.
func onlyPaths(fs fsutil.FS, names []string) (fsutil.FS, error) {
	only := exactFS{fs: fs, files: map[string]bool{}, dirs: map[string]bool{}}
	for _, name := range names {
		paths := []string{name}
		// FollowLinks reads a name with a wildcard as a pattern (every
		// file it matches); such a name is taken as it is.
		if !strings.ContainsAny(name, `*?[\`) {
			followed, err := fsutil.FollowLinks(fs, []string{name})
			if err != nil {
				return nil, err
			}
			paths = append(paths, followed...)
		}
		for _, p := range paths {
			p = path.Clean(filepath.ToSlash(p))
			only.files[p] = true
			for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
				only.dirs[d] = true
			}
		}
	}
	return only, nil
}

type exactFS struct {
	fs    fsutil.FS
	files map[string]bool
	dirs  map[string]bool
}

func (e exactFS) Walk(ctx context.Context, target string, fn gofs.WalkDirFunc) error {
	return e.fs.Walk(ctx, target, func(p string, d gofs.DirEntry, err error) error {
		if s := filepath.ToSlash(p); e.files[s] || e.dirs[s] {
			return fn(p, d, err)
		}
		if d != nil && d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
}

func (e exactFS) Open(p string) (io.ReadCloser, error) {
	if !e.files[path.Clean(filepath.ToSlash(p))] {
		return nil, &os.PathError{Op: "open", Path: p, Err: os.ErrNotExist}
	}
	return e.fs.Open(p)
}
