package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// hasPartialL0Layout reports whether storeDir contains the real on-disk layout
// of a gomod or npm L0 store that supports safe entry-by-entry LRU eviction.
// Synthetic test stores without these directories fall back to whole-unit eviction.
func hasPartialL0Layout(kind, storeDir string) bool {
	switch kind {
	case "gomod":
		return realDir(filepath.Join(storeDir, "cache", "download"))
	case "npm":
		return realDir(filepath.Join(storeDir, "_cacache", "index-v5")) &&
			realDir(filepath.Join(storeDir, "_cacache", "content-v2"))
	default:
		return false
	}
}

// evictPartialL0 performs mtime-ordered partial LRU eviction for idle gomod or
// npm L0 stores under budget/cap pressure, avoiding all-or-nothing wipes of
// shared global module/package stores.
func evictPartialL0(ctx context.Context, kind, scope string, guards []string, storeDir string, targetFree uint64, safetyCutoff time.Time, dryRun bool) (freedBytes, freedFiles uint64) {
	switch kind {
	case "gomod":
		return evictPartialGoMod(ctx, scope, guards, storeDir, targetFree, safetyCutoff, dryRun)
	case "npm":
		return evictPartialNpm(ctx, scope, guards, storeDir, targetFree, safetyCutoff, dryRun)
	default:
		return 0, 0
	}
}

func statAllocatedBytes(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
		return uint64(st.Blocks) * 512
	}
	if info.Size() > 0 {
		return uint64(info.Size())
	}
	return 0
}

// evictPartialGoMod removes the oldest downloaded module version tuples
// (<ver>.{zip,ziphash,mod,info,partial}) under cache/download/.../@v/ along
// with any matching unpacked <mod>@<ver> directory in the store root.
func evictPartialGoMod(ctx context.Context, scope string, guards []string, storeDir string, targetFree uint64, safetyCutoff time.Time, dryRun bool) (freedBytes, freedFiles uint64) {
	dlRoot := filepath.Join(storeDir, "cache", "download")
	if !realDir(dlRoot) {
		return 0, 0
	}
	type modTuple struct {
		vDir        string // .../cache/download/<escaped-mod>/@v
		ver         string // e.g. v1.2.3
		unpackedDir string // <storeDir>/<escaped-mod>@<ver> (optional)
		files       []string
		mtime       int64
		bytes       uint64
		fileCount   uint64
	}
	var candidates []modTuple
	_ = filepath.WalkDir(dlRoot, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() || d.Name() != "@v" {
			return nil
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return fs.SkipDir
		}
		byVer := map[string]*modTuple{}
		for _, e := range entries {
			if e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				continue
			}
			name := e.Name()
			var ver string
			switch {
			case strings.HasSuffix(name, ".zip"):
				ver = strings.TrimSuffix(name, ".zip")
			case strings.HasSuffix(name, ".ziphash"):
				ver = strings.TrimSuffix(name, ".ziphash")
			case strings.HasSuffix(name, ".mod"):
				ver = strings.TrimSuffix(name, ".mod")
			case strings.HasSuffix(name, ".info"):
				ver = strings.TrimSuffix(name, ".info")
			case strings.HasSuffix(name, ".partial"):
				ver = strings.TrimSuffix(name, ".partial")
			default:
				continue
			}
			if ver == "" {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			t := byVer[ver]
			if t == nil {
				t = &modTuple{vDir: p, ver: ver}
				byVer[ver] = t
			}
			t.files = append(t.files, filepath.Join(p, name))
			t.bytes += statAllocatedBytes(info)
			t.fileCount++
			if mt := info.ModTime().UnixNano(); mt > t.mtime {
				t.mtime = mt
			}
		}
		relMod, relErr := filepath.Rel(dlRoot, filepath.Dir(p))
		for _, t := range byVer {
			if !safetyCutoff.IsZero() && t.mtime > safetyCutoff.UnixNano() {
				continue
			}
			if relErr == nil && relMod != "." && !strings.HasPrefix(relMod, "..") {
				unpacked := filepath.Join(storeDir, relMod+"@"+t.ver)
				if realDir(unpacked) {
					ub, _, uf, ulw := walkDirUsage(unpacked)
					if !safetyCutoff.IsZero() && ulw > safetyCutoff.Unix() {
						continue
					}
					t.unpackedDir = unpacked
					t.bytes += ub
					t.fileCount += uf
				}
			}
			candidates = append(candidates, *t)
		}
		return fs.SkipDir
	})
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mtime != candidates[j].mtime {
			return candidates[i].mtime < candidates[j].mtime
		}
		return candidates[i].vDir+"/"+candidates[i].ver < candidates[j].vDir+"/"+candidates[j].ver
	})
	done := func() bool { return targetFree > 0 && freedBytes >= targetFree }
	if dryRun {
		for _, c := range candidates {
			if done() {
				break
			}
			freedBytes += c.bytes
			freedFiles += c.fileCount
		}
		return freedBytes, freedFiles
	}
	next := 0
	for next < len(candidates) && !done() && ctx.Err() == nil {
		locks, err := lockCacheUnits(scope, guards)
		if err != nil {
			break
		}
		if _, dirty := markedGuard(scope, guards); dirty {
			closeMounts(locks)
			break
		}
		deadline := time.Now().Add(janitorBatchHold)
		for next < len(candidates) && !done() && time.Now().Before(deadline) {
			c := candidates[next]
			next++
			if !realDir(c.vDir) {
				continue
			}
			hot := false
			for _, fp := range c.files {
				if info, err := os.Lstat(fp); err == nil && !safetyCutoff.IsZero() && info.ModTime().After(safetyCutoff) {
					hot = true
					break
				}
			}
			if hot {
				continue
			}
			removedAny := false
			for _, fp := range c.files {
				if info, err := os.Lstat(fp); err == nil && info.Mode().IsRegular() {
					if os.Remove(fp) == nil {
						freedBytes += statAllocatedBytes(info)
						freedFiles++
						removedAny = true
					}
				}
			}
			if c.unpackedDir != "" && realDir(c.unpackedDir) {
				ub, _, uf, _ := walkDirUsage(c.unpackedDir)
				if removeReadOnlyTree(c.unpackedDir) == nil {
					freedBytes += ub
					freedFiles += uf
					removedAny = true
				}
			}
			_ = removedAny
		}
		closeMounts(locks)
		if next < len(candidates) && !done() {
			time.Sleep(janitorBatchYield)
		}
	}
	return freedBytes, freedFiles
}

// removeReadOnlyTree chmods directories writable before removing a Go module
// unpacked tree (Go marks unpacked module directories 0555).
func removeReadOnlyTree(root string) error {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			_ = os.Chmod(p, 0755)
		}
		return nil
	})
	return os.RemoveAll(root)
}

// cacacheContentPath resolves an SRI integrity string (e.g. "sha512-<base64>")
// to its relative path under _cacache/content-v2.
func cacacheContentPath(contentRoot, integrity string) (string, bool) {
	algo, b64, ok := strings.Cut(integrity, "-")
	if !ok || (algo != "sha512" && algo != "sha256" && algo != "sha1") {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) < 4 {
		return "", false
	}
	h := hex.EncodeToString(raw)
	if len(h) < 5 {
		return "", false
	}
	return filepath.Join(contentRoot, algo, h[:2], h[2:4], h[4:]), true
}

// parseCacacheIndexIntegrities extracts integrity digests from an npm cacache
// index-v5 bucket file (each line is `<sha1>\t<json>`).
func parseCacacheIndexIntegrities(p string) []string {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	seen := map[string]bool{}
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16<<10), 2<<20)
	for sc.Scan() {
		line := sc.Text()
		_, js, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var rec struct {
			Integrity string `json:"integrity"`
		}
		if json.Unmarshal([]byte(js), &rec) == nil && rec.Integrity != "" && !seen[rec.Integrity] {
			seen[rec.Integrity] = true
			out = append(out, rec.Integrity)
		}
	}
	return out
}

// evictPartialNpm removes the oldest _cacache/index-v5 entries and any
// content-v2 blobs whose reference count drops to zero, preserving hot npm
// packages and keeping index-v5 and content-v2 consistent.
func evictPartialNpm(ctx context.Context, scope string, guards []string, storeDir string, targetFree uint64, safetyCutoff time.Time, dryRun bool) (freedBytes, freedFiles uint64) {
	indexRoot := filepath.Join(storeDir, "_cacache", "index-v5")
	contentRoot := filepath.Join(storeDir, "_cacache", "content-v2")
	if !realDir(indexRoot) || !realDir(contentRoot) {
		return 0, 0
	}
	type npmEntry struct {
		indexPath   string
		indexBytes  uint64
		mtime       int64
		blobPaths   []string
		approxBytes uint64
	}
	refCount := map[string]int{}
	blobSize := map[string]uint64{}
	var candidates []npmEntry
	_ = filepath.WalkDir(indexRoot, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		integrities := parseCacacheIndexIntegrities(p)
		var blobs []string
		var approx uint64
		idxBytes := statAllocatedBytes(info)
		approx += idxBytes
		for _, integ := range integrities {
			bp, ok := cacacheContentPath(contentRoot, integ)
			if !ok {
				continue
			}
			refCount[bp]++
			blobs = append(blobs, bp)
			if sz, ok := blobSize[bp]; ok {
				approx += sz
			} else if bst, err := os.Lstat(bp); err == nil && bst.Mode().IsRegular() {
				sz = statAllocatedBytes(bst)
				blobSize[bp] = sz
				approx += sz
			}
		}
		if !safetyCutoff.IsZero() && info.ModTime().After(safetyCutoff) {
			return nil
		}
		candidates = append(candidates, npmEntry{
			indexPath:   p,
			indexBytes:  idxBytes,
			mtime:       info.ModTime().UnixNano(),
			blobPaths:   blobs,
			approxBytes: approx,
		})
		return nil
	})
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mtime != candidates[j].mtime {
			return candidates[i].mtime < candidates[j].mtime
		}
		return candidates[i].indexPath < candidates[j].indexPath
	})
	done := func() bool { return targetFree > 0 && freedBytes >= targetFree }
	if dryRun {
		simRef := make(map[string]int, len(refCount))
		for k, v := range refCount {
			simRef[k] = v
		}
		for _, c := range candidates {
			if done() {
				break
			}
			freedBytes += c.indexBytes
			freedFiles++
			for _, bp := range c.blobPaths {
				simRef[bp]--
				if simRef[bp] <= 0 {
					freedBytes += blobSize[bp]
					if blobSize[bp] > 0 {
						freedFiles++
					}
				}
			}
		}
		return freedBytes, freedFiles
	}
	next := 0
	for next < len(candidates) && !done() && ctx.Err() == nil {
		locks, err := lockCacheUnits(scope, guards)
		if err != nil {
			break
		}
		if _, dirty := markedGuard(scope, guards); dirty {
			closeMounts(locks)
			break
		}
		deadline := time.Now().Add(janitorBatchHold)
		for next < len(candidates) && !done() && time.Now().Before(deadline) {
			c := candidates[next]
			next++
			info, err := os.Lstat(c.indexPath)
			if err != nil || !info.Mode().IsRegular() || (!safetyCutoff.IsZero() && info.ModTime().After(safetyCutoff)) {
				continue
			}
			if os.Remove(c.indexPath) != nil {
				continue
			}
			freedBytes += statAllocatedBytes(info)
			freedFiles++
			for _, bp := range c.blobPaths {
				refCount[bp]--
				if refCount[bp] > 0 {
					continue
				}
				if bst, err := os.Lstat(bp); err == nil && bst.Mode().IsRegular() && (safetyCutoff.IsZero() || !bst.ModTime().After(safetyCutoff)) {
					if os.Remove(bp) == nil {
						freedBytes += statAllocatedBytes(bst)
						freedFiles++
					}
				}
			}
		}
		closeMounts(locks)
		if next < len(candidates) && !done() {
			time.Sleep(janitorBatchYield)
		}
	}
	return freedBytes, freedFiles
}
