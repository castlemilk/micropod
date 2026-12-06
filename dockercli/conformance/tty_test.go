//go:build darwin

package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// The terminal suite: the same commands on a pseudo-terminal (24×100)
// for both clients, compared on the final screen (what a person sees,
// colours left out), the exit code and the requests; and, where the bytes
// are deterministic, on the bytes themselves. Input that needs the
// terminal in raw mode (detach keys) is typed only once the client has
// put it there.

// ttyStep is one command on a terminal.
type ttyStep struct {
	Args []string `json:"args"`
	// Input is typed once the terminal is raw (a client attached).
	Input string `json:"input,omitempty"`
	// Bytes compares the raw output too (colours included).
	Bytes    bool       `json:"bytes,omitempty"`
	Micropod *ttyOutput `json:"micropod,omitempty"`
	Oracle   *ttyOutput `json:"oracle,omitempty"`
}

type ttyOutput struct {
	Screen   string   `json:"screen"`
	Raw      string   `json:"raw,omitempty"`
	Code     int      `json:"code"`
	Requests []string `json:"requests,omitempty"`
}

const ttyRows, ttyCols = 24, 100

var ttySteps = []ttyStep{
	{Args: []string{"pull", "alpine"}},
	{Args: []string{"pull", "busybox:1.36.1"}},
	{Args: []string{"images"}, Bytes: true},
	{Args: []string{"images", "--tree"}, Bytes: true},
	{Args: []string{"images", "-a"}, Bytes: true},
	{Args: []string{"ps", "-a"}, Bytes: true},
	{Args: []string{"run", "--rm", "-t", "busybox:1.36.1", "echo", "on a terminal"}},
	{Args: []string{"run", "-it", "--rm", "busybox:1.36.1", "cat"}, Input: "\x10\x11"},
	{Args: []string{"run", "-it", "--rm", "--detach-keys", "ctrl-x,x", "busybox:1.36.1", "cat"}, Input: "\x18x"},
	{Args: []string{"exec", "-it", "web", "cat"}, Input: "\x10\x11"},
	{Args: []string{"cp", "web:/etc/motd", "{HOME}/motd-tty"}},
	{Args: []string{"cp", "{HOME}/motd", "web:/tmp/"}},
	{Args: []string{"stats", "--no-stream", "web"}, Bytes: true},
}

// screen replays a terminal's output: the cursor movements, erasures and
// line feeds docker's and Micropod's progress displays use, styles
// dropped. The result is the visible lines, trailing spaces trimmed.
func screen(raw string, cols int) string {
	var lines [][]rune
	row, col := 0, 0
	savedRow, savedCol := 0, 0
	line := func(r int) []rune {
		for len(lines) <= r {
			lines = append(lines, nil)
		}
		return lines[r]
	}
	put := func(ch rune) {
		if col >= cols {
			row, col = row+1, 0
		}
		l := line(row)
		for len(l) <= col {
			l = append(l, ' ')
		}
		l[col] = ch
		lines[row] = l
		col++
	}
	csi := regexp.MustCompile(`^\x1b\[([?0-9;]*)([A-Za-z])`)
	for i := 0; i < len(raw); {
		switch c := raw[i]; {
		case c == '\x1b':
			if m := csi.FindStringSubmatch(raw[i:]); m != nil {
				n := 1
				if v, err := strconv.Atoi(strings.Split(strings.TrimPrefix(m[1], "?"), ";")[0]); err == nil && v > 0 {
					n = v
				}
				switch m[2] {
				case "A":
					row = max(row-n, 0)
				case "B":
					row += n
				case "C":
					col += n
				case "D":
					col = max(col-n, 0)
				case "G":
					col = n - 1
				case "H", "f":
					parts := strings.Split(m[1], ";")
					r, c := 1, 1
					if len(parts) > 0 && parts[0] != "" {
						r, _ = strconv.Atoi(parts[0])
					}
					if len(parts) > 1 {
						c, _ = strconv.Atoi(parts[1])
					}
					row, col = r-1, c-1
				case "K":
					l := line(row)
					switch m[1] {
					case "1":
						for j := 0; j < col && j < len(l); j++ {
							l[j] = ' '
						}
					case "2":
						l = nil
					default:
						if col < len(l) {
							l = l[:col]
						}
					}
					lines[row] = l
				case "J":
					if m[1] == "" || m[1] == "0" {
						l := line(row)
						if col < len(l) {
							lines[row] = l[:col]
						}
						lines = lines[:row+1]
					}
				case "s":
					savedRow, savedCol = row, col
				case "u":
					row, col = savedRow, savedCol
				}
				i += len(m[0])
				continue
			}
			if i+1 < len(raw) && (raw[i+1] == '7' || raw[i+1] == '8') {
				if raw[i+1] == '7' {
					savedRow, savedCol = row, col
				} else {
					row, col = savedRow, savedCol
				}
				i += 2
				continue
			}
			i++
		case c == '\r':
			col = 0
			i++
		case c == '\n':
			row++
			line(row)
			i++
		case c == '\b':
			col = max(col-1, 0)
			i++
		case c < 0x20:
			i++
		default:
			r, size := []rune(raw[i:])[0], 0
			size = len(string(r))
			put(r)
			i += size
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.TrimRight(string(l), " ")
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// waitRaw types input once the terminal is in raw mode (no echo) and the
// engine has been asked to attach or start an exec.
func waitRaw(ptmx *os.File, e runEnv, input string) {
	if input == "" {
		return
	}
	go func() {
		deadline := time.Now().Add(stepTimeout)
		for time.Now().Before(deadline) {
			attached := false
			for _, r := range e.fake.Requests() {
				attached = attached || strings.HasSuffix(r.Path, "/attach") || strings.HasPrefix(r.Path, "/exec/")
			}
			t, err := unix.IoctlGetTermios(int(ptmx.Fd()), unix.TIOCGETA)
			if err == nil && attached && t.Lflag&unix.ECHO == 0 {
				_, _ = io.WriteString(ptmx, input)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
}

func readAllPty(ptmx *os.File) <-chan []byte {
	done := make(chan []byte, 1)
	go func() {
		var b bytes.Buffer
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				done <- b.Bytes()
				return
			}
		}
	}()
	return done
}

func ttyMicropod(t *testing.T, e runEnv, st ttyStep) ttyOutput {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: ttyRows, Cols: ttyCols}); err != nil {
		t.Fatal(err)
	}
	e.resetRequests()
	out := readAllPty(ptmx)
	waitRaw(ptmx, e, st.Input)
	env := e.environ(Step{Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}})
	args := make([]string, len(st.Args))
	for i, a := range st.Args {
		args[i] = e.expand(a)
	}
	done := make(chan int, 1)
	go func() {
		done <- cli.Main(context.Background(), append([]string{"docker"}, args...),
			cli.Streams{In: tty, Out: tty, Err: tty}, func(k string) string { return env[k] })
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(stepTimeout):
		t.Fatalf("micropod %v did not finish in %s", st.Args, stepTimeout)
	}
	// Wait until the reader has taken everything written, then close:
	// closing the last slave descriptor first can drop unread output.
	_, _, _ = unix.Syscall(unix.SYS_IOCTL, tty.Fd(), uintptr(unix.TIOCDRAIN), 0)
	_ = tty.Close()
	raw := string(<-out)
	raw = e.normalize(raw, false)
	return ttyOutput{Screen: screen(raw, ttyCols), Raw: raw, Code: code, Requests: e.requests()}
}

func ttyOracle(t *testing.T, oracle string, e runEnv, st ttyStep) ttyOutput {
	args := make([]string, len(st.Args))
	for i, a := range st.Args {
		args[i] = e.expand(a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, oracle, args...)
	env := e.environ(Step{Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}})
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	e.resetRequests()
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: ttyRows, Cols: ttyCols})
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	out := readAllPty(ptmx)
	waitRaw(ptmx, e, st.Input)
	code := 0
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ctx.Err() != nil {
			t.Fatalf("oracle %v: %v", st.Args, err)
		}
		code = ee.ExitCode()
	}
	raw := e.normalize(string(<-out), false)
	return ttyOutput{Screen: screen(raw, ttyCols), Raw: raw, Code: code, Requests: e.requests()}
}

func sameTTY(a, b ttyOutput, bytes bool) bool {
	return a.Screen == b.Screen && a.Code == b.Code && strings.Join(a.Requests, "\n") == strings.Join(b.Requests, "\n") &&
		(!bytes || a.Raw == b.Raw)
}

func TestTerminal(t *testing.T) {
	oracle := os.Getenv("MICROPOD_DOCKER_ORACLE")
	path := filepath.Join("testdata", "tty.json")
	var recorded []ttyStep
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &recorded); err != nil {
			t.Fatal(err)
		}
	} else if !*update {
		t.Fatalf("%v (run with -update)", err)
	}
	if !*update && len(recorded) != len(ttySteps) {
		t.Fatalf("%d recorded steps for %d (run with -update)", len(recorded), len(ttySteps))
	}
	c := Case{Name: "tty", Fake: true, Files: map[string]string{"motd": "local motd\n"}}
	ours := newEnv(t, c)
	var theirs runEnv
	if oracle != "" {
		theirs = newEnv(t, c)
	}
	steps := append([]ttyStep(nil), ttySteps...)
	for i, st := range steps {
		got := ttyMicropod(t, ours, st)
		if *update {
			st.Micropod = &got
			if oracle != "" {
				o := ttyOracle(t, oracle, theirs, st)
				st.Oracle = &o
			} else if i < len(recorded) {
				st.Oracle = recorded[i].Oracle
			}
			if !st.Bytes {
				st.Micropod.Raw, st.Oracle.Raw = "", ""
			}
			steps[i] = st
			if st.Oracle == nil || !sameTTY(*st.Micropod, *st.Oracle, st.Bytes) {
				t.Errorf("%v: differs from docker on a terminal\nmicropod: %+v\noracle:   %+v", st.Args, st.Micropod, st.Oracle)
			}
			continue
		}
		want := recorded[i]
		if strings.Join(want.Args, "\x00") != strings.Join(st.Args, "\x00") {
			t.Fatalf("step %d: recorded %v, case has %v (run with -update)", i, want.Args, st.Args)
		}
		if !st.Bytes {
			got.Raw = ""
		}
		if want.Micropod == nil || !sameTTY(got, *want.Micropod, st.Bytes) {
			t.Errorf("%v:\ngot:  %+v\nwant: %+v", st.Args, got, want.Micropod)
		}
		if want.Oracle == nil || !sameTTY(*want.Micropod, *want.Oracle, st.Bytes) {
			t.Errorf("%v: recorded outputs differ from docker's", st.Args)
		}
	}
	if *update {
		data, err := json.MarshalIndent(steps, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// On a pipe nothing prints a terminal escape (docker's streaming stats
// aside, which redraws whatever its output is), unless docker prints the
// same one there: docker compose's attached up clears the line before a
// container's exit ("\r\x1b[K"), on a pipe too.
func TestNoEscapesOnAPipe(t *testing.T) {
	for _, c := range cases {
		data, err := os.ReadFile(casePath(c.Name))
		if err != nil {
			continue
		}
		var recorded Case
		if err := json.Unmarshal(data, &recorded); err != nil {
			t.Fatal(err)
		}
		for _, st := range recorded.Steps {
			if st.Micropod == nil {
				continue
			}
			escapes := func(o *Output) int {
				if o == nil {
					return 0
				}
				return strings.Count(o.Stdout+o.Stderr, "\x1b")
			}
			if n := escapes(st.Micropod); n > 0 && n != escapes(st.Oracle) {
				t.Errorf("%s %v: a terminal escape on a pipe: %q", c.Name, st.Args, st.Micropod.Stdout+st.Micropod.Stderr)
			}
		}
	}
	_ = fmt.Sprint()
}
