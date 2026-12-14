package main

import (
	"net/netip"
	"slices"
	"testing"
)

func TestNetworkBaselineMatrixSplitDNSSleepWakeAndMTU(t *testing.T) {
	matrix := DefaultNetworkBaselineMatrix()
	if len(matrix) != 4 {
		t.Fatalf("matrix rows = %d, want 4", len(matrix))
	}
	// Verify HVF bridge truthfully declares IPv4 supported and IPv6 unsupported.
	hvfBridge := matrix[0]
	if !hvfBridge.OutboundTCP || !hvfBridge.OutboundUDP || !hvfBridge.DNSResolver || !hvfBridge.IPv4Supported || hvfBridge.IPv6Supported {
		t.Fatalf("unexpected HVF bridge capabilities: %+v", hvfBridge)
	}

	ctrl := NewNetworkBaselineController(
		[]string{"1.1.1.1:53"},
		[]netip.Prefix{netip.MustParsePrefix("10.88.0.0/24")}, // simulate host/VPN collision on 10.88.0.0/24!
	)

	// Record negative DNS cache entry, then apply VPN split-DNS transition.
	ctrl.RecordNegativeDNS("git.corp.internal")
	if ctrl.NegativeCacheLen() != 1 {
		t.Fatalf("negative cache = %d, want 1", ctrl.NegativeCacheLen())
	}
	snap := ctrl.ApplySplitDNSTransition(
		[]string{"8.8.8.8:53"},
		[]SplitDNSRule{{DomainSuffix: "corp.internal", Nameservers: []string{"10.200.0.2:53"}}},
	)
	if ctrl.NegativeCacheLen() != 0 || snap.CacheFlushes != 1 {
		t.Fatalf("split-DNS transition failed to flush negative cache: %+v", snap)
	}
	if ns := ctrl.ResolveNameservers("api.corp.internal"); !slices.Equal(ns, []string{"10.200.0.2:53"}) {
		t.Fatalf("split-DNS lookup = %v, want VPN resolver", ns)
	}
	if ns := ctrl.ResolveNameservers("web.micropod.test"); !slices.Equal(ns, []string{"127.0.0.1:5354"}) {
		t.Fatalf("local domain lookup hijacked by VPN: %v", ns)
	}
	if ns := ctrl.ResolveNameservers("registry-1.docker.io"); !slices.Equal(ns, []string{"8.8.8.8:53"}) {
		t.Fatalf("default lookup = %v, want 8.8.8.8:53", ns)
	}

	// MTU clamping for WireGuard/VPN tunnel (1380) and low-MTU floor (1280).
	if mtu, err := ctrl.UpdateHostMTU(1380); err != nil || mtu != 1380 {
		t.Fatalf("UpdateHostMTU(1380) = %d, %v", mtu, err)
	}
	if mtu, err := ctrl.UpdateHostMTU(1200); err != nil || mtu != 1280 {
		t.Fatalf("UpdateHostMTU(1200) = %d, %v (want floor 1280)", mtu, err)
	}

	// Sleep/wake flushes negative cache and increments wake counter.
	ctrl.RecordNegativeDNS("transient.example.com")
	wakeSnap := ctrl.HandleSleepWake()
	if ctrl.NegativeCacheLen() != 0 || wakeSnap.SleepWakeCount != 1 {
		t.Fatalf("HandleSleepWake: %+v", wakeSnap)
	}
}

func TestNetworkBaselineSubnetCollisionAmbiguousTeardownAndPacketPathGate(t *testing.T) {
	// 10.88.0.0/24 is already used on the host/VPN -> must skip to 10.89.0.0/24!
	ctrl := NewNetworkBaselineController(
		[]string{"1.1.1.1:53"},
		[]netip.Prefix{netip.MustParsePrefix("10.88.0.0/24")},
	)
	p1, err := ctrl.AllocateSubnet("net-1")
	if err != nil || p1 != netip.MustParsePrefix("10.89.0.0/24") {
		t.Fatalf("AllocateSubnet with host collision: got %v err=%v, want 10.89.0.0/24", p1, err)
	}

	// Ambiguous teardown quarantines 10.89.0.0/24 -> next allocation MUST NOT reuse it even after restart!
	ctrl.MarkTeardownAmbiguous(p1, "netns delete timed out")
	ctrl.RecoverAfterRestart()
	if ctrl.QuarantinedCount() != 1 {
		t.Fatalf("quarantined count lost across restart: %d", ctrl.QuarantinedCount())
	}
	p2, err := ctrl.AllocateSubnet("net-2")
	if err != nil || p2 == p1 {
		t.Fatalf("reused quarantined subnet %v -> %v (err=%v)", p1, p2, err)
	}

	// After teardown reconciliation confirms cleanup, subnet becomes eligible again.
	ctrl.ConfirmTeardownReconciled(p1)
	if ctrl.QuarantinedCount() != 0 {
		t.Fatalf("quarantine not lifted: %d", ctrl.QuarantinedCount())
	}
	ctrl.ReleaseSubnet(p2)
	p3, err := ctrl.AllocateSubnet("net-3")
	if err != nil || p3 != p1 {
		t.Fatalf("reconciled subnet not reusable: got %v want %v (err=%v)", p3, p1, err)
	}

	// Packet path replacement ADR gate retains raw failures and rejects unproven replacements.
	baseReceipt := NetworkBenchmarkReceipt{
		Engine: "hvf", Mode: "bridge-nat", KernelVersion: "6.12.28", MTU: 1500,
		Samples: []NetworkBenchmarkSample{{Attempt: 1, Succeeded: true, LatencyMs: 1.2}},
	}
	weakProposal := NetworkBenchmarkReceipt{
		Engine: "hvf-alt", Mode: "userspace-pkt", KernelVersion: "6.12.28", MTU: 1500,
		Samples:      []NetworkBenchmarkSample{{Attempt: 1, Succeeded: true, LatencyMs: 1.15}, {Attempt: 2, Succeeded: false, RawError: "timeout"}},
		FailureCount: 1,
	}
	dec, err := EvaluatePacketPathProposal(baseReceipt, weakProposal, 10.0, 10.4, 0.15)
	if err != nil || dec.Approved {
		t.Fatalf("unproven/failing packet path proposal approved: %+v err=%v", dec, err)
	}
}
