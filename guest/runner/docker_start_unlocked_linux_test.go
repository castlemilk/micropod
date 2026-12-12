package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A start opens its cache mounts (overlay mounts and mkdirs of reader views,
// a writer's dirty-mark fsync, up to sharedPinWait per busy unit lock) with
// s.mu free; everything before and after them stays under it.

// startFixture is an engine with one stopped container c in phase: its record
// directory under engineRoot, an empty log and a saved record, and the fakes
// a create of another container needs.
func startFixture(t *testing.T, id byte, phase string) (*dockerEngine, *dockerContainer) {
	t.Helper()
	needRoot(t)
	for _, d := range []string{"containers", "retired"} {
		if err := os.MkdirAll(filepath.Join(engineRoot, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	oldEnv := dockerEnvPath
	dockerEnvPath, dockerEnvOnce = filepath.Join(t.TempDir(), "dockerenv"), sync.Once{}
	t.Cleanup(func() { dockerEnvPath, dockerEnvOnce = oldEnv, sync.Once{} })
	imageID := healthConfigDigest([]byte("{}"))
	s := engineForPolicy(t, "")
	s.node = node{images: dockerHealthTestImages{id: imageID}, imageStore: dockerHealthTestImageStore{}}
	s.healthImages = dockerImageHealthCache{byID: map[string]dockerImageHealth{imageID: {}}}
	s.namedNetworks = map[string]*workerNetwork{}
	s.execPipeDir = t.TempDir()
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat(string(id), 64), Name: "start-" + string(id), ImageID: imageID,
		Phase: phase, Created: time.Now().UTC(), Config: dockerConfig{Image: "alpine:3.23", HostConfig: dockerHost{NetworkMode: "bridge"}}},
		changed: make(chan struct{})}
	if err := os.Mkdir(c.dir(), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.RemoveAll(c.dir())
		os.RemoveAll(filepath.Join(engineRoot, "retired", c.ID))
	})
	if err := os.WriteFile(c.logPath(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	s.containers[c.ID] = c
	return s, c
}

// heldCacheMounts holds every start where it opens its cache mounts until
// release; entered receives once for each start that got there.
type heldCacheMounts struct {
	entered chan struct{}
	release func()
	calls   atomic.Int32
}

func holdStartCacheMounts(t *testing.T) *heldCacheMounts {
	t.Helper()
	h := &heldCacheMounts{entered: make(chan struct{}, 16)}
	gate := make(chan struct{})
	var once sync.Once
	h.release = func() { once.Do(func() { close(gate) }) }
	old := startCacheMounts
	startCacheMounts = func(plan *cachePlan, shimRoot string) cacheAttachment {
		h.calls.Add(1)
		h.entered <- struct{}{}
		<-gate
		return old(plan, shimRoot)
	}
	t.Cleanup(func() { h.release(); startCacheMounts = old })
	return h
}

// countStartCacheMounts counts the starts that open their cache mounts.
func countStartCacheMounts(t *testing.T, wait time.Duration) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	old := startCacheMounts
	startCacheMounts = func(plan *cachePlan, shimRoot string) cacheAttachment {
		calls.Add(1)
		time.Sleep(wait)
		return old(plan, shimRoot)
	}
	t.Cleanup(func() { startCacheMounts = old })
	return &calls
}

func (h *heldCacheMounts) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the start never reached its cache mounts")
	}
}

// within fails the test when fn has not returned after 5 s.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return in 5 s", what)
	}
}

// closePrepared closes what a successful prepareStart opened, as the run's
// goroutine would after an exit.
func closePrepared(p *preparedStart) {
	p.cancel()
	p.closeSocket()
	p.log.Close()
	p.caches.release()
	closeMounts(p.files)
	if p.console != nil {
		_ = p.console.finish(context.Background())
	}
}

func apiCode(err error) int {
	var api apiError
	if errors.As(err, &api) {
		return api.code
	}
	return 0
}

type preparedResult struct {
	p   *preparedStart
	err error
}

// goPrepare runs prepareStart in a goroutine. The test's cleanup releases a
// held start and waits for it, so a failed test leaves no start running
// into the next test's fixture.
func goPrepare(t *testing.T, s *dockerEngine, c *dockerContainer, viewer string, held *heldCacheMounts) <-chan preparedResult {
	t.Helper()
	out := make(chan preparedResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p, err := s.prepareStart(c, viewer)
		out <- preparedResult{p, err}
	}()
	t.Cleanup(func() { held.release(); <-done })
	return out
}

// While a start opens its cache mounts the engine answers other requests,
// and the container is fenced as starting: no second start, no remove, no
// network change.
func TestAStartOpensItsCacheMountsWithoutTheEngineLock(t *testing.T) {
	s, c := startFixture(t, 'e', "exited")
	held := holdStartCacheMounts(t)
	prepared := goPrepare(t, s, c, "", held)
	held.wait(t)

	var phase string
	within(t, "s.mu.Lock while a start opens its cache mounts", func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		phase = c.Phase
	})
	if phase != "starting" {
		t.Fatalf("phase %q while the start opens its cache mounts, want starting", phase)
	}
	var other *dockerContainer
	var err error
	within(t, "a create of another container", func() {
		other, err = s.create(context.Background(), dockerConfig{Image: "alpine:3.23", Labels: map[string]string{"io.micropod.cache": "off"},
			HostConfig: dockerHost{NetworkMode: "bridge"}}, "")
	})
	if err != nil {
		t.Fatalf("create while a start opens its cache mounts: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(other.dir()) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	within(t, "a remove without force", func() { err = s.remove(ctx, c, false) })
	if apiCode(err) != http.StatusConflict {
		t.Fatalf("remove of a starting container: %v, want 409", err)
	}
	forced := make(chan error, 1)
	go func() { forced <- s.remove(ctx, c, true) }()
	parked(t, "select", "(*dockerEngine).stop")
	within(t, "a second start", func() { _, err = s.prepareStart(c, "") })
	if apiCode(err) != http.StatusNotModified {
		t.Fatalf("second start of a starting container: %v, want 304", err)
	}
	within(t, "a network change", func() {
		err = s.changeDockerNetwork(ctx, c, c.dir(), "elsewhere", dockerEndpointOptions{}, true)
	})
	if apiCode(err) != http.StatusConflict {
		t.Fatalf("network change of a starting container: %v, want 409", err)
	}
	select {
	case err := <-forced:
		t.Fatalf("a forced remove of a starting container returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	held.release()
	var r preparedResult
	select {
	case r = <-prepared:
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not finish once its cache mounts were open")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer closePrepared(r.p)
	s.mu.Lock()
	phase, binds := c.Phase, c.binds
	s.mu.Unlock()
	if phase != "starting" || binds != r.p.held {
		t.Fatalf("after the start: phase %q, binds %p (want starting, %p)", phase, binds, r.p.held)
	}
	if rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID); err != nil || rec.Phase != "starting" {
		t.Fatalf("start intent on disk: %+v %v", rec, err)
	}
	select {
	case err := <-forced:
		t.Fatalf("a forced remove of a started container returned before its exit: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if err := <-forced; !errors.Is(err, context.Canceled) {
		t.Fatalf("forced remove after its context ended: %v", err)
	}
	if n := held.calls.Load(); n != 1 {
		t.Fatalf("the start opened its cache mounts %d times, want 1", n)
	}
}

// A start that fails after its cache mounts (the log, the console or the
// start intent) gives c back its phase and keeps what another path saved
// while s.mu was free: here docker cp's rootfs record, which that save also
// put on the disk with Phase starting. The disk then says what memory says,
// a stop that saw c busy returns, and the next start succeeds.
func TestAStartThatFailsAfterItsCacheMountsKeepsWhatWasSavedMeanwhile(t *testing.T) {
	errIntent := errors.New("start intent not written")
	for _, tc := range []struct {
		name  string
		fail  func(t *testing.T, c *dockerContainer) (ran func() bool, undo func())
		isErr func(error) bool
	}{
		{"the start intent's save fails", func(t *testing.T, c *dockerContainer) (func() bool, func()) {
			old := writeRecord
			var failed atomic.Bool
			writeRecord = func(r dockerRecord, dir string, durable bool) (bool, error) {
				if r.ID == c.ID && r.Phase == "starting" && failed.CompareAndSwap(false, true) {
					return false, errIntent
				}
				return old(r, dir, durable)
			}
			t.Cleanup(func() { writeRecord = old })
			return failed.Load, func() { writeRecord = old }
		}, func(err error) bool { return errors.Is(err, errIntent) }},
		{"the log is gone", func(t *testing.T, c *dockerContainer) (func() bool, func()) {
			if err := os.Remove(c.logPath()); err != nil {
				t.Fatal(err)
			}
			return func() bool { return true }, func() {
				if err := os.WriteFile(c.logPath(), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}, func(err error) bool { return errors.Is(err, os.ErrNotExist) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startFixture(t, 'f', "exited")
			held := holdStartCacheMounts(t)
			prepared := goPrepare(t, s, c, "", held)
			held.wait(t)
			root := dockerRootFS{Parent: "sha256:" + strings.Repeat("9", 64), Ready: true}
			var err error
			within(t, "docker cp's rootfs save while a start opens its cache mounts", func() { err = s.saveArchiveRootFS(c, root) })
			if err != nil {
				t.Fatal(err)
			}
			if rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID); err != nil || rec.Phase != "starting" {
				t.Fatalf("the save meanwhile wrote %+v %v, want Phase starting", rec, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- s.stop(ctx, c, 0, "") }()
			parked(t, "select", "(*dockerEngine).stop")
			ran, undo := tc.fail(t, c)

			held.release()
			select {
			case r := <-prepared:
				err = r.err
			case <-time.After(10 * time.Second):
				t.Fatal("the start did not finish once its cache mounts were open")
			}
			if !tc.isErr(err) || !ran() {
				t.Fatalf("start: %v (the failure ran: %v)", err, ran())
			}
			s.mu.Lock()
			memRoot, phase, binds, console := c.RootFS, c.Phase, c.binds, c.console
			s.mu.Unlock()
			if memRoot == nil || *memRoot != root || phase != "exited" || binds != nil || console != nil {
				t.Fatalf("after the failed start: rootfs %+v, phase %q, binds %v, console %v; want %+v and exited", memRoot, phase, binds, console, root)
			}
			rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID)
			if err != nil || rec.Phase != "exited" || rec.RootFS == nil || *rec.RootFS != root {
				t.Fatalf("on disk after the failed start: %+v %v; want phase exited with rootfs %+v", rec, err, root)
			}
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatalf("stop: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a stop that saw the start was not woken by its failure")
			}

			undo()
			p, err := s.prepareStart(c, "")
			if err != nil {
				t.Fatalf("the next start: %v", err)
			}
			closePrepared(p)
			if n := held.calls.Load(); n != 2 {
				t.Fatalf("cache mounts opened %d times, want once per start", n)
			}
		})
	}
}

// waitOn runs a wait for condition on c as its HTTP handler does; the
// channel gets the body it answered. The test's end cancels it.
func waitOn(t *testing.T, s *dockerEngine, c *dockerContainer, condition string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/containers/"+c.ID+"/wait?condition="+condition, nil).WithContext(ctx)
	out := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.wait(rec, req, c)
		out <- rec.Body.String()
	}()
	t.Cleanup(func() { cancel(); <-done })
	return out
}

// A wait and a `docker logs -f` that see c starting while its start opens
// its cache mounts take an exit receipt. When the start then fails, no exit
// is coming: they answer with the exit c had before (the failure keeps one
// that is not 0), as they would have had they come after the failure.
func TestAWaitThatSawAStartFailAfterItsCacheMountsGetsThePreviousExit(t *testing.T) {
	errIntent := errors.New("start intent not written")
	for _, tc := range []struct {
		name string
		fail func(t *testing.T, c *dockerContainer)
	}{
		{"the start intent's save fails", func(t *testing.T, c *dockerContainer) {
			old := writeRecord
			var failed atomic.Bool
			writeRecord = func(r dockerRecord, dir string, durable bool) (bool, error) {
				if r.ID == c.ID && r.Phase == "starting" && failed.CompareAndSwap(false, true) {
					return false, errIntent
				}
				return old(r, dir, durable)
			}
			t.Cleanup(func() { writeRecord = old })
		}},
		{"the log is gone", func(t *testing.T, c *dockerContainer) {
			if err := os.Remove(c.logPath()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startFixture(t, '4', "exited")
			c.Exits, c.Exit = 1, 3
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			held := holdStartCacheMounts(t)
			prepared := goPrepare(t, s, c, "", held)
			held.wait(t)
			waited := waitOn(t, s, c, "not-running")
			parked(t, "select", "(*dockerEngine).wait")
			ctx, cancel := context.WithCancel(context.Background())
			followed := make(chan error, 1)
			go func() {
				req := httptest.NewRequest("GET", "/containers/"+c.ID+"/logs?follow=1&stdout=1&stderr=1", nil).WithContext(ctx)
				followed <- s.stream(httptest.NewRecorder(), req, c, false)
			}()
			t.Cleanup(func() { cancel(); <-followed })
			parked(t, "select", "(*dockerEngine).stream")
			s.mu.Lock()
			receipt := c.exitReceipt
			s.mu.Unlock()
			if receipt == nil {
				t.Fatal("the wait during the start took no exit receipt")
			}
			tc.fail(t, c)

			held.release()
			select {
			case r := <-prepared:
				if r.err == nil {
					closePrepared(r.p)
					t.Fatal("the start succeeded")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the start did not finish once its cache mounts were open")
			}
			select {
			case body := <-waited:
				var got struct{ StatusCode int32 }
				if err := json.Unmarshal([]byte(body), &got); err != nil || got.StatusCode != 3 {
					t.Fatalf("the wait answered %q (%v), want StatusCode 3", body, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a wait that saw the start was not answered after its failure")
			}
			select {
			case <-followed:
				followed <- nil // for the cleanup
			case <-time.After(5 * time.Second):
				t.Fatal("a docker logs -f that saw the start did not end after its failure")
			}
			// The receipt stays for the next exit, which no one waits for now.
			s.mu.Lock()
			phase, left := c.Phase, c.exitReceipt
			s.mu.Unlock()
			if phase != "exited" || left != receipt {
				t.Fatalf("after the failed start: phase %q, receipt %p; want exited and %p", phase, left, receipt)
			}
			select {
			case <-receipt.done:
				t.Fatal("a start that failed completed the receipt for the next exit")
			default:
			}
			if n := held.calls.Load(); n != 1 {
				t.Fatalf("cache mounts opened %d times, want 1", n)
			}
		})
	}
}

// A next-exit wait from before a start (`docker start -a` makes one) waits
// for an exit, and a start that fails after its cache mounts is none.
func TestANextExitWaitFromBeforeAStartThatFailsWaitsOn(t *testing.T) {
	s, c := startFixture(t, '5', "exited")
	waited := waitOn(t, s, c, "next-exit")
	parked(t, "select", "(*dockerEngine).wait")
	s.mu.Lock()
	receipt := c.exitReceipt
	s.mu.Unlock()
	if receipt == nil {
		t.Fatal("the next-exit wait took no exit receipt")
	}
	held := holdStartCacheMounts(t)
	prepared := goPrepare(t, s, c, "", held)
	held.wait(t)
	if err := os.Remove(c.logPath()); err != nil {
		t.Fatal(err)
	}
	held.release()
	select {
	case r := <-prepared:
		if !errors.Is(r.err, os.ErrNotExist) {
			t.Fatalf("start: %v, want the missing log", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not finish once its cache mounts were open")
	}
	select {
	case body := <-waited:
		t.Fatalf("a next-exit wait answered %q after a start that failed", body)
	case <-time.After(200 * time.Millisecond):
	}
	s.mu.Lock()
	left := c.exitReceipt
	s.mu.Unlock()
	if left != receipt {
		t.Fatalf("the next-exit wait's receipt is %p after the failed start, want %p", left, receipt)
	}
}

// A not-running wait and a `docker logs -f` that see c starting while its
// start opens its cache mounts join the receipt a next-exit wait from before
// the start made. When the start then fails they answer with the exit c had,
// as they would have had they come before the start or after its failure,
// and the next-exit wait still waits for an exit.
func TestAWaitThatJoinsANextExitWaitDuringAStartThatFailsGetsThePreviousExit(t *testing.T) {
	s, c := startFixture(t, '3', "exited")
	c.Exits, c.Exit = 1, 3
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	next := waitOn(t, s, c, "next-exit")
	parked(t, "select", "(*dockerEngine).wait")
	s.mu.Lock()
	receipt := c.exitReceipt
	s.mu.Unlock()
	if receipt == nil {
		t.Fatal("the next-exit wait took no exit receipt")
	}
	held := holdStartCacheMounts(t)
	prepared := goPrepare(t, s, c, "", held)
	held.wait(t)
	waited := waitOn(t, s, c, "not-running")
	ctx, cancel := context.WithCancel(context.Background())
	followed := make(chan error, 1)
	go func() {
		req := httptest.NewRequest("GET", "/containers/"+c.ID+"/logs?follow=1&stdout=1&stderr=1", nil).WithContext(ctx)
		followed <- s.stream(httptest.NewRecorder(), req, c, false)
	}()
	t.Cleanup(func() { cancel(); <-followed })
	parked(t, "select", "(*dockerEngine).stream")
	// Both joined the next-exit wait's receipt (pendingExitReceipt makes no
	// second one), so the start's failure does not complete it.
	s.mu.Lock()
	joined := c.exitReceipt
	s.mu.Unlock()
	if joined != receipt {
		t.Fatalf("the waits during the start hold receipt %p, want the next-exit wait's %p", joined, receipt)
	}
	if err := os.Remove(c.logPath()); err != nil {
		t.Fatal(err)
	}
	held.release()
	select {
	case r := <-prepared:
		if !errors.Is(r.err, os.ErrNotExist) {
			if r.err == nil {
				closePrepared(r.p)
			}
			t.Fatalf("start: %v, want the missing log", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not finish once its cache mounts were open")
	}
	select {
	case body := <-waited:
		var got struct{ StatusCode int32 }
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.StatusCode != 3 {
			t.Fatalf("the not-running wait answered %q (%v), want StatusCode 3", body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a not-running wait that joined a next-exit wait during the start was not answered after its failure")
	}
	select {
	case <-followed:
		followed <- nil // for the cleanup
	case <-time.After(5 * time.Second):
		t.Fatal("a docker logs -f that joined a next-exit wait during the start did not end after its failure")
	}
	select {
	case body := <-next:
		t.Fatalf("the next-exit wait answered %q after a start that failed", body)
	case <-time.After(200 * time.Millisecond):
	}
	s.mu.Lock()
	phase, left := c.Phase, c.exitReceipt
	s.mu.Unlock()
	if phase != "exited" || left != receipt {
		t.Fatalf("after the failed start: phase %q, receipt %p; want exited and the next-exit wait's %p", phase, left, receipt)
	}
}

// Record saves stay one at a time with a start's cache mounts outside s.mu:
// docker cp's saves racing starts that fail after their cache mounts never
// leave a record that recovery cannot read (recover treats one as fatal), nor
// one that says starting.
func TestTheRecordStaysWholeWhileSavesRaceAStartWithoutTheLock(t *testing.T) {
	s, c := startFixture(t, '7', "exited")
	calls := countStartCacheMounts(t, 100*time.Microsecond)
	// Every start fails once its cache mounts are open.
	if err := os.Remove(c.logPath()); err != nil {
		t.Fatal(err)
	}
	const rounds = 200
	for i := range rounds {
		root := dockerRootFS{Parent: fmt.Sprintf("sha256:%064x", i), Ready: true}
		var wg sync.WaitGroup
		var saveErr, startErr error
		wg.Go(func() { saveErr = s.saveArchiveRootFS(c, root) })
		wg.Go(func() { _, startErr = s.prepareStart(c, "") })
		wg.Wait()
		if saveErr != nil || !errors.Is(startErr, os.ErrNotExist) {
			t.Fatalf("round %d: save %v, start %v", i, saveErr, startErr)
		}
		rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID)
		if err != nil {
			t.Fatalf("round %d: the record does not load: %v", i, err)
		}
		if rec.Phase != "exited" || rec.RootFS == nil || *rec.RootFS != root {
			t.Fatalf("round %d: record phase %q rootfs %+v, want exited with %+v", i, rec.Phase, rec.RootFS, root)
		}
	}
	if n := calls.Load(); n != rounds {
		t.Fatalf("cache mounts opened %d times in %d starts", n, rounds)
	}
}

// The archive writer has dropped s.mu but still owns c.saveMu. Both
// failed-start paths have to wait for it before writing state again.
func TestFailedStartSaveWaitsForArchiveRecord(t *testing.T) {
	for _, test := range []struct {
		name, frame string
		claimed     bool
	}{
		{"before claim", "(*dockerEngine).failedStart", false},
		{"after claim", "(*dockerEngine).prepareStart", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, c := startFixture(t, '7', "exited")
			if test.claimed {
				countStartCacheMounts(t, 0)
				if err := os.Remove(c.logPath()); err != nil {
					t.Fatal(err)
				}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			old := writeRecord
			t.Cleanup(func() { writeRecord = old })
			root := dockerRootFS{Parent: fmt.Sprintf("sha256:%064x", 1), Ready: true}
			writeRecord = func(r dockerRecord, dir string, durable bool) (bool, error) {
				if r.ID == c.ID && r.RootFS != nil && *r.RootFS == root && r.Failure == "" {
					close(entered)
					<-release
				}
				return old(r, dir, durable)
			}
			var wg sync.WaitGroup
			free := sync.OnceFunc(func() { close(release) })
			defer func() { free(); wg.Wait() }()
			var archiveErr, startErr error
			wg.Go(func() { archiveErr = s.saveArchiveRootFS(c, root) })
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("archive save did not reach its record write")
			}
			wg.Go(func() {
				if test.claimed {
					_, startErr = s.prepareStart(c, "")
				} else {
					startErr = s.failedStart(c, os.ErrNotExist)
				}
			})
			parked(t, "sync.Mutex.Lock", test.frame)
			if !s.mu.TryLock() {
				t.Fatal("failed start holds the engine lock while waiting for the archive save")
			}
			s.mu.Unlock()
			free()
			wg.Wait()
			if archiveErr != nil || !errors.Is(startErr, os.ErrNotExist) {
				t.Fatalf("archive save %v, start %v", archiveErr, startErr)
			}
			r, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID)
			if err != nil {
				t.Fatal(err)
			}
			if r.Phase != "exited" || r.Failure == "" || r.RootFS == nil || *r.RootFS != root {
				t.Fatalf("record lost archive or failed-start state: phase=%q failure=%q root=%+v", r.Phase, r.Failure, r.RootFS)
			}
		})
	}
}

// useEngineGate makes the engine lease's file when the test machine has none.
func useEngineGate(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(engineGate); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(engineGate), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(engineGate, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(engineGate) })
}

// A created container whose start fails after its cache mounts is created
// again, as dockerd keeps it, with the failure as State.Error and exit code
// 128 and no exit counted, in one save (unclaim's). It can be started and
// restarted again.
func TestACreatedContainerWhoseStartFailsAfterItsCacheMountsStaysCreatedWithOneSave(t *testing.T) {
	errIntent := errors.New("start intent not written")
	for _, tc := range []struct {
		name      string
		failsWith error
		saves     []string
	}{
		{"the log is gone", os.ErrNotExist, []string{"created"}},
		{"the start intent's save fails", errIntent, []string{"starting (failed)", "created"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startFixture(t, '8', "created")
			useEngineGate(t)
			calls := countStartCacheMounts(t, 0)
			if tc.failsWith == os.ErrNotExist {
				if err := os.Remove(c.logPath()); err != nil {
					t.Fatal(err)
				}
			}
			var saves []string
			old := writeRecord
			t.Cleanup(func() { writeRecord = old })
			writeRecord = func(r dockerRecord, _ string, durable bool) (bool, error) {
				if r.Phase == "starting" && tc.failsWith == errIntent {
					saves = append(saves, "starting (failed)")
					return false, errIntent
				}
				if !durable {
					t.Errorf("a whole-only save of a retained %s record", r.Phase)
				}
				saves = append(saves, r.Phase)
				return true, nil
			}
			s.mu.Lock()
			changed := c.changed
			s.mu.Unlock()
			err := s.start(c, false, "")
			if !errors.Is(err, tc.failsWith) {
				t.Fatalf("start: %v, want %v", err, tc.failsWith)
			}
			s.mu.Lock()
			phase, exit, exits, failure := c.Phase, c.Exit, c.Exits, c.Failure
			s.mu.Unlock()
			if phase != "created" || exit != 128 || exits != 0 || !strings.Contains(failure, err.Error()) {
				t.Fatalf("after the failed start: phase %q exit %d exits %d failure %q", phase, exit, exits, failure)
			}
			if strings.Join(saves, ",") != strings.Join(tc.saves, ",") {
				t.Fatalf("saves %q, want %q", saves, tc.saves)
			}
			select {
			case <-changed:
			default:
				t.Fatal("waiters were not woken")
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("cache mounts opened %d times, want 1", n)
			}
			if err := s.restartable(c); err != nil {
				t.Fatalf("restart after the failed start: %v", err)
			}
		})
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// Two starts of an AutoRemove container can overlap (they skip the lifecycle
// lock). One refused with 304 while the other opens its cache mounts leaves
// c to that start, even when it fails after them and gives c back created
// before the refused start's deferred handler runs: c ends removed with that
// start's failure and exit code 128, not with "already started".
func TestAStartRefusedWhileAnotherOpensItsCacheMountsLeavesCToIt(t *testing.T) {
	s, c := startFixture(t, '6', "created")
	c.Config.HostConfig.AutoRemove = true
	held := holdStartCacheMounts(t)
	// Each start, in the order they take it, gives its lease back (between
	// prepareStart and its deferred handler) only when the test lets it.
	type gap struct {
		entered, release chan struct{}
		once             sync.Once
	}
	gaps := []*gap{{entered: make(chan struct{}), release: make(chan struct{})}, {entered: make(chan struct{}), release: make(chan struct{})}}
	let := func(g *gap) { g.once.Do(func() { close(g.release) }) }
	var leases atomic.Int32
	old := startLease
	startLease = func() (io.Closer, error) {
		g := gaps[leases.Add(1)-1]
		return closerFunc(func() error { close(g.entered); <-g.release; return nil }), nil
	}
	t.Cleanup(func() { startLease = old })
	entered := func(g *gap, what string) {
		t.Helper()
		select {
		case <-g.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never gave its lease back", what)
		}
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { held.release(); let(gaps[0]); let(gaps[1]); wg.Wait() })
	// The first start fails after its cache mounts.
	if err := os.Remove(c.logPath()); err != nil {
		t.Fatal(err)
	}
	var firstErr, secondErr error
	wg.Go(func() { firstErr = s.start(c, false, "") })
	held.wait(t)
	// A wait that sees the first start gets its failure once it fails.
	waited := waitOn(t, s, c, "not-running")
	parked(t, "select", "(*dockerEngine).wait")
	second := make(chan struct{})
	wg.Go(func() { defer close(second); secondErr = s.start(c, false, "") })
	entered(gaps[1], "the second start")
	held.release()
	entered(gaps[0], "the first start")
	s.mu.Lock()
	phase := c.Phase
	s.mu.Unlock()
	if phase != "created" {
		t.Fatalf("after the first start failed: phase %q, want created", phase)
	}

	let(gaps[1])
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the second start did not return")
	}
	if apiCode(secondErr) != http.StatusNotModified {
		t.Fatalf("second start: %v, want 304", secondErr)
	}
	s.mu.Lock()
	phase, removed, failure := c.Phase, c.removed, c.Failure
	s.mu.Unlock()
	if phase != "created" || removed {
		t.Fatalf("the refused start's handler left c %q (removed %v, failure %q), want it created for the first start", phase, removed, failure)
	}
	let(gaps[0])
	wg.Wait()
	if !errors.Is(firstErr, os.ErrNotExist) {
		t.Fatalf("first start: %v, want the missing log", firstErr)
	}
	select {
	case body := <-waited:
		var got struct {
			StatusCode int32
			Error      struct{ Message string }
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.StatusCode != 128 || got.Error.Message != firstErr.Error() {
			t.Fatalf("the wait answered %q (%v), want StatusCode 128 and %q", body, err, firstErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a wait that saw the first start was not answered once it failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.removed || c.Exit != 128 || c.Exits != 0 || c.Failure != firstErr.Error() {
		t.Fatalf("after both starts: removed %v, exit %d, exits %d, failure %q; want removed, 128, 0, %q", c.removed, c.Exit, c.Exits, c.Failure, firstErr)
	}
	if n := held.calls.Load(); n != 1 {
		t.Fatalf("cache mounts opened %d times, want 1", n)
	}
}

// parked waits until a goroutine whose stack names frame is parked in state
// (the wait reason runtime.Stack prints: "sync.Mutex.Lock", "select").
func parked(t *testing.T, state, frame string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			header, _, _ := strings.Cut(g, "\n")
			if strings.Contains(header, "["+state) && strings.Contains(g, frame) {
				return
			}
		}
	}
	t.Fatalf("no goroutine in %s parked in %s", frame, state)
}

// runCreatorExit is a delegated socket's owner's exit as the start's
// goroutine makes it: under s.mu its held binds go, then their descriptors
// close. A named function, so parked can find it waiting for s.mu.
func runCreatorExit(s *dockerEngine, owner *dockerContainer, files []*os.File, seen func()) {
	s.mu.Lock()
	seen()
	owner.binds = nil
	owner.Phase = "exited"
	s.mu.Unlock()
	closeMounts(files)
}

// A child of a delegated socket is held to what its running creator holds,
// by the creator's descriptors (creatorHoldLocked), which stay open only
// while s.mu is held. The child's start keeps s.mu from that hold until its
// own mounts are open: a creator's exit already waiting for s.mu runs only
// once the start has claimed the child, and the start's mounts are still
// good after it. The exit does run while the start opens its cache mounts.
func TestADelegatedChildsStartKeepsItsCreatorsHoldUntilItsMountsAreOpen(t *testing.T) {
	s, c := startFixture(t, '9', "created")
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "job", "src"), 0755); err != nil {
		t.Fatal(err)
	}
	s.workspace = ws
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "job", Phase: "running",
		Config: dockerConfig{Image: "golang:1", HostConfig: dockerHost{Binds: []string{ws + ":/h"}}}}, changed: make(chan struct{})}
	s.containers[owner.ID] = owner
	ownerFiles, ownerMounts, _, err := s.openMountsWith(owner.Config, cacheVolumeRules{}, false, mountSockets{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owner.binds = &heldBinds{byTarget: mountFiles(ownerFiles, ownerMounts)}
	c.CreatedBy = owner.ID
	c.Config.HostConfig.Binds = []string{ws + "/job:/x"}
	if c.BindRoots, err = delegatedBinds(owner, &c.Config); err != nil || c.BindRoots["/x"] == "" {
		t.Fatalf("bind roots %v: %v", c.BindRoots, err)
	}
	held := holdStartCacheMounts(t)

	var exitSawPhase string
	exited := make(chan struct{})
	s.mu.Lock()
	// Through the owner's socket: a start that found no hold is refused.
	prepared := goPrepare(t, s, c, owner.ID, held)
	locked := true
	t.Cleanup(func() {
		if locked {
			s.mu.Unlock()
		}
	})
	parked(t, "sync.Mutex.Lock", "(*dockerEngine).prepareStart")
	go func() {
		defer close(exited)
		runCreatorExit(s, owner, ownerFiles, func() { exitSawPhase = c.Phase })
	}()
	parked(t, "sync.Mutex.Lock", "runCreatorExit")
	locked = false
	s.mu.Unlock()

	select {
	case <-held.entered:
	case r := <-prepared:
		t.Fatalf("the child's start ended before its cache mounts: %v", r.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the start never reached its cache mounts")
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the creator's exit could not take s.mu while the child's start opened its cache mounts")
	}
	if exitSawPhase != "starting" {
		t.Fatalf("the creator's exit ran with the child %q: s.mu was free before the child's start claimed it", exitSawPhase)
	}
	held.release()
	var r preparedResult
	select {
	case r = <-prepared:
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not finish once its cache mounts were open")
	}
	if r.err != nil {
		t.Fatalf("the child's start after its creator's exit: %v", r.err)
	}
	defer closePrepared(r.p)
	bind := r.p.held.byTarget["/x"]
	var st unix.Stat_t
	if bind == nil || unix.Fstat(int(bind.Fd()), &st) != nil {
		t.Fatalf("the child's bind is not held open: %v", bind)
	}
	if n := held.calls.Load(); n != 1 {
		t.Fatalf("cache mounts opened %d times, want 1", n)
	}
}

// A start that fails after its cache mounts tears its views down before it
// gives c back. A view's release unmounts and removes it by its path
// (shim/cow-<scope>-<unit>), and the next start of c mounts its own view at
// that same path: a second start that claimed c while the failed one was
// still releasing (two starts of an AutoRemove container skip the lifecycle
// lock) would lose its view to that release, and bind what the detached
// view's descriptor names. Nor may a forced remove move c's directory, views
// and all, before they are gone. Each start here gets one view at the same
// path; the failed start's release is held at its unmount.
func TestAStartThatFailsAfterItsCacheMountsReleasesItsViewsBeforeItGivesCBack(t *testing.T) {
	for _, tc := range []string{"a second start", "a forced remove"} {
		t.Run(tc, func(t *testing.T) {
			s, c := startFixture(t, 'v', "created")
			c.Config.HostConfig.AutoRemove = true
			real := useOverlay(t)
			view := filepath.Join(c.dir(), "shim", "cow-default-gomod", "merged")
			retiredView := filepath.Join(engineRoot, "retired", c.ID, "shim", "cow-default-gomod", "merged")
			t.Cleanup(func() {
				unix.Unmount(view, unix.MNT_DETACH)
				unix.Unmount(retiredView, unix.MNT_DETACH)
			})
			var starts atomic.Int32
			var armed atomic.Bool // the failed start's next unmount is its release's
			oldMounts := startCacheMounts
			startCacheMounts = func(plan *cachePlan, shimRoot string) cacheAttachment {
				a := oldMounts(plan, shimRoot)
				merged, err := cacheOverlayMount(nil, filepath.Join(shimRoot, "cow-default-gomod"), cacheViewOptions{})
				if err != nil {
					t.Errorf("view: %v", err)
					return a
				}
				a.overlays = append(a.overlays, merged)
				if starts.Add(1) == 1 {
					armed.Store(true)
				}
				return a
			}
			t.Cleanup(func() { startCacheMounts = oldMounts })
			releasing, gate := make(chan struct{}), make(chan struct{})
			var once sync.Once
			let := func() { once.Do(func() { close(gate) }) }
			oldUnmount := unmountCacheView
			unmountCacheView = func(merged string) error {
				if armed.CompareAndSwap(true, false) {
					close(releasing)
					<-gate
				}
				return oldUnmount(merged)
			}
			t.Cleanup(func() { unmountCacheView = oldUnmount })
			// The first start fails at its log, after its cache mounts.
			if err := os.Remove(c.logPath()); err != nil {
				t.Fatal(err)
			}
			failed := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				p, err := s.prepareStart(c, "")
				if err == nil {
					closePrepared(p)
				}
				failed <- err
			}()
			t.Cleanup(func() { let(); <-done })
			select {
			case <-releasing:
			case err := <-failed:
				t.Fatalf("the first start ended without releasing its view: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the first start never released its view")
			}
			if err := os.WriteFile(c.logPath(), nil, 0600); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			phase := c.Phase
			s.mu.Unlock()
			if phase != "starting" {
				t.Errorf("c is %q while the failed start releases its views, want starting (still claimed)", phase)
			}

			switch tc {
			case "a second start":
				var second *preparedStart
				var err error
				within(t, "a second start while the failed start releases its views", func() { second, err = s.prepareStart(c, "") })
				if err == nil {
					t.Cleanup(func() { closePrepared(second) })
					t.Errorf("a second start claimed c while the failed start was still releasing its views")
				} else if apiCode(err) != http.StatusNotModified {
					t.Fatalf("second start: %v, want 304", err)
				}
				let()
				if err := <-failed; !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the first start: %v, want the missing log", err)
				}
				if second != nil {
					if _, statErr := os.Stat(filepath.Dir(view)); statErr != nil || (real && !isMountPoint(t, view)) {
						t.Fatalf("the first start's release took the second start's view (%v, mounted %v)", statErr, real && isMountPoint(t, view))
					}
					return
				}
				next, err := s.prepareStart(c, "")
				if err != nil {
					t.Fatalf("the next start: %v", err)
				}
				if _, err := os.Stat(view); err != nil || (real && !isMountPoint(t, view)) {
					t.Fatalf("the next start's view: %v, mounted %v", err, isMountPoint(t, view))
				}
				closePrepared(next)
				if _, err := os.Stat(filepath.Dir(view)); !os.IsNotExist(err) || isMountPoint(t, view) {
					t.Fatalf("the next start's view is left after its release (%v, mounted %v)", err, isMountPoint(t, view))
				}
			case "a forced remove":
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				removed := make(chan error, 1)
				go func() { removed <- s.remove(ctx, c, true) }()
				select {
				case err := <-removed:
					t.Fatalf("a forced remove returned while the failed start was still releasing its views: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				if _, err := os.Stat(filepath.Dir(view)); err != nil {
					t.Fatalf("c's directory moved while the failed start released its views: %v", err)
				}
				let()
				if err := <-failed; !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the first start: %v, want the missing log", err)
				}
				if err := <-removed; err != nil {
					t.Fatalf("the forced remove after the failed start: %v", err)
				}
				if _, err := os.Stat(filepath.Join(engineRoot, "retired", c.ID)); !os.IsNotExist(err) || isMountPoint(t, retiredView) {
					t.Fatalf("the removed container left retired/%s (%v, mounted %v)", c.ID, err, isMountPoint(t, retiredView))
				}
			}
			if n := starts.Load(); n > 2 {
				t.Fatalf("views mounted by %d starts", n)
			}
		})
	}
}

// failedRunImages fails a start's run where it first asks for the image,
// before it has a pod or a task: the command never runs, as when the console
// refuses it (dockerPID1.accept).
type failedRunImages struct {
	cri.ImageServiceClient
	err error
}

func (f failedRunImages) ImageStatus(context.Context, *cri.ImageStatusRequest, ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return nil, f.err
}

// A start whose command never ran is no exit. As dockerd keeps it, c is
// created or exited again with its times, the failure is State.Error, the
// exit code is the one the failure maps to (127 for a command that is not
// found), else the one c had unless 0, else 128, and its restart policy does
// not start it again. restart and start take it again; an AutoRemove one goes.
func TestAStartWhoseCommandNeverRanGivesCBack(t *testing.T) {
	notFound := execFailure(`exec: "nosuchcmd": executable file not found in $PATH`)
	unavailable := errors.New("image service unavailable")
	ran := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, phase  string
		exit         int32
		autoRemove   bool
		cause        error
		status       int
		wantExit     int32
		wantExits    uint64
		wantStarted  time.Time
		wantFinished time.Time
	}{
		{name: "created", phase: "created", cause: notFound, status: 400, wantExit: 127},
		{name: "created other", phase: "created", cause: unavailable, wantExit: 128},
		{name: "exited", phase: "exited", exit: 3, cause: notFound, status: 400, wantExit: 127, wantExits: 1, wantStarted: ran, wantFinished: ran.Add(time.Minute)},
		{name: "exited kept", phase: "exited", exit: 3, cause: unavailable, wantExit: 3, wantExits: 1, wantStarted: ran, wantFinished: ran.Add(time.Minute)},
		{name: "exited zero", phase: "exited", cause: unavailable, wantExit: 128, wantExits: 1, wantStarted: ran, wantFinished: ran.Add(time.Minute)},
		{name: "rm", phase: "created", autoRemove: true, cause: notFound, status: 400, wantExit: 127},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startFixture(t, 'b', tc.phase)
			useEngineGate(t)
			s.node.images = failedRunImages{err: tc.cause}
			c.Config.HostConfig.RestartPolicy = dockerRestartPolicy{Name: "always"}
			c.Config.HostConfig.AutoRemove = tc.autoRemove
			if tc.phase == "exited" {
				c.Exits, c.Exit, c.Started, c.Finished = 1, tc.exit, ran, ran.Add(time.Minute)
			}
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			err := s.start(c, false, "")
			if !errors.Is(err, tc.cause) || apiCode(err) != tc.status {
				t.Fatalf("start: %v (status %d), want %v with status %d", err, apiCode(err), tc.cause, tc.status)
			}
			s.mu.Lock()
			phase, status, exit, exits, failure, pending, removed := c.Phase, c.dockerStatus(), c.Exit, c.Exits, c.stateError(), c.restartPending, c.removed
			started, finished := c.Started, c.Finished
			s.mu.Unlock()
			if failure != err.Error() || exit != tc.wantExit || exits != tc.wantExits || pending != nil {
				t.Fatalf("after the failed start: error %q exit %d exits %d restart pending %v; want %q, %d, %d, none",
					failure, exit, exits, pending != nil, err, tc.wantExit, tc.wantExits)
			}
			if tc.autoRemove {
				if !removed {
					t.Fatalf("an AutoRemove container whose start failed is %q, want it removed", phase)
				}
				return
			}
			if phase != tc.phase || status != tc.phase || !started.Equal(tc.wantStarted) || !finished.Equal(tc.wantFinished) {
				t.Fatalf("after the failed start: phase %q status %q started %v finished %v; want %q and the times it had",
					phase, status, started, finished, tc.phase)
			}
			rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID)
			if err != nil || rec.Phase != tc.phase || rec.Exit != tc.wantExit || rec.Exits != tc.wantExits || rec.Failure != failure {
				t.Fatalf("on disk after the failed start: %+v %v", rec, err)
			}
			if err := s.restartable(c); err != nil {
				t.Fatalf("restart after the failed start: %v", err)
			}
		})
	}
}

// A restart by c's policy whose start fails before its command runs ends the
// policy's restarts, as dockerd's restart manager does (daemon/monitor.go): c
// stays exited with the exit that asked for the restart and the start's
// failure as State.Error, and nothing is scheduled again.
func TestAPolicyRestartWhoseCommandNeverRanStops(t *testing.T) {
	s, c := startFixture(t, 'c', "exited")
	useEngineGate(t)
	s.node.images = failedRunImages{err: execFailure(`exec: "nosuchcmd": executable file not found in $PATH`)}
	c.Config.HostConfig.RestartPolicy = dockerRestartPolicy{Name: "always"}
	c.Exits, c.Exit = 1, 1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	s.mu.Lock()
	c.restartPending = timer
	s.mu.Unlock()
	within(t, "a restart by policy whose start fails", func() { s.restartByPolicy(c) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.restartPending != nil || c.RestartCount != 1 || c.Phase != "exited" || c.Exits != 1 || c.Exit != 1 ||
		!strings.Contains(c.Failure, "executable file not found") {
		t.Fatalf("after a policy restart that failed: pending %v, restarts %d, phase %q, exits %d, exit %d, error %q",
			c.restartPending != nil, c.RestartCount, c.Phase, c.Exits, c.Exit, c.Failure)
	}
	if rec, err := loadDockerRecord(filepath.Dir(c.dir()), c.ID); err != nil || rec.Exit != 1 || rec.Failure != c.Failure || rec.RestartCount != 1 {
		t.Fatalf("on disk after a policy restart that failed: %+v %v", rec, err)
	}
}

// A start refused before it claims c (here c's CPU placement) leaves c's
// state as it was, as dockerd's checks before a start do: no State.Error, no
// exit code, nothing saved.
func TestAStartRefusedBeforeItsClaimLeavesTheStateAsItWas(t *testing.T) {
	s, c := startFixture(t, 'd', "exited")
	useEngineGate(t)
	c.Config.HostConfig.CpusetCpus = "1023"
	c.Exits = 1
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	saves := 0
	old := writeRecord
	t.Cleanup(func() { writeRecord = old })
	writeRecord = func(r dockerRecord, dir string, durable bool) (bool, error) {
		saves++
		return old(r, dir, durable)
	}
	err := s.start(c, false, "")
	if apiCode(err) != http.StatusBadRequest {
		t.Fatalf("start with an unavailable CPU: %v, want 400", err)
	}
	s.mu.Lock()
	phase, exit, exits, failure := c.Phase, c.Exit, c.Exits, c.Failure
	s.mu.Unlock()
	if phase != "exited" || exit != 0 || exits != 1 || failure != "" || saves != 0 {
		t.Fatalf("after the refused start: phase %q exit %d exits %d error %q, %d saves; want it as it was", phase, exit, exits, failure, saves)
	}
}

// parkedN waits until n goroutines whose stacks name frame are parked in
// state, as parked does for one.
func parkedN(t *testing.T, n int, state, frame string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		count := 0
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			header, _, _ := strings.Cut(g, "\n")
			if strings.Contains(header, "["+state) && strings.Contains(g, frame) {
				count++
			}
		}
		if count >= n {
			return
		}
	}
	t.Fatalf("fewer than %d goroutines in %s parked in %s", n, frame, state)
}

// attachOver attaches to c as the docker CLI does before a start (stream,
// stdout and stderr, upgraded to tcp) through a socket that serves s's
// attach; the channel closes when the engine ends the attached stream.
func attachOver(t *testing.T, s *dockerEngine, c *dockerContainer) <-chan struct{} {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "attach.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = s.stream(w, r, c, true) })}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	req, _ := http.NewRequest("POST", "http://docker/containers/"+c.ID+"/attach?stream=1&stdout=1&stderr=1", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("attach answered %v %v", resp, err)
	}
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, br)
		close(ended)
	}()
	return ended
}

// An attach taken before a start (`docker run`, `docker start -a`, a library
// client that attaches, starts and reads to EOF) ends when the start fails
// before its command runs, as dockerd closes the attached streams then. A
// next-exit wait from before the start shares its exit receipt and still
// waits for an exit.
func TestAnAttachFromBeforeAStartThatFailsEnds(t *testing.T) {
	s, c := startFixture(t, '1', "created")
	useEngineGate(t)
	s.node.images = failedRunImages{err: execFailure(`exec: "nosuchcmd": executable file not found in $PATH`)}
	ended := attachOver(t, s, c)
	next := waitOn(t, s, c, "next-exit")
	parked(t, "select", "(*dockerEngine).wait")
	s.mu.Lock()
	receipt, readers := c.exitReceipt, c.foregroundReaders
	s.mu.Unlock()
	if receipt == nil || readers != 1 {
		t.Fatalf("before the start: receipt %p, %d foreground readers; want one of each", receipt, readers)
	}
	if err := s.start(c, false, ""); apiCode(err) != http.StatusBadRequest {
		t.Fatalf("start: %v, want 400", err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the attach taken before the start was not ended once the start failed")
	}
	select {
	case body := <-next:
		t.Fatalf("a next-exit wait answered %q after a start that failed", body)
	case <-time.After(200 * time.Millisecond):
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		left, readers := c.exitReceipt, c.foregroundReaders
		s.mu.Unlock()
		if left == receipt && readers == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the failed start: receipt %p (want %p), %d foreground readers", left, receipt, readers)
		}
	}
}

// A next-exit wait taken while a start runs, with no waiter before it, waits
// for an exit when the start fails, as on dockerd; a not-running wait taken
// then answers with what the failed start left (exit 128 and its error).
func TestANextExitWaitDuringAStartThatFailsWaitsOn(t *testing.T) {
	s, c := startFixture(t, '2', "created")
	held := holdStartCacheMounts(t)
	prepared := goPrepare(t, s, c, "", held)
	held.wait(t)
	next := waitOn(t, s, c, "next-exit")
	notRunning := waitOn(t, s, c, "not-running")
	parkedN(t, 2, "select", "(*dockerEngine).wait")
	s.mu.Lock()
	receipt := c.exitReceipt
	s.mu.Unlock()
	if receipt == nil {
		t.Fatal("the waits during the start took no exit receipt")
	}
	if err := os.Remove(c.logPath()); err != nil {
		t.Fatal(err)
	}
	held.release()
	var startErr error
	select {
	case r := <-prepared:
		if startErr = r.err; !errors.Is(startErr, os.ErrNotExist) {
			if r.err == nil {
				closePrepared(r.p)
			}
			t.Fatalf("start: %v, want the missing log", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not finish once its cache mounts were open")
	}
	select {
	case body := <-notRunning:
		var got struct {
			StatusCode int32
			Error      struct{ Message string }
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.StatusCode != 128 || got.Error.Message != startErr.Error() {
			t.Fatalf("the not-running wait answered %q (%v), want StatusCode 128 and %q", body, err, startErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a not-running wait taken during the start was not answered after its failure")
	}
	select {
	case body := <-next:
		t.Fatalf("a next-exit wait taken during the start answered %q after it failed", body)
	case <-time.After(200 * time.Millisecond):
	}
	s.mu.Lock()
	left := c.exitReceipt
	s.mu.Unlock()
	if left != receipt {
		t.Fatalf("after the failed start the receipt is %p, want %p for the next exit", left, receipt)
	}
}

// An AutoRemove container whose start failed and that cannot be removed
// (here a named network sandbox that needs recovery) is dead, so a wait for
// its removal, which `docker run --rm` makes, answers.
func TestAnAutoRemoveContainerThatCannotGoAfterAFailedStartIsDead(t *testing.T) {
	s, c := startFixture(t, '0', "created")
	useEngineGate(t)
	c.Config.HostConfig.AutoRemove = true
	c.BridgeGeneration = &dockerBridgeGeneration{}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	removed := waitOn(t, s, c, "removed")
	parked(t, "select", "(*dockerEngine).waitRemoved")
	err := s.start(c, false, "")
	if apiCode(err) != http.StatusConflict {
		t.Fatalf("start: %v, want 409", err)
	}
	select {
	case body := <-removed:
		var got struct{ StatusCode int32 }
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.StatusCode != -1 {
			t.Fatalf("the removal wait answered %q (%v), want StatusCode -1", body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a wait for the removal of an AutoRemove container that could not go did not answer")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Phase != "dead" || c.removed || c.Failure != err.Error() {
		t.Fatalf("after the failed start: phase %q removed %v error %q; want dead, kept, %q", c.Phase, c.removed, c.Failure, err)
	}
}
