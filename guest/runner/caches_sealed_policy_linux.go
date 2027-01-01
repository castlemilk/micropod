package main

import (
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/distribution/reference"
)

// The sealed rig-wide Go build store (sealed L0 gobuild, caches_sealed_linux.go)
// as the machine policy names it: cache.sealedGo in machine.json, rendered by
// the host into cache-policy.json. Absent, or mode off, nothing of it runs
// and every view is what it was before it existed (apart from the trim stamp,
// cache.goViewTrimStamp, which is its own switch).
//
//	"sealedGo": {
//	  "mode": "std",                     // off | std | modules
//	  "toolchains": ["docker.io/library/golang@sha256:<64 hex>"],
//	  "configs": ["cgo1", "cgo0", "notrimpath"],
//	  "maxBytes": 8589934592, "scopeQuotaBytes": 2147483648,
//	  "seedCPUs": 4, "seedIdleBusyCPUs": 4, "seedFreezeBusyCPUs": 8,
//	  "seedsPerHour": 6, "seedsPerScopeHour": 2
//	}
//
// A value the engine does not know fails the whole policy closed
// (failClosedCachePolicy), as the other host-owned keys do; a key it does not
// know is ignored, so a newer host's setting does not stop an older engine.

const (
	sealedModeOff     = "off"
	sealedModeStd     = "std"
	sealedModeModules = "modules"
)

// The standard library builds a std batch compiles (sealedConfigs). Each is
// one batch of about 31 CPU-s and 158 MB measured on the rig's golang:1
// (race 57 CPU-s, 326 MB, so opt-in only).
const (
	// CGO_ENABLED=1, GOFLAGS=-trimpath: what the engine gives a job that
	// gets the Go build cache attached.
	sealedConfigCgo1 = "cgo1"
	// CGO_ENABLED=0, -trimpath.
	sealedConfigCgo0 = "cgo0"
	// CGO_ENABLED=1 without -trimpath: a job whose script replaces GOFLAGS
	// misses every standard package of a trimpath seed (229 compiles and
	// 219 vet runs measured); this batch gives it 0 and 0.
	sealedConfigNoTrimpath = "notrimpath"
	// CGO_ENABLED=1, -trimpath -race.
	sealedConfigRace = "race"
)

var sealedKnownConfigs = []string{sealedConfigCgo1, sealedConfigCgo0, sealedConfigNoTrimpath, sealedConfigRace}

var sealedDefaultConfigs = []string{sealedConfigCgo1, sealedConfigCgo0, sealedConfigNoTrimpath}

// Defaults of the limits the policy may set (sealedGoPolicy).
const (
	sealedDefaultMaxBytes          = 8 << 30
	sealedDefaultScopeQuotaBytes   = 2 << 30
	sealedDefaultSeedCPUs          = 4
	sealedDefaultSeedIdleBusyCPUs  = 4
	sealedDefaultSeedFreezeBusy    = 8
	sealedDefaultSeedsPerHour      = 6
	sealedDefaultSeedsPerScopeHour = 2
	sealedMaxToolchains            = 4
)

type sealedGoPolicy struct {
	Mode               string   `json:"mode"`
	Toolchains         []string `json:"toolchains,omitempty"`
	Configs            []string `json:"configs,omitempty"`
	MaxBytes           uint64   `json:"maxBytes,omitempty"`
	ScopeQuotaBytes    uint64   `json:"scopeQuotaBytes,omitempty"`
	SeedCPUs           int      `json:"seedCPUs,omitempty"`
	SeedIdleBusyCPUs   int      `json:"seedIdleBusyCPUs,omitempty"`
	SeedFreezeBusyCPUs int      `json:"seedFreezeBusyCPUs,omitempty"`
	SeedsPerHour       int      `json:"seedsPerHour,omitempty"`
	SeedsPerScopeHour  int      `json:"seedsPerScopeHour,omitempty"`
}

// parseSealedGoPolicy validates cache.sealedGo. Every value it accepts is
// one the host's validation accepts (HVFMachineCachePolicy.SealedGo).
func parseSealedGoPolicy(raw json.RawMessage) (*sealedGoPolicy, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	var p sealedGoPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("sealedGo: %w", err)
	}
	switch p.Mode {
	case "", sealedModeOff:
		p.Mode = sealedModeOff
	case sealedModeStd, sealedModeModules:
	default:
		return nil, fmt.Errorf("unknown sealedGo mode %q (expected off, std or modules)", p.Mode)
	}
	if len(p.Toolchains) > sealedMaxToolchains {
		return nil, fmt.Errorf("sealedGo names %d toolchains (at most %d)", len(p.Toolchains), sealedMaxToolchains)
	}
	seen := map[string]bool{}
	for i, ref := range p.Toolchains {
		canonical, err := sealedToolchainRef(ref)
		if err != nil {
			return nil, err
		}
		if seen[canonical] {
			return nil, fmt.Errorf("sealedGo toolchain %q is named twice", ref)
		}
		seen[canonical] = true
		p.Toolchains[i] = canonical
	}
	for _, c := range p.Configs {
		if !slices.Contains(sealedKnownConfigs, c) {
			return nil, fmt.Errorf("unknown sealedGo config %q (expected %s)", c, strings.Join(sealedKnownConfigs, ", "))
		}
	}
	bounded := func(name string, v, low, high int) error {
		if v != 0 && (v < low || v > high) {
			return fmt.Errorf("sealedGo %s %d is outside %d..%d", name, v, low, high)
		}
		return nil
	}
	for _, b := range []struct {
		name      string
		v         int
		low, high int
	}{
		{"seedCPUs", p.SeedCPUs, 1, 64},
		{"seedIdleBusyCPUs", p.SeedIdleBusyCPUs, 1, 1024},
		{"seedFreezeBusyCPUs", p.SeedFreezeBusyCPUs, 1, 1024},
		{"seedsPerHour", p.SeedsPerHour, 1, 1000},
		{"seedsPerScopeHour", p.SeedsPerScopeHour, 1, 1000},
	} {
		if err := bounded(b.name, b.v, b.low, b.high); err != nil {
			return nil, err
		}
	}
	if p.MaxBytes != 0 && p.MaxBytes < 1<<30 {
		return nil, fmt.Errorf("sealedGo maxBytes %d is below 1 GiB", p.MaxBytes)
	}
	return &p, nil
}

// sealedToolchainRef accepts an image named by its digest only
// (repository@sha256:<64 hex>) and returns its normalized form. A tag can be
// moved by anyone who can tag an image on the machine's shared image store;
// a digest cannot.
func sealedToolchainRef(ref string) (string, error) {
	if !immutableImage.MatchString(ref) {
		return "", fmt.Errorf("sealedGo toolchain %q must be an image named by its sha256 digest (repository@sha256:...)", ref)
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", fmt.Errorf("sealedGo toolchain %q: %w", ref, err)
	}
	canonical, ok := named.(reference.Canonical)
	if !ok || canonical.Digest().Algorithm() != "sha256" {
		return "", fmt.Errorf("sealedGo toolchain %q must be named by its sha256 digest", ref)
	}
	if _, tagged := named.(reference.Tagged); tagged {
		return "", fmt.Errorf("sealedGo toolchain %q names a tag as well as a digest", ref)
	}
	return reference.TrimNamed(canonical).String() + "@" + canonical.Digest().String(), nil
}

// sealedMode is the policy's mode: sealedModeOff unless it names std or
// modules and at least one toolchain.
func (p cachePolicy) sealedMode() string {
	if p.SealedGo == nil || len(p.SealedGo.Toolchains) == 0 {
		return sealedModeOff
	}
	return p.SealedGo.Mode
}

// sealedSettings is cache.sealedGo with every limit at its effective value.
type sealedSettings struct {
	mode              string
	toolchains        []string
	configs           []string
	configsExplicit   bool
	maxBytes          uint64
	scopeQuotaBytes   uint64
	seedCPUs          int
	idleBusyCPUs      int
	freezeBusyCPUs    int
	seedsPerHour      int
	seedsPerScopeHour int
	// modulesWhyNot says why mode modules runs as std on this policy ("" when
	// it does not): the seeder downloads third-party source only from the
	// rig's dependency proxy, and the proxy holds what untrusted jobs fetch
	// only when they are sent to it (proxyUntrusted).
	modulesWhyNot string
}

const (
	harvestNoGoProxy         = "no-go-proxy"
	harvestProxyUntrustedOff = "proxy-untrusted-off"
)

func sealedDefaultIdleBusyCPUsFor(cpus int) int {
	return max(sealedDefaultSeedIdleBusyCPUs, cpus/2)
}

func sealedDefaultFreezeBusyCPUsFor(cpus int) int {
	return max(sealedDefaultSeedFreezeBusy, cpus*3/4)
}

func (p cachePolicy) sealed() sealedSettings {
	cpus := max(1, runtime.NumCPU())
	s := sealedSettings{
		mode: p.sealedMode(), configs: sealedDefaultConfigs, maxBytes: sealedDefaultMaxBytes,
		scopeQuotaBytes: sealedDefaultScopeQuotaBytes, seedCPUs: min(sealedDefaultSeedCPUs, max(1, cpus/2)),
		idleBusyCPUs: sealedDefaultIdleBusyCPUsFor(cpus), freezeBusyCPUs: sealedDefaultFreezeBusyCPUsFor(cpus),
		seedsPerHour: sealedDefaultSeedsPerHour, seedsPerScopeHour: sealedDefaultSeedsPerScopeHour,
	}
	g := p.SealedGo
	if g == nil {
		return s
	}
	s.toolchains = g.Toolchains
	if len(g.Configs) > 0 {
		s.configs = g.Configs
		s.configsExplicit = true
	}
	if g.MaxBytes > 0 {
		s.maxBytes = g.MaxBytes
	}
	if g.ScopeQuotaBytes > 0 {
		s.scopeQuotaBytes = g.ScopeQuotaBytes
	}
	if g.SeedCPUs > 0 {
		s.seedCPUs = g.SeedCPUs
	}
	if g.SeedIdleBusyCPUs > 0 {
		s.idleBusyCPUs = g.SeedIdleBusyCPUs
	}
	if g.SeedFreezeBusyCPUs > 0 {
		s.freezeBusyCPUs = g.SeedFreezeBusyCPUs
	}
	if g.SeedsPerHour > 0 {
		s.seedsPerHour = g.SeedsPerHour
	}
	if g.SeedsPerScopeHour > 0 {
		s.seedsPerScopeHour = g.SeedsPerScopeHour
	}
	if s.mode == sealedModeModules {
		switch {
		case firstProxyURL(p.GoProxy) == "":
			s.modulesWhyNot = harvestNoGoProxy
		case !p.ProxyUntrusted:
			s.modulesWhyNot = harvestProxyUntrustedOff
		}
	}
	return s
}

// cacheViewSettings is what a start's copy-on-write views take from the
// policy in force at that start (cachePlan.views, set by applyCurrentRules):
// a plan made at create replays its stores, but a view's lowers and its trim
// stamp follow the policy as it is now, so turning the sealed store off
// stops new views from taking it within the policy's 2 s re-read.
type cacheViewSettings struct {
	// trimStamp: a gobuild view's private upper gets a fresh trim.txt, so Go
	// does not scan and white out an aged store in every view.
	trimStamp bool
	// sealed: gobuild views take the sealed store's current generations as
	// their top lowers (cache.sealedGo mode std or modules).
	sealed bool
}

func (p cachePolicy) viewSettings() cacheViewSettings {
	return cacheViewSettings{trimStamp: !p.GoViewTrimStampOff, sealed: p.sealedMode() != sealedModeOff}
}
