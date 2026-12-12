package main

import (
	"strings"
	"testing"
)

func TestRegistryReachProblem(t *testing.T) {
	for _, tc := range []struct {
		name, registry, line, want string
	}{
		{"refused at the Mac's loopback", "localhost:45501",
			`failed to do request: Head "https://localhost:45501/v2/app/blobs/sha256:synthetic": dial tcp 127.0.0.1:45501: connect: connection refused`,
			"the registry refused the connection: " + loopbackRegistryReason},
		{"refused elsewhere", "registry.test:5443",
			`failed to do request: Head "https://registry.test:5443/v2/app/blobs/sha256:synthetic": dial tcp 10.0.0.9:5443: connect: connection refused`,
			"the registry refused the connection"},
		{"a container's own address", "10.88.0.7:5000",
			`failed to do request: Head "https://10.88.0.7:5000/v2/": dial tcp 10.88.0.7:5000: connect: no route to host`,
			"the engine has no route to the registry"},
		{"unresolved", "registry.invalid", `Get "https://registry.invalid/v2/": dial tcp: lookup registry.invalid on 10.42.0.1:53: no such host`,
			"the registry's host name does not resolve on the engine"},
		{"timeout", "registry.test", `Get "https://registry.test/v2/": dial tcp 192.0.2.1:443: i/o timeout`,
			"the registry did not answer in time"},
		{"plain HTTP at 127.0.0.1", "127.0.0.1:5000", `Get "https://127.0.0.1:5000/v2/": http: server gave HTTP response to HTTPS client`,
			"the registry answered plain HTTP; the engine reaches registries over HTTPS: " + loopbackRegistryReason},
		{"untrusted certificate at ::1", "[::1]:5443", `Get "https://[::1]:5443/v2/": tls: failed to verify certificate: x509: certificate signed by unknown authority`,
			"the engine does not trust the registry's TLS certificate: " + loopbackRegistryReason},
		{"anything else keeps the caller's message", "localhost:5000", "upload error: synthetic secret: 500 Internal Server Error", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := registryReachProblem(tc.registry, tc.line)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, leak := range []string{"synthetic", "https://", "/v2/"} {
				if strings.Contains(got, leak) {
					t.Fatalf("message repeats %q of the error: %q", leak, got)
				}
			}
		})
	}
}

func TestRegistryOnLoopback(t *testing.T) {
	for registry, want := range map[string]bool{
		"localhost": true, "localhost:5000": true, "LOCALHOST:5000": true, "registry.localhost:5000": true,
		"127.0.0.1:5000": true, "127.1.2.3": true, "[::1]:5443": true, "::1": true,
		"ghcr.io": false, "10.42.0.1:5000": false, "notlocalhost:5000": false, "192.168.1.10:5000": false,
	} {
		if got := registryOnLoopback(registry); got != want {
			t.Errorf("registryOnLoopback(%q) = %v, want %v", registry, got, want)
		}
	}
}
