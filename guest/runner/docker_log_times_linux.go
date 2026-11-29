package main

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A container's log (output) holds Docker's own frames, with no time. Beside
// it, output.times holds when they were written, so that `docker logs` can
// select by time (--since, --until), print each line's time (-t) and find the
// last lines (--tail) without reading the whole log: a record is the offset
// of a frame in output and the time the engine wrote it, 16 bytes, written
// before the frame's offset is published, at most one a millisecond (a frame
// with no record of its own was written within the millisecond of the last
// record before it). Times never go backwards in the file, so it is ordered
// by both fields; every offset is a frame's start. The log stays what it was:
// a reader that needs no time copies its frames as before.
//
// The times are advisory. A record that cannot be written is left out (its
// frames take the time before), records past the log's end are dropped
// wherever the log is cut (the next generation's first write, recovery), and
// a log with no record (one an older engine wrote) has every frame at the
// fallback time a reader is given (the container's creation).

const (
	dockerLogTimesSuffix      = ".times"
	dockerLogTimesName        = dockerOutputName + dockerLogTimesSuffix
	dockerLogTimeRecordSize   = 16
	dockerLogTimeGranularity  = int64(time.Millisecond)
	dockerLogTimesReadRecords = 1024
)

// dockerLogTimesWriter is one generation's writer of output.times. Its owner
// (appendDockerOutput's write) serialises every call.
type dockerLogTimesWriter struct {
	path string
	// from is the offset the generation's first frame is written at: a record
	// at or past it describes bytes the log no longer has.
	from   int64
	file   *os.File
	size   int64
	last   int64
	failed bool
}

// note records that the frame at offset was written at now, unless the last
// record is less than a millisecond older. The first frame of a generation
// always gets one.
func (t *dockerLogTimesWriter) note(offset int64, now time.Time) {
	if t == nil || t.failed {
		return
	}
	ns := now.UnixNano()
	if t.file == nil {
		if err := t.open(); err != nil {
			t.failed = true
			log.Printf("container log times %s: %v", t.path, err)
			return
		}
	} else if ns-t.last < dockerLogTimeGranularity {
		return
	}
	ns = max(ns, t.last)
	var record [dockerLogTimeRecordSize]byte
	binary.BigEndian.PutUint64(record[:8], uint64(offset))
	binary.BigEndian.PutUint64(record[8:], uint64(ns))
	if n, err := t.file.WriteAt(record[:], t.size); err != nil || n != len(record) {
		// Leave no torn record behind; the frames take the time before.
		_ = t.file.Truncate(t.size)
		return
	}
	t.size += dockerLogTimeRecordSize
	t.last = ns
}

func (t *dockerLogTimesWriter) open() error {
	f, err := os.OpenFile(t.path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	size, last, err := trimDockerLogTimes(f, t.from)
	if err != nil {
		f.Close()
		return err
	}
	t.file, t.size, t.last = f, size, last
	return nil
}

// close ends the generation's writes. The records need no sync of their own:
// a crash that loses some leaves frames with the time before them.
func (t *dockerLogTimesWriter) close() {
	if t != nil && t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}
}

// trimDockerLogTimes cuts f after the last whole record whose frame starts
// before end, and answers the size kept and that record's time (0 for none).
func trimDockerLogTimes(f *os.File, end int64) (int64, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	whole := info.Size() / dockerLogTimeRecordSize
	var failure error
	kept := int64(sort.Search(int(whole), func(i int) bool {
		r, err := readDockerLogTime(f, int64(i))
		if err != nil {
			failure = err
			return true
		}
		return r.offset >= end
	}))
	if failure != nil {
		return 0, 0, failure
	}
	size := kept * dockerLogTimeRecordSize
	if size != info.Size() {
		if err := f.Truncate(size); err != nil {
			return 0, 0, err
		}
	}
	var last int64
	if kept > 0 {
		r, err := readDockerLogTime(f, kept-1)
		if err != nil {
			return 0, 0, err
		}
		last = r.ns
	}
	return size, last, nil
}

// trimDockerLogTimesIn is trimDockerLogTimes for a container's directory; a
// missing file is nothing to trim.
func trimDockerLogTimesIn(directory string, end int64) error {
	f, err := os.OpenFile(directory+"/"+dockerLogTimesName, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, err = trimDockerLogTimes(f, end)
	return err
}

type dockerLogTime struct{ offset, ns int64 }

func readDockerLogTime(f io.ReaderAt, i int64) (dockerLogTime, error) {
	var b [dockerLogTimeRecordSize]byte
	if _, err := f.ReadAt(b[:], i*dockerLogTimeRecordSize); err != nil {
		return dockerLogTime{}, err
	}
	return decodeDockerLogTime(b[:]), nil
}

func decodeDockerLogTime(b []byte) dockerLogTime {
	return dockerLogTime{int64(binary.BigEndian.Uint64(b[:8])), int64(binary.BigEndian.Uint64(b[8:16]))}
}

// dockerLogTimes reads output.times for one `docker logs` request. Frames
// are asked for in order (at); search and frameBefore may come first.
type dockerLogTimes struct {
	f        io.ReaderAt // nil: the log has no times
	fallback int64
	// count is how many whole records the file held when last looked at.
	count int64
	// The cursor: records [base, base+len(buf)) are in buf, next is the index
	// of the first one not yet passed, current the time of the last passed.
	buf     []dockerLogTime
	base    int64
	next    int64
	current int64
	scratch []byte
}

func openDockerLogTimes(directory string, fallback time.Time) (*dockerLogTimes, func()) {
	t := &dockerLogTimes{fallback: fallback.UnixNano(), current: fallback.UnixNano()}
	f, err := os.Open(directory + "/" + dockerLogTimesName)
	if err != nil {
		return t, func() {}
	}
	t.f = f
	t.refresh()
	return t, func() { f.Close() }
}

func (t *dockerLogTimes) refresh() {
	if t.f == nil {
		return
	}
	if st, ok := t.f.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := st.Stat(); err == nil {
			t.count = info.Size() / dockerLogTimeRecordSize
		}
	}
}

func (t *dockerLogTimes) record(i int64) (dockerLogTime, bool) {
	if t.f == nil || i < 0 || i >= t.count {
		return dockerLogTime{}, false
	}
	r, err := readDockerLogTime(t.f, i)
	return r, err == nil
}

// search is the offset of the first frame written at or after ns among the
// frames before end: end when there is none.
func (t *dockerLogTimes) search(ns, end int64) int64 {
	if t.fallback >= ns {
		return 0
	}
	i := int64(sort.Search(int(t.count), func(i int) bool {
		r, ok := t.record(int64(i))
		return !ok || r.ns >= ns
	}))
	if r, ok := t.record(i); ok && r.offset < end {
		return r.offset
	}
	return end
}

// frameBefore is the start of a frame at or before offset: a record's
// offset, or 0.
func (t *dockerLogTimes) frameBefore(offset int64) int64 {
	i := int64(sort.Search(int(t.count), func(i int) bool {
		r, ok := t.record(int64(i))
		return !ok || r.offset > offset
	}))
	if r, ok := t.record(i - 1); ok {
		return r.offset
	}
	return 0
}

// seek puts the cursor at the last record at or before offset, so that at
// need not read the records before it.
func (t *dockerLogTimes) seek(offset int64) {
	i := int64(sort.Search(int(t.count), func(i int) bool {
		r, ok := t.record(int64(i))
		return !ok || r.offset > offset
	}))
	t.buf, t.base, t.next = t.buf[:0], 0, max(i-1, 0)
	t.current = t.fallback
}

// at is the time of the frame that starts at offset. Offsets must not
// decrease between calls.
func (t *dockerLogTimes) at(offset int64) int64 {
	for {
		for t.next-t.base < int64(len(t.buf)) {
			r := t.buf[t.next-t.base]
			if r.offset > offset {
				return t.current
			}
			t.current = r.ns
			t.next++
		}
		if !t.fill() {
			return t.current
		}
	}
}

// fill reads the records from next on, including ones written since the
// last look (a followed log). It reports whether it read any.
func (t *dockerLogTimes) fill() bool {
	if t.f == nil {
		return false
	}
	if cap(t.scratch) == 0 {
		t.scratch = make([]byte, dockerLogTimesReadRecords*dockerLogTimeRecordSize)
	}
	n, err := t.f.ReadAt(t.scratch, t.next*dockerLogTimeRecordSize)
	whole := n / dockerLogTimeRecordSize
	if whole == 0 {
		if err != nil && !errors.Is(err, io.EOF) {
			t.f = nil // unreadable: the frames keep the last time
		}
		return false
	}
	t.buf, t.base = t.buf[:0], t.next
	for i := 0; i < whole; i++ {
		t.buf = append(t.buf, decodeDockerLogTime(t.scratch[i*dockerLogTimeRecordSize:]))
	}
	t.count = max(t.count, t.next+int64(whole))
	return true
}

// parseDockerLogTime reads a time as Docker's since and until parameters
// carry it (the CLI converts --since 10m or an RFC 3339 time to this):
// seconds since the epoch, a fraction of up to nine digits optional. It
// reports false for "".
func parseDockerLogTime(value string) (int64, bool, error) {
	if value == "" {
		return 0, false, nil
	}
	sec, frac, hasFrac := strings.Cut(value, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return 0, false, err
	}
	var n int64
	if hasFrac {
		if len(frac) == 0 || len(frac) > 9 || strings.Trim(frac, "0123456789") != "" {
			return 0, false, errors.New("invalid fraction of a second")
		}
		n, _ = strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64)
	}
	if s >= math.MaxInt64/int64(time.Second) || s <= math.MinInt64/int64(time.Second) {
		return 0, false, errors.New("time out of range")
	}
	return s*int64(time.Second) + n, true, nil
}
