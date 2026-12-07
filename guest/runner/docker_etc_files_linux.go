package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A container's /etc/hostname, /etc/hosts and, when its create names DNS
// options, /etc/resolv.conf are its own, as dockerd writes them: its
// hostname (--hostname, else the first 12 digits of its ID) in its UTS
// namespace and in /etc/hostname; /etc/hosts with localhost, its --add-host
// entries (host-gateway is its network's gateway, where the engine relays
// published ports), its --link aliases and its own address under its
// hostname; and --dns, --dns-search and --dns-option in resolv.conf. On a
// network with the engine's DNS (a user-defined bridge) --dns leaves the
// engine's resolver in place, as dockerd's embedded DNS stays at 127.0.0.11,
// but the engine resolves other names through the machine's resolvers, not
// the servers named. Each file is written at every start into the
// container's directory and bound read-only, in place of the pod's; a
// privileged container's are bound writable.

const dockerHostsHeader = "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\nfe00::\tip6-localnet\nff00::\tip6-mcastprefix\nff02::1\tip6-allnodes\nff02::2\tip6-allrouters\n"

// hostname is the name c's processes see: its --hostname, else the first
// 12 digits of its ID, as dockerd gives.
func (c *dockerContainer) hostname() string {
	if c.Config.Hostname != "" {
		return c.Config.Hostname
	}
	return c.ID[:min(12, len(c.ID))]
}

// dockerEtcFiles writes c's files for this start and answers their mounts;
// resolver is the resolv.conf the network gives ("" for the pod's own).
// Call without s.mu, after publish set c.IP.
func (s *dockerEngine) dockerEtcFiles(ctx context.Context, c *dockerContainer, podID, resolver string) ([]*cri.Mount, error) {
	s.mu.Lock()
	hosts, err := s.dockerHostsLocked(c)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	name := c.hostname()
	if err := s.node.setPodHostname(ctx, podID, name, c.Config.Domainname); err != nil {
		// The start goes on with the pod's name; the files still name c's.
		log.Printf("Docker container %s: set its hostname: %v", c.ID, err)
	}
	dir := c.dir()
	mounts := []*cri.Mount{}
	// A privileged container's are its own to change, as Docker's are: a
	// kind node rewrites its resolv.conf at boot. Each is its copy, never
	// the network's resolver file.
	writable := c.Config.HostConfig.Privileged
	for _, f := range []struct {
		name, target string
		data         []byte
	}{
		{"hostname", "/etc/hostname", []byte(name + "\n")},
		{"hosts", "/etc/hosts", hosts},
	} {
		path := filepath.Join(dir, f.name)
		if err := os.WriteFile(path, f.data, 0644); err != nil {
			return nil, err
		}
		mounts = append(mounts, &cri.Mount{HostPath: path, ContainerPath: f.target, Readonly: !writable})
	}
	h := c.Config.HostConfig
	if len(h.Dns) > 0 || len(h.DnsSearch) > 0 || len(h.DnsOptions) > 0 {
		base := resolver
		if base == "" {
			base = "/etc/resolv.conf"
		}
		original, err := os.ReadFile(base)
		if err != nil {
			return nil, err
		}
		// The engine's resolver answers the network's names: it stays.
		servers := h.Dns
		if resolver != "" {
			servers = nil
		}
		path := filepath.Join(dir, "resolv.conf")
		if err := os.WriteFile(path, dockerResolvConf(original, servers, h.DnsSearch, h.DnsOptions), 0644); err != nil {
			return nil, err
		}
		resolver = path
	}
	if resolver != "" && writable && filepath.Dir(resolver) != dir {
		original, err := os.ReadFile(resolver)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "resolv.conf")
		if err := os.WriteFile(path, original, 0644); err != nil {
			return nil, err
		}
		resolver = path
	}
	if resolver != "" {
		mounts = append(mounts, &cri.Mount{HostPath: resolver, ContainerPath: "/etc/resolv.conf", Readonly: !writable})
	}
	return mounts, nil
}

// dockerHostsLocked is c's /etc/hosts. Call with s.mu held.
func (s *dockerEngine) dockerHostsLocked(c *dockerContainer) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(dockerHostsHeader)
	for _, entry := range c.Config.HostConfig.ExtraHosts {
		name, address, _ := dockerExtraHost(entry)
		if address == "host-gateway" {
			address = s.hostGatewayLocked(c)
			if address == "" {
				continue
			}
		}
		fmt.Fprintf(&b, "%s\t%s\n", strings.Trim(address, "[]"), name)
	}
	for _, link := range c.Config.HostConfig.Links {
		target, alias, _ := strings.Cut(link, ":")
		target = strings.TrimPrefix(target, "/")
		alias = strings.TrimPrefix(alias[strings.LastIndex(alias, "/")+1:], "/")
		peer, err := s.findLinkTargetLocked(c, target)
		if err != nil {
			return nil, err
		}
		if peer == nil || peer.IP == "" {
			return nil, fail(409, fmt.Sprintf("Cannot link to a non running container: /%s AS /%s/%s", target, c.Name, alias))
		}
		names := []string{alias, peer.Name}
		if alias == "" || alias == peer.Name {
			names = names[1:]
		}
		fmt.Fprintf(&b, "%s\t%s\n", peer.IP, strings.Join(append(names, peer.hostname()), " "))
	}
	if c.IP != "" {
		name := c.hostname()
		if d := c.Config.Domainname; d != "" {
			name = name + "." + d + " " + name
		}
		fmt.Fprintf(&b, "%s\t%s\n", c.IP, name)
	}
	return b.Bytes(), nil
}

// findLinkTargetLocked is the container a --link names, as c's socket names
// containers (resolveContainerLocked); nil when there is none, an error when
// the key is an ID prefix of more than one.
func (s *dockerEngine) findLinkTargetLocked(c *dockerContainer, key string) (*dockerContainer, error) {
	peer, err := s.resolveContainerLocked(c.CreatedBy, key)
	var api apiError
	if errors.As(err, &api) && api.code == http.StatusNotFound {
		return nil, nil
	}
	return peer, err
}

// hostGatewayLocked is what host-gateway names for c: its network's
// gateway, where the engine relays published ports (relayGateways).
func (s *dockerEngine) hostGatewayLocked(c *dockerContainer) string {
	if n := s.namedNetworks[c.NetworkID]; n != nil && n.Subnet.IsValid() {
		return n.gateway().String()
	}
	return defaultGateway()
}

// dockerResolvConf is original with its nameservers replaced by servers
// (when any), and its search and options lines by those given (when any).
func dockerResolvConf(original []byte, servers, search, options []string) []byte {
	var out bytes.Buffer
	for line := range strings.SplitSeq(string(original), "\n") {
		field, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case field == "nameserver" && len(servers) > 0,
			(field == "search" || field == "domain") && len(search) > 0,
			field == "options" && len(options) > 0:
			continue
		case strings.TrimSpace(line) == "":
			continue
		}
		out.WriteString(line + "\n")
	}
	for _, server := range servers {
		out.WriteString("nameserver " + server + "\n")
	}
	if len(search) > 0 {
		out.WriteString("search " + strings.Join(search, " ") + "\n")
	}
	if len(options) > 0 {
		out.WriteString("options " + strings.Join(options, " ") + "\n")
	}
	return out.Bytes()
}

// setPodHostname names the pod's UTS namespace, which its one container
// shares: the engine enters it from a thread of its own and leaves it again
// (a thread that cannot leave is never reused).
func (n node) setPodHostname(ctx context.Context, podID, hostname, domainname string) error {
	ns, err := n.podNamespace(ctx, podID, "uts")
	if err != nil {
		return err
	}
	defer ns.Close()
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		own, err := os.Open("/proc/thread-self/ns/uts")
		if err != nil {
			runtime.UnlockOSThread()
			done <- err
			return
		}
		defer own.Close()
		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWUTS); err != nil {
			runtime.UnlockOSThread()
			done <- err
			return
		}
		err = unix.Sethostname([]byte(hostname))
		if err == nil && domainname != "" {
			err = unix.Setdomainname([]byte(domainname))
		}
		if back := unix.Setns(int(own.Fd()), unix.CLONE_NEWUTS); back != nil {
			// The thread stays in the pod's namespace: it ends with this
			// goroutine, locked.
			done <- errors.Join(err, back)
			return
		}
		runtime.UnlockOSThread()
		done <- err
	}()
	return <-done
}
