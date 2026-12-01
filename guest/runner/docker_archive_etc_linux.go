package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// docker cp of /etc/hostname, /etc/hosts and /etc/resolv.conf out of a
// container (a GET or HEAD of its archive): the files it sees, as dockerd
// serves them from its own copies. They are binds over the container's root
// (docker_etc_files_linux.go: the engine's hostname and hosts, and its own,
// its network's or its pod's resolv.conf), so a running container's are
// read in its own mount namespace. A stopped one keeps the hostname and
// hosts its last start wrote, and its resolv.conf when its create named DNS
// options (the engine wrote that one too); a network's or a pod's
// resolv.conf went with its start. A copy into any of them stays refused
// (archiveReservedPath): the runtime supplies them at every start.

// maxArchiveEtcFile bounds what is served: each is a few lines.
const maxArchiveEtcFile = 1 << 20

func archiveEtcPath(absolute string) bool {
	switch absolute {
	case "/etc/hostname", "/etc/hosts", "/etc/resolv.conf":
		return true
	}
	return false
}

// serveArchiveEtc answers a GET or HEAD of one of the three paths.
func (s *dockerEngine) serveArchiveEtc(w http.ResponseWriter, r *http.Request, c *dockerContainer, p dockerArchivePath) error {
	if p.directory {
		return fail(http.StatusNotFound, "archive path is not a directory: "+p.absolute)
	}
	// A start rewrites the engine's copies: read between starts, not during one.
	unlock, err := s.lockContainerLifecycle(r.Context(), c)
	if err != nil {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	f, err := s.openArchiveEtc(r.Context(), c, p.absolute)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchiveEtcFile {
		return fail(http.StatusForbidden, "archive path is inaccessible: "+p.absolute)
	}
	stat := dockerArchiveStat{Name: p.name, Size: info.Size(), Mode: info.Mode(), Mtime: info.ModTime().UTC()}
	data, err := json.Marshal(stat)
	if err != nil {
		return err
	}
	w.Header().Set(archiveStatHeader, base64.StdEncoding.EncodeToString(data))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := (dockerArchiveView{}).writeTar(r.Context(), w, p, f, stat); err != nil {
		panic(http.ErrAbortHandler) // as serveArchiveView: the tar has begun
	}
	return nil
}

// openArchiveEtc opens (O_PATH) the file c sees at absolute.
func (s *dockerEngine) openArchiveEtc(ctx context.Context, c *dockerContainer, absolute string) (*os.File, error) {
	s.mu.Lock()
	removed, running := c.removed || c.Phase == "removing", c.Phase == "running"
	s.mu.Unlock()
	if removed {
		return nil, fail(http.StatusNotFound, "container removed")
	}
	if running {
		return s.openRunningArchiveEtc(ctx, c, absolute)
	}
	h := c.Config.HostConfig
	if absolute == "/etc/resolv.conf" && len(h.Dns) == 0 && len(h.DnsSearch) == 0 && len(h.DnsOptions) == 0 {
		return nil, fail(http.StatusNotFound, "no such container path: /etc/resolv.conf (a stopped container's resolv.conf was its network's or its pod's, and went with its start: copy it while it runs)")
	}
	fd, err := unix.Open(filepath.Join(c.dir(), filepath.Base(absolute)), unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		// Written at its first start: none before it.
		return nil, fail(http.StatusNotFound, "no such container path: "+absolute+" (the engine writes it at the container's first start)")
	}
	if err != nil {
		return nil, archivePathError(absolute, err)
	}
	return os.NewFile(uintptr(fd), absolute), nil
}

// openRunningArchiveEtc opens absolute in the mount namespace of c's
// running process: its root, resolved inside it (an absolute link resolves
// against the container's root, never the machine's), magic links refused.
func (s *dockerEngine) openRunningArchiveEtc(ctx context.Context, c *dockerContainer, absolute string) (*os.File, error) {
	cgroup, pid, err := s.containerCgroup(ctx, c)
	if err != nil {
		return nil, err
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	root, err := unix.Open(filepath.Join(proc, "root"), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	defer unix.Close(root)
	// Its process may have gone, and its PID gone to another, between the
	// check and the open: the root is the container's only if the process
	// that has the PID now is still in the container's cgroup.
	b, err := os.ReadFile(filepath.Join(proc, "cgroup"))
	if cg, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::"); err != nil || !ok ||
		filepath.Join("/sys/fs/cgroup", cg) != cgroup {
		return nil, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	fd, err := unix.Openat2(root, strings.TrimPrefix(absolute, "/"), &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, archivePathError(absolute, err)
	}
	return os.NewFile(uintptr(fd), absolute), nil
}
