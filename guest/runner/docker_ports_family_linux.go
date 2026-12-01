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
	"slices"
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
// (Testcontainers, its Ryuk reaper), for the child's family alone or a
// container on a network of the child's other than the default one, which
// every container is on (relayAdmitsLocked). Those gateways are the default
// network's and the child's own network's, and, as a port dockerd publishes
// is at every address of its host, the gateways a client of the family may
// take for the Docker host's address (familyGatewaysLocked): those of the
// networks the owner is on (its default route, which a Testcontainers
// library dials when it cannot read the bridge network's gateway) and of
// the networks the family created, one created after the port included
// (relayFamilyPortsAt: testcontainers-go's lookup of a running reaper, in a
// second process of a session, creates a reaper_default network on the
// socket and dials its gateway). The gateways are the machine's, so a fixed
// port there is the first job's that takes it: a second job's client that
// dials the gateway for its own is refused there, never handed the first
// job's service, and the second job's create says so (familyPortWarnings).
// A port the engine picks (-p 5432, -P, Testcontainers) is one free at the
// owner's loopback and at every gateway, so it is reachable at all of them.
//
// This is the shared-engine rig's rule, where the policy gives a delegated
// socket to a container of any tier (`dockerSocket: any`) and untrusted jobs
// publish side by side (portsOnOwnerLoopback). Under the default policy only
// a trusted container, which may do anything the host can, has a socket (a
// devcontainer that runs compose), and its children's ports are the
// machine's, on the Mac's loopback, as Docker Desktop publishes them.

// familyPortTries bounds how many ports the engine picks before it gives up
// finding one free at the owner's loopback and at every gateway.
const familyPortTries = 32

// portsOnOwnerLoopback reports whether c's published ports are its job's
// (this file): c was created through a delegated socket, and the policy
// gives one to a container of any tier.
func (s *dockerEngine) portsOnOwnerLoopback(c *dockerContainer) bool {
	return c.CreatedBy != "" && !privateRootless() && s.cachePolicy.get().socketForAnyTier()
}

// publishFamilyPorts publishes ports (container port -> requested bindings)
// of c, a child of a delegated socket at target on network (nil for the
// default one), in its family owner's network namespace and at the gateways.
// It returns what it opened (also on an error, for the caller to close), the
// bindings as Docker reports them (127.0.0.1:<port>), and the ports it holds
// at the default network's gateway.
func (s *dockerEngine) publishFamilyPorts(ctx context.Context, c *dockerContainer, ports portMap, target string, network *workerNetwork) ([]*publishedPort, portMap, []uint16, error) {
	s.mu.Lock()
	owner, pod := s.containers[c.CreatedBy], ""
	if owner != nil && owner.busy() {
		pod = owner.pod
	}
	gateways := relayGateways(network)
	for _, g := range s.familyGatewaysLocked(c.CreatedBy) {
		if !slices.Contains(gateways, g) {
			gateways = append(gateways, g)
		}
	}
	s.mu.Unlock()
	var ns *os.File
	if pod != "" {
		var err error
		if ns, err = s.node.podNetwork(ctx, pod); err != nil {
			return nil, nil, nil, fmt.Errorf("the network namespace of the container this Docker socket belongs to: %w", err)
		}
		defer ns.Close()
	} else {
		// A start with no running owner (the host's own start of a child
		// whose job stopped): no job loopback to publish on.
		log.Printf("published ports of %.12s: the container whose Docker socket created it is not running; only the gateway relays serve them", c.ID)
	}
	dflt := defaultGateway()
	var open []*publishedPort
	var held []uint16
	actual := portMap{}
	for key, bindings := range ports {
		port, _ := tcpPort(key)
		dst := net.JoinHostPort(target, strconv.Itoa(int(port)))
		for _, b := range bindings {
			request, _ := requestedPort(b)
			p, n, atDefault, err := s.openFamilyPort(ctx, c, ns, gateways, dflt, request, dst)
			open = append(open, p...)
			if err != nil {
				return open, actual, held, err
			}
			if atDefault {
				held = append(held, n)
			}
			s.metrics.networks.relayPorts.Add(1)
			actual[key] = append(actual[key], portBinding{HostIP: "127.0.0.1", HostPort: strconv.Itoa(int(n))})
		}
	}
	return open, actual, held, nil
}

// openFamilyPort opens one published port of c: listeners on the owner's
// loopback in ns (nil: none) at request, or a port the engine picks free
// there and at every gateway when request is 0, and the gateway relays. It
// reports whether it holds the port at the default network's gateway dflt.
func (s *dockerEngine) openFamilyPort(ctx context.Context, c *dockerContainer, ns *os.File, gateways []string, dflt string, request uint16, dst string) ([]*publishedPort, uint16, bool, error) {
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
				return nil, 0, false, familyPortRefusal(request, err)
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
		retry, atDefault := false, false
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
				atDefault = atDefault || gateway == dflt
				continue
			}
			if request == 0 && errors.Is(err, unix.EADDRINUSE) {
				retry = true
				lastErr = err
				break
			}
			// A fixed port another job holds at the gateway: the owner's
			// loopback still serves it, and that job's relay refuses this
			// one's clients (relayAdmitsLocked).
			log.Printf("published port %d of %.12s: only on its job's loopback: gateway %s: %v", n, c.ID, gateway, err)
		}
		if retry {
			closeAll()
			continue
		}
		if n == 0 {
			closeAll()
			return nil, 0, false, fmt.Errorf("published port of %.12s: no job loopback and no gateway to publish it on: %v", c.ID, lastErr)
		}
		return open, n, atDefault, nil
	}
	return nil, 0, false, fmt.Errorf("published port of %.12s: no port free at the job's loopback and every gateway after %d tries: %v", c.ID, familyPortTries, lastErr)
}

// familyPortWarnings are the create's warnings for c, a child whose ports
// will be its job's (portsOnOwnerLoopback): one for each fixed port it asks
// for that a running container of another family holds at the default
// network's gateway now. Docker's start answers with no warnings, so the
// create, which docker run and compose print, is where a client hears it.
// Another job's relay there refuses this job's clients; a container the
// machine's own socket made keeps the machine's rule, so they reach it.
func (s *dockerEngine) familyPortWarnings(c *dockerContainer) []string {
	if !s.portsOnOwnerLoopback(c) {
		return nil
	}
	ports, err := c.Config.requestedPorts()
	if err != nil {
		return nil
	}
	var fixed []uint16
	for _, bindings := range ports {
		for _, b := range bindings {
			if n, _ := requestedPort(b); n != 0 && !slices.Contains(fixed, n) {
				fixed = append(fixed, n)
			}
		}
	}
	slices.Sort(fixed)
	gateway := defaultGateway()
	if gateway == "" {
		gateway = "the default network's gateway"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, n := range fixed {
		for _, o := range s.containers {
			if o == c || !o.busy() || o.family() == c.family() || !o.holdsGatewayPortLocked(n) {
				continue
			}
			held := fmt.Sprintf("host port %d at %s is another job's, so this container publishes it only at 127.0.0.1:%d in this job, and a client that dials %s:%d is refused there", n, gateway, n, gateway, n)
			if !o.familyPorts {
				held = fmt.Sprintf("host port %d at %s is a container's of the machine's own socket, so this container publishes it only at 127.0.0.1:%d in this job, and a client that dials %s:%d reaches that container, not this one", n, gateway, n, gateway, n)
			}
			out = append(out, held+"; leave the host port out (the engine then picks one that is free at the gateway too) to be reachable there")
			break
		}
	}
	return out
}

// holdsGatewayPortLocked reports whether c's running start holds port n at
// the default network's gateway: a job's published port that took it there
// (gatewayPorts), or a host-created container's port, relayed there at the
// port it has on the Mac. Call with s.mu held.
func (c *dockerContainer) holdsGatewayPortLocked(n uint16) bool {
	if c.familyPorts {
		return slices.Contains(c.gatewayPorts, n)
	}
	want := strconv.Itoa(int(n))
	for _, bindings := range c.Ports {
		for _, b := range bindings {
			if b.HostPort == want {
				return true
			}
		}
	}
	return false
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

// familyGatewaysLocked are the gateways, besides the default network's and a
// child's own network's (relayGateways), at which a client of owner's family
// may dial a sibling's published port: those of the networks owner is on
// (its default route) and of the networks the family created. Call with s.mu
// held.
func (s *dockerEngine) familyGatewaysLocked(owner string) []string {
	var out []string
	add := func(n *workerNetwork) {
		if n == nil || n.deleting || !n.Subnet.IsValid() {
			return
		}
		if g := n.gateway().String(); !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	if o := s.containers[owner]; o != nil {
		add(s.namedNetworks[o.NetworkID])
		for _, e := range o.SecondaryNetworks {
			add(s.namedNetworks[e.NetworkID])
		}
	}
	for _, n := range s.namedNetworks {
		if n.CreatedBy == owner {
			add(n)
		}
	}
	slices.Sort(out)
	return out
}

// lateRelay is a relay of a family port at a gateway, opened after its
// container published it (relayFamilyPortsAt).
type lateRelay struct {
	gateway string
	port    *publishedPort
}

// relayFamilyPortsAt relays, at the gateway of n (a network owner's delegated
// socket just created), the published ports of owner's running children, as
// their start relayed them at the gateways there were then. A port another
// listener holds at that gateway is left out, as at a start.
func (s *dockerEngine) relayFamilyPortsAt(owner string, n *workerNetwork) {
	gateway := n.gateway().String()
	type relay struct {
		c    *dockerContainer
		port uint16
		dst  string
	}
	var relays []relay
	s.mu.Lock()
	for _, c := range s.containers {
		if c.CreatedBy != owner || !c.familyPorts || !c.familyRelaysOpen || c.IP == "" {
			continue
		}
		for key, bindings := range c.Ports {
			port, err := tcpPort(key)
			if err != nil {
				continue
			}
			for _, b := range bindings {
				if n, err := strconv.ParseUint(b.HostPort, 10, 16); err == nil && n != 0 {
					relays = append(relays, relay{c, uint16(n), net.JoinHostPort(c.IP, strconv.Itoa(int(port)))})
				}
			}
		}
	}
	s.mu.Unlock()
	for _, r := range relays {
		p, err := openGatewayRelayWith(context.Background(), gateway, r.port, r.dst, s.relayAdmits(r.c), s.trackRelay(r.c), make(chan struct{}, relayPortSlots))
		if err != nil {
			log.Printf("published port %d of %.12s: not at the new gateway %s: %v", r.port, r.c.ID, gateway, err)
			continue
		}
		s.mu.Lock()
		open := r.c.familyRelaysOpen
		if open {
			r.c.lateRelays = append(r.c.lateRelays, lateRelay{gateway: gateway, port: p})
		}
		s.mu.Unlock()
		if !open {
			// Its start retired meanwhile, and closed what it had.
			_ = p.close()
		}
	}
}

// closeLateRelays closes c's late relays at gateway, or every one of them
// when gateway is "" (its start's retirement, which also ends their being
// added: familyRelaysOpen).
func (s *dockerEngine) closeLateRelays(c *dockerContainer, gateway string) error {
	s.mu.Lock()
	var closing []*publishedPort
	kept := c.lateRelays[:0]
	for _, r := range c.lateRelays {
		if gateway == "" || r.gateway == gateway {
			closing = append(closing, r.port)
		} else {
			kept = append(kept, r)
		}
	}
	c.lateRelays = kept
	if gateway == "" {
		c.familyRelaysOpen = false
		c.lateRelays = nil
	}
	s.mu.Unlock()
	var err error
	for _, p := range closing {
		err = errors.Join(err, p.close())
	}
	return err
}
