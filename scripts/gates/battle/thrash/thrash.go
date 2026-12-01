// thrash: reproduces a cgroup v2 reclaim livelock (and its healthy and spiky
// look-alikes) inside a container with a memory limit, and probes a
// neighbour's latency.
//
//	thrash -anon 440 -files 256 -threads 8          hold 440 MiB anonymous, scan 256 MiB of mmapped files forever
//	thrash -anon 400 -files 64 -threads 8           healthy: the file set fits beside the anonymous memory
//	thrash -anon 300 -files 64 -spike 200 -every 20 spiky: +200 MiB anonymous for 4 s every 20 s
//	thrash -probe -dir /tmp/p                       neighbour: a fixed unit of work every 100 ms, latency per 10 s
package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
)

const mib = 1 << 20

func main() {
	anon := flag.Int("anon", 0, "MiB of anonymous memory to hold")
	files := flag.Int("files", 0, "MiB of files to create and scan through mmap")
	nfiles := flag.Int("nfiles", 16, "how many files")
	threads := flag.Int("threads", 8, "scanning threads")
	dir := flag.String("dir", "/data", "directory for the files")
	spike := flag.Int("spike", 0, "MiB of extra anonymous memory held for 4 s every -every seconds")
	every := flag.Int("every", 20, "seconds between spikes")
	duration := flag.Duration("for", 0, "exit 0 after this long (0: forever)")
	probe := flag.Bool("probe", false, "neighbour latency probe")
	flag.Parse()
	debug.SetGCPercent(-1) // the held memory is ours, not the GC's
	if *probe {
		runProbe(*dir)
		return
	}
	start := time.Now()
	var paths []string
	if *files > 0 {
		paths = makeFiles(*dir, *files, *nfiles)
	}
	held := holdAnon(*anon)
	logf("holding %d MiB anonymous; scanning %d MiB in %d files with %d threads", *anon, *files, len(paths), *threads)
	var maps [][]byte
	for _, p := range paths {
		maps = append(maps, mapFile(p))
	}
	var pages atomic.Uint64
	for t := 0; t < *threads && len(maps) > 0; t++ {
		go scan(maps, &pages, int64(t))
	}
	if *spike > 0 {
		go spikes(*spike, *every)
	}
	tick := time.NewTicker(5 * time.Second)
	var last uint64
	for range tick.C {
		touch(held) // keep the held pages ours and recently used
		n := pages.Load()
		logf("scanned %d pages/s", (n-last)/5)
		last = n
		if *duration > 0 && time.Since(start) >= *duration {
			logf("done after %s", time.Since(start).Round(time.Second))
			return
		}
	}
}

func logf(format string, a ...any) {
	fmt.Printf("%s "+format+"\n", append([]any{time.Now().UTC().Format("15:04:05")}, a...)...)
}

func makeFiles(dir string, total, n int) []string {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	each := total * mib / n
	buf := make([]byte, mib)
	rand.New(rand.NewSource(1)).Read(buf)
	var paths []string
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%03d", i))
		if st, err := os.Stat(p); err == nil && st.Size() == int64(each) {
			paths = append(paths, p)
			continue
		}
		f, err := os.Create(p)
		if err != nil {
			panic(err)
		}
		for w := 0; w < each; w += len(buf) {
			buf[0] = byte(i)
			if _, err := f.Write(buf[:min(len(buf), each-w)]); err != nil {
				panic(err)
			}
		}
		if err := f.Sync(); err != nil {
			panic(err)
		}
		f.Close()
		// Out of the page cache: the scan starts cold, like a build that
		// reads what it has not read yet.
		if f, err := os.Open(p); err == nil {
			_ = fadviseDontNeed(int(f.Fd()))
			f.Close()
		}
		paths = append(paths, p)
	}
	return paths
}

func mapFile(p string) []byte {
	f, err := os.Open(p)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	b, err := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		panic(err)
	}
	return b
}

func holdAnon(mb int) [][]byte {
	var held [][]byte
	for i := 0; i < mb; i++ {
		b := make([]byte, mib)
		for j := 0; j < len(b); j += 4096 {
			b[j] = 1
		}
		held = append(held, b)
	}
	return held
}

func touch(held [][]byte) {
	for _, b := range held {
		for j := 0; j < len(b); j += 4096 {
			b[j]++
		}
	}
}

// scan reads one byte of a random page of a random file, forever: a working
// set as large as the files, as a compiler's or analyser's reads of source
// and export data are.
func scan(maps [][]byte, pages *atomic.Uint64, seed int64) {
	r := rand.New(rand.NewSource(seed))
	var local uint64
	for {
		m := maps[r.Intn(len(maps))]
		local += uint64(m[r.Intn(len(m)/4096)*4096])
		if pages.Add(1)%4096 == 0 {
			sink.Add(local) // the reads are used: the compiler keeps them
		}
	}
}

var sink atomic.Uint64

func spikes(mb, every int) {
	for {
		time.Sleep(time.Duration(every) * time.Second)
		b := holdAnon(mb)
		logf("spike: +%d MiB", mb)
		time.Sleep(4 * time.Second)
		b = nil
		_ = b
		runtime.GC()
		debug.FreeOSMemory()
		logf("spike: released")
	}
}

// runProbe does a fixed unit of work every 100 ms (hash 4 MiB, allocate and
// touch 16 MiB, read a 4 MiB file it rewrote) and prints, every 10 s, how
// long a unit took: p50, p95 and max, in milliseconds.
func runProbe(dir string) {
	debug.SetGCPercent(100)
	_ = os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, "probe.bin")
	buf := make([]byte, 4*mib)
	rand.Read(buf)
	var lat []float64
	window := time.Now()
	for {
		t0 := time.Now()
		_ = os.WriteFile(p, buf, 0o644)
		if f, err := os.Open(p); err == nil {
			_ = fadviseDontNeed(int(f.Fd()))
			b := make([]byte, len(buf))
			_, _ = f.ReadAt(b, 0)
			f.Close()
		}
		sha256.Sum256(buf)
		a := make([]byte, 16*mib)
		for j := 0; j < len(a); j += 4096 {
			a[j] = 1
		}
		lat = append(lat, float64(time.Since(t0).Microseconds())/1000)
		if time.Since(window) >= 10*time.Second {
			slices.Sort(lat)
			logf("probe n=%d p50=%.1f p95=%.1f max=%.1f ms", len(lat), lat[len(lat)/2], lat[len(lat)*95/100], lat[len(lat)-1])
			lat, window = lat[:0], time.Now()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func fadviseDontNeed(fd int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_FADVISE64, uintptr(fd), 0, 0, 4 /* POSIX_FADV_DONTNEED */, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}
