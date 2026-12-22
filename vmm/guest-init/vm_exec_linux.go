//go:build linux

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	ioctlTIOCSPTLCK = 0x40045431
	ioctlTIOCGPTN   = 0x80045430
	ioctlTIOCSWINSZ = 0x5414
	ioctlTIOCSCTTY  = 0x540E
)

type linuxWinsize struct {
	Rows   uint16
	Cols   uint16
	Xpixel uint16
	Ypixel uint16
}

func openLinuxPTY(cols, rows uint16) (master *os.File, slave *os.File, err error) {
	mfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	unlock := int32(0)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), ioctlTIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", errno)
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), ioctlTIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", errno)
	}
	if cols > 0 && rows > 0 {
		setPTYSize(mfd, cols, rows)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	sfd, err := syscall.Open(slavePath, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	return os.NewFile(uintptr(mfd), "/dev/ptmx"), os.NewFile(uintptr(sfd), slavePath), nil
}

func setPTYSize(fd int, cols, rows uint16) {
	if cols == 0 || rows == 0 {
		return
	}
	ws := linuxWinsize{Rows: rows, Cols: cols}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
}

type syncedFrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncedFrameWriter) write(typ byte, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeExecFrame(s.w, typ, payload)
}

func defaultShellArgv() []string {
	for _, candidate := range []string{"/bin/bash", "/usr/bin/bash", "/bin/ash", "/bin/sh"} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			if candidate == "/bin/bash" || candidate == "/usr/bin/bash" {
				return []string{candidate, "-l"}
			}
			return []string{candidate}
		}
	}
	return []string{"/bin/sh"}
}

// PID-1 SIGCHLD reaper table: because guest-init is PID 1 and must call
// wait4(-1, WNOHANG) on SIGCHLD to reap orphaned grandchildren, calling
// cmd.Wait() directly in handleExecConn can lose a race with PID 1's wait4(-1)
// and get ECHILD. Registering each spawned child PID under execReapMu before
// wait4(-1) can observe it delivers the exact WaitStatus with zero races.
var (
	execReapMu  sync.Mutex
	execWaiters = map[int]chan syscall.WaitStatus{}
)

func startTrackedExecCmd(cmd *exec.Cmd) (<-chan syscall.WaitStatus, error) {
	ch := make(chan syscall.WaitStatus, 1)
	execReapMu.Lock()
	err := cmd.Start()
	if err == nil {
		execWaiters[cmd.Process.Pid] = ch
	}
	execReapMu.Unlock()
	if err != nil {
		return nil, err
	}
	return ch, nil
}

func reapTrackedChildren() {
	execReapMu.Lock()
	defer execReapMu.Unlock()
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
		if ch, ok := execWaiters[pid]; ok {
			delete(execWaiters, pid)
			ch <- ws
		}
	}
}

func waitTrackedExecCmd(cmd *exec.Cmd, ch <-chan syscall.WaitStatus) int32 {
	ws := <-ch
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	if ws.Signaled() {
		return int32(128 + ws.Signal())
	}
	return int32(ws.ExitStatus())
}

var execReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

func serveVsockExecListener(lfd int, poweroffCh chan<- struct{}, readyCh <-chan struct{}) {
	for {
		cfd, err := vsockAccept(lfd)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go handleExecConn(cfd, poweroffCh, readyCh)
	}
}

func handleExecConn(cfd int, poweroffCh chan<- struct{}, readyCh <-chan struct{}) {
	// Put AF_VSOCK into non-blocking mode and wrap with os.NewFile so Go's
	// epoll netpoller handles reads/writes without pinning OS threads AND
	// SetReadDeadline cleanly unblocks the stdin goroutine before Close().
	var conn io.ReadWriter
	var vf *os.File
	if err := syscall.SetNonblock(cfd, true); err == nil {
		vf = os.NewFile(uintptr(cfd), "vsock-exec")
		defer vf.Close()
		conn = vf
	} else {
		defer syscall.Close(cfd)
		conn = fdRW{fd: cfd}
	}
	fw := &syncedFrameWriter{w: conn}

	typ, payload, err := readExecFrame(conn)
	if err != nil {
		return
	}
	if typ == framePing {
		if readyCh != nil {
			<-readyCh
		}
		_ = fw.write(framePong, nil)
		return
	}
	if typ != frameExecReq {
		_ = fw.write(frameError, []byte(fmt.Sprintf("expected EXEC_REQ (0x01), got 0x%02x", typ)))
		return
	}
	req, err := decodeExecRequest(payload)
	if err != nil {
		_ = fw.write(frameError, []byte(fmt.Sprintf("decode EXEC_REQ: %v", err)))
		return
	}
	if req.PoweroffOnExit {
		// Always trigger clean VM poweroff on exit—even on early exec/user errors—
		// after shutting down our write half and waiting for the host to drain the
		// final frame (never use vsockPeerClosedBoth after local SHUT_WR; Linux's
		// af_vsock returns EPIPE immediately before virtio_vsock flushes frames).
		defer func() {
			_ = syscall.Shutdown(cfd, syscall.SHUT_WR)
			waitVsockPeerEOF(cfd, vf, 500*time.Millisecond)
			select {
			case poweroffCh <- struct{}{}:
			default:
			}
		}()
	}
	// Ensure network, sysctls, shares, /tmp, and /dev/pts are mounted before
	// acknowledging and spawning the command, while already holding the accepted
	// vsock stream so the host never retries or hits RST during boot.
	if readyCh != nil {
		<-readyCh
	}

	resolvedUID, resolvedGID, suppGroups, resolvedHome, uerr := resolveExecUser(req.User, req.UID, req.GID, "/etc/passwd", "/etc/group")
	if uerr != nil {
		_ = fw.write(frameError, []byte(uerr.Error()))
		return
	}
	if err := fw.write(frameExecAck, nil); err != nil {
		return
	}

	argv := req.Argv
	if len(argv) == 0 {
		argv = defaultShellArgv()
	}

	env := make([]string, 0, len(req.Env)+4)
	hasPath := false
	hasTerm := false
	hasHome := false
	for _, kv := range req.Env {
		if len(kv) >= 5 && kv[:5] == "PATH=" {
			hasPath = true
		} else if len(kv) >= 5 && kv[:5] == "TERM=" {
			hasTerm = true
		} else if len(kv) >= 5 && kv[:5] == "HOME=" {
			hasHome = true
		}
		env = append(env, kv)
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !hasTerm && req.TTY {
		env = append(env, "TERM=xterm-256color")
	}
	if !hasHome {
		if resolvedHome != "" {
			env = append(env, "HOME="+resolvedHome)
		} else if resolvedUID == 0 {
			env = append(env, "HOME=/root")
		} else {
			env = append(env, "HOME=/")
		}
	}

	exePath := argv[0]
	if resolved, lerr := lookupPathWithEnv(exePath, env); lerr == nil {
		exePath = resolved
	}
	cmd := exec.Command(exePath, argv[1:]...)
	cmd.Args = argv
	cmd.Env = env
	if req.Workdir != "" {
		cmd.Dir = req.Workdir
	} else {
		cmd.Dir = "/"
	}

	var sysAttr syscall.SysProcAttr
	if resolvedUID != 0 || resolvedGID != 0 {
		sysAttr.Credential = &syscall.Credential{Uid: resolvedUID, Gid: resolvedGID, Groups: suppGroups}
	}

	if req.TTY {
		master, slave, err := openLinuxPTY(req.Cols, req.Rows)
		if err != nil {
			_ = fw.write(frameError, []byte(err.Error()))
			return
		}
		defer master.Close()
		sysAttr.Setsid = true
		sysAttr.Setctty = true
		sysAttr.Ctty = 0
		cmd.SysProcAttr = &sysAttr
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave
		waitCh, err := startTrackedExecCmd(cmd)
		if err != nil {
			_ = slave.Close()
			_ = fw.write(frameError, []byte(fmt.Sprintf("start %s: %v", argv[0], err)))
			return
		}
		_ = slave.Close()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 32*1024)
			for {
				n, rerr := master.Read(buf)
				if n > 0 {
					if fw.write(frameStdout, buf[:n]) != nil {
						return
					}
				}
				if rerr != nil {
					return
				}
			}
		}()

		var inWG sync.WaitGroup
		inWG.Add(1)
		go func() {
			defer inWG.Done()
			for {
				ft, fp, rerr := readExecFrame(conn)
				if rerr != nil {
					// Client disconnected: hang up session group.
					if cmd.Process != nil {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
					}
					return
				}
				switch ft {
				case frameStdin:
					if len(fp) > 0 {
						_, _ = master.Write(fp)
					}
				case frameStdinEOF:
					// Send Ctrl-D on PTY when requested.
					_, _ = master.Write([]byte{0x04})
				case frameResize:
					if c, r, ok := decodeResizePayload(fp); ok {
						setPTYSize(int(master.Fd()), c, r)
					}
				case frameSignal:
					if sig, ok := decodeSignalPayload(fp); ok && cmd.Process != nil {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.Signal(sig))
					}
				}
			}
		}()

		exitCode := waitTrackedExecCmd(cmd, waitCh)
		// Drain remaining PTY bytes before closing.
		_ = master.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		wg.Wait()
		codeBytes := encodeExitPayload(exitCode)
		_ = fw.write(frameExit, codeBytes[:])
		if vf != nil {
			_ = vf.SetReadDeadline(time.Now())
			inWG.Wait()
		}
	} else {
		sysAttr.Setpgid = true
		cmd.SysProcAttr = &sysAttr
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			_ = fw.write(frameError, []byte(err.Error()))
			return
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdinPipe.Close()
			_ = fw.write(frameError, []byte(err.Error()))
			return
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
			_ = fw.write(frameError, []byte(err.Error()))
			return
		}
		waitCh, err := startTrackedExecCmd(cmd)
		if err != nil {
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
			_ = fw.write(frameError, []byte(fmt.Sprintf("start %s: %v", argv[0], err)))
			return
		}

		var outWG sync.WaitGroup
		pump := func(r io.Reader, frameType byte) {
			defer outWG.Done()
			bp := execReadBufPool.Get().(*[]byte)
			defer execReadBufPool.Put(bp)
			buf := *bp
			for {
				n, rerr := r.Read(buf)
				if n > 0 {
					if fw.write(frameType, buf[:n]) != nil {
						return
					}
				}
				if rerr != nil {
					return
				}
			}
		}
		outWG.Add(2)
		go pump(stdoutPipe, frameStdout)
		go pump(stderrPipe, frameStderr)

		var inWG sync.WaitGroup
		inWG.Add(1)
		go func() {
			defer inWG.Done()
			defer stdinPipe.Close()
			for {
				ft, fp, rerr := readExecFrame(conn)
				if rerr != nil {
					return
				}
				switch ft {
				case frameStdin:
					if len(fp) > 0 {
						if _, werr := stdinPipe.Write(fp); werr != nil {
							return
						}
					}
				case frameStdinEOF:
					return
				case frameSignal:
					if sig, ok := decodeSignalPayload(fp); ok && cmd.Process != nil {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.Signal(sig))
					}
				}
			}
		}()

		outWG.Wait()
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		exitCode := waitTrackedExecCmd(cmd, waitCh)
		codeBytes := encodeExitPayload(exitCode)
		_ = fw.write(frameExit, codeBytes[:])
		if vf != nil {
			_ = vf.SetReadDeadline(time.Now())
			inWG.Wait()
		}
	}
}

// waitVsockPeerEOF waits until the remote peer closes its write side (EOF or
// ECONNRESET on read) or timeout expires, without issuing a sendto() that would
// falsely return EPIPE after local SHUT_WR.
func waitVsockPeerEOF(cfd int, vf *os.File, timeout time.Duration) {
	if vf != nil {
		_ = vf.SetReadDeadline(time.Now().Add(timeout))
		var buf [64]byte
		for {
			n, err := vf.Read(buf[:])
			if n == 0 || err != nil {
				return
			}
		}
	}
	type pollfd struct {
		Fd      int32
		Events  int16
		Revents int16
	}
	const (
		pollIn  = 0x0001
		pollErr = 0x0008
		pollHup = 0x0010
	)
	deadline := time.Now().Add(timeout)
	var buf [64]byte
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return
		}
		ts := syscall.NsecToTimespec(rem.Nanoseconds())
		p := pollfd{Fd: int32(cfd), Events: pollIn}
		n, _, errno := syscall.Syscall6(
			syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&p)),
			1,
			uintptr(unsafe.Pointer(&ts)),
			0,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 || n <= 0 {
			return
		}
		if p.Revents&(pollHup|pollErr) != 0 {
			return
		}
		rn, rerr := syscall.Read(cfd, buf[:])
		if rn <= 0 && rerr != syscall.EAGAIN && rerr != syscall.EINTR {
			return
		}
	}
}

func lookupPathWithEnv(file string, env []string) (string, error) {
	for _, b := range file {
		if b == '/' {
			return file, nil
		}
	}
	pathVal := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, kv := range env {
		if len(kv) >= 5 && kv[:5] == "PATH=" {
			pathVal = kv[5:]
			break
		}
	}
	start := 0
	for i := 0; i <= len(pathVal); i++ {
		if i == len(pathVal) || pathVal[i] == ':' {
			dir := pathVal[start:i]
			start = i + 1
			if dir == "" {
				dir = "."
			}
			cand := dir + "/" + file
			if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return cand, nil
			}
		}
	}
	return file, exec.ErrNotFound
}
