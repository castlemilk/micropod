package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The overlay tier (B11) on a real overlayfs where the kernel and the
// process allow one (root with CAP_SYS_ADMIN: a bare test VM), else on the
// stand-in views useOverlay installs, where only what does not need a mount
// is checked.

// fillStore has a trusted writer leave name=body in the default scope's gomod
// store, then exit and the fence clear its mark.
func fillStore(t *testing.T, name, body string) string {
	t.Helper()
	w := goPlan(t, "default")
	a := openCacheMounts(&w, "")
	p := filepath.Join(cacheRoot, "scopes/default/gomod", name)
	if err := os.WriteFile(p, []byte(body), 0666); err != nil {
		t.Fatal(err)
	}
	a.close()
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}
	return p
}

// The overlay's lower layer is the store directory the start pinned, by
// descriptor: replacing the store's path with a symlink between the plan's
// replay and the mount changes nothing about what the view shows.
func TestCacheViewLowerIsThePinnedStoreNotItsPath(t *testing.T) {
	useFence(t, "boot-a")
	real := useOverlay(t)
	fillStore(t, "marker", "pinned")
	evil := filepath.Join(filepath.Dir(cacheRoot), "evil")
	if err := os.MkdirAll(evil, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, "marker"), []byte("planted"), 0666); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(cacheRoot, "scopes/default/gomod")
	inner := cacheOverlayMount
	var lower string
	cacheOverlayMount = func(lowers []string, baseDir string, o cacheViewOptions) (string, error) {
		if strings.HasSuffix(baseDir, "-gomod") {
			lower = lowers[len(lowers)-1]
			// Between the replay's open and the mount: the store's path
			// now leads somewhere else.
			if err := os.Rename(store, store+".pinned"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(evil, store); err != nil {
				t.Fatal(err)
			}
		}
		return inner(lowers, baseDir, o)
	}
	t.Cleanup(func() { cacheOverlayMount = inner })
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, filepath.Join(filepath.Dir(cacheRoot), "c1", "shim"))
	defer a.close()
	if !strings.HasPrefix(lower, "/proc/") {
		t.Fatalf("lowerdir %q is a path, not the pinned descriptor", lower)
	}
	if got, err := os.Readlink(lower); err != nil || got != store+".pinned" {
		t.Fatalf("lowerdir resolves to %q (%v), want the pinned store", got, err)
	}
	if b, err := os.ReadFile(filepath.Join(lower, "marker")); err != nil || string(b) != "pinned" {
		t.Fatalf("lowerdir reads %q (%v)", b, err)
	}
	_, merged := mountAt(t, a, cacheMountRoot+"/gomod")
	if real {
		if b, err := os.ReadFile(filepath.Join(merged, "marker")); err != nil || string(b) != "pinned" {
			t.Fatalf("the view shows %q (%v), want the pinned store's content", b, err)
		}
	}
}

// Every start builds its view from nothing: an upper directory a crashed
// start left (with an entry shadowing the store's) is removed before the
// mount, so a restart reads the store's current content.
func TestCacheViewNeverReusesAnEarlierUpper(t *testing.T) {
	useFence(t, "boot-a")
	real := useOverlay(t)
	fillStore(t, "marker", "v1")
	shim := filepath.Join(filepath.Dir(cacheRoot), "c2", "shim")
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, shim)
	_, merged := mountAt(t, a, cacheMountRoot+"/gomod")
	if err := os.WriteFile(filepath.Join(merged, "marker"), []byte("stale-write"), 0666); err != nil {
		t.Fatal(err)
	}
	a.close()
	// A crash left a view directory behind with a shadowing upper entry.
	stale := filepath.Join(filepath.Dir(merged), "upper")
	if err := os.MkdirAll(stale, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "marker"), []byte("stale-upper"), 0666); err != nil {
		t.Fatal(err)
	}
	fillStore(t, "marker", "v2")
	if !real {
		// The stand-in views never mount; the real mount's own first step
		// is what removes the earlier view, mounted or not.
		if _, err := mountCacheOverlay(nil, filepath.Dir(merged), cacheViewOptions{}); err == nil {
			t.Fatal("overlayfs mounted where useOverlay found none")
		}
		if exists(filepath.Join(stale, "marker")) {
			t.Fatal("an earlier start's upper survived the next mount")
		}
		return
	}
	b := openCacheMounts(&plan, shim)
	defer b.close()
	_, merged2 := mountAt(t, b, cacheMountRoot+"/gomod")
	if merged2 != merged {
		t.Fatalf("restart view at %s, first at %s", merged2, merged)
	}
	if exists(filepath.Join(stale, "marker")) {
		t.Fatal("the earlier start's upper survived into the restart")
	}
	if got, err := os.ReadFile(filepath.Join(merged2, "marker")); err != nil || string(got) != "v2" {
		t.Fatalf("the restart reads %q (%v), want the store's current v2", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(cacheRoot, "scopes/default/gomod/marker")); string(got) != "v2" {
		t.Fatalf("store %q", got)
	}
}

// A view is volatile: its unmount does not sync the filesystem its upper is
// on, as nothing in the upper is kept. A restart after a crash still mounts:
// the mount removes the earlier view (and the incompat marker volatile leaves
// in its work directory) first.
func TestCacheViewIsVolatileAndARestartStillMounts(t *testing.T) {
	useFence(t, "boot-a")
	if !useOverlay(t) {
		t.Skip("needs a real overlayfs")
	}
	fillStore(t, "marker", "v1")
	shim := filepath.Join(filepath.Dir(cacheRoot), "c-volatile", "shim")
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, shim)
	_, merged := mountAt(t, a, cacheMountRoot+"/gomod")
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	var options string
	for _, line := range strings.Split(string(info), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[4] == merged {
			options = line
		}
	}
	if !strings.Contains(options, "volatile") {
		t.Fatalf("view %s is not volatile: %q", merged, options)
	}
	// What a crash leaves: the view still mounted, with its incompat marker.
	// The next start's mount succeeds and shows the store.
	b := openCacheMounts(&plan, shim)
	_, merged2 := mountAt(t, b, cacheMountRoot+"/gomod")
	got, err := os.ReadFile(filepath.Join(merged2, "marker"))
	b.close()
	a.close()
	if err != nil || string(got) != "v1" {
		t.Fatalf("the restart reads %q (%v)", got, err)
	}
}

// An untrusted container's writes, however large, land in its own upper on
// the OS disk and go with its exit: the trusted store's bytes are unchanged
// and nothing of the view is left in the container's directory.
func TestCacheUntrustedWritesLeaveWithTheContainer(t *testing.T) {
	useFence(t, "boot-a")
	real := useOverlay(t)
	fillStore(t, "marker", "trusted")
	before := treeBytes(t, filepath.Join(cacheRoot, "scopes/default"))
	shim := filepath.Join(filepath.Dir(cacheRoot), "c3", "shim")
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, shim)
	_, merged := mountAt(t, a, cacheMountRoot+"/gomod")
	size := 1 << 20
	if real {
		size = 100 << 20
	}
	if err := os.WriteFile(filepath.Join(merged, "big.bin"), bytes.Repeat([]byte{'u'}, size), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(merged, "marker"), []byte("untrusted"), 0666); err != nil {
		t.Fatal(err)
	}
	if after := treeBytes(t, filepath.Join(cacheRoot, "scopes/default")); after != before {
		t.Fatalf("store bytes %d -> %d while the untrusted container writes", before, after)
	}
	a.release()
	closeMounts(a.files)
	if after := treeBytes(t, filepath.Join(cacheRoot, "scopes/default")); after != before {
		t.Fatalf("store bytes %d -> %d after the untrusted container", before, after)
	}
	if got, _ := os.ReadFile(filepath.Join(cacheRoot, "scopes/default/gomod/marker")); string(got) != "trusted" {
		t.Fatalf("store marker %q", got)
	}
	if left := treeBytes(t, shim); left != 0 {
		t.Fatalf("%d bytes of the view are left in the container's directory", left)
	}
}

// Once its container has started, a start's views leave the machine's mount
// table (detach): each stays readable and writable through the descriptor
// the start bound it from, its store stays held and unchanged, and release
// removes its directory.
func TestCacheViewLeavesTheMountTableOnceDetachedAndStaysUsable(t *testing.T) {
	useFence(t, "boot-a")
	real := useOverlay(t)
	fillStore(t, "marker", "trusted")
	stores := filepath.Join(cacheRoot, "scopes/default")
	before := treeBytes(t, stores)
	shim := filepath.Join(filepath.Dir(cacheRoot), "c5", "shim")
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, shim)
	m, _ := mountAt(t, a, cacheMountRoot+"/gomod")
	var view string
	for _, o := range a.overlays {
		if strings.HasSuffix(filepath.Dir(o), "-gomod") {
			view = o
		}
	}
	if view == "" {
		t.Fatalf("no gomod view among %q", a.overlays)
	}
	if real && !isMountPoint(t, view) {
		t.Fatalf("%s is not mounted before the detach", view)
	}
	a.detach()
	if isMountPoint(t, view) {
		t.Fatalf("%s is still in the mount table after the detach", view)
	}
	if real {
		if b, err := os.ReadFile(filepath.Join(m.HostPath, "marker")); err != nil || string(b) != "trusted" {
			t.Fatalf("the detached view reads %q (%v) through %s", b, err, m.HostPath)
		}
	}
	if err := os.WriteFile(filepath.Join(m.HostPath, "after-detach"), []byte("reader"), 0666); err != nil {
		t.Fatalf("the detached view takes no write through %s: %v", m.HostPath, err)
	}
	if got := treeBytes(t, stores); got != before {
		t.Fatalf("store bytes %d -> %d after a write into the detached view", before, got)
	}
	a.detach() // again: nothing
	a.release()
	closeMounts(a.files)
	if _, err := os.Stat(filepath.Dir(view)); !os.IsNotExist(err) {
		t.Fatalf("the view's directory is left after release (%v)", err)
	}
	if got := treeBytes(t, stores); got != before {
		t.Fatalf("store bytes %d -> %d after release", before, got)
	}
	if b, _ := os.ReadFile(filepath.Join(stores, "gomod/marker")); string(b) != "trusted" {
		t.Fatalf("store marker %q", b)
	}
	if _, err := os.Stat(filepath.Join(stores, "gomod/after-detach")); !os.IsNotExist(err) {
		t.Fatalf("the reader's write reached the store (%v)", err)
	}
}

// A view whose detach failed (an unmount error other than EINVAL or ENOENT)
// is still in the mount table: release unmounts it before it removes its
// directory, so the view does not outlive the container there, and a view
// that did leave is unmounted again harmlessly.
func TestCacheViewWhoseDetachFailedIsUnmountedAtRelease(t *testing.T) {
	useFence(t, "boot-a")
	real := useOverlay(t)
	fillStore(t, "marker", "trusted")
	plan := untrustedGoPlan(t, "default")
	a := openCacheMounts(&plan, filepath.Join(filepath.Dir(cacheRoot), "c6", "shim"))
	defer a.close()
	views := append([]string(nil), a.overlays...)
	if len(views) == 0 {
		t.Fatal("the reader got no copy-on-write view")
	}
	failing := views[0]
	prev := unmountCacheView
	unmounts := map[string]int{}
	detaching := true
	unmountCacheView = func(merged string) error {
		unmounts[merged]++
		if detaching && merged == failing {
			return unix.ENOMEM
		}
		return prev(merged)
	}
	t.Cleanup(func() { unmountCacheView = prev })
	a.detach()
	detaching = false
	if real && !isMountPoint(t, failing) {
		t.Fatalf("%s left the mount table although its detach failed", failing)
	}
	a.release()
	for _, v := range views {
		if unmounts[v] != 2 {
			t.Fatalf("%s was unmounted %d times (its detach and its release), want 2", v, unmounts[v])
		}
		if isMountPoint(t, v) {
			t.Fatalf("%s is still in the mount table after release", v)
		}
		if _, err := os.Stat(filepath.Dir(v)); !os.IsNotExist(err) {
			t.Fatalf("%s's directory is left after release (%v)", v, err)
		}
	}
}

func treeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var n int64
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return n
}

// An untrusted container in a scope whose env-mode stores no writer made yet
// gets none of them: their binds would need mount points below the scope's
// read-only bind (the runtime fails the start with EROFS), and a reader never
// creates a store. Its variables go too; a store that exists is still read.
func TestCacheReaderOfAMissingEnvStoreLeavesItOut(t *testing.T) {
	useFence(t, "boot-a")
	useOverlay(t)
	fillStore(t, "marker", "trusted") // default/gomod (and gobuild) exist
	plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache": "gomod,pip", "io.micropod.cache.trust": "untrusted",
	}}, testFacts(golangEnv, nil))
	a := openCacheMounts(&plan, filepath.Join(filepath.Dir(cacheRoot), "c4", "shim"))
	defer a.close()
	if a.skipped["pip"] != skipNoStore || a.skipped["gomod"] != "" {
		t.Fatalf("skipped %v", a.skipped)
	}
	if _, set := envLookup(a.env, "PIP_CACHE_DIR", false); set {
		t.Fatalf("PIP_CACHE_DIR kept without its store: %v", a.env)
	}
	if v, _ := envLookup(a.env, "GOMODCACHE", false); v != cacheMountRoot+"/gomod" {
		t.Fatalf("GOMODCACHE %q", v)
	}
	for _, m := range a.mounts {
		if strings.HasPrefix(m.ContainerPath, cacheMountRoot+"/pip") {
			t.Fatalf("a mount for the missing store: %+v", m)
		}
	}
	if exists(filepath.Join(cacheRoot, "scopes/default/pip")) {
		t.Fatal("the reader created the store")
	}
	// No env-mode store at all: not even the scope is bound.
	fresh := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache": "pip", "io.micropod.cache.trust": "untrusted", "io.micropod.cache.scope": "fresh",
	}}, testFacts(golangEnv, nil))
	b := openCacheMounts(&fresh, filepath.Join(filepath.Dir(cacheRoot), "c5", "shim"))
	defer b.close()
	if len(b.mounts) != 0 || b.skipped["pip"] != skipNoStore {
		t.Fatalf("fresh scope: mounts %+v skipped %v", b.mounts, b.skipped)
	}
}

// A reader sees at the scope's mount point only the mount points of the units
// it reads: not the stores of tools it did not select, not another uid's
// partition, whatever scope it named. A writer still sees its scope.
func TestCacheReaderSeesOnlyItsOwnUnits(t *testing.T) {
	useFence(t, "boot-a")
	useOverlay(t)
	fillStore(t, "marker", "trusted") // default/gomod and default/gobuild
	for _, d := range []string{"scopes/default/cargo/registry", "scopes/default/pip/u1000"} {
		if err := os.MkdirAll(filepath.Join(cacheRoot, d), 0777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cacheRoot, "scopes/default/pip/u1000/secret"), []byte("other uid"), 0666); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(filepath.Dir(cacheRoot), "c6", "shim")
	plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache": "gomod,pip", "io.micropod.cache.trust": "untrusted",
	}}, testFacts(golangEnv, nil))
	a := openCacheMounts(&plan, shim)
	defer a.close()
	m, src := mountAt(t, a, cacheMountRoot)
	if !m.Readonly || src != filepath.Join(shim, "ro-scope-default") {
		t.Fatalf("scope mount %+v -> %s", m, src)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "gomod" {
		t.Fatalf("the reader's scope shows %v, want only gomod", names)
	}
	if _, view := mountAt(t, a, cacheMountRoot+"/gomod"); view == "" {
		t.Fatal("no view of gomod")
	}
	a.release()
	if exists(src) {
		t.Fatal("the reader's scope directory outlived its start")
	}
	w := goPlan(t, "default")
	b := openCacheMounts(&w, "")
	defer b.close()
	if _, src := mountAt(t, b, cacheMountRoot); src != filepath.Join(cacheRoot, "scopes/default") {
		t.Fatalf("a writer's scope mount -> %s", src)
	}
}

// A reader leaves nothing on the cache disk for a scope or a store nobody
// wrote: no scope directory, no .meta, no lock or stamp file.
func TestCacheReaderLeavesNoTraceOfMissingScopesAndStores(t *testing.T) {
	useFence(t, "boot-a")
	useOverlay(t)
	fillStore(t, "marker", "trusted")
	for i, scope := range []string{"nobody-wrote-this", "default"} {
		plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
			"io.micropod.cache": "gomod,pip,cargo", "io.micropod.cache.trust": "untrusted", "io.micropod.cache.scope": scope,
		}}, testFacts(append([]string{"CARGO_HOME=/usr/local/cargo"}, golangEnv...), map[string]pathFact{"/usr/local/cargo": dirFact}))
		a := openCacheMounts(&plan, filepath.Join(filepath.Dir(cacheRoot), "c7", strconv.Itoa(i), "shim"))
		if a.skipped["pip"] != skipNoStore {
			t.Fatalf("%s: skipped %v", scope, a.skipped)
		}
		a.touchAll()
		a.close()
	}
	for _, p := range []string{"scopes/nobody-wrote-this", ".meta/nobody-wrote-this", ".meta/default/pip.u0.lock", ".meta/default/pip.u0.used", ".meta/default/cargo.lock", ".meta/default/cargo.used"} {
		if exists(filepath.Join(cacheRoot, p)) {
			t.Fatalf("a reader made %s", p)
		}
	}
	// An alias volume of a store nobody wrote is a private empty directory,
	// with no scope or lock made for it.
	priv := filepath.Join(filepath.Dir(cacheRoot), "c8")
	f, pins, err := openAliasStore("nobody-either", "gomod", aliasRead, priv)
	if err != nil || len(pins) != 0 || !strings.HasPrefix(f.Name(), priv) {
		t.Fatalf("alias read %v %v %v", f, pins, err)
	}
	f.Close()
	if f, _, err = openAliasStore("nobody-either", "gomod", aliasProbe, ""); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if exists(filepath.Join(cacheRoot, "scopes/nobody-either")) || exists(filepath.Join(cacheRoot, ".meta/nobody-either")) {
		t.Fatal("an alias reader or probe made the scope")
	}
}

// A reader that holds a unit (a sleeping untrusted container) never keeps a
// writer's mark alive: once the writer exited the clearer clears it, so an
// unclean stop then cannot discard the store on the reader's account.
func TestCacheReaderDoesNotKeepAWritersMark(t *testing.T) {
	useFence(t, "boot-a")
	useOverlay(t)
	fillStore(t, "marker", "trusted")
	w := goPlan(t, "default")
	writer := openCacheMounts(&w, "")
	if !marked("default", "gomod") {
		t.Fatal("the writer made no mark")
	}
	r := untrustedGoPlan(t, "default")
	reader := openCacheMounts(&r, filepath.Join(filepath.Dir(cacheRoot), "c9", "shim"))
	defer reader.close()
	if !unitLockHeld("default", "gomod") {
		t.Fatal("the reader does not hold the store")
	}
	writer.close()
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if marked("default", "gomod") {
		t.Fatal("a reader's hold kept the writer's mark")
	}
	// While a writer still holds it, the mark stays.
	w2 := openCacheMounts(&w, "")
	other := openCacheMounts(&w, "")
	w2.close()
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if !marked("default", "gomod") {
		t.Fatal("cleared while another writer holds the unit")
	}
	other.close()
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if marked("default", "gomod") {
		t.Fatal("not cleared once the last writer exited")
	}
}

// An untrusted reader on a fresh cache disk (no writer made the module store
// yet, which on the rig only a trusted job does) still gets the dependency
// proxy its create decided: GOPROXY names the rig's proxy, not anything on
// the cache disk, so it goes with the plan, not with the store the start
// left out. Before, it went with the gomod unit, so every such reader fetched
// from proxy.golang.org until a trusted job made the store, the depproxy held
// none of what they fetched, and the sealed store's modules seeds failed
// ("proxy: holds none"). The store's own variable (GOMODCACHE) still goes.
func TestCacheReaderOfAMissingModuleStoreKeepsTheProxy(t *testing.T) {
	useFence(t, "boot-a")
	useOverlay(t)
	pol := proxyPolicy()
	pol.ProxyUntrusted = true
	pol.SharedL0 = true
	spec := dockerConfig{Image: "qa", Labels: map[string]string{"io.micropod.cache": "gomod,npm", "io.micropod.cache.trust": "untrusted", "io.micropod.cache.scope": "fresh"}}
	plan := decideFor(t, pol, spec, nodeGoFacts(), cacheRequest{origin: cacheOrigin{hostFacing: true}, proxyUp: func(string) bool { return true }})
	if plan.Proxy["gomod"] != proxyInjected || plan.Proxy["npm"] != proxyInjected {
		t.Fatalf("the create left the proxies out: %v", plan.Proxy)
	}
	a := openCacheMounts(&plan, filepath.Join(filepath.Dir(cacheRoot), "c6", "shim"))
	defer a.close()
	if a.skipped["gomod"] != skipNoStore || a.skipped["npm"] != skipNoStore {
		t.Fatalf("skipped %v, want gomod and npm without a store", a.skipped)
	}
	if v, _ := envLookup(a.env, "GOPROXY", false); v != "http://10.42.0.1:7677/go|direct" {
		t.Errorf("GOPROXY %q without the module store, want the rig's proxy (env %v)", v, a.env)
	}
	if v, _ := envLookup(a.env, "npm_config_registry", false); v != "http://10.42.0.1:7677/npm" {
		t.Errorf("npm_config_registry %q without the npm store, want the rig's registry", v)
	}
	if _, set := envLookup(a.env, "GOMODCACHE", false); set {
		t.Errorf("GOMODCACHE kept without its store: %v", a.env)
	}
	// What inspect shows is the same environment.
	if v, _ := envLookup(plan.env(a.skipped), "GOPROXY", false); v == "" {
		t.Errorf("inspect's environment has no GOPROXY")
	}
	// A proxy that does not answer at the start still goes (unreachableProxies).
	if env := withoutProxies(a.env, plan.unreachableProxies(func(string) bool { return false })); envSet(env, "GOPROXY", false) || envSet(env, "npm_config_registry", true) {
		t.Errorf("a proxy down at the start was kept: %v", env)
	}
	// And a container the create gave no proxy (a reader tier without
	// proxyUntrusted) gets none from a skipped store.
	pol.ProxyUntrusted = false
	plain := decideFor(t, pol, spec, nodeGoFacts(), cacheRequest{origin: cacheOrigin{hostFacing: true}, proxyUp: func(string) bool { return true }})
	b := openCacheMounts(&plain, filepath.Join(filepath.Dir(cacheRoot), "c7", "shim"))
	defer b.close()
	if envSet(b.env, "GOPROXY", false) || envSet(b.env, "npm_config_registry", true) {
		t.Errorf("a reader tier without proxyUntrusted got a proxy: %v", b.env)
	}
}
