package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// logT0 is the fixtures' first frame time.
var logT0 = time.Date(2026, 11, 28, 16, 51, 48, 0, time.UTC)

type logFrame struct {
	stream string
	at     time.Duration // after logT0
	body   string
}

// writeLog writes frames through appendDockerOutput, at their times, into a
// log file in dir, and answers the container that holds it.
func writeLog(t *testing.T, dir string, frames []logFrame) *dockerContainer {
	t.Helper()
	path := filepath.Join(dir, dockerOutputName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var now time.Time
	old := dockerLogClock
	dockerLogClock = func() time.Time { return now }
	defer func() { dockerLogClock = old }()
	c := &dockerContainer{dockerRecord: dockerRecord{Created: logT0.Add(-time.Hour)}, changed: make(chan struct{})}
	write, seal := (&dockerEngine{}).appendDockerOutput(c, f, 0)
	for _, fr := range frames {
		now = logT0.Add(fr.at)
		if err := write(fr.stream, []byte(fr.body)); err != nil {
			t.Fatal(err)
		}
	}
	seal()
	return c
}

// readLog answers what a logs request with query sends for the log in dir,
// as the client reads it: stream id and text per frame ("1:a\n" ...).
func readLog(t *testing.T, dir string, c *dockerContainer, query string, tty bool) string {
	t.Helper()
	q, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	sel, err := parseDockerLogSelection(q)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, dockerOutputName))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	times, closeTimes := openDockerLogTimes(dir, c.Created)
	defer closeTimes()
	start, skip, err := sel.start(f, times, c.outputBytes)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	l := newDockerLogCopier(sel, times, tty, start, skip)
	if err := l.copy(bufio.NewReader(io.NewSectionReader(f, start, c.outputBytes-start)), &out, true, true); err != nil {
		t.Fatal(err)
	}
	if tty {
		return out.String()
	}
	return demux(t, out.Bytes())
}

func demux(t *testing.T, b []byte) string {
	t.Helper()
	var s strings.Builder
	for len(b) > 0 {
		if len(b) < 8 {
			t.Fatalf("torn frame header %q", b)
		}
		n := int(binary.BigEndian.Uint32(b[4:8]))
		fmt.Fprintf(&s, "%d:%s|", b[0], b[8:8+n])
		b = b[8+n:]
	}
	return s.String()
}

var composeLike = []logFrame{
	{"stdout", 0, "a1\na2\n"},
	{"stderr", time.Second, "e1\n"},
	{"stdout", 2 * time.Second, "a3\npartial"},
	// Within the millisecond of the frame before: it has no record of its own.
	{"stdout", 2*time.Second + 400*time.Microsecond, " end\n"},
	{"stderr", 3 * time.Second, "e2\ne3\n"},
}

func ts(d time.Duration) string { return logT0.Add(d).Format(dockerRFC3339NanoFixed) }

func unixAt(d time.Duration) string {
	at := logT0.Add(d)
	return strconv.FormatInt(at.Unix(), 10) + "." + fmt.Sprintf("%09d", at.Nanosecond())
}

func TestDockerLogsSelectAsDockerd(t *testing.T) {
	dir := t.TempDir()
	c := writeLog(t, dir, composeLike)
	for _, tc := range []struct{ name, query, want string }{
		{"all", "tail=all", "1:a1\na2\n|2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"tail counts both streams", "tail=3", "1:partial|1: end\n|2:e2\ne3\n|"},
		{"tail inside a frame", "tail=4", "1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"tail of more lines than there are", "tail=400", "1:a1\na2\n|2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"tail 0", "tail=0", ""},
		{"not a number is every line", "tail=x", "1:a1\na2\n|2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"since is inclusive", "since=" + unixAt(time.Second), "2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"since between frames", "since=" + unixAt(1500*time.Millisecond), "1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"since after the last", "since=" + unixAt(time.Hour), ""},
		{"until is inclusive", "until=" + unixAt(time.Second), "1:a1\na2\n|2:e1\n|"},
		{"until 0 is none", "until=0", "1:a1\na2\n|2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"tail then since", "tail=5&since=" + unixAt(2*time.Second), "1:a3\npartial|1: end\n|2:e2\ne3\n|"},
		{"since and until", "since=" + unixAt(time.Second) + "&until=" + unixAt(2*time.Second+time.Millisecond), "2:e1\n|1:a3\npartial|1: end\n|"},
		{"timestamps", "timestamps=1", "1:" + ts(0) + " a1\n" + ts(0) + " a2\n|2:" + ts(time.Second) + " e1\n|1:" + ts(2*time.Second) + " a3\n" + ts(2*time.Second) + " partial|1: end\n|2:" + ts(3*time.Second) + " e2\n" + ts(3*time.Second) + " e3\n|"},
		{"timestamps of a tail", "tail=1&timestamps=true", "2:" + ts(3*time.Second) + " e3\n|"},
		{"details", "details=1&tail=2", "2: e2\n e3\n|"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readLog(t, dir, c, tc.query, false); got != tc.want {
				t.Fatalf("%s\n got %q\nwant %q", tc.query, got, tc.want)
			}
		})
	}
	if got := readLog(t, dir, c, "tail=2&timestamps=1", true); got != ts(3*time.Second)+" e2\n"+ts(3*time.Second)+" e3\n" {
		t.Fatalf("a TTY container's tail: %q", got)
	}
}

func TestDockerLogSelectionParse(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  dockerLogSelection
	}{
		{"", dockerLogSelection{tail: -1}},
		{"tail=all&since=&until=", dockerLogSelection{tail: -1}},
		{"tail=-1", dockerLogSelection{tail: -1}},
		{"tail=12&timestamps=1&details=true", dockerLogSelection{tail: 12, timestamps: true, details: true}},
		{"since=1700000000", dockerLogSelection{tail: -1, since: 1700000000e9, hasSince: true}},
		{"since=1700000000.5&until=1700000001.000000001", dockerLogSelection{tail: -1, since: 1700000000e9 + 5e8, hasSince: true, until: 1700000001e9 + 1, hasUntil: true}},
	} {
		q, _ := url.ParseQuery(tc.query)
		got, err := parseDockerLogSelection(q)
		if err != nil || got != tc.want {
			t.Fatalf("%q: %+v %v, want %+v", tc.query, got, err, tc.want)
		}
	}
	if (dockerLogSelection{tail: -1}).active() {
		t.Fatal("a plain logs request reads times")
	}
	for _, bad := range []string{"since=10m", "since=2026-11-28T16:51:48Z", "until=1.x", "since=1.1234567891"} {
		q, _ := url.ParseQuery(bad)
		if _, err := parseDockerLogSelection(q); apiCode(err) != 400 {
			t.Fatalf("%q: %v, want a 400", bad, err)
		}
	}
}

// --tail on a long log reads a window at its end from a frame its times
// name, and finds the same lines as a scan of the whole log.
func TestDockerLogsTailOfALongLog(t *testing.T) {
	dir := t.TempDir()
	var frames []logFrame
	for i := 0; i < 40000; i++ {
		stream := "stdout"
		if i%7 == 0 {
			stream = "stderr"
		}
		// Lines cross frames: every third frame ends mid-line.
		body := fmt.Sprintf("line %05d of a long build log\n", i)
		if i%3 == 0 {
			body = fmt.Sprintf("line %05d begins", i)
		} else if i%3 == 1 {
			body = fmt.Sprintf(" and line %05d ends\n", i)
		}
		frames = append(frames, logFrame{stream, time.Duration(i) * time.Millisecond, body})
	}
	c := writeLog(t, dir, frames)
	if c.outputBytes < 1<<20 {
		t.Fatalf("the fixture is only %d bytes: it does not need a window", c.outputBytes)
	}
	f, _ := os.Open(filepath.Join(dir, dockerOutputName))
	defer f.Close()
	times, closeTimes := openDockerLogTimes(dir, c.Created)
	defer closeTimes()
	if times.count < 10000 {
		t.Fatalf("only %d time records for %d frames a millisecond apart", times.count, len(frames))
	}
	for _, n := range []int64{1, 2, 3, 50, 4000, 39999, 100000} {
		frame, skip, err := dockerLogTail(f, times, c.outputBytes, n)
		if err != nil {
			t.Fatal(err)
		}
		noTimes := &dockerLogTimes{}
		wholeFrame, wholeSkip, err := dockerLogTail(f, noTimes, c.outputBytes, n)
		if err != nil || frame != wholeFrame || skip != wholeSkip {
			t.Fatalf("tail %d: window found %d+%d, a whole scan %d+%d (%v)", n, frame, skip, wholeFrame, wholeSkip, err)
		}
	}
	// Frame 39998 is a whole stderr line, 39999 begins a stdout one.
	got := readLog(t, dir, c, "tail=2", false)
	if got != "2:line 39998 of a long build log\n|1:line 39999 begins|" {
		t.Fatalf("tail 2 of the long log: %q", got)
	}
}

// Wherever the log is cut its times are too: a recovery that trims a torn
// frame, and a generation that appends after a failed write's cut.
func TestDockerLogTimesFollowTheLogsCuts(t *testing.T) {
	dir := t.TempDir()
	c := writeLog(t, dir, composeLike)
	path := filepath.Join(dir, dockerOutputName)
	// A crash tore the last frame.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.Write(appendOutputFrame(nil, 1, []byte("torn"))[:10])
	f.Close()
	timesFile, _ := os.OpenFile(path+dockerLogTimesSuffix, os.O_WRONLY|os.O_APPEND, 0)
	var rec [16]byte
	binary.BigEndian.PutUint64(rec[:8], uint64(c.outputBytes))
	binary.BigEndian.PutUint64(rec[8:], uint64(logT0.Add(time.Hour).UnixNano()))
	timesFile.Write(rec[:])
	timesFile.Write(rec[:7]) // and a torn record
	timesFile.Close()
	end := c.outputBytes
	r := &dockerContainer{dockerRecord: dockerRecord{LogOffset: 0, Phase: "exited"}, changed: make(chan struct{})}
	if err := r.recoverDockerOutput(dir); err != nil {
		t.Fatal(err)
	}
	if r.outputBytes != end {
		t.Fatalf("recovered %d bytes, want %d", r.outputBytes, end)
	}
	times, closeTimes := openDockerLogTimes(dir, logT0)
	for i := int64(0); i < times.count; i++ {
		if rec, _ := times.record(i); rec.offset >= end {
			t.Fatalf("a time record past the recovered log: %+v", rec)
		}
	}
	closeTimes()
	info, _ := os.Stat(path + dockerLogTimesSuffix)
	if info.Size()%dockerLogTimeRecordSize != 0 {
		t.Fatalf("a torn time record was kept: %d bytes", info.Size())
	}

	// A new generation, appending from an earlier offset than the records
	// reach (prepareStart's cut after a failed write), drops those first.
	cut := int64(len(appendOutputFrame(nil, 1, []byte("a1\na2\n"))))
	if err := os.Truncate(path, cut); err != nil {
		t.Fatal(err)
	}
	f, _ = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	var now = logT0.Add(time.Minute)
	old := dockerLogClock
	dockerLogClock = func() time.Time { return now }
	defer func() { dockerLogClock = old }()
	g := &dockerContainer{dockerRecord: dockerRecord{Created: logT0}, changed: make(chan struct{})}
	write, seal := (&dockerEngine{}).appendDockerOutput(g, f, cut)
	write("stdout", []byte("after\n"))
	seal()
	f.Close()
	g.outputBytes = cut + int64(len(appendOutputFrame(nil, 1, []byte("after\n"))))
	if got := readLog(t, dir, g, "timestamps=1", false); got != "1:"+ts(0)+" a1\n"+ts(0)+" a2\n|1:"+ts(time.Minute)+" after\n|" {
		t.Fatalf("after a cut and a new generation: %q", got)
	}
}

// A log an older engine wrote has no times: every frame has the fallback
// time (the container's creation), and a tail scans the whole log.
func TestDockerLogsWithoutTimes(t *testing.T) {
	dir := t.TempDir()
	c := writeLog(t, dir, composeLike)
	if err := os.Remove(filepath.Join(dir, dockerLogTimesName)); err != nil {
		t.Fatal(err)
	}
	created := ts(-time.Hour)
	if got := readLog(t, dir, c, "tail=2&timestamps=1", false); got != "2:"+created+" e2\n"+created+" e3\n|" {
		t.Fatalf("tail of a log with no times: %q", got)
	}
	if got := readLog(t, dir, c, "since="+unixAt(time.Second), false); got != "" {
		t.Fatalf("since after the creation of a log with no times: %q", got)
	}
}

// Through the engine's logs route: what `docker compose logs --tail=400`
// and `docker logs -t --since` send, and a followed request with an until in
// the past ends after the lines up to it.
func TestDockerLogsRoute(t *testing.T) {
	s, c := startFixture(t, '8', "exited")
	c.Created = logT0.Add(-time.Hour)
	f, err := os.OpenFile(c.logPath(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	old := dockerLogClock
	dockerLogClock = func() time.Time { return now }
	t.Cleanup(func() { dockerLogClock = old })
	write, seal := s.appendDockerOutput(c, f, 0)
	for _, fr := range composeLike {
		now = logT0.Add(fr.at)
		write(fr.stream, []byte(fr.body))
	}
	seal()
	f.Close()
	get := func(query string) (int, string) {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", "/v1.47/containers/"+c.Name+"/logs?stdout=1&stderr=1&"+query, nil))
		if rec.Code != 200 {
			return rec.Code, rec.Body.String()
		}
		return rec.Code, demux(t, rec.Body.Bytes())
	}
	if code, got := get("tail=400"); code != 200 || got != "1:a1\na2\n|2:e1\n|1:a3\npartial|1: end\n|2:e2\ne3\n|" {
		t.Fatalf("compose logs --tail=400: %d %q", code, got)
	}
	if code, got := get("timestamps=1&since=" + unixAt(3*time.Second)); code != 200 || got != "2:"+ts(3*time.Second)+" e2\n"+ts(3*time.Second)+" e3\n|" {
		t.Fatalf("logs -t --since: %d %q", code, got)
	}
	if code, got := get("since=yesterday"); code != 400 || !strings.Contains(got, "invalid since") {
		t.Fatalf("an unreadable since: %d %q", code, got)
	}
	// Followed while it runs, with until in the past.
	s.mu.Lock()
	c.Phase = "running"
	s.mu.Unlock()
	done := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		rec := httptest.NewRecorder()
		_ = s.stream(rec, httptest.NewRequest("GET", "/containers/x/logs?follow=1&stdout=1&stderr=1&until="+unixAt(time.Second), nil).WithContext(ctx), c, false)
		done <- demux(t, rec.Body.Bytes())
	}()
	select {
	case got := <-done:
		if got != "1:a1\na2\n|2:e1\n|" {
			t.Fatalf("followed with until: %q", got)
		}
	case <-ctx.Done():
		t.Fatal("a followed request with until in the past did not end")
	}
	s.mu.Lock()
	c.Phase = "exited"
	s.mu.Unlock()
}
