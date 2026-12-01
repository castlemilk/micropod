package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The sealed Go store (caches_sealed_linux.go): what validation refuses and
// drops, how generations are published, pinned and collected, and start-up
// recovery. Each refusal case names the guard that makes it fail.

const testKey = "0123456789abcdef0123456789abcdef"

func hexOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// goEntry is one action and its output, as Go writes them.
type goEntry struct {
	action, output string
	body           []byte
}

func newGoEntry(name string) goEntry {
	body := []byte("compiled " + name)
	return goEntry{action: hexOf("action " + name), output: hexOf(string(body)), body: body}
}

func (e goEntry) actionLine() []byte {
	return []byte(fmt.Sprintf("v1 %s %s %20d %20d\n", e.action, e.output, len(e.body), time.Now().UnixNano()))
}

// writeEntries writes entries into dir as Go's cache does.
func writeEntries(t *testing.T, dir string, entries ...goEntry) {
	t.Helper()
	for _, e := range entries {
		for _, f := range []struct {
			name string
			body []byte
		}{{e.output + "-d", e.body}, {e.action + "-a", e.actionLine()}} {
			shard := filepath.Join(dir, f.name[:2])
			if err := os.MkdirAll(shard, 0777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(shard, f.name), f.body, 0666); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func openDir(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := openDirNoFollowPath(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// useSealed gives a test a fresh cache root with the sealed store's top.
func useSealed(t *testing.T) {
	t.Helper()
	useFence(t, "boot-sealed")
	if err := os.MkdirAll(sealedMetaDir(), 0700); err != nil {
		t.Fatal(err)
	}
}

// publishEntries publishes entries as one batch of key/series and returns
// the new generation's name.
func publishEntries(t *testing.T, key, series, batch string, entries ...goEntry) string {
	t.Helper()
	upper := filepath.Join(t.TempDir(), "upper")
	if err := os.MkdirAll(upper, 0777); err != nil {
		t.Fatal(err)
	}
	writeEntries(t, upper, entries...)
	up := openDir(t, upper)
	var lowers []*os.File
	for _, s := range []string{sealedSeriesStd, sealedSeriesMod} {
		if p, ok, err := pinSealedCurrent(key, s); err == nil && ok {
			defer p.release()
			lowers = append(lowers, p.dir)
		}
	}
	staged, err := validateSealedStaging(up, lowers)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	// Staging is on the store's filesystem in the engine; here it is not,
	// so move the upper next to the series first.
	moved := filepath.Join(sealedRoot(), ".staging-test-"+randomHex(4))
	if err := os.Rename(upper, moved); err != nil {
		copyTree(t, upper, moved)
	}
	up2 := openDir(t, moved)
	man, err := publishSealed(sealedPublish{key: key, series: series, upper: up2, staged: staged, batch: batch})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	os.RemoveAll(moved)
	return man.Gen
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0777)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0666)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// ---- S8: validation ----

func validateDir(t *testing.T, dir string, lowers ...string) (sealedStaged, error) {
	t.Helper()
	var ls []*os.File
	for _, l := range lowers {
		ls = append(ls, openDir(t, l))
	}
	return validateSealedStaging(openDir(t, dir), ls)
}

func refusedBy(t *testing.T, err error, want string) {
	t.Helper()
	var r errSealedRefused
	if !errors.As(err, &r) {
		t.Fatalf("got %v, want a refusal (%s)", err, want)
	}
	if !strings.Contains(r.why, want) {
		t.Fatalf("refused for %q, want %q", r.why, want)
	}
}

func TestSealedValidationKeepsWellFormedEntries(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	a, b := newGoEntry("a"), newGoEntry("b")
	writeEntries(t, dir, a, b)
	os.WriteFile(filepath.Join(dir, "trim.txt"), []byte("1"), 0666)
	os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0666)
	st, err := validateDir(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.files != 4 || len(st.dropped) != 0 {
		t.Fatalf("kept %d files, dropped %v", st.files, st.dropped)
	}
}

func TestSealedValidationRefuses(t *testing.T) {
	needRoot(t)
	e := newGoEntry("e")
	cases := []struct {
		name, want string
		make       func(t *testing.T, dir string)
		lower      bool
	}{
		{"a whiteout", "character device", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "ab"), 0777)
			if err := unix.Mknod(filepath.Join(dir, "ab", strings.Repeat("ab", 32)+"-a"), unix.S_IFCHR|0, 0); err != nil {
				t.Skipf("mknod: %v", err)
			}
		}, false},
		{"a symlink", "symlink", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "ab"), 0777)
			os.Symlink("/etc/passwd", filepath.Join(dir, "ab", strings.Repeat("ab", 32)+"-d"))
		}, false},
		{"a fifo", "fifo", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "ab"), 0777)
			unix.Mkfifo(filepath.Join(dir, "ab", strings.Repeat("ab", 32)+"-d"), 0666)
		}, false},
		{"a second link", "links", func(t *testing.T, dir string) {
			writeEntries(t, dir, e)
			os.Link(filepath.Join(dir, e.output[:2], e.output+"-d"), filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-extra"))
		}, false},
		{"a directory in a shard", "directory in shard", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "ab", "sub"), 0777)
		}, false},
		{"a name of another shard", "unexpected name", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "cd"), 0777)
			os.WriteFile(filepath.Join(dir, "cd", strings.Repeat("ab", 32)+"-d"), nil, 0666)
		}, false},
		{"another name", "unexpected name", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, "ab"), 0777)
			os.WriteFile(filepath.Join(dir, "ab", "abcd.go"), nil, 0666)
		}, false},
		{"something at the top", "at the top", func(t *testing.T, dir string) {
			os.WriteFile(filepath.Join(dir, "evil.sh"), nil, 0777)
		}, false},
		{"an action that names another action", "names action", func(t *testing.T, dir string) {
			writeEntries(t, dir, e)
			other := hexOf("other")
			os.WriteFile(filepath.Join(dir, other[:2], other+"-a"), e.actionLine(), 0666)
			os.MkdirAll(filepath.Join(dir, other[:2]), 0777)
			os.WriteFile(filepath.Join(dir, other[:2], other+"-a"), e.actionLine(), 0666)
		}, false},
		{"an output whose sha256 is not its name", "holds content", func(t *testing.T, dir string) {
			writeEntries(t, dir, e)
			os.WriteFile(filepath.Join(dir, e.output[:2], e.output+"-d"), []byte("compiled X"), 0666) // same size, other bytes
		}, false},
		{"an output of another size than its action says", "bytes", func(t *testing.T, dir string) {
			writeEntries(t, dir, e)
			os.WriteFile(filepath.Join(dir, e.output[:2], e.output+"-d"), []byte("longer than it was"), 0666)
		}, false},
		{"another output for an action a lower generation holds", "would replace", func(t *testing.T, dir string) {
			other := goEntry{action: e.action, output: hexOf("other"), body: []byte("other")}
			writeEntries(t, dir, other)
		}, true},
		{"other bytes under an output name a lower generation holds", "would replace", func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, e.output[:2]), 0777)
			os.WriteFile(filepath.Join(dir, e.output[:2], e.output+"-d"), []byte("compiled X"), 0666)
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			c.make(t, dir)
			var lowers []string
			if c.lower {
				l := t.TempDir()
				writeEntries(t, l, e)
				lowers = append(lowers, l)
			}
			_, err := validateDir(t, dir, lowers...)
			refusedBy(t, err, c.want)
		})
	}
}

func TestSealedValidationRefusesAnOverlayXattr(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	e := newGoEntry("x")
	writeEntries(t, dir, e)
	p := filepath.Join(dir, e.output[:2], e.output+"-d")
	if err := unix.Setxattr(p, "user.overlay.origin", []byte("x"), 0); err != nil {
		if err := unix.Setxattr(p, "trusted.overlay.origin", []byte("x"), 0); err != nil {
			t.Skipf("no overlay xattr can be set here: %v", err)
		}
	}
	_, err := validateDir(t, dir)
	refusedBy(t, err, "overlay.origin")
}

// What a killed seed leaves (a -d written without its -a, an -a cut short)
// and what Go never refers to is dropped, never published.
func TestSealedValidationDropsIncompleteEntries(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	good, orphan, cut, dangling := newGoEntry("good"), newGoEntry("orphan"), newGoEntry("cut"), newGoEntry("dangling")
	writeEntries(t, dir, good, orphan, cut, dangling)
	os.Remove(filepath.Join(dir, orphan.action[:2], orphan.action+"-a"))
	os.WriteFile(filepath.Join(dir, cut.action[:2], cut.action+"-a"), cut.actionLine()[:90], 0666)
	os.Remove(filepath.Join(dir, dangling.output[:2], dangling.output+"-d"))
	st, err := validateDir(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.files != 2 {
		t.Fatalf("kept %d files: %v", st.files, st.names)
	}
	if st.dropped["output-without-action"] != 2 || st.dropped["incomplete-action"] != 1 || st.dropped["action-without-output"] != 1 {
		t.Fatalf("dropped %v", st.dropped)
	}
}

// An -a may name an output a lower holds (a second action with the same
// output); it is kept when the size matches, refused when it does not.
func TestSealedValidationActionNamingALowerOutput(t *testing.T) {
	needRoot(t)
	lower := t.TempDir()
	base := newGoEntry("shared")
	writeEntries(t, lower, base)
	dir := t.TempDir()
	second := goEntry{action: hexOf("second"), output: base.output, body: base.body}
	os.MkdirAll(filepath.Join(dir, second.action[:2]), 0777)
	os.WriteFile(filepath.Join(dir, second.action[:2], second.action+"-a"), second.actionLine(), 0666)
	st, err := validateDir(t, dir, lower)
	if err != nil || st.files != 1 {
		t.Fatalf("kept %d, %v", st.files, err)
	}
	wrong := goEntry{action: second.action, output: base.output, body: []byte("x")}
	os.WriteFile(filepath.Join(dir, second.action[:2], second.action+"-a"), wrong.actionLine(), 0666)
	_, err = validateDir(t, dir, lower)
	refusedBy(t, err, "a lower has")
}

func TestSealedParseActionEntry(t *testing.T) {
	e := newGoEntry("p")
	a, o, n, ok := parseActionEntry(e.actionLine())
	if !ok || a != e.action || o != e.output || n != int64(len(e.body)) {
		t.Fatalf("parse %q: %s %s %d %v", e.actionLine(), a, o, n, ok)
	}
	for _, bad := range [][]byte{
		nil, []byte("v2" + string(e.actionLine()[2:])), e.actionLine()[:174],
		[]byte(strings.Replace(string(e.actionLine()), e.action, strings.ToUpper(e.action), 1)),
		[]byte(strings.Replace(string(e.actionLine()), " ", "x", 3)),
	} {
		if _, _, _, ok := parseActionEntry(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

// ---- S9: generations ----

func readGen(t *testing.T, key, series, gen string) []string {
	t.Helper()
	var names []string
	root := filepath.Join(sealedRoot(), "gobuild", key, series, gen)
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && sealedEntryName.MatchString(info.Name()) {
			names = append(names, info.Name())
		}
		return nil
	})
	sort.Strings(names)
	return names
}

func TestSealedPublishMakesAnImmutableDatedGeneration(t *testing.T) {
	useSealed(t)
	a := newGoEntry("a")
	g1 := publishEntries(t, testKey, sealedSeriesStd, "b1", a)
	if g1 != "gen-000001" {
		t.Fatalf("first generation %s", g1)
	}
	cur, _ := os.Readlink(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, "current"))
	if cur != g1 {
		t.Fatalf("current -> %q", cur)
	}
	p := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, g1, a.output[:2], a.output+"-d")
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 0 || st.Mode&07777 != 0666 || time.Unix(st.Mtim.Unix()).Year() != 2100 {
		t.Fatalf("entry uid %d mode %o mtime %v", st.Uid, st.Mode&07777, time.Unix(st.Mtim.Unix()))
	}
	if _, err := readSealedManifest(testKey, sealedSeriesStd, g1); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	// The next generation shares the first's entries (hardlinks) and adds.
	b := newGoEntry("b")
	g2 := publishEntries(t, testKey, sealedSeriesStd, "b2", b)
	if got := readGen(t, testKey, sealedSeriesStd, g2); len(got) != 4 {
		t.Fatalf("gen 2 holds %v", got)
	}
	if got := readGen(t, testKey, sealedSeriesStd, g1); len(got) != 2 {
		t.Fatalf("gen 1 changed: %v", got)
	}
	var st2 unix.Stat_t
	unix.Lstat(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, g2, a.output[:2], a.output+"-d"), &st2)
	if st2.Ino != st.Ino {
		t.Fatalf("gen 2 copied an entry instead of linking it")
	}
}

// A generation holds Go's entries and nothing else: no trim.txt, which as a
// lower of every view would shadow the project store's own and have a
// trusted writer run Go's trim over every lower on every container once the
// generation is a day old. A trim.txt the seed's view wrote is not published.
func TestSealedGenerationHasNoTrimStamp(t *testing.T) {
	useSealed(t)
	upper := filepath.Join(sealedRoot(), ".staging-trim")
	writeEntries(t, upper, newGoEntry("a"))
	if err := writeTrimStamp(upper); err != nil {
		t.Fatal(err)
	}
	staged, err := validateSealedStaging(openDir(t, upper), nil)
	if err != nil {
		t.Fatal(err)
	}
	man, err := publishSealed(sealedPublish{key: testKey, series: sealedSeriesStd, upper: openDir(t, upper), staged: staged, batch: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, man.Gen)
	top, err := os.ReadDir(gen)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range top {
		if !sealedShardName.MatchString(e.Name()) {
			t.Errorf("generation holds %s", e.Name())
		}
	}
}

// A generation a view holds survives GC; it goes at the first GC after the
// view lets go. A view that resolved current just before a publish keeps
// what it pinned.
func TestSealedGenerationHeldByAViewSurvivesGC(t *testing.T) {
	useSealed(t)
	a := newGoEntry("a")
	g1 := publishEntries(t, testKey, sealedSeriesStd, "b1", a)
	pin, ok, err := pinSealedCurrent(testKey, sealedSeriesStd)
	if err != nil || !ok || pin.gen != g1 {
		t.Fatalf("pin: %v %v %s", ok, err, pin.gen)
	}
	g2 := publishEntries(t, testKey, sealedSeriesStd, "b2", newGoEntry("b"))
	if removed := gcSealed(nil); len(removed) != 0 {
		t.Fatalf("GC removed %v under a view", removed)
	}
	if _, err := os.Stat(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, g1)); err != nil {
		t.Fatalf("held generation gone: %v", err)
	}
	// The held view still reads its own generation through its descriptor.
	if _, ok := statInLower(pin.dir, a.output[:2], a.output+"-d"); !ok {
		t.Fatal("the pinned generation lost an entry")
	}
	if !sealedHeld(testKey, sealedSeriesStd, g1) {
		t.Fatal("the inventory does not see the hold")
	}
	pin.release()
	removed := gcSealed(nil)
	if len(removed) != 1 || !strings.HasSuffix(removed[0], g1) {
		t.Fatalf("GC after release removed %v", removed)
	}
	if _, err := os.Stat(sealedMetaDir(testKey, sealedSeriesStd, g1+".lock")); !os.IsNotExist(err) {
		t.Fatalf("lock of a removed generation left: %v", err)
	}
	now, _, _ := pinSealedCurrent(testKey, sealedSeriesStd)
	defer now.release()
	if now.gen != g2 {
		t.Fatalf("current is %s", now.gen)
	}
}

// A pin whose generation GC took between the resolve and the lock resolves
// current again.
func TestSealedPinRetriesAGenerationGCJustTook(t *testing.T) {
	useSealed(t)
	publishEntries(t, testKey, sealedSeriesStd, "b1", newGoEntry("a"))
	g2 := publishEntries(t, testKey, sealedSeriesStd, "b2", newGoEntry("b"))
	series := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd)
	// current names gen 1 again, but gen 1 is gone (GC took it after a
	// reader read the link): the pin finds no lock, re-reads, and gives up
	// after three tries rather than open something else.
	os.Remove(filepath.Join(series, "current"))
	os.Symlink("gen-000001", filepath.Join(series, "current"))
	gcSealed(nil) // gen 1 is current again, gen 2 unheld: gen 2 goes
	os.RemoveAll(filepath.Join(series, "gen-000001"))
	_, ok, err := pinSealedCurrent(testKey, sealedSeriesStd)
	if ok || err == nil {
		t.Fatalf("pinned a generation that is gone (ok %v, err %v)", ok, err)
	}
	_ = g2
}

// A modules batch may only add: a staged name the std generation holds
// refuses it, so it can never replace a standard-library entry every
// project links.
func TestSealedModulesBatchCannotReplaceAStdEntry(t *testing.T) {
	useSealed(t)
	std := newGoEntry("crypto/tls")
	publishEntries(t, testKey, sealedSeriesStd, "std", std)
	pin, _, _ := pinSealedCurrent(testKey, sealedSeriesStd)
	defer pin.release()
	dir := t.TempDir()
	evil := goEntry{action: std.action, output: hexOf("evil"), body: []byte("evil")}
	writeEntries(t, dir, evil)
	_, err := validateSealedStaging(openDir(t, dir), []*os.File{pin.dir})
	refusedBy(t, err, "would replace")
	// The same entry written again (Go re-puts some) is dropped, not
	// published, and refuses nothing.
	again := t.TempDir()
	writeEntries(t, again, std)
	st, err := validateSealedStaging(openDir(t, again), []*os.File{pin.dir})
	if err != nil || st.files != 0 || st.dropped["unchanged-rewrite"] != 2 {
		t.Fatalf("rewrite: %v %d %v", err, st.files, st.dropped)
	}
}

// Every view has every key's std above every key's mod, and a batch of one
// toolchain cannot add a name another toolchain's std holds with other
// content: the standard library of a key that sorts later is never shadowed
// by an earlier key's batch.
func TestSealedEveryStdIsAboveEveryMod(t *testing.T) {
	useSealed(t)
	fakeViews(t)
	key2 := "fedcba9876543210fedcba9876543210"
	theirs := newGoEntry("crypto/tls of toolchain 2")
	publishEntries(t, testKey, sealedSeriesStd, "s1", newGoEntry("fmt"))
	publishEntries(t, testKey, sealedSeriesMod, "m1", newGoEntry("uuid"))
	publishEntries(t, key2, sealedSeriesStd, "s2", theirs)
	publishEntries(t, key2, sealedSeriesMod, "m2", newGoEntry("toml"))
	pins := pinSealedLowers()
	var order []string
	for _, p := range pins {
		order = append(order, p.key[:4]+"/"+p.series)
	}
	releaseSealedPins(pins)
	if got := strings.Join(order, ","); got != "0123/std,fedc/std,0123/mod,fedc/mod" {
		t.Fatalf("lowers %s", got)
	}
	// A seed of toolchain 1 that writes the name toolchain 2's std holds.
	evil := goEntry{action: theirs.action, output: hexOf("evil"), body: []byte("evil")}
	q, set := testSeeder(t, stdPolicy, seedWriting(evil))
	j := stdJob("cgo0")
	q.execute(context.Background(), j, set)
	b := loadSealedState(testKey).Batches[j.id]
	if b == nil || b.Status != "failed" || !b.Deterministic || !strings.Contains(b.Reason, "would replace") {
		t.Fatalf("a batch that shadows another toolchain's std: %+v", b)
	}
	if cur, _ := os.Readlink(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, "current")); cur != "gen-000001" {
		t.Fatalf("current %s after a refused batch", cur)
	}
	// The same output another toolchain's std holds (a patch release
	// compiles most packages to the same bytes), under this toolchain's own
	// action: published in this key with its action, not dropped.
	shared := goEntry{action: hexOf("crypto/tls of toolchain 1"), output: theirs.output, body: theirs.body}
	q.runner = func(_ context.Context, spec seedPodSpec, _ *seedMonitor) (seedPodResult, error) {
		return seedWriting(shared)(spec)
	}
	j2 := stdJob("notrimpath")
	q.execute(context.Background(), j2, set)
	b2 := loadSealedState(testKey).Batches[j2.id]
	if b2 == nil || b2.Status != "published" || b2.Files != 2 {
		t.Fatalf("a batch sharing an output with another toolchain: %+v", b2)
	}
	gen := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, b2.Gen)
	for _, name := range []string{shared.action + "-a", shared.output + "-d"} {
		if _, err := os.Stat(filepath.Join(gen, name[:2], name)); err != nil {
			t.Fatalf("%s not in this key's generation: %v", name, err)
		}
	}
}

// Eviction leaves a batch's entries out of the next generation, and every
// -a of another batch whose -d went with it.
func TestSealedEvictionDropsABatchAndTheActionsThatNamedIt(t *testing.T) {
	useSealed(t)
	x, y := newGoEntry("x"), newGoEntry("y")
	publishEntries(t, testKey, sealedSeriesMod, "bx", x)
	// Batch by: its own entry, and a second action naming x's output.
	alias := goEntry{action: hexOf("alias"), output: x.output, body: x.body}
	upper := filepath.Join(sealedRoot(), ".staging-ev")
	writeEntries(t, upper, y)
	os.MkdirAll(filepath.Join(upper, alias.action[:2]), 0777)
	os.WriteFile(filepath.Join(upper, alias.action[:2], alias.action+"-a"), alias.actionLine(), 0666)
	pin, _, _ := pinSealedCurrent(testKey, sealedSeriesMod)
	staged, err := validateSealedStaging(openDir(t, upper), []*os.File{pin.dir})
	pin.release()
	if err != nil {
		t.Fatal(err)
	}
	man, err := publishSealed(sealedPublish{key: testKey, series: sealedSeriesMod, upper: openDir(t, upper), staged: staged, batch: "by"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readGen(t, testKey, sealedSeriesMod, man.Gen); len(got) != 5 {
		t.Fatalf("gen holds %v", got)
	}
	empty := filepath.Join(sealedRoot(), ".staging-empty")
	os.MkdirAll(empty, 0777)
	man3, err := publishSealed(sealedPublish{key: testKey, series: sealedSeriesMod, upper: openDir(t, empty), evict: []string{"bx"}})
	if err != nil {
		t.Fatal(err)
	}
	got := readGen(t, testKey, sealedSeriesMod, man3.Gen)
	want := []string{y.action + "-a", y.output + "-d"}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after evicting bx: %v, want %v", got, want)
	}
	if contains(man3.Batches, "bx") || !contains(man3.Batches, "by") {
		t.Fatalf("manifest batches %v", man3.Batches)
	}
}

// ---- crash recovery ----

func TestSealedStartupRemovesHalfWrittenWork(t *testing.T) {
	useSealed(t)
	g1 := publishEntries(t, testKey, sealedSeriesStd, "b1", newGoEntry("a"))
	series := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd)
	// A publish that died after it took its number.
	seriesDir := openDir(t, series)
	if n, err := nextSealedGen(testKey, sealedSeriesStd, seriesDir); err != nil || n != 2 {
		t.Fatalf("next %d %v", n, err)
	}
	for _, d := range []string{filepath.Join(sealedRoot(), ".staging-dead/upper/ab"), filepath.Join(series, ".gen-000002.tmp/ab")} {
		os.MkdirAll(d, 0777)
	}
	os.Symlink("gen-000002", filepath.Join(series, "current.tmp"))
	removed := sweepSealedStore()
	if len(removed) != 3 {
		t.Fatalf("start-up removed %v", removed)
	}
	for _, p := range []string{filepath.Join(sealedRoot(), ".staging-dead"), filepath.Join(series, ".gen-000002.tmp"), filepath.Join(series, "current.tmp")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s left: %v", p, err)
		}
	}
	if cur, _ := os.Readlink(filepath.Join(series, "current")); cur != g1 {
		t.Fatalf("current %q after start-up", cur)
	}
	// The next publish never reuses a number a half-written generation had.
	if g := publishEntries(t, testKey, sealedSeriesStd, "b2", newGoEntry("b")); g != "gen-000003" {
		t.Fatalf("next generation %s", g)
	}
}

// A current whose generation has no manifest (a crash between the rename and
// the manifest is impossible by the publish order, but a disk can lose it)
// takes the series with it, and the series' batches are seeded again.
func TestSealedStartupDropsASeriesWithoutAManifest(t *testing.T) {
	useSealed(t)
	g1 := publishEntries(t, testKey, sealedSeriesStd, "b1", newGoEntry("a"))
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{"b1": {ID: "b1", Kind: "std", Series: sealedSeriesStd, Status: "published"}}})
	os.Remove(sealedMetaDir(testKey, sealedSeriesStd, g1+".json"))
	sweepSealedStore()
	if _, err := os.Lstat(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd)); !os.IsNotExist(err) {
		t.Fatalf("series kept: %v", err)
	}
	if b := loadSealedState(testKey).Batches["b1"]; b != nil {
		t.Fatalf("batch still published: %+v", b)
	}
}

// ---- S1: no scope path leads to the sealed store ----

func TestSealedStoreIsNoScopeStore(t *testing.T) {
	useSealed(t)
	publishEntries(t, testKey, sealedSeriesStd, "b1", newGoEntry("a"))
	before := sealedTreeHash(t)
	for _, name := range []string{"micropod-ci-scoped-sealed-gobuild", "micropod-ci-scoped-global-gobuild", "micropod-ci-scoped-gobuild-gobuild"} {
		p, ok := sharedCachePath(name)
		if !ok || !strings.HasPrefix(p, filepath.Join(cacheRoot, "scopes")+"/") {
			t.Fatalf("%s resolves to %q", name, p)
		}
	}
	l, err := openCacheLayout()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, scope := range []string{"sealed", "gobuild", "global"} {
		// A trusted writer naming the scope writes scopes/<scope>, never sealed/.
		plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{"io.micropod.cache": "gobuild", "io.micropod.cache.scope": scope}}, testFacts(golangEnv, nil, "go"))
		a := openCacheMounts(&plan, "")
		_, src := mountAt(t, a, cacheMountRoot+"/gobuild")
		if !strings.HasPrefix(src, filepath.Join(cacheRoot, "scopes", scope)+"/") {
			t.Fatalf("scope %s binds %s", scope, src)
		}
		os.WriteFile(filepath.Join(src, "planted"), []byte("x"), 0666)
		a.close()
	}
	for _, bad := range []string{"../sealed", "sealed/gobuild", ".meta", ""} {
		if _, err := openScope(l, bad); err == nil {
			t.Fatalf("openScope accepted %q", bad)
		}
	}
	if sealedTreeHash(t) != before {
		t.Fatal("the sealed store changed")
	}
}

// sealedTreeHash is a hash of every path, mode, size and content below
// sealed/gobuild.
func sealedTreeHash(t *testing.T) string {
	t.Helper()
	h := sha256.New()
	filepath.Walk(filepath.Join(sealedRoot(), "gobuild"), func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		fmt.Fprintf(h, "%s %o %d\n", p, info.Mode(), info.Size())
		if info.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			h.Write(b)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			l, _ := os.Readlink(p)
			fmt.Fprintf(h, "-> %s\n", l)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))
}

// S2: a bind source resolves only below the workspace, never into the cache
// disk.
func TestSealedStoreIsNoBindSource(t *testing.T) {
	useSealed(t)
	ws := t.TempDir()
	for _, p := range []string{sealedRoot(), filepath.Join(sealedRoot(), "gobuild"), cacheRoot} {
		if f, err := openMount(ws, p); err == nil {
			f.Close()
			t.Fatalf("bind of %s accepted", p)
		}
	}
	link := filepath.Join(ws, "link")
	os.Symlink(sealedRoot(), link)
	if f, err := openMount(ws, link+"/gobuild"); err == nil {
		f.Close()
		t.Fatal("a symlink in the workspace led a bind into the sealed store")
	}
	for _, field := range []string{`"Privileged":true`, `"CapAdd":["SYS_ADMIN"]`, `"Devices":[{"PathOnHost":"/dev/vdb"}]`, `"SecurityOpt":["apparmor=unconfined"]`} {
		if _, err := parseDockerConfig([]byte(`{"Image":"golang","HostConfig":{` + field + `}}`)); err == nil {
			t.Fatalf("create with %s accepted", field)
		}
	}
}
