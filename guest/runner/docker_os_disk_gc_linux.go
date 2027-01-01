package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	control "github.com/moby/buildkit/api/services/control"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Adaptive OS-disk pressure GC keeps the guest OS disk (/var/lib/containerd
// and BuildKit cache) from filling up with stale unused images and old build
// cache layers while active containers keep running.
//
// Two watermarks govern how aggressively it reclaims:
//   - soft (< max(15% of total, 12 GiB)): prunes unused BuildKit cache older
//     than 1h, then images unused for 30m, least recently used first, until
//     free space reaches the recovery target (max(25% of total, 18 GiB)).
//   - hard (< max(10% of total, 6 GiB)): prunes all unused BuildKit cache
//     older than 5m, then images unused for 5m, least recently used first.
//
// An image's age is the time since it was last used on this machine
// (docker_image_use_linux.go), never since it was built: a job's pull of an
// image published a year ago has just used it. In-use images (referenced by
// any running or stopped container), images that a job still here has a name
// for, and named volumes are never touched. After reclaiming space, it
// notifies the OS-disk fstrim path so macOS APFS immediately recovers the
// freed extents.

type osDiskGCLevel int

const (
	osDiskGCOK osDiskGCLevel = iota
	osDiskGCSoft
	osDiskGCHard
)

func (l osDiskGCLevel) String() string {
	switch l {
	case osDiskGCSoft:
		return "soft"
	case osDiskGCHard:
		return "hard"
	default:
		return "ok"
	}
}

type osDiskGCPlan struct {
	level         osDiskGCLevel
	targetFree    uint64
	needBytes     uint64
	buildKeepDur  time.Duration
	buildPruneAll bool
	imageGraceAge time.Duration
}

// osDiskGCSpace reads the OS disk's total and free bytes (swapped in tests).
var osDiskGCSpace = func() (total, free uint64, ok bool) { return statfsBytes(engineRoot) }

var (
	osDiskGCPollInterval = 30 * time.Second
	osDiskGCSoftMinGap   = 2 * time.Minute
	osDiskGCHardMinGap   = 30 * time.Second
	osDiskGCFruitlessGap = 10 * time.Minute
	osDiskGCNow          = time.Now
)

// osDiskGCPolicy classifies OS-disk free space into OK, soft, or hard pressure
// and computes the recovery target and recency grace windows.
func osDiskGCPolicy(total, free uint64) osDiskGCPlan {
	if total == 0 {
		return osDiskGCPlan{level: osDiskGCOK}
	}
	hardFloor := max(total*10/100, uint64(6<<30))
	softFloor := max(total*15/100, uint64(12<<30))
	target := max(total*25/100, uint64(18<<30))
	// For small synthetic/test disks, scale floors proportionally so they never
	// exceed the disk itself.
	if total < 32<<30 {
		hardFloor = total * 10 / 100
		softFloor = total * 15 / 100
		target = total * 25 / 100
	}
	if hardFloor >= total {
		hardFloor = total / 4
	}
	if softFloor >= total {
		softFloor = total / 3
	}
	if target > total/2 {
		target = total / 2
	}
	if free < hardFloor {
		need := uint64(0)
		if target > free {
			need = target - free
		}
		return osDiskGCPlan{
			level:         osDiskGCHard,
			targetFree:    target,
			needBytes:     need,
			buildKeepDur:  5 * time.Minute,
			buildPruneAll: true,
			imageGraceAge: 5 * time.Minute,
		}
	}
	if free < softFloor {
		need := uint64(0)
		if target > free {
			need = target - free
		}
		return osDiskGCPlan{
			level:         osDiskGCSoft,
			targetFree:    target,
			needBytes:     need,
			buildKeepDur:  time.Hour,
			buildPruneAll: false,
			imageGraceAge: 30 * time.Minute,
		}
	}
	return osDiskGCPlan{level: osDiskGCOK, targetFree: target}
}

type osDiskGCResult struct {
	level          osDiskGCLevel
	buildReclaimed uint64
	imagesRemoved  int
	imageReclaimed uint64
}

func (r osDiskGCResult) totalReclaimed() uint64 {
	return r.buildReclaimed + r.imageReclaimed
}

// runOSDiskPressureGC watches OS-disk free space and runs adaptive GC passes
// whenever free space drops below the soft or hard watermark.
func (s *dockerEngine) runOSDiskPressureGC(ctx context.Context) {
	tick := time.NewTicker(osDiskGCPollInterval)
	defer tick.Stop()
	var (
		lastRun       time.Time
		lastStaleScan time.Time
		fruitless     bool
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.imageUses.save()
			now := osDiskGCNow()
			if lastStaleScan.IsZero() || now.Sub(lastStaleScan) >= staleTestcontainerSweepGap {
				lastStaleScan = now
				s.pruneStaleTestcontainers(ctx)
			}
			total, free, ok := osDiskGCSpace()
			if !ok {
				continue
			}
			plan := osDiskGCPolicy(total, free)
			if plan.level == osDiskGCOK {
				fruitless = false
				continue
			}
			gap := osDiskGCSoftMinGap
			if plan.level == osDiskGCHard {
				gap = osDiskGCHardMinGap
			}
			if fruitless {
				gap = max(gap, osDiskGCFruitlessGap)
			}
			if !lastRun.IsZero() && osDiskGCNow().Sub(lastRun) < gap {
				continue
			}
			res := s.runOSDiskPressureGCPass(ctx, plan)
			lastRun = osDiskGCNow()
			fruitless = res.totalReclaimed() == 0 && res.imagesRemoved == 0
		}
	}
}

// runOSDiskPressureGCPass executes one adaptive OS-disk pressure pass:
//  1. Prune unused BuildKit cache layers older than plan.buildKeepDur.
//  2. Re-check OS-disk free space; if still below target, prune the images no
//     job names that were not used for plan.imageGraceAge, least recently used
//     first, until reclaimed >= remaining need.
//  3. Notify the OS-disk fstrim tracker so APFS recovers the freed extents.
func (s *dockerEngine) runOSDiskPressureGCPass(ctx context.Context, plan osDiskGCPlan) osDiskGCResult {
	res := osDiskGCResult{level: plan.level}
	if plan.level == osDiskGCOK {
		return res
	}
	passCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	// Step 1: Prune unused BuildKit build cache first (cheapest to rebuild and
	// never breaks running containers).
	if s.buildkitSocket != "" {
		res.buildReclaimed = s.pruneBuildCacheForOSPressure(passCtx, plan)
	}

	// Re-check disk space before touching unused images.
	_, freeAfterBuild, ok := osDiskGCSpace()
	remainingNeed := plan.needBytes
	if ok {
		if freeAfterBuild >= plan.targetFree {
			remainingNeed = 0
		} else {
			remainingNeed = plan.targetFree - freeAfterBuild
		}
	} else if res.buildReclaimed >= remainingNeed {
		remainingNeed = 0
	} else {
		remainingNeed -= res.buildReclaimed
	}

	// Step 2: If still short of targetFree, prune the least recently used
	// images that are past the recency grace window.
	if remainingNeed > 0 && s.node.images != nil {
		removed, reclaimed := s.pruneUnusedImagesForOSPressure(passCtx, plan.imageGraceAge, remainingNeed)
		res.imagesRemoved = removed
		res.imageReclaimed = reclaimed
	}

	if total := res.totalReclaimed(); total > 0 || res.imagesRemoved > 0 {
		if total > 0 {
			s.noteOSDiskFreed(total)
		}
		s.janitorOSDiskReclaim(passCtx)
		log.Printf("os-disk pressure gc (%s): reclaimed %d MiB build cache + %d unused image(s) (%d MiB)",
			plan.level, res.buildReclaimed>>20, res.imagesRemoved, res.imageReclaimed>>20)
	}
	return res
}

func (s *dockerEngine) pruneBuildCacheForOSPressure(ctx context.Context, plan osDiskGCPlan) uint64 {
	bk, done, err := dialBuildKitPrune(ctx)
	if err != nil {
		return 0
	}
	defer done()
	req := &control.PruneRequest{
		All:          plan.buildPruneAll,
		KeepDuration: int64(plan.buildKeepDur),
		MinFreeSpace: int64(plan.targetFree),
	}
	stream, err := bk.Prune(ctx, req)
	if err != nil {
		return 0
	}
	var reclaimed uint64
	var deleted int
	for {
		rec, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}
		deleted++
		if sz := rec.GetSize(); sz > 0 {
			reclaimed += uint64(sz)
		}
	}
	if deleted > 0 || reclaimed > 0 {
		noteBuildCacheChanged()
	}
	return reclaimed
}

type osPressureImageCandidate struct {
	row     *cri.Image
	lastUse time.Time
	written time.Time // when a record of it was last written: breaks a tie
	size    uint64
}

func (s *dockerEngine) pruneUnusedImagesForOSPressure(ctx context.Context, graceAge time.Duration, needBytes uint64) (int, uint64) {
	release, err := s.dropImageNames(ctx, "os-disk pressure gc")
	if err != nil {
		return 0, 0
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()

	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	listed, err := s.node.images.ListImages(listCtx, &cri.ListImagesRequest{})
	if err != nil {
		return 0, 0
	}
	catalog, err := s.node.imageStore.List(imageMetadataContext(listCtx), &images.ListImagesRequest{})
	if err != nil {
		return 0, 0
	}
	rows, _, err := s.node.visibleDockerImageNamesWithCatalog(listCtx, listed.GetImages(), catalog)
	if err != nil || len(rows) == 0 {
		return 0, 0
	}
	records := indexImageRecords(catalog.GetImages())
	sockets, headers := s.socketFamilies(), s.headerFamilies()
	cutoff := osDiskGCNow().Add(-graceAge)

	var candidates []osPressureImageCandidate
	for _, row := range rows {
		named := records.of(row)
		written := lastWritten(named)
		lastUse := s.imageUses.lastUse(row.GetId(), written)
		if lastUse.After(cutoff) {
			continue // a job may be between two containers of it
		}
		if jobNames(named, sockets, headers, lastUse) {
			continue // a job that is still here may run it again
		}
		if _, err := s.imageIDRemovalUsage(ctx, row.GetId(), false); err != nil {
			var api apiError
			if errors.As(err, &api) && api.code == http.StatusConflict {
				continue // referenced by an active or stopped container
			}
			continue
		}
		candidates = append(candidates, osPressureImageCandidate{
			row:     row,
			lastUse: lastUse,
			written: written,
			size:    row.GetSize(),
		})
	}
	if len(candidates) == 0 {
		return 0, 0
	}
	// Evict the least recently used images first; break ties by the record's
	// age, then by largest size first.
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if !a.lastUse.Equal(b.lastUse) {
			return a.lastUse.Before(b.lastUse)
		}
		if !a.written.Equal(b.written) {
			return a.written.Before(b.written)
		}
		return a.size > b.size
	})

	var (
		removedCount int
		reclaimedEst uint64
	)
	for _, c := range candidates {
		if reclaimedEst >= needBytes {
			break
		}
		ok := true
		for _, tag := range c.row.GetRepoTags() {
			if _, err := s.removeImageTag(ctx, tag, false); err != nil {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if len(c.row.GetRepoTags()) != 0 {
			s.node.awaitCRIUntagged(ctx, c.row.GetId())
		}
		if _, err := s.removeUnusedImageID(ctx, c.row.GetId(), true); err != nil {
			continue
		}
		removedCount++
		reclaimedEst += c.size
	}
	releaseOnce()
	if removedCount > 0 {
		if err := s.node.collectGarbage(ctx); err != nil {
			log.Printf("os-disk pressure gc: collect garbage: %v", err)
		}
	}
	return removedCount, reclaimedEst
}
