//go:build linux

package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
)

// Acceleration recommendations engine (GET /micropod/recommendations).
//
// Produces deterministic, zero-walk, signal-backed recommendations from live
// engine metrics, cache policy, sealed Go state, active/recent containers,
// cached image tags, and volume reuse tracking so operators and the macOS UI
// can see concrete ways to increase cache reuse, align runtime/toolchain
// versions across builds, and reclaim wasted storage or disk flushes.

type activeAccelerator struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"` // active, partial, off
	Detail string `json:"detail"`
}

type accelerationRecommendation struct {
	ID          string   `json:"id"`
	Category    string   `json:"category"` // toolchains, caches, storage, runtime
	Impact      string   `json:"impact"`   // high, medium, low
	Title       string   `json:"title"`
	Summary     string   `json:"summary"`
	Current     string   `json:"current"`
	Recommended string   `json:"recommended"`
	Evidence    []string `json:"evidence,omitempty"`
	Command     string   `json:"command,omitempty"`
	Affected    []string `json:"affected,omitempty"`
}

type versionUsageRow struct {
	Version string   `json:"version"`
	Count   int      `json:"count"`
	Images  []string `json:"images,omitempty"`
}

type versionAlignmentGroup struct {
	Ecosystem       string            `json:"ecosystem"`
	DominantVersion string            `json:"dominant_version"`
	Versions        []versionUsageRow `json:"versions"`
	Fragmented      bool              `json:"fragmented"`
}

type recommendationsReport struct {
	GeneratedAt        string                       `json:"generated_at"`
	Score              int                          `json:"score"`
	ActiveAccelerators []activeAccelerator          `json:"active_accelerators"`
	Recommendations    []accelerationRecommendation `json:"recommendations"`
	VersionGroups      []versionAlignmentGroup      `json:"version_groups"`
}

// canonicalEcosystemVersion extracts a canonical runtime/service ecosystem name
// and version tag from an image reference (e.g. "docker.io/library/postgres:16-alpine"
// -> ("postgres", "16-alpine")). Returns ("", "") for unversioned, digest-only,
// private family, or generic application images.
func canonicalEcosystemVersion(raw string) (ecosystem, version string) {
	ref := strings.TrimSpace(raw)
	if ref == "" || strings.Contains(ref, privateImageDomain) {
		return "", ""
	}
	// Drop @sha256:... digest suffix if present alongside a tag.
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	colon := strings.LastIndexByte(ref, ':')
	if colon < 0 || colon < lastSlash {
		return "", ""
	}
	repo := strings.ToLower(ref[:colon])
	tag := strings.TrimSpace(ref[colon+1:])
	if tag == "" || tag == "latest" || tag == "<none>" || strings.HasPrefix(tag, "sha256") {
		return "", ""
	}
	// Match the trailing repo component for official/known runtime ecosystems.
	base := repo
	if lastSlash >= 0 {
		base = repo[lastSlash+1:]
	}
	switch base {
	case "golang", "go":
		return "go", normalizeGoVersion(tag)
	case "node", "nodejs":
		return "node", tag
	case "python":
		return "python", tag
	case "rust":
		return "rust", tag
	case "postgres", "postgresql":
		return "postgres", tag
	case "redis":
		return "redis", tag
	case "valkey":
		return "valkey", tag
	case "alpine":
		return "alpine", tag
	case "debian":
		return "debian", tag
	case "ubuntu":
		return "ubuntu", tag
	case "golangci-lint":
		return "golangci-lint", tag
	default:
		return "", ""
	}
}

// normalizeGoVersion canonicalizes bare Go semver tags ("1.27.4") to match
// Go toolchain GOVERSION strings ("go1.27.4") so golang:1.27.4 images and
// go1.27.4 sealed toolchains coalesce into a single version group entry.
func normalizeGoVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "go") {
		return v
	}
	if v[0] >= '0' && v[0] <= '9' && !strings.Contains(v, "-") {
		return "go" + v
	}
	return v
}

func ecosystemDisplayName(eco string) string {
	switch eco {
	case "go":
		return "Go"
	case "node":
		return "Node.js"
	case "python":
		return "Python"
	case "rust":
		return "Rust"
	case "postgres":
		return "PostgreSQL"
	case "redis":
		return "Redis"
	case "valkey":
		return "Valkey"
	case "alpine":
		return "Alpine"
	case "debian":
		return "Debian"
	case "ubuntu":
		return "Ubuntu"
	case "golangci-lint":
		return "golangci-lint"
	default:
		return eco
	}
}

func impactRank(impact string) int {
	switch impact {
	case "high":
		return 0
	case "medium":
		return 1
	default:
		return 2
	}
}

func formatRecBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func (s *dockerEngine) buildRecommendations(ctx context.Context, now time.Time) recommendationsReport {
	pol := s.cachePolicy.get()
	set := pol.sealed()
	cacheSnap := s.metrics.cache.snapshot()
	skipMap, _ := cacheSnap["cache_skip"].(map[string]uint64)
	attachMap, _ := cacheSnap["cache_attach"].(map[string]uint64)
	tmpfsRep := s.serviceTmpfsReport()
	volReuseRep := s.volumeReuseMetrics(now)

	// Collect Go toolchain state from the sealed seeder (if running).
	pinnedGoVers := map[string]int{}
	unpinnedGoVers := map[string]uint64{}
	matchedGoVers := map[string]uint64{}
	var upperBytes uint64
	if sealedSeed != nil {
		sealedSeed.mu.Lock()
		for _, info := range sealedSeed.keys {
			if info.goVersion != "" {
				pinnedGoVers[info.goVersion]++
			}
		}
		sealedSeed.mu.Unlock()
		sm := sealedSeed.metrics.snapshot()
		if uv, ok := sm["cache_sealed_unpinned_go_versions"].(map[string]uint64); ok {
			unpinnedGoVers = uv
		}
		if mv, ok := sm["cache_sealed_unpinned_matched_go_versions"].(map[string]uint64); ok {
			matchedGoVers = mv
		}
		if ub, ok := sm["cache_sealed_view_upper_bytes_total"].(uint64); ok {
			upperBytes = ub
		}
	}

	// Collect container & image version distribution (zero disk walks).
	type verAcc struct {
		count  int
		images map[string]bool
	}
	ecoVersions := map[string]map[string]*verAcc{}
	recordEcoVer := func(eco, ver, img string, weight int) {
		if eco == "" || ver == "" {
			return
		}
		byVer := ecoVersions[eco]
		if byVer == nil {
			byVer = map[string]*verAcc{}
			ecoVersions[eco] = byVer
		}
		a := byVer[ver]
		if a == nil {
			a = &verAcc{images: map[string]bool{}}
			byVer[ver] = a
		}
		a.count += weight
		if img != "" {
			a.images[img] = true
		}
	}

	hasServiceWorkload := skipMap["service-image"] > 0 || tmpfsRep.Created > 0
	s.mu.Lock()
	for _, c := range s.containers {
		img := c.Config.Image
		eco, ver := canonicalEcosystemVersion(img)
		if eco != "" {
			recordEcoVer(eco, ver, img, 1)
			if eco == "postgres" || eco == "redis" || eco == "valkey" {
				hasServiceWorkload = true
			}
		}
	}
	s.mu.Unlock()

	if s.node.imageStore != nil {
		if resp, err := s.node.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{}); err == nil {
			seenTag := map[string]bool{}
			for _, im := range resp.GetImages() {
				name := im.GetName()
				if seenTag[name] {
					continue
				}
				seenTag[name] = true
				eco, ver := canonicalEcosystemVersion(name)
				if eco != "" {
					// Record image presence with weight 1 only if no live container already counted it.
					if ecoVersions[eco] == nil || ecoVersions[eco][ver] == nil {
						recordEcoVer(eco, ver, name, 1)
					} else {
						ecoVersions[eco][ver].images[name] = true
					}
					if eco == "postgres" || eco == "redis" || eco == "valkey" {
						hasServiceWorkload = true
					}
				}
			}
		}
	}

	// Incorporate live Go compiler versions observed in sealed Go views/harvests.
	for ver, n := range unpinnedGoVers {
		norm := normalizeGoVersion(ver)
		recordEcoVer("go", norm, "toolchain:"+norm, int(n))
	}
	for ver, n := range matchedGoVers {
		norm := normalizeGoVersion(ver)
		recordEcoVer("go", norm, "toolchain:"+norm, int(n))
	}
	normPinnedGo := map[string]bool{}
	for ver := range pinnedGoVers {
		norm := normalizeGoVersion(ver)
		normPinnedGo[norm] = true
		if ecoVersions["go"] == nil || ecoVersions["go"][norm] == nil {
			recordEcoVer("go", norm, "pinned:"+norm, 1)
		}
	}

	// Build sorted version alignment groups.
	var versionGroups []versionAlignmentGroup
	for eco, byVer := range ecoVersions {
		var rows []versionUsageRow
		for ver, acc := range byVer {
			imgs := make([]string, 0, len(acc.images))
			for im := range acc.images {
				imgs = append(imgs, im)
			}
			slices.Sort(imgs)
			rows = append(rows, versionUsageRow{Version: ver, Count: acc.count, Images: imgs})
		}
		slices.SortFunc(rows, func(a, b versionUsageRow) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(b.Version, a.Version)
		})
		if len(rows) == 0 {
			continue
		}
		dominant := rows[0].Version
		// When pinned sealed Go toolchains exist, prefer the highest-usage
		// pinned toolchain as the consolidation target rather than recommending
		// downgrading onto an unpinned version.
		if eco == "go" && len(normPinnedGo) > 0 {
			for _, row := range rows {
				if normPinnedGo[row.Version] {
					dominant = row.Version
					break
				}
			}
		}
		versionGroups = append(versionGroups, versionAlignmentGroup{
			Ecosystem:       eco,
			DominantVersion: dominant,
			Versions:        rows,
			Fragmented:      len(rows) >= 2,
		})
	}
	slices.SortFunc(versionGroups, func(a, b versionAlignmentGroup) int {
		if a.Fragmented != b.Fragmented {
			if a.Fragmented {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(len(b.Versions), len(a.Versions)); c != 0 {
			return c
		}
		return cmp.Compare(a.Ecosystem, b.Ecosystem)
	})

	// Build active accelerators list.
	var accelerators []activeAccelerator
	if set.mode != sealedModeOff {
		vers := make([]string, 0, len(pinnedGoVers))
		for v := range pinnedGoVers {
			vers = append(vers, v)
		}
		slices.Sort(vers)
		detail := fmt.Sprintf("%s mode · %d pinned toolchain(s)", set.mode, len(set.toolchains))
		if len(vers) > 0 {
			detail += " (" + strings.Join(vers, ", ") + ")"
		}
		accelerators = append(accelerators, activeAccelerator{
			ID: "sealed_go", Title: "Sealed Go Build Store", Status: "active", Detail: detail,
		})
	} else {
		accelerators = append(accelerators, activeAccelerator{
			ID: "sealed_go", Title: "Sealed Go Build Store", Status: "off", Detail: "Disabled in cache policy",
		})
	}

	if tmpfsRep.Enabled {
		accelerators = append(accelerators, activeAccelerator{
			ID: "service_tmpfs", Title: "In-Memory Service tmpfs", Status: "active",
			Detail: fmt.Sprintf("%s pool · %d ephemeral DB volumes served, %d fallbacks",
				formatRecBytes(int64(tmpfsRep.PoolBytes)), tmpfsRep.Created, tmpfsRep.Fallbacks),
		})
	} else {
		accelerators = append(accelerators, activeAccelerator{
			ID: "service_tmpfs", Title: "In-Memory Service tmpfs", Status: "off",
			Detail: "Ephemeral database volumes currently write to disk.ext4",
		})
	}

	if pol.SharedL0 {
		accelerators = append(accelerators, activeAccelerator{
			ID: "shared_l0", Title: "Shared L0 Dependency Tier", Status: "active",
			Detail: "gomod, npm, pnpm shared read-only across scopes",
		})
	} else {
		accelerators = append(accelerators, activeAccelerator{
			ID: "shared_l0", Title: "Shared L0 Dependency Tier", Status: "off",
			Detail: "Each scope downloads its own module copies",
		})
	}

	if pol.GoProxy != "" || pol.NpmRegistry != "" {
		detail := "Wired into cache policy"
		if builtinDepproxy != nil {
			dp := builtinDepproxy.stats()
			hits := dp.GoHits + dp.NpmHits
			total := hits + dp.GoMisses + dp.NpmMisses
			if total > 0 {
				pct := float64(hits) * 100.0 / float64(total)
				detail = fmt.Sprintf("%.1f%% hit rate (%d hits / %d total · %s saved)",
					pct, hits, total, formatRecBytes(int64(dp.BytesServedCached)))
			}
		}
		accelerators = append(accelerators, activeAccelerator{
			ID: "depproxy", Title: "Dependency Proxy (L0)", Status: "active", Detail: detail,
		})
	} else {
		accelerators = append(accelerators, activeAccelerator{
			ID: "depproxy", Title: "Dependency Proxy (L0)", Status: "off", Detail: "No goProxy or npmRegistry configured",
		})
	}

	if pol.GoTrimpath {
		accelerators = append(accelerators, activeAccelerator{
			ID: "go_trimpath", Title: "Portable Go -trimpath", Status: "active",
			Detail: "Path-independent Go build cache keys active across checkout paths",
		})
	} else {
		accelerators = append(accelerators, activeAccelerator{
			ID: "go_trimpath", Title: "Portable Go -trimpath", Status: "off",
			Detail: "Checkout paths are embedded into Go compile action IDs",
		})
	}

	accelerators = append(accelerators, activeAccelerator{
		ID: "reuse_aware_volumes", Title: "Reuse-Aware Volume Hygiene",
		Status: func() string {
			if volReuseRep.StaleNamed72h > 0 {
				return "partial"
			}
			return "active"
		}(),
		Detail: fmt.Sprintf("%d reusable caches preserved (%s) · %d stale (>72h)",
			volReuseRep.ReusableCacheCount, formatRecBytes(volReuseRep.ReusableCacheCachedBytes), volReuseRep.StaleNamed72h),
	})

	// Build prioritized recommendations.
	var recs []accelerationRecommendation

	// 1. Unpinned Go toolchains observed compiling on the rig.
	if len(unpinnedGoVers) > 0 {
		type uvRow struct {
			ver   string
			count uint64
		}
		var rows []uvRow
		var totalBuilds uint64
		for v, n := range unpinnedGoVers {
			rows = append(rows, uvRow{v, n})
			totalBuilds += n
		}
		slices.SortFunc(rows, func(a, b uvRow) int {
			if c := cmp.Compare(b.count, a.count); c != 0 {
				return c
			}
			return cmp.Compare(a.ver, b.ver)
		})
		topVer := rows[0].ver
		verNum := strings.TrimPrefix(topVer, "go")
		evidence := make([]string, 0, len(rows)+1)
		affected := make([]string, 0, len(rows))
		for _, r := range rows {
			evidence = append(evidence, fmt.Sprintf("%d unpinned %s build(s)", r.count, r.ver))
			affected = append(affected, r.ver)
		}
		if upperBytes > 0 {
			evidence = append(evidence, fmt.Sprintf("%s written to throwaway uppers", formatRecBytes(int64(upperBytes))))
		}
		pinnedList := make([]string, 0, len(pinnedGoVers))
		for v := range pinnedGoVers {
			pinnedList = append(pinnedList, v)
		}
		slices.Sort(pinnedList)
		curDesc := fmt.Sprintf("%s unpinned (%d builds)", strings.Join(affected, ", "), totalBuilds)
		if len(pinnedList) > 0 {
			curDesc += "; pinned: " + strings.Join(pinnedList, ", ")
		}
		recDesc := fmt.Sprintf("Pin golang:%s by digest in sealedGo.toolchains, or align builds onto %s",
			verNum, func() string {
				if len(pinnedList) > 0 {
					return "pinned " + pinnedList[len(pinnedList)-1]
				}
				return "one pinned Go version"
			}())
		recs = append(recs, accelerationRecommendation{
			ID:          "unpinned-go-toolchain",
			Category:    "toolchains",
			Impact:      "high",
			Title:       fmt.Sprintf("Pin %s or align builds to reuse the sealed Go store", topVer),
			Summary:     fmt.Sprintf("%d CI build(s) compiled with %s without a matching pinned sealed toolchain, missing shared std and third-party module harvesting.", totalBuilds, strings.Join(affected, ", ")),
			Current:     curDesc,
			Recommended: recDesc,
			Evidence:    evidence,
			Command:     fmt.Sprintf("micropod cache policy --sealed-go-add docker.io/library/golang@<sha256-of-golang:%s>", verNum),
			Affected:    affected,
		})
	}

	// 2. Fragmented runtime & service image versions across builds.
	for _, grp := range versionGroups {
		if !grp.Fragmented {
			continue
		}
		// Skip single-count noise unless it's Go/Node/Python/Postgres/Redis or >= 3 versions.
		totalUses := 0
		vers := make([]string, 0, len(grp.Versions))
		for _, v := range grp.Versions {
			totalUses += v.Count
			vers = append(vers, v.Version)
		}
		if len(grp.Versions) < 2 {
			continue
		}
		impact := "low"
		if grp.Ecosystem == "go" || len(grp.Versions) >= 3 || totalUses >= 4 {
			impact = "medium"
		}
		if grp.Ecosystem == "go" && len(unpinnedGoVers) > 0 {
			impact = "high"
		}
		name := ecosystemDisplayName(grp.Ecosystem)
		evidence := make([]string, 0, min(len(grp.Versions), 4))
		for _, v := range grp.Versions[:min(len(grp.Versions), 4)] {
			evidence = append(evidence, fmt.Sprintf("%s (%d)", v.Version, v.Count))
		}
		recs = append(recs, accelerationRecommendation{
			ID:          "align-versions-" + grp.Ecosystem,
			Category:    "toolchains",
			Impact:      impact,
			Title:       fmt.Sprintf("Standardize %s builds on %s for higher cache reuse", name, grp.DominantVersion),
			Summary:     fmt.Sprintf("%d distinct %s versions are active on this rig (%s). Consolidating builds onto one version avoids duplicate image layers, separate toolchains, and fragmented dependency caches.", len(grp.Versions), name, strings.Join(vers[:min(len(vers), 4)], ", ")),
			Current:     fmt.Sprintf("%d %s versions (%s)", len(grp.Versions), name, strings.Join(vers[:min(len(vers), 4)], ", ")),
			Recommended: fmt.Sprintf("Align projects onto %s:%s", grp.Ecosystem, grp.DominantVersion),
			Evidence:    evidence,
			Affected:    vers,
		})
	}

	// 3. Ephemeral service tmpfs pool.
	if !tmpfsRep.Enabled && hasServiceWorkload {
		recs = append(recs, accelerationRecommendation{
			ID:          "enable-service-tmpfs",
			Category:    "storage",
			Impact:      "high",
			Title:       "Enable in-memory tmpfs for ephemeral database & broker volumes",
			Summary:     "Database/broker service containers are running on disk.ext4. Enabling an ephemeral tmpfs pool accelerates commits 2x-4x and eliminates OS-disk fsync flush pressure.",
			Current:     "service tmpfs disabled (ext4 writes/flushes)",
			Recommended: "Enable 8 GiB ephemeral service tmpfs pool",
			Evidence:    []string{"ephemeral DB/service workloads detected"},
			Command:     "micropod cache policy --ephemeral-service-tmpfs 8g",
		})
	} else if tmpfsRep.Enabled && tmpfsRep.Fallbacks > 0 {
		recs = append(recs, accelerationRecommendation{
			ID:          "expand-service-tmpfs",
			Category:    "storage",
			Impact:      "medium",
			Title:       "Expand ephemeral service tmpfs pool to prevent ext4 fallbacks",
			Summary:     fmt.Sprintf("%d ephemeral service volume(s) fell back to ext4 because the %s tmpfs pool ran low on free headroom.", tmpfsRep.Fallbacks, formatRecBytes(int64(tmpfsRep.PoolBytes))),
			Current:     fmt.Sprintf("%s pool · %d fallback(s)", formatRecBytes(int64(tmpfsRep.PoolBytes)), tmpfsRep.Fallbacks),
			Recommended: "Increase --ephemeral-service-tmpfs headroom",
			Evidence:    []string{fmt.Sprintf("%d ext4 fallback(s)", tmpfsRep.Fallbacks)},
			Command:     "micropod cache policy --ephemeral-service-tmpfs 12g",
		})
	}

	// 4. Abandoned non-cache named volumes (>72h).
	if volReuseRep.StaleNamed72h > 0 {
		impact := "medium"
		if volReuseRep.StaleCachedBytes72h >= 2<<30 {
			impact = "high"
		}
		recs = append(recs, accelerationRecommendation{
			ID:          "prune-stale-volumes",
			Category:    "storage",
			Impact:      impact,
			Title:       fmt.Sprintf("Prune %d abandoned named volume(s) untouched for 72h+", volReuseRep.StaleNamed72h),
			Summary:     fmt.Sprintf("Unreferenced non-cache named volumes are holding %s on disk.ext4. Reuse-aware pruning removes them asynchronously while keeping all %d reusable cache volumes intact.", formatRecBytes(volReuseRep.StaleCachedBytes72h), volReuseRep.ReusableCacheCount),
			Current:     fmt.Sprintf("%d stale non-cache volumes (%s)", volReuseRep.StaleNamed72h, formatRecBytes(volReuseRep.StaleCachedBytes72h)),
			Recommended: fmt.Sprintf("Prune stale volumes (keeps %d reusable caches)", volReuseRep.ReusableCacheCount),
			Evidence:    []string{fmt.Sprintf("%d stale >72h", volReuseRep.StaleNamed72h), fmt.Sprintf("%s reclaimable", formatRecBytes(volReuseRep.StaleCachedBytes72h))},
			Command:     "curl --unix-socket ~/.micropod/hvf/run/docker.sock -X POST 'http://localhost/micropod/volumes/prune?unused_for=72h&keep_caches=1&dry_run=1'",
		})
	}

	// 5. Cache bypasses via custom mounts/env vars.
	bypassMounts := skipMap["user-mount"]
	bypassEnv := skipMap["user-env"]
	if bypassMounts+bypassEnv >= 5 {
		recs = append(recs, accelerationRecommendation{
			ID:          "remove-cache-bypasses",
			Category:    "caches",
			Impact:      "medium",
			Title:       "Remove manual cache mounts to unlock shared L0 & sealed caching",
			Summary:     fmt.Sprintf("%d container cache attachment(s) were bypassed because jobs mounted their own cache volumes or overrode cache env vars, missing automatic cross-job sharing.", bypassMounts+bypassEnv),
			Current:     fmt.Sprintf("%d user-mount + %d user-env bypasses", bypassMounts, bypassEnv),
			Recommended: "Let Micropod auto-attach managed caches (remove manual GOCACHE/npm mounts)",
			Evidence:    []string{fmt.Sprintf("user-mount: %d", bypassMounts), fmt.Sprintf("user-env: %d", bypassEnv)},
		})
	}

	// 6. Emulated linux/amd64 workloads.
	if emu := skipMap["emulated-platform"]; emu > 0 {
		recs = append(recs, accelerationRecommendation{
			ID:          "avoid-emulated-amd64",
			Category:    "runtime",
			Impact:      "medium",
			Title:       "Replace emulated linux/amd64 runs with native arm64 or cross-compile",
			Summary:     fmt.Sprintf("%d container(s) ran under linux/amd64 QEMU emulation, which skips native dependency caches and runs significantly slower than native arm64.", emu),
			Current:     fmt.Sprintf("%d emulated linux/amd64 container(s)", emu),
			Recommended: "Use native linux/arm64 images or `FROM --platform=$BUILDPLATFORM` cross-compilation",
			Evidence:    []string{fmt.Sprintf("emulated-platform skips: %d", emu)},
		})
	}

	// 7. Core policy accelerators turned off.
	hasGoWorkload := attachMap["gobuild"] > 0 || len(ecoVersions["go"]) > 0 || len(unpinnedGoVers) > 0 || len(matchedGoVers) > 0
	if set.mode == sealedModeOff && hasGoWorkload {
		recs = append(recs, accelerationRecommendation{
			ID:          "enable-sealed-go",
			Category:    "toolchains",
			Impact:      "high",
			Title:       "Enable the sealed Go build store for rig-wide Go reuse",
			Summary:     "Go builds are running without a sealed Go build store. Pinning your primary Go toolchain lets every untrusted and trusted job share compiled stdlib and third-party modules.",
			Current:     "sealedGo: off",
			Recommended: "sealedGo: modules mode with pinned golang digest",
			Evidence:    []string{fmt.Sprintf("gobuild attaches: %d", attachMap["gobuild"])},
			Command:     "micropod cache policy --sealed-go-mode modules",
		})
	}
	if !pol.SharedL0 {
		recs = append(recs, accelerationRecommendation{
			ID:          "enable-shared-l0",
			Category:    "caches",
			Impact:      "high",
			Title:       "Enable shared L0 tier for gomod, npm, and pnpm",
			Summary:     "Sharing read-only L0 package downloads across all scopes avoids re-downloading identical modules per repository or job scope.",
			Current:     "sharedL0: off",
			Recommended: "sharedL0: on",
			Command:     "micropod cache policy --share-l0 on",
		})
	}
	if !pol.GoTrimpath && hasGoWorkload {
		recs = append(recs, accelerationRecommendation{
			ID:          "enable-go-trimpath",
			Category:    "caches",
			Impact:      "medium",
			Title:       "Enable automatic Go -trimpath for portable build caches",
			Summary:     "Without -trimpath, checkout directory names invalidate Go build cache keys across workspaces and CI runners.",
			Current:     "goTrimpath: off",
			Recommended: "goTrimpath: on",
			Command:     "micropod cache policy --go-trimpath on",
		})
	}
	if pol.untrustedByDefault() && !pol.ProxyUntrusted && skipMap["no-store-to-read"] >= 5 {
		recs = append(recs, accelerationRecommendation{
			ID:          "enable-proxy-untrusted",
			Category:    "caches",
			Impact:      "medium",
			Title:       "Enable proxyUntrusted so untrusted CI jobs hit L0 depproxy",
			Summary:     fmt.Sprintf("%d cache lookups missed with no-store-to-read; enabling proxyUntrusted serves untrusted builds from the verified local dependency proxy.", skipMap["no-store-to-read"]),
			Current:     "proxyUntrusted: off",
			Recommended: "proxyUntrusted: on",
			Evidence:    []string{fmt.Sprintf("no-store-to-read skips: %d", skipMap["no-store-to-read"])},
			Command:     "micropod cache policy --proxy-untrusted on",
		})
	}

	slices.SortFunc(recs, func(a, b accelerationRecommendation) int {
		if c := cmp.Compare(impactRank(a.Impact), impactRank(b.Impact)); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if recs == nil {
		recs = []accelerationRecommendation{}
	}
	if versionGroups == nil {
		versionGroups = []versionAlignmentGroup{}
	}

	score := 100
	for _, rec := range recs {
		switch rec.Impact {
		case "high":
			score -= 18
		case "medium":
			score -= 9
		default:
			score -= 4
		}
	}
	if score < 0 {
		score = 0
	}

	return recommendationsReport{
		GeneratedAt:        now.UTC().Format(time.RFC3339),
		Score:              score,
		ActiveAccelerators: accelerators,
		Recommendations:    recs,
		VersionGroups:      versionGroups,
	}
}

// GET /micropod/recommendations (host-facing watch route)
func (s *dockerEngine) recommendationsRoute(w http.ResponseWriter, r *http.Request) error {
	if !cacheOriginOf(r.Context()).hostFacing {
		return fail(http.StatusForbidden, "only the machine's own socket reads acceleration recommendations")
	}
	writeJSON(w, http.StatusOK, s.buildRecommendations(r.Context(), time.Now()))
	return nil
}
