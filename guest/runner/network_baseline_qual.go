package main

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// NetworkEngineModeRow declares truthful protocol, direct-IP, host-only, and isolation capabilities.
type NetworkEngineModeRow struct {
	Engine              string `json:"engine"`
	Mode                string `json:"mode"` // "bridge-nat", "host-only", "isolated-internal", "vmnet-shared"
	OutboundTCP         bool   `json:"outboundTCP"`
	OutboundUDP         bool   `json:"outboundUDP"`
	DNSResolver         bool   `json:"dnsResolver"`
	IPv4Supported       bool   `json:"ipv4Supported"`
	IPv6Supported       bool   `json:"ipv6Supported"`
	DirectIPReachable   bool   `json:"directIPReachable"`
	HostOnlyReachable   bool   `json:"hostOnlyReachable"`
	CrossContainerIsol  bool   `json:"crossContainerIsolated"`
	IPv6DisclosureNotes string `json:"ipv6DisclosureNotes,omitempty"`
}

// DefaultNetworkBaselineMatrix returns Micropod's truthful engine/mode network support matrix.
func DefaultNetworkBaselineMatrix() []NetworkEngineModeRow {
	return []NetworkEngineModeRow{
		{Engine: "hvf", Mode: "bridge-nat", OutboundTCP: true, OutboundUDP: true, DNSResolver: true, IPv4Supported: true, IPv6Supported: false, DirectIPReachable: false, HostOnlyReachable: true, CrossContainerIsol: false, IPv6DisclosureNotes: "HVF guest bridge is IPv4-only by design; IPv6 explicitly unsupported"},
		{Engine: "hvf", Mode: "host-only", OutboundTCP: false, OutboundUDP: false, DNSResolver: true, IPv4Supported: true, IPv6Supported: false, DirectIPReachable: false, HostOnlyReachable: true, CrossContainerIsol: false, IPv6DisclosureNotes: "host-only loopback/gateway reachability without WAN NAT"},
		{Engine: "hvf", Mode: "isolated-internal", OutboundTCP: false, OutboundUDP: false, DNSResolver: true, IPv4Supported: true, IPv6Supported: false, DirectIPReachable: false, HostOnlyReachable: false, CrossContainerIsol: true, IPv6DisclosureNotes: "internal container network blocks WAN and host access"},
		{Engine: "apple-vmnet", Mode: "vmnet-shared", OutboundTCP: true, OutboundUDP: true, DNSResolver: true, IPv4Supported: true, IPv6Supported: true, DirectIPReachable: true, HostOnlyReachable: true, CrossContainerIsol: true, IPv6DisclosureNotes: "macOS vmnet shared mode supports IPv4 and link/ULA IPv6"},
	}
}

// SplitDNSRule routes queries for a domain suffix to a VPN or corporate upstream resolver.
type SplitDNSRule struct {
	DomainSuffix string   `json:"domainSuffix"` // e.g. "corp.internal"
	Nameservers  []string `json:"nameservers"`
}

// ResolverTransitionSnapshot captures the active guest resolver routing after VPN/sleep/MTU events.
type ResolverTransitionSnapshot struct {
	Generation         uint64         `json:"generation"`
	DefaultNameservers []string       `json:"defaultNameservers"`
	SplitRules         []SplitDNSRule `json:"splitRules"`
	EffectiveMTU       int            `json:"effectiveMTU"`
	CacheFlushes       uint64         `json:"cacheFlushes"`
	SleepWakeCount     uint64         `json:"sleepWakeCount"`
	RestartCount       uint64         `json:"restartCount"`
}

// NetworkBaselineController manages split-DNS transitions, MTU updates, sleep/wake recovery,
// host-subnet collision avoidance, and ambiguous teardown resource quarantine.
type NetworkBaselineController struct {
	mu                 sync.Mutex
	generation         uint64
	defaultNameservers []string
	splitRules         []SplitDNSRule
	effectiveMTU       int
	negativeCache      map[string]time.Time
	cacheFlushes       uint64
	sleepWakeCount     uint64
	restartCount       uint64

	hostSubnets  []netip.Prefix
	candidateNet []netip.Prefix
	allocated    map[netip.Prefix]string // prefix -> networkID
	quarantined  map[netip.Prefix]string // prefix -> reason (unconfirmed teardown)
}

// NewNetworkBaselineController initializes subnet pools, resolver defaults, and MTU state.
func NewNetworkBaselineController(defaultNS []string, hostActiveSubnets []netip.Prefix) *NetworkBaselineController {
	cands := make([]netip.Prefix, 0, 16)
	for octet := 88; octet < 104; octet++ {
		cands = append(cands, netip.MustParsePrefix(fmt.Sprintf("10.%d.0.0/24", octet)))
	}
	return &NetworkBaselineController{
		generation:         1,
		defaultNameservers: slices.Clone(defaultNS),
		effectiveMTU:       1500,
		negativeCache:      make(map[string]time.Time),
		hostSubnets:        slices.Clone(hostActiveSubnets),
		candidateNet:       cands,
		allocated:          make(map[netip.Prefix]string),
		quarantined:        make(map[netip.Prefix]string),
	}
}

// RecordNegativeDNS caches a temporary NXDOMAIN entry (flushed on VPN/split-DNS or wake transitions).
func (c *NetworkBaselineController) RecordNegativeDNS(qname string) {
	c.mu.Lock()
	c.negativeCache[strings.ToLower(strings.TrimSuffix(qname, "."))] = time.Now()
	c.mu.Unlock()
}

// NegativeCacheLen reports current cached negative DNS entries.
func (c *NetworkBaselineController) NegativeCacheLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.negativeCache)
}

// ApplySplitDNSTransition updates VPN/split-DNS routing, flushes stale negative entries, and bumps generation.
func (c *NetworkBaselineController) ApplySplitDNSTransition(defaultNS []string, rules []SplitDNSRule) ResolverTransitionSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(defaultNS) > 0 {
		c.defaultNameservers = slices.Clone(defaultNS)
	}
	c.splitRules = slices.Clone(rules)
	clear(c.negativeCache)
	c.cacheFlushes++
	c.generation++
	return c.snapshotLocked()
}

// ResolveNameservers selects the authoritative upstream resolver for qname (local suffix -> split -> default).
func (c *NetworkBaselineController) ResolveNameservers(qname string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	norm := strings.ToLower(strings.TrimSuffix(qname, "."))
	if norm == "micropod.test" || strings.HasSuffix(norm, ".micropod.test") {
		return []string{"127.0.0.1:5354"}
	}
	bestLen := -1
	var matched []string
	for _, rule := range c.splitRules {
		suf := strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(rule.DomainSuffix, "."), "."))
		if norm == suf || strings.HasSuffix(norm, "."+suf) {
			if len(suf) > bestLen {
				bestLen = len(suf)
				matched = rule.Nameservers
			}
		}
	}
	if len(matched) > 0 {
		return slices.Clone(matched)
	}
	return slices.Clone(c.defaultNameservers)
}

// UpdateHostMTU adapts guest interface MTU cleanly (clamped to [1280, 1500]) for VPN tunnels.
func (c *NetworkBaselineController) UpdateHostMTU(hostMTU int) (int, error) {
	if hostMTU < 576 || hostMTU > 9216 {
		return 0, fmt.Errorf("invalid host MTU %d", hostMTU)
	}
	clamped := hostMTU
	if clamped > 1500 {
		clamped = 1500
	}
	if clamped < 1280 {
		clamped = 1280
	}
	c.mu.Lock()
	c.effectiveMTU = clamped
	c.generation++
	c.mu.Unlock()
	return clamped, nil
}

// HandleSleepWake flushes stale negative resolver cache and increments generation/wake metrics.
func (c *NetworkBaselineController) HandleSleepWake() ResolverTransitionSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.negativeCache)
	c.cacheFlushes++
	c.sleepWakeCount++
	c.generation++
	return c.snapshotLocked()
}

// RecoverAfterRestart preserves quarantined subnets (never reusing unconfirmed teardowns!)
// while resetting resolver caches and bumping generation.
func (c *NetworkBaselineController) RecoverAfterRestart() ResolverTransitionSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.negativeCache)
	c.cacheFlushes++
	c.restartCount++
	c.generation++
	return c.snapshotLocked()
}

// UpdateHostSubnets records active host/VPN subnets to avoid collisions on new allocations.
func (c *NetworkBaselineController) UpdateHostSubnets(subnets []netip.Prefix) {
	c.mu.Lock()
	c.hostSubnets = slices.Clone(subnets)
	c.mu.Unlock()
}

// AllocateSubnet allocates a non-overlapping subnet avoiding host/VPN subnets, active networks,
// AND any subnet in ambiguous-teardown quarantine!
func (c *NetworkBaselineController) AllocateSubnet(networkID string) (netip.Prefix, error) {
	if strings.TrimSpace(networkID) == "" {
		return netip.Prefix{}, errors.New("networkID is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cand := range c.candidateNet {
		if _, inUse := c.allocated[cand]; inUse {
			continue
		}
		if _, quar := c.quarantined[cand]; quar {
			continue
		}
		collides := false
		for _, host := range c.hostSubnets {
			if cand.Overlaps(host) {
				collides = true
				break
			}
		}
		if collides {
			continue
		}
		c.allocated[cand] = networkID
		return cand, nil
	}
	return netip.Prefix{}, errors.New("no collision-free unquarantined subnet available")
}

// ReleaseSubnet releases a subnet whose teardown completed cleanly, making it eligible for reuse.
func (c *NetworkBaselineController) ReleaseSubnet(prefix netip.Prefix) {
	c.mu.Lock()
	delete(c.allocated, prefix)
	c.mu.Unlock()
}

// MarkTeardownAmbiguous quarantines a subnet whose cleanup outcome is unconfirmed so repeated
// allocations CANNOT reuse it until explicit reconciliation succeeds.
func (c *NetworkBaselineController) MarkTeardownAmbiguous(prefix netip.Prefix, reason string) {
	c.mu.Lock()
	delete(c.allocated, prefix)
	c.quarantined[prefix] = reason
	c.mu.Unlock()
}

// ConfirmTeardownReconciled lifts quarantine only after kernel/runtime cleanup is verified.
func (c *NetworkBaselineController) ConfirmTeardownReconciled(prefix netip.Prefix) {
	c.mu.Lock()
	delete(c.quarantined, prefix)
	c.mu.Unlock()
}

// QuarantinedCount returns how many subnets remain quarantined awaiting cleanup confirmation.
func (c *NetworkBaselineController) QuarantinedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.quarantined)
}

func (c *NetworkBaselineController) snapshotLocked() ResolverTransitionSnapshot {
	return ResolverTransitionSnapshot{
		Generation:         c.generation,
		DefaultNameservers: slices.Clone(c.defaultNameservers),
		SplitRules:         slices.Clone(c.splitRules),
		EffectiveMTU:       c.effectiveMTU,
		CacheFlushes:       c.cacheFlushes,
		SleepWakeCount:     c.sleepWakeCount,
		RestartCount:       c.restartCount,
	}
}

// NetworkBenchmarkSample preserves both successful and raw failed attempts (never filtered out).
type NetworkBenchmarkSample struct {
	Attempt   int     `json:"attempt"`
	Succeeded bool    `json:"succeeded"`
	LatencyMs float64 `json:"latencyMs"`
	RawError  string  `json:"rawError,omitempty"`
}

// NetworkBenchmarkReceipt retains full environment metadata and raw failures alongside metrics.
type NetworkBenchmarkReceipt struct {
	Engine        string                   `json:"engine"`
	Mode          string                   `json:"mode"`
	KernelVersion string                   `json:"kernelVersion"`
	MTU           int                      `json:"mtu"`
	Samples       []NetworkBenchmarkSample `json:"samples"`
	FailureCount  int                      `json:"failureCount"`
}

// PacketPathProposalDecision evaluates whether a replacement packet path justifies its maintenance cost.
type PacketPathProposalDecision struct {
	BaselineName     string  `json:"baselineName"`
	ProposalName     string  `json:"proposalName"`
	GainRatio        float64 `json:"gainRatio"`
	BaselineFailures int     `json:"baselineFailures"`
	ProposalFailures int     `json:"proposalFailures"`
	Approved         bool    `json:"approved"`
	Reason           string  `json:"reason"`
}

// EvaluatePacketPathProposal enforces that any replacement packet path supplies a matched baseline
// and beats it by at least minGainRatio without introducing raw failures.
func EvaluatePacketPathProposal(
	baseline, proposal NetworkBenchmarkReceipt,
	baselineMetric, proposalMetric float64,
	minGainRatio float64,
) (PacketPathProposalDecision, error) {
	if baseline.Engine == "" || proposal.Engine == "" || baseline.MTU != proposal.MTU {
		return PacketPathProposalDecision{}, errors.New("packet-path comparison requires matched engine metadata and MTU")
	}
	if len(baseline.Samples) == 0 || len(proposal.Samples) == 0 {
		return PacketPathProposalDecision{}, errors.New("raw samples required for both baseline and proposal")
	}
	gain := 0.0
	if baselineMetric > 0 {
		gain = (proposalMetric - baselineMetric) / baselineMetric
	}
	dec := PacketPathProposalDecision{
		BaselineName:     baseline.Engine + "/" + baseline.Mode,
		ProposalName:     proposal.Engine + "/" + proposal.Mode,
		GainRatio:        gain,
		BaselineFailures: baseline.FailureCount,
		ProposalFailures: proposal.FailureCount,
	}
	if proposal.FailureCount > baseline.FailureCount {
		dec.Reason = fmt.Sprintf("proposal introduced %d raw failures vs baseline %d", proposal.FailureCount, baseline.FailureCount)
		return dec, nil
	}
	if gain < minGainRatio {
		dec.Reason = fmt.Sprintf("measured gain %.1f%% below required %.1f%% threshold; retain existing packet path", gain*100, minGainRatio*100)
		return dec, nil
	}
	dec.Approved = true
	dec.Reason = fmt.Sprintf("measured gain %.1f%% meets %.1f%% threshold with zero added failures", gain*100, minGainRatio*100)
	return dec, nil
}
