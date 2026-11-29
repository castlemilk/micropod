package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/url"
	"strconv"
	"time"
)

// What `docker logs` selects and adds, as dockerd does for a json-file log:
// tail=N (the last N lines, counted over both streams), since and until
// (inclusive, Unix seconds with an optional fraction), timestamps (each
// line starts with the time it was written, RFC 3339 with nine fraction
// digits, and a space) and details (a space before each line: this engine
// keeps no log attributes, as dockerd has none without --log-opt labels or
// env). The tail is taken first and then the times, as dockerd does, so
// --tail 5 --since T may print fewer than five lines. A line is what ends
// with a newline in one stream; the times are the engine's, to the
// millisecond (docker_log_times_linux.go).

// dockerRFC3339NanoFixed is time.RFC3339Nano with its fraction always nine
// digits, as dockerd prints a log line's time.
const dockerRFC3339NanoFixed = "2006-01-02T15:04:05.000000000Z07:00"

type dockerLogSelection struct {
	tail                int64 // -1: every line
	since, until        int64 // Unix nanoseconds
	hasSince, hasUntil  bool
	timestamps, details bool
}

// parseDockerLogSelection reads a logs request's selection. A tail that is
// not a number is every line, as dockerd takes it.
func parseDockerLogSelection(q url.Values) (dockerLogSelection, error) {
	sel := dockerLogSelection{tail: -1, timestamps: truth(q.Get("timestamps")), details: truth(q.Get("details"))}
	if n, err := strconv.ParseInt(q.Get("tail"), 10, 64); err == nil && n >= 0 {
		sel.tail = n
	}
	var err error
	if sel.since, sel.hasSince, err = parseDockerLogTime(q.Get("since")); err != nil {
		return sel, fail(400, "invalid since: "+q.Get("since")+": expected seconds since the epoch, as the Docker CLI sends")
	}
	if until := q.Get("until"); until != "0" {
		if sel.until, sel.hasUntil, err = parseDockerLogTime(until); err != nil {
			return sel, fail(400, "invalid until: "+until+": expected seconds since the epoch, as the Docker CLI sends")
		}
	}
	return sel, nil
}

// active reports whether the request needs more than the frames as stored.
func (sel dockerLogSelection) active() bool {
	return sel.tail >= 0 || sel.hasSince || sel.hasUntil || sel.timestamps || sel.details
}

// start is where the reply begins among the frames before end: a frame's
// offset and how many of its payload bytes to leave out.
func (sel dockerLogSelection) start(f io.ReaderAt, times *dockerLogTimes, end int64) (int64, int64, error) {
	frame, skip := int64(0), int64(0)
	switch {
	case sel.tail == 0:
		frame = end
	case sel.tail > 0:
		var err error
		if frame, skip, err = dockerLogTail(f, times, end, sel.tail); err != nil {
			return 0, 0, err
		}
	}
	if sel.hasSince {
		if at := times.search(sel.since, end); at > frame {
			frame, skip = at, 0
		}
	}
	return frame, skip, nil
}

// dockerLogTail finds the start of the n-th line from the end of the frames
// before end. It reads a window at the end of the log, from a frame the
// times name, and widens it until the window holds n lines or is the whole
// log. A window that starts inside the log cannot tell whether each stream's
// first byte in it begins a line, so those are not counted.
func dockerLogTail(f io.ReaderAt, times *dockerLogTimes, end, n int64) (int64, int64, error) {
	scanned := int64(-1)
	for window := int64(256 << 10); ; window *= 4 {
		from := int64(0)
		if end > window {
			from = times.frameBefore(end - window)
		}
		if from == scanned {
			continue // the times name no frame further back yet
		}
		scanned = from
		count, err := scanDockerLogLines(f, from, end, -1, nil)
		if err != nil {
			return 0, 0, err
		}
		if count < n {
			if from > 0 {
				continue
			}
			return 0, 0, nil
		}
		var frame, skip int64
		_, err = scanDockerLogLines(f, from, end, count-n, func(at, offset int64) { frame, skip = at, offset })
		return frame, skip, err
	}
}

// scanDockerLogLines counts the line starts it can be sure of in the frames
// of [from, end). With want >= 0 it calls found with the frame and payload
// offset of the line start that has want sure ones before it, and stops.
func scanDockerLogLines(f io.ReaderAt, from, end, want int64, found func(frame, offset int64)) (int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, end-from), 64<<10)
	var seen, newline [3]bool
	var count int64
	chunk := make([]byte, 32<<10)
	// A byte begins a line after a newline in its stream, or as its
	// stream's first byte when the scan starts at the log's start.
	hit := func(at, offset int64) bool {
		if count == want && found != nil {
			found(at, offset)
			return true
		}
		count++
		return false
	}
	for at := from; ; {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return count, nil
			}
			return count, err
		}
		stream := header[0]
		size := int64(binary.BigEndian.Uint32(header[4:]))
		for offset := int64(0); offset < size; {
			part := chunk[:min(int64(len(chunk)), size-offset)]
			if _, err := io.ReadFull(r, part); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return count, nil
				}
				return count, err
			}
			if stream == 1 || stream == 2 {
				begins := newline[stream]
				if !seen[stream] {
					begins = from == 0
				}
				if begins && hit(at, offset) {
					return count, nil
				}
				for i := 0; ; {
					j := bytes.IndexByte(part[i:], '\n')
					if j < 0 {
						break
					}
					i += j + 1
					if i < len(part) && hit(at, offset+int64(i)) {
						return count, nil
					}
				}
				seen[stream], newline[stream] = true, part[len(part)-1] == '\n'
			}
			offset += int64(len(part))
		}
		at += 8 + size
	}
}

// dockerLogCopier copies the frames a selection keeps, each line with its
// prefix. It keeps, for each stream, whether its next byte begins a line,
// across the calls one followed request makes.
type dockerLogCopier struct {
	sel   dockerLogSelection
	times *dockerLogTimes
	tty   bool
	// skip is how many payload bytes of the first frame to leave out (where
	// the tail begins); at is the offset of the next frame.
	skip, at int64
	midLine  [3]bool
	// done is set at the first frame past until: the reply ends there.
	done bool
	buf  []byte
	out  []byte
}

func newDockerLogCopier(sel dockerLogSelection, times *dockerLogTimes, tty bool, at, skip int64) *dockerLogCopier {
	times.seek(at)
	return &dockerLogCopier{sel: sel, times: times, tty: tty, at: at, skip: skip, buf: make([]byte, 32<<10)}
}

// copy writes what the selection keeps of the frames r holds, which start
// at l.at. It stops at the first frame past until.
func (l *dockerLogCopier) copy(r *bufio.Reader, w io.Writer, stdout, stderr bool) error {
	for !l.done {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		stream := header[0]
		size := int64(binary.BigEndian.Uint32(header[4:]))
		frame := l.at
		l.at += 8 + size
		ns := l.times.at(frame)
		if l.sel.hasUntil && ns > l.sel.until {
			l.done = true
			return nil
		}
		keep := (stream == 1 && stdout || stream == 2 && stderr) && !(l.sel.hasSince && ns < l.sel.since)
		skip := l.skip
		l.skip = 0
		var prefix []byte
		if l.sel.timestamps {
			prefix = append(time.Unix(0, ns).UTC().AppendFormat(nil, dockerRFC3339NanoFixed), ' ')
		}
		if l.sel.details {
			prefix = append(prefix, ' ')
		}
		for offset := int64(0); offset < size; {
			part := l.buf[:min(int64(len(l.buf)), size-offset)]
			if _, err := io.ReadFull(r, part); err != nil {
				return err
			}
			offset += int64(len(part))
			if skip > 0 {
				drop := min(skip, int64(len(part)))
				part, skip = part[drop:], skip-drop
				if len(part) == 0 {
					continue
				}
			}
			if stream != 1 && stream != 2 {
				continue
			}
			if !keep {
				l.midLine[stream] = part[len(part)-1] != '\n'
				continue
			}
			l.out = l.prefixed(l.out[:0], stream, prefix, part)
			if err := l.write(w, stream); err != nil {
				return err
			}
		}
	}
	return nil
}

// prefixed appends part to out with prefix before each line it begins.
func (l *dockerLogCopier) prefixed(out []byte, stream byte, prefix, part []byte) []byte {
	for len(part) > 0 {
		if !l.midLine[stream] {
			out = append(out, prefix...)
		}
		i := bytes.IndexByte(part, '\n')
		if i < 0 {
			l.midLine[stream] = true
			return append(out, part...)
		}
		out = append(out, part[:i+1]...)
		part = part[i+1:]
		l.midLine[stream] = false
	}
	return out
}

func (l *dockerLogCopier) write(w io.Writer, stream byte) error {
	if !l.tty {
		var header [8]byte
		header[0] = stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(l.out)))
		if n, err := w.Write(header[:]); err != nil {
			return err
		} else if n != len(header) {
			return io.ErrShortWrite
		}
	}
	n, err := w.Write(l.out)
	if err == nil && n != len(l.out) {
		err = io.ErrShortWrite
	}
	return err
}
