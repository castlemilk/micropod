package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// A port that a container created through a delegated Docker socket
// publishes is its job's, as it was when the job had an engine of its own:
// the job (the socket's owner) dials it at 127.0.0.1:<port> or
// localhost:<port> (`docker run -p 5432:5432 postgres`, compose ports, a
// GitHub Actions service), and two jobs may each publish 5432 at once.
//
// The listener is in the owner's network namespace, on its loopback, and
// the engine relays what it accepts to the child from the engine's own
// namespace, as Docker's userland proxy does from the host's, and as the
// engine already serves a container's embedded DNS at 127.0.0.11 in its
// namespace (docker_sandbox_dns_linux.go). Nothing else can connect to it: a
// loopback address is reachable only from inside its own namespace, so no
// other job's container, no CI pod and nothing on the Mac reaches it, and a
// port number taken in one job's namespace is free in every other. The
// engine's namespace reaches every container network, so a child on a
// network the owner is not attached to (the per-job network a GitHub
// Actions job's services are on) is relayed too.
//
// A DNAT rule in the owner's namespace was the other way to put the port
// there. It needs route_localnet in that namespace (127.0.0.1 traffic would
// leave it), which also opens the owner's loopback services to whatever
// reaches its eth0, and the translated packets would cross from the owner's
// network into the child's, which the rules that keep container networks
// apart drop. A namespace of the family's own would not be the owner's
// loopback. So the userspace relay, with the gateway relays' limits.
//
// The port is not published on the Mac: the Mac's loopback is shared by
// every job, and what a job's service listens on is the job's. It is still
// relayed at the container networks' gateways (openGatewayRelay), where a
// client in a container that reads /.dockerenv dials a sibling's mapped port
// (Testcontainers, its Ryuk reaper), with the same rule: only the child's
// family or a container on its network. The gateways are the machine's, so
// a fixed port there is the first job's that takes it; a port the engine
// picks (-p 5432, -P, Testcontainers) is one free at the owner's loopback and
// at every gateway, so it is reachable at both.

// familyPortTries bounds how many ports the engine picks before it gives up
// finding one free at the owner's loopback and at every gateway.
const familyPortTries = 32

// publishFamilyPorts publishes ports (container port -> requested bindings)
// of c, a child of a delegated socket at target on network (nil for the
// default one), in its family owner's network namespace and at the gateways.
// It returns what it opened (also on an error, for the caller to close) and
// the bindings as Docker reports them (127.0.0.1:<port>).
func (s *dockerEngine) publishFamilyPorts(ctx context.Context, c *dockerContainer, ports portMap, target string, network *workerNetwork) ([]*publishedPort, portMap, error) {
	s.mu.Lock()
	owner, pod := s.containers[c.CreatedBy], ""
	if owner != nil && owner.busy() {
		pod = owner.pod
	}
	s.mu.Unlock()
	var ns *os.File
	if pod != "" {
		var err error
		if ns, err = s.node.podNetwork(ctx, pod); err != nil {
			return nil, nil, fmt.Errorf("the network namespace of the container this Docker socket belongs to: %w", err)
		}
		defer ns.Close()
	} else {
		// A start with no running owner (the host's own start of a child
		// whose job stopped): no job loopback to publish on.
		log.Printf("published ports of %.12s: the container whose Docker socket created it is not running; only the gateway relays serve them", c.ID)
	}
	gateways := relayGateways(network)
	var open []*publishedPort
	actual := portMap{}
	for key, bindings := range ports {
		port, _ := tcpPort(key)
		dst := net.JoinHostPort(target, strconv.Itoa(int(port)))
		for _, b := range bindings {
			request, _ := requestedPort(b)
			p, n, err := s.openFamilyPort(ctx, c, ns, gateways, request, dst)
			open = append(open, p...)
			if err != nil {
				return open, actual, err
			}
			s.metrics.networks.relayPorts.Add(1)
			actual[key] = append(actual[key], portBinding{HostIP: "127.0.0.1", HostPort: strconv.Itoa(int(n))})
		}
	}
	return open, actual, nil
}

// openFamilyPort opens one published port of c: listeners on the owner's
// loopback in ns (nil: none) at request, or a port the engine picks free
// there and at every gateway when request is 0, and the gateway relays.
func (s *dockerEngine) openFamilyPort(ctx context.Context, c *dockerContainer, ns *os.File, gateways []string, request uint16, dst string) ([]*publishedPort, uint16, error) {
	family := c.family()
	guard := func(slots chan struct{}) relayGuard {
		return relayGuard{admit: func(netip.Addr) (string, bool) { return family, true }, pending: make(chan struct{}, relayPendingAdmissions),
			slots: slots, shared: gatewayRelaySlots, families: gatewayRelayFamilies, halfCloseIdle: true}
	}
	var lastErr error
	for try := 0; try < familyPortTries; try++ {
		slots := make(chan struct{}, relayPortSlots)
		var open []*publishedPort
		closeAll := func() {
			for _, p := range open {
				p.close()
			}
		}
		n := request
		if ns != nil {
			l, err := listenInNamespace(ns, netip.AddrFrom4([4]byte{127, 0, 0, 1}), n)
			if err != nil {
				if request == 0 && errors.Is(err, unix.EADDRINUSE) {
					lastErr = err
					continue
				}
				return nil, 0, familyPortRefusal(request, err)
			}
			n = uint16(l.Addr().(*net.TCPAddr).Port)
			open = append(open, s.serveFamilyRelay(ctx, l, dst, guard(slots)))
			// localhost may resolve to ::1 first. Where the namespace has
			// no IPv6 loopback, 127.0.0.1 alone serves it.
			if l6, err := listenInNamespace(ns, netip.IPv6Loopback(), n); err == nil {
				open = append(open, s.serveFamilyRelay(ctx, l6, dst, guard(slots)))
			} else if request == 0 && errors.Is(err, unix.EADDRINUSE) {
				closeAll()
				lastErr = err
				continue
			}
		}
		retry := false
		for _, gateway := range gateways {
			if n == 0 {
				// No owner loopback: the first gateway picks the port.
				l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(gateway)})
				if err != nil {
					lastErr = err
					continue
				}
				n = uint16(l.Addr().(*net.TCPAddr).Port)
				l.Close()
			}
			p, err := openGatewayRelayWith(ctx, gateway, n, dst, s.relayAdmits(c), s.trackRelay(c), slots)
			if err == nil {
				open = append(open, p)
				continue
			}
			if request == 0 && errors.Is(err, unix.EADDRINUSE) {
				retry = true
				lastErr = err
				break
			}
			// A fixed port another job holds at the gateway: the owner's
			// loopback still serves it.
			log.Printf("published port %d of %.12s: gateway %s: %v", n, c.ID, gateway, err)
		}
		if retry {
			closeAll()
			continue
		}
		if n == 0 {
			closeAll()
			return nil, 0, fmt.Errorf("published port of %.12s: no job loopback and no gateway to publish it on: %v", c.ID, lastErr)
		}
		return open, n, nil
	}
	return nil, 0, fmt.Errorf("published port of %.12s: no port free at the job's loopback and every gateway after %d tries: %v", c.ID, familyPortTries, lastErr)
}

// familyPortRefusal is Docker's answer when a published port's host side is
// taken: here, in the job's own network namespace (the job, or another of
// its containers, listens there).
func familyPortRefusal(port uint16, err error) error {
	if errors.Is(err, unix.EADDRINUSE) {
		return fail(http.StatusInternalServerError, fmt.Sprintf("driver failed programming external connectivity: Bind for 127.0.0.1:%d failed: port is already allocated (in this job's own network namespace)", port))
	}
	return fmt.Errorf("publish port %d at the job's loopback: %w", port, err)
}

// serveFamilyRelay relays what l, a listener on the owner's loopback,
// accepts to dst until the port closes.
func (s *dockerEngine) serveFamilyRelay(ctx context.Context, l *net.TCPListener, dst string, guard relayGuard) *publishedPort {
	relayCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &publishedPort{listener: l, cancel: cancel}
	p.relay(relayCtx, l, dst, guard)
	return p
}

// listenInNamespace listens on TCP at ip:port (0: one the kernel picks) in
// the network namespace ns, bound to its loopback device, so that only what
// runs in that namespace can connect. The socket stays in ns; the engine
// accepts from it in its own.
func listenInNamespace(ns *os.File, ip netip.Addr, port uint16) (*net.TCPListener, error) {
	var file *os.File
	err := inDockerNetworkNamespace(ns, func() error {
		domain := unix.AF_INET6
		var sa unix.Sockaddr = &unix.SockaddrInet6{Port: int(port), Addr: ip.As16()}
		if ip.Is4() {
			domain = unix.AF_INET
			sa = &unix.SockaddrInet4{Port: int(port), Addr: ip.As4()}
		}
		fd, err := unix.Socket(domain, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		file = os.NewFile(uintptr(fd), "job loopback port")
		if err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err == nil && domain == unix.AF_INET6 {
			err = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
		}
		if err == nil {
			err = unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, "lo")
		}
		if err == nil {
			err = unix.Bind(fd, sa)
		}
		if err == nil {
			err = unix.Listen(fd, 512)
		}
		return err
	})
	if file != nil {
		defer file.Close()
	}
	if err != nil {
		return nil, err
	}
	l, err := net.FileListener(file)
	if err != nil {
		return nil, err
	}
	return l.(*net.TCPListener), nil
}
