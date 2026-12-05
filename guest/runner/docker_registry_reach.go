package main

import (
	"net"
	"net/netip"
	"strings"
)

// loopbackRegistryReason is what is true of every connection the engine
// fails to make to a registry named by a loopback address: the engine's
// localhost is its own Linux machine, not the Mac. A registry container
// published on the Mac's loopback (Docker's local-registry example) is out of
// reach of push, pull, login and a build's push alike, whatever the port.
const loopbackRegistryReason = "localhost is the engine's own Linux machine, not this Mac, so a registry published on the Mac's loopback (docker run -p 5000:5000 registry:2) is out of its reach; push to a registry outside the machine, or build with --load"

// registryReachProblem says, in words safe to send a Docker client, why the
// engine's own connection to registry failed: refused, unroutable, a name
// that does not resolve, no answer in time, or an HTTP/TLS mismatch. It reads
// only the class of the error in line, the first line of what containerd or
// Go's HTTP client said, and never repeats line itself: no URL, response body
// or credential reaches the client. It returns "" for any other error, so the
// caller keeps its own generic message there.
func registryReachProblem(registry, line string) string {
	var problem string
	switch {
	case strings.Contains(line, "connect: connection refused"):
		problem = "the registry refused the connection"
	case strings.Contains(line, "connect: no route to host"), strings.Contains(line, "connect: network is unreachable"):
		problem = "the engine has no route to the registry"
	case strings.Contains(line, "no such host"), strings.Contains(line, "server misbehaving"):
		problem = "the registry's host name does not resolve on the engine"
	case strings.Contains(line, "i/o timeout"):
		problem = "the registry did not answer in time"
	case strings.Contains(line, "server gave HTTP response to HTTPS client"):
		problem = "the registry answered plain HTTP; the engine reaches registries over HTTPS"
	case strings.Contains(line, "x509: "), strings.Contains(line, "tls: failed to verify certificate"):
		problem = "the engine does not trust the registry's TLS certificate"
	default:
		return ""
	}
	if registryOnLoopback(registry) {
		return problem + ": " + loopbackRegistryReason
	}
	return problem
}

// registryOnLoopback reports whether a registry host[:port] names a loopback
// address: localhost (or a name under .localhost), 127.0.0.0/8 or ::1.
func registryOnLoopback(registry string) bool {
	host := registry
	if h, _, err := net.SplitHostPort(registry); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
