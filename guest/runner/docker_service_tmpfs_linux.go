package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// In-memory tmpfs backing for ephemeral database/broker anonymous volumes
// (postgres, redis, valkey, mongo, rabbitmq, clickhouse).
//
// Official database images declare VOLUME paths (e.g. /var/lib/postgresql/data,
// /data, /data/db). Without tmpfs backing, every testcontainer initdb and WAL
// fsync hits ext4 on /dev/vda and issues a host APFS fsync(disk.ext4), turning
// short CI test runs into hundreds of thousands of Virtio-Blk flushes.
//
// Placing eligible ephemeral anonymous volumes on one kernel-bounded tmpfs
// pool (/run/micropod-oci/tmpfs-volumes) gives:
//   - Instant noop_fsync WAL commits and RAM-bandwidth I/O with zero OS disk wear;
//   - Full Docker volume semantics (copyUpVolumes uid/gid/mode, docker cp,
//     stop/start within a boot, docker inspect, volumes-from, rm -v, family
//     cleanup, and anonymous volume pruning);
//   - One shared hard kernel cap (clamped to <= 50% of VM RAM) plus a live
//     headroom guard (>= 20% pool free and >= 25% VM MemAvailable) that
//     gracefully falls back to ext4 instead of risking OOM.
//
// Containers with a durable restart policy (always, unless-stopped, on-failure)
// and databases that default to O_DIRECT on Linux (mysql, mariadb, minio) are
// never placed on tmpfs automatically.

const (
	// Default pool cap when the owner sets --ephemeral-service-tmpfs on.
	defaultEphemeralServiceTmpfsBytes uint64 = 4 << 30 // 4 GiB
	// Allowed bounds for cache.ephemeralServiceTmpfsBytes (256 MiB..32 GiB).
	minEphemeralServiceTmpfsBytes uint64 = 256 << 20
	maxEphemeralServiceTmpfsBytes uint64 = 32 << 30

	// Label stamped on tmpfs-backed anonymous volumes (for inspect & pruning).
	dockerTmpfsBackingLabel = "io.micropod.volume.backing"
	dockerTmpfsBackingValue = "tmpfs"

	// Per-container opt-in/opt-out label (on|off).
	serviceTmpfsLabel      = "io.micropod.service.tmpfs"
	serviceTmpfsLabelAlias = "com.micropod.service.tmpfs"
)

// tmpfsSafeServiceDaemons are database/broker daemons that use buffered I/O
// (no default O_DIRECT on Linux, which tmpfs rejects with EINVAL) and benefit
// heavily from tmpfs-backed ephemeral anonymous volumes during CI/tests.
var tmpfsSafeServiceDaemons = map[string]bool{
	"postgres":          true,
	"redis-server":      true,
	"valkey-server":     true,
	"mongod":            true,
	"rabbitmq-server":   true,
	"clickhouse-server": true,
}

// tmpfsVolumeStore is the mount point of the bounded tmpfs pool; a variable so
// tests can redirect it to a temporary directory.
var tmpfsVolumeStore = "/run/micropod-oci/tmpfs-volumes"

var (
	tmpfsVolumes     sync.Map // volumeName (string) -> struct{}
	tmpfsPoolMu      sync.Mutex
	tmpfsPoolMounted bool
	tmpfsPoolCap     uint64
	tmpfsPoolRoot    string

	// Injectable hooks for unprivileged unit tests.
	tmpfsVolumeMountFn    = mountServiceTmpfsPool
	tmpfsVolumeHeadroomFn = checkServiceTmpfsHeadroom
	tmpfsMemInfoFn        = readVMMemInfo

	// Atomic metrics for /micropod/volumes/anonymous and /micropod/metrics.
	serviceTmpfsCreated   atomic.Uint64
	serviceTmpfsRemoved   atomic.Uint64
	serviceTmpfsFallbacks atomic.Uint64
	serviceTmpfsLastWarn  atomic.Int64
)

type serviceTmpfsReport struct {
	Enabled         bool   `json:"enabled"`
	ConfiguredBytes uint64 `json:"configured_bytes"`
	PoolBytes       uint64 `json:"pool_bytes,omitempty"`
	UsedBytes       uint64 `json:"used_bytes,omitempty"`
	FreeBytes       uint64 `json:"free_bytes,omitempty"`
	Active          int    `json:"active"`
	Created         uint64 `json:"created"`
	Removed         uint64 `json:"removed"`
	Fallbacks       uint64 `json:"fallbacks"`
}

func parseEphemeralServiceTmpfsBytes(raw json.RawMessage) (uint64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("ephemeralServiceTmpfsBytes %s is not a whole number of bytes", strings.TrimSpace(string(raw)))
	}
	if v == 0 {
		return 0, nil
	}
	if v < 0 || uint64(v) < minEphemeralServiceTmpfsBytes || uint64(v) > maxEphemeralServiceTmpfsBytes {
		return 0, fmt.Errorf("ephemeralServiceTmpfsBytes %d is outside %d to %d", v, minEphemeralServiceTmpfsBytes, maxEphemeralServiceTmpfsBytes)
	}
	return uint64(v), nil
}

func isTmpfsVolume(name string) bool {
	if name == "" {
		return false
	}
	_, ok := tmpfsVolumes.Load(name)
	return ok
}

func trackTmpfsVolume(name string) {
	if name != "" {
		tmpfsVolumes.Store(name, struct{}{})
	}
}

func untrackTmpfsVolume(name string) {
	if name != "" {
		tmpfsVolumes.Delete(name)
	}
}

func activeTmpfsVolumeNames() []string {
	var out []string
	tmpfsVolumes.Range(func(k, _ any) bool {
		if s, ok := k.(string); ok {
			out = append(out, s)
		}
		return true
	})
	return out
}

func volumeDirRoot(name string) string {
	if isTmpfsVolume(name) {
		return filepath.Join(tmpfsVolumeStore, "volumes")
	}
	return filepath.Join(volumeStore, "volumes")
}

// shouldUseServiceTmpfs decides whether a newly created container's anonymous
// image volumes should live on the in-memory tmpfs pool.
func shouldUseServiceTmpfs(pol cachePolicy, spec dockerConfig, imgEntrypoint, imgCmd []string) (bool, uint64) {
	// Never back durable/restarting containers with volatile tmpfs.
	if rp := strings.ToLower(strings.TrimSpace(spec.HostConfig.RestartPolicy.Name)); rp != "" && rp != "no" {
		return false, 0
	}
	if raw, ok := cacheLabel(spec.Labels, serviceTmpfsLabel, serviceTmpfsLabelAlias); ok {
		v := strings.ToLower(strings.TrimSpace(raw))
		switch v {
		case "off", "false", "0", "no":
			return false, 0
		case "on", "true", "1", "yes":
			capBytes := pol.EphemeralServiceTmpfsBytes
			if capBytes == 0 {
				capBytes = defaultEphemeralServiceTmpfsBytes
			}
			return true, capBytes
		}
	}
	if pol.EphemeralServiceTmpfsBytes == 0 {
		return false, 0
	}
	daemon := serviceDaemonBinary(spec, imgEntrypoint, imgCmd)
	if !tmpfsSafeServiceDaemons[daemon] {
		return false, 0
	}
	return true, pol.EphemeralServiceTmpfsBytes
}

// serviceDaemonBinary returns the effective primary command basename for a
// container, skipping entrypoint wrappers (docker-entrypoint.sh, tini, gosu,
// su-exec). When the request passes only flag arguments (e.g. `docker run
// postgres:16-alpine -c max_connections=200`) without overriding Entrypoint,
// official database entrypoints prepend the image's default Cmd, so we fall
// back to imgCmd.
func serviceDaemonBinary(spec dockerConfig, imgEntrypoint, imgCmd []string) string {
	ep := spec.Entrypoint
	if len(ep) == 0 {
		ep = imgEntrypoint
	}
	cmd := spec.Cmd
	if len(spec.Entrypoint) == 0 {
		if len(cmd) == 0 {
			cmd = imgCmd
		} else if strings.HasPrefix(cmd[0], "-") && len(imgCmd) > 0 {
			// Flag-only Cmd on a wrapper entrypoint (e.g. postgres -c ...).
			cmd = imgCmd
		}
	}
	argv := make([]string, 0, len(ep)+len(cmd))
	argv = append(argv, ep...)
	argv = append(argv, cmd...)
	for _, arg := range argv {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		base := path.Base(arg)
		if serviceEntrypointWrappers[base] {
			continue
		}
		return base
	}
	return ""
}

func effectiveTmpfsPoolCap(requested uint64) uint64 {
	if requested == 0 {
		requested = defaultEphemeralServiceTmpfsBytes
	}
	totalRAM, _ := tmpfsMemInfoFn()
	if totalRAM > 0 {
		halfRAM := totalRAM / 2
		if halfRAM < requested {
			requested = halfRAM
		}
	}
	if requested < 128<<20 {
		requested = 128 << 20
	}
	return requested
}

// ensureTmpfsVolumeStore lazily mounts (or remounts to resize) the bounded
// tmpfs pool and ensures its volumes/, volume-meta/, and volume-trash/ dirs.
func ensureTmpfsVolumeStore(requestedCap uint64) bool {
	capBytes := effectiveTmpfsPoolCap(requestedCap)
	tmpfsPoolMu.Lock()
	defer tmpfsPoolMu.Unlock()

	if tmpfsPoolRoot != tmpfsVolumeStore {
		tmpfsPoolMounted = false
		tmpfsPoolCap = 0
		tmpfsPoolRoot = tmpfsVolumeStore
	}
	if !tmpfsPoolMounted || tmpfsPoolCap != capBytes {
		remount := tmpfsPoolMounted
		if err := tmpfsVolumeMountFn(tmpfsVolumeStore, capBytes, remount); err != nil {
			warnServiceTmpfsFallback("mount tmpfs pool %s (size=%d): %v", tmpfsVolumeStore, capBytes, err)
			return false
		}
		tmpfsPoolMounted = true
		tmpfsPoolCap = capBytes
	}
	for _, sub := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(tmpfsVolumeStore, sub), 0755); err != nil {
			warnServiceTmpfsFallback("prepare tmpfs pool dir %s: %v", sub, err)
			return false
		}
	}
	return true
}

func mountServiceTmpfsPool(dir string, capBytes uint64, remount bool) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	if remount {
		flags |= unix.MS_REMOUNT
	} else {
		// Check if already mounted as tmpfs (e.g. engine restart without VM reboot).
		var st unix.Statfs_t
		if unix.Statfs(dir, &st) == nil && st.Type == unix.TMPFS_MAGIC {
			var pst unix.Statfs_t
			if unix.Statfs(filepath.Dir(dir), &pst) != nil || st.Fsid != pst.Fsid {
				flags |= unix.MS_REMOUNT
			}
		}
	}
	opts := fmt.Sprintf("size=%d,mode=0755", capBytes)
	return unix.Mount("tmpfs", dir, "tmpfs", flags, opts)
}

func readVMMemInfo() (totalBytes, availBytes uint64) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			totalBytes = parseMemInfoKiB(line)
		case strings.HasPrefix(line, "MemAvailable:"):
			availBytes = parseMemInfoKiB(line)
		}
		if totalBytes > 0 && availBytes > 0 {
			break
		}
	}
	return totalBytes, availBytes
}

func parseMemInfoKiB(line string) uint64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	v, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return v * 1024
}

func checkServiceTmpfsHeadroom() (bool, string) {
	var st unix.Statfs_t
	if err := unix.Statfs(tmpfsVolumeStore, &st); err != nil {
		return false, fmt.Sprintf("statfs %s: %v", tmpfsVolumeStore, err)
	}
	bsize := uint64(st.Bsize)
	totalPool := st.Blocks * bsize
	freePool := st.Bavail * bsize
	if totalPool > 0 && freePool*5 < totalPool {
		return false, fmt.Sprintf("tmpfs pool low (%d MiB free of %d MiB)", freePool>>20, totalPool>>20)
	}
	totalRAM, availRAM := tmpfsMemInfoFn()
	if totalRAM > 0 && availRAM*4 < totalRAM {
		return false, fmt.Sprintf("VM memory low (%d MiB available of %d MiB)", availRAM>>20, totalRAM>>20)
	}
	return true, ""
}

func warnServiceTmpfsFallback(format string, args ...any) {
	now := time.Now().Unix()
	last := serviceTmpfsLastWarn.Load()
	if now-last >= 60 && serviceTmpfsLastWarn.CompareAndSwap(last, now) {
		log.Printf("service tmpfs fallback to ext4: "+format, args...)
	}
}

// ensureTmpfsVolumeLocked creates an anonymous volume directory and metadata
// file on the in-memory tmpfs pool without performing any ext4 fsync.
// Call with s.mu held.
func ensureTmpfsVolumeLocked(name string, labels map[string]string, creator string) (bool, error) {
	dir := filepath.Join(tmpfsVolumeStore, "volumes", name)
	if err := os.Mkdir(dir, 0755); err != nil {
		if errors.Is(err, os.ErrExist) {
			trackTmpfsVolume(name)
			return false, nil
		}
		return false, err
	}
	if err := os.Chmod(dir, 0755); err != nil {
		_ = os.Remove(dir)
		return false, err
	}
	mergedLabels := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		mergedLabels[k] = v
	}
	mergedLabels[dockerTmpfsBackingLabel] = dockerTmpfsBackingValue
	meta := volumeMetadata{formatTime(time.Now()), mergedLabels, creator}
	b, err := json.Marshal(meta)
	if err != nil {
		_ = os.Remove(dir)
		return false, err
	}
	metaDst := filepath.Join(tmpfsVolumeStore, "volume-meta", name+".json")
	metaTmp := metaDst + ".tmp"
	if err := os.WriteFile(metaTmp, b, 0600); err != nil {
		_ = os.Remove(dir)
		return false, err
	}
	if err := os.Rename(metaTmp, metaDst); err != nil {
		_ = os.Remove(metaTmp)
		_ = os.Remove(dir)
		return false, err
	}
	trackTmpfsVolume(name)
	noteVolumeChanged(name)
	serviceTmpfsCreated.Add(1)
	return true, nil
}

// removeTmpfsVolumeLocked moves a tmpfs-backed volume's directory into the
// tmpfs pool's volume-trash and removes its metadata without touching ext4.
// Call with s.mu held.
func removeTmpfsVolumeLocked(name string) (data string, err error) {
	trash := filepath.Join(tmpfsVolumeStore, "volume-trash")
	_ = os.MkdirAll(trash, 0700)
	src := filepath.Join(tmpfsVolumeStore, "volumes", name)
	data = filepath.Join(trash, name+"."+engineID()[:16])
	if err := os.Rename(src, data); errors.Is(err, os.ErrNotExist) {
		data = ""
	} else if err != nil {
		// Fall back to direct removal if rename failed.
		_ = os.RemoveAll(src)
		data = ""
	}
	metaPath := filepath.Join(tmpfsVolumeStore, "volume-meta", name+".json")
	if err := os.Remove(metaPath); err != nil && !os.IsNotExist(err) {
		untrackTmpfsVolume(name)
		forgetVolume(name)
		serviceTmpfsRemoved.Add(1)
		return data, err
	}
	untrackTmpfsVolume(name)
	forgetVolume(name)
	serviceTmpfsRemoved.Add(1)
	return data, nil
}

// recoverTmpfsVolumes restores tmpfsVolumes tracking if the engine restarted
// within the same VM boot while the tmpfs pool mount remained populated.
func recoverTmpfsVolumes() {
	entries, err := os.ReadDir(filepath.Join(tmpfsVolumeStore, "volumes"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			trackTmpfsVolume(e.Name())
		}
	}
}

func (s *dockerEngine) serviceTmpfsReport() serviceTmpfsReport {
	pol := s.cachePolicy.get()
	rep := serviceTmpfsReport{
		Enabled:         pol.EphemeralServiceTmpfsBytes > 0,
		ConfiguredBytes: pol.EphemeralServiceTmpfsBytes,
		Active:          len(activeTmpfsVolumeNames()),
		Created:         serviceTmpfsCreated.Load(),
		Removed:         serviceTmpfsRemoved.Load(),
		Fallbacks:       serviceTmpfsFallbacks.Load(),
	}
	tmpfsPoolMu.Lock()
	mounted := tmpfsPoolMounted
	poolCap := tmpfsPoolCap
	tmpfsPoolMu.Unlock()
	if mounted {
		rep.PoolBytes = poolCap
		var st unix.Statfs_t
		if unix.Statfs(tmpfsVolumeStore, &st) == nil {
			bsize := uint64(st.Bsize)
			total := st.Blocks * bsize
			free := st.Bavail * bsize
			if total > 0 {
				rep.PoolBytes = total
			}
			rep.FreeBytes = free
			if rep.PoolBytes >= free {
				rep.UsedBytes = rep.PoolBytes - free
			}
		}
	}
	return rep
}
