package main

import (
	"context"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The gateway relay serves a published port only to the containers that
// could reach it anyway or belong to the same job.

func echoTarget(t *testing.T) (addr string, accepted *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	accepted = new(atomic.Int32)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer c.Close()
				buf := make([]byte, 5)
				n, _ := io.ReadFull(c, buf)
				c.Write(append([]byte("echo:"), buf[:n]...))
			}()
		}
	}()
	return l.Addr().String(), accepted
}

// freePort returns a loopback port nothing listens on, from below the range
// the kernel gives out by itself (ip_local_port_range starts at 32768). One
// from that range, closed again here, can go to the next listener on port 0
// before the caller binds it: the relay's own target, often.
func freePort(t *testing.T) uint16 {
	t.Helper()
	for range 100 {
		port := 20000 + rand.IntN(12000)
		probe, err := net.ListenTCP("tcp4", &net.TCPAddr{Port: port})
		if err != nil {
			continue
		}
		probe.Close()
		return uint16(port)
	}
	t.Fatal("no free port from 20000 to 31999")
	return 0
}

// roundTrip sends hello and returns what comes back before EOF or 2 s.
func roundTrip(t *testing.T, addr string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		return "dial: " + err.Error()
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	c.Write([]byte("hello"))
	got, _ := io.ReadAll(c)
	return string(got)
}

// A peer the rule refuses is closed before anything is dialed.
func TestGatewayRelayAdmitsOnlyWhatTheRuleAdmits(t *testing.T) {
	target, accepted := echoTarget(t)
	port := freePort(t)
	var admit atomic.Bool
	var asked atomic.Value
	p, err := openGatewayRelay(context.Background(), "127.0.0.1", port, target, func(peer netip.Addr) (string, bool) {
		asked.Store(peer)
		return "job", admit.Load()
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	if got := roundTrip(t, addr); got != "" || accepted.Load() != 0 {
		t.Fatalf("a refused peer got %q (target accepted %d)", got, accepted.Load())
	}
	if peer, _ := asked.Load().(netip.Addr); peer != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("the rule was asked about %v, want the peer's address", peer)
	}
	admit.Store(true)
	if got := roundTrip(t, addr); got != "echo:hello" {
		t.Fatalf("an admitted peer got %q", got)
	}
}

// Who a published port's gateway relay serves: a container on one of the
// target's networks, or one of the target's job (its delegated socket's
// owner and what that created), on any network; no other container, and no
// address that is no running container's.
func TestRelayAdmitsTheTargetsNetworkAndJob(t *testing.T) {
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	tcNet, jobNet, otherNet := id('1'), id('2'), id('3')
	mk := func(id, createdBy, network, ip string, secondary ...dockerSecondaryEndpoint) *dockerContainer {
		return &dockerContainer{IP: ip, dockerRecord: dockerRecord{ID: id, Phase: "running", CreatedBy: createdBy, NetworkID: network, SecondaryNetworks: secondary}}
	}
	job := mk(id('a'), "", "", "10.88.0.10")            // trusted step with the socket, default network
	postgres := mk(id('b'), job.ID, tcNet, "10.90.1.2") // its sibling on a network it made
	ryuk := mk(id('c'), job.ID, "", "10.88.0.12")       // its reaper, default network
	untrusted := mk(id('d'), "", "", "10.88.0.13")      // another job, default network
	foreign := mk(id('e'), "", otherNet, "10.90.3.2")   // another job, its own network
	member := mk(id('f'), "", tcNet, "10.90.1.3")       // a host container on the sibling's network
	service := mk(id('9'), "", jobNet, "10.90.2.2")     // a host service on the job's network
	step := mk(id('8'), "", "", "10.88.0.14", dockerSecondaryEndpoint{NetworkID: jobNet, IP: "10.90.2.3"})
	stopped := mk(id('7'), job.ID, "", "10.88.0.15")
	stopped.Phase = "exited"
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, c := range []*dockerContainer{job, postgres, ryuk, untrusted, foreign, member, service, step, stopped} {
		s.containers[c.ID] = c
	}
	for _, tc := range []struct {
		name   string
		target *dockerContainer
		peer   string
		want   bool
	}{
		{"the job reaches its sibling on another network", postgres, "10.88.0.10", true},
		{"the job reaches its reaper", ryuk, "10.88.0.10", true},
		{"a sibling reaches the job's reaper", ryuk, "10.90.1.2", true},
		{"the target reaches itself", postgres, "10.90.1.2", true},
		{"another job on the default network: not the sibling", postgres, "10.88.0.13", false},
		{"another job on the default network: the reaper it could dial anyway", ryuk, "10.88.0.13", true},
		{"another job's network: not the sibling", postgres, "10.90.3.2", false},
		{"another job's network: not the reaper", ryuk, "10.90.3.2", false},
		{"a host container on the sibling's network", postgres, "10.90.1.3", true},
		{"a step reaches its job's service by its secondary network", service, "10.90.2.3", true},
		{"a step reaches its job's service from its default address", service, "10.88.0.14", true},
		{"the default network does not reach a job network's service", service, "10.88.0.13", false},
		{"a stopped container's address is no one's", ryuk, "10.88.0.15", false},
		{"an address that is no container's", ryuk, "10.88.0.99", false},
		{"the engine's own address", ryuk, "10.88.0.1", false},
		{"the Mac", postgres, "192.168.64.1", false},
	} {
		family, got := s.relayAdmits(tc.target)(netip.MustParseAddr(tc.peer))
		if got != tc.want {
			t.Errorf("%s: admitted %v, want %v", tc.name, got, tc.want)
		}
		if from := s.containerAtLocked(netip.MustParseAddr(tc.peer)); got && family != from.family() {
			t.Errorf("%s: counted against %.12s, want the peer's family", tc.name, family)
		}
	}
}

// A job's published port (a child of its delegated socket on a
// shared-engine rig, familyPorts) is the job's at the gateways too: the
// default network, which every container is on, admits no other job's
// container there, so no job is handed another's service for a fixed port;
// a network the child is on other than the default one still does, as its
// members could dial it there anyway.
func TestAJobsGatewayRelayAdmitsOnlyItsJobAndItsNetworks(t *testing.T) {
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	jobNet := id('1')
	mk := func(id, createdBy, network, ip string) *dockerContainer {
		return &dockerContainer{IP: ip, dockerRecord: dockerRecord{ID: id, Phase: "running", CreatedBy: createdBy, NetworkID: network}}
	}
	job := mk(id('a'), "", "", "10.88.0.10")
	postgres := mk(id('b'), job.ID, "", "10.88.0.11")     // -p 5432:5432 on the default network
	service := mk(id('c'), job.ID, jobNet, "10.90.2.2")   // a services: container on the job's network
	sibling := mk(id('d'), job.ID, "", "10.88.0.12")      // the job's Testcontainers client
	other := mk(id('e'), "", "", "10.88.0.13")            // another job
	otherChild := mk(id('f'), other.ID, "", "10.88.0.14") // its child
	member := mk(id('9'), "", jobNet, "10.90.2.3")        // a host container on the job's network
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, c := range []*dockerContainer{job, postgres, service, sibling, other, otherChild, member} {
		s.containers[c.ID] = c
	}
	postgres.familyPorts, service.familyPorts = true, true
	for _, tc := range []struct {
		name   string
		target *dockerContainer
		peer   string
		want   bool
	}{
		{"the job reaches its child", postgres, job.IP, true},
		{"the job's other child reaches it", postgres, sibling.IP, true},
		{"another job on the default network", postgres, other.IP, false},
		{"another job's child on the default network", postgres, otherChild.IP, false},
		{"the job reaches its service on its own network", service, job.IP, true},
		{"a host container on the job's network", service, member.IP, true},
		{"another job at the service", service, other.IP, false},
	} {
		if _, got := s.relayAdmits(tc.target)(netip.MustParseAddr(tc.peer)); got != tc.want {
			t.Errorf("%s: admitted %v, want %v", tc.name, got, tc.want)
		}
	}
	// A port that is the machine's (the default policy: a trusted
	// devcontainer's compose child) keeps the machine's rule.
	postgres.familyPorts = false
	if _, got := s.relayAdmits(postgres)(netip.MustParseAddr(other.IP)); !got {
		t.Error("the machine's rule: a container on the target's network is not admitted")
	}
}

// A child's create names a fixed port another family holds at the default
// gateway, and who holds it: another job, whose relay refuses this job's
// clients, or a container of the machine's own socket, which keeps the
// machine's rule. Its own family's port, a picked port, a stopped holder and
// the default policy (its ports are the machine's) warn of nothing.
func TestFamilyPortWarningsNameWhoHoldsTheGatewayPort(t *testing.T) {
	old := defaultGateway
	defaultGateway = func() string { return "10.88.0.1" }
	t.Cleanup(func() { defaultGateway = old })
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	fixed := func(port string) dockerConfig {
		return dockerConfig{HostConfig: dockerHost{PortBindings: portMap{"5432/tcp": {{HostPort: port}}}}}
	}
	for _, policy := range []string{`{"dockerSocket":"any"}`, ""} {
		s := engineForPolicy(t, policy)
		add := func(c byte, createdBy string, cfg dockerConfig) *dockerContainer {
			k := &dockerContainer{dockerRecord: dockerRecord{ID: id(c), Phase: "running", CreatedBy: createdBy, Config: cfg}}
			s.containers[k.ID] = k
			return k
		}
		jobA, jobB := add('a', "", dockerConfig{}), add('c', "", dockerConfig{})
		other := add('d', jobB.ID, fixed("5432"))
		other.familyPorts, other.gatewayPorts = true, []uint16{5432}
		machine := add('e', "", fixed("6543"))
		machine.Ports = portMap{"5432/tcp": {{HostIP: "127.0.0.1", HostPort: "6543"}}}
		mine := add('f', jobA.ID, fixed("7654"))
		mine.familyPorts, mine.gatewayPorts = true, []uint16{7654}
		stopped := add('9', jobB.ID, fixed("8765"))
		stopped.Phase, stopped.familyPorts, stopped.gatewayPorts = "exited", true, []uint16{8765}
		rig := policy != ""
		for _, tc := range []struct {
			port, want string
		}{
			{"5432", "is another job's"},
			{"6543", "is a container's of the machine's own socket"},
			{"7654", ""},
			{"8765", ""},
			{"", ""},
		} {
			w := s.familyPortWarnings(add('b', jobA.ID, fixed(tc.port)))
			switch {
			case !rig || tc.want == "":
				if len(w) != 0 {
					t.Errorf("policy %q, port %q: warned %q", policy, tc.port, w)
				}
			case len(w) != 1 || !strings.Contains(w[0], "host port "+tc.port+" at 10.88.0.1 "+tc.want) || !strings.Contains(w[0], "127.0.0.1:"+tc.port):
				t.Errorf("port %s: warnings %q, want one that it %s", tc.port, w, tc.want)
			}
		}
	}
}

// The Mac-facing relay of the userspace relay mode listens on the guest NIC,
// which every container, BuildKit step and CI pod reaches: it serves the
// Mac's port broker alone, never a container (not even one that shares the
// target's network) or any other address of the machine's networks.
func TestMacFacingRelayAdmitsOnlyTheBroker(t *testing.T) {
	id := func(c byte) string { return strings.Repeat(string(c), 64) }
	named := &workerNetwork{ID: id('1'), Name: "job-net", Subnet: netip.MustParsePrefix("10.90.1.0/24")}
	target := &dockerContainer{IP: "10.90.1.2", dockerRecord: dockerRecord{ID: id('a'), Phase: "running", NetworkID: named.ID}}
	peer := &dockerContainer{IP: "10.90.1.3", dockerRecord: dockerRecord{ID: id('b'), Phase: "running", NetworkID: named.ID}}
	s := &dockerEngine{containers: map[string]*dockerContainer{target.ID: target, peer.ID: peer}, namedNetworks: map[string]*workerNetwork{named.ID: named}}
	old := macBroker
	t.Cleanup(func() { macBroker = old })
	for _, broker := range []string{"10.43.0.1", ""} {
		macBroker = func() netip.Addr { a, _ := netip.ParseAddr(broker); return a }
		admit := s.macFacingAdmits()
		for addr, want := range map[string]bool{
			"10.90.1.3":  false, // a container on the target's network
			"10.88.0.40": false, // a BuildKit step or CI pod on the default bridge
			"10.89.0.7":  false, // the private allocation bridge
			"10.90.1.99": false, // a named network's address that is no container's
			"10.43.0.1":  true,  // the broker
			"10.43.0.9":  broker == "",
		} {
			if got := admit(netip.MustParseAddr(addr)); got != want {
				t.Errorf("broker %q, peer %s: admitted %v, want %v", broker, addr, got, want)
			}
		}
	}
}

// A published port is relayed at the default gateway, where Testcontainers
// dials, whatever network its container is on, and at a named network's own.
func TestRelayGatewaysIncludeTheDefaultGateway(t *testing.T) {
	old := defaultGateway
	t.Cleanup(func() { defaultGateway = old })
	defaultGateway = func() string { return "10.88.0.1" }
	named := &workerNetwork{Subnet: netip.MustParsePrefix("10.90.4.0/24")}
	if got := relayGateways(named); !slices.Equal(got, []string{"10.88.0.1", "10.90.4.1"}) {
		t.Fatalf("named network: %v", got)
	}
	if got := relayGateways(nil); !slices.Equal(got, []string{"10.88.0.1"}) {
		t.Fatalf("default network: %v", got)
	}
	defaultGateway = func() string { return "" }
	if got := relayGateways(named); !slices.Equal(got, []string{"10.90.4.1"}) {
		t.Fatalf("no default bridge yet: %v", got)
	}
}
