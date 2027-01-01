//go:build linux

// Minimal Linux arm64 PID-1 bootstrap & AF_VSOCK<->Unix socket supervisor for
// booting Micropod's unmodified Alpine 3.23 CI worker directly on micropod-vmm.
// Stage 1 (in initramfs): mounts /dev/vda ext4, copies itself to /newroot/run/mp-hvf-init,
// performs real switch_root so crun's pivot_root works cleanly.
// Stage 2 (on real ext4 root): mounts /proc, /sys, /dev, /run, /tmp, cgroup2,
// virtiofs shares (oci-tools -> /opt/micropod-oci, workspace -> host path,
// mp-config -> /run/micropod/host-config), configures lo, eth0 and eth1 over
// rtnetlink (netconf_linux.go), starts AF_VSOCK <-> Unix bridges for
// docker.sock (2375), oci.sock (2376), buildkit.sock (2377), ports.sock
// (2378), and supervises /opt/micropod-oci/runner/start.sh.
//
// Boot arguments: mp.workspace / mp.workspace_b64 (share mount point),
// mp.config=1 (mount the host config share, tag mp-config, read-only at
// /run/micropod/host-config; without it nothing is mounted and the engine uses
// its built-in policy defaults), mp.mtu (published link MTU; default: the
// device's), mp.published_path (macvlan | bridge | default), mp.worker /
// mp.instance (engine identity), mp.sched_base_slice_ns (the fair
// scheduler's base slice; default 0.4 ms, "default" keeps the kernel's;
// sched.go), mp.idle_trim (seconds between idle trims of the disks, or
// "off"; trim.go).
//
// Stopping: a host POWEROFF (or SIGTERM to PID 1) stops the engine within the
// host's SHUTDOWN_BUDGET, remounts ext4 read-only and powers off (PSCI
// SYSTEM_OFF). If the engine exits on its own, or init cannot start, the guest
// prints "MICROPOD_VMM_GUEST_STATUS <kind> <detail>", flushes the disk and
// resets (PSCI SYSTEM_RESET), so micropod-vmm exits 4 rather than 0.
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Pooled 256 KiB buffers for vsock <-> Unix streaming (8x fewer read/write
// syscalls on docker load/pull/build than io.Copy's default 32 KiB buffer).
var vsockBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256*1024)
		return &b
	},
}

func copyPooled(dst io.Writer, src io.Reader) (int64, error) {
	bp := vsockBufPool.Get().(*[]byte)
	defer vsockBufPool.Put(bp)
	return io.CopyBuffer(dst, src, *bp)
}

// statfs(2) f_flags bits (Linux ST_RDONLY, ST_NOSUID, ST_NODEV, ST_NOEXEC).
const (
	stRdonly = 0x1
	stNosuid = 0x2
	stNodev  = 0x4
	stNoexec = 0x8
)

const (
	afVsock                  = 40
	solVsock                 = 287
	soVMSocketsBufferSize    = 0
	soVMSocketsBufferMaxSize = 2
	// Match the Rust VMM's 4 MiB virtio-vsock BUF_ALLOC window so host-to-guest
	// streaming (docker load, buildkit, exec, port broker, depproxy) has ample
	// credit headroom under concurrent streams and never hits Linux's 256 KiB
	// default zero-credit stalls.
	vsockBufferSize    uint64 = 4 * 1024 * 1024
	vsockBufferMaxSize uint64 = 8 * 1024 * 1024
	vmaddrCidAny              = 0xffffffff
	vmaddrCidHost             = 2
	portDocker                = 2375
	portOCI                   = 2376
	portBuildkit              = 2377
	portBroker                = 2378
	portCtrl                  = 2379
	portDepProxy              = 2381
)

type sockaddrVM struct {
	Family    uint16
	Reserved1 uint16
	Port      uint32
	CID       uint32
	Flags     uint8
	Zero      [3]byte
}

func setVsockOptU64(fd int, opt int, val uint64) syscall.Errno {
	v := val
	_, _, errno := syscall.Syscall6(
		syscall.SYS_SETSOCKOPT,
		uintptr(fd),
		uintptr(afVsock),
		uintptr(opt),
		uintptr(unsafe.Pointer(&v)),
		unsafe.Sizeof(v),
		0,
	)
	if errno == syscall.ENOPROTOOPT {
		_, _, errno = syscall.Syscall6(
			syscall.SYS_SETSOCKOPT,
			uintptr(fd),
			uintptr(solVsock),
			uintptr(opt),
			uintptr(unsafe.Pointer(&v)),
			unsafe.Sizeof(v),
			0,
		)
	}
	return errno
}

// configureVsockBuffers raises an AF_VSOCK socket's max and target buffer size
// to match the VMM's 2 MiB credit window. Best-effort: ignores unsupported
// kernels or non-vsock test descriptors.
func configureVsockBuffers(fd int) {
	// Raise the ceiling before the target size so the kernel does not clamp
	// SO_VM_SOCKETS_BUFFER_SIZE down to the 256 KiB default maximum.
	_ = setVsockOptU64(fd, soVMSocketsBufferMaxSize, vsockBufferMaxSize)
	_ = setVsockOptU64(fd, soVMSocketsBufferSize, vsockBufferSize)
}

func vsockListen(port uint32) (int, error) {
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	configureVsockBuffers(fd)
	sa := sockaddrVM{Family: afVsock, Port: port, CID: vmaddrCidAny}
	_, _, errno := syscall.Syscall(syscall.SYS_BIND, uintptr(fd), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa))
	if errno != 0 {
		syscall.Close(fd)
		return -1, errno
	}
	if err := syscall.Listen(fd, 128); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

func vsockAccept(lfd int) (int, error) {
	var sa sockaddrVM
	sz := uint32(unsafe.Sizeof(sa))
	r, _, errno := syscall.Syscall6(syscall.SYS_ACCEPT4, uintptr(lfd), uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&sz)), syscall.SOCK_CLOEXEC, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	configureVsockBuffers(int(r))
	return int(r), nil
}

func vsockDialHost(port uint32) (int, error) {
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	configureVsockBuffers(fd)
	sa := sockaddrVM{Family: afVsock, Port: port, CID: vmaddrCidHost}
	_, _, errno := syscall.Syscall(syscall.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa))
	if errno != 0 {
		syscall.Close(fd)
		return -1, errno
	}
	return fd, nil
}

type fdRW struct{ fd int }

func (f fdRW) Read(p []byte) (int, error) {
	for {
		n, err := syscall.Read(f.fd, p)
		if err == syscall.EINTR {
			continue
		}
		if n == 0 && err == nil {
			return 0, io.EOF
		}
		return n, err
	}
}

func (f fdRW) Write(p []byte) (int, error) {
	total := 0
	for total < len(p) {
		n, err := syscall.Write(f.fd, p[total:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func vsockPeerClosedBoth(fd int) bool {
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
	p := pollfd{Fd: int32(fd), Events: pollIn}
	zero := syscall.Timespec{Sec: 0, Nsec: 0}
	_, _, errno := syscall.Syscall6(
		syscall.SYS_PPOLL,
		uintptr(unsafe.Pointer(&p)),
		1,
		uintptr(unsafe.Pointer(&zero)),
		0,
		0,
		0,
	)
	if errno == 0 && p.Revents&(pollHup|pollErr) != 0 {
		return true
	}
	// Linux af_vsock does not raise POLLHUP on peer SHUTDOWN_RCV|SHUTDOWN_SEND
	// until local shutdown too, but zero-byte sendto returns EPIPE immediately
	// when peer_shutdown has RCV_SHUTDOWN (full close) and 0 on half-close!
	var dummy byte
	_, _, sendErr := syscall.Syscall6(
		syscall.SYS_SENDTO,
		uintptr(fd),
		uintptr(unsafe.Pointer(&dummy)),
		0,
		uintptr(syscall.MSG_NOSIGNAL|syscall.MSG_DONTWAIT),
		0,
		0,
	)
	return sendErr == syscall.EPIPE || sendErr == syscall.ECONNRESET
}

func bridgeVsockToUnix(guestPort uint32, unixPath string) {
	lfd, err := vsockListen(guestPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] vsock listen %d failed: %v\n", guestPort, err)
		return
	}
	for {
		cfd, err := vsockAccept(lfd)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go func(vsockFD int) {
			// Integrate AF_VSOCK with Go's epoll netpoller so concurrent
			// bridged streams do not each pin two dedicated OS threads.
			if err := syscall.SetNonblock(vsockFD, true); err != nil {
				defer syscall.Close(vsockFD)
				uconn := dialEngineSocket(unixPath, engineDialBudget, engineDialInterval, systemDialClock{})
				if uconn == nil {
					return
				}
				defer uconn.Close()
				vs := fdRW{fd: vsockFD}
				done := make(chan struct{})
				go func() {
					_, err := copyPooled(uconn, vs)
					if err != nil || vsockPeerClosedBoth(vsockFD) {
						_ = uconn.Close()
					} else {
						_ = uconn.CloseWrite()
					}
					close(done)
				}()
				_, _ = copyPooled(vs, uconn)
				_ = syscall.Shutdown(vsockFD, syscall.SHUT_WR)
				<-done
				return
			}
			vf := os.NewFile(uintptr(vsockFD), "vsock")
			defer vf.Close()
			uconn := dialEngineSocket(unixPath, engineDialBudget, engineDialInterval, systemDialClock{})
			if uconn == nil {
				return
			}
			defer uconn.Close()
			done := make(chan struct{})
			go func() {
				_, err := copyPooled(uconn, vf)
				if err != nil || vsockPeerClosedBoth(vsockFD) {
					_ = uconn.Close()
				} else {
					_ = uconn.CloseWrite()
				}
				close(done)
			}()
			_, _ = copyPooled(vf, uconn)
			_ = syscall.Shutdown(vsockFD, syscall.SHUT_WR)
			<-done
		}(cfd)
	}
}

func bridgeUnixToVsockRW(c interface {
	io.ReadWriter
	CloseWrite() error
}, vs io.ReadWriter, vfd int) {
	done := make(chan struct{})
	go func() {
		_, _ = copyPooled(vs, c)
		_ = syscall.Shutdown(vfd, syscall.SHUT_WR)
		close(done)
	}()
	_, _ = copyPooled(c, vs)
	_ = c.CloseWrite()
	<-done
}

func bridgeUnixToVsockHost(unixPath string, hostPort uint32) {
	_ = os.MkdirAll(filepath.Dir(unixPath), 0700)
	_ = os.Remove(unixPath)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: unixPath, Net: "unix"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] unix listen %s failed: %v\n", unixPath, err)
		return
	}
	_ = os.Chmod(unixPath, 0600)
	for {
		uconn, err := ln.AcceptUnix()
		if err != nil {
			continue
		}
		go func(c *net.UnixConn) {
			defer c.Close()
			vfd, err := vsockDialHost(hostPort)
			if err != nil {
				return
			}
			// Integrate AF_VSOCK with Go's epoll netpoller so concurrent
			// port-broker and proxy streams do not pin two OS threads each.
			if err := syscall.SetNonblock(vfd, true); err != nil {
				defer syscall.Close(vfd)
				bridgeUnixToVsockRW(c, fdRW{fd: vfd}, vfd)
				return
			}
			vf := os.NewFile(uintptr(vfd), "vsock-host")
			defer vf.Close()
			bridgeUnixToVsockRW(c, vf, vfd)
		}(uconn)
	}
}

// budget is the shutdown time granted by the host (SHUTDOWN_BUDGET), or the default.
var budget shutdownBudget

func runHostControlLoop(poweroffCh chan<- struct{}) {
	backoff := 10 * time.Millisecond
	for {
		vfd, err := vsockDialHost(portCtrl)
		if err != nil {
			time.Sleep(backoff)
			if backoff < 2*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 10 * time.Millisecond
		_ = processCtrlStream(fdRW{fd: vfd}, ctrlHandlers{
			clock: syncRealtimeClock,
			poweroff: func() {
				select {
				case poweroffCh <- struct{}{}:
				default:
				}
			},
			budget: budget.Store,
			resizeFS: func(disk string, bytes uint64) {
				go resizeOnlineDisk(disk, bytes)
			},
		})
		_ = syscall.Close(vfd)
	}
}

// reportGuestFailure prints the console marker micropod-vmm turns into a
// failure exit code, on a line of its own.
func reportGuestFailure(kind, detail string) {
	fmt.Fprintf(os.Stderr, "[mp-hvf-init] %s: %s\n", kind, detail)
	fmt.Printf("\n%s\n", guestFailureLine(kind, detail))
}

func reapChildrenUntil(deadline time.Time) bool {
	for {
		for {
			var ws syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
			if err == syscall.ECHILD {
				return true
			}
			if pid <= 0 || err != nil {
				break
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// gracefulStop ends the guest within `total`: stop every remaining daemon
// (containerd, job engine, service) so BoltDB and container state flush, sync,
// and remount ext4 read-only so the next boot needs no journal recovery. An
// orderly stop then powers off (PSCI SYSTEM_OFF); a failure stop resets (PSCI
// SYSTEM_RESET) so the host never mistakes it for a requested poweroff.
func gracefulStop(workspace string, total time.Duration, orderly bool) {
	// sync(2) and the unmounts can block behind a stalled virtio-fs request
	// (a host volume that stopped answering). Never let that keep the VM up:
	// the host is not waiting on a failure stop, so nothing else would end it.
	// A host-requested stop is timed by the host, which reports a forced stop
	// at its own deadline (budget + 1s); this one fires after it.
	deadline := total
	if orderly {
		deadline += orderlyStopSlack
	}
	armStopDeadline(deadline, orderly)
	trimStopping.Store(true)
	phases := splitShutdownBudget(total)
	_ = syscall.Kill(-1, syscall.SIGTERM)
	allGone := reapChildrenUntil(time.Now().Add(phases.term))
	if !allGone {
		_ = syscall.Kill(-1, syscall.SIGKILL)
		allGone = reapChildrenUntil(time.Now().Add(phases.kill))
	}
	syscall.Sync()
	if allGone {
		// No process is left and everything it wrote is on disk: shared
		// cache units still marked dirty by this boot are intact. The record
		// goes on the filesystem that holds them (the cache disk when there
		// is one).
		if err := recordCleanStop(cacheDisk, readBootID(bootIDFile)); err != nil {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] clean-stop record: %v\n", err)
		}
	}
	if workspace != "" {
		_ = syscall.Unmount(workspace, syscall.MNT_DETACH)
	}
	unmountExtraShares()
	_ = syscall.Unmount(hostConfigMount, syscall.MNT_DETACH)
	_ = syscall.Unmount("/opt/micropod-oci", syscall.MNT_DETACH)
	stopCacheDisk()
	if err := syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] remount / read-only: %v (next boot replays the journal)\n", err)
	}
	syscall.Sync()
	if orderly {
		_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
	}
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}

// armStopDeadline makes the final PSCI call itself if the stop path has not
// reached it in time. A Go timer runs on another thread, so it fires while the
// main goroutine is stuck in sync(2).
func armStopDeadline(after time.Duration, orderly bool) *time.Timer {
	return time.AfterFunc(after, func() {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] stop did not finish within %v; stopping the VM now\n", after)
		if orderly {
			_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
		}
		_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
	})
}

const (
	// orderlyStopSlack puts an orderly stop's own deadline past the host's.
	orderlyStopSlack = 2 * time.Second
	// fatalResetDeadline bounds the flush fatalReset attempts before resetting.
	fatalResetDeadline = 5 * time.Second
)

// fatalReset reports an init failure, flushes what it can and resets the VM.
// PID 1 must never simply exit: the kernel would panic instead.
func fatalReset(err error) {
	reportGuestFailure("init-failed", err.Error())
	armStopDeadline(fatalResetDeadline, false)
	syscall.Sync()
	unmountExtraShares()
	_ = syscall.Unmount(hostConfigMount, syscall.MNT_DETACH)
	stopCacheDisk()
	_ = syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
	syscall.Sync()
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
	os.Exit(1)
}

func mustMount(src, dst, fstype string, flags uintptr, data string) {
	_ = os.MkdirAll(dst, 0755)
	if err := syscall.Mount(src, dst, fstype, flags, data); err != nil {
		if err != syscall.EBUSY {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] mount %s -> %s (%s): %v\n", src, dst, fstype, err)
		}
	}
}

// mountHostConfig mounts the host config share read-only at
// /run/micropod/host-config, before start.sh so the engine's mount namespace
// has it, and returns what the engine is told about it (hostConfigState). A
// failure is reported (console marker included) but the boot goes on; the
// engine's cache policy then fails closed (no container is trusted by
// default), as the host asked for a policy the engine cannot read.
func mountHostConfig(params map[string]string) string {
	requested, err := hostConfigRequested(params)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v; no host config share\n", err)
	}
	if !requested {
		return hostConfigState(false, false)
	}
	if err := os.MkdirAll(hostConfigMount, 0755); err != nil {
		reportGuestFailure("config-share", fmt.Sprintf("mkdir %s: %v", hostConfigMount, err))
		return hostConfigState(true, false)
	}
	flags := uintptr(syscall.MS_RDONLY | syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC)
	if err := syscall.Mount(hostConfigTag, hostConfigMount, "virtiofs", flags, ""); err != nil {
		reportGuestFailure("config-share",
			fmt.Sprintf("mount %s at %s: %v; the engine's cache policy fails closed", hostConfigTag, hostConfigMount, err))
		return hostConfigState(true, false)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(hostConfigMount, &st); err == nil {
		fmt.Printf("[mp-hvf-init] host config: %s ro=%t nosuid=%t nodev=%t noexec=%t\n", hostConfigMount,
			st.Flags&stRdonly != 0, st.Flags&stNosuid != 0, st.Flags&stNodev != 0, st.Flags&stNoexec != 0)
	}
	return hostConfigState(true, true)
}

// cacheDisk is what became of the persistent cache disk this boot
// (cacheDiskNone, cacheDiskMounted or cacheDiskUnavailable).
var cacheDisk = cacheDiskNone

// mountPersistentCacheDisk mounts /dev/vdb (caches.ext4) at cacheDiskMount,
// so dependency caches survive a replaced disk.ext4 (BuildKit's state stays
// on the OS disk with the containerd snapshots it refers to; see
// cachedisk.go). It runs before the engine starts, so the engine's crash
// recovery reads the dirty marks and the clean-stop record on the disk that
// holds the stores. A disk the host attached that is missing or does not
// mount leaves shared caches off for the boot (reported as a guest failure,
// the boot goes on); nothing then writes stores below the mount point on the
// OS disk.
func mountPersistentCacheDisk(params map[string]string) string {
	requested, err := cacheDiskRequested(params)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v\n", err)
	}
	if !cacheDiskDevicePresent(cacheDiskDevice, requested) {
		if requested {
			reportGuestFailure("cache-disk", fmt.Sprintf("the host attached a cache disk but %s is missing; shared caches are off", cacheDiskDevice))
			return cacheDiskUnavailable
		}
		return cacheDiskNone
	}
	if err := os.MkdirAll(cacheDiskMount, 0711); err != nil {
		reportGuestFailure("cache-disk", fmt.Sprintf("mkdir %s: %v; shared caches are off", cacheDiskMount, err))
		return cacheDiskUnavailable
	}
	if enabled, err := enableCacheDiskDirIndex(cacheDiskDevice, toolsDir, newDiskGrower(cacheDiskDevice, toolsDir).run); err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] cache disk dir_index: %v (continuing mount)\n", err)
	} else if enabled {
		fmt.Printf("[mp-hvf-init] enabled ext4 dir_index on %s\n", cacheDiskDevice)
	}
	if err := mountExt4(cacheDiskDevice, cacheDiskMount, syscall.MS_NOATIME); err != nil {
		reportGuestFailure("cache-disk", fmt.Sprintf("mount %s at %s: %v; shared caches are off", cacheDiskDevice, cacheDiskMount, err))
		return cacheDiskUnavailable
	}
	fmt.Printf("[mp-hvf-init] persistent cache disk mounted: %s -> %s\n", cacheDiskDevice, cacheDiskMount)
	if dest, err := retireSplitBuildkit(); err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] retire %s: %v (it is never mounted)\n", splitBuildkitDir, err)
	} else if dest != "" {
		fmt.Printf("[mp-hvf-init] retired an earlier BuildKit root on the cache disk to %s\n", dest)
	}
	return cacheDiskMounted
}

// stopCacheDisk leaves the cache disk clean at a stop, after the final sync
// and the clean-stop record: the disk is remounted read-only, which commits
// its journal, so the next boot mounts it without a replay. It is best
// effort: a process that would not die keeps it writable, and the next mount
// replays the journal.
func stopCacheDisk() {
	if cacheDisk != cacheDiskMounted {
		return
	}
	if err := syscall.Mount("", cacheDiskMount, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] remount %s read-only: %v (next boot replays its journal)\n", cacheDiskMount, err)
	}
}

func guestBoottimeMs() int64 {
	const clockBoottime = 7
	var ts syscall.Timespec
	_, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&ts)), 0)
	if errno != 0 {
		return 0
	}
	return ts.Nano() / int64(time.Millisecond)
}

func stage1SwitchRoot() {
	mustMount("proc", "/proc", "proc", 0, "")
	if err := initializeBootClock(); err != nil {
		fatalReset(fmt.Errorf("boot clock: %w", err))
	}
	var params map[string]string
	if rawCmdline, err := os.ReadFile("/proc/cmdline"); err == nil {
		params = cmdlineParams(strings.Fields(string(rawCmdline)))
	}
	mode := params["mp.mode"]
	inProcessVMMode := mode == "vm" || mode == "sandbox"

	mustMount("sysfs", "/sys", "sysfs", 0, "")
	mustMount("devtmpfs", "/dev", "devtmpfs", 0, "")

	_ = os.MkdirAll("/newroot", 0755)
	for i := range 250 {
		if err := mountExt4("/dev/vda", "/newroot", syscall.MS_NOATIME); err == nil {
			break
		} else if i == 249 {
			fatalReset(fmt.Errorf("mount /dev/vda: %w", err))
		}
		time.Sleep(2 * time.Millisecond)
	}
	mustMount("tmpfs", "/newroot/run", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755")
	if !inProcessVMMode {
		// Copy ourselves into /newroot/run/mp-hvf-init before switch_root
		// (shared-machine mode re-execs --stage2 and spawns --stage3 / --watch-pids).
		selfBytes, err := os.ReadFile("/init")
		if err != nil {
			fatalReset(fmt.Errorf("read /init: %w", err))
		}
		if err := os.WriteFile("/newroot/run/mp-hvf-init", selfBytes, 0755); err != nil {
			fatalReset(fmt.Errorf("write /newroot/run/mp-hvf-init: %w", err))
		}
	}
	// Free the initramfs tmpfs directory entry for /init (~4-5 MiB) before
	// pivoting root (like switch_root(8)) so those RAM pages are not kept
	// duplicated across initramfs and /run.
	_ = os.Remove("/init")
	// Move virtual filesystems onto /newroot
	_ = os.MkdirAll("/newroot/proc", 0755)
	_ = os.MkdirAll("/newroot/sys", 0755)
	_ = os.MkdirAll("/newroot/dev", 0755)
	_ = syscall.Mount("/proc", "/newroot/proc", "", syscall.MS_MOVE, "")
	_ = syscall.Mount("/sys", "/newroot/sys", "", syscall.MS_MOVE, "")
	_ = syscall.Mount("/dev", "/newroot/dev", "", syscall.MS_MOVE, "")

	// Standard Linux switch_root so / is ext4 (required for crun pivot_root!)
	if err := syscall.Chdir("/newroot"); err != nil {
		fatalReset(fmt.Errorf("chdir /newroot: %w", err))
	}
	if err := syscall.Mount(".", "/", "", syscall.MS_MOVE, ""); err != nil {
		fatalReset(fmt.Errorf("MS_MOVE /: %w", err))
	}
	if err := syscall.Chroot("."); err != nil {
		fatalReset(fmt.Errorf("chroot .: %w", err))
	}
	_ = syscall.Chdir("/")
	if inProcessVMMode {
		// VM and sandbox modes never invoke --stage3 or --watch-pids, so skip
		// copying the ~5 MiB binary into tmpfs and re-exec'ing a second Go runtime.
		if params["mp.timing"] == "1" {
			fmt.Printf("[mp-hvf-init] timing stage1_done=%dms\n", guestBoottimeMs())
		}
		stage2VMMode(mode, params)
		return
	}
	if err := syscall.Exec("/run/mp-hvf-init", []string{"/run/mp-hvf-init", "--stage2"}, os.Environ()); err != nil {
		fatalReset(fmt.Errorf("exec stage2: %w", err))
	}
}

func stage2Fail(err error) {
	fatalReset(err)
}

func stage2Supervise() {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		stage2Fail(fmt.Errorf("read /proc/cmdline: %w", err))
	}
	fields := strings.Fields(string(cmdline))
	workspace, err := parseWorkspace(fields)
	if err != nil {
		stage2Fail(err)
	}
	params := cmdlineParams(fields)
	if mode := params["mp.mode"]; mode == "vm" || mode == "sandbox" {
		stage2VMMode(mode, params)
		return
	}
	mustMount("tmpfs", "/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")
	mustMount("devpts", "/dev/pts", "devpts", 0, "gid=5,mode=620")
	mustMount("tmpfs", "/dev/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")
	mustMount("cgroup2", "/sys/fs/cgroup", "cgroup2", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "")
	workerID := params["mp.worker"]
	if workerID == "" {
		workerID = "00000000-0000-4000-8000-000000000001"
	}
	instanceID := params["mp.instance"]
	if instanceID == "" {
		instanceID = "00000000-0000-4000-8000-000000000002"
	}
	_ = syscall.Sethostname([]byte("micropod-hvf"))

	// Mount Virtio-FS shares
	mustMount("oci-tools", toolsDir, "virtiofs", syscall.MS_RDONLY, "")
	if params[diskGrowParam] == "1" {
		// A maintenance boot: it grows the second disk and powers off; no
		// engine, network or workspace (diskgrow.go).
		growDiskAndPowerOff()
	}
	go prefetchTools(toolsDir, bootTools)

	// Run independent mounts and rtnetlink configuration concurrently to trim cold boot time.
	var bootWG sync.WaitGroup
	var publishedMTU int
	bootWG.Add(1)
	go func() {
		defer bootWG.Done()
		publishedMTU = setupGuestNetwork(params["mp.mtu"])
	}()
	bootWG.Add(1)
	go func() {
		defer bootWG.Done()
		cacheDisk = mountPersistentCacheDisk(params)
	}()
	if workspace != "" {
		if err := prepareWorkspaceMount(workspace); err != nil {
			stage2Fail(fmt.Errorf("prepare workspace mount %q: %w", workspace, err))
		}
		// nosuid,nodev: the Mac's files are not the guest's to elevate with. The
		// VMM also never keeps or reports set-id bits on them, because container
		// runtimes remount bind mounts without nosuid.
		if err := syscall.Mount("workspace", workspace, "virtiofs", syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
			stage2Fail(fmt.Errorf("mount workspace %q: %w", workspace, err))
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(workspace, &st); err == nil {
			fmt.Printf("[mp-hvf-init] workspace: %s nosuid=%t nodev=%t\n",
				workspace, st.Flags&stNosuid != 0, st.Flags&stNodev != 0)
		}
	}
	hostConfig := mountHostConfig(params)
	mountExtraShares(hostConfig, workspace)
	privateRoot, err := parsePrivateRoot(params, workspace)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v; the machine directory is not protected from binds\n", err)
	}
	bootWG.Wait()

	// Delegate cgroup2 root: move PID 1 to /sys/fs/cgroup/init, enable controllers on root,
	// and create /sys/fs/cgroup/worker so start.sh runs in a clean cgroup namespace (no kthreads).
	_ = os.MkdirAll("/sys/fs/cgroup/init", 0755)
	_ = os.WriteFile("/sys/fs/cgroup/init/cgroup.procs", []byte("1\n"), 0644)
	for _, ctrl := range []string{"+cpu", "+memory", "+pids", "+cpuset", "+io"} {
		_ = os.WriteFile("/sys/fs/cgroup/cgroup.subtree_control", []byte(ctrl+"\n"), 0644)
	}
	_ = os.MkdirAll("/sys/fs/cgroup/worker", 0755)
	configureSchedulerSlice(params)
	startIdleTrim(params)
	startIdleReclaim(params)

	// Minimal /etc/resolv.conf & /etc/hosts for job engine DNS startup.
	// Point host.docker.internal / host.micropod.internal at the eth0 egress
	// gateway (10.42.0.1) so allowlisted host loopback services (--allow-host-port)
	// are reachable directly by hostname or IP from inside containers.
	_ = os.WriteFile("/etc/resolv.conf", []byte("nameserver 10.42.0.1\n"), 0644)
	_ = os.WriteFile("/etc/hosts", []byte("127.0.0.1 localhost micropod-hvf\n10.42.0.1 host.docker.internal host.micropod.internal\n"), 0644)

	// Start AF_VSOCK <-> Unix bridges and host control channel BEFORE start.sh launches job engine!
	poweroffCh := make(chan struct{}, 1)
	go runHostControlLoop(poweroffCh)
	go bridgeUnixToVsockHost("/var/lib/micropod/ports.sock", portBroker)
	go bridgeVsockToUnix(portDocker, "/var/lib/micropod/docker.sock")
	go bridgeVsockToUnix(portOCI, "/var/lib/micropod/oci.sock")
	go bridgeVsockToUnix(portBuildkit, "/var/lib/micropod/buildkit.sock")
	go bridgeVsockToUnix(portDepProxy, "/var/lib/micropod/depproxy.sock")

	// Zombie reaper
	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT)

	env := []string{
		"PATH=/opt/micropod-oci/runner/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"MICROPOD_CI_WORKER_ID=" + workerID,
		"MICROPOD_CI_INSTANCE=" + instanceID,
		"MICROPOD_NATIVE_OCI=1",
		"MICROPOD_ENGINE_API=1",
	}
	if publishedMTU > 0 {
		// Engines with a dedicated published link serve ports on eth1; older ones
		// ignore these and keep their relay on eth0 (the VMM handles both).
		env = append(env,
			"MICROPOD_CI_PORT_THROUGHPUT=1",
			"MICROPOD_CI_PUBLISH_IPV4=10.43.0.2",
			"MICROPOD_CI_PUBLISH_GATEWAY=10.43.0.1",
			"MICROPOD_CI_PUBLISHED_MTU="+strconv.Itoa(publishedMTU),
		)
		if path, err := publishedPathEnv(params["mp.published_path"]); err != nil {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v; using the default\n", err)
			env = append(env, "MICROPOD_CI_PUBLISHED_PATH=macvlan")
		} else if path != "" {
			env = append(env, "MICROPOD_CI_PUBLISHED_PATH="+path)
		}
	}
	if workspace != "" {
		env = append(env, "MICROPOD_ENGINE_WORKSPACE="+workspace)
	}
	if hostConfig != "" {
		env = append(env, hostConfigEnv+"="+hostConfig)
	}
	if privateRoot != "" {
		env = append(env, privateRootEnv+"="+privateRoot)
	}
	if cacheDisk != cacheDiskNone {
		env = append(env, cacheDiskEnv+"="+cacheDisk)
	}

	fmt.Println("MICROPOD_VMM_INIT_READY")
	cmd := exec.Command("/run/mp-hvf-init", "--stage3")
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		reportGuestFailure("engine-exited", fmt.Sprintf("start failed: %v", err))
		gracefulStop(workspace, budget.Load(), false)
		os.Exit(1)
	}

	// PID 1 reaps every orphan with wait4(-1), so it also collects start.sh: a
	// separate cmd.Wait would race it and could lose the engine's exit status.
	enginePID := cmd.Process.Pid
	done := make(chan syscall.WaitStatus, 1)
	reap := func() {
		for {
			var ws syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
			if pid <= 0 || err != nil {
				return
			}
			if pid == enginePID {
				done <- ws
			}
		}
	}
	reap() // start.sh may already have exited before SIGCHLD was observed

	var shutdownTimer *time.Timer
	var shutdownTimeout <-chan time.Time
	var stopBudget time.Duration
	triggerShutdown := func() {
		if shutdownTimer == nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			stopBudget = budget.Load()
			shutdownTimer = time.NewTimer(engineStopGrace(stopBudget))
			shutdownTimeout = shutdownTimer.C
		}
	}

	for {
		select {
		case ws := <-done:
			if shutdownTimer != nil {
				// The host asked for this stop: power off in an orderly way.
				shutdownTimer.Stop()
				fmt.Fprintf(os.Stderr, "[mp-hvf-init] start.sh stopped: %s\n", waitDescription(ws))
				gracefulStop(workspace, stopBudget, true)
				return
			}
			// The engine died on its own. Keep the disk clean, then tell the host
			// this was a failure rather than a requested poweroff.
			reportGuestFailure("engine-exited", waitDescription(ws))
			gracefulStop(workspace, budget.Load(), false)
			return
		case <-poweroffCh:
			triggerShutdown()
		case <-shutdownTimeout:
			fmt.Fprintln(os.Stderr, "[mp-hvf-init] engine stop grace elapsed; stopping remaining processes")
			gracefulStop(workspace, stopBudget, true)
			return
		case sig := <-sigCh:
			if sig == syscall.SIGCHLD {
				reap()
			} else {
				triggerShutdown()
			}
		}
	}
}

func stage3LaunchWorker() {
	err := launchWorker("/sys/fs/cgroup/worker/cgroup.procs", []string{"/bin/sh", "/opt/micropod-oci/runner/start.sh"}, workerCalls, func() {})
	fmt.Fprintf(os.Stderr, "[mp-hvf-init] exec start.sh: %v\n", err)
	os.Exit(1)
}

// workerSyscalls are the namespace system calls launchWorker makes and its
// exec (tests record the thread each runs on).
type workerSyscalls struct {
	unshare func(flags int) error
	mount   func(source, target, fstype string, flags uintptr, data string) error
	unmount func(target string, flags int) error
	exec    func(argv0 string, argv, envv []string) error
}

var workerCalls = workerSyscalls{unshare: syscall.Unshare, mount: syscall.Mount, unmount: syscall.Unmount, exec: syscall.Exec}

// launchWorker moves this process into the worker cgroup (procs is its
// cgroup.procs), unshares the cgroup and mount namespaces, remounts
// /sys/fs/cgroup rooted at the worker cgroup (zero kernel threads visible)
// and execs argv. It returns only an exec error. between runs between those
// system calls; tests use it to move the goroutine to another thread.
//
// Namespaces belong to a thread, not to the process, and a goroutine can
// resume on another thread after a system call or a preemption. So the
// thread is locked before the unshare: an exec from a thread that never
// unshared, or a mount from one, starts start.sh in guest init's namespaces,
// where /sys/fs/cgroup is the real root. Its cgroup.procs lists the kernel
// threads, start.sh cannot move them (kthreadd is EINVAL), and its `set -e`
// ended the boot with status 1 and no message.
func launchWorker(procs string, argv []string, sys workerSyscalls, between func()) error {
	runtime.LockOSThread()
	_ = os.WriteFile(procs, []byte(strconv.Itoa(os.Getpid())+"\n"), 0644)
	between()
	const cloneNewCgroup = 0x02000000
	if err := sys.unshare(cloneNewCgroup | syscall.CLONE_NEWNS); err != nil {
		// start.sh then runs at the real root and says what it cannot move.
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] unshare the worker's cgroup and mount namespaces: %v\n", err)
	} else {
		between()
		_ = sys.mount("", "/", "", syscall.MS_REC|syscall.MS_SLAVE, "")
		between()
		_ = sys.unmount("/sys/fs/cgroup", syscall.MNT_DETACH)
		between()
		_ = sys.mount("cgroup2", "/sys/fs/cgroup", "cgroup2", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "")
	}
	between()
	return sys.exec(argv[0], argv, os.Environ())
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--stage2":
			stage2Supervise()
			return
		case "--stage3":
			stage3LaunchWorker()
			return
		case "--watch-pids":
			os.Exit(watchPIDs(os.Args[2:]))
		}
	}
	stage1SwitchRoot()
}
