package main

import (
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"golang.org/x/sys/unix"
)

type volumeInfo struct {
	Name, Driver, Scope, Mountpoint, CreatedAt string
	Labels                                     map[string]string
	// createdBy is the container whose delegated socket created the volume
	// ("" for the host's); it is kept in the volume's metadata, not shown.
	createdBy string
}

// volumeStore holds the volumes/ and volume-meta/ directories; a variable only
// so tests can point it at a temporary directory.
var volumeStore = engineRoot

func volumePath(name string) string {
	if isTmpfsVolume(name) {
		return filepath.Join(tmpfsVolumeStore, "volumes", name)
	}
	return filepath.Join(volumeStore, "volumes", name)
}

func volumeMeta(name string) string {
	if isTmpfsVolume(name) {
		return filepath.Join(tmpfsVolumeStore, "volume-meta", name+".json")
	}
	return filepath.Join(volumeStore, "volume-meta", name+".json")
}

// allVolumeNames lists every volume directory across the persistent ext4
// volume store and the bounded in-memory service tmpfs pool.
func allVolumeNames() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(volumeStore, "volumes"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	names := make([]string, 0, len(entries)+4)
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		names = append(names, name)
		seen[name] = struct{}{}
	}
	for _, name := range activeTmpfsVolumeNames() {
		if _, dup := seen[name]; dup {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

type volMetaEntry struct {
	info    volumeInfo
	hasMeta bool
	dev     uint64
	ino     uint64
}

type volUsageEntry struct {
	bytes      int64
	modGen     uint64
	dev        uint64
	ino        uint64
	mtimSec    int64
	mtimNsec   int64
	measuredAt time.Time
}

const (
	volUsageCacheTTL       = 1 * time.Hour
	volActiveUsageCacheTTL = 15 * time.Second
	volActiveUsageStaleTTL = 15 * time.Minute
	maxVolCacheSize        = 2048
)

type volUsageCall struct {
	done chan struct{}
	size int64
}

// volUsageWalkFn measures a volume directory tree; tests may replace it to
// assert cache hits and singleflight coalescing.
var volUsageWalkFn = treeDiskBytesWorkers

// volCacheGeneration holds lock-free sync.Maps for a given (volumeStore,
// cacheRoot) pair so GET /volumes, GET /volumes/{id}, GET /system/df, and
// volume write invalidations never contend on a shared mutex.
type volCacheGeneration struct {
	storeRoot  string
	cacheDir   string
	metaCount  atomic.Int32
	usageCount atomic.Int32
	meta       sync.Map // string -> *volMetaEntry
	usage      sync.Map // string -> *volUsageEntry
	modGen     sync.Map // string -> *atomic.Uint64
	flight     sync.Map // string -> *volUsageCall
	refreshing sync.Map // string -> struct{} (async stale-while-revalidate guard)
}

var volCacheGen atomic.Pointer[volCacheGeneration]

func volCacheCurrent() *volCacheGeneration {
	store, cache := volumeStore, cacheRoot
	for {
		cur := volCacheGen.Load()
		if cur != nil && cur.storeRoot == store && cur.cacheDir == cache {
			return cur
		}
		next := &volCacheGeneration{storeRoot: store, cacheDir: cache}
		if volCacheGen.CompareAndSwap(cur, next) {
			return next
		}
	}
}

func (g *volCacheGeneration) bumpModGen(name string) uint64 {
	if v, ok := g.modGen.Load(name); ok {
		return v.(*atomic.Uint64).Add(1)
	}
	counter := &atomic.Uint64{}
	actual, _ := g.modGen.LoadOrStore(name, counter)
	return actual.(*atomic.Uint64).Add(1)
}

func (g *volCacheGeneration) loadModGen(name string) uint64 {
	if v, ok := g.modGen.Load(name); ok {
		return v.(*atomic.Uint64).Load()
	}
	return 0
}

func cloneVolumeInfo(v volumeInfo) volumeInfo {
	if v.Labels != nil {
		v.Labels = maps.Clone(v.Labels)
	}
	return v
}

func noteVolumeChanged(name string) {
	g := volCacheCurrent()
	g.meta.Delete(name)
	g.usage.Delete(name)
	g.bumpModGen(name)
}

func forgetVolume(name string) {
	noteVolumeChanged(name)
}

func noteVolumeWritten(name string) {
	if name == "" {
		return
	}
	g := volCacheCurrent()
	g.usage.Delete(name)
	g.bumpModGen(name)
}

func noteVolumesWritten(names []string) {
	if len(names) == 0 {
		return
	}
	g := volCacheCurrent()
	for _, name := range names {
		if name == "" {
			continue
		}
		g.usage.Delete(name)
		g.bumpModGen(name)
	}
}

func volumeModGen(name string) uint64 {
	cur := volCacheGen.Load()
	if cur == nil || cur.storeRoot != volumeStore || cur.cacheDir != cacheRoot {
		return 0
	}
	return cur.loadModGen(name)
}

func lookupCachedVolumeUsage(name string, gen uint64, st unix.Stat_t, now time.Time) (int64, bool) {
	return lookupCachedVolumeUsageTTL(name, gen, st, now, volUsageCacheTTL)
}

func lookupCachedVolumeUsageTTL(name string, gen uint64, st unix.Stat_t, now time.Time, ttl time.Duration) (int64, bool) {
	cur := volCacheGen.Load()
	if cur == nil || cur.storeRoot != volumeStore || cur.cacheDir != cacheRoot {
		return 0, false
	}
	raw, ok := cur.usage.Load(name)
	if !ok {
		return 0, false
	}
	e := raw.(*volUsageEntry)
	if e.modGen != gen || e.dev != st.Dev || e.ino != st.Ino ||
		e.mtimSec != st.Mtim.Sec || e.mtimNsec != st.Mtim.Nsec ||
		now.Sub(e.measuredAt) >= ttl {
		return 0, false
	}
	return e.bytes, true
}

// lookupCachedVolumeUsageStale returns a cached active-volume size for
// stale-while-revalidate as long as the volume's identity (dev, ino) and
// explicit mutation generation (modGen) still match within ttl, tolerating
// root-dir mtime churn from a running container writing into the volume.
func lookupCachedVolumeUsageStale(name string, gen uint64, st unix.Stat_t, now time.Time, ttl time.Duration) (int64, bool) {
	cur := volCacheGen.Load()
	if cur == nil || cur.storeRoot != volumeStore || cur.cacheDir != cacheRoot {
		return 0, false
	}
	raw, ok := cur.usage.Load(name)
	if !ok {
		return 0, false
	}
	e := raw.(*volUsageEntry)
	if e.modGen != gen || e.dev != st.Dev || e.ino != st.Ino || now.Sub(e.measuredAt) >= ttl {
		return 0, false
	}
	return e.bytes, true
}

// measureVolumeUsageOnce coalesces concurrent tree walks for the same volume
// name so simultaneous GET /system/df calls do not double-walk large active or
// shared-cache volume trees.
func measureVolumeUsageOnce(name, mountpoint string, dirWorkers int) int64 {
	g := volCacheCurrent()
	call := &volUsageCall{done: make(chan struct{})}
	if existing, loaded := g.flight.LoadOrStore(name, call); loaded {
		c := existing.(*volUsageCall)
		<-c.done
		return c.size
	}
	size := volUsageWalkFn(mountpoint, dirWorkers)
	call.size = size
	g.flight.Delete(name)
	close(call.done)
	return size
}

// refreshCachedVolumeUsageAsync refreshes an active volume's cached size in
// the background at most once per volume so polling GET /system/df calls do
// not block on treeDiskBytesWorkers when a cached active volume ages past
// volActiveUsageCacheTTL (15s) within volActiveUsageStaleTTL (60s).
func refreshCachedVolumeUsageAsync(name, mountpoint string, gen uint64, st unix.Stat_t, dirWorkers int) {
	g := volCacheCurrent()
	if _, busy := g.refreshing.LoadOrStore(name, struct{}{}); busy {
		return
	}
	go func() {
		defer g.refreshing.Delete(name)
		size := measureVolumeUsageOnce(name, mountpoint, dirWorkers)
		var curSt unix.Stat_t
		if unix.Lstat(mountpoint, &curSt) != nil || curSt.Dev != st.Dev || curSt.Ino != st.Ino {
			return
		}
		storeCachedVolumeUsage(name, gen, curSt, size, time.Now())
	}()
}

// lookupCachedVolumeSizeHint returns any cached size for name from volCache
// without walking the directory tree. exact is true only when the cached entry
// still matches the live directory's modGen, dev, ino, mtim, and volUsageCacheTTL.
func lookupCachedVolumeSizeHint(name string) (size int64, exact bool) {
	cur := volCacheGen.Load()
	if cur == nil || cur.storeRoot != volumeStore || cur.cacheDir != cacheRoot {
		return 0, false
	}
	raw, ok := cur.usage.Load(name)
	if !ok {
		return 0, false
	}
	e := raw.(*volUsageEntry)
	if e.bytes < 0 {
		return 0, false
	}
	var st unix.Stat_t
	if unix.Lstat(volumePath(name), &st) == nil &&
		e.modGen == cur.loadModGen(name) &&
		e.dev == st.Dev && e.ino == st.Ino &&
		e.mtimSec == st.Mtim.Sec && e.mtimNsec == st.Mtim.Nsec &&
		time.Since(e.measuredAt) < volUsageCacheTTL {
		return e.bytes, true
	}
	return e.bytes, false
}

func storeCachedVolumeUsage(name string, gen uint64, st unix.Stat_t, size int64, now time.Time) {
	g := volCacheCurrent()
	if g.loadModGen(name) != gen {
		return
	}
	if g.usageCount.Load() >= maxVolCacheSize {
		g.usage.Clear()
		g.usageCount.Store(0)
	}
	entry := &volUsageEntry{
		bytes: size, modGen: gen, dev: st.Dev, ino: st.Ino,
		mtimSec: st.Mtim.Sec, mtimNsec: st.Mtim.Nsec, measuredAt: now,
	}
	if _, existed := g.usage.Swap(name, entry); !existed {
		g.usageCount.Add(1)
	}
	if g.loadModGen(name) != gen {
		g.usage.Delete(name)
	}
}

// inspectVolumeDirEntry reads volume metadata for a directory entry already
// known to exist under volumeStore/volumes, hitting volCache directly when the
// volume has immutable metadata so GET /volumes and GET /system/df avoid
// per-volume open/read/unmarshal syscalls.
func inspectVolumeDirEntry(name string) (volumeInfo, error) {
	cur := volCacheGen.Load()
	if cur != nil && cur.storeRoot == volumeStore && cur.cacheDir == cacheRoot {
		if raw, ok := cur.meta.Load(name); ok {
			e := raw.(*volMetaEntry)
			if e.hasMeta {
				return cloneVolumeInfo(e.info), nil
			}
		}
	}
	return inspectVolume(name)
}

func inspectVolume(name string) (volumeInfo, error) {
	v := volumeInfo{Name: name, Driver: "local", Scope: "local", Mountpoint: volumePath(name), Labels: map[string]string{}}
	i, err := os.Stat(volumePath(name))
	if err != nil {
		return v, err
	}
	if !i.IsDir() {
		return v, errors.New("invalid volume directory")
	}
	var dev, ino uint64
	haveIno := false
	if st, ok := i.Sys().(*syscall.Stat_t); ok {
		dev, ino, haveIno = uint64(st.Dev), st.Ino, true
		cur := volCacheGen.Load()
		if cur != nil && cur.storeRoot == volumeStore && cur.cacheDir == cacheRoot {
			if raw, ok := cur.meta.Load(name); ok {
				e := raw.(*volMetaEntry)
				if e.hasMeta && e.dev == dev && e.ino == ino {
					return cloneVolumeInfo(e.info), nil
				}
			}
		}
	}
	if path, shared := sharedCachePath(name); shared {
		v.Mountpoint = path
	}
	b, err := os.ReadFile(volumeMeta(name))
	if errors.Is(err, os.ErrNotExist) {
		v.CreatedAt = formatTime(i.ModTime())
		return v, nil
	}
	if err != nil {
		return v, err
	}
	var metadata volumeMetadata
	if err := json.Unmarshal(b, &metadata); err != nil {
		return v, err
	}
	v.CreatedAt = metadata.CreatedAt
	v.Labels = metadata.Labels
	v.createdBy = metadata.CreatedBy
	if haveIno {
		g := volCacheCurrent()
		if g.metaCount.Load() >= maxVolCacheSize {
			g.meta.Clear()
			g.metaCount.Store(0)
		}
		entry := &volMetaEntry{info: cloneVolumeInfo(v), hasMeta: true, dev: dev, ino: ino}
		if _, existed := g.meta.Swap(name, entry); !existed {
			g.metaCount.Add(1)
		}
	}
	return v, nil
}

type volumeMetadata struct {
	CreatedAt string
	Labels    map[string]string
	CreatedBy string `json:",omitempty"`
}

// Called under the engine lock. Existing named volumes keep their original labels.
// A new volume is durable when this returns: an answered create survives a
// crash, with its labels.
func ensureVolume(name string, labels map[string]string) error {
	return ensureVolumeBy(name, labels, "")
}

// ensureVolumeBy is ensureVolume recording the delegated socket's owner that
// created the volume (volumeInfo.createdBy); an existing volume keeps its own.
func ensureVolumeBy(name string, labels map[string]string, creator string) error {
	created, err := ensureVolumeNoSyncLocked(name, labels, creator)
	if err != nil || !created {
		return err
	}
	if err := syncVolumeNames(); err != nil {
		os.Remove(volumeMeta(name))
		os.Remove(volumePath(name))
		forgetVolume(name)
		return err
	}
	return nil
}

// stageVolumeMeta writes and syncs a temporary metadata file for name outside
// s.mu when the volume directory does not yet exist, so POST /volumes/create
// never runs f.Sync() while holding the global engine mutex.
func stageVolumeMeta(name string, labels map[string]string, creator string) (string, error) {
	if _, err := os.Stat(volumePath(name)); err == nil {
		return "", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	metadata := volumeMetadata{formatTime(time.Now()), labels, creator}
	b, err := json.Marshal(metadata)
	if err != nil {
		return "", err
	}
	tmp := volumeMeta(name) + ".tmp." + engineID()[:12]
	if err := writeFileOut(tmp, b, 0600); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// ensureVolumeNoSyncLocked creates the volume directory and metadata file
// without syncing the parent directories yet; callers that hold s.mu can
// release s.mu before calling syncVolumeNames so disk fsyncs never stall
// unrelated engine requests.
func ensureVolumeNoSyncLocked(name string, labels map[string]string, creator string) (bool, error) {
	return ensureVolumeWithStagedLocked(name, labels, creator, "")
}

// ensureVolumeWithStagedLocked creates the volume directory and atomically
// renames a pre-synced metadata file (stagedMeta) into place when supplied,
// avoiding any f.Sync() while s.mu is held.
func ensureVolumeWithStagedLocked(name string, labels map[string]string, creator, stagedMeta string) (bool, error) {
	if err := os.Mkdir(volumePath(name), 0755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	// Explicit: the engine inherited umask 077 before it set 022, and a 0700
	// volume is unusable by a non-root container user.
	if err := os.Chmod(volumePath(name), 0755); err != nil {
		os.Remove(volumePath(name))
		return false, err
	}
	var err error
	if stagedMeta != "" {
		err = os.Rename(stagedMeta, volumeMeta(name))
	} else {
		metadata := volumeMetadata{formatTime(time.Now()), labels, creator}
		var b []byte
		b, err = json.Marshal(metadata)
		if err == nil {
			// Out on the disk before the rename: a crash never leaves an empty
			// metadata file (writeOut).
			err = writeFileOut(volumeMeta(name)+".tmp", b, 0600)
		}
		if err == nil {
			err = os.Rename(volumeMeta(name)+".tmp", volumeMeta(name))
		}
	}
	if err != nil {
		os.Remove(volumeMeta(name))
		os.Remove(volumePath(name))
		forgetVolume(name)
		return false, err
	}
	noteVolumeChanged(name)
	return true, nil
}

// volumeRefs are the volumes c uses, each once: those its configuration
// mounts (what --volumes-from copied included) and, while its cache plan is
// attached, each legacy alias micropod-ci-scoped-<scope>-<kind> the plan
// binds: every kind of its scope for the /micropod/cache bind (it exposes
// them all), else the kind of each tool's own bind.
func (c *dockerContainer) volumeRefs() []string {
	var names []string
	add := func(name string) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	mounts, _ := c.Config.mounts()
	for _, m := range mounts {
		if m.Type == "volume" {
			add(m.Source)
		}
	}
	if p := c.Cache; p.attached() {
		for _, m := range p.Mounts {
			if m.Shim {
				continue
			}
			for _, kind := range allCacheKinds() {
				if m.Kind != "" && m.Kind != kind {
					continue
				}
				// Only a name legacyCacheVolume reads back as this scope and kind.
				alias := "micropod-ci-scoped-" + p.Scope + "-" + kind
				if scope, k, ok := legacyCacheVolume(alias); ok && scope == p.Scope && k == kind {
					add(alias)
				}
			}
		}
	}
	return names
}

// volumeRefsLocked counts, for each volume, the containers viewer sees (""
// for every one), running or not, that use it (volumeRefs). It is the
// engine's one answer to whether a container uses a volume: a removal
// refuses one in use (volumeRemoval), the anonymous sweep keeps it, system
// df counts it and the container list's volume filter matches it. Call with
// s.mu held.
func (s *dockerEngine) volumeRefsLocked(viewer string) map[string]int {
	refs := map[string]int{}
	for _, c := range s.containers {
		if !seesContainer(viewer, c) {
			continue
		}
		for _, name := range c.volumeRefs() {
			refs[name]++
		}
	}
	return refs
}

// volumeInUse reports whether any container uses the volume name. Call with
// s.mu held.
func (s *dockerEngine) volumeInUse(name string) bool { return s.volumeRefsLocked("")[name] > 0 }
func matchesLabels(labels map[string]string, filters []string) bool {
	for _, q := range filters {
		k, v, has := strings.Cut(q, "=")
		got, ok := labels[k]
		if !ok || (has && got != v) {
			return false
		}
	}
	return true
}
func (s *dockerEngine) volumes(w http.ResponseWriter, r *http.Request, path string) error {
	if path == "/prune" && r.Method == "POST" {
		return s.pruneVolumes(w, r)
	}
	if path == "/create" && r.Method == "POST" {
		b, err := readBody(w, r)
		if err != nil {
			return err
		}
		var opts struct {
			Name, Driver string
			Labels       map[string]string
		}
		var raw map[string]any
		if json.Unmarshal(b, &opts) != nil || json.Unmarshal(b, &raw) != nil {
			return fail(400, "invalid volume request")
		}
		if err := supportedOptions(raw, "Name Driver Labels"); err != nil {
			return fail(400, err.Error())
		}
		if opts.Name == "" {
			opts.Name = engineID()
		}
		if !dockerName.MatchString(opts.Name) || (opts.Driver != "" && opts.Driver != "local") {
			return fail(400, "expected a local named volume")
		}
		viewer := viewerOf(r.Context())
		stampedLabels := stampFamily(r.Context(), opts.Labels)
		// Write and f.Sync() the temporary metadata file before acquiring s.mu
		// so disk fsync latency never blocks concurrent engine requests.
		stagedMeta, stageErr := stageVolumeMeta(opts.Name, stampedLabels, viewer)
		if stageErr != nil {
			return stageErr
		}
		s.mu.Lock()
		err = s.socketOwnerGoneLocked(viewer)
		var created bool
		if err == nil {
			_, span := lifecycleStep(r.Context(), "volume.ensure")
			created, err = ensureVolumeWithStagedLocked(opts.Name, stampedLabels, viewer, stagedMeta)
			if created && err == nil && stagedMeta != "" {
				stagedMeta = "" // renamed into place
			}
			if span != nil && err == nil {
				span.SetAttributes(attribute.Bool("micropod.volume.created", created))
			}
			endStep(span, err)
		}
		var v volumeInfo
		if err == nil {
			v, err = inspectVolume(opts.Name)
		}
		if err == nil && !s.seesVolumeLocked(viewer, v) {
			// Names are the machine's; another job's volume is not there.
			err = fail(http.StatusConflict, "a volume named "+opts.Name+" is another job's. "+ownNamesAdvice)
		} else if err == nil && viewer == "" && v.createdBy != "" {
			// The host's socket does not adopt a volume a container's socket
			// created (hostJoinLocked).
			err = fail(http.StatusConflict, "a volume named "+opts.Name+" already exists")
		}
		s.mu.Unlock()
		if stagedMeta != "" {
			os.Remove(stagedMeta)
		}
		if err == nil && created {
			// Sync directories after releasing s.mu so disk fsyncs never block
			// concurrent API requests, while staying durable before HTTP 201.
			_, span := lifecycleStep(r.Context(), "volume.sync")
			syncErr := syncVolumeNames()
			endStep(span, syncErr)
			if syncErr != nil {
				s.mu.Lock()
				if !s.volumeInUse(opts.Name) {
					os.Remove(volumeMeta(opts.Name))
					os.Remove(volumePath(opts.Name))
					forgetVolume(opts.Name)
				}
				s.mu.Unlock()
				return syncErr
			}
		}
		if err != nil {
			return err
		}
		if created {
			s.volumeEvent(v.Name, "create", v.Driver, v.createdBy)
		}
		writeJSON(w, 201, v)
		return nil
	}
	if path == "" && r.Method == "GET" {
		filters, err := dockerFilters(r.URL.Query().Get("filters"), "label", "name", "driver", "dangling")
		if err != nil {
			return err
		}
		names := compileDockerNameFilter(filters["name"])
		viewer := viewerOf(r.Context())
		// Snapshot container references and read directory/volume metadata off s.mu
		// so disk I/O never stalls concurrent container starts or execs.
		var refs map[string]int
		if len(filters["dangling"]) > 0 {
			s.mu.RLock()
			refs = s.volumeRefsLocked("")
			s.mu.RUnlock()
		}
		volNames, err := allVolumeNames()
		if err != nil {
			return err
		}
		hasNameFilter := len(filters["name"]) > 0
		candidates := make([]volumeInfo, 0, len(volNames))
		for _, vname := range volNames {
			if hasNameFilter && !names.matches(vname) {
				continue
			}
			v, inspectErr := inspectVolumeDirEntry(vname)
			if inspectErr != nil {
				if os.IsNotExist(inspectErr) {
					forgetVolume(vname)
					continue
				}
				return inspectErr
			}
			candidates = append(candidates, v)
		}
		list := make([]volumeInfo, 0, len(candidates))
		s.mu.RLock()
		for _, v := range candidates {
			if !s.seesVolumeLocked(viewer, v) {
				continue
			}
			match := matchesLabels(v.Labels, filters["label"])
			for k, values := range filters {
				if k == "label" || len(values) == 0 {
					continue
				}
				ok := k == "name" && names.matches(v.Name)
				for _, value := range values {
					ok = ok || k == "driver" && v.Driver == value || k == "dangling" && truth(value) != (refs[v.Name] > 0)
				}
				match = match && ok
			}
			if match {
				list = append(list, v)
			}
		}
		s.mu.RUnlock()
		writeJSON(w, 200, map[string]any{"Volumes": list, "Warnings": []string{}})
		return nil
	}
	name := strings.TrimPrefix(path, "/")
	if !dockerName.MatchString(name) {
		return fail(404, "no such volume")
	}
	viewer := viewerOf(r.Context())
	if r.Method == "GET" {
		// Read volume metadata off s.mu so high-frequency inspect/404 probes
		// never stall behind exclusive container mutations or perform disk I/O
		// under the engine lock.
		v, err := inspectVolume(name)
		if err == nil {
			s.mu.RLock()
			visible := s.seesVolumeLocked(viewer, v)
			s.mu.RUnlock()
			if !visible {
				err = os.ErrNotExist
			}
		}
		if err != nil {
			if os.IsNotExist(err) {
				return fail(404, "no such volume")
			}
			return err
		}
		writeJSON(w, 200, v)
		return nil
	}
	if r.Method != "DELETE" {
		return fail(501, "unsupported volume operation")
	}
	s.mu.Lock()
	v, err := inspectVolume(name)
	if err == nil && (!s.seesVolumeLocked(viewer, v) || viewer != "" && v.createdBy != viewer) {
		// Another job's, or (to remove) one this delegated socket did not create.
		err = os.ErrNotExist
	}
	if err != nil {
		s.mu.Unlock()
		if os.IsNotExist(err) {
			if truth(r.URL.Query().Get("force")) {
				w.WriteHeader(204)
				return nil
			}
			return fail(404, "no such volume")
		}
		return err
	}
	removal := s.volumeRemovalLocked()
	err = removal.remove(name)
	s.mu.Unlock()
	// Durable before the answer, as the create is (commit). The volume name is
	// gone and synced to disk before HTTP 204 returns, while data unlinking runs
	// asynchronously in volume-trash/ so deleting multi-GiB volumes returns in
	// milliseconds instead of blocking callers for seconds.
	if err := errors.Join(err, removal.commit(false)); err != nil {
		return err
	}
	s.volumeEvent(name, "destroy", v.Driver, v.createdBy)
	w.WriteHeader(204)
	return nil
}

// volumeRemoval removes volumes as one: each under s.mu (remove), then, s.mu
// released, one syncVolumeNames for them all before any is answered
// (commit), and only then their data. Every removal of a volume goes through
// one, so none is answered before it is on the disk: a crash after the
// answer never brings the volume back, whole and with its data (its rename
// into the trash had not reached the disk). Syncing without s.mu keeps disk
// fsyncs from stalling unrelated engine requests.
type volumeRemoval struct {
	s *dockerEngine
	// refs is volumeRefsLocked(""), counted once: make every removal of a
	// volumeRemoval in the hold of s.mu it was started in.
	refs map[string]int
	// sizes has commit measure each removed volume's data before deleting
	// it (removedVolume.size), for a prune's SpaceReclaimed.
	sizes   bool
	removed []removedVolume
	// stray is data a removal that then failed had moved aside: deleted
	// with the rest.
	stray []string
}

// removedVolume is a volume a volumeRemoval removed: data is what
// removeVolumeLocked moved aside ("" for nothing), size the disk it took
// (volumeRemoval.sizes), and err why it could not be deleted (commit(true)).
type removedVolume struct {
	name, data string
	size       int64
	hintSize   int64
	exactSize  bool
	tmpfs      bool
	err        error
}

// volumeRemovalLocked starts a removal. Call with s.mu held, and commit it
// once s.mu is released.
func (s *dockerEngine) volumeRemovalLocked() *volumeRemoval { return &volumeRemoval{s: s} }

// inUse reports whether a container uses the volume name (volumeRefsLocked).
// Call with s.mu held.
func (r *volumeRemoval) inUse(name string) bool {
	if r.refs == nil {
		r.refs = r.s.volumeRefsLocked("")
	}
	return r.refs[name] > 0
}

// remove removes the volume name (removeVolumeLocked); 409 while a container
// uses it. Call with s.mu held.
func (r *volumeRemoval) remove(name string) error {
	if r.inUse(name) {
		return fail(409, "volume is in use")
	}
	tmpfs := isTmpfsVolume(name)
	hintSize, exactSize := lookupCachedVolumeSizeHint(name)
	data, err := removeVolumeLocked(name)
	if err != nil {
		if data != "" {
			r.stray = append(r.stray, data)
		}
		return err
	}
	noteVolumeDeleted(name)
	r.removed = append(r.removed, removedVolume{
		name:      name,
		data:      data,
		hintSize:  hintSize,
		exactSize: exactSize,
		tmpfs:     tmpfs,
	})
	return nil
}

// needsSync reports whether r contains any non-tmpfs volume removals or stray
// directories whose metadata/name deletion requires an ext4 directory sync.
func (r *volumeRemoval) needsSync() bool {
	if r == nil || len(r.removed)+len(r.stray) == 0 {
		return false
	}
	if len(r.stray) > 0 {
		return true
	}
	for _, v := range r.removed {
		if !v.tmpfs {
			return true
		}
	}
	return false
}

// discardAsync launches background volume-trash/ deletion and osDiskReclaim
// notifications for r after the caller has already durably synced the volume
// store directories (for example, coalesced with a container retire commit).
func (r *volumeRemoval) discardAsync() {
	if r == nil || len(r.removed)+len(r.stray) == 0 {
		return
	}
	// Capture hooks synchronously before spawning background goroutines so
	// concurrent hook swaps in tests never race with async trash deletion.
	delFn := deleteVolumeData
	reclaim := osDiskReclaim
	for _, data := range r.stray {
		if data == "" {
			continue
		}
		go func(p string) {
			if err := delFn(p); err != nil {
				log.Printf("delete a removed volume's data: %v", err)
			}
		}(data)
	}
	for _, v := range r.removed {
		go func(v removedVolume) {
			var derr error
			if v.data != "" {
				derr = delFn(v.data)
			}
			if derr != nil {
				log.Printf("delete the data of removed volume %s: %v", v.name, derr)
			} else if !v.tmpfs && reclaim != nil {
				freed := uint64(4 << 20)
				if v.hintSize > 0 && uint64(v.hintSize) > freed {
					freed = uint64(v.hintSize)
				}
				reclaim.noteFreed(freed)
			}
		}(v)
	}
}

// commit makes r's removals durable with one syncVolumeNames (skipped when
// every removed volume lived on volatile tmpfs), then deletes their data:
// before it returns with wait (in parallel; removedVolume.err), else in the
// background, logging what fails. Call without s.mu, before any of the
// removals is answered. It returns the sync's error; the data goes even then,
// as the names are free already. A nil r commits nothing.
func (r *volumeRemoval) commit(wait bool) error {
	if r == nil || len(r.removed)+len(r.stray) == 0 {
		return nil
	}
	var err error
	if r.needsSync() {
		err = syncVolumeNames()
	}
	if !wait {
		r.discardAsync()
		return err
	}
	// Capture hooks synchronously before spawning background goroutines so
	// concurrent hook swaps in tests never race with async trash deletion.
	delFn := deleteVolumeData
	for _, data := range r.stray {
		if data == "" {
			continue
		}
		go func(p string) {
			if err := delFn(p); err != nil {
				log.Printf("delete a removed volume's data: %v", err)
			}
		}(data)
	}
	if len(r.removed) == 0 {
		return err
	}
	workers := min(len(r.removed), 4)
	dirWorkers := max(dfConcurrency/workers, 2)
	jobs := make(chan int, len(r.removed))
	for i := range r.removed {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				v := &r.removed[i]
				if r.sizes && v.data != "" {
					if v.exactSize {
						v.size = v.hintSize
					} else {
						v.size = treeDiskBytesWorkers(v.data, dirWorkers)
					}
				}
				v.err = discardVolumeData(v.data)
				if v.err == nil && !v.tmpfs {
					freed := uint64(4 << 20)
					if v.size > 0 && uint64(v.size) > freed {
						freed = uint64(v.size)
					} else if v.hintSize > 0 && uint64(v.hintSize) > freed {
						freed = uint64(v.hintSize)
					}
					osDiskReclaim.noteFreed(freed)
				}
			}
		})
	}
	wg.Wait()
	return err
}

// join adds what other removed to r, for one commit of both: other was made
// in a hold of s.mu of its own, its references counted there.
func (r *volumeRemoval) join(other *volumeRemoval) {
	r.removed = append(r.removed, other.removed...)
	r.stray = append(r.stray, other.stray...)
}

// dataErr joins the errors deleting the removed volumes' data, once a
// commit(true) has.
func (r *volumeRemoval) dataErr() error {
	var errs []error
	for _, v := range r.removed {
		errs = append(errs, v.err)
	}
	return errors.Join(errs...)
}

// syncVolumeNames makes the volumes' names durable: a created or removed
// volume's metadata file and directory, by syncing the two directories that
// name them (deduplicated to one ext4 journal commit on the OS disk).
func syncVolumeNames() error {
	return syncHookedDirs(syncRecordDir, syncDir, filepath.Join(volumeStore, "volume-meta"), filepath.Join(volumeStore, "volumes"))
}

// volumeTrash holds the data of removed volumes until it is deleted
// (removeVolumeLocked); beside volumes/, so a rename moves a tree there.
func volumeTrash() string { return filepath.Join(volumeStore, "volume-trash") }

// deleteVolumeData deletes a removed volume's data; a variable only so tests
// can see when it runs.
var deleteVolumeData = removeAllParallel

// removeAllParallel removes path and any children it contains using Linux
// dirfd-relative openat + getdents64 + unlinkat with pooled 32 KiB buffers and
// bounded concurrency across top-level subtrees. Regular files and symlinks
// are unlinked directly via d_type without per-file Lstat, filepath.Join, or
// string allocations; read-only (0555/0000) directories are lazily chmodded
// via fchmod/fchmodat so Go module caches delete cleanly in parallel.
func removeAllParallel(path string) error {
	if path == "" {
		return nil
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	rootFD, err := unix.Open(path, dirFlags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			if rerr := os.Remove(path); rerr != nil && !os.IsNotExist(rerr) {
				return rerr
			}
			return nil
		}
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			_ = os.Chmod(path, 0700)
			rootFD, err = unix.Open(path, dirFlags, 0)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					return nil
				}
				if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
					if rerr := os.Remove(path); rerr != nil && !os.IsNotExist(rerr) {
						return rerr
					}
					return nil
				}
				return os.RemoveAll(path)
			}
		} else {
			return err
		}
	}

	sem := make(chan struct{}, dfConcurrency)
	var (
		overflowMu sync.Mutex
		overflow   []string
	)
	addOverflow := func(p string) {
		overflowMu.Lock()
		overflow = append(overflow, p)
		overflowMu.Unlock()
	}

	// removeSubtreeDF empties dirFD recursively via openatRaw + unlinkatRaw
	// without allocating path strings or DirEntry slices.
	var removeSubtreeDF func(dirFD int, basePath string, segs *[maxDirWalkFDDepth][]byte, depth int, bufs *dirBufStack) error
	removeSubtreeDF = func(dirFD int, basePath string, segs *[maxDirWalkFDDepth][]byte, depth int, bufs *dirBufStack) error {
		chmodded := false
		ensureWritable := func() {
			if !chmodded {
				chmodded = true
				_ = unix.Fchmod(dirFD, 0700)
			}
		}
		var (
			firstErr error
			st       unix.Stat_t
		)
		buf := bufs.at(depth)
		forEachDirent(dirFD, buf, func(name, nameNul []byte, dType uint8) {
			isDir := dType == unix.DT_DIR
			if dType == unix.DT_UNKNOWN {
				if fstatatRaw(dirFD, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) == 0 {
					isDir = (st.Mode & unix.S_IFMT) == unix.S_IFDIR
				}
			}
			if !isDir {
				errno := unlinkatRaw(dirFD, nameNul, 0)
				if errno == 0 || errno == unix.ENOENT {
					return
				}
				if errno == unix.EACCES || errno == unix.EPERM {
					ensureWritable()
					errno = unlinkatRaw(dirFD, nameNul, 0)
					if errno == 0 || errno == unix.ENOENT {
						return
					}
				}
				if errno == unix.EISDIR {
					isDir = true
				} else {
					if firstErr == nil {
						firstErr = errno
					}
					return
				}
			}
			if depth+1 >= maxDirWalkFDDepth {
				addOverflow(joinPathSegs(basePath, segs[:depth], name))
				return
			}
			cfd, errno := openatRaw(dirFD, nameNul, dirFlags)
			if errno == unix.EACCES || errno == unix.EPERM {
				_ = unix.Fchmodat(dirFD, string(name), 0700, 0)
				cfd, errno = openatRaw(dirFD, nameNul, dirFlags)
			}
			if errno == unix.ENOENT {
				return
			}
			if errno == unix.ENOTDIR || errno == unix.ELOOP {
				if uerr := unlinkatRaw(dirFD, nameNul, 0); uerr != 0 && uerr != unix.ENOENT && firstErr == nil {
					firstErr = uerr
				}
				return
			}
			if errno == unix.EMFILE || errno == unix.ENFILE {
				addOverflow(joinPathSegs(basePath, segs[:depth], name))
				return
			}
			if errno != 0 {
				addOverflow(joinPathSegs(basePath, segs[:depth], name))
				return
			}
			segs[depth] = name
			if err := removeSubtreeDF(cfd, basePath, segs, depth+1, bufs); err != nil && firstErr == nil {
				firstErr = err
			}
			_ = unix.Close(cfd)
			uerr := unlinkatRaw(dirFD, nameNul, unix.AT_REMOVEDIR)
			if uerr == unix.EACCES || uerr == unix.EPERM {
				ensureWritable()
				uerr = unlinkatRaw(dirFD, nameNul, unix.AT_REMOVEDIR)
			}
			if uerr == unix.ENOTEMPTY || uerr == unix.EEXIST {
				addOverflow(joinPathSegs(basePath, segs[:depth], name))
			} else if uerr != 0 && uerr != unix.ENOENT && firstErr == nil {
				firstErr = uerr
			}
		})
		return firstErr
	}

	// removeFanout empties dirFD while allowing up to `fanout` top levels to
	// dispatch subdirectories across bounded parallel workers.
	var removeFanout func(dirFD int, dirPath string, fanout int, bufs *dirBufStack) error
	removeFanout = func(dirFD int, dirPath string, fanout int, bufs *dirBufStack) error {
		var (
			chmodOnce sync.Once
			subNames  []string
			firstErr  error
			st        unix.Stat_t
		)
		ensureWritable := func() {
			chmodOnce.Do(func() {
				_ = unix.Fchmod(dirFD, 0700)
			})
		}
		forEachDirent(dirFD, bufs.at(0), func(name, nameNul []byte, dType uint8) {
			isDir := dType == unix.DT_DIR
			if dType == unix.DT_UNKNOWN {
				if fstatatRaw(dirFD, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) == 0 {
					isDir = (st.Mode & unix.S_IFMT) == unix.S_IFDIR
				}
			}
			if !isDir {
				errno := unlinkatRaw(dirFD, nameNul, 0)
				if errno == 0 || errno == unix.ENOENT {
					return
				}
				if errno == unix.EACCES || errno == unix.EPERM {
					ensureWritable()
					errno = unlinkatRaw(dirFD, nameNul, 0)
					if errno == 0 || errno == unix.ENOENT {
						return
					}
				}
				if errno == unix.EISDIR {
					isDir = true
				} else {
					if firstErr == nil {
						firstErr = errno
					}
					return
				}
			}
			subNames = append(subNames, string(name))
		})
		if len(subNames) == 0 {
			return firstErr
		}
		openChild := func(sub string) (int, error) {
			cfd, cerr := unix.Openat(dirFD, sub, dirFlags, 0)
			if cerr != nil && (errors.Is(cerr, unix.EACCES) || errors.Is(cerr, unix.EPERM)) {
				_ = unix.Fchmodat(dirFD, sub, 0700, 0)
				cfd, cerr = unix.Openat(dirFD, sub, dirFlags, 0)
			}
			return cfd, cerr
		}
		unlinkChildDir := func(sub, subPath string) error {
			uerr := unix.Unlinkat(dirFD, sub, unix.AT_REMOVEDIR)
			if uerr != nil && (errors.Is(uerr, unix.EACCES) || errors.Is(uerr, unix.EPERM)) {
				ensureWritable()
				uerr = unix.Unlinkat(dirFD, sub, unix.AT_REMOVEDIR)
			}
			if uerr == nil || errors.Is(uerr, unix.ENOENT) {
				return nil
			}
			if errors.Is(uerr, unix.ENOTEMPTY) || errors.Is(uerr, unix.EEXIST) {
				addOverflow(subPath)
				return nil
			}
			return uerr
		}
		if len(subNames) == 1 {
			sub := subNames[0]
			subPath := dirPath + "/" + sub
			cfd, cerr := openChild(sub)
			if cerr != nil {
				if errors.Is(cerr, unix.ENOENT) {
					return firstErr
				}
				if errors.Is(cerr, unix.ENOTDIR) || errors.Is(cerr, unix.ELOOP) {
					if uerr := unix.Unlinkat(dirFD, sub, 0); uerr != nil && !errors.Is(uerr, unix.ENOENT) && firstErr == nil {
						firstErr = uerr
					}
					return firstErr
				}
				addOverflow(subPath)
				return firstErr
			}
			var rerr error
			if fanout > 1 {
				rerr = removeFanout(cfd, subPath, fanout-1, bufs)
			} else {
				var segs [maxDirWalkFDDepth][]byte
				rerr = removeSubtreeDF(cfd, subPath, &segs, 0, bufs)
			}
			_ = unix.Close(cfd)
			if rerr != nil && firstErr == nil {
				firstErr = rerr
			}
			if uerr := unlinkChildDir(sub, subPath); uerr != nil && firstErr == nil {
				firstErr = uerr
			}
			return firstErr
		}
		// Multiple subdirectories: fan out across bounded worker slots, with
		// each worker running zero-alloc depth-first openatRaw/unlinkatRaw.
		var (
			wg    sync.WaitGroup
			errMu sync.Mutex
		)
		record := func(err error) {
			if err == nil {
				return
			}
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			errMu.Unlock()
		}
		removeOneSub := func(sub string, wBufs *dirBufStack) {
			subPath := dirPath + "/" + sub
			cfd, cerr := openChild(sub)
			if cerr != nil {
				if errors.Is(cerr, unix.ENOENT) {
					return
				}
				if errors.Is(cerr, unix.ENOTDIR) || errors.Is(cerr, unix.ELOOP) {
					if uerr := unix.Unlinkat(dirFD, sub, 0); uerr != nil && !errors.Is(uerr, unix.ENOENT) {
						record(uerr)
					}
					return
				}
				addOverflow(subPath)
				return
			}
			var segs [maxDirWalkFDDepth][]byte
			record(removeSubtreeDF(cfd, subPath, &segs, 0, wBufs))
			_ = unix.Close(cfd)
			record(unlinkChildDir(sub, subPath))
		}
		for _, sub := range subNames[1:] {
			select {
			case sem <- struct{}{}:
				wg.Go(func() {
					defer func() { <-sem }()
					var wBufs dirBufStack
					defer wBufs.release()
					removeOneSub(sub, &wBufs)
				})
			default:
				removeOneSub(sub, bufs)
			}
		}
		removeOneSub(subNames[0], bufs)
		wg.Wait()
		return firstErr
	}

	var rootBufs dirBufStack
	firstErr := removeFanout(rootFD, path, 3, &rootBufs)
	rootBufs.release()
	_ = unix.Close(rootFD)

	if len(overflow) > 0 {
		for _, p := range overflow {
			if oerr := os.RemoveAll(p); oerr != nil && firstErr == nil {
				firstErr = oerr
			}
		}
		if oerr := os.RemoveAll(path); oerr != nil && firstErr == nil {
			firstErr = oerr
		}
		return firstErr
	}
	if rerr := os.Remove(path); rerr != nil && !os.IsNotExist(rerr) {
		if errors.Is(rerr, unix.ENOTEMPTY) || errors.Is(rerr, unix.EEXIST) || errors.Is(rerr, os.ErrPermission) {
			return os.RemoveAll(path)
		}
		if firstErr == nil {
			firstErr = rerr
		}
	}
	return firstErr
}

// makeVolumeTrash makes volumeTrash (tests make it fail).
var makeVolumeTrash = func() error { return os.MkdirAll(volumeTrash(), 0700) }

// removeVolumeLocked removes the volume name, which no container uses
// (volumeRemoval.remove checks). Under s.mu it only moves the volume's
// directory into volumeTrash and drops its metadata, so the name is free at
// once; the caller deletes the data it returns (discardVolumeData) once it
// has released s.mu. A volume's tree (a node_modules, a build cache) can take
// seconds to delete, and every engine request needs that lock. An engine
// start deletes what a crash left in volumeTrash (sweepVolumeTrash). Call
// with s.mu held, through a volumeRemoval.
func removeVolumeLocked(name string) (data string, err error) {
	if isTmpfsVolume(name) {
		return removeTmpfsVolumeLocked(name)
	}
	if err := makeVolumeTrash(); errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		// The OS disk is full and the trash was never made (the engine makes
		// it at start; this one could not). A new directory needs a block
		// the disk does not have, so moving the data aside would leave every
		// removal failing, and the space a removal is for never coming back
		// (battle gate diskfull, run before-e31c400a-diskfull): delete it
		// here, under s.mu, however long that takes.
		log.Printf("volume %s: no room for the removed volumes' directory (%v): deleting its data in place", name, err)
		if err := deleteVolumeData(volumePath(name)); err != nil {
			return "", err
		}
		if err := os.Remove(volumeMeta(name)); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		forgetVolume(name)
		return "", nil
	} else if err != nil {
		return "", err
	}
	data = filepath.Join(volumeTrash(), name+"."+engineID()[:16])
	if err := os.Rename(volumePath(name), data); errors.Is(err, os.ErrNotExist) {
		data = ""
	} else if err != nil {
		return "", err
	}
	if err := os.Remove(volumeMeta(name)); err != nil && !os.IsNotExist(err) {
		forgetVolume(name)
		return data, err
	}
	forgetVolume(name)
	return data, nil
}

// discardVolumeData deletes data, what removeVolumeLocked moved aside ("" for
// nothing). Call without s.mu.
func discardVolumeData(data string) error {
	if data == "" {
		return nil
	}
	return deleteVolumeData(data)
}

// sweepVolumeTrash deletes, in the background, the data of volumes whose
// removal a stop or crash interrupted before it was deleted. Call before
// anything removes a volume.
func sweepVolumeTrash() {
	recoverTmpfsVolumes()
	trash := volumeTrash()
	// Made now, while the disk has room: on a full OS disk the directory
	// could not be made, and a removal could then not move a volume aside.
	if err := makeVolumeTrash(); err != nil {
		log.Printf("make the removed volumes' directory: %v", err)
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("read removed volumes' data: %v", err)
		}
		return
	}
	go func() {
		for _, e := range entries {
			if err := removeAllParallel(filepath.Join(trash, e.Name())); err != nil {
				log.Printf("delete a removed volume's data: %v", err)
			}
		}
	}()
}
