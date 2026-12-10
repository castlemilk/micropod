//go:build linux

package main

import (
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"unsafe"
)

// Linux arm64/x86_64 unified syscall number for pidfd_open(2).
const sysPidfdOpen = 434

type watchPollFD struct {
	Fd      int32
	Events  int16
	Revents int16
}

// watchPIDs blocks in a single kernel ppoll(2) over pidfds for all supplied PIDs
// with zero polling, zero wakeups, and zero CPU while every process stays alive.
// Returns immediately (exit 1) the instant any watched process exits or is killed
// (including SIGKILL/OOM), or exits 0 on SIGTERM/SIGINT.
func watchPIDs(pidArgs []string) int {
	if len(pidArgs) == 0 {
		return 0
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		os.Exit(0)
	}()

	pfds := make([]watchPollFD, 0, len(pidArgs))
	for _, raw := range pidArgs {
		pid, err := strconv.Atoi(raw)
		if err != nil || pid <= 0 {
			return 1
		}
		fd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
		if errno != 0 {
			// Process already exited before we started watching.
			return 1
		}
		pfds = append(pfds, watchPollFD{Fd: int32(fd), Events: 0x0001 /* POLLIN */})
	}
	defer func() {
		for _, p := range pfds {
			_ = syscall.Close(int(p.Fd))
		}
	}()

	for {
		n, _, errno := syscall.Syscall6(
			syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&pfds[0])),
			uintptr(len(pfds)),
			0, // infinite timeout: 0 idle wakeups/s
			0,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 || n > 0 {
			return 1
		}
	}
}
