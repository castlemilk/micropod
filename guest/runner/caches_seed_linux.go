package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// The sealed Go store's seeder: what it seeds, when, and what it does with
// the result. The engine is the only thing that starts a seed and the only
// thing that publishes one (caches_sealed_linux.go); no Docker API call,
// label or container can ask it to write anything. What a container can do
// is be a reader that missed: at its exit the engine reads its go.mod (data,
// never code) and the import paths of the third-party packages it compiled
// itself (recovered from its own private upper), and may queue a batch that
// compiles those packages from checksum-verified public module source.
//
// A seed runs only out of idle time: it starts after seedIdleWindow of a
// machine whose other work keeps fewer than seedIdleBusyCPUs busy, with no
// container being created or started and CPU pressure low; it is frozen
// (cgroup.freeze) whenever the machine gets busier and thawed after
// seedThawWindow of quiet; it runs at cpu.weight 1 with a CPU quota.

const (
	seedIdleWindow     = 30 * time.Second
	seedThawWindow     = 10 * time.Second
	seedPressureCPU    = 20.0
	seedHarvestMinimum = 50 // entries in a reader's upper before it is a miss worth a look
	// Limits of one batch.
	seedMaxPackages      = 3000
	seedMaxRequires      = 2000
	seedMaxDownload      = 1 << 30
	seedMaxOutput        = 2 << 30
	seedMaxCPUSeconds    = 600
	seedMaxRunning       = 60 * time.Minute // unfrozen time
	seedMaxElapsed       = 6 * time.Hour    // frozen time included
	seedMemoryBytes      = 4 << 30
	seedPids             = 4096
	seedFailedFor        = 24 * time.Hour
	seedBackoffBase      = 5 * time.Minute
	seedBackoffMax       = 6 * time.Hour
	seedPendingHarvests  = 2
	seedHarvestScanBytes = 1 << 30
	seedUID              = 64000
)

// Harvest results (goViewState.Harvest, cache_sealed_harvest_total).
const (
	harvestQueued         = "queued"
	harvestKnown          = "known"
	harvestBelowThreshold = "below-threshold"
	harvestStdOnly        = "std-only"
	harvestNotPinned      = "not-pinned"
	harvestEnvPrivate     = "env-private"
	harvestNoGoMod        = "no-go.mod"
	harvestRefused        = "refused-"
	harvestRateLimited    = "rate-limited"
	harvestBusy           = "busy"
	harvestNoCacheOnly    = "depproxy-no-cache-only"
	harvestNoThirdParty   = "no-third-party"
	harvestNotRun         = "not-run"
	harvestNoSealedLowers = "no-sealed-lower"
)

// seedJob is one batch to seed.
type seedJob struct {
	id, key, imageID, ref string
	kind                  string // std or modules
	config                string
	series                string
	scope                 string
	goDirective           string
	requires              []modRequire
	requireDigest         string
	packages              []string
	// modules: the module versions of packages (sealedBatch.Modules); over:
	// the batches of the modules generation the seed was built over
	// (sealedBatch.Over is those of them that hold its modules).
	modules, over []string
	queued        time.Time
	// notBefore: a batch put back because it would not fit the budget
	// (seedDeferred) waits until then; it is no failure.
	notBefore time.Time
}

func (j *seedJob) label() string {
	return fmt.Sprintf("%s/%s %s %s", j.key[:12], j.series, j.kind, j.config)
}

// sealedKeyInfo is a pinned toolchain the policy names and the image it
// resolved to.
type sealedKeyInfo struct {
	ref, imageID, goVersion string
}

// sealedSeeder runs the queue. One per engine.
type sealedSeeder struct {
	engine *dockerEngine
	mu     sync.Mutex
	keys   map[string]sealedKeyInfo // key -> pinned toolchain
	queue  []*seedJob
	// running is the seed in progress (nil when none).
	running *seedJob
	// completed modules seeds, for the hourly budgets: time and scope.
	completed []seedDone
	pending   int // reader uppers being scanned
	// lastUse: key -> batch -> unix time a reader last used it, written to
	// state.json with the next publish or janitor tick.
	lastUse   map[string]map[string]int64
	cacheOnly struct {
		ok bool
		at time.Time
	}
	lastRefused map[string]string
	// unpinnedSince: a key on disk the policies read from the file have not
	// pinned, since when (collect's grace for a policy that pins nothing).
	unpinnedSince map[string]time.Time
	// demandRace records keys whose readers compiled with -race so std+modules
	// for sealedConfigRace are seeded on demand when the policy did not pin an
	// explicit configs list (zero cost on rigs that never run `go test -race`).
	demandRace map[string]bool
	// collectDue: a seed ended, so the next round collects.
	collectDue atomic.Bool
	wake       chan struct{}
	metrics    sealedMetrics
	// runner, harvestRoot, now and needFree are swapped in tests.
	runner      func(ctx context.Context, spec seedPodSpec, mon *seedMonitor) (seedPodResult, error)
	harvestRoot string
	now         func() time.Time
	// needFree is what a seed must leave free above the policy's floor.
	needFree uint64
}

type seedDone struct {
	at    time.Time
	scope string
}

// sealedSeed is the engine's seeder, nil until serveEngine starts it (and in
// tests that make their own).
var sealedSeed *sealedSeeder

func newSealedSeeder(s *dockerEngine) *sealedSeeder {
	q := &sealedSeeder{engine: s, keys: map[string]sealedKeyInfo{}, lastUse: map[string]map[string]int64{}, wake: make(chan struct{}, 1),
		harvestRoot: filepath.Join(engineRoot, "sealed-harvest"), now: time.Now, lastRefused: map[string]string{}, unpinnedSince: map[string]time.Time{},
		demandRace: map[string]bool{}, needFree: seedMaxOutput + seedMaxDownload}
	q.runner = func(ctx context.Context, spec seedPodSpec, mon *seedMonitor) (seedPodResult, error) {
		return s.node.runSeedPod(ctx, spec, mon)
	}
	return q
}

func (q *sealedSeeder) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// run is the seeder's loop: every few seconds it brings the pinned keys up to
// the policy, queues the std batches a key lacks, starts the next batch once
// the machine has been idle long enough, and collects old generations. A
// batch runs beside the loop, so the keys, GC and retirement keep up with
// the policy while it runs, and a seed the policy stops wanting is stopped
// (seedMonitor.unwanted) and never published (seed).
func (q *sealedSeeder) run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	idleSince := time.Time{}
	lastGC := time.Time{}
	// The keys at once, not after the first tick: a reader that exits in
	// the engine's first seconds is otherwise taken for one of an unpinned
	// toolchain (seen on the throwaway machine: 16 of them).
	q.poke()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-q.wake:
		}
		if cacheDiskUnavailable() != "" {
			continue
		}
		set, read := q.refresh(ctx)
		if time.Since(lastGC) > janitorInterval || q.collectDue.Swap(false) {
			q.collect(set, read)
			lastGC = time.Now()
		}
		if set.mode == sealedModeOff {
			idleSince = time.Time{}
			continue
		}
		q.queueStd(set)
		job := q.peek(set)
		if job == nil {
			idleSince = time.Time{}
			continue
		}
		if !q.readyToStart(set, q.now(), &idleSince) {
			continue
		}
		q.take(job)
		go func() {
			q.execute(ctx, job, set)
			q.collectDue.Store(true)
			q.poke()
		}()
	}
}

// refresh is one round's policy: it reads the policy (and whether it was
// read from the file) and brings the pinned keys up to it.
func (q *sealedSeeder) refresh(ctx context.Context) (sealedSettings, bool) {
	pol, read := q.engine.cachePolicy.getRead()
	set := pol.sealed()
	q.syncKeys(ctx, set)
	return set, read
}

// Why a running seed is stopped, or its batch not published, when the policy
// stopped wanting it (unwanted).
const (
	seedStopOff      = "off"
	seedStopUnpinned = "unpinned"
)

// unwanted says why batch j must not go on under the policy as it is now
// ("" when it may): the store or the batch's kind is switched off, or no
// pinned toolchain names its image any more. It reads the policy itself,
// not the seeder's keys, so it holds while the loop has not caught up.
func (q *sealedSeeder) unwanted(j *seedJob) string {
	set := q.engine.cachePolicy.get().sealed()
	switch {
	case set.mode == sealedModeOff:
		return seedStopOff
	case j.kind == "modules" && (set.mode != sealedModeModules || set.modulesWhyNot != ""):
		return seedStopOff
	case !contains(set.toolchains, j.ref):
		return seedStopUnpinned
	}
	return ""
}

// creatingOrStarting reports whether any container create or start is in flight.
func (q *sealedSeeder) creatingOrStarting() bool {
	s := q.engine
	return s.capacity.creating.Load() > 0 || s.capacity.starting.Load() > 0
}

// cpuQuiet reports whether CPU utilization and CPU PSI leave room for a seed,
// independent of momentary container create/start pulses.
func (q *sealedSeeder) cpuQuiet(set sealedSettings) bool {
	k := q.engine.capacity.latest()
	busy := k.cpuBusyFraction * float64(k.cpus)
	if busy >= float64(set.idleBusyCPUs) {
		return false
	}
	if p, ok := k.psi["cpu"]; ok && p.Some.Avg10 >= seedPressureCPU {
		return false
	}
	return true
}

// readyToStart advances idleSince across sustained cpuQuiet periods and reports
// whether a queued batch may launch now. High CPU or PSI resets idleSince, while
// a momentary container create/start only defers the launch tick without wiping
// out an already-accumulated quiet window on a lightly loaded multi-core rig.
func (q *sealedSeeder) readyToStart(set sealedSettings, now time.Time, idleSince *time.Time) bool {
	if !q.cpuQuiet(set) {
		*idleSince = time.Time{}
		return false
	}
	if idleSince.IsZero() {
		*idleSince = now
	}
	if now.Sub(*idleSince) < seedIdleWindow {
		return false
	}
	if q.creatingOrStarting() {
		return false
	}
	*idleSince = time.Time{}
	return true
}

// idle reports whether the machine's other work leaves room for a seed: busy
// CPUs below seedIdleBusyCPUs, CPU pressure below seedPressureCPU, and no
// container being created or started.
func (q *sealedSeeder) idle(set sealedSettings) bool {
	return !q.creatingOrStarting() && q.cpuQuiet(set)
}

// busy reports whether a running seed must freeze: the machine's work other
// than the seed (seedCPUs its own CPU rate) keeps at least seedFreezeBusyCPUs
// busy, CPU pressure is high, or a container is being created or started.
func (q *sealedSeeder) busy(set sealedSettings, seedCPUs float64) bool {
	s := q.engine
	if s.capacity.creating.Load() > 0 || s.capacity.starting.Load() > 0 {
		return true
	}
	k := s.capacity.latest()
	others := k.cpuBusyFraction*float64(k.cpus) - seedCPUs
	if others >= float64(set.freezeBusyCPUs) {
		return true
	}
	p, ok := k.psi["cpu"]
	return ok && p.Some.Avg10 >= seedPressureCPU
}

// syncKeys resolves every toolchain the policy pins to its local image (CRI
// ImageStatus by digest; a missing one is pulled by digest, which is
// content-addressed), holds that image against deletion through the Docker
// API (containerd's pinned label, which every removal path refuses), and
// records the key. A key on disk the policy no longer pins is retired by the
// next collect.
func (q *sealedSeeder) syncKeys(ctx context.Context, set sealedSettings) {
	keys := map[string]sealedKeyInfo{}
	for _, ref := range set.toolchains {
		id, err := q.engine.node.resolvePinnedToolchain(ctx, ref, set.mode != sealedModeOff)
		if err != nil {
			q.logRefusedOnce("resolve "+ref, fmt.Sprintf("sealed gobuild: toolchain %s: %v", ref, err))
			if id == "" {
				continue
			}
		}
		key := sealedKeyOf(id)
		if key == "" {
			continue
		}
		info := sealedKeyInfo{ref: ref, imageID: id}
		q.mu.Lock()
		if old, ok := q.keys[key]; ok {
			info.goVersion = old.goVersion
		}
		q.mu.Unlock()
		if info.goVersion == "" {
			sealedStateMu.Lock()
			for _, b := range loadSealedState(key).Batches {
				if b.Kind == "std" && b.Status == "published" && b.Reason != "" && strings.HasPrefix(b.Reason, "go") {
					info.goVersion = b.Reason
				}
			}
			sealedStateMu.Unlock()
		}
		keys[key] = info
	}
	q.mu.Lock()
	q.keys = keys
	// A batch queued for a toolchain the policy no longer pins goes: it
	// would publish into a key that is being retired.
	kept := q.queue[:0]
	for _, j := range q.queue {
		if _, ok := keys[j.key]; ok {
			kept = append(kept, j)
		}
	}
	q.queue = kept
	q.metrics.queueDepth.Store(int64(len(q.queue)))
	q.mu.Unlock()
}

func (q *sealedSeeder) logRefusedOnce(what, msg string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lastRefused[what] == msg {
		return
	}
	q.lastRefused[what] = msg
	log.Print(msg)
}

// pinnedKey is the key of a container's image when the policy pins it.
func (q *sealedSeeder) pinnedKey(imageID string) (string, sealedKeyInfo, bool) {
	key := sealedKeyOf(imageID)
	q.mu.Lock()
	defer q.mu.Unlock()
	info, ok := q.keys[key]
	return key, info, ok && key != ""
}

// pinnedKeyByGoVersion finds an owner-pinned toolchain key whose probed Go
// compiler version matches goVersion (e.g. "go1.27.4"), sorted deterministically
// by key. Used so an unpinned CI runner container (such as a GitHub Actions
// runner image installing Go into /opt/hostedtoolcache) can safely trigger
// third-party module harvesting against the owner's pinned toolchain image
// without ever executing the unpinned container image in the seeder.
func (q *sealedSeeder) pinnedKeyByGoVersion(goVersion string) (string, sealedKeyInfo, bool) {
	if goVersion == "" {
		return "", sealedKeyInfo{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var matchKey string
	var matchInfo sealedKeyInfo
	for k, info := range q.keys {
		if info.goVersion == goVersion && (matchKey == "" || k < matchKey) {
			matchKey, matchInfo = k, info
		}
	}
	return matchKey, matchInfo, matchKey != ""
}

// queueStd queues the std batch of every configuration of every pinned key
// that has none published (and none failing).
func (q *sealedSeeder) queueStd(set sealedSettings) {
	q.mu.Lock()
	keys := make(map[string]sealedKeyInfo, len(q.keys))
	for k, v := range q.keys {
		keys[k] = v
	}
	demandRace := make(map[string]bool, len(q.demandRace))
	for k, v := range q.demandRace {
		demandRace[k] = v
	}
	q.mu.Unlock()
	for key, info := range keys {
		configs := set.configs
		if !set.configsExplicit && set.mode == sealedModeModules && demandRace[key] && !slices.Contains(configs, sealedConfigRace) {
			configs = append(append([]string(nil), configs...), sealedConfigRace)
		}
		var due []string
		sealedStateMu.Lock()
		st := loadSealedState(key)
		for _, config := range configs {
			id := seedBatchID("std", config, key, "", nil)
			b := st.Batches[id]
			if b == nil || b.Status != "published" && (b.FailedUntil <= q.now().Unix() || isStaleIndexRefusal(b)) {
				due = append(due, config)
			}
		}
		sealedStateMu.Unlock()
		for _, config := range due {
			id := seedBatchID("std", config, key, "", nil)
			q.enqueue(&seedJob{id: id, key: key, imageID: info.imageID, ref: info.ref, kind: "std", config: config, series: sealedSeriesStd, queued: q.now()})
		}
	}
}

// seedBatchID names a batch by everything that decides what it compiles.
func seedBatchID(kind, config, key, requireDigest string, packages []string) string {
	h := sha256.New()
	fmt.Fprintf(h, "v1\x00%s\x00%s\x00%s\x00%s\x00", kind, config, key, requireDigest)
	for _, p := range packages {
		fmt.Fprintf(h, "%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// enqueue adds a batch unless one of that id is queued or running.
func (q *sealedSeeder) enqueue(j *seedJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running != nil && q.running.id == j.id {
		return false
	}
	for _, x := range q.queue {
		if x.id == j.id {
			return false
		}
	}
	q.queue = append(q.queue, j)
	q.metrics.queueDepth.Store(int64(len(q.queue)))
	return true
}

// peek is the next batch to run: std first (a key's modules batches build
// over its std generation), then modules batches round-robin by the scope
// that asked, each scope held to its hourly budget and all of them to the
// machine's.
func (q *sealedSeeder) peek(set sealedSettings) *seedJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running != nil {
		return nil
	}
	now := q.now()
	for _, j := range q.queue {
		if _, pinned := q.keys[j.key]; j.kind == "std" && pinned && q.retryDue(j, now) {
			return j
		}
	}
	if set.mode != sealedModeModules || set.modulesWhyNot != "" {
		return nil
	}
	hour := now.Add(-time.Hour)
	total, byScope := 0, map[string]int{}
	lastScope := map[string]time.Time{}
	for _, d := range q.completed {
		if d.at.After(hour) {
			total++
			byScope[d.scope]++
		}
		if d.at.After(lastScope[d.scope]) {
			lastScope[d.scope] = d.at
		}
	}
	if total >= set.seedsPerHour {
		return nil
	}
	var best *seedJob
	for _, j := range q.queue {
		if _, pinned := q.keys[j.key]; j.kind != "modules" || !pinned || byScope[j.scope] >= set.seedsPerScopeHour || !q.retryDue(j, now) {
			continue
		}
		if !stdPublished(j.key, j.config) {
			continue
		}
		// The scope that seeded least recently goes first.
		if best == nil || lastScope[j.scope].Before(lastScope[best.scope]) {
			best = j
		}
	}
	return best
}

func stdPublished(key, config string) bool {
	sealedStateMu.Lock()
	defer sealedStateMu.Unlock()
	st := loadSealedState(key)
	b := st.Batches[seedBatchID("std", stdConfigFor(config), key, "", nil)]
	return b != nil && b.Status == "published"
}

// stdConfigFor is the std configuration a modules batch of config builds over.
func stdConfigFor(config string) string { return config }

// isStaleIndexRefusal reports whether a std batch failed once on an older
// engine whose seed overlay mounted with kernel-default index=Y over a
// hardlinked generation. Both queueStd and retryDue treat it as immediately
// retryable so the batch heals on upgrade instead of waiting out FailedUntil.
func isStaleIndexRefusal(b *sealedBatch) bool {
	return b != nil && b.Status == "failed" && b.Failures == 1 && strings.HasSuffix(b.Reason, " has 2 links")
}

func (q *sealedSeeder) retryDue(j *seedJob, now time.Time) bool {
	if now.Before(j.notBefore) {
		return false
	}
	sealedStateMu.Lock()
	defer sealedStateMu.Unlock()
	b := loadSealedState(j.key).Batches[j.id]
	return b == nil || b.FailedUntil <= now.Unix() || (j.kind == "std" && isStaleIndexRefusal(b))
}

func (q *sealedSeeder) take(j *seedJob) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, x := range q.queue {
		if x == j {
			q.queue = append(q.queue[:i], q.queue[i+1:]...)
			break
		}
	}
	q.running = j
	q.metrics.queueDepth.Store(int64(len(q.queue)))
}

// seedOutcome is how one batch ended.
type seedOutcome struct {
	status        string // published, nothing-new, failed, deferred
	reason        string
	deterministic bool
	gen           string
	files, bytes  uint64
	cpuSeconds    float64
	frozenSeconds float64
}

// seedDeferFor is how long a batch that would not fit the budget waits
// before it is looked at again.
const seedDeferFor = 10 * time.Minute

// execute runs one batch and records it. A failure never touches current.
func (q *sealedSeeder) execute(ctx context.Context, j *seedJob, set sealedSettings) {
	begin := time.Now()
	out, res := q.seed(ctx, j, set)
	q.mu.Lock()
	q.running = nil
	if j.kind == "modules" && (out.status == "published" || out.status == "nothing-new" || out.status == "failed" && out.deterministic) {
		q.completed = append(q.completed, seedDone{at: q.now(), scope: j.scope})
		if len(q.completed) > 256 {
			q.completed = q.completed[len(q.completed)-256:]
		}
	}
	q.mu.Unlock()
	q.metrics.recordSeed(j.kind, out)
	if out.status == "deferred" {
		// Nothing ran: the batch waits for room, and no failure is counted.
		j.notBefore = q.now().Add(seedDeferFor)
		q.enqueue(j)
		log.Printf("sealed seed deferred key=%s batch=%s kind=%s config=%s scope=%s reason=%s", j.key[:12], j.id, j.kind, j.config, j.scope, out.reason)
		return
	}
	goVersion := ""
	sealedStateMu.Lock()
	st := loadSealedState(j.key)
	st.Ref, st.ImageID = j.ref, j.imageID
	b := st.Batches[j.id]
	if b == nil {
		b = &sealedBatch{ID: j.id, Kind: j.kind, Config: j.config, Series: j.series, Scope: j.scope, RequireDigest: j.requireDigest, Packages: j.packages}
		st.Batches[j.id] = b
	}
	if j.kind == "modules" {
		b.Modules = j.modules
		// What it was built over that holds a module version it requires.
		need := map[string]bool{}
		for _, r := range j.requires {
			need[r.Path+"@"+r.Version] = true
		}
		b.Over = nil
		for _, id := range j.over {
			if o := st.Batches[id]; o != nil && id != j.id && slices.ContainsFunc(o.Modules, func(m string) bool { return need[m] }) {
				b.Over = append(b.Over, id)
			}
		}
	}
	b.CPUSeconds += out.cpuSeconds
	b.FrozenSeconds += out.frozenSeconds
	b.FailedPackages, b.Dropped, b.Errors = res.FailedPackages, res.Dropped, res.Errors
	requeue := false
	switch out.status {
	case "published", "nothing-new":
		b.Status, b.Gen, b.Published, b.LastUsed = "published", out.gen, q.now().Unix(), q.now().Unix()
		b.Files, b.Bytes = out.files, out.bytes
		b.Reason, b.Deterministic, b.FailedUntil, b.Failures = "", false, 0, 0
		if j.kind == "std" && res.GoVersion != "" {
			b.Reason = res.GoVersion
			goVersion = res.GoVersion
		}
		if out.reason != "" {
			// A cap hit published what it had: the rest is tried again.
			b.Failures++
			b.FailedUntil = q.now().Add(seedBackoff(b.Failures)).Unix()
			b.Reason = out.reason
			requeue = true
		}
	default:
		if b.Status != "published" {
			b.Status = "failed"
		}
		b.Reason, b.Deterministic = out.reason, out.deterministic
		b.Failures++
		if out.deterministic {
			b.FailedUntil = q.now().Add(seedFailedFor).Unix()
		} else {
			b.FailedUntil = q.now().Add(seedBackoff(b.Failures)).Unix()
			requeue = true
		}
	}
	if err := saveSealedState(j.key, st); err != nil {
		log.Printf("sealed gobuild %s: save state: %v", j.key[:12], err)
	}
	sealedStateMu.Unlock()
	// The seeder's own lock after the state's is released: peek takes them
	// the other way round.
	if goVersion != "" {
		q.mu.Lock()
		if info, ok := q.keys[j.key]; ok {
			info.goVersion = goVersion
			q.keys[j.key] = info
		}
		q.mu.Unlock()
	}
	if requeue {
		q.enqueue(j)
	}
	if out.status == "failed" {
		log.Printf("sealed seed failed key=%s batch=%s kind=%s config=%s scope=%s reason=%s deterministic=%t cpu_s=%.1f frozen_s=%.0f elapsed_s=%.1f",
			j.key[:12], j.id, j.kind, j.config, j.scope, out.reason, out.deterministic, out.cpuSeconds, out.frozenSeconds, time.Since(begin).Seconds())
	} else {
		log.Printf("sealed seed %s key=%s batch=%s kind=%s config=%s scope=%s gen=%s files=%d bytes=%d packages=%d failed_packages=%d cpu_s=%.1f frozen_s=%.0f elapsed_s=%.1f%s",
			out.status, j.key[:12], j.id, j.kind, j.config, j.scope, out.gen, out.files, out.bytes, res.Selected, len(res.FailedPackages), out.cpuSeconds, out.frozenSeconds, time.Since(begin).Seconds(),
			map[bool]string{true: " partial=" + out.reason, false: ""}[out.reason != ""])
	}
}

func seedBackoff(failures int) time.Duration {
	d := seedBackoffBase
	for i := 1; i < failures && d < seedBackoffMax; i++ {
		d *= 2
	}
	return min(d, seedBackoffMax)
}

// seed runs one batch: a staging view over the generations it builds on, the
// seed pod, validation, eviction within the budget, publish. It returns how
// the batch ended and the helper's report.
func (q *sealedSeeder) seed(ctx context.Context, j *seedJob, set sealedSettings) (seedOutcome, seedHelperResult) {
	fail := func(reason string, deterministic bool) (seedOutcome, seedHelperResult) {
		return seedOutcome{status: "failed", reason: reason, deterministic: deterministic}, seedHelperResult{}
	}
	if err := sealedFreeSpaceFor(q.engine.cachePolicy.get(), q.needFree); err != nil {
		return fail("disk: "+err.Error(), false)
	}
	// A batch that could not be published even after every eviction the
	// budget allows (or while the modules generation evicting would free is
	// held by a running view) waits, before its pod spends anything.
	if _, err := q.evictionsFor(j, q.seedEstimateBytes(j, set), set); err != nil {
		return seedOutcome{status: "deferred", reason: err.Error()}, seedHelperResult{}
	}
	var relayBase, relayFallback string
	if j.kind == "modules" {
		localProxy := ""
		if builtinDepproxy != nil && builtinDepproxy.running.Load() {
			localProxy = fmt.Sprintf("http://127.0.0.1:%d/go", depProxyListenPort)
		}
		rigProxy := firstProxyURL(q.engine.cachePolicy.get().GoProxy)
		// Query the in-guest caches.ext4-backed depproxy FIRST (serving proxy/go,
		// 8+ GiB scopes/global/gomod, and proxy/sumdb with zero VM exits) and fall
		// back to the host rig depcache on local miss.
		primary, secondary := rigProxy, ""
		if localProxy != "" {
			primary = localProxy
			if rigProxy != "" && rigProxy != localProxy {
				secondary = rigProxy
			}
		}
		if primary == "" {
			return fail(harvestNoGoProxy, false)
		}
		base, _, ok := cacheOnlyGoBase(primary)
		cacheOK := ok && ((primary == localProxy && probeCacheOnly(ctx, localProxy)) || (primary != localProxy && q.depproxyCacheOnly(ctx, primary)))
		if !cacheOK {
			if secondary != "" {
				if sbase, _, sok := cacheOnlyGoBase(secondary); sok && q.depproxyCacheOnly(ctx, secondary) {
					base, cacheOK = sbase, true
				}
			}
			if !cacheOK {
				return fail(harvestNoCacheOnly, false)
			}
		} else if secondary != "" {
			if sbase, _, sok := cacheOnlyGoBase(secondary); sok && q.depproxyCacheOnly(ctx, secondary) {
				relayFallback = sbase
			}
		}
		// The seed reaches the proxy's cache-only path only, never /go/.
		relayBase = base
		kept, err := precheckRequiresWithFallback(ctx, relayBase, relayFallback, j.requires)
		if err != nil {
			return fail("proxy: "+err.Error(), false)
		}
		j.requires = kept
	}
	// The generations the batch builds over, held until it is published.
	var lowers []sealedGenPin
	defer func() { releaseSealedPins(lowers) }()
	seriesOver := []string{sealedSeriesStd}
	if j.kind == "modules" {
		seriesOver = append(seriesOver, sealedSeriesMod)
	}
	for _, series := range seriesOver {
		p, ok, err := pinSealedCurrent(j.key, series)
		if err != nil {
			return fail("pin "+series+": "+err.Error(), false)
		}
		if ok {
			lowers = append(lowers, p)
			if series == sealedSeriesMod {
				if m, err := readSealedManifest(j.key, series, p.gen); err == nil {
					j.over = m.Batches
				}
			}
		}
	}
	staging := filepath.Join(sealedRoot(), ".staging-"+randomHex(8))
	invalidateSealedUsage()
	defer func() {
		unmountStagingViews(filepath.Join(staging, "view"))
		_ = removeAllParallel(staging)
		invalidateSealedUsage()
	}()
	dirs := map[string]os.FileMode{"upper": 0777, "work": 0700, "in": 0755, "out": 0777, "gomod": 0777, "log": 0700}
	if err := os.MkdirAll(staging, 0700); err != nil {
		return fail("disk: "+err.Error(), false)
	}
	if err := os.Chmod(staging, 0711); err != nil {
		return fail("disk: "+err.Error(), false)
	}
	for name, mode := range dirs {
		if err := os.Mkdir(filepath.Join(staging, name), mode); err != nil {
			return fail("disk: "+err.Error(), false)
		}
		if err := os.Chmod(filepath.Join(staging, name), mode); err != nil {
			return fail("disk: "+err.Error(), false)
		}
	}
	for _, name := range []string{"out", "gomod"} {
		if err := os.Chown(filepath.Join(staging, name), seedUID, seedUID); err != nil {
			return fail("disk: "+err.Error(), false)
		}
	}
	req := seedHelperRequest{Kind: j.kind, Config: j.config, GoDirective: j.goDirective, Requires: j.requires, Packages: j.packages, MaxPackages: seedMaxPackages, CPUs: set.seedCPUs}
	rb, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(staging, "in", "request.json"), rb, 0644); err != nil {
		return fail("disk: "+err.Error(), false)
	}
	var lowerPaths []string
	for _, p := range lowers {
		lowerPaths = append(lowerPaths, dockerMountFDPath(p.dir))
	}
	merged, err := cacheOverlayMount(lowerPaths, filepath.Join(staging, "view"), cacheViewOptions{
		stamp:             true,
		upperDir:          filepath.Join(staging, "upper"),
		workDir:           filepath.Join(staging, "work"),
		noIndexNoMetacopy: true,
	})
	if err != nil {
		return fail("view: "+err.Error(), false)
	}
	view, err := openDirNoFollowPath(merged)
	if err != nil {
		return fail("view: "+err.Error(), false)
	}
	spec, closeSpec, err := seedPodSpecFor(j, set, staging, view, relayBase)
	if err != nil {
		view.Close()
		return fail("pod: "+err.Error(), false)
	}
	spec.relayFallback = relayFallback
	mon := newSeedMonitor(q, set, j)
	q.metrics.running.Store(1)
	res, runErr := q.runner(ctx, spec, mon)
	q.metrics.running.Store(0)
	closeSpec()
	view.Close()
	if err := unmountCacheView(merged); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		log.Printf("sealed staging %s: unmount: %v", merged, err)
	}
	// Drop overlayfs workdir before validating upper so no kernel-internal
	// work/index hardlink can inflate st_nlink on copied-up entries.
	_ = removeAllParallel(filepath.Join(staging, "work"))
	out := seedOutcome{cpuSeconds: res.cpuSeconds, frozenSeconds: res.frozenSeconds}
	helper := readSeedHelperResult(filepath.Join(staging, "out", "result.json"))
	if runErr != nil && res.killed == "" {
		out.status, out.reason = "failed", "pod: "+runErr.Error()
		return out, helper
	}
	if res.killed == seedStopOff || res.killed == seedStopUnpinned {
		// The policy stopped wanting the batch while it ran: nothing of it
		// is published.
		out.status, out.reason = "failed", res.killed
		return out, helper
	}
	if res.relayNoCacheOnly {
		q.mu.Lock()
		q.cacheOnly.ok = false
		q.mu.Unlock()
	}
	upper, err := openDirNoFollowPath(filepath.Join(staging, "upper"))
	if err != nil {
		out.status, out.reason = "failed", "disk: "+err.Error()
		return out, helper
	}
	defer upper.Close()
	var lowerDirs []*os.File
	for _, p := range lowers {
		lowerDirs = append(lowerDirs, p.dir)
	}
	// Every view has every key's std above every key's mod: a staged name
	// another toolchain's std holds (and, for a modules batch, its mod) must
	// not shadow it either. Seeds run one at a time, so nothing publishes
	// between this check and the publish below.
	var others []string
	for _, k := range sealedKeysOnDisk() {
		if k != j.key {
			others = append(others, k)
		}
	}
	shadowSeries := []string{sealedSeriesStd}
	if j.kind == "modules" {
		shadowSeries = append(shadowSeries, sealedSeriesMod)
	}
	shadowPins := pinSealedSeries(others, shadowSeries...)
	defer releaseSealedPins(shadowPins)
	var shadow []*os.File
	for _, p := range shadowPins {
		shadow = append(shadow, p.dir)
	}
	staged, err := validateSealedStaging(upper, lowerDirs, shadow...)
	if err != nil {
		out.status, out.reason = "failed", err.Error()
		var refused errSealedRefused
		out.deterministic = errors.As(err, &refused)
		return out, helper
	}
	helper.Dropped = mergeCounts(helper.Dropped, staged.dropped)
	if staged.files == 0 {
		switch {
		case res.killed != "":
			out.status, out.reason = "failed", res.killed
		case helper.Selected == 0 && j.kind == "modules":
			out.status, out.reason, out.deterministic = "failed", "no-package-selected", true
		case helper.TestExit != 0 && len(helper.FailedPackages) > 0 && helper.Selected > 0 && helper.Compiled == 0:
			out.status, out.reason, out.deterministic = "failed", "compile-failed", true
		default:
			out.status = "nothing-new"
			for _, p := range lowers {
				if p.series == j.series {
					out.gen = p.gen
				}
			}
		}
		return out, helper
	}
	// Publish, holding seed.lock, unless the policy (read now, not the
	// seeder's keys) stopped wanting the batch: a toolchain it no longer
	// pins is being retired, and collect retires under the same lock.
	lock, err := lockSealedSeed()
	if err != nil {
		out.status, out.reason = "failed", "lock: "+err.Error()
		return out, helper
	}
	defer lock.Close()
	if why := q.unwanted(j); why != "" {
		out.status, out.reason = "failed", why
		return out, helper
	}
	evict, err := q.evictionsFor(j, staged.bytes, set)
	if err != nil {
		out.status, out.reason = "failed", err.Error()
		return out, helper
	}
	var over []*os.File
	for _, p := range lowers {
		if p.series != j.series {
			over = append(over, p.dir)
		}
	}
	man, err := publishSealed(sealedPublish{key: j.key, series: j.series, upper: upper, staged: staged, batch: j.id, evict: evict, over: over})
	if err != nil {
		out.status, out.reason = "failed", "publish: "+err.Error()
		return out, helper
	}
	if len(evict) > 0 {
		q.markEvicted(j.key, evict)
	}
	out.status, out.gen, out.files, out.bytes = "published", man.Gen, staged.files, staged.bytes
	if res.killed != "" {
		out.reason = res.killed
	}
	log.Printf("sealed gobuild %s/%s: published %s (%d files, %d bytes; batch %s)", j.key[:12], j.series, man.Gen, man.Files, man.Bytes, j.id)
	return out, helper
}

func mergeCounts(a, b map[string]int) map[string]int {
	if len(b) == 0 {
		return a
	}
	if a == nil {
		a = map[string]int{}
	}
	for k, v := range b {
		a[k] += v
	}
	return a
}

func lockSealedSeed() (*os.File, error) {
	if err := os.MkdirAll(sealedMetaDir(), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(sealedMetaDir("seed.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// sealedFreeSpaceFor refuses a seed that could take the cache disk below its
// reserve (cacheDiskReserve: the policy's minFreeBytes, at least what the
// capacity report refuses starts below): the cache janitor evicts the
// projects' stores under that reserve, and a seed must never be what makes
// it.
func sealedFreeSpaceFor(pol cachePolicy, need uint64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(cacheRoot, &st); err != nil {
		return err
	}
	free := st.Bavail * uint64(st.Bsize)
	floor := cacheDiskReserve(pol, st.Blocks*uint64(st.Bsize))
	if free < floor+need {
		return fmt.Errorf("%d bytes free, the floor is the cache disk's reserve %d plus %d for a seed", free, floor, need)
	}
	return nil
}

// evictionsFor decides which modules batches the new one's bytes push out:
// first, when the scope that asked would hold more than its quota, that
// scope's own least recently used batches; then, while the store would hold
// more than maxBytes, the least recently used batches of any scope. What
// older generations still hold for views running now counts against the
// budget, and so do the evicted batches' bytes while a view holds the
// generation they leave: a batch that cannot fit is refused, and tried again
// once those views are gone. Std batches are never evicted.
func (q *sealedSeeder) evictionsFor(j *seedJob, newBytes uint64, set sealedSettings) ([]string, error) {
	usage := measureSealedUsage()
	var current uint64
	for _, key := range sealedKeysOnDisk() {
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			cur, err := os.Readlink(filepath.Join(sealedRoot(), "gobuild", key, series, "current"))
			if err != nil {
				continue
			}
			if m, err := readSealedManifest(key, series, cur); err == nil {
				current += m.Bytes
			}
		}
	}
	held := usage.held
	if j.kind != "modules" {
		if current+newBytes+held > set.maxBytes {
			return nil, fmt.Errorf("budget: %d bytes current, %d held by running views, plus %d would pass maxBytes %d", current, held, newBytes, set.maxBytes)
		}
		return nil, nil
	}
	if newBytes > set.scopeQuotaBytes {
		return nil, fmt.Errorf("budget: a batch of %d bytes is over the scope quota %d", newBytes, set.scopeQuotaBytes)
	}
	type cand struct {
		id, scope       string
		bytes           uint64
		used, published int64
	}
	var cands []cand
	byID := map[string]cand{}
	// dependents: batch -> the published batches seeded over it that hold
	// its modules' versions too (sealedBatch.Over): their entries rely on
	// its, so it never goes without them.
	dependents := map[string][]string{}
	scopeBytes := map[string]uint64{}
	sealedStateMu.Lock()
	st := loadSealedState(j.key)
	for id, b := range st.Batches {
		if b.Kind != "modules" || b.Status != "published" || id == j.id {
			continue
		}
		c := cand{id, b.Scope, b.Bytes, b.LastUsed, b.Published}
		cands = append(cands, c)
		byID[id] = c
		scopeBytes[b.Scope] += b.Bytes
		for _, o := range b.Over {
			dependents[o] = append(dependents[o], id)
		}
	}
	sealedStateMu.Unlock()
	q.mu.Lock()
	uses := q.lastUse[j.key]
	for i := range cands {
		if u := uses[cands[i].id]; u > cands[i].used {
			cands[i].used = u
		}
	}
	q.mu.Unlock()
	// Least recently used first; of two used as recently, the one published
	// later (an earlier batch may be what a later one was seeded over).
	sort.Slice(cands, func(a, b int) bool {
		x, y := cands[a], cands[b]
		if x.used != y.used {
			return x.used < y.used
		}
		if x.published != y.published {
			return x.published > y.published
		}
		return x.id < y.id
	})
	// The generation the evicted entries leave stays on disk while a view
	// holds it: then evicting frees nothing until that view exits.
	curMod, _ := os.Readlink(filepath.Join(sealedRoot(), "gobuild", j.key, sealedSeriesMod, "current"))
	oldHeld := sealedGenName.MatchString(curMod) && sealedHeld(j.key, sealedSeriesMod, curMod)
	evicted := map[string]bool{}
	var freed uint64
	var evict func(id string)
	evict = func(id string) {
		c, ok := byID[id]
		if !ok || evicted[id] {
			return
		}
		evicted[id] = true
		scopeBytes[c.scope] -= c.bytes
		freed += c.bytes
		for _, d := range dependents[id] {
			evict(d)
		}
	}
	for _, c := range cands {
		if scopeBytes[j.scope]+newBytes <= set.scopeQuotaBytes {
			break
		}
		if c.scope == j.scope {
			evict(c.id)
		}
	}
	fits := func() bool {
		after := current + newBytes + held
		if !oldHeld {
			after -= min(after, freed)
		}
		return after <= set.maxBytes
	}
	for _, c := range cands {
		if fits() {
			break
		}
		evict(c.id)
	}
	if !fits() {
		return nil, fmt.Errorf("budget: %d bytes current, %d held by running views (the current modules generation held: %t), plus %d would pass maxBytes %d", current, held, oldHeld, newBytes, set.maxBytes)
	}
	var out []string
	for id := range evicted {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// seedEstimateBytes is what batch j is expected to add, for the budget check
// before its pod starts: what it added the last time it published; else, for
// a modules batch, the bytes per package the key's published modules
// batches take (1 MiB when there are none) times its packages, within the
// scope quota; for a std batch, the key's largest std batch (256 MiB when
// there is none).
func (q *sealedSeeder) seedEstimateBytes(j *seedJob, set sealedSettings) uint64 {
	sealedStateMu.Lock()
	defer sealedStateMu.Unlock()
	st := loadSealedState(j.key)
	if b := st.Batches[j.id]; b != nil && b.Bytes > 0 {
		return b.Bytes
	}
	if j.kind != "modules" {
		est := uint64(256 << 20)
		var largest uint64
		for _, b := range st.Batches {
			if b.Kind == "std" && b.Status == "published" {
				largest = max(largest, b.Bytes)
			}
		}
		if largest > 0 {
			est = largest
		}
		return est
	}
	var bytes, pkgs uint64
	for _, b := range st.Batches {
		if b.Kind == "modules" && b.Status == "published" && len(b.Packages) > 0 {
			bytes += b.Bytes
			pkgs += uint64(len(b.Packages))
		}
	}
	per := uint64(1 << 20)
	if pkgs > 0 {
		per = max(1, bytes/pkgs)
	}
	return min(per*uint64(max(1, len(j.packages))), set.scopeQuotaBytes)
}

func (q *sealedSeeder) markEvicted(key string, ids []string) {
	sealedStateMu.Lock()
	defer sealedStateMu.Unlock()
	st := loadSealedState(key)
	for _, id := range ids {
		if b := st.Batches[id]; b != nil {
			b.Status, b.Gen = "evicted", ""
		}
	}
	_ = saveSealedState(key, st)
	q.metrics.evictions.Add(uint64(len(ids)))
}

// sealedRetireGrace is how long a key on disk must go unpinned under
// policies read from the file that pin no toolchain at all before collect
// retires it: a policy without the section may be a switch-off, or a host
// that wrote less than it meant to.
const sealedRetireGrace = 24 * time.Hour

// collect retires keys the policy no longer pins, removes unheld old
// generations, and writes the readers' usage stamps. read says whether the
// policy was read from the file: a default or fail-closed stand-in (a
// missing or invalid file, a share that did not mount, a value this engine
// does not know) retires nothing. A key is retired at once when a policy
// that pins at least one toolchain, every one of them resolved, does not
// pin it (a registry outage must not retire a key whose image is merely
// missing for a moment), and after sealedRetireGrace when the policy pins
// none.
func (q *sealedSeeder) collect(set sealedSettings, read bool) {
	lock, err := lockSealedSeed()
	if err != nil {
		return
	}
	q.mu.Lock()
	pinned := map[string]bool{}
	for k := range q.keys {
		pinned[k] = true
	}
	resolvedAll := len(q.keys) == len(set.toolchains)
	uses := q.lastUse
	q.lastUse = map[string]map[string]int64{}
	retire := map[string]bool{}
	now := q.now()
	if !read {
		// What the host did not write retires nothing, and restarts every
		// grace.
		q.unpinnedSince = map[string]time.Time{}
	} else {
		onDisk := sealedKeysOnDisk()
		for k := range q.unpinnedSince {
			if pinned[k] || !contains(onDisk, k) {
				delete(q.unpinnedSince, k)
			}
		}
		for _, k := range onDisk {
			switch {
			case pinned[k]:
			case len(set.toolchains) > 0:
				if resolvedAll {
					retire[k] = true
				}
			default:
				since, ok := q.unpinnedSince[k]
				if !ok {
					q.unpinnedSince[k] = now
				} else if now.Sub(since) >= sealedRetireGrace {
					retire[k] = true
				}
			}
		}
	}
	q.mu.Unlock()
	removed := gcSealed(retire)
	for key, batches := range uses {
		sealedStateMu.Lock()
		st := loadSealedState(key)
		changed := false
		for id, at := range batches {
			if b := st.Batches[id]; b != nil && at > b.LastUsed {
				b.LastUsed = at
				changed = true
			}
		}
		if changed && contains(sealedKeysOnDisk(), key) {
			_ = saveSealedState(key, st)
		}
		sealedStateMu.Unlock()
	}
	lock.Close()
	emptySealedTrash()
	if len(removed) > 0 {
		log.Printf("sealed gobuild: removed %s", strings.Join(removed, ", "))
		q.metrics.gcRemoved.Add(uint64(len(removed)))
	}
}

// depproxyCacheOnly asks the dependency proxy whether it serves Go from its
// store alone under its cache-only path (probeCacheOnly; the answer is kept
// for five minutes). Without that a seed has no path that cannot reach an
// upstream, so modules batches wait.
func (q *sealedSeeder) depproxyCacheOnly(ctx context.Context, base string) bool {
	q.mu.Lock()
	if time.Since(q.cacheOnly.at) < 5*time.Minute {
		ok := q.cacheOnly.ok
		q.mu.Unlock()
		return ok
	}
	q.mu.Unlock()
	ok := probeCacheOnly(ctx, base)
	q.mu.Lock()
	q.cacheOnly.ok, q.cacheOnly.at = ok, time.Now()
	q.mu.Unlock()
	return ok
}

// ---- a reader's exit ----

// readerExit is closeGoView's hook for a reader of the Go build cache whose
// container exited: it stamps the batches the reader's go.mod matches as
// used, and when the reader compiled enough itself (a miss), it moves the
// view's upper aside and queues a scan of it for the third-party packages
// the reader built, which may queue a modules batch. Everything here is
// bounded (one go.mod of at most 64 KiB is read now); the scan runs later.
func (q *sealedSeeder) readerExit(c *dockerContainer, held *heldBinds, v *goViewState) string {
	pol := q.engine.cachePolicy.get()
	set := pol.sealed()
	result := func(r string) string {
		q.metrics.recordHarvest(r)
		return r
	}
	if set.mode == sealedModeOff {
		return result(sealedOff)
	}
	if !hasSealedLower(v.Lowers) {
		return result(harvestNoSealedLowers)
	}
	key, info, ok := q.pinnedKey(c.ImageID)
	if !ok {
		entries := uint64(0)
		if v.UpperEntries != nil {
			entries = *v.UpperEntries
		}
		// Non-Go workloads running in multi-tool CI images (e.g. Node/Python/Shell
		// jobs inside gha-job) never write to GOCACHE; classify them as
		// below-threshold rather than inflating not-pinned harvest counters.
		if entries == 0 && (c.Cache == nil || !c.Cache.GoImage) {
			return result(harvestBelowThreshold)
		}
		var detectedVer string
		if entries > 0 {
			detectedVer = upperGoArchiveVersion(v.upper)
			if detectedVer != "" {
				key, info, ok = q.pinnedKeyByGoVersion(detectedVer)
			}
		}
		if !ok {
			if c.Cache != nil && (c.Cache.GoImage || entries >= seedHarvestMinimum) {
				q.metrics.unpinnedImage(c.ImageID, detectedVer)
			}
			return result(harvestNotPinned)
		}
		q.metrics.recordMatchedUnpinned(detectedVer)
	}
	gm, why := q.engine.readerGoMod(c, held)
	if why != "" {
		return result(why)
	}
	parsed, why := parseHarvestGoMod(gm, info.goVersion)
	if why != "" {
		return result(why)
	}
	config := readerSeedConfigFor(c, v.upper, set)
	if config == sealedConfigRace && !set.configsExplicit && set.mode == sealedModeModules {
		q.mu.Lock()
		if q.demandRace == nil {
			q.demandRace = map[string]bool{}
		}
		if !q.demandRace[key] {
			q.demandRace[key] = true
			q.mu.Unlock()
			q.poke()
		} else {
			q.mu.Unlock()
		}
	}
	q.stampUse(key, parsed.requires)
	entries := uint64(0)
	if v.UpperEntries != nil {
		entries = *v.UpperEntries
	}
	if entries < seedHarvestMinimum {
		return result(harvestBelowThreshold)
	}
	if set.mode != sealedModeModules {
		return result(harvestStdOnly)
	}
	if set.modulesWhyNot != "" {
		return result(set.modulesWhyNot)
	}
	if why := readerEnvPrivate(c); why != "" {
		return result(harvestEnvPrivate)
	}
	if !q.cacheOnlyKnownGood() {
		return result(harvestNoCacheOnly)
	}
	// A first look, bounded and synchronous: a reader that compiled no
	// third-party package (a warm one leaves its own packages, its test
	// link's inputs and vet facts: 107 entries for the gate's fixture,
	// measured) is done here and never takes a scan slot. Only an upper the
	// look could not finish goes to the full scan.
	if pkgs, complete := seedPackagesFirstLook(v.upper, parsed.requires); complete && len(pkgs) == 0 {
		return result(harvestNoThirdParty)
	} else if complete && q.knownPackages(key, parsed.digest, config, pkgs) {
		return result(harvestKnown)
	}
	scope := c.Cache.Scope
	if q.overHourly(scope, set) {
		return result(harvestRateLimited)
	}
	// Take the upper for the scan, if a slot is free.
	q.mu.Lock()
	if q.pending >= seedPendingHarvests {
		q.mu.Unlock()
		return result(harvestBusy)
	}
	q.pending++
	q.mu.Unlock()
	dir := filepath.Join(q.harvestRoot, randomHex(8))
	if err := os.MkdirAll(q.harvestRoot, 0700); err != nil || os.Rename(v.upper, dir) != nil {
		q.mu.Lock()
		q.pending--
		q.mu.Unlock()
		return result(harvestBusy)
	}
	v.upper = ""
	go q.scanHarvest(dir, key, info, parsed, config, scope, c.ID)
	return result(harvestQueued)
}

func hasSealedLower(lowers []string) bool {
	for _, l := range lowers {
		if strings.HasPrefix(l, "sealed:") {
			return true
		}
	}
	return false
}

// readerSeedConfig is the build configuration a reader's misses were built
// in, as far as the engine can tell from its environment and command alone:
// CGO_ENABLED=0 is cgo0; -race in GOFLAGS or Cmd is race; the -trimpath
// cgo1 build otherwise.
func readerSeedConfig(c *dockerContainer) string {
	env := append(append([]string{}, c.ImageEnv...), c.Config.Env...)
	if v, ok := envLookup(env, "CGO_ENABLED", false); ok && strings.TrimSpace(v) == "0" {
		return sealedConfigCgo0
	}
	if v, ok := envLookup(env, "GOFLAGS", false); ok && hasRaceFlag(v) {
		return sealedConfigRace
	}
	for _, arg := range c.Config.Cmd {
		if hasRaceFlag(arg) {
			return sealedConfigRace
		}
	}
	return sealedConfigCgo1
}

// readerSeedConfigFor extends readerSeedConfig with archive inspection of
// upper so `go test -race` executed inside shell scripts is classified as
// sealedConfigRace whenever the policy permits race seeding (explicitly in
// configs or on demand under default configs in modules mode).
func readerSeedConfigFor(c *dockerContainer, upper string, set sealedSettings) string {
	cfg := readerSeedConfig(c)
	allowRace := slices.Contains(set.configs, sealedConfigRace) || (!set.configsExplicit && set.mode == sealedModeModules)
	if cfg == sealedConfigRace && !allowRace {
		return sealedConfigCgo1
	}
	if cfg == sealedConfigCgo1 && allowRace && upperHasRaceArchives(upper) {
		return sealedConfigRace
	}
	return cfg
}

func hasRaceFlag(s string) bool {
	for _, f := range strings.Fields(s) {
		if f == "-race" || f == "--race" {
			return true
		}
	}
	return false
}

// readerEnvPrivate names a variable of the reader's environment (request or
// image) that says some of its modules are private or fetched around the
// checksum database.
func readerEnvPrivate(c *dockerContainer) string {
	env := append(append([]string{}, c.ImageEnv...), c.Config.Env...)
	for _, k := range []string{"GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GONOSUMCHECK", "GOINSECURE", "GOFLAGS"} {
		v, ok := envLookup(env, k, false)
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if k == "GOFLAGS" {
			if strings.Contains(v, "-insecure") {
				return k
			}
			continue
		}
		return k
	}
	if v, ok := envLookup(env, "GOSUMDB", false); ok && strings.TrimSpace(v) == "off" {
		return "GOSUMDB"
	}
	return ""
}

func (q *sealedSeeder) cacheOnlyKnownGood() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Unknown until the first modules batch probes; a known failure within
	// the last five minutes waits.
	return q.cacheOnly.at.IsZero() || q.cacheOnly.ok || time.Since(q.cacheOnly.at) > 5*time.Minute
}

func (q *sealedSeeder) overHourly(scope string, set sealedSettings) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	hour := q.now().Add(-time.Hour)
	total, mine := 0, 0
	for _, d := range q.completed {
		if d.at.After(hour) {
			total++
			if d.scope == scope {
				mine++
			}
		}
	}
	queued := 0
	for _, j := range q.queue {
		if j.scope == scope {
			queued++
		}
	}
	return total >= set.seedsPerHour || mine+queued >= set.seedsPerScopeHour
}

// stampUse records, for the eviction order, that a reader of key whose go.mod
// requires these module versions used every published modules batch that
// holds a package of one of them, whichever go.mod (and configuration) the
// batch was made for: a project's first batch goes on serving it after a
// dependency bump made a second, smaller one. A lookup in the kept index:
// no state is read from disk here.
func (q *sealedSeeder) stampUse(key string, requires []modRequire) {
	used := map[string]bool{}
	sealedStateMu.Lock()
	st := loadSealedState(key)
	for _, r := range requires {
		for _, id := range st.byModule[r.Path+"@"+r.Version] {
			used[id] = true
		}
	}
	sealedStateMu.Unlock()
	if len(used) == 0 {
		return
	}
	now := q.now().Unix()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lastUse[key] == nil {
		q.lastUse[key] = map[string]int64{}
	}
	for id := range used {
		q.lastUse[key][id] = now
	}
}

// modulesOf is the module versions (path@version) packages belong to: for
// each, the longest required module path it is or is below.
func modulesOf(packages []string, requires []modRequire) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range packages {
		best := -1
		for i, r := range requires {
			if (p == r.Path || strings.HasPrefix(p, r.Path+"/")) && (best < 0 || len(r.Path) > len(requires[best].Path)) {
				best = i
			}
		}
		if best >= 0 {
			if m := requires[best].Path + "@" + requires[best].Version; !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	sort.Strings(out)
	return out
}

// scanHarvest reads the third-party packages a reader compiled from the
// upper it left (seedPackagesFromUpper), drops the upper, and queues a
// modules batch for what no published batch of that go.mod has.
func (q *sealedSeeder) scanHarvest(dir, key string, info sealedKeyInfo, gm harvestGoMod, config, scope, container string) {
	defer func() {
		os.RemoveAll(dir)
		q.mu.Lock()
		q.pending--
		q.mu.Unlock()
	}()
	pkgs := seedPackagesFromUpper(dir, gm.requires, seedHarvestScanBytes)
	result := harvestQueued
	switch {
	case len(pkgs) == 0:
		result = harvestNoThirdParty
	default:
		// Filter out packages already published or negatively cached as failed
		// for this (key, go.mod digest, config) so incremental harvests never
		// re-compile or repeatedly retry failing 404 packages.
		pkgs = q.unknownPackages(key, gm.digest, config, pkgs)
		if len(pkgs) == 0 {
			result = harvestKnown
		} else {
			if len(pkgs) > seedMaxPackages {
				pkgs = pkgs[:seedMaxPackages]
			}
			j := &seedJob{key: key, imageID: info.imageID, ref: info.ref, kind: "modules", config: config, series: sealedSeriesMod, scope: scope,
				goDirective: gm.goDirective, requires: gm.requires, requireDigest: gm.digest, packages: pkgs, modules: modulesOf(pkgs, gm.requires), queued: q.now()}
			j.id = seedBatchID("modules", config, key, gm.digest, pkgs)
			if !q.enqueue(j) {
				result = harvestKnown
			} else {
				q.poke()
			}
		}
	}
	q.metrics.recordHarvest("scan-" + result)
	log.Printf("sealed harvest container=%s scope=%s key=%s packages=%d result=%s", shortID(container), scope, key[:12], len(pkgs), result)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// unknownPackages returns the subset of pkgs not already covered by a published
// batch or a negatively cached failed batch/package of the same go.mod digest
// and configuration.
func (q *sealedSeeder) unknownPackages(key, digest, config string, pkgs []string) []string {
	now := q.now().Unix()
	failedCutoff := now - int64(seedFailedFor.Seconds())
	have := map[string]bool{}
	sealedStateMu.Lock()
	st := loadSealedState(key)
	for _, id := range st.byDigest[digest] {
		b := st.Batches[id]
		if b == nil || b.Config != config {
			continue
		}
		if b.Status == "published" || b.FailedUntil > now {
			var failedSet map[string]bool
			if b.Status == "published" && len(b.FailedPackages) > 0 && b.Published < failedCutoff {
				// Packages that failed during a partially-published batch expire
				// after seedFailedFor so they can be retried once depproxy has
				// their modules instead of remaining shadowed forever by Packages.
				failedSet = make(map[string]bool, len(b.FailedPackages))
				for _, fp := range b.FailedPackages {
					failedSet[fp] = true
				}
			}
			for _, p := range b.Packages {
				if !failedSet[p] {
					have[p] = true
				}
			}
		}
		if b.FailedUntil > now || (b.Published > 0 && b.Published >= failedCutoff) {
			for _, p := range b.FailedPackages {
				have[p] = true
			}
		}
	}
	sealedStateMu.Unlock()
	var unknown []string
	for _, p := range pkgs {
		if !have[p] {
			unknown = append(unknown, p)
		}
	}
	return unknown
}

// knownPackages: every package is in a published (or failing) batch of the
// same go.mod and configuration. A lookup in the kept records.
func (q *sealedSeeder) knownPackages(key, digest, config string, pkgs []string) bool {
	return len(q.unknownPackages(key, digest, config, pkgs)) == 0
}

// ---- metrics ----

type sealedMetrics struct {
	mu             sync.Mutex
	views          map[string]uint64 // by lowers: sealed+scope, sealed, scope, none
	upperFiles     uint64
	upperBytes     uint64
	whiteouts      uint64
	seeds          map[string]uint64 // kind/outcome/reason
	cpuSeconds     float64
	frozen         float64
	harvests       map[string]uint64
	unpinned       map[string]uint64
	unpinnedGoVers map[string]uint64
	matchedGoVers  map[string]uint64
	queueDepth     atomic.Int64
	running        atomic.Int64
	evictions      atomic.Uint64
	gcRemoved      atomic.Uint64
}

func (m *sealedMetrics) recordView(v *goViewState) {
	if v == nil {
		return
	}
	kind := "none"
	sealed, scope := false, false
	for _, l := range v.Lowers {
		sealed = sealed || strings.HasPrefix(l, "sealed:")
		scope = scope || strings.HasPrefix(l, "scope:")
	}
	switch {
	case sealed && scope:
		kind = "sealed+scope"
	case sealed:
		kind = "sealed"
	case scope:
		kind = "scope"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.views == nil {
		m.views = map[string]uint64{}
	}
	m.views[kind]++
	if v.UpperEntries != nil {
		m.upperFiles += *v.UpperEntries
	}
	if v.UpperBytes != nil {
		m.upperBytes += *v.UpperBytes
	}
	if v.Whiteouts != nil {
		m.whiteouts += *v.Whiteouts
	}
}

func (m *sealedMetrics) recordSeed(kind string, o seedOutcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seeds == nil {
		m.seeds = map[string]uint64{}
	}
	reason := o.reason
	if i := strings.IndexAny(reason, ": "); i > 0 {
		reason = reason[:i]
	}
	m.seeds[kind+"/"+o.status+"/"+reason]++
	m.cpuSeconds += o.cpuSeconds
	m.frozen += o.frozenSeconds
}

func (m *sealedMetrics) recordHarvest(r string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.harvests == nil {
		m.harvests = map[string]uint64{}
	}
	m.harvests[r]++
}

func (m *sealedMetrics) unpinnedImage(id, goVersion string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unpinned == nil {
		m.unpinned = map[string]uint64{}
	}
	if len(m.unpinned) < 64 || m.unpinned[id] > 0 {
		m.unpinned[id]++
	}
	if goVersion != "" {
		if m.unpinnedGoVers == nil {
			m.unpinnedGoVers = map[string]uint64{}
		}
		if len(m.unpinnedGoVers) < 32 || m.unpinnedGoVers[goVersion] > 0 {
			m.unpinnedGoVers[goVersion]++
		}
	}
}

func (m *sealedMetrics) recordMatchedUnpinned(goVersion string) {
	if goVersion == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.matchedGoVers == nil {
		m.matchedGoVers = map[string]uint64{}
	}
	if len(m.matchedGoVers) < 32 || m.matchedGoVers[goVersion] > 0 {
		m.matchedGoVers[goVersion]++
	}
}

func (m *sealedMetrics) snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := func(in map[string]uint64) map[string]uint64 {
		out := map[string]uint64{}
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	return map[string]any{
		"cache_sealed_views_total":                  cp(m.views),
		"cache_sealed_view_upper_entries_total":     m.upperFiles,
		"cache_sealed_view_upper_bytes_total":       m.upperBytes,
		"cache_sealed_view_whiteouts_total":         m.whiteouts,
		"cache_sealed_seed_total":                   cp(m.seeds),
		"cache_sealed_seed_cpu_seconds_total":       m.cpuSeconds,
		"cache_sealed_seed_frozen_seconds_total":    m.frozen,
		"cache_sealed_harvest_total":                cp(m.harvests),
		"cache_sealed_readers_unpinned_toolchain":   cp(m.unpinned),
		"cache_sealed_unpinned_go_versions":         cp(m.unpinnedGoVers),
		"cache_sealed_unpinned_matched_go_versions": cp(m.matchedGoVers),
		"cache_sealed_queue_depth":                  m.queueDepth.Load(),
		"cache_sealed_seed_running":                 m.running.Load(),
		"cache_sealed_evictions_total":              m.evictions.Load(),
		"cache_sealed_gc_removed_total":             m.gcRemoved.Load(),
	}
}

// ---- the inventory section (GET /micropod/caches: sealed) ----

type sealedSeriesInfo struct {
	Current     string   `json:"current,omitempty"`
	Published   int64    `json:"published,omitempty"`
	Files       uint64   `json:"files,omitempty"`
	Bytes       uint64   `json:"bytes,omitempty"`
	Generations []string `json:"generations,omitempty"`
	Held        []string `json:"held,omitempty"`
}

type sealedKeyReport struct {
	Key     string                      `json:"key"`
	Ref     string                      `json:"ref,omitempty"`
	ImageID string                      `json:"imageID,omitempty"`
	Pinned  bool                        `json:"pinned"`
	Go      string                      `json:"goVersion,omitempty"`
	Series  map[string]sealedSeriesInfo `json:"series"`
	Batches []*sealedBatch              `json:"batches,omitempty"`
}

type sealedReport struct {
	Mode          string            `json:"mode"`
	ModulesWhyNot string            `json:"modulesWhyNot,omitempty"`
	Keys          []sealedKeyReport `json:"keys"`
	QueueDepth    int               `json:"queueDepth"`
	Running       string            `json:"running,omitempty"`
	Queue         []string          `json:"queue,omitempty"`
	MaxBytes      uint64            `json:"maxBytes"`
	UsedBytes     uint64            `json:"usedBytes"`
	HeldBytes     uint64            `json:"heldBytes"`
	Overlay       map[string]string `json:"overlay"`
}

func (q *sealedSeeder) report(pol cachePolicy, withUsage bool) sealedReport {
	set := pol.sealed()
	r := sealedReport{Mode: set.mode, ModulesWhyNot: set.modulesWhyNot, MaxBytes: set.maxBytes, Overlay: overlayParameters()}
	pinned := map[string]sealedKeyInfo{}
	if q != nil {
		q.mu.Lock()
		for k, v := range q.keys {
			pinned[k] = v
		}
		r.QueueDepth = len(q.queue)
		for _, j := range q.queue {
			r.Queue = append(r.Queue, j.label()+" "+j.scope)
		}
		if q.running != nil {
			r.Running = q.running.label() + " " + q.running.scope
		}
		q.mu.Unlock()
	}
	keys := sealedKeysOnDisk()
	for k := range pinned {
		if !contains(keys, k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		info, isPinned := pinned[key]
		sealedStateMu.Lock()
		st := loadSealedState(key)
		var batches []*sealedBatch
		for _, b := range st.Batches {
			c := *b
			if len(c.Packages) > 8 {
				c.Packages = append(c.Packages[:8:8], fmt.Sprintf("... %d more", len(b.Packages)-8))
			}
			batches = append(batches, &c)
		}
		ref, imageID := st.Ref, st.ImageID
		sealedStateMu.Unlock()
		kr := sealedKeyReport{Key: key, Ref: info.ref, ImageID: info.imageID, Pinned: isPinned, Go: info.goVersion, Series: map[string]sealedSeriesInfo{}}
		if kr.Ref == "" {
			kr.Ref, kr.ImageID = ref, imageID
		}
		for _, series := range []string{sealedSeriesStd, sealedSeriesMod} {
			var si sealedSeriesInfo
			seriesPath := filepath.Join(sealedRoot(), "gobuild", key, series)
			si.Current, _ = os.Readlink(filepath.Join(seriesPath, "current"))
			if m, err := readSealedManifest(key, series, si.Current); err == nil {
				si.Published, si.Files, si.Bytes = m.Published, m.Files, m.Bytes
			}
			entries, _ := os.ReadDir(seriesPath)
			for _, e := range entries {
				if sealedGenName.MatchString(e.Name()) {
					si.Generations = append(si.Generations, e.Name())
					if sealedHeld(key, series, e.Name()) {
						si.Held = append(si.Held, e.Name())
					}
				}
			}
			if si.Current != "" || len(si.Generations) > 0 {
				kr.Series[series] = si
			}
		}
		kr.Batches = batches
		sort.Slice(kr.Batches, func(a, b int) bool { return kr.Batches[a].ID < kr.Batches[b].ID })
		r.Keys = append(r.Keys, kr)
	}
	if withUsage {
		u := measureSealedUsage()
		r.UsedBytes, r.HeldBytes = u.bytes, u.held
	}
	return r
}

// overlayParameters are the guest kernel's overlayfs defaults: a view's
// options name none of them, so these are what every view gets.
func overlayParameters() map[string]string {
	out := map[string]string{}
	for _, name := range []string{"metacopy", "index", "redirect_dir", "xino_auto", "redirect_always_follow"} {
		b, err := os.ReadFile("/sys/module/overlay/parameters/" + name)
		if err == nil {
			out[name] = strings.TrimSpace(string(b))
		}
	}
	return out
}

// readSeedHelperResult reads what the helper in the seed pod wrote (at most
// 1 MiB, data the seed wrote: never more than numbers and names).
func readSeedHelperResult(p string) seedHelperResult {
	var r seedHelperResult
	f, err := os.OpenFile(p, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return r
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return r
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	_ = json.Unmarshal(b, &r)
	if len(r.FailedPackages) > 50 {
		r.FailedPackages = r.FailedPackages[:50]
	}
	if !strings.HasPrefix(r.GoVersion, "go") || len(r.GoVersion) > 32 {
		r.GoVersion = ""
	}
	return r
}

// retryFailed makes every failed batch due again (POST
// /micropod/caches/sealed/retry) and returns how many there were.
func (q *sealedSeeder) retryFailed() int {
	if q == nil {
		return 0
	}
	n := 0
	for _, key := range sealedKeysOnDisk() {
		sealedStateMu.Lock()
		st := loadSealedState(key)
		changed := false
		for id, b := range st.Batches {
			if b.Status == "failed" || b.FailedUntil > 0 {
				b.FailedUntil = 0
				if b.Status == "failed" {
					delete(st.Batches, id)
				}
				n++
				changed = true
			}
		}
		if changed {
			_ = saveSealedState(key, st)
		}
		sealedStateMu.Unlock()
	}
	q.poke()
	return n
}

// goViewExit is the hook closeGoView calls for a reader's Go build-cache
// view once its container exited; a start that never ran to an exit is not
// harvested. held is what that start bound the container's mounts from
// (preparedStart.held), still open: the reader's go.mod is read through it.
func (s *dockerEngine) goViewExit(c *dockerContainer, held *heldBinds, exited bool) func(*goViewState) string {
	q := sealedSeed
	if q == nil {
		return nil
	}
	if !exited {
		return func(*goViewState) string { return harvestNotRun }
	}
	return func(v *goViewState) string { return q.readerExit(c, held, v) }
}

// recordGoViewExit counts a Go build-cache view that ended and logs one line
// for it.
func (s *dockerEngine) recordGoViewExit(c *dockerContainer, v *goViewState) {
	if sealedSeed != nil {
		sealedSeed.metrics.recordView(v)
	}
	num := func(p *uint64) uint64 {
		if p == nil {
			return 0
		}
		return *p
	}
	entries := num(v.UpperEntries)
	whiteouts := num(v.Whiteouts)
	usedCopied := num(v.UsedCopied)
	// Suppress noisy console MMIO lines for untouched non-writer views on
	// non-Go images (e.g. shell/Node/Python containers that never invoked Go).
	// Metrics above still record every view, and every Go image or active view
	// still logs its full summary.
	if !v.Writer && entries == 0 && whiteouts == 0 && usedCopied == 0 && v.SealedReason == "" && (c.Cache == nil || !c.Cache.GoImage) {
		return
	}
	scope := ""
	if c.Cache != nil {
		scope = c.Cache.storeScope("gobuild")
	}
	lowers := strings.Join(v.Lowers, ",")
	if lowers == "" {
		lowers = "none"
	}
	extra := ""
	if v.SealedReason != "" {
		extra += " sealed_reason=" + v.SealedReason
	}
	if v.Writer {
		extra += fmt.Sprintf(" writer=true moved=%d", num(v.Moved))
	}
	if v.UsedCopied != nil {
		extra += fmt.Sprintf(" used_copied=%d", *v.UsedCopied)
	}
	log.Printf("gobuild view exit container=%s scope=%s lowers=%s trim_stamp=%t upper_entries=%d upper_bytes=%d whiteouts=%d harvest=%s%s",
		shortID(c.ID), scope, lowers, v.TrimStamp, entries, num(v.UpperBytes), whiteouts, v.Harvest, extra)
}
