package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	volumesPolicyFile      = "/run/micropod/host-config/volumes-policy.json"
	mountedExtraSharesFile = "/run/micropod/mounted-shares.json"
	volumeOptOutLabel      = "io.micropod.volumes"
)

var (
	volumeShareNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	volumeGrantIDRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// volumeShareSpec mirrors HVFMachineVolumePolicy.RenderedGuestPolicy.ShareEntry.
type volumeShareSpec struct {
	Name          string `json:"name"`
	Tag           string `json:"tag"`
	HostPath      string `json:"hostPath"`
	GuestPath     string `json:"guestPath"`
	ReadOnly      bool   `json:"readOnly"`
	DefaultAccess string `json:"defaultAccess"`
	Required      bool   `json:"required"`
}

// volumeMatcherSpec mirrors HVFVolumeMatcher.
type volumeMatcherSpec struct {
	Runners  []string          `json:"runners,omitempty"`
	Projects []string          `json:"projects,omitempty"`
	Scopes   []string          `json:"scopes,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Names    []string          `json:"names,omitempty"`
}

func (m volumeMatcherSpec) isEmpty() bool {
	return len(m.Runners) == 0 && len(m.Projects) == 0 && len(m.Scopes) == 0 && len(m.Labels) == 0 && len(m.Names) == 0
}

// volumeGrantSpec mirrors HVFVolumeGrant.
type volumeGrantSpec struct {
	ID                string            `json:"id"`
	Source            string            `json:"source"`
	Target            string            `json:"target,omitempty"`
	AutoMount         bool              `json:"autoMount,omitempty"`
	ReadOnly          bool              `json:"readOnly,omitempty"`
	UntrustedReadOnly *bool             `json:"untrustedReadOnly,omitempty"`
	Trust             string            `json:"trust,omitempty"`
	Match             volumeMatcherSpec `json:"match"`
	Env               map[string]string `json:"env,omitempty"`
}

func (g volumeGrantSpec) isUntrustedReadOnly() bool {
	if g.UntrustedReadOnly == nil {
		return true
	}
	return *g.UntrustedReadOnly
}

func (g volumeGrantSpec) effectiveTrust() string {
	if g.Trust == "" {
		return "any"
	}
	return g.Trust
}

// volumesPolicy is the wire JSON written to volumes-policy.json by the host.
type volumesPolicy struct {
	Version int               `json:"version"`
	Shares  []volumeShareSpec `json:"shares"`
	Grants  []volumeGrantSpec `json:"grants"`
}

// mountedExtraShare records an extra Virtio-FS share currently mounted in the VM.
type mountedExtraShare struct {
	Name      string `json:"name"`
	Tag       string `json:"tag"`
	HostPath  string `json:"hostPath"`
	GuestPath string `json:"guestPath"`
	ReadOnly  bool   `json:"readOnly"`
}

type volumePolicyCounters struct {
	autoMounts       atomic.Uint64
	explicitAllows   atomic.Uint64
	denies           atomic.Uint64
	skippedUnmounted atomic.Uint64
}

// volumesPolicyLoader hot-reloads volumes-policy.json (at most every 2s on
// create, or immediately on status inspection) and tracks which extra
// Virtio-FS shares are mounted in this VM boot.
//
// Like policyLoader (caches_linux.go), any malformed file or unavailable host
// config share fails closed: zero grants apply and every extra share denies
// access until a valid policy is readable again.
type volumesPolicyLoader struct {
	mu           sync.Mutex
	path         string
	mountedFile  string
	share        string // overrides hostConfigInit in tests
	checked      time.Time
	stamp        [3]int64
	loaded       bool
	failedClosed bool
	pol          volumesPolicy
	mounted      map[string]mountedExtraShare
	counters     volumePolicyCounters
}

func (l *volumesPolicyLoader) shareState() string {
	if l.share != "" {
		return l.share
	}
	return strings.TrimSpace(hostConfigInit)
}

func (l *volumesPolicyLoader) policyPath() string {
	if l.path != "" {
		return l.path
	}
	return volumesPolicyFile
}

func (l *volumesPolicyLoader) get() (volumesPolicy, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loadLocked(false)
}

func (l *volumesPolicyLoader) getFresh() (volumesPolicy, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loadLocked(true)
}

func (l *volumesPolicyLoader) loadLocked(force bool) (volumesPolicy, bool) {
	if !force && l.loaded && time.Since(l.checked) < 2*time.Second {
		return l.pol, l.failedClosed
	}
	l.checked = time.Now()
	file := l.policyPath()
	share := l.shareState()
	if share == hostConfigUnavailable {
		if !l.loaded || !l.failedClosed {
			log.Printf("volumes policy %s unavailable (host config share did not mount); failing closed", file)
		}
		l.pol = volumesPolicy{}
		l.failedClosed = true
		l.loaded = true
		l.stamp = [3]int64{}
		return l.pol, l.failedClosed
	}
	var st syscall.Stat_t
	if err := syscall.Stat(file, &st); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			// A host without extra volumes or predating volumes-policy.json writes none.
			l.pol = volumesPolicy{}
			l.failedClosed = false
			l.loaded = true
			l.stamp = [3]int64{}
			return l.pol, l.failedClosed
		}
		if l.loaded && !l.failedClosed {
			log.Printf("volumes policy %s stat failed, keeping last valid policy: %v", file, err)
			return l.pol, l.failedClosed
		}
		l.pol = volumesPolicy{}
		l.failedClosed = true
		l.loaded = true
		return l.pol, l.failedClosed
	}
	stamp := [3]int64{int64(st.Ino), st.Size, st.Mtim.Nano()}
	if l.loaded && stamp == l.stamp {
		return l.pol, l.failedClosed
	}
	b, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.pol = volumesPolicy{}
			l.failedClosed = false
			l.loaded = true
			l.stamp = [3]int64{}
			return l.pol, l.failedClosed
		}
		if l.loaded && !l.failedClosed {
			log.Printf("volumes policy %s read failed, keeping last valid policy: %v", file, err)
			return l.pol, l.failedClosed
		}
		l.pol = volumesPolicy{}
		l.failedClosed = true
		l.loaded = true
		return l.pol, l.failedClosed
	}
	parsed, parseErr := parseVolumesPolicy(b)
	l.stamp = stamp
	l.loaded = true
	if parseErr != nil {
		log.Printf("volumes policy %s invalid (failing closed): %v", file, parseErr)
		l.pol = volumesPolicy{}
		l.failedClosed = true
		return l.pol, l.failedClosed
	}
	l.pol = parsed
	l.failedClosed = false
	return l.pol, l.failedClosed
}

func parseVolumesPolicy(b []byte) (volumesPolicy, error) {
	var pol volumesPolicy
	if err := json.Unmarshal(b, &pol); err != nil {
		return volumesPolicy{}, err
	}
	if pol.Version != 0 && pol.Version != 1 {
		return volumesPolicy{}, fmt.Errorf("unsupported version %d", pol.Version)
	}
	seenShares := map[string]bool{}
	seenGuest := map[string]bool{}
	for _, sh := range pol.Shares {
		if err := validateVolumeShareSpec(sh); err != nil {
			return volumesPolicy{}, fmt.Errorf("share %q: %w", sh.Name, err)
		}
		if seenShares[sh.Name] {
			return volumesPolicy{}, fmt.Errorf("duplicate share %q", sh.Name)
		}
		if seenGuest[sh.GuestPath] {
			return volumesPolicy{}, fmt.Errorf("duplicate share guestPath %q", sh.GuestPath)
		}
		seenShares[sh.Name] = true
		seenGuest[sh.GuestPath] = true
	}
	seenGrants := map[string]bool{}
	for _, g := range pol.Grants {
		if !volumeGrantIDRE.MatchString(g.ID) {
			return volumesPolicy{}, fmt.Errorf("invalid grant id %q", g.ID)
		}
		if seenGrants[g.ID] {
			return volumesPolicy{}, fmt.Errorf("duplicate grant id %q", g.ID)
		}
		seenGrants[g.ID] = true
		kind, name, sub, err := parseVolumeGrantSource(g.Source)
		if err != nil {
			return volumesPolicy{}, fmt.Errorf("grant %q: %w", g.ID, err)
		}
		if kind == "share" && !seenShares[name] {
			return volumesPolicy{}, fmt.Errorf("grant %q references unknown share %q", g.ID, name)
		}
		if sub != "" && (!filepath.IsLocal(sub) || path.Clean(sub) != sub || strings.ContainsRune(sub, 0)) {
			return volumesPolicy{}, fmt.Errorf("grant %q invalid source subpath %q", g.ID, sub)
		}
		if g.AutoMount && g.Target == "" {
			return volumesPolicy{}, fmt.Errorf("grant %q autoMount requires target", g.ID)
		}
		if g.Target != "" && (!path.IsAbs(g.Target) || g.Target == "/" || path.Clean(g.Target) != g.Target || strings.ContainsRune(g.Target, 0)) {
			return volumesPolicy{}, fmt.Errorf("grant %q invalid target %q", g.ID, g.Target)
		}
		if t := g.effectiveTrust(); t != "any" && t != "trusted" {
			return volumesPolicy{}, fmt.Errorf("grant %q invalid trust %q", g.ID, t)
		}
	}
	return pol, nil
}

func validateVolumeShareSpec(sh volumeShareSpec) error {
	if !volumeShareNameRE.MatchString(sh.Name) {
		return fmt.Errorf("invalid share name %q", sh.Name)
	}
	if sh.Tag != "mp-vol-"+sh.Name {
		return fmt.Errorf("invalid tag %q", sh.Tag)
	}
	gp := sh.GuestPath
	if !utf8.ValidString(gp) || !path.IsAbs(gp) || gp == "/" || path.Clean(gp) != gp || strings.ContainsAny(gp, "\x00:") {
		return fmt.Errorf("invalid guestPath %q", gp)
	}
	if isReservedVolumeGuestPath(gp) {
		return fmt.Errorf("guestPath %q collides with reserved path", gp)
	}
	switch sh.DefaultAccess {
	case "", "deny", "ro", "rw":
	default:
		return fmt.Errorf("invalid defaultAccess %q", sh.DefaultAccess)
	}
	return nil
}

var volumeReservedGuestTrees = []string{
	"/bin", "/dev", "/etc", "/lib", "/opt/micropod-oci", "/proc", "/root",
	"/run", "/sbin", "/sys", "/usr", "/var/lib",
}

func isReservedVolumeGuestPath(p string) bool {
	for _, r := range volumeReservedGuestTrees {
		if pathWithin(r, p) || pathWithin(p, r) {
			return true
		}
	}
	if pathWithin(p, "/tmp") {
		return true
	}
	return false
}

func parseVolumeGrantSource(src string) (kind, name, sub string, err error) {
	split := func(rest string) (string, string) {
		if n, s, ok := strings.Cut(rest, "/"); ok {
			return n, s
		}
		return rest, ""
	}
	switch {
	case strings.HasPrefix(src, "share:"):
		name, sub = split(strings.TrimPrefix(src, "share:"))
		if !volumeShareNameRE.MatchString(name) {
			return "", "", "", fmt.Errorf("invalid share name %q in source %q", name, src)
		}
		return "share", name, sub, nil
	case strings.HasPrefix(src, "volume:"):
		name, sub = split(strings.TrimPrefix(src, "volume:"))
		if !dockerName.MatchString(name) {
			return "", "", "", fmt.Errorf("invalid volume name %q in source %q", name, src)
		}
		return "volume", name, sub, nil
	default:
		return "", "", "", fmt.Errorf("source %q must begin with share: or volume:", src)
	}
}

// initExtraShares loads the record of extra shares mounted by guest-init and
// falls back to mounting any attached virtio-fs extra shares itself (so older
// guest-init payloads still mount shares attached by the host VMM).
func (l *volumesPolicyLoader) initExtraShares(workspace string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.mounted == nil {
		l.mounted = map[string]mountedExtraShare{}
	}
	mf := l.mountedFile
	if mf == "" {
		mf = mountedExtraSharesFile
	}
	if b, err := os.ReadFile(mf); err == nil {
		var recs []mountedExtraShare
		if json.Unmarshal(b, &recs) == nil {
			for _, rec := range recs {
				if rec.Name != "" && rec.GuestPath != "" {
					l.mounted[rec.Name] = rec
				}
			}
		}
	}
	pol, failedClosed := l.loadLocked(true)
	if failedClosed || len(pol.Shares) == 0 {
		return
	}
	mountPoints := readVirtioFSMountPoints("/proc/self/mountinfo")
	for _, sh := range pol.Shares {
		if _, ok := l.mounted[sh.Name]; ok {
			continue
		}
		if workspace != "" && (sh.GuestPath == workspace || pathWithin(sh.GuestPath, workspace)) {
			log.Printf("extra share %s (%s) would hide workspace %s; skipping", sh.Name, sh.GuestPath, workspace)
			continue
		}
		if mountPoints[sh.GuestPath] {
			l.mounted[sh.Name] = mountedExtraShare{
				Name:      sh.Name,
				Tag:       sh.Tag,
				HostPath:  sh.HostPath,
				GuestPath: sh.GuestPath,
				ReadOnly:  sh.ReadOnly,
			}
			continue
		}
		// Self-mount fallback for boots where guest-init predates extra_shares.
		if err := prepareExtraShareMountpoint(sh.GuestPath); err != nil {
			log.Printf("extra share %s: prepare %s: %v", sh.Name, sh.GuestPath, err)
			continue
		}
		flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
		if sh.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if err := unix.Mount(sh.Tag, sh.GuestPath, "virtiofs", flags, ""); err != nil {
			if errors.Is(err, unix.ENODEV) {
				log.Printf("extra share %s (%s) not attached in this VM boot (pending restart)", sh.Name, sh.Tag)
			} else {
				log.Printf("extra share %s (%s -> %s): mount failed: %v", sh.Name, sh.Tag, sh.GuestPath, err)
			}
			continue
		}
		log.Printf("extra share %s mounted by engine: %s -> %s (ro=%t)", sh.Name, sh.Tag, sh.GuestPath, sh.ReadOnly)
		l.mounted[sh.Name] = mountedExtraShare{
			Name:      sh.Name,
			Tag:       sh.Tag,
			HostPath:  sh.HostPath,
			GuestPath: sh.GuestPath,
			ReadOnly:  sh.ReadOnly,
		}
	}
}

func prepareExtraShareMountpoint(dst string) error {
	current := "/"
	for _, component := range strings.Split(strings.TrimPrefix(dst, "/"), "/") {
		current = path.Join(current, component)
		if err := os.Mkdir(current, 0755); err == nil {
			continue
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("mount component is not a directory: %s", current)
		}
	}
	return nil
}

func readVirtioFSMountPoints(mountinfoPath string) map[string]bool {
	out := map[string]bool{}
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		afterFields := strings.Fields(after)
		if len(afterFields) < 1 || afterFields[0] != "virtiofs" {
			continue
		}
		beforeFields := strings.Fields(before)
		if len(beforeFields) >= 5 {
			mp := unescapeMountinfoPath(beforeFields[4])
			out[mp] = true
		}
	}
	return out
}

func unescapeMountinfoPath(raw string) string {
	// /proc/self/mountinfo encodes spaces, tabs, newlines and backslashes as octal escapes.
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(raw)
}

func (l *volumesPolicyLoader) mountedSnapshot() map[string]mountedExtraShare {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]mountedExtraShare, len(l.mounted))
	for k, v := range l.mounted {
		out[k] = v
	}
	return out
}

func (l *volumesPolicyLoader) mountedShareForPath(p string) (mountedExtraShare, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var best mountedExtraShare
	found := false
	for _, sh := range l.mounted {
		if pathWithin(sh.GuestPath, p) && (!found || len(sh.GuestPath) > len(best.GuestPath)) {
			best = sh
			found = true
		}
	}
	return best, found
}

// bindBaseRoot returns the filesystem root that governs path p: the matching
// mounted extra share's guest path when p lies inside one, else s.workspace.
func (s *dockerEngine) bindBaseRoot(p string) string {
	if sh, ok := s.volumesPolicy.mountedShareForPath(p); ok {
		return sh.GuestPath
	}
	return s.workspace
}

// applyProjectVolumes authorizes explicit bind mounts inside extra shares and
// injects matching auto-mounted per-project / per-runner volumes (host shares
// or named Docker volumes) plus optional env vars on host-socket container creates.
func (s *dockerEngine) applyProjectVolumes(spec *dockerConfig, containerName string, plan *cachePlan, cachePol cachePolicy) (map[string]string, []string, error) {
	pol, failedClosed := s.volumesPolicy.get()
	mounted := s.volumesPolicy.mountedSnapshot()
	if !failedClosed && len(mounted) == 0 && len(pol.Shares) == 0 && len(pol.Grants) == 0 {
		return nil, nil, nil
	}

	mounts, err := spec.mounts()
	if err != nil {
		return nil, nil, fail(400, err.Error())
	}

	trusted := false
	if plan != nil && plan.Trust != "" {
		trusted = plan.Trust == trustTrusted
	} else if tier, _, err := resolveCacheTrust(cachePol, *spec, cacheOrigin{hostFacing: true}); err == nil {
		trusted = tier == trustTrusted
	}
	scope := containerScope(cachePol, *spec)
	if plan != nil && plan.Scope != "" {
		scope = plan.Scope
	}

	sharesByName := make(map[string]volumeShareSpec, len(pol.Shares))
	for _, sh := range pol.Shares {
		sharesByName[sh.Name] = sh
	}

	var extraBindRoots map[string]string
	var granted []string
	grantedSeen := map[string]bool{}
	recordGrant := func(id string) {
		if !grantedSeen[id] {
			grantedSeen[id] = true
			granted = append(granted, id)
		}
	}

	existingTargets := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		existingTargets[m.Target] = true
	}

	// Phase 1: Authorize any explicit bind mount whose source lands in a mounted
	// (or configured) extra share.
	for _, m := range mounts {
		if m.Type != "bind" || dockerSocketMount(m) || spec.cleanupMount(m) || kernelModulesBind(*spec, m) {
			continue
		}
		sh, isMounted := findMountedShareForPath(mounted, m.Source)
		if !isMounted {
			// Give a clear message when the caller targets a configured share
			// that is not mounted in this VM boot (and outside workspace).
			if cfgSh, configured := findConfiguredShareForPath(pol.Shares, m.Source); configured && (s.workspace == "" || !pathWithin(s.workspace, m.Source)) {
				s.volumesPolicy.counters.denies.Add(1)
				return nil, nil, fail(http.StatusForbidden, fmt.Sprintf("bind source %s targets share %q which is not mounted in this VM (restart the machine after attaching the share, or verify the host path exists)", m.Source, cfgSh.Name))
			}
			continue
		}
		if failedClosed {
			s.volumesPolicy.counters.denies.Add(1)
			return nil, nil, fail(http.StatusForbidden, fmt.Sprintf("volumes policy is unavailable (fail-closed); bind source %s in share %q is denied", m.Source, sh.Name))
		}
		cfgSh, hasCfg := sharesByName[sh.Name]
		authRoot, grantID, roOnlyMatch, ok := authorizeShareBind(sh, cfgSh, hasCfg, pol.Grants, *spec, containerName, scope, trusted, m.Source, m.ReadOnly)
		if !ok {
			s.volumesPolicy.counters.denies.Add(1)
			if roOnlyMatch {
				return nil, nil, fail(http.StatusForbidden, fmt.Sprintf("bind source %s in share %q is authorized read-only for this container (mount with :ro or grant writable access)", m.Source, sh.Name))
			}
			return nil, nil, fail(http.StatusForbidden, fmt.Sprintf("bind source %s is inside share %q, which has no matching volume grant for this container", m.Source, sh.Name))
		}
		if extraBindRoots == nil {
			extraBindRoots = map[string]string{}
		}
		extraBindRoots[m.Target] = authRoot
		if grantID != "" {
			recordGrant(grantID)
		}
		s.volumesPolicy.counters.explicitAllows.Add(1)
	}

	// Phase 2: Auto-mount matching grants (unless opted out via io.micropod.volumes=off).
	if failedClosed || isOff(spec.Labels[volumeOptOutLabel]) {
		return extraBindRoots, granted, nil
	}

	existingEnv := make(map[string]bool, len(spec.Env))
	for _, kv := range spec.Env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			existingEnv[k] = true
		}
	}

	for _, grant := range pol.Grants {
		if !grant.AutoMount || grant.Target == "" {
			continue
		}
		if !volumeGrantMatches(grant, *spec, containerName, scope, trusted) {
			continue
		}
		if existingTargets[grant.Target] {
			continue
		}
		kind, name, sub, err := parseVolumeGrantSource(grant.Source)
		if err != nil {
			continue
		}
		ro := grant.ReadOnly || (!trusted && grant.isUntrustedReadOnly())
		switch kind {
		case "share":
			sh, ok := mounted[name]
			if !ok {
				s.volumesPolicy.counters.skippedUnmounted.Add(1)
				log.Printf("volume grant %s: share %q is not mounted in this VM boot; skipping auto-mount", grant.ID, name)
				continue
			}
			if sh.ReadOnly {
				ro = true
			}
			if cfgSh, hasCfg := sharesByName[name]; hasCfg && cfgSh.ReadOnly {
				ro = true
			}
			srcPath := sh.GuestPath
			if sub != "" {
				srcPath = path.Join(sh.GuestPath, sub)
			}
			spec.HostConfig.Mounts = append(spec.HostConfig.Mounts, dockerMount{
				Type:     "bind",
				Source:   srcPath,
				Target:   grant.Target,
				ReadOnly: ro,
			})
			if extraBindRoots == nil {
				extraBindRoots = map[string]string{}
			}
			extraBindRoots[grant.Target] = srcPath
		case "volume":
			if err := ensureVolume(name, nil); err != nil {
				return nil, nil, fmt.Errorf("volume grant %s: ensure volume %s: %w", grant.ID, name, err)
			}
			var volOpts *dockerVolumeOptions
			if sub != "" {
				if err := makeVolumeSubdirs(filepath.Join(volumeStore, "volumes"), name, sub); err != nil {
					return nil, nil, fmt.Errorf("volume grant %s: %w", grant.ID, err)
				}
				volOpts = &dockerVolumeOptions{Subpath: sub}
			}
			spec.HostConfig.Mounts = append(spec.HostConfig.Mounts, dockerMount{
				Type:          "volume",
				Source:        name,
				Target:        grant.Target,
				ReadOnly:      ro,
				VolumeOptions: volOpts,
			})
		}
		existingTargets[grant.Target] = true
		recordGrant(grant.ID)
		if len(grant.Env) > 0 {
			keys := make([]string, 0, len(grant.Env))
			for k := range grant.Env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				if !existingEnv[k] {
					spec.Env = append(spec.Env, k+"="+grant.Env[k])
					existingEnv[k] = true
				}
			}
		}
		s.volumesPolicy.counters.autoMounts.Add(1)
	}
	return extraBindRoots, granted, nil
}

func findMountedShareForPath(mounted map[string]mountedExtraShare, p string) (mountedExtraShare, bool) {
	var best mountedExtraShare
	found := false
	for _, sh := range mounted {
		if pathWithin(sh.GuestPath, p) && (!found || len(sh.GuestPath) > len(best.GuestPath)) {
			best = sh
			found = true
		}
	}
	return best, found
}

func findConfiguredShareForPath(shares []volumeShareSpec, p string) (volumeShareSpec, bool) {
	var best volumeShareSpec
	found := false
	for _, sh := range shares {
		if pathWithin(sh.GuestPath, p) && (!found || len(sh.GuestPath) > len(best.GuestPath)) {
			best = sh
			found = true
		}
	}
	return best, found
}

// authorizeShareBind determines whether an explicit bind to srcPath inside
// mounted share sh is permitted for this container, returning the narrowest
// confinement root (share root or grant subpath root) and the matching grant ID.
func authorizeShareBind(
	sh mountedExtraShare,
	cfgSh volumeShareSpec,
	hasCfg bool,
	grants []volumeGrantSpec,
	spec dockerConfig,
	containerName, scope string,
	trusted bool,
	srcPath string,
	wantRO bool,
) (authRoot, grantID string, roOnlyMatch, ok bool) {
	shareRO := sh.ReadOnly || (hasCfg && cfgSh.ReadOnly)
	bestLen := -1
	for _, grant := range grants {
		kind, name, sub, err := parseVolumeGrantSource(grant.Source)
		if err != nil || kind != "share" || name != sh.Name {
			continue
		}
		if !volumeGrantMatches(grant, spec, containerName, scope, trusted) {
			continue
		}
		root := sh.GuestPath
		if sub != "" {
			root = path.Join(sh.GuestPath, sub)
		}
		if !pathWithin(root, srcPath) {
			continue
		}
		grantRO := shareRO || grant.ReadOnly || (!trusted && grant.isUntrustedReadOnly())
		if !wantRO && grantRO {
			roOnlyMatch = true
			continue
		}
		if len(root) > bestLen {
			bestLen = len(root)
			authRoot = root
			grantID = grant.ID
			ok = true
		}
	}
	if ok {
		return authRoot, grantID, false, true
	}
	if hasCfg {
		switch cfgSh.DefaultAccess {
		case "rw":
			if !wantRO && shareRO {
				return "", "", true, false
			}
			return sh.GuestPath, "share:" + sh.Name, false, true
		case "ro":
			if !wantRO {
				return "", "", true, false
			}
			return sh.GuestPath, "share:" + sh.Name, false, true
		}
	}
	return "", "", roOnlyMatch, false
}

// volumeGrantMatches mirrors HVFMachineVolumePolicy.matches in Swift byte-for-byte.
func volumeGrantMatches(grant volumeGrantSpec, spec dockerConfig, containerName, scope string, trusted bool) bool {
	if grant.effectiveTrust() == "trusted" && !trusted {
		return false
	}
	m := grant.Match
	if m.isEmpty() {
		return false
	}
	if len(m.Runners) > 0 {
		candidates := volumeRunnerCandidates(spec.Labels)
		matched := false
		for _, pat := range m.Runners {
			for _, cand := range candidates {
				if volumeRunnerMatches(pat, cand) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(m.Projects) > 0 {
		projectLabel := spec.Labels["io.micropod.project"]
		effScope := effectiveVolumeScope(scope, spec.Labels)
		matched := false
		for _, pat := range m.Projects {
			p := strings.ToLower(pat)
			if projectLabel != "" && volumeGlobMatch(p, strings.ToLower(projectLabel)) {
				matched = true
				break
			}
			if effScope != "" {
				s := strings.ToLower(effScope)
				if volumeGlobMatch(p, s) || volumeGlobMatch("cf-"+p+"-*", s) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	if len(m.Scopes) > 0 {
		effScope := effectiveVolumeScope(scope, spec.Labels)
		if effScope == "" {
			return false
		}
		matched := false
		for _, pat := range m.Scopes {
			if volumeGlobMatch(pat, effScope) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(m.Labels) > 0 {
		for k, pat := range m.Labels {
			val, present := spec.Labels[k]
			if !present || !volumeGlobMatch(pat, val) {
				return false
			}
		}
	}
	if len(m.Names) > 0 {
		if containerName == "" {
			return false
		}
		matched := false
		for _, pat := range m.Names {
			if volumeGlobMatch(pat, containerName) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func effectiveVolumeScope(scope string, labels map[string]string) string {
	if scope != "" {
		return scope
	}
	if v := labels["io.micropod.cache.scope"]; v != "" {
		return v
	}
	return labels["com.micropod.cache.scope"]
}

func volumeRunnerCandidates(labels map[string]string) []string {
	var out []string
	for _, key := range []string{"io.micropod.runner", "io.micropod.github.repository", "github.repository"} {
		if v := labels[key]; v != "" {
			out = append(out, v)
		}
	}
	if owner := labels["cuttle.owner"]; owner != "" {
		out = append(out, owner)
		if idx := strings.LastIndexByte(owner, '/'); idx >= 0 && idx+1 < len(owner) {
			out = append(out, owner[idx+1:])
		}
	}
	return out
}

func volumeRunnerMatches(pattern, candidate string) bool {
	p := strings.ToLower(pattern)
	c := strings.ToLower(candidate)
	if volumeGlobMatch(p, c) {
		return true
	}
	return volumeGlobMatch(strings.ReplaceAll(p, "/", "_"), c)
}

// volumeGlobMatch matches `*` and `?` wildcards (matching Swift HVFMachineVolumePolicy.globMatch).
func volumeGlobMatch(pattern, text string) bool {
	p := []rune(pattern)
	s := []rune(text)
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// ---- Docker API route: GET /micropod/volumes/policy ----

func init() { extraRoutes = append(extraRoutes, volumePolicyRoutes) }

func volumePolicyRoutes(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, p string) (bool, error) {
	if p != "micropod/volumes/policy" || method != http.MethodGet {
		return false, nil
	}
	if !cacheOriginOf(r.Context()).hostFacing {
		return true, fail(http.StatusForbidden, "only the machine's own socket reads the volume policy")
	}
	pol, failedClosed := s.volumesPolicy.getFresh()
	mounted := s.volumesPolicy.mountedSnapshot()
	type shareStatus struct {
		Name          string `json:"name"`
		Tag           string `json:"tag"`
		HostPath      string `json:"hostPath"`
		GuestPath     string `json:"guestPath"`
		ReadOnly      bool   `json:"readOnly"`
		DefaultAccess string `json:"defaultAccess"`
		Required      bool   `json:"required"`
		Configured    bool   `json:"configured"`
		Mounted       bool   `json:"mounted"`
		Status        string `json:"status"`
	}
	shares := make([]shareStatus, 0, len(pol.Shares))
	seen := map[string]bool{}
	for _, sh := range pol.Shares {
		seen[sh.Name] = true
		_, isMounted := mounted[sh.Name]
		status := "pending-restart"
		if isMounted {
			status = "mounted"
		}
		defAccess := sh.DefaultAccess
		if defAccess == "" {
			defAccess = "deny"
		}
		shares = append(shares, shareStatus{
			Name:          sh.Name,
			Tag:           sh.Tag,
			HostPath:      sh.HostPath,
			GuestPath:     sh.GuestPath,
			ReadOnly:      sh.ReadOnly,
			DefaultAccess: defAccess,
			Required:      sh.Required,
			Configured:    true,
			Mounted:       isMounted,
			Status:        status,
		})
	}
	for name, sh := range mounted {
		if seen[name] {
			continue
		}
		shares = append(shares, shareStatus{
			Name:          sh.Name,
			Tag:           sh.Tag,
			HostPath:      sh.HostPath,
			GuestPath:     sh.GuestPath,
			ReadOnly:      sh.ReadOnly,
			DefaultAccess: "deny",
			Configured:    false,
			Mounted:       true,
			Status:        "mounted-removed",
		})
	}
	grants := pol.Grants
	if grants == nil {
		grants = []volumeGrantSpec{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      max(pol.Version, 1),
		"policyFile":   s.volumesPolicy.policyPath(),
		"hostConfig":   s.volumesPolicy.shareState(),
		"failedClosed": failedClosed,
		"shares":       shares,
		"grants":       grants,
		"counters": map[string]uint64{
			"autoMounts":       s.volumesPolicy.counters.autoMounts.Load(),
			"explicitAllows":   s.volumesPolicy.counters.explicitAllows.Load(),
			"denies":           s.volumesPolicy.counters.denies.Load(),
			"skippedUnmounted": s.volumesPolicy.counters.skippedUnmounted.Load(),
		},
	})
	return true, nil
}
