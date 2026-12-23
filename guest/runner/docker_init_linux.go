package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// --init and --shm-size, in the container's OCI spec.
//
// --init runs the engine's own binary, bound read-only at /sbin/docker-init
// as dockerd binds tini there, as the container's PID 1: it starts the
// container's command, passes it every signal it gets, reaps every orphan,
// and exits as the command does (128+N for a signal). It is a process in the
// container's own PID namespace, with the container's user and limits.
//
// --shm-size replaces the pod's /dev/shm (CRI's, 64 MiB, as dockerd's
// default) with a tmpfs of that size of the container's own, charged to its
// memory.

const dockerInitPath = "/sbin/docker-init"

// dockerInitName is the name the engine's binary answers to as an init.
const dockerInitName = "docker-init"

// needsOCISpec reports whether the container's OCI spec needs this file's
// changes. Default 64 MiB /dev/shm without a container memory limit already
// matches CRI's pod /dev/shm tmpfs, so skip the extra OCI update in that case.
func (c dockerConfig) needsOCISpec() bool {
	needShm := c.HostConfig.ShmSize > 0 && (c.HostConfig.ShmSize != dockerShmDefault || c.HostConfig.Memory > 0)
	return needShm || (c.HostConfig.Init != nil && *c.HostConfig.Init)
}

func (c dockerConfig) specWithShmAndInit(original []byte) ([]byte, error) {
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(original, &spec); err != nil {
		return nil, err
	}
	var mounts []json.RawMessage
	if err := json.Unmarshal(spec["mounts"], &mounts); err != nil {
		return nil, fmt.Errorf("decode OCI mounts: %w", err)
	}
	if size := c.HostConfig.ShmSize; size > 0 {
		shm, _ := json.Marshal(dockerOCITmpfsMount{Destination: "/dev/shm", Type: "tmpfs", Source: "shm",
			Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=" + strconv.FormatInt(size, 10)}})
		replaced := false
		for i, raw := range mounts {
			var m struct{ Destination string }
			if json.Unmarshal(raw, &m) == nil && filepath.Clean(m.Destination) == "/dev/shm" {
				mounts[i], replaced = shm, true
			}
		}
		if !replaced {
			mounts = append(mounts, shm)
		}
	}
	if c.HostConfig.Init != nil && *c.HostConfig.Init {
		launcher, err := os.Executable()
		if err != nil {
			return nil, err
		}
		for _, raw := range mounts {
			var m struct{ Destination string }
			if json.Unmarshal(raw, &m) == nil && filepath.Clean(m.Destination) == dockerInitPath {
				return nil, errors.New("a mount at " + dockerInitPath + " collides with --init")
			}
		}
		bind, _ := json.Marshal(dockerOCITmpfsMount{Destination: dockerInitPath, Type: "bind", Source: launcher, Options: []string{"bind", "ro", "nosuid", "nodev"}})
		mounts = append(mounts, bind)
		var process map[string]json.RawMessage
		if err := json.Unmarshal(spec["process"], &process); err != nil {
			return nil, fmt.Errorf("decode OCI process: %w", err)
		}
		var argv []string
		if err := json.Unmarshal(process["args"], &argv); err != nil || len(argv) == 0 {
			return nil, errors.New("--init needs a command")
		}
		process["args"], _ = json.Marshal(append([]string{dockerInitPath, "--"}, argv...))
		spec["process"], _ = json.Marshal(process)
	}
	spec["mounts"], _ = json.Marshal(mounts)
	return json.Marshal(spec)
}

// runDockerInit is the engine's binary as a container's init: argv is what
// follows "--".
func runDockerInit(argv []string) int {
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "docker-init: no command")
		return 1
	}
	signals := make(chan os.Signal, 64)
	signal.Notify(signals)
	path, err := lookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "docker-init: %v\n", err)
		return 127
	}
	child, err := os.StartProcess(path, argv, &os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}, Env: os.Environ()})
	if err != nil {
		fmt.Fprintf(os.Stderr, "docker-init: %v\n", err)
		if errors.Is(err, os.ErrPermission) {
			return 126
		}
		return 127
	}
	for sig := range signals {
		s, _ := sig.(unix.Signal)
		switch s {
		case unix.SIGCHLD:
			for {
				var status unix.WaitStatus
				pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
				if pid <= 0 || err != nil {
					break
				}
				if pid == child.Pid {
					if status.Signaled() {
						return 128 + int(status.Signal())
					}
					return status.ExitStatus()
				}
			}
		case unix.SIGURG:
			// The Go runtime's own preemption signal.
		default:
			_ = unix.Kill(child.Pid, s)
		}
	}
	return 1
}

// lookPath finds a command as execvp does, on the container's PATH.
func lookPath(name string) (string, error) {
	if filepath.IsAbs(name) || filepath.Base(name) != name {
		return name, nil
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, dir := range filepath.SplitList(path) {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s: executable file not found in $PATH", name)
}
