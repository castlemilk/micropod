package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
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

	frameExecAck byte = 0x10 // Guest -> Client: EXEC_REQ accepted, starting process
	frameStdout  byte = 0x11 // Guest -> Client: stdout (or PTY output)
	frameStderr  byte = 0x12 // Guest -> Client: stderr (non-TTY mode)
	frameExit    byte = 0x13 // Guest -> Client: [exitCode:i32 BE]
	frameError   byte = 0x14 // Guest -> Client: UTF-8 error text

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

func writeExecFrame(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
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
