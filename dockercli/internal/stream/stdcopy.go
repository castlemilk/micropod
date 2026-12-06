// Package stream handles what flows between the docker command and the
// engine besides JSON: the multiplexed stdout/stderr stream of a container
// without a TTY, the JSON progress messages of a pull, and the terminal.
package stream

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Stream identifiers in the multiplexed format's 8-byte frame header.
const (
	Stdin  = 0
	Stdout = 1
	Stderr = 2
	// Systemerr carries an error the engine reports in the stream.
	Systemerr = 3
)

// Demux copies a multiplexed stream to stdout and stderr: each frame is an
// 8-byte header (the stream in byte 0, the length big-endian in bytes 4 to
// 7) and that many bytes. It returns at the end of src.
func Demux(stdout, stderr io.Writer, src io.Reader) error {
	var header [8]byte
	buf := make([]byte, 32*1024)
	for {
		if _, err := io.ReadFull(src, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		size := int(binary.BigEndian.Uint32(header[4:]))
		var out io.Writer
		switch header[0] {
		case Stdin, Stdout:
			out = stdout
		case Stderr:
			out = stderr
		case Systemerr:
			msg := make([]byte, size)
			if _, err := io.ReadFull(src, msg); err != nil {
				return err
			}
			return fmt.Errorf("error from daemon in stream: %s", msg)
		default:
			return fmt.Errorf("unrecognized input header: %d", header[0])
		}
		for size > 0 {
			n := size
			if n > len(buf) {
				n = len(buf)
			}
			read, err := io.ReadFull(src, buf[:n])
			if read > 0 {
				if _, werr := out.Write(buf[:read]); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil
			}
			size -= read
		}
	}
}

// Frame writes one multiplexed frame (for tests and recordings).
func Frame(stream byte, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	out[0] = stream
	binary.BigEndian.PutUint32(out[4:], uint32(len(payload)))
	copy(out[8:], payload)
	return out
}
