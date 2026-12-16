package main

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	dirWalkBufSize    = 32 << 10
	maxDirWalkFDDepth = 48
)

var dirWalkBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, dirWalkBufSize)
		return &b
	},
}

// dirBufStack leases one pooled 32 KiB getdents64 buffer per recursion depth
// and returns every leased buffer in release(). Using distinct buffers per
// depth lets callers recurse directly via openatRaw inside forEachDirent
// without clobbering the parent directory's entry slice.
type dirBufStack struct {
	bufs []*[]byte
}

func (s *dirBufStack) at(depth int) []byte {
	for len(s.bufs) <= depth {
		s.bufs = append(s.bufs, dirWalkBufPool.Get().(*[]byte))
	}
	return *s.bufs[depth]
}

func (s *dirBufStack) release() {
	for _, bp := range s.bufs {
		dirWalkBufPool.Put(bp)
	}
	s.bufs = nil
}

// openatRaw invokes Linux openat directly on a NUL-terminated entry name slice
// sitting in a getdents64 buffer (zero string or C-byte copy allocations).
func openatRaw(dirFD int, nameNul []byte, flags int) (int, unix.Errno) {
	if len(nameNul) == 0 {
		return -1, unix.EINVAL
	}
	for {
		fd, _, errno := unix.Syscall6(
			unix.SYS_OPENAT,
			uintptr(dirFD),
			uintptr(unsafe.Pointer(&nameNul[0])),
			uintptr(flags),
			0,
			0,
			0,
		)
		runtime.KeepAlive(nameNul)
		if errno != unix.EINTR {
			if errno != 0 {
				return -1, errno
			}
			return int(fd), 0
		}
	}
}

// unlinkatRaw invokes Linux unlinkat directly on a NUL-terminated entry name
// slice sitting in a getdents64 buffer (zero string or C-byte copy allocations).
func unlinkatRaw(dirFD int, nameNul []byte, flags int) unix.Errno {
	if len(nameNul) == 0 {
		return unix.EINVAL
	}
	for {
		_, _, errno := unix.Syscall6(
			unix.SYS_UNLINKAT,
			uintptr(dirFD),
			uintptr(unsafe.Pointer(&nameNul[0])),
			uintptr(flags),
			0,
			0,
			0,
		)
		runtime.KeepAlive(nameNul)
		if errno != unix.EINTR {
			return errno
		}
	}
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

// joinPathSegs builds a full path from base, ancestor entry segments, and a
// leaf entry name. Only invoked on rare depth >= maxDirWalkFDDepth / EMFILE
// overflow branches so normal directory walks allocate zero path strings.
func joinPathSegs(base string, segs [][]byte, leaf []byte) string {
	n := len(base) + 1 + len(leaf)
	for _, seg := range segs {
		n += 1 + len(seg)
	}
	b := make([]byte, 0, n)
	b = append(b, base...)
	for _, seg := range segs {
		b = append(b, '/')
		b = append(b, seg...)
	}
	b = append(b, '/')
	b = append(b, leaf...)
	return string(b)
}
