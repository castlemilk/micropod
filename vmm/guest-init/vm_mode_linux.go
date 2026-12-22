//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const vmSpecMount = "/run/micropod-spec"
const vmSpecTag = "mp-spec"

// stage2VMMode boots a general-purpose Linux distro VM (`mp.mode=vm`) or
// fast ephemeral HVF sandbox (`mp.mode=sandbox`) without requiring containerd,
// oci-tools, or start.sh. Ready in ~100 ms cold / ~10 ms snapshot restore.
func stage2VMMode(mode string, params map[string]string) {
	timing := params["mp.timing"] == "1"
	poweroffCh := make(chan struct{}, 2)
	readyCh := make(chan struct{})

	// Bind AF_VSOCK exec listener immediately so the host's first connect()
	// succeeds without RST/retry backoff while mounts & network finish in parallel.
	if lfd, err := vsockListen(portExec); err == nil {
		go serveVsockExecListener(lfd, poweroffCh, readyCh)
	} else {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] vsock exec listen %d failed: %v\n", portExec, err)
	}

	// Register SIGCHLD/SIGTERM/SIGINT early so no child exit signal can be missed
	// once readyCh closes and commands spawn.
	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT)

	spec := VMSpec{
		Hostname: "micropod-vm",
		Network:  true,
		TmpfsTmp: true,
	}
	if mode == "sandbox" {
		spec.Hostname = "sandbox"
		spec.Network = false
	}

	// Prefer inline kernel cmdline spec (`mp.spec_b64=...`) to avoid a Virtio-FS
	// device + FUSE round-trips; fall back to `mp-spec` Virtio-FS share for large specs.
	usedSpecShare := false
	if b64 := params["mp.spec_b64"]; b64 != "" {
		if err := decodeInlineVMSpec(b64, &spec); err != nil {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] decode mp.spec_b64: %v\n", err)
		}
	} else if params["mp.spec"] == "1" {
		_ = os.MkdirAll(vmSpecMount, 0755)
		flags := uintptr(syscall.MS_RDONLY | syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC)
		if err := syscall.Mount(vmSpecTag, vmSpecMount, "virtiofs", flags, ""); err == nil {
			usedSpecShare = true
			if raw, err := os.ReadFile(vmSpecMount + "/spec.json"); err == nil {
				_ = json.Unmarshal(raw, &spec)
			}
		} else {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] mount %s: %v\n", vmSpecTag, err)
		}
	}
	if h := params["mp.hostname"]; h != "" {
		spec.Hostname = h
	}
	if spec.Hostname != "" {
		_ = syscall.Sethostname([]byte(spec.Hostname))
	}

	mustMount("devpts", "/dev/pts", "devpts", 0, "gid=5,mode=620")
	mustMount("tmpfs", "/dev/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")
	mustMount("cgroup2", "/sys/fs/cgroup", "cgroup2", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "")
	if spec.TmpfsTmp {
		opts := "mode=1777"
		if spec.TmpSizeMiB > 0 {
			opts = fmt.Sprintf("mode=1777,size=%dm", spec.TmpSizeMiB)
		}
		mustMount("tmpfs", "/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, opts)
	}

	// Parallelize network setup, performance/security sysctls, and Virtio-FS
	// share mounts so unprivileged_bpf_disabled=1 and VM sysctls are guaranteed
	// active before readyCh unblocks any guest workload (zero boot-time race).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if spec.Network {
			setupGuestNetwork(params["mp.mtu"])
			writeVMNetFiles(spec.Hostname, spec.DNS)
		} else {
			// Always bring up loopback so localhost works inside air-gapped sandboxes.
			setupLoopbackOnly()
			writeVMHostsOnly(spec.Hostname)
		}
	}()
	go func() {
		defer wg.Done()
		applyVMPerfSysctls(spec.Network)
	}()

	var mountedShares []string
	var shareMu sync.Mutex
	for _, sh := range spec.Shares {
		if sh.Tag == "" || sh.Target == "" {
			continue
		}
		wg.Add(1)
		go func(s VMShareSpec) {
			defer wg.Done()
			_ = os.MkdirAll(s.Target, 0755)
			flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
			if s.ReadOnly {
				flags |= syscall.MS_RDONLY
			}
			if err := syscall.Mount(s.Tag, s.Target, "virtiofs", flags, ""); err != nil {
				fmt.Fprintf(os.Stderr, "[mp-hvf-init] mount share %s -> %s: %v\n", s.Tag, s.Target, err)
				return
			}
			shareMu.Lock()
			mountedShares = append(mountedShares, s.Target)
			shareMu.Unlock()
		}(sh)
	}
	wg.Wait()

	// Unblock any host exec/ping request already waiting on port 2380!
	close(readyCh)
	if timing {
		fmt.Printf("[mp-hvf-init] timing vm_ready=%dms\n", guestBoottimeMs())
	}
	fmt.Println("MICROPOD_VM_READY")

	// Scheduler slice tuning and host control loop never race with guest sysctls.
	go func() {
		if !(mode == "sandbox" && spec.FastPoweroff && params[schedSliceArg] == "") {
			configureSchedulerSlice(params)
		}
	}()
	go runHostControlLoop(poweroffCh)
	if mode == "vm" {
		startIdleTrim(params)
		startIdleReclaim(params)
	}

	// Optional direct interactive shell on /dev/hvc0 (`mp.tty_shell=1`).
	var shellDone chan struct{}
	if params["mp.tty_shell"] == "1" {
		shellDone = make(chan struct{}, 1)
		go func() {
			runInteractiveConsoleShell()
			shellDone <- struct{}{}
		}()
	}

	for {
		select {
		case <-poweroffCh:
			vmGracefulStop(mountedShares, usedSpecShare, budget.Load(), spec.FastPoweroff)
			return
		case <-shellDone:
			vmGracefulStop(mountedShares, usedSpecShare, budget.Load(), spec.FastPoweroff)
			return
		case sig := <-sigCh:
			if sig == syscall.SIGCHLD {
				reapTrackedChildren()
			} else {
				vmGracefulStop(mountedShares, usedSpecShare, budget.Load(), spec.FastPoweroff)
				return
			}
		}
	}
}

func setupLoopbackOnly() {
	if nl, err := openRtnl(); err == nil {
		defer nl.close()
		if iface, err := net.InterfaceByName("lo"); err == nil {
			_ = nl.request(func(seq uint32) []byte { return linkUpMsg(seq, iface.Index) })
		}
	}
}

func writeVMHostsOnly(hostname string) {
	if hostname == "" {
		hostname = "sandbox"
	}
	_ = os.MkdirAll("/etc", 0755)
	_ = os.WriteFile("/etc/hosts", []byte("127.0.0.1 localhost "+hostname+"\n::1 localhost\n"), 0644)
}

func writeVMNetFiles(hostname string, dns []string) {
	if hostname == "" {
		hostname = "micropod-vm"
	}
	_ = os.MkdirAll("/etc", 0755)
	var resolv strings.Builder
	if len(dns) == 0 {
		resolv.WriteString("nameserver 10.42.0.1\n")
	} else {
		for _, ip := range dns {
			if strings.TrimSpace(ip) != "" {
				resolv.WriteString("nameserver ")
				resolv.WriteString(strings.TrimSpace(ip))
				resolv.WriteByte('\n')
			}
		}
	}
	_ = os.WriteFile("/etc/resolv.conf", []byte(resolv.String()), 0644)
	hosts := fmt.Sprintf("127.0.0.1 localhost %s\n::1 localhost\n10.42.0.1 host.micropod.internal host.docker.internal\n", hostname)
	_ = os.WriteFile("/etc/hosts", []byte(hosts), 0644)
}

func guestMemTotalKB() uint64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				v, _ := strconv.ParseUint(fields[1], 10, 64)
				return v
			}
			break
		}
	}
	return 0
}

func applyVMPerfSysctls(enableNet bool) {
	baseSysctls := [][2]string{
		{"/proc/sys/vm/compaction_proactiveness", "0\n"},
		{"/proc/sys/vm/watermark_boost_factor", "0\n"},
		{"/proc/sys/vm/overcommit_memory", "1\n"},
		{"/proc/sys/vm/dirty_writeback_centisecs", "100\n"},
		{"/proc/sys/vm/dirty_expire_centisecs", "500\n"},
		{"/proc/sys/vm/vfs_cache_pressure", "50\n"},
		{"/proc/sys/kernel/sched_rt_runtime_us", "1000000\n"},
		{"/proc/sys/kernel/pid_max", "4194304\n"},
		{"/proc/sys/kernel/task_delayacct", "1\n"},
		{"/proc/sys/kernel/unprivileged_bpf_disabled", "1\n"},
		{"/proc/sys/fs/inotify/max_user_instances", "8192\n"},
		{"/proc/sys/fs/inotify/max_user_watches", "1048576\n"},
		{"/proc/sys/vm/max_map_count", "262144\n"},
		{"/sys/kernel/mm/lru_gen/enabled", "y\n"},
	}
	for _, kv := range baseSysctls {
		_ = os.WriteFile(kv[0], []byte(kv[1]), 0644)
	}
	if guestMemTotalKB() >= 4*1024*1024 {
		_ = os.WriteFile("/proc/sys/vm/dirty_background_bytes", []byte("67108864\n"), 0644)
		_ = os.WriteFile("/proc/sys/vm/dirty_bytes", []byte("536870912\n"), 0644)
	} else {
		_ = os.WriteFile("/proc/sys/vm/dirty_background_ratio", []byte("5\n"), 0644)
		_ = os.WriteFile("/proc/sys/vm/dirty_ratio", []byte("15\n"), 0644)
	}
	if enableNet {
		netSysctls := [][2]string{
			{"/proc/sys/net/core/rmem_max", "7500000\n"},
			{"/proc/sys/net/core/wmem_max", "7500000\n"},
			{"/proc/sys/net/core/somaxconn", "4096\n"},
			{"/proc/sys/net/core/netdev_max_backlog", "8192\n"},
			{"/proc/sys/net/ipv4/tcp_rmem", "4096 262144 7500000\n"},
			{"/proc/sys/net/ipv4/tcp_wmem", "4096 262144 7500000\n"},
			{"/proc/sys/net/ipv4/tcp_limit_output_bytes", "2097152\n"},
			{"/proc/sys/net/ipv4/tcp_slow_start_after_idle", "0\n"},
			{"/proc/sys/net/ipv4/tcp_tw_reuse", "1\n"},
			{"/proc/sys/net/ipv4/tcp_fastopen", "3\n"},
			{"/proc/sys/net/ipv4/tcp_notsent_lowat", "131072\n"},
			{"/proc/sys/net/ipv4/tcp_fin_timeout", "15\n"},
		}
		for _, kv := range netSysctls {
			_ = os.WriteFile(kv[0], []byte(kv[1]), 0644)
		}
	}
	// Tune virtio_blk multi-queue knobs on all vd* disks.
	if entries, err := os.ReadDir("/sys/block"); err == nil {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "vd") {
				continue
			}
			q := "/sys/block/" + e.Name() + "/queue/"
			_ = os.WriteFile(q+"rq_affinity", []byte("2\n"), 0644)
			_ = os.WriteFile(q+"add_random", []byte("0\n"), 0644)
			_ = os.WriteFile(q+"nr_requests", []byte("256\n"), 0644)
			if e.Name() == "vdb" {
				_ = os.WriteFile(q+"read_ahead_kb", []byte("512\n"), 0644)
			} else {
				_ = os.WriteFile(q+"read_ahead_kb", []byte("256\n"), 0644)
			}
		}
	}
}

func runInteractiveConsoleShell() {
	tty, err := os.OpenFile("/dev/hvc0", os.O_RDWR, 0)
	if err != nil {
		tty = os.Stdin
	} else {
		defer tty.Close()
	}
	argv := defaultShellArgv()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"TERM=xterm-256color",
	}
	cmd.Stdin = tty
	cmd.Stdout = tty
	cmd.Stderr = tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if waitCh, err := startTrackedExecCmd(cmd); err == nil {
		_ = waitTrackedExecCmd(cmd, waitCh)
	}
}

func vmGracefulStop(shares []string, usedSpecShare bool, total time.Duration, fast bool) {
	if fast {
		// Ephemeral sandbox whose cloned rootfs will be deleted immediately by the host:
		// unmount writable Virtio-FS shares cleanly, skip unnecessary ext4 fsync, and power off.
		for _, s := range shares {
			_ = syscall.Unmount(s, syscall.MNT_DETACH)
		}
		_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
		return
	}
	if total <= 0 {
		total = 5 * time.Second
	}
	armStopDeadline(total+orderlyStopSlack, true)
	trimStopping.Store(true)
	phases := splitShutdownBudget(total)
	_ = syscall.Kill(-1, syscall.SIGTERM)
	if !reapChildrenUntil(time.Now().Add(phases.term)) {
		_ = syscall.Kill(-1, syscall.SIGKILL)
		_ = reapChildrenUntil(time.Now().Add(phases.kill))
	}
	syscall.Sync()
	for _, s := range shares {
		_ = syscall.Unmount(s, syscall.MNT_DETACH)
	}
	if usedSpecShare {
		_ = syscall.Unmount(vmSpecMount, syscall.MNT_DETACH)
	}
	// MS_REMOUNT|MS_RDONLY commits the ext4 journal and flushes dirty buffers;
	// a second sync(2) afterward would force a redundant VIRTIO_BLK_T_FLUSH.
	_ = syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
}
