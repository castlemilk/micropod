package main

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

// AF_VSOCK port for multiplexed command execution & interactive PTY sessions
// (used by both `micropod sandbox run` on HVF and `micropod vm shell|exec`).
const portExec = 2380

const (
	frameExecReq  byte = 0x01 // Client -> Guest: JSON ExecRequest
	frameStdin    byte = 0x02 // Client -> Guest: raw stdin bytes
	frameStdinEOF byte = 0x03 // Client -> Guest: close child stdin
	frameResize   byte = 0x04 // Client -> Guest: [cols:u16 BE][rows:u16 BE]
	frameSignal   byte = 0x05 // Client -> Guest: [signum:u32 BE]
	framePing     byte = 0x06 // Client -> Guest: readiness/liveness ping

	frameExecAck byte = 0x10 // Guest -> Client: EXEC_REQ accepted, starting process
	frameStdout  byte = 0x11 // Guest -> Client: stdout (or PTY output)
	frameStderr  byte = 0x12 // Guest -> Client: stderr (non-TTY mode)
	frameExit    byte = 0x13 // Guest -> Client: [exitCode:i32 BE]
	frameError   byte = 0x14 // Guest -> Client: UTF-8 error text
	framePong    byte = 0x16 // Guest -> Client: readiness/liveness pong

	maxExecFrameLen = 4 << 20
)

// ExecRequest is the JSON payload sent in frameExecReq on port 2380.
type ExecRequest struct {
	Argv           []string `json:"argv"`
	Env            []string `json:"env,omitempty"`
	Workdir        string   `json:"workdir,omitempty"`
	TTY            bool     `json:"tty,omitempty"`
	Cols           uint16   `json:"cols,omitempty"`
	Rows           uint16   `json:"rows,omitempty"`
	UID            uint32   `json:"uid,omitempty"`
	GID            uint32   `json:"gid,omitempty"`
	User           string   `json:"user,omitempty"`
	PoweroffOnExit bool     `json:"poweroff_on_exit,omitempty"`
}

// VMSpec is the optional host-supplied specification mounted read-only at
// /run/micropod-spec/spec.json (Virtio-FS tag `mp-spec`) in `mp.mode=vm|sandbox`.
type VMSpec struct {
	Hostname     string        `json:"hostname,omitempty"`
	Network      bool          `json:"network,omitempty"`
	DNS          []string      `json:"dns,omitempty"`
	TmpfsTmp     bool          `json:"tmpfs_tmp,omitempty"`
	TmpSizeMiB   uint64        `json:"tmp_size_mib,omitempty"`
	FastPoweroff bool          `json:"fast_poweroff,omitempty"`
	Shares       []VMShareSpec `json:"shares,omitempty"`
}

type VMShareSpec struct {
	Tag      string `json:"tag"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

var execFrameWritePool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024+5)
		return &b
	},
}

// decodeInlineVMSpec decodes a host-supplied `mp.spec_b64=<raw-url-base64>`
// JSON VMSpec directly from the kernel command line, avoiding a Virtio-FS
// `mp-spec` device and FUSE round-trips on fast sandbox/VM boots.
func decodeInlineVMSpec(b64 string, dst *VMSpec) error {
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// writeExecFrame coalesces the 5-byte frame header and payload into a single
// Write call so each frame travels in one AF_VSOCK packet instead of two.
func writeExecFrame(w io.Writer, typ byte, payload []byte) error {
	total := 5 + len(payload)
	if total <= 512 {
		var stack [512]byte
		stack[0] = typ
		binary.BigEndian.PutUint32(stack[1:5], uint32(len(payload)))
		copy(stack[5:], payload)
		_, err := w.Write(stack[:total])
		return err
	}
	if total <= 64*1024+5 {
		bp := execFrameWritePool.Get().(*[]byte)
		buf := (*bp)[:total]
		buf[0] = typ
		binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
		copy(buf[5:], payload)
		_, err := w.Write(buf)
		execFrameWritePool.Put(bp)
		return err
	}
	buf := make([]byte, total)
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

func readExecFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > maxExecFrameLen {
		return 0, nil, fmt.Errorf("exec frame too large: %d bytes", n)
	}
	if n == 0 {
		return hdr[0], nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

func decodeExecRequest(payload []byte) (ExecRequest, error) {
	var req ExecRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return req, err
	}
	return req, nil
}

func encodeExitPayload(code int32) [4]byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(code))
	return b
}

func decodeResizePayload(payload []byte) (cols, rows uint16, ok bool) {
	if len(payload) < 4 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(payload[0:2]), binary.BigEndian.Uint16(payload[2:4]), true
}

func decodeSignalPayload(payload []byte) (int, bool) {
	if len(payload) < 4 {
		return 0, false
	}
	return int(binary.BigEndian.Uint32(payload[0:4])), true
}

type passwdEntry struct {
	name string
	uid  uint32
	gid  uint32
	home string
}

func readPasswdFile(path string) []passwdEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []passwdEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 6 {
			continue
		}
		u, err1 := strconv.ParseUint(fields[2], 10, 32)
		g, err2 := strconv.ParseUint(fields[3], 10, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, passwdEntry{name: fields[0], uid: uint32(u), gid: uint32(g), home: fields[5]})
	}
	return out
}

type groupEntry struct {
	name    string
	gid     uint32
	members []string
}

func readGroupFile(path string) []groupEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []groupEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		g, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			continue
		}
		var members []string
		for _, m := range strings.Split(fields[3], ",") {
			if m = strings.TrimSpace(m); m != "" {
				members = append(members, m)
			}
		}
		out = append(out, groupEntry{name: fields[0], gid: uint32(g), members: members})
	}
	return out
}

// resolveExecUser resolves an OCI Config.User string (user, uid, user:group,
// uid:gid, user:gid, uid:group) against guest /etc/passwd and /etc/group.
// Named users or groups that cannot be resolved fail closed instead of
// silently escalating to UID 0 (root).
func resolveExecUser(spec string, fallbackUID, fallbackGID uint32, passwdPath, groupPath string) (uid, gid uint32, suppGroups []uint32, home string, err error) {
	spec = strings.TrimSpace(spec)
	passwd := readPasswdFile(passwdPath)
	groups := readGroupFile(groupPath)

	findByUID := func(target uint32) (passwdEntry, bool) {
		for _, e := range passwd {
			if e.uid == target {
				return e, true
			}
		}
		return passwdEntry{}, false
	}
	findByName := func(name string) (passwdEntry, bool) {
		for _, e := range passwd {
			if e.name == name {
				return e, true
			}
		}
		return passwdEntry{}, false
	}
	collectSupp := func(username string, primaryGID uint32) []uint32 {
		if username == "" {
			return nil
		}
		var out []uint32
		seen := map[uint32]bool{primaryGID: true}
		for _, g := range groups {
			if seen[g.gid] {
				continue
			}
			for _, m := range g.members {
				if m == username {
					out = append(out, g.gid)
					seen[g.gid] = true
					break
				}
			}
		}
		return out
	}

	if spec == "" {
		uid, gid = fallbackUID, fallbackGID
		if e, ok := findByUID(uid); ok {
			home = e.home
			if uid != 0 || gid != 0 {
				suppGroups = collectSupp(e.name, gid)
			}
		}
		return uid, gid, suppGroups, home, nil
	}

	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	userPart = strings.TrimSpace(userPart)
	groupPart = strings.TrimSpace(groupPart)
	if userPart == "" {
		return 0, 0, nil, "", fmt.Errorf("invalid user spec %q", spec)
	}

	var username string
	if parsedUID, perr := strconv.ParseUint(userPart, 10, 32); perr == nil {
		uid = uint32(parsedUID)
		if e, ok := findByUID(uid); ok {
			gid = e.gid
			home = e.home
			username = e.name
		} else if !hasGroup {
			gid = uid
		}
	} else {
		e, ok := findByName(userPart)
		if !ok {
			return 0, 0, nil, "", fmt.Errorf("unknown user %q in %s", userPart, passwdPath)
		}
		uid, gid, home, username = e.uid, e.gid, e.home, e.name
	}

	if hasGroup {
		if groupPart == "" {
			return 0, 0, nil, "", fmt.Errorf("invalid group in user spec %q", spec)
		}
		if parsedGID, gerr := strconv.ParseUint(groupPart, 10, 32); gerr == nil {
			gid = uint32(parsedGID)
		} else {
			found := false
			for _, g := range groups {
				if g.name == groupPart {
					gid = g.gid
					found = true
					break
				}
			}
			if !found {
				return 0, 0, nil, "", fmt.Errorf("unknown group %q in %s", groupPart, groupPath)
			}
		}
	} else if username != "" {
		suppGroups = collectSupp(username, gid)
	}

	return uid, gid, suppGroups, home, nil
}
