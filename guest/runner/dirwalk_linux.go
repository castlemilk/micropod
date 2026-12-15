package main

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const dirWalkBufSize = 32 << 10

var dirWalkBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, dirWalkBufSize)
		return &b
	},
}

// fstatatRaw invokes Linux newfstatat directly on a NUL-terminated entry name
// slice already sitting in a getdents64 buffer (zero string or C-byte copy
// allocations per file).
func fstatatRaw(dirFD int, nameNul []byte, st *unix.Stat_t, flags int) unix.Errno {
	if len(nameNul) == 0 {
		return unix.EINVAL
	}
	for {
		_, _, errno := unix.Syscall6(
			unix.SYS_NEWFSTATAT,
			uintptr(dirFD),
			uintptr(unsafe.Pointer(&nameNul[0])),
			uintptr(unsafe.Pointer(st)),
			uintptr(flags),
			0,
			0,
		)
		runtime.KeepAlive(nameNul)
		if errno != unix.EINTR {
			return errno
		}
	}
}

// forEachDirent streams entries from open directory fd via getdents64 into
// caller-provided buf (at least 4 KiB). For each entry other than "." and "..",
// fn receives name (without trailing NUL), nameNul (slice starting at the same
// byte and guaranteed NUL-terminated for fstatatRaw), and Linux d_type.
// Both slices alias buf and are only valid for the duration of fn.
func forEachDirent(fd int, buf []byte, fn func(name, nameNul []byte, dType uint8)) {
	// Linux struct linux_dirent64 layout (identical on arm64 and amd64):
	//   [0..8)   d_ino    uint64
	//   [8..16)  d_off    int64
	//   [16..18) d_reclen uint16
	//   [18]     d_type   uint8
	//   [19..)   d_name   NUL-terminated char[]
	const nameOff = 19
	for {
		n, err := unix.Getdents(fd, buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return
		}
		for off := 0; off+nameOff < n; {
			reclen := int(binary.NativeEndian.Uint16(buf[off+16 : off+18]))
			if reclen < nameOff || off+reclen > n {
				return
			}
			dType := buf[off+18]
			raw := buf[off+nameOff : off+reclen]
			off += reclen
			nul := bytes.IndexByte(raw, 0)
			if nul <= 0 {
				continue
			}
			name := raw[:nul]
			if name[0] == '.' && (nul == 1 || (nul == 2 && name[1] == '.')) {
				continue
			}
			fn(name, raw[:nul+1], dType)
		}
	}
}
