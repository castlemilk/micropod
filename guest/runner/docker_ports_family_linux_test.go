package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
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

// A family's published port is relayed at the gateways a client of the
// family may take for the Docker host's address, besides the default
// network's and the child's own: those of the networks its owner is on (the
// owner's default route) and of the networks the family created; never at
// another job's network, nor at one being removed.
func TestFamilyGateways(t *testing.T) {
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	mkNet := func(c byte, subnet, createdBy string) *workerNetwork {
		return &workerNetwork{Name: "n" + string(c), ID: id(c), Driver: "bridge", Subnet: netip.MustParsePrefix(subnet), CreatedBy: createdBy}
	}
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: id('a'), Phase: "running", NetworkID: id('1'),
		SecondaryNetworks: []dockerSecondaryEndpoint{{NetworkID: id('2'), IP: "10.90.2.5"}}}}
	going := mkNet('5', "10.90.5.0/24", owner.ID)
	going.deleting = true
	s := &dockerEngine{containers: map[string]*dockerContainer{owner.ID: owner}, namedNetworks: map[string]*workerNetwork{}}
	for _, n := range []*workerNetwork{
		mkNet('1', "10.91.250.0/24", ""),     // the job network the host put the owner on
		mkNet('2', "10.90.2.0/24", ""),       // one the owner joined
		mkNet('3', "10.90.0.0/24", owner.ID), // reaper_default, which the family created
		mkNet('4', "10.90.4.0/24", id('b')),  // another job's
		going,
	} {
		s.namedNetworks[n.ID] = n
	}
	s.mu.Lock()
	got, gone := s.familyGatewaysLocked(owner.ID), s.familyGatewaysLocked(id('z'))
	s.mu.Unlock()
	if want := []string{"10.90.0.1", "10.90.2.1", "10.91.250.1"}; !slices.Equal(got, want) {
		t.Fatalf("family gateways %v, want %v", got, want)
	}
	if len(gone) != 0 {
		t.Fatalf("a family with no owner and no networks: %v", gone)
	}
}

// A port a family published before its socket created a network is relayed
// at that network's gateway from its creation, for the family alone, until
// the network goes or the container's start retires: testcontainers-go, in
// the second process of a test session, looks the session's reaper up,
// creates a reaper_default network on the socket and dials the reaper's port
// at that network's gateway ("reaper: from container ...: external check").
func TestAFamilysPortIsRelayedAtANetworkItCreatesLater(t *testing.T) {
	target, accepted := echoTarget(t)
	ip, containerPort, _ := net.SplitHostPort(target)
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	owner := &dockerContainer{IP: "127.0.0.5", dockerRecord: dockerRecord{ID: id('a'), Phase: "running"}}
	other := &dockerContainer{IP: "127.0.0.6", dockerRecord: dockerRecord{ID: id('c'), Phase: "running"}}
	hostPort := strconv.Itoa(int(freePort(t)))
	reaper := &dockerContainer{IP: ip, familyPorts: true, familyRelaysOpen: true,
		Ports:        portMap{containerPort + "/tcp": {{HostIP: "127.0.0.1", HostPort: hostPort}}},
		dockerRecord: dockerRecord{ID: id('b'), Phase: "running", CreatedBy: owner.ID}}
	s := &dockerEngine{containers: map[string]*dockerContainer{owner.ID: owner, other.ID: other, reaper.ID: reaper}, namedNetworks: map[string]*workerNetwork{}}
	// Any 127/8 address is the test's own, as a gateway is the engine's.
	n := &workerNetwork{Name: "reaper_default", ID: id('3'), Driver: "bridge", Subnet: netip.MustParsePrefix("127.77.0.0/24"), CreatedBy: owner.ID}
	s.namedNetworks[n.ID] = n
	s.relayFamilyPortsAt(owner.ID, n)
	defer s.closeLateRelays(reaper, "")
	dial := func(from string) string {
		t.Helper()
		d := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
		c, err := d.Dial("tcp4", net.JoinHostPort("127.77.0.1", hostPort))
		if err != nil {
			return "dial: " + err.Error()
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		c.Write([]byte("hello"))
		got, _ := io.ReadAll(c)
		return string(got)
	}
	if got := dial(owner.IP); got != "echo:hello" {
		t.Fatalf("the owner at the new network's gateway: %q", got)
	}
	if got := dial(other.IP); got != "" || accepted.Load() != 1 {
		t.Fatalf("another job at the family's gateway relay: %q (target accepted %d)", got, accepted.Load())
	}
	// The network's removal closes what was relayed at its gateway.
	if err := s.closeLateRelays(reaper, "127.77.0.1"); err != nil {
		t.Fatal(err)
	}
	if got := dial(owner.IP); !strings.HasPrefix(got, "dial:") {
		t.Fatalf("after the network went: %q", got)
	}
	// A start that retired takes no relay, and its retirement closes all.
	s.relayFamilyPortsAt(owner.ID, n)
	if err := s.closeLateRelays(reaper, ""); err != nil || reaper.familyRelaysOpen || len(reaper.lateRelays) != 0 {
		t.Fatalf("retirement: %v open %v relays %d", err, reaper.familyRelaysOpen, len(reaper.lateRelays))
	}
	if got := dial(owner.IP); !strings.HasPrefix(got, "dial:") {
		t.Fatalf("after the start retired: %q", got)
	}
	s.relayFamilyPortsAt(owner.ID, n)
	if got := dial(owner.IP); !strings.HasPrefix(got, "dial:") || len(reaper.lateRelays) != 0 {
		t.Fatalf("a retired start got a relay: %q", got)
	}
}
