package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/metadata"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Image facts are what the attach decision needs to know about an image:
// its configured Env/User/WorkingDir (from CRI) and a handful of rootfs facts
// (passwd/group, whether candidate cache paths exist and hold content, which
// tool binaries are on PATH, which npmrc files set a registry). They are probed
// once per image ID through a read-only `ctr images mount` view and cached on
// disk. factsVersion changes whenever the probe learns something new (version
// 2: the mvn, gradle, bun, sccache and playwright binaries; 3: the npmrc
// files that set a registry; 4: the go env files that set GOPROXY; 5: the go
// binary, for the sealed Go build store's views; 6: the golangci-lint binary,
// for persistent linter caches; 7: swift/python3/pip/uv/npm/pnpm binaries,
// .yarnrc.yml registries, and image Entrypoint/Cmd for service-image detection),
// so facts an older engine cached are probed again.

const factsVersion = 7
const probeRoot = "/run/micropod/probe"

var imageFactsDir = filepath.Join(engineRoot, "image-facts")

type passwdEntry struct {
	Name     string `json:"name"`
	UID, GID uint32
	Home     string `json:"home"`
}

type groupEntry struct {
	Name string `json:"name"`
	GID  uint32 `json:"gid"`
}

type pathFact struct {
	Exists       bool   `json:"exists"`
	Dir          bool   `json:"dir,omitempty"`
	NonEmpty     bool   `json:"nonEmpty,omitempty"`
	ParentExists bool   `json:"parentExists,omitempty"`
	UID          uint32 `json:"uid,omitempty"`
	GID          uint32 `json:"gid,omitempty"`
	Mode         uint32 `json:"mode,omitempty"`
}

type imageFacts struct {
	Version    int                 `json:"version"`
	ImageID    string              `json:"imageID"`
	Env        []string            `json:"env"`
	User       string              `json:"user"`
	WorkingDir string              `json:"workingDir"`
	Entrypoint []string            `json:"entrypoint,omitempty"`
	Cmd        []string            `json:"cmd,omitempty"`
	Passwd     []passwdEntry       `json:"passwd"`
	Group      []groupEntry        `json:"group"`
	Paths      map[string]pathFact `json:"paths"`
	Binaries   map[string]bool     `json:"binaries"`
	// NpmRegistry lists the npmrc files of the image that set an unscoped
	// registry (npmrcCandidates), which npm_config_registry would override.
	NpmRegistry map[string]bool `json:"npmRegistry,omitempty"`
	// YarnRegistry lists the .yarnrc.yml files of the image (yarnrcCandidates)
	// that set npmRegistryServer, which YARN_NPM_REGISTRY_SERVER would override.
	YarnRegistry map[string]bool `json:"yarnRegistry,omitempty"`
	// GoEnvProxy lists the go env files of the image (goEnvCandidates) that
	// set GOPROXY, which the GOPROXY variable would override.
	GoEnvProxy map[string]bool `json:"goEnvProxy,omitempty"`
	OK         bool            `json:"ok"`
	ProbeMS    int64           `json:"probeMS"`
	Error      string          `json:"error,omitempty"`
}

func (f *imageFacts) passwdByUID(uid uint32) *passwdEntry {
	for i := range f.Passwd {
		if f.Passwd[i].UID == uid {
			return &f.Passwd[i]
		}
	}
	return nil
}

func (f *imageFacts) passwdByName(name string) *passwdEntry {
	for i := range f.Passwd {
		if f.Passwd[i].Name == name {
			return &f.Passwd[i]
		}
	}
	return nil
}

func (f *imageFacts) groupByName(name string) *groupEntry {
	for i := range f.Group {
		if f.Group[i].Name == name {
			return &f.Group[i]
		}
	}
	return nil
}

// prewarmed is true when any marker is known to be present. An unknown path
// (not probed) never counts as pre-warmed.
func (f *imageFacts) prewarmed(markers []cacheMarker) bool {
	for _, m := range markers {
		p, ok := f.Paths[path.Clean(m.Path)]
		if ok && p.Exists && (!m.NonEmpty || p.NonEmpty) {
			return true
		}
	}
	return false
}

func parsePasswd(b []byte) []passwdEntry {
	var out []passwdEntry
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		f := strings.Split(s.Text(), ":")
		if len(f) < 6 || f[0] == "" || strings.HasPrefix(f[0], "#") {
			continue
		}
		uid, ok1 := numericID(f[2])
		gid, ok2 := numericID(f[3])
		if ok1 && ok2 {
			out = append(out, passwdEntry{Name: f[0], UID: uid, GID: gid, Home: f[5]})
		}
	}
	return out
}

func parseGroup(b []byte) []groupEntry {
	var out []groupEntry
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		f := strings.Split(s.Text(), ":")
		if len(f) < 3 || f[0] == "" || strings.HasPrefix(f[0], "#") {
			continue
		}
		if gid, ok := numericID(f[2]); ok {
			out = append(out, groupEntry{Name: f[0], GID: gid})
		}
	}
	return out
}

// factCandidates lists every rootfs path the decision may ask about: each
// table row's default location, markers and bind targets (with all their
// ancestors) for every plausible HOME, root and non-root, plus /micropod.
func factCandidates(env []string, passwd []passwdEntry, user string) []string {
	homes := []string{"/root", "/"}
	addHome := func(h string) {
		if path.IsAbs(h) && len(homes) < 24 {
			h = path.Clean(h)
			for _, x := range homes {
				if x == h {
					return
				}
			}
			homes = append(homes, h)
		}
	}
	if h, ok := envLookup(env, "HOME", false); ok {
		addHome(h)
	}
	if user != "" {
		if _, _, h, err := resolveUser(user, &imageFacts{OK: true, Passwd: passwd}); err == nil {
			addHome(h)
		}
	}
	for _, p := range passwd {
		if p.UID == 0 || p.UID >= 1000 && p.UID != 65534 {
			addHome(p.Home)
		}
	}
	set := map[string]bool{"/micropod": true}
	add := func(p string) {
		for p = path.Clean(p); p != "/" && p != "."; p = path.Dir(p) {
			set[p] = true
		}
	}
	for _, h := range homes {
		for _, uid := range []uint32{0, 1000} {
			x := toolCtx{env: env, home: h, uid: uid}
			for _, t := range cacheTable {
				def := t.DefaultPath(x)
				add(def)
				for _, m := range t.Markers(def) {
					add(m.Path)
				}
				for _, tg := range t.targets(x) {
					add(tg.Target)
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Paths are resolved inside the mounted image with RESOLVE_IN_ROOT, so an
// absolute symlink in the image can never reach the guest's own files.
func openInRoot(root int, p string, flags uint64) (int, error) {
	rel := strings.TrimPrefix(path.Clean(p), "/")
	if rel == "" {
		rel = "."
	}
	return unix.Openat2(root, rel, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS})
}

func statInRoot(root int, p string) pathFact {
	fd, err := openInRoot(root, p, unix.O_PATH)
	if err != nil {
		return pathFact{}
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	unix.Close(fd)
	if err != nil {
		return pathFact{}
	}
	f := pathFact{Exists: true, Dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, UID: st.Uid, GID: st.Gid, Mode: st.Mode & 07777}
	if f.Dir {
		if d, err := openInRoot(root, p, unix.O_RDONLY|unix.O_DIRECTORY); err == nil {
			dir := os.NewFile(uintptr(d), p)
			names, _ := dir.Readdirnames(1)
			dir.Close()
			f.NonEmpty = len(names) > 0
		}
	} else {
		f.NonEmpty = st.Size > 0
	}
	return f
}

func readInRoot(root int, p string) []byte {
	fd, err := openInRoot(root, p, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	return b
}

// npmrcCandidates are the npmrc files of an image npm would read for some
// container of it: the global config (npm's builtin prefixes, or the image's
// npm_config_globalconfig), an npm_config_userconfig the image names, ~/.npmrc
// of every plausible HOME, and the project config in the image's working
// directory or any directory above it.
func npmrcCandidates(env []string, passwd []passwdEntry, user, workDir string) []string {
	set := map[string]bool{"/usr/local/etc/npmrc": true, "/usr/etc/npmrc": true, "/etc/npmrc": true}
	for _, k := range []string{"npm_config_globalconfig", "npm_config_userconfig"} {
		if v, ok := envLookup(env, k, true); ok && path.IsAbs(v) {
			set[path.Clean(v)] = true
		}
	}
	for _, h := range candidateHomes(env, passwd, user) {
		if len(set) < 48 {
			set[path.Join(h, ".npmrc")] = true
		}
	}
	if path.IsAbs(workDir) {
		for d := path.Clean(workDir); ; d = path.Dir(d) {
			set[path.Join(d, ".npmrc")] = true
			if d == "/" {
				break
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// yarnrcCandidates are the .yarnrc.yml files of an image Yarn Berry would read
// for a container: ~/.yarnrc.yml of plausible HOMEs and the working directory
// or any ancestor directory.
func yarnrcCandidates(env []string, passwd []passwdEntry, user, workDir string) []string {
	set := map[string]bool{}
	for _, h := range candidateHomes(env, passwd, user) {
		if len(set) < 40 {
			set[path.Join(h, ".yarnrc.yml")] = true
		}
	}
	if path.IsAbs(workDir) {
		for d := path.Clean(workDir); ; d = path.Dir(d) {
			set[path.Join(d, ".yarnrc.yml")] = true
			if d == "/" {
				break
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// candidateHomes are the HOMEs a container of an image could run with: /root,
// the environment's HOME, the configured user's passwd home and every login
// user's (uid 0 or 1000 and above, nobody excepted), at most 40.
func candidateHomes(env []string, passwd []passwdEntry, user string) []string {
	homes := []string{"/root"}
	if h, ok := envLookup(env, "HOME", false); ok && path.IsAbs(h) {
		homes = append(homes, h)
	}
	if user != "" {
		if _, _, h, err := resolveUser(user, &imageFacts{OK: true, Passwd: passwd}); err == nil {
			homes = append(homes, h)
		}
	}
	for _, p := range passwd {
		if p.UID == 0 || p.UID >= 1000 && p.UID != 65534 {
			homes = append(homes, p.Home)
		}
	}
	out := make([]string, 0, len(homes))
	for _, h := range homes {
		if path.IsAbs(h) && !slices.Contains(out, path.Clean(h)) && len(out) < 40 {
			out = append(out, path.Clean(h))
		}
	}
	return out
}

// imageGoProxy reports whether the go env file Go reads in a container with
// this environment (image then request) and HOME is one of the image's that
// sets GOPROXY.
func (f *imageFacts) imageGoProxy(env []string, home string) bool {
	if f == nil || len(f.GoEnvProxy) == 0 {
		return false
	}
	if v, ok := envLookup(env, "GOENV", false); ok {
		v = strings.TrimSpace(v)
		return path.IsAbs(v) && f.GoEnvProxy[path.Clean(v)]
	}
	file := path.Join(home, ".config/go/env")
	if v, ok := envLookup(env, "XDG_CONFIG_HOME", false); ok && path.IsAbs(v) {
		file = path.Join(path.Clean(v), "go/env")
	}
	return f.GoEnvProxy[file]
}

// imageNpmRegistry reports whether an npmrc of the image that npm reads for a
// container with this HOME and working directory sets an unscoped registry.
func (f *imageFacts) imageNpmRegistry(home, workDir string) bool {
	if f == nil || len(f.NpmRegistry) == 0 {
		return false
	}
	for _, p := range []string{"/usr/local/etc/npmrc", "/usr/etc/npmrc", "/etc/npmrc", path.Join(home, ".npmrc")} {
		if f.NpmRegistry[p] {
			return true
		}
	}
	for _, k := range []string{"npm_config_globalconfig", "npm_config_userconfig"} {
		if v, ok := envLookup(f.Env, k, true); ok && f.NpmRegistry[path.Clean(v)] {
			return true
		}
	}
	if workDir == "" {
		workDir = f.WorkingDir
	}
	if path.IsAbs(workDir) {
		for d := path.Clean(workDir); ; d = path.Dir(d) {
			if f.NpmRegistry[path.Join(d, ".npmrc")] {
				return true
			}
			if d == "/" {
				break
			}
		}
	}
	return false
}

// imageYarnRegistry reports whether a .yarnrc.yml of the image that Yarn Berry
// reads for this HOME and working directory sets npmRegistryServer.
func (f *imageFacts) imageYarnRegistry(home, workDir string) bool {
	if f == nil || len(f.YarnRegistry) == 0 {
		return false
	}
	if f.YarnRegistry[path.Join(home, ".yarnrc.yml")] {
		return true
	}
	if workDir == "" {
		workDir = f.WorkingDir
	}
	if path.IsAbs(workDir) {
		for d := path.Clean(workDir); ; d = path.Dir(d) {
			if f.YarnRegistry[path.Join(d, ".yarnrc.yml")] {
				return true
			}
			if d == "/" {
				break
			}
		}
	}
	return false
}

func (f imageFacts) clone() imageFacts {
	out := f
	out.Env = slices.Clone(f.Env)
	out.Entrypoint = slices.Clone(f.Entrypoint)
	out.Cmd = slices.Clone(f.Cmd)
	out.Passwd = slices.Clone(f.Passwd)
	out.Group = slices.Clone(f.Group)
	out.Paths = maps.Clone(f.Paths)
	out.Binaries = maps.Clone(f.Binaries)
	out.NpmRegistry = maps.Clone(f.NpmRegistry)
	out.YarnRegistry = maps.Clone(f.YarnRegistry)
	out.GoEnvProxy = maps.Clone(f.GoEnvProxy)
	return out
}

// rootfsFacts reads everything the decision needs from a mounted rootfs.
func rootfsFacts(dir string, f *imageFacts) error {
	rootFd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(rootFd)
	return rootfsFactsFD(rootFd, f)
}

func rootfsFactsFD(rootFd int, f *imageFacts) error {
	f.Passwd = parsePasswd(readInRoot(rootFd, "/etc/passwd"))
	f.Group = parseGroup(readInRoot(rootFd, "/etc/group"))
	f.Paths = map[string]pathFact{}
	for _, p := range factCandidates(f.Env, f.Passwd, f.User) {
		f.Paths[p] = statInRoot(rootFd, p)
	}
	for p, fact := range f.Paths {
		parent := path.Dir(p)
		if pf, ok := f.Paths[parent]; parent == "/" || ok && pf.Exists && pf.Dir {
			fact.ParentExists = true
			f.Paths[p] = fact
		}
	}
	searchPath, ok := envLookup(f.Env, "PATH", false)
	if !ok {
		searchPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, p := range npmrcCandidates(f.Env, f.Passwd, f.User, f.WorkingDir) {
		if npmrcSetsRegistry(readInRoot(rootFd, p)) {
			if f.NpmRegistry == nil {
				f.NpmRegistry = map[string]bool{}
			}
			f.NpmRegistry[p] = true
		}
	}
	for _, p := range yarnrcCandidates(f.Env, f.Passwd, f.User, f.WorkingDir) {
		if yarnrcSetsRegistry(readInRoot(rootFd, p)) {
			if f.YarnRegistry == nil {
				f.YarnRegistry = map[string]bool{}
			}
			f.YarnRegistry[p] = true
		}
	}
	for _, p := range goEnvCandidates(f.Env, f.Passwd, f.User) {
		if goEnvSetsProxy(readInRoot(rootFd, p)) {
			if f.GoEnvProxy == nil {
				f.GoEnvProxy = map[string]bool{}
			}
			f.GoEnvProxy[p] = true
		}
	}
	f.Binaries = map[string]bool{}
	for _, name := range []string{"node", "npm", "pnpm", "yarn", "corepack", "cargo", "mvn", "gradle", "bun", "sccache", "playwright", "go", "golangci-lint", "swift", "python3", "pip", "uv"} {
		for _, d := range filepath.SplitList(searchPath) {
			if !path.IsAbs(d) {
				continue
			}
			if b := statInRoot(rootFd, path.Join(d, name)); b.Exists && !b.Dir && b.Mode&0111 != 0 {
				f.Binaries[name] = true
				break
			}
		}
	}
	return nil
}

// imageConfigFacts fills Env/User/WorkingDir from CRI's verbose status, the
// same imageSpec blob `docker image inspect` decodes.
func imageConfigFacts(ctx context.Context, images cri.ImageServiceClient, imageID string, f *imageFacts) error {
	_, _, err := imageConfigFactsWithParent(ctx, images, imageID, f)
	return err
}

func imageConfigFactsWithParent(ctx context.Context, images cri.ImageServiceClient, imageID string, f *imageFacts) (string, bool, error) {
	st, err := images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: imageID}, Verbose: true})
	if err != nil {
		return "", false, err
	}
	if st.GetImage().GetId() == "" {
		return "", false, errors.New("image not found")
	}
	var info struct {
		ChainID   *string
		ImageSpec struct {
			Config struct {
				User, WorkingDir string
				Env              []string
				Entrypoint       []string
				Cmd              []string
			}
		}
	}
	rawInfo := st.Info["info"]
	if err := json.Unmarshal([]byte(rawInfo), &info); err != nil {
		return "", false, fmt.Errorf("decode image status: %w", err)
	}
	f.Env, f.User, f.WorkingDir = info.ImageSpec.Config.Env, info.ImageSpec.Config.User, info.ImageSpec.Config.WorkingDir
	f.Entrypoint, f.Cmd = info.ImageSpec.Config.Entrypoint, info.ImageSpec.Config.Cmd
	if st.GetImage().GetId() == imageID {
		if parent, pErr := archiveImageParent(rawInfo); pErr == nil {
			return parent, true, nil
		}
	}
	return "", false, nil
}

func runCtr(ctx context.Context, args ...string) ([]byte, error) {
	// ctrPath is the bundled ctr (docker_image_transfer_linux.go).
	cmd := exec.CommandContext(ctx, ctrPath, append([]string{"-n", "k8s.io"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("ctr %s: %w: %.300s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return out, nil
}

// probeImage mounts the image read-only, reads its facts and always unmounts
// with --rm, which also drops the probe's lease and View snapshot.
func probeImage(ctx context.Context, images cri.ImageServiceClient, imageID string) (f imageFacts) {
	return probeImageWithEngine(ctx, nil, images, imageID)
}

// probeImageWithEngine prefers containerd's in-process snapshot view + detached
// kernel overlay mount when engine snapshots/leases are wired (zero ctr
// subprocesses, zero redundant ImageStatus RPCs, and zero global mount-namespace
// umount RCU stalls), falling back to `ctr images mount` when unavailable.
// Callers passing a non-nil engine must already hold imageLock as a use.
func probeImageWithEngine(ctx context.Context, engine *dockerEngine, images cri.ImageServiceClient, imageID string) (f imageFacts) {
	begin := time.Now()
	f = imageFacts{Version: factsVersion, ImageID: imageID}
	defer func() { f.ProbeMS = time.Since(begin).Milliseconds() }()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	parent, hasParent, err := imageConfigFactsWithParent(ctx, images, imageID, &f)
	if err != nil {
		f.Error = err.Error()
		return f
	}
	if engine != nil && engine.node.snapshots != nil && engine.node.leases != nil && hasParent && fullDockerImageID(imageID) {
		viewCtx := dockerRootFSContext(ctx)
		ownerID := strings.TrimPrefix(imageID, "sha256:")
		if snapshot, mounts, err := engine.node.prepareArchiveImageView(viewCtx, ownerID, parent); err == nil {
			rootFile, mErr := mountArchiveSnapshot(mounts, true)
			if mErr == nil {
				if parent != "" {
					if rErr := snapshot.remove(snapshot.leased(viewCtx)); rErr == nil {
						snapshot.pending = false
					}
				}
				factsErr := rootfsFactsFD(int(rootFile.Fd()), &f)
				_ = rootFile.Close()
				if cErr := snapshot.close(viewCtx); cErr != nil {
					log.Printf("image facts: release snapshot %s: %v", snapshot.key, cErr)
				}
				if factsErr != nil {
					f.Error = factsErr.Error()
					return f
				}
				f.OK = true
				return f
			}
			_ = snapshot.close(viewCtx)
		}
	}
	if err := os.MkdirAll(probeRoot, 0700); err != nil {
		f.Error = err.Error()
		return f
	}
	dir, err := os.MkdirTemp(probeRoot, "p")
	if err != nil {
		f.Error = err.Error()
		return f
	}
	defer func() {
		// A fresh context: the probe's own may already be cancelled.
		done, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if _, err := runCtr(done, "images", "unmount", "--rm", dir); err != nil {
			log.Printf("image facts: %v", err)
		}
		os.Remove(dir)
	}()
	if _, err := runCtr(ctx, "images", "mount", "--platform", "linux/arm64", imageID, dir); err != nil {
		f.Error = err.Error()
		return f
	}
	if err := rootfsFacts(dir, &f); err != nil {
		f.Error = err.Error()
		return f
	}
	f.OK = true
	return f
}

func factsFile(imageID string) (string, bool) {
	h := strings.TrimPrefix(imageID, "sha256:")
	if _, err := hex.DecodeString(h); err != nil || len(h) != 64 {
		return "", false
	}
	return filepath.Join(imageFactsDir, h+".json"), true
}

func readCachedFacts(imageID string) (imageFacts, bool) {
	var f imageFacts
	file, ok := factsFile(imageID)
	if !ok {
		return f, false
	}
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &f) != nil || f.Version != factsVersion || !f.OK || f.ImageID != imageID {
		return imageFacts{}, false
	}
	return f, true
}

func writeCachedFacts(f imageFacts) error {
	file, ok := factsFile(f.ImageID)
	if !ok {
		return nil
	}
	if err := os.MkdirAll(imageFactsDir, 0700); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp := file + "." + trashName("tmp")
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

const maxImageFactsMemCache = 2048

// factsLoader serialises probes per image so concurrent creates of one new
// image probe it once, and keeps an in-memory cache of immutable sha256
// imageFacts so repeated creates and execs avoid re-reading and unmarshaling
// JSON from disk on every container start.
type factsLoader struct {
	mu       sync.Mutex
	inflight map[string]chan struct{}
	memCount atomic.Int32
	mem      sync.Map // string (imageFactsDir + "\x00" + imageID) -> imageFacts
}

func (l *factsLoader) memKey(imageID string) string {
	return imageFactsDir + "\x00" + imageID
}

func (l *factsLoader) getMem(imageID string) (imageFacts, bool) {
	if l == nil || !fullDockerImageID(imageID) {
		return imageFacts{}, false
	}
	raw, ok := l.mem.Load(l.memKey(imageID))
	if !ok {
		return imageFacts{}, false
	}
	return raw.(imageFacts).clone(), true
}

func (l *factsLoader) putMem(f imageFacts) {
	if l == nil || !f.OK || !fullDockerImageID(f.ImageID) {
		return
	}
	if l.memCount.Load() >= maxImageFactsMemCache {
		l.mem.Clear()
		l.memCount.Store(0)
	}
	if _, existed := l.mem.Swap(l.memKey(f.ImageID), f.clone()); !existed {
		l.memCount.Add(1)
	}
}

// load returns cached facts, or probes. probed reports a real probe (for the
// cache_probe_ms metric). Failures are never cached and never an error.
func (l *factsLoader) load(ctx context.Context, images cri.ImageServiceClient, imageID string) (f imageFacts, probed bool) {
	return l.loadWithEngine(ctx, nil, images, imageID)
}

// loadForEngine loads facts for a caller that does NOT hold imageLock (such as
// exec user lookup). Cache hits stay lock-free; cold probes acquire imageLock
// before entering factsLoader.inflight so the global lock order is strictly
// imageLock -> factsLoader.inflight everywhere.
func (l *factsLoader) loadForEngine(ctx context.Context, engine *dockerEngine, imageID string) (f imageFacts, probed bool) {
	if f, ok := l.getMem(imageID); ok {
		return f, false
	}
	if f, ok := readCachedFacts(imageID); ok {
		l.putMem(f)
		return f, false
	}
	if engine == nil {
		return l.loadWithEngine(ctx, nil, nil, imageID)
	}
	release, err := engine.useImages(ctx, "image facts "+shortImageID(imageID))
	if err != nil {
		return imageFacts{ImageID: imageID, Error: err.Error()}, false
	}
	defer release()
	return l.loadForEngineLocked(ctx, engine, imageID)
}

// loadForEngineLocked loads facts for a caller that ALREADY holds imageLock as
// a use (createContainer). It never re-acquires imageLock, preventing deadlocks
// when a concurrent image drop transitions imageLock to dropDrainUses.
func (l *factsLoader) loadForEngineLocked(ctx context.Context, engine *dockerEngine, imageID string) (f imageFacts, probed bool) {
	var imgs cri.ImageServiceClient
	if engine != nil {
		imgs = engine.node.images
	}
	return l.loadWithEngine(ctx, engine, imgs, imageID)
}

func (l *factsLoader) loadWithEngine(ctx context.Context, engine *dockerEngine, images cri.ImageServiceClient, imageID string) (f imageFacts, probed bool) {
	for {
		if f, ok := l.getMem(imageID); ok {
			return f, false
		}
		if f, ok := readCachedFacts(imageID); ok {
			l.putMem(f)
			return f, false
		}
		l.mu.Lock()
		if l.inflight == nil {
			l.inflight = map[string]chan struct{}{}
		}
		wait, busy := l.inflight[imageID]
		if !busy {
			done := make(chan struct{})
			l.inflight[imageID] = done
			l.mu.Unlock()
			f = probeImageWithEngine(ctx, engine, images, imageID)
			if f.OK {
				l.putMem(f)
				if err := writeCachedFacts(f); err != nil {
					log.Printf("image facts: cache %s: %v", imageID, err)
				}
			} else {
				log.Printf("image facts: probe %s failed: %s", imageID, f.Error)
			}
			l.mu.Lock()
			delete(l.inflight, imageID)
			close(done)
			l.mu.Unlock()
			return f, true
		}
		l.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return imageFacts{ImageID: imageID, Error: ctx.Err().Error()}, false
		}
	}
}

// sweepProbes removes probe views left by an engine that died mid-probe. /run
// is a tmpfs, so after a reboot the directories are gone while containerd
// still holds the lease and View snapshot; `unmount --rm` of the vanished
// path removes both. Keys are read from containerd, not /proc/mounts, over
// the engine's own connection: it runs before every engine opens its socket,
// and two `ctr` runs (a cold start of a 20 MB binary from the tools share
// each) cost every boot and payload switchover ~30 ms. ctr runs only for a
// key to remove.
func sweepProbes(ctx context.Context, keys probeKeyLister, unmount func(context.Context, string) error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", dockerRuntimeNamespace)
	stale := map[string]bool{}
	ids, err := keys.leaseIDs(ctx)
	if err != nil {
		log.Printf("image facts: list leases: %v", err)
	}
	names, err := keys.snapshotNames(ctx)
	if err != nil {
		log.Printf("image facts: list snapshots: %v", err)
	}
	for _, k := range append(ids, names...) {
		if strings.HasPrefix(k, probeRoot+"/") {
			stale[k] = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(stale)) {
		if err := unmount(ctx, k); err != nil {
			log.Printf("image facts: sweep %s: %v", k, err)
		} else {
			log.Printf("image facts: removed stale probe %s", k)
		}
	}
}

// unmountProbe removes a probe's View snapshot and lease (`ctr images
// unmount --rm`).
func unmountProbe(ctx context.Context, key string) error {
	_, err := runCtr(ctx, "images", "unmount", "--rm", key)
	return err
}

// probeKeyLister names containerd's leases and the snapshots of its default
// (overlayfs) snapshotter, the two places a probe's key is held.
type probeKeyLister interface {
	leaseIDs(context.Context) ([]string, error)
	snapshotNames(context.Context) ([]string, error)
}

type grpcProbeKeys struct {
	leases    leases.LeasesClient
	snapshots snapshots.SnapshotsClient
}

func (g grpcProbeKeys) leaseIDs(ctx context.Context) ([]string, error) {
	r, err := g.leases.List(ctx, &leases.ListRequest{})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(r.GetLeases()))
	for _, l := range r.GetLeases() {
		ids = append(ids, l.GetID())
	}
	return ids, nil
}

// `ctr images mount` and `ctr snapshots ls` use the overlayfs snapshotter.
const probeSnapshotter = "overlayfs"

func (g grpcProbeKeys) snapshotNames(ctx context.Context) ([]string, error) {
	stream, err := g.snapshots.List(ctx, &snapshots.ListSnapshotsRequest{Snapshotter: probeSnapshotter})
	if err != nil {
		return nil, err
	}
	var names []string
	for {
		r, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return names, err
		}
		for _, info := range r.GetInfo() {
			names = append(names, info.GetName())
		}
	}
}
