package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// jobNamespace is a new network namespace with its loopback up, standing in
// for a job container's; the test itself stays in its own (the engine's),
// whose loopback it brings up too. Without CAP_SYS_ADMIN (the micropod
// sandbox's container) it skips: run the test binary under `unshare -Urn`,
// which gives it a user and network namespace of its own.
func jobNamespace(t *testing.T) *os.File {
	t.Helper()
	needRoot(t)
	if lo, err := netlink.LinkByName("lo"); err != nil || netlink.LinkSetUp(lo) != nil {
		t.Skipf("cannot bring up the test's own loopback (%v): run under unshare -Urn", err)
	}
	type made struct {
		f   *os.File
		err error
	}
	done := make(chan made, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread leaves with the goroutine
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			done <- made{err: err}
			return
		}
		f, err := os.Open("/proc/thread-self/ns/net")
		if err == nil {
			var lo netlink.Link
			if lo, err = netlink.LinkByName("lo"); err == nil {
				err = netlink.LinkSetUp(lo)
			}
		}
		done <- made{f, err}
	}()
	m := <-done
	if errors.Is(m.err, unix.EPERM) {
		t.Skipf("cannot make a network namespace (%v): run under unshare -Urn", m.err)
	}
	if m.err != nil {
		t.Fatal(m.err)
	}
	t.Cleanup(func() { m.f.Close() })
	return m.f
}

// serveWord listens in the test's namespace and answers every connection
// with word: a child container's service.
func serveWord(t *testing.T, word string) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Write([]byte(word))
			c.Close()
		}
	}()
	return l.Addr().String()
}

// dialIn dials addr from inside ns (nil: the test's own, the engine's) and
// returns what it reads.
func dialIn(ns *os.File, network, addr string) (string, error) {
	var got string
	dial := func() error {
		c, err := net.DialTimeout(network, addr, 2*time.Second)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		b, err := io.ReadAll(c)
		got = string(b)
		return err
	}
	var err error
	if ns == nil {
		err = dial()
	} else {
		err = inDockerNetworkNamespace(ns, dial)
	}
	return got, err
}

func closePorts(ps []*publishedPort) {
	for _, p := range ps {
		p.close()
	}
}

// A port a job's child publishes is on that job's own loopback, at
// 127.0.0.1 and ::1: two jobs publish 5432 at once, each reaches its own
// child there, and the engine's namespace (the machine, the Mac's broker,
// any other namespace) has no listener at it. Taken in the job's namespace
// it is refused as Docker refuses an allocated port; a port the engine picks
// is free there.
func TestFamilyPortsAreEachJobsOwnLoopback(t *testing.T) {
	nsA, nsB := jobNamespace(t), jobNamespace(t)
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	childA := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), CreatedBy: strings.Repeat("a", 64)}}
	childB := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("d", 64), CreatedBy: strings.Repeat("c", 64)}}
	ctx := context.Background()
	a, n, _, err := s.openFamilyPort(ctx, childA, nsA, nil, "", 5432, serveWord(t, "postgres of job A"))
	if err != nil || n != 5432 {
		t.Fatalf("job A: %d %v", n, err)
	}
	defer closePorts(a)
	b, n, _, err := s.openFamilyPort(ctx, childB, nsB, nil, "", 5432, serveWord(t, "postgres of job B"))
	if err != nil || n != 5432 {
		t.Fatalf("job B publishing the same port: %d %v", n, err)
	}
	defer closePorts(b)
	for _, tc := range []struct {
		ns         *os.File
		network    string
		addr, want string
	}{
		{nsA, "tcp4", "127.0.0.1:5432", "postgres of job A"},
		{nsB, "tcp4", "127.0.0.1:5432", "postgres of job B"},
	} {
		if got, err := dialIn(tc.ns, tc.network, tc.addr); err != nil || got != tc.want {
			t.Errorf("%s in its job: %q %v, want %q", tc.addr, got, err, tc.want)
		}
	}
	// localhost may be ::1 first: where the job has an IPv6 loopback, the
	// port is there too.
	if l6, err := listenInNamespace(nsA, netip.IPv6Loopback(), 0); err == nil {
		l6.Close()
		if got, err := dialIn(nsA, "tcp6", "[::1]:5432"); err != nil || got != "postgres of job A" {
			t.Errorf("[::1]:5432 in job A: %q %v", got, err)
		}
	}
	if c, err := net.DialTimeout("tcp4", "127.0.0.1:5432", time.Second); err == nil {
		c.Close()
		t.Fatal("a job's published port listens in the engine's namespace")
	}
	// The job's own listener has it: refused, as Docker refuses a taken port.
	_, _, _, err = s.openFamilyPort(ctx, childA, nsA, nil, "", 5432, serveWord(t, "second"))
	var api apiError
	if !errors.As(err, &api) || api.code != 500 || !strings.Contains(api.message, "already allocated") {
		t.Fatalf("publishing a port taken in the job: %v", err)
	}
	picked, n, _, err := s.openFamilyPort(ctx, childA, nsA, nil, "", 0, serveWord(t, "picked"))
	if err != nil || n == 0 {
		t.Fatalf("a picked port: %d %v", n, err)
	}
	if got, err := dialIn(nsA, "tcp4", "127.0.0.1:"+strconv.Itoa(int(n))); err != nil || got != "picked" {
		t.Fatalf("picked port %d: %q %v", n, got, err)
	}
	closePorts(picked)
	closePorts(a)
	if _, err := dialIn(nsA, "tcp4", "127.0.0.1:5432"); err == nil {
		t.Fatal("job A's port still answers once closed")
	}
	if got, err := dialIn(nsB, "tcp4", "127.0.0.1:5432"); err != nil || got != "postgres of job B" {
		t.Fatalf("job B's port after job A's closed: %q %v", got, err)
	}
}

// listenInNamespace's socket is bound to the namespace's loopback device.
func TestFamilyPortListenerIsOnTheLoopbackDevice(t *testing.T) {
	ns := jobNamespace(t)
	l, err := listenInNamespace(ns, netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	raw, err := l.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dev string
	var serr error
	raw.Control(func(fd uintptr) { dev, serr = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE) })
	if serr != nil || strings.TrimRight(dev, "\x00") != "lo" {
		t.Fatalf("bound to %q: %v", dev, serr)
	}
}

// A fixed port the first job took at the gateway is that job's there: a
// second job publishing the same port has it on its own loopback, its
// create says the gateway's is another job's, and its client that dials the
// gateway is refused by the first job's relay, not handed the first job's
// service (both are on the flat default network). The first job's own
// client is still served there.
func TestAFixedPortAtTheGatewayIsNeverAnotherJobsService(t *testing.T) {
	nsA, nsB := jobNamespace(t), jobNamespace(t)
	old := defaultGateway
	defaultGateway = func() string { return "127.0.0.1" } // the engine's namespace, as 10.88.0.1 is
	t.Cleanup(func() { defaultGateway = old })
	s := engineForPolicy(t, `{"dockerSocket":"any"}`)
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	mk := func(c byte, createdBy, ip string) *dockerContainer {
		k := &dockerContainer{IP: ip, dockerRecord: dockerRecord{ID: id(c), Phase: "running", CreatedBy: createdBy,
			Config: dockerConfig{Image: "postgres", HostConfig: dockerHost{PortBindings: portMap{"5432/tcp": {{HostPort: "5432"}}}}}}, changed: make(chan struct{})}
		s.containers[k.ID] = k
		return k
	}
	jobA, jobB := mk('a', "", "10.88.0.10"), mk('c', "", "127.0.0.1") // job B's client dials from the gateway's own address here
	childA, childB := mk('b', jobA.ID, "10.88.0.11"), mk('d', jobB.ID, "10.88.0.13")
	childA.familyPorts, childB.familyPorts = true, true
	ctx := context.Background()
	gateways := []string{"127.0.0.1"}
	a, n, atDefault, err := s.openFamilyPort(ctx, childA, nsA, gateways, "127.0.0.1", 5432, serveWord(t, "postgres of job A"))
	if err != nil || n != 5432 || !atDefault {
		t.Fatalf("job A: %d at the gateway %v: %v", n, atDefault, err)
	}
	defer closePorts(a)
	childA.gatewayPorts = []uint16{n}
	if w := s.familyPortWarnings(childB); len(w) != 1 || !strings.Contains(w[0], "127.0.0.1:5432") || !strings.Contains(w[0], "another job's") {
		t.Fatalf("job B's create warnings: %q", w)
	}
	if w := s.familyPortWarnings(mk('e', jobA.ID, "10.88.0.14")); len(w) != 0 {
		t.Fatalf("job A's own second container warned of its own port: %q", w)
	}
	b, n, atDefault, err := s.openFamilyPort(ctx, childB, nsB, gateways, "127.0.0.1", 5432, serveWord(t, "postgres of job B"))
	if err != nil || n != 5432 || atDefault {
		t.Fatalf("job B: %d at the gateway %v: %v", n, atDefault, err)
	}
	defer closePorts(b)
	if got, err := dialIn(nsB, "tcp4", "127.0.0.1:5432"); err != nil || got != "postgres of job B" {
		t.Fatalf("job B at its own loopback: %q %v", got, err)
	}
	// Job B's client at the gateway: job A's relay refuses it.
	if got, _ := dialIn(nil, "tcp4", "127.0.0.1:5432"); got != "" {
		t.Fatalf("job B's client at the gateway was handed %q", got)
	}
	// Job A's own client there is served.
	s.mu.Lock()
	jobB.IP, jobA.IP = "10.88.0.12", "127.0.0.1"
	s.mu.Unlock()
	if got, err := dialIn(nil, "tcp4", "127.0.0.1:5432"); err != nil || got != "postgres of job A" {
		t.Fatalf("job A's client at the gateway: %q %v", got, err)
	}
}
