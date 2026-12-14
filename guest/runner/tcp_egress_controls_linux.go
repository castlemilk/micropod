//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	linuxSOEEOriginZeroCopy     = 5
	linuxSOEECodeZeroCopyCopied = 1
)

// BulkSocketLowatSnapshot records actual kernel per-socket readback and namespace default.
type BulkSocketLowatSnapshot struct {
	RequestedBytes    int
	PerSocketReadback int
	NamespaceDefault  int
	UnsentQueueBytes  int
}

// ApplyBulkNotSentLowat sets TCP_NOTSENT_LOWAT on a real Linux TCP socket and reads back
// both the per-socket option and the network namespace default.
func ApplyBulkNotSentLowat(conn *net.TCPConn, thresholdBytes int) (BulkSocketLowatSnapshot, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return BulkSocketLowatSnapshot{}, err
	}
	var snap BulkSocketLowatSnapshot
	snap.RequestedBytes = thresholdBytes
	snap.NamespaceDefault = readNamespaceNotSentLowat()

	var opErr error
	if cerr := raw.Control(func(fd uintptr) {
		if thresholdBytes > 0 {
			if err := unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, thresholdBytes); err != nil {
				opErr = err
				return
			}
		}
		val, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
		if err != nil {
			opErr = err
			return
		}
		snap.PerSocketReadback = val
		if unsent, err := unix.IoctlGetInt(int(fd), unix.SIOCOUTQNSD); err == nil {
			snap.UnsentQueueBytes = unsent
		}
	}); cerr != nil {
		return snap, cerr
	}
	return snap, opErr
}

// ReadTCPNotSentBytes samples SIOCOUTQNSD (unsent bytes in kernel TCP write queue).
func ReadTCPNotSentBytes(conn *net.TCPConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var unsent int
	var opErr error
	if cerr := raw.Control(func(fd uintptr) {
		unsent, opErr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQNSD)
	}); cerr != nil {
		return 0, cerr
	}
	return unsent, opErr
}

func readNamespaceNotSentLowat() int {
	b, err := os.ReadFile("/proc/sys/net/ipv4/tcp_notsent_lowat")
	if err != nil {
		return -1
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return -1
	}
	return v
}

// SendZeroCopyAndDrain sends buf via sendmsg(MSG_ZEROCOPY) on a real Linux socket with SO_ZEROCOPY
// enabled and drains any available MSG_ERRQUEUE completion notifications into tracker.
func SendZeroCopyAndDrain(fd int, buf []byte, tracker *ZeroCopyCompletionTracker) (int, error) {
	n, err := unix.SendmsgN(fd, buf, nil, nil, unix.MSG_ZEROCOPY)
	if err != nil {
		return 0, err
	}
	if n > 0 && tracker != nil {
		tracker.RecordSend(int64(n))
	}
	_ = DrainZeroCopyCompletions(fd, tracker)
	return n, nil
}

// DrainZeroCopyCompletions reads non-blocking MSG_ERRQUEUE sock_extended_err ranges from fd.
func DrainZeroCopyCompletions(fd int, tracker *ZeroCopyCompletionTracker) int {
	oob := make([]byte, 256)
	dummy := make([]byte, 1)
	drained := 0
	for {
		_, oobn, _, _, err := unix.Recvmsg(fd, dummy, oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK {
				break
			}
			break
		}
		scms, perr := syscall.ParseSocketControlMessage(oob[:oobn])
		if perr != nil {
			break
		}
		for _, scm := range scms {
			if (scm.Header.Level == unix.SOL_IP && scm.Header.Type == unix.IP_RECVERR) ||
				(scm.Header.Level == unix.SOL_IPV6 && scm.Header.Type == unix.IPV6_RECVERR) {
				// struct sock_extended_err: errno(u32), origin(u8), type(u8), code(u8), pad(u8), info(u32), data(u32)
				if len(scm.Data) >= 16 {
					origin := scm.Data[4]
					code := scm.Data[6]
					lo := binary.LittleEndian.Uint32(scm.Data[8:12])
					hi := binary.LittleEndian.Uint32(scm.Data[12:16])
					if origin == linuxSOEEOriginZeroCopy {
						drained++
						if tracker != nil {
							tracker.ApplyCompletionRange(lo, hi, code == linuxSOEECodeZeroCopyCopied)
						}
					}
				}
			}
		}
	}
	return drained
}

// EnableSOZeroCopy activates SO_ZEROCOPY on a real Linux socket and verifies getsockopt readback.
func EnableSOZeroCopy(fd int) error {
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ZEROCOPY, 1); err != nil {
		return fmt.Errorf("setsockopt SO_ZEROCOPY: %w", err)
	}
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ZEROCOPY)
	if err != nil {
		return err
	}
	if v == 0 {
		return fmt.Errorf("SO_ZEROCOPY readback returned 0")
	}
	_ = unsafe.Sizeof(v)
	return nil
}
