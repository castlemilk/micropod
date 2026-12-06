package conformance

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// syncBuffer is a bytes.Buffer safe to read while a command writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Attached up, as docker compose's: a first Ctrl+C stops the project
// gracefully in the background; a second kills what is still stopping; a
// third leaves at once, without waiting for the stop.
func TestComposeUpSecondCtrlCKillsAndThirdLeaves(t *testing.T) {
	fake, err := fakeengine.StartWith(false)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	fake.StopDelay = 10 * time.Second
	home := t.TempDir()
	dir := filepath.Join(home, "sig")
	writeFile(t, filepath.Join(dir, "compose.yaml"), "services:\n  web:\n    image: busybox:1.36.1\n    command: [\"sleep\", \"3600\"]\n")
	env := map[string]string{"HOME": home, "DOCKER_CONFIG": filepath.Join(home, ".docker"), "DOCKER_HOST": fake.Host,
		"PATH": "/usr/bin:/bin"}
	cli.Environ = func() []string {
		var list []string
		for k, v := range env {
			list = append(list, k+"="+v)
		}
		return list
	}
	defer func() { cli.Environ = os.Environ }()
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Main(context.Background(), []string{"docker", "compose", "--project-directory", dir, "up"},
			cli.Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); {
			if time.Now().After(deadline) {
				t.Fatalf("no %s; stdout %q, stderr %q", what, out.String(), errOut.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	asked := func(method, suffix string) func() bool {
		return func() bool {
			for _, r := range fake.Requests() {
				if r.Method == method && strings.HasSuffix(r.Path, suffix) {
					return true
				}
			}
			return false
		}
	}
	// up listens for Ctrl+C once it has started the project.
	waitFor("the attach", func() bool { return strings.Contains(out.String(), "Attaching to") })
	waitFor("the start", asked("POST", "/start"))
	time.Sleep(200 * time.Millisecond)
	interrupt := func() {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
	}
	interrupt()
	waitFor("the graceful stop", func() bool {
		return strings.Contains(errOut.String(), "Gracefully Stopping... press Ctrl+C again to force")
	})
	waitFor("the stop request", asked("POST", "/stop"))
	interrupt()
	waitFor("the kill request", asked("POST", "/kill"))
	interrupt()
	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("exit %d, want 130; stderr %q", code, errOut.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("a third Ctrl+C did not leave (the stop takes %s); stderr %q", fake.StopDelay, errOut.String())
	}
}
