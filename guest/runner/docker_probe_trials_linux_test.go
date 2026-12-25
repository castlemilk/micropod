package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Temporary paired comparison. The reference methods below are taken
// verbatim from 6c45ccb except for renaming them and their call sites.
func TestCacheDecisionTrials(t *testing.T) {
	for _, n := range []int{0, 1, 8, 64} {
		t.Run(fmt.Sprintf("binds=%d", n), func(t *testing.T) {
			s, ctx, spec, id := cacheProbeFixture(t, n)
			call := func(candidate bool) *cachePlan {
				fn := s.referenceDecisionFor
				if candidate {
					fn = s.cacheDecisionFor
				}
				p, _, err := fn(ctx, spec, id, "")
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			a, b := call(false), call(true)
			if !reflect.DeepEqual(a, b) || a.Proxy["npm"] != proxyInjected || a.Proxy["gomod"] != proxyInjected {
				t.Fatalf("expected equal warm plans with proxy probes: %v and %v", a.Proxy, b.Proxy)
			}
			for _, candidate := range []bool{false, true} {
				allocs := testing.AllocsPerRun(100, func() { call(candidate) })
				fmt.Printf("probe-alloc %d %t %.1f\n", n, candidate, allocs)
			}
			const batch = 128
			for round := 0; round < 24; round++ {
				for j := 0; j < 2; j++ {
					candidate := (round+j)%2 != 0
					start := time.Now()
					for range batch {
						call(candidate)
					}
					ns := time.Since(start).Nanoseconds()
					fmt.Printf("probe-pair %d %d %t %d %d\n", n, round, candidate, batch, ns)
				}
			}
		})
	}
}

func (s *dockerEngine) referenceDecisionFor(ctx context.Context, spec dockerConfig, imageID, platform string) (*cachePlan, *runAsUser, error) {
	pol := s.cachePolicy.get()
	req := cacheRequest{origin: cacheOriginOf(ctx), proxyUp: dependencyProxies.up}
	if platform != "" && platform != enginePlatform {
		req.emulated = true
	}
	if !req.origin.hostFacing && req.origin.creator != "" {
		s.mu.Lock()
		if creator := s.containers[req.origin.creator]; creator != nil {
			req.origin.creatorScope = containerScope(pol, creator.Config)
			if creator.Cache != nil && creator.Cache.Scope != "" {
				req.origin.creatorScope = creator.Cache.Scope // decided at its create
			}
			req.origin.creatorTier = creator.creatorTier(pol)
		}
		s.mu.Unlock()
	}
	off := pol.Mode == "off" || isOff(requestCacheValue(spec)) || strings.EqualFold(spec.Labels["micropod.cache.shared"], "false")
	u, g, _ := strings.Cut(spec.User, ":")
	_, uNum := numericID(u)
	_, gNum := numericID(g)
	named := spec.User != "" && (!uNum || g != "" && !gNum)
	needFacts := !privateRootless() && (!off || named)
	var facts imageFacts
	if needFacts {
		var probed bool
		facts, probed = s.imageFacts.loadForEngineLocked(ctx, s, imageID)
		if probed {
			s.metrics.cache.recordProbe(facts.ProbeMS, facts.OK)
		}
	}
	runAs, err := runAsFor(spec.User, &facts)
	if err != nil {
		return nil, nil, fail(400, err.Error())
	}
	// The config files the container's tools would read, where a request's
	// bind or volume puts them: a registry or a GOPROXY they set wins over
	// the policy's proxy as the image's own files do (decideProxy).
	env := append(withoutEnv(slices.Clone(facts.Env), spec.unsetEnv(nil)), spec.Env...)
	user := spec.User
	if user == "" {
		user = facts.User
	}
	var roots *childProbeRoots
	probed := spec
	// Gate host/virtio-fs proxy config probes so containers with no bind/volume
	// mounts (e.g. postgres/redis/sidecar testcontainers), containers with
	// explicit proxy env overrides, or non-Node images (for .yarnrc.yml) skip
	// s.probeRoots (s.mu + FD dups) and virtio-fs ancestor lookups.
	builtinRunning := builtinDepproxy != nil && builtinDepproxy.running.Load()
	haveNpmProxy := pol.NpmRegistry != "" || builtinRunning
	haveGoProxy := pol.GoProxy != "" || builtinRunning
	hasMountSource := false
	if !off && (haveNpmProxy || haveGoProxy) {
		if mounts, err := spec.mounts(); err == nil {
			for _, m := range mounts {
				if (m.Type == "bind" && m.tmpfs == nil) || m.Type == "volume" {
					hasMountSource = true
					break
				}
			}
		}
	}
	needNpmProbe := hasMountSource && haveNpmProxy && !envSet(env, "npm_config_registry", true)
	needYarnProbe := needNpmProbe && !envSet(env, "YARN_NPM_REGISTRY_SERVER", false)
	if needYarnProbe && facts.OK && requestCacheValue(spec) == "" && !facts.Binaries["node"] && !facts.Binaries["yarn"] && !facts.Binaries["corepack"] {
		needYarnProbe = false
	}
	needGoProbe := hasMountSource && haveGoProxy && !envSet(env, "GOPROXY", false) && !requestGoEnvFile(spec.Env)
	if needNpmProbe || needYarnProbe || needGoProbe {
		roots = s.probeRoots(ctx, spec)
		defer roots.close()
		if roots != nil && roots.spec != nil {
			// A child's mounts as its create will hold them: a bind of a
			// path in its creator's workspace volume is that volume's
			// mount there (ownerViewBinds).
			probed = *roots.spec
		}
	}
	if needNpmProbe || needYarnProbe {
		wd := spec.WorkingDir
		if wd == "" {
			wd = facts.WorkingDir
		}
		// mountedConfigSets over npmrcCandidates/yarnrcCandidates already walks
		// wd and every ancestor directory up to / across binds and named volumes,
		// avoiding a duplicate virtio-fs ancestor walk via projectNpmRegistry.
		if needNpmProbe {
			req.projectNpmRegistry = s.referenceConfigSets(probed, npmrcCandidates(env, facts.Passwd, user, wd), npmrcSetsRegistry, roots)
		}
		if needYarnProbe {
			req.projectYarnRegistry = s.referenceConfigSets(probed, yarnrcCandidates(env, facts.Passwd, user, wd), yarnrcSetsRegistry, roots)
		}
	}
	if needGoProbe {
		req.projectGoProxy = s.referenceConfigSets(probed, goEnvCandidates(env, facts.Passwd, user), goEnvSetsProxy, roots)
	}
	plan, err := decideCachesFor(pol, spec, facts, req)
	if err != nil {
		return nil, nil, err
	}
	return &plan, runAs, nil
}

func (s *dockerEngine) referenceConfigSets(spec dockerConfig, paths []string, match func([]byte) bool, roots *childProbeRoots) bool {
	mounts, _ := spec.mounts()
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		var cover *dockerMount
		for i, m := range mounts {
			if !filepath.IsAbs(m.Target) {
				continue
			}
			t := filepath.Clean(m.Target)
			if (p == t || strings.HasPrefix(p, t+"/") || t == "/") && (cover == nil || len(t) > len(filepath.Clean(cover.Target))) {
				cover = &mounts[i]
			}
		}
		if cover == nil || cover.tmpfs != nil {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(cover.Target), p)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		var f *os.File
		switch {
		case cover.Type == "bind" && s.workspace != "":
			f, err = s.openConfigFile(*cover, filepath.Join(cover.Source, rel), roots)
		case cover.Type == "volume" && dockerName.MatchString(cover.Source):
			if _, _, shared := legacyCacheVolume(cover.Source); shared {
				continue
			}
			f, err = s.openConfigFile(*cover, filepath.Join(configVolumesDir, cover.Source, rel), roots)
		default:
			continue
		}
		if err != nil {
			continue
		}
		b := readNpmrc(f)
		f.Close()
		if match(b) {
			return true
		}
	}
	return false
}
