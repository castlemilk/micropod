package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	taskapi "github.com/containerd/containerd/api/types/task"
	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const (
	dockerPID1Command = "container-stdio"
	dockerPID1Startup = 10 * time.Second
)

// The launcher's one message: consoleReady with the console's descriptors,
// or consoleRefused followed by why the container's command cannot run (at
// most consoleRefusalMax bytes in all), without descriptors. The launcher is
// the running engine's own binary (spec binds os.Executable()), so the two
// sides always agree; an engine from before consoleRefused would read one as
// invalid descriptors and fail the start all the same.
const (
	consoleReady      byte = 1
	consoleRefused    byte = 2
	consoleRefusalMax      = 4096
)

// dockerExecError is a start that failed because the container's command
// cannot be run: the status, message and exit code dockerd gives it.
type dockerExecError struct {
	exit int32
	err  apiError
}

func (e dockerExecError) Error() string { return e.err.Error() }
func (e dockerExecError) Unwrap() error { return e.err }

// execFailure is dockerd's answer to a start whose runtime could not execute
// the command, from the launcher's message (worded as runc's): moby's
// setExitCodeFromError (daemon/errors.go) matches the message as the docker
// CLI does for its own exit code, so the words matter, down to the
// ": permission denied" it adds to "is a directory".
func execFailure(why string) dockerExecError {
	message := "failed to create task for container: OCI runtime create failed: unable to start container process: " + why
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, unix.EACCES.Error()):
		return dockerExecError{126, apiError{400, message}}
	case strings.Contains(lower, unix.EISDIR.Error()):
		return dockerExecError{126, apiError{400, message + ": " + unix.EACCES.Error()}}
	case strings.Contains(lower, unix.ENOTDIR.Error()):
		return dockerExecError{127, apiError{400, message + ": Are you trying to mount a directory onto a file (or vice-versa)? Check if the specified host path exists and is the expected type"}}
	case strings.Contains(lower, "executable file not found"), strings.Contains(lower, "no such file or directory"):
		return dockerExecError{127, apiError{400, message}}
	}
	return dockerExecError{128, apiError{500, message}}
}

// The generation's I/O lives in the guest engine. Only the short launch
// handshake uses a socket mounted in the container.
type dockerPID1 struct {
	dir       string
	listener  *net.UnixListener
	tty       bool
	openStdin bool
	ready     chan struct{}
	closed    chan struct{}
	input     chan []byte
	inputDone chan struct{}
	output    dockerOutputDrain
	files     []*os.File
	// command, when set, is what the container runs instead of its own
	// command: the launcher itself, with these arguments (a stand-in's,
	// standInArgv).
	command []string

	mu       sync.Mutex
	terminal *os.File
	size     unix.Winsize
	err      error
}

func newDockerPID1(root string, config dockerConfig) (_ *dockerPID1, err error) {
	dir, err := os.MkdirTemp(root, "pid1-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	// The enclosing engine directory stays owner-only in the guest.
	if err := os.Chmod(dir, 0755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "launch"), nil, 0444); err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "io")
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: socket, Net: "unixpacket"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0666); err != nil {
		listener.Close()
		return nil, err
	}
	p := &dockerPID1{
		dir: dir, listener: listener,
		tty: config.Tty, openStdin: config.OpenStdin,
		ready: make(chan struct{}), closed: make(chan struct{}),
	}
	if config.OpenStdin {
		p.input = make(chan []byte)
		p.inputDone = make(chan struct{})
	}
	if size := config.HostConfig.ConsoleSize; len(size) == 2 {
		p.size = unix.Winsize{Row: size[0], Col: size[1]}
	}
	return p, nil
}

func (p *dockerPID1) spec(raw []byte) ([]byte, error) {
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, err
	}
	var process map[string]json.RawMessage
	if err := json.Unmarshal(spec["process"], &process); err != nil || process == nil {
		return nil, errors.New("OCI process is missing")
	}
	var argv []string
	if err := json.Unmarshal(process["args"], &argv); err != nil || len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("OCI process has no command")
	}
	mode := "output"
	if p.openStdin {
		mode = "pipes"
	}
	if p.tty {
		mode = "tty"
		var env []string
		if rawEnv := process["env"]; rawEnv != nil {
			if err := json.Unmarshal(rawEnv, &env); err != nil {
				return nil, err
			}
		}
		hasTerm := false
		for _, entry := range env {
			if strings.HasPrefix(entry, "TERM=") {
				hasTerm = true
				break
			}
		}
		if !hasTerm {
			env = append(env, "TERM=xterm")
			process["env"], _ = json.Marshal(env)
		}
	}
	launcher, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var mounts []json.RawMessage
	if err := json.Unmarshal(spec["mounts"], &mounts); err != nil {
		return nil, err
	}
	target := "/dev/.micropod-" + filepath.Base(p.dir)
	devTmpfs := false
	for _, m := range mounts {
		var mount struct{ Destination, Type string }
		if err := json.Unmarshal(m, &mount); err != nil {
			return nil, err
		}
		dest := filepath.Clean(mount.Destination)
		if dest == "/dev" {
			devTmpfs = mount.Type == "tmpfs"
		}
		if dest == target || strings.HasPrefix(dest, target+"/") {
			return nil, errors.New("OCI mount collides with the console")
		}
	}
	if !devTmpfs {
		return nil, errors.New("interactive console requires a private /dev tmpfs")
	}
	if p.command != nil {
		// A stand-in runs the launcher in its own mode, after its console.
		argv = append([]string{target + "/launch"}, p.command...)
	}
	// A target inside the runtime's /dev tmpfs keeps the image and writable
	// layer clean, including for readonly root filesystems and repeated starts.
	process["args"], _ = json.Marshal(append([]string{target + "/launch", dockerPID1Command, target + "/io", mode}, argv...))
	spec["process"], _ = json.Marshal(process)
	for _, bind := range []dockerOCITmpfsMount{
		{Destination: target, Type: "bind", Source: p.dir, Options: []string{"bind", "ro", "nosuid", "nodev"}},
		{Destination: target + "/launch", Type: "bind", Source: launcher, Options: []string{"bind", "ro", "nosuid", "nodev"}},
	} {
		data, _ := json.Marshal(bind)
		mounts = append(mounts, data)
	}
	spec["mounts"], _ = json.Marshal(mounts)
	return json.Marshal(spec)
}

// resolveCRIProcessArgs mirrors containerd CRI's customopts.WithProcessArgs so
// the engine can wrap PID 1 directly in cri.ContainerConfig without a second
// containers.Get + containers.Update(spec) BoltDB commit.
func resolveCRIProcessArgs(command, args, imgEntrypoint, imgCmd []string) []string {
	cmd, argv := command, args
	if len(cmd) == 0 {
		if len(argv) == 0 {
			argv = imgCmd
		}
		if len(imgEntrypoint) != 1 || imgEntrypoint[0] != "" {
			cmd = imgEntrypoint
		}
	}
	if len(cmd) == 0 && len(argv) == 0 {
		return nil
	}
	out := make([]string, 0, len(cmd)+len(argv))
	out = append(out, cmd...)
	out = append(out, argv...)
	return out
}

// configureCRI installs the PID-1 console wrapper mounts, command/args, and TTY
// TERM default directly onto cfg before cri.CreateContainer, eliminating the
// post-create containers.Get + containers.Update(spec) meta.db commit when no
// other OCI-only mutation is required. Returns false to fall back cleanly to
// installDockerOCI (e.g. missing image config, empty argv, or mount collision).
func (p *dockerPID1) configureCRI(cfg *cri.ContainerConfig, img dockerImageConfig) bool {
	if p == nil || cfg == nil {
		return false
	}
	launcher, err := os.Executable()
	if err != nil || launcher == "" {
		return false
	}
	target := "/dev/.micropod-" + filepath.Base(p.dir)
	for _, m := range cfg.Mounts {
		dst := filepath.Clean(m.GetContainerPath())
		if dst == "/dev" || dst == target || strings.HasPrefix(dst, target+"/") {
			return false
		}
	}
	var argv []string
	if p.command != nil {
		argv = append([]string{target + "/launch"}, p.command...)
	} else {
		if (len(cfg.Command) == 0 || p.tty) && !img.hasConfig {
			return false
		}
		argv = resolveCRIProcessArgs(cfg.Command, cfg.Args, img.entrypoint, img.cmd)
	}
	if len(argv) == 0 || argv[0] == "" {
		return false
	}
	mode := "output"
	if p.openStdin {
		mode = "pipes"
	}
	if p.tty {
		mode = "tty"
		hasTerm := false
		for _, kv := range cfg.Envs {
			if kv.GetKey() == "TERM" {
				hasTerm = true
				break
			}
		}
		if !hasTerm {
			for _, entry := range img.env {
				if strings.HasPrefix(entry, "TERM=") {
					hasTerm = true
					break
				}
			}
		}
		if !hasTerm {
			cfg.Envs = append(cfg.Envs, &cri.KeyValue{Key: "TERM", Value: "xterm"})
		}
	}
	wrappedArgs := make([]string, 0, 3+len(argv))
	wrappedArgs = append(wrappedArgs, dockerPID1Command, target+"/io", mode)
	wrappedArgs = append(wrappedArgs, argv...)
	cfg.Command = []string{target + "/launch"}
	cfg.Args = wrappedArgs
	cfg.Mounts = append(slices.Clone(cfg.Mounts),
		&cri.Mount{ContainerPath: target, HostPath: p.dir, Readonly: true},
		&cri.Mount{ContainerPath: target + "/launch", HostPath: launcher, Readonly: true},
	)
	return true
}

func unixPeerPID(conn *net.UnixConn) (int32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		cred, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err = errors.Join(err, peerErr); err != nil {
		return 0, err
	}
	return cred.Pid, nil
}

func (p *dockerPID1) accept(ctx context.Context, n node, id string, write outputSink, abort context.CancelFunc) error {
	if n.execTasks == nil {
		return errors.New("containerd task service is unavailable")
	}
	ctx, cancel := context.WithTimeout(dockerExecContext(ctx), dockerPID1Startup)
	defer cancel()
	reply, err := n.execTasks.Get(ctx, &tasks.GetRequest{ContainerID: id})
	if err != nil {
		return fmt.Errorf("get console task: %w", err)
	}
	task := reply.GetProcess()
	// Tasks.Get puts the init ID in Process.ID. Its ContainerID field is
	// unset in containerd's service response, even for the init task.
	if task.GetID() != id || task.GetPid() == 0 || task.GetStatus() != taskapi.Status_RUNNING {
		return errors.New("console task identity mismatch")
	}
	deadline, _ := ctx.Deadline()
	if err := p.listener.SetDeadline(deadline); err != nil {
		return err
	}
	for {
		conn, err := p.listener.AcceptUnix()
		if err != nil {
			return fmt.Errorf("accept PID 1 console: %w", err)
		}
		pid, err := unixPeerPID(conn)
		if err != nil || pid != int32(task.GetPid()) {
			conn.Close()
			continue
		}
		// Closing it also ends a refusing launcher's wait (refuseConsole).
		defer conn.Close()
		// Remove the socket before the launcher executes the image's command.
		if err := p.listener.Close(); err != nil {
			return err
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
		count := 2
		if p.tty {
			count = 1
		} else if p.openStdin {
			count = 3
		}
		p.files, err = receiveConsoleFiles(conn, count)
		if err != nil {
			return err
		}
		if p.tty {
			p.mu.Lock()
			p.terminal = p.files[0]
			if p.size.Row != 0 && p.size.Col != 0 {
				err = p.setSize()
			}
			p.mu.Unlock()
			if err != nil {
				return err
			}
		}
		p.startCopies(write, abort)
		close(p.ready)
		_, err = conn.Write([]byte{1})
		return err
	}
}

// receiveConsoleFiles reads the launcher's message: the console's count
// descriptors, or, when the command cannot run, the start's failure
// (execFailure).
func receiveConsoleFiles(conn *net.UnixConn, count int) (_ []*os.File, err error) {
	ready := make([]byte, consoleRefusalMax)
	rights := make([]byte, unix.CmsgSpace(3*4))
	n, m, flags, _, err := conn.ReadMsgUnix(ready, rights)
	if err != nil {
		return nil, err
	}
	msgs, err := unix.ParseSocketControlMessage(rights[:m])
	if err != nil {
		return nil, err
	}
	var fds []int
	defer func() {
		if err != nil {
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
	}()
	for _, msg := range msgs {
		values, err := unix.ParseUnixRights(&msg)
		if err != nil {
			return nil, err
		}
		fds = append(fds, values...)
	}
	if n > 1 && ready[0] == consoleRefused && len(fds) == 0 {
		return nil, execFailure(string(ready[1:n]))
	}
	if n != 1 || ready[0] != consoleReady || len(fds) != count || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return nil, errors.New("invalid console file descriptors")
	}
	for _, fd := range fds {
		if err := unix.SetNonblock(fd, true); err != nil {
			return nil, err
		}
	}
	files := make([]*os.File, 0, count)
	for _, fd := range fds {
		files = append(files, os.NewFile(uintptr(fd), "container stdio"))
	}
	return files, nil
}

func (p *dockerPID1) startCopies(write outputSink, abort context.CancelFunc) {
	var output sync.WaitGroup
	p.output = newDockerOutputDrain()
	copyOutput := func(f *os.File, stream string) {
		defer output.Done()
		buffer := make([]byte, 32<<10)
		reopenDelay := 10 * time.Millisecond
		for {
			n, err := f.Read(buffer)
			if n != 0 {
				reopenDelay = 10 * time.Millisecond
				if writeErr := write(stream, buffer[:n]); writeErr != nil {
					p.recordOutputError(writeErr, abort)
					return
				}
				p.output.advanced()
			}
			if err != nil {
				if p.tty && errors.Is(err, unix.EIO) && p.ttyReopened(reopenDelay) {
					reopenDelay = min(reopenDelay*2, 50*time.Millisecond)
					continue
				}
				if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) &&
					!(p.tty && errors.Is(err, unix.EIO)) {
					p.recordOutputError(err, abort)
				}
				return
			}
		}
	}
	output.Add(1)
	go copyOutput(p.files[0], "stdout")
	if !p.tty {
		output.Add(1)
		go copyOutput(p.files[1], "stderr")
	}
	go func() {
		output.Wait()
		close(p.output.done)
	}()
	if p.openStdin {
		input := p.files[0]
		if !p.tty {
			input = p.files[2]
		}
		go p.runInput(input)
	}
}

// ttyReopened waits out a terminal no process has open (EIO on its
// master): systemd as PID 1 hangs up its console (vhangup) and opens it
// again, and what it writes after is the container's output, as Docker's
// logs show it. It reports false once the generation is finishing.
func (p *dockerPID1) ttyReopened(delay time.Duration) bool {
	if delay <= 0 {
		delay = 10 * time.Millisecond
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-p.closed:
		return false
	case <-timer.C:
		return true
	}
}

func (p *dockerPID1) recordOutputError(err error, abort context.CancelFunc) {
	p.mu.Lock()
	p.err = errors.Join(p.err, err)
	p.mu.Unlock()
	abort()
}

func (p *dockerPID1) runInput(f *os.File) {
	defer close(p.inputDone)
	for {
		select {
		case <-p.closed:
			return
		case data := <-p.input:
			if data == nil {
				_ = f.Close()
				return
			}
			if _, err := f.Write(data); err != nil {
				return
			}
		}
	}
}

func (p *dockerPID1) sendInput(ctx context.Context, data []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		return io.ErrClosedPipe
	case <-p.inputDone:
		return io.ErrClosedPipe
	case p.input <- data:
		return nil
	}
}

func (p *dockerPID1) setSize() error {
	fd, err := p.terminal.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	err = fd.Control(func(raw uintptr) {
		resizeErr = unix.IoctlSetWinsize(int(raw), unix.TIOCSWINSZ, &p.size)
	})
	return errors.Join(err, resizeErr)
}

func (p *dockerPID1) resize(size unix.Winsize) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.closed:
		return io.ErrClosedPipe
	default:
	}
	p.size = size
	if p.terminal == nil {
		return nil
	}
	return p.setSize()
}

// The caller retires this generation after CRI stops or fails the task. Closing
// the files also releases a blocked console writer or a descendant's open tty.
func (p *dockerPID1) finish(ctx context.Context) error {
	close(p.closed)
	_ = p.listener.Close()
	if p.output.done != nil && ctx.Err() == nil {
		if err := p.output.waitForEOF(dockerOutputDrainIdle, ctx.Done()); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			log.Printf("drain Docker PID 1 console %s: %v", filepath.Base(p.dir), err)
		}
	}
	for _, f := range p.files {
		_ = f.Close()
	}
	if p.output.done != nil {
		<-p.output.done
		if p.openStdin {
			<-p.inputDone
		}
	}
	return errors.Join(p.err, os.RemoveAll(p.dir))
}
